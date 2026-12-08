// SPDX-License-Identifier: AGPL-3.0-only

// Package users implements the "users" family: NAS accounts on the host. An account is a user without login
// in the anaNAS UID range; accounts outside the range can be neither changed nor deleted.
package users

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

// Deps are the dependencies of the family.
type Deps struct {
	Sys sysexec.System
}

// Ops returns the operations of the family.
func Ops(d Deps) []registry.Op {
	return []registry.Op{
		{Name: "users.user.create", Handler: d.userCreate},
		{Name: "users.user.update", Handler: d.userUpdate},
		{Name: "users.user.delete", Handler: d.userDelete},
		{Name: "users.group.create", Handler: d.groupCreate},
		{Name: "users.group.delete", Handler: d.groupDelete},
		{Name: "users.accounts.list", Handler: d.accountsList}, // contract 1.11
	}
}

type nameParams struct {
	Name        string    `json:"name"`
	ConfirmName string    `json:"confirm_name"`
	Groups      *[]string `json:"groups"`
	UID         int       `json:"uid"`
	GID         int       `json:"gid"`
}

type userResult struct {
	Name string `json:"name"`
	UID  int    `json:"uid"`
}

type nameResult struct {
	Name string `json:"name"`
}

func decode(raw json.RawMessage) (nameParams, error) {
	var p nameParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, apierr.New(apierr.InvalidParams, "invalid parameters")
	}
	return p, validate.AccountName(p.Name)
}

// free refuses a name that is already a user or a group, whoever made it.
func (d Deps) free(name string) error {
	_, user := validate.AccountID(d.Sys.Files, "etc/passwd", name)
	_, group := validate.AccountID(d.Sys.Files, "etc/group", name)
	if user || group {
		return apierr.New(apierr.AlreadyExists, "the name is already taken on the host")
	}
	return nil
}

func (d Deps) userCreate(ctx context.Context, raw json.RawMessage) (any, error) {
	p, err := decode(raw)
	if err != nil {
		return nil, err
	}
	if err := d.free(p.Name); err != nil {
		return nil, err
	}
	if err := validate.IDFree(d.Sys.Files, "etc/passwd", p.UID); err != nil {
		return nil, err
	}
	validate.RecordMu.Lock()
	defer validate.RecordMu.Unlock()
	rec, err := d.reused("uid", p.UID)
	if err != nil {
		return nil, err
	}
	// -f: succeeds when the group exists already.
	if _, err := sysexec.Op(ctx, d.Sys.Exec, "groupadd", "-f", "-r", validate.NASGroup); err != nil {
		return nil, err
	}
	// The high mark is saved before the account exists: if the record cannot be saved afterwards, the
	// UID is still never handed out again (invariant 3).
	rec.HighUID = max(rec.HighUID, p.UID)
	if err := d.save(rec); err != nil {
		return nil, err
	}
	uid := strconv.Itoa(p.UID)
	if _, err := sysexec.Op(ctx, d.Sys.Exec, "useradd", "-M", "-N", "-u", uid, "-g", validate.NASGroup,
		"-s", "/usr/sbin/nologin", "-c", "anaNAS", p.Name); err != nil {
		return nil, err
	}
	rec.Users[p.Name] = p.UID
	if err := d.save(rec); err != nil {
		return nil, err
	}
	return userResult{Name: p.Name, UID: p.UID}, nil
}

// userUpdate replaces the supplementary groups of a user; every group must be an anaNAS one.
func (d Deps) userUpdate(ctx context.Context, raw json.RawMessage) (any, error) {
	p, err := decode(raw)
	if err != nil {
		return nil, err
	}
	if err := validate.Managed(d.Sys.Files, "etc/passwd", p.Name); err != nil {
		return nil, err
	}
	if p.Groups == nil {
		return nil, apierr.New(apierr.InvalidParams, "nothing to change")
	}
	for _, g := range *p.Groups {
		if err := validate.Managed(d.Sys.Files, "etc/group", g); err != nil {
			return nil, err
		}
	}
	if _, err := sysexec.Op(ctx, d.Sys.Exec, "usermod", "-G", strings.Join(*p.Groups, ","), p.Name); err != nil {
		return nil, err
	}
	return nameResult{Name: p.Name}, nil
}

// userDelete removes the Samba account and the host account. Files owned by the user are left where they are.
func (d Deps) userDelete(ctx context.Context, raw json.RawMessage) (any, error) {
	p, err := decode(raw)
	if err != nil {
		return nil, err
	}
	if err := validate.Managed(d.Sys.Files, "etc/passwd", p.Name); err != nil {
		return nil, err
	}
	if p.Name != p.ConfirmName {
		return nil, apierr.New(apierr.InvalidParams, "confirmation does not match")
	}
	// A user who never had a Samba password is not in the Samba database: that failure is expected.
	_, _ = sysexec.Op(ctx, d.Sys.Exec, "smbpasswd", "-x", p.Name)
	if _, err := sysexec.Op(ctx, d.Sys.Exec, "userdel", p.Name); err != nil {
		return nil, err
	}
	return nameResult{Name: p.Name}, d.forget("users", p.Name)
}

func (d Deps) groupCreate(ctx context.Context, raw json.RawMessage) (any, error) {
	p, err := decode(raw)
	if err != nil {
		return nil, err
	}
	if err := d.free(p.Name); err != nil {
		return nil, err
	}
	if err := validate.IDFree(d.Sys.Files, "etc/group", p.GID); err != nil {
		return nil, err
	}
	validate.RecordMu.Lock()
	defer validate.RecordMu.Unlock()
	rec, err := d.reused("gid", p.GID)
	if err != nil {
		return nil, err
	}
	// As for a user: the high mark first.
	rec.HighGID = max(rec.HighGID, p.GID)
	if err := d.save(rec); err != nil {
		return nil, err
	}
	if _, err := sysexec.Op(ctx, d.Sys.Exec, "groupadd", "-g", strconv.Itoa(p.GID), p.Name); err != nil {
		return nil, err
	}
	rec.Groups[p.Name] = p.GID
	if err := d.save(rec); err != nil {
		return nil, err
	}
	return nameResult{Name: p.Name}, nil
}

func (d Deps) groupDelete(ctx context.Context, raw json.RawMessage) (any, error) {
	p, err := decode(raw)
	if err != nil {
		return nil, err
	}
	if err := validate.Managed(d.Sys.Files, "etc/group", p.Name); err != nil {
		return nil, err
	}
	if p.Name != p.ConfirmName {
		return nil, apierr.New(apierr.InvalidParams, "confirmation does not match")
	}
	if _, err := sysexec.Op(ctx, d.Sys.Exec, "groupdel", p.Name); err != nil {
		return nil, err
	}
	return nameResult{Name: p.Name}, d.forget("groups", p.Name)
}

// reused reads the record and refuses an ID at or below the highest one anaNAS ever made: a backend that lost
// its database must not hand out the number of a deleted account again (invariant 3,). The caller
// holds RecordMu.
func (d Deps) reused(kind string, id int) (*validate.Record, error) {
	rec, _, err := validate.ReadRecord(d.Sys.Files)
	if err != nil {
		return nil, err
	}
	high := rec.HighUID
	if kind == "gid" {
		high = rec.HighGID
	}
	if id <= high {
		return nil, apierr.New(apierr.AlreadyExists, "the %s %d is not above %d, the highest anaNAS ever made on this host: it is never handed out again", kind, id, high)
	}
	return rec, nil
}

func (d Deps) save(rec *validate.Record) error {
	if d.Sys.Write == nil {
		return nil // read-only test systems
	}
	if err := d.Sys.Write.WriteFile(validate.RecordFile, rec.Marshal(), 0o600); err != nil {
		return apierr.New(apierr.Internal, "cannot write the record of the anaNAS accounts")
	}
	return nil
}

// forget removes a deleted account from the record; the highest IDs stay.
func (d Deps) forget(kind, name string) error {
	validate.RecordMu.Lock()
	defer validate.RecordMu.Unlock()
	rec, exists, err := validate.ReadRecord(d.Sys.Files)
	if err != nil || !exists {
		return err
	}
	if kind == "users" {
		delete(rec.Users, name)
	} else {
		delete(rec.Groups, name)
	}
	return d.save(rec)
}

type accountEntry struct {
	Name string `json:"name"`
	UID  *int   `json:"uid,omitempty"`
	GID  *int   `json:"gid,omitempty"`
}

type accountsResult struct {
	Users   []accountEntry `json:"users"`
	Groups  []accountEntry `json:"groups"`
	HighUID int            `json:"high_uid"`
	HighGID int            `json:"high_gid"`
}

// accountsList returns the record: the accounts anaNAS made and the highest IDs it ever made.
func (d Deps) accountsList(_ context.Context, _ json.RawMessage) (any, error) {
	rec, _, err := validate.ReadRecord(d.Sys.Files)
	if err != nil {
		return nil, err
	}
	res := accountsResult{Users: []accountEntry{}, Groups: []accountEntry{}, HighUID: rec.HighUID, HighGID: rec.HighGID}
	for _, e := range validate.Sorted(rec.Users) {
		res.Users = append(res.Users, accountEntry{Name: e.Name, UID: &e.ID})
	}
	for _, e := range validate.Sorted(rec.Groups) {
		res.Groups = append(res.Groups, accountEntry{Name: e.Name, GID: &e.ID})
	}
	return res, nil
}
