// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// A directory is the account directory of a paid edition: its module checks a directory
// account's password on the host; nil in the Base edition, where a directory name never signs in. The core keeps the
// rest: the interface record made at the first sign-in (role user), the lockout, the optional second factor and the
// sessions, as for a local user.

// Directory checks the password of a directory account.
type Directory interface {
	// Authenticate returns the account as the directory spells it when the password is right, ErrInvalidCredentials
	// when it is not (or the account is unknown or of another workgroup) and ErrDirectoryUnavailable when the
	// directory cannot be asked.
	Authenticate(ctx context.Context, account, password string) (string, error)
}

var (
	// ErrDirectoryUnavailable: the directory cannot be asked now (its controller is down, the agent unreachable).
	ErrDirectoryUnavailable = errors.New("the directory cannot be reached")
	// ErrDirectoryAccount reports an operation that does not apply to a directory user (its password is the
	// directory's: no local password, NAS account, role change or passkey).
	ErrDirectoryAccount = errors.New("not allowed on a directory account")
)

// directoryRe is the form of a directory account as the agent takes it (contract 1.14), the workgroup in any case
// here: the sign-in form takes what the user types.
var directoryRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,14}\\[A-Za-z0-9](?:[A-Za-z0-9._-]| [A-Za-z0-9._-]){0,63}$`)

// IsDirectoryAccount reports whether name has the form WORKGROUP\name (a local user name never has a backslash).
func IsDirectoryAccount(name string) bool { return directoryRe.MatchString(name) }

// NormalizeAccount returns a directory account with its workgroup in capitals, as the agent takes it.
func NormalizeAccount(name string) string {
	wg, rest, _ := strings.Cut(name, `\`)
	return strings.ToUpper(wg) + `\` + rest
}

// DirectoryUsername is the interface user name of a directory account: name@workgroup in lower case, at most 64
// bytes, so it is a valid "user" of the agent envelope and never a local user name (those have no "@"). Every byte
// of the name outside [a-z0-9.-] is written "_" and two hex digits ("a b" is a_20b, "a_b" is a_5fb), so two
// accounts never share a name; a name too long for that keeps a prefix and "_h" with 12 hex
// digits of its SHA-256 ("_h" never comes out of the escape). Case does not matter, as for Windows. Records made
// before keep their name: a record is found by its account, never by this name.
func DirectoryUsername(account string) string {
	wg, name, _ := strings.Cut(strings.ToLower(account), `\`)
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "_%02x", c)
		}
	}
	esc, max := b.String(), 64-1-len(wg)
	if len(esc) > max {
		sum := sha256.Sum256([]byte(name))
		cut := max - 14
		// Never cut an escape in two.
		if i := strings.LastIndexByte(esc[:cut], '_'); i >= 0 && i > cut-3 {
			cut = i
		}
		esc = esc[:cut] + "_h" + hex.EncodeToString(sum[:6])
	}
	return esc + "@" + wg
}

// SetDirectory installs the directory of the edition (its module calls it once at start).
func (s *Service) SetDirectory(d Directory) {
	s.mu.Lock()
	s.dir = d
	s.mu.Unlock()
}

func (s *Service) directory() Directory {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dir
}

// loginDirectory signs in a directory account. A record that exists and is locked is refused before the directory
// is asked; the first successful sign-in makes the record (role user). The second factor is the record's, as for
// a local user.
func (s *Service) loginDirectory(ctx context.Context, account, password, code, approval, remote, userAgent string) (string, *Session, error) {
	dir := s.directory()
	if dir == nil || password == "" || len(password) > 256 {
		VerifyPassword(password, s.fake)
		return "", nil, ErrInvalidCredentials
	}
	account = NormalizeAccount(account)
	row, err := s.loginRow(ctx, `u.directory_account = ? COLLATE NOCASE`, account)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		row = nil
	case err != nil:
		return "", nil, err
	case row.lockedUntil > s.opt.Now().UnixMilli():
		return "", nil, ErrLocked
	}
	canonical, err := dir.Authenticate(ctx, account, password)
	switch {
	case errors.Is(err, ErrInvalidCredentials):
		if row == nil {
			return "", nil, ErrInvalidCredentials
		}
		return "", nil, s.fail(ctx, row.u.ID, row.failures, s.opt.Now())
	case err != nil:
		return "", nil, err
	case !strings.EqualFold(canonical, account):
		return "", nil, fmt.Errorf("the directory answered for %q instead of %q", canonical, account)
	}
	created := row == nil
	if created {
		if row, err = s.createDirectoryUser(ctx, canonical); err != nil {
			return "", nil, err
		}
	}
	token, sess, err := s.finishLogin(ctx, row, func() bool { return true }, code, approval, remote, userAgent)
	if sess != nil {
		sess.NewUser = created
	}
	return token, sess, err
}

// createDirectoryUser makes the interface record of a directory account at its first sign-in: role user, no usable
// local password (a random hash), the account as the directory spells it.
func (s *Service) createDirectoryUser(ctx context.Context, account string) (*loginRow, error) {
	name := DirectoryUsername(account)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO users (username, role, password_hash, created_at, directory_account)
		VALUES (?, 'user', ?, ?, ?)`, name, HashPassword(newToken(), s.opt.Password), s.nowMs(), account); err != nil {
		return nil, fmt.Errorf("cannot make the user of %s (%s): %w", account, name, err)
	}
	row, err := s.loginRow(ctx, `u.directory_account = ? COLLATE NOCASE`, account)
	if err == nil {
		row.u.Account = account
	}
	return row, err
}

// checkUserPassword checks the password of a signed-in user: with the directory for a directory account, against
// the stored hash for a local one. It reports a wrong password as false; ErrDirectoryUnavailable is an error.
func (s *Service) checkUserPassword(ctx context.Context, account, hash, password string) (bool, error) {
	if account == "" {
		return password != "" && VerifyPassword(password, hash), nil
	}
	dir := s.directory()
	if dir == nil || password == "" {
		return false, nil
	}
	canonical, err := dir.Authenticate(ctx, account, password)
	switch {
	case errors.Is(err, ErrInvalidCredentials):
		return false, nil
	case err != nil:
		return false, err
	}
	return strings.EqualFold(canonical, account), nil
}
