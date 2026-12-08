// SPDX-License-Identifier: AGPL-3.0-only

package certs

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/acme"

	"github.com/81ondoz/ananas/server/internal/eventlog"
)

// LetsEncrypt is the default ACME directory.
const LetsEncrypt = "https://acme-v02.api.letsencrypt.org/directory"

// DNS providers: three plain HTTPS APIs, and acme-dns covers every other provider through a CNAME.
const (
	ProviderCloudflare = "cloudflare"
	ProviderDuckDNS    = "duckdns"
	ProviderACMEDNS    = "acme-dns"
)

var defaultAPI = map[string]string{
	ProviderCloudflare: "https://api.cloudflare.com/client/v4",
	ProviderDuckDNS:    "https://www.duckdns.org",
}

// ACME is the configuration of ModeACME. The token of the DNS API is kept sealed apart.
type ACME struct {
	Directory string `json:"directory"`
	Email     string `json:"email,omitempty"`
	Provider  string `json:"provider"`
	APIURL    string `json:"api_url,omitempty"`   // "": the provider's own; required for acme-dns
	ZoneID    string `json:"zone_id,omitempty"`   // cloudflare
	Username  string `json:"username,omitempty"`  // acme-dns
	Subdomain string `json:"subdomain,omitempty"` // acme-dns
}

// ParamError is a configuration the routes refuse with 400.
type ParamError struct{ Msg string }

func (e *ParamError) Error() string { return e.Msg }

func bad(format string, a ...any) error { return &ParamError{fmt.Sprintf(format, a...)} }

// idRe is a provider identifier: a zone id, a user name or a subdomain of acme-dns.
func validID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func httpsURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("must be an https URL without credentials, query or fragment")
	}
	return nil
}

// publicName reports whether a public ACME CA can issue for name: at least two labels and no suffix that only
// a local network knows.
func publicName(name string) bool {
	if !strings.Contains(name, ".") {
		return false
	}
	for _, s := range []string{".local", ".lan", ".home.arpa", ".internal", ".localdomain", ".home", ".corp"} {
		if strings.HasSuffix(name, s) {
			return false
		}
	}
	return true
}

func (a *ACME) check(name string) error {
	if a.Directory == "" {
		a.Directory = LetsEncrypt
	}
	if err := httpsURL(a.Directory); err != nil {
		return bad("directory %s", err)
	}
	if a.Email != "" {
		if addr, err := mail.ParseAddress(a.Email); err != nil || addr.Address != a.Email {
			return bad("email is not an address")
		}
	}
	if !publicName(name) {
		return bad("an ACME CA issues only for a public DNS name (not .local, .lan, .home.arpa or a single label)")
	}
	if a.APIURL != "" {
		if err := httpsURL(a.APIURL); err != nil {
			return bad("api_url %s", err)
		}
	}
	switch a.Provider {
	case ProviderCloudflare:
		if !validID(a.ZoneID) {
			return bad("zone_id is required: the id of the Cloudflare zone of the name")
		}
		a.Username, a.Subdomain = "", ""
	case ProviderDuckDNS:
		if !strings.HasSuffix(name, ".duckdns.org") {
			return bad("a DuckDNS name ends with .duckdns.org")
		}
		a.ZoneID, a.Username, a.Subdomain = "", "", ""
	case ProviderACMEDNS:
		if a.APIURL == "" || !validID(a.Username) || !validID(a.Subdomain) {
			return bad("acme-dns needs api_url, username and subdomain (from its /register)")
		}
		a.ZoneID = ""
	default:
		return bad("provider must be cloudflare, duckdns or acme-dns")
	}
	return nil
}

// sameDNSAccount reports whether the DNS API of b is the one of a: the same provider, API URL and account. Both
// have passed check, which clears the fields a provider does not use.
func sameDNSAccount(a, b *ACME) bool {
	return a != nil && b != nil && a.Provider == b.Provider && a.APIURL == b.APIURL && a.ZoneID == b.ZoneID &&
		a.Username == b.Username && a.Subdomain == b.Subdomain
}

// SetACME switches to ModeACME for name and starts an issuance in the background; the self-signed certificate
// is served until the new one arrives. token nil keeps the stored token of the DNS API, for the same provider and
// account only.
func (m *Manager) SetACME(ctx context.Context, name string, a ACME, token *string, actor string) error {
	if m.CertFile != "" {
		return ErrFile
	}
	if !ValidName(name) || name == "" {
		return ErrBadName
	}
	if err := a.check(name); err != nil {
		return err
	}
	if token != nil && (len(*token) > 512 || strings.ContainsAny(*token, "\r\n")) {
		return bad("token is too long or has line breaks")
	}
	if m.issuing.Load() {
		return ErrBusy
	}
	m.mu.Lock()
	sp := m.secret(ctx)
	old := m.config(ctx)
	if token == nil && !sameDNSAccount(old.ACME, &a) {
		// The stored token goes only where it went before: a new provider, API URL or account would hand
		// it to a host that whoever sends the change chooses, and that person need never have seen the token.
		m.mu.Unlock()
		return bad("token of the DNS API is required again when the provider, api_url, zone_id, username or subdomain change")
	}
	if token != nil {
		sp.Token = *token
	}
	if sp.Token == "" {
		m.mu.Unlock()
		return bad("token of the DNS API is required")
	}
	if old.ACME != nil && old.ACME.Directory != a.Directory {
		sp.AccountKey = nil // another CA: another account
	}
	raw, _ := json.Marshal(sp)
	cfg := Config{Mode: ModeACME, Name: name, ACME: &a}
	err := m.write(ctx, keyConfig, cfg, raw, true)
	if err == nil {
		m.name.Store(&name)
		if old.Name != name {
			m.acme.Store(nil)
			err = m.ensureSelf(ctx, name, true)
		}
	}
	m.mu.Unlock()
	if err != nil {
		return err
	}
	m.StartACME(ctx, actor)
	return nil
}

// StartACME issues (or renews) the ACME certificate in the background; it does nothing while one runs.
func (m *Manager) StartACME(ctx context.Context, actor string) bool {
	if !m.issuing.CompareAndSwap(false, true) {
		return false
	}
	go func() {
		defer m.issuing.Store(false)
		ictx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
		defer cancel()
		m.mu.Lock()
		cfg, sp := m.config(ictx), m.secret(ictx)
		m.mu.Unlock()
		err := errors.New("the mode is not acme")
		var leaf *x509.Certificate
		if cfg.Mode == ModeACME && cfg.ACME != nil {
			leaf, err = m.issue(ictx, cfg, sp)
		}
		st := State{At: m.Now().UTC()}
		if err != nil {
			st.Error = err.Error()
			m.Logger.Warn("ACME certificate not issued", "name", cfg.Name, "err", err)
			m.event(ictx, eventlog.Warning, EvFailed, actor, "The certificate for "+cfg.Name+" could not be issued: "+st.Error,
				map[string]any{"name": cfg.Name, "error": st.Error})
		} else {
			m.event(ictx, eventlog.Info, EvIssued, actor, "Certificate for "+cfg.Name+" issued until "+
				leaf.NotAfter.UTC().Format(time.DateOnly), map[string]any{"name": cfg.Name, "not_after": leaf.NotAfter.UTC()})
		}
		_ = m.write(ictx, keyState, st, nil, false)
	}()
	return true
}

// Issuing reports whether an ACME issuance runs.
func (m *Manager) Issuing() bool { return m.issuing.Load() }

func (m *Manager) httpClient() *http.Client {
	if m.HTTP != nil {
		return m.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// issue runs one ACME order with a DNS-01 challenge (RFC 8555) and installs the certificate.
func (m *Manager) issue(ctx context.Context, cfg Config, sp secretPart) (*x509.Certificate, error) {
	a := cfg.ACME
	var accountKey *ecdsa.PrivateKey
	if k, err := x509.ParsePKCS8PrivateKey(sp.AccountKey); err == nil {
		accountKey, _ = k.(*ecdsa.PrivateKey)
	}
	if accountKey == nil {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		accountKey = k
		m.mu.Lock()
		cur := m.secret(ctx) // the stored entry may have changed since the issuance started
		cur.AccountKey, _ = x509.MarshalPKCS8PrivateKey(k)
		raw, _ := json.Marshal(cur)
		err = m.write(ctx, keyConfig, m.config(ctx), raw, true)
		m.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	client := &acme.Client{Key: accountKey, DirectoryURL: a.Directory, HTTPClient: m.httpClient(), UserAgent: "ananas"}
	acct := &acme.Account{}
	if a.Email != "" {
		acct.Contact = []string{"mailto:" + a.Email}
	}
	// The administrator accepted the CA's terms when choosing ACME (accept_terms of the route).
	if _, err := client.Register(ctx, acct, acme.AcceptTOS); err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return nil, fmt.Errorf("ACME account: %w", err)
	}
	order, err := client.AuthorizeOrder(ctx, acme.DomainIDs(cfg.Name))
	if err != nil {
		return nil, fmt.Errorf("ACME order: %w", err)
	}
	for _, zurl := range order.AuthzURLs {
		z, err := client.GetAuthorization(ctx, zurl)
		if err != nil {
			return nil, fmt.Errorf("ACME authorization: %w", err)
		}
		if z.Status == acme.StatusValid {
			continue
		}
		var chal *acme.Challenge
		for _, c := range z.Challenges {
			if c.Type == "dns-01" {
				chal = c
			}
		}
		if chal == nil {
			return nil, errors.New("the CA offers no dns-01 challenge")
		}
		value, err := client.DNS01ChallengeRecord(chal.Token)
		if err != nil {
			return nil, err
		}
		cleanup, err := m.setTXT(ctx, cfg.Name, a, sp.Token, value)
		if err != nil {
			return nil, err
		}
		m.waitTXT(ctx, "_acme-challenge."+cfg.Name, value)
		_, err = client.Accept(ctx, chal)
		if err == nil {
			_, err = client.WaitAuthorization(ctx, zurl)
		}
		cleanup()
		if err != nil {
			return nil, fmt.Errorf("dns-01 challenge: %w", err)
		}
	}
	if _, err := client.WaitOrder(ctx, order.URI); err != nil {
		return nil, fmt.Errorf("ACME order: %w", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: []string{cfg.Name}}, key)
	if err != nil {
		return nil, err
	}
	ders, _, err := client.CreateOrderCert(ctx, order.FinalizeURL, csr, true)
	if err != nil {
		return nil, fmt.Errorf("ACME certificate: %w", err)
	}
	var chain bytes.Buffer
	for _, d := range ders {
		chain.WriteString(pemOf(d))
	}
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	pair, err := pairOf(chain.Bytes(), keyDER)
	if err != nil {
		return nil, fmt.Errorf("the CA sent an unusable certificate: %w", err)
	}
	if err := pair.Leaf.VerifyHostname(cfg.Name); err != nil || !m.Now().Before(pair.Leaf.NotAfter) {
		return nil, fmt.Errorf("the CA sent a certificate that is not valid for %s", cfg.Name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur := m.config(ctx); cur.Mode != ModeACME || cur.Name != cfg.Name {
		return nil, errors.New("the configuration changed while the certificate was issued")
	}
	if err := m.write(ctx, keyACME, certValue{Cert: chain.String()}, keyDER, true); err != nil {
		return nil, err
	}
	m.acme.Store(pair)
	return pair.Leaf, nil
}

// waitTXT polls the resolver until value is published under fqdn, at most m.Propagation; the CA's own view is
// what counts, so the challenge is answered after the wait in any case.
func (m *Manager) waitTXT(ctx context.Context, fqdn, value string) {
	lookup := m.LookupTXT
	if lookup == nil {
		lookup = net.DefaultResolver.LookupTXT
	}
	deadline := m.Now().Add(m.Propagation)
	for {
		if recs, err := lookup(ctx, fqdn); err == nil && slices.Contains(recs, value) {
			return
		}
		left := deadline.Sub(m.Now())
		if left <= 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(min(5*time.Second, left)):
		}
	}
}

// setTXT publishes the challenge value at _acme-challenge.<name> and returns what removes it.
func (m *Manager) setTXT(ctx context.Context, name string, a *ACME, token, value string) (func(), error) {
	api := a.APIURL
	if api == "" {
		api = defaultAPI[a.Provider]
	}
	api = strings.TrimSuffix(api, "/")
	noop := func() {}
	switch a.Provider {
	case ProviderCloudflare:
		var out struct {
			Success bool `json:"success"`
			Result  struct {
				ID string `json:"id"`
			} `json:"result"`
		}
		body := map[string]any{"type": "TXT", "name": "_acme-challenge." + name, "content": value, "ttl": 60}
		if err := m.dnsCall(ctx, "POST", api+"/zones/"+a.ZoneID+"/dns_records", body,
			map[string]string{"Authorization": "Bearer " + token}, &out); err != nil {
			return noop, err
		}
		if !out.Success || !validID(out.Result.ID) {
			return noop, errors.New("cloudflare: the TXT record was not created")
		}
		return func() {
			_ = m.dnsCall(context.WithoutCancel(ctx), "DELETE", api+"/zones/"+a.ZoneID+"/dns_records/"+out.Result.ID, nil,
				map[string]string{"Authorization": "Bearer " + token}, nil)
		}, nil
	case ProviderDuckDNS:
		sub := strings.TrimSuffix(name, ".duckdns.org")
		sub = sub[strings.LastIndex(sub, ".")+1:]
		q := url.Values{"domains": {sub}, "token": {token}, "txt": {value}}
		var reply string
		if err := m.dnsCall(ctx, "GET", api+"/update?"+q.Encode(), nil, nil, &reply); err != nil {
			return noop, err
		}
		if strings.TrimSpace(reply) != "OK" {
			return noop, errors.New("duckdns: the TXT record was refused (check the token and the name)")
		}
		return func() {
			q.Set("clear", "true")
			_ = m.dnsCall(context.WithoutCancel(ctx), "GET", api+"/update?"+q.Encode(), nil, nil, nil)
		}, nil
	case ProviderACMEDNS:
		// acme-dns keeps the last two values and needs no removal.
		return noop, m.dnsCall(ctx, "POST", api+"/update", map[string]string{"subdomain": a.Subdomain, "txt": value},
			map[string]string{"X-Api-User": a.Username, "X-Api-Key": token}, nil)
	}
	return noop, errors.New("unknown DNS provider")
}

// dnsCall sends one request to a DNS API. out is a *string for a text reply, or a JSON target. Its errors never
// carry the URL or the headers, which hold the token.
func (m *Manager) dnsCall(ctx context.Context, method, rawURL string, body any, header map[string]string, out any) error {
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
	if err != nil {
		return errors.New("DNS API: bad request")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := m.httpClient().Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("DNS API %s: %v", req.URL.Host, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("DNS API %s: HTTP %d", req.URL.Host, resp.StatusCode)
	}
	switch o := out.(type) {
	case nil:
		return nil
	case *string:
		*o = string(data)
		return nil
	default:
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("DNS API %s: unreadable reply", req.URL.Host)
		}
		return nil
	}
}
