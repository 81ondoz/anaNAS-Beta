// SPDX-License-Identifier: AGPL-3.0-only

package auth

// A WebAuthn relying party of our own: registration with attestation "none" (the statement is not
// checked, so no authenticator is preferred) and assertions signed with ES256, EdDSA or RS256, over the CBOR
// subset that authenticator data and COSE keys use. The checks follow WebAuthn Level 2, sections 7.1 and 7.2.

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
)

// COSE algorithms accepted for passkeys.
const (
	algES256 = -7
	algEdDSA = -8
	algRS256 = -257
)

// PasskeyAlgs are the pubKeyCredParams the options offer, in order of preference.
var PasskeyAlgs = []int{algES256, algEdDSA, algRS256}

// Authenticator data flags.
const (
	flagUP = 0x01 // user present
	flagUV = 0x04 // user verified
	flagAT = 0x40 // attested credential data included
)

var errWebAuthn = errors.New("the passkey reply does not verify")

func waErr(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errWebAuthn, fmt.Sprintf(format, a...))
}

// ---- CBOR (RFC 8949), the subset WebAuthn uses ----

// cborDecoder reads definite-length items: integers, byte and text strings, arrays, maps, false, true and
// null. Tags, floats and indefinite lengths are refused; nesting and sizes are bounded by the input.
type cborDecoder struct {
	b     []byte
	depth int
}

func (d *cborDecoder) head() (major byte, arg uint64, err error) {
	if len(d.b) == 0 {
		return 0, 0, errors.New("cbor: truncated")
	}
	major, ai := d.b[0]>>5, d.b[0]&0x1f
	d.b = d.b[1:]
	switch {
	case ai < 24:
		return major, uint64(ai), nil
	case ai <= 27:
		n := 1 << (ai - 24)
		if len(d.b) < n {
			return 0, 0, errors.New("cbor: truncated")
		}
		for _, c := range d.b[:n] {
			arg = arg<<8 | uint64(c)
		}
		d.b = d.b[n:]
		return major, arg, nil
	}
	return 0, 0, errors.New("cbor: indefinite or reserved length")
}

func (d *cborDecoder) item() (any, error) {
	if d.depth > 8 {
		return nil, errors.New("cbor: nested too deep")
	}
	major, arg, err := d.head()
	if err != nil {
		return nil, err
	}
	switch major {
	case 0:
		if arg > 1<<62 {
			return nil, errors.New("cbor: integer too large")
		}
		return int64(arg), nil
	case 1:
		if arg > 1<<62 {
			return nil, errors.New("cbor: integer too large")
		}
		return -1 - int64(arg), nil
	case 2, 3:
		if arg > uint64(len(d.b)) {
			return nil, errors.New("cbor: truncated string")
		}
		s := d.b[:arg]
		d.b = d.b[arg:]
		if major == 3 {
			return string(s), nil
		}
		return bytes.Clone(s), nil
	case 4, 5:
		if arg > uint64(len(d.b)) { // every element takes at least one byte
			return nil, errors.New("cbor: truncated container")
		}
		d.depth++
		defer func() { d.depth-- }()
		if major == 4 {
			out := make([]any, 0, arg)
			for range arg {
				v, err := d.item()
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
			return out, nil
		}
		out := make(map[any]any, arg)
		for range arg {
			k, err := d.item()
			if err != nil {
				return nil, err
			}
			switch k.(type) {
			case int64, string:
			default:
				return nil, errors.New("cbor: map key is not an integer or a text")
			}
			if _, dup := out[k]; dup {
				return nil, errors.New("cbor: duplicate map key")
			}
			v, err := d.item()
			if err != nil {
				return nil, err
			}
			out[k] = v
		}
		return out, nil
	case 7:
		switch arg {
		case 20:
			return false, nil
		case 21:
			return true, nil
		case 22:
			return nil, nil
		}
	}
	return nil, fmt.Errorf("cbor: unsupported item (major type %d)", major)
}

// ---- COSE keys ----

// coseKey turns a COSE_Key map into a public key and its algorithm.
func coseKey(m map[any]any) (crypto.PublicKey, int, error) {
	kty, _ := m[int64(1)].(int64)
	alg, _ := m[int64(3)].(int64)
	switch {
	case kty == 2 && alg == algES256:
		crv, _ := m[int64(-1)].(int64)
		x, _ := m[int64(-2)].([]byte)
		y, _ := m[int64(-3)].([]byte)
		if crv != 1 || len(x) != 32 || len(y) != 32 {
			return nil, 0, errors.New("ES256 key is not P-256")
		}
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
		if err != nil {
			return nil, 0, errors.New("ES256 key is not on the curve")
		}
		return pub, algES256, nil
	case kty == 1 && alg == algEdDSA:
		crv, _ := m[int64(-1)].(int64)
		x, _ := m[int64(-2)].([]byte)
		if crv != 6 || len(x) != ed25519.PublicKeySize {
			return nil, 0, errors.New("EdDSA key is not Ed25519")
		}
		return ed25519.PublicKey(x), algEdDSA, nil
	case kty == 3 && alg == algRS256:
		n, _ := m[int64(-1)].([]byte)
		e, _ := m[int64(-2)].([]byte)
		if len(n) < 256 || len(n) > 512 || len(e) == 0 || len(e) > 4 {
			return nil, 0, errors.New("RS256 key must be 2048 to 4096 bits")
		}
		var exp int
		for _, c := range e {
			exp = exp<<8 | int(c)
		}
		if exp < 3 || exp%2 == 0 {
			return nil, 0, errors.New("RS256 exponent is not valid")
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exp}, algRS256, nil
	}
	return nil, 0, fmt.Errorf("unsupported key (kty %d, alg %d)", kty, alg)
}

func verifySig(pub crypto.PublicKey, alg int, data, sig []byte) bool {
	digest := sha256.Sum256(data)
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		return alg == algES256 && ecdsa.VerifyASN1(k, digest[:], sig)
	case ed25519.PublicKey:
		return alg == algEdDSA && ed25519.Verify(k, data, sig)
	case *rsa.PublicKey:
		return alg == algRS256 && rsa.VerifyPKCS1v15(k, crypto.SHA256, digest[:], sig) == nil
	}
	return false
}

// ---- ceremonies ----

// clientData is the part of CollectedClientData that is checked.
type clientData struct {
	Type        string `json:"type"`
	Challenge   string `json:"challenge"`
	Origin      string `json:"origin"`
	CrossOrigin bool   `json:"crossOrigin"`
}

func parseClientData(raw []byte) (clientData, error) {
	var cd clientData
	if len(raw) == 0 || len(raw) > 4096 || json.Unmarshal(raw, &cd) != nil {
		return cd, waErr("clientDataJSON is not readable")
	}
	return cd, nil
}

// checkClient compares the client data with the ceremony: its type, the challenge sent, the origin of the
// interface name, no cross-origin frame.
func checkClient(cd clientData, typ string, challenge []byte, origin string) error {
	want := base64.RawURLEncoding.EncodeToString(challenge)
	switch {
	case cd.Type != typ:
		return waErr("wrong ceremony type %q", cd.Type)
	case subtle.ConstantTimeCompare([]byte(cd.Challenge), []byte(want)) != 1:
		return waErr("the challenge does not match")
	case cd.Origin != origin:
		return waErr("the origin %q is not the interface", cd.Origin)
	case cd.CrossOrigin:
		return waErr("the ceremony ran in a cross-origin frame")
	}
	return nil
}

// authData is the parsed authenticator data.
type authData struct {
	rpIDHash  []byte
	flags     byte
	signCount uint32
	credID    []byte
	pub       crypto.PublicKey
	alg       int
}

func parseAuthData(b []byte, wantCred bool) (*authData, error) {
	if len(b) < 37 {
		return nil, waErr("authenticator data too short")
	}
	ad := &authData{rpIDHash: b[:32], flags: b[32], signCount: binary.BigEndian.Uint32(b[33:37])}
	if !wantCred {
		return ad, nil
	}
	rest := b[37:]
	if ad.flags&flagAT == 0 || len(rest) < 18 {
		return nil, waErr("no attested credential data")
	}
	n := int(binary.BigEndian.Uint16(rest[16:18]))
	rest = rest[18:]
	if n == 0 || n > 1023 || len(rest) < n {
		return nil, waErr("bad credential id length")
	}
	ad.credID, rest = bytes.Clone(rest[:n]), rest[n:]
	d := &cborDecoder{b: rest}
	v, err := d.item()
	if err != nil {
		return nil, waErr("credential key: %v", err)
	}
	m, ok := v.(map[any]any)
	if !ok {
		return nil, waErr("credential key is not a map")
	}
	if ad.pub, ad.alg, err = coseKey(m); err != nil {
		return nil, waErr("%v", err)
	}
	return ad, nil
}

// checkFlags requires the relying party, presence and verification (a passkey is a whole sign-in).
func (ad *authData) check(rpID string) error {
	sum := sha256.Sum256([]byte(rpID))
	switch {
	case subtle.ConstantTimeCompare(ad.rpIDHash, sum[:]) != 1:
		return waErr("the credential is for another relying party")
	case ad.flags&flagUP == 0:
		return waErr("the user was not present")
	case ad.flags&flagUV == 0:
		return waErr("the user was not verified (PIN or biometrics)")
	}
	return nil
}

// newCredential is a verified registration.
type newCredential struct {
	ID        []byte
	PublicKey []byte // PKIX DER
	Alg       int
	SignCount uint32
}

// verifyRegistration checks an attestation response (navigator.credentials.create).
func verifyRegistration(rpID, origin string, challenge, clientDataJSON, attestationObject []byte) (*newCredential, error) {
	cd, err := parseClientData(clientDataJSON)
	if err != nil {
		return nil, err
	}
	if err := checkClient(cd, "webauthn.create", challenge, origin); err != nil {
		return nil, err
	}
	if len(attestationObject) > 16<<10 {
		return nil, waErr("attestation object too large")
	}
	d := &cborDecoder{b: attestationObject}
	v, err := d.item()
	if err != nil || len(d.b) != 0 {
		return nil, waErr("attestation object is not one CBOR map")
	}
	m, ok := v.(map[any]any)
	if !ok {
		return nil, waErr("attestation object is not a map")
	}
	raw, ok := m["authData"].([]byte)
	if _, isText := m["fmt"].(string); !ok || !isText {
		return nil, waErr("attestation object without fmt or authData")
	}
	ad, err := parseAuthData(raw, true)
	if err != nil {
		return nil, err
	}
	if err := ad.check(rpID); err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKIXPublicKey(ad.pub)
	if err != nil {
		return nil, waErr("credential key: %v", err)
	}
	return &newCredential{ID: ad.credID, PublicKey: der, Alg: ad.alg, SignCount: ad.signCount}, nil
}

// verifyAssertion checks an assertion response (navigator.credentials.get) against a stored credential and
// returns the new signature counter.
func verifyAssertion(rpID, origin string, challenge, clientDataJSON, authenticatorData, signature, pubDER []byte,
	alg int, storedCount uint32) (uint32, error) {
	cd, err := parseClientData(clientDataJSON)
	if err != nil {
		return 0, err
	}
	if err := checkClient(cd, "webauthn.get", challenge, origin); err != nil {
		return 0, err
	}
	ad, err := parseAuthData(authenticatorData, false)
	if err != nil {
		return 0, err
	}
	if err := ad.check(rpID); err != nil {
		return 0, err
	}
	pub, err := x509.ParsePKIXPublicKey(pubDER)
	if err != nil {
		return 0, err
	}
	sum := sha256.Sum256(clientDataJSON)
	if !verifySig(pub, alg, append(bytes.Clone(authenticatorData), sum[:]...), signature) {
		return 0, waErr("bad signature")
	}
	// A counter that does not grow means a cloned authenticator; synced passkeys always send 0.
	if (ad.signCount != 0 || storedCount != 0) && ad.signCount <= storedCount {
		return 0, waErr("the signature counter went back (cloned authenticator?)")
	}
	return ad.signCount, nil
}
