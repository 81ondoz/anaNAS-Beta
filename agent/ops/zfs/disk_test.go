// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"bytes"
	iofs "io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

// A host installed on LVM (sda: pve-root on /) with a disk passed raw to VM 100 (sdb, named by by-id), a
// partition bound into container 101 (sdc1), an old exported pool "old" (sdd1), an imported pool "tank" (sde),
// an old ext4 disk without serial (sdf), and an empty disk (sdg).
const wipeLsblk = `{"blockdevices":[
 {"name":"sda","type":"disk","size":34359738368,"model":"QEMU HARDDISK","serial":"sys0","fstype":null,"label":null,"mountpoints":[null],"id-link":"scsi-sys",
  "children":[{"name":"sda1","type":"part","size":1048576,"fstype":null,"label":null,"mountpoints":[null]},
   {"name":"sda2","type":"part","size":1073741824,"fstype":"vfat","label":null,"mountpoints":["/boot/efi"]},
   {"name":"sda3","type":"part","size":33000000000,"fstype":"LVM2_member","label":null,"mountpoints":[null],
    "children":[{"name":"pve-root","type":"lvm","size":8000000000,"fstype":"ext4","label":null,"mountpoints":["/"]}]}]},
 {"name":"sdb","type":"disk","size":8589934592,"model":"QEMU HARDDISK","serial":"vm0","fstype":null,"label":null,"mountpoints":[null],"id-link":"scsi-passed"},
 {"name":"sdc","type":"disk","size":8589934592,"model":"QEMU HARDDISK","serial":"ct0","fstype":null,"label":null,"mountpoints":[null],"id-link":"scsi-ctbind",
  "children":[{"name":"sdc1","type":"part","size":8000000000,"fstype":"ext4","label":"data","mountpoints":[null]}]},
 {"name":"sdd","type":"disk","size":8589934592,"model":"QEMU HARDDISK","serial":"old0","fstype":null,"label":null,"mountpoints":[null],"id-link":"scsi-oldpool",
  "children":[{"name":"sdd1","type":"part","size":8000000000,"fstype":"zfs_member","label":"old","mountpoints":[null]},
   {"name":"sdd9","type":"part","size":8388608,"fstype":null,"label":null,"mountpoints":[null]}]},
 {"name":"sde","type":"disk","size":8589934592,"model":"QEMU HARDDISK","serial":"tank0","fstype":"zfs_member","label":"tank","mountpoints":[null],"id-link":"scsi-tank"},
 {"name":"sdf","type":"disk","size":8589934592,"model":null,"serial":null,"fstype":null,"label":null,"mountpoints":[null],"id-link":"scsi-oldext4",
  "children":[{"name":"sdf1","type":"part","size":8000000000,"fstype":"ext4","label":null,"mountpoints":[null]}]},
 {"name":"sdg","type":"disk","size":8589934592,"model":"QEMU HARDDISK","serial":"empty0","fstype":null,"label":null,"mountpoints":[null],"id-link":"scsi-empty"},
 {"name":"sdh","type":"disk","size":8589934592,"model":"QEMU HARDDISK","serial":"mnt0","fstype":"ext4","label":null,"mountpoints":["/mnt/backup"],"id-link":"scsi-mounted"},
 {"name":"sdi","type":"disk","size":8589934592,"model":"QEMU HARDDISK","serial":"md0","fstype":"linux_raid_member","label":null,"mountpoints":[null],"id-link":"scsi-raid"}
]}`

func wipeFiles(rootLine string) fstest.MapFS {
	return fstest.MapFS{
		"proc/self/mountinfo":              {Data: []byte("22 1 0:21 / /proc rw - proc proc rw\n" + rootLine + "\n")},
		"dev/disk/by-id/scsi-passed":       {Data: []byte("../../sdb"), Mode: 0o777 | iofs.ModeSymlink},
		"dev/disk/by-id/scsi-ctbind-part1": {Data: []byte("../../sdc1"), Mode: 0o777 | iofs.ModeSymlink},
		"etc/pve/qemu-server/100.conf":     {Data: []byte("boot: order=scsi0\nscsi0: local-lvm:vm-100-disk-0,size=32G\nscsi1: /dev/disk/by-id/scsi-passed,backup=0\n")},
		"etc/pve/lxc/101.conf":             {Data: []byte("mp0: /dev/disk/by-id/scsi-ctbind-part1,mp=/data\nrootfs: local-lvm:subvol-101-disk-0\n")},
		"etc/pve/qemu-server/README":       {Data: []byte("/dev/sdg is not a guest")},
		"etc/pve/lxc/102.conf":             {Data: []byte("lxc.mount.entry: /dev/mapper/pve-root mnt none bind\n")},
	}
}

func wipeHarness(t *testing.T, files fstest.MapFS) (*optest.Harness, *sysexec.Fake) {
	fake := sysexec.NewFake()
	fake.On(wipeLsblk, "lsblk", lsblkArgs...)
	fake.On("tank\n", "zpool", "list", "-H", "-o", "name")
	h := optest.New(t, Ops(Deps{Sys: sysexec.System{Exec: fake, Files: files}, Pools: validate.NewPools("tank")}))
	return h, fake
}

const lvmRoot = "25 1 252:1 / / rw,relatime - ext4 /dev/mapper/pve-root rw"

func TestDiskListShowsContentsGuestsAndBlockers(t *testing.T) {
	h, _ := wipeHarness(t, wipeFiles(lvmRoot))
	var res diskListResult
	h.Call("zfs.disk.list", `{}`, &res)
	got := map[string]diskInfo{}
	for _, d := range res.Disks {
		got[d.ID] = d
	}
	type want struct {
		free    bool
		reason  string
		blocker string
		guests  int
	}
	for id, w := range map[string]want{
		"scsi-sys":     {false, "system", "system", 1}, // container 102 binds /dev/mapper/pve-root
		"scsi-passed":  {false, "guest", "guest", 1},
		"scsi-ctbind":  {false, "guest", "guest", 1},
		"scsi-oldpool": {false, "partitioned", "", 0},
		"scsi-tank":    {false, "filesystem", "pool", 0},
		"scsi-oldext4": {false, "partitioned", "", 0},
		"scsi-empty":   {true, "", "", 0},
		"scsi-mounted": {false, "filesystem", "mounted", 0},
		"scsi-raid":    {false, "filesystem", "raid", 0},
	} {
		d, ok := got[id]
		if !ok {
			t.Fatalf("%s missing", id)
		}
		reason, blocker := "", ""
		if d.Reason != nil {
			reason = *d.Reason
		}
		if d.WipeBlocker != nil {
			blocker = *d.WipeBlocker
		}
		if d.Free != w.free || reason != w.reason || blocker != w.blocker || len(d.Guests) != w.guests {
			t.Errorf("%s: free %v reason %q blocker %q guests %v, want %+v", id, d.Free, reason, blocker, d.Guests, w)
		}
	}
	if g := got["scsi-passed"].Guests; len(g) != 1 || g[0] != 100 {
		t.Errorf("guests of the passed disk: %v", g)
	}
	old := got["scsi-oldpool"].Contents
	if len(old) != 2 || old[0].Dev != "/dev/sdd1" || *old[0].FSType != "zfs_member" || *old[0].Label != "old" {
		t.Errorf("contents of the old pool disk: %+v", old)
	}
	if c := got["scsi-empty"].Contents; len(c) != 0 {
		t.Errorf("an empty disk shows contents: %+v", c)
	}
}

func TestDiskListZFSRootIsTheSystem(t *testing.T) {
	// Proxmox installed on ZFS: rpool lives on sdd1 here, so that disk is the system, not an old pool.
	files := wipeFiles("25 1 0:23 / / rw,relatime - zfs rpool/ROOT/pve-1 rw,xattr,posixacl")
	files["proc/self/mountinfo"] = &fstest.MapFile{Data: []byte("25 1 0:23 / / rw,relatime - zfs rpool/ROOT/pve-1 rw\n")}
	fake := sysexec.NewFake()
	fake.On(strings.ReplaceAll(wipeLsblk, `"label":"old"`, `"label":"rpool"`), "lsblk", lsblkArgs...)
	fake.On("rpool\n", "zpool", "list", "-H", "-o", "name")
	h := optest.New(t, Ops(Deps{Sys: sysexec.System{Exec: fake, Files: files}, Pools: validate.NewPools("rpool/nas")}))
	var res diskListResult
	h.Call("zfs.disk.list", `{}`, &res)
	for _, d := range res.Disks {
		if d.ID == "scsi-oldpool" && (d.WipeBlocker == nil || *d.WipeBlocker != "system" || *d.Reason != "system") {
			t.Fatalf("the rpool disk: %+v", d)
		}
	}
	if rfs, ds := SystemRoot(files); rfs != "zfs" || ds != "rpool/ROOT/pve-1" {
		t.Fatalf("SystemRoot: %s %s", rfs, ds)
	}
	if rfs, _ := SystemRoot(wipeFiles(lvmRoot)); rfs != "lvm" {
		t.Fatalf("SystemRoot on LVM: %s", rfs)
	}
}

func TestDiskWipeClearsLabelsThenSignatures(t *testing.T) {
	h, fake := wipeHarness(t, wipeFiles(lvmRoot))
	for _, c := range []string{"labelclear -f /dev/sdd1"} {
		fake.On("", "zpool", strings.Fields(c)...)
	}
	for _, dev := range []string{"/dev/sdd1", "/dev/sdd9", "/dev/sdd", "/dev/sdf1", "/dev/sdf", "/dev/sdg"} {
		fake.On("", "wipefs", "-a", dev)
	}
	fake.On("", "udevadm", "settle", "--timeout=10")
	var res wipeResult
	h.Call("zfs.disk.wipe", `{"id":"scsi-oldpool","confirm":"old0"}`, &res)
	if strings.Join(res.Cleared, " ") != "/dev/sdd1 /dev/sdd9 /dev/sdd" {
		t.Fatalf("cleared %v", res.Cleared)
	}
	var writes []string
	for _, c := range fake.Calls() {
		if c.Name == "zpool" && c.Args[0] == "labelclear" || c.Name == "wipefs" {
			writes = append(writes, c.String())
		}
	}
	if strings.Join(writes, "; ") != "zpool labelclear -f /dev/sdd1; wipefs -a /dev/sdd1; wipefs -a /dev/sdd9; wipefs -a /dev/sdd" {
		t.Fatalf("commands: %v", writes)
	}
	// A disk without a serial is confirmed with its id.
	h.Call("zfs.disk.wipe", `{"id":"scsi-oldext4","confirm":"scsi-oldext4"}`, &res)
	h.Call("zfs.disk.wipe", `{"id":"scsi-empty","confirm":"empty0"}`, &res)
}

func TestDiskWipeRefusals(t *testing.T) {
	h, fake := wipeHarness(t, wipeFiles(lvmRoot))
	for _, c := range []struct {
		params, code, msg string
	}{
		{`{"id":"scsi-sys","confirm":"sys0"}`, apierr.DiskInUse, "(system)"},
		{`{"id":"scsi-passed","confirm":"vm0"}`, apierr.DiskInUse, "(guest)"},
		{`{"id":"scsi-ctbind","confirm":"ct0"}`, apierr.DiskInUse, "(guest)"},
		{`{"id":"scsi-tank","confirm":"tank0"}`, apierr.DiskInUse, "(pool)"},
		{`{"id":"scsi-mounted","confirm":"mnt0"}`, apierr.DiskInUse, "(mounted)"},
		{`{"id":"scsi-raid","confirm":"md0"}`, apierr.DiskInUse, "(raid)"},
		{`{"id":"scsi-empty","confirm":"EMPTY0"}`, apierr.InvalidParams, "serial"},
		{`{"id":"scsi-empty","confirm":"scsi-empty"}`, apierr.InvalidParams, "serial"},
		{`{"id":"scsi-oldext4","confirm":""}`, apierr.InvalidParams, ""},
		{`{"id":"scsi-oldpool-part1","confirm":"old0"}`, apierr.InvalidParams, "partition"},
		{`{"id":"scsi-nothere","confirm":"x"}`, apierr.NotFound, ""},
		{`{"id":"../../sda","confirm":"sys0"}`, apierr.InvalidParams, ""},
		{`{"id":"scsi-empty","confirm":"empty0","force":true}`, apierr.InvalidParams, ""},
	} {
		e := h.Fail("zfs.disk.wipe", c.params, c.code)
		if !strings.Contains(e.Message, c.msg) {
			t.Errorf("%s: %q, want %q", c.params, e.Message, c.msg)
		}
	}
	for _, name := range optest.MaliciousNames {
		h.Fail("zfs.disk.wipe", `{"id":`+optest.JSONString(name)+`,"confirm":"x"}`, apierr.InvalidParams, apierr.NotFound)
	}
	for _, c := range fake.Calls() {
		if c.Name == "wipefs" || c.Name == "zpool" && c.Args[0] == "labelclear" {
			t.Fatalf("a wipe ran: %s", c)
		}
	}
}

func TestStorageCheckRefusesOneDiskOnLVM(t *testing.T) {
	first := strings.SplitN(strings.TrimPrefix(wipeLsblk, `{"blockdevices":[`), "\n {\"name\":\"sdb\"", 2)[0]
	oneDisk := `{"blockdevices":[` + strings.TrimRight(first, ",\n") + `]}`
	fake := sysexec.NewFake()
	fake.On(oneDisk, "lsblk", lsblkArgs...)
	fake.On("tank\n", "zpool", "list", "-H", "-o", "name")
	var out bytes.Buffer
	if code := StorageCheck(t.Context(), sysexec.System{Exec: fake, Files: wipeFiles(lvmRoot)}, &out); code != 3 ||
		!strings.Contains(out.String(), "refusal=no_storage") || !strings.Contains(out.String(), "root_fs=lvm") {
		t.Fatalf("code %d:\n%s", code, out.String())
	}
	// The same single disk with Proxmox on ZFS: rpool/nas can hold the NAS.
	out.Reset()
	zfsRoot := fstest.MapFS{"proc/self/mountinfo": {Data: []byte("25 1 0:23 / / rw - zfs rpool/ROOT/pve-1 rw\n")}}
	if code := StorageCheck(t.Context(), sysexec.System{Exec: fake, Files: zfsRoot}, &out); code != 0 ||
		!strings.Contains(out.String(), "root_dataset=rpool/ROOT/pve-1") {
		t.Fatalf("code %d:\n%s", code, out.String())
	}
	// Extra disks, used or not, are storage.
	out.Reset()
	fake.On(wipeLsblk, "lsblk", lsblkArgs...)
	if code := StorageCheck(t.Context(), sysexec.System{Exec: fake, Files: wipeFiles(lvmRoot)}, &out); code != 0 ||
		!strings.Contains(out.String(), "free_disks=1\nwipeable_disks=2\n") {
		t.Fatalf("code %d:\n%s", code, out.String())
	}
}

func TestNASRootIsADatasetBesideTheSystem(t *testing.T) {
	p := validate.NewPools("rpool/nas", "tank")
	for name, ok := range map[string]bool{
		"rpool/nas": true, "rpool/nas/docs": true, "tank": true, "tank/a": true,
		"rpool": false, "rpool/ROOT": false, "rpool/ROOT/pve-1": false, "rpool/data": false, "rpool/nasty": false,
		"rpool/data/vm-100-disk-0": false, "other": false,
	} {
		if err := p.CheckDataset(name); (err == nil) != ok {
			t.Errorf("CheckDataset(%s) = %v", name, err)
		}
	}
	if p.CheckPool("rpool") != nil || p.CheckWholePool("rpool") == nil || p.CheckWholePool("tank") != nil {
		t.Errorf("pool checks of a dataset root")
	}
	if strings.Join(p.Names(), ",") != "rpool,tank" || strings.Join(p.Roots(), ",") != "rpool/nas,tank" {
		t.Errorf("names %v roots %v", p.Names(), p.Roots())
	}
	// The disks of rpool are not anaNAS's: no attach or replace.
	h, _ := harness(t, "rpool/nas")
	h.Fail("zfs.pool.attach", `{"pool":"rpool","device":"sda3","disk":"scsi-free1"}`, apierr.ForbiddenPool)
	h.Fail("zfs.dataset.create", `{"name":"rpool/ROOT/x"}`, apierr.ForbiddenPool)
	h.Fail("zfs.dataset.destroy", `{"name":"rpool/nas","confirm_name":"rpool/nas"}`, apierr.InvalidParams)
	h.Fail("zfs.dataset.list", `{"root":"rpool"}`, apierr.ForbiddenPool)
}

func TestShareRootsRefuseANASRootAndItsBackupArea(t *testing.T) {
	fake := sysexec.NewFake()
	p := validate.NewPools("rpool/nas")
	sys := sysexec.System{Exec: fake, Files: fstest.MapFS{}}
	for _, ds := range []string{"rpool/nas", "rpool/nas/backup", "rpool/nas/backup/ios/x", "rpool/data", "rpool"} {
		if _, err := ShareRoots(t.Context(), sys, p, []string{ds}); err == nil {
			t.Errorf("%s was accepted as a share", ds)
		}
	}
	if len(fake.Calls()) != 0 {
		t.Fatalf("commands ran: %v", fake.Calls())
	}
}

// a disk holding a pool a Proxmox storage names (not imported), a file system the host's
// fstab or a mount unit names (a "dir" storage not mounted now), a stacked child (multipath, dm, bcache, loop),
// or a device a guest names through by-label or /dev/mapper is never wiped.
func TestDiskWipeRefusesStoragesStackedDevicesAndEveryGuestLink(t *testing.T) {
	lsblk := `{"blockdevices":[
 {"name":"sdd","type":"disk","size":8589934592,"serial":"old0","id-link":"scsi-oldpool",
  "children":[{"name":"sdd1","type":"part","fstype":"zfs_member","label":"vmstore"}]},
 {"name":"sdf","type":"disk","size":8589934592,"serial":"dir0","id-link":"scsi-dir",
  "children":[{"name":"sdf1","type":"part","fstype":"ext4","uuid":"1111-2222"}]},
 {"name":"sdj","type":"disk","size":8589934592,"serial":"unit0","id-link":"scsi-unit","fstype":"xfs","label":"bulk"},
 {"name":"sdk","type":"disk","size":8589934592,"serial":"mp0","id-link":"scsi-mpath",
  "children":[{"name":"mpatha","type":"mpath"}]},
 {"name":"sdl","type":"disk","size":8589934592,"serial":"bc0","id-link":"scsi-bcache",
  "children":[{"name":"bcache0","type":"disk"}]},
 {"name":"sdm","type":"disk","size":8589934592,"serial":"lab0","id-link":"scsi-labelled",
  "children":[{"name":"sdm1","type":"part","fstype":"ext4","label":"photos"}]},
 {"name":"sdn","type":"disk","size":8589934592,"serial":"dm0","id-link":"scsi-dm",
  "children":[{"name":"sdn1","type":"part","children":[{"name":"secret","type":"crypt"}]}]},
 {"name":"sdg","type":"disk","size":8589934592,"serial":"empty0","id-link":"scsi-empty",
  "children":[{"name":"sdg1","type":"part","fstype":"zfs_member","label":"exported"}]}
]}`
	files := wipeFiles(lvmRoot)
	files["etc/pve/storage.cfg"] = &fstest.MapFile{Data: []byte("dir: local\n\tpath /var/lib/vz\n\nzfspool: vmstore\n\tpool vmstore/guests\n\tcontent images,rootdir\n")}
	files["etc/fstab"] = &fstest.MapFile{Data: []byte("# comment UUID=9999\nUUID=1111-2222 /mnt/dir ext4 defaults,nofail 0 2\n")}
	files["etc/systemd/system/mnt-bulk.mount"] = &fstest.MapFile{Data: []byte("[Mount]\nWhat=/dev/disk/by-label/bulk\nWhere=/mnt/bulk\n")}
	files["dev/disk/by-label/bulk"] = &fstest.MapFile{Data: []byte("../../sdj"), Mode: 0o777 | iofs.ModeSymlink}
	files["dev/disk/by-label/photos"] = &fstest.MapFile{Data: []byte("../../sdm1"), Mode: 0o777 | iofs.ModeSymlink}
	files["etc/pve/qemu-server/103.conf"] = &fstest.MapFile{Data: []byte("scsi1: /dev/disk/by-label/photos\nscsi2: /dev/mapper/secret\n")}
	fake := sysexec.NewFake()
	fake.On(lsblk, "lsblk", lsblkArgs...)
	fake.On("tank\n", "zpool", "list", "-H", "-o", "name")
	h := optest.New(t, Ops(Deps{Sys: sysexec.System{Exec: fake, Files: files}, Pools: validate.NewPools("tank")}))
	for id, want := range map[string]string{
		"scsi-oldpool": "(guest)", "scsi-dir": "(mounted)", "scsi-unit": "(mounted)", "scsi-mpath": "(raid)",
		"scsi-bcache": "(raid)", "scsi-labelled": "(guest)", "scsi-dm": "(guest)",
	} {
		serial := map[string]string{"scsi-oldpool": "old0", "scsi-dir": "dir0", "scsi-unit": "unit0", "scsi-mpath": "mp0",
			"scsi-bcache": "bc0", "scsi-labelled": "lab0", "scsi-dm": "dm0"}[id]
		e := h.Fail("zfs.disk.wipe", `{"id":"`+id+`","confirm":"`+serial+`"}`, apierr.DiskInUse)
		if !strings.Contains(e.Message, want) {
			t.Errorf("%s: %q, want %q", id, e.Message, want)
		}
	}
	for _, c := range fake.Calls() {
		if c.Name == "wipefs" || c.Name == "zpool" && c.Args[0] == "labelclear" {
			t.Fatalf("a wipe ran: %s", c)
		}
	}
	// An exported pool no storage names is still wipeable (the used disks of a new installation).
	fake.On("", "zpool", "labelclear", "-f", "/dev/sdg1")
	fake.On("", "wipefs", "-a", "/dev/sdg1")
	fake.On("", "wipefs", "-a", "/dev/sdg")
	fake.On("", "udevadm", "settle", "--timeout=10")
	h.Call("zfs.disk.wipe", `{"id":"scsi-empty","confirm":"empty0"}`, nil)
}
