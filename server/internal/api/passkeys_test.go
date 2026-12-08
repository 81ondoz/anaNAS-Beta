// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/certs/acmetest"
)

const rpName = "nas.test"

var b64u = base64.RawURLEncoding

// ---- a minimal CBOR encoder for the fake authenticator ----

type kv struct {
	k any
	v any
}

func cbor(v any) []byte {
	head := func(major byte, n uint64) []byte {
		switch {
		case n < 24:
			return []byte{major<<5 | byte(n)}
		case n < 256:
			return []byte{major<<5 | 24, byte(n)}
		default:
			b := []byte{major<<5 | 25, 0, 0}
			binary.BigEndian.PutUint16(b[1:], uint16(n))
			return b
		}
	}
	switch x := v.(type) {
	case int:
		if x < 0 {
			return head(1, uint64(-1-x))
		}
		return head(0, uint64(x))
	case string:
		return append(head(3, uint64(len(x))), x...)
	case []byte:
		return append(head(2, uint64(len(x))), x...)
	case []kv:
		out := head(5, uint64(len(x)))
		for _, p := range x {
			out = append(append(out, cbor(p.k)...), cbor(p.v)...)
		}
		return out
	}
	panic(fmt.Sprintf("cbor %T", v))
}

// authenticator is a fake platform authenticator with one ES256 passkey.
type authenticator struct {
	key   *ecdsa.PrivateKey
	id    []byte
	count uint32
}

func newAuthenticator() *authenticator {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return &authenticator{key: k, id: id}
}

func authData(rp string, flags byte, count uint32, cred []byte) []byte {
	h := sha256.Sum256([]byte(rp))
	out := append(h[:], flags, 0, 0, 0, 0)
	binary.BigEndian.PutUint32(out[33:], count)
	return append(out, cred...)
}

func clientJSON(typ, challenge, origin string) []byte {
	raw, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": origin, "crossOrigin": false})
	return raw
}

// create answers navigator.credentials.create.
func (a *authenticator) create(challenge, origin, rp string, flags byte) map[string]any {
	x, y := make([]byte, 32), make([]byte, 32)
	a.key.X.FillBytes(x)
	a.key.Y.FillBytes(y)
	cose := cbor([]kv{{1, 2}, {3, -7}, {-1, 1}, {-2, x}, {-3, y}})
	cred := append(make([]byte, 16), byte(len(a.id)>>8), byte(len(a.id)))
	cred = append(append(cred, a.id...), cose...)
	att := cbor([]kv{{"fmt", "none"}, {"attStmt", []kv{}}, {"authData", authData(rp, flags, 0, cred)}})
	return map[string]any{"name": "Laptop", "client_data_json": b64u.EncodeToString(clientJSON("webauthn.create", challenge, origin)),
		"attestation_object": b64u.EncodeToString(att)}
}

// get answers navigator.credentials.get.
func (a *authenticator) get(challenge, origin, rp string, flags byte) map[string]any {
	a.count++
	ad := authData(rp, flags, a.count, nil)
	cd := clientJSON("webauthn.get", challenge, origin)
	sum := sha256.Sum256(cd)
	digest := sha256.Sum256(append(append([]byte{}, ad...), sum[:]...))
	sig, _ := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	return map[string]any{"credential_id": b64u.EncodeToString(a.id), "client_data_json": b64u.EncodeToString(cd),
		"authenticator_data": b64u.EncodeToString(ad), "signature": b64u.EncodeToString(sig)}
}

// adminOn signs the administrator in from a browser that reaches the interface by host (its cookie jar keeps
// cookies per host, as a browser does).
func (e *env) adminOn(host string) *client {
	e.t.Helper()
	e.clock.Advance(31 * time.Second)
	c := e.newClient()
	c.host = host
	code, _ := auth.TOTPCode(e.secret, e.clock.Now())
	var s struct {
		CSRF string `json:"csrf_token"`
	}
	c.expect(200, c.do("POST", "/api/v1/auth/login",
		map[string]string{"username": "admin", "password": password, "code": code})).into(e.t, &s)
	c.csrf = s.CSRF
	return c
}

func setName(t *testing.T, c *client) {
	t.Helper()
	c.expect(200, c.do("PUT", "/api/v1/network/certificate", map[string]string{"mode": "self_signed", "name": rpName}))
}

func challengeOf(t *testing.T, r reply) string {
	t.Helper()
	var o struct {
		Challenge string `json:"challenge"`
	}
	r.into(t, &o)
	return o.Challenge
}

const (
	upuvat = 0x45
	upuv   = 0x05
)

func TestPasskeys(t *testing.T) {
	e := newEnv(t, nil)
	admin := e.admin()         // by address
	named := e.adminOn(rpName) // by the interface name
	origin := "https://" + rpName

	// No interface name, or reached by address: no passkeys.
	if r := named.do("POST", "/api/v1/me/passkeys/options", nil); r.status != 409 || r.code() != "passkeys_unavailable" {
		t.Fatalf("without a name: %d %s", r.status, r.body)
	}
	setName(t, admin)
	if r := admin.do("POST", "/api/v1/me/passkeys/options", nil); r.status != 409 {
		t.Fatalf("by address: %d %s", r.status, r.body)
	}

	// Registration.
	var opt struct {
		Challenge string `json:"challenge"`
		RP        struct {
			ID string `json:"id"`
		} `json:"rp"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Exclude []string `json:"exclude"`
	}
	named.expect(200, named.do("POST", "/api/v1/me/passkeys/options", nil)).into(t, &opt)
	if opt.RP.ID != rpName || opt.User.ID == "" || len(opt.Exclude) != 0 {
		t.Fatalf("options %+v", opt)
	}
	a := newAuthenticator()
	named.expect(201, named.do("POST", "/api/v1/me/passkeys", a.create(opt.Challenge, origin, rpName, upuvat)))
	// The same challenge again: spent.
	if r := named.do("POST", "/api/v1/me/passkeys", a.create(opt.Challenge, origin, rpName, upuvat)); r.status != 400 {
		t.Fatalf("replayed registration: %d %s", r.status, r.body)
	}
	// The same credential again: refused, and it is now excluded.
	named.expect(200, named.do("POST", "/api/v1/me/passkeys/options", nil)).into(t, &opt)
	if len(opt.Exclude) != 1 || opt.Exclude[0] != b64u.EncodeToString(a.id) {
		t.Fatalf("exclude %v", opt.Exclude)
	}
	if r := named.do("POST", "/api/v1/me/passkeys", a.create(opt.Challenge, origin, rpName, upuvat)); r.code() != "passkey_exists" {
		t.Fatalf("duplicate: %d %s", r.status, r.body)
	}

	// Malicious or wrong registrations.
	for name, body := range map[string]func(ch string) map[string]any{
		"other origin": func(ch string) map[string]any {
			return newAuthenticator().create(ch, "https://evil.test", rpName, upuvat)
		},
		"other rp": func(ch string) map[string]any { return newAuthenticator().create(ch, origin, "evil.test", upuvat) },
		"no uv":    func(ch string) map[string]any { return newAuthenticator().create(ch, origin, rpName, 0x41) },
		"no cred":  func(ch string) map[string]any { return newAuthenticator().create(ch, origin, rpName, upuv) },
		"garbage": func(ch string) map[string]any {
			b := newAuthenticator().create(ch, origin, rpName, upuvat)
			b["attestation_object"] = b64u.EncodeToString([]byte{0xbf, 0xff, 0x9f, 0x5b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
			return b
		},
		"bad name": func(ch string) map[string]any {
			b := newAuthenticator().create(ch, origin, rpName, upuvat)
			b["name"] = "a\x00b"
			return b
		},
	} {
		named.expect(200, named.do("POST", "/api/v1/me/passkeys/options", nil)).into(t, &opt)
		if r := named.do("POST", "/api/v1/me/passkeys", body(opt.Challenge)); r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	if r := named.do("POST", "/api/v1/me/passkeys", map[string]string{"name": "x", "client_data_json": "!!", "attestation_object": ""}); r.status != 400 {
		t.Fatalf("not base64url: %d %s", r.status, r.body)
	}

	// Sign-in with the passkey, no password.
	browser := e.newClient()
	browser.host = rpName
	login := func(body map[string]any) reply { return browser.do("POST", "/api/v1/auth/passkey/login", body) }
	ch := challengeOf(t, browser.expect(200, browser.do("POST", "/api/v1/auth/passkey/options", nil)))
	good := a.get(ch, origin, rpName, upuv)
	var sess struct {
		User struct {
			Username string `json:"username"`
		} `json:"user"`
	}
	browser.expect(200, login(good)).into(t, &sess)
	if sess.User.Username != "admin" {
		t.Fatalf("signed in as %q", sess.User.Username)
	}
	browser.expect(200, browser.do("GET", "/api/v1/auth/session", nil))
	if e.countEvents("auth.login") < 2 {
		t.Fatal("no auth.login event")
	}
	// Replay: the challenge is spent.
	if r := login(good); r.status != 401 {
		t.Fatalf("replay: %d %s", r.status, r.body)
	}

	// Each refused assertion; the bad signatures on the known passkey count towards the lockout.
	bad := map[string]func(ch string) map[string]any{
		"counter back": func(ch string) map[string]any { a.count = 0; return a.get(ch, origin, rpName, upuv) },
		"other origin": func(ch string) map[string]any { return a.get(ch, "https://evil.test", rpName, upuv) },
		"no uv":        func(ch string) map[string]any { return a.get(ch, origin, rpName, 0x01) },
		"forged": func(ch string) map[string]any {
			b := newAuthenticator().get(ch, origin, rpName, upuv)
			b["credential_id"] = b64u.EncodeToString(a.id)
			return b
		},
	}
	for name, body := range bad {
		ch := challengeOf(t, browser.expect(200, browser.do("POST", "/api/v1/auth/passkey/options", nil)))
		if r := login(body(ch)); r.status != 401 {
			t.Fatalf("%s: %d %s", name, r.status, r.body)
		}
	}
	a.count = 10
	ch = challengeOf(t, browser.expect(200, browser.do("POST", "/api/v1/auth/passkey/options", nil)))
	unknown := newAuthenticator().get(ch, origin, rpName, upuv)
	if r := login(unknown); r.status != 401 {
		t.Fatalf("unknown credential: %d %s", r.status, r.body)
	}
	// The fifth failure locks the account, even for the right passkey.
	ch = challengeOf(t, browser.expect(200, browser.do("POST", "/api/v1/auth/passkey/options", nil)))
	forged := bad["forged"](ch)
	if r := login(forged); r.status != 429 || r.code() != "account_locked" {
		t.Fatalf("lockout: %d %s", r.status, r.body)
	}
	ch = challengeOf(t, browser.expect(200, browser.do("POST", "/api/v1/auth/passkey/options", nil)))
	if r := login(a.get(ch, origin, rpName, upuv)); r.status != 429 {
		t.Fatalf("locked account signed in: %d %s", r.status, r.body)
	}
	e.clock.Advance(16 * time.Minute)

	// List and remove (with a fresh confirmation).
	admin = e.admin()
	var list struct {
		Passkeys []struct {
			ID         int64   `json:"id"`
			LastUsedAt *string `json:"last_used_at"`
		} `json:"passkeys"`
		RPID string `json:"rp_id"`
	}
	admin.expect(200, admin.do("GET", "/api/v1/me/passkeys", nil)).into(t, &list)
	if len(list.Passkeys) != 1 || list.Passkeys[0].LastUsedAt == nil || list.RPID != rpName {
		t.Fatalf("list %+v", list)
	}
	e.clock.Advance(6 * time.Minute)
	id := fmt.Sprint(list.Passkeys[0].ID)
	if r := admin.do("DELETE", "/api/v1/me/passkeys/"+id, nil); r.status != 403 || r.code() != "confirmation_required" {
		t.Fatalf("delete without confirmation: %d %s", r.status, r.body)
	}
	code, _ := auth.TOTPCode(e.secret, e.clock.Now())
	admin.expect(200, admin.do("POST", "/api/v1/auth/confirm", map[string]string{"password": "", "code": code}))
	admin.expect(204, admin.do("DELETE", "/api/v1/me/passkeys/"+id, nil))
	admin.expect(404, admin.do("DELETE", "/api/v1/me/passkeys/"+id, nil))
	ch = challengeOf(t, browser.expect(200, browser.do("POST", "/api/v1/auth/passkey/options", nil)))
	if r := login(a.get(ch, origin, rpName, upuv)); r.status != 401 {
		t.Fatalf("removed passkey signed in: %d %s", r.status, r.body)
	}
}

func TestSignInApprovalFromAPhone(t *testing.T) {
	e := newEnv(t, nil)
	phoneSession := e.admin()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	enrol := func(code string) reply {
		return phoneSession.do("POST", "/api/v1/me/devices", map[string]string{"name": "Phone", "public_key": b64u.EncodeToString(spki), "code": code})
	}
	if r := enrol("000000"); r.status != 401 {
		t.Fatalf("wrong code: %d %s", r.status, r.body)
	}
	e.clock.Advance(31 * time.Second)
	code, _ := auth.TOTPCode(e.secret, e.clock.Now())
	var dev struct {
		ID int64 `json:"id"`
	}
	phoneSession.expect(201, enrol(code)).into(t, &dev)
	other, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	bad, _ := x509.MarshalPKIXPublicKey(&other.PublicKey)
	e.clock.Advance(31 * time.Second)
	code, _ = auth.TOTPCode(e.secret, e.clock.Now())
	if r := phoneSession.do("POST", "/api/v1/me/devices", map[string]string{"name": "P384", "public_key": b64u.EncodeToString(bad), "code": code}); r.status != 400 {
		t.Fatalf("P-384 key: %d %s", r.status, r.body)
	}

	// The phone signs with WebCrypto's r||s.
	sign := func(id string, approve bool, k *ecdsa.PrivateKey) string {
		sum := sha256.Sum256(auth.ApprovalMessage(id, approve))
		r, s, _ := ecdsa.Sign(rand.Reader, k, sum[:])
		raw := make([]byte, 64)
		r.FillBytes(raw[:32])
		s.FillBytes(raw[32:])
		return b64u.EncodeToString(raw)
	}
	phone := e.newClient() // no session: the key proves the phone
	decide := func(id string, approve bool, sig string) reply {
		return phone.do("POST", "/api/v1/auth/approvals/"+id, map[string]any{"device_id": dev.ID, "approve": approve, "signature": sig})
	}
	browser := e.newClient()
	start := func() string {
		var a struct {
			ID    string `json:"id"`
			State string `json:"state"`
		}
		browser.expect(201, browser.do("POST", "/api/v1/auth/approvals", nil)).into(t, &a)
		if a.State != "pending" {
			t.Fatalf("state %s", a.State)
		}
		return a.ID
	}
	state := func(id string) string {
		var a struct {
			State string `json:"state"`
		}
		phone.expect(200, phone.do("GET", "/api/v1/auth/approvals/"+id, nil)).into(t, &a)
		return a.State
	}
	login := func(pw, approval string) reply {
		return browser.do("POST", "/api/v1/auth/login", map[string]string{"username": "admin", "password": pw, "code": "", "approval": approval})
	}

	id := start()
	if r := login(password, id); r.status != 401 {
		t.Fatalf("pending approval signed in: %d %s", r.status, r.body)
	}
	id = start()
	if r := decide(id, true, sign("another-id", true, key)); r.status != 401 {
		t.Fatalf("signature of another approval: %d %s", r.status, r.body)
	}
	if r := decide(id, true, sign(id, false, key)); r.status != 401 {
		t.Fatalf("a deny signature approved: %d %s", r.status, r.body)
	}
	stranger, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if r := decide(id, true, sign(id, true, stranger)); r.status != 401 {
		t.Fatalf("another key: %d %s", r.status, r.body)
	}
	phone.expect(204, decide(id, true, sign(id, true, key)))
	if s := state(id); s != "approved" {
		t.Fatalf("state %s", s)
	}
	if r := decide(id, false, sign(id, false, key)); r.status != 409 {
		t.Fatalf("decided twice: %d %s", r.status, r.body)
	}
	browser.expect(200, login(password, id))
	if r := login(password, id); r.status != 401 {
		t.Fatalf("approval used twice: %d %s", r.status, r.body)
	}
	// A wrong password spends the approval.
	id = start()
	phone.expect(204, decide(id, true, sign(id, true, key)))
	if r := login("wrong password!", id); r.status != 401 {
		t.Fatalf("wrong password: %d %s", r.status, r.body)
	}
	if r := login(password, id); r.status != 401 {
		t.Fatalf("approval survived a wrong password: %d %s", r.status, r.body)
	}
	// Denied.
	id = start()
	phone.expect(204, decide(id, false, sign(id, false, key)))
	if s := state(id); s != "denied" {
		t.Fatalf("state %s", s)
	}
	if r := login(password, id); r.status != 401 {
		t.Fatalf("denied approval signed in: %d %s", r.status, r.body)
	}
	// Expired.
	id = start()
	e.clock.Advance(3 * time.Minute)
	if s := state(id); s != "expired" {
		t.Fatalf("state %s", s)
	}
	if r := decide(id, true, sign(id, true, key)); r.status != 409 {
		t.Fatalf("expired approval decided: %d %s", r.status, r.body)
	}
	if s := state("no-such-id"); s != "expired" {
		t.Fatalf("unknown id: %s", s)
	}

	// Turning the second factor off removes the phones.
	e.clock.Advance(31 * time.Second)
	c := e.admin()
	e.clock.Advance(31 * time.Second)
	code, _ = auth.TOTPCode(e.secret, e.clock.Now())
	c.expect(204, c.do("POST", "/api/v1/me/totp/disable", map[string]string{"password": password, "code": code}))
	var devs struct {
		Devices []any `json:"devices"`
	}
	c.expect(200, c.do("GET", "/api/v1/me/devices", nil)).into(t, &devs)
	if len(devs.Devices) != 0 {
		t.Fatalf("devices left: %v", devs.Devices)
	}
	id = start()
	if r := decide(id, true, sign(id, true, key)); r.status != 401 {
		t.Fatalf("removed phone approved: %d %s", r.status, r.body)
	}
}

func TestInterfaceCertificate(t *testing.T) {
	e := newEnv(t, nil)
	admin := e.admin()
	var st struct {
		Mode     string   `json:"mode"`
		Name     string   `json:"name"`
		Names    []string `json:"names"`
		Issuer   string   `json:"issuer"`
		HasToken bool     `json:"has_token"`
		State    struct {
			Issuing bool   `json:"issuing"`
			Error   string `json:"error"`
		} `json:"acme_state"`
	}
	admin.expect(200, admin.do("GET", "/api/v1/network/certificate", nil)).into(t, &st)
	if st.Mode != "self_signed" || st.Name != "" || !strings.HasPrefix(st.Issuer, "anaNAS interface CA") {
		t.Fatalf("default %+v", st)
	}
	for _, body := range []map[string]any{
		{"mode": "self_signed", "name": "192.168.10.10"},
		{"mode": "self_signed", "name": "Bad_Name"},
		{"mode": "file", "name": "nas.test"},
		{"mode": "acme", "name": "nas.example.com", "acme": map[string]any{"provider": "acme-dns"}, "token": "t", "accept_terms": true},
		{"mode": "acme", "name": "nas.example.com", "acme": map[string]any{"provider": "cloudflare", "zone_id": "z"}, "token": "t"},
		{"mode": "nope", "name": ""},
	} {
		if r := admin.do("PUT", "/api/v1/network/certificate", body); r.status != 400 {
			t.Errorf("%v: %d %s", body, r.status, r.body)
		}
	}
	setName(t, admin)
	admin.expect(200, admin.do("GET", "/api/v1/network/certificate", nil)).into(t, &st)
	if st.Name != rpName || !strings.Contains(strings.Join(st.Names, " "), rpName) {
		t.Fatalf("after the name: %+v", st)
	}

	// Every user may download the CA; it verifies the certificate now served for the name.
	viewer := e.viewer()
	if r := viewer.do("GET", "/api/v1/network/certificate", nil); r.status != 403 {
		t.Fatalf("viewer read the certificate settings: %d", r.status)
	}
	r := viewer.expect(200, viewer.do("GET", "/api/v1/network/certificate/ca", nil))
	block, _ := pem.Decode(r.body)
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	served, _ := e.certs.GetCertificate(&tls.ClientHelloInfo{ServerName: rpName})
	if _, err := served.Leaf.Verify(x509.VerifyOptions{DNSName: rpName, Roots: pool}); err != nil {
		t.Fatalf("served certificate: %v", err)
	}

	// ACME through the stand-in CA and acme-dns.
	acmeCA := acmetest.Start(t)
	acmeCA.CNAME["_acme-challenge.nas.example.com"] = "sub-1"
	e.certs.HTTP, e.certs.LookupTXT = acmeCA.Client(), acmeCA.LookupTXT
	body := map[string]any{"mode": "acme", "name": "nas.example.com", "accept_terms": true, "token": acmeCA.Key,
		"acme": map[string]any{"directory": acmeCA.URL, "provider": "acme-dns", "api_url": acmeCA.DNSAPI,
			"username": acmeCA.User, "subdomain": "sub-1"}}
	r = admin.expect(202, admin.do("PUT", "/api/v1/network/certificate", body))
	if strings.Contains(string(r.body), acmeCA.Key) {
		t.Fatal("the token came back")
	}
	deadline := time.Now().Add(20 * time.Second)
	for e.certs.Issuing() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	admin.expect(200, admin.do("GET", "/api/v1/network/certificate", nil)).into(t, &st)
	if st.Mode != "acme" || st.Issuer != "acmetest root" || !st.HasToken || st.State.Error != "" || st.State.Issuing {
		t.Fatalf("after ACME: %+v", st)
	}
	if e.countEvents("network.certificate.issued") != 1 {
		t.Fatal("no network.certificate.issued event")
	}
	// The stored token goes only to the DNS account it was given for: a change of provider, API URL or
	// account needs the token again, so nobody sends it to a host of their own without knowing it.
	acmeOf := func(change map[string]any) map[string]any {
		a := map[string]any{"directory": acmeCA.URL, "provider": "acme-dns", "api_url": acmeCA.DNSAPI,
			"username": acmeCA.User, "subdomain": "sub-1"}
		for k, v := range change {
			a[k] = v
		}
		return map[string]any{"mode": "acme", "name": "nas.example.com", "accept_terms": true, "acme": a}
	}
	for _, change := range []map[string]any{
		{"api_url": "https://attacker.example/"}, {"subdomain": "sub-2"}, {"username": "someone-else"},
		{"provider": "cloudflare", "zone_id": "z1"}, {"api_url": acmeCA.DNSAPI + "/x"},
	} {
		if r := admin.do("PUT", "/api/v1/network/certificate", acmeOf(change)); r.status != 400 ||
			!strings.Contains(string(r.body), "required again") {
			t.Errorf("%v without the token: %d %s", change, r.status, r.body)
		}
	}
	if e.certs.Issuing() {
		t.Fatal("a refused change started an issuance")
	}
	admin.expect(202, admin.do("PUT", "/api/v1/network/certificate", acmeOf(nil))) // the same account keeps it
	deadline = time.Now().Add(20 * time.Second)
	for e.certs.Issuing() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	admin.expect(200, admin.do("GET", "/api/v1/network/certificate", nil)).into(t, &st)
	if !st.HasToken || st.State.Error != "" {
		t.Fatalf("same account: %+v", st)
	}

	// A renewal that fails is reported and notifies (default rule of migration 00012).
	acmeCA.Fail = true
	admin.expect(202, admin.do("POST", "/api/v1/network/certificate/renew", nil))
	deadline = time.Now().Add(20 * time.Second)
	for e.certs.Issuing() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	admin.expect(200, admin.do("GET", "/api/v1/network/certificate", nil)).into(t, &st)
	if st.State.Error == "" || st.Issuer != "acmetest root" || e.countEvents("network.certificate.failed") != 1 {
		t.Fatalf("failed renewal: %+v", st)
	}
	if viewer.do("POST", "/api/v1/network/certificate/renew", nil).status != 403 {
		t.Fatal("viewer renewed")
	}

	// The name and the mode change only with a fresh confirmation.
	e.clock.Advance(6 * time.Minute)
	if r := admin.do("PUT", "/api/v1/network/certificate", map[string]string{"mode": "self_signed", "name": rpName}); r.status != 403 ||
		r.code() != "confirmation_required" {
		t.Fatalf("without confirmation: %d %s", r.status, r.body)
	}
	if r := admin.do("PUT", "/api/v1/network/certificate", acmeOf(map[string]any{"api_url": "https://attacker.example/"})); r.status != 403 {
		t.Fatalf("ACME without confirmation: %d %s", r.status, r.body)
	}
	code, _ := auth.TOTPCode(e.secret, e.clock.Now())
	admin.expect(200, admin.do("POST", "/api/v1/auth/confirm", map[string]string{"password": "", "code": code}))
	admin.expect(200, admin.do("PUT", "/api/v1/network/certificate", map[string]string{"mode": "self_signed", "name": rpName}))
}
