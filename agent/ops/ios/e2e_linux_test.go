// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package ios

// End to end on a test machine: the installed agent package (its "ananas-agent fs-job" and the
// service user), real systemd jobs, and the stand-in tools of deploy/ios/standin in place of the shipped
// libimobiledevice, which the script deploy/ios/prove-standin.sh swaps in for the run and puts back afterwards.
// It proves the pairing answers, a full and an incremental backup job (the flag and the mode of each run), the
// failure of a backup, and that the backup password reaches the tool on standard input only: never on a command
// line, never in its environment. Real devices are tested by hand. Run as root with
// ANANAS_IOS_E2E=1.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/jobs"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

const standin = "/run/ios-standin"

func readFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func waitIOSJob(t *testing.T, jm *jobs.Manager, id string) jobs.Summary {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		sum, _, err := jm.Status(context.Background(), id, 0)
		if err != nil {
			t.Fatal(err)
		}
		if sum.State != jobs.Running {
			return sum
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s still running", id)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func TestLinuxIOSEndToEnd(t *testing.T) {
	if os.Getenv("ANANAS_IOS_E2E") != "1" || os.Geteuid() != 0 {
		t.Skip("set ANANAS_IOS_E2E=1 and run as root on a test machine with the stand-in tools in place")
	}
	if _, err := os.Stat(filepath.Join(DefaultBin, "idevicebackup2")); err != nil {
		t.Fatalf("the tools of %s: %v", DefaultBin, err)
	}
	if err := os.RemoveAll(standin); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(standin, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(standin, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(standin) })

	const ds = "testpool/backup/ios/" + udid
	// The job enters the dataset folder as the service user: every parent must be searchable by it.
	base := "/var/tmp/ananas-ios-e2e"
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp(base, "ds-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	if err := os.Chmod(root, 0o770); err != nil {
		t.Fatal(err)
	}
	jm := jobs.NewManager(sysexec.RealSystem(), "/opt/ananas/bin/ananas-agent")
	d := Deps{
		Sys:     sysexec.RealSystem(),
		Pools:   validate.NewPools("testpool"),
		Jobs:    jm,
		Bin:     DefaultBin,
		Run:     RunTool(DefaultBin),
		Mounted: func(context.Context, string) (string, error) { return root, nil },
		Now:     time.Now,
	}
	ctx := context.Background()
	svcCred, err := d.svc() // the account of the package on this host, whatever its ID
	if err != nil {
		t.Fatal(err)
	}
	// The folder stays root's, as zfs.dataset.create leaves a new dataset: ios.backup.start must give it.

	// Listing an untrusted device never pairs with it (no trust dialog on a phone plugged in to charge).
	if _, err := d.devicesList(ctx, raw(t, map[string]any{})); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(standin, "autopair")); err == nil {
		t.Fatal("listing the devices started a pairing (ideviceinfo without -s)")
	}

	// The pairing: the stand-in refuses until the test "taps trust".
	res, err := d.pairStart(ctx, raw(t, map[string]any{"udid": udid}))
	if err != nil {
		t.Fatal(err)
	}
	if st := res.(map[string]any)["state"]; st != "pending" {
		t.Fatalf("pairing before trust: %v", st)
	}
	if err := os.WriteFile(filepath.Join(standin, "trusted"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	status, err := d.pairStatus(ctx, raw(t, map[string]any{"udid": udid}))
	if err != nil || status.(map[string]any)["paired"] != true {
		t.Fatalf("pairing after trust: %v %v", status, err)
	}
	devices, err := d.devicesList(ctx, raw(t, map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if list := devices.(map[string]any)["devices"].([]Device); len(list) != 1 || list[0].UDID != udid || !list[0].Paired || list[0].Name != "Stand-in iPhone" {
		t.Fatalf("devices %+v", list)
	}

	// A full backup, then an incremental one into the same dataset: the mode of each run.
	first, err := d.backupStart(ctx, raw(t, map[string]any{"udid": udid, "dataset": ds, "full": true}))
	if err != nil {
		t.Fatal(err)
	}
	if sum := waitIOSJob(t, jm, first.(map[string]any)["job_id"].(string)); sum.State != jobs.Succeeded {
		t.Fatalf("full backup job %s: %+v", sum.State, sum.Error)
	}
	// The stand-in printed megabytes of progress without a newline: the job read it all and ended.
	if fi, err := os.Stat(root); err != nil {
		t.Fatal(err)
	} else if st := fi.Sys().(*syscall.Stat_t); int(st.Uid) != svcCred.UID || int(st.Gid) != svcCred.GID || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the dataset folder is %d:%d %v, want the service user's and 0700", st.Uid, st.Gid, fi.Mode().Perm())
	}
	second, err := d.backupStart(ctx, raw(t, map[string]any{"udid": udid, "dataset": ds}))
	if err != nil {
		t.Fatal(err)
	}
	if sum := waitIOSJob(t, jm, second.(map[string]any)["job_id"].(string)); sum.State != jobs.Succeeded {
		t.Fatalf("incremental backup job %s: %+v", sum.State, sum.Error)
	}
	if runs := readFile(t, filepath.Join(root, udid, "runs.log")); runs != "full\nincremental\n" {
		t.Fatalf("runs %q: the incremental run must not force a full backup", runs)
	}
	calls := readFile(t, filepath.Join(standin, "calls.log"))
	var backups []string
	for _, line := range strings.Split(calls, "\n") {
		if strings.Contains(line, " backup ") {
			backups = append(backups, line)
		}
	}
	if len(backups) != 2 || !strings.Contains(backups[0], "--full") || strings.Contains(backups[1], "--full") {
		t.Fatalf("backup calls %q", backups)
	}
	for _, line := range backups {
		if !strings.Contains(line, "-u "+udid+" backup") {
			t.Fatalf("backup of another device: %q", line)
		}
	}

	// A failed backup ends as a failed job with the tool's error line.
	if err := os.WriteFile(filepath.Join(standin, "fail"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	failing, err := d.backupStart(ctx, raw(t, map[string]any{"udid": udid, "dataset": ds}))
	if err != nil {
		t.Fatal(err)
	}
	sum := waitIOSJob(t, jm, failing.(map[string]any)["job_id"].(string))
	if sum.State != jobs.Failed || sum.Error == nil || sum.Error.Code != apierr.ExecFailed {
		t.Fatalf("failing backup job %s: %+v", sum.State, sum.Error)
	}
	if err := os.Remove(filepath.Join(standin, "fail")); err != nil {
		t.Fatal(err)
	}

	// The password: standard input of the tool, twice to enable, and never on its command line or in its environment.
	const secret = "E2E-Secret-7"
	if _, err := d.encryption(ctx, raw(t, map[string]any{"udid": udid, "enabled": true, "password": secret})); err != nil {
		t.Fatal(err)
	}
	if _, err := d.encryption(ctx, raw(t, map[string]any{"udid": udid, "enabled": false, "password": secret})); err != nil {
		t.Fatal(err)
	}
	on := readFile(t, filepath.Join(standin, "stdin.on.0"))
	if on != secret+"\n"+secret+"\n" {
		t.Fatalf("stdin of enable %q", on)
	}
	if off := readFile(t, filepath.Join(standin, "stdin.off.1")); off != secret+"\n" {
		t.Fatalf("stdin of disable %q", off)
	}
	for _, f := range []string{"calls.log", "env.on.0", "env.off.1"} {
		if strings.Contains(readFile(t, filepath.Join(standin, f)), secret) {
			t.Fatalf("%s carries the password", f)
		}
	}
	if env := readFile(t, filepath.Join(standin, "env.on.0")); strings.Contains(env, "BACKUP_PASSWORD") {
		t.Fatalf("the tool got BACKUP_PASSWORD from the agent: %s", env)
	}

	testRestoreEndToEnd(t, d, jm, root, svcCred.UID)

	// Hostile input never starts a tool: a dataset of another device.
	if _, err := d.backupStart(ctx, raw(t, map[string]any{"udid": udid, "dataset": "testpool/backup/ios/00008110-000000000000000A"})); err == nil {
		t.Fatal("a backup into another device's dataset started")
	}
}

// testRestoreEndToEnd restores the backups made above with real systemd jobs and the stand-in
// tool. ZFS is answered by a stand-in too (the clone is a copy of the device's folder made here): what this proves
// is the job, the options, a writable clone owned by the service user, and the password of an encrypted backup
// reaching the tool on its standard input through the FIFO systemd opens: never on a command line, in an
// environment, in the job's specification, or in a file left in the input directory.
func testRestoreEndToEnd(t *testing.T, d Deps, jm *jobs.Manager, root string, svcUID int) {
	const ds = "testpool/backup/ios/" + udid
	const clone = ds + "/" + CloneName
	const ver = "ananas-ios-20261123T120000Z"
	cloneDir := filepath.Join(filepath.Dir(root), "clone")
	z := sysexec.NewFake()
	z.On(ds+"@"+ver+"\n", "zfs", "list", "-H", "-o", "name", "-t", "snapshot", ds+"@"+ver)
	z.OnExit(1, "cannot open '"+clone+"': dataset does not exist", "zfs", "list", "-H", "-o", "name,origin", "-t", "filesystem", clone)
	z.On("", "zfs", "clone", "-o", "setuid=off", "-o", "devices=off", ds+"@"+ver, clone)
	z.On("", "zfs", "destroy", clone)
	r := d
	r.Sys = sysexec.System{Exec: z, Files: d.Sys.Files}
	r.Mounted = func(_ context.Context, name string) (string, error) {
		if name != clone {
			t.Fatalf("mounted %s", name)
		}
		return cloneDir, nil
	}
	ctx := context.Background()
	// The clone of the version: a copy of the device's folder as the backups left it (Status.plist finished).
	fresh := func(encrypted bool) {
		t.Helper()
		if err := os.RemoveAll(cloneDir); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("cp", "-a", root, cloneDir).CombinedOutput(); err != nil {
			t.Fatalf("cp: %v %s", err, out)
		}
		if encrypted {
			if err := os.WriteFile(filepath.Join(cloneDir, udid, "encrypted"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	run := func(p map[string]any) jobs.Summary {
		t.Helper()
		res, err := r.restoreStart(ctx, raw(t, p))
		if err != nil {
			t.Fatal(err)
		}
		if entries, err := os.ReadDir(jm.InDir); err == nil && len(entries) != 0 {
			t.Fatalf("the job input directory keeps %v after the start", entries)
		}
		return waitIOSJob(t, jm, res.(map[string]any)["job_id"].(string))
	}
	// The status line written by the backup stand-in: a failed backup above left it unfinished.
	if err := os.WriteFile(filepath.Join(root, udid, "Status.plist"), []byte("SnapshotState finished\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// An unencrypted version with options: the tool gets them, no -i and no input, and writes into the clone.
	fresh(false)
	if sum := run(map[string]any{"udid": udid, "dataset": ds, "version": ver, "settings": true, "reboot": false}); sum.State != jobs.Succeeded {
		t.Fatalf("restore job %s: %+v", sum.State, sum.Error)
	}
	if opts := strings.TrimSpace(readFile(t, filepath.Join(standin, "restore.opts"))); opts != "--settings --no-reboot" {
		t.Fatalf("restore options %q", opts)
	}
	fi, err := os.Stat(filepath.Join(cloneDir, udid, "restored.log"))
	if err != nil {
		t.Fatalf("the tool could not write into the clone: %v", err)
	}
	if st := fi.Sys().(*syscall.Stat_t); int(st.Uid) != svcUID {
		t.Fatalf("the restore ran as %d, not the service user", st.Uid)
	}
	calls := readFile(t, filepath.Join(standin, "calls.log"))
	if !strings.Contains(calls, "idevicebackup2 -u "+udid+" restore --settings --no-reboot "+cloneDir) {
		t.Fatalf("restore call missing: %s", calls)
	}

	// An encrypted version: the password on the tool's standard input, the input still open after it.
	const pw = "E2E-Restore-Pw-5"
	if err := os.WriteFile(filepath.Join(standin, "device-password"), []byte(pw), 0o666); err != nil {
		t.Fatal(err)
	}
	fresh(true)
	if sum := run(map[string]any{"udid": udid, "dataset": ds, "version": ver, "password": pw}); sum.State != jobs.Succeeded {
		t.Fatalf("encrypted restore job %s: %+v", sum.State, sum.Error)
	}
	if got := readFile(t, filepath.Join(standin, "stdin.restore")); got != pw+"\n" {
		t.Fatalf("the tool read %q", got)
	}
	if after := strings.TrimSpace(readFile(t, filepath.Join(standin, "stdin.restore.after"))); after != "open" {
		t.Fatalf("the tool's input after the password: %s (the reader of the real tool spins at its end)", after)
	}
	for _, f := range []string{filepath.Join(standin, "calls.log"), filepath.Join(standin, "env.restore"), filepath.Join(standin, "restore.opts")} {
		if strings.Contains(readFile(t, f), pw) {
			t.Fatalf("%s carries the password", f)
		}
	}
	if strings.Contains(readFile(t, filepath.Join(standin, "env.restore")), "BACKUP_PASSWORD") {
		t.Fatal("the tool got BACKUP_PASSWORD")
	}
	specs, _ := filepath.Glob(filepath.Join(jm.Dir, "*.json"))
	logs, _ := filepath.Glob(filepath.Join(jm.LogDir, "*.log"))
	for _, f := range append(specs, logs...) {
		if strings.Contains(readFile(t, f), pw) {
			t.Fatalf("%s carries the password", f)
		}
	}
	if !strings.Contains(readFile(t, filepath.Join(standin, "calls.log")), "idevicebackup2 -i -u "+udid+" restore "+cloneDir) {
		t.Fatal("the encrypted restore did not run with -i")
	}

	// A wrong password and Find My end as failed jobs with their reasons.
	fresh(true)
	sum := run(map[string]any{"udid": udid, "dataset": ds, "version": ver, "password": "Wrong-Pw-1"})
	if sum.State != jobs.Failed || !strings.Contains(string(sum.Result), `"reason":"password"`) {
		t.Fatalf("wrong password: %s %s %+v", sum.State, sum.Result, sum.Error)
	}
	fresh(false)
	if err := os.WriteFile(filepath.Join(standin, "findmy"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	sum = run(map[string]any{"udid": udid, "dataset": ds, "version": ver})
	if sum.State != jobs.Failed || !strings.Contains(string(sum.Result), `"reason":"find_my"`) {
		t.Fatalf("find my: %s %s %+v", sum.State, sum.Result, sum.Error)
	}
	_ = os.Remove(filepath.Join(standin, "findmy"))
	_ = os.RemoveAll(cloneDir)
}
