// SPDX-License-Identifier: AGPL-3.0-only

//go:build unix

package jobs

import (
	"context"
	"encoding/base64"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

// reader plays systemd: for a unit with StandardInput=file:<fifo> it opens the FIFO for reading, as the service
// manager does when it sets up the unit, and keeps what it read.
type reader struct {
	runner
	open bool // false: the unit never opens its input
	mu2  sync.Mutex
	got  map[string]string
	done chan struct{}
}

func (r *reader) Run(ctx context.Context, name string, args ...string) (sysexec.Result, error) {
	if name == "systemd-run" && r.open {
		for _, a := range args {
			if path, ok := strings.CutPrefix(a, "--property=StandardInput=file:"); ok {
				go func() {
					defer close(r.done)
					f, err := os.Open(path)
					if err != nil {
						return
					}
					data, _ := io.ReadAll(f)
					_ = f.Close()
					r.mu2.Lock()
					r.got[path] = string(data)
					r.mu2.Unlock()
				}()
			}
		}
	}
	return r.runner.Run(ctx, name, args...)
}

func newInputManager(t *testing.T, open bool) (*Manager, *reader) {
	t.Helper()
	r := &reader{runner: runner{active: map[string]bool{}}, open: open, got: map[string]string{}, done: make(chan struct{})}
	dir := t.TempDir()
	m := &Manager{Sys: sysexec.System{Exec: r}, Dir: dir + "/spec", LogDir: dir + "/log", InDir: dir + "/in",
		Exe: "/opt/ananas/bin/ananas-agent", Now: time.Now, InTimeout: 500 * time.Millisecond}
	return m, r
}

// The input reaches the unit through a FIFO that systemd opens: never in the unit's arguments, its environment
// or the saved specification, and no file is left behind once Start returns.
func TestStartGivesStdinThroughAFIFOOnly(t *testing.T) {
	const secret = "Stdin-Secret-91"
	m, r := newInputManager(t, true)
	s := spec("tank/backup/ios/x")
	s.Stdin = []byte(secret + "\n")
	sum, err := m.Start(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	<-r.done
	if len(r.got) != 1 {
		t.Fatalf("the unit read %d inputs", len(r.got))
	}
	for path, data := range r.got {
		if data != secret+"\n" {
			t.Fatalf("input %q", data)
		}
		if !strings.HasPrefix(path, m.InDir+"/") {
			t.Fatalf("FIFO outside the input directory: %s", path)
		}
	}
	entries, err := os.ReadDir(m.InDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("the input directory keeps %v (%v)", entries, err)
	}
	if fi, err := os.Stat(m.InDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("input directory mode %v %v", fi.Mode().Perm(), err)
	}
	for _, call := range r.calls {
		for _, a := range call {
			plain := a
			if v, ok := strings.CutPrefix(a, "--setenv="+EnvSpec+"="); ok {
				data, _ := base64.StdEncoding.DecodeString(v)
				plain = string(data)
			}
			if strings.Contains(plain, secret) {
				t.Fatalf("the input is on the command line or in the environment: %q", a)
			}
		}
	}
	saved, err := os.ReadFile(m.specPath(sum.ID))
	if err != nil || strings.Contains(string(saved), secret) {
		t.Fatalf("the specification file carries the input (%v)", err)
	}
	if strings.Contains(string(saved), "stdin") || strings.Contains(string(saved), "Stdin") {
		t.Fatalf("the specification names an input: %s", saved)
	}
}

// A unit that never opens its input is stopped and forgotten: it cannot run without it, and no FIFO stays.
func TestStartStopsAUnitThatNeverTakesItsInput(t *testing.T) {
	m, r := newInputManager(t, false)
	s := spec("tank/backup/ios/x")
	s.Stdin = []byte("x\n")
	if _, err := m.Start(context.Background(), s); code(err) != "exec_failed" {
		t.Fatalf("Start: %v", err)
	}
	stopped := false
	for _, c := range r.calls {
		if c[0] == "systemctl" && c[1] == "stop" {
			stopped = true
		}
	}
	if !stopped {
		t.Fatal("the unit was not stopped")
	}
	if entries, _ := os.ReadDir(m.InDir); len(entries) != 0 {
		t.Fatalf("the input directory keeps %v", entries)
	}
	if specs, _ := m.specs(); len(specs) != 0 {
		t.Fatalf("the job is still listed: %+v", specs)
	}
}

// A job without input gets no FIFO and no StandardInput property; an input directory open to others is refused.
func TestStartInputRules(t *testing.T) {
	m, r := newInputManager(t, true)
	if _, err := m.Start(context.Background(), spec("tank/a")); err != nil {
		t.Fatal(err)
	}
	for _, a := range r.calls[0] {
		if strings.Contains(a, "StandardInput") {
			t.Fatalf("a job without input got %q", a)
		}
	}
	if err := os.MkdirAll(m.InDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(m.InDir, 0o755); err != nil {
		t.Fatal(err)
	}
	s := spec("tank/b")
	s.Stdin = []byte("x\n")
	if _, err := m.Start(context.Background(), s); code(err) != "internal" {
		t.Fatalf("an open input directory: %v", err)
	}
	m.InDir = ""
	if _, err := m.Start(context.Background(), s); code(err) != "internal" {
		t.Fatalf("no input directory: %v", err)
	}
}
