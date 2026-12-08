// SPDX-License-Identifier: AGPL-3.0-only

package nas

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// AdoptedKey is the system_kv entry set once this database applied to the host or adopted it (invariant 11,
// ). A database restored from the configuration backup carries it; a new one does not.
const AdoptedKey = "host_adopted"

// ErrAdoptionRequired is returned by RequireAdopted when the host has anaNAS state this database never made.
var ErrAdoptionRequired = errors.New("adoption_required")

// HostState is what the host has of anaNAS: the shares and exports of the files the agent writes, the accounts of
// its record, and the highest IDs anaNAS ever made there.
type HostState struct {
	Shares  []string `json:"shares"`
	Exports []string `json:"exports"`
	Users   []string `json:"users"`
	Groups  []string `json:"groups"`
	HighUID int      `json:"high_uid"`
	HighGID int      `json:"high_gid"`
}

// Empty reports whether the host has no anaNAS share, export or account: a new host, or one whose accounts were
// all deleted (adopting it still moves the counters above the record's highest IDs).
func (h HostState) Empty() bool {
	return len(h.Shares)+len(h.Exports)+len(h.Users)+len(h.Groups) == 0
}

// mountcheck is in the root preexec of every share smb.config.apply writes.
const mountcheck = "ananas-agent mountcheck"

// ReadHost asks the agent what the host has of anaNAS.
func ReadHost(ctx context.Context, call Caller) (HostState, error) {
	h := HostState{Shares: []string{}, Exports: []string{}, Users: []string{}, Groups: []string{}}
	raw, err := call(ctx, "smb.config.read", map[string]any{})
	if err != nil {
		return h, err
	}
	var smb struct {
		Shares []struct {
			Name       string            `json:"name"`
			Parameters map[string]string `json:"parameters"`
		} `json:"shares"`
	}
	if err := json.Unmarshal(raw, &smb); err != nil {
		return h, err
	}
	for _, s := range smb.Shares {
		if strings.Contains(s.Parameters["root preexec"], mountcheck) {
			h.Shares = append(h.Shares, s.Name)
		}
	}
	if raw, err = call(ctx, "nfs.exports.read", map[string]any{}); err != nil {
		return h, err
	}
	var nfs struct {
		Exports []struct {
			Path   string `json:"path"`
			Source string `json:"source"`
		} `json:"exports"`
	}
	if err := json.Unmarshal(raw, &nfs); err != nil {
		return h, err
	}
	for _, e := range nfs.Exports {
		if e.Source == "/etc/exports.d/ananas.exports" && !slices.Contains(h.Exports, e.Path) {
			h.Exports = append(h.Exports, e.Path)
		}
	}
	if raw, err = call(ctx, "users.accounts.list", map[string]any{}); err != nil {
		return h, err
	}
	var acc struct {
		Users   []struct{ Name string } `json:"users"`
		Groups  []struct{ Name string } `json:"groups"`
		HighUID int                     `json:"high_uid"`
		HighGID int                     `json:"high_gid"`
	}
	if err := json.Unmarshal(raw, &acc); err != nil {
		return h, err
	}
	for _, u := range acc.Users {
		h.Users = append(h.Users, u.Name)
	}
	for _, g := range acc.Groups {
		h.Groups = append(h.Groups, g.Name)
	}
	h.HighUID, h.HighGID = acc.HighUID, acc.HighGID
	return h, nil
}

// Adopted reports whether this database applied to the host or adopted it.
func Adopted(ctx context.Context, db *sql.DB) (bool, error) {
	var v string
	err := db.QueryRowContext(ctx, `SELECT value FROM system_kv WHERE key = ?`, AdoptedKey).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && v == "1", err
}

// Adopt marks the host as this database's and moves the UID and GID counters above the highest IDs anaNAS ever
// made on it, so no number is handed out twice (invariant 3) even though the database is new.
func Adopt(ctx context.Context, db *sql.DB, h HostState) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for kind, high := range map[string]int{"uid": h.HighUID, "gid": h.HighGID} {
		if _, err := tx.ExecContext(ctx, `UPDATE id_counters SET next = MAX(next, ?) WHERE kind = ?`, high+1, kind); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO system_kv (key, value) VALUES (?, '1')
		ON CONFLICT(key) DO UPDATE SET value = '1'`, AdoptedKey); err != nil {
		return err
	}
	return tx.Commit()
}

// RequireAdopted lets a Samba, NFS or account write through only when this database owns the host (invariant 11):
// it applied before, or the host has nothing of anaNAS (a new host: adopted now, counters above its record), or
// the user adopted it. Otherwise it returns ErrAdoptionRequired with what the host has.
func RequireAdopted(ctx context.Context, db *sql.DB, call Caller) (HostState, error) {
	if ok, err := Adopted(ctx, db); err != nil || ok {
		return HostState{}, err
	}
	h, err := ReadHost(ctx, call)
	if err != nil {
		return h, err
	}
	if !h.Empty() {
		return h, ErrAdoptionRequired
	}
	return h, Adopt(ctx, db, h)
}

// RaiseCounters moves the UID and GID counters above the highest IDs anaNAS ever made on the host, as Adopt does, but
// only for a database that owns the host already: after a restored older backup the counters are
// below the host's record, and every create would fail and use up a number. It runs at every start (a restore needs
// one) and changes nothing on a database that is not adopted (adoption raises them itself).
func RaiseCounters(ctx context.Context, db *sql.DB, call Caller) error {
	if ok, err := Adopted(ctx, db); err != nil || !ok {
		return err
	}
	raw, err := call(ctx, "users.accounts.list", map[string]any{})
	if err != nil {
		return err
	}
	var acc struct {
		HighUID int `json:"high_uid"`
		HighGID int `json:"high_gid"`
	}
	if err := json.Unmarshal(raw, &acc); err != nil {
		return err
	}
	for kind, high := range map[string]int{"uid": acc.HighUID, "gid": acc.HighGID} {
		if high <= 0 {
			continue
		}
		if _, err := db.ExecContext(ctx, `UPDATE id_counters SET next = MAX(next, ?) WHERE kind = ?`, high+1, kind); err != nil {
			return err
		}
	}
	return nil
}
