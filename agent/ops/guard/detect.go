// SPDX-License-Identifier: AGPL-3.0-only

package guard

import (
	"fmt"
	"net/netip"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/directory"
	"github.com/81ondoz/ananas/agent/internal/guardstate"
)

// AuditTag starts the prefix of every line of the Samba audit module the agent renders (smb.conf
// "full_audit:prefix = ananas|%u|%I|%S"): lines without it are not ours and are skipped.
const AuditTag = "ananas"

// Access is one file-system call of an SMB client, as the Samba audit module logged it.
type Access struct {
	Time  time.Time
	User  string
	Addr  string
	Share string
	Op    string // create_file, renameat, unlinkat
	OK    bool
	Mask  uint64 // create_file: the access mask the client asked for
	Dir   bool   // create_file: a directory
	Disp  string // create_file: open, create, open_if, overwrite, overwrite_if, supersede
	Path  string // relative to the share root
	Path2 string // renameat: the new name
}

// rel makes a logged path relative to the share root: Samba logs the full path (connectpath + name).
func rel(sharePath, p string) string {
	p = strings.TrimPrefix(p, "./")
	if sharePath != "" && strings.HasPrefix(p, sharePath+"/") {
		p = strings.TrimPrefix(p, sharePath+"/")
	}
	return strings.TrimPrefix(path.Clean("/"+p), "/")
}

// ParseAudit reads one message of the audit module: ananas|user|address|share|op|ok|args. paths maps a share
// name to its root, so the two names of a rename can be told apart even when a name contains "|".
func ParseAudit(t time.Time, msg string, paths map[string]string) (Access, bool) {
	return ParseAuditMember(t, msg, paths, false)
}

// NormUser is the form the guard counts and blocks an account by: a local name in lower case, a directory name
// as WORKGROUP\name with the workgroup in capitals and the name in lower case (Windows compares both without case).
func NormUser(u string) string {
	if wg, name, ok := strings.Cut(u, `\`); ok {
		return strings.ToUpper(wg) + `\` + strings.ToLower(name)
	}
	return strings.ToLower(u)
}

// ParseAuditMember is ParseAudit on a domain member: a directory account ("WORKGROUP\name", the form winbind gives
// with "winbind use default domain = no") keeps its workgroup, so it is never taken for the local account of the
// same name.
func ParseAuditMember(t time.Time, msg string, paths map[string]string, member bool) (Access, bool) {
	f := strings.SplitN(strings.TrimRight(msg, "\n"), "|", 7)
	if len(f) != 7 || f[0] != AuditTag || f[1] == "" {
		return Access{}, false
	}
	a := Access{Time: t, User: strings.ToLower(f[1]), Addr: f[2], Share: f[3], Op: f[4], OK: f[5] == "ok"}
	// A failure carries its reason: "fail (No data available)" (Samba 4.22).
	if f[5] != "ok" && f[5] != "fail" && !strings.HasPrefix(f[5], "fail (") {
		return Access{}, false
	}
	// A user name is "DOMAIN\user" with some settings: keep the account. On a member a directory account keeps its
	// workgroup whatever its name holds (an apostrophe, an accent, a trailing "$"): stripped, it would name a local
	// account or nobody and the block would miss it.
	if _, _, ok := directory.Split(NormUser(f[1])); member && ok {
		a.User = NormUser(f[1])
	} else if i := strings.LastIndexByte(a.User, '\\'); i >= 0 {
		a.User = a.User[i+1:]
	}
	root := ""
	for name, p := range paths {
		if strings.EqualFold(name, a.Share) {
			root, a.Share = p, name
		}
	}
	args := f[6]
	switch a.Op {
	case "create_file":
		p := strings.SplitN(args, "|", 4)
		if len(p) != 4 {
			return Access{}, false
		}
		mask, err := strconv.ParseUint(strings.TrimPrefix(p[0], "0x"), 16, 64)
		if err != nil {
			return Access{}, false
		}
		a.Mask, a.Dir, a.Disp, a.Path = mask, p[1] == "dir", p[2], rel(root, p[3])
	case "renameat":
		src, dst, ok := "", "", false
		if root != "" && strings.HasPrefix(args, root) {
			if i := strings.Index(args[len(root):], "|"+root+"/"); i >= 0 {
				src, dst, ok = args[:len(root)+i], args[len(root)+i+1:], true
			}
		}
		if !ok {
			src, dst, ok = strings.Cut(args, "|")
		}
		if !ok {
			return Access{}, false
		}
		a.Path, a.Path2 = rel(root, src), rel(root, dst)
		// Samba 4.22 makes a folder under a temporary name and renames it into place: not a change of the client.
		if strings.HasPrefix(path.Base(a.Path), ".::TMPNAME:") {
			return Access{}, false
		}
	case "unlinkat":
		a.Path = rel(root, args)
	default:
		return Access{}, false
	}
	return a, true
}

// writeBits are the access rights that change a file's data: FILE_WRITE_DATA, FILE_APPEND_DATA, GENERIC_WRITE,
// GENERIC_ALL. MAXIMUM_ALLOWED is left out: Mac clients ask for it to read.
const writeBits = 0x2 | 0x4 | 0x40000000 | 0x10000000

// DefaultExtensions are the file name endings of known ransomware (the rules add their own). Endings with an
// ordinary use (".enc", ".xyz", ".abc") are left out: a false block is costly.
var DefaultExtensions = []string{".locked", ".locky", ".crypt", ".crypted", ".crypto", ".cryptolocker", ".encrypted",
	".enciphered", ".cerber", ".cerber2", ".cerber3", ".zepto", ".odin", ".thor", ".osiris", ".wncry", ".wnry",
	".wcry", ".wallet", ".onion", ".lockbit", ".conti", ".ryk", ".ryuk", ".djvu", ".petya", ".kraken", ".darkness",
	".nochance", ".oshit", ".r5a", ".rdm", ".rrk", ".encryptedrsa", ".crjoker", ".lechiffre", ".coverton",
	".locklock", ".sage", ".zcrypt", ".hydracrypt", ".pzdc", ".lock93", ".no_more_ransom", ".exx", ".ezz",
	".vvv", ".ccc", ".7z.encrypted", ".hive", ".blackcat", ".babuk", ".royal", ".akira", ".phobos", ".dharma"}

// noteWords mark a ransom note: a tool that drops one in every folder is caught by the extension rule too.
var noteWords = []string{"how_to_decrypt", "how-to-decrypt", "howtodecrypt", "decrypt_instruction",
	"help_decrypt", "readme_for_decrypt", "restore_my_files", "recover_files", "_readme.txt", "how_to_restore"}

// Rules are what guard.apply sends: thresholds, exclusions, the watched shares.
type Rules struct {
	Enabled        bool     `json:"enabled"`
	RateFiles      int      `json:"rate_files"`
	RateSeconds    int      `json:"rate_seconds"`
	DeleteFiles    int      `json:"delete_files"`
	ExtensionFiles int      `json:"extension_files"`
	Extensions     []string `json:"extensions"`
	Canaries       bool     `json:"canaries"`
	Exclusions     struct {
		Accounts  []string `json:"accounts"`
		Addresses []string `json:"addresses"`
		Shares    []string `json:"shares"`
	} `json:"exclusions"`
	Shares []Share `json:"shares"`
	// Worm are the write-once rules (contract 1.13,); they apply whether detection is enabled or not.
	Worm []guardstate.Worm `json:"worm"`
}

// watching reports whether the rules need the audit lines: the guard is on and at least one share is watched.
func (r Rules) watching() bool { return r.Enabled && len(r.Shares) > 0 }

// Share is one watched share.
type Share struct {
	Name    string `json:"name"`
	Dataset string `json:"dataset"`
	Path    string `json:"path,omitempty"` // filled in by the agent
}

// Defaults fills in the zero thresholds.
func (r *Rules) Defaults() {
	if r.RateFiles == 0 {
		r.RateFiles = 40
	}
	if r.RateSeconds == 0 {
		r.RateSeconds = 60
	}
	if r.DeleteFiles == 0 {
		r.DeleteFiles = 500
	}
	if r.ExtensionFiles == 0 {
		r.ExtensionFiles = 3
	}
}

// Hit is a detection: the account to block and the evidence.
type Hit struct {
	Account string
	Address string
	Share   string
	Reason  string // canary, rate, deletes, extension
	Detail  string
	First   time.Time
	Files   []string
}

type window struct {
	changes map[string]time.Time // distinct files changed destructively
	deletes map[string]time.Time
	exts    map[string]time.Time
	created map[string]time.Time // files the account made itself in the window: never counted
	read    map[string]time.Time // files the account opened to read: an overwrite or delete after it counts
	addr    string
	share   string
}

// maxTracked bounds the maps of one account; beyond it the created and read maps are cleared, which only makes
// the detector count more.
const maxTracked = 50000

// Detector counts, per account, the destructive changes of the last RateSeconds. It is not safe for concurrent
// use: the watcher alone feeds it.
type Detector struct {
	rules    Rules
	exts     map[string]bool
	accounts map[string]bool
	shares   map[string]bool
	nets     []netip.Prefix
	win      map[string]*window
	lastGC   time.Time
}

// NewDetector returns a detector for rules (thresholds already defaulted).
func NewDetector(r Rules) *Detector {
	d := &Detector{rules: r, exts: map[string]bool{}, accounts: map[string]bool{}, shares: map[string]bool{},
		win: map[string]*window{}}
	for _, e := range append(append([]string{}, DefaultExtensions...), r.Extensions...) {
		d.exts[strings.ToLower(e)] = true
	}
	for _, a := range r.Exclusions.Accounts {
		d.accounts[NormUser(a)] = true
	}
	for _, s := range r.Exclusions.Shares {
		d.shares[strings.ToLower(s)] = true
	}
	for _, a := range r.Exclusions.Addresses {
		if p, err := netip.ParsePrefix(a); err == nil {
			d.nets = append(d.nets, p.Masked())
		} else if ip, err := netip.ParseAddr(a); err == nil {
			d.nets = append(d.nets, netip.PrefixFrom(ip, ip.BitLen()))
		}
	}
	return d
}

func (d *Detector) excluded(a Access) bool {
	if d.accounts[a.User] || d.shares[strings.ToLower(a.Share)] {
		return true
	}
	if ip, err := netip.ParseAddr(a.Addr); err == nil {
		for _, p := range d.nets {
			if p.Contains(ip.Unmap()) {
				return true
			}
		}
	}
	return false
}

// ransomName reports a name a ransomware gives its output or its note.
func (d *Detector) ransomName(p string) bool {
	base := strings.ToLower(path.Base(p))
	for e := range d.exts {
		if strings.HasSuffix(base, e) && len(base) > len(e) {
			return true
		}
	}
	for _, w := range noteWords {
		if strings.Contains(base, w) {
			return true
		}
	}
	return false
}

func touchesCanary(a Access) bool {
	return guardstate.IsCanary(path.Base(a.Path)) || (a.Path2 != "" && guardstate.IsCanary(path.Base(a.Path2)))
}

func (d *Detector) window(a Access) *window {
	w := d.win[a.User]
	if w == nil {
		w = &window{changes: map[string]time.Time{}, deletes: map[string]time.Time{}, exts: map[string]time.Time{},
			created: map[string]time.Time{}, read: map[string]time.Time{}}
		d.win[a.User] = w
	}
	w.addr, w.share = a.Addr, a.Share
	return w
}

// gc drops what fell out of the window.
func (d *Detector) gc(now time.Time) {
	if now.Sub(d.lastGC) < 5*time.Second {
		return
	}
	d.lastGC = now
	cut := now.Add(-time.Duration(d.rules.RateSeconds) * time.Second)
	for user, w := range d.win {
		for _, m := range []map[string]time.Time{w.changes, w.deletes, w.exts, w.created, w.read} {
			for k, t := range m {
				if t.Before(cut) {
					delete(m, k)
				}
			}
		}
		if len(w.created) > maxTracked {
			w.created = map[string]time.Time{}
		}
		if len(w.read) > maxTracked {
			w.read = map[string]time.Time{}
		}
		if len(w.changes)+len(w.deletes)+len(w.exts)+len(w.created)+len(w.read) == 0 {
			delete(d.win, user)
		}
	}
}

func (d *Detector) recent(m map[string]time.Time, key string, now time.Time) bool {
	t, ok := m[key]
	return ok && now.Sub(t) <= time.Duration(d.rules.RateSeconds)*time.Second
}

// Observe feeds one access and returns a hit when it crosses a rule.
func (d *Detector) Observe(a Access) *Hit {
	d.gc(a.Time)
	if a.User == "" || d.excluded(a) {
		return nil
	}
	write := a.Mask&writeBits != 0
	key := strings.ToLower(a.Share) + "/" + a.Path
	if d.rules.Canaries && touchesCanary(a) {
		// Reading a canary is allowed (an indexer, a thumbnail); writing, renaming or deleting one is not, even
		// when it fails (the canary is read-only).
		if a.Op != "create_file" || write || a.Mask&0x10000 != 0 {
			return &Hit{Account: a.User, Address: a.Addr, Share: a.Share, Reason: "canary", First: a.Time,
				Files: []string{key}, Detail: fmt.Sprintf("%s of the canary file %s", a.Op, a.Path)}
		}
		return nil
	}
	if !a.OK || a.Dir {
		return nil
	}
	w := d.window(a)
	change := func(k string) {
		if _, ok := w.changes[k]; !ok {
			w.changes[k] = a.Time
		}
	}
	ext := func(p string) {
		if d.ransomName(p) {
			w.exts[strings.ToLower(a.Share)+"/"+p] = a.Time
		}
	}
	switch a.Op {
	case "create_file":
		switch {
		case !write && a.Disp == "open":
			w.read[key] = a.Time
		case a.Disp == "create":
			w.created[key] = a.Time
			ext(a.Path)
		case !write:
		case a.Disp == "open":
			// An existing file opened to write in place.
			if !d.recent(w.created, key, a.Time) {
				change(key)
			}
		default: // open_if, overwrite, overwrite_if, supersede: may be a new file (a copy) or a replaced one
			if d.recent(w.read, key, a.Time) && !d.recent(w.created, key, a.Time) {
				change(key) // read, then written over: a rewrite
			} else {
				w.created[key] = a.Time
			}
			ext(a.Path)
		}
	case "renameat":
		dst := strings.ToLower(a.Share) + "/" + a.Path2
		if d.recent(w.created, key, a.Time) {
			delete(w.created, key) // a file the account just wrote, moved into place (a save, a download)
		} else {
			change(key)
		}
		w.created[dst] = a.Time
		ext(a.Path2)
	case "unlinkat":
		if d.recent(w.created, key, a.Time) {
			delete(w.created, key)
			return d.check(a.User, w)
		}
		w.deletes[key] = a.Time
		if d.recent(w.read, key, a.Time) {
			change(key) // read, then deleted: the copy written elsewhere replaces it
		}
	}
	return d.check(a.User, w)
}

func (d *Detector) check(user string, w *window) *Hit {
	var hit *Hit
	switch {
	case len(w.exts) >= d.rules.ExtensionFiles:
		hit = &Hit{Reason: "extension", Detail: fmt.Sprintf("%d files with a ransomware name", len(w.exts))}
		hit.First, hit.Files = first(w.exts)
	case len(w.changes) >= d.rules.RateFiles:
		hit = &Hit{Reason: "rate", Detail: fmt.Sprintf("%d files renamed or rewritten within %d s", len(w.changes), d.rules.RateSeconds)}
		hit.First, hit.Files = first(w.changes)
	case len(w.deletes) >= d.rules.DeleteFiles:
		hit = &Hit{Reason: "deletes", Detail: fmt.Sprintf("%d files deleted within %d s", len(w.deletes), d.rules.RateSeconds)}
		hit.First, hit.Files = first(w.deletes)
	default:
		return nil
	}
	hit.Account, hit.Address, hit.Share = user, w.addr, w.share
	delete(d.win, user) // counted once: the account is blocked now
	return hit
}

// first returns the oldest time of m and up to 20 of its keys, oldest first.
func first(m map[string]time.Time) (time.Time, []string) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return m[keys[i]].Before(m[keys[j]]) || (m[keys[i]].Equal(m[keys[j]]) && keys[i] < keys[j])
	})
	var t time.Time
	if len(keys) > 0 {
		t = m[keys[0]]
	}
	if len(keys) > 20 {
		keys = keys[:20]
	}
	return t, keys
}
