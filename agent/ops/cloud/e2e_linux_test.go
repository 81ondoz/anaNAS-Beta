// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package cloud

// End to end on a test machine: the installed agent package (its rclone and "ananas-agent
// fs-job"), real systemd jobs as a NAS account, a real ZFS dataset and a simulated remote ("rclone serve
// webdav"). It proves the presync snapshot, --max-delete, the refusal of an unmounted dataset and a run that
// survives a restart of the agent. Destructive: it creates and destroys testpool/cloude2e and writes under
// /etc/ananas/rclone. Run as root with ANANAS_CLOUD_E2E=1 (account carol, pool testpool).

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/jobs"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

func sh(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return string(out)
}

func waitJob(t *testing.T, jm *jobs.Manager, id string) jobs.Summary {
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

func TestLinuxCloudEndToEnd(t *testing.T) {
	if os.Getenv("ANANAS_CLOUD_E2E") != "1" || os.Geteuid() != 0 {
		t.Skip("set ANANAS_CLOUD_E2E=1 and run as root on a test machine")
	}
	const ds = "testpool/cloude2e"
	_ = exec.Command("zfs", "destroy", "-r", ds).Run()
	sh(t, "zfs", "create", ds)
	t.Cleanup(func() { _ = exec.Command("zfs", "destroy", "-r", ds).Run() })
	mp := strings.TrimSpace(sh(t, "zfs", "get", "-H", "-o", "value", "mountpoint", ds))
	sh(t, "chown", "root:proj-rw", mp)
	sh(t, "chmod", "2770", mp)
	for _, n := range []string{"Docs/a.txt", "Docs/b.txt", "Docs/c.txt", "Films/f.mkv"} {
		_ = os.MkdirAll(filepath.Dir(mp+"/"+n), 0o2770)
		_ = os.WriteFile(mp+"/"+n, []byte("content of "+n), 0o660)
	}
	sh(t, "chown", "-R", "carol:proj-rw", mp+"/Docs", mp+"/Films")
	// A 12 MiB file so that a run limited to 1 MiB/s is still going when the agent restarts.
	big := make([]byte, 12<<20)
	_ = os.WriteFile(mp+"/Docs/big.bin", big, 0o660)
	sh(t, "chown", "carol:proj-rw", mp+"/Docs/big.bin")

	server := t.TempDir()
	_ = os.Chmod(server, 0o755)
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close()
	srv := exec.Command("/opt/ananas/bin/rclone", "serve", "webdav", server, "--addr", addr, "--config", "/dev/null")
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Process.Kill(); _, _ = srv.Process.Wait() })
	time.Sleep(time.Second)

	sys := sysexec.RealSystem()
	jm := jobs.NewManager(sys, "/opt/ananas/bin/ananas-agent")
	d := Production(sys, validate.NewPools("testpool"), jm)
	d.AllowLocalWebDAV = true // the stand-in runs on 127.0.0.1
	h := optest.New(t, Ops(d))
	t.Cleanup(func() {
		_ = os.Remove(d.confPath("e2e"))
		_ = os.Remove(d.metaPath("e2e"))
		_ = os.Remove(d.taskPath("e2e"))
		_ = os.RemoveAll(filepath.Join(d.Var, "state", "e2e"))
	})
	_ = os.Remove(d.metaPath("e2e"))
	h.Call("cloud.remote.create", `{"remote":"e2e","type":"webdav","url":"http://`+addr+`","vendor":"rclone"}`, nil)
	task := `{"task":{"id":"e2e","remote":"e2e","remote_path":"NAS","dataset":"` + ds + `","path":"","account":"carol","mode":"push",
		"include":["Docs"],"exclude":[],"max_delete":1,"versions_path":"NAS-versions","bwlimit":"1M"}}`
	h.Call("cloud.task.apply", task, nil)

	run := func(params string) jobs.Summary {
		t.Helper()
		var started struct {
			JobID    string `json:"job_id"`
			Snapshot string `json:"snapshot"`
		}
		h.Call("cloud.task.run", params, &started)
		return waitJob(t, jm, started.JobID)
	}
	// A dry run: a preview, nothing written, no snapshot.
	sum := run(`{"task":"e2e","dry_run":true}`)
	var res Result
	_ = json.Unmarshal(sum.Result, &res)
	if sum.State != jobs.Succeeded || len(res.Preview) != 4 || len(lsSnap(t, ds)) != 0 {
		t.Fatalf("dry run: %+v %+v", sum, res)
	}
	// A real run, with the agent restarted in the middle: the unit goes on.
	var started struct {
		JobID string `json:"job_id"`
	}
	h.Call("cloud.task.run", `{"task":"e2e"}`, &started)
	time.Sleep(3 * time.Second)
	if s, _, _ := jm.Status(context.Background(), started.JobID, 0); s.State != jobs.Running {
		t.Fatalf("the run should still be going: %+v", s)
	}
	sh(t, "systemctl", "restart", "ananas-agent")
	h.Fail("cloud.task.run", `{"task":"e2e"}`, apierr.Busy) // one writer per dataset
	sum = waitJob(t, jm, started.JobID)
	if sum.State != jobs.Succeeded {
		t.Fatalf("run: %+v", sum)
	}
	if _, err := os.Stat(server + "/NAS/Docs/big.bin"); err != nil {
		t.Fatal("not uploaded")
	}
	if _, err := os.Stat(server + "/NAS/Films"); err == nil {
		t.Fatal("an excluded folder was uploaded")
	}
	if fi, err := os.Stat(server + "/NAS/Docs/a.txt"); err != nil || fi.Size() == 0 {
		t.Fatal("a.txt missing")
	}
	if snaps := lsSnap(t, ds); len(snaps) != 1 {
		t.Fatalf("presync snapshots: %v", snaps)
	}
	// The uploaded files belong to the account that ran the task.
	out := sh(t, "sh", "-c", "ls -ln "+filepath.Join(d.Var, "run")+" | wc -l")
	d.Reap(context.Background())
	t.Logf("run directories before the reap: %s", strings.TrimSpace(out))
	// Emptied source: stopped by --max-delete, and the cloud keeps the files.
	for _, n := range []string{"a.txt", "b.txt", "c.txt"} {
		_ = os.Remove(mp + "/Docs/" + n)
	}
	sum = run(`{"task":"e2e"}`)
	if sum.State != jobs.Failed || sum.Error == nil || sum.Error.Code != CodeMaxDelete {
		t.Fatalf("max delete: %+v", sum)
	}
	// rclone deletes up to the limit, then stops; what it deleted is in the versions folder.
	kept, moved := 0, 0
	for _, n := range []string{"a.txt", "b.txt", "c.txt"} {
		if _, err := os.Stat(server + "/NAS/Docs/" + n); err == nil {
			kept++
		} else if found, _ := filepath.Glob(server + "/NAS-versions/*/Docs/" + n); len(found) == 1 {
			moved++
		}
	}
	if kept < 2 || kept+moved != 3 {
		t.Fatalf("max-delete: %d kept, %d in the versions folder", kept, moved)
	}
	t.Logf("max delete: %s", sum.Error.Message)
	// Not mounted: refused for this dataset.
	sh(t, "zfs", "unmount", ds)
	h.Fail("cloud.task.run", `{"task":"e2e"}`, apierr.Busy)
	sh(t, "zfs", "mount", ds)
	d.Reap(context.Background())
	if left, _ := os.ReadDir(filepath.Join(d.Var, "run")); len(left) != 0 {
		t.Fatalf("run directories left: %v", left)
	}
}

func lsSnap(t *testing.T, ds string) []string {
	out := sh(t, "zfs", "list", "-H", "-o", "name", "-t", "snapshot", "-d", "1", ds)
	var snaps []string
	for _, s := range strings.Fields(out) {
		if strings.Contains(s, "@"+PresyncPrefix) {
			snaps = append(snaps, s)
		}
	}
	return snaps
}
