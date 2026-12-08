// SPDX-License-Identifier: AGPL-3.0-only

// Package guard is the module "guard": the ransomware protection as the
// backend sees it. Detection and the block run on the host (agent family guard, invariant 10); this module keeps the
// rules as desired state (applied with guard.apply on every share change and by Re-apply), mirrors the host's
// events as typed events, and acts on an incident: the interface user linked to the blocked NAS account is disabled
// and its sessions ended (an administrator too), and every cloud task is paused through the path (cloudsync
// listens to guard.incident.opened). It also releases incidents, sets lock dates and runs the guided restore.
package guard

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/jobs"
	"github.com/81ondoz/ananas/server/internal/module"
	"github.com/81ondoz/ananas/server/internal/nas"
)

// Event types (the data of each carries the incident, account, share and reason only, never file names).
const (
	EvOpened        = "guard.incident.opened"   // error: an incident is in force on the host
	EvReleased      = "guard.incident.released" // info
	EvAccount       = "guard.account.disabled"  // warning: the Samba account was disabled on the host
	EvUser          = "guard.user.disabled"     // warning: the interface user linked to it was disabled
	EvUserEnabled   = "guard.user.enabled"      // info: the release enabled it again
	EvSessions      = "guard.sessions.ended"    // warning
	EvHeld          = "guard.snapshot.held"     // warning
	EvCloud         = "guard.cloud.paused"      // warning: running cloud jobs were stopped on the host
	EvHoldsReleased = "guard.holds.released"    // info
	EvApplied       = "guard.rules.applied"     // info
	EvApplyFailed   = "guard.apply.failed"      // warning
	EvLock          = "guard.lock.set"          // info
	EvRestore       = "guard.restore.started"   // info
)

// system_kv keys.
const (
	rulesKey   = "guard.rules"
	appliedKey = "guard.applied"
	seqKey     = "guard.events.seq"
	handledKey = "guard.handled"
)

// actor is the audit name of the module's own calls.
const actor = "system"

// Service is the module.
type Service struct {
	DB     *sql.DB
	Agent  *agentclient.Client // nil: the routes answer 503 and the loop idles
	Auth   *auth.Service
	Jobs   *jobs.Manager
	Events *eventlog.Log
	Logger *slog.Logger
	Now    func() time.Time
	// Wait is how long the host is asked to hold guard.events open for the next event (default 50 s);
	// Tick is the pause between two rounds when the host cannot wait or answers early (default 5 s); Reconcile is
	// how often the incidents are read in full even without a new event (default 1 min).
	Wait, Tick, Reconcile time.Duration

	mu    sync.Mutex // one apply at a time
	pollM sync.Mutex // one poll at a time
	// noWaitUntil is set when the agent refused wait_seconds; the loop's own.
	noWaitUntil time.Time
}

// New fills in the defaults, attaches the listeners and the hook of the write-once shares, and returns s.
func New(s *Service) *Service {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Logger == nil {
		s.Logger = slog.Default()
	}
	if s.Tick == 0 {
		s.Tick = 5 * time.Second
	}
	if s.Wait == 0 {
		s.Wait = 50 * time.Second
	}
	if s.Reconcile == 0 {
		s.Reconcile = time.Minute
	}
	db := s.DB
	nas.WormSource = func(ctx context.Context, d *sql.DB) (map[string]int, error) {
		if d == nil {
			d = db
		}
		r, err := loadRules(ctx, d)
		if err != nil {
			return nil, err
		}
		out := map[string]int{}
		for _, w := range r.Worm {
			if w.Folder == "" {
				out[w.Share] = w.GraceSeconds
			}
		}
		return out, nil
	}
	if s.Events != nil {
		// Every share change applies the rules again: a new share is watched and gets its canaries.
		s.Events.Listen("shares.", func(eventlog.Event) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			_ = s.Apply(ctx, actor)
		})
	}
	return s
}

// Module returns the module of the registry.
func (s *Service) Module(w module.Web) *module.Module {
	h := handlers{s, w}
	return &module.Module{
		Name: "guard",
		Capabilities: []module.Capability{
			{Name: "guard.read", Description: "See the ransomware guard: incidents, events, rules, write-once folders and lock dates"},
			{Name: "guard.write", Description: "Change the guard's rules, release incidents, set lock dates and restore files"},
		},
		EventTypes: []string{"guard."},
		Routes: func(r chi.Router, need module.Guard) {
			r.With(need("guard.read")).Group(func(r chi.Router) {
				r.Get("/guard", h.state)
				r.Get("/guard/events", h.events)
				r.Get("/guard/restore/changes", h.changes)
			})
			r.With(need("guard.write")).Group(func(r chi.Router) {
				r.Put("/guard/rules", h.putRules)
				r.Post("/guard/apply", h.apply)
				r.Post("/guard/incidents/{id}/release", h.release)
				r.Post("/guard/locks", h.lock)
				r.Post("/guard/restore", h.restore)
			})
		},
	}
}

type handlers struct {
	*Service
	module.Web
}

func (s *Service) event(ctx context.Context, severity, typ, act string, obj eventlog.Object, message string, data any) {
	if s.Events != nil {
		_ = s.Events.Add(context.WithoutCancel(ctx), severity, typ, act, obj, message, data)
	}
}

// ---- rules ----

// Rules is the desired state of the guard (GuardRules in api/openapi.yaml).
type Rules struct {
	Enabled        bool       `json:"enabled"`
	RateFiles      int        `json:"rate_files"`
	RateSeconds    int        `json:"rate_seconds"`
	DeleteFiles    int        `json:"delete_files"`
	ExtensionFiles int        `json:"extension_files"`
	Extensions     []string   `json:"extensions"`
	Canaries       bool       `json:"canaries"`
	Exclusions     Exclusions `json:"exclusions"`
	Worm           []Worm     `json:"worm"`
}

// Exclusions skip everything for an account, a client address or subnet, or a share.
type Exclusions struct {
	Accounts  []string `json:"accounts"`
	Addresses []string `json:"addresses"`
	Shares    []string `json:"shares"`
}

// Worm is one write-once share (Folder empty) or folder.
type Worm struct {
	Share        string `json:"share"`
	Folder       string `json:"folder"`
	GraceSeconds int    `json:"grace_seconds"`
}

// DefaultRules are the rules of a new installation: on, with canaries, the thresholds of.
func DefaultRules() Rules {
	return Rules{Enabled: true, RateFiles: 40, RateSeconds: 60, DeleteFiles: 500, ExtensionFiles: 3, Extensions: []string{},
		Canaries: true, Exclusions: Exclusions{Accounts: []string{}, Addresses: []string{}, Shares: []string{}}, Worm: []Worm{}}
}

var (
	extRe     = regexp.MustCompile(`^\.[a-z0-9_!.-]{1,24}$`)
	accountRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,30}$`)
	shareRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,79}$`)
)

// ValidFolder checks a write-once folder: empty, or a clean path relative to the share root outside .zfs, the recycle
// bins and the upload area (the agent checks the same).
func ValidFolder(f string) bool {
	if f == "" {
		return true
	}
	if len(f) > 1024 || strings.HasPrefix(f, "/") || path.Clean(f) != f || f == "." || f == ".." || strings.HasPrefix(f, "../") {
		return false
	}
	for _, r := range f {
		if unicode.IsControl(r) {
			return false
		}
	}
	first, _, _ := strings.Cut(f, "/")
	return first != ".zfs" && first != ".recycle" && first != ".ananas-upload"
}

// errInvalid is a rule the API refuses with 400.
type errInvalid string

func (e errInvalid) Error() string { return string(e) }

// validate checks r against the shares and normalises it.
func (r *Rules) validate(shares []nas.Share) error {
	switch {
	case r.RateFiles < 5 || r.RateFiles > 100000, r.RateSeconds < 10 || r.RateSeconds > 3600,
		r.DeleteFiles < 5 || r.DeleteFiles > 1000000, r.ExtensionFiles < 1 || r.ExtensionFiles > 1000:
		return errInvalid("a threshold is out of range")
	case len(r.Extensions) > 200, len(r.Exclusions.Accounts) > 100, len(r.Exclusions.Addresses) > 100,
		len(r.Exclusions.Shares) > 500, len(r.Worm) > 200:
		return errInvalid("too many entries in a list")
	}
	for i, e := range r.Extensions {
		r.Extensions[i] = strings.ToLower(e)
		if !extRe.MatchString(r.Extensions[i]) {
			return errInvalid("an extension starts with a dot and uses letters, digits and _!.- only")
		}
	}
	for _, a := range r.Exclusions.Accounts {
		if !accountRe.MatchString(a) {
			return errInvalid("an excluded account is not a NAS account name")
		}
	}
	for _, a := range r.Exclusions.Addresses {
		if _, err := netip.ParsePrefix(a); err != nil {
			if _, err := netip.ParseAddr(a); err != nil {
				return errInvalid("an excluded address is neither an address nor a subnet")
			}
		}
	}
	for _, sh := range r.Exclusions.Shares {
		if !shareRe.MatchString(sh) {
			return errInvalid("an excluded share is not a share name")
		}
	}
	byName := map[string]nas.Share{}
	for _, sh := range shares {
		byName[strings.ToLower(sh.Name)] = sh
	}
	seen := map[string]bool{}
	for i, w := range r.Worm {
		sh, ok := byName[strings.ToLower(w.Share)]
		if !ok {
			return errInvalid(fmt.Sprintf("no share %q", w.Share))
		}
		r.Worm[i].Share = sh.Name
		if !ValidFolder(w.Folder) {
			return errInvalid("a write-once folder must be a clean path relative to the share root")
		}
		if w.GraceSeconds < 60 || w.GraceSeconds > 315360000 {
			return errInvalid("the write-once grace period is 60 seconds to 10 years")
		}
		if w.Folder == "" && sh.TimeMachine {
			return errInvalid(fmt.Sprintf("the Time Machine share %s cannot be write-once as a whole", sh.Name))
		}
		key := strings.ToLower(sh.Name) + "\x00" + w.Folder
		if seen[key] {
			return errInvalid("a write-once rule is given twice")
		}
		seen[key] = true
	}
	return nil
}

func (r *Rules) fill() {
	d := DefaultRules()
	for _, l := range []*[]string{&r.Extensions, &r.Exclusions.Accounts, &r.Exclusions.Addresses, &r.Exclusions.Shares} {
		if *l == nil {
			*l = []string{}
		}
	}
	if r.Worm == nil {
		r.Worm = d.Worm
	}
}

func kvGet(ctx context.Context, db *sql.DB, key string, v any) (bool, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value FROM system_kv WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal([]byte(raw), v)
}

func kvPut(ctx context.Context, db *sql.DB, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO system_kv (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, string(raw))
	return err
}

// loadRules returns the saved rules, or the defaults when none were ever saved.
func loadRules(ctx context.Context, db *sql.DB) (Rules, error) {
	r := DefaultRules()
	if _, err := kvGet(ctx, db, rulesKey, &r); err != nil {
		return Rules{}, err
	}
	r.fill()
	return r, nil
}

// Applied is when the rules last reached the host and why the last try failed.
type Applied struct {
	At    *time.Time `json:"at"`
	Error string     `json:"error"`
}

func (s *Service) call(ctx context.Context, user, op string, params any) (json.RawMessage, error) {
	if s.Agent == nil {
		return nil, agentclient.ErrUnavailable
	}
	return s.Agent.Call(ctx, user, op, params)
}

// agentRules is the parameter of guard.apply.
func agentRules(r Rules, shares []nas.Share) map[string]any {
	watched := make([]map[string]string, 0, len(shares))
	byName := map[string]string{}
	for _, sh := range shares {
		watched = append(watched, map[string]string{"name": sh.Name, "dataset": sh.Dataset})
		byName[strings.ToLower(sh.Name)] = sh.Dataset
	}
	worm := []map[string]any{}
	for _, w := range r.Worm {
		if ds := byName[strings.ToLower(w.Share)]; ds != "" {
			worm = append(worm, map[string]any{"dataset": ds, "folder": w.Folder, "grace_seconds": w.GraceSeconds})
		}
	}
	return map[string]any{"enabled": r.Enabled, "rate_files": r.RateFiles, "rate_seconds": r.RateSeconds,
		"delete_files": r.DeleteFiles, "extension_files": r.ExtensionFiles, "extensions": r.Extensions,
		"canaries": r.Canaries, "exclusions": r.Exclusions, "shares": watched, "worm": worm}
}

// Apply sends the saved rules to the host (desired state) and records the outcome. It is called on every share
// change, by Re-apply, at start and after the rules change.
func (s *Service) Apply(ctx context.Context, user string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.applyLocked(ctx, user)
	s.recordApply(ctx, user, err)
	return err
}

// recordApply saves the outcome of an apply (applied.at on success, applied.error otherwise).
func (s *Service) recordApply(ctx context.Context, user string, err error) {
	a := Applied{}
	_, _ = kvGet(ctx, s.DB, appliedKey, &a)
	if err != nil {
		a.Error = err.Error()
		s.event(ctx, eventlog.Warning, EvApplyFailed, user, eventlog.Object{Type: "guard", ID: "rules"},
			"The ransomware guard's rules could not be applied to the host: "+err.Error(), nil)
	} else {
		now := s.Now().UTC()
		a.At, a.Error = &now, ""
	}
	_ = kvPut(context.WithoutCancel(ctx), s.DB, appliedKey, a)
}

func (s *Service) applyLocked(ctx context.Context, user string) error {
	if s.Agent == nil {
		return agentclient.ErrUnavailable
	}
	// Invariant 11: a database that has not adopted the host (a recreated container before its
	// restore) never replaces the host's rules: they would watch no share and drop every write-once rule.
	call := func(ctx context.Context, op string, params any) (json.RawMessage, error) {
		return s.call(ctx, user, op, params)
	}
	if _, err := nas.RequireAdopted(ctx, s.DB, call); err != nil {
		return err
	}
	r, err := loadRules(ctx, s.DB)
	if err != nil {
		return err
	}
	shares, err := nas.Shares(ctx, s.DB)
	if err != nil {
		return err
	}
	_, err = s.call(ctx, user, "guard.apply", agentRules(r, shares))
	return err
}

// wholeShares are the whole write-once shares of r with their grace.
func wholeShares(r Rules) map[string]int {
	out := map[string]int{}
	for _, w := range r.Worm {
		if w.Folder == "" {
			out[strings.ToLower(w.Share)] = w.GraceSeconds
		}
	}
	return out
}

func sameMap(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// SaveRules validates and saves r, applies it, and writes the Samba configuration again when the whole write-once
// shares changed (vfs_worm lives in smb.conf). err is a refusal or a database error (nothing saved); applyErr is why
// the host did not take the saved rules (also recorded as applied.error).
func (s *Service) SaveRules(ctx context.Context, user string, r Rules) (applyErr, err error) {
	r.fill()
	shares, err := nas.Shares(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	if err := r.validate(shares); err != nil {
		return nil, err
	}
	old, err := loadRules(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	if err := kvPut(ctx, s.DB, rulesKey, r); err != nil {
		return nil, err
	}
	s.event(ctx, eventlog.Info, EvApplied, user, eventlog.Object{Type: "guard", ID: "rules"}, "The ransomware guard's rules were changed", nil)
	if err := s.Apply(ctx, user); err != nil {
		return err, nil
	}
	if !sameMap(wholeShares(old), wholeShares(r)) && s.Agent != nil {
		call := func(ctx context.Context, op string, params any) (json.RawMessage, error) {
			return s.Agent.Call(ctx, user, op, params)
		}
		// Invariant 11: never rewrite the shares of a host this database has not adopted.
		_, err := nas.RequireAdopted(ctx, s.DB, call)
		if err == nil {
			err = nas.Apply(ctx, s.DB, call, false)
		}
		if err != nil {
			s.recordApply(ctx, user, fmt.Errorf("the write-once shares did not reach Samba: %w", err))
			return err, nil
		}
	}
	return nil, nil
}
