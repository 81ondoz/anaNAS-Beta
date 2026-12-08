// SPDX-License-Identifier: AGPL-3.0-only

package sys

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

func TestSensorsReadHwmon(t *testing.T) {
	files := baseFS()
	files["sys/class/hwmon/hwmon0/name"] = file("coretemp\n")
	files["sys/class/hwmon/hwmon0/temp1_input"] = file("48000\n")
	files["sys/class/hwmon/hwmon0/temp1_label"] = file("Package id 0\n")
	files["sys/class/hwmon/hwmon0/temp1_crit"] = file("100000\n")
	files["sys/class/hwmon/hwmon0/temp2_input"] = file("999999\n") // broken sensor: left out
	files["sys/class/hwmon/hwmon1/name"] = file("nvme\x1b[2J\n")
	files["sys/class/hwmon/hwmon1/temp1_input"] = file("35850\n")
	h := optest.New(t, Ops(deps(files, sysexec.NewFake())))
	var res struct{ Sensors []Sensor }
	h.Call("sys.sensors", `{}`, &res)
	if len(res.Sensors) != 2 || res.Sensors[0].Label != "Package id 0" || res.Sensors[0].Celsius != 48 || *res.Sensors[0].Critical != 100 ||
		res.Sensors[1].Chip != "nvme[2J" || res.Sensors[1].Label != "temp1" || res.Sensors[1].Celsius != 35.85 {
		t.Fatalf("sensors: %+v", res.Sensors)
	}
	h.Fail("sys.sensors", `{"chip":"x"}`, apierr.InvalidParams)
	empty := optest.New(t, Ops(deps(baseFS(), sysexec.NewFake())))
	empty.Call("sys.sensors", `{}`, &res)
	if len(res.Sensors) != 0 {
		t.Fatal("no hwmon, no sensors")
	}
}

func nutHarness(t *testing.T, files fstest.MapFS) (*optest.Harness, *sysexec.Fake, *sysexec.MemWriter) {
	fake := sysexec.NewFake()
	fake.On("", "upsmon", "-h")
	for _, a := range [][]string{{"restart", "nut-driver-enumerator.service"}, {"enable", "nut-server.service", "nut-monitor.service"},
		{"restart", "nut-server.service", "nut-monitor.service"}, {"disable", "--now", "nut-server.service"},
		{"enable", "nut-monitor.service"}, {"restart", "nut-monitor.service"}, {"disable", "--now", "nut-monitor.service"}} {
		fake.On("", "systemctl", a...)
	}
	w := &sysexec.MemWriter{}
	d := deps(files, fake)
	d.Sys.Write = w
	return optest.New(t, Ops(d)), fake, w
}

func TestNUTStandaloneRendersAShutdownOnLowBattery(t *testing.T) {
	files := baseFS()
	files["etc/nut/ups.conf"] = file("# Debian default\n")
	h, _, w := nutHarness(t, files)
	var res struct {
		Changed []string
		Applied bool
	}
	h.Call("sys.nut.apply", `{"mode":"standalone","driver":"dummy-ups","low_battery":30}`, &res)
	if !res.Applied || len(res.Changed) != 5 {
		t.Fatalf("apply: %+v", res)
	}
	pass := strings.TrimSpace(w.Files[nutPassFile])
	if len(pass) != 36 {
		t.Fatalf("upsmon password: %q", pass)
	}
	ups, mon, users := w.Files["/etc/nut/ups.conf"], w.Files["/etc/nut/upsmon.conf"], w.Files["/etc/nut/upsd.users"]
	if !strings.Contains(ups, "driver = dummy-ups") || !strings.Contains(ups, "port = "+DummyFile) || !strings.Contains(ups, "override.battery.charge.low = 30") ||
		!strings.Contains(mon, "MONITOR ups@localhost 1 ananas-upsmon "+pass+" primary") || !strings.Contains(mon, `SHUTDOWNCMD "/sbin/shutdown -h +0"`) ||
		!strings.Contains(users, "password = "+pass) || w.Files["/etc/nut/nut.conf"] != NUTHeader+"MODE=standalone\n" ||
		!strings.Contains(w.Files["/etc/nut/upsd.conf"], "LISTEN 127.0.0.1 3493") {
		t.Fatalf("files: %v", w.Files)
	}
	if w.Files[nutBackup+"ups.conf"] != "# Debian default\n" || !strings.Contains(w.Files["/etc/nut/"+DummyFile], "ups.status: OL") {
		t.Fatalf("backup or dummy state: %v", w.Files)
	}
	// The check compares only: written files are unchanged, a hand edit is reported.
	for name, data := range w.Files {
		files[strings.TrimPrefix(name, "/")] = file(data)
	}
	h2, _, w2 := nutHarness(t, files)
	h2.Call("sys.nut.apply", `{"mode":"standalone","driver":"dummy-ups","low_battery":30,"check":true}`, &res)
	if len(res.Changed) != 0 || len(w2.Files) != 0 {
		t.Fatalf("clean check: %+v %v", res, w2.Files)
	}
	files["etc/nut/upsmon.conf"] = file("MONITOR ups@localhost 1 x y primary\n")
	h3, _, _ := nutHarness(t, files)
	h3.Call("sys.nut.apply", `{"mode":"standalone","driver":"dummy-ups","low_battery":30,"check":true}`, &res)
	if len(res.Changed) != 1 || res.Changed[0] != "/etc/nut/upsmon.conf" {
		t.Fatalf("drift: %+v", res)
	}
}

func TestNUTRefusesHostileModels(t *testing.T) {
	h, fake, w := nutHarness(t, baseFS())
	for _, bad := range []string{
		`{"mode":"standalone","driver":"usbhid-ups\n[evil]"}`,
		`{"mode":"standalone","driver":"/bin/sh"}`,
		`{"mode":"standalone","driver":"usbhid-ups","low_battery":5}`,
		`{"mode":"netclient","host":"nas;reboot","ups":"ups","user":"mon","password":"pw"}`,
		`{"mode":"netclient","host":"10.0.0.2","ups":"ups","user":"mon","password":"pw\nSHUTDOWNCMD \"/bin/rm\""}`,
		`{"mode":"netclient","host":"10.0.0.2","ups":"ups","user":"mon","password":"a b"}`,
		`{"mode":"netclient","host":"10.0.0.2","ups":"ups x","user":"mon","password":"pw"}`,
		`{"mode":"shell"}`,
		`{"mode":"off","extra":1}`,
	} {
		h.Fail("sys.nut.apply", bad, apierr.InvalidParams)
	}
	if len(w.Files) != 0 {
		t.Fatalf("a refused model wrote: %v", w.Files)
	}
	_ = fake
	var res struct{ Applied bool }
	h.Call("sys.nut.apply", `{"mode":"netclient","host":"10.0.0.2","ups":"ups","user":"mon","password":"s3cr#t!"}`, &res)
	if !strings.Contains(w.Files["/etc/nut/upsmon.conf"], "MONITOR ups@10.0.0.2 1 mon s3cr#t! secondary") || !res.Applied {
		t.Fatalf("netclient: %v", w.Files)
	}
	missing := sysexec.NewFake().OnMissing("upsmon")
	d := deps(baseFS(), missing)
	d.Sys.Write = &sysexec.MemWriter{}
	optest.New(t, Ops(d)).Fail("sys.nut.apply", `{"mode":"standalone","driver":"usbhid-ups"}`, apierr.NotInstalled)
}

func TestNUTStatusReadsUpsc(t *testing.T) {
	files := baseFS()
	files["etc/nut/nut.conf"] = file(NUTHeader + "MODE=standalone\n")
	files["etc/nut/upsmon.conf"] = file(NUTHeader + "MONITOR ups@localhost 1 ananas-upsmon pw primary\n")
	fake := sysexec.NewFake().On("battery.charge: 18\nbattery.runtime: 240\nups.status: OB LB\nups.model: Sim\n", "upsc", "ups@localhost")
	h := optest.New(t, Ops(deps(files, fake)))
	var s UPSStatus
	h.Call("sys.nut.status", `{}`, &s)
	if !s.Reachable || !s.OnBattery || !s.LowBattery || *s.BatteryCharge != 18 || s.Target != "ups@localhost" {
		t.Fatalf("status: %+v", s)
	}
	optest.New(t, Ops(deps(baseFS(), sysexec.NewFake()))).Call("sys.nut.status", `{}`, &s)
	if s.Mode != "off" || s.Reachable {
		t.Fatalf("unconfigured: %+v", s)
	}
}

func TestLogsReadOnlyKnownSources(t *testing.T) {
	journal := `{"__REALTIME_TIMESTAMP":"1763546400000000","PRIORITY":"3","_SYSTEMD_UNIT":"smbd.service","MESSAGE":"failed\u001b[0m to bind"}
{"__REALTIME_TIMESTAMP":"1763546401000000","PRIORITY":"6","MESSAGE":[104,105]}
not json`
	fake := sysexec.NewFake().On(journal, "journalctl", "--no-pager", "-o", "json", "-n", "50", "-u", "smbd.service", "--since", "@1763500000", "-p", "4")
	fake.On("", "journalctl", "--no-pager", "-o", "json", "-n", "200", "-k")
	files := baseFS()
	files["var/log/ananas/audit.log"] = file(`{"time":"2026-11-19T10:00:00Z","user":"admin","op":"smb.config.apply","params":{"x":1},"ok":true,"duration_ms":3}
{"time":"2026-11-19T10:01:00Z","user":"admin","op":"zfs.dataset.destroy","ok":false,"error_code":"busy","duration_ms":3}
`)
	d := deps(files, fake)
	d.AuditLog = "/var/log/ananas/audit.log"
	h := optest.New(t, Ops(d))
	var res struct{ Entries []LogEntry }
	h.Call("sys.logs.read", `{"source":"smbd","lines":50,"since":1763500000,"priority":4}`, &res)
	if len(res.Entries) != 2 || res.Entries[0].Message != "failed[0m to bind" || res.Entries[0].Priority != 3 || res.Entries[1].Message != "hi" {
		t.Fatalf("journal: %+v", res.Entries)
	}
	h.Call("sys.logs.read", `{"source":"kernel"}`, &res)
	h.Call("sys.logs.read", `{"source":"audit","priority":4}`, &res)
	if len(res.Entries) != 1 || res.Entries[0].Message != "zfs.dataset.destroy" || strings.Contains(string(res.Entries[0].Audit), "params") {
		t.Fatalf("audit: %+v", res.Entries)
	}
	h.Call("sys.logs.read", `{"source":"audit"}`, &res)
	if len(res.Entries) != 2 || strings.Contains(string(res.Entries[0].Audit), `"x"`) {
		t.Fatalf("audit keeps no parameters: %s", res.Entries[0].Audit)
	}
	for _, bad := range []string{`{"source":"sshd"}`, `{"source":"smbd; rm -rf /"}`, `{"source":"smbd","lines":5000}`,
		`{"source":"smbd","priority":9}`, `{"source":"smbd","since":"yesterday"}`, `{"source":"smbd","unit":"ssh.service"}`, `{}`} {
		h.Fail("sys.logs.read", bad, apierr.InvalidParams)
	}
}
