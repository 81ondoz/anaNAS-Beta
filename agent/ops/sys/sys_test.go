// SPDX-License-Identifier: AGPL-3.0-only

package sys

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

func file(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }

func baseFS() fstest.MapFS {
	return fstest.MapFS{
		"proc/sys/kernel/hostname":  file("ananas-test\n"),
		"proc/sys/kernel/osrelease": file("6.12.116+deb13-cloud-amd64\n"),
		"etc/os-release":            file("PRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\nNAME=\"Debian GNU/Linux\"\nVERSION_ID=\"13\"\n"),
		"proc/uptime":               file("14.10 21.38\n"),
		"proc/cpuinfo":              file("processor\t: 0\nmodel name\t: Intel(R) Core(TM) i5-14500\n\nprocessor\t: 1\nmodel name\t: Intel(R) Core(TM) i5-14500\n"),
		"proc/meminfo":              file("MemTotal:        3052912 kB\nMemAvailable:    2000000 kB\nSwapTotal:             0 kB\nSwapFree:              0 kB\nHugePages_Total:       0\n"),
		"sys/module/zfs/version":    file("2.3.9-0+deb13u1\n"),
		"proc/loadavg":              file("0.50 0.25 0.10 2/154 1112\n"),
		"proc/stat":                 file("cpu  100 0 100 700 100 0 0 0 0 0\ncpu0 50 0 50 350 50 0 0 0 0 0\n"),
		"proc/net/dev": file("Inter-|   Receive                                                |  Transmit\n" +
			" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n" +
			"    lo:    6480      80    0    0    0     0          0         0     6480      80    0    0    0     0       0          0\n" +
			"  eth0:    1000      10    0    0    0     0          0         0     2000      20    0    0    0     0       0          0\n"),
		"proc/spl/kstat/zfs/arcstats":             file("19 1 0x01 148 40256 3277019230 14040534915\nname                            type data\nhits                            4    6921\nsize                            4    123456\n"),
		"proc/spl/kstat/zfs/testpool/objset-0x36": file(objset(10, 1000, 20, 2000)),
		"proc/spl/kstat/zfs/testpool/objset-0x50": file(objset(1, 100, 2, 200)),
		"proc/spl/kstat/zfs/other/objset-0x1":     file(objset(9, 9, 9, 9)),
	}
}

func objset(writes, nwritten, reads, nread int) string {
	b, _ := json.Marshal([]int{writes, nwritten, reads, nread})
	_ = b
	return "111 1 0x01 27 7600 3592320575 14008992275\nname                            type data\n" +
		"dataset_name                    7    testpool\n" +
		"writes                          4    " + itoa(writes) + "\n" +
		"nwritten                        4    " + itoa(nwritten) + "\n" +
		"reads                           4    " + itoa(reads) + "\n" +
		"nread                           4    " + itoa(nread) + "\n"
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func deps(files fstest.MapFS, fake *sysexec.Fake) Deps {
	return Deps{
		Sys:          sysexec.System{Exec: fake, Files: files},
		Pools:        validate.NewPools("testpool"),
		AgentVersion: "1.2.3",
	}
}

func TestInfoOnPlainDebian(t *testing.T) {
	fake := sysexec.NewFake().OnMissing("pveversion")
	h := optest.New(t, Ops(deps(baseFS(), fake)))

	var res infoResult
	h.Call("sys.info", `{}`, &res)
	if res.Hostname != "ananas-test" || res.Kernel != "6.12.116+deb13-cloud-amd64" ||
		res.OS.Name != "Debian GNU/Linux" || res.OS.Version != "13" || res.UptimeSeconds != 14 {
		t.Errorf("unexpected result: %+v", res)
	}
	if res.CPU.LogicalCPUs != 2 || res.CPU.Model != "Intel(R) Core(TM) i5-14500" || res.MemoryTotalBytes != 3052912*1024 {
		t.Errorf("unexpected hardware: %+v", res)
	}
	if res.ZFSVersion == nil || *res.ZFSVersion != "2.3.9-0+deb13u1" || res.PVEVersion != nil {
		t.Errorf("unexpected versions: zfs=%v pve=%v", res.ZFSVersion, res.PVEVersion)
	}
	if res.AgentVersion != "1.2.3" || len(res.NASPools) != 1 || res.NASPools[0] != "testpool" {
		t.Errorf("unexpected agent data: %+v", res)
	}
}

func TestInfoOnProxmox(t *testing.T) {
	fake := sysexec.NewFake().On("pve-manager/9.2.10/0123abcd (running kernel: 7.0.14-11-pve)\n", "pveversion")
	files := baseFS()
	delete(files, "sys/module/zfs/version")
	h := optest.New(t, Ops(deps(files, fake)))

	var res infoResult
	h.Call("sys.info", `{}`, &res)
	if res.PVEVersion == nil || *res.PVEVersion != "9.2.10" {
		t.Errorf("pve_version = %v", res.PVEVersion)
	}
	if res.ZFSVersion != nil {
		t.Errorf("zfs_version = %v, want null without the module", *res.ZFSVersion)
	}
}

func TestInfoRejectsParameters(t *testing.T) {
	fake := sysexec.NewFake()
	h := optest.New(t, Ops(deps(baseFS(), fake)))
	h.Fail("sys.info", `{"cmd":"id"}`, apierr.InvalidParams)
	if len(fake.Calls()) != 0 {
		t.Errorf("commands started: %v", fake.Calls())
	}
}

const showAll = "Id=smbd.service\nLoadState=loaded\nActiveState=active\nSubState=running\nUnitFileState=enabled\n\n" +
	"Id=nmbd.service\nLoadState=loaded\nActiveState=inactive\nSubState=dead\nUnitFileState=disabled\n\n" +
	"Id=nfs-server.service\nLoadState=loaded\nActiveState=active\nSubState=exited\nUnitFileState=enabled\n\n" +
	"Id=wsdd2.service\nLoadState=not-found\nActiveState=inactive\nSubState=dead\nUnitFileState=\n\n" +
	"Id=avahi-daemon.service\nLoadState=not-found\nActiveState=inactive\nSubState=dead\nUnitFileState=\n\n" +
	"Id=nut-monitor.service\nLoadState=not-found\nActiveState=inactive\nSubState=dead\nUnitFileState=\n\n" +
	"Id=usbmuxd.service\nLoadState=not-found\nActiveState=inactive\nSubState=dead\nUnitFileState=\n"

func showArgs(units ...string) []string {
	return append([]string{"show", "--property=Id,LoadState,ActiveState,SubState,UnitFileState", "--"}, units...)
}

func TestServicesStatusAll(t *testing.T) {
	fake := sysexec.NewFake().On(showAll, "systemctl", showArgs("smbd.service", "nmbd.service",
		"nfs-server.service", "wsdd2.service", "avahi-daemon.service", "nut-monitor.service", "usbmuxd.service")...)
	h := optest.New(t, Ops(deps(baseFS(), fake)))

	var res servicesResult
	h.Call("sys.services.status", `{}`, &res)
	if len(res.Services) != 7 {
		t.Fatalf("services = %d, want 7", len(res.Services))
	}
	smbd, wsdd := res.Services[0], res.Services[3]
	if smbd.Name != "smbd" || !smbd.Installed || smbd.ActiveState != "active" || smbd.UnitFileState != "enabled" {
		t.Errorf("unexpected smbd: %+v", smbd)
	}
	if wsdd.Name != "wsdd2" || wsdd.Installed || wsdd.LoadState != "not-found" {
		t.Errorf("unexpected wsdd2: %+v", wsdd)
	}
}

func TestServicesStatusSubset(t *testing.T) {
	fake := sysexec.NewFake().On("Id=nfs-server.service\nLoadState=loaded\nActiveState=failed\nSubState=failed\nUnitFileState=enabled\n",
		"systemctl", showArgs("nfs-server.service")...)
	h := optest.New(t, Ops(deps(baseFS(), fake)))
	var res servicesResult
	h.Call("sys.services.status", `{"services":["nfs-server"]}`, &res)
	if len(res.Services) != 1 || res.Services[0].ActiveState != "failed" {
		t.Errorf("unexpected result: %+v", res)
	}
}

// Only the services of the enum can be queried: the agent must never pass a caller-supplied unit name on.
func TestServicesStatusRejectsOtherUnits(t *testing.T) {
	for _, name := range []string{"ssh", "sshd.service", "pveproxy", "smbd.service", "smbd; reboot", "$(reboot)",
		"../../etc/shadow", "--no-pager", "-H root@evil", "*", ""} {
		fake := sysexec.NewFake()
		h := optest.New(t, Ops(deps(baseFS(), fake)))
		h.Fail("sys.services.status", `{"services":[`+optest.JSONString(name)+`]}`, apierr.InvalidParams)
		// Directly, without the schema in front.
		if _, err := deps(baseFS(), fake).servicesStatus(t.Context(), []byte(`{"services":[`+optest.JSONString(name)+`]}`)); err == nil {
			t.Errorf("handler accepted %q", name)
		}
		if len(fake.Calls()) != 0 {
			t.Errorf("%q: commands started: %v", name, fake.Calls())
		}
	}
}

func TestServicesStatusSystemctlFails(t *testing.T) {
	fake := sysexec.NewFake().OnExit(1, "Failed to connect to bus\n", "systemctl", showArgs("smbd.service")...)
	h := optest.New(t, Ops(deps(baseFS(), fake)))
	h.Fail("sys.services.status", `{"services":["smbd"]}`, apierr.ExecFailed)
}

func TestMetricsStream(t *testing.T) {
	files := baseFS()
	now := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	d := deps(files, sysexec.NewFake())
	d.Now = func() time.Time { return now }
	var slept []time.Duration
	d.Sleep = func(_ context.Context, dur time.Duration) error {
		slept = append(slept, dur)
		now = now.Add(dur)
		// Between two readings: 1000 ticks, 250 of them idle and 50 iowait; network and pool traffic.
		files["proc/stat"] = file("cpu  500 0 400 950 150 0 0 0 0 0\n")
		files["proc/net/dev"] = file("  eth0:    5000      10    0    0    0     0          0         0     2000      20    0    0    0     0       0          0\n")
		files["proc/spl/kstat/zfs/testpool/objset-0x36"] = file(objset(30, 5000, 20, 2000))
		return nil
	}
	h := optest.New(t, Ops(d))

	events, aerr := h.Stream(context.Background(), "sys.metrics.stream", `{"interval_ms":2000,"count":2}`)
	if aerr != nil {
		t.Fatal(aerr)
	}
	if len(events) != 2 || len(slept) != 2 || slept[0] != 2*time.Second {
		t.Fatalf("events = %d, sleeps = %v", len(events), slept)
	}
	var s Sample
	if err := json.Unmarshal(events[0], &s); err != nil {
		t.Fatal(err)
	}
	if s.IntervalMS != 2000 || s.Time != "2026-11-13T10:00:02Z" {
		t.Errorf("unexpected timing: %+v", s)
	}
	// total delta 1000, idle+iowait delta 300 -> 70% busy; iowait delta 50 -> 5%.
	if s.CPU.UsagePercent != 70 || s.CPU.IOWaitPercent != 5 {
		t.Errorf("cpu = %+v", s.CPU)
	}
	if s.Load != [3]float64{0.5, 0.25, 0.1} {
		t.Errorf("load = %v", s.Load)
	}
	if s.Memory.TotalBytes != 3052912*1024 || s.Memory.ARCBytes == nil || *s.Memory.ARCBytes != 123456 {
		t.Errorf("memory = %+v", s.Memory)
	}
	if len(s.Network) != 1 || s.Network[0].Interface != "eth0" || s.Network[0].RxBytesPerSec != 2000 || s.Network[0].TxBytesPerSec != 0 {
		t.Errorf("network = %+v (loopback must be skipped)", s.Network)
	}
	if len(s.Pools) != 1 {
		t.Fatalf("pools = %+v (only declared pools are sampled)", s.Pools)
	}
	p := s.Pools[0]
	if p.Name != "testpool" || p.WrittenBytes != 5100 || p.WrittenBytesPerSec != 2000 || p.WriteOpsPerSec != 10 || p.ReadBytesPerSec != 0 {
		t.Errorf("pool = %+v", p)
	}
	// Second event: nothing changed, so every rate is zero.
	if err := json.Unmarshal(events[1], &s); err != nil {
		t.Fatal(err)
	}
	if s.CPU.UsagePercent != 0 || s.Pools[0].WrittenBytesPerSec != 0 {
		t.Errorf("second sample should be idle: %+v", s)
	}
}

func TestMetricsStreamStopsWhenClientLeaves(t *testing.T) {
	d := deps(baseFS(), sysexec.NewFake())
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	d.Sleep = func(ctx context.Context, _ time.Duration) error {
		if n++; n == 3 {
			cancel()
			return ctx.Err()
		}
		return nil
	}
	h := optest.New(t, Ops(d))
	events, aerr := h.Stream(ctx, "sys.metrics.stream", `{}`)
	if aerr != nil {
		t.Fatalf("a cancelled stream is a normal end, got %v", aerr)
	}
	if len(events) != 2 {
		t.Errorf("events = %d, want 2", len(events))
	}
	entries := h.Audit.Entries()
	if len(entries) != 2 || entries[0].Op != "sys.metrics.stream" || entries[1].Op != "sys.metrics.stream#end" {
		t.Errorf("stream start and end must both be audited: %+v", entries)
	}
}

func TestMetricsStreamRejectsBadParameters(t *testing.T) {
	h := optest.New(t, Ops(deps(baseFS(), sysexec.NewFake())))
	for _, params := range []string{`{"interval_ms":1}`, `{"interval_ms":499}`, `{"interval_ms":60001}`,
		`{"interval_ms":"1000"}`, `{"interval_ms":1000.5}`, `{"count":0}`, `{"count":-1}`, `{"x":1}`} {
		_, aerr := h.Stream(context.Background(), "sys.metrics.stream", params)
		if aerr == nil || aerr.Code != apierr.InvalidParams {
			t.Errorf("%s: got %v, want invalid_params", params, aerr)
		}
	}
}

func TestMetricsCounterReset(t *testing.T) {
	prev := counters{at: time.Unix(0, 0), cpuTotal: 100, net: map[string][2]uint64{"eth0": {5000, 5000}},
		pools: map[string][4]uint64{"testpool": {9, 9, 9, 9}}}
	cur := counters{at: time.Unix(1, 0), cpuTotal: 50, net: map[string][2]uint64{"eth0": {10, 10}, "new0": {7, 7}},
		pools: map[string][4]uint64{"testpool": {1, 1, 1, 1}}}
	s := diff(prev, cur)
	if s.CPU.UsagePercent != 0 || s.Network[0].RxBytesPerSec != 0 || s.Network[1].RxBytesPerSec != 0 || s.Pools[0].ReadBytesPerSec != 0 {
		t.Errorf("counters going backwards or appearing must give zero rates: %+v", s)
	}
}

func TestSleepHonoursContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if err := sleep(context.Background(), time.Millisecond); err != nil {
		t.Errorf("err = %v", err)
	}
}

func TestParsersIgnoreGarbage(t *testing.T) {
	if got := parseMemInfo("garbage\nMemTotal: x kB\nMemFree: 5 kB\n:\n"); len(got) != 1 || got["MemFree"] != 5120 {
		t.Errorf("parseMemInfo = %v", got)
	}
	if got := parseKstat("a b\nname type data\nsize 4 77\nname 7 text\n"); len(got) != 1 || got["size"] != 77 {
		t.Errorf("parseKstat = %v", got)
	}
	if got := parseOSRelease("# c\nNAME='x'\nbroken\n"); got["NAME"] != "x" || len(got) != 1 {
		t.Errorf("parseOSRelease = %v", got)
	}
	if c := parseCPUInfo(strings.Repeat("processor : 0\n", 3)); c.LogicalCPUs != 3 || c.Model != "" {
		t.Errorf("parseCPUInfo = %+v", c)
	}
}
