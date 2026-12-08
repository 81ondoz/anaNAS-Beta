// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package cloud

// The rclone behaviours the name, against a simulated remote ("rclone serve webdav" on the
// loopback): --backup-dir keeps a deleted file, --max-delete stops a run on an emptied
// source, a dry run lists its changes, a two-way conflict keeps both versions, a download copies. It needs the
// pinned rclone: ANANAS_RCLONE=/path/to/rclone go test -run Rclone ./agent/ops/cloud (deploy/check.sh does it
// on a test machine). Without it the test skips.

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
)

type sim struct {
	t                          *testing.T
	rclone, home, conf, server string
}

func newSim(t *testing.T) *sim {
	rclone := os.Getenv("ANANAS_RCLONE")
	if rclone == "" {
		t.Skip("ANANAS_RCLONE is not set")
	}
	base := t.TempDir()
	s := &sim{t: t, rclone: rclone, home: base + "/home", server: base + "/cloud"}
	for _, d := range []string{s.home, s.server, base + "/state"} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	cmd := exec.Command(rclone, "serve", "webdav", s.server, "--addr", addr, "--config", "/dev/null")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	for i := 0; i < 50; i++ {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	data, _ := section{"type": "webdav", "url": "http://" + addr, "vendor": "rclone"}.render("sim")
	s.conf = s.home + "/rclone.conf"
	if err := os.WriteFile(s.conf, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *sim) write(dir, name, content string) {
	p := filepath.Join(dir, name)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

func (s *sim) run(t Task, local string, p runParams) (Result, string) {
	s.t.Helper()
	filter := filterRules(t)
	if filter != "" {
		_ = os.WriteFile(s.home+"/filter.txt", []byte(filter), 0o600)
	}
	runs := Runs(t, local, s.conf, s.home, filepath.Dir(s.home)+"/state", filter != "", p, time.Now().UTC())
	end, _ := runJob(s.t, runs, Exec(s.rclone))
	var res Result
	_ = json.Unmarshal(end.Result, &res)
	if end.Error != nil {
		return res, end.Error.Code + ": " + end.Error.Message
	}
	return res, ""
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestRclonePushKeepsVersionsAndStopsAtMaxDelete(t *testing.T) {
	s := newSim(t)
	local := t.TempDir()
	for _, n := range []string{"Docs/a.txt", "Docs/b.txt", "Photos/p.jpg", "Docs/tmp/t.txt", "Films/f.mkv"} {
		s.write(local, n, "v1 "+n)
	}
	tk := Task{ID: "docs", Remote: "sim", RemotePath: "NAS", Mode: "push", MaxDelete: intp(1), VersionsPath: "NAS-versions",
		Include: []string{"Docs", "Photos"}, Exclude: []string{"Docs/tmp"}}
	if _, msg := s.run(tk, local, runParams{}); msg != "" {
		t.Fatal(msg)
	}
	if !exists(s.server+"/NAS/Docs/a.txt") || !exists(s.server+"/NAS/Photos/p.jpg") || exists(s.server+"/NAS/Films") || exists(s.server+"/NAS/Docs/tmp") {
		t.Fatal("the include and exclude lists were not applied")
	}
	// A deleted file ends up in the versions folder.
	_ = os.Remove(local + "/Docs/a.txt")
	if _, msg := s.run(tk, local, runParams{}); msg != "" {
		t.Fatal(msg)
	}
	found, _ := filepath.Glob(s.server + "/NAS-versions/*/Docs/a.txt")
	if exists(s.server+"/NAS/Docs/a.txt") || len(found) != 1 {
		t.Fatalf("versions: %v", found)
	}
	// A dry run lists what it would do and changes nothing.
	_ = os.Remove(local + "/Docs/b.txt")
	res, msg := s.run(tk, local, runParams{DryRun: true})
	if msg != "" || len(res.Preview) == 0 || !exists(s.server+"/NAS/Docs/b.txt") {
		t.Fatalf("dry run: %+v %s", res, msg)
	}
	// The source emptied: two deletions with a limit of one stop the run.
	_ = os.Remove(local + "/Photos/p.jpg")
	res, msg = s.run(tk, local, runParams{})
	if !strings.HasPrefix(msg, CodeMaxDelete) {
		t.Fatalf("max delete: %q %+v", msg, res)
	}
	t.Logf("max delete: %s", msg)
}

func TestRcloneTwoWayConflictKeepsBoth(t *testing.T) {
	s := newSim(t)
	local := t.TempDir()
	s.write(local, "shared.txt", "base")
	for _, n := range []string{"one.txt", "two.txt", "three.txt"} {
		s.write(local, n, n)
	}
	tk := Task{ID: "two", Remote: "sim", RemotePath: "Two", Mode: "bisync", MaxDelete: intp(50), Conflict: "newer"}
	// No folder in the cloud yet: the resync makes it.
	if _, msg := s.run(tk, local, runParams{}); !strings.HasPrefix(msg, CodeResync) {
		t.Fatalf("a first run without resync: %q", msg)
	}
	if _, msg := s.run(tk, local, runParams{Resync: true, ResyncMode: "path1"}); msg != "" {
		t.Fatal(msg)
	}
	s.write(local, "shared.txt", "changed on the NAS")
	time.Sleep(1100 * time.Millisecond)
	// Through the server: rclone serve caches its listings, a file written beside it would go unseen.
	rcat := exec.Command(s.rclone, "--config", s.conf, "rcat", "sim:Two/shared.txt")
	rcat.Stdin = strings.NewReader("changed in the cloud, later")
	if out, err := rcat.CombinedOutput(); err != nil {
		t.Fatalf("rcat: %v %s", err, out)
	}
	res, msg := s.run(tk, local, runParams{})
	if msg != "" {
		t.Fatal(msg)
	}
	entries, _ := os.ReadDir(local)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	t.Logf("after the conflict: %v, reported %v", names, res.Conflicts)
	if len(names) != 5 || len(res.Conflicts) == 0 {
		t.Fatalf("both versions should be kept and the conflict reported: %v %v", names, res.Conflicts)
	}
}

func TestRclonePullCopies(t *testing.T) {
	s := newSim(t)
	local := t.TempDir() + "/Down"
	s.write(s.server, "Cloud/x.txt", "x")
	tk := Task{ID: "down", Remote: "sim", RemotePath: "Cloud", Mode: "pull", MaxDelete: intp(0)}
	if _, msg := s.run(tk, local, runParams{}); msg != "" || !exists(local+"/x.txt") {
		t.Fatalf("pull: %s", msg)
	}
	_ = context.Background
}
