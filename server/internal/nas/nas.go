// SPDX-License-Identifier: AGPL-3.0-only

// Package nas holds the desired state of the NAS services (groups, SMB shares, NFS exports) and sends it to
// the host agent. The database is the truth: the agent renders the configuration files from the whole model.
package nas

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// ID range of the accounts anaNAS creates on the host. DomainMin..DomainMax is reserved for domain
// accounts: the counters never reach it.
const (
	MinID     = 2000
	MaxID     = 59999
	DomainMin = 10_000_000
	DomainMax = 19_999_999
)

// ErrIDsExhausted is returned when a counter reached MaxID.
var ErrIDsExhausted = errors.New("no UID or GID left in the anaNAS range")

// Principal is one entry of a share's access list: a user or a group, local or from a domain. A domain
// principal (source "domain", name WORKGROUP\name) is accepted only while the edition's Directory says the host is a
// member of that workgroup; it stays stored after a leave and is rendered only while the host is a member.
type Principal struct {
	Kind   string `json:"kind"`
	Source string `json:"source"`
	Name   string `json:"name"`
}

// Share is an SMB share as the backend stores it.
type Share struct {
	Name             string      `json:"name"`
	Dataset          string      `json:"dataset"`
	Comment          string      `json:"comment,omitempty"`
	ReadOnly         bool        `json:"read_only"`
	Hidden           bool        `json:"hidden"`
	Guest            bool        `json:"guest"`
	RW               []Principal `json:"rw"`
	RO               []Principal `json:"ro"`
	Recycle          bool        `json:"recycle"`
	PreviousVersions bool        `json:"previous_versions"`
	TimeMachine      bool        `json:"time_machine"`
	TimeMachineMaxGB int         `json:"time_machine_max_gb"`
	// Networks limits the share to these NAS networks (Samba hosts allow by subnet); empty: every network.
	Networks []string `json:"networks,omitempty"`
	RWGID    int      `json:"-"`
	ROGID    int      `json:"-"`
}

// Client is one client of an NFS export.
type Client struct {
	Client string `json:"client,omitempty"`
	// Network is a NAS network id instead of an address: the export is open to its subnet.
	Network string `json:"network,omitempty"`
	Access  string `json:"access"`
}

// Export is an NFS export, in the shape of the agent contract (nfs.exports.apply) without the group, which
// Apply derives from the share on the same dataset.
type Export struct {
	Dataset string   `json:"dataset"`
	Squash  string   `json:"squash"`
	Clients []Client `json:"clients"`
}

// Caller runs one agent operation.
type Caller func(ctx context.Context, op string, params any) (json.RawMessage, error)

// shareNameRe: the share name also names its two host groups, so it must be an account name once lowercased
// and suffixed with "-rw" or "-ro" (31 characters at most).
var shareNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,27}$`)

// ValidShareName reports whether a share name can be used.
func ValidShareName(name string) bool { return shareNameRe.MatchString(name) }

// BackupArea reports whether a dataset (or a dataset joined with a folder below it) is, or holds, the iPhone
// backup area of its pool: <pool>/backup, <pool>/backup/ios or anything below that. The agent gives
// every device dataset there to ananas-svc with mode 0700 and checks its mount only when a backup starts, so no
// share, NFS export or cloud task is ever put on it or on a dataset that contains it.
func BackupArea(name string) bool {
	pool, rest, ok := strings.Cut(strings.Trim(name, "/"), "/")
	if !ok || pool == "" {
		return false
	}
	return rest == "backup" || rest == "backup/ios" || strings.HasPrefix(rest, "backup/ios/")
}

// ShareGroups returns the names of the read-write and read-only groups of a share.
func ShareGroups(share string) (rw, ro string) {
	l := strings.ToLower(share)
	return l + "-rw", l + "-ro"
}

// IsShareGroupName reports whether a name has the form of a share group: users and groups may not take it.
func IsShareGroupName(name string) bool {
	return strings.HasSuffix(name, "-rw") || strings.HasSuffix(name, "-ro")
}

// NextID hands out the next UID ("uid") or GID ("gid"). The counter only grows: a deleted account's number is
// never given again.
func NextID(ctx context.Context, db *sql.DB, kind string) (int, error) {
	var id int
	err := db.QueryRowContext(ctx, `UPDATE id_counters SET next = next + 1 WHERE kind = ? AND next <= ? RETURNING next - 1`,
		kind, MaxID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrIDsExhausted
	}
	if err == nil && (id < MinID || id > MaxID) {
		return 0, ErrIDsExhausted
	}
	return id, err
}

// Shares lists the shares by name.
func Shares(ctx context.Context, db *sql.DB) ([]Share, error) {
	rows, err := db.QueryContext(ctx, `SELECT config, COALESCE(rw_gid, 0), COALESCE(ro_gid, 0) FROM shares ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Share{}
	for rows.Next() {
		var raw string
		var s Share
		var rw, ro int
		if err := rows.Scan(&raw, &rw, &ro); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			return nil, err
		}
		s.RWGID, s.ROGID = rw, ro
		out = append(out, s)
	}
	return out, rows.Err()
}

// Exports lists the exports by dataset.
func Exports(ctx context.Context, db *sql.DB) ([]Export, error) {
	rows, err := db.QueryContext(ctx, `SELECT config FROM nfs_exports ORDER BY dataset`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Export{}
	for rows.Next() {
		var raw string
		var e Export
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// CheckPrincipals validates the shape of an access list: kind user or group, source local or domain, a domain
// name of the form WORKGROUP\name, no duplicates (a domain name in any case). Whether the account exists is checked
// by the caller (CheckDirectory for the domain ones).
func CheckPrincipals(lists ...[]Principal) error {
	seen := map[Principal]bool{}
	for _, l := range lists {
		for _, p := range l {
			key := p
			switch {
			case p.Kind != "user" && p.Kind != "group":
				return fmt.Errorf("a principal is a user or a group")
			case p.Source == "local":
			case p.Source == "domain" && directoryNameRe.MatchString(p.Name):
				key.Name = strings.ToUpper(p.Name)
			case p.Source == "domain":
				return fmt.Errorf(`a domain principal is WORKGROUP\name`)
			default:
				return fmt.Errorf("a principal is local or from a domain")
			}
			if seen[key] {
				return fmt.Errorf("%s %s is listed twice", p.Kind, p.Name)
			}
			seen[key] = true
		}
	}
	return nil
}

// directoryNameRe is the form of a domain account or group, as the agent takes it (contract 1.14).
var directoryNameRe = regexp.MustCompile(`^[A-Z][A-Z0-9-]{0,14}\\[A-Za-z0-9](?:[A-Za-z0-9._-]| [A-Za-z0-9._-]){0,63}$`)

// Directory is the account directory of a paid edition, set by its module when the backend
// starts; nil in the Base edition, which then accepts no domain principal.
type Directory interface {
	// Workgroup is the workgroup of the domain the host is a member of, "" when it is not (the backend's own record,
	// no call to the host).
	Workgroup(ctx context.Context) string
	// Resolve checks on the host that the directory knows a user or group and returns its name as the directory
	// spells it; an error wrapping ErrUnknownPrincipal when it does not.
	Resolve(ctx context.Context, kind, name string) (string, error)
}

// Dir is the account directory of the edition, nil in Base.
var Dir Directory

// ErrUnknownPrincipal is a domain user or group the directory does not know, or one of another workgroup.
var ErrUnknownPrincipal = errors.New("unknown domain principal")

// Workgroup is the joined workgroup, "" without a directory or a membership.
func Workgroup(ctx context.Context) string {
	if Dir == nil {
		return ""
	}
	return Dir.Workgroup(ctx)
}

// InWorkgroup reports whether p is a domain principal of the workgroup wg ("" matches nothing).
func InWorkgroup(p Principal, wg string) bool {
	pre, _, ok := strings.Cut(p.Name, `\`)
	return p.Source == "domain" && ok && wg != "" && strings.EqualFold(pre, wg)
}

// CheckDirectory resolves every domain principal of the lists through the directory and replaces its name with the
// directory's spelling. Without a directory or a membership, or for another workgroup, it is ErrUnknownPrincipal.
func CheckDirectory(ctx context.Context, lists ...[]Principal) error {
	wg := Workgroup(ctx)
	for _, l := range lists {
		for i := range l {
			if l[i].Source != "domain" {
				continue
			}
			if !InWorkgroup(l[i], wg) {
				return fmt.Errorf("%w: %s", ErrUnknownPrincipal, l[i].Name)
			}
			name, err := Dir.Resolve(ctx, l[i].Kind, l[i].Name)
			if err != nil {
				return err
			}
			l[i].Name = name
		}
	}
	return nil
}

// DirectoryEntries are the smb.share.prepare entries of a share's domain principals of the workgroup wg:
// read-write for the rw list unless the share is read-only, read-only otherwise; the rw list wins.
func DirectoryEntries(s Share, wg string) []map[string]string {
	out := []map[string]string{}
	seen := map[string]bool{}
	for _, l := range []struct {
		list []Principal
		mode string
	}{{s.RW, "rw"}, {s.RO, "ro"}} {
		for _, p := range l.list {
			key := p.Kind + "/" + strings.ToUpper(p.Name)
			if !InWorkgroup(p, wg) || seen[key] {
				continue
			}
			seen[key] = true
			mode := l.mode
			if s.ReadOnly {
				mode = "ro"
			}
			out = append(out, map[string]string{"kind": p.Kind, "name": p.Name, "access": mode})
		}
	}
	return out
}

// SameDirectoryAccess reports whether two versions of a share give their domain principals the same root ACL.
func SameDirectoryAccess(a, b Share, wg string) bool {
	x, y := DirectoryEntries(a, wg), DirectoryEntries(b, wg)
	return slices.EqualFunc(x, y, func(m, n map[string]string) bool {
		return m["kind"] == n["kind"] && m["name"] == n["name"] && m["access"] == n["access"]
	})
}

// PutShare creates or replaces a share. The name is the key and is not case sensitive, as in Samba. The GIDs
// are written when the row is created and never changed afterwards.
func PutShare(ctx context.Context, db *sql.DB, s Share) error {
	for _, l := range []*[]Principal{&s.RW, &s.RO} {
		if *l == nil {
			*l = []Principal{}
		}
	}
	raw, _ := json.Marshal(s)
	_, err := db.ExecContext(ctx, `INSERT INTO shares (name, dataset, config, rw_gid, ro_gid) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET name = excluded.name, dataset = excluded.dataset, config = excluded.config`,
		s.Name, s.Dataset, string(raw), s.RWGID, s.ROGID)
	return err
}

// PutExport creates or replaces the export of a dataset.
func PutExport(ctx context.Context, db *sql.DB, e Export) error {
	raw, _ := json.Marshal(e)
	_, err := db.ExecContext(ctx, `INSERT INTO nfs_exports (dataset, config) VALUES (?, ?)
		ON CONFLICT (dataset) DO UPDATE SET config = excluded.config`, e.Dataset, string(raw))
	return err
}

// DeleteShare removes one share; a missing one is not an error.
func DeleteShare(ctx context.Context, db *sql.DB, name string) error {
	_, err := db.ExecContext(ctx, `DELETE FROM shares WHERE name = ?`, name)
	return err
}

// DeleteExport removes the export of a dataset.
func DeleteExport(ctx context.Context, db *sql.DB, dataset string) error {
	_, err := db.ExecContext(ctx, `DELETE FROM nfs_exports WHERE dataset = ?`, dataset)
	return err
}

// FindShare returns the share with that name (any case), or nil.
func FindShare(shares []Share, name string) *Share {
	for i := range shares {
		if strings.EqualFold(shares[i].Name, name) {
			return &shares[i]
		}
	}
	return nil
}

// Forget removes a deleted local user or group from every share.
func Forget(ctx context.Context, db *sql.DB, name string, group bool) error {
	shares, err := Shares(ctx, db)
	if err != nil {
		return err
	}
	kind := "user"
	if group {
		kind = "group"
	}
	gone := Principal{Kind: kind, Source: "local", Name: name}
	for _, s := range shares {
		before := len(s.RW) + len(s.RO)
		s.RW = slices.DeleteFunc(s.RW, func(p Principal) bool { return p == gone })
		s.RO = slices.DeleteFunc(s.RO, func(p Principal) bool { return p == gone })
		if len(s.RW)+len(s.RO) != before {
			if err := PutShare(ctx, db, s); err != nil {
				return err
			}
		}
	}
	return nil
}

// Uses returns the shares and exported datasets that sit on root or on a dataset below it.
func Uses(ctx context.Context, db *sql.DB, root string) (shares, exports []string, err error) {
	shares, exports = []string{}, []string{} // never null in JSON
	under := func(ds string) bool { return ds == root || strings.HasPrefix(ds, root+"/") }
	all, err := Shares(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	for _, s := range all {
		if under(s.Dataset) {
			shares = append(shares, s.Name)
		}
	}
	ex, err := Exports(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range ex {
		if under(e.Dataset) {
			exports = append(exports, e.Dataset)
		}
	}
	return shares, exports, nil
}

// agentShare is a share in the shape of the agent contract (smb.config.apply): the Samba lists, the second
// layer above the file system ACLs.
func agentShare(s Share, subnets map[string]string, wg string) (map[string]any, error) {
	lists := map[string][]string{"rw_users": {}, "ro_users": {}, "rw_groups": {}, "ro_groups": {}}
	for prefix, l := range map[string][]Principal{"rw_": s.RW, "ro_": s.RO} {
		for _, p := range l {
			// A domain principal is rendered only while the host is a member of its workgroup: the agent refuses
			// the name otherwise, and it stays stored for a new join.
			if p.Source != "local" && !InWorkgroup(p, wg) {
				continue
			}
			lists[prefix+p.Kind+"s"] = append(lists[prefix+p.Kind+"s"], p.Name)
		}
	}
	m := map[string]any{"name": s.Name, "dataset": s.Dataset, "read_only": s.ReadOnly, "hidden": s.Hidden,
		"guest": s.Guest, "recycle": s.Recycle, "previous_versions": s.PreviousVersions,
		"time_machine": s.TimeMachine, "time_machine_max_gb": s.TimeMachineMaxGB}
	if s.Guest {
		// The guest account reads through the share's read-only group.
		_, m["guest_group"] = ShareGroups(s.Name)
	}
	if s.Comment != "" {
		m["comment"] = s.Comment
	}
	for k, v := range lists {
		m[k] = v
	}
	if len(s.Networks) > 0 {
		if err := checkIDs(subnets, s.Networks); err != nil {
			return nil, fmt.Errorf("share %s: %w", s.Name, err)
		}
		allow := make([]string, 0, len(s.Networks))
		for _, id := range s.Networks {
			allow = append(allow, subnets[id])
		}
		m["hosts_allow"] = allow
	}
	return m, nil
}

// account is a NAS user and the groups the host account should have.
type account struct {
	id      int64
	name    string
	applied []string
	want    []string
}

// accounts computes the supplementary groups of every NAS user: its own groups plus the share groups it gets
// directly or through a group. Read-write wins over read-only.
func accounts(ctx context.Context, db *sql.DB, shares []Share) ([]account, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, username, COALESCE(host_groups, '') FROM users WHERE nas_uid IS NOT NULL ORDER BY username`)
	if err != nil {
		return nil, err
	}
	var out []account
	for rows.Next() {
		var a account
		var applied string
		if err := rows.Scan(&a.id, &a.name, &applied); err != nil {
			rows.Close()
			return nil, err
		}
		if applied != "" {
			_ = json.Unmarshal([]byte(applied), &a.applied)
		}
		out = append(out, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	member := map[string][]string{} // user -> own groups
	mrows, err := db.QueryContext(ctx, `SELECT u.username, ug.group_name FROM user_groups ug JOIN users u ON u.id = ug.user_id`)
	if err != nil {
		return nil, err
	}
	for mrows.Next() {
		var u, g string
		if err := mrows.Scan(&u, &g); err != nil {
			mrows.Close()
			return nil, err
		}
		member[u] = append(member[u], g)
	}
	mrows.Close()
	for i := range out {
		a := &out[i]
		set := map[string]bool{}
		for _, g := range member[a.name] {
			set[g] = true
		}
		has := func(l []Principal) bool {
			return slices.ContainsFunc(l, func(p Principal) bool {
				return p.Source == "local" && ((p.Kind == "user" && p.Name == a.name) ||
					(p.Kind == "group" && slices.Contains(member[a.name], p.Name)))
			})
		}
		for _, s := range shares {
			rw, ro := ShareGroups(s.Name)
			switch {
			case has(s.RW) && !s.ReadOnly:
				set[rw] = true
			case has(s.RW) || has(s.RO):
				set[ro] = true
			}
		}
		a.want = []string{}
		for g := range set {
			a.want = append(a.want, g)
		}
		sort.Strings(a.want)
	}
	return out, nil
}

// ignoreExists treats "already exists" from the agent as success (the group is there from an earlier run).
func ignoreExists(err error) error {
	if err != nil && strings.Contains(err.Error(), "already_exists") {
		return nil
	}
	return err
}

// CreateShareGroups makes the two host groups of a share and gives its dataset root their ACLs.
func CreateShareGroups(ctx context.Context, call Caller, s Share) error {
	rw, ro := ShareGroups(s.Name)
	// Lowest GID first: the agent refuses a GID at or below the highest one it ever made, so the group with
	// the higher number must never be created first (a map's order is random).
	groups := []struct {
		name string
		gid  int
	}{{rw, s.RWGID}, {ro, s.ROGID}}
	if groups[1].gid < groups[0].gid {
		groups[0], groups[1] = groups[1], groups[0]
	}
	for _, g := range groups {
		name, gid := g.name, g.gid
		if err := ignoreExists(callErr(call(ctx, "users.group.create", map[string]any{"name": name, "gid": gid}))); err != nil {
			return err
		}
	}
	return PrepareShare(ctx, call, s)
}

// PrepareShare gives the dataset root of a share the owner, mode and ACLs of a share, with the entries of its domain
// principals of the joined workgroup (smb.share.prepare replaces the ACL of the root only; idempotent).
func PrepareShare(ctx context.Context, call Caller, s Share) error {
	rw, ro := ShareGroups(s.Name)
	p := map[string]any{"dataset": s.Dataset, "rw_group": rw, "ro_group": ro}
	if d := DirectoryEntries(s, Workgroup(ctx)); len(d) > 0 {
		p["directory"] = d
	}
	_, err := call(ctx, "smb.share.prepare", p)
	return err
}

// DeleteShareGroups removes the host groups of a deleted share; their GIDs are not handed out again.
func DeleteShareGroups(ctx context.Context, call Caller, share string) error {
	rw, ro := ShareGroups(share)
	var errs []error
	for _, g := range []string{rw, ro} {
		if _, err := call(ctx, "users.group.delete", map[string]string{"name": g, "confirm_name": g}); err != nil &&
			!strings.Contains(err.Error(), "not_found") {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func callErr(_ json.RawMessage, err error) error { return err }

// Apply sends the whole desired state to the agent: the group memberships of every NAS user, then Samba, then
// NFS. force re-creates the share groups and re-applies every membership ("Re-apply configuration" on a
// reinstalled host). A user whose memberships changed loses its SMB sessions: Samba reads the groups only when
// a session starts. Samba and NFS replace their live file only after it was checked.
func Apply(ctx context.Context, db *sql.DB, call Caller, force bool) error {
	if call == nil {
		return errors.New("no host agent is configured")
	}
	shares, err := Shares(ctx, db)
	if err != nil {
		return err
	}
	if force {
		for _, s := range shares {
			if err := CreateShareGroups(ctx, call, s); err != nil {
				return err
			}
		}
	}
	accs, err := accounts(ctx, db, shares)
	if err != nil {
		return err
	}
	var changed []string
	for _, a := range accs {
		if !force && a.applied != nil && slices.Equal(a.applied, a.want) {
			continue
		}
		if _, err := call(ctx, "users.user.update", map[string]any{"name": a.name, "groups": a.want}); err != nil {
			return err
		}
		raw, _ := json.Marshal(a.want)
		if _, err := db.ExecContext(ctx, `UPDATE users SET host_groups = ? WHERE id = ?`, string(raw), a.id); err != nil {
			return err
		}
		if a.applied != nil && !slices.Equal(a.applied, a.want) {
			changed = append(changed, a.name)
		}
	}
	smb, nfs, err := models(ctx, db, shares)
	if err != nil {
		return err
	}
	if _, err := call(ctx, "smb.config.apply", smb); err != nil {
		return err
	}
	if _, err := call(ctx, "nfs.exports.apply", nfs); err != nil {
		return err
	}
	return CloseSessions(ctx, call, changed...)
}

// Models returns the parameters of smb.config.apply and nfs.exports.apply for the stored state, as Apply sends
// them (the drift check sends them again with check: true).
func Models(ctx context.Context, db *sql.DB) (smb, nfs map[string]any, err error) {
	shares, err := Shares(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	return models(ctx, db, shares)
}

// WormSource returns the grace period of each share that is write-once as a whole, by share name. The
// module guard sets it; nil means no share is. A Time Machine share is never made write-once.
var WormSource func(ctx context.Context, db *sql.DB) (map[string]int, error)

func models(ctx context.Context, db *sql.DB, shares []Share) (smb, nfs map[string]any, err error) {
	worm := map[string]int{}
	if WormSource != nil {
		if worm, err = WormSource(ctx, db); err != nil {
			return nil, nil, err
		}
	}
	net, _, err := LoadNetModel(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	// A share or export limited to a network that is gone fails the whole apply: dropping the limit would widen access.
	subnets := net.Subnets()
	model := make([]map[string]any, 0, len(shares))
	byDataset := map[string]string{}
	wg := Workgroup(ctx)
	for _, s := range shares {
		m, err := agentShare(s, subnets, wg)
		if err != nil {
			return nil, nil, err
		}
		if g := worm[s.Name]; g > 0 && !s.TimeMachine {
			m["worm_grace_seconds"] = g
		}
		model = append(model, m)
		byDataset[s.Dataset], _ = ShareGroups(s.Name)
	}
	exports, err := Exports(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	ex := make([]map[string]any, 0, len(exports))
	for _, e := range exports {
		clients := make([]Client, 0, len(e.Clients))
		for _, c := range e.Clients {
			if c.Network != "" {
				if err := checkIDs(subnets, []string{c.Network}); err != nil {
					return nil, nil, fmt.Errorf("export %s: %w", e.Dataset, err)
				}
				c = Client{Client: subnets[c.Network], Access: c.Access}
			}
			clients = append(clients, c)
		}
		m := map[string]any{"dataset": e.Dataset, "squash": e.Squash, "clients": clients}
		// An all-squash client writes as the read-write group of the share on the same dataset.
		if g := byDataset[e.Dataset]; g != "" && e.Squash == "all" {
			m["group"] = g
		}
		ex = append(ex, m)
	}
	return map[string]any{"shares": model}, map[string]any{"exports": ex}, nil
}

// CloseSessions ends every SMB session of the named users.
func CloseSessions(ctx context.Context, call Caller, users ...string) error {
	if len(users) == 0 {
		return nil
	}
	raw, err := call(ctx, "smb.sessions.list", nil)
	if err != nil {
		return err
	}
	var list struct {
		Sessions []struct {
			PID  int    `json:"pid"`
			User string `json:"user"`
		} `json:"sessions"`
	}
	_ = json.Unmarshal(raw, &list)
	var errs []error
	for _, se := range list.Sessions {
		if slices.Contains(users, se.User) {
			if _, err := call(ctx, "smb.session.kill", map[string]int{"pid": se.PID}); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
