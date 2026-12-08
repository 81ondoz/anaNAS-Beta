// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestFirstRunWithoutTOTP(t *testing.T) {
	s, c := newService(t)
	ctx := context.Background()
	if _, err := s.AddAdmin(ctx, "dev"); !errors.Is(err, ErrFirstRun) {
		t.Fatalf("add-admin before the first run: %v", err)
	}
	if _, err := s.SetupConfirmWithoutTOTP(ctx, "setup-token"); !errors.Is(err, ErrNoPendingSetup) {
		t.Fatalf("confirm without start: %v", err)
	}
	if _, err := s.SetupStart(ctx, "setup-token", "admin", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetupConfirmWithoutTOTP(ctx, "wrong"); !errors.Is(err, ErrSetupToken) {
		t.Fatalf("wrong token: %v", err)
	}
	u, err := s.SetupConfirmWithoutTOTP(ctx, "setup-token")
	if err != nil || u.TOTP {
		t.Fatalf("confirm: %+v %v", u, err)
	}
	if needed, _ := s.SetupNeeded(ctx); needed {
		t.Fatal("setup still needed")
	}
	if _, err := s.SetupConfirmWithoutTOTP(ctx, "setup-token"); !errors.Is(err, ErrSetupDone) {
		t.Fatalf("second confirm: %v", err)
	}
	_, sess, err := s.Login(ctx, "admin", "correct horse battery", "", "", "")
	if err != nil || sess.User.TOTP {
		t.Fatalf("login without code: %+v %v", sess, err)
	}

	// Turn it on: a wrong code keeps it off, the right one turns it on and gives recovery codes.
	if _, err := s.TOTPConfirm(ctx, sess.User, "123456"); !errors.Is(err, ErrNoPendingTOTP) {
		t.Fatalf("confirm before start: %v", err)
	}
	enr, err := s.TOTPStart(ctx, sess.User)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.TOTPConfirm(ctx, sess.User, "000000"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("wrong code: %v", err)
	}
	if _, _, err := s.Login(ctx, "admin", "correct horse battery", "", "", ""); err != nil {
		t.Fatalf("a pending enrolment must not be enforced: %v", err)
	}
	code, _ := TOTPCode(enr.Secret, c.Now())
	codes, err := s.TOTPConfirm(ctx, sess.User, code)
	if err != nil || len(codes) != 10 {
		t.Fatalf("confirm: %v %v", codes, err)
	}
	if _, err := s.TOTPStart(ctx, sess.User); !errors.Is(err, ErrTOTPOn) {
		t.Fatalf("start while on: %v", err)
	}
	c.Advance(time.Minute)
	if _, _, err := s.Login(ctx, "admin", "correct horse battery", "", "", ""); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("login without code once on: %v", err)
	}
	code, _ = TOTPCode(enr.Secret, c.Now())
	tok, sess, err := s.Login(ctx, "admin", "correct horse battery", code, "", "")
	if err != nil || !sess.User.TOTP {
		t.Fatalf("login with code: %+v %v", sess, err)
	}
	if a, err := s.Authenticate(ctx, tok); err != nil || !a.User.TOTP {
		t.Fatalf("authenticate: %+v %v", a, err)
	}

	// Turning it off needs the password and a current code; a recovery code is not enough.
	c.Advance(time.Minute)
	code, _ = TOTPCode(enr.Secret, c.Now())
	if err := s.TOTPDisable(ctx, sess.User, "wrong password!", code); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password: %v", err)
	}
	if err := s.TOTPDisable(ctx, sess.User, "correct horse battery", codes[0]); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("recovery code: %v", err)
	}
	if err := s.TOTPDisable(ctx, sess.User, "correct horse battery", code); err != nil {
		t.Fatal(err)
	}
	if err := s.TOTPDisable(ctx, sess.User, "correct horse battery", code); !errors.Is(err, ErrTOTPOff) {
		t.Fatalf("disable twice: %v", err)
	}
	if n, _ := s.RecoveryCodesLeft(ctx, sess.User.ID); n != 0 {
		t.Fatalf("%d recovery codes left after disable", n)
	}
	if _, _, err := s.Login(ctx, "admin", "correct horse battery", "", "", ""); err != nil {
		t.Fatalf("login after disable: %v", err)
	}
}

func TestTOTPDisableLockout(t *testing.T) {
	s, c := newService(t)
	ctx := context.Background()
	setupAdmin(t, s, c)
	_, sess, err := s.Login(ctx, "admin", "correct horse battery", mustCode(t, s, c), "", "")
	if err != nil {
		t.Fatal(err)
	}
	var last error
	for i := 0; i < 5; i++ {
		last = s.TOTPDisable(ctx, sess.User, "correct horse battery", "000000")
	}
	if !errors.Is(last, ErrLocked) {
		t.Fatalf("five wrong codes: %v", last)
	}
}

func TestAddAdmin(t *testing.T) {
	s, c := newService(t)
	ctx := context.Background()
	setupAdmin(t, s, c)
	for _, name := range []string{"", "Dev", "dev;id", "../x"} {
		if _, err := s.AddAdmin(ctx, name); !errors.Is(err, ErrBadUsername) {
			t.Fatalf("name %q: %v", name, err)
		}
	}
	pw, err := s.AddAdmin(ctx, "dev")
	if err != nil || len(pw) < 32 {
		t.Fatalf("add: %d %v", len(pw), err)
	}
	if _, err := s.AddAdmin(ctx, "dev"); err == nil {
		t.Fatal("same name twice")
	}
	if _, err := s.AddAdmin(ctx, "admin"); err == nil {
		t.Fatal("the owner's name must not be taken over")
	}
	_, sess, err := s.Login(ctx, "dev", pw, "", "", "")
	if err != nil || sess.User.Role != RoleAdmin || sess.User.TOTP {
		t.Fatalf("login: %+v %v", sess, err)
	}
	// The owner still signs in with its own factor.
	if _, _, err := s.Login(ctx, "admin", "correct horse battery", mustCode(t, s, c), "", ""); err != nil {
		t.Fatalf("owner: %v", err)
	}
}

// mustCode returns the current code of the administrator created by setupAdmin, one step after the last one.
func mustCode(t *testing.T, s *Service, c *clock) string {
	t.Helper()
	c.Advance(time.Minute)
	var sealed []byte
	if err := s.db.QueryRow(`SELECT totp_secret FROM users WHERE username = 'admin'`).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	secret, err := s.box.Open(sealed, "totp:admin")
	if err != nil {
		t.Fatal(err)
	}
	code, _ := TOTPCode(string(secret), c.Now())
	return code
}
