// SPDX-License-Identifier: AGPL-3.0-only

// Package auth holds the web users of anaNAS and everything about signing in: the first-run creation of the
// administrator, Argon2id passwords, an optional TOTP second factor, recovery codes, account lockout,
// server-side sessions with a CSRF token, and roles.
package auth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/81ondoz/ananas/server/internal/secrets"
)

// Roles. An admin can change the system; a user can only look at it (finer rights arrive with).
const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

// Errors returned by Service. Handlers map them to HTTP statuses; none of them says whether a user exists.
var (
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrLocked             = errors.New("account temporarily locked")
	ErrSetupDone          = errors.New("setup already completed")
	ErrSetupToken         = errors.New("invalid setup token")
	ErrNoPendingSetup     = errors.New("no setup in progress")
	ErrInvalidCode        = errors.New("invalid verification code")
	ErrNoSession          = errors.New("no valid session")
	ErrWeakPassword       = errors.New("password must be 10 to 128 characters long")
	ErrBadUsername        = errors.New("username must be 2 to 32 characters: a lowercase letter, then lowercase letters, digits, '.', '_' or '-'")
)

// usernameRe is a subset of what the agent accepts as "user", so every web user can be written to the host
// audit log as is.
var usernameRe = regexp.MustCompile(`^[a-z][a-z0-9._-]{1,31}$`)

// User is a web user.
type User struct {
	ID       int64
	Username string
	Role     string
	TOTP     bool // the second factor is on
	// Account is the directory (domain) account of a user made at its first domain sign-in, WORKGROUP\name; "" for a
	// local user.
	Account string
}

// Session is an authenticated browser session.
type Session struct {
	User      User
	CSRFToken string
	ExpiresAt time.Time
	// ConfirmedAt is when the user last confirmed with the password or a code (zero: never in this session).
	ConfirmedAt time.Time
	// NewUser: this sign-in made the user (the first sign-in of a directory account).
	NewUser bool

	tokenHash string
}

// Options tune a Service. Zero values select the defaults.
type Options struct {
	Password        PasswordParams
	Issuer          string        // TOTP issuer shown by the authenticator app; default "anaNAS"
	SessionLifetime time.Duration // absolute; default 12 h
	SessionIdle     time.Duration // default 1 h
	MaxFailures     int           // consecutive failures before a lockout; default 5
	LockDuration    time.Duration // default 15 min
	RecoveryCodes   int           // default 10
	Now             func() time.Time
	// SetupToken must be presented to create the first administrator. It is generated at start-up, written
	// to a root-only file and shown on the console, so that the first browser to reach a fresh installation
	// cannot take it over.
	SetupToken string
}

// Service implements authentication on top of the database.
type Service struct {
	db   *sql.DB
	box  *secrets.Box
	opt  Options
	fake string // hash verified when the user does not exist, to keep the timing uniform

	// Passkey challenges and sign-in approvals live in memory for minutes.
	mu         sync.Mutex
	challenges map[string]ceremony
	approvals  map[string]*Approval
	// dir is the account directory of the edition (SetDirectory); nil in Base.
	dir Directory
}

// New returns a Service.
func New(db *sql.DB, box *secrets.Box, opt Options) *Service {
	if opt.Password == (PasswordParams{}) {
		opt.Password = DefaultPasswordParams
	}
	if opt.Issuer == "" {
		opt.Issuer = "anaNAS"
	}
	if opt.SessionLifetime == 0 {
		opt.SessionLifetime = 12 * time.Hour
	}
	if opt.SessionIdle == 0 {
		opt.SessionIdle = time.Hour
	}
	if opt.MaxFailures == 0 {
		opt.MaxFailures = 5
	}
	if opt.LockDuration == 0 {
		opt.LockDuration = 15 * time.Minute
	}
	if opt.RecoveryCodes == 0 {
		opt.RecoveryCodes = 10
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	return &Service{db: db, box: box, opt: opt, fake: HashPassword(newToken(), opt.Password),
		challenges: map[string]ceremony{}, approvals: map[string]*Approval{}}
}

func (s *Service) nowMs() int64 { return s.opt.Now().UnixMilli() }

func checkPassword(p string) error {
	if len(p) < 10 || len(p) > 128 {
		return ErrWeakPassword
	}
	return nil
}

// SetupNeeded reports whether no administrator has completed the first run yet.
func (s *Service) SetupNeeded(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE role = 'admin' AND totp_confirmed = 1 AND disabled = 0`).Scan(&n)
	return n == 0, err
}

func (s *Service) checkSetup(ctx context.Context, token string) error {
	needed, err := s.SetupNeeded(ctx)
	if err != nil {
		return err
	}
	if !needed {
		return ErrSetupDone
	}
	if s.opt.SetupToken == "" || subtle.ConstantTimeCompare([]byte(token), []byte(s.opt.SetupToken)) != 1 {
		return ErrSetupToken
	}
	return nil
}

// TOTPEnrollment is what the user needs to add the account to an authenticator app.
type TOTPEnrollment struct {
	Secret string
	URI    string
}

// SetupStart creates the first administrator in a pending state and returns its TOTP secret. It can be
// repeated (it replaces the pending administrator) until SetupConfirm succeeds.
func (s *Service) SetupStart(ctx context.Context, setupToken, username, password string) (*TOTPEnrollment, error) {
	if err := s.checkSetup(ctx, setupToken); err != nil {
		return nil, err
	}
	if !usernameRe.MatchString(username) {
		return nil, ErrBadUsername
	}
	if err := checkPassword(password); err != nil {
		return nil, err
	}
	secret := NewTOTPSecret()
	hash := HashPassword(password, s.opt.Password)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// An earlier attempt under another name: a new administrator it created goes, an existing one it was setting
	// again is left as it was. The administrators ananas-api recover reset are never deleted: their NAS
	// accounts and shares stay linked.
	if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE setup_pending = 1 AND username != ?`, username); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET setup_pending = 0 WHERE setup_pending = 2 AND username != ?`, username); err != nil {
		return nil, err
	}
	sealed := s.box.Seal([]byte(secret), "totp:"+username)
	res, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ?, totp_secret = ?, totp_last_step = 0,
		failed_logins = 0, locked_until = 0, setup_pending = CASE setup_pending WHEN 1 THEN 1 ELSE 2 END
		WHERE username = ? AND role = 'admin' AND totp_confirmed = 0`, hash, sealed, username)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_, err = tx.ExecContext(ctx, `INSERT INTO users (username, role, password_hash, totp_secret, created_at, setup_pending)
			VALUES (?, 'admin', ?, ?, ?, 1)`, username, hash, sealed, s.nowMs())
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &TOTPEnrollment{Secret: secret, URI: TOTPURI(s.opt.Issuer, username, secret)}, nil
}

// SetupConfirmWithoutTOTP activates the pending administrator without a second factor: its
// enrolment secret is dropped. After it succeeds the setup endpoints are closed for good.
func (s *Service) SetupConfirmWithoutTOTP(ctx context.Context, setupToken string) (*User, error) {
	if err := s.checkSetup(ctx, setupToken); err != nil {
		return nil, err
	}
	var u User
	err := s.db.QueryRowContext(ctx, `SELECT id, username, role FROM users WHERE totp_confirmed = 0 AND role = 'admin' AND setup_pending != 0`).
		Scan(&u.ID, &u.Username, &u.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoPendingSetup
	}
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET totp_confirmed = 1, setup_pending = 0, totp_secret = NULL WHERE id = ?`, u.ID); err != nil {
		return nil, err
	}
	return &u, nil
}

// SetupConfirm activates the pending administrator once it proves the authenticator app works, and returns
// the one-time recovery codes. After it succeeds the setup endpoints are closed for good.
func (s *Service) SetupConfirm(ctx context.Context, setupToken, code string) (*User, []string, error) {
	if err := s.checkSetup(ctx, setupToken); err != nil {
		return nil, nil, err
	}
	var u User
	var sealed []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT id, username, role, totp_secret FROM users WHERE totp_confirmed = 0 AND role = 'admin' AND setup_pending != 0`).
		Scan(&u.ID, &u.Username, &u.Role, &sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNoPendingSetup
	}
	if err != nil {
		return nil, nil, err
	}
	secret, err := s.box.Open(sealed, "totp:"+u.Username)
	if err != nil {
		return nil, nil, fmt.Errorf("TOTP secret of %s cannot be opened: %w", u.Username, err)
	}
	step, ok := verifyTOTP(string(secret), code, s.opt.Now(), 0)
	if !ok {
		return nil, nil, ErrInvalidCode
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE users SET totp_confirmed = 1, setup_pending = 0, totp_last_step = ? WHERE id = ?`,
		step, u.ID); err != nil {
		return nil, nil, err
	}
	codes, err := s.newRecoveryCodes(ctx, tx, u.ID)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	u.TOTP = true
	return &u, codes, nil
}

// newRecoveryCodes replaces the recovery codes of a user inside tx and returns them in clear, once.
func (s *Service) newRecoveryCodes(ctx context.Context, tx *sql.Tx, userID int64) ([]string, error) {
	if _, err := tx.ExecContext(ctx, `DELETE FROM recovery_codes WHERE user_id = ?`, userID); err != nil {
		return nil, err
	}
	codes := make([]string, s.opt.RecoveryCodes)
	for i := range codes {
		codes[i] = newRecoveryCode()
		if _, err := tx.ExecContext(ctx, `INSERT INTO recovery_codes (user_id, code_hash) VALUES (?, ?)`,
			userID, sha256Hex(normalizeRecoveryCode(codes[i]))); err != nil {
			return nil, err
		}
	}
	return codes, nil
}

// CreateUser adds a user without TOTP. Administrators are created only by the first run in this is the
// building block of user management and of the tests.
func (s *Service) CreateUser(ctx context.Context, username, password, role string) (*User, error) {
	if !usernameRe.MatchString(username) {
		return nil, ErrBadUsername
	}
	if err := checkPassword(password); err != nil {
		return nil, err
	}
	if role != RoleUser {
		return nil, errors.New("only the role 'user' can be created without TOTP")
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO users (username, role, password_hash, created_at) VALUES (?, ?, ?, ?)`,
		username, role, HashPassword(password, s.opt.Password), s.nowMs())
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &User{ID: id, Username: username, Role: role}, nil
}

// Login checks the password and the second factor (a TOTP code or a recovery code) in one step, so a wrong
// password and a wrong code are indistinguishable, and opens a session. token is the cookie value.
func (s *Service) Login(ctx context.Context, username, password, code, remote, userAgent string) (token string, sess *Session, err error) {
	return s.login(ctx, username, password, code, "", remote, userAgent)
}

// LoginApproved is Login with an approval from an enrolled phone as the second factor: the password
// is still needed, and a wrong password or approval give the same error. The approval is spent either way.
func (s *Service) LoginApproved(ctx context.Context, username, password, approval, remote, userAgent string) (string, *Session, error) {
	if approval == "" {
		return "", nil, ErrInvalidCredentials
	}
	return s.login(ctx, username, password, "", approval, remote, userAgent)
}

func (s *Service) login(ctx context.Context, username, password, code, approval, remote, userAgent string) (token string, sess *Session, err error) {
	if IsDirectoryAccount(username) {
		return s.loginDirectory(ctx, username, password, code, approval, remote, userAgent)
	}
	row, err := s.loginRow(ctx, `u.username = ? AND u.directory_account IS NULL`, username)
	if errors.Is(err, sql.ErrNoRows) {
		VerifyPassword(password, s.fake)
		return "", nil, ErrInvalidCredentials
	}
	if err != nil {
		return "", nil, err
	}
	return s.finishLogin(ctx, row, func() bool { return VerifyPassword(password, row.hash) }, code, approval, remote, userAgent)
}

// loginRow is what a sign-in reads of a user.
type loginRow struct {
	u                     User
	hash                  string
	sealed                []byte
	confirmed, disabled   bool
	lastStep, lockedUntil int64
	failures              int
}

// loginRow reads the user that where (on users u) selects; sql.ErrNoRows when there is none.
func (s *Service) loginRow(ctx context.Context, where string, args ...any) (*loginRow, error) {
	var r loginRow
	var account sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT u.id, u.username, u.role, u.password_hash, u.totp_secret, u.totp_confirmed,
		u.totp_last_step, u.failed_logins, u.locked_until, u.disabled, u.directory_account FROM users u WHERE `+where, args...).
		Scan(&r.u.ID, &r.u.Username, &r.u.Role, &r.hash, &r.sealed, &r.confirmed, &r.lastStep, &r.failures,
			&r.lockedUntil, &r.disabled, &account)
	r.u.Account = account.String
	return &r, err
}

// finishLogin checks the password (password, called only when the account is not locked), the state of the account
// and the second factor, counts a failure or opens a session.
func (s *Service) finishLogin(ctx context.Context, row *loginRow, password func() bool, code, approval, remote, userAgent string) (string, *Session, error) {
	u := row.u
	now := s.opt.Now()
	approved := approval != "" && s.takeApproval(approval, u.ID, now)
	if row.lockedUntil > now.UnixMilli() {
		return "", nil, ErrLocked
	}
	ok := password() && !row.disabled
	// A pending administrator (first run not finished) cannot sign in.
	if ok && u.Role == RoleAdmin && !row.confirmed {
		ok = false
	}
	u.TOTP = row.sealed != nil && row.confirmed
	newStep := row.lastStep
	usedRecovery := int64(0)
	if ok && u.TOTP && approval != "" {
		ok = approved
	} else if ok && u.TOTP {
		secret, oerr := s.box.Open(row.sealed, "totp:"+u.Username)
		if oerr != nil {
			return "", nil, fmt.Errorf("TOTP secret of %s cannot be opened: %w", u.Username, oerr)
		}
		if step, match := verifyTOTP(string(secret), code, now, row.lastStep); match {
			newStep = step
		} else if id, rerr := s.findRecoveryCode(ctx, u.ID, code); rerr != nil {
			return "", nil, rerr
		} else if id != 0 {
			usedRecovery = id
		} else {
			ok = false
		}
	}
	if !ok {
		return "", nil, s.fail(ctx, u.ID, row.failures, now)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	if usedRecovery != 0 {
		res, err := tx.ExecContext(ctx, `UPDATE recovery_codes SET used_at = ? WHERE id = ? AND used_at IS NULL`,
			now.UnixMilli(), usedRecovery)
		if err != nil {
			return "", nil, err
		}
		if n, _ := res.RowsAffected(); n != 1 { // spent by a concurrent login
			return "", nil, ErrInvalidCredentials
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET totp_last_step = ? WHERE id = ?`, newStep, u.ID); err != nil {
		return "", nil, err
	}
	return s.openSession(ctx, tx, u, now, remote, userAgent)
}

// openSession clears the failures of u, opens a session inside tx and commits it.
func (s *Service) openSession(ctx context.Context, tx *sql.Tx, u User, now time.Time, remote, userAgent string) (string, *Session, error) {
	token, csrf := newToken(), newToken()
	expires := now.Add(s.opt.SessionLifetime)
	if _, err := tx.ExecContext(ctx, `UPDATE users SET failed_logins = 0, locked_until = 0, last_login_at = ? WHERE id = ?`,
		now.UnixMilli(), u.ID); err != nil {
		return "", nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, now.UnixMilli()); err != nil {
		return "", nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (token_hash, user_id, csrf_token, created_at,
		last_seen_at, expires_at, remote, user_agent, confirmed_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sha256Hex(token), u.ID, csrf, now.UnixMilli(), now.UnixMilli(), expires.UnixMilli(), remote,
		truncate(userAgent, 200), now.UnixMilli()); err != nil { // a sign-in is a confirmation
		return "", nil, err
	}
	if err := tx.Commit(); err != nil {
		return "", nil, err
	}
	return token, &Session{User: u, CSRFToken: csrf, ExpiresAt: expires, tokenHash: sha256Hex(token)}, nil
}

// fail counts a failed attempt against u and locks the account at the limit.
func (s *Service) fail(ctx context.Context, userID int64, failures int, now time.Time) error {
	failures++
	lock := int64(0)
	if failures >= s.opt.MaxFailures {
		failures, lock = 0, now.Add(s.opt.LockDuration).UnixMilli()
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET failed_logins = ?, locked_until = ? WHERE id = ?`,
		failures, lock, userID); err != nil {
		return err
	}
	if lock != 0 {
		return ErrLocked
	}
	return ErrInvalidCredentials
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func (s *Service) findRecoveryCode(ctx context.Context, userID int64, code string) (int64, error) {
	norm := normalizeRecoveryCode(code)
	if len(norm) != 12 {
		return 0, nil
	}
	var id int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM recovery_codes WHERE user_id = ? AND code_hash = ? AND used_at IS NULL`,
		userID, sha256Hex(norm)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// RecoveryCodesLeft returns how many unused recovery codes a user has.
func (s *Service) RecoveryCodesLeft(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM recovery_codes WHERE user_id = ? AND used_at IS NULL`, userID).Scan(&n)
	return n, err
}

// Authenticate returns the session identified by a cookie value, if it exists, has not expired and has not
// been idle for too long. It refreshes the idle timer.
func (s *Service) Authenticate(ctx context.Context, token string) (*Session, error) {
	if token == "" || len(token) > 128 {
		return nil, ErrNoSession
	}
	hash := sha256Hex(token)
	var sess Session
	var lastSeen, expires, confirmedAt int64
	var disabled bool
	err := s.db.QueryRowContext(ctx, `SELECT u.id, u.username, u.role, u.totp_secret IS NOT NULL AND u.totp_confirmed = 1,
		u.disabled, s.csrf_token, s.last_seen_at, s.expires_at, s.confirmed_at, COALESCE(u.directory_account, '') FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ?`, hash).
		Scan(&sess.User.ID, &sess.User.Username, &sess.User.Role, &sess.User.TOTP, &disabled, &sess.CSRFToken,
			&lastSeen, &expires, &confirmedAt, &sess.User.Account)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoSession
	}
	if err != nil {
		return nil, err
	}
	now := s.opt.Now()
	if disabled || now.UnixMilli() >= expires || now.UnixMilli()-lastSeen >= s.opt.SessionIdle.Milliseconds() {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, hash)
		return nil, ErrNoSession
	}
	if now.UnixMilli()-lastSeen > time.Minute.Milliseconds() { // do not write on every request
		if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET last_seen_at = ? WHERE token_hash = ?`,
			now.UnixMilli(), hash); err != nil {
			return nil, err
		}
	}
	sess.ExpiresAt = time.UnixMilli(expires).UTC()
	if confirmedAt > 0 {
		sess.ConfirmedAt = time.UnixMilli(confirmedAt).UTC()
	}
	sess.tokenHash = hash
	return &sess, nil
}

// CheckCSRF compares the token sent by the client with the one of the session, in constant time.
func (sess *Session) CheckCSRF(token string) bool {
	return token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(sess.CSRFToken)) == 1
}

// Logout deletes a session.
func (s *Service) Logout(ctx context.Context, sess *Session) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, sess.tokenHash)
	return err
}

// ValidUsername reports whether s has the form of a web user name.
func ValidUsername(s string) bool { return usernameRe.MatchString(s) }
