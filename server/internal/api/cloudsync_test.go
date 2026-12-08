// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/agenttest"
	"github.com/81ondoz/ananas/server/internal/eventlog"
)

func cloudEnv(t *testing.T) (*env, *client) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	a.expect(201, a.do("POST", "/api/v1/cloudsync/remotes", map[string]any{"id": "onedrive", "type": "webdav", "label": "Test",
		"url": "http://10.0.0.5/dav", "user": "bob", "password": "the-webdav-secret"}))
	return e, a
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *env) taskField(id, col string) string {
	var v string
	_ = e.db.QueryRow(`SELECT CAST(`+col+` AS TEXT) FROM cloud_tasks WHERE id = ?`, id).Scan(&v)
	return v
}

func TestCloudCredentialsGoToTheHostOnly(t *testing.T) {
	e, a := cloudEnv(t)
	if !strings.Contains(lastParams(t, e, "cloud.remote.create"), "the-webdav-secret") {
		t.Fatal("the password did not reach the host")
	}
	var dump string
	_ = e.db.QueryRow(`SELECT id || type || label FROM cloud_remotes`).Scan(&dump)
	if strings.Contains(dump, "secret") {
		t.Fatal("a credential was stored in the LXC")
	}
	e.agent.SetResult("cloud.remote.list", map[string]any{"remotes": []any{map[string]any{"remote": "onedrive", "type": "webdav", "state": "ready"}}})
	var list struct{ Remotes []struct{ ID, State string } }
	a.expect(200, a.do("GET", "/api/v1/cloudsync/remotes", nil)).into(t, &list)
	if len(list.Remotes) != 1 || list.Remotes[0].State != "ready" {
		t.Fatalf("list: %+v", list)
	}
	if r := a.do("POST", "/api/v1/cloudsync/remotes", map[string]any{"id": "Bad Id", "type": "webdav", "label": "x"}); r.status != 400 {
		t.Fatalf("bad id: %d", r.status)
	}
	if r := e.viewer().do("GET", "/api/v1/cloudsync/remotes", nil); r.status != 403 {
		t.Fatalf("a user saw the cloud accounts: %d", r.status)
	}
	// An iCloud sign-in that asks for a code.
	e.agent.SetResult("cloud.remote.create", map[string]any{"remote": "icloud", "type": "iclouddrive", "state": "pending_code", "question": "Enter your 2FA code"})
	var ans struct{ State, Question string }
	a.expect(201, a.do("POST", "/api/v1/cloudsync/remotes", map[string]any{"id": "icloud", "type": "iclouddrive", "label": "iCloud",
		"apple_id": "me@example.com", "password": "apple-pw"})).into(t, &ans)
	if ans.State != "pending_code" {
		t.Fatalf("icloud: %+v", ans)
	}
	a.expect(200, a.do("POST", "/api/v1/cloudsync/remotes/icloud/code", map[string]any{"code": "123456"}))
	if got := lastParams(t, e, "cloud.remote.verify"); got != `{"code":"123456","remote":"icloud"}` {
		t.Fatalf("verify: %s", got)
	}
}

func createTask(t *testing.T, a *client) {
	t.Helper()
	a.expect(201, a.do("POST", "/api/v1/cloudsync/tasks", map[string]any{"id": "docs", "label": "Documents", "remote": "onedrive",
		"remote_path": "NAS/Docs", "dataset": "testpool/team", "path": "Docs", "account": "alice", "mode": "push", "max_delete": 50,
		"include": []string{"A", "B"}, "exclude": []string{"A/tmp"}}))
}

func TestCloudTaskStartsWithADryRun(t *testing.T) {
	e, a := cloudEnv(t)
	createTask(t, a)
	if got := lastParams(t, e, "cloud.task.apply"); !strings.Contains(got, `"versions_path":"anaNAS-versions/docs"`) || !strings.Contains(got, `"max_delete":50`) {
		t.Fatalf("apply: %s", got)
	}
	if r := a.do("POST", "/api/v1/cloudsync/tasks/docs/run", nil); r.status != 409 || r.code() != "dry_run_required" {
		t.Fatalf("run before the dry run: %d %s", r.status, r.body)
	}
	a.expect(202, a.do("POST", "/api/v1/cloudsync/tasks/docs/dryrun", nil))
	if got := lastParams(t, e, "cloud.task.run"); got != `{"dry_run":true,"task":"docs"}` {
		t.Fatalf("dry run: %s", got)
	}
	waitFor(t, "the dry run to be recorded", func() bool { return e.taskField("docs", "dry_run_ok") == "1" })
	a.expect(202, a.do("POST", "/api/v1/cloudsync/tasks/docs/run", nil))
	waitFor(t, "the run to end", func() bool { return e.taskField("docs", "last_state") == "succeeded" })
	// The preview of a resync: a body with the mode, still a dry run.
	if r := a.do("POST", "/api/v1/cloudsync/tasks/docs/dryrun", map[string]any{"resync_mode": "both"}); r.status != 400 {
		t.Fatalf("bad mode: %d %s", r.status, r.body)
	}
	a.expect(202, a.do("POST", "/api/v1/cloudsync/tasks/docs/dryrun", map[string]any{"resync_mode": "path2"}))
	if got := lastParams(t, e, "cloud.task.run"); got != `{"dry_run":true,"resync":true,"resync_mode":"path2","task":"docs"}` {
		t.Fatalf("dry-run resync: %s", got)
	}
	waitFor(t, "the preview to end", func() bool { return e.taskField("docs", "last_state") == "succeeded" })
	// A changed task is previewed again.
	a.expect(200, a.do("PUT", "/api/v1/cloudsync/tasks/docs", map[string]any{"label": "Documents", "remote": "onedrive",
		"remote_path": "NAS/Docs", "dataset": "testpool/team", "path": "Docs", "account": "alice", "mode": "push", "max_delete": 10}))
	if e.taskField("docs", "dry_run_ok") != "0" {
		t.Fatal("a changed task kept its dry run")
	}
}

func TestRollbackDisablesTheTasksOfTheDataset(t *testing.T) {
	e, a := cloudEnv(t)
	createTask(t, a)
	_, _ = e.db.Exec(`UPDATE cloud_tasks SET dry_run_ok = 1`)
	_ = e.events.Add(context.Background(), eventlog.Warning, "snapshot.rolledback", "admin",
		eventlog.Object{Type: "snapshot", ID: "testpool@before"}, "Rolled back", nil)
	waitFor(t, "the task to be disabled", func() bool { return e.taskField("docs", "enabled") == "0" })
	if r := a.do("POST", "/api/v1/cloudsync/tasks/docs/run", nil); r.code() != "task_disabled" {
		t.Fatalf("run after a rollback: %d %s", r.status, r.body)
	}
	if r := a.do("POST", "/api/v1/cloudsync/tasks/docs/enable", map[string]any{"winner": "cloud"}); r.code() != "use_download" {
		t.Fatalf("cloud wins on a push task: %d %s", r.status, r.body)
	}
	a.expect(200, a.do("POST", "/api/v1/cloudsync/tasks/docs/enable", map[string]any{"winner": "nas"}))
	if e.taskField("docs", "enabled") != "1" {
		t.Fatal("not enabled again")
	}
	// Another dataset is left alone.
	_ = e.events.Add(context.Background(), eventlog.Warning, "snapshot.rolledback", "admin",
		eventlog.Object{Type: "snapshot", ID: "testpool/other@x"}, "Rolled back", nil)
	time.Sleep(100 * time.Millisecond)
	if e.taskField("docs", "enabled") != "1" {
		t.Fatal("a rollback of another dataset disabled the task")
	}
}

func eventTypes(t *testing.T, a *client) map[string]string {
	var ev struct {
		Events []struct {
			Type, Message string
			Data          json.RawMessage
		} `json:"events"`
	}
	a.expect(200, a.do("GET", "/api/v1/events?limit=100", nil)).into(t, &ev)
	out := map[string]string{}
	for _, x := range ev.Events {
		if _, ok := out[x.Type]; !ok {
			out[x.Type] = x.Message + " " + string(x.Data)
		}
	}
	return out
}

func TestFailedRunsAndConflictsBecomeEvents(t *testing.T) {
	e, a := cloudEnv(t)
	createTask(t, a)
	_, _ = e.db.Exec(`UPDATE cloud_tasks SET dry_run_ok = 1`)
	e.agent.SetResult("jobs.status", map[string]any{"job": map[string]any{"id": "0123456789abcdef01234567", "kind": "cloud.task.run",
		"dataset": "testpool/team", "account": "alice", "state": "failed", "progress": 3, "message": "Failed", "created": "2026-11-17T10:00:00Z",
		"lines": 1, "error": map[string]any{"code": "max_delete", "message": "--max-delete threshold reached"}}, "lines": []any{}})
	a.expect(202, a.do("POST", "/api/v1/cloudsync/tasks/docs/run", nil))
	waitFor(t, "the failure", func() bool { return e.taskField("docs", "last_state") == "failed" })
	waitFor(t, "the event", func() bool { return strings.Contains(eventTypes(t, a)["cloudsync.sync.failed"], "max_delete") })

	e.agent.SetResult("jobs.status", map[string]any{"job": map[string]any{"id": "0123456789abcdef01234567", "kind": "cloud.task.run",
		"dataset": "testpool/team", "account": "alice", "state": "succeeded", "progress": 100, "message": "Done", "created": "2026-11-17T10:00:00Z",
		"lines": 1, "result": map[string]any{"conflicts": []string{"shared.txt"}, "transfers": 1}}, "lines": []any{}})
	a.expect(202, a.do("POST", "/api/v1/cloudsync/tasks/docs/run", nil))
	var c struct{ Conflicts []struct{ Path string } }
	waitFor(t, "the conflict", func() bool {
		a.expect(200, a.do("GET", "/api/v1/cloudsync/tasks/docs/conflicts", nil)).into(t, &c)
		return len(c.Conflicts) == 1
	})
	if _, ok := eventTypes(t, a)["cloudsync.conflicts.pending"]; !ok || c.Conflicts[0].Path != "shared.txt" {
		t.Fatalf("conflicts: %+v", c)
	}
	a.expect(204, a.do("POST", "/api/v1/cloudsync/tasks/docs/conflicts/resolve", map[string]any{"path": "shared.txt"}))
}

func TestConfigurationBackupGoesToTheHostAndTheRecoveryAccounts(t *testing.T) {
	e, a := cloudEnv(t)
	if r := a.do("POST", "/api/v1/cloudsync/backup/run", nil); r.code() != "no_passphrase" {
		t.Fatalf("without a passphrase: %d %s", r.status, r.body)
	}
	if r := a.do("PUT", "/api/v1/cloudsync/backup/passphrase", map[string]any{"passphrase": "short"}); r.status != 400 {
		t.Fatalf("short passphrase: %d", r.status)
	}
	a.expect(204, a.do("PUT", "/api/v1/cloudsync/backup/passphrase", map[string]any{"passphrase": "a long backup passphrase"}))
	a.expect(200, a.do("PATCH", "/api/v1/cloudsync/remotes/onedrive", map[string]any{"recovery": true}))
	var res struct {
		Name string
		Job  *struct{ ID string }
	}
	a.expect(200, a.do("POST", "/api/v1/cloudsync/backup/run", nil)).into(t, &res)
	if !strings.HasPrefix(res.Name, "ananas-config-") || res.Job == nil {
		t.Fatalf("backup: %+v", res)
	}
	if body := e.agent.Received("sys.backup.put"); !strings.HasPrefix(string(body), "ANANASBK1\n") || strings.Contains(string(body), "SQLite") {
		t.Fatalf("the host received %d bytes that are not an encrypted backup", len(body))
	}
	if got := lastParams(t, e, "cloud.backup.upload"); got != `{"name":"`+res.Name+`","remotes":["onedrive"]}` {
		t.Fatalf("upload: %s", got)
	}
	var st struct {
		Configured bool
		LastName   string `json:"last_name"`
	}
	a.expect(200, a.do("GET", "/api/v1/cloudsync/backup", nil)).into(t, &st)
	if !st.Configured || st.LastName != res.Name {
		t.Fatalf("state: %+v", st)
	}
	// The scheduler does not take a second one the same day.
	before := len(callsOf(e, "sys.backup.put"))
	e.cloud.Tick(context.Background())
	if len(callsOf(e, "sys.backup.put")) != before {
		t.Fatal("a second backup the same day")
	}
	_ = agenttest.Fail
}
