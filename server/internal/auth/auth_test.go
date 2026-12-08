// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/secrets"
	"github.com/81ondoz/ananas/server/internal/store"
)

// fastParams keeps the tests quick; production uses DefaultPasswordParams.
var fastParams = PasswordParams{Time: 1, Memory: 64, Threads: 1}

type clock struct{ t time.Time }

func (c *clock) Now() time.Time          { return c.t }
func (c *clock) Advance(d time.Duration) { c.t = c.t.Add(d) }

func newService(t *testing.T) (*Service, *clock) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(context.Background(), filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	box, err := secrets.LoadOrCreate(filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)}
	return New(db, box, Options{Password: fastParams, Now: c.Now, SetupToken: "setup-token"}), c
}

// setupAdmin runs the first run and returns the TOTP secret and the recovery codes.
func setupAdmin(t *testing.T, s *Service, c *clock) (string, []string) {
	t.Helper()
	ctx := context.Background()
	enr, err := s.SetupStart(ctx, "setup-token", "admin", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	code, _ := TOTPCode(enr.Secret, c.Now())
	_, codes, err := s.SetupConfirm(ctx, "setup-token", code)
	if err != nil {
		t.Fatal(err)
	}
	c.Advance(time.Minute)
	return enr.Secret, codes
}

func TestPasswordHash(t *testing.T) {
	h := HashPassword("correct horse battery", fastParams)
	if !strings.HasPrefix(h, "$argon2id$v=19$m=64,t=1,p=1$") {
		t.Fatalf("unexpected format: %s", h)
	}
	if !VerifyPassword("correct horse battery", h) || VerifyPassword("wrong", h) {
		t.Fatal("verification broken")
	}
	if h == HashPassword("correct horse battery", fastParams) {
		t.Fatal("salt reused")
	}
	for _, bad := range []string{"", "plain", "$argon2id$v=19$m=64,t=1,p=1$$", "$argon2i$v=19$m=64,t=1,p=1$YQ$YQ",
		"$argon2id$v=19$m=4294967295,t=1,p=1$YWFhYWFhYWE$YWFhYWFhYWE", "$argon2id$v=19$m=64,t=0,p=1$YQ$YQ"} {
		if VerifyPassword("x", bad) {
			t.Fatalf("accepted malformed hash %q", bad)
		}
	}
}

func TestTOTPVectors(t *testing.T) {
	// RFC 6238 appendix B, SHA-1, secret "12345678901234567890", truncated to six digits.
	secret := b32.EncodeToString([]byte("12345678901234567890"))
	for unix, want := range map[int64]string{59: "287082", 1111111109: "081804", 1234567890: "005924", 2000000000: "279037"} {
		got, err := TOTPCode(secret, time.Unix(unix, 0))
		if err != nil || got != want {
			t.Fatalf("t=%d: got %s (%v), want %s", unix, got, err, want)
		}
	}
	now := time.Unix(1111111109, 0)
	if _, ok := verifyTOTP(secret, "081804", now.Add(30*time.Second), 0); !ok {
		t.Fatal("previous step refused")
	}
	if _, ok := verifyTOTP(secret, "081804", now.Add(90*time.Second), 0); ok {
		t.Fatal("stale code accepted")
	}
	step, _ := verifyTOTP(secret, "081804", now, 0)
	if _, ok := verifyTOTP(secret, "081804", now, step); ok {
		t.Fatal("replayed code accepted")
	}
	for _, bad := range []string{"", "81804", "0818040", "abcdef", "08180４"} {
		if _, ok := verifyTOTP(secret, bad, now, 0); ok {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestFirstRun(t *testing.T) {
	s, c := newService(t)
	ctx := context.Background()
	if needed, _ := s.SetupNeeded(ctx); !needed {
		t.Fatal("setup not needed on an empty database")
	}
	if _, err := s.SetupStart(ctx, "wrong", "admin", "correct horse battery"); !errors.Is(err, ErrSetupToken) {
		t.Fatalf("wrong setup token: %v", err)
	}
	if _, err := s.SetupStart(ctx, "", "admin", "correct horse battery"); !errors.Is(err, ErrSetupToken) {
		t.Fatalf("empty setup token: %v", err)
	}
	if _, err := s.SetupStart(ctx, "setup-token", "admin", "short"); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("weak password: %v", err)
	}
	for _, name := range []string{"", "a", "Admin", "root; id", "../x", "admin\n", "a b", "$(id)", "àdmin", strings.Repeat("a", 33)} {
		if _, err := s.SetupStart(ctx, "setup-token", name, "correct horse battery"); !errors.Is(err, ErrBadUsername) {
			t.Fatalf("username %q: %v", name, err)
		}
	}
	if _, _, err := s.SetupConfirm(ctx, "setup-token", "000000"); !errors.Is(err, ErrNoPendingSetup) {
		t.Fatalf("confirm without start: %v", err)
	}

	first, err := s.SetupStart(ctx, "setup-token", "first", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	// Starting again replaces the pending administrator and its secret.
	enr, err := s.SetupStart(ctx, "setup-token", "admin", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(enr.URI, "otpauth://totp/anaNAS:admin?") || !strings.Contains(enr.URI, "secret="+enr.Secret) {
		t.Fatalf("unexpected URI %s", enr.URI)
	}
	// The pending administrator cannot sign in before confirming.
	code, _ := TOTPCode(enr.Secret, c.Now())
	if _, _, err := s.Login(ctx, "admin", "correct horse battery", code, "", ""); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("login before confirmation: %v", err)
	}
	old, _ := TOTPCode(first.Secret, c.Now())
	if _, _, err := s.SetupConfirm(ctx, "setup-token", old); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("code of the replaced secret: %v", err)
	}
	u, codes, err := s.SetupConfirm(ctx, "setup-token", code)
	if err != nil || u.Username != "admin" || u.Role != RoleAdmin || len(codes) != 10 {
		t.Fatalf("confirm: %+v %v %v", u, codes, err)
	}
	if needed, _ := s.SetupNeeded(ctx); needed {
		t.Fatal("setup still needed")
	}
	// The setup endpoints are closed for good, even with the right token.
	if _, err := s.SetupStart(ctx, "setup-token", "evil", "correct horse battery"); !errors.Is(err, ErrSetupDone) {
		t.Fatalf("second setup: %v", err)
	}
	if _, _, err := s.SetupConfirm(ctx, "setup-token", code); !errors.Is(err, ErrSetupDone) {
		t.Fatalf("second confirm: %v", err)
	}
	// The secret is not stored in clear.
	var stored []byte
	if err := s.db.QueryRow(`SELECT totp_secret FROM users WHERE username = 'admin'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stored), enr.Secret) {
		t.Fatal("TOTP secret stored in clear")
	}
}

func TestLoginAndSession(t *testing.T) {
	s, c := newService(t)
	ctx := context.Background()
	secret, _ := setupAdmin(t, s, c)
	const pw = "correct horse battery"

	code, _ := TOTPCode(secret, c.Now())
	for name, try := range map[string][3]string{
		"wrong password": {"admin", "wrong password!", code},
		"wrong code":     {"admin", pw, "000000"},
		"missing code":   {"admin", pw, ""},
		"unknown user":   {"nobody", pw, code},
		"sql injection":  {"admin' OR '1'='1", pw, code},
	} {
		if _, _, err := s.Login(ctx, try[0], try[1], try[2], "", ""); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	token, sess, err := s.Login(ctx, "admin", pw, code, "192.0.2.1", "test")
	if err != nil {
		t.Fatal(err)
	}
	if sess.User.Username != "admin" || sess.User.Role != RoleAdmin || sess.CSRFToken == "" || token == "" {
		t.Fatalf("unexpected session %+v", sess)
	}
	// The same code cannot be used twice.
	if _, _, err := s.Login(ctx, "admin", pw, code, "", ""); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("replayed code: %v", err)
	}
	// Only a hash of the cookie is stored.
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE token_hash = ?`, token).Scan(&n); err != nil || n != 0 {
		t.Fatalf("token stored in clear (%d, %v)", n, err)
	}

	got, err := s.Authenticate(ctx, token)
	if err != nil || got.User.ID != sess.User.ID || got.CSRFToken != sess.CSRFToken {
		t.Fatalf("authenticate: %+v %v", got, err)
	}
	if !got.CheckCSRF(sess.CSRFToken) || got.CheckCSRF("") || got.CheckCSRF("x") {
		t.Fatal("CSRF check broken")
	}
	for _, bad := range []string{"", "x", token + "x", strings.Repeat("a", 500)} {
		if _, err := s.Authenticate(ctx, bad); !errors.Is(err, ErrNoSession) {
			t.Fatalf("token %q: %v", bad, err)
		}
	}
	// Activity keeps the session alive past the idle limit, up to the absolute lifetime.
	for i := 0; i < 5; i++ {
		c.Advance(50 * time.Minute)
		if _, err := s.Authenticate(ctx, token); err != nil {
			t.Fatalf("active session expired after %d steps: %v", i, err)
		}
	}
	c.Advance(61 * time.Minute)
	if _, err := s.Authenticate(ctx, token); !errors.Is(err, ErrNoSession) {
		t.Fatalf("idle session accepted: %v", err)
	}

	code, _ = TOTPCode(secret, c.Now())
	token, sess, err = s.Login(ctx, "admin", pw, code, "", "")
	if err != nil {
		t.Fatal(err)
	}
	c.Advance(30 * time.Minute)
	if _, err := s.Authenticate(ctx, token); err != nil {
		t.Fatal(err)
	}
	if err := s.Logout(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, token); !errors.Is(err, ErrNoSession) {
		t.Fatalf("session alive after logout: %v", err)
	}

	// Absolute lifetime, even with constant activity.
	c.Advance(time.Minute)
	code, _ = TOTPCode(secret, c.Now())
	token, _, err = s.Login(ctx, "admin", pw, code, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 15; i++ {
		c.Advance(50 * time.Minute)
		_, err = s.Authenticate(ctx, token)
	}
	if !errors.Is(err, ErrNoSession) {
		t.Fatalf("session outlived its lifetime: %v", err)
	}
}

func TestLockout(t *testing.T) {
	s, c := newService(t)
	ctx := context.Background()
	secret, _ := setupAdmin(t, s, c)
	const pw = "correct horse battery"
	for i := 0; i < 4; i++ {
		if _, _, err := s.Login(ctx, "admin", "wrong password!", "000000", "", ""); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	if _, _, err := s.Login(ctx, "admin", "wrong password!", "000000", "", ""); !errors.Is(err, ErrLocked) {
		t.Fatalf("fifth failure: %v", err)
	}
	code, _ := TOTPCode(secret, c.Now())
	if _, _, err := s.Login(ctx, "admin", pw, code, "", ""); !errors.Is(err, ErrLocked) {
		t.Fatalf("correct login while locked: %v", err)
	}
	c.Advance(16 * time.Minute)
	code, _ = TOTPCode(secret, c.Now())
	if _, _, err := s.Login(ctx, "admin", pw, code, "", ""); err != nil {
		t.Fatalf("login after the lock: %v", err)
	}
	// A success resets the counter.
	c.Advance(time.Minute)
	for i := 0; i < 4; i++ {
		_, _, _ = s.Login(ctx, "admin", "wrong password!", "000000", "", "")
	}
	code, _ = TOTPCode(secret, c.Now())
	if _, _, err := s.Login(ctx, "admin", pw, code, "", ""); err != nil {
		t.Fatalf("login after four failures: %v", err)
	}
}

func TestRecoveryCodes(t *testing.T) {
	s, c := newService(t)
	ctx := context.Background()
	_, codes := setupAdmin(t, s, c)
	const pw = "correct horse battery"
	_, sess, err := s.Login(ctx, "admin", pw, strings.ToLower(codes[0]), "", "")
	if err != nil {
		t.Fatalf("recovery code refused: %v", err)
	}
	if _, _, err := s.Login(ctx, "admin", pw, codes[0], "", ""); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("recovery code reused: %v", err)
	}
	if left, _ := s.RecoveryCodesLeft(ctx, sess.User.ID); left != 9 {
		t.Fatalf("%d codes left", left)
	}
	if _, _, err := s.Login(ctx, "admin", "wrong password!", codes[1], "", ""); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("recovery code with a wrong password: %v", err)
	}
	if left, _ := s.RecoveryCodesLeft(ctx, sess.User.ID); left != 9 {
		t.Fatal("a failed login spent a recovery code")
	}
}

func TestRolesAndPlainUser(t *testing.T) {
	s, c := newService(t)
	ctx := context.Background()
	setupAdmin(t, s, c)
	if _, err := s.CreateUser(ctx, "eve", "correct horse battery", RoleAdmin); err == nil {
		t.Fatal("administrator created without TOTP")
	}
	if _, err := s.CreateUser(ctx, "viewer", "correct horse battery", RoleUser); err != nil {
		t.Fatal(err)
	}
	_, sess, err := s.Login(ctx, "viewer", "correct horse battery", "", "", "")
	if err != nil || sess.User.Role != RoleUser {
		t.Fatalf("plain user login: %+v %v", sess, err)
	}
}

func TestRateLimiter(t *testing.T) {
	c := &clock{t: time.Unix(1000, 0)}
	l := NewRateLimiter(3, 6, c.Now)
	for i := 0; i < 3; i++ {
		if ok, _ := l.Allow("a"); !ok {
			t.Fatalf("request %d refused", i)
		}
	}
	ok, wait := l.Allow("a")
	if ok || wait <= 0 || wait > 10*time.Second {
		t.Fatalf("fourth request: %v, wait %v", ok, wait)
	}
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("another key was limited")
	}
	c.Advance(10 * time.Second)
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("no token after the refill time")
	}
	if ok, _ := l.Allow("a"); ok {
		t.Fatal("more than one token refilled")
	}
}

// The first run reopened by ananas-api recover sets the administrator again in place: the same row,
// so its NAS account and blocked_by state stay linked; another administrator the recovery reset is kept, pending.
func TestRecoveredAdministratorKeepsItsRow(t *testing.T) {
	s, c := newService(t)
	ctx := context.Background()
	setupAdmin(t, s, c)
	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM users WHERE username = 'admin'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET nas_uid = 3200, disabled = 1, blocked_by = 'g1' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO users (username, role, password_hash, totp_confirmed, created_at)
		VALUES ('second', 'admin', 'x', 1, 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResetSetup(ctx); err != nil {
		t.Fatal(err)
	}
	// An attempt under another name, then the real one under the administrator's own name.
	if _, err := s.SetupStart(ctx, "setup-token", "typo", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	enr, err := s.SetupStart(ctx, "setup-token", "admin", "a new long password")
	if err != nil {
		t.Fatal(err)
	}
	code, _ := TOTPCode(enr.Secret, c.Now())
	if _, _, err := s.SetupConfirm(ctx, "setup-token", code); err != nil {
		t.Fatal(err)
	}
	var got int64
	var uid int
	var disabled bool
	if err := s.db.QueryRowContext(ctx, `SELECT id, nas_uid, disabled FROM users WHERE username = 'admin'`).Scan(&got, &uid, &disabled); err != nil {
		t.Fatal(err)
	}
	if got != id || uid != 3200 || disabled {
		t.Fatalf("admin after the recovery: id %d (want %d), nas_uid %d, disabled %v", got, id, uid, disabled)
	}
	var n int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE username = 'typo'`).Scan(&n)
	if n != 0 {
		t.Fatal("the abandoned attempt under another name is still there")
	}
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE username = 'second'`).Scan(&n)
	if n != 1 {
		t.Fatal("the other administrator was deleted by the first run")
	}
	c.Advance(time.Minute)
	code, _ = TOTPCode(enr.Secret, c.Now())
	if _, _, err := s.Login(ctx, "admin", "a new long password", code, "", ""); err != nil {
		t.Fatalf("login with the new password: %v", err)
	}
}

// Only the release enables a user the ransomware guard disabled.
func TestGuardBlockedUserIsNotEnabledByHand(t *testing.T) {
	s, _ := newService(t)
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO users (username, role, password_hash, totp_confirmed, created_at, nas_uid)
		VALUES ('mal', 'user', 'x', 0, 0, 3100)`); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Block(ctx, "mal", "g1"); err != nil || !ok {
		t.Fatalf("block: %v %v", ok, err)
	}
	u, err := s.User(ctx, "mal")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetDisabled(ctx, u, false); !errors.Is(err, ErrGuardBlocked) {
		t.Fatalf("enable by hand: %v", err)
	}
	if err := s.SetDisabled(ctx, u, true); err != nil {
		t.Fatalf("disable again: %v", err)
	}
}
