// SPDX-License-Identifier: AGPL-3.0-only

// Package directory is where the core meets an account directory kept outside the host: a
// module of a paid edition fills the Provider, the core asks it for the IDs of a directory account or group and
// for the [global] lines of smb.conf while the host is a member, and checks every answer against the reserved
// range itself. The Base edition sets no Provider: a directory name is then refused everywhere.
package directory

import (
	"context"
	"io/fs"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// The IDs of directory accounts and groups: away from the local range 2000-59999 and from the sub-UIDs
// of unprivileged containers.
const (
	MinID = 10_000_000
	MaxID = 19_999_999
)

// NamePattern is the syntax of a directory account or group: the workgroup in capitals, a backslash, the name
// (letters, digits, ".", "_", "-" and single inner spaces, as "Domain Users"). A local name never has a backslash.
const NamePattern = `^[A-Z][A-Z0-9-]{0,14}\\[A-Za-z0-9](?:[A-Za-z0-9._-]| [A-Za-z0-9._-]){0,63}$`

var nameRe = regexp.MustCompile(NamePattern)

// IsName reports whether name has the syntax of a directory account or group.
func IsName(name string) bool { return nameRe.MatchString(name) }

var workgroupRe = regexp.MustCompile(`^[A-Z][A-Z0-9-]{0,14}$`)

// Split cuts a name as winbind spells a directory account, WORKGROUP\rest: the workgroup valid (capitals) and rest
// not empty, at most 256 bytes. rest is not checked further: an audit line may name an account NamePattern refuses
// (an apostrophe, an accent, a machine account's trailing "$"), and the guard must still block it.
func Split(name string) (workgroup, rest string, ok bool) {
	wg, rest, ok := strings.Cut(name, `\`)
	if !ok || !workgroupRe.MatchString(wg) || rest == "" || len(rest) > 256 {
		return "", "", false
	}
	return wg, rest, true
}

// Quotable reports whether name is a directory account that can be written in double quotes in a Samba list
// ("invalid users") and keep its meaning: Split accepts it and its name is valid UTF-8 of at most 64 characters,
// each printable, none of `"`, `\`, `%` (a substitution), `,` or `|`, with no leading or trailing space. It is wider
// than NamePattern (ANATEST\d'angelo, ANATEST\andré, ANATEST\pc01$) and is used only to refuse an account, never to
// grant one access.
func Quotable(name string) bool {
	_, rest, ok := Split(name)
	if !ok || !utf8.ValidString(rest) || utf8.RuneCountInString(rest) > 64 || strings.TrimSpace(rest) != rest {
		return false
	}
	for _, r := range rest {
		if !unicode.IsPrint(r) || strings.ContainsRune(`"\%,|`, r) {
			return false
		}
	}
	return true
}

// SameName compares two directory names as Windows does: case does not matter.
func SameName(a, b string) bool { return strings.EqualFold(a, b) }

// Account is a directory user as the Provider resolves it.
type Account struct {
	UID, GID int
	Groups   []int
}

// SMB is what a member adds to smb.conf.
type SMB struct {
	// Global are [global] lines: a key already written by the core (workgroup, security, server role) is replaced
	// in place, the others follow the core's lines. Keys and values are checked by the smb renderer.
	Global [][2]string
	// ShareVFS are VFS modules every share loads after the guard's (only acl_xattr is accepted).
	ShareVFS []string
}

// Provider is the account directory of a compiled-in module.
type Provider interface {
	// Member reports whether the host is a member of the directory now; SMB is used only then.
	Member(files fs.FS) bool
	SMB(files fs.FS) (SMB, error)
	// LookupUser and LookupGroup resolve a name (IsName is true) through the host's name service.
	LookupUser(ctx context.Context, name string) (Account, error)
	LookupGroup(ctx context.Context, name string) (int, error)
}

var (
	mu       sync.RWMutex
	provider Provider
)

// Set installs the Provider. Only the main function of an edition calls it, before the agent serves.
func Set(p Provider) {
	mu.Lock()
	defer mu.Unlock()
	provider = p
}

func current() Provider {
	mu.RLock()
	defer mu.RUnlock()
	return provider
}

// Member reports whether a Provider is installed and says the host is a member.
func Member(files fs.FS) bool {
	p := current()
	return p != nil && p.Member(files)
}

// SMBLines returns the member's smb.conf additions, or nothing when the host is not a member.
func SMBLines(files fs.FS) (SMB, error) {
	p := current()
	if p == nil || !p.Member(files) {
		return SMB{}, nil
	}
	return p.SMB(files)
}

// InRange reports whether id is a directory ID.
func InRange(id int) bool { return id >= MinID && id <= MaxID }

func notMember() error {
	return apierr.New(apierr.InvalidParams, "directory accounts need the host to be a member of a domain")
}

// User resolves a directory user. Its UID and primary GID must be in the reserved range, and only its groups in
// that range are kept: a directory account never reaches a host group or an anaNAS one.
func User(ctx context.Context, files fs.FS, name string) (Account, error) {
	if !IsName(name) {
		return Account{}, apierr.New(apierr.InvalidParams, "invalid account name")
	}
	p := current()
	if p == nil || !p.Member(files) {
		return Account{}, notMember()
	}
	a, err := p.LookupUser(ctx, name)
	if err != nil {
		return Account{}, err
	}
	if !InRange(a.UID) || !InRange(a.GID) {
		return Account{}, apierr.New(apierr.Forbidden, "the directory account is outside the reserved ID range")
	}
	out := Account{UID: a.UID, GID: a.GID, Groups: []int{a.GID}}
	for _, g := range a.Groups {
		if InRange(g) && g != a.GID {
			out.Groups = append(out.Groups, g)
		}
	}
	return out, nil
}

// Group resolves a directory group to its GID in the reserved range.
func Group(ctx context.Context, files fs.FS, name string) (int, error) {
	if !IsName(name) {
		return 0, apierr.New(apierr.InvalidParams, "invalid group name")
	}
	p := current()
	if p == nil || !p.Member(files) {
		return 0, notMember()
	}
	gid, err := p.LookupGroup(ctx, name)
	if err != nil {
		return 0, err
	}
	if !InRange(gid) {
		return 0, apierr.New(apierr.Forbidden, "the directory group is outside the reserved ID range")
	}
	return gid, nil
}
