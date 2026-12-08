// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func harness(t *testing.T, pools ...string) (*optest.Harness, *sysexec.Fake) {
	fake := sysexec.NewFake()
	// The guard listing of every write: each dataset the tests write to is a plain file system.
	for _, n := range []string{"testpool", "testpool/nas", "other"} {
		fake.On(n+"\tfilesystem\n", "zfs", treeArgs(n)...)
		// No lock date unless a test says otherwise.
		fake.On(n+"\t-\n", "zfs", lockArgs(n)...)
	}
	h := optest.New(t, Ops(Deps{
		Sys:   sysexec.System{Exec: fake, Files: fstest.MapFS{}},
		Pools: validate.NewPools(pools...),
	}))
	return h, fake
}

var (
	listArgs   = []string{"list", "-Hp", "-o", "name,size,allocated,free,fragmentation,capacity,health", "testpool"}
	statusArgs = []string{"status", "-j", "--json-int", "testpool"}
)

func TestPoolStatusMirror(t *testing.T) {
	h, fake := harness(t, "testpool")
	fake.On("testpool\t8053063680\t626688\t8052436992\t0\t0\tONLINE\n", "zpool", listArgs...)
	fake.On(fixture(t, "zpool-status-mirror.json"), "zpool", statusArgs...)

	var res poolStatusResult
	h.Call("zfs.pool.status", `{}`, &res)
	if len(res.Pools) != 1 {
		t.Fatalf("pools = %d, want 1", len(res.Pools))
	}
	p := res.Pools[0]
	if p.Name != "testpool" || p.State != "ONLINE" || p.SizeBytes != 8053063680 || p.AllocatedBytes != 626688 {
		t.Errorf("unexpected pool: %+v", p)
	}
	if !p.Redundant {
		t.Error("a mirror must be reported as redundant")
	}
	if p.Scan != nil {
		t.Errorf("scan = %+v, want nil for a pool never scrubbed", p.Scan)
	}
	if len(p.Vdevs) != 1 || p.Vdevs[0].Type != "mirror" || len(p.Vdevs[0].Children) != 2 {
		t.Fatalf("unexpected vdev tree: %+v", p.Vdevs)
	}
	disk := p.Vdevs[0].Children[0]
	if disk.Type != "disk" || disk.Path == nil || !strings.HasPrefix(*disk.Path, "/dev/disk/by-id/") {
		t.Errorf("unexpected disk: %+v", disk)
	}
}

func TestPoolStatusAfterScrub(t *testing.T) {
	h, fake := harness(t, "testpool")
	fake.On("testpool\t8053063680\t626688\t8052436992\t0\t0\tONLINE\n", "zpool", listArgs...)
	fake.On(fixture(t, "zpool-status-scrubbed.json"), "zpool", statusArgs...)

	var res poolStatusResult
	h.Call("zfs.pool.status", `{"pool":"testpool"}`, &res)
	s := res.Pools[0].Scan
	if s == nil || s.Function != "SCRUB" || s.State != "FINISHED" || s.Errors != 0 || s.EndTime == nil {
		t.Fatalf("unexpected scan: %+v", s)
	}
	if s.ExaminedBytes != 626688 || s.ToExamineBytes != 626688 {
		t.Errorf("unexpected scan sizes: %+v", s)
	}
}

func TestPoolStatusSingleDiskIsNotRedundant(t *testing.T) {
	h, fake := harness(t, "tank")
	fake.On("tank\t1000\t10\t990\t-\t1\tDEGRADED\n", "zpool", "list", "-Hp", "-o",
		"name,size,allocated,free,fragmentation,capacity,health", "tank")
	fake.On(`{"pools":{"tank":{"name":"tank","state":"DEGRADED","status":"One or more devices has errors.",
		"action":"Replace the device.","error_count":"3",
		"vdevs":{"tank":{"name":"tank","vdev_type":"root","state":"DEGRADED","vdevs":{
			"nvme0n1":{"name":"nvme0n1","vdev_type":"disk","state":"DEGRADED","class":"normal",
			           "read_errors":"1","write_errors":0,"checksum_errors":2}}}},
		"logs":{"sdz":{"name":"sdz","vdev_type":"disk","state":"ONLINE"}}}}}`,
		"zpool", "status", "-j", "--json-int", "tank")

	var res poolStatusResult
	h.Call("zfs.pool.status", `{}`, &res)
	p := res.Pools[0]
	if p.Redundant {
		t.Error("a single-disk pool must not be reported as redundant")
	}
	if p.State != "DEGRADED" || p.ErrorCount != 3 || p.Status == nil || p.Action == nil {
		t.Errorf("unexpected pool: %+v", p)
	}
	if p.FragmentationPercent != nil {
		t.Errorf("fragmentation = %v, want nil for '-'", *p.FragmentationPercent)
	}
	if len(p.Vdevs) != 2 || p.Vdevs[0].ReadErrors != 1 || p.Vdevs[0].ChecksumErrors != 2 {
		t.Fatalf("unexpected vdevs: %+v", p.Vdevs)
	}
	if p.Vdevs[1].Class != "log" {
		t.Errorf("log vdev class = %q", p.Vdevs[1].Class)
	}
}

func TestPoolStatusMissingPool(t *testing.T) {
	h, fake := harness(t, "testpool")
	fake.OnExit(1, "cannot open 'testpool': no such pool\n", "zpool", listArgs...)
	h.Fail("zfs.pool.status", `{}`, apierr.NotFound)
}

func TestPoolStatusZFSNotInstalled(t *testing.T) {
	h, fake := harness(t, "testpool")
	fake.OnMissing("zpool")
	h.Fail("zfs.pool.status", `{}`, apierr.NotInstalled)
}

const datasetRows = "testpool\tfilesystem\t626688\t7800778752\t98304\t/testpool\tyes\tlz4\t1.00\t131072\t0\t0\t0\toff\t-\toff\ton\toff\toff\t-\t1794593792\t-\n" +
	"testpool/nas/share 1\tfilesystem\t98304\t7800778752\t98304\t/testpool/nas/share 1\tno\tlz4\t1.52\t1048576\t1073741824\t0\t0\taes-256-gcm\tavailable\ton\toff\trw=@192.168.10.0/24\toff\t-\t1794593800\t2027-01-01T00:00:00Z\n" +
	"testpool/vol\tvolume\t1048576\t7800778752\t12288\t-\t-\tlz4\t1.00\t-\t-\t-\t0\toff\t-\toff\t-\t-\t-\ttestpool/nas@base\t1794593900\t-\n"

func datasetArgs(roots ...string) []string {
	return append([]string{"list", "-Hp", "-r", "-t", "filesystem,volume", "-o", datasetColumns}, roots...)
}

func TestDatasetList(t *testing.T) {
	h, fake := harness(t, "testpool")
	fake.On(datasetRows, "zfs", datasetArgs("testpool")...)

	var res datasetListResult
	h.Call("zfs.dataset.list", `{}`, &res)
	if len(res.Datasets) != 3 {
		t.Fatalf("datasets = %d, want 3", len(res.Datasets))
	}
	root, share, vol := res.Datasets[0], res.Datasets[1], res.Datasets[2]
	if root.Pool != "testpool" || root.Mounted == nil || !*root.Mounted || root.KeyStatus != nil {
		t.Errorf("unexpected root: %+v", root)
	}
	if share.Name != "testpool/nas/share 1" || *share.Mountpoint != "/testpool/nas/share 1" {
		t.Errorf("a name with a space must survive parsing: %+v", share)
	}
	if !share.Readonly || share.CompressRatio != 1.52 || *share.QuotaBytes != 1073741824 ||
		*share.KeyStatus != "available" || *share.ShareNFS != "rw=@192.168.10.0/24" || *share.Mounted {
		t.Errorf("unexpected share: %+v", share)
	}
	if vol.Type != "volume" || vol.Mountpoint != nil || vol.Mounted != nil || vol.RecordSizeBytes != nil ||
		vol.Origin == nil || *vol.Origin != "testpool/nas@base" {
		t.Errorf("unexpected volume: %+v", vol)
	}
}

func TestDatasetListRootAndAllPools(t *testing.T) {
	h, fake := harness(t, "testpool", "tank")
	fake.On("", "zfs", datasetArgs("testpool/nas")...)
	fake.On("", "zfs", datasetArgs("tank", "testpool")...) // pools are sorted
	h.Call("zfs.dataset.list", `{"root":"testpool/nas"}`, nil)
	h.Call("zfs.dataset.list", `{}`, nil)
	if n := len(fake.Calls()); n != 2 {
		t.Errorf("commands started = %d, want 2", n)
	}
}

func TestDatasetListDropsRowsOutsideDeclaredPools(t *testing.T) {
	h, fake := harness(t, "testpool")
	foreign := strings.Replace(datasetRows, "testpool/vol", "rpool/vol", 1)
	fake.On(foreign, "zfs", datasetArgs("testpool")...)
	var res datasetListResult
	h.Call("zfs.dataset.list", `{}`, &res)
	for _, d := range res.Datasets {
		if d.Pool != "testpool" {
			t.Errorf("dataset outside the declared pools reported: %s", d.Name)
		}
	}
}

func TestDatasetListNoPoolsStartsNothing(t *testing.T) {
	h, fake := harness(t)
	var res datasetListResult
	h.Call("zfs.dataset.list", `{}`, &res)
	if len(res.Datasets) != 0 || len(fake.Calls()) != 0 {
		t.Errorf("expected an empty result and no command, got %+v / %v", res, fake.Calls())
	}
}

func TestDatasetListMalformedOutput(t *testing.T) {
	h, fake := harness(t, "testpool")
	fake.On("testpool\tfilesystem\tnot-enough-columns\n", "zfs", datasetArgs("testpool")...)
	h.Fail("zfs.dataset.list", `{}`, apierr.ExecFailed)
}

func snapshotArgs(dataset string, recursive bool) []string {
	args := []string{"list", "-Hp", "-t", "snapshot", "-s", "createtxg", "-o", "name,used,referenced,creation,userrefs"}
	if recursive {
		args = append(args, "-r")
	} else {
		args = append(args, "-d", "1")
	}
	return append(args, dataset)
}

func TestSnapshotList(t *testing.T) {
	h, fake := harness(t, "testpool")
	fake.On("testpool/nas/share1@initial\t0\t98304\t1794593792\t0\n"+
		"testpool/nas/share1@auto-2026-11-13\t4096\t98304\t1794600000\t2\n",
		"zfs", snapshotArgs("testpool/nas/share1", false)...)

	var res snapshotListResult
	h.Call("zfs.snapshot.list", `{"dataset":"testpool/nas/share1"}`, &res)
	if len(res.Snapshots) != 2 {
		t.Fatalf("snapshots = %d, want 2", len(res.Snapshots))
	}
	s := res.Snapshots[1]
	if s.Dataset != "testpool/nas/share1" || s.Snapshot != "auto-2026-11-13" || s.UsedBytes != 4096 || s.Holds != 2 {
		t.Errorf("unexpected snapshot: %+v", s)
	}
}

func TestSnapshotListRecursiveAndEmpty(t *testing.T) {
	h, fake := harness(t, "testpool")
	fake.On("", "zfs", snapshotArgs("testpool", true)...)
	var res snapshotListResult
	h.Call("zfs.snapshot.list", `{"dataset":"testpool","recursive":true}`, &res)
	if res.Snapshots == nil || len(res.Snapshots) != 0 {
		t.Errorf("want an empty list, got %+v", res.Snapshots)
	}
}

func TestSnapshotListMissingDataset(t *testing.T) {
	h, fake := harness(t, "testpool")
	fake.OnExit(1, "cannot open 'testpool/gone': dataset does not exist\n", "zfs", snapshotArgs("testpool/gone", false)...)
	h.Fail("zfs.snapshot.list", `{"dataset":"testpool/gone"}`, apierr.NotFound)
}

func TestSnapshotListRequiresDataset(t *testing.T) {
	h, fake := harness(t, "testpool")
	h.Fail("zfs.snapshot.list", `{}`, apierr.InvalidParams)
	h.Fail("zfs.snapshot.list", `{"dataset":"testpool","extra":1}`, apierr.InvalidParams)
	h.Fail("zfs.snapshot.list", `{"dataset":["testpool"]}`, apierr.InvalidParams)
	if len(fake.Calls()) != 0 {
		t.Errorf("commands started on invalid input: %v", fake.Calls())
	}
}

// TestMaliciousNames feeds hostile names to every parameter that accepts a pool or dataset name. Each must be
// rejected, and no command may be started.
func TestMaliciousNames(t *testing.T) {
	cases := []struct{ op, param string }{
		{"zfs.pool.status", "pool"},
		{"zfs.dataset.list", "root"},
		{"zfs.snapshot.list", "dataset"},
	}
	for _, c := range cases {
		for _, name := range optest.MaliciousNames {
			h, fake := harness(t, "testpool")
			params := `{"` + c.param + `":` + optest.JSONString(name) + `}`
			h.Fail(c.op, params, apierr.InvalidParams, apierr.ForbiddenPool)
			if calls := fake.Calls(); len(calls) != 0 {
				t.Errorf("%s %s: started %v", c.op, params, calls)
			}
			entries := h.Audit.Entries()
			if len(entries) != 1 || entries[0].OK || entries[0].ErrorCode == "" {
				t.Errorf("%s %s: rejection not audited: %+v", c.op, params, entries)
			}
		}
	}
}

// TestNamesOutsideDeclaredPools uses syntactically valid names that belong to pools not declared as NAS.
func TestNamesOutsideDeclaredPools(t *testing.T) {
	for _, c := range []struct{ op, params string }{
		{"zfs.pool.status", `{"pool":"rpool"}`},
		{"zfs.pool.status", `{"pool":"testpool2"}`},
		{"zfs.pool.status", `{"pool":"Testpool"}`},
		{"zfs.dataset.list", `{"root":"rpool/data"}`},
		{"zfs.dataset.list", `{"root":"testpoolx/nas"}`},
		{"zfs.snapshot.list", `{"dataset":"rpool/ROOT/pve-1"}`},
		{"zfs.snapshot.list", `{"dataset":"datapool/media","recursive":true}`},
	} {
		h, fake := harness(t, "testpool")
		h.Fail(c.op, c.params, apierr.ForbiddenPool)
		if calls := fake.Calls(); len(calls) != 0 {
			t.Errorf("%s %s: started %v", c.op, c.params, calls)
		}
	}
}

// TestHandlersValidateWithoutSchema calls the handlers directly, bypassing the registry, to prove the Go
// validators hold on their own.
func TestHandlersValidateWithoutSchema(t *testing.T) {
	fake := sysexec.NewFake()
	d := Deps{Sys: sysexec.System{Exec: fake}, Pools: validate.NewPools("testpool")}
	for _, name := range optest.MaliciousNames {
		if name == "" {
			continue // an empty pool or root means "all declared pools"
		}
		js := optest.JSONString(name)
		if _, err := d.poolStatus(t.Context(), []byte(`{"pool":`+js+`}`)); err == nil {
			t.Errorf("poolStatus accepted %q", name)
		}
		if _, err := d.datasetList(t.Context(), []byte(`{"root":`+js+`}`)); err == nil {
			t.Errorf("datasetList accepted %q", name)
		}
	}
	for _, name := range optest.MaliciousNames {
		if _, err := d.snapshotList(t.Context(), []byte(`{"dataset":`+optest.JSONString(name)+`}`)); err == nil {
			t.Errorf("snapshotList accepted %q", name)
		}
	}
	if calls := fake.Calls(); len(calls) != 0 {
		t.Errorf("commands started: %v", calls)
	}
}

func lockArgs(names ...string) []string {
	return append([]string{"get", "-H", "-p", "-o", "name,value", "ananas:lock-until"}, names...)
}

func treeArgs(name string) []string {
	return []string{"list", "-H", "-o", "name,type", "-r", "-t", "filesystem,volume", name}
}
