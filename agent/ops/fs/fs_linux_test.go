// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package fs

// These tests start the real child process with dropped credentials, so they need root: run them on a test machine
// with "sudo ./fs.test -test.run Linux" (cross-compiled with GOOS=linux go test -c). As another user they skip.
// Accounts are plain numbers: no host account is created.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "fs-child" { // the test binary stands in for ananas-agent
		os.Exit(ChildMain(os.Getenv(EnvRequest), os.Stdin, os.Stdout))
	}
	os.Exit(m.Run())
}

var (
	alice = Cred{UID: 64001, GID: 64000, Groups: []int{64000, 64100}} // member of the share group 64100
	bob   = Cred{UID: 64002, GID: 64000, Groups: []int{64000}}
)

func needRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root (a test machine)")
	}
}

// shareOnDisk is a share root like smb.share.prepare makes it: root-owned, group 64100, mode 0770.
func shareOnDisk(t *testing.T) string {
	base, err := os.MkdirTemp("/var/tmp", "ananas-fs-")
	must(t, err)
	t.Cleanup(func() { os.RemoveAll(base) })
	must(t, os.Chmod(base, 0o755))
	root := filepath.Join(base, "share")
	must(t, os.Mkdir(root, 0o770))
	must(t, os.Chown(root, 0, 64100))
	must(t, os.Chmod(root, 0o2770))
	return root
}

func spawn(t *testing.T, c Cred, root, op string, params any, in io.Reader) (any, []byte, error) {
	t.Helper()
	exe, err := os.Executable()
	must(t, err)
	p, _ := json.Marshal(params)
	var out bytes.Buffer
	open := func(any) (io.Writer, error) { return &out, nil }
	res, err := SpawnChild(exe)(context.Background(), c, Request{Op: op, Root: root, Account: "alice", Params: p}, in, open)
	return res, out.Bytes(), err
}

func TestLinuxChildRunsAsTheAccount(t *testing.T) {
	needRoot(t)
	root := shareOnDisk(t)
	_, _, err := spawn(t, alice, root, "fs.mkdir", map[string]any{"path": "made"}, nil)
	must(t, err)
	st, err := os.Stat(filepath.Join(root, "made"))
	must(t, err)
	if sys := st.Sys().(*syscall.Stat_t); sys.Uid != 64001 {
		t.Fatalf("created by uid %d, want 64001", sys.Uid)
	}
	up := map[string]any{"path": "f.txt", "upload_id": strings.Repeat("c", 32), "offset": 0, "final": true}
	_, _, err = spawn(t, alice, root, "fs.write", up, strings.NewReader("data"))
	must(t, err)
	st, err = os.Stat(filepath.Join(root, "f.txt"))
	must(t, err)
	if sys := st.Sys().(*syscall.Stat_t); sys.Uid != 64001 || st.Mode().Perm()&0o007 != 0 {
		t.Fatalf("uploaded file: uid %d mode %v", sys.Uid, st.Mode())
	}
}

func TestLinuxTwoUsers(t *testing.T) {
	needRoot(t)
	root := shareOnDisk(t)
	_, _, err := spawn(t, alice, root, "fs.write", map[string]any{"path": "mine.txt", "upload_id": strings.Repeat("d", 32), "offset": 0, "final": true}, strings.NewReader("alice only"))
	must(t, err)
	if _, _, err := spawn(t, alice, root, "fs.list", map[string]any{"path": ""}, nil); err != nil {
		t.Fatalf("alice cannot list her share: %v", err)
	}
	for _, op := range []struct {
		name   string
		params map[string]any
	}{
		{"fs.list", map[string]any{"path": ""}},
		{"fs.read", map[string]any{"path": "mine.txt"}},
		{"fs.stat", map[string]any{"path": "mine.txt"}},
		{"fs.mkdir", map[string]any{"path": "bob"}},
		{"fs.delete", map[string]any{"paths": []string{"mine.txt"}, "permanent": true}},
		{"fs.move", map[string]any{"src": "mine.txt", "dst": "stolen.txt"}},
	} {
		_, data, err := spawn(t, bob, root, op.name, op.params, nil)
		if err == nil || code(err) != "forbidden" || bytes.Contains(data, []byte("alice only")) {
			t.Errorf("bob %s: %v %q, want forbidden", op.name, err, data)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "mine.txt")); err != nil {
		t.Fatalf("bob changed the share: %v", err)
	}
}

func TestLinuxNoHostFilesThroughTheShare(t *testing.T) {
	needRoot(t)
	root := shareOnDisk(t)
	must(t, os.Symlink("/etc/shadow", filepath.Join(root, "shadow")))
	must(t, os.Symlink("/root", filepath.Join(root, "rootdir")))
	for _, p := range []string{"shadow", "rootdir/.bashrc"} {
		if _, data, err := spawn(t, alice, root, "fs.read", map[string]any{"path": p}, nil); err == nil || len(data) > 0 {
			t.Errorf("read %s: %v (%d bytes)", p, err, len(data))
		}
	}
	// Even a root of "/" given by a buggy agent yields only what the account may read.
	if _, data, err := spawn(t, alice, "/", "fs.read", map[string]any{"path": "etc/shadow"}, nil); err == nil || len(data) > 0 {
		t.Errorf("read /etc/shadow as the account: %v", err)
	}
}

func TestLinuxRootIsRefused(t *testing.T) {
	needRoot(t)
	root := shareOnDisk(t)
	for _, c := range []Cred{{UID: 0, GID: 64000}, {UID: 64001, GID: 0}, {UID: 64001, GID: 64000, Groups: []int{0}}} {
		if _, _, err := spawn(t, c, root, "fs.list", map[string]any{"path": ""}, nil); err == nil {
			t.Errorf("ran with %+v", c)
		}
	}
}
