// SPDX-License-Identifier: AGPL-3.0-only

package fs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// wormChild is the child of an fs operation on a share with "docs/a.txt" and "keep/old.txt", seen at a time after
// the given offset from now (the files' change time).
func wormChild(t *testing.T, after time.Duration, rules ...WormRule) (*child, string) {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{"docs", "keep/sub", "free"} {
		must(t, os.MkdirAll(filepath.Join(dir, d), 0o755))
	}
	for _, f := range []string{"docs/a.txt", "keep/old.txt", "keep/sub/b.txt", "free/c.txt"} {
		must(t, os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644))
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	at := time.Now().Add(after)
	return &child{ctx: context.Background(), root: root, account: "alice", worm: rules,
		clock: func() time.Time { return at }}, dir
}

func runOp(x *child, op, raw string) error {
	var p params
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return err
	}
	_, err := x.run(op, p, nil, nil)
	return fail(err)
}

func isWorm(err error) bool {
	var ae *apierr.Error
	return errors.As(err, &ae) && ae.Code == apierr.Forbidden && strings.Contains(ae.Message, "write-once")
}

// After the grace period a write-once file cannot be changed, renamed, moved or deleted through the Files app; a
// folder holding one cannot be moved or deleted; new files can still be added.
func TestWormRefusesChangesAfterTheGrace(t *testing.T) {
	x, dir := wormChild(t, 2*time.Hour, WormRule{Folder: "keep", GraceSeconds: 3600})
	for _, c := range []struct{ op, params string }{
		{"fs.delete", `{"paths":["keep/old.txt"]}`},
		{"fs.delete", `{"paths":["keep/old.txt"],"permanent":true}`},
		{"fs.delete", `{"paths":["keep/sub"],"permanent":true}`},
		{"fs.move", `{"src":"keep/old.txt","dst":"free/x.txt"}`},
		{"fs.move", `{"src":"free/c.txt","dst":"keep/old.txt","overwrite":true}`},
		{"fs.move", `{"src":"keep","dst":"free/keep"}`}, // the write-once folder itself
		{"fs.copy", `{"src":"free/c.txt","dst":"keep/old.txt","overwrite":true}`},
	} {
		if err := runOp(x, c.op, c.params); !isWorm(err) {
			t.Errorf("%s %s: %v, want the write-once refusal", c.op, c.params, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "keep/old.txt")); err != nil {
		t.Fatal("the locked file is gone")
	}
	// New files and other folders are free.
	if err := runOp(x, "fs.copy", `{"src":"free/c.txt","dst":"keep/new.txt"}`); err != nil {
		t.Errorf("adding a file: %v", err)
	}
	if err := runOp(x, "fs.mkdir", `{"path":"keep/later"}`); err != nil {
		t.Errorf("adding a folder: %v", err)
	}
	if err := runOp(x, "fs.delete", `{"paths":["free/c.txt"],"permanent":true}`); err != nil {
		t.Errorf("outside the rule: %v", err)
	}
}

func TestWormAllowsChangesInTheGrace(t *testing.T) {
	x, _ := wormChild(t, 10*time.Minute, WormRule{GraceSeconds: 3600}) // the whole share, 10 minutes in
	if err := runOp(x, "fs.move", `{"src":"docs/a.txt","dst":"docs/b.txt"}`); err != nil {
		t.Errorf("rename in the grace: %v", err)
	}
	if err := runOp(x, "fs.delete", `{"paths":["docs/b.txt"],"permanent":true}`); err != nil {
		t.Errorf("delete in the grace: %v", err)
	}
	// The whole share: once the grace is over, everything below the root is locked.
	x, _ = wormChild(t, 2*time.Hour, WormRule{GraceSeconds: 3600})
	if err := runOp(x, "fs.delete", `{"paths":["free"],"permanent":true}`); !isWorm(err) {
		t.Errorf("whole share: %v", err)
	}
	// The recycle bin of the account is outside every rule (the Files app can always empty it).
	if !wormExempt(RecycleDir+"/alice/x") || !wormExempt(".zfs/snapshot/a/x") || wormExempt("docs") {
		t.Error("exempt names")
	}
}

func TestWormFolderAndItsParentsCannotMove(t *testing.T) {
	x, _ := wormChild(t, time.Minute, WormRule{Folder: "keep/sub", GraceSeconds: 3600})
	for _, p := range []string{`{"src":"keep","dst":"moved"}`, `{"src":"keep/sub","dst":"moved"}`} {
		if err := runOp(x, "fs.move", p); err == nil || !strings.Contains(err.Error(), "write-once folder") {
			t.Errorf("move %s: %v", p, err)
		}
	}
	if err := runOp(x, "fs.move", `{"src":"docs","dst":"moved"}`); err != nil {
		t.Errorf("an unrelated folder: %v", err)
	}
}

// fs.restore copies chosen paths back from .zfs/snapshot/<name>, replacing what is there and recreating what is gone;
// a path that fails is reported and the others go on.
func TestRestoreFromSnapshot(t *testing.T) {
	x, dir := wormChild(t, 0)
	snap := filepath.Join(dir, ".zfs", "snapshot", "ananas-guard-g1-1")
	must(t, os.MkdirAll(filepath.Join(snap, "docs", "deep"), 0o755))
	must(t, os.WriteFile(filepath.Join(snap, "docs", "a.txt"), []byte("clean"), 0o644))
	must(t, os.WriteFile(filepath.Join(snap, "docs", "deep", "gone.txt"), []byte("was here"), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "docs", "a.txt"), []byte("ENCRYPTED"), 0o644))

	res, err := x.run("fs.restore", params{Snapshot: "ananas-guard-g1-1", Paths: []string{"docs", "nothere"}}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "1 of 2") {
		t.Errorf("error %v", err)
	}
	if m := res.(map[string]any); m["files"] != 2 || len(m["failed"].([]string)) != 1 {
		t.Errorf("result %v", m)
	}
	for f, want := range map[string]string{"docs/a.txt": "clean", "docs/deep/gone.txt": "was here"} {
		if got, _ := os.ReadFile(filepath.Join(dir, f)); string(got) != want {
			t.Errorf("%s = %q, want %q", f, got, want)
		}
	}
	for _, p := range []params{
		{Snapshot: "../x", Paths: []string{"docs"}},
		{Snapshot: "ananas-guard-g1-1", Paths: []string{"../outside"}},
		{Snapshot: "ananas-guard-g1-1", Paths: []string{".zfs/snapshot"}},
		{Snapshot: "ananas-guard-g1-1"},
		{Snapshot: "missing", Paths: []string{"docs"}},
	} {
		if _, err := x.run("fs.restore", p, nil, nil); err == nil {
			t.Errorf("accepted %+v", p)
		}
	}
}
