// SPDX-License-Identifier: AGPL-3.0-only

package backup

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/agenttest"
	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/files"
	"github.com/81ondoz/ananas/server/internal/jobs"
	"github.com/81ondoz/ananas/server/internal/store"
)

const (
	testUDID = "00008110-001A2B3C4D5E6F70"
	testDS   = "testpool/backup/ios/" + testUDID
)

func jobStatus(state string) map[string]any {
	return map[string]any{"job": map[string]any{"id": "0123456789abcdef01234567", "kind": "ios.backup.start", "dataset": testDS,
		"account": "ananas-svc", "state": state, "progress": 60, "message": "backup of the device", "created": "2026-11-23T10:00:00Z",
		"lines": 0}, "lines": []any{}}
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func snapshots(ag *agenttest.Agent) int {
	n := 0
	for _, c := range ag.Calls() {
		if c.Op == "zfs.snapshot.create" {
			n++
		}
	}
	return n
}

// TestBackupSurvivesARestartOfTheBackend: the backend stops while the agent job runs (the LXC restarts); the new
// process re-attaches to the job, and when the agent reports it succeeded the version is taken then (invariant 8).
func TestBackupSurvivesARestartOfTheBackend(t *testing.T) {
	old := jobs.TrackEvery
	jobs.TrackEvery = 10 * time.Millisecond
	t.Cleanup(func() { jobs.TrackEvery = old })
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ag := agenttest.Start(t)
	ac, err := agentclient.NewFromPEM(ag.URL, ag.CAPEM, ag.ClientCertPEM, ag.ClientKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	ag.SetResult("ios.devices.list", map[string]any{"tools_version": "1.4.0", "devices": []any{
		map[string]any{"udid": testUDID, "name": "iPhone", "model": "iPhone15,2", "ios_version": "26.1", "paired": true}}})
	ag.SetResult("jobs.status", jobStatus("running"))
	events := eventlog.New(db, nil)

	// The first life of the backend starts the backup.
	ctx1, stop1 := context.WithCancel(context.Background())
	jm1 := jobs.New(db, nil, 1)
	jm1.SetRemote(files.Remote{Agent: ac})
	s1 := New(&Service{DB: db, Agent: ac, Jobs: jm1, Events: events})
	if err := jm1.Start(ctx1); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.hostDevices(ctx1, "admin", true); err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`UPDATE ios_devices SET pool = 'testpool' WHERE udid = ?`, testUDID)
	d, err := s1.device(ctx1, testUDID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`UPDATE ios_devices SET last_state = 'starting' WHERE udid = ?`, testUDID)
	job, err := s1.start(ctx1, "admin", d, false)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // a few polls: still running
	stop1()
	jm1.Wait()
	if snapshots(ag) != 0 {
		t.Fatal("a version of a running backup")
	}

	// Meanwhile the backup ends on the host, and a device of another backend run was left "starting".
	ag.SetResult("jobs.status", jobStatus("succeeded"))
	ag.SetResult("ios.devices.list", map[string]any{"tools_version": "1.4.0", "devices": []any{}})
	_, _ = db.Exec(`INSERT INTO ios_devices (udid, name, pool, last_state, first_seen, last_seen) VALUES ('ABCDEF0123456789ABCDEF0123456789ABCDEF01', 'iPad', 'testpool', 'starting', 1, 1)`)

	// The second life re-attaches: the job was not marked interrupted, and the hook takes the version.
	ctx2, stop2 := context.WithCancel(context.Background())

	jm2 := jobs.New(db, nil, 1)
	jm2.SetRemote(files.Remote{Agent: ac})
	s2 := New(&Service{DB: db, Agent: ac, Jobs: jm2, Events: events})
	if err := jm2.Start(ctx2); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stop2(); jm2.Wait() })
	waitUntil(t, "the version after the restart", func() bool {
		d, _ := s2.device(ctx2, testUDID)
		return d.LastState == jobs.Succeeded
	})
	if snapshots(ag) != 1 {
		t.Fatalf("%d snapshots", snapshots(ag))
	}
	got, _ := jm2.Get(ctx2, job.ID)
	if got.State != jobs.Succeeded {
		t.Fatalf("job %s", got.State)
	}
	d, _ = s2.device(ctx2, testUDID)
	if !strings.HasPrefix(d.LastVersion, testDS+"@"+VersionPrefix) || d.LastJob != job.ID {
		t.Fatalf("device: %+v", d)
	}
	if ipad, _ := s2.device(ctx2, "ABCDEF0123456789ABCDEF0123456789ABCDEF01"); ipad.LastState != "" {
		t.Fatalf("a device left starting: %q", ipad.LastState)
	}
}

func TestPasswordRule(t *testing.T) {
	for _, ok := range []string{" ", "~", "abc DEF 123 !\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", strings.Repeat("x", 255)} {
		if !validPassword(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", strings.Repeat("x", 256), "ä", "\t", "\x7f", "a\x00b", " ", "日本", "😀", "a\nb"} {
		if validPassword(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

// TestRestoreSurvivesARestartOfTheBackend: a restore runs on the host while the backend restarts; the new process
// re-attaches to its job, records how it ended and destroys the clone of the version (invariant 8).
func TestRestoreSurvivesARestartOfTheBackend(t *testing.T) {
	old := jobs.TrackEvery
	jobs.TrackEvery = 10 * time.Millisecond
	t.Cleanup(func() { jobs.TrackEvery = old })
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ag := agenttest.Start(t)
	ac, err := agentclient.NewFromPEM(ag.URL, ag.CAPEM, ag.ClientCertPEM, ag.ClientKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	ag.SetResult("jobs.status", jobStatus("running"))
	events := eventlog.New(db, nil)
	_, _ = db.Exec(`INSERT INTO ios_devices (udid, name, pool, dataset, last_state, first_seen, last_seen) VALUES (?, 'iPhone', 'testpool', ?, 'running', 1, 1)`, testUDID, testDS)

	ctx1, stop1 := context.WithCancel(context.Background())
	jm1 := jobs.New(db, nil, 1)
	jm1.SetRemote(files.Remote{Agent: ac})
	New(&Service{DB: db, Agent: ac, Jobs: jm1, Events: events})
	if err := jm1.Start(ctx1); err != nil {
		t.Fatal(err)
	}
	p := restoreParams{UDID: testUDID, Dataset: testDS, Version: "ananas-ios-20261123T100000Z", Clone: testDS + "/restore", Reboot: true}
	job, err := jm1.Track(ctx1, KindRestore, "Restore", "admin", p, "0123456789abcdef01234568")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`UPDATE ios_devices SET last_job = ?, last_kind = 'restore' WHERE udid = ?`, job.ID, testUDID)
	time.Sleep(50 * time.Millisecond)
	stop1()
	jm1.Wait()
	destroys := func() []string {
		var out []string
		for _, c := range ag.Calls() {
			if c.Op == "zfs.dataset.destroy" {
				out = append(out, string(c.Params))
			}
		}
		return out
	}
	if len(destroys()) != 0 {
		t.Fatal("the clone of a running restore was destroyed")
	}

	ag.SetResult("jobs.status", jobStatus("succeeded"))
	ctx2, stop2 := context.WithCancel(context.Background())
	jm2 := jobs.New(db, nil, 1)
	jm2.SetRemote(files.Remote{Agent: ac})
	s2 := New(&Service{DB: db, Agent: ac, Jobs: jm2, Events: events})
	if err := jm2.Start(ctx2); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stop2(); jm2.Wait() })
	waitUntil(t, "the restore after the restart", func() bool {
		d, _ := s2.device(ctx2, testUDID)
		return d.LastState == jobs.Succeeded
	})
	d, _ := s2.device(ctx2, testUDID)
	if d.LastKind != "restore" || d.LastVersion != "" || d.LastSuccessAt != 0 {
		t.Fatalf("a restore counted as a backup: %+v", d)
	}
	if got := destroys(); len(got) != 1 || got[0] != `{"confirm_name":"`+testDS+`/restore","name":"`+testDS+`/restore"}` {
		t.Fatalf("clone destroys %v", got)
	}
	if snapshots(ag) != 0 {
		t.Fatal("a restore took a version")
	}
}
