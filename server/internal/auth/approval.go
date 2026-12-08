// SPDX-License-Identifier: AGPL-3.0-only

package auth

// The sign-in approval from an enrolled phone. The sign-in page asks for an approval, shows its
// id as a QR code next to the code field, and polls it; the phone, enrolled with a TOTP code, opens the QR code and
// signs "approve" or "deny" with the key its browser keeps (WebCrypto, ECDSA P-256, not extractable). The
// approval then stands in for the code in one sign-in with the password, for the user the phone belongs to.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"errors"
	"math/big"
	"time"
)

// ApprovalLife is how long an approval may wait for the phone and then for the sign-in.
const ApprovalLife = 2 * time.Minute

// Approval states.
const (
	ApprovalPending  = "pending"
	ApprovalApproved = "approved"
	ApprovalDenied   = "denied"
	ApprovalExpired  = "expired"
)

// Approval is a sign-in waiting for a phone.
type Approval struct {
	ID        string    `json:"id"`
	State     string    `json:"state"`
	Remote    string    `json:"remote"`     // the browser that asks, shown on the phone
	UserAgent string    `json:"user_agent"` // idem
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`

	userID int64
}

// StartApproval opens an approval for the browser at remote.
func (s *Service) StartApproval(remote, userAgent string) (*Approval, error) {
	now := s.opt.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, a := range s.approvals {
		if now.After(a.ExpiresAt) {
			delete(s.approvals, k)
		}
	}
	if len(s.approvals) >= maxPending {
		return nil, ErrBusy
	}
	a := &Approval{ID: newToken(), State: ApprovalPending, Remote: remote, UserAgent: truncate(userAgent, 200),
		CreatedAt: now.UTC(), ExpiresAt: now.Add(ApprovalLife).UTC()}
	s.approvals[a.ID] = a
	c := *a
	return &c, nil
}

// ApprovalInfo returns the state of an approval; an unknown id is reported as expired.
func (s *Service) ApprovalInfo(id string) Approval {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.approvals[id]
	if !ok {
		return Approval{ID: id, State: ApprovalExpired}
	}
	c := *a
	if s.opt.Now().After(a.ExpiresAt) {
		c.State = ApprovalExpired
	}
	return c
}

// ApprovalMessage is what the phone signs.
func ApprovalMessage(id string, approve bool) []byte {
	d := "deny"
	if approve {
		d = "approve"
	}
	return []byte("ananas-approval:" + id + ":" + d)
}

// Approve records the decision of an enrolled phone; sig is its ECDSA P-256 signature (WebCrypto's r||s, or
// ASN.1) over ApprovalMessage. It returns the user the phone belongs to.
func (s *Service) Approve(ctx context.Context, id string, deviceID int64, approve bool, sig []byte) (string, error) {
	var (
		userID              int64
		username            string
		pubDER, sealed      []byte
		confirmed, disabled bool
	)
	err := s.db.QueryRowContext(ctx, `SELECT u.id, u.username, d.public_key, u.totp_secret, u.totp_confirmed, u.disabled
		FROM approval_devices d JOIN users u ON u.id = d.user_id WHERE d.id = ?`, deviceID).
		Scan(&userID, &username, &pubDER, &sealed, &confirmed, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrInvalidCredentials
	}
	if err != nil {
		return "", err
	}
	pub, err := x509.ParsePKIXPublicKey(pubDER)
	ec, ok := pub.(*ecdsa.PublicKey)
	if err != nil || !ok || disabled || sealed == nil || !confirmed || !verifyP256(ec, ApprovalMessage(id, approve), sig) {
		return "", ErrInvalidCredentials
	}
	now := s.opt.Now()
	s.mu.Lock()
	a, ok := s.approvals[id]
	if ok && a.State == ApprovalPending && !now.After(a.ExpiresAt) {
		a.State, a.userID = ApprovalDenied, userID
		if approve {
			a.State = ApprovalApproved
		}
	} else {
		ok = false
	}
	s.mu.Unlock()
	if !ok {
		return "", ErrNotFound
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE approval_devices SET last_used_at = ? WHERE id = ?`, now.UnixMilli(), deviceID)
	return username, nil
}

// takeApproval spends an approval in a sign-in: it holds only if a phone of userID approved it in time.
func (s *Service) takeApproval(id string, userID int64, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.approvals[id]
	delete(s.approvals, id)
	return ok && a.State == ApprovalApproved && a.userID == userID && !now.After(a.ExpiresAt)
}

func verifyP256(pub *ecdsa.PublicKey, msg, sig []byte) bool {
	if pub.Curve != elliptic.P256() {
		return false
	}
	digest := sha256.Sum256(msg)
	if len(sig) == 64 {
		r, ss := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
		return ecdsa.Verify(pub, digest[:], r, ss)
	}
	return ecdsa.VerifyASN1(pub, digest[:], sig)
}

// ---- enrolled phones ----

// Device is a phone enrolled for approvals.
type Device struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

// AddDevice enrols a phone for u, whose session the caller confirmed with a current TOTP code just before.
// publicKey is the SPKI (DER) of an ECDSA P-256 key, as WebCrypto exports it.
func (s *Service) AddDevice(ctx context.Context, u User, name string, publicKey []byte) (*Device, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	if !u.TOTP {
		return nil, ErrTOTPOff
	}
	pub, err := x509.ParsePKIXPublicKey(publicKey)
	if ec, ok := pub.(*ecdsa.PublicKey); err != nil || !ok || ec.Curve != elliptic.P256() {
		return nil, errors.New("public_key must be the SPKI of an ECDSA P-256 key")
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM approval_devices WHERE user_id = ?`, u.ID).Scan(&n); err != nil {
		return nil, err
	}
	if n >= 20 {
		return nil, ErrTooMany
	}
	now := s.opt.Now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO approval_devices (user_id, name, public_key, created_at) VALUES (?, ?, ?, ?)`,
		u.ID, name, publicKey, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &Device{ID: id, Name: name, CreatedAt: now.UTC().Truncate(time.Millisecond)}, nil
}

// Devices lists the phones of a user.
func (s *Service) Devices(ctx context.Context, userID int64) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, created_at, last_used_at FROM approval_devices WHERE user_id = ?
		ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Device{}
	for rows.Next() {
		var d Device
		var created int64
		var used sql.NullInt64
		if err := rows.Scan(&d.ID, &d.Name, &created, &used); err != nil {
			return nil, err
		}
		d.CreatedAt = time.UnixMilli(created).UTC()
		if used.Valid {
			t := time.UnixMilli(used.Int64).UTC()
			d.LastUsedAt = &t
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DeleteDevice removes a phone of a user.
func (s *Service) DeleteDevice(ctx context.Context, userID, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM approval_devices WHERE id = ? AND user_id = ?`, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}
