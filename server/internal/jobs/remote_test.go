// SPDX-License-Identifier: AGPL-3.0-only

package jobs

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/hub"
)

type fakeRemote struct {
	mu        sync.Mutex
	st        map[string]RemoteStatus
	cancelled []string
}

func (f *fakeRemote) Status(_ context.Context, id string, after int) (RemoteStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.st[id]
	if !ok {
		return RemoteStatus{}, ErrRemoteGone
	}
	var lines []LogLine
	for _, l := range st.Lines {
		if l.Seq > after {
			lines = append(lines, l)
		}
	}
	st.Lines = lines
	return st, nil
}

func (f *fakeRemote) Cancel(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelled = append(f.cancelled, id)
	return nil
}

func (f *fakeRemote) set(id string, st RemoteStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.st[id] = st
}

// A tracked job holds no worker, survives a restart of the backend (it is re-attached, not interrupted) and
// takes the state, progress and log of the remote.
func TestTrackedJobSurvivesARestart(t *testing.T) {
	TrackEvery = 20 * time.Millisecond
	path := filepath.Join(t.TempDir(), "db.sqlite")
	remote := &fakeRemote{st: map[string]RemoteStatus{}}
	ctx := context.Background()

	m1 := New(openDB(t, path), hub.New(), 1)
	m1.SetRemote(remote)
	remote.set("agentjob1", RemoteStatus{State: Running, Progress: 30, Message: "Copying a",
		Lines: []LogLine{{Seq: 1, Time: time.Now(), Level: "info", Message: "Copying a"}}})
	stop := start(t, m1)
	job, err := m1.Track(ctx, "files.copy", "Copy", "alice", map[string]string{"src": "a"}, "agentjob1")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		j, _ := m1.Get(ctx, job.ID)
		if j.Progress == 30 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	m1.Wait()

	// The backend restarts while the agent job runs on.
	m2 := New(openDB(t, path), hub.New(), 1)
	m2.SetRemote(remote)
	remote.set("agentjob1", RemoteStatus{State: Running, Progress: 60, Lines: []LogLine{
		{Seq: 1, Time: time.Now(), Level: "info", Message: "Copying a"},
		{Seq: 2, Time: time.Now(), Level: "warning", Message: "skipped b"}}})
	start(t, m2)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if j, _ := m2.Get(ctx, job.ID); j.Progress == 60 {
			break
		}
	}
	if j, _ := m2.Get(ctx, job.ID); j.State != Running {
		t.Fatalf("after the restart: %s, want running (re-attached)", j.State)
	}
	if err := m2.Cancel(ctx, job.ID); err != nil || len(remote.cancelled) != 1 || remote.cancelled[0] != "agentjob1" {
		t.Fatalf("cancel: %v %v", err, remote.cancelled)
	}
	remote.set("agentjob1", RemoteStatus{State: Succeeded, Progress: 100, Message: "Done", Result: []byte(`{"files":2}`)})
	j := waitState(t, m2, job.ID, Succeeded)
	if string(j.Result) != `{"files":2}` || j.FinishedAt == nil {
		t.Fatalf("finished: %+v", j)
	}
	lines, _ := m2.Logs(ctx, job.ID, 0)
	if len(lines) != 2 || lines[1].Level != "warning" {
		t.Fatalf("log: %+v", lines)
	}

	gone, _ := m2.Track(ctx, "files.copy", "Copy", "alice", nil, "unknown")
	if j := waitState(t, m2, gone.ID, Interrupted); j.Error == "" {
		t.Fatal("no reason for a job the agent forgot")
	}
}

func TestPrune(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "db.sqlite"))
	m := New(db, hub.New(), 1)
	ctx := context.Background()
	now := time.Now()
	mk := func(id, state string, finished time.Time) {
		_, err := db.Exec(`INSERT INTO jobs (id, kind, state, created_by, created_at, finished_at) VALUES (?, 'k', ?, 'x', ?, ?)`,
			id, state, finished.UnixMilli(), finished.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
	}
	mk("old", Succeeded, now.Add(-91*24*time.Hour))
	mk("new", Succeeded, now.Add(-time.Hour))
	mk("live", Running, now.Add(-200*24*time.Hour))
	for i := 1; i <= 2100; i++ {
		_, _ = db.Exec(`INSERT INTO job_logs (job_id, seq, time, level, message) VALUES ('new', ?, 0, 'info', 'x')`, i)
	}
	_, _ = db.Exec(`INSERT INTO job_logs (job_id, seq, time, level, message) VALUES ('old', 1, 0, 'info', 'x')`)
	if err := m.Prune(ctx, now.Add(-90*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"old": false, "new": true, "live": true} {
		if _, err := m.Get(ctx, id); (err == nil) != want {
			t.Errorf("job %s kept=%v, want %v", id, err == nil, want)
		}
	}
	var n, min int
	_ = db.QueryRow(`SELECT COUNT(*), MIN(seq) FROM job_logs WHERE job_id = 'new'`).Scan(&n, &min)
	if n != 2000 || min != 101 {
		t.Fatalf("log lines kept: %d from %d", n, min)
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM job_logs WHERE job_id = 'old'`).Scan(&n)
	if n != 0 {
		t.Fatal("log of a pruned job kept")
	}
}
