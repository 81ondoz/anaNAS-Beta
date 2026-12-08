// SPDX-License-Identifier: AGPL-3.0-only

package snapsched

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/store"
)

// ErrInvalid is returned by Put for a policy that is out of range or would overlap another one.
var ErrInvalid = errors.New("invalid policy")

var datasetRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]*(/[A-Za-z0-9][A-Za-z0-9_.:-]*)*$`)

// List returns all policies ordered by dataset.
func List(ctx context.Context, db *sql.DB) ([]Policy, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT dataset, recursive, enabled, hourly, daily, weekly, monthly FROM snapshot_policies ORDER BY dataset`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Policy{}
	for rows.Next() {
		var p Policy
		if err := rows.Scan(&p.Dataset, &p.Recursive, &p.Enabled, &p.Hourly, &p.Daily, &p.Weekly, &p.Monthly); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// putMu makes the overlap check and the write of Put atomic; one backend process owns the database.
var putMu sync.Mutex

// Put validates and upserts a policy by dataset.
func Put(ctx context.Context, db *sql.DB, p Policy) error {
	if !datasetRe.MatchString(p.Dataset) {
		return fmt.Errorf("%w: bad dataset name", ErrInvalid)
	}
	for _, r := range []struct{ v, max int }{{p.Hourly, 720}, {p.Daily, 366}, {p.Weekly, 104}, {p.Monthly, 120}} {
		if r.v < 0 || r.v > r.max {
			return fmt.Errorf("%w: retention count out of range", ErrInvalid)
		}
	}
	putMu.Lock()
	defer putMu.Unlock()
	all, err := List(ctx, db)
	if err != nil {
		return err
	}
	for _, o := range all {
		if o.Dataset == p.Dataset {
			continue
		}
		if o.Recursive && strings.HasPrefix(p.Dataset, o.Dataset+"/") {
			return fmt.Errorf("%w: %s is already covered by the recursive policy of %s", ErrInvalid, p.Dataset, o.Dataset)
		}
		if p.Recursive && strings.HasPrefix(o.Dataset, p.Dataset+"/") {
			return fmt.Errorf("%w: a recursive policy would overlap the policy of %s", ErrInvalid, o.Dataset)
		}
	}
	_, err = db.ExecContext(ctx,
		`INSERT INTO snapshot_policies (dataset, recursive, enabled, hourly, daily, weekly, monthly, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (dataset) DO UPDATE SET recursive = excluded.recursive, enabled = excluded.enabled,
		   hourly = excluded.hourly, daily = excluded.daily, weekly = excluded.weekly, monthly = excluded.monthly,
		   updated_at = excluded.updated_at`,
		p.Dataset, p.Recursive, p.Enabled, p.Hourly, p.Daily, p.Weekly, p.Monthly, store.Millis(time.Now()))
	return err
}

// Delete removes the policy of a dataset; a missing one is not an error. Existing snapshots are kept.
func Delete(ctx context.Context, db *sql.DB, dataset string) error {
	_, err := db.ExecContext(ctx, `DELETE FROM snapshot_policies WHERE dataset = ?`, dataset)
	return err
}

// Agent is satisfied by *agentclient.Client.
type Agent interface {
	Call(ctx context.Context, user, op string, params any) (json.RawMessage, error)
}

// Scheduler runs the policies. Tick defaults to one minute.
type Scheduler struct {
	DB     *sql.DB
	Agent  Agent
	Events *eventlog.Log
	Now    func() time.Time
	Log    *slog.Logger
	Tick   time.Duration
	Retry  time.Duration // pause after a failed pass, default 10 minutes

	mu     sync.Mutex
	warned map[string]time.Time // dataset -> last warning event, to send at most one per hour
}

const user = "system"

// RunOnce makes one pass over all enabled policies. A failing policy does not stop the others; the
// failures are returned joined.
func (s *Scheduler) RunOnce(ctx context.Context) error {
	policies, err := List(ctx, s.DB)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range policies {
		if !p.Enabled {
			continue
		}
		if err := s.runPolicy(ctx, p); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.Dataset, err))
			s.report(ctx, p, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Scheduler) runPolicy(ctx context.Context, p Policy) error {
	raw, err := s.Agent.Call(ctx, user, "zfs.snapshot.list", map[string]any{"dataset": p.Dataset, "recursive": p.Recursive})
	if err != nil {
		return err
	}
	var res struct {
		Snapshots []struct {
			Dataset  string `json:"dataset"`
			Snapshot string `json:"snapshot"`
			Created  int64  `json:"created"`
			Holds    int    `json:"holds"`
		} `json:"snapshots"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("bad snapshot list: %w", err)
	}
	// One Snap per distinct name over the subtree: the recursive destroy on p.Dataset removes it everywhere, so
	// leftovers on children count, a hold anywhere protects the name, and the earliest creation time wins.
	byName := map[string]int{} // name -> index into existing
	var existing []Snap
	for _, x := range res.Snapshots {
		if !p.Recursive && x.Dataset != p.Dataset {
			continue
		}
		created := time.Unix(x.Created, 0).UTC()
		if i, ok := byName[x.Snapshot]; ok {
			sn := &existing[i]
			sn.Holds = max(sn.Holds, x.Holds)
			if created.Before(sn.Created) {
				sn.Created = created
			}
			continue
		}
		existing = append(existing, Snap{Name: x.Snapshot, Created: created, Holds: x.Holds})
		byName[x.Snapshot] = len(existing) - 1
	}
	create, destroy := Plan(s.Now(), p, existing)
	var errs []error
	failed := map[string]bool{}
	for _, name := range create {
		_, err := s.Agent.Call(ctx, user, "zfs.snapshot.create", map[string]any{"dataset": p.Dataset, "name": name, "recursive": p.Recursive})
		if err != nil {
			class, _, _ := parse(name)
			failed[class] = true
			errs = append(errs, err)
		}
	}
	for _, name := range destroy {
		if class, _, _ := parse(name); failed[class] {
			continue
		}
		full := p.Dataset + "@" + name
		_, err := s.Agent.Call(ctx, user, "zfs.snapshot.destroy", map[string]any{"snapshot": full, "confirm_name": full, "recursive": p.Recursive})
		// A lock date keeps every snapshot of the dataset until it passes: not a failure.
		var aerr *agentclient.Error
		if errors.As(err, &aerr) && aerr.Code == "locked" {
			continue
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// report logs a failure and adds a warning event, at most one per dataset and hour.
func (s *Scheduler) report(ctx context.Context, p Policy, err error) {
	s.Log.Warn("scheduled snapshot failed", "dataset", p.Dataset, "err", err)
	now := s.Now()
	s.mu.Lock()
	if s.warned == nil {
		s.warned = map[string]time.Time{}
	}
	last, seen := s.warned[p.Dataset]
	if seen && now.Sub(last) < time.Hour && !now.Before(last) {
		s.mu.Unlock()
		return
	}
	s.warned[p.Dataset] = now
	s.mu.Unlock()
	if s.Events != nil {
		_ = s.Events.Add(ctx, eventlog.Warning, "snapshot.schedule_failed", user, eventlog.Object{Type: "dataset", ID: p.Dataset},
			"Scheduled snapshot failed for "+p.Dataset, map[string]any{"dataset": p.Dataset, "error": err.Error()})
	}
}

// Loop runs RunOnce at start and whenever the UTC hour of Now() differs from the hour of the last successful
// pass: hourly is the smallest period, and every agent call is an audit line. After a failed pass it retries
// every Retry (default 10 minutes) until one succeeds or the hour changes.
func (s *Scheduler) Loop(ctx context.Context) {
	tick := s.Tick
	if tick <= 0 {
		tick = time.Minute
	}
	retry := s.Retry
	if retry <= 0 {
		retry = 10 * time.Minute
	}
	var done, tried, next time.Time // hour of the last success, hour of the last attempt, earliest retry
	for {
		now := s.Now()
		if h := now.UTC().Truncate(time.Hour); !h.Equal(done) && (!h.Equal(tried) || !now.Before(next)) {
			tried = h
			if s.RunOnce(ctx) == nil { // failures are already logged and reported per policy
				done = h
			} else {
				next = now.Add(retry)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(tick):
		}
	}
}
