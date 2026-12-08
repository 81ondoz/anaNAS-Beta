// SPDX-License-Identifier: AGPL-3.0-only

package guard

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

// journalLine is one entry as "journalctl -o json" prints it.
func journalLine(seq int, at time.Time, msg string) string {
	b, _ := json.Marshal(map[string]string{"__CURSOR": fmt.Sprintf("s=%d", seq), "__REALTIME_TIMESTAMP": fmt.Sprint(at.UnixMicro()),
		"MESSAGE": msg})
	return string(b)
}

var journalArgs = []string{"-q", "--no-pager", "-o", "json", "--output-fields=MESSAGE", "-t", "smbd_audit"}

// pollArgs are the arguments of one read of the journal after a place; followArgs those of the long-lived reader.
func pollArgs(place string) []string { return append(append([]string{}, journalArgs...), place) }
func followArgs(place string) []string {
	return append(append([]string{}, journalArgs...), "-f", "-n", "all", place)
}

type followBench struct {
	t    *testing.T
	fake *sysexec.Fake
	st   *sysexec.FakeStream
	f    *Follower
	mu   sync.Mutex
	now  time.Time
}

func newFollowBench(t *testing.T) *followBench {
	b := &followBench{t: t, fake: sysexec.NewFake(), now: time.Unix(1700000000, 0)}
	b.st = b.fake.OnStream("journalctl")
	b.f = NewFollower(b.fake, b.clock)
	t.Cleanup(b.f.Pause)
	return b
}

func (b *followBench) clock() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.now
}

func (b *followBench) advance(d time.Duration) {
	b.mu.Lock()
	b.now = b.now.Add(d)
	b.mu.Unlock()
}

// wait blocks until the reader says something changed.
func (b *followBench) wait() {
	b.t.Helper()
	select {
	case <-b.f.Ready():
	case <-time.After(5 * time.Second):
		b.t.Fatal("the reader did not wake the watcher")
	}
}

// poll asks once and fails the test on an error.
func (b *followBench) poll() []Line {
	b.t.Helper()
	lines, err := b.f.Poll(context.Background())
	if err != nil {
		b.t.Fatalf("poll: %v", err)
	}
	return lines
}

// read polls until n lines have arrived through the reader.
func (b *followBench) read(n int) []Line {
	b.t.Helper()
	var out []Line
	for len(out) < n {
		b.wait()
		out = append(out, b.poll()...)
	}
	return out
}

// streams are the arguments of every start of the reader so far; runs the plain reads of the journal.
func (b *followBench) calls() (streams, runs []string) {
	for _, c := range b.fake.Calls() {
		if c.Stream {
			streams = append(streams, strings.Join(c.Args, " "))
		} else {
			runs = append(runs, strings.Join(c.Args, " "))
		}
	}
	return streams, runs
}

// ended waits until the reader has ended (a wake-up alone may be an earlier line's).
func (b *followBench) ended() {
	b.t.Helper()
	for b.f.isRunning() {
		b.wait()
	}
}

// started waits until the reader has been started n times (it is started on a goroutine of its own) and returns
// the arguments of every start.
func (b *followBench) started(n int) []string {
	b.t.Helper()
	for start := time.Now(); ; time.Sleep(time.Millisecond) {
		streams, _ := b.calls()
		if len(streams) >= n || time.Since(start) > 5*time.Second {
			if len(streams) != n {
				b.t.Fatalf("%d starts of the reader, want %d: %q", len(streams), n, streams)
			}
			return streams
		}
	}
}

func (b *followBench) mode(want string) string {
	b.t.Helper()
	mode, err := b.f.Mode()
	if mode != want {
		b.t.Fatalf("mode %q (%s), want %q", mode, err, want)
	}
	return err
}

// The reader is started once, after the start time, and hands every line over without the journal being asked.
func TestFollowerHandsLinesOver(t *testing.T) {
	b := newFollowBench(t)
	if got := b.poll(); len(got) != 0 {
		t.Fatalf("lines before any were written: %v", got)
	}
	b.mode("follow")
	b.st.Lines <- journalLine(1, b.now, "ananas|a|b|c|unlinkat|ok|x")
	b.st.Lines <- "not json"
	b.st.Lines <- journalLine(2, b.now.Add(time.Second), "ananas|a|b|c|unlinkat|ok|y")
	got := b.read(2)
	if got[0].Msg != "ananas|a|b|c|unlinkat|ok|x" || got[1].Msg != "ananas|a|b|c|unlinkat|ok|y" || !got[1].Time.Equal(b.now.Add(time.Second)) {
		t.Errorf("lines: %+v", got)
	}
	for i := 0; i < 5; i++ {
		b.poll()
	}
	streams := b.started(1)
	if _, runs := b.calls(); streams[0] != strings.Join(followArgs("--since=@1700000000"), " ") || len(runs) != 0 {
		t.Errorf("started %q, asked the journal %q", streams, runs)
	}
}

// When the reader ends the journal is read as before, from the cursor the reader reached, and the reader is
// started again after that cursor with a delay that doubles until one has lived a minute.
func TestFollowerFallsBackAndStartsAgain(t *testing.T) {
	b := newFollowBench(t)
	b.poll()
	b.st.Lines <- journalLine(2, b.now, "ananas|a|b|c|unlinkat|ok|x")
	b.read(1)

	b.st.End <- &sysexec.ExitError{Name: "journalctl", ExitCode: 1, Stderr: "Failed to open the journal\n"}
	b.ended()
	b.fake.On(journalLine(3, b.now, "ananas|a|b|c|unlinkat|ok|y")+"\n", "journalctl", pollArgs("--after-cursor=s=2")...)
	if got := b.poll(); len(got) != 1 || got[0].Msg != "ananas|a|b|c|unlinkat|ok|y" {
		t.Fatalf("the read of the journal after the reader ended: %+v", got)
	}
	if err := b.mode("poll"); !strings.Contains(err, "Failed to open the journal") {
		t.Errorf("the reader's error: %q", err)
	}
	b.fake.On("", "journalctl", pollArgs("--after-cursor=s=3")...)
	b.advance(900 * time.Millisecond)
	b.poll()
	b.mode("poll")

	// One second after the end: started again, after the cursor the periodic read reached.
	b.advance(100 * time.Millisecond)
	b.poll()
	b.mode("follow")
	if streams := b.started(2); streams[1] != strings.Join(followArgs("--after-cursor=s=3"), " ") {
		t.Fatalf("second start: %q", streams)
	}

	// It ends at once: the next start waits two seconds, the one after four.
	for _, wait := range []time.Duration{2 * time.Second, 4 * time.Second} {
		b.st.End <- nil
		b.ended()
		b.poll()
		if err := b.mode("poll"); !strings.Contains(err, "ended") {
			t.Errorf("the error of a reader that ended by itself: %q", err)
		}
		b.advance(wait - time.Millisecond)
		b.poll()
		b.mode("poll")
		b.advance(time.Millisecond)
		b.poll()
		b.mode("follow")
	}
	// A reader that lived a minute starts again after one second.
	b.advance(time.Minute)
	b.st.End <- nil
	b.ended()
	b.poll()
	b.advance(time.Second)
	b.poll()
	b.mode("follow")
	b.started(5)
}

// A line the reader delivered just before it ended is not read from the journal a second time.
func TestFollowerCountsNoLineTwice(t *testing.T) {
	b := newFollowBench(t)
	b.poll()
	b.st.Lines <- journalLine(7, b.now, "ananas|a|b|c|unlinkat|ok|x")
	b.st.End <- nil
	b.ended()
	b.fake.On("", "journalctl", pollArgs("--after-cursor=s=7")...)
	if got := b.poll(); len(got) != 1 {
		t.Fatalf("lines: %+v", got)
	}
	if got := b.poll(); len(got) != 0 {
		t.Errorf("the line came twice: %+v", got)
	}
}

// Every five minutes the journal itself is asked: an old line the reader has not delivered means it is stuck.
func TestFollowerStartsAStuckReaderAgain(t *testing.T) {
	b := newFollowBench(t)
	b.poll()
	b.advance(followCheck - time.Second)
	b.poll() // too early for the check: nothing is asked
	if _, runs := b.calls(); len(runs) != 0 {
		t.Fatalf("the journal was asked before the check was due: %q", runs)
	}
	b.advance(time.Second)
	// A fresh line is on its way: the reader is not stuck, and the line is left for it.
	b.fake.On(journalLine(1, b.clock().Add(-time.Second), "ananas|a|b|c|unlinkat|ok|x")+"\n", "journalctl", pollArgs("--since=@1700000000")...)
	if got := b.poll(); len(got) != 0 {
		t.Fatalf("the check consumed a line: %+v", got)
	}
	b.mode("follow")

	b.advance(followCheck)
	b.fake.On(journalLine(1, b.clock().Add(-time.Minute), "ananas|a|b|c|unlinkat|ok|x")+"\n", "journalctl", pollArgs("--since=@1700000000")...)
	got := b.poll()
	if len(got) != 1 {
		t.Fatalf("the line the stuck reader held back: %+v", got)
	}
	if err := b.mode("poll"); !strings.Contains(err, "stopped handing lines over") {
		t.Errorf("error: %q", err)
	}
	b.fake.On("", "journalctl", pollArgs("--after-cursor=s=1")...)
	b.advance(time.Second)
	b.poll()
	b.mode("follow")
	if streams := b.started(2); !strings.HasSuffix(streams[1], "--after-cursor=s=1") {
		t.Errorf("starts: %q", streams)
	}
}

// Pause stops the reader; Resume makes the next one start at the given time, whatever was read before.
func TestFollowerPauseAndResume(t *testing.T) {
	b := newFollowBench(t)
	b.poll()
	b.st.Lines <- journalLine(4, b.now, "ananas|a|b|c|unlinkat|ok|old")
	b.wait()
	b.f.Pause()
	if err := b.mode("poll"); err != "" {
		t.Errorf("a paused reader reports an error: %q", err)
	}
	b.f.Pause() // twice is fine
	b.f.Resume(time.Unix(1700000900, 0))
	if got := b.poll(); len(got) != 0 {
		t.Errorf("a line read before the pause came back: %+v", got)
	}
	b.mode("follow")
	if streams := b.started(2); !strings.HasSuffix(streams[1], "--since=@1700000900") {
		t.Errorf("starts: %q", streams)
	}
}

// runOnly is a runner that cannot stream.
type runOnly struct{ sysexec.Runner }

func TestFollowerWithoutAStreamingRunnerPolls(t *testing.T) {
	fake := sysexec.NewFake()
	fake.On(journalLine(1, time.Unix(1700000001, 0), "ananas|a|b|c|unlinkat|ok|x")+"\n", "journalctl", pollArgs("--since=@1700000000")...)
	f := NewFollower(runOnly{fake}, func() time.Time { return time.Unix(1700000000, 0) })
	got, err := f.Poll(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("poll: %v %+v", err, got)
	}
	if mode, _ := f.Mode(); mode != "poll" {
		t.Errorf("mode %q", mode)
	}
}

// The whole path: the watcher sleeps, the reader hands the lines of an attack over as they are written, the
// account is blocked at once, and the status says how the lines are read. Turning the guard off stops the reader.
func TestWatcherFollowsTheJournal(t *testing.T) {
	b := newBench(t)
	st := b.fake.OnStream("journalctl")
	b.g.d.Source = NewFollower(b.fake, b.g.d.Now)
	var status statusResult
	b.h.Call("guard.status", `{}`, &status)
	if status.Audit.Mode != "off" {
		t.Errorf("mode before the rules: %q", status.Audit.Mode)
	}
	b.h.Call("guard.apply", applyDocs, nil)
	b.onBlock("alice")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.g.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	first := b.now.Add(-30 * time.Second)
	for i := 0; i < 5; i++ {
		p := fmt.Sprintf("%s/f%d.txt", filepath.ToSlash(b.dir), i)
		st.Lines <- journalLine(i+1, first.Add(time.Duration(i)*time.Second), auditLine(first, "alice", "renameat", p+"|"+p+".x").Msg)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		status = statusResult{}
		b.h.Call("guard.status", `{}`, &status)
		if len(status.Incidents) == 1 && len(status.Incidents[0].Holds) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no incident: %+v", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status.Audit.Mode != "follow" || status.Audit.FollowerError != "" || status.Incidents[0].Account != "alice" {
		t.Errorf("status: %+v", status.Audit)
	}
	for _, c := range b.fake.Calls() {
		if c.Name == "journalctl" && !c.Stream {
			t.Errorf("the journal was asked while the reader followed: %s", c)
		}
	}

	b.h.Call("guard.apply", `{"enabled":false,"shares":[]}`, nil)
	deadline = time.Now().Add(10 * time.Second)
	for {
		status = statusResult{}
		b.h.Call("guard.status", `{}`, &status)
		if mode, _ := b.g.d.Source.(Pusher).Mode(); status.Audit.Mode == "off" && mode == "poll" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the reader was not stopped when the guard was turned off: %+v", status.Audit)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
