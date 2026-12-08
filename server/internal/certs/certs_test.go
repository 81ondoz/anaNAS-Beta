// SPDX-License-Identifier: AGPL-3.0-only

package certs_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/certs"
	"github.com/81ondoz/ananas/server/internal/certs/acmetest"
	"github.com/81ondoz/ananas/server/internal/secrets"
	"github.com/81ondoz/ananas/server/internal/store"
)

func newManager(t *testing.T) *certs.Manager {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(context.Background(), filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	box, err := secrets.LoadOrCreate(filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	m := &certs.Manager{DB: db, Box: box, Propagation: time.Millisecond, Logger: slog.New(slog.DiscardHandler)}
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return m
}

func caPool(t *testing.T, m *certs.Manager) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(m.CA(context.Background()))) {
		t.Fatal("no CA")
	}
	return pool
}

func serve(t *testing.T, m *certs.Manager, name string) *x509.Certificate {
	t.Helper()
	c, err := m.GetCertificate(&tls.ClientHelloInfo{ServerName: name})
	if err != nil {
		t.Fatal(err)
	}
	return c.Leaf
}

func TestSelfSignedTrustedThroughTheCAForItsNameOnly(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	if err := m.SetSelfSigned(ctx, "nas.home.example"); err != nil {
		t.Fatal(err)
	}
	leaf := serve(t, m, "nas.home.example")
	pool := caPool(t, m)
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "nas.home.example", Roots: pool}); err != nil {
		t.Fatalf("the leaf does not verify against the CA: %v", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "127.0.0.1", Roots: pool}); err != nil {
		t.Fatalf("the loopback address is not in the leaf: %v", err)
	}
	// The CA vouches for nothing else, whatever it signs (its constraints).
	block, _ := pem.Decode([]byte(m.CA(ctx)))
	ca, _ := x509.ParseCertificate(block.Bytes)
	if !ca.PermittedDNSDomainsCritical || len(ca.PermittedIPRanges) == 0 || !ca.MaxPathLenZero {
		t.Fatalf("the CA is not constrained: %+v", ca.PermittedDNSDomains)
	}
	for _, n := range ca.PermittedDNSDomains {
		if n != "localhost" && n != "nas.home.example" && strings.Contains(n, ".") {
			t.Fatalf("unexpected permitted name %q", n)
		}
	}

	// A new name: a new CA (the old one stops vouching), a new leaf served at once.
	if err := m.SetSelfSigned(ctx, "other.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := serve(t, m, "other.example").Verify(x509.VerifyOptions{DNSName: "other.example", Roots: pool}); err == nil {
		t.Fatal("the old CA still verifies the new name")
	}
	if _, err := serve(t, m, "x").Verify(x509.VerifyOptions{DNSName: "other.example", Roots: caPool(t, m)}); err != nil {
		t.Fatal(err)
	}
}

// TestServedWithoutRestart: a TLS server built on GetCertificate serves a new certificate at the next handshake.
func TestServedWithoutRestart(t *testing.T) {
	m := newManager(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{GetCertificate: m.GetCertificate})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.(*tls.Conn).Handshake()
			c.Close()
		}
	}()
	peer := func() *x509.Certificate {
		c, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{InsecureSkipVerify: true, ServerName: "nas.example"}) //nolint:gosec // the test reads the certificate
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return c.ConnectionState().PeerCertificates[0]
	}
	before := peer()
	if err := m.SetSelfSigned(context.Background(), "nas.example"); err != nil {
		t.Fatal(err)
	}
	after := peer()
	if before.Equal(after) || after.VerifyHostname("nas.example") != nil {
		t.Fatal("the new certificate is not served")
	}
}

func TestSelfSignedSurvivesARestartAndRenews(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	if err := m.SetSelfSigned(ctx, "nas.example"); err != nil {
		t.Fatal(err)
	}
	first := serve(t, m, "")
	again := &certs.Manager{DB: m.DB, Box: m.Box}
	if err := again.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if !serve(t, again, "").Equal(first) || again.Name() != "nas.example" {
		t.Fatal("a restart issued a new certificate")
	}
	// 380 days later the leaf is within RenewBefore: Maintain renews it from the same CA.
	again.Now = func() time.Time { return time.Now().Add(380 * 24 * time.Hour) }
	ca := again.CA(ctx)
	again.Maintain(ctx)
	if serve(t, again, "").Equal(first) || again.CA(ctx) != ca {
		t.Fatal("not renewed, or renewed with a new CA")
	}
}

func TestNames(t *testing.T) {
	for name, ok := range map[string]bool{"": true, "nas": true, "nas.home.example": true, "a-b.c": true,
		"192.168.10.1": false, "::1": false, "localhost": false, "NAS.example": false, "-a.b": false, "a..b": false,
		"a b": false, "nas.example.": false, strings.Repeat("a", 64) + ".b": false, "x.localhost": false} {
		if certs.ValidName(name) != ok {
			t.Errorf("ValidName(%q) != %v", name, ok)
		}
	}
	m := newManager(t)
	if err := m.SetSelfSigned(context.Background(), "evil\n.example"); err != certs.ErrBadName {
		t.Fatalf("got %v", err)
	}
}

func TestACMEThroughAcmeDNS(t *testing.T) {
	ca := acmetest.Start(t)
	ca.CNAME["_acme-challenge.nas.example.com"] = "sub-1"
	m := newManager(t)
	m.HTTP, m.LookupTXT = ca.Client(), ca.LookupTXT
	ctx := context.Background()
	a := certs.ACME{Directory: ca.URL, Provider: certs.ProviderACMEDNS, APIURL: ca.DNSAPI, Username: ca.User, Subdomain: "sub-1"}
	token := ca.Key
	if err := m.SetACME(ctx, "nas.example.com", a, &token, "admin"); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, m)
	st := m.Status(ctx)
	if st.State.Error != "" || ca.Issued != 1 {
		t.Fatalf("not issued: %+v", st.State)
	}
	leaf := serve(t, m, "nas.example.com")
	if leaf.Issuer.CommonName != "acmetest root" || st.Issuer != "acmetest root" || !st.HasToken {
		t.Fatalf("the ACME certificate is not served for its name: %s %+v", leaf.Issuer, st)
	}
	// By address (no SNI) the self-signed one is still served.
	if serve(t, m, "").Issuer.CommonName == "acmetest root" {
		t.Fatal("the ACME certificate is served without the name")
	}
	// A restart keeps it; the same account is used again for a renewal.
	again := &certs.Manager{DB: m.DB, Box: m.Box, HTTP: ca.Client(), LookupTXT: ca.LookupTXT, Propagation: time.Millisecond}
	if err := again.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if !serve(t, again, "nas.example.com").Equal(leaf) {
		t.Fatal("the ACME certificate was lost by a restart")
	}
	again.Now = func() time.Time { return time.Now().Add(60 * 24 * time.Hour) } // 30 days before the end
	again.Maintain(ctx)
	waitIdle(t, again)
	if ca.Issued != 2 || serve(t, again, "nas.example.com").Equal(leaf) {
		t.Fatalf("not renewed: issued %d", ca.Issued)
	}

	// A failed challenge keeps the certificate in use and records the error.
	ca.Fail = true
	again.Now = func() time.Time { return time.Now().Add(120 * 24 * time.Hour) }
	again.Maintain(ctx)
	waitIdle(t, again)
	if st := again.Status(ctx); st.State.Error == "" || serve(t, again, "nas.example.com") == nil {
		t.Fatalf("the failure is not recorded: %+v", st.State)
	}
	// Back to self-signed: the ACME certificate is dropped.
	if err := again.SetSelfSigned(ctx, "nas.example.com"); err != nil {
		t.Fatal(err)
	}
	if serve(t, again, "nas.example.com").Issuer.CommonName == "acmetest root" {
		t.Fatal("the ACME certificate is still served")
	}
}

func waitIdle(t *testing.T, m *certs.Manager) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for m.Issuing() {
		if time.Now().After(deadline) {
			t.Fatal("the issuance does not end")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestACMEConfigRefused(t *testing.T) {
	m := newManager(t)
	ctx := context.Background()
	tok := "t"
	for _, c := range []struct {
		name string
		a    certs.ACME
	}{
		{"nas.local", certs.ACME{Provider: certs.ProviderCloudflare, ZoneID: "z"}},
		{"nas", certs.ACME{Provider: certs.ProviderCloudflare, ZoneID: "z"}},
		{"nas.example.com", certs.ACME{Provider: "route53"}},
		{"nas.example.com", certs.ACME{Provider: certs.ProviderCloudflare}},
		{"nas.example.com", certs.ACME{Provider: certs.ProviderCloudflare, ZoneID: "../x"}},
		{"nas.example.com", certs.ACME{Provider: certs.ProviderDuckDNS}},
		{"nas.example.com", certs.ACME{Provider: certs.ProviderACMEDNS, Username: "u", Subdomain: "s"}},
		{"nas.example.com", certs.ACME{Directory: "http://ca.example/dir", Provider: certs.ProviderCloudflare, ZoneID: "z"}},
		{"nas.example.com", certs.ACME{Provider: certs.ProviderCloudflare, ZoneID: "z", APIURL: "https://u:p@api.example"}},
		{"nas.example.com", certs.ACME{Provider: certs.ProviderCloudflare, ZoneID: "z", Email: "a@b.c\nBcc: x"}},
	} {
		var pe *certs.ParamError
		if err := m.SetACME(ctx, c.name, c.a, &tok, "admin"); err == nil || !asParam(err, &pe) {
			t.Errorf("%s %+v: got %v", c.name, c.a, err)
		}
	}
	bad := "a\nb"
	if err := m.SetACME(ctx, "nas.example.com", certs.ACME{Provider: certs.ProviderCloudflare, ZoneID: "z"}, &bad, "admin"); err == nil {
		t.Error("a token with a line break was accepted")
	}
	if err := m.SetACME(ctx, "nas.example.com", certs.ACME{Provider: certs.ProviderCloudflare, ZoneID: "z"}, nil, "admin"); err == nil {
		t.Error("ACME without a token was accepted")
	}
}

func asParam(err error, pe **certs.ParamError) bool {
	p, ok := err.(*certs.ParamError)
	*pe = p
	return ok
}

// dnsFake records the requests of a DNS API.
type dnsFake struct {
	mu   sync.Mutex
	reqs []string
}

func (f *dnsFake) start(t *testing.T, reply func(r *http.Request) string) string {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, r.Method+" "+r.URL.RequestURI()+"|"+r.Header.Get("Authorization")+"|"+string(body))
		f.mu.Unlock()
		_, _ = io.WriteString(w, reply(r))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestDNSProviders checks the requests to Cloudflare and DuckDNS against a fake of each API: the challenge then
// fails at the stand-in CA (its records are acme-dns ones), after the record was set and removed.
func TestDNSProviders(t *testing.T) {
	ca := acmetest.Start(t)
	for _, p := range []string{certs.ProviderCloudflare, certs.ProviderDuckDNS} {
		t.Run(p, func(t *testing.T) {
			var f dnsFake
			api := f.start(t, func(r *http.Request) string {
				if p == certs.ProviderDuckDNS {
					return "OK"
				}
				return `{"success":true,"result":{"id":"rec1"}}`
			})
			m := newManager(t)
			srvClient := ca.Client()
			m.HTTP, m.LookupTXT = srvClient, ca.LookupTXT
			// Both servers use httptest certificates from the same test root.
			name, a := "nas.example.com", certs.ACME{Directory: ca.URL, Provider: p, APIURL: api, ZoneID: "zone1"}
			if p == certs.ProviderDuckDNS {
				name = "mynas.duckdns.org"
			}
			tok := "secret-token"
			if err := m.SetACME(context.Background(), name, a, &tok, "admin"); err != nil {
				t.Fatal(err)
			}
			waitIdle(t, m)
			st := m.Status(context.Background())
			if st.State.Error == "" || strings.Contains(st.State.Error, tok) {
				t.Fatalf("error %q", st.State.Error)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.reqs) != 2 {
				t.Fatalf("requests %q", f.reqs)
			}
			switch p {
			case certs.ProviderCloudflare:
				var body map[string]any
				parts := strings.SplitN(f.reqs[0], "|", 3)
				_ = json.Unmarshal([]byte(parts[2]), &body)
				if parts[0] != "POST /zones/zone1/dns_records" || parts[1] != "Bearer "+tok ||
					body["name"] != "_acme-challenge.nas.example.com" || body["type"] != "TXT" ||
					!strings.HasPrefix(f.reqs[1], "DELETE /zones/zone1/dns_records/rec1|Bearer "+tok) {
					t.Fatalf("requests %q", f.reqs)
				}
			case certs.ProviderDuckDNS:
				if !strings.HasPrefix(f.reqs[0], "GET /update?domains=mynas&token=secret-token&txt=") ||
					!strings.Contains(f.reqs[1], "clear=true") {
					t.Fatalf("requests %q", f.reqs)
				}
			}
		})
	}
}
