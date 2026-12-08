// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"context"
	"errors"
	"fmt"
)

// Errors of the second-factor routes.
var (
	ErrTOTPOn        = errors.New("the second factor is already on")
	ErrTOTPOff       = errors.New("the second factor is off")
	ErrNoPendingTOTP = errors.New("start the enrolment first")
	ErrFirstRun      = errors.New("the first run has not been completed")
)

// TOTPStart begins turning on the second factor for a signed-in user: the new secret is kept apart until a code
// proves the authenticator app has it. Starting again replaces it.
func (s *Service) TOTPStart(ctx context.Context, u User) (*TOTPEnrollment, error) {
	var on bool
	if err := s.db.QueryRowContext(ctx, `SELECT totp_secret IS NOT NULL AND totp_confirmed = 1 FROM users WHERE id = ?`,
		u.ID).Scan(&on); err != nil {
		return nil, err
	}
	if on {
		return nil, ErrTOTPOn
	}
	secret := NewTOTPSecret()
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET totp_pending = ? WHERE id = ?`,
		s.box.Seal([]byte(secret), "totp:"+u.Username), u.ID); err != nil {
		return nil, err
	}
	return &TOTPEnrollment{Secret: secret, URI: TOTPURI(s.opt.Issuer, u.Username, secret)}, nil
}

// TOTPConfirm turns the second factor on once code matches the pending secret, and returns new recovery codes.
func (s *Service) TOTPConfirm(ctx context.Context, u User, code string) ([]string, error) {
	var sealed []byte
	if err := s.db.QueryRowContext(ctx, `SELECT totp_pending FROM users WHERE id = ?`, u.ID).Scan(&sealed); err != nil {
		return nil, err
	}
	if sealed == nil {
		return nil, ErrNoPendingTOTP
	}
	secret, err := s.box.Open(sealed, "totp:"+u.Username)
	if err != nil {
		return nil, fmt.Errorf("pending TOTP secret of %s cannot be opened: %w", u.Username, err)
	}
	step, ok := verifyTOTP(string(secret), code, s.opt.Now(), 0)
	if !ok {
		return nil, ErrInvalidCode
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// totp_confirmed = 1 is already true for an administrator; for a user it marks the secret as active.
	if _, err := tx.ExecContext(ctx, `UPDATE users SET totp_secret = totp_pending, totp_pending = NULL,
		totp_confirmed = 1, totp_last_step = ? WHERE id = ?`, step, u.ID); err != nil {
		return nil, err
	}
	codes, err := s.newRecoveryCodes(ctx, tx, u.ID)
	if err != nil {
		return nil, err
	}
	return codes, tx.Commit()
}

// TOTPDisable turns the second factor off; it needs the password and a current code from the authenticator
// app (a recovery code is not enough). A wrong pair counts towards the lockout like a failed sign-in.
func (s *Service) TOTPDisable(ctx context.Context, u User, password, code string) error {
	var (
		hash                  string
		sealed                []byte
		confirmed             bool
		lastStep, lockedUntil int64
		failures              int
		account               string
	)
	if err := s.db.QueryRowContext(ctx, `SELECT password_hash, totp_secret, totp_confirmed, totp_last_step,
		failed_logins, locked_until, COALESCE(directory_account, '') FROM users WHERE id = ?`, u.ID).
		Scan(&hash, &sealed, &confirmed, &lastStep, &failures, &lockedUntil, &account); err != nil {
		return err
	}
	now := s.opt.Now()
	if lockedUntil > now.UnixMilli() {
		return ErrLocked
	}
	if sealed == nil || !confirmed {
		return ErrTOTPOff
	}
	ok, err := s.checkUserPassword(ctx, account, hash, password)
	if err != nil {
		return err
	}
	if ok {
		secret, err := s.box.Open(sealed, "totp:"+u.Username)
		if err != nil {
			return fmt.Errorf("TOTP secret of %s cannot be opened: %w", u.Username, err)
		}
		_, ok = verifyTOTP(string(secret), code, now, lastStep)
	}
	if !ok {
		failures++
		lock := int64(0)
		if failures >= s.opt.MaxFailures {
			failures, lock = 0, now.Add(s.opt.LockDuration).UnixMilli()
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE users SET failed_logins = ?, locked_until = ? WHERE id = ?`,
			failures, lock, u.ID); err != nil {
			return err
		}
		if lock != 0 {
			return ErrLocked
		}
		return ErrInvalidCredentials
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE users SET totp_secret = NULL, totp_pending = NULL, failed_logins = 0
		WHERE id = ?`, u.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM recovery_codes WHERE user_id = ?`, u.ID); err != nil {
		return err
	}
	// A phone approves only as a second factor: without one it has nothing to approve.
	if _, err := tx.ExecContext(ctx, `DELETE FROM approval_devices WHERE user_id = ?`, u.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// AddAdmin creates an administrator with a generated password and no second factor, and returns the password
// (the development administrator, run as a command in the container). It refuses before the first run
// is completed, so it never takes the place of the owner's account.
func (s *Service) AddAdmin(ctx context.Context, username string) (string, error) {
	if !usernameRe.MatchString(username) {
		return "", ErrBadUsername
	}
	needed, err := s.SetupNeeded(ctx)
	if err != nil {
		return "", err
	}
	if needed {
		return "", ErrFirstRun
	}
	password := newToken()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO users (username, role, password_hash, totp_confirmed, created_at)
		VALUES (?, 'admin', ?, 1, ?)`, username, HashPassword(password, s.opt.Password), s.nowMs()); err != nil {
		var exists int
		if s.db.QueryRowContext(ctx, `SELECT 1 FROM users WHERE username = ?`, username).Scan(&exists) == nil {
			return "", fmt.Errorf("user %s already exists", username)
		}
		return "", err
	}
	return password, nil
}
