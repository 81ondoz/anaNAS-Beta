// SPDX-License-Identifier: AGPL-3.0-only

package smb

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/directory"
	"github.com/81ondoz/ananas/agent/internal/guardstate"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
	nasnet "github.com/81ondoz/ananas/agent/ops/net"
	"github.com/81ondoz/ananas/agent/ops/zfs"
)

const (
	confPath      = "/etc/samba/smb.conf"
	candidatePath = "/etc/ananas/samba/candidate.conf"
	backupPath    = "/etc/ananas/backup/smb.conf.orig"
	// Header is the first line of every file the agent generates.
	Header = "# Managed by anaNAS. Do not edit: changes are overwritten.\n"
	// GuestAccount is the host account Samba maps a guest to (made by the package).
	GuestAccount = "ananas-guest"
	// MountCheckCommand is the fixed command of the mount check; the dataset name is its only argument.
	MountCheckCommand = "/opt/ananas/bin/ananas-agent mountcheck"
)

// ShareModel is one share as the backend describes it.
type ShareModel struct {
	Name     string `json:"name"`
	Dataset  string `json:"dataset"`
	Comment  string `json:"comment"`
	ReadOnly bool   `json:"read_only"`
	Hidden   bool   `json:"hidden"`
	Guest    bool   `json:"guest"`
	// GuestGroup is the share's read-only host group, required with Guest: the guest account is made a member, so
	// it reads the share through the file system ACLs like any reader.
	GuestGroup       string   `json:"guest_group,omitempty"`
	RWUsers          []string `json:"rw_users"`
	ROUsers          []string `json:"ro_users"`
	RWGroups         []string `json:"rw_groups"`
	ROGroups         []string `json:"ro_groups"`
	Recycle          bool     `json:"recycle"`
	PreviousVersions bool     `json:"previous_versions"`
	TimeMachine      bool     `json:"time_machine"`
	TimeMachineMaxGB int      `json:"time_machine_max_gb"`
	// HostsAllow limits the share to the NAS networks chosen for it; empty admits every network.
	HostsAllow []string `json:"hosts_allow,omitempty"`
	// WormGraceSeconds makes the share write-once (contract 1.13,): vfs_worm refuses to change, rename or
	// delete a file whose last change is older than this; 0 is off. The guard sets the immutable flag after it too.
	WormGraceSeconds int `json:"worm_grace_seconds,omitempty"`
}

// Model is the whole Samba configuration.
type Model struct {
	Workgroup string       `json:"workgroup"`
	Shares    []ShareModel `json:"shares"`
	// Check compares the rendered file with the live one and writes nothing (drift detection).
	Check bool `json:"check,omitempty"`
}

// reserved are section names with a meaning of their own in Samba.
var reserved = map[string]bool{"global": true, "homes": true, "printers": true, "print$": true, "ipc$": true}

func badParams() error { return apierr.New(apierr.InvalidParams, "invalid parameters") }

// principal renders one user or group name for valid users, read list and write list: a local name as it is, a
// directory name ("WORKGROUP\name", only while the host is a member) in quotes, since it may hold a space.
func principal(name string, member bool) (string, error) {
	if directory.IsName(name) {
		if !member {
			return "", apierr.New(apierr.InvalidParams, "directory accounts need the host to be a member of a domain")
		}
		return `"` + name + `"`, nil
	}
	if err := validate.AccountName(name); err != nil {
		return "", err
	}
	return name, nil
}

// principals renders users and groups ("@group") for valid users, read list and write list.
func principals(users, groups []string, member bool) ([]string, error) {
	var out []string
	for _, u := range users {
		p, err := principal(u, member)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	for _, g := range groups {
		p, err := principal(g, member)
		if err != nil {
			return nil, err
		}
		out = append(out, "@"+p)
	}
	return out, nil
}

// Render writes smb.conf for the model of a standalone server. paths maps each dataset to its mountpoint. Every
// value written comes from a closed set or was checked against a pattern: the file holds no free text.
func Render(m Model, paths map[string]string) (string, error) {
	return RenderMember(m, paths, directory.SMB{}, false)
}

// RenderMember is Render with the additions of a domain member (agent/internal/directory): its [global] lines and
// share VFS modules, each checked here; member also admits directory names in the access lists.
func RenderMember(m Model, paths map[string]string, x directory.SMB, member bool) (string, error) {
	global, err := memberGlobal(x.Global)
	if err != nil {
		return "", err
	}
	for _, v := range x.ShareVFS {
		if v != "acl_xattr" {
			return "", apierr.New(apierr.Internal, "share VFS module %q is not allowed", v)
		}
	}
	guest := false
	seen := map[string]bool{}
	for _, s := range m.Shares {
		key := strings.ToLower(s.Name)
		if reserved[key] || seen[key] {
			return "", apierr.New(apierr.InvalidParams, "share name %q is reserved or used twice", s.Name)
		}
		seen[key] = true
		guest = guest || s.Guest
	}
	workgroup := m.Workgroup
	if workgroup == "" {
		workgroup = "WORKGROUP"
	}
	var b strings.Builder
	line := func(key, value string) { fmt.Fprintf(&b, "\t%s = %s\n", key, value) }
	// gline writes a [global] line, the member's value instead of the core's when it has one.
	gline := func(key, value string) {
		if v, ok := global[key]; ok {
			value = v
			delete(global, key)
		}
		line(key, value)
	}
	yesNo := func(v bool) string {
		if v {
			return "yes"
		}
		return "no"
	}
	b.WriteString(Header + "[global]\n")
	gline("workgroup", workgroup)
	line("server string", "%h")
	gline("server role", "standalone server")
	gline("security", "user")
	line("passdb backend", "tdbsam")
	line("server min protocol", "SMB3")
	// A guest cannot sign: signing is mandatory unless a share admits guests.
	if guest {
		line("map to guest", "Bad User")
		line("guest account", GuestAccount)
		line("server signing", "default")
	} else {
		line("map to guest", "Never")
		line("server signing", "mandatory")
	}
	line("disable netbios", "yes")
	line("smb ports", "445")
	line("load printers", "no")
	line("printing", "bsd")
	line("printcap name", "/dev/null")
	line("disable spoolss", "yes")
	line("usershare max shares", "0")
	line("logging", "file")
	line("log file", "/var/log/samba/log.%m")
	line("max log size", "1000")
	line("ea support", "yes")
	line("fruit:metadata", "stream")
	line("fruit:model", "MacSamba")
	line("fruit:posix_rename", "yes")
	line("fruit:veto_appledouble", "no")
	line("fruit:nfs_aces", "no")
	line("fruit:wipe_intentionally_left_blank_rfork", "yes")
	line("fruit:delete_empty_adfiles", "yes")
	// The audit the ransomware guard reads on the host: every open, rename and delete of an SMB client, to
	// the journal (syslog identifier smbd_audit). Failures too, so a write refused on a read-only canary counts.
	line("full_audit:prefix", "ananas|%u|%I|%S")
	line("full_audit:success", "create_file renameat unlinkat")
	line("full_audit:failure", "create_file renameat unlinkat")
	line("full_audit:facility", "LOCAL5")
	line("full_audit:priority", "NOTICE")
	for _, kv := range x.Global {
		if _, ok := global[kv[0]]; ok {
			line(kv[0], kv[1])
		}
	}
	// The accounts the ransomware guard blocked: refused by Samba itself, local and directory ones alike.
	line("include", BlockedConf)
	// The NAS name and the addresses the services listen on (agent/ops/net); last, so they win.
	line("include", nasnet.BindConf)

	for _, s := range m.Shares {
		path := paths[s.Dataset]
		// The dataset name reaches a shell through "root preexec": only the strict ZFS name syntax passes.
		if _, err := validate.DatasetName(s.Dataset); err != nil || path == "" {
			return "", apierr.New(apierr.NotFound, "dataset does not exist")
		}
		rw, err := principals(s.RWUsers, s.RWGroups, member)
		if err != nil {
			return "", err
		}
		ro, err := principals(s.ROUsers, s.ROGroups, member)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "\n[%s]\n", s.Name)
		line("path", path)
		if s.Comment != "" {
			line("comment", s.Comment)
		}
		if len(s.HostsAllow) > 0 {
			allow := make([]string, 0, len(s.HostsAllow))
			for _, h := range s.HostsAllow {
				p, err := netip.ParsePrefix(h)
				if err != nil || !p.Addr().Is4() || p.Bits() < 8 {
					return "", apierr.New(apierr.InvalidParams, "share %q: hosts_allow takes IPv4 subnets", s.Name)
				}
				allow = append(allow, p.Masked().String())
			}
			line("hosts allow", strings.Join(allow, " "))
		}
		line("browseable", yesNo(!s.Hidden))
		line("guest ok", yesNo(s.Guest))
		// Read-only for everybody, then the write list lifts it for the users allowed to write.
		line("read only", "yes")
		switch {
		case s.Guest:
		case len(rw)+len(ro) == 0:
			// An empty "valid users" would mean everybody: a share given to nobody is switched off.
			line("available", "no")
		default:
			line("valid users", strings.Join(append(append([]string{}, rw...), ro...), " "))
		}
		if !s.ReadOnly && len(rw) > 0 {
			line("write list", strings.Join(rw, " "))
		}
		// Access is decided by the file system: new files take the default ACLs of the share root.
		line("inherit acls", "yes")
		// The share is served only while its dataset is mounted; a failing check refuses the connection.
		line("root preexec", MountCheckCommand+" "+s.Dataset)
		line("root preexec close", "yes")
		switch {
		case s.WormGraceSeconds == 0:
		case s.WormGraceSeconds < 60 || s.WormGraceSeconds > 315360000:
			return "", apierr.New(apierr.InvalidParams, "share %q: the write-once grace period is 60 seconds to 10 years", s.Name)
		case s.TimeMachine:
			return "", apierr.New(apierr.InvalidParams, "share %q: a Time Machine share cannot be write-once", s.Name)
		}
		vfs := []string{}
		if s.WormGraceSeconds > 0 {
			// worm right after full_audit: a refused change is still audited (a canary write blocks even when refused).
			vfs = append(vfs, "worm")
		}
		// A member keeps the Windows ACLs in an extended attribute and maps them to POSIX ACLs.
		vfs = append(vfs, x.ShareVFS...)
		if s.Recycle {
			vfs = append(vfs, "recycle")
		}
		if s.PreviousVersions {
			vfs = append(vfs, "shadow_copy2")
		}
		// full_audit first: it sees what the client asked for, before recycle turns a delete into a rename.
		line("vfs objects", strings.Join(append(append([]string{"full_audit"}, vfs...), "catia", "fruit", "streams_xattr"), " "))
		if s.WormGraceSeconds > 0 {
			line("worm:grace_period", strconv.Itoa(s.WormGraceSeconds))
		}
		if s.Recycle {
			line("recycle:repository", ".recycle/%U")
			line("recycle:keeptree", "yes")
			line("recycle:versions", "yes")
			line("recycle:touch", "yes")
			line("recycle:directory_mode", "0770")
		}
		if s.PreviousVersions {
			// Scheduled snapshots are ananas-<class>-YYYYMMDD-HHMM in UTC. The delimiter must occur once in the
			// name and start the format: "-20" does until the year 2100.
			line("shadow:snapdir", ".zfs/snapshot")
			line("shadow:sort", "desc")
			line("shadow:localtime", "no")
			line("shadow:snapprefix", "^ananas-\\(hourly\\|daily\\|weekly\\|monthly\\)$")
			line("shadow:delimiter", "-20")
			line("shadow:format", "-%Y%m%d-%H%M")
		}
		if s.TimeMachine {
			line("fruit:time machine", "yes")
			if s.TimeMachineMaxGB > 0 {
				line("fruit:time machine max size", strconv.Itoa(s.TimeMachineMaxGB)+"G")
			}
		}
	}
	return b.String(), nil
}

type applyResult struct {
	Shares   int      `json:"shares"`
	Reloaded bool     `json:"reloaded"`
	Changed  []string `json:"changed,omitempty"`
}

func (d Deps) configApply(ctx context.Context, raw json.RawMessage) (any, error) {
	var m Model
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, badParams()
	}
	datasets := make([]string, 0, len(m.Shares))
	for _, s := range m.Shares {
		datasets = append(datasets, s.Dataset)
	}
	guests, err := d.guestShareGroups(m)
	if err != nil {
		return nil, err
	}
	paths, err := zfs.ShareRoots(ctx, d.Sys, d.Pools, datasets)
	if err != nil {
		return nil, err
	}
	x, err := directory.SMBLines(d.Sys.Files)
	if err != nil {
		return nil, err
	}
	conf, err := RenderMember(m, paths, x, directory.Member(d.Sys.Files))
	if err != nil {
		return nil, err
	}
	if m.Check {
		res := applyResult{Shares: len(m.Shares), Changed: []string{}}
		if live, err := sysexec.ReadFile(d.Sys.Files, confPath, 1<<20); err != nil || string(live) != conf {
			res.Changed = append(res.Changed, confPath)
		}
		return res, nil
	}
	// Keep the configuration found on the host the first time, before anything is replaced.
	if old, err := sysexec.ReadFile(d.Sys.Files, confPath, 1<<20); err == nil && !strings.HasPrefix(string(old), Header) {
		if _, err := fs.Stat(d.Sys.Files, strings.TrimPrefix(backupPath, "/")); err != nil {
			if err := d.Sys.Write.WriteFile(backupPath, old, 0o600); err != nil {
				return nil, apierr.New(apierr.Internal, "cannot save the previous smb.conf")
			}
		}
	}
	// smb.conf includes the binding of the NAS networks: it must exist for testparm and smbd.
	if _, err := fs.Stat(d.Sys.Files, strings.TrimPrefix(nasnet.BindConf, "/")); err != nil {
		if err := d.Sys.Write.WriteFile(nasnet.BindConf, []byte(nasnet.Header), 0o644); err != nil {
			return nil, apierr.New(apierr.Internal, "cannot write the binding of the NAS networks")
		}
	}
	// smb.conf includes the accounts the guard blocked: from its state, or the file as it is when the state cannot
	// be read (the fs and smb operations refuse every account then).
	if blocked, err := BlockedAccounts(d.Sys.Files); err == nil {
		if err := d.Sys.Write.WriteFile(BlockedConf, []byte(RenderBlocked(blocked)), 0o644); err != nil {
			return nil, apierr.New(apierr.Internal, "cannot write the blocked accounts of Samba")
		}
	} else if _, err := fs.Stat(d.Sys.Files, strings.TrimPrefix(BlockedConf, "/")); err != nil {
		if err := d.Sys.Write.WriteFile(BlockedConf, []byte(Header), 0o644); err != nil {
			return nil, apierr.New(apierr.Internal, "cannot write the blocked accounts of Samba")
		}
	}
	if err := d.Sys.Write.WriteFile(candidatePath, []byte(conf), 0o644); err != nil {
		return nil, apierr.New(apierr.Internal, "cannot write the candidate configuration")
	}
	if _, err := sysexec.Op(ctx, d.Sys.Exec, "testparm", "-s", candidatePath); err != nil {
		return nil, err // the live file is untouched
	}
	if err := d.guestGroups(ctx, guests); err != nil {
		return nil, err
	}
	if err := d.Sys.Write.WriteFile(confPath, []byte(conf), 0o644); err != nil {
		return nil, apierr.New(apierr.Internal, "cannot write smb.conf")
	}
	// The model is kept so a change of the member state renders the same shares again (Reapply).
	if data, err := json.Marshal(m); err == nil {
		_ = d.Sys.Write.WriteFile(ModelPath, data, 0o600)
	}
	// The Time Machine records of the NAS name follow the shares; a failure there does not undo smb.conf.
	_ = nasnet.Publish(ctx, d.Sys)
	// A stopped smbd reads the file when it starts: a failed reload is reported, not fatal.
	_, err = sysexec.Op(ctx, d.Sys.Exec, "smbcontrol", "smbd", "reload-config")
	return applyResult{Shares: len(m.Shares), Reloaded: err == nil}, nil
}

// guestShareGroups lists the read-only groups of the guest shares; each must be an anaNAS group, and the guest
// account must exist when a share admits guests.
func (d Deps) guestShareGroups(m Model) ([]string, error) {
	var out []string
	for _, s := range m.Shares {
		if !s.Guest {
			continue
		}
		if s.GuestGroup == "" {
			return nil, apierr.New(apierr.InvalidParams, "share %q admits guests but names no guest_group", s.Name)
		}
		// Only the share's own read-only group (names it <share>-ro): any other managed group would let a
		// guest read what that group reads, another share's files or a write group's.
		if s.GuestGroup != strings.ToLower(s.Name)+"-ro" {
			return nil, apierr.New(apierr.InvalidParams, "share %q: guest_group must be its own read-only group", s.Name)
		}
		if err := validate.Managed(d.Sys.Files, "etc/group", s.GuestGroup); err != nil {
			return nil, err
		}
		if !slices.Contains(out, s.GuestGroup) {
			out = append(out, s.GuestGroup)
		}
	}
	if _, ok := validate.AccountID(d.Sys.Files, "etc/passwd", GuestAccount); !ok && len(out) > 0 {
		return nil, apierr.New(apierr.Internal, "the guest account %s is missing (reinstall ananas-agent)", GuestAccount)
	}
	return out, nil
}

// guestGroups makes the guest account a member of exactly the groups given (none when no share admits guests),
// so a guest reads what the share's readers read and nothing once the share stops admitting guests.
func (d Deps) guestGroups(ctx context.Context, groups []string) error {
	if _, ok := validate.AccountID(d.Sys.Files, "etc/passwd", GuestAccount); !ok {
		return nil
	}
	sort.Strings(groups)
	_, err := sysexec.Op(ctx, d.Sys.Exec, "usermod", "-G", strings.Join(groups, ","), GuestAccount)
	return err
}

type prepareResult struct {
	Dataset  string `json:"dataset"`
	Path     string `json:"path"`
	Prepared bool   `json:"prepared"`
}

// ACLSpec is the access and default ACL of a share root: the owner root, the two share groups, nobody
// else. The owning group of new files gets nothing, so a file created by a user carries no access through the
// user's primary group.
func ACLSpec(rwGroup, roGroup string) string {
	entries := fmt.Sprintf("g:%s:rwx,g:%s:r-x,m::rwx", rwGroup, roGroup)
	return "u::rwx,g::---,o::---," + entries + ",d:u::rwx,d:g::---,d:o::---," +
		strings.ReplaceAll(strings.ReplaceAll(entries, "g:", "d:g:"), "m::", "d:m::")
}

// sharePrepare gives a dataset root the owner, mode and ACLs of a share: root:root 0770, read-write for
// rw_group, read-only for ro_group, the same as default ACLs for everything created below. Only the root folder
// is changed: existing files keep their owners and permissions. It is idempotent.
func (d Deps) sharePrepare(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		Dataset   string           `json:"dataset"`
		RWGroup   string           `json:"rw_group"`
		ROGroup   string           `json:"ro_group"`
		Directory []DirectoryEntry `json:"directory"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badParams()
	}
	for _, g := range []string{p.RWGroup, p.ROGroup} {
		if err := validate.Managed(d.Sys.Files, "etc/group", g); err != nil {
			return nil, err
		}
	}
	if p.RWGroup == p.ROGroup {
		return nil, badParams()
	}
	paths, err := zfs.ShareRoots(ctx, d.Sys, d.Pools, []string{p.Dataset})
	if err != nil {
		return nil, err
	}
	path := paths[p.Dataset]
	// Extended attributes in the inode and POSIX ACLs: what Samba needs for streams, macOS metadata and the
	// access rules.
	if _, err := sysexec.Op(ctx, d.Sys.Exec, "zfs", "set", "xattr=sa", "acltype=posixacl", p.Dataset); err != nil {
		return nil, err
	}
	if err := d.Sys.Write.Chown(path, 0, 0, 0o770); err != nil {
		return nil, apierr.New(apierr.Internal, "cannot set the owner of the folder")
	}
	// Directory users and groups (contract 1.14): resolved here, by name, into the reserved range; never a number
	// from the caller.
	extra, err := d.directoryACL(ctx, p.Directory)
	if err != nil {
		return nil, err
	}
	if _, err := sysexec.Op(ctx, d.Sys.Exec, "setfacl", "--set", ACLSpec(p.RWGroup, p.ROGroup)+extra, path); err != nil {
		return nil, err
	}
	return prepareResult{Dataset: p.Dataset, Path: path, Prepared: true}, nil
}

type userParams struct {
	Name     string `json:"name"`
	Password string `json:"password"`
	Enabled  bool   `json:"enabled"`
}

func (d Deps) user(raw json.RawMessage) (userParams, error) {
	var p userParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, badParams()
	}
	return p, validate.Managed(d.Sys.Files, "etc/passwd", p.Name)
}

type nameResult struct {
	Name string `json:"name"`
}

func (d Deps) userSetPassword(ctx context.Context, raw json.RawMessage) (any, error) {
	p, err := d.user(raw)
	if err != nil {
		return nil, err
	}
	if strings.ContainsAny(p.Password, "\n\r\x00") || len(p.Password) < 8 {
		return nil, badParams()
	}
	// -s reads the password twice from standard input; -a adds the account when it is new.
	ctx = sysexec.WithStdin(ctx, []byte(p.Password+"\n"+p.Password+"\n"))
	if _, err := sysexec.Op(ctx, d.Sys.Exec, "smbpasswd", "-s", "-a", p.Name); err != nil {
		return nil, apierr.New(apierr.ExecFailed, "smbpasswd failed") // its output may echo input: not passed on
	}
	// A blocked account may get a new password (the old one may be the attacker's), but stays disabled until the
	// release, also when -a has just made it again.
	if guardstate.CheckAccount(d.Sys.Files, p.Name) != nil {
		if _, err := sysexec.Op(ctx, d.Sys.Exec, "smbpasswd", "-d", p.Name); err != nil {
			return nil, apierr.New(apierr.ExecFailed, "the account is blocked by the guard and could not be kept disabled")
		}
	}
	return nameResult{Name: p.Name}, nil
}

func (d Deps) userSetEnabled(ctx context.Context, raw json.RawMessage) (any, error) {
	p, err := d.user(raw)
	if err != nil {
		return nil, err
	}
	// An account the ransomware guard blocked is enabled again only by guard.release.
	if p.Enabled {
		if err := guardstate.CheckAccount(d.Sys.Files, p.Name); err != nil {
			return nil, err
		}
	}
	flag := "-d"
	if p.Enabled {
		flag = "-e"
	}
	if _, err := sysexec.Op(ctx, d.Sys.Exec, "smbpasswd", flag, p.Name); err != nil {
		return nil, err
	}
	return nameResult{Name: p.Name}, nil
}

// Session is one open SMB session.
type Session struct {
	SessionID   string   `json:"session_id"`
	PID         int      `json:"pid"`
	User        string   `json:"user"`
	Machine     string   `json:"machine"`
	Address     string   `json:"address"`
	Dialect     string   `json:"dialect"`
	Encrypted   bool     `json:"encrypted"`
	Signed      bool     `json:"signed"`
	ConnectedAt string   `json:"connected_at"`
	Shares      []string `json:"shares"`
}

type degree struct {
	Degree string `json:"degree"`
}

// status is the part of "smbstatus -j" the agent reads (Samba 4.17 and later).
type status struct {
	Sessions map[string]struct {
		SessionID string `json:"session_id"`
		ServerID  struct {
			PID string `json:"pid"`
		} `json:"server_id"`
		Username      string `json:"username"`
		RemoteMachine string `json:"remote_machine"`
		Hostname      string `json:"hostname"`
		Dialect       string `json:"session_dialect"`
		CreationTime  string `json:"creation_time"`
		Encryption    degree `json:"encryption"`
		Signing       degree `json:"signing"`
	} `json:"sessions"`
	Tcons map[string]struct {
		Service   string `json:"service"`
		SessionID string `json:"session_id"`
	} `json:"tcons"`
}

// ParseSessions reads the output of "smbstatus -j".
func ParseSessions(data []byte) ([]Session, error) {
	var st status
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	shares := map[string][]string{}
	for _, t := range st.Tcons {
		if t.Service != "IPC$" {
			shares[t.SessionID] = append(shares[t.SessionID], t.Service)
		}
	}
	out := []Session{}
	for _, s := range st.Sessions {
		pid, _ := strconv.Atoi(s.ServerID.PID)
		// hostname is "ipv4:192.168.10.5:50294": keep the address.
		addr := s.Hostname
		if _, rest, ok := strings.Cut(addr, ":"); ok {
			addr = rest
			if i := strings.LastIndexByte(addr, ':'); i >= 0 {
				addr = addr[:i]
			}
		}
		sh := shares[s.SessionID]
		if sh == nil {
			sh = []string{}
		}
		sort.Strings(sh)
		out = append(out, Session{
			SessionID: s.SessionID, PID: pid, User: s.Username, Machine: s.RemoteMachine, Address: addr,
			Dialect: s.Dialect, Encrypted: s.Encryption.Degree != "none" && s.Encryption.Degree != "",
			Signed: s.Signing.Degree != "none" && s.Signing.Degree != "", ConnectedAt: s.CreationTime, Shares: sh,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out, nil
}

func (d Deps) sessions(ctx context.Context) ([]Session, error) {
	out, err := sysexec.Op(ctx, d.Sys.Exec, "smbstatus", "-j")
	if err != nil {
		return nil, err
	}
	s, err := ParseSessions(out)
	if err != nil {
		return nil, apierr.New(apierr.Internal, "unexpected output of smbstatus")
	}
	return s, nil
}

func (d Deps) sessionsList(ctx context.Context, _ json.RawMessage) (any, error) {
	s, err := d.sessions(ctx)
	if err != nil {
		return nil, err
	}
	return map[string][]Session{"sessions": s}, nil
}

// sessionKill stops the smbd process of a session. Only a process smbstatus lists can be named.
func (d Deps) sessionKill(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badParams()
	}
	list, err := d.sessions(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range list {
		if s.PID == p.PID {
			if _, err := sysexec.Op(ctx, d.Sys.Exec, "smbcontrol", strconv.Itoa(p.PID), "shutdown"); err != nil {
				return nil, err
			}
			return map[string]int{"pid": p.PID}, nil
		}
	}
	return nil, apierr.New(apierr.NotFound, "no session is served by that process")
}
