// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/auth"
)

// the first run may skip the second factor; it is turned on and off from the account.
func TestOptionalTOTP(t *testing.T) {
	e := newEnv(t, nil)
	c := e.newClient()
	c.expect(200, c.do("POST", "/api/v1/setup/start",
		map[string]string{"setup_token": setupToken, "username": "admin", "password": password}))
	var done struct {
		Codes []string `json:"recovery_codes"`
	}
	c.expect(200, c.do("POST", "/api/v1/setup/confirm",
		map[string]any{"setup_token": setupToken, "without_totp": true})).into(t, &done)
	if len(done.Codes) != 0 {
		t.Fatalf("recovery codes without a second factor: %v", done.Codes)
	}
	type sessionReply struct {
		User struct {
			TOTP bool `json:"totp_enabled"`
		} `json:"user"`
		CSRF string `json:"csrf_token"`
	}
	var s sessionReply
	c.expect(200, c.do("POST", "/api/v1/auth/login",
		map[string]string{"username": "admin", "password": password})).into(t, &s)
	if s.User.TOTP {
		t.Fatal("totp_enabled true without a second factor")
	}
	c.csrf = s.CSRF

	var enr struct {
		Secret string `json:"totp_secret"`
		URI    string `json:"totp_uri"`
	}
	c.expect(200, c.do("POST", "/api/v1/me/totp/start", nil)).into(t, &enr)
	if r := c.expect(400, c.do("POST", "/api/v1/me/totp/confirm", map[string]string{"code": "000000"})); r.code() != "invalid_code" {
		t.Fatalf("wrong code: %s", r.body)
	}
	code, _ := auth.TOTPCode(enr.Secret, e.clock.Now())
	c.expect(200, c.do("POST", "/api/v1/me/totp/confirm", map[string]string{"code": code})).into(t, &done)
	if len(done.Codes) != 10 {
		t.Fatalf("recovery codes: %v", done.Codes)
	}
	c.expect(200, c.do("GET", "/api/v1/auth/session", nil)).into(t, &s)
	if !s.User.TOTP {
		t.Fatal("totp_enabled false after enrolment")
	}
	if r := c.expect(409, c.do("POST", "/api/v1/me/totp/start", nil)); r.code() != "totp_on" {
		t.Fatalf("start while on: %s", r.body)
	}
	// Without CSRF the change is refused.
	if r := c.do("POST", "/api/v1/me/totp/disable", map[string]string{"password": password, "code": code}, "X-CSRF-Token", ""); r.status != 403 {
		t.Fatalf("disable without CSRF: %d %s", r.status, r.body)
	}
	e.clock.Advance(31 * time.Second)
	code, _ = auth.TOTPCode(enr.Secret, e.clock.Now())
	if r := c.expect(401, c.do("POST", "/api/v1/me/totp/disable", map[string]string{"password": "not the password", "code": code})); r.code() != "invalid_credentials" {
		t.Fatalf("wrong password: %s", r.body)
	}
	c.expect(204, c.do("POST", "/api/v1/me/totp/disable", map[string]string{"password": password, "code": code}))
	c.expect(200, c.do("GET", "/api/v1/auth/session", nil)).into(t, &s)
	if s.User.TOTP {
		t.Fatal("totp_enabled true after disable")
	}
	// A plain user can turn it on for itself too.
	v := e.viewer()
	v.expect(200, v.do("POST", "/api/v1/me/totp/start", nil))
}
