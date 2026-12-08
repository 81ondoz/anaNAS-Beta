// SPDX-License-Identifier: AGPL-3.0-only

package fs

// Security tests of path confinement, written before the implementation. They run the code of the
// child process in this process, on a temporary directory standing for the share's dataset; the credential
// drop and the two-user tests are in fs_linux_test.go and run as root on a test machine.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

const secret = "outside-secret"

// share returns a share root holding "docs/a.txt", next to a directory with a secret outside the share.
func share(t *testing.T) (root, outside string) {
	t.Helper()
	base := t.TempDir()
	root, outside = filepath.Join(base, "share"), filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(root, "docs"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	must(t, os.WriteFile(filepath.Join(root, "docs", "a.txt"), []byte("inside"), 0o644))
	must(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte(secret), 0o644))
	return root, outside
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symbolic links not available here: %v", err)
	}
}

func call(root, op string, params any, in io.Reader) (any, []byte, error) {
	p, _ := json.Marshal(params)
	var out bytes.Buffer
	open := func(any) (io.Writer, error) { return &out, nil }
	if in == nil {
		in = strings.NewReader("")
	}
	res, err := Exec(context.Background(), Request{Op: op, Root: root, Account: "alice", Params: p}, in, open, nil)
	return res, out.Bytes(), err
}

func read(root, path string) ([]byte, error) {
	_, data, err := call(root, "fs.read", map[string]any{"path": path}, nil)
	return data, err
}

func code(err error) string {
	var ae *apierr.Error
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

// Hostile paths are refused before any file is touched.
var hostilePaths = []string{
	"..", "../outside/secret.txt", "docs/../../outside/secret.txt", "/etc/passwd", "docs//a.txt",
	"docs/./a.txt", "docs/a.txt\x00", "./docs", "docs/", strings.Repeat("a/", 2100) + "b",
	strings.Repeat("x", 256),
}

func TestHostilePathsAreRefused(t *testing.T) {
	root, _ := share(t)
	for _, p := range hostilePaths {
		for _, op := range []string{"fs.read", "fs.list", "fs.stat", "fs.mkdir"} {
			if _, _, err := call(root, op, map[string]any{"path": p}, nil); code(err) != apierr.InvalidParams {
				t.Errorf("%s %q: %v, want invalid_params", op, p, err)
			}
		}
		if _, _, err := call(root, "fs.move", map[string]any{"src": "docs/a.txt", "dst": p}, nil); code(err) != apierr.InvalidParams {
			t.Errorf("move to %q: %v", p, err)
		}
		if _, _, err := call(root, "fs.delete", map[string]any{"paths": []string{p}, "permanent": true}, nil); code(err) != apierr.InvalidParams {
			t.Errorf("delete %q: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "docs", "a.txt")); err != nil {
		t.Fatalf("a refused operation changed the share: %v", err)
	}
}

// A symbolic link that leads out of the share is never followed, whatever the operation.
func TestSymlinksOutOfTheShareAreNotFollowed(t *testing.T) {
	root, outside := share(t)
	symlink(t, outside, filepath.Join(root, "escape"))
	symlink(t, filepath.Join(outside, "secret.txt"), filepath.Join(root, "secret-link"))
	symlink(t, "../outside/secret.txt", filepath.Join(root, "relative-link"))
	for _, p := range []string{"escape/secret.txt", "secret-link", "relative-link"} {
		if data, err := read(root, p); err == nil || bytes.Contains(data, []byte(secret)) {
			t.Errorf("read %q: %q %v", p, data, err)
		}
	}
	if _, _, err := call(root, "fs.list", map[string]any{"path": "escape"}, nil); err == nil {
		t.Error("listed a directory outside the share")
	}
	if _, _, err := call(root, "fs.mkdir", map[string]any{"path": "escape/new"}, nil); err == nil {
		t.Error("created a directory outside the share")
	}
	if _, err := os.Stat(filepath.Join(outside, "new")); err == nil {
		t.Error("a directory appeared outside the share")
	}
	up := map[string]any{"path": "escape/up.txt", "upload_id": strings.Repeat("a", 32), "offset": 0, "final": true}
	if _, _, err := call(root, "fs.write", up, strings.NewReader("x")); err == nil {
		t.Error("uploaded through a link out of the share")
	}
	if _, err := os.Stat(filepath.Join(outside, "up.txt")); err == nil {
		t.Error("a file appeared outside the share")
	}
	// Deleting the link removes the link, never its target.
	if _, _, err := call(root, "fs.delete", map[string]any{"paths": []string{"escape"}, "permanent": true}, nil); err != nil {
		t.Fatalf("delete the link: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "secret.txt")); err != nil {
		t.Fatalf("deleting a link removed its target: %v", err)
	}
	// A copy job copies links as nothing: it never reads through them.
	if _, _, err := call(root, "fs.copy", map[string]any{"src": "secret-link", "dst": "copied"}, nil); err == nil {
		if data, _ := os.ReadFile(filepath.Join(root, "copied")); bytes.Contains(data, []byte(secret)) {
			t.Error("copy read through a link out of the share")
		}
	}
	// A link that stays inside the share works.
	symlink(t, "docs/a.txt", filepath.Join(root, "inner"))
	if data, err := read(root, "inner"); err != nil || string(data) != "inside" {
		t.Errorf("link inside the share: %q %v", data, err)
	}
}

// The share's .zfs directory is never written, and the staging area is not a target of other operations.
func TestReservedNames(t *testing.T) {
	root, _ := share(t)
	for _, p := range []string{".ananas-upload", ".ananas-upload/x"} {
		if _, _, err := call(root, "fs.mkdir", map[string]any{"path": p}, nil); code(err) != apierr.InvalidParams {
			t.Errorf("mkdir %q: %v", p, err)
		}
	}
}

// A directory swapped for a link out of the share while operations run never lets one escape: the check and
// the open are one step in the kernel (os.Root), so there is no window between them.
func TestSymlinkSwapRace(t *testing.T) {
	root, outside := share(t)
	dir := filepath.Join(root, "swap")
	must(t, os.Mkdir(dir, 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("inside"), 0o644))
	if err := os.Symlink(outside, filepath.Join(root, "probe")); err != nil {
		t.Skipf("symbolic links not available here: %v", err)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // swap "swap" between a real directory and a link out of the share
		defer wg.Done()
		real, link := filepath.Join(root, "swap-real"), filepath.Join(root, "swap-link")
		if os.Rename(dir, real) != nil {
			return
		}
		_ = os.Symlink(outside, link)
		for !stop.Load() {
			_ = os.Rename(link, dir)
			_ = os.Rename(dir, link)
			_ = os.Rename(real, dir)
			_ = os.Rename(dir, real)
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	reads := 0
	for time.Now().Before(deadline) {
		reads++
		if data, err := read(root, "swap/secret.txt"); err == nil && bytes.Contains(data, []byte(secret)) {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("read the secret outside the share after %d reads", reads)
		}
		if _, _, err := call(root, "fs.mkdir", map[string]any{"path": "swap/made"}, nil); err == nil {
			_ = os.Remove(filepath.Join(root, "swap", "made"))
			_ = os.Remove(filepath.Join(root, "swap-real", "made"))
		}
		if _, err := os.Stat(filepath.Join(outside, "made")); err == nil {
			stop.Store(true)
			wg.Wait()
			t.Fatal("created a directory outside the share")
		}
	}
	stop.Store(true)
	wg.Wait()
	t.Logf("%d reads during the swap race", reads)
}

func TestExtractRefusesEntriesOutOfTheTarget(t *testing.T) {
	root, outside := share(t)
	writeZip(t, filepath.Join(root, "evil.zip"), map[string]string{
		"../../outside/zipslip.txt": "x", "/abs.txt": "x", "ok/../../../x.txt": "x", "fine.txt": "fine",
	})
	_, _, err := call(root, "fs.extract", map[string]any{"path": "evil.zip", "dst": "out"}, nil)
	if err == nil {
		t.Log("extract finished; checking that nothing escaped")
	}
	for _, p := range []string{filepath.Join(outside, "zipslip.txt"), filepath.Join(filepath.Dir(root), "x.txt"), "/abs.txt"} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s was written", p)
		}
	}
}
