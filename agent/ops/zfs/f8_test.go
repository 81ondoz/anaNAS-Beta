// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

const zpoolEvents = `Nov 19 2026 10:00:00.000000000 sysevent.fs.zfs.history_event
        class = "sysevent.fs.zfs.history_event"
        pool = "testpool"
        eid = 0x1
Nov 19 2026 10:01:00.000000000 resource.fs.zfs.statechange
        version = 0x0
        class = "resource.fs.zfs.statechange"
        pool = "testpool"
        vdev_state = "REMOVED" (0x3)
        vdev_path = "/dev/disk/by-id/scsi-free1-part1"
        vdev_laststate = "ONLINE" (0x7)
        time = 0x6915a2ac 0x0
        eid = 0x2
Nov 19 2026 10:02:00.000000000 ereport.fs.zfs.io
        class = "ereport.fs.zfs.io"
        pool = "rpool"
        eid = 0x3
Nov 19 2026 10:03:00.000000000 sysevent.fs.zfs.scrub_finish
        class = "sysevent.fs.zfs.scrub_finish"
        pool = "testpool"
        eid = 0x4
`

func TestPoolEventsKeepsTheNASPoolsAndSkipsNoise(t *testing.T) {
	h, fake := harness(t, "testpool")
	fake.On(zpoolEvents, "zpool", "events", "-H", "-v")
	var res struct {
		Events  []PoolEvent
		LastEID uint64 `json:"last_eid"`
	}
	h.Call("zfs.pool.events", `{}`, &res)
	if len(res.Events) != 2 || res.LastEID != 4 {
		t.Fatalf("events: %+v", res)
	}
	e := res.Events[0]
	if e.Class != "resource.fs.zfs.statechange" || e.VdevState != "REMOVED" || e.VdevLastState != "ONLINE" ||
		e.VdevPath != "/dev/disk/by-id/scsi-free1-part1" || e.EID != 2 || e.Time.Unix() != 0x6915a2ac {
		t.Fatalf("statechange: %+v", e)
	}
	h.Call("zfs.pool.events", `{"after":2}`, &res)
	if len(res.Events) != 1 || res.Events[0].Class != "sysevent.fs.zfs.scrub_finish" {
		t.Fatalf("after 2: %+v", res)
	}
	h.Fail("zfs.pool.events", `{"after":-1}`, apierr.InvalidParams)
	h.Fail("zfs.pool.events", `{"pool":"testpool"}`, apierr.InvalidParams)
}

func TestParseEventsSurvivesHostileText(t *testing.T) {
	in := "x\n        pool = \"testpool\x1b[31m\"\n        eid = 0xzz\n\tclass = \"" + strings.Repeat("a", 1000) + "\"\n"
	ev, last := ParseEvents([]byte(in), []string{"testpool"})
	if len(ev) != 0 || last != 0 { // the pool name with an escape is not the NAS pool
		t.Fatalf("hostile: %+v %d", ev, last)
	}
	ev, _ = ParseEvents([]byte("x\n  pool = \"testpool\"\n  class = \""+strings.Repeat("a", 1000)+"\"\n"), []string{"testpool"})
	if len(ev) != 1 || len(ev[0].Class) > 256 {
		t.Fatalf("long class: %d", len(ev[0].Class))
	}
}

const smartATA = `{"smart_status":{"passed":true},"temperature":{"current":36},"power_on_time":{"hours":12000},
"ata_smart_attributes":{"table":[{"id":5,"raw":{"value":8}},{"id":197,"raw":{"value":2}},{"id":198,"raw":{"value":0}},{"id":199,"raw":{"value":4294967297}}]},
"ata_smart_data":{"self_test":{"status":{"value":249,"remaining_percent":90}}},
"ata_smart_self_test_log":{"standard":{"table":[{"type":{"string":"Short offline"},"status":{"string":"Completed without error","passed":true},"lifetime_hours":11990}]}}}`

const smartNVMe = `{"smart_status":{"passed":false},"temperature":{"current":44},
"nvme_smart_health_information_log":{"critical_warning":4,"available_spare":9,"percentage_used":97,"media_errors":3},
"nvme_self_test_log":{"current_self_test_operation":{"value":0},"table":[{"self_test_code":{"string":"Short"},"self_test_result":{"value":7,"string":"Completed: failed segment"},"power_on_hours":100}]}}`

func smartHarness(t *testing.T) (*optest.Harness, *sysexec.Fake, *sysexec.MemWriter) {
	fake := sysexec.NewFake()
	fake.On(fixture(t, "lsblk.json"), "lsblk", lsblkArgs...)
	w := &sysexec.MemWriter{}
	files := fstest.MapFS{
		"sys/block/sdb/queue/rotational": {Data: []byte("1\n")},
		"sys/block/sdc/queue/rotational": {Data: []byte("0\n")},
	}
	h := optest.New(t, Ops(Deps{Sys: sysexec.System{Exec: fake, Files: files, Write: w}, Pools: validate.NewPools("testpool")}))
	return h, fake, w
}

func TestDiskSmartReadsATAAndNVMe(t *testing.T) {
	h, fake, _ := smartHarness(t)
	// Bit 6 of the exit status (error log entries) still comes with a full answer.
	fake.OnResult(sysexec.Result{Stdout: []byte(smartATA)}, &sysexec.ExitError{Name: "smartctl", ExitCode: 64}, "smartctl", "-j", "-a", "/dev/disk/by-id/scsi-free1")
	var s Smart
	h.Call("zfs.disk.smart", `{"disk":"scsi-free1"}`, &s)
	if !*s.Passed || *s.TemperatureC != 36 || *s.Reallocated != 8 || *s.Pending != 2 || *s.CRCErrors != 1 || !s.SelfTest.Running ||
		*s.SelfTest.RemainingPercent != 90 || !*s.SelfTest.LastPassed {
		t.Fatalf("ata: %+v", s)
	}
	fake.On(smartNVMe, "smartctl", "-j", "-a", "/dev/disk/by-id/scsi-free2")
	h.Call("zfs.disk.smart", `{"disk":"scsi-free2"}`, &s)
	if *s.Passed || *s.PercentUsed != 97 || *s.MediaErrors != 3 || *s.SelfTest.LastPassed || s.SelfTest.Running {
		t.Fatalf("nvme: %+v", s)
	}
	// Bits 0 and 1: smartctl could not read the disk.
	fake.OnExit(2, "open failed", "smartctl", "-j", "-a", "/dev/disk/by-id/scsi-free3")
	h.Fail("zfs.disk.smart", `{"disk":"scsi-free3"}`, apierr.ExecFailed)
	// Only listed whole disks, by their by-id name.
	h.Fail("zfs.disk.smart", `{"disk":"scsi-unknown"}`, apierr.NotFound)
	for _, bad := range []string{`{"disk":"../sda"}`, `{"disk":"/dev/sda"}`, `{"disk":"sda; reboot"}`, `{"disk":"-a"}`, `{}`} {
		h.Fail("zfs.disk.smart", bad, apierr.InvalidParams)
	}
}

func TestDiskSmartTestStartsOnlyKnownTests(t *testing.T) {
	h, fake, _ := smartHarness(t)
	fake.On("", "smartctl", "-t", "short", "/dev/disk/by-id/scsi-free1")
	h.Call("zfs.disk.smart.test", `{"disk":"scsi-free1","type":"short"}`, nil)
	fake.OnExit(4, "Can't start self-test without aborting current test", "smartctl", "-t", "long", "/dev/disk/by-id/scsi-free1")
	h.Fail("zfs.disk.smart.test", `{"disk":"scsi-free1","type":"long"}`, apierr.Busy)
	h.Fail("zfs.disk.smart.test", `{"disk":"scsi-free1","type":"offline"}`, apierr.InvalidParams)
	h.Fail("zfs.disk.smart.test", `{"disk":"scsi-free1","type":"short","abort":true}`, apierr.InvalidParams)
}

func TestSpindownRendersARuleAndRefusesSSDs(t *testing.T) {
	if HdparmS(0) != 0 || HdparmS(10) != 120 || HdparmS(20) != 240 || HdparmS(21) != 241 || HdparmS(60) != 242 || HdparmS(330) != 251 {
		t.Fatal("hdparm -S values")
	}
	h, fake, w := smartHarness(t)
	fake.On("", "udevadm", "control", "--reload")
	fake.On("", "hdparm", "-S", "242", "/dev/disk/by-id/scsi-free1")
	var res struct{ Changed []string }
	h.Call("zfs.disk.spindown.apply", `{"disks":[{"disk":"scsi-free1","minutes":60}],"check":true}`, &res)
	if len(res.Changed) != 1 || len(w.Files) != 0 {
		t.Fatalf("check wrote: %+v %v", res, w.Files)
	}
	h.Call("zfs.disk.spindown.apply", `{"disks":[{"disk":"scsi-free1","minutes":60}]}`, &res)
	rule := w.Files[sysexec.SpindownRules]
	if !strings.HasPrefix(rule, SpindownHeader) || !strings.Contains(rule, `ENV{DEVLINKS}=="*/dev/disk/by-id/scsi-free1|*/dev/disk/by-id/scsi-free1 *"`) ||
		!strings.Contains(rule, `RUN+="/usr/sbin/hdparm -S 242 $devnode"`) {
		t.Fatalf("rule: %s", rule)
	}
	h.Fail("zfs.disk.spindown.apply", `{"disks":[{"disk":"scsi-free2","minutes":10}]}`, apierr.InvalidParams) // not rotational
	h.Fail("zfs.disk.spindown.apply", `{"disks":[{"disk":"scsi-free1","minutes":10},{"disk":"scsi-free1","minutes":20}]}`, apierr.InvalidParams)
	h.Fail("zfs.disk.spindown.apply", `{"disks":[{"disk":"scsi-free1","minutes":331}]}`, apierr.InvalidParams)
	h.Fail("zfs.disk.spindown.apply", `{"disks":[{"disk":"scsi-free1\" RUN+=\"/bin/sh","minutes":10}]}`, apierr.InvalidParams)
	h.Fail("zfs.disk.spindown.apply", `{"disks":[{"disk":"scsi-nope","minutes":10}]}`, apierr.NotFound)
}
