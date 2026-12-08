// SPDX-License-Identifier: AGPL-3.0-only

// Package acmetest is a stand-in ACME CA (RFC 8555, the subset golang.org/x/crypto/acme uses) with a stand-in
// acme-dns API, for the tests of the interface certificate. The dns-01 challenge is checked against the records
// the acme-dns API received, so a test proves the whole path: account, order, TXT record, challenge, CSR.
// Request signatures are not verified: the client library is not what is under test.
package acmetest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/acme"
)

// Server is the stand-in CA and DNS API.
type Server struct {
	URL       string // the ACME directory
	DNSAPI    string // the base URL of the acme-dns API (POST /update)
	Root      *x509.Certificate
	User, Key string // the acme-dns credentials it accepts

	mu      sync.Mutex
	srv     *httptest.Server
	rootKey *ecdsa.PrivateKey
	nonce   int
	thumbs  map[string]string   // account URL → JWK thumbprint
	records map[string][]string // acme-dns subdomain → TXT values
	// CNAME maps _acme-challenge.<name> to an acme-dns subdomain, as the user's DNS would.
	CNAME  map[string]string
	orders map[string]*order
	// Issued counts the certificates issued; Fail makes the next challenge fail.
	Issued int
	Fail   bool
}

type order struct {
	name, token, thumb, status, authz, cert string
}

// Start runs the server until the test ends.
func Start(t *testing.T) *Server {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "acmetest root"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	root, _ := x509.ParseCertificate(der)
	s := &Server{Root: root, rootKey: key, User: "acmeuser", Key: "acme-dns-key", thumbs: map[string]string{},
		records: map[string][]string{}, CNAME: map[string]string{}, orders: map[string]*order{}}
	s.srv = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	s.URL, s.DNSAPI = s.srv.URL+"/directory", s.srv.URL+"/dns"
	return s
}

// Client trusts the server.
func (s *Server) Client() *http.Client { return s.srv.Client() }

// LookupTXT resolves through CNAME and the acme-dns records, as a resolver would.
func (s *Server) LookupTXT(_ context.Context, fqdn string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.records[s.CNAME[fqdn]]), nil
}

func (s *Server) problem(w http.ResponseWriter, status int, typ, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "urn:ietf:params:acme:error:" + typ, "detail": detail})
}

func (s *Server) reply(w http.ResponseWriter, status int, location string, v any) {
	if location != "" {
		w.Header().Set("Location", location)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nonce++
	w.Header().Set("Replay-Nonce", fmt.Sprintf("nonce-%d", s.nonce))
	base := s.srv.URL
	path := r.URL.Path
	if path == "/dns/update" {
		s.dnsUpdate(w, r)
		return
	}
	if path == "/directory" {
		s.reply(w, 200, "", map[string]any{"newNonce": base + "/nonce", "newAccount": base + "/account",
			"newOrder": base + "/order", "revokeCert": base + "/revoke", "keyChange": base + "/key",
			"meta": map[string]any{"termsOfService": base + "/terms"}})
		return
	}
	if path == "/nonce" {
		w.WriteHeader(200)
		return
	}
	var jws struct{ Protected, Payload string }
	if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&jws) != nil {
		s.problem(w, 400, "malformed", "not a JWS")
		return
	}
	var prot struct {
		JWK json.RawMessage `json:"jwk"`
		KID string          `json:"kid"`
	}
	raw, _ := base64.RawURLEncoding.DecodeString(jws.Protected)
	payload, _ := base64.RawURLEncoding.DecodeString(jws.Payload)
	_ = json.Unmarshal(raw, &prot)
	switch {
	case path == "/account":
		var jwk struct{ X, Y string }
		_ = json.Unmarshal(prot.JWK, &jwk)
		x, _ := base64.RawURLEncoding.DecodeString(jwk.X)
		y, _ := base64.RawURLEncoding.DecodeString(jwk.Y)
		thumb, err := acme.JWKThumbprint(&ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)})
		if err != nil {
			s.problem(w, 400, "badPublicKey", err.Error())
			return
		}
		var req struct {
			Terms bool `json:"termsOfServiceAgreed"`
		}
		_ = json.Unmarshal(payload, &req)
		for url, t := range s.thumbs {
			if t == thumb {
				s.reply(w, 200, url, map[string]any{"status": "valid"})
				return
			}
		}
		if !req.Terms {
			s.problem(w, 403, "userActionRequired", "terms not agreed")
			return
		}
		url := fmt.Sprintf("%s/acct/%d", base, len(s.thumbs)+1)
		s.thumbs[url] = thumb
		s.reply(w, 201, url, map[string]any{"status": "valid"})
		return
	}
	thumb, ok := s.thumbs[prot.KID]
	if !ok {
		s.problem(w, 400, "accountDoesNotExist", "unknown account")
		return
	}
	switch {
	case path == "/order":
		var req struct {
			Identifiers []struct{ Type, Value string }
		}
		_ = json.Unmarshal(payload, &req)
		if len(req.Identifiers) != 1 || req.Identifiers[0].Type != "dns" {
			s.problem(w, 400, "rejectedIdentifier", "one dns identifier")
			return
		}
		id := fmt.Sprintf("%d", len(s.orders)+1)
		o := &order{name: req.Identifiers[0].Value, token: fmt.Sprintf("token-%s-%d", id, s.nonce), thumb: thumb, status: "pending"}
		s.orders[id] = o
		s.reply(w, 201, base+"/o/"+id, s.orderBody(id, o))
	case strings.HasPrefix(path, "/o/"):
		id := strings.TrimPrefix(path, "/o/")
		if o := s.orders[id]; o != nil {
			s.reply(w, 200, base+"/o/"+id, s.orderBody(id, o))
			return
		}
		s.problem(w, 404, "malformed", "no order")
	case strings.HasPrefix(path, "/z/"):
		id := strings.TrimPrefix(path, "/z/")
		if o := s.orders[id]; o != nil {
			s.reply(w, 200, "", s.authzBody(id, o))
			return
		}
		s.problem(w, 404, "malformed", "no authorization")
	case strings.HasPrefix(path, "/c/"):
		id := strings.TrimPrefix(path, "/c/")
		o := s.orders[id]
		if o == nil {
			s.problem(w, 404, "malformed", "no challenge")
			return
		}
		sum := sha256.Sum256([]byte(o.token + "." + o.thumb))
		want := base64.RawURLEncoding.EncodeToString(sum[:])
		got := s.records[s.CNAME["_acme-challenge."+o.name]]
		if s.Fail || !slices.Contains(got, want) {
			s.Fail = false
			o.status, o.authz = "invalid", "invalid"
		} else {
			o.status, o.authz = "ready", "valid"
		}
		s.reply(w, 200, "", map[string]any{"type": "dns-01", "url": base + "/c/" + id, "token": o.token, "status": o.authz})
	case strings.HasPrefix(path, "/f/"):
		id := strings.TrimPrefix(path, "/f/")
		o := s.orders[id]
		var req struct{ CSR string }
		_ = json.Unmarshal(payload, &req)
		der, _ := base64.RawURLEncoding.DecodeString(req.CSR)
		csr, err := x509.ParseCertificateRequest(der)
		if o == nil || o.status != "ready" || err != nil || !slices.Equal(csr.DNSNames, []string{o.name}) {
			s.problem(w, 403, "orderNotReady", "order not ready or wrong CSR")
			return
		}
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(int64(s.nonce)), Subject: pkix.Name{CommonName: o.name},
			DNSNames: []string{o.name}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(90 * 24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		cert, _ := x509.CreateCertificate(rand.Reader, tmpl, s.Root, csr.PublicKey, s.rootKey)
		o.cert = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert})) +
			string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Root.Raw}))
		o.status = "valid"
		s.Issued++
		s.reply(w, 200, base+"/o/"+id, s.orderBody(id, o))
	case strings.HasPrefix(path, "/cert/"):
		o := s.orders[strings.TrimPrefix(path, "/cert/")]
		if o == nil || o.cert == "" {
			s.problem(w, 404, "malformed", "no certificate")
			return
		}
		w.Header().Set("Content-Type", "application/pem-certificate-chain")
		_, _ = w.Write([]byte(o.cert))
	default:
		s.problem(w, 404, "malformed", "unknown path")
	}
}

func (s *Server) orderBody(id string, o *order) map[string]any {
	b := map[string]any{"status": o.status, "identifiers": []any{map[string]string{"type": "dns", "value": o.name}},
		"authorizations": []string{s.srv.URL + "/z/" + id}, "finalize": s.srv.URL + "/f/" + id}
	if o.status == "invalid" {
		b["error"] = map[string]string{"type": "urn:ietf:params:acme:error:unauthorized", "detail": "TXT record not found"}
	}
	if o.cert != "" {
		b["certificate"] = s.srv.URL + "/cert/" + id
	}
	return b
}

func (s *Server) authzBody(id string, o *order) map[string]any {
	status := o.authz
	if status == "" {
		status = "pending"
	}
	b := map[string]any{"status": status, "identifier": map[string]string{"type": "dns", "value": o.name},
		"challenges": []any{map[string]string{"type": "dns-01", "url": s.srv.URL + "/c/" + id, "token": o.token, "status": status}}}
	if status == "invalid" {
		b["challenges"] = []any{map[string]any{"type": "dns-01", "url": s.srv.URL + "/c/" + id, "token": o.token, "status": status,
			"error": map[string]string{"type": "urn:ietf:params:acme:error:unauthorized", "detail": "TXT record not found"}}}
	}
	return b
}

// dnsUpdate is POST /update of acme-dns.
func (s *Server) dnsUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Api-User") != s.User || r.Header.Get("X-Api-Key") != s.Key {
		w.WriteHeader(401)
		return
	}
	var in struct{ Subdomain, Txt string }
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.Subdomain == "" {
		w.WriteHeader(400)
		return
	}
	recs := append(s.records[in.Subdomain], in.Txt)
	if len(recs) > 2 {
		recs = recs[len(recs)-2:]
	}
	s.records[in.Subdomain] = recs
	s.reply(w, 200, "", map[string]string{"txt": in.Txt})
}
