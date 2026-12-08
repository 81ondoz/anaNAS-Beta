// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/auth"
)

// ananasShareOnHost makes the simulated host answer as one that has a share and an account made by anaNAS:
// what a new database sees after the LXC was recreated without restoring the configuration backup.
func ananasShareOnHost(e *env) {
	e.agent.SetResult("smb.config.read", map[string]any{"installed": true, "global": map[string]string{}, "shares": []any{
		map[string]any{"name": "Family", "parameters": map[string]string{
			"path": "/tank/family", "root preexec": "/opt/ananas/bin/ananas-agent mountcheck tank/family"}},
		map[string]any{"name": "printers", "parameters": map[string]string{"path": "/var/spool/samba"}},
	}})
	e.agent.SetResult("users.accounts.list", map[string]any{
		"users":    []any{map[string]any{"name": "carol", "uid": 2004}},
		"groups":   []any{map[string]any{"name": "Family-rw", "gid": 2007}, map[string]any{"name": "Family-ro", "gid": 2008}},
		"high_uid": 2009, "high_gid": 2012})
}

// Invariant 11: a new database never writes Samba, NFS or accounts over a host with anaNAS state
// until it is adopted, and then hands out no ID anaNAS made before.
func TestNewDatabaseRefusesToApplyOverAnExistingHost(t *testing.T) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	ananasShareOnHost(e)
	writes := len(e.agent.Calls())
	for _, req := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/v1/users", map[string]any{"username": "dave", "password": goodPassword}},
		{"POST", "/api/v1/groups", map[string]any{"name": "team"}},
		{"PUT", "/api/v1/shares/Docs", map[string]any{"dataset": "tank/docs"}},
		{"PUT", "/api/v1/nfs/exports", map[string]any{"dataset": "tank/docs", "clients": []any{}}},
		{"POST", "/api/v1/system/reapply", nil},
	} {
		if r := a.do(req.method, req.path, req.body); r.status != 409 || r.code() != "adoption_required" ||
			!strings.Contains(string(r.body), "Family") || !strings.Contains(string(r.body), "carol") {
			t.Errorf("%s %s: %d %s", req.method, req.path, r.status, r.body)
		}
	}
	for _, c := range e.agent.Calls()[writes:] {
		if !strings.HasSuffix(c.Op, ".read") && !strings.HasSuffix(c.Op, ".list") {
			t.Fatalf("a write reached the agent: %s", c.Op)
		}
	}
	r := a.expect(200, a.do("GET", "/api/v1/system/adoption", nil))
	if !strings.Contains(string(r.body), `"needed":true`) || !strings.Contains(string(r.body), `"shares":["Family"]`) ||
		strings.Contains(string(r.body), "printers") {
		t.Fatalf("adoption: %s", r.body)
	}
	a.expect(400, a.do("POST", "/api/v1/system/adoption", map[string]any{"confirm": "yes"}))
	e.clock.Advance(6 * time.Minute)
	if r := a.do("POST", "/api/v1/system/adoption", map[string]any{"confirm": "adopt"}); r.code() != "confirmation_required" {
		t.Fatalf("adopt without a fresh confirmation: %d %s", r.status, r.body)
	}
	code, _ := auth.TOTPCode(e.secret, e.clock.Now())
	a.expect(200, a.do("POST", "/api/v1/auth/confirm", map[string]string{"code": code}))
	a.expect(200, a.do("POST", "/api/v1/system/adoption", map[string]any{"confirm": "adopt"}))
	if e.countEvents("system.host_adopted") != 1 {
		t.Fatal("no adoption event")
	}
	a.expect(201, a.do("POST", "/api/v1/groups", map[string]any{"name": "team"}))
	if p := lastParams(t, e, "users.group.create"); !strings.Contains(p, `"gid":2013`) {
		t.Fatalf("the first GID after the adoption: %s", p)
	}
	if r := a.expect(200, a.do("GET", "/api/v1/system/adoption", nil)); !strings.Contains(string(r.body), `"needed":false`) {
		t.Fatalf("after the adoption: %s", r.body)
	}
}

// A new host (nothing of anaNAS) is adopted by the first write, and the counters still start above its record.
func TestNewHostIsAdoptedByTheFirstWrite(t *testing.T) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	e.agent.SetResult("users.accounts.list", map[string]any{"users": []any{}, "groups": []any{}, "high_uid": 0, "high_gid": 2100})
	a.expect(201, a.do("POST", "/api/v1/groups", map[string]any{"name": "team"}))
	if p := lastParams(t, e, "users.group.create"); !strings.Contains(p, `"gid":2101`) {
		t.Fatalf("first GID: %s", p)
	}
	ananasShareOnHost(e) // already adopted: the host is now this database's
	a.expect(201, a.do("POST", "/api/v1/groups", map[string]any{"name": "team2"}))
}

func TestDiskWipe(t *testing.T) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	const used, sys = "scsi-0QEMU_QEMU_HARDDISK_drive-scsi4", "scsi-0QEMU_QEMU_HARDDISK_drive-scsi0"
	for _, c := range []struct {
		id, confirm string
		status      int
		code        string
	}{
		{used, "DRIVE-SCSI4", 409, "confirm_mismatch"},
		{used, used, 409, "confirm_mismatch"},
		{sys, "drive-scsi0", 409, "disk_in_use"},
		{"scsi-none", "x", 404, "not_found"},
	} {
		if r := a.do("POST", "/api/v1/storage/disks/"+c.id+"/wipe", map[string]string{"confirm": c.confirm}); r.status != c.status || r.code() != c.code {
			t.Errorf("%s %s: %d %s", c.id, c.confirm, r.status, r.body)
		}
	}
	if len(callsOf(e, "zfs.disk.wipe")) != 0 {
		t.Fatal("a refused wipe reached the agent")
	}
	r := a.expect(200, a.do("POST", "/api/v1/storage/disks/"+used+"/wipe", map[string]string{"confirm": "drive-scsi4"}))
	if !strings.Contains(string(r.body), `"cleared"`) || e.countEvents("storage.disk.wiped") != 1 {
		t.Fatalf("wipe: %s", r.body)
	}
	e.clock.Advance(6 * time.Minute)
	if r := a.do("POST", "/api/v1/storage/disks/"+used+"/wipe", map[string]string{"confirm": "drive-scsi4"}); r.code() != "confirmation_required" {
		t.Fatalf("stale session: %d %s", r.status, r.body)
	}
	if r := e.viewer().do("POST", "/api/v1/storage/disks/"+used+"/wipe", map[string]string{"confirm": "drive-scsi4"}); r.status != 403 {
		t.Fatalf("a user wiped a disk: %d", r.status)
	}
}

func TestSetupAssistant(t *testing.T) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	r := a.expect(200, a.do("GET", "/api/v1/setup/assistant", nil))
	for _, want := range []string{`"dismissed":false`, `"pool":true`, `"share":false`, `"roots":["testpool"]`,
		`"root_fs":"lvm"`, `"free":1`, `"wipeable":1`, `"refusal":null`, `"adoption_needed":false`} {
		if !strings.Contains(string(r.body), want) {
			t.Errorf("assistant lacks %s: %s", want, r.body)
		}
	}
	// One disk with Proxmox on LVM, no NAS root: the refusal.
	e.agent.SetResult("sys.info", map[string]any{"hostname": "h", "kernel": "k", "os": map[string]any{"name": "n", "version": "v"},
		"uptime_seconds": 1, "cpu": map[string]any{"model": "m", "logical_cpus": 1}, "memory_total_bytes": 1, "zfs_version": nil,
		"pve_version": "9.2", "agent_version": "0.11.0", "contract_version": "1.11.0", "nas_pools": []string{}, "nas_roots": []string{},
		"system": map[string]any{"root_fs": "lvm", "root_dataset": nil}})
	e.agent.SetRawResult("zfs.disk.list", `{"disks":[{"id":"scsi-sys","dev":"/dev/sda","size_bytes":1,"model":null,"serial":null,
		"free":false,"reason":"system","contents":[],"guests":[],"wipe_blocker":"system"}]}`)
	r = a.expect(200, a.do("GET", "/api/v1/setup/assistant", nil))
	if !strings.Contains(string(r.body), `"refusal":"no_storage"`) || !strings.Contains(string(r.body), `"pool":false`) {
		t.Fatalf("refusal: %s", r.body)
	}
	a.expect(200, a.do("PUT", "/api/v1/setup/assistant", map[string]any{"dismissed": true}))
	if r := a.expect(200, a.do("GET", "/api/v1/setup/assistant", nil)); !strings.Contains(string(r.body), `"dismissed":true`) {
		t.Fatalf("dismissed: %s", r.body)
	}
	a.expect(400, a.do("PUT", "/api/v1/setup/assistant", map[string]any{}))
	if r := e.viewer().do("PUT", "/api/v1/setup/assistant", map[string]any{"dismissed": false}); r.status != 403 {
		t.Fatalf("a user changed the assistant: %d", r.status)
	}
}

// resetting a password, deleting a user, a group or a share and changing NFS exports need a fresh
// confirmation.
func TestAccountAndShareChangesNeedAFreshConfirmation(t *testing.T) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	e.clock.Advance(6 * time.Minute)
	for _, req := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/v1/users/admin/password", map[string]string{"password": "another long password"}},
		{"POST", "/api/v1/users/admin/delete", map[string]string{"confirm_name": "admin"}},
		{"POST", "/api/v1/groups/team/delete", map[string]string{"confirm_name": "team"}},
		{"DELETE", "/api/v1/shares/Docs", nil},
		{"PUT", "/api/v1/nfs/exports", map[string]any{"dataset": "tank/docs", "clients": []any{}}},
		{"DELETE", "/api/v1/nfs/exports?dataset=tank/docs", nil},
	} {
		if r := a.do(req.method, req.path, req.body); r.status != 403 || r.code() != "confirmation_required" {
			t.Errorf("%s %s: %d %s", req.method, req.path, r.status, r.body)
		}
	}
}
