// SPDX-License-Identifier: AGPL-3.0-only

package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/hub"
	"github.com/81ondoz/ananas/server/internal/store"
)

func openDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func start(t *testing.T, m *Manager) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); m.Wait() })
	return cancel
}

func waitState(t *testing.T, m *Manager, id string, states ...string) *Job {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		job, err := m.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range states {
			if job.State == s {
				return job
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s is %s, expected %v", id, job.State, states)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSleepJobReportsProgress(t *testing.T) {
	h := hub.New()
	sub := h.Subscribe(256)
	sub.Set(hub.TopicJobs, true)
	m := New(openDB(t, filepath.Join(t.TempDir(), "t.db")), h, 2)
	m.Register(KindSleep, Sleep)
	start(t, m)
	ctx := context.Background()

	job, err := m.Enqueue(ctx, KindSleep, "Dummy", "admin", SleepParams{Steps: 4, StepMS: 5})
	if err != nil || job.State != Queued || !ValidID(job.ID) {
		t.Fatalf("enqueue: %+v %v", job, err)
	}
	done := waitState(t, m, job.ID, Succeeded)
	if done.Progress != 100 || done.StartedAt == nil || done.FinishedAt == nil || string(done.Result) != `{"steps":4}` {
		t.Fatalf("unexpected final state: %+v", done)
	}
	logs, err := m.Logs(ctx, job.ID, 0)
	if err != nil || len(logs) != 1 || logs[0].Seq != 1 {
		t.Fatalf("logs: %+v %v", logs, err)
	}

	// The hub saw queued, running, the four steps and the end, in order.
	var progress []int
	var states []string
	// The row is stored before the last message is published: read until the end arrives.
	for len(states) == 0 || states[len(states)-1] != Succeeded {
		var raw []byte
		select {
		case raw = <-sub.C():
		case <-time.After(2 * time.Second):
			t.Fatalf("no final message: progress %v (%v)", progress, states)
		}
		var msg struct {
			Type string `json:"type"`
			Data Job    `json:"data"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Type == "job.updated" {
			progress = append(progress, msg.Data.Progress)
			states = append(states, msg.Data.State)
		}
	}
	want := []int{0, 0, 25, 50, 75, 100, 100}
	if len(progress) != len(want) {
		t.Fatalf("progress %v (%v), want %v", progress, states, want)
	}
	for i := range want {
		if progress[i] != want[i] {
			t.Fatalf("progress %v, want %v", progress, want)
		}
	}
	if states[0] != Queued || states[1] != Running || states[len(states)-1] != Succeeded {
		t.Fatalf("states %v", states)
	}
}

func TestFailureCancelAndPanic(t *testing.T) {
	m := New(openDB(t, filepath.Join(t.TempDir(), "t.db")), nil, 1)
	m.Register(KindSleep, Sleep)
	m.Register("test.panic", func(context.Context, *Run) (any, error) { panic("boom") })
	started := make(chan struct{})
	m.Register("test.block", func(ctx context.Context, _ *Run) (any, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	start(t, m)
	ctx := context.Background()

	if _, err := m.Enqueue(ctx, "no.such.kind", "", "admin", nil); !errors.Is(err, ErrUnknownKind) {
		t.Fatalf("unknown kind: %v", err)
	}
	failing, _ := m.Enqueue(ctx, KindSleep, "", "admin", SleepParams{Steps: 1, Fail: true})
	if j := waitState(t, m, failing.ID, Failed); j.Error != "failed on request" || j.Progress != 100 {
		t.Fatalf("failed job: %+v", j)
	}
	bad, _ := m.Enqueue(ctx, KindSleep, "", "admin", SleepParams{Steps: 100000})
	if j := waitState(t, m, bad.ID, Failed); j.Error == "" {
		t.Fatalf("out-of-range parameters: %+v", j)
	}
	p, _ := m.Enqueue(ctx, "test.panic", "", "admin", nil)
	if j := waitState(t, m, p.ID, Failed); j.Error != "job handler panicked: boom" {
		t.Fatalf("panic: %+v", j)
	}

	// One worker: the second job stays queued behind the blocked one and can be cancelled before it starts.
	blocked, _ := m.Enqueue(ctx, "test.block", "", "admin", nil)
	<-started
	queued, _ := m.Enqueue(ctx, KindSleep, "", "admin", SleepParams{Steps: 1})
	if err := m.Cancel(ctx, queued.ID); err != nil {
		t.Fatal(err)
	}
	if j := waitState(t, m, queued.ID, Cancelled); j.StartedAt != nil {
		t.Fatalf("cancelled queued job had started: %+v", j)
	}
	if err := m.Cancel(ctx, blocked.ID); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, blocked.ID, Cancelled)
	if err := m.Cancel(ctx, blocked.ID); !errors.Is(err, ErrFinished) {
		t.Fatalf("cancel of a finished job: %v", err)
	}
	if err := m.Cancel(ctx, "ffffffffffffffffffffffff"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cancel of an unknown job: %v", err)
	}
	list, err := m.List(ctx, false, 10)
	if err != nil || len(list) != 5 {
		t.Fatalf("list: %d jobs, %v", len(list), err)
	}
	if active, _ := m.List(ctx, true, 10); len(active) != 0 {
		t.Fatalf("%d active jobs left", len(active))
	}
}

func TestJobsSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	db := openDB(t, path)
	ctx := context.Background()

	first := New(db, nil, 1)
	started := make(chan struct{})
	first.Register("test.block", func(ctx context.Context, _ *Run) (any, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	first.Register(KindSleep, Sleep)
	stop := start(t, first)
	running, _ := first.Enqueue(ctx, "test.block", "", "admin", nil)
	<-started
	waiting, _ := first.Enqueue(ctx, KindSleep, "", "admin", SleepParams{Steps: 2})

	// A clean shutdown marks the running job as interrupted and leaves the queued one in the queue.
	stop()
	first.Wait()
	if j, _ := first.Get(ctx, running.ID); j.State != Interrupted {
		t.Fatalf("running job after shutdown: %+v", j)
	}
	if j, _ := first.Get(ctx, waiting.ID); j.State != Queued {
		t.Fatalf("queued job after shutdown: %+v", j)
	}

	// A crash leaves a job "running" in the database: the next start marks it interrupted.
	if _, err := db.Exec(`INSERT INTO jobs (id, kind, state, created_by, created_at, started_at)
		VALUES ('aaaaaaaaaaaaaaaaaaaaaaaa', 'debug.sleep', 'running', 'admin', 1, 2)`); err != nil {
		t.Fatal(err)
	}
	second := New(db, nil, 1)
	second.Register(KindSleep, Sleep)
	start(t, second)
	if j, _ := second.Get(ctx, "aaaaaaaaaaaaaaaaaaaaaaaa"); j.State != Interrupted || j.FinishedAt == nil {
		t.Fatalf("crashed job: %+v", j)
	}
	// The queued job is picked up by the new process; the interrupted one is not run again.
	waitState(t, second, waiting.ID, Succeeded)
	if j, _ := second.Get(ctx, running.ID); j.State != Interrupted {
		t.Fatalf("interrupted job was touched: %+v", j)
	}
}
