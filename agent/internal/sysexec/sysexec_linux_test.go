// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package sysexec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests start real processes. They use a stand-in "zfs" placed in a temporary directory, so they need
// neither ZFS nor root.

func fakeProgram(t *testing.T, name, script string) *Real {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Real{dirs: []string{dir}}
}

// The heart of the exec layer: arguments reach the program verbatim, one per argv slot, and nothing in them
// is interpreted by a shell.
func TestArgumentsAreNeverInterpreted(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "pwned")
	r := fakeProgram(t, "zfs", `for a in "$@"; do printf '[%s]\n' "$a"; done`)
	hostile := []string{
		"; touch " + marker,
		"$(touch " + marker + ")",
		"`touch " + marker + "`",
		"| touch " + marker,
		"&& touch " + marker,
		"a b  c",
		"*",
		"> " + marker,
		"-o",
		"../../etc/passwd",
		"new\nline",
	}
	res, err := r.Run(context.Background(), "zfs", hostile...)
	if err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	for _, a := range hostile {
		want.WriteString("[" + a + "]\n")
	}
	if string(res.Stdout) != want.String() {
		t.Errorf("arguments were altered:\n got %q\nwant %q", res.Stdout, want.String())
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a hostile argument was executed")
	}
}

func TestEnvironmentIsClean(t *testing.T) {
	t.Setenv("ANANAS_SECRET", "leak")
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	r := fakeProgram(t, "zfs", `env; pwd`)
	res, err := r.Run(context.Background(), "zfs")
	if err != nil {
		t.Fatal(err)
	}
	out := string(res.Stdout)
	if strings.Contains(out, "ANANAS_SECRET") || strings.Contains(out, "LD_PRELOAD") {
		t.Errorf("the caller's environment leaked into the program:\n%s", out)
	}
	if !strings.Contains(out, "LC_ALL=C\n") || !strings.Contains(out, "PATH=/usr/sbin:/usr/bin:/sbin:/bin\n") {
		t.Errorf("fixed environment missing:\n%s", out)
	}
	if !strings.HasSuffix(out, "\n/\n") {
		t.Errorf("working directory is not /:\n%s", out)
	}
}

func TestExitStatusAndStderr(t *testing.T) {
	r := fakeProgram(t, "zpool", `echo partial; echo "cannot open 'x': no such pool" >&2; exit 3`)
	res, err := r.Run(context.Background(), "zpool", "status", "x")
	var ee *ExitError
	if !errors.As(err, &ee) || ee.ExitCode != 3 || !strings.Contains(ee.Stderr, "no such pool") {
		t.Fatalf("err = %v", err)
	}
	if string(res.Stdout) != "partial\n" || res.ExitCode != 3 {
		t.Errorf("result = %+v", res)
	}
}

func TestTimeout(t *testing.T) {
	r := fakeProgram(t, "zfs", `sleep 30`)
	r.Timeout = 200 * time.Millisecond
	start := time.Now()
	_, err := r.Run(context.Background(), "zfs")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want deadline exceeded", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("the program was not stopped: %s", time.Since(start))
	}
}

func TestPathIsNotSearched(t *testing.T) {
	// A "zfs" reachable through $PATH but outside the fixed directories must not be used.
	evil := t.TempDir()
	if err := os.WriteFile(filepath.Join(evil, "zfs"), []byte("#!/bin/sh\necho evil\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", evil+":"+os.Getenv("PATH"))
	r := &Real{dirs: []string{t.TempDir()}}
	if _, err := r.Run(context.Background(), "zfs"); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("err = %v, want ErrNotInstalled", err)
	}
}

func TestDirectoriesAndNonExecutablesAreNotPrograms(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "zfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Real{dirs: []string{dir}}).Lookup("zfs"); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("a directory was accepted as a program: %v", err)
	}
}

// A new file takes the group of its directory, a replaced one keeps its own (the NUT files are read as nut).
func TestGroupFor(t *testing.T) {
	groups, _ := os.Getgroups()
	other := -1
	for _, g := range groups {
		if g != os.Getgid() {
			other = g
		}
	}
	if other < 0 {
		t.Skip("the user has no supplementary group")
	}
	dir := t.TempDir()
	if err := os.Chown(dir, -1, other); err != nil {
		t.Fatal(err)
	}
	if gid, ok := groupFor(filepath.Join(dir, "new.conf"), dir); !ok || gid != other {
		t.Fatalf("new file: group %d %v, want the directory's %d", gid, ok, other)
	}
	old := filepath.Join(dir, "old.conf")
	if err := os.WriteFile(old, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(old, -1, os.Getgid()); err != nil {
		t.Fatal(err)
	}
	if gid, ok := groupFor(old, dir); !ok || gid != os.Getgid() {
		t.Fatalf("replaced file: group %d %v, want its own %d", gid, ok, os.Getgid())
	}
	if _, ok := groupFor(filepath.Join(dir, "missing", "x"), filepath.Join(dir, "missing")); ok {
		t.Fatal("a missing directory gives a group")
	}
}
