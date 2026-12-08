// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/auth"
)

const (
	iosVersion = "ananas-ios-20261122T100000Z"
	iosClone   = iosDS + "/restore"
)

// iosRestoreJob is the jobs.status answer of the agent for a restore job; reason is the result of a failed one.
func iosRestoreJob(state, errLine, reason string) map[string]any {
	st := iosJob(state, errLine)
	j := st["job"].(map[string]any)
	j["kind"], j["dataset"] = "ios.restore.start", iosClone
	if state == "failed" {
		j["result"] = map[string]any{"udid": iosUDID, "version": iosVersion, "reason": reason}
	}
	return st
}

// iosRestoreEnv is iosEnv with a device that has a backup: its dataset and two versions.
func iosRestoreEnv(t *testing.T) (*env, *client) {
	e, a := iosEnv(t)
	if _, err := e.db.Exec(`UPDATE ios_devices SET dataset = ? WHERE udid = ?`, iosDS, iosUDID); err != nil {
		t.Fatal(err)
	}
	e.agent.SetResult("zfs.snapshot.list", iosSnaps("ananas-ios-20261121T100000Z", iosVersion))
	e.agent.SetResult("jobs.status", iosRestoreJob("running", "", ""))
	return e, a
}

func restoreBody(extra map[string]any) map[string]any {
	b := map[string]any{"version": iosVersion, "confirm_name": "Anna's iPhone"}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

func TestIOSRestoreRunsAJobAndRemovesTheClone(t *testing.T) {
	e, a := iosRestoreEnv(t)
	path := "/api/v1/backup/ios/devices/" + iosUDID + "/restore"
	var job struct{ ID, Kind, State string }
	a.expect(202, a.do("POST", path, restoreBody(map[string]any{"settings": true, "skip_apps": true}))).into(t, &job)
	if job.Kind != "backup.ios.restore" || job.State != "running" {
		t.Fatalf("job %+v", job)
	}
	want := `{"dataset":"` + iosDS + `","reboot":true,"remove":false,"settings":true,"skip_apps":true,"system":false,"udid":"` + iosUDID + `","version":"` + iosVersion + `"}`
	if got := lastParams(t, e, "ios.restore.start"); got != want {
		t.Fatalf("agent got %s", got)
	}
	if e.iosField(iosUDID, "last_kind") != "restore" || e.iosField(iosUDID, "last_state") != "running" || e.iosField(iosUDID, "last_job") != job.ID {
		t.Fatal("the device does not show the restore")
	}
	// The full name of the version is accepted too; a version of another dataset never.
	if r := a.do("POST", path, restoreBody(map[string]any{"version": "testpool/backup/ios/" + iosUDID2 + "@" + iosVersion})); r.code() != "invalid_params" {
		t.Fatalf("a version of another device: %d %s", r.status, r.body)
	}
	// While it runs: no backup, no second restore, no encryption change, and the dataset cannot be destroyed.
	if r := a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID+"/backup", nil); r.code() != "busy" {
		t.Fatalf("a backup during a restore: %d %s", r.status, r.body)
	}
	if r := a.do("POST", path, restoreBody(nil)); r.code() != "busy" {
		t.Fatalf("a second restore: %d %s", r.status, r.body)
	}
	if r := a.do("POST", "/api/v1/storage/datasets/destroy", map[string]any{"name": iosDS, "confirm_name": iosDS, "seen": map[string]any{"children": []string{}, "snapshots": 0}}); r.code() != "busy" {
		t.Fatalf("the dataset destroyed during a restore: %d %s", r.status, r.body)
	}
	if n := len(callsOf(e, "ios.restore.start")); n != 1 {
		t.Fatalf("%d restores on the host", n)
	}
	// The job ends: the clone is destroyed, the event says so, and a restore is not a version.
	e.agent.SetResult("jobs.status", iosRestoreJob("succeeded", "", ""))
	waitFor(t, "the end of the restore", func() bool { return e.iosField(iosUDID, "last_state") == "succeeded" })
	waitFor(t, "the clone destroyed", func() bool { return len(callsOf(e, "zfs.dataset.destroy")) == 1 })
	if got := lastParams(t, e, "zfs.dataset.destroy"); got != `{"confirm_name":"`+iosClone+`","name":"`+iosClone+`"}` {
		t.Fatalf("destroy %s", got)
	}
	if e.countEvents("backup.ios.restored") != 1 || e.countEvents("backup.ios.restore_started") != 1 {
		t.Fatal("restore events missing")
	}
	if len(callsOf(e, "zfs.snapshot.create")) != 0 || e.iosField(iosUDID, "last_success_at") != "0" {
		t.Fatal("a restore was taken as a backup")
	}
	// The device list says what the last job was.
	var list struct {
		Devices []struct {
			LastKind   string `json:"last_kind"`
			LastState  string `json:"last_state"`
			LastReason string `json:"last_reason"`
		} `json:"devices"`
	}
	a.expect(200, a.do("GET", "/api/v1/backup/ios/devices", nil)).into(t, &list)
	if len(list.Devices) != 1 || list.Devices[0].LastKind != "restore" || list.Devices[0].LastState != "succeeded" {
		t.Fatalf("devices %+v", list)
	}
}

func TestIOSRestoreFailureHasItsReasonAndADefaultRule(t *testing.T) {
	e, a := iosRestoreEnv(t)
	path := "/api/v1/backup/ios/devices/" + iosUDID + "/restore"
	a.expect(202, a.do("POST", path, restoreBody(nil)))
	line := "ErrorCode 211: Find My must be turned off"
	e.agent.SetResult("jobs.status", iosRestoreJob("failed", line, "find_my"))
	waitFor(t, "the failure", func() bool { return e.iosField(iosUDID, "last_state") == "failed" })
	if e.iosField(iosUDID, "last_reason") != "find_my" || !strings.HasPrefix(e.iosField(iosUDID, "last_error"), line) ||
		!strings.Contains(e.iosField(iosUDID, "last_error"), "Find My") {
		t.Fatalf("reason %q error %q", e.iosField(iosUDID, "last_reason"), e.iosField(iosUDID, "last_error"))
	}
	waitFor(t, "the clone destroyed", func() bool { return len(callsOf(e, "zfs.dataset.destroy")) == 1 })
	waitFor(t, "the notification", func() bool {
		var n int
		_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications n JOIN events v ON v.id = n.event_id WHERE v.kind = 'backup.ios.restore_failed'`).Scan(&n)
		return n == 1
	})
	// An unknown reason from the host is not shown as one.
	e.agent.SetResult("jobs.status", iosRestoreJob("running", "", ""))
	a.expect(202, a.do("POST", path, restoreBody(nil)))
	e.agent.SetResult("jobs.status", iosRestoreJob("failed", "Restore Failed (Error Code 1).", "<script>"))
	waitFor(t, "the second failure", func() bool { return e.countEvents("backup.ios.restore_failed") == 2 })
	if e.iosField(iosUDID, "last_reason") != "" {
		t.Fatalf("reason %q", e.iosField(iosUDID, "last_reason"))
	}
	// A stopped restore.
	e.agent.SetResult("jobs.status", iosRestoreJob("running", "", ""))
	a.expect(202, a.do("POST", path, restoreBody(nil)))
	a.expect(204, a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID+"/stop", nil))
	if len(callsOf(e, "jobs.cancel")) != 1 {
		t.Fatal("not cancelled on the host")
	}
}

func TestIOSRestorePreconditions(t *testing.T) {
	e, a := iosRestoreEnv(t)
	path := "/api/v1/backup/ios/devices/" + iosUDID + "/restore"
	try := func(body any) reply { return a.do("POST", path, body) }
	for name, c := range map[string]struct {
		body any
		code string
	}{
		"no confirmation":        {map[string]any{"version": iosVersion}, "confirm_mismatch"},
		"another name":           {restoreBody(map[string]any{"confirm_name": "anna's iphone"}), "confirm_mismatch"},
		"the UDID for a name":    {restoreBody(map[string]any{"confirm_name": iosUDID}), "confirm_mismatch"},
		"no version":             {map[string]any{"confirm_name": "Anna's iPhone"}, "invalid_params"},
		"not a version":          {restoreBody(map[string]any{"version": "ananas-auto-daily"}), "invalid_params"},
		"a path":                 {restoreBody(map[string]any{"version": "../" + iosVersion}), "invalid_params"},
		"an unknown version":     {restoreBody(map[string]any{"version": "ananas-ios-20200101T000000Z"}), "not_found"},
		"an unknown member":      {restoreBody(map[string]any{"copy": true}), "bad_request"},
		"reboot not a boolean":   {restoreBody(map[string]any{"reboot": "no"}), "bad_request"},
		"a password not allowed": {restoreBody(map[string]any{"password": "pässword"}), "invalid_password"},
	} {
		if r := try(c.body); r.code() != c.code {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	// The device must be plugged in and paired.
	e.agent.SetResult("ios.devices.list", iosListed(false, iosUDID))
	if r := try(restoreBody(nil)); r.code() != "not_paired" {
		t.Fatalf("not paired: %d %s", r.status, r.body)
	}
	e.agent.SetResult("ios.devices.list", iosListed(true))
	if r := try(restoreBody(nil)); r.code() != "not_connected" {
		t.Fatalf("not connected: %d %s", r.status, r.body)
	}
	e.agent.SetResult("ios.devices.list", iosListed(true, iosUDID))
	// The host refuses (another job of the device there): the device is left as it was.
	e.agent.SetError("ios.restore.start", "busy", "a backup or a restore of this device is running")
	if r := try(restoreBody(nil)); r.code() != "busy" || e.iosField(iosUDID, "last_state") != "" {
		t.Fatalf("agent busy: %d %s, state %q", r.status, r.body, e.iosField(iosUDID, "last_state"))
	}
	if len(callsOf(e, "ios.restore.start")) != 1 {
		t.Fatal("a refused request reached the host")
	}
	// A user without backup.write, and a session that is not fresh.
	if r := e.viewer().do("POST", path, restoreBody(nil)); r.status != 403 {
		t.Fatalf("a user restored: %d", r.status)
	}
	e.clock.Advance(auth.FreshFor + time.Minute)
	if r := try(restoreBody(nil)); r.code() != "confirmation_required" {
		t.Fatalf("not fresh: %d %s", r.status, r.body)
	}
	// A device never backed up has nothing to restore; the device without a name is confirmed by its UDID.
	e2, a2 := iosEnv(t)
	if r := a2.do("POST", path, restoreBody(nil)); r.code() != "no_backup" {
		t.Fatalf("no backup: %d %s", r.status, r.body)
	}
	_, _ = e2.db.Exec(`UPDATE ios_devices SET name = '', dataset = ? WHERE udid = ?`, iosDS, iosUDID)
	e2.agent.SetResult("zfs.snapshot.list", iosSnaps(iosVersion))
	a2.expect(202, a2.do("POST", path, map[string]any{"version": iosVersion, "confirm_name": iosUDID}))
}

// The password of an encrypted backup: in the parameters of ios.restore.start only, never in the database, the
// log, the events, the jobs or a reply, also on the agent's error paths (the tests of for the encryption).
func TestIOSRestorePasswordIsNeverKept(t *testing.T) {
	e, a := iosRestoreEnv(t)
	path := "/api/v1/backup/ios/devices/" + iosUDID + "/restore"
	const pw = "Restore me + 7 horses!"
	var replies []reply
	replies = append(replies, a.expect(202, a.do("POST", path, restoreBody(map[string]any{"password": pw}))))
	got := lastParams(t, e, "ios.restore.start")
	if !strings.Contains(got, `"password":"`+pw+`"`) {
		t.Fatalf("agent got %s", got)
	}
	for _, c := range e.agent.Calls() {
		if c.Op != "ios.restore.start" && strings.Contains(string(c.Params), pw) {
			t.Fatalf("the password went to %s", c.Op)
		}
	}
	e.agent.SetResult("jobs.status", iosRestoreJob("failed", "ErrorCode 207: Invalid password", "password"))
	waitFor(t, "the failure", func() bool { return e.iosField(iosUDID, "last_state") == "failed" })
	if e.iosField(iosUDID, "last_reason") != "password" {
		t.Fatalf("reason %q", e.iosField(iosUDID, "last_reason"))
	}
	e.agent.SetResult("jobs.status", iosRestoreJob("running", "", ""))

	// The rule, checked before the host is asked, with a refusal that never repeats it.
	calls := len(callsOf(e, "ios.restore.start"))
	for _, bad := range []string{"", "pässword-secret", "emoji-secret-😀", "tab\tsecret", "nbsp secret", "nul\x00secret", "line\nsecret",
		strings.Repeat("s", 256)} {
		r := a.do("POST", path, restoreBody(map[string]any{"password": bad}))
		replies = append(replies, r)
		if r.code() != "invalid_password" {
			t.Fatalf("%q: %d %s", bad, r.status, r.body)
		}
		if bad != "" && strings.Contains(string(r.body), bad) {
			t.Fatalf("the refusal repeats the password: %s", r.body)
		}
	}
	if len(callsOf(e, "ios.restore.start")) != calls {
		t.Fatal("a refused password reached the host")
	}
	// The agent's error paths: an agent that echoes the password never makes it reach the reply or the log.
	for _, c := range [][2]string{{"exec_failed", "idevicebackup2: wrong " + pw}, {"internal", "crash with " + pw},
		{"invalid_params", "the password " + pw + " is invalid"}, {"busy", "busy " + pw}, {"not_found", "no " + pw}, {"not_installed", "missing"}} {
		e.agent.SetError("ios.restore.start", c[0], c[1])
		r := a.do("POST", path, restoreBody(map[string]any{"password": pw}))
		replies = append(replies, r)
		if r.status < 400 {
			t.Fatalf("%s: %d", c[0], r.status)
		}
		if e.iosField(iosUDID, "last_state") == "starting" {
			t.Fatalf("%s: the device stayed starting", c[0])
		}
	}
	if !strings.Contains(e.logs.String(), "agent error") {
		t.Fatal("the agent error was not logged at all (the test would prove nothing)")
	}
	// A malformed body, an unknown member, a wrong confirmation and a stale session: none repeats it.
	replies = append(replies, a.do("POST", path, []byte(`{"version":"`+iosVersion+`","password":"`+pw+`"`)))
	replies = append(replies, a.do("POST", path, restoreBody(map[string]any{"password": pw, "pw": pw})))
	replies = append(replies, a.do("POST", path, restoreBody(map[string]any{"password": pw, "confirm_name": "x"})))
	e.clock.Advance(auth.FreshFor + time.Minute)
	replies = append(replies, a.do("POST", path, restoreBody(map[string]any{"password": pw})))
	replies = append(replies, a.do("GET", "/api/v1/backup/ios/devices", nil), a.do("GET", "/api/v1/backup/ios/devices/"+iosUDID+"/versions", nil),
		a.do("GET", "/api/v1/events", nil), a.do("GET", "/api/v1/jobs", nil))
	_, _ = e.db.Exec(`PRAGMA wal_checkpoint(FULL)`)
	e.noSecret(t, pw, replies...)
}
