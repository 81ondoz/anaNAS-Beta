// SPDX-License-Identifier: AGPL-3.0-only

// Package guard implements the "guard" family (contract 1.12,): ransomware detection and
// the block, both on the host so they work while the LXC is down (invariant 10). The watcher reads the Samba
// audit module from the journal and feeds a per-account detector (renames and rewrites, deletes, known ransomware
// names, canary files); on a hit it writes the incident first (smb, fs and cloud read it and refuse), then
// disables the Samba account, ends its sessions, holds the newest snapshot of every watched dataset that is older
// than the first suspicious change plus a fresh one, and stops the running cloud jobs. A block never destroys
// anything: it disables, holds and pauses. The backend shows the state, keeps the rules as desired state and
// releases an incident (guard.release).
package guard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/audit"
	"github.com/81ondoz/ananas/agent/internal/directory"
	"github.com/81ondoz/ananas/agent/internal/guardstate"
	"github.com/81ondoz/ananas/agent/internal/jobs"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
	"github.com/81ondoz/ananas/agent/ops/smb"
	"github.com/81ondoz/ananas/agent/ops/zfs"
)

// Jobs is the part of the job manager the block uses: the running cloud jobs are stopped.
type Jobs interface {
	List(ctx context.Context) ([]jobs.Summary, error)
	Cancel(ctx context.Context, id string) (jobs.Summary, error)
}

// Line is one message of the audit module.
type Line struct {
	Time time.Time
	Msg  string
}

// Source yields the audit lines written since the last call.
type Source interface {
	Poll(ctx context.Context) ([]Line, error)
}

// Resumer is a Source that can skip ahead: after Resume the next Poll yields only the lines written from t on.
// The watcher calls it when the reading starts again after a pause, so nothing old is replayed.
type Resumer interface {
	Resume(t time.Time)
}

// Pusher is a Source with a reader of its own: Ready fires when lines wait or its state changed, so the
// watcher asks at once instead of on a timer; Mode says how the lines are read now ("follow": by the reader,
// "poll": by asking the journal on the timer) with the reader's last error; Pause stops the reader while nobody
// needs the lines.
type Pusher interface {
	Ready() <-chan struct{}
	Mode() (mode, readerErr string)
	Pause()
}

// Deps are what the family needs.
type Deps struct {
	Sys   sysexec.System
	Pools *validate.Pools
	Jobs  Jobs
	Audit audit.Logger
	// Source is the audit module's output; nil means the journal.
	Source Source
	Now    func() time.Time
}

// Guard is the family's state shared by the operations and the watcher.
type Guard struct {
	d   Deps
	mu  sync.Mutex
	r   Rules
	det *Detector

	lastLine  time.Time
	sourceErr string
	// resume is set when the rules start to need the audit lines again: the source skips to that moment.
	resume time.Time
	// kick wakes the watcher when the rules changed: it may be asleep until the reader has a line.
	kick chan struct{}

	// changed is closed and replaced whenever the state is saved: a waiting guard.events reads it again.
	evMu    sync.Mutex
	changed chan struct{}
	waiters atomic.Int32

	// the write-once sweep
	wormPrev, wormFull time.Time
	worm               WormStatus
}

// New returns the guard with the rules saved on the host (none: the guard is off until guard.apply).
func New(d Deps) *Guard {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Source == nil {
		d.Source = NewFollower(d.Sys.Exec, d.Now)
	}
	g := &Guard{d: d, kick: make(chan struct{}, 1), changed: make(chan struct{})}
	var r Rules
	if data, err := sysexec.ReadFile(d.Sys.Files, guardstate.RulesFile, 1<<20); err == nil && json.Unmarshal(data, &r) == nil {
		r.Defaults()
		g.r = r
	}
	g.det = NewDetector(g.r)
	return g
}

// Ops returns the operations of the family.
func (g *Guard) Ops() []registry.Op {
	return []registry.Op{
		{Name: "guard.status", Handler: g.status},
		// A read that may wait for an event: it never holds the family lock, and an answer without an event
		// is not written to the audit log.
		{Name: "guard.events", Handler: g.events, NoLock: true, AuditIf: func(_ json.RawMessage, result any) bool {
			res, ok := result.(eventsResult)
			return !ok || len(res.Events) > 0
		}},
		{Name: "guard.apply", Handler: g.apply},
		{Name: "guard.release", Handler: g.release},
	}
}

func badParams(format string, args ...any) error {
	return apierr.New(apierr.InvalidParams, format, args...)
}

// ---- apply ----

var (
	extRe     = regexp.MustCompile(`^\.[a-z0-9_!.-]{1,24}$`)
	accountRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,30}$`)
	shareRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,79}$`)
)

func (g *Guard) apply(ctx context.Context, raw json.RawMessage) (any, error) {
	var r Rules
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, badParams("invalid parameters")
	}
	r.Defaults()
	if r.RateFiles < 5 || r.RateFiles > 100000 || r.RateSeconds < 10 || r.RateSeconds > 3600 ||
		r.DeleteFiles < 5 || r.DeleteFiles > 1000000 || r.ExtensionFiles < 1 || r.ExtensionFiles > 1000 {
		return nil, badParams("a threshold is out of range")
	}
	for i, e := range r.Extensions {
		r.Extensions[i] = strings.ToLower(e)
		if !extRe.MatchString(r.Extensions[i]) {
			return nil, badParams("extensions start with a dot and use letters, digits and _!.- only")
		}
	}
	for _, a := range r.Exclusions.Accounts {
		if !accountRe.MatchString(a) {
			return nil, badParams("an excluded account is not a NAS account name")
		}
	}
	for _, a := range r.Exclusions.Addresses {
		if _, err := netip.ParsePrefix(a); err != nil {
			if _, err := netip.ParseAddr(a); err != nil {
				return nil, badParams("an excluded address is neither an address nor a subnet")
			}
		}
	}
	for _, s := range r.Exclusions.Shares {
		if !shareRe.MatchString(s) {
			return nil, badParams("an excluded share is not a share name")
		}
	}
	datasets := []string{}
	seen := map[string]bool{}
	for _, s := range r.Shares {
		if !shareRe.MatchString(s.Name) || seen[strings.ToLower(s.Name)] {
			return nil, badParams("share names must be valid and distinct")
		}
		seen[strings.ToLower(s.Name)] = true
		datasets = append(datasets, s.Dataset)
	}
	seenWorm := map[string]bool{}
	for _, w := range r.Worm {
		if !validFolder(w.Folder) {
			return nil, badParams("a write-once folder must be a clean path relative to the share root")
		}
		if w.GraceSeconds < 60 || w.GraceSeconds > 315360000 {
			return nil, badParams("the write-once grace period is 60 seconds to 10 years")
		}
		key := w.Dataset + "|" + w.Folder
		if seenWorm[key] {
			return nil, badParams("a write-once rule is given twice")
		}
		seenWorm[key] = true
		datasets = append(datasets, w.Dataset)
	}
	paths, err := zfs.ShareRoots(ctx, g.d.Sys, g.d.Pools, datasets)
	if err != nil {
		return nil, err
	}
	for i := range r.Shares {
		r.Shares[i].Path = paths[r.Shares[i].Dataset]
	}
	for i := range r.Worm {
		r.Worm[i].Path = paths[r.Worm[i].Dataset]
	}
	canaries := []CanaryState{}
	if r.Enabled && r.Canaries {
		for _, s := range r.Shares {
			canaries = append(canaries, PlaceCanaries(s))
		}
	}
	data, _ := json.MarshalIndent(r, "", "  ")
	if err := g.d.Sys.Write.WriteFile(guardstate.RulesFile, append(data, '\n'), 0o600); err != nil {
		return nil, apierr.New(apierr.Internal, "cannot save the rules of the guard")
	}
	g.mu.Lock()
	if r.watching() && !g.r.watching() {
		g.resume = g.d.Now()
	}
	g.r, g.det = r, NewDetector(r)
	g.mu.Unlock()
	select {
	case g.kick <- struct{}{}:
	default:
	}
	if r.Worm == nil {
		r.Worm = []guardstate.Worm{}
	}
	return map[string]any{"enabled": r.Enabled, "shares": len(r.Shares), "canaries": canaries}, nil
}

// ---- canaries ----

// CanaryState says whether the canaries of one share are in place.
type CanaryState struct {
	Share string   `json:"share"`
	OK    bool     `json:"ok"`
	Bad   []string `json:"bad"` // missing or changed
}

// canaryContent is what a canary holds: plain text, so a person who opens one knows what it is.
func canaryContent(name string) []byte {
	return []byte("This file is an anaNAS canary (" + name + ").\nDo not open it for writing, rename it or delete it:\n" +
		"anaNAS treats a change to it as ransomware and blocks the account that made it.\n" +
		strings.Repeat("anaNAS canary. ", 400) + "\n")
}

// PlaceCanaries writes the canaries that are missing into the root of the share (as root, read-only for every
// account through the mode, which also masks the share's default ACLs) and reports the ones that are there but
// changed. The root is opened as an os.Root: a link planted under a canary's name is not followed.
func PlaceCanaries(s Share) CanaryState {
	st := CanaryState{Share: s.Name, OK: true, Bad: []string{}}
	root, err := os.OpenRoot(s.Path)
	if err != nil {
		return CanaryState{Share: s.Name, Bad: append([]string{}, guardstate.Canaries...)}
	}
	defer root.Close()
	for _, name := range guardstate.Canaries {
		want := canaryContent(name)
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
		if err == nil {
			_, werr := f.Write(want)
			cerr := f.Close()
			if werr == nil && cerr == nil {
				continue
			}
		}
		if !canaryIntact(root, name, want) {
			st.OK, st.Bad = false, append(st.Bad, name)
		}
	}
	return st
}

func canaryIntact(root *os.Root, name string, want []byte) bool {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(want)) {
		return false
	}
	got, err := root.ReadFile(name)
	return err == nil && string(got) == string(want)
}

// CheckCanaries reports the canaries of a share without writing anything.
func CheckCanaries(s Share) CanaryState {
	st := CanaryState{Share: s.Name, OK: true, Bad: []string{}}
	root, err := os.OpenRoot(s.Path)
	if err != nil {
		return CanaryState{Share: s.Name, Bad: append([]string{}, guardstate.Canaries...)}
	}
	defer root.Close()
	for _, name := range guardstate.Canaries {
		if !canaryIntact(root, name, canaryContent(name)) {
			st.OK, st.Bad = false, append(st.Bad, name)
		}
	}
	return st
}

// ---- status and events ----

type statusResult struct {
	Enabled   bool                  `json:"enabled"`
	Rules     Rules                 `json:"rules"`
	Incidents []guardstate.Incident `json:"incidents"`
	// CloudPaused is true while an incident is in force: cloud.task.run is refused.
	CloudPaused bool          `json:"cloud_paused"`
	Canaries    []CanaryState `json:"canaries"`
	Worm        WormStatus    `json:"worm"`
	Audit       struct {
		// Mode is how the audit lines are read (contract 1.16): "off" (the guard is off or watches no share),
		// "follow" (the long-lived reader hands them over as they are written) or "poll" (the journal is asked on
		// a timer: the reader is not running, FollowerError says why).
		Mode          string `json:"mode"`
		LastLine      string `json:"last_line,omitempty"`
		Error         string `json:"error,omitempty"`
		FollowerError string `json:"follower_error,omitempty"`
	} `json:"audit"`
}

func (g *Guard) readState() (*guardstate.State, error) {
	s, err := guardstate.Read(g.d.Sys.Files)
	if err != nil {
		return nil, apierr.New(apierr.Internal, "the state of the guard is damaged")
	}
	return s, nil
}

func (g *Guard) status(_ context.Context, _ json.RawMessage) (any, error) {
	g.mu.Lock()
	r, last, serr, worm := g.r, g.lastLine, g.sourceErr, g.worm
	g.mu.Unlock()
	guardstate.Mu.Lock()
	s, err := g.readState()
	guardstate.Mu.Unlock()
	if err != nil {
		return nil, err
	}
	if r.Shares == nil {
		r.Shares = []Share{}
	}
	if r.Extensions == nil {
		r.Extensions = []string{}
	}
	if r.Worm == nil {
		r.Worm = []guardstate.Worm{}
	}
	if worm.Errors == nil {
		worm.Errors = []string{}
	}
	for _, l := range []*[]string{&r.Exclusions.Accounts, &r.Exclusions.Addresses, &r.Exclusions.Shares} {
		if *l == nil {
			*l = []string{}
		}
	}
	res := statusResult{Enabled: r.Enabled, Rules: r, Incidents: s.Incidents, CloudPaused: len(s.Active()) > 0,
		Canaries: []CanaryState{}, Worm: worm}
	for i := range res.Incidents {
		fillIncident(&res.Incidents[i])
	}
	if r.Enabled && r.Canaries {
		for _, sh := range r.Shares {
			res.Canaries = append(res.Canaries, CheckCanaries(sh))
		}
	}
	if !last.IsZero() {
		res.Audit.LastLine = last.UTC().Format(time.RFC3339)
	}
	res.Audit.Error = serr
	res.Audit.Mode = "off"
	if r.watching() {
		res.Audit.Mode = "poll"
		if p, ok := g.d.Source.(Pusher); ok {
			res.Audit.Mode, res.Audit.FollowerError = p.Mode()
		}
	}
	return res, nil
}

func fillIncident(in *guardstate.Incident) {
	if in.Files == nil {
		in.Files = []string{}
	}
	if in.Holds == nil {
		in.Holds = []guardstate.Hold{}
	}
	if in.Errors == nil {
		in.Errors = []string{}
	}
}

// eventsResult is the answer of guard.events.
type eventsResult struct {
	Events  []guardstate.Event `json:"events"`
	LastSeq int64              `json:"last_seq"`
}

const (
	// MaxEventsWait is the longest a guard.events may wait for an event, in seconds: under a minute, so no
	// proxy or timeout on the way takes the silence for a dead connection.
	MaxEventsWait = 55
	// maxEventWaiters bounds the calls that wait at once (the backend keeps one): one more is answered at once.
	maxEventWaiters = 8
)

// stateChanged returns the channel that is closed at the next save of the state.
func (g *Guard) stateChanged() <-chan struct{} {
	g.evMu.Lock()
	defer g.evMu.Unlock()
	return g.changed
}

// events answers with the events after a sequence number. With wait_seconds and none to give, it waits until one
// is added or the time is over (a long poll): the caller learns of an incident at once and need not ask
// every few seconds. It holds no lock while it waits and ends with its request.
func (g *Guard) events(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		After int64 `json:"after"`
		Limit int   `json:"limit"`
		Wait  int   `json:"wait_seconds"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.Wait < 0 || p.Wait > MaxEventsWait {
		return nil, badParams("invalid parameters")
	}
	if p.Limit <= 0 || p.Limit > guardstate.MaxEvents {
		p.Limit = 200
	}
	var deadline <-chan time.Time
	if p.Wait > 0 {
		if g.waiters.Add(1) <= maxEventWaiters {
			timer := time.NewTimer(time.Duration(p.Wait) * time.Second)
			defer timer.Stop()
			deadline = timer.C
		}
		defer g.waiters.Add(-1)
	}
	for {
		// The channel first: a save between the read and the wait is then not missed.
		changed := g.stateChanged()
		guardstate.Mu.Lock()
		s, err := g.readState()
		guardstate.Mu.Unlock()
		if err != nil {
			return nil, err
		}
		res := eventsResult{Events: []guardstate.Event{}, LastSeq: s.NextSeq - 1}
		for _, e := range s.Events {
			if e.Seq > p.After && len(res.Events) < p.Limit {
				res.Events = append(res.Events, e)
			}
		}
		if len(res.Events) > 0 || deadline == nil {
			return res, nil
		}
		select {
		case <-changed:
		case <-deadline:
			deadline = nil // one last read, then the answer
		case <-ctx.Done():
			return res, nil
		}
	}
}

// ---- the block ----

// saveState writes the state and wakes the guard.events that wait; the caller holds guardstate.Mu.
func (g *Guard) saveState(s *guardstate.State) error {
	if err := g.d.Sys.Write.WriteFile(guardstate.StateFile, s.Marshal(), 0o600); err != nil {
		return err
	}
	g.evMu.Lock()
	close(g.changed)
	g.changed = make(chan struct{})
	g.evMu.Unlock()
	return nil
}

func (g *Guard) record(op, user string, params any, ok bool) {
	if g.d.Audit == nil {
		return
	}
	e := audit.Entry{Time: g.d.Now().UTC().Format(time.RFC3339Nano), RequestID: "guard", User: user, Client: "guard",
		Op: op, OK: ok}
	if data, err := json.Marshal(params); err == nil {
		e.SetParams(data)
	}
	if !ok {
		e.ErrorCode = apierr.ExecFailed
	}
	if err := g.d.Audit.Log(e); err != nil {
		log.Printf("guard: audit log: %v", err)
	}
}

// Block acts on a hit. The incident is written before anything else, so smb, fs and cloud refuse at once; each
// later step that fails is recorded in the incident and the rest still run.
func (g *Guard) Block(ctx context.Context, hit Hit) (guardstate.Incident, bool) {
	now := g.d.Now()
	guardstate.Mu.Lock()
	s, err := guardstate.Read(g.d.Sys.Files)
	if err != nil {
		// The state cannot be read: fs, cloud and the enabling of Samba accounts already refuse everything (fail
		// closed), but Samba itself does not read it, so the account is still stopped there.
		guardstate.Mu.Unlock()
		log.Printf("guard: state unreadable, hit not recorded: %v", err)
		g.emergency(ctx, hit)
		return guardstate.Incident{}, false
	}
	for _, in := range s.Active() {
		if (hit.Account != "" && in.Account == hit.Account) || (hit.Account == "" && in.Account == "" && in.Share == hit.Share) {
			guardstate.Mu.Unlock()
			return in, false // already blocked
		}
	}
	if hit.First.IsZero() || hit.First.After(now) {
		hit.First = now
	}
	in := guardstate.Incident{ID: "g" + strconv.Itoa(s.NextID), Opened: now, Account: hit.Account, Address: hit.Address,
		Share: hit.Share, Reason: hit.Reason, Detail: hit.Detail, FirstSuspicious: hit.First, Files: hit.Files,
		Holds: []guardstate.Hold{}, Errors: []string{}, Active: true, SMBWasEnabled: hit.Account != ""}
	if in.Files == nil {
		in.Files = []string{}
	}
	s.NextID++
	s.Incidents = append(s.Incidents, in)
	s.Add(guardstate.Event{Time: now, Type: "detected", Incident: in.ID, Account: in.Account, Address: in.Address,
		Share: in.Share, Detail: in.Reason + ": " + in.Detail})
	if err := g.saveState(s); err != nil {
		guardstate.Mu.Unlock()
		log.Printf("guard: cannot write the state: %v", err)
		g.emergency(ctx, hit)
		return in, false
	}
	guardstate.Mu.Unlock()
	g.record("guard.block", in.Account, map[string]string{"incident": in.ID, "reason": in.Reason, "share": in.Share,
		"address": in.Address}, true)

	var errs []string
	var evs []guardstate.Event
	ev := func(typ, detail string) {
		evs = append(evs, guardstate.Event{Time: g.d.Now(), Type: typ, Incident: in.ID, Account: in.Account, Detail: detail})
	}
	if _, _, dir := directory.Split(in.Account); dir {
		var derrs []string
		in, derrs = g.blockDirectory(ctx, in, ev)
		errs = append(errs, derrs...)
	} else if in.Account != "" {
		// Samba refuses the account by "invalid users", a second layer for a local one.
		if err := g.writeBlocked(ctx); err != nil {
			errs = append(errs, "refuse the account in smb.conf: "+sysexec.FirstLine(err.Error()))
		}
		if _, err := sysexec.Op(ctx, g.d.Sys.Exec, "smbpasswd", "-d", in.Account); err != nil {
			errs = append(errs, "disable the Samba account: "+sysexec.FirstLine(err.Error()))
		} else {
			ev("account_disabled", "Samba account disabled")
		}
		n, err := g.endSessions(ctx, in.Account, nil)
		if err != nil {
			errs = append(errs, "end the SMB sessions: "+sysexec.FirstLine(err.Error()))
		}
		ev("sessions_ended", fmt.Sprintf("%d SMB sessions ended", n))
	}
	holds, herrs := g.hold(ctx, in.ID, in.FirstSuspicious)
	errs = append(errs, herrs...)
	for _, h := range holds {
		kind := "clean"
		if h.Fresh {
			kind = "at the block"
		}
		ev("snapshot_held", h.Snapshot+" ("+kind+")")
	}
	stopped, err := g.stopCloud(ctx)
	if err != nil {
		errs = append(errs, "stop the cloud jobs: "+sysexec.FirstLine(err.Error()))
	}
	ev("cloud_paused", fmt.Sprintf("cloud runs refused; %d running jobs stopped", stopped))

	guardstate.Mu.Lock()
	defer guardstate.Mu.Unlock()
	s, err = guardstate.Read(g.d.Sys.Files)
	if err != nil {
		return in, true
	}
	for i := range s.Incidents {
		if s.Incidents[i].ID == in.ID {
			s.Incidents[i].Holds = holds
			s.Incidents[i].Errors = errs
			in = s.Incidents[i]
		}
	}
	for _, e := range evs {
		s.Add(e)
	}
	if err := g.saveState(s); err != nil {
		log.Printf("guard: cannot write the state: %v", err)
	}
	g.record("guard.block#end", in.Account, map[string]any{"incident": in.ID, "holds": len(holds), "errors": errs}, len(errs) == 0)
	return in, true
}

// emergency stops a hit whose incident could not be recorded: the Samba account disabled, its sessions ended and the
// running cloud jobs stopped, without holds (they are named after the incident). It is audited as a failed block.
func (g *Guard) emergency(ctx context.Context, hit Hit) {
	var errs []string
	if hit.Account != "" {
		if _, _, dir := directory.Split(hit.Account); dir {
			// No state to render invalid users from: the account and the spellings of its sessions are added to the
			// file as they stand; one that cannot be quoted makes the share read-only (not undone by a release: there
			// is no incident to release).
			list, lerr := g.sessions(ctx)
			names := spellings(hit.Account, list)
			if err := g.addBlocked(ctx, append([]string{hit.Account}, names...)...); err != nil {
				errs = append(errs, "refuse the account in smb.conf: "+sysexec.FirstLine(err.Error()))
			}
			if needShareBlock(hit.Account, names, lerr == nil) {
				if _, _, err := g.shareReadOnly(ctx, hit.Share); err != nil {
					errs = append(errs, "make the share read-only: "+sysexec.FirstLine(err.Error()))
				}
			}
		} else if _, err := sysexec.Op(ctx, g.d.Sys.Exec, "smbpasswd", "-d", hit.Account); err != nil {
			errs = append(errs, "disable the Samba account: "+sysexec.FirstLine(err.Error()))
		}
		if _, err := g.endSessions(ctx, hit.Account, nil); err != nil {
			errs = append(errs, "end the SMB sessions: "+sysexec.FirstLine(err.Error()))
		}
	}
	if _, err := g.stopCloud(ctx); err != nil {
		errs = append(errs, "stop the cloud jobs: "+sysexec.FirstLine(err.Error()))
	}
	g.record("guard.block", hit.Account, map[string]any{"reason": hit.Reason, "share": hit.Share, "address": hit.Address,
		"state": "not recorded", "errors": errs}, false)
}

// writeBlocked renders smb.BlockedConf from the incidents in force and reloads smbd when it changed.
func (g *Guard) writeBlocked(ctx context.Context) error {
	guardstate.Mu.Lock()
	accounts, err := smb.BlockedAccounts(g.d.Sys.Files)
	guardstate.Mu.Unlock()
	if err != nil {
		return err
	}
	_, err = smb.WriteBlocked(ctx, g.d.Sys, accounts)
	return err
}

// addBlocked adds accounts to smb.BlockedConf as they stand, for a block whose incident could not be recorded.
func (g *Guard) addBlocked(ctx context.Context, accounts ...string) error {
	old, _ := sysexec.ReadFile(g.d.Sys.Files, smb.BlockedConf, 1<<20)
	_, err := smb.WriteBlocked(ctx, g.d.Sys, append(smb.ParseBlocked(string(old)), accounts...))
	return err
}

// sessions lists the SMB sessions.
func (g *Guard) sessions(ctx context.Context) ([]smb.Session, error) {
	out, err := sysexec.Op(ctx, g.d.Sys.Exec, "smbstatus", "-j")
	if err != nil {
		return nil, err
	}
	return smb.ParseSessions(out)
}

// spelled reports whether logged, a directory account as the audit module wrote it, stands for real, one as smbd
// serves it (both NormUser's form). Samba's "%u" writes "_" for each byte it thinks unsafe (an apostrophe, a
// semicolon, a backquote...), so a "_" of logged stands for any byte of real but an ASCII letter or digit, and the
// lengths are equal. An innocent account that differs only there is blocked too: the guard fails closed.
func spelled(logged, real string) bool {
	if logged == real {
		return true
	}
	if len(logged) != len(real) {
		return false
	}
	for i := 0; i < len(logged); i++ {
		a, b := logged[i], real[i]
		if a == b {
			continue
		}
		if a != '_' || b == '\\' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' {
			return false
		}
	}
	return true
}

// spellings are the names of the SMB sessions that account (a directory account as the audit wrote it) stands
// for, NormUser's form, each once, account itself included when a session has it.
func spellings(account string, list []smb.Session) []string {
	out := []string{}
	for _, s := range list {
		real := NormUser(s.User)
		if _, _, dir := directory.Split(real); dir && spelled(account, real) && !slices.Contains(out, real) {
			out = append(out, real)
		}
	}
	sort.Strings(out)
	return out
}

// needShareBlock reports whether a directory account cannot be refused by name and its share must be made
// read-only instead: a spelling of its sessions cannot be quoted in "invalid users"; or no session told
// its spelling (listed false, or none matched) and the audit's own spelling cannot be quoted or has a "_" that may
// stand for another byte.
func needShareBlock(account string, names []string, listed bool) bool {
	for _, n := range names {
		if !directory.Quotable(n) {
			return true
		}
	}
	if listed && len(names) > 0 {
		return false
	}
	_, rest, _ := directory.Split(account)
	return !directory.Quotable(account) || strings.Contains(rest, "_")
}

// blockDirectory blocks a directory account: the spellings its sessions have are recorded in the
// incident, Samba refuses each one it can quote by "invalid users", the share is made read-only when the account
// cannot be refused by name, and its sessions are ended (never those of the local account of the same name).
// winbind has no disable of its own, so there is no smbpasswd.
func (g *Guard) blockDirectory(ctx context.Context, in guardstate.Incident, ev func(typ, detail string)) (guardstate.Incident, []string) {
	var errs []string
	list, lerr := g.sessions(ctx)
	if lerr != nil {
		errs = append(errs, "list the SMB sessions: "+sysexec.FirstLine(lerr.Error()))
	}
	matched := spellings(in.Account, list)
	if lerr == nil && len(matched) == 0 {
		// Said, not failed: the session may have ended already; the name or the share still blocks it.
		errs = append(errs, fmt.Sprintf("no SMB session of the account was listed (%d sessions)", len(list)))
	}
	in.Names = slices.DeleteFunc(slices.Clone(matched), func(n string) bool { return n == in.Account })
	if needShareBlock(in.Account, matched, lerr == nil) {
		ds, local, err := g.shareReadOnly(ctx, in.Share)
		switch {
		case err != nil:
			errs = append(errs, "make the share read-only: "+sysexec.FirstLine(err.Error()))
		case ds != "":
			in.ReadOnly = []string{ds}
			if local {
				in.ReadOnlyLocal = []string{ds}
			}
			ev("account_disabled", "the account cannot be refused by name: "+ds+" made read-only until the release")
		}
	}
	if len(in.Names) > 0 || len(in.ReadOnly) > 0 {
		guardstate.Mu.Lock()
		if s, err := guardstate.Read(g.d.Sys.Files); err == nil {
			for i := range s.Incidents {
				if s.Incidents[i].ID == in.ID {
					s.Incidents[i].Names, s.Incidents[i].ReadOnly, s.Incidents[i].ReadOnlyLocal = in.Names, in.ReadOnly, in.ReadOnlyLocal
				}
			}
			if err := g.saveState(s); err != nil {
				errs = append(errs, "record the spellings of the account: "+err.Error())
			}
		}
		guardstate.Mu.Unlock()
	}
	if err := g.writeBlocked(ctx); err != nil {
		errs = append(errs, "refuse the account in smb.conf: "+sysexec.FirstLine(err.Error()))
	} else if slices.ContainsFunc(append([]string{in.Account}, in.Names...), directory.Quotable) {
		ev("account_disabled", "directory account refused by Samba")
	}
	n, err := g.endSessions(ctx, in.Account, list)
	if err != nil {
		errs = append(errs, "end the SMB sessions: "+sysexec.FirstLine(err.Error()))
	}
	ev("sessions_ended", fmt.Sprintf("%d SMB sessions ended", n))
	return in, errs
}

// shareReadOnly makes the dataset of a watched share read-only, the share-level block of an account Samba cannot
// refuse by name. It returns the dataset ("" when it was read-only already) and whether readonly=off was set
// locally on it, so the release puts that back.
func (g *Guard) shareReadOnly(ctx context.Context, share string) (string, bool, error) {
	ds := ""
	g.mu.Lock()
	for _, s := range g.r.Shares {
		if strings.EqualFold(s.Name, share) {
			ds = s.Dataset
		}
	}
	g.mu.Unlock()
	if ds == "" {
		return "", false, fmt.Errorf("share %q is not watched", share)
	}
	if err := g.d.Pools.CheckDataset(ds); err != nil {
		return "", false, fmt.Errorf("%s: outside the NAS pools", ds)
	}
	out, err := sysexec.Op(ctx, g.d.Sys.Exec, "zfs", "get", "-H", "-o", "value,source", "readonly", ds)
	if err != nil {
		return "", false, err
	}
	value, source, _ := strings.Cut(strings.TrimSpace(string(out)), "\t")
	if value == "on" {
		return "", false, nil
	}
	if _, err := sysexec.Op(ctx, g.d.Sys.Exec, "zfs", "set", "readonly=on", ds); err != nil {
		return "", false, err
	}
	return ds, source == "local", nil
}

// endSessions stops the smbd processes serving the account; list is smbstatus's answer, or nil to ask it now.
func (g *Guard) endSessions(ctx context.Context, account string, list []smb.Session) (int, error) {
	if list == nil {
		var err error
		if list, err = g.sessions(ctx); err != nil {
			return 0, err
		}
	}
	_, _, dir := directory.Split(account)
	n := 0
	var firstErr error
	for _, s := range list {
		user := strings.ToLower(s.User)
		if i := strings.LastIndexByte(user, '\\'); i >= 0 {
			user = user[i+1:]
		}
		mine := user == NormUser(account)
		if dir {
			// A directory account: its own sessions only (each spelling the audit's stands for), never those of the
			// local account of the same name.
			mine = spelled(NormUser(account), NormUser(s.User))
		}
		if !mine || s.PID <= 1 {
			continue
		}
		if _, err := sysexec.Op(ctx, g.d.Sys.Exec, "smbcontrol", strconv.Itoa(s.PID), "shutdown"); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		n++
	}
	return n, firstErr
}

// datasets are the watched datasets, each once.
func (g *Guard) datasets() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	seen := map[string]bool{}
	out := []string{}
	for _, s := range g.r.Shares {
		if !seen[s.Dataset] {
			seen[s.Dataset] = true
			out = append(out, s.Dataset)
		}
	}
	sort.Strings(out)
	return out
}

// hold puts the incident's hold on the newest snapshot of each watched dataset made before the first suspicious
// change, and on a fresh snapshot (which keeps what was written since and not reached yet).
func (g *Guard) hold(ctx context.Context, id string, first time.Time) ([]guardstate.Hold, []string) {
	tag := guardstate.HoldTag + id
	holds := []guardstate.Hold{}
	var errs []string
	for _, ds := range g.datasets() {
		if err := g.d.Pools.CheckDataset(ds); err != nil {
			errs = append(errs, ds+": outside the NAS pools")
			continue
		}
		out, err := sysexec.Op(ctx, g.d.Sys.Exec, "zfs", "list", "-Hp", "-t", "snapshot", "-d", "1", "-s", "createtxg",
			"-o", "name,creation", ds)
		if err != nil {
			errs = append(errs, ds+": list the snapshots: "+sysexec.FirstLine(err.Error()))
		} else {
			clean := ""
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				name, created, ok := strings.Cut(line, "\t")
				sec, perr := strconv.ParseInt(strings.TrimSpace(created), 10, 64)
				if !ok || perr != nil || !strings.HasPrefix(name, ds+"@") {
					continue
				}
				if time.Unix(sec, 0).Before(first) {
					clean = name
				}
			}
			if clean != "" {
				if _, err := sysexec.Op(ctx, g.d.Sys.Exec, "zfs", "hold", tag, clean); err != nil && !alreadyHeld(err) {
					errs = append(errs, clean+": hold: "+sysexec.FirstLine(err.Error()))
				} else {
					holds = append(holds, guardstate.Hold{Snapshot: clean})
				}
			} else {
				errs = append(errs, ds+": no snapshot older than the first suspicious change")
			}
		}
		fresh := ds + "@" + tag + "-" + g.d.Now().UTC().Format("20060102-150405")
		if _, err := sysexec.Op(ctx, g.d.Sys.Exec, "zfs", "snapshot", fresh); err != nil {
			errs = append(errs, fresh+": "+sysexec.FirstLine(err.Error()))
			continue
		}
		if _, err := sysexec.Op(ctx, g.d.Sys.Exec, "zfs", "hold", tag, fresh); err != nil {
			errs = append(errs, fresh+": hold: "+sysexec.FirstLine(err.Error()))
			continue
		}
		holds = append(holds, guardstate.Hold{Snapshot: fresh, Fresh: true})
	}
	return holds, errs
}

func alreadyHeld(err error) bool {
	var ee *sysexec.ExitError
	return errors.As(err, &ee) && strings.Contains(ee.Stderr, "tag already exists")
}

// stopCloud stops the cloud jobs that are running (rclone ends; nothing is deleted).
func (g *Guard) stopCloud(ctx context.Context) (int, error) {
	if g.d.Jobs == nil {
		return 0, nil
	}
	list, err := g.d.Jobs.List(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	var firstErr error
	for _, j := range list {
		if !strings.HasPrefix(j.Kind, "cloud.") || (j.State != "running" && j.State != "starting") {
			continue
		}
		if _, err := g.d.Jobs.Cancel(ctx, j.ID); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		n++
	}
	return n, firstErr
}

// ---- release ----

type releaseParams struct {
	Incident       string `json:"incident"`
	ConfirmAccount string `json:"confirm_account"`
	EnableAccount  bool   `json:"enable_account"`
	ReleaseHolds   bool   `json:"release_holds"`
}

func (g *Guard) release(ctx context.Context, raw json.RawMessage) (any, error) {
	var p releaseParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badParams("invalid parameters")
	}
	guardstate.Mu.Lock()
	s, err := g.readState()
	if err != nil {
		guardstate.Mu.Unlock()
		return nil, err
	}
	idx := -1
	for i, in := range s.Incidents {
		if in.ID == p.Incident {
			idx = i
		}
	}
	if idx < 0 {
		guardstate.Mu.Unlock()
		return nil, apierr.New(apierr.NotFound, "no such incident")
	}
	in := s.Incidents[idx]
	if p.ConfirmAccount != in.Account {
		guardstate.Mu.Unlock()
		return nil, badParams("confirm_account must be the blocked account (empty for an incident without one)")
	}
	if !in.Active && !p.ReleaseHolds {
		guardstate.Mu.Unlock()
		return nil, apierr.New(apierr.Busy, "the incident is released already")
	}
	if p.ReleaseHolds {
		// A lock date in force on a held snapshot's dataset refuses the whole call before anything changes.
		datasets, seen := []string{}, map[string]bool{}
		for _, h := range in.Holds {
			if ds, _, err := g.d.Pools.CheckSnapshot(h.Snapshot); err == nil && !seen[ds] {
				seen[ds] = true
				datasets = append(datasets, ds)
			}
		}
		if err := zfs.CheckUnlocked(ctx, g.d.Sys, g.d.Now(), datasets...); err != nil {
			guardstate.Mu.Unlock()
			return nil, err
		}
	}
	now := g.d.Now()
	wasActive := in.Active
	s.Incidents[idx].Active = false
	if wasActive {
		s.Incidents[idx].Released = &now
		s.Add(guardstate.Event{Time: now, Type: "released", Incident: in.ID, Account: in.Account, Detail: "incident released"})
	}
	// The share-level block ends with its incident, unless another one in force made the same dataset read-only.
	writable := []string{}
	if wasActive {
		for _, ds := range in.ReadOnly {
			kept := false
			for _, o := range s.Active() {
				kept = kept || slices.Contains(o.ReadOnly, ds)
			}
			if !kept {
				writable = append(writable, ds)
			}
		}
	}
	if err := g.saveState(s); err != nil {
		guardstate.Mu.Unlock()
		return nil, apierr.New(apierr.Internal, "cannot write the state of the guard")
	}
	guardstate.Mu.Unlock()
	// Samba admits the account again once no incident in force names it.
	if err := g.writeBlocked(ctx); err != nil {
		return nil, err
	}
	for _, ds := range writable {
		if err := g.d.Pools.CheckDataset(ds); err != nil {
			continue
		}
		args := []string{"inherit", "readonly", ds}
		if slices.Contains(in.ReadOnlyLocal, ds) {
			args = []string{"set", "readonly=off", ds}
		}
		if _, err := sysexec.Op(ctx, g.d.Sys.Exec, "zfs", args...); err != nil {
			return nil, err
		}
	}

	res := map[string]any{"incident": in.ID, "account_enabled": false, "holds_released": []string{}}
	enable := wasActive && p.EnableAccount && in.Account != "" && in.SMBWasEnabled
	if enable {
		// Another incident may still block the account.
		guardstate.Mu.Lock()
		s2, err := g.readState()
		blocked := err != nil || s2.BlockedAccount(in.Account)
		guardstate.Mu.Unlock()
		if !blocked && validate.Managed(g.d.Sys.Files, "etc/passwd", in.Account) == nil {
			if _, err := sysexec.Op(ctx, g.d.Sys.Exec, "smbpasswd", "-e", in.Account); err != nil {
				return nil, err
			}
			res["account_enabled"] = true
		}
	}
	if p.ReleaseHolds {
		released := []string{}
		for _, h := range in.Holds {
			if _, _, err := g.d.Pools.CheckSnapshot(h.Snapshot); err != nil {
				continue
			}
			if _, err := sysexec.Op(ctx, g.d.Sys.Exec, "zfs", "release", guardstate.HoldTag+in.ID, h.Snapshot); err != nil {
				var ee *sysexec.ExitError
				if errors.As(err, &ee) && (strings.Contains(ee.Stderr, "no such tag") || strings.Contains(ee.Stderr, "could not find")) {
					continue
				}
				return nil, err
			}
			released = append(released, h.Snapshot)
		}
		res["holds_released"] = released
		if len(released) > 0 {
			guardstate.Mu.Lock()
			if s3, err := g.readState(); err == nil {
				s3.Add(guardstate.Event{Time: g.d.Now(), Type: "holds_released", Incident: in.ID, Account: in.Account,
					Detail: strings.Join(released, " ")})
				_ = g.saveState(s3)
			}
			guardstate.Mu.Unlock()
		}
	}
	return res, nil
}

// ---- the watcher ----

// Idle and busy intervals of the audit reader while the journal is asked on a timer (the long-lived reader of
// is not running): once a second while Samba is quiet, five times a second while audit lines keep coming
// (a script on small files changes hundreds of them a second, so every 200 ms of reaction counts).
const (
	idlePoll = time.Second
	busyPoll = 200 * time.Millisecond
)

// Run feeds the audit lines to the detector and checks the canaries every minute, until ctx ends. While the
// reader follows the journal the watcher sleeps until a line arrives; otherwise it asks every second, or every
// 200 ms while lines keep coming.
func (g *Guard) Run(ctx context.Context) {
	timer := time.NewTimer(idlePoll)
	defer timer.Stop()
	lastCanary := g.d.Now()
	pusher, _ := g.d.Source.(Pusher)
	var ready <-chan struct{}
	if pusher != nil {
		ready = pusher.Ready()
		defer pusher.Pause()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-ready:
		case <-g.kick:
		}
		next := idlePoll
		if g.step(ctx) > 0 {
			next = busyPoll
		}
		if pusher != nil {
			if mode, _ := pusher.Mode(); mode == "follow" {
				// Nothing to ask: the reader wakes the watcher. The timer is only for the minute's checks.
				next = max(idlePoll, time.Minute-g.d.Now().Sub(lastCanary))
			}
		}
		timer.Reset(next)
		if g.d.Now().Sub(lastCanary) >= time.Minute {
			lastCanary = g.d.Now()
			g.CanaryStep(ctx)
			g.WormStep(ctx)
		}
	}
}

// Step reads the new audit lines and blocks on every hit.
func (g *Guard) Step(ctx context.Context) { g.step(ctx) }

// step is Step returning the number of audit lines read. While the guard is off or watches no share the source is
// not read at all (the journal would be asked every second for lines nobody counts); when the rules need the lines
// again the reading starts from that moment, never from where it stopped.
func (g *Guard) step(ctx context.Context) int {
	g.mu.Lock()
	if !g.r.watching() {
		g.sourceErr = ""
		g.mu.Unlock()
		if p, ok := g.d.Source.(Pusher); ok {
			p.Pause()
		}
		return 0
	}
	resume := g.resume
	g.resume = time.Time{}
	g.mu.Unlock()
	if s, ok := g.d.Source.(Resumer); ok && !resume.IsZero() {
		s.Resume(resume)
	}
	lines, err := g.d.Source.Poll(ctx)
	g.mu.Lock()
	if err != nil {
		g.sourceErr = sysexec.FirstLine(err.Error())
	} else {
		g.sourceErr = ""
	}
	if !g.r.watching() {
		// The rules changed while the journal was read.
		g.sourceErr = ""
		g.mu.Unlock()
		return 0
	}
	paths := map[string]string{}
	for _, s := range g.r.Shares {
		paths[s.Name] = s.Path
	}
	var hits []Hit
	member := len(lines) > 0 && directory.Member(g.d.Sys.Files)
	for _, l := range lines {
		g.lastLine = l.Time
		if a, ok := ParseAuditMember(l.Time, l.Msg, paths, member); ok {
			if h := g.det.Observe(a); h != nil {
				hits = append(hits, *h)
			}
		}
	}
	g.mu.Unlock()
	for _, h := range hits {
		g.Block(ctx, h)
	}
	return len(lines)
}

// CanaryStep opens an incident without an account for a share whose canary changed with no SMB client caught
// (NFS, the host): the snapshots are held and the cloud runs paused.
func (g *Guard) CanaryStep(ctx context.Context) {
	g.mu.Lock()
	r := g.r
	g.mu.Unlock()
	if !r.Enabled || !r.Canaries {
		return
	}
	guardstate.Mu.Lock()
	s, err := guardstate.Read(g.d.Sys.Files)
	guardstate.Mu.Unlock()
	if err != nil {
		return
	}
	busy := map[string]bool{}
	for _, in := range s.Active() {
		busy[strings.ToLower(in.Share)] = true
	}
	for _, sh := range r.Shares {
		if busy[strings.ToLower(sh.Name)] {
			continue
		}
		if st := CheckCanaries(sh); !st.OK {
			files := []string{}
			for _, b := range st.Bad {
				files = append(files, strings.ToLower(sh.Name)+"/"+b)
			}
			g.Block(ctx, Hit{Share: sh.Name, Reason: "canary_changed", Files: files, First: g.d.Now().Add(-time.Minute),
				Detail: "a canary file is missing or changed, by no SMB client the audit saw: " + strings.Join(st.Bad, ", ")})
		}
	}
}

// ---- the journal ----

// Journal reads the audit module's lines (syslog identifier smbd_audit) from the journal, after a cursor.
type Journal struct {
	Exec   sysexec.Runner
	Since  time.Time
	cursor string
}

type journalEntry struct {
	Cursor   string          `json:"__CURSOR"`
	Realtime string          `json:"__REALTIME_TIMESTAMP"`
	Message  json.RawMessage `json:"MESSAGE"`
}

// Resume implements Resumer: the cursor is dropped and the next read starts at t.
func (j *Journal) Resume(t time.Time) { j.cursor, j.Since = "", t }

// args are the arguments of journalctl for the lines after the place reached: the fixed selection, then the
// cursor, or the start time while no line has been read.
func (j *Journal) args(extra ...string) []string {
	args := append([]string{"-q", "--no-pager", "-o", "json", "--output-fields=MESSAGE", "-t", "smbd_audit"}, extra...)
	if j.cursor != "" {
		return append(args, "--after-cursor="+j.cursor)
	}
	return append(args, "--since=@"+strconv.FormatInt(j.Since.Unix(), 10))
}

// Poll implements Source.
func (j *Journal) Poll(ctx context.Context) ([]Line, error) {
	out, err := sysexec.Op(sysexec.WithTimeout(ctx, 20*time.Second), j.Exec, "journalctl", j.args()...)
	if err != nil {
		return nil, err
	}
	return j.parse(out), nil
}

func (j *Journal) parse(out []byte) []Line {
	var lines []Line
	for _, raw := range bytes.Split(out, []byte("\n")) {
		if l, ok := j.parseLine(raw); ok {
			lines = append(lines, l)
		}
	}
	return lines
}

// parseLine reads one entry of the journal and moves the cursor to it.
func (j *Journal) parseLine(raw []byte) (Line, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return Line{}, false
	}
	var e journalEntry
	if err := json.Unmarshal(raw, &e); err != nil {
		return Line{}, false
	}
	if e.Cursor != "" {
		j.cursor = e.Cursor
	}
	usec, _ := strconv.ParseInt(e.Realtime, 10, 64)
	var msg string
	if err := json.Unmarshal(e.Message, &msg); err != nil {
		// The journal gives a message that is not UTF-8 as an array of bytes.
		var b []byte
		var ints []int
		if json.Unmarshal(e.Message, &ints) != nil {
			return Line{}, false
		}
		for _, n := range ints {
			b = append(b, byte(n))
		}
		msg = string(b)
	}
	return Line{Time: time.UnixMicro(usec), Msg: msg}, true
}
