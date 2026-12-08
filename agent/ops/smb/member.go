// SPDX-License-Identifier: AGPL-3.0-only

package smb

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/directory"
	"github.com/81ondoz/ananas/agent/internal/guardstate"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

// BlockedConf holds the accounts the ransomware guard blocked, as "invalid users" in [global]. smb.conf
// includes it; the guard rewrites it at every block and release and smb.config.apply from the guard's state.
const BlockedConf = "/etc/ananas/samba/blocked.conf"

// memberKeys are the [global] keys a domain member may set, exactly; memberPrefixes the families it may set.
// Nothing that runs a program, includes a file or names a path to serve is in either.
var (
	memberKeys = []string{"workgroup", "realm", "security", "server role", "kerberos method", "template shell",
		"template homedir", "map acl inherit"}
	memberPrefixes = []string{"idmap config ", "winbind ", "acl_xattr:"}
	memberKeyRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 :_*.-]{0,63}$`)
	memberValueRe  = regexp.MustCompile(`^[A-Za-z0-9/][A-Za-z0-9 ._:/,+-]{0,127}$`)
)

// memberGlobal checks the [global] lines of a member and returns them by key.
func memberGlobal(lines [][2]string) (map[string]string, error) {
	out := map[string]string{}
	for _, kv := range lines {
		key, value := kv[0], kv[1]
		allowed := slices.Contains(memberKeys, key)
		for _, p := range memberPrefixes {
			allowed = allowed || strings.HasPrefix(key, p)
		}
		if !allowed || !memberKeyRe.MatchString(key) || !memberValueRe.MatchString(value) || strings.Contains(key, "exec") ||
			strings.Contains(key, "command") || strings.Contains(key, "script") {
			return nil, apierr.New(apierr.Internal, "smb.conf member line %q is not allowed", key)
		}
		if _, dup := out[key]; dup {
			return nil, apierr.New(apierr.Internal, "smb.conf member line %q given twice", key)
		}
		out[key] = value
	}
	return out, nil
}

// RenderBlocked writes the content of BlockedConf for the accounts in force: local names as they are, directory
// names quoted when directory.Quotable allows it. Any other name is left out: the guard blocks such an account
// by its share instead, and the fs and smb operations still refuse it.
func RenderBlocked(accounts []string) string {
	names := []string{}
	for _, a := range accounts {
		switch {
		case directory.Quotable(a):
			a = `"` + a + `"`
		case validate.AccountName(a) == nil:
		default:
			continue
		}
		if !slices.Contains(names, a) {
			names = append(names, a)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return Header
	}
	return Header + "\tinvalid users = " + strings.Join(names, " ") + "\n"
}

// BlockedAccounts lists the accounts of the incidents in force. A state that cannot be read gives nil and an error.
func BlockedAccounts(files fs.FS) ([]string, error) {
	s, err := guardstate.Read(files)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, in := range s.Active() {
		if in.Account != "" {
			out = append(out, in.Account)
			out = append(out, in.Names...)
		}
	}
	return out, nil
}

// WriteBlocked rewrites BlockedConf when it differs and asks smbd to read its configuration again; reload reports
// whether it did. The guard calls it with guardstate.Mu released.
func WriteBlocked(ctx context.Context, sys sysexec.System, accounts []string) (changed bool, err error) {
	content := RenderBlocked(accounts)
	if old, err := sysexec.ReadFile(sys.Files, BlockedConf, 1<<20); err == nil && string(old) == content {
		return false, nil
	}
	if err := sys.Write.WriteFile(BlockedConf, []byte(content), 0o644); err != nil {
		return false, apierr.New(apierr.Internal, "cannot write the blocked accounts of Samba")
	}
	// A stopped smbd reads the file when it starts.
	_, _ = sysexec.Op(ctx, sys.Exec, "smbcontrol", "smbd", "reload-config")
	return true, nil
}

// DirectoryEntry is a directory user or group given access to a share root (smb.share.prepare, contract 1.14).
type DirectoryEntry struct {
	Kind   string `json:"kind"`   // user or group
	Name   string `json:"name"`   // WORKGROUP\name
	Access string `json:"access"` // rw or ro
}

// directoryACL resolves the entries to numeric POSIX ACL entries, access and default: ",u:<uid>:rwx,d:u:<uid>:rwx".
// A group resolves to a GID and becomes a group entry, so its members get the access through the kernel
// point 7,).
func (d Deps) directoryACL(ctx context.Context, entries []DirectoryEntry) (string, error) {
	var b strings.Builder
	seen := map[string]bool{}
	for _, e := range entries {
		perm := map[string]string{"rw": "rwx", "ro": "r-x"}[e.Access]
		if perm == "" {
			return "", badParams()
		}
		var tag string
		var id int
		switch e.Kind {
		case "user":
			a, err := directory.User(ctx, d.Sys.Files, e.Name)
			if err != nil {
				return "", err
			}
			tag, id = "u", a.UID
		case "group":
			gid, err := directory.Group(ctx, d.Sys.Files, e.Name)
			if err != nil {
				return "", err
			}
			tag, id = "g", gid
		default:
			return "", badParams()
		}
		key := tag + ":" + strconv.Itoa(id)
		if seen[key] {
			return "", apierr.New(apierr.InvalidParams, "%s is given twice", e.Name)
		}
		seen[key] = true
		fmt.Fprintf(&b, ",%s:%d:%s,d:%s:%d:%s", tag, id, perm, tag, id, perm)
	}
	return b.String(), nil
}

// ParseBlocked reads the accounts back from the content of BlockedConf (RenderBlocked's format).
func ParseBlocked(content string) []string {
	var out []string
	for _, line := range strings.Split(content, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "invalid users = ")
		if !ok {
			continue
		}
		for rest = strings.TrimSpace(rest); rest != ""; rest = strings.TrimSpace(rest) {
			var name string
			if q, ok := strings.CutPrefix(rest, `"`); ok {
				end := strings.IndexByte(q, '"')
				if end < 0 {
					break
				}
				name, rest = q[:end], q[end+1:]
			} else if sp := strings.IndexByte(rest, ' '); sp >= 0 {
				name, rest = rest[:sp], rest[sp:]
			} else {
				name, rest = rest, ""
			}
			if directory.Quotable(name) || validate.AccountName(name) == nil {
				out = append(out, name)
			}
		}
	}
	return out
}

// ModelPath keeps the model of the last smb.config.apply.
const ModelPath = "/etc/ananas/samba/model.json"

// Reapply renders smb.conf again from the model last applied, with the member lines of now: a join or a leave of
// a domain changes [global] and leaves the shares as the backend last sent them. A host whose live smb.conf is
// anaNAS's but whose model was never kept (an agent older than contract 1.14) is refused: the shares would be lost.
func (d Deps) Reapply(ctx context.Context) error {
	data, err := sysexec.ReadFile(d.Sys.Files, ModelPath, 4<<20)
	if err != nil {
		if live, lerr := sysexec.ReadFile(d.Sys.Files, confPath, 1<<20); lerr == nil && strings.HasPrefix(string(live), Header) {
			return apierr.New(apierr.Busy, "the shares were applied by an older agent: re-apply the configuration first")
		}
		data = []byte(`{"shares":[]}`)
	}
	kept := data
	if !directory.Member(d.Sys.Files) {
		// After a leave the directory principals cannot be served: they are dropped from this rendering (a share left
		// with nobody is switched off) until the backend sends the shares again.
		var m Model
		if err := json.Unmarshal(data, &m); err != nil {
			return apierr.New(apierr.Internal, "the kept model of the shares is damaged")
		}
		local := func(names []string) []string {
			return slices.DeleteFunc(slices.Clone(names), directory.IsName)
		}
		for i := range m.Shares {
			s := &m.Shares[i]
			s.RWUsers, s.ROUsers, s.RWGroups, s.ROGroups = local(s.RWUsers), local(s.ROUsers), local(s.RWGroups), local(s.ROGroups)
		}
		if data, err = json.Marshal(m); err != nil {
			return apierr.New(apierr.Internal, "the kept model of the shares is damaged")
		}
	}
	if _, err = d.configApply(ctx, data); err != nil {
		return err
	}
	// The model the backend sent stays the kept one, directory principals included: a later join serves them again.
	if string(kept) != string(data) {
		if err := d.Sys.Write.WriteFile(ModelPath, kept, 0o600); err != nil {
			return apierr.New(apierr.Internal, "cannot keep the model of the shares")
		}
	}
	return nil
}

// CheckMember reports whether the smb.conf additions of a member would be accepted by the renderer.
func CheckMember(x directory.SMB) error {
	_, err := RenderMember(Model{}, nil, x, true)
	return err
}
