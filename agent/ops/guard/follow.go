// SPDX-License-Identifier: AGPL-3.0-only

package guard

import (
	"context"
	"sync"
	"time"

	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

// The long-lived reader of the audit lines: one "journalctl -f" after the cursor, supervised by the
// watcher. It hands a line over as it is written, where the periodic read started journalctl every second for
// ever and reacted up to a second late. The watcher is never blind: while the reader is not running (it could
// not be started, it exited, it is waiting for its next start) the journal is read as before, on the watcher's
// timer, from the same cursor.
const (
	// followFirstDelay is the wait before the reader is started again after it ended; it doubles at every end,
	// up to followMaxDelay, and starts over once a reader has lived followSettled.
	followFirstDelay = time.Second
	followMaxDelay   = 5 * time.Minute
	followSettled    = time.Minute
	// followCheck is how often the watcher asks the journal itself what follows the cursor, and followStale how
	// old a line the reader has not delivered may be before the reader counts as stuck and is started again.
	followCheck = 5 * time.Minute
	followStale = 5 * time.Second
	// followBuffer is how many lines wait for the watcher; beyond it the reader stops reading and journalctl
	// waits on its pipe, so nothing is dropped while a block is carried out.
	followBuffer = 4096
)

// Follower is the audit source of the agent: the Journal's cursor and parser, fed by the long-lived reader when
// it runs and by the periodic read when it does not. Poll, Resume and Pause are called by the watcher only.
type Follower struct {
	j      *Journal
	stream sysexec.Streamer // nil: the runner cannot stream, the journal is only polled
	now    func() time.Time

	lines chan []byte
	ready chan struct{}

	mu      sync.Mutex
	running bool
	lastErr string
	cancel  context.CancelFunc
	done    chan struct{} // closed when the reader's goroutine has ended

	// the watcher's own (no lock)
	started   time.Time
	nextStart time.Time
	delay     time.Duration
	checked   time.Time
}

// NewFollower returns the source over the runner: with its long-lived reader when the runner can stream.
func NewFollower(exec sysexec.Runner, now func() time.Time) *Follower {
	f := &Follower{j: &Journal{Exec: exec, Since: now()}, now: now, lines: make(chan []byte, followBuffer),
		ready: make(chan struct{}, 1), delay: followFirstDelay}
	f.stream, _ = exec.(sysexec.Streamer)
	return f
}

// Ready implements Pusher.
func (f *Follower) Ready() <-chan struct{} { return f.ready }

func (f *Follower) wake() {
	select {
	case f.ready <- struct{}{}:
	default:
	}
}

// Mode implements Pusher.
func (f *Follower) Mode() (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.running {
		return "follow", ""
	}
	return "poll", f.lastErr
}

func (f *Follower) isRunning() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running
}

// start runs the reader after the place reached. The reader lives until it ends by itself, Pause, or the end of
// ctx (the watcher's).
func (f *Follower) start(ctx context.Context) {
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	args := f.j.args("-f", "-n", "all")
	f.mu.Lock()
	f.running, f.cancel, f.done = true, cancel, done
	f.mu.Unlock()
	f.started = f.now()
	f.checked = f.started
	go func() {
		err := f.stream.Stream(rctx, "journalctl", args, func(b []byte) {
			select {
			case f.lines <- append([]byte(nil), b...):
				f.wake()
			case <-rctx.Done():
			}
		})
		self := rctx.Err() == nil // it ended by itself: that is what the status says
		cancel()
		f.mu.Lock()
		f.running = false
		if self && err != nil {
			f.lastErr = sysexec.FirstLine(err.Error())
		}
		f.mu.Unlock()
		close(done)
		f.wake() // the watcher takes over
	}()
}

// stop ends the reader and waits for it (a reader waiting to hand a line over sees its context end); the lines it
// had handed over stay in the buffer.
func (f *Follower) stop() {
	f.mu.Lock()
	cancel, done := f.cancel, f.done
	f.cancel, f.done = nil, nil
	f.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

// Pause implements Pusher: the reader is stopped and what it had read is dropped (the cursor stays before it).
func (f *Follower) Pause() {
	f.stop()
	f.drop()
	f.started, f.nextStart, f.delay = time.Time{}, time.Time{}, followFirstDelay
	f.mu.Lock()
	f.lastErr = ""
	f.mu.Unlock()
}

func (f *Follower) drop() {
	for {
		select {
		case <-f.lines:
		default:
			return
		}
	}
}

// Resume implements Resumer: the next lines are the ones written from t on.
func (f *Follower) Resume(t time.Time) {
	f.Pause()
	f.j.Resume(t)
}

// drain takes what the reader has handed over, without waiting.
func (f *Follower) drain(out []Line) []Line {
	for {
		select {
		case raw := <-f.lines:
			if l, ok := f.j.parseLine(raw); ok {
				out = append(out, l)
			}
		default:
			return out
		}
	}
}

// stuck asks the journal what follows the cursor, without moving it: a line older than followStale that the
// reader has not handed over means the reader no longer follows.
func (f *Follower) stuck(ctx context.Context) bool {
	out, err := sysexec.Op(sysexec.WithTimeout(ctx, 20*time.Second), f.j.Exec, "journalctl", f.j.args()...)
	if err != nil {
		return false // the journal cannot be asked either: nothing says the reader is the problem
	}
	peek := Journal{}
	for _, l := range peek.parse(out) {
		if f.now().Sub(l.Time) > followStale {
			return true
		}
	}
	return false
}

// Poll implements Source.
func (f *Follower) Poll(ctx context.Context) ([]Line, error) {
	if f.stream == nil {
		return f.j.Poll(ctx)
	}
	now := f.now()
	// The state first, then the buffer: a reader seen as ended has handed over everything it read, so the read of
	// the journal below starts after all of it and no line is counted twice.
	running := f.isRunning()
	out := f.drain(nil)
	if running {
		if now.Sub(f.checked) < followCheck {
			return out, nil
		}
		f.checked = now
		before := f.j.cursor
		if !f.stuck(ctx) {
			return out, nil
		}
		// A reader that was only held up (the watcher was carrying out a block) is handing lines over again.
		if out = f.drain(out); f.j.cursor != before {
			return out, nil
		}
		f.stop()
		out = f.drain(out)
		f.mu.Lock()
		f.lastErr = "the reader stopped handing lines over and was started again"
		f.mu.Unlock()
	}
	// The reader is not running. What it read before it ended is in out and the cursor is after it.
	if !f.started.IsZero() && f.nextStart.IsZero() {
		// It has just ended: the next start waits, longer each time, unless it had settled.
		if now.Sub(f.started) >= followSettled {
			f.delay = followFirstDelay
		}
		f.nextStart = now.Add(f.delay)
		f.delay = min(2*f.delay, followMaxDelay)
		f.started = time.Time{}
	}
	if !now.Before(f.nextStart) {
		f.nextStart = time.Time{}
		f.start(ctx)
		return out, nil
	}
	more, err := f.j.Poll(ctx)
	return append(out, more...), err
}
