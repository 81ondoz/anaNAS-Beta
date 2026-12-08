// SPDX-License-Identifier: AGPL-3.0-only

// Package certs keeps the certificate of the interface: one issued by the anaNAS interface CA
// for the interface name and the container's addresses, one from an ACME CA through DNS-01 for the interface
// name, or the pair named by api.yaml. The TLS server asks GetCertificate on every handshake, so a new
// certificate is served without a restart. Everything lives in the database (table system_kv, keys sealed with
// the secret key), so a container rebuilt from the configuration backup keeps the CA its users installed.
package certs

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/secrets"
)

// Modes of the interface certificate.
const (
	ModeSelfSigned = "self_signed" // issued by the anaNAS interface CA
	ModeACME       = "acme"        // issued by an ACME CA through DNS-01
	ModeFile       = "file"        // the pair named by tls.cert_file and tls.key_file of api.yaml
)

// Event types (module network).
const (
	EvIssued = "network.certificate.issued"
	EvFailed = "network.certificate.failed"
)

// RenewBefore is when a certificate is renewed: five days before the expiry warning of the system module
// (30 days), so a renewal that works never warns.
const RenewBefore = 35 * 24 * time.Hour

// Errors of the routes.
var (
	ErrBadName = errors.New("the interface name must be a DNS name of letters, digits, '-' and '.', not an address")
	ErrFile    = errors.New("the certificate is managed in api.yaml (tls.cert_file)")
	ErrBusy    = errors.New("a certificate is being issued")
)

// Config is what the administrator chose. It holds no secret.
type Config struct {
	Mode string `json:"mode"`
	// Name is the interface name: the host name the browsers use, the subject of the certificate and the
	// relying party of the passkeys. Empty: the interface is reached by address only.
	Name string `json:"name"`
	ACME *ACME  `json:"acme,omitempty"`
}

// State is the outcome of the last ACME attempt.
type State struct {
	Issuing bool      `json:"issuing"`
	Error   string    `json:"error,omitempty"`
	At      time.Time `json:"at,omitzero"`
}

// Manager serves and renews the certificate of the interface.
type Manager struct {
	DB     *sql.DB
	Box    *secrets.Box
	Events *eventlog.Log
	Logger *slog.Logger
	Now    func() time.Time
	// HTTP reaches the ACME CA and the DNS API; nil: a client with a 30 s timeout.
	HTTP *http.Client
	// LookupTXT reads the TXT records of a name (the propagation check); nil: the system resolver.
	LookupTXT func(ctx context.Context, name string) ([]string, error)
	// Propagation is how long the TXT record may take to appear before the challenge is answered anyway.
	Propagation time.Duration
	// Extra are the names and addresses of tls.names in api.yaml, added to the self-signed certificate.
	Extra []string
	// CertFile and KeyFile select ModeFile.
	CertFile, KeyFile string

	mu      sync.Mutex // one issuance, one change of the configuration at a time
	self    atomic.Pointer[tls.Certificate]
	acme    atomic.Pointer[tls.Certificate]
	name    atomic.Pointer[string]
	issuing atomic.Bool
	fileMod time.Time
}

const (
	keyConfig = "certs.config" // value Config; secret the ACME account key and the DNS token
	keyCA     = "certs.ca"     // value caValue; secret the CA key
	keySelf   = "certs.self"   // value {cert}; secret the key
	keyACME   = "certs.acme"   // value {cert}; secret the key
	keyState  = "certs.state"  // value State
)

type caValue struct {
	Cert  string   `json:"cert"`
	Names []string `json:"names"` // the DNS names the CA is constrained to
}

type certValue struct {
	Cert string `json:"cert"` // PEM, leaf first
}

// Start loads the certificates, creating or renewing the self-signed one as needed. In ModeFile the pair must
// load.
func (m *Manager) Start(ctx context.Context) error {
	if m.Now == nil {
		m.Now = time.Now
	}
	if m.Logger == nil {
		m.Logger = slog.Default()
	}
	if m.Propagation == 0 {
		m.Propagation = 2 * time.Minute
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.config(ctx)
	m.name.Store(&cfg.Name)
	if m.CertFile != "" {
		return m.loadFile()
	}
	if err := m.ensureSelf(ctx, cfg.Name, false); err != nil {
		return err
	}
	if v, key, ok := m.read(ctx, keyACME); ok && cfg.Mode == ModeACME {
		var cv certValue
		if json.Unmarshal([]byte(v), &cv) == nil {
			if pair, err := pairOf([]byte(cv.Cert), key); err == nil {
				m.acme.Store(pair)
			}
		}
	}
	return nil
}

// GetCertificate is tls.Config.GetCertificate: the ACME certificate for its name, the self-signed (or file)
// one otherwise, so the interface stays reachable by address.
func (m *Manager) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if c := m.acme.Load(); c != nil && hello != nil && strings.EqualFold(hello.ServerName, m.Name()) {
		return c, nil
	}
	if c := m.self.Load(); c != nil {
		return c, nil
	}
	return nil, errors.New("no interface certificate")
}

// Name is the interface name, "" when none is set.
func (m *Manager) Name() string {
	if p := m.name.Load(); p != nil {
		return *p
	}
	return ""
}

// Leaf is the certificate in use for the interface name: the ACME one when it is the mode, otherwise the
// self-signed or file one. The system module warns before it expires.
func (m *Manager) Leaf() *x509.Certificate {
	c := m.acme.Load()
	if c == nil {
		c = m.self.Load()
	}
	if c == nil {
		return nil
	}
	return c.Leaf
}

// CA returns the PEM of the anaNAS interface CA ("" in ModeFile), the file a user installs on a device so the
// self-signed certificate is trusted.
func (m *Manager) CA(ctx context.Context) string {
	if m.CertFile != "" {
		return ""
	}
	v, _, ok := m.read(ctx, keyCA)
	if !ok {
		return ""
	}
	var ca caValue
	_ = json.Unmarshal([]byte(v), &ca)
	return ca.Cert
}

// Run renews what needs renewing every hour until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		m.Maintain(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Maintain renews the self-signed certificate, starts an ACME renewal (at most every 12 hours after a failure)
// and reloads a changed file.
func (m *Manager) Maintain(ctx context.Context) {
	if m.CertFile != "" {
		m.mu.Lock()
		if st, err := os.Stat(m.CertFile); err == nil && !st.ModTime().Equal(m.fileMod) {
			if err := m.loadFile(); err != nil {
				m.Logger.Warn("the certificate file did not load; the previous one is kept", "err", err)
			}
		}
		m.mu.Unlock()
		return
	}
	m.mu.Lock()
	cfg := m.config(ctx)
	if err := m.ensureSelf(ctx, cfg.Name, false); err != nil {
		m.Logger.Error("self-signed certificate not renewed", "err", err)
	}
	m.mu.Unlock()
	if cfg.Mode != ModeACME {
		return
	}
	if c := m.acme.Load(); c != nil && c.Leaf.NotAfter.Sub(m.Now()) > RenewBefore {
		return
	}
	var st State
	if m.readJSON(ctx, keyState, &st) && st.Error != "" && m.Now().Sub(st.At) < 12*time.Hour {
		return
	}
	m.StartACME(ctx, "system")
}

// Status is what the routes show.
type Status struct {
	Config
	HasToken    bool      `json:"has_token"`
	Subject     []string  `json:"names"`
	Issuer      string    `json:"issuer"`
	NotBefore   time.Time `json:"not_before"`
	NotAfter    time.Time `json:"not_after"`
	Fingerprint string    `json:"fingerprint_sha256"`
	CA          bool      `json:"ca_available"`
	State       State     `json:"acme_state"`
}

// Status describes the certificate in use and the configuration.
func (m *Manager) Status(ctx context.Context) Status {
	cfg := m.config(ctx)
	st := Status{Config: cfg}
	if cfg.ACME != nil {
		st.HasToken = m.secret(ctx).Token != ""
	}
	if leaf := m.Leaf(); leaf != nil {
		st.Subject = append(slices.Clone(leaf.DNSNames), ipStrings(leaf.IPAddresses)...)
		st.Issuer = leaf.Issuer.CommonName
		st.NotBefore, st.NotAfter = leaf.NotBefore.UTC(), leaf.NotAfter.UTC()
		sum := sha256.Sum256(leaf.Raw)
		st.Fingerprint = hex.EncodeToString(sum[:])
	}
	st.CA = m.CertFile == ""
	m.readJSON(ctx, keyState, &st.State)
	st.State.Issuing = m.issuing.Load()
	return st
}

// ---- changes ----

// nameRe is a DNS name in lower case: labels of letters, digits and inner hyphens.
var nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// ValidName reports whether s can be the interface name.
func ValidName(s string) bool {
	return s == "" || (len(s) <= 253 && nameRe.MatchString(s) && net.ParseIP(s) == nil && s != "localhost" &&
		!strings.HasSuffix(s, ".localhost"))
}

// SetSelfSigned switches to the anaNAS CA for name (which may be ""), dropping an ACME certificate.
func (m *Manager) SetSelfSigned(ctx context.Context, name string) error {
	if m.CertFile != "" {
		return ErrFile
	}
	if !ValidName(name) {
		return ErrBadName
	}
	if m.issuing.Load() {
		return ErrBusy
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.config(ctx)
	cfg.Mode, cfg.Name = ModeSelfSigned, name
	if err := m.write(ctx, keyConfig, cfg, nil, false); err != nil {
		return err
	}
	if _, err := m.DB.ExecContext(ctx, `DELETE FROM system_kv WHERE key IN (?, ?)`, keyACME, keyState); err != nil {
		return err
	}
	m.acme.Store(nil)
	m.name.Store(&name)
	return m.ensureSelf(ctx, name, true)
}

// SetName changes only the interface name (ModeFile: the passkeys follow it, the certificate stays).
func (m *Manager) SetName(ctx context.Context, name string) error {
	if !ValidName(name) {
		return ErrBadName
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.config(ctx)
	cfg.Name = name
	if m.CertFile != "" {
		cfg.Mode = ModeFile
	}
	if err := m.write(ctx, keyConfig, cfg, nil, false); err != nil {
		return err
	}
	m.name.Store(&name)
	return nil
}

// ---- self-signed ----

// ensureSelf keeps a CA constrained to the current names and a leaf from it valid for RenewBefore; force
// issues a new leaf anyway.
func (m *Manager) ensureSelf(ctx context.Context, name string, force bool) error {
	dnsNames, ips := m.dnsNames(name), m.addresses()
	var ca caValue
	caV, caKeyDER, ok := m.read(ctx, keyCA)
	if ok {
		_ = json.Unmarshal([]byte(caV), &ca)
	}
	caPair, err := pairOf([]byte(ca.Cert), caKeyDER)
	if !ok || err != nil || !slices.Equal(ca.Names, dnsNames) || caPair.Leaf.NotAfter.Sub(m.Now()) < 400*24*time.Hour {
		// A new CA: the constraints changed (users install it again) or it is close to its end.
		if caPair, err = m.newCA(ctx, dnsNames); err != nil {
			return fmt.Errorf("interface CA: %w", err)
		}
		force = true
	}
	if cur := m.self.Load(); !force && cur != nil && cur.Leaf.NotAfter.Sub(m.Now()) > RenewBefore && sameIPs(cur.Leaf.IPAddresses, ips) {
		return nil
	}
	if v, key, ok := m.read(ctx, keySelf); ok && !force {
		var cv certValue
		if json.Unmarshal([]byte(v), &cv) == nil {
			if pair, err := pairOf([]byte(cv.Cert), key); err == nil && pair.Leaf.NotAfter.Sub(m.Now()) > RenewBefore &&
				pair.Leaf.CheckSignatureFrom(caPair.Leaf) == nil && sameIPs(pair.Leaf.IPAddresses, ips) {
				m.self.Store(pair)
				return nil
			}
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	cn := name
	if cn == "" {
		cn = "ananas"
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: cn, Organization: []string{"anaNAS"}},
		NotBefore:    m.Now().Add(-time.Hour),
		NotAfter:     m.Now().Add(397 * 24 * time.Hour), // what browsers accept at most
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caPair.Leaf, &key.PublicKey, caPair.PrivateKey)
	if err != nil {
		return err
	}
	chain := pemOf(der) + pemOf(caPair.Leaf.Raw)
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	if err := m.write(ctx, keySelf, certValue{Cert: chain}, keyDER, true); err != nil {
		return err
	}
	pair, err := pairOf([]byte(chain), keyDER)
	if err != nil {
		return err
	}
	m.self.Store(pair)
	m.Logger.Info("issued the self-signed interface certificate", "names", dnsNames, "not_after", tmpl.NotAfter)
	return nil
}

// newCA creates the interface CA. Its name constraints keep it from vouching for any other site, so a user
// who installs it on a phone trusts this NAS only, even if the container is ever taken over.
func (m *Manager) newCA(ctx context.Context, dnsNames []string) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tag := make([]byte, 3)
	_, _ = rand.Read(tag)
	tmpl := &x509.Certificate{
		SerialNumber: serial(),
		// The tag tells two installations apart in a phone's list of profiles.
		Subject:                     pkix.Name{CommonName: "anaNAS interface CA " + hex.EncodeToString(tag), Organization: []string{"anaNAS"}},
		NotBefore:                   m.Now().Add(-time.Hour),
		NotAfter:                    m.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid:       true,
		IsCA:                        true,
		MaxPathLenZero:              true,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         dnsNames,
		PermittedIPRanges:           privateRanges(),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	if err := m.write(ctx, keyCA, caValue{Cert: pemOf(der), Names: dnsNames}, keyDER, true); err != nil {
		return nil, err
	}
	return pairOf([]byte(pemOf(der)), keyDER)
}

// dnsNames are the DNS names of the self-signed certificate: the interface name, localhost, the container's
// host name and the names of api.yaml, sorted.
func (m *Manager) dnsNames(name string) []string {
	names := []string{"localhost"}
	if name != "" {
		names = append(names, name)
	}
	if host, err := os.Hostname(); err == nil && ValidName(strings.ToLower(host)) && host != "" {
		names = append(names, strings.ToLower(host))
	}
	for _, n := range m.Extra {
		if net.ParseIP(n) == nil && ValidName(strings.ToLower(n)) && n != "" {
			names = append(names, strings.ToLower(n))
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// addresses are the loopback and the container's private addresses, plus those of api.yaml: only what the CA's
// constraints permit.
func (m *Manager) addresses() []net.IP {
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.IsPrivate() {
				ips = append(ips, ipn.IP)
			}
		}
	}
	for _, n := range m.Extra {
		if ip := net.ParseIP(n); ip != nil && (ip.IsPrivate() || ip.IsLoopback()) {
			ips = append(ips, ip)
		}
	}
	return ips
}

func privateRanges() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.10.0/16", "127.0.0.0/8", "fc00::/7", "::1/128"} {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}

// ---- file ----

func (m *Manager) loadFile() error {
	pair, err := tls.LoadX509KeyPair(m.CertFile, m.KeyFile)
	if err != nil {
		return fmt.Errorf("server certificate: %w", err)
	}
	if pair.Leaf == nil {
		if pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0]); err != nil {
			return err
		}
	}
	if st, err := os.Stat(m.CertFile); err == nil {
		m.fileMod = st.ModTime()
	}
	m.self.Store(&pair)
	return nil
}

// ---- storage ----

type secretPart struct {
	Token      string `json:"token,omitempty"`       // of the DNS API
	AccountKey []byte `json:"account_key,omitempty"` // PKCS#8 of the ACME account
}

func (m *Manager) config(ctx context.Context) Config {
	cfg := Config{Mode: ModeSelfSigned}
	m.readJSON(ctx, keyConfig, &cfg)
	if m.CertFile != "" {
		cfg.Mode = ModeFile
	}
	return cfg
}

func (m *Manager) secret(ctx context.Context) secretPart {
	var sp secretPart
	if _, raw, ok := m.read(ctx, keyConfig); ok && raw != nil {
		_ = json.Unmarshal(raw, &sp)
	}
	return sp
}

// read returns the value and the opened secret of a key.
func (m *Manager) read(ctx context.Context, key string) (string, []byte, bool) {
	var v string
	var sealed []byte
	if err := m.DB.QueryRowContext(ctx, `SELECT value, secret FROM system_kv WHERE key = ?`, key).Scan(&v, &sealed); err != nil {
		return "", nil, false
	}
	if sealed == nil {
		return v, nil, true
	}
	plain, err := m.Box.Open(sealed, key)
	if err != nil {
		m.Logger.Error("a sealed certificate entry cannot be opened", "key", key, "err", err)
		return v, nil, true
	}
	return v, plain, true
}

func (m *Manager) readJSON(ctx context.Context, key string, v any) bool {
	raw, _, ok := m.read(ctx, key)
	return ok && json.Unmarshal([]byte(raw), v) == nil
}

// write stores a value; withSecret replaces the secret too (nil clears it), otherwise the stored one is kept.
func (m *Manager) write(ctx context.Context, key string, v any, secret []byte, withSecret bool) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if !withSecret {
		_, err = m.DB.ExecContext(ctx, `INSERT INTO system_kv (key, value) VALUES (?, ?)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, string(raw))
		return err
	}
	var sealed []byte
	if secret != nil {
		sealed = m.Box.Seal(secret, key)
	}
	_, err = m.DB.ExecContext(ctx, `INSERT INTO system_kv (key, value, secret) VALUES (?, ?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value, secret = excluded.secret`, key, string(raw), sealed)
	return err
}

// ---- helpers ----

func pairOf(chainPEM, keyDER []byte) (*tls.Certificate, error) {
	if len(keyDER) == 0 {
		return nil, errors.New("no key")
	}
	pair, err := tls.X509KeyPair(chainPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		return nil, err
	}
	if pair.Leaf == nil {
		if pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0]); err != nil {
			return nil, err
		}
	}
	return &pair, nil
}

func pemOf(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n
}

func ipStrings(ips []net.IP) []string {
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		out = append(out, ip.String())
	}
	return out
}

func (m *Manager) event(ctx context.Context, severity, typ, actor, message string, data any) {
	if m.Events != nil {
		_ = m.Events.Add(context.WithoutCancel(ctx), severity, typ, actor,
			eventlog.Object{Type: "certificate", ID: "interface"}, message, data)
	}
}

// sameIPs reports whether a certificate lists the addresses wanted now (a container that changed its address
// gets a new certificate).
func sameIPs(have, want []net.IP) bool {
	a, b := ipStrings(have), ipStrings(want)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}
