// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"time"
	"unicode"
)

// Errors of the passkey and device routes.
var (
	ErrPasskeyExists = errors.New("this passkey is already registered")
	ErrTooMany       = errors.New("too many registered (20 at most)")
	ErrNotFound      = errors.New("not found")
	ErrBadName       = errors.New("name must be 1 to 64 printable characters")
	ErrBusy          = errors.New("too many sign-ins in progress; try again in a minute")
	// ErrPasskey wraps every reason a registration does not verify (the reason is safe to show).
	ErrPasskey = errWebAuthn
)

// challengeLife is how long a passkey ceremony may take.
const challengeLife = 5 * time.Minute

// maxPending bounds the challenges and approvals kept in memory (their routes are also rate-limited).
const maxPending = 1000

type ceremony struct {
	kind    string // "create" or "get"
	userID  int64  // 0 for a sign-in
	expires time.Time
}

// newChallenge stores a random challenge for one ceremony.
func (s *Service) newChallenge(kind string, userID int64) ([]byte, error) {
	now := s.opt.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, c := range s.challenges {
		if now.After(c.expires) {
			delete(s.challenges, k)
		}
	}
	if len(s.challenges) >= maxPending {
		return nil, ErrBusy
	}
	ch := make([]byte, 32)
	if _, err := rand.Read(ch); err != nil {
		return nil, err
	}
	s.challenges[base64.RawURLEncoding.EncodeToString(ch)] = ceremony{kind: kind, userID: userID, expires: now.Add(challengeLife)}
	return ch, nil
}

// takeChallenge spends the challenge named by the client data: once, before its expiry, for the same ceremony.
func (s *Service) takeChallenge(clientDataJSON []byte, kind string, userID int64) ([]byte, error) {
	cd, err := parseClientData(clientDataJSON)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	c, ok := s.challenges[cd.Challenge]
	delete(s.challenges, cd.Challenge)
	s.mu.Unlock()
	if !ok || c.kind != kind || c.userID != userID || s.opt.Now().After(c.expires) {
		return nil, waErr("unknown or expired challenge")
	}
	ch, err := base64.RawURLEncoding.DecodeString(cd.Challenge)
	if err != nil {
		return nil, waErr("unknown or expired challenge")
	}
	return ch, nil
}

func checkName(name string) error {
	if name == "" || len(name) > 64 || strings.TrimSpace(name) != name {
		return ErrBadName
	}
	for _, r := range name {
		if !unicode.IsPrint(r) {
			return ErrBadName
		}
	}
	return nil
}

// PasskeyCreation is what navigator.credentials.create needs besides the relying party.
type PasskeyCreation struct {
	Challenge  []byte
	UserHandle []byte
	Exclude    [][]byte // the credential ids the user already has
}

// PasskeyCreateOptions starts the registration of a passkey for u.
func (s *Service) PasskeyCreateOptions(ctx context.Context, u User) (*PasskeyCreation, error) {
	// A passkey would sign a directory account in without the directory: a disabled domain account would keep its way
	// in.
	if u.Account != "" {
		return nil, ErrDirectoryAccount
	}
	var handle []byte
	if err := s.db.QueryRowContext(ctx, `SELECT webauthn_handle FROM users WHERE id = ?`, u.ID).Scan(&handle); err != nil {
		return nil, err
	}
	if handle == nil {
		handle = make([]byte, 32)
		if _, err := rand.Read(handle); err != nil {
			return nil, err
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE users SET webauthn_handle = ? WHERE id = ?`, handle, u.ID); err != nil {
			return nil, err
		}
	}
	out := &PasskeyCreation{UserHandle: handle}
	rows, err := s.db.QueryContext(ctx, `SELECT credential_id FROM passkeys WHERE user_id = ?`, u.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id []byte
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out.Exclude = append(out.Exclude, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if out.Challenge, err = s.newChallenge("create", u.ID); err != nil {
		return nil, err
	}
	return out, nil
}

// Passkey is a registered passkey.
type Passkey struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Algorithm  int        `json:"algorithm"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

// PasskeyRegister verifies an attestation response for rpID and origin and stores the passkey.
func (s *Service) PasskeyRegister(ctx context.Context, u User, rpID, origin, name string, clientDataJSON, attestationObject []byte) (*Passkey, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	ch, err := s.takeChallenge(clientDataJSON, "create", u.ID)
	if err != nil {
		return nil, err
	}
	cred, err := verifyRegistration(rpID, origin, ch, clientDataJSON, attestationObject)
	if err != nil {
		return nil, err
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM passkeys WHERE user_id = ?`, u.ID).Scan(&n); err != nil {
		return nil, err
	}
	if n >= 20 {
		return nil, ErrTooMany
	}
	now := s.opt.Now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO passkeys (user_id, credential_id, public_key, alg, sign_count, name,
		created_at) VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (credential_id) DO NOTHING`,
		u.ID, cred.ID, cred.PublicKey, cred.Alg, cred.SignCount, name, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	if k, _ := res.RowsAffected(); k != 1 {
		return nil, ErrPasskeyExists
	}
	id, _ := res.LastInsertId()
	return &Passkey{ID: id, Name: name, Algorithm: cred.Alg, CreatedAt: now.UTC().Truncate(time.Millisecond)}, nil
}

// Passkeys lists the passkeys of a user.
func (s *Service) Passkeys(ctx context.Context, userID int64) ([]Passkey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, alg, created_at, last_used_at FROM passkeys WHERE user_id = ?
		ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Passkey{}
	for rows.Next() {
		var p Passkey
		var created int64
		var used sql.NullInt64
		if err := rows.Scan(&p.ID, &p.Name, &p.Algorithm, &created, &used); err != nil {
			return nil, err
		}
		p.CreatedAt = time.UnixMilli(created).UTC()
		if used.Valid {
			t := time.UnixMilli(used.Int64).UTC()
			p.LastUsedAt = &t
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeletePasskey removes a passkey of a user.
func (s *Service) DeletePasskey(ctx context.Context, userID, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM passkeys WHERE id = ? AND user_id = ?`, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

// PasskeyLoginOptions starts a sign-in with a passkey: the challenge for a discoverable credential (no user name
// is asked, so none is revealed).
func (s *Service) PasskeyLoginOptions() ([]byte, error) { return s.newChallenge("get", 0) }

// PasskeyAssertion is the reply of navigator.credentials.get.
type PasskeyAssertion struct {
	CredentialID, ClientDataJSON, AuthenticatorData, Signature, UserHandle []byte
}

// PasskeyLogin verifies an assertion and opens a session: a passkey with user verification is a whole sign-in
// . A bad signature on a known passkey counts towards the lockout of its user.
func (s *Service) PasskeyLogin(ctx context.Context, rpID, origin string, a PasskeyAssertion, remote, userAgent string) (string, *Session, error) {
	ch, err := s.takeChallenge(a.ClientDataJSON, "get", 0)
	if err != nil {
		return "", nil, ErrInvalidCredentials
	}
	var (
		u                   User
		pkID                int64
		pub, handle, sealed []byte
		alg                 int
		count               int64
		confirmed, disabled bool
		failures            int
		lockedUntil         int64
	)
	err = s.db.QueryRowContext(ctx, `SELECT p.id, p.public_key, p.alg, p.sign_count, u.id, u.username, u.role,
		u.webauthn_handle, u.totp_secret, u.totp_confirmed, u.disabled, u.failed_logins, u.locked_until
		FROM passkeys p JOIN users u ON u.id = p.user_id WHERE p.credential_id = ? AND u.directory_account IS NULL`, a.CredentialID).
		Scan(&pkID, &pub, &alg, &count, &u.ID, &u.Username, &u.Role, &handle, &sealed, &confirmed, &disabled,
			&failures, &lockedUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, ErrInvalidCredentials
	}
	if err != nil {
		return "", nil, err
	}
	now := s.opt.Now()
	if lockedUntil > now.UnixMilli() {
		return "", nil, ErrLocked
	}
	if len(a.UserHandle) > 0 && !bytes.Equal(a.UserHandle, handle) {
		return "", nil, s.fail(ctx, u.ID, failures, now)
	}
	newCount, verr := verifyAssertion(rpID, origin, ch, a.ClientDataJSON, a.AuthenticatorData, a.Signature, pub, alg, uint32(count))
	if verr != nil || disabled || (u.Role == RoleAdmin && !confirmed) {
		return "", nil, s.fail(ctx, u.ID, failures, now)
	}
	u.TOTP = sealed != nil && confirmed
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE passkeys SET sign_count = ?, last_used_at = ? WHERE id = ? AND sign_count = ?`,
		newCount, now.UnixMilli(), pkID, count)
	if err != nil {
		return "", nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 { // a concurrent sign-in with the same counter
		return "", nil, ErrInvalidCredentials
	}
	return s.openSession(ctx, tx, u, now, remote, userAgent)
}
