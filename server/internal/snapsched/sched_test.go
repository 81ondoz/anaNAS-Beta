// SPDX-License-Identifier: AGPL-3.0-only

package snapsched

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/store"
)

type call struct {
	User, Op string
	Params   map[string]any
}

type fakeAgent struct {
	mu    sync.Mutex
	calls []call
	snaps map[string][]string                     // dataset -> snapshot names
	holds map[string]int                          // "dataset@snap" -> holds
	fail  func(op string, p map[string]any) error // optional failure injection
}

func (f *fakeAgent) Call(_ context.Context, user, op string, params any) (json.RawMessage, error) {
	raw, _ := json.Marshal(params)
	p := map[string]any{}
	_ = json.Unmarshal(raw, &p)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call{user, op, p})
	if f.fail != nil {
		if err := f.fail(op, p); err != nil {
			return nil, err
		}
	}
	if op == "zfs.snapshot.list" {
		var out []map[string]any
		root := p["dataset"].(string)
		for _, ds := range slices.Sorted(maps.Keys(f.snaps)) {
			if ds != root && !(p["recursive"] == true && strings.HasPrefix(ds, root+"/")) {
				continue
			}
			for _, n := range f.snaps[ds] {
				out = append(out, map[string]any{"name": ds + "@" + n, "dataset": ds, "snapshot": n, "created": 0, "holds": f.holds[ds+"@"+n]})
			}
		}
		return json.Marshal(map[string]any{"snapshots": out})
	}
	return json.RawMessage(`{}`), nil
}

func (f *fakeAgent) ops(op string) []call {
	var out []call
	for _, c := range f.calls {
		if c.Op == op {
			out = append(out, c)
		}
	}
	return out
}

func newDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func newSched(t *testing.T, ag Agent, now time.Time) (*Scheduler, *sql.DB) {
	db := newDB(t)
	return &Scheduler{DB: db, Agent: ag, Events: eventlog.New(db, nil), Now: func() time.Time { return now },
		Log: slog.New(slog.DiscardHandler)}, db
}

func TestRunOnceSendsCreateAndDestroy(t *testing.T) {
	ag := &fakeAgent{snaps: map[string][]string{"tank/a": {"ananas-daily-20260101-0000", "ananas-daily-20260102-0000", "manual"}}}
	s, db := newSched(t, ag, utc(2026, 1, 3, 10, 5))
	if err := Put(context.Background(), db, Policy{Dataset: "tank/a", Recursive: true, Enabled: true, Daily: 2}); err != nil {
		t.Fatal(err)
	}
	if err := s.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	l := ag.ops("zfs.snapshot.list")
	if len(l) != 1 || l[0].User != "system" || l[0].Params["dataset"] != "tank/a" || l[0].Params["recursive"] != true {
		t.Fatalf("list: %+v", l)
	}
	c := ag.ops("zfs.snapshot.create")
	if len(c) != 1 || c[0].Params["name"] != "ananas-daily-20260103-1005" || c[0].Params["dataset"] != "tank/a" || c[0].Params["recursive"] != true {
		t.Fatalf("create: %+v", c)
	}
	d := ag.ops("zfs.snapshot.destroy")
	want := "tank/a@ananas-daily-20260101-0000"
	if len(d) != 1 || d[0].Params["snapshot"] != want || d[0].Params["confirm_name"] != want || d[0].Params["recursive"] != true {
		t.Fatalf("destroy: %+v", d)
	}
}

func TestRunOnceFailureIsolation(t *testing.T) {
	ag := &fakeAgent{snaps: map[string][]string{"tank/a": {"ananas-daily-20260101-0000"}, "tank/b": nil}}
	ag.fail = func(op string, p map[string]any) error {
		if op == "zfs.snapshot.create" && p["dataset"] == "tank/a" {
			return &agentclient.Error{Code: "busy", Message: "x"}
		}
		return nil
	}
	s, db := newSched(t, ag, utc(2026, 1, 3, 10, 5))
	ctx := context.Background()
	_ = Put(ctx, db, Policy{Dataset: "tank/a", Enabled: true, Daily: 1})
	_ = Put(ctx, db, Policy{Dataset: "tank/b", Enabled: true, Daily: 1})
	if err := s.RunOnce(ctx); err == nil {
		t.Fatal("want an error summarising the failure")
	}
	if n := len(ag.ops("zfs.snapshot.destroy")); n != 0 {
		t.Fatalf("destroy after failed create: %d", n)
	}
	c := ag.ops("zfs.snapshot.create")
	if len(c) != 2 || c[1].Params["dataset"] != "tank/b" {
		t.Fatalf("second policy was blocked: %+v", c)
	}
	// warning rate limit: a second pass in the same hour adds no second event
	_ = s.RunOnce(ctx)
	evs, _ := s.Events.List(ctx, 10, 0)
	n := 0
	for _, e := range evs {
		if e.Kind == "snapshot.schedule_failed" && e.Level == eventlog.Warning {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("schedule_failed events = %d, want 1", n)
	}
}

func TestRunOnceListFailureSkipsOnlyThatPolicy(t *testing.T) {
	ag := &fakeAgent{snaps: map[string][]string{}}
	ag.fail = func(op string, p map[string]any) error {
		if op == "zfs.snapshot.list" && p["dataset"] == "tank/a" {
			return &agentclient.Error{Code: "not_found"}
		}
		return nil
	}
	s, db := newSched(t, ag, utc(2026, 1, 3, 10, 5))
	_ = Put(context.Background(), db, Policy{Dataset: "tank/a", Enabled: true, Daily: 1})
	_ = Put(context.Background(), db, Policy{Dataset: "tank/b", Enabled: true, Daily: 1})
	_ = s.RunOnce(context.Background())
	if c := ag.ops("zfs.snapshot.create"); len(c) != 1 || c[0].Params["dataset"] != "tank/b" {
		t.Fatalf("%+v", c)
	}
	if ps, _ := List(context.Background(), db); len(ps) != 2 {
		t.Fatal("a not_found must not delete the policy")
	}
}

func TestDisabledPolicyIsSkipped(t *testing.T) {
	ag := &fakeAgent{}
	s, db := newSched(t, ag, utc(2026, 1, 3, 10, 5))
	_ = Put(context.Background(), db, Policy{Dataset: "tank/a", Enabled: false, Daily: 1})
	_ = s.RunOnce(context.Background())
	if len(ag.calls) != 0 {
		t.Fatalf("%+v", ag.calls)
	}
}

func TestLoopRunsOncePerHour(t *testing.T) {
	ag := &fakeAgent{snaps: map[string][]string{}}
	var mu sync.Mutex
	now := utc(2026, 1, 3, 10, 5)
	s, db := newSched(t, ag, now)
	s.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	s.Tick = time.Millisecond
	_ = Put(context.Background(), db, Policy{Dataset: "tank/a", Enabled: true, Hourly: 1})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Loop(ctx); close(done) }()
	lists := func() int { ag.mu.Lock(); defer ag.mu.Unlock(); return len(ag.ops("zfs.snapshot.list")) }
	waitFor := func(n int) {
		for i := 0; i < 2000 && lists() < n; i++ {
			time.Sleep(time.Millisecond)
		}
	}
	waitFor(1)
	time.Sleep(50 * time.Millisecond) // many ticks in the same hour
	if n := lists(); n != 1 {
		t.Fatalf("lists in first hour = %d", n)
	}
	mu.Lock()
	now = now.Add(time.Hour)
	mu.Unlock()
	waitFor(2)
	time.Sleep(50 * time.Millisecond)
	if n := lists(); n != 2 {
		t.Fatalf("lists after an hour = %d", n)
	}
	cancel()
	<-done
}

func TestPut(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	ok := func(p Policy) {
		t.Helper()
		if err := Put(ctx, db, p); err != nil {
			t.Fatalf("%+v: %v", p, err)
		}
	}
	bad := func(p Policy) {
		t.Helper()
		if err := Put(ctx, db, p); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v: err=%v, want ErrInvalid", p, err)
		}
	}
	ok(Policy{Dataset: "tank/a", Recursive: true, Enabled: true, Daily: 3})
	bad(Policy{Dataset: "tank/a/child", Enabled: true, Daily: 1}) // under a recursive parent
	ok(Policy{Dataset: "tank/ab", Enabled: true, Daily: 1})       // sibling name, no overlap
	ok(Policy{Dataset: "tank/a", Recursive: true, Enabled: true, Daily: 4})
	ok(Policy{Dataset: "tank/b/c", Enabled: true, Daily: 1})
	bad(Policy{Dataset: "tank/b", Recursive: true, Enabled: true, Daily: 1}) // descendant has a policy
	ok(Policy{Dataset: "tank/b", Enabled: true, Daily: 1})                   // non-recursive parent is fine
	bad(Policy{Dataset: "tank/x", Hourly: -1})
	bad(Policy{Dataset: "tank/x", Hourly: 721})
	bad(Policy{Dataset: "tank/x", Daily: 367})
	bad(Policy{Dataset: "tank/x", Weekly: 105})
	bad(Policy{Dataset: "tank/x", Monthly: 121})
	ok(Policy{Dataset: "tank/x", Hourly: 720, Daily: 366, Weekly: 104, Monthly: 120})
	for _, name := range []string{"", "/tank", "tank/", "tank//a", "1tank/a", "tank/a b", "tank/a@snap", "tank/-a", "tank/a;rm", "tank/../a", "tank\n"} {
		bad(Policy{Dataset: name, Daily: 1})
	}
	ps, err := List(ctx, db)
	if err != nil || len(ps) != 5 {
		t.Fatalf("list: %v %+v", err, ps)
	}
	if err := Delete(ctx, db, "tank/x"); err != nil {
		t.Fatal(err)
	}
	if ps, _ = List(ctx, db); len(ps) != 4 {
		t.Fatal(fmt.Sprint(ps))
	}
}

func TestRunOnceNonRecursiveIgnoresChildren(t *testing.T) {
	ag := &fakeAgent{snaps: map[string][]string{"tank": {"ananas-daily-20260101-0000"}, "tank/child": {"ananas-daily-20251201-0000"}}}
	s, db := newSched(t, ag, utc(2026, 1, 3, 10, 5))
	_ = Put(context.Background(), db, Policy{Dataset: "tank", Enabled: true, Daily: 5})
	if err := s.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l := ag.ops("zfs.snapshot.list"); len(l) != 1 || l[0].Params["recursive"] != false {
		t.Fatalf("list: %+v", l)
	}
	if d := ag.ops("zfs.snapshot.destroy"); len(d) != 0 {
		t.Fatalf("destroy: %+v", d)
	}
}

func TestRunOnceRecursiveSeesChildLeftovers(t *testing.T) {
	ag := &fakeAgent{snaps: map[string][]string{
		"tank":       {"ananas-hourly-20260103-0900", "ananas-hourly-20260103-1000"},
		"tank/child": {"ananas-hourly-20260103-0800", "ananas-hourly-20260103-0900"},
	}}
	s, db := newSched(t, ag, utc(2026, 1, 3, 10, 5))
	_ = Put(context.Background(), db, Policy{Dataset: "tank", Recursive: true, Enabled: true, Hourly: 2})
	if err := s.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	d := ag.ops("zfs.snapshot.destroy")
	want := "tank@ananas-hourly-20260103-0800"
	if len(d) != 1 || d[0].Params["snapshot"] != want || d[0].Params["confirm_name"] != want || d[0].Params["recursive"] != true {
		t.Fatalf("destroy: %+v", d)
	}
}

func TestRunOnceHolds(t *testing.T) {
	ag := &fakeAgent{
		snaps: map[string][]string{"tank": {"ananas-daily-20260101-0000", "ananas-daily-20260102-0000"}, "tank/c": {"ananas-daily-20260102-0000"}},
		holds: map[string]int{"tank/c@ananas-daily-20260101-0000": 0, "tank/c@ananas-daily-20260102-0000": 1},
	}
	s, db := newSched(t, ag, utc(2026, 1, 3, 10, 5))
	_ = Put(context.Background(), db, Policy{Dataset: "tank", Recursive: true, Enabled: true, Daily: 1})
	if err := s.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	// keep=1 with a new snapshot created: both old names are beyond keep, but 0102 is held on a child.
	d := ag.ops("zfs.snapshot.destroy")
	if len(d) != 1 || d[0].Params["snapshot"] != "tank@ananas-daily-20260101-0000" {
		t.Fatalf("destroy: %+v", d)
	}
}

func TestLoopRetriesAfterFailure(t *testing.T) {
	ag := &fakeAgent{snaps: map[string][]string{}}
	var failing atomic.Bool
	failing.Store(true)
	ag.fail = func(op string, _ map[string]any) error {
		if op == "zfs.snapshot.list" && failing.Load() {
			return &agentclient.Error{Code: "busy"}
		}
		return nil
	}
	now := utc(2026, 1, 3, 10, 5)
	var mu sync.Mutex
	s, db := newSched(t, ag, now)
	s.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	s.Tick = time.Millisecond
	s.Retry = 30 * time.Millisecond
	_ = Put(context.Background(), db, Policy{Dataset: "tank/a", Enabled: true, Hourly: 1})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Loop(ctx); close(done) }()
	lists := func() int { ag.mu.Lock(); defer ag.mu.Unlock(); return len(ag.ops("zfs.snapshot.list")) }
	wait := func(n int) {
		for i := 0; i < 2000 && lists() < n; i++ {
			time.Sleep(time.Millisecond)
		}
	}
	wait(1)
	time.Sleep(10 * time.Millisecond)
	if n := lists(); n != 1 {
		t.Fatalf("retried before Retry elapsed: %d lists", n)
	}
	failing.Store(false)
	mu.Lock()
	now = now.Add(s.Retry) // still the same hour
	mu.Unlock()
	wait(2)
	time.Sleep(100 * time.Millisecond) // several Retry intervals: a successful pass is not repeated
	if n := lists(); n != 2 {
		t.Fatalf("lists = %d, want 2 (one failed, one succeeded)", n)
	}
	cancel()
	<-done
}

func TestPutConcurrentOverlap(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = Put(ctx, db, Policy{Dataset: "tank", Recursive: true, Enabled: true, Daily: 1})
		}()
		go func() { defer wg.Done(); _ = Put(ctx, db, Policy{Dataset: "tank/a", Enabled: true, Daily: 1}) }()
	}
	wg.Wait()
	ps, err := List(ctx, db)
	if err != nil || len(ps) != 1 {
		t.Fatalf("policies = %+v (err %v), want exactly one", ps, err)
	}
}

func TestRunOnceHoldOnEarlyDuplicateSurvivesGrowth(t *testing.T) {
	names := []string{}
	for d := 1; d <= 9; d++ {
		names = append(names, fmt.Sprintf("ananas-daily-2026010%d-0000", d))
	}
	ag := &fakeAgent{
		snaps: map[string][]string{"tank": names, "tank/c": {names[0]}},
		holds: map[string]int{"tank/c@" + names[0]: 1},
	}
	s, db := newSched(t, ag, utc(2026, 1, 10, 10, 5))
	_ = Put(context.Background(), db, Policy{Dataset: "tank", Recursive: true, Enabled: true, Daily: 1})
	if err := s.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, d := range ag.ops("zfs.snapshot.destroy") {
		if d.Params["snapshot"] == "tank@"+names[0] {
			t.Fatalf("held snapshot destroyed: %+v", d)
		}
	}
	if len(ag.ops("zfs.snapshot.destroy")) == 0 {
		t.Fatal("expected other old snapshots to be destroyed")
	}
}
