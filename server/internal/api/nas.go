// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/nas"
)

// accountRe is what the agent accepts as the name of a host account: stricter than a web username (no dot).
var accountRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,30}$`)

func actor(r *http.Request) string { return sessionOf(r).User.Username }

// caller runs agent operations for the signed-in user, outliving the request like every other write.
func (s *server) caller(r *http.Request) nas.Caller {
	user := actor(r)
	return func(ctx context.Context, op string, params any) (json.RawMessage, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
		defer cancel()
		return s.Agent.Call(ctx, user, op, params)
	}
}

// applyNAS sends the desired state to the host. On failure it runs undo (which puts the database back), writes
// the error and returns false: the database never describes something the host refused.
func (s *server) applyNAS(w http.ResponseWriter, r *http.Request, undo func()) bool {
	return s.applyNASForce(w, r, undo, false)
}

// applyNASForce is applyNAS; force re-creates the share groups and every membership on the host.
func (s *server) applyNASForce(w http.ResponseWriter, r *http.Request, undo func(), force bool) bool {
	if err := nas.Apply(r.Context(), s.DB, s.caller(r), force); err != nil {
		if undo != nil {
			undo()
		}
		s.upstreamError(w, r, err)
		return false
	}
	return true
}

// networksExist answers 400 and returns false when an id is not a static NAS network.
func (s *server) networksExist(w http.ResponseWriter, r *http.Request, ids []string) bool {
	err := nas.CheckNetworks(r.Context(), s.DB, ids)
	switch {
	case errors.Is(err, nas.ErrNetwork):
		invalid(w, err.Error())
		return false
	case err != nil:
		s.internal(w, r, err)
		return false
	}
	return true
}

// ---- users ----

func (s *server) userList(w http.ResponseWriter, r *http.Request) {
	users, err := s.Auth.Users(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"users": users})
}

// groupsExist answers 400 and returns false when a name is not a group.
func (s *server) groupsExist(w http.ResponseWriter, r *http.Request, names []string) bool {
	for _, g := range names {
		var n int
		if err := s.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM nas_groups WHERE name = ?`, g).Scan(&n); err != nil || n == 0 {
			invalid(w, "No such group: "+g)
			return false
		}
	}
	return true
}

func (s *server) setGroups(r *http.Request, u *auth.UserInfo, groups []string) error {
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(r.Context(), `DELETE FROM user_groups WHERE user_id = ?`, u.ID); err != nil {
		return err
	}
	for _, g := range groups {
		if _, err := tx.ExecContext(r.Context(), `INSERT INTO user_groups (user_id, group_name) VALUES (?, ?)`, u.ID, g); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// userCreate makes a NAS user: a web account with the role "user", the host account and the Samba password.
func (s *server) userCreate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string   `json:"username"`
		Password string   `json:"password"`
		Groups   []string `json:"groups"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !accountRe.MatchString(in.Username) {
		invalid(w, "A user name is 2 to 31 characters: a lowercase letter, then lowercase letters, digits, '_' or '-'")
		return
	}
	if nas.IsShareGroupName(in.Username) {
		invalid(w, "A name ending in -rw or -ro is kept for the groups of the shares")
		return
	}
	if !s.needAgent(w) || !s.groupsExist(w, r, in.Groups) {
		return
	}
	created, err := s.Auth.CreateUser(r.Context(), in.Username, in.Password, auth.RoleUser)
	switch {
	case errors.Is(err, auth.ErrWeakPassword):
		invalid(w, err.Error())
		return
	case err != nil && strings.Contains(err.Error(), "UNIQUE"):
		writeError(w, 409, "already_exists", "A user with that name exists already")
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	u := &auth.UserInfo{ID: created.ID, Username: in.Username, Role: auth.RoleUser}
	uid, err := s.makeHostAccount(r, u, in.Password)
	if err != nil {
		_ = s.Auth.DeleteUser(r.Context(), u)
		s.upstreamError(w, r, err)
		return
	}
	if err := s.setGroups(r, u, in.Groups); err != nil {
		s.internal(w, r, err)
		return
	}
	// The memberships (own groups and share groups) reach the host account with the rest of the model.
	if !s.applyNAS(w, r, nil) {
		return
	}
	s.event(r, eventlog.Info, "users.created", actor(r), obj("user", in.Username), "User "+in.Username+" created")
	writeJSON(w, 201, map[string]any{"username": in.Username, "uid": uid})
}

// makeHostAccount gives an interface user its host account (a UID never used before) and its Samba password, and
// links the two. On failure nothing of it is left on the host or in the database.
func (s *server) makeHostAccount(r *http.Request, u *auth.UserInfo, password string) (int, error) {
	call := s.caller(r)
	uid, err := nas.NextID(r.Context(), s.DB, "uid")
	if err != nil {
		return 0, err
	}
	if _, err := call(r.Context(), "users.user.create", map[string]any{"name": u.Username, "uid": uid}); err != nil {
		return 0, err
	}
	undo := func(err error) (int, error) {
		_, _ = call(r.Context(), "users.user.delete", map[string]string{"name": u.Username, "confirm_name": u.Username})
		return 0, err
	}
	if _, err := call(r.Context(), "smb.user.setpassword", map[string]string{"name": u.Username, "password": password}); err != nil {
		return undo(err)
	}
	if u.Disabled { // smbpasswd -a enables the account: a disabled user stays disabled
		if _, err := call(r.Context(), "smb.user.setenabled", map[string]any{"name": u.Username, "enabled": false}); err != nil {
			return undo(err)
		}
	}
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE users SET nas_uid = ? WHERE id = ?`, uid, u.ID); err != nil {
		return undo(err)
	}
	return uid, nil
}

// userLink gives an interface user without one, administrators included, a NAS account: the host account and a
// Samba password of its own, so the Files app and the shares work for it like for any NAS user.
func (s *server) userLink(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Password string `json:"password"`
	}
	if !decode(w, r, &in) {
		return
	}
	u, ok := s.lookup(w, r)
	if !ok {
		return
	}
	switch {
	case u.Source == "domain":
		directoryAccount(w)
		return
	case u.NAS:
		writeError(w, 409, "already_exists", "The user has a NAS account already")
		return
	case !accountRe.MatchString(u.Username) || nas.IsShareGroupName(u.Username):
		invalid(w, "This user name cannot be a host account")
		return
	case len(in.Password) < 10 || len(in.Password) > 128:
		invalid(w, auth.ErrWeakPassword.Error())
		return
	}
	if !s.needAgent(w) {
		return
	}
	uid, err := s.makeHostAccount(r, u, in.Password)
	if err != nil {
		s.upstreamError(w, r, err)
		return
	}
	if !s.applyNAS(w, r, nil) {
		return
	}
	s.event(r, eventlog.Warning, "users.linked", actor(r), obj("user", u.Username), "User "+u.Username+" linked to a NAS account")
	writeJSON(w, 201, map[string]any{"username": u.Username, "uid": uid})
}

// lookup loads the user named in the path, whatever its role.
func (s *server) lookup(w http.ResponseWriter, r *http.Request) (*auth.UserInfo, bool) {
	u, err := s.Auth.User(r.Context(), chi.URLParam(r, "name"))
	switch {
	case errors.Is(err, auth.ErrNoUser):
		writeError(w, 404, "not_found", "No such user")
		return nil, false
	case err != nil:
		s.internal(w, r, err)
		return nil, false
	}
	return u, true
}

// target loads the user named in the path; administrators are managed only by the first run and by recovery.
func (s *server) target(w http.ResponseWriter, r *http.Request) (*auth.UserInfo, bool) {
	u, ok := s.lookup(w, r)
	if ok && u.Role == auth.RoleAdmin {
		writeError(w, 409, "is_admin", "An administrator cannot be changed here")
		return nil, false
	}
	return u, ok
}

// directoryAccount refuses a change that does not apply to a domain user.
func directoryAccount(w http.ResponseWriter) {
	writeError(w, 409, "directory_account", "A domain user's password and groups are the domain's")
}

// closeSessions ends every SMB session of a user. Failures are logged: the account is disabled already.
func (s *server) closeSessions(r *http.Request, username string) {
	if err := nas.CloseSessions(r.Context(), s.caller(r), username); err != nil {
		s.Logger.Warn("cannot close the SMB sessions", "user", username, "err", err)
	}
}

// userPatch disables or enables a user, or replaces its groups.
func (s *server) userPatch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Disabled *bool     `json:"disabled"`
		Groups   *[]string `json:"groups"`
	}
	if !decode(w, r, &in) {
		return
	}
	// The groups of an administrator may change (its NAS account is like any other); its state may not.
	u, ok := s.lookup(w, r)
	if ok && u.Role == auth.RoleAdmin && in.Disabled != nil {
		writeError(w, 409, "is_admin", "An administrator cannot be changed here")
		return
	}
	if !ok || !s.needAgent(w) {
		return
	}
	if in.Groups != nil && u.Source == "domain" { // its groups are the domain's
		directoryAccount(w)
		return
	}
	if in.Groups != nil {
		if !s.groupsExist(w, r, *in.Groups) {
			return
		}
		before, err := s.groupsOf(r, u)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		if err := s.setGroups(r, u, *in.Groups); err != nil {
			s.internal(w, r, err)
			return
		}
		// Apply also ends the SMB sessions of the user when the host memberships change.
		if u.NAS && !s.applyNAS(w, r, func() { _ = s.setGroups(r, u, before) }) {
			return
		}
		s.event(r, eventlog.Info, "users.groups", actor(r), obj("user", u.Username), "Groups of "+u.Username+" changed")
	}
	if in.Disabled != nil {
		// The web account first: if the host fails halfway the user is at least signed out of the interface.
		if err := s.Auth.SetDisabled(r.Context(), u, *in.Disabled); errors.Is(err, auth.ErrGuardBlocked) {
			writeError(w, 403, "blocked", "The ransomware guard disabled this user: release the incident in Protection")
			return
		} else if err != nil {
			s.internal(w, r, err)
			return
		}
		if u.NAS {
			if _, ok := s.agent(w, r, "smb.user.setenabled", map[string]any{"name": u.Username, "enabled": !*in.Disabled}); !ok {
				return
			}
			if *in.Disabled {
				s.closeSessions(r, u.Username)
			}
		}
		verb := "enabled"
		if *in.Disabled {
			verb = "disabled"
		}
		s.event(r, eventlog.Warning, "users."+verb, actor(r), obj("user", u.Username), "User "+u.Username+" "+verb)
	}
	w.WriteHeader(204)
}

// userPassword sets the password of the interface and of Samba together. It is stored only as a hash.
func (s *server) userPassword(w http.ResponseWriter, r *http.Request) {
	if !s.fresh(w, r) {
		return
	}
	var in struct {
		Password string `json:"password"`
	}
	if !decode(w, r, &in) {
		return
	}
	u, ok := s.target(w, r)
	if !ok {
		return
	}
	if u.Source == "domain" {
		directoryAccount(w)
		return
	}
	if len(in.Password) < 10 || len(in.Password) > 128 {
		invalid(w, auth.ErrWeakPassword.Error())
		return
	}
	if u.NAS {
		if _, ok := s.agent(w, r, "smb.user.setpassword", map[string]string{"name": u.Username, "password": in.Password}); !ok {
			return
		}
		if u.Disabled { // smbpasswd -a enables the account: keep a disabled user disabled
			if _, ok := s.agent(w, r, "smb.user.setenabled", map[string]any{"name": u.Username, "enabled": false}); !ok {
				return
			}
		}
	}
	if err := s.Auth.SetPassword(r.Context(), u, in.Password); err != nil {
		s.internal(w, r, err)
		return
	}
	s.event(r, eventlog.Warning, "users.password", actor(r), obj("user", u.Username), "Password of "+u.Username+" changed")
	w.WriteHeader(204)
}

type confirmBody struct {
	ConfirmName string `json:"confirm_name"`
}

func (s *server) userDelete(w http.ResponseWriter, r *http.Request) {
	if !s.fresh(w, r) {
		return
	}
	var in confirmBody
	if !decode(w, r, &in) {
		return
	}
	u, ok := s.target(w, r)
	if !ok {
		return
	}
	if in.ConfirmName != u.Username {
		invalid(w, "The confirmation does not match the name")
		return
	}
	if u.NAS {
		s.closeSessions(r, u.Username)
		if _, ok := s.agent(w, r, "users.user.delete", map[string]string{"name": u.Username, "confirm_name": u.Username}); !ok {
			return
		}
	}
	if err := errors.Join(nas.Forget(r.Context(), s.DB, u.Username, false), s.Auth.DeleteUser(r.Context(), u)); err != nil {
		s.internal(w, r, err)
		return
	}
	s.event(r, eventlog.Warning, "users.deleted", actor(r), obj("user", u.Username), "User "+u.Username+" deleted")
	if s.applyNAS(w, r, nil) {
		w.WriteHeader(204)
	}
}

// ---- groups ----

func (s *server) groupList(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.QueryContext(r.Context(), `SELECT g.name, COALESCE(u.username, '') FROM nas_groups g
		LEFT JOIN user_groups ug ON ug.group_name = g.name LEFT JOIN users u ON u.id = ug.user_id ORDER BY g.name, u.username`)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	defer rows.Close()
	type group struct {
		Name    string   `json:"name"`
		Members []string `json:"members"`
	}
	out := []group{}
	for rows.Next() {
		var name, member string
		if err := rows.Scan(&name, &member); err != nil {
			s.internal(w, r, err)
			return
		}
		if len(out) == 0 || out[len(out)-1].Name != name {
			out = append(out, group{Name: name, Members: []string{}})
		}
		if member != "" {
			out[len(out)-1].Members = append(out[len(out)-1].Members, member)
		}
	}
	writeJSON(w, 200, map[string]any{"groups": out})
}

func (s *server) groupCreate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !accountRe.MatchString(in.Name) {
		invalid(w, "A group name is 2 to 31 characters: a lowercase letter, then lowercase letters, digits, '_' or '-'")
		return
	}
	if nas.IsShareGroupName(in.Name) {
		invalid(w, "A name ending in -rw or -ro is kept for the groups of the shares")
		return
	}
	var taken int
	if err := s.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM nas_groups WHERE name = ?`, in.Name).Scan(&taken); err != nil {
		s.internal(w, r, err)
		return
	}
	if taken > 0 {
		writeError(w, 409, "already_exists", "A group with this name already exists")
		return
	}
	if !s.needAgent(w) {
		return
	}
	gid, err := nas.NextID(r.Context(), s.DB, "gid")
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if _, ok := s.agent(w, r, "users.group.create", map[string]any{"name": in.Name, "gid": gid}); !ok {
		return
	}
	if _, err := s.DB.ExecContext(r.Context(), `INSERT INTO nas_groups (name, gid) VALUES (?, ?)`, in.Name, gid); err != nil {
		s.internal(w, r, err)
		return
	}
	s.event(r, eventlog.Info, "groups.created", actor(r), obj("group", in.Name), "Group "+in.Name+" created")
	writeJSON(w, 201, map[string]string{"name": in.Name})
}

func (s *server) groupDelete(w http.ResponseWriter, r *http.Request) {
	if !s.fresh(w, r) {
		return
	}
	var in confirmBody
	if !decode(w, r, &in) {
		return
	}
	name := chi.URLParam(r, "name")
	var n int
	if err := s.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM nas_groups WHERE name = ?`, name).Scan(&n); err != nil || n == 0 {
		writeError(w, 404, "not_found", "No such group")
		return
	}
	if in.ConfirmName != name {
		invalid(w, "The confirmation does not match the name")
		return
	}
	if _, ok := s.agent(w, r, "users.group.delete", map[string]string{"name": name, "confirm_name": name}); !ok {
		return
	}
	_, err := s.DB.ExecContext(r.Context(), `DELETE FROM nas_groups WHERE name = ?`, name)
	if err := errors.Join(nas.Forget(r.Context(), s.DB, name, true), err); err != nil {
		s.internal(w, r, err)
		return
	}
	s.event(r, eventlog.Warning, "groups.deleted", actor(r), obj("group", name), "Group "+name+" deleted")
	if s.applyNAS(w, r, nil) {
		w.WriteHeader(204)
	}
}

// ---- SMB shares ----

func (s *server) shareList(w http.ResponseWriter, r *http.Request) {
	shares, err := nas.Shares(r.Context(), s.DB)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"shares": shares})
}

// principalsExist checks the local principals of an access list: every user a NAS user, every group a
// NAS group. The domain ones are checked by directoryPrincipals.
func (s *server) principalsExist(w http.ResponseWriter, r *http.Request, sh nas.Share) bool {
	if err := nas.CheckPrincipals(sh.RW, sh.RO); err != nil {
		invalid(w, err.Error())
		return false
	}
	users, err := s.Auth.Users(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return false
	}
	var groups []string
	for _, p := range slices.Concat(sh.RW, sh.RO) {
		if p.Source != "local" {
			continue
		}
		if p.Kind == "group" {
			groups = append(groups, p.Name)
			continue
		}
		if !slices.ContainsFunc(users, func(u auth.UserInfo) bool { return u.Username == p.Name && u.NAS }) {
			invalid(w, "No such NAS user: "+p.Name)
			return false
		}
	}
	return s.groupsExist(w, r, groups)
}

// directoryPrincipals checks the domain principals of a share: those the stored share has already are
// kept as they are (an edit while the controller is down still works); every new one must be of the joined
// workgroup and known to the domain, and takes the domain's spelling. In the Base edition there is no directory and
// every domain principal is refused.
func (s *server) directoryPrincipals(w http.ResponseWriter, r *http.Request, in *nas.Share, old *nas.Share) bool {
	known := map[string]string{} // kind/NAME -> the stored spelling
	if old != nil {
		for _, p := range slices.Concat(old.RW, old.RO) {
			if p.Source == "domain" {
				known[p.Kind+"/"+strings.ToUpper(p.Name)] = p.Name
			}
		}
	}
	for _, l := range [][]nas.Principal{in.RW, in.RO} {
		var fresh []nas.Principal
		var at []int
		for i, p := range l {
			if p.Source != "domain" {
				continue
			}
			if name, ok := known[p.Kind+"/"+strings.ToUpper(p.Name)]; ok {
				l[i].Name = name
			} else {
				fresh, at = append(fresh, p), append(at, i)
			}
		}
		err := nas.CheckDirectory(r.Context(), fresh)
		switch {
		case errors.Is(err, nas.ErrUnknownPrincipal):
			invalid(w, "No such domain user or group in the joined domain: "+strings.TrimPrefix(err.Error(), nas.ErrUnknownPrincipal.Error()+": "))
			return false
		case err != nil:
			s.upstreamError(w, r, err)
			return false
		}
		for j, i := range at {
			l[i] = fresh[j]
		}
	}
	return true
}

// sharePut creates the share named in the path or replaces it. A new share gets its two host groups and its
// dataset root their ACLs before the configuration is applied.
func (s *server) sharePut(w http.ResponseWriter, r *http.Request) {
	var in nas.Share
	if !decode(w, r, &in) {
		return
	}
	in.Name = chi.URLParam(r, "name")
	if !nas.ValidShareName(in.Name) {
		invalid(w, "A share name is 1 to 28 characters: a letter, then letters, digits, '_' or '-'")
		return
	}
	if !validDataset(in.Dataset) || !strings.Contains(in.Dataset, "/") {
		invalid(w, "A share needs a dataset of its own, not a pool")
		return
	}
	if nas.BackupArea(in.Dataset) {
		invalid(w, "The iPhone backups (<pool>/backup/ios) cannot be shared")
		return
	}
	if !s.needAgent(w) || !s.principalsExist(w, r, in) {
		return
	}
	if !s.networksExist(w, r, in.Networks) {
		return
	}
	shares, err := nas.Shares(r.Context(), s.DB)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	old := nas.FindShare(shares, in.Name)
	if !s.directoryPrincipals(w, r, &in, old) {
		return
	}
	reprepared := false
	if old == nil {
		for _, sh := range shares {
			if sh.Dataset == in.Dataset {
				writeError(w, 409, "in_use", "The dataset is shared already as "+sh.Name)
				return
			}
		}
		for _, kind := range []*int{&in.RWGID, &in.ROGID} {
			if *kind, err = nas.NextID(r.Context(), s.DB, "gid"); err != nil {
				s.internal(w, r, err)
				return
			}
		}
		if err := nas.CreateShareGroups(r.Context(), s.caller(r), in); err != nil {
			_ = nas.DeleteShareGroups(context.WithoutCancel(r.Context()), s.caller(r), in.Name)
			s.upstreamError(w, r, err)
			return
		}
	} else {
		if old.Dataset != in.Dataset {
			invalid(w, "The dataset of a share cannot be changed: delete the share and create it again")
			return
		}
		in.Name, in.RWGID, in.ROGID = old.Name, old.RWGID, old.ROGID // the name keeps the case it was created with
		// The domain principals are also entries of the root ACL: prepare the root again when they change.
		if !nas.SameDirectoryAccess(*old, in, nas.Workgroup(r.Context())) {
			if err := nas.PrepareShare(r.Context(), s.caller(r), in); err != nil {
				s.upstreamError(w, r, err)
				return
			}
			reprepared = true
		}
	}
	if err := nas.PutShare(r.Context(), s.DB, in); err != nil {
		s.internal(w, r, err)
		return
	}
	undo := func() {
		ctx := context.WithoutCancel(r.Context())
		if old == nil {
			_ = nas.DeleteShare(ctx, s.DB, in.Name)
			_ = nas.DeleteShareGroups(ctx, s.caller(r), in.Name)
		} else {
			_ = nas.PutShare(ctx, s.DB, *old)
			if reprepared {
				_ = nas.PrepareShare(ctx, s.caller(r), *old)
			}
		}
	}
	if !s.applyNAS(w, r, undo) {
		return
	}
	status, verb := 200, "changed"
	if old == nil {
		status, verb = 201, "created"
	}
	s.event(r, eventlog.Info, "shares."+verb, actor(r), obj("share", in.Name), "Share "+in.Name+" "+verb)
	writeJSON(w, status, map[string]any{"name": in.Name, "prepared": old == nil})
}

func (s *server) shareDelete(w http.ResponseWriter, r *http.Request) {
	if !s.fresh(w, r) {
		return
	}
	shares, err := nas.Shares(r.Context(), s.DB)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	old := nas.FindShare(shares, chi.URLParam(r, "name"))
	if old == nil {
		writeError(w, 404, "not_found", "No such share")
		return
	}
	if !s.needAgent(w) {
		return
	}
	if err := nas.DeleteShare(r.Context(), s.DB, old.Name); err != nil {
		s.internal(w, r, err)
		return
	}
	if !s.applyNAS(w, r, func() { _ = nas.PutShare(context.WithoutCancel(r.Context()), s.DB, *old) }) {
		return
	}
	// The memberships are gone from the host accounts: the groups can go too. Their GIDs are not reused.
	if err := nas.DeleteShareGroups(r.Context(), s.caller(r), old.Name); err != nil {
		s.Logger.Warn("cannot delete the groups of a share", "share", old.Name, "err", err)
	}
	// The files stay in the dataset: only the share is gone.
	s.event(r, eventlog.Warning, "shares.deleted", actor(r), obj("share", old.Name), "Share "+old.Name+" deleted")
	w.WriteHeader(204)
}

func (s *server) sessionKill(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PID int `json:"pid"`
	}
	if !decode(w, r, &in) {
		return
	}
	s.change(w, r, "smb.session.kill", in, 204, eventlog.Warning, "shares.session.closed", eventlog.Object{}, "An SMB session was closed")
}

// ---- NFS exports ----

type externalExport struct {
	Path    string `json:"path"`
	Source  string `json:"source"`
	Clients []struct {
		Client  string   `json:"client"`
		Options []string `json:"options"`
	} `json:"clients"`
}

// exportList returns the anaNAS exports and, read-only, the ones found in other files on the host.
func (s *server) exportList(w http.ResponseWriter, r *http.Request) {
	exports, err := nas.Exports(r.Context(), s.DB)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	external := []externalExport{}
	if s.Agent != nil {
		raw, ok := s.agent(w, r, "nfs.exports.read", nil)
		if !ok {
			return
		}
		var res struct {
			Exports []externalExport `json:"exports"`
		}
		_ = json.Unmarshal(raw, &res)
		for _, e := range res.Exports {
			if e.Source != "/etc/exports.d/ananas.exports" {
				external = append(external, e)
			}
		}
	}
	writeJSON(w, 200, map[string]any{"exports": exports, "external": external})
}

func (s *server) exportPut(w http.ResponseWriter, r *http.Request) {
	if !s.fresh(w, r) {
		return
	}
	var in nas.Export
	if !decode(w, r, &in) {
		return
	}
	if in.Squash == "" {
		in.Squash = "root"
	}
	if !validDataset(in.Dataset) || !strings.Contains(in.Dataset, "/") || len(in.Clients) == 0 {
		invalid(w, "An export needs a dataset of its own and at least one client")
		return
	}
	if nas.BackupArea(in.Dataset) {
		invalid(w, "The iPhone backups (<pool>/backup/ios) cannot be exported")
		return
	}
	var nets []string
	for _, c := range in.Clients {
		if (c.Client == "") == (c.Network == "") {
			invalid(w, "Each client is an address or subnet, or a NAS network, not both")
			return
		}
		if c.Network != "" {
			nets = append(nets, c.Network)
		}
	}
	if !s.networksExist(w, r, nets) {
		return
	}
	if !s.needAgent(w) {
		return
	}
	exports, err := nas.Exports(r.Context(), s.DB)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	i := slices.IndexFunc(exports, func(e nas.Export) bool { return e.Dataset == in.Dataset })
	if err := nas.PutExport(r.Context(), s.DB, in); err != nil {
		s.internal(w, r, err)
		return
	}
	undo := func() {
		if i < 0 {
			_ = nas.DeleteExport(context.WithoutCancel(r.Context()), s.DB, in.Dataset)
		} else {
			_ = nas.PutExport(context.WithoutCancel(r.Context()), s.DB, exports[i])
		}
	}
	if !s.applyNAS(w, r, undo) {
		return
	}
	s.event(r, eventlog.Info, "nfs.export.saved", actor(r), obj("dataset", in.Dataset), "NFS export of "+in.Dataset+" saved")
	writeJSON(w, 200, in)
}

func (s *server) exportDelete(w http.ResponseWriter, r *http.Request) {
	if !s.fresh(w, r) {
		return
	}
	ds := r.URL.Query().Get("dataset")
	exports, err := nas.Exports(r.Context(), s.DB)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	i := slices.IndexFunc(exports, func(e nas.Export) bool { return e.Dataset == ds })
	if i < 0 {
		writeError(w, 404, "not_found", "No such export")
		return
	}
	if !s.needAgent(w) {
		return
	}
	if err := nas.DeleteExport(r.Context(), s.DB, ds); err != nil {
		s.internal(w, r, err)
		return
	}
	if !s.applyNAS(w, r, func() { _ = nas.PutExport(context.WithoutCancel(r.Context()), s.DB, exports[i]) }) {
		return
	}
	s.event(r, eventlog.Warning, "nfs.export.deleted", actor(r), obj("dataset", ds), "NFS export of "+ds+" deleted")
	w.WriteHeader(204)
}

// reapply sends the whole desired state to the host again ("Re-apply configuration").
func (s *server) reapply(w http.ResponseWriter, r *http.Request) {
	if !s.needAgent(w) || !s.applyNASForce(w, r, nil, true) {
		return
	}
	// The UPS and spindown files too, then the drift check again.
	if err := s.System.ApplyHost(r.Context(), actor(r)); err != nil {
		s.upstreamError(w, r, err)
		return
	}
	// The rules of the ransomware guard (desired state).
	if err := s.Guard.Apply(r.Context(), actor(r)); err != nil {
		s.upstreamError(w, r, err)
		return
	}
	s.event(r, eventlog.Info, "system.reapplied", actor(r), eventlog.Object{}, "Share configuration applied to the host again")
	w.WriteHeader(204)
}

// groupsOf returns the groups of a user as stored.
func (s *server) groupsOf(r *http.Request, u *auth.UserInfo) ([]string, error) {
	rows, err := s.DB.QueryContext(r.Context(), `SELECT group_name FROM user_groups WHERE user_id = ? ORDER BY group_name`, u.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
