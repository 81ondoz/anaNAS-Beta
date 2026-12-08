// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/81ondoz/ananas/agent/internal/audit"
	"github.com/81ondoz/ananas/agent/internal/config"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/testcerts"
	"github.com/81ondoz/ananas/agent/internal/validate"
	"github.com/81ondoz/ananas/agent/proto"
)

// The contract and the implementation must list exactly the same operations: a schema without a handler is a
// broken promise, a handler without a schema cannot be registered.
func TestRegistryMatchesContract(t *testing.T) {
	cfg := &config.Config{NASPools: []string{"testpool"}}
	reg, err := NewRegistry(cfg, sysexec.System{Exec: sysexec.NewFake(), Files: fstest.MapFS{}}, &audit.Memory{})
	if err != nil {
		t.Fatal(err)
	}
	var registered []string
	for _, info := range reg.List() {
		registered = append(registered, info.Name)
	}
	if want := proto.OpNames(); !reflect.DeepEqual(registered, want) {
		t.Errorf("registered operations %v\ncontract operations   %v", registered, want)
	}
}

// The full list of operations is spelled out: an operation nobody planned fails this test. Writes exist only
// where listed (pools, datasets and snapshots; accounts, Samba and NFS configuration; files and jobs; cloud accounts, tasks and the configuration backup;
// the NUT configuration and disk spindown; the NAS networks; (contract 1.9): iPhone pairing, backup and its encryption; contract 1.10: the restore;
// contract 1.11: the disk wipe and the record of the accounts).
func TestOperationsAreKnown(t *testing.T) {
	allowed := map[string]bool{}
	for _, n := range strings.Fields(`sys.info sys.services.status sys.metrics.stream smb.config.read nfs.exports.read
		zfs.pool.status zfs.dataset.list zfs.snapshot.list zfs.disk.list
		zfs.pool.create zfs.pool.attach zfs.pool.replace zfs.pool.scrub.start zfs.pool.scrub.stop
		zfs.dataset.create zfs.dataset.update zfs.dataset.destroy
		zfs.snapshot.create zfs.snapshot.destroy zfs.snapshot.rollback zfs.snapshot.clone zfs.dataset.lock zfs.snapshot.diff
		users.user.create users.user.update users.user.delete users.group.create users.group.delete
		smb.config.apply smb.share.prepare smb.user.setpassword smb.user.setenabled smb.sessions.list smb.session.kill
		nfs.exports.apply
		fs.list fs.stat fs.search fs.mkdir fs.move fs.delete fs.recycle.empty fs.upload.status fs.read fs.write fs.thumbnail
		fs.copy fs.archive fs.extract fs.restore jobs.list jobs.status jobs.cancel
		cloud.oauth.start cloud.remote.create cloud.remote.verify cloud.remote.list cloud.remote.test cloud.remote.delete
		cloud.task.apply cloud.task.delete cloud.task.list cloud.task.run cloud.backup.upload
		sys.backup.put sys.backup.list sys.backup.get
		sys.sensors sys.logs.read sys.nut.status sys.nut.apply zfs.disk.smart zfs.disk.smart.test zfs.disk.spindown.apply zfs.pool.events
		net.status net.apply net.confirm net.revert
		ios.devices.list ios.pair.start ios.pair.status ios.backup.start ios.backup.encryption ios.restore.start
		zfs.disk.wipe users.accounts.list
		guard.status guard.events guard.apply guard.release`) {
		allowed[n] = true
	}
	for _, name := range proto.OpNames() {
		if !allowed[name] {
			t.Errorf("%s is not a planned operation", name)
		}
	}
}

func TestManagedPoolsAreDiscovered(t *testing.T) {
	// Only the exact argv with -s local is faked: an inherited or received property must not make a pool managed.
	fake := sysexec.NewFake().On("tank\ton\nother\t-\nbad;name\ton\nrpool\toff\nmedia\ton\n",
		"zfs", "get", "-H", "-o", "name,value", "-d", "0", "-s", "local", "ananas:managed")
	pools := validate.NewPools("testpool")
	discoverManaged(sysexec.System{Exec: fake}, pools)
	if got := strings.Join(pools.Names(), ","); got != "media,tank,testpool" {
		t.Errorf("pools = %s", got)
	}
	// A failing command (no ZFS, no pool) leaves the configured pools alone.
	pools = validate.NewPools("testpool")
	discoverManaged(sysexec.System{Exec: sysexec.NewFake()}, pools)
	if got := strings.Join(pools.Names(), ","); got != "testpool" {
		t.Errorf("pools = %s", got)
	}
}

type fakeLocator map[string]string

func (l fakeLocator) Lookup(name string) (string, error) {
	if p, ok := l[name]; ok {
		return p, nil
	}
	return "", sysexec.ErrNotInstalled
}

func selfTestSetup(t *testing.T) (*config.Config, sysexec.System, *sysexec.Fake) {
	t.Helper()
	dir := t.TempDir()
	// Never set the real attribute on a temporary file (a run as root could not remove it), and read a Yama
	// setting of the test's own.
	appendOnly = func(*audit.File) error { return nil }
	procRoot = filepath.Join(dir, "proc")
	writeFile(t, filepath.Join(procRoot, "sys/kernel/yama/ptrace_scope"), "1\n")
	t.Cleanup(func() { appendOnly = (*audit.File).AppendOnly; procRoot = "/proc" })
	caFile, certFile, keyFile := testcerts.NewCA(t, "CA").WriteServerFiles(dir, 365*24*time.Hour)
	cfg := &config.Config{
		Listen:   "127.0.0.1:8443",
		TLS:      config.TLS{CAFile: caFile, CertFile: certFile, KeyFile: keyFile, AllowedClients: []string{"ananas-api"}},
		NASPools: []string{"testpool"},
		AuditLog: filepath.Join(dir, "audit.log"),
	}
	files := fstest.MapFS{
		"proc/sys/kernel/hostname": {Data: []byte("ananas-test\n")},
		"proc/stat":                {Data: []byte("cpu  1 0 1 7 1 0 0 0 0 0\n")},
		"proc/meminfo":             {Data: []byte("MemTotal: 100 kB\nMemAvailable: 50 kB\n")},
		"etc/exports":              {Data: []byte("# empty\n")},
		"etc/passwd":               {Data: []byte("root:x:0:0::/root:/bin/bash\n")},
	}
	status, err := os.ReadFile("../../ops/zfs/testdata/zpool-status-mirror.json")
	if err != nil {
		t.Fatal(err)
	}
	fake := sysexec.NewFake().
		OnMissing("pveversion").
		On(`{"blockdevices":[{"name":"sdb","type":"disk","size":8589934592,"model":"QEMU HARDDISK","serial":"s1","fstype":null,"mountpoints":[null],"id-link":"scsi-s1"}]}`,
			"lsblk", "-J", "-b", "-o", "NAME,TYPE,SIZE,MODEL,SERIAL,FSTYPE,LABEL,UUID,PARTUUID,PARTLABEL,MOUNTPOINTS,ID-LINK").
		OnMissing("testparm").
		On("Id=smbd.service\nLoadState=not-found\nActiveState=inactive\nSubState=dead\nUnitFileState=\n\n"+
			"Id=nmbd.service\nLoadState=not-found\n\nId=nfs-server.service\nLoadState=loaded\n\n"+
			"Id=wsdd2.service\nLoadState=not-found\n\nId=avahi-daemon.service\nLoadState=not-found\n\n"+
			"Id=nut-monitor.service\nLoadState=not-found\n\nId=usbmuxd.service\nLoadState=not-found\n",
			"systemctl", "show", "--property=Id,LoadState,ActiveState,SubState,UnitFileState", "--",
			"smbd.service", "nmbd.service", "nfs-server.service", "wsdd2.service", "avahi-daemon.service",
			"nut-monitor.service", "usbmuxd.service").
		On("testpool\t8053063680\t626688\t8052436992\t0\t0\tONLINE\n",
			"zpool", "list", "-Hp", "-o", "name,size,allocated,free,fragmentation,capacity,health", "testpool").
		On(string(status), "zpool", "status", "-j", "--json-int", "testpool").
		On("", "zfs", "list", "-Hp", "-r", "-t", "filesystem,volume", "-o",
			"name,type,used,available,referenced,mountpoint,mounted,compression,compressratio,recordsize,quota,"+
				"refquota,reservation,encryption,keystatus,readonly,atime,sharenfs,sharesmb,origin,creation,ananas:lock-until", "testpool").
		On("testpool/nas/share1@initial\t0\t98304\t1794593792\t0\n",
			"zfs", "list", "-Hp", "-t", "snapshot", "-s", "createtxg", "-o", "name,used,referenced,creation,userrefs", "-r", "testpool")
	return cfg, sysexec.System{Exec: fake, Files: files}, fake
}

var allPrograms = fakeLocator{"zfs": "/usr/sbin/zfs", "zpool": "/usr/sbin/zpool", "lsblk": "/usr/bin/lsblk", "systemctl": "/usr/bin/systemctl"}

func TestSelfTestPasses(t *testing.T) {
	cfg, system, _ := selfTestSetup(t)
	var out bytes.Buffer
	if !SelfTest(context.Background(), cfg, system, allPrograms, &out) {
		t.Fatalf("selftest failed:\n%s", out.String())
	}
	report := out.String()
	for _, want := range []string{"[PASS] TLS material", "[PASS] audit log writable", "[SKIP] program testparm",
		"[PASS] op sys.metrics.stream", "[PASS] op zfs.disk.list", "[PASS] program lsblk", "[PASS] op zfs.pool.status testpool", "[PASS] guard: undeclared pool",
		"[PASS] guard: shell metacharacters", "[PASS] guard: unknown operation", "selftest: PASS"} {
		if !strings.Contains(report, want) {
			t.Errorf("report lacks %q:\n%s", want, report)
		}
	}
	if strings.Contains(report, "[FAIL]") {
		t.Errorf("report has failures:\n%s", report)
	}
	// The self-test goes through the registry, so it leaves an audit trail like any caller.
	raw, err := os.ReadFile(cfg.AuditLog)
	if err != nil || !strings.Contains(string(raw), `"user":"selftest"`) {
		t.Errorf("audit log not written: %v", err)
	}
}

func TestSelfTestFails(t *testing.T) {
	check := func(name, want string, mutate func(*config.Config, *sysexec.Fake, fakeLocator)) {
		cfg, system, fake := selfTestSetup(t)
		loc := fakeLocator{}
		for k, v := range allPrograms {
			loc[k] = v
		}
		mutate(cfg, fake, loc)
		var out bytes.Buffer
		if SelfTest(context.Background(), cfg, system, loc, &out) {
			t.Errorf("%s: selftest passed", name)
		}
		if !strings.Contains(out.String(), want) || !strings.Contains(out.String(), "selftest: FAIL") {
			t.Errorf("%s: report lacks %q:\n%s", name, want, out.String())
		}
	}
	check("missing zfs", "[FAIL] program zfs", func(_ *config.Config, _ *sysexec.Fake, l fakeLocator) { delete(l, "zfs") })
	check("missing key", "[FAIL] TLS material", func(c *config.Config, _ *sysexec.Fake, _ fakeLocator) {
		c.TLS.KeyFile += ".missing"
	})
	check("pool not imported", "[FAIL] op zfs.pool.status testpool", func(_ *config.Config, f *sysexec.Fake, _ fakeLocator) {
		f.OnExit(1, "cannot open 'testpool': no such pool\n",
			"zpool", "list", "-Hp", "-o", "name,size,allocated,free,fragmentation,capacity,health", "testpool")
	})
	check("audit log unusable", "[FAIL] audit log writable", func(c *config.Config, _ *sysexec.Fake, _ fakeLocator) {
		c.AuditLog = filepath.Join(c.TLS.KeyFile, "audit.log")
	})
}

func TestSelfTestRejectsCertificateFromAnotherCA(t *testing.T) {
	cfg, system, _ := selfTestSetup(t)
	otherCA, _, _ := testcerts.NewCA(t, "Other").WriteServerFiles(t.TempDir(), time.Hour)
	cfg.TLS.CAFile = otherCA
	var out bytes.Buffer
	if SelfTest(context.Background(), cfg, system, allPrograms, &out) || !strings.Contains(out.String(), "does not verify against the CA") {
		t.Errorf("unexpected report:\n%s", out.String())
	}
}

func TestSelfTestRejectsExpiringCertificate(t *testing.T) {
	cfg, system, _ := selfTestSetup(t)
	_, cfg.TLS.CertFile, cfg.TLS.KeyFile = func() (string, string, string) {
		ca := testcerts.NewCA(t, "CA")
		caFile, c, k := ca.WriteServerFiles(t.TempDir(), 48*time.Hour)
		cfg.TLS.CAFile = caFile
		return caFile, c, k
	}()
	var out bytes.Buffer
	if SelfTest(context.Background(), cfg, system, allPrograms, &out) || !strings.Contains(out.String(), "expires on") {
		t.Errorf("unexpected report:\n%s", out.String())
	}
}

func TestLocatorErrorIsNotInstalled(t *testing.T) {
	if _, err := (fakeLocator{}).Lookup("zfs"); !errors.Is(err, sysexec.ErrNotInstalled) {
		t.Error(err)
	}
}

// Found on the test VM: under ProtectSystem=strict the agent reported every dataset as read-only, because ZFS
// reads the mount options visible in the service's own mount namespace. Any option that gives the service a
// private view of the file system brings that back, and would also hide mounts made by the agent from the host.
func TestServiceUnitStaysInHostMountNamespace(t *testing.T) {
	data, err := os.ReadFile("../../../deploy/agent/ananas-agent.service")
	if err != nil {
		t.Fatal(err)
	}
	forbidden := []string{"RestrictSUIDSGID", "ProtectSystem", "ProtectHome", "PrivateTmp", "PrivateDevices", "PrivateMounts",
		"ReadOnlyPaths", "ReadWritePaths", "InaccessiblePaths", "TemporaryFileSystem", "BindPaths",
		"BindReadOnlyPaths", "ProtectKernelTunables", "ProtectKernelModules", "ProtectKernelLogs",
		"ProtectControlGroups", "ProtectProc", "ProcSubset", "ProtectHostname", "ProtectClock", "RootDirectory",
		"RootImage", "DynamicUser", "PrivateUsers", "MountAPIVFS"}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, _, _ := strings.Cut(line, "=")
		for _, f := range forbidden {
			if key == f {
				t.Errorf("deploy/agent/ananas-agent.service sets %s, which changes the mount namespace", f)
			}
		}
	}
	if !strings.Contains(string(data), "\nNoNewPrivileges=yes\n") {
		t.Error("NoNewPrivileges=yes is missing")
	}
}

// A new installation has no NAS pool yet: the self-test passes and says so.
func TestSelfTestPassesWithoutPools(t *testing.T) {
	cfg, system, _ := selfTestSetup(t)
	cfg.NASPools = nil
	var out bytes.Buffer
	if !SelfTest(context.Background(), cfg, system, allPrograms, &out) || !strings.Contains(out.String(), "[SKIP] NAS pools declared") {
		t.Errorf("unexpected report:\n%s", out.String())
	}
}

func init() {
	if dir, err := os.MkdirTemp("", "ananas-app-jobs-"); err == nil {
		jobRoot = dir
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The append-only attribute and Yama's ptrace_scope are reported, and a host without either still passes:
// both are warnings (plain Debian has ptrace_scope 0, some file systems have no append-only attribute).
func TestSelfTestHardeningChecks(t *testing.T) {
	cfg, system, _ := selfTestSetup(t)
	run := func() string {
		var out bytes.Buffer
		if !SelfTest(context.Background(), cfg, system, allPrograms, &out) {
			t.Fatalf("selftest failed:\n%s", out.String())
		}
		return out.String()
	}
	report := run()
	for _, want := range []string{"[PASS] audit log append-only", "[PASS] kernel.yama.ptrace_scope: is 1"} {
		if !strings.Contains(report, want) {
			t.Errorf("report lacks %q:\n%s", want, report)
		}
	}

	appendOnly = func(*audit.File) error { return audit.ErrAppendOnlyUnsupported }
	writeFile(t, filepath.Join(procRoot, "sys/kernel/yama/ptrace_scope"), "0\n")
	report = run()
	for _, want := range []string{"[WARN] audit log append-only", "[WARN] kernel.yama.ptrace_scope: is 0", "selftest: PASS"} {
		if !strings.Contains(report, want) {
			t.Errorf("report lacks %q:\n%s", want, report)
		}
	}

	if err := os.RemoveAll(filepath.Join(procRoot, "sys")); err != nil {
		t.Fatal(err)
	}
	if report = run(); !strings.Contains(report, "[WARN] kernel.yama.ptrace_scope: Yama is not available") {
		t.Errorf("no warning without Yama:\n%s", report)
	}
}
