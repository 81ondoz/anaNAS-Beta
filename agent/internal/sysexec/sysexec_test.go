// SPDX-License-Identifier: AGPL-3.0-only

package sysexec

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestLookupOnlyAllowsListedPrograms(t *testing.T) {
	r := NewReal()
	for _, name := range []string{"sh", "bash", "rm", "dd", "curl", "/bin/sh", "../bin/sh", "zfs/../sh", "zfs ", " zfs",
		"zfs;id", "ZFS", ""} {
		if _, err := r.Lookup(name); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("Lookup(%q) = %v, want ErrNotAllowed", name, err)
		}
		if _, err := r.Run(context.Background(), name, "-c", "id"); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("Run(%q) = %v, want ErrNotAllowed", name, err)
		}
	}
}

func TestLookupMissingProgram(t *testing.T) {
	r := &Real{dirs: []string{t.TempDir()}}
	if _, err := r.Lookup("zfs"); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("Lookup = %v, want ErrNotInstalled", err)
	}
	if _, err := r.Run(context.Background(), "zfs", "list"); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("Run = %v, want ErrNotInstalled", err)
	}
}

func TestNoShellInTheAllowlist(t *testing.T) {
	for _, p := range Programs {
		switch p {
		case "sh", "bash", "dash", "zsh", "env", "sudo", "su", "python3", "perl", "xargs", "find", "ssh":
			t.Errorf("%q must never be in the allowlist: it can run arbitrary commands", p)
		}
	}
}

func TestCheckArgs(t *testing.T) {
	if err := CheckArgs([]string{"list", "-Hp", "a b", "$(id)", ";"}); err != nil {
		t.Errorf("ordinary strings are data, not syntax: %v", err)
	}
	if err := CheckArgs([]string{"ok", "bad\x00arg"}); !errors.Is(err, ErrBadArgument) {
		t.Errorf("NUL byte accepted: %v", err)
	}
}

func TestFake(t *testing.T) {
	f := NewFake().
		On("out\n", "zfs", "list", "-H").
		OnExit(1, "cannot open 'x': dataset does not exist\n", "zfs", "list", "x").
		OnMissing("testparm")

	res, err := f.Run(context.Background(), "zfs", "list", "-H")
	if err != nil || string(res.Stdout) != "out\n" {
		t.Errorf("res=%q err=%v", res.Stdout, err)
	}
	var ee *ExitError
	if _, err := f.Run(context.Background(), "zfs", "list", "x"); !errors.As(err, &ee) || ee.ExitCode != 1 ||
		!strings.Contains(ee.Error(), "does not exist") {
		t.Errorf("err = %v", err)
	}
	if _, err := f.Run(context.Background(), "testparm", "-s"); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("err = %v", err)
	}
	// Arguments are matched exactly: "list -H" joined differently is another command.
	if _, err := f.Run(context.Background(), "zfs", "list -H"); err == nil {
		t.Error("an undeclared command succeeded")
	}
	if _, err := f.Run(context.Background(), "zfs", "list", "-H", "extra"); err == nil {
		t.Error("an undeclared command succeeded")
	}
	if calls := f.Calls(); len(calls) != 5 || calls[0].String() != "zfs list -H" {
		t.Errorf("calls = %v", calls)
	}
}

func TestReadFile(t *testing.T) {
	files := fstest.MapFS{"etc/exports": {Data: []byte("0123456789")}}
	if data, err := ReadFile(files, "/etc/exports", 10); err != nil || string(data) != "0123456789" {
		t.Errorf("data=%q err=%v", data, err)
	}
	if _, err := ReadFile(files, "etc/exports", 9); err == nil {
		t.Error("file over the limit was read")
	}
	for _, name := range []string{"../etc/exports", "etc/../etc/exports", "//etc/exports", "etc/missing"} {
		if _, err := ReadFile(files, name, 100); err == nil {
			t.Errorf("ReadFile(%q) succeeded", name)
		}
	}
}

func TestFirstLine(t *testing.T) {
	if got := FirstLine("\n  \n first \nsecond\n"); got != "first" {
		t.Errorf("got %q", got)
	}
	if got := FirstLine(strings.Repeat("x", 1000)); len(got) != 300 {
		t.Errorf("len = %d", len(got))
	}
	if got := FirstLine(""); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestWithTimeoutOverridesDefault(t *testing.T) {
	ctx := context.Background()
	if got := timeoutFor(ctx, defaultTimeout); got != defaultTimeout {
		t.Errorf("no value: %v", got)
	}
	if got := timeoutFor(WithTimeout(ctx, time.Minute), defaultTimeout); got != time.Minute {
		t.Errorf("with value: %v", got)
	}
	if got := timeoutFor(WithTimeout(ctx, 0), defaultTimeout); got != defaultTimeout {
		t.Errorf("zero value: %v", got)
	}
}

func TestCheckEnvRefusesLoaderAndPathVariables(t *testing.T) {
	if err := CheckEnv([]string{"PASSWD_FD=0", "KRB5CCNAME=MEMORY:x"}); err != nil {
		t.Fatalf("CheckEnv refused plain variables: %v", err)
	}
	for _, bad := range []string{"PATH=/tmp", "LD_PRELOAD=/tmp/x.so", "LC_ALL=xx", "LANG=xx", "lower=1", "A", "=1",
		"PASSWD_FD=0\nX=1", "GCONV_PATH_IS_FINE_BUT_TOO_LONG_NAME_HERE=1"} {
		if err := CheckEnv([]string{bad}); err == nil {
			t.Errorf("CheckEnv accepted %q", bad)
		}
	}
	f := NewFake().On("", "net", "ads", "join")
	if _, err := f.Run(WithEnv(context.Background(), "LD_PRELOAD=/x"), "net", "ads", "join"); err == nil {
		t.Fatal("the fake ran a command with a refused variable")
	}
}

func TestAllowAddsProgramsOnce(t *testing.T) {
	before := append([]string(nil), Programs...)
	t.Cleanup(func() { Programs = before })
	Allow("wbinfo", "wbinfo")
	n := 0
	for _, p := range Programs {
		if p == "wbinfo" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("wbinfo listed %d times", n)
	}
}
