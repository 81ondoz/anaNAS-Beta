// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"context"
	"fmt"
	"time"
)

// FreshFor is how long a confirmation lets a session run destructive actions.
const FreshFor = 5 * time.Minute

// Confirm records that the user of sess proved their identity again: a current second-factor code when the
// account has one, the password otherwise. Failures count towards the lockout like a failed sign-in, and a
// code is accepted once (the last time step is kept).
func (s *Service) Confirm(ctx context.Context, sess *Session, password, code string) error {
	var (
		hash                  string
		sealed                []byte
		confirmed             bool
		lastStep, lockedUntil int64
		failures              int
		account               string
	)
	if err := s.db.QueryRowContext(ctx, `SELECT password_hash, totp_secret, totp_confirmed, totp_last_step,
		failed_logins, locked_until, COALESCE(directory_account, '') FROM users WHERE id = ?`, sess.User.ID).
		Scan(&hash, &sealed, &confirmed, &lastStep, &failures, &lockedUntil, &account); err != nil {
		return err
	}
	now := s.opt.Now()
	if lockedUntil > now.UnixMilli() {
		return ErrLocked
	}
	ok, step := false, lastStep
	if sealed != nil && confirmed {
		secret, err := s.box.Open(sealed, "totp:"+sess.User.Username)
		if err != nil {
			return fmt.Errorf("TOTP secret of %s cannot be opened: %w", sess.User.Username, err)
		}
		step, ok = verifyTOTP(string(secret), code, now, lastStep)
	} else {
		// A directory account without a second factor confirms with its domain password.
		var err error
		if ok, err = s.checkUserPassword(ctx, account, hash, password); err != nil {
			return err
		}
	}
	if !ok {
		failures++
		lock := int64(0)
		if failures >= s.opt.MaxFailures {
			failures, lock = 0, now.Add(s.opt.LockDuration).UnixMilli()
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE users SET failed_logins = ?, locked_until = ? WHERE id = ?`,
			failures, lock, sess.User.ID); err != nil {
			return err
		}
		if lock != 0 {
			return ErrLocked
		}
		return ErrInvalidCredentials
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET failed_logins = 0, totp_last_step = ? WHERE id = ?`,
		step, sess.User.ID); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET confirmed_at = ? WHERE token_hash = ?`,
		now.UnixMilli(), sess.tokenHash); err != nil {
		return err
	}
	sess.ConfirmedAt = now
	return nil
}

// Fresh reports whether the session was confirmed in the last five minutes.
func (s *Service) Fresh(sess *Session) bool {
	return !sess.ConfirmedAt.IsZero() && s.opt.Now().Sub(sess.ConfirmedAt) < FreshFor
}
