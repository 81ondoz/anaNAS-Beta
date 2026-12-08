// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/eventlog"
)

// Passkeys and the sign-in approval from an enrolled phone.

// b64 is binary data in the JSON of the WebAuthn routes: base64url, padding optional.
type b64 []byte

func (b *b64) UnmarshalJSON(data []byte) error {
	s, err := strconv.Unquote(string(data))
	if err != nil {
		return err
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	if err != nil {
		return err
	}
	*b = raw
	return nil
}

func enc(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// relyingParty is the passkey relying party of a request: the interface name, when the browser reached the
// interface by it. By address there is none (WebAuthn refuses IP addresses).
func (s *server) relyingParty(w http.ResponseWriter, r *http.Request) (rpID, origin string, ok bool) {
	name := ""
	if s.Certs != nil {
		name = s.Certs.Name()
	}
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		host, port = r.Host, ""
	}
	if name == "" || !strings.EqualFold(host, name) {
		writeError(w, 409, "passkeys_unavailable",
			"Passkeys need the interface name: set it under Network → Certificate and open the interface by that name")
		return "", "", false
	}
	origin = "https://" + name
	if port != "" && port != "443" {
		origin += ":" + port
	}
	return name, origin, true
}

func (s *server) passkeyError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, auth.ErrPasskey):
		writeError(w, 400, "passkey_invalid", err.Error())
	case errors.Is(err, auth.ErrPasskeyExists):
		writeError(w, 409, "passkey_exists", err.Error())
	case errors.Is(err, auth.ErrDirectoryAccount):
		writeError(w, 409, "directory_account", "A domain user signs in with its domain password, not a passkey")
	case errors.Is(err, auth.ErrTooMany):
		writeError(w, 409, "too_many", err.Error())
	case errors.Is(err, auth.ErrBadName):
		writeError(w, 400, "invalid_params", err.Error())
	case errors.Is(err, auth.ErrNotFound):
		writeError(w, 404, "not_found", "Not found")
	case errors.Is(err, auth.ErrBusy):
		writeError(w, 429, "rate_limited", err.Error())
	default:
		s.totpError(w, r, err)
	}
}

// ---- sign-in with a passkey ----

func (s *server) passkeyLoginOptions(w http.ResponseWriter, r *http.Request) {
	rpID, _, ok := s.relyingParty(w, r)
	if !ok {
		return
	}
	ch, err := s.Auth.PasskeyLoginOptions()
	if err != nil {
		s.passkeyError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"challenge": enc(ch), "rp_id": rpID, "timeout_ms": 300000,
		"user_verification": "required"})
}

func (s *server) passkeyLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		CredentialID      b64 `json:"credential_id"`
		ClientDataJSON    b64 `json:"client_data_json"`
		AuthenticatorData b64 `json:"authenticator_data"`
		Signature         b64 `json:"signature"`
		UserHandle        b64 `json:"user_handle"`
	}
	if !decode(w, r, &in) {
		return
	}
	rpID, origin, ok := s.relyingParty(w, r)
	if !ok {
		return
	}
	token, sess, err := s.Auth.PasskeyLogin(r.Context(), rpID, origin, auth.PasskeyAssertion{
		CredentialID: in.CredentialID, ClientDataJSON: in.ClientDataJSON, AuthenticatorData: in.AuthenticatorData,
		Signature: in.Signature, UserHandle: in.UserHandle}, clientIP(r), r.UserAgent())
	switch {
	case errors.Is(err, auth.ErrInvalidCredentials):
		s.event(r, eventlog.Warning, "auth.login_failed", "(passkey)", obj("user", "(passkey)"), "Failed sign-in with a passkey")
		writeError(w, 401, "invalid_credentials", "The passkey was not accepted")
	case errors.Is(err, auth.ErrLocked):
		s.event(r, eventlog.Warning, "auth.locked", "(passkey)", obj("user", "(passkey)"), "Sign-in with a passkey refused: the account is locked")
		writeError(w, 429, "account_locked", "Too many failed attempts; the account is locked for a while")
	case err != nil:
		s.internal(w, r, err)
	default:
		u := sess.User.Username
		setCookie(w, token, sess.ExpiresAt)
		s.event(r, eventlog.Info, "auth.login", u, obj("user", u), u+" signed in with a passkey")
		writeJSON(w, 200, s.sessionBody(sess))
	}
}

// ---- passkeys of the signed-in user ----

func (s *server) passkeyCreateOptions(w http.ResponseWriter, r *http.Request) {
	if !s.fresh(w, r) {
		return
	}
	rpID, _, ok := s.relyingParty(w, r)
	if !ok {
		return
	}
	u := sessionOf(r).User
	opt, err := s.Auth.PasskeyCreateOptions(r.Context(), u)
	if err != nil {
		s.passkeyError(w, r, err)
		return
	}
	exclude := []string{}
	for _, id := range opt.Exclude {
		exclude = append(exclude, enc(id))
	}
	writeJSON(w, 200, map[string]any{
		"challenge": enc(opt.Challenge), "rp": map[string]string{"id": rpID, "name": "anaNAS"},
		"user":       map[string]string{"id": enc(opt.UserHandle), "name": u.Username, "display_name": u.Username},
		"algorithms": auth.PasskeyAlgs, "exclude": exclude, "timeout_ms": 300000,
		"resident_key": "required", "user_verification": "required", "attestation": "none",
	})
}

func (s *server) passkeyAdd(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name              string `json:"name"`
		ClientDataJSON    b64    `json:"client_data_json"`
		AttestationObject b64    `json:"attestation_object"`
	}
	if !decode(w, r, &in) || !s.fresh(w, r) {
		return
	}
	rpID, origin, ok := s.relyingParty(w, r)
	if !ok {
		return
	}
	u := sessionOf(r).User
	pk, err := s.Auth.PasskeyRegister(r.Context(), u, rpID, origin, in.Name, in.ClientDataJSON, in.AttestationObject)
	if err != nil {
		s.passkeyError(w, r, err)
		return
	}
	s.event(r, eventlog.Info, "auth.passkey_added", u.Username, obj("user", u.Username), "Passkey "+pk.Name+" added for "+u.Username)
	writeJSON(w, 201, pk)
}

func (s *server) passkeyList(w http.ResponseWriter, r *http.Request) {
	list, err := s.Auth.Passkeys(r.Context(), sessionOf(r).User.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	rpID := ""
	if s.Certs != nil {
		rpID = s.Certs.Name()
	}
	writeJSON(w, 200, map[string]any{"passkeys": list, "rp_id": rpID})
}

func pathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	return id, err == nil && id > 0
}

func (s *server) passkeyDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeError(w, 404, "not_found", "Not found")
		return
	}
	if !s.fresh(w, r) {
		return
	}
	u := sessionOf(r).User
	if err := s.Auth.DeletePasskey(r.Context(), u.ID, id); err != nil {
		s.passkeyError(w, r, err)
		return
	}
	s.event(r, eventlog.Warning, "auth.passkey_removed", u.Username, obj("user", u.Username), "A passkey of "+u.Username+" was removed")
	w.WriteHeader(204)
}

// ---- phones that approve sign-ins ----

func (s *server) deviceList(w http.ResponseWriter, r *http.Request) {
	list, err := s.Auth.Devices(r.Context(), sessionOf(r).User.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"devices": list})
}

// deviceAdd enrols the phone that sends it: its key, and a current TOTP code that proves the second factor.
func (s *server) deviceAdd(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name      string `json:"name"`
		PublicKey b64    `json:"public_key"`
		Code      string `json:"code"`
	}
	if !decode(w, r, &in) {
		return
	}
	sess := sessionOf(r)
	if !sess.User.TOTP {
		writeError(w, 409, "totp_off", "Turn on the second factor first: a phone approves sign-ins in place of its code")
		return
	}
	if err := s.Auth.Confirm(r.Context(), sess, "", in.Code); err != nil {
		s.totpError(w, r, err)
		return
	}
	d, err := s.Auth.AddDevice(r.Context(), sess.User, in.Name, in.PublicKey)
	if err != nil {
		if errors.Is(err, auth.ErrBadName) || errors.Is(err, auth.ErrTooMany) || errors.Is(err, auth.ErrTOTPOff) {
			s.passkeyError(w, r, err)
		} else {
			writeError(w, 400, "invalid_params", err.Error())
		}
		return
	}
	u := sess.User.Username
	s.event(r, eventlog.Info, "auth.device_added", u, obj("user", u), "Phone "+d.Name+" enrolled for sign-in approvals of "+u)
	writeJSON(w, 201, d)
}

func (s *server) deviceDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeError(w, 404, "not_found", "Not found")
		return
	}
	if !s.fresh(w, r) {
		return
	}
	u := sessionOf(r).User
	if err := s.Auth.DeleteDevice(r.Context(), u.ID, id); err != nil {
		s.passkeyError(w, r, err)
		return
	}
	s.event(r, eventlog.Warning, "auth.device_removed", u.Username, obj("user", u.Username), "A phone of "+u.Username+" was removed")
	w.WriteHeader(204)
}

// ---- approvals ----

func (s *server) approvalStart(w http.ResponseWriter, r *http.Request) {
	a, err := s.Auth.StartApproval(clientIP(r), r.UserAgent())
	if err != nil {
		s.passkeyError(w, r, err)
		return
	}
	writeJSON(w, 201, a)
}

func (s *server) approvalGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.Auth.ApprovalInfo(chi.URLParam(r, "id")))
}

func (s *server) approvalDecide(w http.ResponseWriter, r *http.Request) {
	var in struct {
		DeviceID  int64 `json:"device_id"`
		Approve   bool  `json:"approve"`
		Signature b64   `json:"signature"`
	}
	if !decode(w, r, &in) {
		return
	}
	id := chi.URLParam(r, "id")
	u, err := s.Auth.Approve(r.Context(), id, in.DeviceID, in.Approve, in.Signature)
	switch {
	case errors.Is(err, auth.ErrInvalidCredentials):
		writeError(w, 401, "invalid_credentials", "The phone's signature was not accepted")
	case errors.Is(err, auth.ErrNotFound):
		writeError(w, 409, "approval_closed", "The sign-in is no longer waiting: it expired or was decided")
	case err != nil:
		s.internal(w, r, err)
	default:
		msg := "Sign-in of " + u + " approved from an enrolled phone"
		if !in.Approve {
			msg = "Sign-in of " + u + " denied from an enrolled phone"
		}
		s.event(r, eventlog.Info, "auth.approval", u, obj("user", u), msg)
		w.WriteHeader(204)
	}
}
