// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

var lsblkArgs = []string{"-J", "-b", "-o", "NAME,TYPE,SIZE,MODEL,SERIAL,FSTYPE,LABEL,UUID,PARTUUID,PARTLABEL,MOUNTPOINTS,ID-LINK"}

// poolHarness declares lsblk and the pool list; each test adds the write commands it expects.
func poolHarness(t *testing.T, pools ...string) (*optest.Harness, *sysexec.Fake) {
	h, fake := harness(t, pools...)
	fake.On(fixture(t, "lsblk.json"), "lsblk", lsblkArgs...)
	fake.On("testpool\nother\n", "zpool", "list", "-H", "-o", "name")
	return h, fake
}

func names(fake *sysexec.Fake) []string {
	var out []string
	for _, c := range fake.Calls() {
		if s := c.String(); strings.HasPrefix(s, "zfs list -H -o name,type ") || strings.HasPrefix(s, "zfs get -H -p -o name,value ananas:lock-until ") {
			continue // the guard listing, tested on its own
		}
		out = append(out, c.String())
	}
	return out
}

func requireNoWrite(t *testing.T, fake *sysexec.Fake) {
	t.Helper()
	for _, c := range fake.Calls() {
		if c.Name == "zpool" && len(c.Args) > 0 {
			switch c.Args[0] {
			case "create", "attach", "replace", "scrub":
				t.Fatalf("a write command was started: %s", c)
			}
		}
	}
}

func jsonList(s ...string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestDiskListClassifiesDisks(t *testing.T) {
	h, _ := poolHarness(t, "testpool")
	var res diskListResult
	h.Call("zfs.disk.list", `{}`, &res)
	got := map[string]diskInfo{}
	for _, d := range res.Disks {
		got[d.ID] = d
	}
	want := map[string]string{
		"scsi-0QEMU_QEMU_HARDDISK_drive-scsi0": "system", "scsi-free1": "", "scsi-free2": "", "scsi-free3": "",
		"scsi-free4": "", "scsi-zfsmember": "filesystem", "scsi-mounted": "mounted", "scsi-lvm": "in_use",
		"scsi-swap": "filesystem", "scsi-raidmember": "filesystem", "scsi-luks": "filesystem",
	}
	if len(got) != len(want) {
		t.Fatalf("disks = %+v, want %d entries (no rom, loop, mpath, zero-size or disk without id-link)", res.Disks, len(want))
	}
	for id, reason := range want {
		d, ok := got[id]
		if !ok {
			t.Errorf("%s missing", id)
			continue
		}
		if reason == "" && (!d.Free || d.Reason != nil) {
			t.Errorf("%s: %+v, want free", id, d)
		}
		if reason != "" && (d.Free || d.Reason == nil || *d.Reason != reason) {
			t.Errorf("%s: %+v, want reason %s", id, d, reason)
		}
	}
	b := got["scsi-free1"]
	if b.Dev != "/dev/sdb" || b.SizeBytes != 8589934592 || b.Model == nil || *b.Model != "QEMU HARDDISK" ||
		b.Serial == nil || *b.Serial != "drive-scsi1" {
		t.Errorf("unexpected disk: %+v", b)
	}
	if d := got["scsi-free3"]; d.Model != nil || d.Serial != nil {
		t.Errorf("missing model and serial must be null: %+v", d)
	}
}

func TestDiskListErrors(t *testing.T) {
	h, fake := harness(t, "testpool")
	fake.On("not json", "lsblk", lsblkArgs...)
	h.Fail("zfs.disk.list", `{}`, apierr.ExecFailed)
	h.Fail("zfs.disk.list", `{"x":1}`, apierr.InvalidParams)
	h2, fake2 := harness(t, "testpool")
	fake2.OnMissing("lsblk")
	h2.Fail("zfs.disk.list", `{}`, apierr.NotInstalled)
}

func TestPoolCreate(t *testing.T) {
	const prefix = "create -o ashift=12 -O compression=lz4 -O acltype=posixacl -O xattr=sa -O atime=off -O ananas:managed=on "
	const dev = "/dev/disk/by-id/scsi-"
	cases := []struct {
		layout string
		disks  []string
		argv   string
	}{
		{"single", []string{"scsi-free1"}, prefix + "newpool " + dev + "free1"},
		{"mirror", []string{"scsi-free1", "scsi-free2"}, prefix + "newpool mirror " + dev + "free1 " + dev + "free2"},
		{"raidz1", []string{"scsi-free1", "scsi-free2", "scsi-free3"}, prefix + "newpool raidz1 " + dev + "free1 " + dev + "free2 " + dev + "free3"},
		{"raidz2", []string{"scsi-free1", "scsi-free2", "scsi-free3", "scsi-free4"},
			prefix + "newpool raidz2 " + dev + "free1 " + dev + "free2 " + dev + "free3 " + dev + "free4"},
	}
	for _, c := range cases {
		h, fake := poolHarness(t, "testpool")
		fake.On("", "zpool", strings.Fields(c.argv)...)
		var res poolResult
		h.Call("zfs.pool.create", `{"name":"newpool","layout":"`+c.layout+`","disks":`+jsonList(c.disks...)+`}`, &res)
		if res.Pool != "newpool" {
			t.Errorf("%s: result %+v", c.layout, res)
		}
		calls := names(fake)
		if last := calls[len(calls)-1]; last != "zpool "+c.argv {
			t.Errorf("%s: last call %q, want %q", c.layout, last, "zpool "+c.argv)
		}
		for _, call := range calls {
			if strings.Contains(call, " -f") {
				t.Errorf("%s: -f must never be used: %s", c.layout, call)
			}
		}
		// The new pool is declared: its datasets pass the allowlist from now on.
		fake.On("", "zfs", "list", "-Hp", "-r", "-t", "filesystem,volume", "-o", datasetColumns, "newpool")
		h.Call("zfs.dataset.list", `{"root":"newpool"}`, nil)
	}
}

func TestPoolCreateRefusals(t *testing.T) {
	cases := []struct {
		name, params, code string
	}{
		{"too few for mirror", `{"name":"p","layout":"mirror","disks":` + jsonList("scsi-free1") + `}`, apierr.InvalidParams},
		{"too few for raidz1", `{"name":"p","layout":"raidz1","disks":` + jsonList("scsi-free1", "scsi-free2") + `}`, apierr.InvalidParams},
		{"too few for raidz2", `{"name":"p","layout":"raidz2","disks":` + jsonList("scsi-free1", "scsi-free2", "scsi-free3") + `}`, apierr.InvalidParams},
		{"too few for raidz3", `{"name":"p","layout":"raidz3","disks":` + jsonList("scsi-free1", "scsi-free2", "scsi-free3", "scsi-free4") + `}`, apierr.InvalidParams},
		{"single with two", `{"name":"p","layout":"single","disks":` + jsonList("scsi-free1", "scsi-free2") + `}`, apierr.InvalidParams},
		{"no disks", `{"name":"p","layout":"single","disks":[]}`, apierr.InvalidParams},
		{"duplicate disks", `{"name":"p","layout":"mirror","disks":` + jsonList("scsi-free1", "scsi-free1") + `}`, apierr.InvalidParams},
		{"unknown layout", `{"name":"p","layout":"stripe","disks":` + jsonList("scsi-free1") + `}`, apierr.InvalidParams},
		{"partition link", `{"name":"p","layout":"single","disks":` + jsonList("scsi-free1-part1") + `}`, apierr.InvalidParams},
		{"reserved name", `{"name":"mirror","layout":"single","disks":` + jsonList("scsi-free1") + `}`, apierr.InvalidParams},
		{"reserved prefix", `{"name":"raidz1x","layout":"single","disks":` + jsonList("scsi-free1") + `}`, apierr.InvalidParams},
		{"system directory", `{"name":"etc","layout":"single","disks":` + jsonList("scsi-free1") + `}`, apierr.InvalidParams},
		{"system directory lost+found", `{"name":"lost+found","layout":"single","disks":` + jsonList("scsi-free1") + `}`, apierr.InvalidParams},
		{"extra field", `{"name":"p","layout":"single","disks":` + jsonList("scsi-free1") + `,"force":true}`, apierr.InvalidParams},
		{"existing pool", `{"name":"other","layout":"single","disks":` + jsonList("scsi-free1") + `}`, apierr.AlreadyExists},
		{"partitioned disk", `{"name":"p","layout":"single","disks":` + jsonList("scsi-0QEMU_QEMU_HARDDISK_drive-scsi0") + `}`, apierr.DiskInUse},
		{"zfs member", `{"name":"p","layout":"mirror","disks":` + jsonList("scsi-free1", "scsi-zfsmember") + `}`, apierr.DiskInUse},
		{"mounted", `{"name":"p","layout":"single","disks":` + jsonList("scsi-mounted") + `}`, apierr.DiskInUse},
		{"lvm", `{"name":"p","layout":"single","disks":` + jsonList("scsi-lvm") + `}`, apierr.DiskInUse},
		{"unknown disk", `{"name":"p","layout":"single","disks":` + jsonList("scsi-nothere") + `}`, apierr.DiskInUse},
		{"disk without id-link is not offered", `{"name":"p","layout":"single","disks":` + jsonList("sdi") + `}`, apierr.DiskInUse},
	}
	for _, c := range cases {
		h, fake := poolHarness(t, "testpool")
		h.Fail("zfs.pool.create", c.params, c.code)
		requireNoWrite(t, fake)
		if c.code == apierr.InvalidParams && len(fake.Calls()) != 0 {
			t.Errorf("%s: started %v", c.name, names(fake))
		}
	}
}

func TestPoolCreateMaliciousInput(t *testing.T) {
	for _, bad := range optest.MaliciousNames {
		h, fake := poolHarness(t, "testpool")
		js := optest.JSONString(bad)
		h.Fail("zfs.pool.create", `{"name":`+js+`,"layout":"single","disks":["scsi-free1"]}`, apierr.InvalidParams)
		h.Fail("zfs.pool.create", `{"name":"p","layout":"mirror","disks":["scsi-free1",`+js+`]}`, apierr.InvalidParams)
		if len(fake.Calls()) != 0 {
			t.Errorf("%q: started %v", bad, names(fake))
		}
	}
}

const (
	memberA = "scsi-0QEMU_QEMU_HARDDISK_drive-scsi1"
	freeDev = "/dev/disk/by-id/scsi-free1"
)

func statusHarness(t *testing.T) (*optest.Harness, *sysexec.Fake) {
	h, fake := poolHarness(t, "testpool")
	fake.On(fixture(t, "zpool-status-mirror.json"), "zpool", "status", "-j", "--json-int", "testpool")
	return h, fake
}

func TestPoolAttachAndReplace(t *testing.T) {
	for _, verb := range []string{"attach", "replace"} {
		h, fake := statusHarness(t)
		fake.On("", "zpool", verb, "testpool", memberA, freeDev)
		var res poolResult
		h.Call("zfs.pool."+verb, `{"pool":"testpool","device":"`+memberA+`","disk":"scsi-free1"}`, &res)
		if res.Pool != "testpool" {
			t.Errorf("%s: %+v", verb, res)
		}
		calls := names(fake)
		if want := "zpool " + verb + " testpool " + memberA + " " + freeDev; calls[len(calls)-1] != want {
			t.Errorf("%s: last call %q, want %q", verb, calls[len(calls)-1], want)
		}
	}
}

func TestPoolAttachAndReplaceRefusals(t *testing.T) {
	cases := []struct {
		name, params, code string
	}{
		{"disk partitioned", `{"pool":"testpool","device":"` + memberA + `","disk":"scsi-0QEMU_QEMU_HARDDISK_drive-scsi0"}`, apierr.DiskInUse},
		{"disk zfs member", `{"pool":"testpool","device":"` + memberA + `","disk":"scsi-zfsmember"}`, apierr.DiskInUse},
		{"disk mounted", `{"pool":"testpool","device":"` + memberA + `","disk":"scsi-mounted"}`, apierr.DiskInUse},
		{"disk unknown", `{"pool":"testpool","device":"` + memberA + `","disk":"scsi-nothere"}`, apierr.DiskInUse},
		{"disk is a partition link", `{"pool":"testpool","device":"` + memberA + `","disk":"scsi-free1-part1"}`, apierr.InvalidParams},
		{"device is the mirror, not a leaf", `{"pool":"testpool","device":"mirror-0","disk":"scsi-free1"}`, apierr.NotFound},
		{"device is the pool root", `{"pool":"testpool","device":"testpool","disk":"scsi-free1"}`, apierr.NotFound},
		{"device is not in the pool", `{"pool":"testpool","device":"scsi-else","disk":"scsi-free1"}`, apierr.NotFound},
		{"undeclared pool", `{"pool":"rpool","device":"` + memberA + `","disk":"scsi-free1"}`, apierr.ForbiddenPool},
		{"unknown field", `{"pool":"testpool","device":"` + memberA + `","disk":"scsi-free1","force":true}`, apierr.InvalidParams},
	}
	for _, verb := range []string{"attach", "replace"} {
		for _, c := range cases {
			h, fake := statusHarness(t)
			h.Fail("zfs.pool."+verb, c.params, c.code)
			requireNoWrite(t, fake)
			if (c.code == apierr.InvalidParams || c.code == apierr.ForbiddenPool) && len(fake.Calls()) != 0 {
				t.Errorf("%s %s: started %v", verb, c.name, names(fake))
			}
		}
	}
}

func TestPoolAttachMissingPool(t *testing.T) {
	h, fake := poolHarness(t, "testpool")
	fake.OnExit(1, "cannot open the pool: no such pool\n", "zpool", "status", "-j", "--json-int", "testpool")
	h.Fail("zfs.pool.attach", `{"pool":"testpool","device":"`+memberA+`","disk":"scsi-free1"}`, apierr.NotFound)
}

func TestPoolOperationsRejectMaliciousInput(t *testing.T) {
	for _, bad := range optest.MaliciousNames {
		js := optest.JSONString(bad)
		for _, verb := range []string{"attach", "replace"} {
			for _, params := range []string{
				`{"pool":` + js + `,"device":"` + memberA + `","disk":"scsi-free1"}`,
				`{"pool":"testpool","device":` + js + `,"disk":"scsi-free1"}`,
				`{"pool":"testpool","device":"` + memberA + `","disk":` + js + `}`,
			} {
				h, fake := statusHarness(t)
				h.Fail("zfs.pool."+verb, params, apierr.InvalidParams, apierr.ForbiddenPool)
				if len(fake.Calls()) != 0 {
					t.Errorf("%s %s: started %v", verb, params, names(fake))
				}
			}
		}
		for _, op := range []string{"start", "stop"} {
			h, fake := statusHarness(t)
			h.Fail("zfs.pool.scrub."+op, `{"pool":`+js+`}`, apierr.InvalidParams, apierr.ForbiddenPool)
			if len(fake.Calls()) != 0 {
				t.Errorf("scrub %s %q: started %v", op, bad, names(fake))
			}
		}
	}
}

func TestPoolScrub(t *testing.T) {
	h, fake := harness(t, "testpool")
	fake.On("", "zpool", "scrub", "testpool").On("", "zpool", "scrub", "-s", "testpool")
	var res poolResult
	h.Call("zfs.pool.scrub.start", `{"pool":"testpool"}`, &res)
	h.Call("zfs.pool.scrub.stop", `{"pool":"testpool"}`, &res)
	if res.Pool != "testpool" {
		t.Errorf("result %+v", res)
	}
	if got := strings.Join(names(fake), "|"); got != "zpool scrub testpool|zpool scrub -s testpool" {
		t.Errorf("calls = %s", got)
	}
	h.Fail("zfs.pool.scrub.start", `{"pool":"rpool"}`, apierr.ForbiddenPool)
	h.Fail("zfs.pool.scrub.start", `{}`, apierr.InvalidParams)
}

func TestPoolErrorsMapToBusy(t *testing.T) {
	for _, c := range []struct{ op, stderr string }{
		{"zfs.pool.scrub.start", "cannot scrub testpool: currently scrubbing; use 'zpool scrub -s' to cancel"},
		{"zfs.pool.scrub.stop", "cannot cancel scrubbing testpool: there is no active scrub"},
		{"zfs.pool.attach", "cannot attach: /dev/disk/by-id/scsi-free1 is busy"},
	} {
		h, fake := statusHarness(t)
		fake.OnExit(1, c.stderr+"\n", "zpool", "scrub", "testpool")
		fake.OnExit(1, c.stderr+"\n", "zpool", "scrub", "-s", "testpool")
		fake.OnExit(1, c.stderr+"\n", "zpool", "attach", "testpool", memberA, freeDev)
		params := `{"pool":"testpool"}`
		if c.op == "zfs.pool.attach" {
			params = `{"pool":"testpool","device":"` + memberA + `","disk":"scsi-free1"}`
		}
		h.Fail(c.op, params, apierr.Busy)
	}
}

func TestPoolCreateFailureDoesNotDeclarePool(t *testing.T) {
	h, fake := poolHarness(t, "testpool")
	fake.OnExit(1, "cannot create: permission denied\n", "zpool",
		"create", "-o", "ashift=12", "-O", "compression=lz4", "-O", "acltype=posixacl", "-O", "xattr=sa",
		"-O", "atime=off", "-O", "ananas:managed=on", "newpool", byID+"scsi-free1")
	h.Fail("zfs.pool.create", `{"name":"newpool","layout":"single","disks":["scsi-free1"]}`, apierr.ExecFailed)
	h.Fail("zfs.dataset.list", `{"root":"newpool"}`, apierr.ForbiddenPool)
}
