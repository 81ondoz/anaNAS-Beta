// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestCBORRefusesMalformedInput(t *testing.T) {
	deep := bytes.Repeat([]byte{0x81}, 20) // arrays nested 20 deep
	for name, in := range map[string][]byte{
		"empty":            {},
		"indefinite map":   {0xbf, 0xff},
		"indefinite bytes": {0x5f, 0x41, 0x00, 0xff},
		"tag":              {0xc1, 0x00},
		"float":            {0xfb, 0, 0, 0, 0, 0, 0, 0, 0},
		"long string":      {0x5a, 0xff, 0xff, 0xff, 0xff, 0x00},
		"huge array":       {0x9b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		"huge int":         {0x1b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		"truncated head":   {0x19, 0x01},
		"array key":        {0xa1, 0x80, 0x00},
		"duplicate key":    {0xa2, 0x01, 0x00, 0x01, 0x00},
		"deep":             append(deep, 0x00),
	} {
		if _, err := (&cborDecoder{b: in}).item(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	v, err := (&cborDecoder{b: []byte{0xa2, 0x01, 0x02, 0x20, 0x43, 1, 2, 3}}).item()
	m, _ := v.(map[any]any)
	if err != nil || m[int64(1)] != int64(2) || !bytes.Equal(m[int64(-1)].([]byte), []byte{1, 2, 3}) {
		t.Fatalf("decoded %v %v", v, err)
	}
}

func TestCOSEKeysRefused(t *testing.T) {
	for name, m := range map[string]map[any]any{
		"no alg":        {int64(1): int64(2)},
		"ES256 short":   {int64(1): int64(2), int64(3): int64(-7), int64(-1): int64(1), int64(-2): make([]byte, 31), int64(-3): make([]byte, 32)},
		"off curve":     {int64(1): int64(2), int64(3): int64(-7), int64(-1): int64(1), int64(-2): make([]byte, 32), int64(-3): bytes.Repeat([]byte{1}, 32)},
		"P-384 crv":     {int64(1): int64(2), int64(3): int64(-7), int64(-1): int64(2), int64(-2): make([]byte, 32), int64(-3): make([]byte, 32)},
		"RSA 1024":      {int64(1): int64(3), int64(3): int64(-257), int64(-1): make([]byte, 128), int64(-2): []byte{1, 0, 1}},
		"RSA even e":    {int64(1): int64(3), int64(3): int64(-257), int64(-1): make([]byte, 256), int64(-2): []byte{2}},
		"Ed448":         {int64(1): int64(1), int64(3): int64(-8), int64(-1): int64(7), int64(-2): make([]byte, 57)},
		"mixed kty/alg": {int64(1): int64(1), int64(3): int64(-7), int64(-1): int64(6), int64(-2): make([]byte, 32)},
	} {
		if _, _, err := coseKey(m); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestAssertionAlgorithms signs an assertion with each algorithm and checks the counter rule.
func TestAssertionAlgorithms(t *testing.T) {
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	_, ed, _ := ed25519.GenerateKey(rand.Reader)
	rs, _ := rsa.GenerateKey(rand.Reader, 2048)
	challenge := []byte("challenge-bytes-0123456789abcdef")
	cd, _ := json.Marshal(map[string]any{"type": "webauthn.get", "challenge": base64.RawURLEncoding.EncodeToString(challenge),
		"origin": "https://nas.test"})
	h := sha256.Sum256([]byte("nas.test"))
	ad := append(h[:], flagUP|flagUV, 0, 0, 0, 5)
	sum := sha256.Sum256(cd)
	signed := append(bytes.Clone(ad), sum[:]...)
	digest := sha256.Sum256(signed)
	ecSig, _ := ecdsa.SignASN1(rand.Reader, ec, digest[:])
	rsSig, _ := rsa.SignPKCS1v15(rand.Reader, rs, crypto.SHA256, digest[:])
	for name, c := range map[string]struct {
		pub crypto.PublicKey
		alg int
		sig []byte
	}{
		"ES256": {&ec.PublicKey, algES256, ecSig},
		"EdDSA": {ed.Public(), algEdDSA, ed25519.Sign(ed, signed)},
		"RS256": {&rs.PublicKey, algRS256, rsSig},
	} {
		der, _ := x509.MarshalPKIXPublicKey(c.pub)
		if n, err := verifyAssertion("nas.test", "https://nas.test", challenge, cd, ad, c.sig, der, c.alg, 4); err != nil || n != 5 {
			t.Errorf("%s: %d %v", name, n, err)
		}
		if _, err := verifyAssertion("nas.test", "https://nas.test", challenge, cd, ad, c.sig, der, c.alg, 5); err == nil {
			t.Errorf("%s: a counter that did not grow was accepted", name)
		}
		if _, err := verifyAssertion("nas.test", "https://nas.test", challenge, cd, ad, c.sig, der, algES256+algEdDSA, 0); err == nil {
			t.Errorf("%s: a wrong algorithm was accepted", name)
		}
		bad := bytes.Clone(c.sig)
		bad[len(bad)-1] ^= 1
		if _, err := verifyAssertion("nas.test", "https://nas.test", challenge, cd, ad, bad, der, c.alg, 0); err == nil {
			t.Errorf("%s: a changed signature was accepted", name)
		}
	}
	// The approval signature also takes ASN.1.
	msg := ApprovalMessage("id", true)
	d := sha256.Sum256(msg)
	asn, _ := ecdsa.SignASN1(rand.Reader, ec, d[:])
	if !verifyP256(&ec.PublicKey, msg, asn) || verifyP256(&ec.PublicKey, ApprovalMessage("id", false), asn) {
		t.Fatal("approval signature")
	}
}
