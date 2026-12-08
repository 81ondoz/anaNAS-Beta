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

// collect runs Stream and returns the lines and the error.
func collect(ctx context.Context, r *Real, name string, args ...string) ([]string, error) {
	var lines []string
	err := r.Stream(ctx, name, args, func(b []byte) { lines = append(lines, string(b)) })
	return lines, err
}

func TestStreamHandsOverLines(t *testing.T) {
	r := fakeProgram(t, "journalctl", `printf 'one\ntwo\n\nlast without an end'`)
	lines, err := collect(context.Background(), r, "journalctl")
	if !errors.Is(err, ErrStreamEnded) {
		t.Errorf("a program that ends by itself: %v", err)
	}
	if strings.Join(lines, "|") != "one|two||last without an end" {
		t.Errorf("lines: %q", lines)
	}
}

// The streaming door is the same door: arguments verbatim, no shell, the clean environment, no standard input.
func TestStreamKeepsTheExecModel(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "pwned")
	t.Setenv("ANANAS_SECRET", "leak")
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	r := fakeProgram(t, "journalctl", `for a in "$@"; do printf '[%s]\n' "$a"; done; env | sort; cat; echo stdin-was-empty`)
	hostile := []string{"; touch " + marker, "$(touch " + marker + ")", "`touch " + marker + "`", "| touch " + marker, "a b  c", "*", "-f"}
	lines, err := collect(context.Background(), r, "journalctl", hostile...)
	if !errors.Is(err, ErrStreamEnded) {
		t.Fatal(err)
	}
	var want []string
	for _, a := range hostile {
		want = append(want, "["+a+"]")
	}
	want = append(want, "LANG=C", "LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "PWD=/", "stdin-was-empty")
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("an argument was interpreted by a shell")
	}

	if _, err := collect(context.Background(), r, "bash", "-c", "true"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a program outside the allowlist: %v", err)
	}
	if _, err := collect(context.Background(), r, "journalctl", "a\x00b"); !errors.Is(err, ErrBadArgument) {
		t.Errorf("a NUL byte: %v", err)
	}
	if _, err := collect(context.Background(), r, "zfs"); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("a missing program: %v", err)
	}
}

func TestStreamExitStatusAndBoundedStderr(t *testing.T) {
	r := fakeProgram(t, "journalctl", `echo line; echo "no journal files" >&2; head -c 200000 /dev/zero | tr '\0' e >&2; exit 3`)
	lines, err := collect(context.Background(), r, "journalctl")
	var ee *ExitError
	if !errors.As(err, &ee) || ee.ExitCode != 3 || !strings.HasPrefix(ee.Stderr, "no journal files") || len(ee.Stderr) > maxStreamStderr {
		t.Errorf("exit: %v (%d bytes of stderr)", err, len(ee.Stderr))
	}
	if len(lines) != 1 || lines[0] != "line" {
		t.Errorf("lines: %q", lines)
	}
}

// A line longer than the read buffer arrives whole; one beyond the limit is dropped and the next still arrives.
func TestStreamLongLines(t *testing.T) {
	r := fakeProgram(t, "journalctl", `head -c 150000 /dev/zero | tr '\0' x; echo; head -c 2200000 /dev/zero | tr '\0' y; echo; echo after`)
	lines, err := collect(context.Background(), r, "journalctl")
	if !errors.Is(err, ErrStreamEnded) {
		t.Fatal(err)
	}
	if len(lines) != 2 || len(lines[0]) != 150000 || strings.Trim(lines[0], "x") != "" || lines[1] != "after" {
		t.Errorf("%d lines, lengths %d ...", len(lines), len(lines[0]))
	}
}

// A slow reader loses nothing: the program waits on its pipe.
func TestStreamBackPressure(t *testing.T) {
	r := fakeProgram(t, "journalctl", `i=0; while [ $i -lt 20000 ]; do echo "line $i"; i=$((i+1)); done`)
	n := 0
	err := r.Stream(context.Background(), "journalctl", nil, func(b []byte) {
		if n == 0 {
			time.Sleep(300 * time.Millisecond)
		}
		if string(b) != "line "+itoa(n) {
			t.Fatalf("line %d: %q", n, b)
		}
		n++
	})
	if !errors.Is(err, ErrStreamEnded) || n != 20000 {
		t.Errorf("%d lines, %v", n, err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// The context ends a reader that would run for ever: asked first, killed when it does not listen.
func TestStreamEndsWithItsContext(t *testing.T) {
	for name, script := range map[string]string{
		"listens": `echo ready; exec sleep 600`,
		"ignores": `trap '' TERM; echo ready; while :; do sleep 600 & wait; done`,
	} {
		t.Run(name, func(t *testing.T) {
			r := fakeProgram(t, "journalctl", script)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			start := time.Now()
			err := r.Stream(ctx, "journalctl", nil, func(b []byte) {
				if string(b) == "ready" {
					cancel()
				}
			})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("error: %v", err)
			}
			if d := time.Since(start); d > 15*time.Second {
				t.Errorf("took %v to end", d)
			}
		})
	}
}
