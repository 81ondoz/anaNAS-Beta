// SPDX-License-Identifier: AGPL-3.0-only

package jobs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

// runner answers systemd-run and systemctl like a host where every started unit stays active until stopped.
type runner struct {
	mu     sync.Mutex
	active map[string]bool
	calls  [][]string
	fail   bool
}

func (r *runner) Run(_ context.Context, name string, args ...string) (sysexec.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string{name}, args...))
	switch {
	case name == "systemd-run" && r.fail:
		return sysexec.Result{}, &sysexec.ExitError{Name: name, ExitCode: 1}
	case name == "systemd-run":
		r.active[strings.TrimPrefix(args[0], "--unit=")] = true
	case name == "systemctl" && args[0] == "stop":
		delete(r.active, args[1])
	case name == "systemctl" && args[0] == "is-active":
		if r.active[args[1]] {
			return sysexec.Result{Stdout: []byte("active\n")}, nil
		}
		return sysexec.Result{Stdout: []byte("inactive\n")}, &sysexec.ExitError{Name: name, ExitCode: 3}
	}
	return sysexec.Result{}, nil
}

func newManager(t *testing.T) (*Manager, *runner) {
	r := &runner{active: map[string]bool{}}
	dir := t.TempDir()
	m := &Manager{Sys: sysexec.System{Exec: r}, Dir: dir + "/spec", LogDir: dir + "/log", Exe: "/opt/ananas/bin/ananas-agent", Now: time.Now}
	return m, r
}

func spec(ds string) Spec {
	return Spec{Kind: "fs.copy", Dataset: ds, Account: "alice", UID: 2001, GID: 2000, Groups: []int{2000, 2005}, Root: "/tank/" + ds}
}

func code(err error) string {
	var ae *apierr.Error
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

func TestStartRunsAsTheAccountInATransientUnit(t *testing.T) {
	m, r := newManager(t)
	sum, err := m.Start(context.Background(), spec("tank/a"))
	if err != nil || sum.State != Running || !ValidID(sum.ID) {
		t.Fatalf("start: %+v %v", sum, err)
	}
	args := strings.Join(r.calls[0], " ")
	for _, want := range []string{"systemd-run --unit=ananas-job-" + sum.ID + ".service", "--uid=2001", "--gid=2000",
		"SupplementaryGroups=2000 2005", "NoNewPrivileges=yes", "MemoryMax=", "/opt/ananas/bin/ananas-agent fs-job"} {
		if !strings.Contains(args, want) {
			t.Errorf("systemd-run lacks %q: %s", want, args)
		}
	}
	// The specification travels base64-encoded, so no "$" or "%" reaches systemd.
	env := r.calls[0][len(r.calls[0])-3]
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(env, "--setenv="+EnvSpec+"="))
	var got Spec
	if err != nil || json.Unmarshal(raw, &got) != nil || got.ID != sum.ID || got.UID != 2001 {
		t.Fatalf("spec in the environment: %q", env)
	}
	if st, _ := os.Stat(m.specPath(sum.ID)); st == nil || st.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Errorf("spec file missing or readable by others")
	}
}

func TestOneJobPerDataset(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	first, err := m.Start(ctx, spec("tank/a"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(ctx, spec("tank/a")); code(err) != apierr.Busy {
		t.Fatalf("second job on the same dataset: %v, want busy", err)
	}
	if _, err := m.Start(ctx, spec("tank/b")); err != nil {
		t.Fatalf("another dataset must not wait: %v", err)
	}
	if _, err := m.Cancel(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(ctx, spec("tank/a")); err != nil {
		t.Fatalf("after the first ended: %v", err)
	}
}

func TestNeverRoot(t *testing.T) {
	m, r := newManager(t)
	for _, s := range []Spec{{Dataset: "x", UID: 0, GID: 2000}, {Dataset: "x", UID: 2001, GID: 0}, {Dataset: "x", UID: 2001, GID: 2000, Groups: []int{0}}} {
		if _, err := m.Start(context.Background(), s); err == nil {
			t.Errorf("started %+v", s)
		}
	}
	if len(r.calls) != 0 {
		t.Errorf("commands started: %v", r.calls)
	}
}

func TestStatesFromTheLog(t *testing.T) {
	m, r := newManager(t)
	ctx := context.Background()
	sum, _ := m.Start(ctx, spec("tank/a"))
	rep := &Reporter{Now: time.Now}
	f, _ := os.OpenFile(m.logPath(sum.ID), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	rep.W = f
	rep.Progress(40, "copying x")
	rep.Warn("cannot read y")
	f.WriteString("panic: something\n")
	got, lines, err := m.Status(ctx, sum.ID, 0)
	if err != nil || got.State != Running || got.Progress != 40 || len(lines) != 3 || lines[1].Level != "warning" || lines[2].Level != "error" {
		t.Fatalf("running: %+v %+v %v", got, lines, err)
	}
	if _, lines, _ := m.Status(ctx, sum.ID, 2); len(lines) != 1 || lines[0].Seq != 3 {
		t.Fatalf("after 2: %+v", lines)
	}
	// The unit vanished without an end line: interrupted.
	delete(r.active, unit(sum.ID))
	if got, _, _ := m.Status(ctx, sum.ID, 0); got.State != Interrupted {
		t.Fatalf("got %s, want interrupted", got.State)
	}
	rep.End(map[string]int{"files": 3}, nil)
	f.Close()
	if got, _, _ := m.Status(ctx, sum.ID, 0); got.State != Succeeded || got.Progress != 100 || string(got.Result) != `{"files":3}` {
		t.Fatalf("ended: %+v", got)
	}
}

func TestPruneAndBadIDs(t *testing.T) {
	m, r := newManager(t)
	ctx := context.Background()
	old, _ := m.Start(ctx, spec("tank/a"))
	delete(r.active, unit(old.ID))
	m.Now = func() time.Time { return time.Now().Add(31 * 24 * time.Hour) }
	if list, _ := m.List(ctx); len(list) != 0 {
		t.Fatalf("not pruned: %+v", list)
	}
	if _, err := os.Stat(m.specPath(old.ID)); err == nil {
		t.Error("spec file kept")
	}
	for _, id := range []string{"../../etc/passwd", "", "ABC", strings.Repeat("a", 25)} {
		if _, _, err := m.Status(ctx, id, 0); code(err) != apierr.InvalidParams {
			t.Errorf("id %q: %v", id, err)
		}
	}
	r.fail = true
	m.Now = time.Now
	if _, err := m.Start(ctx, spec("tank/c")); code(err) != apierr.ExecFailed {
		t.Fatalf("failed start: %v", err)
	}
	if list, _ := m.List(ctx); len(list) != 0 {
		t.Fatalf("a job that did not start is listed: %+v", list)
	}
}

func TestOverlaps(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"t/a", "t/a", true}, {"t/a", "t/a/b", true}, {"t/a/b", "t/a", true}, {"t/a", "t/ab", false}, {"t/a", "t/b", false}} {
		if overlaps(c.a, c.b) != c.want {
			t.Errorf("%s %s", c.a, c.b)
		}
	}
}
