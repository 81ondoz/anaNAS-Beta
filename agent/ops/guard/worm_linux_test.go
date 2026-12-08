// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package guard

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func flagsOf(t *testing.T, p string) uint32 {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	v, err := unix.IoctlGetUint32(int(f.Fd()), unix.FS_IOC_GETFLAGS)
	if err != nil {
		t.Skipf("the file system has no inode flags: %v", err)
	}
	return v
}

func clearImmutable(p string) {
	f, err := os.Open(p)
	if err != nil {
		return
	}
	defer f.Close()
	if v, err := unix.IoctlGetUint32(int(f.Fd()), unix.FS_IOC_GETFLAGS); err == nil {
		_ = unix.IoctlSetPointerInt(int(f.Fd()), unix.FS_IOC_SETFLAGS, int(v&^fsImmutableFL))
	}
}

// The sweep sets the immutable flag on the files of the folder whose grace is over, and on nothing else: not on
// newer files, folders, canaries, the recycle bin or what is outside the folder. Root only (CAP_LINUX_IMMUTABLE).
func TestLockTreeSetsTheImmutableFlag(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	dir := t.TempDir()
	files := []string{"keep/old.txt", "keep/sub/old2.txt", "keep/new.txt", "free/c.txt", ".recycle/alice/keep/r.txt",
		"keep/!ananas-canary-do-not-touch.txt"}
	for _, f := range files {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { clearImmutable(p) })
	}
	_ = flagsOf(t, filepath.Join(dir, "keep/old.txt"))
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "keep", "link")); err != nil {
		t.Fatal(err)
	}
	// Seen two hours later with a one-hour grace: every file of keep is past it.
	later := time.Now().Add(2 * time.Hour)
	n, errs := lockTree(context.Background(), dir, "keep", time.Hour, later, time.Time{})
	if n != 4 || len(errs) != 0 { // old, old2, new and the file named like a canary below the root (not a canary)
		t.Fatalf("locked %d, errors %v", n, errs)
	}
	for f, want := range map[string]bool{"keep/old.txt": true, "keep/sub/old2.txt": true, "keep/new.txt": true,
		"free/c.txt": false, "keep/!ananas-canary-do-not-touch.txt": true} {
		if got := flagsOf(t, filepath.Join(dir, f))&fsImmutableFL != 0; got != want {
			t.Errorf("%s immutable = %v, want %v", f, got, want)
		}
	}
	if flagsOf(t, filepath.Join(dir, "keep"))&fsImmutableFL != 0 {
		t.Error("a folder was locked")
	}
	// The kernel now refuses even root.
	if err := os.Remove(filepath.Join(dir, "keep/old.txt")); !errors.Is(err, syscall.EPERM) {
		t.Errorf("remove a locked file: %v", err)
	}
	// Run again: nothing more to lock.
	if n, _ := lockTree(context.Background(), dir, "keep", time.Hour, later, time.Time{}); n != 0 {
		t.Errorf("second sweep locked %d", n)
	}
}
