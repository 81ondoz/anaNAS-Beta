// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/agenttest"
	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/nas"
)

// The UDIDs of the simulated devices: the first is the default of agenttest, the second has the old 40-digit form
// with capitals, which must be used exactly as listed.
const (
	iosUDID  = "00008110-001A2B3C4D5E6F70"
	iosUDID2 = "A1B2C3D4E5F60718293A4B5C6D7E8F9012345678"
	iosDS    = "testpool/backup/ios/" + iosUDID
)

func iosListed(paired bool, udids ...string) map[string]any {
	devs := []any{}
	for i, u := range udids {
		devs = append(devs, map[string]any{"udid": u, "name": []string{"Anna's iPhone", "iPad"}[i%2], "model": "iPhone15,2",
			"ios_version": "26.1", "paired": paired})
	}
	return map[string]any{"tools_version": "1.4.0", "devices": devs}
}

// iosJob is the jobs.status answer of the agent for the backup job.
func iosJob(state, errLine string) map[string]any {
	j := map[string]any{"id": "0123456789abcdef01234567", "kind": "ios.backup.start", "dataset": iosDS, "account": "ananas-svc",
		"state": state, "progress": 40, "message": "backup of the device", "created": "2026-11-23T10:00:00Z", "lines": 1}
	line := "Receiving files"
	if errLine != "" {
		j["error"] = map[string]string{"code": "exec_failed", "message": errLine}
		line = errLine
	}
	return map[string]any{"job": j, "lines": []any{map[string]any{"seq": 1, "time": "2026-11-23T10:00:00Z", "level": "warning", "message": line}}}
}

func iosSnaps(names ...string) map[string]any {
	list := []any{}
	for i, n := range names {
		list = append(list, map[string]any{"name": iosDS + "@" + n, "dataset": iosDS, "snapshot": n, "used_bytes": 1000 + i,
			"referenced_bytes": 5000, "created": 1795000000 + i, "holds": 0})
	}
	return map[string]any{"snapshots": list}
}

// iosEnv is a backend with one paired device listed and set up to back up on testpool.
func iosEnv(t *testing.T) (*env, *client) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	e.agent.SetResult("ios.devices.list", iosListed(true, iosUDID))
	e.agent.SetResult("jobs.status", iosJob("running", ""))
	a.expect(200, a.do("GET", "/api/v1/backup/ios/devices", nil))
	a.expect(200, a.do("PUT", "/api/v1/backup/ios/devices/"+iosUDID, map[string]any{"pool": "testpool", "keep": 0, "stale_days": 7}))
	return e, a
}

func (e *env) iosField(udid, col string) string {
	var v string
	_ = e.db.QueryRow(`SELECT CAST(`+col+` AS TEXT) FROM ios_devices WHERE udid = ?`, udid).Scan(&v)
	return v
}

func TestIOSDevicesAndSettings(t *testing.T) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	var empty struct {
		Devices []any `json:"devices"`
	}
	a.expect(200, a.do("GET", "/api/v1/backup/ios/devices", nil)).into(t, &empty)
	if len(empty.Devices) != 0 {
		t.Fatalf("devices with none plugged: %+v", empty)
	}
	e.agent.SetResult("ios.devices.list", iosListed(false, iosUDID, iosUDID2))
	var list struct {
		ToolsVersion string `json:"tools_version"`
		Devices      []struct {
			UDID      string `json:"udid"`
			Connected bool   `json:"connected"`
			Paired    bool   `json:"paired"`
			Pool      string `json:"pool"`
			Versions  *int   `json:"versions"`
		} `json:"devices"`
	}
	a.expect(200, a.do("GET", "/api/v1/backup/ios/devices", nil)).into(t, &list)
	if list.ToolsVersion != "1.4.0" || len(list.Devices) != 2 || !list.Devices[0].Connected || list.Devices[0].Paired || list.Devices[0].Versions != nil {
		t.Fatalf("list: %+v", list)
	}
	// Listing never pairs: pairing is the explicit action below only.
	if n := len(callsOf(e, "ios.pair.start")); n != 0 {
		t.Fatalf("listing paired %d times", n)
	}
	// Unplugged, a device stays known with its settings.
	e.agent.SetResult("ios.devices.list", iosListed(false))
	a.expect(200, a.do("GET", "/api/v1/backup/ios/devices", nil)).into(t, &list)
	if len(list.Devices) != 2 || list.Devices[0].Connected {
		t.Fatalf("unplugged: %+v", list)
	}
	// The host cannot list: the known devices are still shown, with the reason.
	e.agent.SetError("ios.devices.list", "not_installed", "idevice_id is not installed")
	var failed struct {
		ListError string `json:"list_error"`
		Devices   []any  `json:"devices"`
	}
	a.expect(200, a.do("GET", "/api/v1/backup/ios/devices", nil)).into(t, &failed)
	if !strings.Contains(failed.ListError, "not_installed") || len(failed.Devices) != 2 {
		t.Fatalf("list error: %+v", failed)
	}

	put := func(udid string, body map[string]any) reply {
		return a.do("PUT", "/api/v1/backup/ios/devices/"+udid, body)
	}
	if r := put(iosUDID, map[string]any{"pool": "otherpool", "keep": 0, "stale_days": 7}); r.code() != "invalid_params" {
		t.Fatalf("a pool that is not a NAS pool: %d %s", r.status, r.body)
	}
	if r := put(iosUDID, map[string]any{"pool": "testpool", "keep": -1, "stale_days": 7}); r.code() != "invalid_params" {
		t.Fatalf("negative keep: %d %s", r.status, r.body)
	}
	if r := put(iosUDID, map[string]any{"pool": "testpool", "keep": 3, "stale_days": 7, "extra": 1}); r.code() != "bad_request" {
		t.Fatalf("unknown member: %d %s", r.status, r.body)
	}
	a.expect(200, put(iosUDID, map[string]any{"pool": "testpool", "keep": 3, "stale_days": 10}))
	if e.iosField(iosUDID, "keep") != "3" || e.iosField(iosUDID, "configured_at") == "0" {
		t.Fatal("settings not stored")
	}
	// The UDID is used exactly as listed (the agent compares the dataset name exactly).
	if r := put(strings.ToLower(iosUDID2), map[string]any{"pool": "testpool", "keep": 0, "stale_days": 7}); r.status != 404 {
		t.Fatalf("a UDID in another case: %d %s", r.status, r.body)
	}
	for _, bad := range []string{"..%2Fetc", "00008110-001A2B3C4D5E6F7", "$(id)", "00008110_001A2B3C4D5E6F70"} {
		if r := put(bad, map[string]any{"pool": "testpool", "keep": 0, "stale_days": 7}); r.status != 400 && r.status != 404 {
			t.Fatalf("UDID %q: %d %s", bad, r.status, r.body)
		}
	}
	if r := put("ABCDEF0123456789ABCDEF0123456789ABCDEF01", map[string]any{"pool": "testpool", "keep": 0, "stale_days": 7}); r.status != 404 {
		t.Fatalf("a device never listed: %d %s", r.status, r.body)
	}
	if r := e.viewer().do("GET", "/api/v1/backup/ios/devices", nil); r.status != 403 {
		t.Fatalf("a user saw the devices: %d", r.status)
	}
	// Forget a device: its row goes, its backups (none yet) would stay.
	a.expect(204, a.do("DELETE", "/api/v1/backup/ios/devices/"+iosUDID2, nil))
	if e.iosField(iosUDID2, "udid") != "" {
		t.Fatal("not forgotten")
	}
}

func TestIOSPairingIsAnExplicitAction(t *testing.T) {
	e, a := iosEnv(t)
	var st struct {
		State string `json:"state"`
	}
	a.expect(200, a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID+"/pair", nil)).into(t, &st)
	if st.State != "pending" || lastParams(t, e, "ios.pair.start") != `{"udid":"`+iosUDID+`"}` {
		t.Fatalf("pair: %+v %s", st, lastParams(t, e, "ios.pair.start"))
	}
	e.agent.SetResult("ios.pair.status", map[string]any{"udid": iosUDID, "paired": true})
	var ps struct {
		Paired bool `json:"paired"`
	}
	a.expect(200, a.do("GET", "/api/v1/backup/ios/devices/"+iosUDID+"/pair", nil)).into(t, &ps)
	if !ps.Paired {
		t.Fatal("pair status")
	}
	if r := e.viewer().do("POST", "/api/v1/backup/ios/devices/"+iosUDID+"/pair", nil); r.status != 403 {
		t.Fatalf("a user paired: %d", r.status)
	}
}

func TestIOSFirstBackupMakesTheDatasetAndAVersion(t *testing.T) {
	e, a := iosEnv(t)
	e.agent.SetError("zfs.snapshot.list", "not_found", "dataset does not exist")
	var created atomic.Int32
	e.agent.SetHandler("zfs.dataset.create", func(p json.RawMessage) (any, error) {
		created.Add(1)
		var in struct{ Name string }
		_ = json.Unmarshal(p, &in)
		if in.Name == "testpool/backup" {
			return nil, agenttest.Fail("already_exists", "dataset exists") // the user had one: tolerated
		}
		e.agent.SetResult("zfs.snapshot.list", iosSnaps())
		return map[string]any{"dataset": in.Name}, nil
	})
	var job struct {
		ID, Kind, State string
		Params          json.RawMessage
	}
	a.expect(202, a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID+"/backup", nil)).into(t, &job)
	if job.Kind != "backup.ios" || job.State != "running" || created.Load() != 3 {
		t.Fatalf("job: %+v, %d creates", job, created.Load())
	}
	if got := lastParams(t, e, "ios.backup.start"); got != `{"dataset":"`+iosDS+`","full":true,"udid":"`+iosUDID+`"}` {
		t.Fatalf("start: %s", got)
	}
	if e.iosField(iosUDID, "dataset") != iosDS || e.iosField(iosUDID, "last_state") != "running" {
		t.Fatal("device not running")
	}
	// No version until the agent says succeeded.
	time.Sleep(100 * time.Millisecond)
	if len(callsOf(e, "zfs.snapshot.create")) != 0 {
		t.Fatal("a snapshot of a running backup")
	}
	e.agent.SetResult("jobs.status", iosJob("succeeded", ""))
	waitFor(t, "the version", func() bool { return e.iosField(iosUDID, "last_state") == "succeeded" })
	snap := lastParams(t, e, "zfs.snapshot.create")
	if !strings.HasPrefix(snap, `{"dataset":"`+iosDS+`","name":"ananas-ios-`) || !strings.HasSuffix(snap, `Z"}`) {
		t.Fatalf("snapshot: %s", snap)
	}
	if !strings.HasPrefix(e.iosField(iosUDID, "last_version"), iosDS+"@ananas-ios-") || e.iosField(iosUDID, "last_success_at") == "0" {
		t.Fatal("version not recorded")
	}
	if e.countEvents("backup.ios.done") != 1 {
		t.Fatal("no backup.ios.done")
	}
	// The default rule puts it in the notification centre.
	waitFor(t, "the notification", func() bool {
		var n int
		_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications n JOIN events v ON v.id = n.event_id WHERE v.kind = 'backup.ios.done'`).Scan(&n)
		return n == 1
	})

	// The second backup is incremental: a version exists. With keep 2 and three versions, the oldest goes.
	a.expect(200, a.do("PUT", "/api/v1/backup/ios/devices/"+iosUDID, map[string]any{"pool": "testpool", "keep": 2, "stale_days": 7}))
	e.agent.SetResult("zfs.snapshot.list", iosSnaps("ananas-ios-20261120T100000Z", "ananas-auto-daily", "ananas-ios-20261121T100000Z", "ananas-ios-20261122T100000Z"))
	e.agent.SetResult("jobs.status", iosJob("running", ""))
	a.expect(202, a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID+"/backup", nil))
	if got := lastParams(t, e, "ios.backup.start"); !strings.Contains(got, `"full":false`) || created.Load() != 3 {
		t.Fatalf("second start: %s, %d creates", got, created.Load())
	}
	e.agent.SetResult("jobs.status", iosJob("succeeded", ""))
	waitFor(t, "the pruning", func() bool { return len(callsOf(e, "zfs.snapshot.destroy")) == 1 })
	if got := lastParams(t, e, "zfs.snapshot.destroy"); got != `{"confirm_name":"`+iosDS+`@ananas-ios-20261120T100000Z","snapshot":"`+iosDS+`@ananas-ios-20261120T100000Z"}` {
		t.Fatalf("pruned: %s", got)
	}
	// A full backup on request.
	waitFor(t, "the second version", func() bool { return e.iosField(iosUDID, "last_state") == "succeeded" })
	e.agent.SetResult("jobs.status", iosJob("running", ""))
	a.expect(202, a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID+"/backup", map[string]any{"full": true}))
	if got := lastParams(t, e, "ios.backup.start"); !strings.Contains(got, `"full":true`) {
		t.Fatalf("full on request: %s", got)
	}

	var vl struct {
		Versions []struct {
			Name     string `json:"name"`
			Snapshot string `json:"snapshot"`
		} `json:"versions"`
	}
	a.expect(200, a.do("GET", "/api/v1/backup/ios/devices/"+iosUDID+"/versions", nil)).into(t, &vl)
	if len(vl.Versions) != 3 || vl.Versions[0].Snapshot != "ananas-ios-20261120T100000Z" {
		t.Fatalf("versions (only ananas-ios-, oldest first): %+v", vl)
	}
}

func TestIOSFailedBackupKeepsTheErrorLineAndNoVersion(t *testing.T) {
	e, a := iosEnv(t)
	e.agent.SetResult("zfs.snapshot.list", iosSnaps("ananas-ios-20261120T100000Z"))
	a.expect(202, a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID+"/backup", nil))
	line := "ErrorCode 105: Insufficient free disk space on drive to upload files"
	e.agent.SetResult("jobs.status", iosJob("failed", line))
	waitFor(t, "the failure", func() bool { return e.iosField(iosUDID, "last_state") == "failed" })
	if e.iosField(iosUDID, "last_error") != line || len(callsOf(e, "zfs.snapshot.create")) != 0 {
		t.Fatalf("error %q, %d snapshots", e.iosField(iosUDID, "last_error"), len(callsOf(e, "zfs.snapshot.create")))
	}
	// The event is written just after the state: under load (check.sh, -race) the test can look in between.
	waitFor(t, "backup.ios.failed", func() bool { return e.countEvents("backup.ios.failed") >= 1 })
	if e.countEvents("backup.ios.failed") != 1 {
		t.Fatal("more than one backup.ios.failed")
	}
	// A job that succeeded but whose snapshot fails is not a version either.
	e.agent.SetResult("jobs.status", iosJob("running", ""))
	a.expect(202, a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID+"/backup", nil))
	e.agent.SetError("zfs.snapshot.create", "exec_failed", "out of space")
	e.agent.SetResult("jobs.status", iosJob("succeeded", ""))
	waitFor(t, "the second failure", func() bool { return e.countEvents("backup.ios.failed") == 2 })
	if e.iosField(iosUDID, "last_state") != "failed" || !strings.Contains(e.iosField(iosUDID, "last_error"), "version could not be kept") {
		t.Fatalf("state %s: %s", e.iosField(iosUDID, "last_state"), e.iosField(iosUDID, "last_error"))
	}
	// Stopping a backup: the job is cancelled on the host.
	e.agent.SetResult("jobs.status", iosJob("running", ""))
	a.expect(202, a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID+"/backup", nil))
	a.expect(204, a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID+"/stop", nil))
	if len(callsOf(e, "jobs.cancel")) != 1 {
		t.Fatal("not cancelled on the host")
	}
}

func TestIOSOneBackupPerDeviceAndNoDatasetChangeMeanwhile(t *testing.T) {
	e, a := iosEnv(t)
	e.agent.SetResult("zfs.snapshot.list", iosSnaps("ananas-ios-20261120T100000Z"))
	a.expect(202, a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID+"/backup", nil))
	starts := len(callsOf(e, "ios.backup.start"))
	if r := a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID+"/backup", nil); r.code() != "busy" || len(callsOf(e, "ios.backup.start")) != starts {
		t.Fatalf("second backup: %d %s", r.status, r.body)
	}
	// While it runs, the dataset is not changed, destroyed or rolled back, nor its parents destroyed.
	if r := a.do("PATCH", "/api/v1/storage/datasets", map[string]any{"name": iosDS, "properties": map[string]any{"quota_bytes": 1}}); r.code() != "busy" {
		t.Fatalf("update: %d %s", r.status, r.body)
	}
	for _, name := range []string{iosDS, "testpool/backup"} {
		r := a.do("POST", "/api/v1/storage/datasets/destroy", map[string]any{"name": name, "confirm_name": name, "seen": map[string]any{"children": []string{}, "snapshots": 0}})
		if r.code() != "busy" {
			t.Fatalf("destroy %s: %d %s", name, r.status, r.body)
		}
	}
	snap := iosDS + "@ananas-ios-20261120T100000Z"
	if r := a.do("POST", "/api/v1/snapshots/rollback", map[string]any{"snapshot": snap, "confirm_name": snap, "seen_newer": []string{}}); r.code() != "busy" {
		t.Fatalf("rollback: %d %s", r.status, r.body)
	}
	if n := len(callsOf(e, "zfs.dataset.update")) + len(callsOf(e, "zfs.dataset.destroy")) + len(callsOf(e, "zfs.snapshot.rollback")); n != 0 {
		t.Fatalf("%d dataset changes reached the host", n)
	}
	// Another dataset is not held.
	a.expect(200, a.do("PATCH", "/api/v1/storage/datasets", map[string]any{"name": "testpool/team", "properties": map[string]any{"quota_bytes": 1}}))
	if r := a.do("PUT", "/api/v1/backup/ios/devices/"+iosUDID+"/encryption", map[string]any{"enabled": true, "password": "abc"}); r.code() != "busy" {
		t.Fatalf("encryption while it backs up: %d %s", r.status, r.body)
	}
	if r := a.do("DELETE", "/api/v1/backup/ios/devices/"+iosUDID, nil); r.code() != "busy" {
		t.Fatalf("forget while it backs up: %d %s", r.status, r.body)
	}
	// A second device backs up into its own dataset meanwhile.
	e.agent.SetResult("ios.devices.list", iosListed(true, iosUDID, iosUDID2))
	a.expect(200, a.do("GET", "/api/v1/backup/ios/devices", nil))
	a.expect(200, a.do("PUT", "/api/v1/backup/ios/devices/"+iosUDID2, map[string]any{"pool": "testpool", "keep": 0, "stale_days": 7}))
	a.expect(202, a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID2+"/backup", nil))
	if got := lastParams(t, e, "ios.backup.start"); !strings.Contains(got, `"dataset":"testpool/backup/ios/`+iosUDID2+`"`) {
		t.Fatalf("second device: %s", got)
	}
	// The agent's own refusal of a second writer is a 409 too, and the device is not left "starting".
	e.agent.SetError("ios.backup.start", "busy", "another job writes the dataset")
	_, _ = e.db.Exec(`UPDATE ios_devices SET last_state = 'failed' WHERE udid = ?`, iosUDID2)
	if r := a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID2+"/backup", nil); r.code() != "busy" || e.iosField(iosUDID2, "last_state") != "failed" {
		t.Fatalf("agent busy: %d %s, state %s", r.status, r.body, e.iosField(iosUDID2, "last_state"))
	}
}

func TestIOSBackupPreconditions(t *testing.T) {
	e, a := iosEnv(t)
	path := "/api/v1/backup/ios/devices/" + iosUDID + "/backup"
	e.agent.SetResult("ios.devices.list", iosListed(false, iosUDID))
	if r := a.do("POST", path, nil); r.code() != "not_paired" || e.iosField(iosUDID, "last_state") != "" {
		t.Fatalf("not paired: %d %s", r.status, r.body)
	}
	e.agent.SetResult("ios.devices.list", iosListed(true))
	if r := a.do("POST", path, nil); r.code() != "not_connected" {
		t.Fatalf("not connected: %d %s", r.status, r.body)
	}
	_, _ = e.db.Exec(`UPDATE ios_devices SET pool = ''`)
	if r := a.do("POST", path, nil); r.code() != "no_pool" {
		t.Fatalf("no pool: %d %s", r.status, r.body)
	}
	if len(callsOf(e, "ios.backup.start")) != 0 {
		t.Fatal("a backup started")
	}
}

// The backup area is the module's alone: no share, export or cloud task on it.
func TestIOSBackupAreaIsNeverShared(t *testing.T) {
	e, a := iosEnv(t)
	for _, ds := range []string{"testpool/backup", "testpool/backup/ios", iosDS} {
		if r := a.do("PUT", "/api/v1/shares/Phones", map[string]any{"dataset": ds, "rw": []any{}, "ro": []any{}}); r.code() != "invalid_params" {
			t.Fatalf("share on %s: %d %s", ds, r.status, r.body)
		}
		if r := a.do("PUT", "/api/v1/nfs/exports", map[string]any{"dataset": ds, "clients": []any{map[string]any{"client": "192.168.10.0/24", "access": "rw"}}}); r.code() != "invalid_params" {
			t.Fatalf("export of %s: %d %s", ds, r.status, r.body)
		}
	}
	a.expect(201, a.do("POST", "/api/v1/cloudsync/remotes", map[string]any{"id": "onedrive", "type": "webdav", "label": "Test",
		"url": "http://10.0.0.5/dav", "user": "bob", "password": "x"}))
	for _, place := range [][2]string{{"testpool/backup", ""}, {"testpool", "backup/ios"}, {"testpool", ""}} {
		r := a.do("POST", "/api/v1/cloudsync/tasks", map[string]any{"id": "phones", "label": "Phones", "remote": "onedrive",
			"remote_path": "NAS", "dataset": place[0], "path": place[1], "account": "alice", "mode": "push", "max_delete": 50,
			"include": []string{}, "exclude": []string{}})
		if r.code() != "invalid_params" {
			t.Fatalf("cloud task on %v: %d %s", place, r.status, r.body)
		}
	}
	if len(callsOf(e, "smb.config.apply"))+len(callsOf(e, "nfs.exports.apply"))+len(callsOf(e, "cloud.task.apply")) != 0 {
		t.Fatal("a configuration reached the host")
	}
	// A share made before the rule blocks the backups until it is removed.
	if err := nas.PutShare(context.Background(), e.db, nas.Share{Name: "Old", Dataset: "testpool/backup", RW: []nas.Principal{}, RO: []nas.Principal{}}); err != nil {
		t.Fatal(err)
	}
	if r := a.do("POST", "/api/v1/backup/ios/devices/"+iosUDID+"/backup", nil); r.code() != "in_use" {
		t.Fatalf("backup under a share: %d %s", r.status, r.body)
	}
}

// secretPlaces returns everything the backend keeps or says, to look for a secret in: the database file with its
// WAL, the log, the events (the interface audit), the jobs and their logs.
func (e *env) secretPlaces(t *testing.T) map[string]string {
	t.Helper()
	var seq int
	var name, file string
	if err := e.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file); err != nil {
		t.Fatal(err)
	}
	places := map[string]string{"log": e.logs.String()}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, _ := os.ReadFile(file + suffix)
		places["database"+suffix] = string(data)
	}
	var dump string
	_ = e.db.QueryRow(`SELECT COALESCE(group_concat(message || data || actor || object_id, '|'), '') FROM events`).Scan(&dump)
	places["events"] = dump
	_ = e.db.QueryRow(`SELECT COALESCE(group_concat(params || error || message || COALESCE(result, ''), '|'), '') FROM jobs`).Scan(&dump)
	places["jobs"] = dump
	_ = e.db.QueryRow(`SELECT COALESCE(group_concat(message, '|'), '') FROM job_logs`).Scan(&dump)
	places["job logs"] = dump
	return places
}

func (e *env) noSecret(t *testing.T, secret string, replies ...reply) {
	t.Helper()
	for where, text := range e.secretPlaces(t) {
		if strings.Contains(text, secret) {
			t.Fatalf("the backup password is in the %s", where)
		}
	}
	for _, r := range replies {
		if strings.Contains(string(r.body), secret) {
			t.Fatalf("the backup password is in a reply: %s", r.body)
		}
	}
}

func TestIOSEncryptionPasswordIsNeverKept(t *testing.T) {
	e, a := iosEnv(t)
	path := "/api/v1/backup/ios/devices/" + iosUDID + "/encryption"
	const pw = "Tr0ub4dor + 3 horses!"
	var replies []reply

	ok := a.expect(200, a.do("PUT", path, map[string]any{"enabled": true, "password": pw}))
	replies = append(replies, ok)
	var res struct{ Encryption string }
	ok.into(t, &res)
	if res.Encryption != "on" || e.iosField(iosUDID, "encryption") != "on" {
		t.Fatalf("encryption: %+v", res)
	}
	// It reached the host, in the parameters of ios.backup.encryption only.
	if got := lastParams(t, e, "ios.backup.encryption"); got != `{"enabled":true,"password":"`+pw+`","udid":"`+iosUDID+`"}` {
		t.Fatalf("agent got %s", got)
	}
	for _, c := range e.agent.Calls() {
		if c.Op != "ios.backup.encryption" && strings.Contains(string(c.Params), pw) {
			t.Fatalf("the password went to %s", c.Op)
		}
	}
	if e.countEvents("backup.ios.encryption") != 1 {
		t.Fatal("no event")
	}

	// The rule of the tool, checked before the agent is asked, with a message that never repeats it.
	calls := len(callsOf(e, "ios.backup.encryption"))
	for _, bad := range []string{"", "pässword-secret", "emoji-secret-😀", "tab\tsecret", "nbsp secret", "nul\x00secret", "line\nsecret",
		strings.Repeat("s", 256)} {
		r := a.do("PUT", path, map[string]any{"enabled": true, "password": bad})
		replies = append(replies, r)
		if r.code() != "invalid_password" {
			t.Fatalf("%q: %d %s", bad, r.status, r.body)
		}
		if bad != "" && strings.Contains(string(r.body), bad) {
			t.Fatalf("the refusal repeats the password: %s", r.body)
		}
	}
	if len(callsOf(e, "ios.backup.encryption")) != calls {
		t.Fatal("a refused password reached the host")
	}
	// Every printable ASCII character is accepted, 255 of them too.
	var all strings.Builder
	for c := byte(0x20); c <= 0x7e; c++ {
		all.WriteByte(c)
	}
	replies = append(replies, a.expect(200, a.do("PUT", path, map[string]any{"enabled": false, "password": all.String()})))
	replies = append(replies, a.expect(200, a.do("PUT", path, map[string]any{"enabled": true, "password": strings.Repeat("~", 255)})))

	// The agent's error paths: an agent that echoes the password still never makes it reach the reply or the log.
	e.agent.SetError("ios.backup.encryption", "exec_failed", "idevicebackup2: wrong password "+pw)
	r := a.do("PUT", path, map[string]any{"enabled": false, "password": pw})
	replies = append(replies, r)
	if r.code() != "device_refused" {
		t.Fatalf("device refused: %d %s", r.status, r.body)
	}
	e.agent.SetError("ios.backup.encryption", "internal", "crash with "+pw)
	r = a.do("PUT", path, map[string]any{"enabled": false, "password": pw})
	replies = append(replies, r)
	if r.status != 502 || r.code() != "agent_error" {
		t.Fatalf("agent error: %d %s", r.status, r.body)
	}
	e.agent.SetError("ios.backup.encryption", "invalid_params", "the password "+pw+" is invalid")
	replies = append(replies, a.do("PUT", path, map[string]any{"enabled": true, "password": pw}))
	e.agent.SetError("ios.backup.encryption", "not_installed", "idevicebackup2 is not installed")
	replies = append(replies, a.do("PUT", path, map[string]any{"enabled": true, "password": pw}))
	if !strings.Contains(e.logs.String(), "agent error") {
		t.Fatal("the agent error was not logged at all (the test would prove nothing)")
	}
	// A malformed body, an unknown member and a missing switch: none repeats the password.
	replies = append(replies, a.do("PUT", path, []byte(`{"enabled":true,"password":"`+pw+`"`)))
	replies = append(replies, a.do("PUT", path, map[string]any{"enabled": true, "password": pw, "pw": pw}))
	replies = append(replies, a.do("PUT", path, map[string]any{"password": pw}))
	// A session that is not fresh is refused before the host is asked.
	e.clock.Advance(auth.FreshFor + time.Minute)
	calls = len(callsOf(e, "ios.backup.encryption"))
	r = a.do("PUT", path, map[string]any{"enabled": true, "password": pw})
	replies = append(replies, r)
	if r.code() != "confirmation_required" || len(callsOf(e, "ios.backup.encryption")) != calls {
		t.Fatalf("not fresh: %d %s", r.status, r.body)
	}
	if r := e.viewer().do("PUT", path, map[string]any{"enabled": true, "password": pw}); r.status != 403 {
		t.Fatalf("a user changed encryption: %d", r.status)
	}
	// The device list and the versions never carry it either.
	replies = append(replies, a.do("GET", "/api/v1/backup/ios/devices", nil), a.do("GET", "/api/v1/backup/ios/devices/"+iosUDID+"/versions", nil),
		a.do("GET", "/api/v1/events", nil))
	_, _ = e.db.Exec(`PRAGMA wal_checkpoint(FULL)`)
	e.noSecret(t, pw, replies...)
	e.noSecret(t, all.String())
}

func TestIOSStaleRuleOnTheScheduler(t *testing.T) {
	e, a := iosEnv(t)
	ctx := context.Background()
	e.backup.Tick(ctx)
	if e.countEvents("backup.ios.stale") != 0 {
		t.Fatal("stale at once")
	}
	e.clock.Advance(8 * 24 * time.Hour)
	e.backup.Tick(ctx)
	e.backup.Tick(ctx)
	if e.countEvents("backup.ios.stale") != 1 {
		t.Fatalf("%d stale events for a device never backed up", e.countEvents("backup.ios.stale"))
	}
	// A version resets the rule; the next gap warns again.
	_, _ = e.db.Exec(`UPDATE ios_devices SET last_success_at = ?, stale_sent_at = 0 WHERE udid = ?`, e.clock.Now().UnixMilli(), iosUDID)
	e.clock.Advance(6 * 24 * time.Hour)
	e.backup.Tick(ctx)
	if e.countEvents("backup.ios.stale") != 1 {
		t.Fatal("stale before the days passed")
	}
	e.clock.Advance(2 * 24 * time.Hour)
	e.backup.Tick(ctx)
	if e.countEvents("backup.ios.stale") != 2 {
		t.Fatal("no second stale event")
	}
	// Never (0) is never (a new sign-in: days have passed).
	a = e.admin()
	a.expect(200, a.do("PUT", "/api/v1/backup/ios/devices/"+iosUDID, map[string]any{"pool": "testpool", "keep": 0, "stale_days": 0}))
	e.clock.Advance(400 * 24 * time.Hour)
	e.backup.Tick(ctx)
	if e.countEvents("backup.ios.stale") != 2 {
		t.Fatal("stale with the rule off")
	}
	waitFor(t, "the stale notification", func() bool {
		var n int
		_ = e.db.QueryRow(`SELECT COUNT(*) FROM notifications n JOIN events v ON v.id = n.event_id WHERE v.kind = 'backup.ios.stale'`).Scan(&n)
		return n == 2
	})
}
