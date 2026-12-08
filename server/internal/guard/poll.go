// SPDX-License-Identifier: AGPL-3.0-only

package guard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/eventlog"
)

// hostEvent is one event of guard.events.
type hostEvent struct {
	Seq      int64     `json:"seq"`
	Time     time.Time `json:"time"`
	Type     string    `json:"type"`
	Incident string    `json:"incident,omitempty"`
	Account  string    `json:"account,omitempty"`
	Address  string    `json:"address,omitempty"`
	Share    string    `json:"share,omitempty"`
	Detail   string    `json:"detail"`
}

type hostEvents struct {
	Events  []hostEvent `json:"events"`
	LastSeq int64       `json:"last_seq"`
}

// mirrored maps the host's event types to typed events. "detected" is not mirrored: Reconcile emits
// guard.incident.opened once per incident, whether the backend saw the event or only the incident (the LXC was down).
var mirrored = map[string]struct{ typ, severity, message string }{
	"account_disabled": {EvAccount, eventlog.Warning, "The NAS account %[1]s was disabled on the host"},
	"sessions_ended":   {EvSessions, eventlog.Warning, "The SMB sessions of %[1]s were ended"},
	"snapshot_held":    {EvHeld, eventlog.Warning, "A snapshot was held for incident %[2]s"},
	"cloud_paused":     {EvCloud, eventlog.Warning, "Running cloud jobs were stopped for incident %[2]s"},
	"released":         {EvReleased, eventlog.Info, "Incident %[2]s was released"},
	"holds_released":   {EvHoldsReleased, eventlog.Info, "The snapshot holds of incident %[2]s were released"},
}

// Loop applies the rules once the agent answers, then mirrors the host's events until ctx ends: after each round
// it waits for the next event (idle), so an incident is acted on at once and a quiet host is asked about once a
// minute instead of every Tick.
func (s *Service) Loop(ctx context.Context) {
	applied := false
	lastFull, lastApply := time.Time{}, time.Time{}
	for {
		if s.Agent != nil {
			// Tried again at most once a minute: a host this database has not adopted yet refuses it (invariant 11).
			if !applied && s.Now().Sub(lastApply) >= time.Minute {
				lastApply = s.Now()
				applied = s.Apply(ctx, actor) == nil
			}
			full := s.Now().Sub(lastFull) >= s.Reconcile
			if err := s.Poll(ctx, full); err == nil && full {
				lastFull = s.Now()
			}
		}
		s.idle(ctx, lastFull)
		if ctx.Err() != nil {
			return
		}
	}
}

// idle waits for the next round. A host with contract 1.16 holds guard.events open until an event after the
// place reached is there: the wait ends at once then, and otherwise when the next full read is due.
// With an older agent, when the call fails, or when it comes back early with nothing, the wait is Tick as before.
func (s *Service) idle(ctx context.Context, lastFull time.Time) {
	start := time.Now()
	wait := min(s.Wait, s.Reconcile-s.Now().Sub(lastFull))
	if s.Agent != nil && wait >= time.Second && !s.Now().Before(s.noWaitUntil) {
		var last int64
		if known, err := kvGet(ctx, s.DB, seqKey, &last); err == nil && known {
			raw, err := s.call(ctx, actor, "guard.events", map[string]any{"after": last, "limit": 1, "wait_seconds": int(wait / time.Second)})
			var res hostEvents
			if err == nil && json.Unmarshal(raw, &res) == nil && (len(res.Events) > 0 || res.LastSeq < last) {
				return // something to mirror now
			}
			var aerr *agentclient.Error
			if errors.As(err, &aerr) && aerr.Code == "invalid_params" {
				// An agent before contract 1.16 refuses the parameter: asked again later, in case it was upgraded.
				s.noWaitUntil = s.Now().Add(10 * time.Minute)
			}
		}
	}
	if rest := s.Tick - time.Since(start); rest > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(rest):
		}
	}
}

// Poll mirrors the new host events and, when one opened or ended an incident or full is set, reconciles the
// incidents: every incident in force gets its interface user disabled and guard.incident.opened emitted once.
func (s *Service) Poll(ctx context.Context, full bool) error {
	s.pollM.Lock()
	defer s.pollM.Unlock()
	var last int64
	known, err := kvGet(ctx, s.DB, seqKey, &last)
	if err != nil {
		return err
	}
	if !known {
		// A new database: start after what the host has now (old incidents are reconciled, not replayed).
		var res hostEvents
		raw, err := s.call(ctx, actor, "guard.events", map[string]any{"after": 0, "limit": 1})
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return err
		}
		last, full = res.LastSeq, true
	}
	for {
		var res hostEvents
		raw, err := s.call(ctx, actor, "guard.events", map[string]any{"after": last, "limit": 1000})
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return err
		}
		if res.LastSeq < last {
			// The host's history started again (a new host or a cleared state): read it from the start.
			last, full = 0, true
			continue
		}
		for _, e := range res.Events {
			if e.Seq <= last {
				continue
			}
			last = e.Seq
			if e.Type == "detected" || e.Type == "released" {
				full = true
			}
			if m, ok := mirrored[e.Type]; ok {
				who := e.Account
				if who == "" {
					who = "(none)"
				}
				s.event(ctx, m.severity, m.typ, "guard", eventlog.Object{Type: "guard_incident", ID: e.Incident},
					fmt.Sprintf(m.message, who, e.Incident), map[string]any{"incident": e.Incident, "account": e.Account, "share": e.Share})
			}
		}
		if len(res.Events) < 1000 {
			break
		}
	}
	if err := kvPut(ctx, s.DB, seqKey, last); err != nil {
		return err
	}
	if full {
		return s.reconcile(ctx)
	}
	return nil
}

// reconcile acts once on every incident in force the backend has not handled yet.
func (s *Service) reconcile(ctx context.Context) error {
	st, err := s.hostStatus(ctx, actor)
	if err != nil {
		return err
	}
	handled := map[string]bool{}
	var list []string
	if _, err := kvGet(ctx, s.DB, handledKey, &list); err != nil {
		return err
	}
	for _, id := range list {
		handled[id] = true
	}
	keep := []string{}
	present := map[string]bool{}
	for _, in := range st.Incidents {
		present[in.ID] = true
		if !in.Active || handled[in.ID] {
			if handled[in.ID] {
				keep = append(keep, in.ID)
			}
			continue
		}
		data := map[string]any{"incident": in.ID, "account": in.Account, "share": in.Share, "reason": in.Reason}
		obj := eventlog.Object{Type: "guard_incident", ID: in.ID}
		if in.Account != "" && s.Auth != nil {
			// A directory account may have other spellings than the audit's: each one's user is blocked.
			for _, name := range append([]string{in.Account}, in.Names...) {
				disabled, err := s.Auth.Block(ctx, name, in.ID)
				if err != nil {
					return err
				}
				if disabled {
					s.event(ctx, eventlog.Warning, EvUser, "guard", obj,
						"The interface user "+name+" was disabled and signed out by the ransomware guard", data)
				}
			}
		}
		who := in.Account
		if who == "" {
			who = "no SMB client (a canary changed on the host or over NFS)"
		}
		s.event(ctx, eventlog.Error, EvOpened, "guard", obj, fmt.Sprintf("Ransomware suspected (%s) on share %s: %s was blocked, "+
			"snapshots are held and every cloud task is paused. Review and release it in Protection.", in.Reason, in.Share, who), data)
		keep = append(keep, in.ID)
	}
	// Forget incidents the host no longer has.
	pruned := keep[:0]
	for _, id := range keep {
		if present[id] {
			pruned = append(pruned, id)
		}
	}
	return kvPut(ctx, s.DB, handledKey, pruned)
}
