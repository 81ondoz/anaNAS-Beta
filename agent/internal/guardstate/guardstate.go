// SPDX-License-Identifier: AGPL-3.0-only

// Package guardstate is the part of the ransomware guard (agent/ops/guard, contract 1.12,) that the other
// families read: which NAS accounts are blocked, whether cloud runs are paused, and which file names are canaries.
// The guard writes the state; smb, fs and cloud refuse what a block forbids by reading it on the host, so a block
// holds whatever the backend asks and while the LXC is down (invariant 10).
package guardstate

import (
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"sync"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

const (
	// Dir holds the files of the guard (root only).
	Dir = "/etc/ananas/guard"
	// StateFile holds the incidents and the recent events.
	StateFile = Dir + "/state.json"
	// RulesFile holds what guard.apply sent: rules, exclusions and the shares watched.
	RulesFile = Dir + "/rules.json"
	// HoldTag prefixes the ZFS user hold of an incident: ananas-guard-<incident id>.
	HoldTag = "ananas-guard-"
)

// Canaries are the names of the canary files placed in the root of every watched share: one sorts first and
// one last, so a tool that walks a folder in name order touches one of them early.
var Canaries = []string{"!ananas-canary-do-not-touch.txt", "~ananas-canary-do-not-touch.txt"}

// IsCanary reports whether a base name is a canary file.
func IsCanary(base string) bool {
	for _, c := range Canaries {
		if strings.EqualFold(base, c) {
			return true
		}
	}
	return false
}

// Hold is one snapshot an incident holds.
type Hold struct {
	Snapshot string `json:"snapshot"`
	// Fresh is true for the snapshot the block took itself (the state at the block, never the clean one).
	Fresh bool `json:"fresh"`
}

// Incident is one detection and the block it caused. Account is empty for a canary changed by no SMB client
// (NFS, the host itself): nobody is blocked, the snapshots are still held and the cloud runs paused.
type Incident struct {
	ID      string    `json:"id"`
	Opened  time.Time `json:"opened"`
	Account string    `json:"account"`
	Address string    `json:"address"`
	Share   string    `json:"share"`
	// Reason is canary, rate, deletes, extension or canary_changed.
	Reason string `json:"reason"`
	Detail string `json:"detail"`
	// FirstSuspicious is the time of the oldest change counted: the held snapshot is the newest one before it.
	FirstSuspicious time.Time `json:"first_suspicious"`
	Files           []string  `json:"files"`
	Holds           []Hold    `json:"holds"`
	// SMBWasEnabled is whether the Samba account was enabled before the block: a release puts it back so.
	SMBWasEnabled bool `json:"smb_was_enabled"`
	// Names are the spellings of a directory account its SMB sessions had at the block, when the audit's spelling
	// may differ (Samba writes "_" for an apostrophe in the audit): Samba refuses each of them too.
	Names []string `json:"names,omitempty"`
	// ReadOnly are the datasets the block made read-only because the account could not be refused by name (the
	// share-level block); ReadOnlyLocal those of them that had readonly=off set locally before.
	ReadOnly      []string `json:"read_only,omitempty"`
	ReadOnlyLocal []string `json:"read_only_local,omitempty"`
	// Errors lists the steps of the block that failed (the incident is in force regardless).
	Errors   []string   `json:"errors"`
	Active   bool       `json:"active"`
	Released *time.Time `json:"released,omitempty"`
}

// Event is one line of the guard's history.
type Event struct {
	Seq      int64     `json:"seq"`
	Time     time.Time `json:"time"`
	Type     string    `json:"type"`
	Incident string    `json:"incident,omitempty"`
	Account  string    `json:"account,omitempty"`
	Address  string    `json:"address,omitempty"`
	Share    string    `json:"share,omitempty"`
	Detail   string    `json:"detail"`
}

// MaxEvents is how many events the state keeps; older ones are dropped (the audit log keeps every block).
const MaxEvents = 1000

// State is the content of StateFile.
type State struct {
	Incidents []Incident `json:"incidents"`
	Events    []Event    `json:"events"`
	NextSeq   int64      `json:"next_seq"`
	NextID    int        `json:"next_id"`
}

// Mu serialises the read-change-write of the state inside the agent.
var Mu sync.Mutex

// Read returns the state; a missing file is an empty state. A damaged file is an error, and the readers of
// Blocked treat that as blocked (fail closed).
func Read(files fs.FS) (*State, error) {
	data, err := fs.ReadFile(files, strings.TrimPrefix(StateFile, "/"))
	if errors.Is(err, fs.ErrNotExist) {
		return &State{Incidents: []Incident{}, Events: []Event{}, NextSeq: 1, NextID: 1}, nil
	}
	if err != nil {
		return nil, err
	}
	s := &State{}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, err
	}
	if s.Incidents == nil {
		s.Incidents = []Incident{}
	}
	if s.Events == nil {
		s.Events = []Event{}
	}
	if s.NextSeq < 1 {
		s.NextSeq = 1
	}
	if s.NextID < 1 {
		s.NextID = 1
	}
	return s, nil
}

// Marshal renders the state for StateFile.
func (s *State) Marshal() []byte {
	data, _ := json.MarshalIndent(s, "", "  ")
	return append(data, '\n')
}

// Add appends an event, dropping the oldest beyond MaxEvents.
func (s *State) Add(e Event) Event {
	e.Seq = s.NextSeq
	s.NextSeq++
	s.Events = append(s.Events, e)
	if len(s.Events) > MaxEvents {
		s.Events = append([]Event{}, s.Events[len(s.Events)-MaxEvents:]...)
	}
	return e
}

// Active lists the incidents in force.
func (s *State) Active() []Incident {
	out := []Incident{}
	for _, in := range s.Incidents {
		if in.Active {
			out = append(out, in)
		}
	}
	return out
}

// BlockedAccount reports whether an incident in force names the account.
func (s *State) BlockedAccount(account string) bool {
	for _, in := range s.Incidents {
		if !in.Active || in.Account == "" {
			continue
		}
		for _, n := range append([]string{in.Account}, in.Names...) {
			if n == account || (strings.Contains(account, `\`) && strings.EqualFold(n, account)) {
				return true
			}
		}
	}
	return false
}

// ErrBlocked is the refusal of an action a block forbids.
func ErrBlocked(account string) error {
	return apierr.New(apierr.Blocked, "%s is blocked by the ransomware guard; an administrator releases it in Protection", account)
}

// CheckAccount refuses an account that is blocked. A state that cannot be read refuses every account.
func CheckAccount(files fs.FS, account string) error {
	s, err := Read(files)
	if err != nil {
		return apierr.New(apierr.Blocked, "the state of the ransomware guard cannot be read: file access is refused")
	}
	if s.BlockedAccount(account) {
		return ErrBlocked(account)
	}
	return nil
}

// CheckCloud refuses a cloud run while any incident is in force (the damage is not uploaded).
func CheckCloud(files fs.FS) error {
	s, err := Read(files)
	if err != nil {
		return apierr.New(apierr.Blocked, "the state of the ransomware guard cannot be read: cloud runs are paused")
	}
	if len(s.Active()) > 0 {
		return apierr.New(apierr.Blocked, "cloud runs are paused by the ransomware guard until every incident is released")
	}
	return nil
}

// Worm is one write-once rule (contract 1.13,): the whole share served from Dataset (Folder empty)
// or one folder of it, relative to the dataset's root. A file whose last change (ctime) is older than GraceSeconds may
// no longer be changed, renamed or deleted: Samba refuses it (vfs_worm, whole shares), the fs operations refuse it,
// and the guard's sweep sets the immutable flag so the kernel refuses it on every path (NFS, the host).
type Worm struct {
	Dataset      string `json:"dataset"`
	Folder       string `json:"folder"`
	GraceSeconds int    `json:"grace_seconds"`
	// Path is the dataset's mountpoint, filled in by guard.apply.
	Path string `json:"path,omitempty"`
}

// WormRules returns the write-once rules guard.apply saved; none when the guard was never applied. A rules file that
// cannot be read is an error: the fs operations then refuse every change (fail closed).
func WormRules(files fs.FS) ([]Worm, error) {
	data, err := fs.ReadFile(files, strings.TrimPrefix(RulesFile, "/"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r struct {
		Worm []Worm `json:"worm"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	return r.Worm, nil
}

// WormFor returns the write-once rules of one dataset.
func WormFor(files fs.FS, dataset string) ([]Worm, error) {
	all, err := WormRules(files)
	if err != nil {
		return nil, apierr.New(apierr.Internal, "the write-once rules cannot be read: changes are refused")
	}
	out := []Worm{}
	for _, w := range all {
		if w.Dataset == dataset {
			out = append(out, w)
		}
	}
	return out, nil
}
