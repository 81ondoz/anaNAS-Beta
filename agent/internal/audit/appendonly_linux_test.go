// SPDX-License-Identifier: AGPL-3.0-only

package audit

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestAppendOnly sets the attribute where the test can (root on a file system that has it) and proves the
// trail can then only grow: a truncating open and a rewrite in place are refused, an append still works, and
// a second call is a no-op. Without root it must fail with EPERM and leave the file as it was.
func TestAppendOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Clear the attribute so the temporary directory can be removed.
		var flags int32
		if ioctl(l.f.Fd(), fsIocGetFlags, &flags) == nil && flags&fsAppendFl != 0 {
			flags &^= fsAppendFl
			_ = ioctl(l.f.Fd(), fsIocSetFlags, &flags)
		}
		l.Close()
	})
	if err := l.Log(Entry{Op: "first"}); err != nil {
		t.Fatal(err)
	}

	err = l.AppendOnly()
	switch {
	case errors.Is(err, ErrAppendOnlyUnsupported):
		t.Skip("the test directory's file system has no append-only attribute")
	case os.Geteuid() != 0:
		if !errors.Is(err, syscall.EPERM) {
			t.Fatalf("AppendOnly without root = %v, want EPERM", err)
		}
		if on, _ := l.IsAppendOnly(); on {
			t.Fatal("attribute set without root")
		}
		return
	case err != nil:
		t.Fatalf("AppendOnly as root: %v", err)
	}

	if on, err := l.IsAppendOnly(); err != nil || !on {
		t.Fatalf("IsAppendOnly = %v, %v", on, err)
	}
	if err := l.AppendOnly(); err != nil {
		t.Fatalf("second AppendOnly: %v", err)
	}
	if f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0); err == nil {
		f.Close()
		t.Fatal("a truncating open of an append-only log succeeded")
	}
	if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
		f.Close()
		t.Fatal("a non-append write open of an append-only log succeeded")
	}
	if err := os.Remove(path); err == nil {
		t.Fatal("an append-only log was removed")
	}
	if err := l.Log(Entry{Op: "second"}); err != nil {
		t.Fatalf("append after +a: %v", err)
	}
}
