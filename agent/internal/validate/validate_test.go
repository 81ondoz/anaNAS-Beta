// SPDX-License-Identifier: AGPL-3.0-only

package validate

import (
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
)

func code(err error) string {
	var e *apierr.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestValidNames(t *testing.T) {
	pools := NewPools("testpool", "datapool", "Tank-2")
	for _, name := range []string{"testpool", "datapool", "Tank-2"} {
		if err := pools.CheckPool(name); err != nil {
			t.Errorf("CheckPool(%q) = %v", name, err)
		}
	}
	for _, name := range []string{"testpool", "testpool/nas", "testpool/nas/share1", "datapool/media",
		"testpool/a.b:c-d_e", "testpool/2026", "Tank-2/" + strings.Repeat("x", 200)} {
		if err := pools.CheckDataset(name); err != nil {
			t.Errorf("CheckDataset(%q) = %v", name, err)
		}
	}
}

func TestMaliciousNamesAreInvalid(t *testing.T) {
	pools := NewPools("testpool")
	for _, name := range optest.MaliciousNames {
		if err := pools.CheckDataset(name); code(err) != apierr.InvalidParams {
			t.Errorf("CheckDataset(%q) = %v, want invalid_params", name, err)
		}
		if err := pools.CheckPool(name); code(err) != apierr.InvalidParams {
			t.Errorf("CheckPool(%q) = %v, want invalid_params", name, err)
		}
	}
	long := "testpool/" + strings.Repeat("a", MaxNameLen)
	if err := pools.CheckDataset(long); code(err) != apierr.InvalidParams {
		t.Errorf("over-long name accepted: %v", err)
	}
	if err := pools.CheckPool("testpool/nas"); code(err) != apierr.InvalidParams {
		t.Errorf("a dataset passed as a pool: %v", err)
	}
}

func TestUndeclaredPoolsAreForbidden(t *testing.T) {
	pools := NewPools("testpool")
	for _, name := range []string{"rpool", "testpool2", "testpoo", "TESTPOOL", "datapool"} {
		if err := pools.CheckPool(name); code(err) != apierr.ForbiddenPool {
			t.Errorf("CheckPool(%q) = %v, want forbidden_pool", name, err)
		}
		if err := pools.CheckDataset(name + "/data"); code(err) != apierr.ForbiddenPool {
			t.Errorf("CheckDataset(%q) = %v, want forbidden_pool", name+"/data", err)
		}
	}
	if err := NewPools().CheckPool("testpool"); code(err) != apierr.ForbiddenPool {
		t.Errorf("with no declared pool everything must be forbidden: %v", err)
	}
}

// The schema patterns in agent/proto are written by hand; this keeps them equal to the Go validators.
func TestPatternsMatchTheContract(t *testing.T) {
	poolSchema := regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]*$`)
	datasetSchema := regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]*(/[A-Za-z0-9][A-Za-z0-9_.:-]*)*$`)
	names := append([]string{"testpool", "testpool/nas", "a/b/c", "a/1", "a/.b", "1a", "a/b@c", "a//b", "a/"}, optest.MaliciousNames...)
	for _, name := range names {
		if len(name) > MaxNameLen {
			continue
		}
		_, err := DatasetName(name)
		if (err == nil) != datasetSchema.MatchString(name) {
			t.Errorf("dataset %q: validator %v, schema pattern %v", name, err == nil, datasetSchema.MatchString(name))
		}
		if (PoolName(name) == nil) != poolSchema.MatchString(name) {
			t.Errorf("pool %q: validator and schema pattern disagree", name)
		}
	}
}

func TestDiskIDAndVdevName(t *testing.T) {
	for _, ok := range []string{"scsi-0QEMU_QEMU_HARDDISK_drive-scsi1", "ata-WDC_WD40+x.1:2", "a", "nvme-eui.0025"} {
		if err := DiskID(ok); err != nil {
			t.Errorf("DiskID(%q) = %v", ok, err)
		}
	}
	bad := append([]string{"scsi-x-part1", "ata-disk-part12", "-x", ".x", "a b", "a/b", "/dev/sda", "a\x00", strings.Repeat("a", 201)},
		optest.MaliciousNames...)
	for _, id := range bad {
		if code(DiskID(id)) != apierr.InvalidParams {
			t.Errorf("DiskID(%q) accepted", id)
		}
	}
	if err := VdevName("scsi-x-part1"); err != nil {
		t.Errorf("a vdev name may end in -part1 (ZFS names partitions that way): %v", err)
	}
	if code(VdevName("-r")) != apierr.InvalidParams || code(VdevName("")) != apierr.InvalidParams {
		t.Error("VdevName accepted a bad name")
	}
}

func TestPoolsAddAndConcurrency(t *testing.T) {
	p := NewPools("b", "a")
	if err := p.CheckDataset("new/x"); code(err) != apierr.ForbiddenPool {
		t.Fatalf("before Add: %v", err)
	}
	p.Add("new")
	if err := p.CheckDataset("new/x"); err != nil {
		t.Fatalf("after Add: %v", err)
	}
	if got := strings.Join(p.Names(), ","); got != "a,b,new" {
		t.Errorf("Names = %s", got)
	}
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); p.Add("c") }()
		go func() { defer wg.Done(); _ = p.Has("c"); _ = p.Names() }()
	}
	wg.Wait()
}

func TestSnapshotName(t *testing.T) {
	ds, snap, err := SnapshotName("pool/a/b@auto-2026.11:15_1")
	if err != nil || ds != "pool/a/b" || snap != "auto-2026.11:15_1" {
		t.Fatalf("got %q %q %v", ds, snap, err)
	}
	if _, _, err := SnapshotName("pool@s"); err != nil {
		t.Errorf("a pool root snapshot is valid: %v", err)
	}
	if _, _, err := SnapshotName("pool/a@" + strings.Repeat("x", 100)); err != nil {
		t.Errorf("100 characters are allowed: %v", err)
	}
	if _, _, err := SnapshotName("pool/a@" + strings.Repeat("x", 101)); code(err) != apierr.InvalidParams {
		t.Errorf("101 characters accepted: %v", err)
	}
	for _, bad := range optest.MaliciousSnapshots {
		if _, _, err := SnapshotName(bad); code(err) != apierr.InvalidParams {
			t.Errorf("SnapshotName accepted %q: %v", bad, err)
		}
	}
}

func TestCheckSnapshot(t *testing.T) {
	p := NewPools("pool")
	ds, snap, err := p.CheckSnapshot("pool/a@s")
	if err != nil || ds != "pool/a" || snap != "s" {
		t.Fatalf("got %q %q %v", ds, snap, err)
	}
	if _, _, err := p.CheckSnapshot("rpool/a@s"); code(err) != apierr.ForbiddenPool {
		t.Errorf("undeclared pool: %v", err)
	}
	if _, _, err := p.CheckSnapshot("pool/a@b@c"); code(err) != apierr.InvalidParams {
		t.Errorf("two @: %v", err)
	}
}

func TestSnapshotNameWholeNameLimit(t *testing.T) {
	at := func(n int) string { return "pool/" + strings.Repeat("a", n) + "@" + strings.Repeat("x", 100) }
	if full := at(149); len(full) != MaxNameLen {
		t.Fatalf("test setup: %d", len(full))
	} else if _, _, err := SnapshotName(full); err != nil {
		t.Errorf("255 bytes refused: %v", err)
	}
	if _, _, err := SnapshotName(at(150)); code(err) != apierr.InvalidParams {
		t.Errorf("256 bytes accepted: %v", err)
	}
}
