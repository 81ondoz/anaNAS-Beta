// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package ios

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/81ondoz/ananas/agent/ops/fs"
)

// PrepareRoot gives the folder itself to the account (the test's own, so it runs without root) and never a
// symbolic link, a file or root.
func TestPrepareRootOwnsTheFolderAndFollowsNoLink(t *testing.T) {
	self := fs.Cred{UID: os.Getuid(), GID: os.Getgid()}
	if self.UID == 0 || self.GID == 0 {
		self = fs.Cred{UID: 65534, GID: 65534} // root may give it to nobody
	}
	dir := filepath.Join(t.TempDir(), "ds")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := PrepareRoot(dir, self); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	if fi.Mode().Perm() != 0o700 || int(st.Uid) != self.UID || int(st.Gid) != self.GID {
		t.Fatalf("mode %v owner %d:%d", fi.Mode().Perm(), st.Uid, st.Gid)
	}

	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := PrepareRoot(link, self); err == nil {
		t.Fatal("a symbolic link was followed")
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o755 {
		t.Fatalf("the link's target changed: %v", fi.Mode().Perm())
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := PrepareRoot(file, self); err == nil {
		t.Fatal("a file was accepted as the dataset folder")
	}
	if err := PrepareRoot(dir, fs.Cred{UID: 0, GID: 0}); err == nil {
		t.Fatal("the folder was given to root")
	}
}
