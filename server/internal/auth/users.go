// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"context"
	"database/sql"
	"errors"
)

var (
	// ErrNoUser reports a username that does not exist.
	ErrNoUser = errors.New("no such user")
	// ErrIsAdmin reports an operation that is not allowed on an administrator.
	ErrIsAdmin = errors.New("not allowed on an administrator")
	// ErrGuardBlocked reports an enable of a user the ransomware guard disabled: only the release enables it.
	ErrGuardBlocked = errors.New("disabled by the ransomware guard")
)

// UserInfo is a user as the Users app lists it.
type UserInfo struct {
	ID       int64  `json:"-"`
	Username string `json:"username"`
	Role     string `json:"role"`
	Disabled bool   `json:"disabled"`
	NAS      bool   `json:"nas"` // has an account on the host and may be given shares
	// Source is "domain" for a user made at the first sign-in of a directory account, Account that account.
	Source      string   `json:"source"`
	Account     string   `json:"account,omitempty"`
	Groups      []string `json:"groups"`
	CreatedAt   int64    `json:"created_at"`
	LastLoginAt *int64   `json:"last_login_at"`
}

// Users lists every confirmed user with its groups, by name.
func (s *Service) Users(ctx context.Context) ([]UserInfo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, username, role, disabled, nas_uid IS NOT NULL, created_at, last_login_at,
		COALESCE(directory_account, '') FROM users WHERE role <> 'admin' OR totp_confirmed = 1 ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UserInfo{}
	byID := map[int64]int{}
	for rows.Next() {
		u := UserInfo{Groups: []string{}, Source: "local"}
		if err := rows.Scan(&u.ID, &u.Username, &u.Role, &u.Disabled, &u.NAS, &u.CreatedAt, &u.LastLoginAt, &u.Account); err != nil {
			return nil, err
		}
		if u.Account != "" {
			u.Source = "domain"
		}
		byID[u.ID] = len(out)
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	grows, err := s.db.QueryContext(ctx, `SELECT user_id, group_name FROM user_groups ORDER BY group_name`)
	if err != nil {
		return nil, err
	}
	defer grows.Close()
	for grows.Next() {
		var id int64
		var g string
		if err := grows.Scan(&id, &g); err != nil {
			return nil, err
		}
		if i, ok := byID[id]; ok {
			out[i].Groups = append(out[i].Groups, g)
		}
	}
	return out, grows.Err()
}

// User returns one user, or ErrNoUser.
func (s *Service) User(ctx context.Context, username string) (*UserInfo, error) {
	all, err := s.Users(ctx)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].Username == username {
			return &all[i], nil
		}
	}
	return nil, ErrNoUser
}

func (s *Service) dropSessions(ctx context.Context, tx *sql.Tx, userID int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

// SetPassword replaces the password of a non-administrator, clears its lockout and signs it out everywhere.
func (s *Service) SetPassword(ctx context.Context, u *UserInfo, password string) error {
	if u.Role == RoleAdmin {
		return ErrIsAdmin
	}
	if err := checkPassword(password); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ?, failed_logins = 0, locked_until = 0 WHERE id = ?`,
		HashPassword(password, s.opt.Password), u.ID); err != nil {
		return err
	}
	if err := s.dropSessions(ctx, tx, u.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// SetDisabled disables or enables a non-administrator. A disabled user is signed out at once.
func (s *Service) SetDisabled(ctx context.Context, u *UserInfo, disabled bool) error {
	if u.Role == RoleAdmin {
		return ErrIsAdmin
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Only the release of the incident enables a user the guard disabled.
	if !disabled {
		var tag string
		if err := tx.QueryRowContext(ctx, `SELECT blocked_by FROM users WHERE id = ?`, u.ID).Scan(&tag); err != nil {
			return err
		}
		if tag != "" {
			return ErrGuardBlocked
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET disabled = ? WHERE id = ?`, disabled, u.ID); err != nil {
		return err
	}
	if disabled {
		if err := s.dropSessions(ctx, tx, u.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Block disables the interface user linked to a NAS account blocked by the ransomware guard and ends its sessions
// , or to the directory account blocked: an administrator too, even the only one, whose way back is the console recovery (ResetSetup). tag names
// the incident, so Unblock enables exactly the users it disabled. A user disabled already, or not linked to a NAS
// account, is left as it is. It reports whether a user was disabled.
func (s *Service) Block(ctx context.Context, username, tag string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRowContext(ctx, `UPDATE users SET disabled = 1, blocked_by = ?
		WHERE ((username = ? AND nas_uid IS NOT NULL) OR directory_account = ? COLLATE NOCASE) AND disabled = 0
		RETURNING id`, tag, username, username).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := s.dropSessions(ctx, tx, id); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// Unblock enables the users Block disabled for tag and returns their names.
func (s *Service) Unblock(ctx context.Context, tag string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `UPDATE users SET disabled = 0, blocked_by = '' WHERE blocked_by = ? AND ? != ''
		RETURNING username`, tag, tag)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// BlockedBy returns the users Block disabled, by tag.
func (s *Service) BlockedBy(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT blocked_by, username FROM users WHERE blocked_by != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var tag, n string
		if err := rows.Scan(&tag, &n); err != nil {
			return nil, err
		}
		out[tag] = n
	}
	return out, rows.Err()
}

// DeleteUser removes a non-administrator with its sessions, preferences and group memberships.
func (s *Service) DeleteUser(ctx context.Context, u *UserInfo) error {
	if u.Role == RoleAdmin {
		return ErrIsAdmin
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, u.ID)
	return err
}

// ResetSetup is the way back in for a locked-out administrator: every administrator loses its second factor,
// recovery codes and sessions and becomes pending, so the next start of the service opens the first run again
// behind a new setup token. Whoever can run it is root in the container already. It returns how many
// administrators were reset.
func (s *Service) ResetSetup(ctx context.Context) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM sessions WHERE user_id IN (SELECT id FROM users WHERE role = 'admin')`,
		`DELETE FROM recovery_codes WHERE user_id IN (SELECT id FROM users WHERE role = 'admin')`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return 0, err
		}
	}
	// An administrator the ransomware guard disabled gets back in this way; its NAS account stays
	// blocked on the host until the incident is released in Protection.
	if _, err := tx.ExecContext(ctx, `UPDATE users SET disabled = 0, blocked_by = '' WHERE role = 'admin' AND blocked_by != ''`); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE users SET totp_confirmed = 0 WHERE role = 'admin'`)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, tx.Commit()
}

// PruneSessions removes the sessions past their absolute lifetime or idle limit.
func (s *Service) PruneSessions(ctx context.Context) error {
	now := s.nowMs()
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ? OR last_seen_at <= ?`,
		now, now-s.opt.SessionIdle.Milliseconds())
	return err
}
