// SPDX-License-Identifier: AGPL-3.0-only

package sysexec

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Call records one command started through a Fake.
type Call struct {
	CtxErr   error     // ctx.Err() when the command started
	Deadline time.Time // the context deadline, zero if none
	Name     string
	Args     []string
	Stdin    string   // data given with WithStdin
	Env      []string // variables given with WithEnv
	Stream   bool     // started with Stream, not Run
}

// String renders the call as a command line, for test failure messages.
func (c Call) String() string { return strings.TrimSpace(c.Name + " " + strings.Join(c.Args, " ")) }

type fakeReply struct {
	result Result
	err    error
}

// Fake is a Runner for tests. Every command must be declared in advance: an undeclared command fails, so a
// test also proves that an operation starts nothing unexpected.
type Fake struct {
	mu      sync.Mutex
	replies map[string]fakeReply
	streams map[string]*FakeStream
	calls   []Call
}

// NewFake returns an empty Fake.
func NewFake() *Fake { return &Fake{replies: map[string]fakeReply{}} }

func key(name string, args []string) string {
	return name + "\x00" + strings.Join(args, "\x00")
}

// On declares the standard output of a command that succeeds.
func (f *Fake) On(stdout string, name string, args ...string) *Fake {
	return f.OnResult(Result{Stdout: []byte(stdout)}, nil, name, args...)
}

// OnExit declares a command that fails with the given exit status and standard error.
func (f *Fake) OnExit(code int, stderr string, name string, args ...string) *Fake {
	res := Result{Stderr: []byte(stderr), ExitCode: code}
	return f.OnResult(res, &ExitError{Name: name, ExitCode: code, Stderr: stderr}, name, args...)
}

// OnMissing declares a program that is not installed, whatever its arguments.
func (f *Fake) OnMissing(name string) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies["missing\x00"+name] = fakeReply{err: fmt.Errorf("%w: %s", ErrNotInstalled, name)}
	return f
}

// OnResult declares the full outcome of a command.
func (f *Fake) OnResult(res Result, err error, name string, args ...string) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies[key(name, args)] = fakeReply{result: res, err: err}
	return f
}

// Run implements Runner.
func (f *Fake) Run(ctx context.Context, name string, args ...string) (Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dl, _ := ctx.Deadline()
	in, _ := Stdin(ctx)
	f.calls = append(f.calls, Call{Stdin: string(in), Env: Env(ctx), Name: name, Args: append([]string(nil), args...), CtxErr: ctx.Err(), Deadline: dl})
	if err := CheckEnv(Env(ctx)); err != nil {
		return Result{}, err
	}
	if err := CheckArgs(args); err != nil {
		return Result{}, err
	}
	if r, ok := f.replies["missing\x00"+name]; ok {
		return Result{}, r.err
	}
	r, ok := f.replies[key(name, args)]
	if !ok {
		return Result{}, fmt.Errorf("fake: unexpected command: %s", Call{Name: name, Args: args})
	}
	return r.result, r.err
}

// Calls returns the commands started so far.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Call(nil), f.calls...)
}

// FakeStream is a streamed program of a Fake: the test sends its output lines and ends it.
type FakeStream struct {
	// Lines are handed to the caller of Stream one by one, in order.
	Lines chan string
	// End makes the running Stream return the error sent (nil: ErrStreamEnded, as a program that ended by itself).
	End chan error
}

// OnStream declares a program that may be streamed, whatever its arguments (the calls are recorded, with
// their arguments). Every Stream of it reads the same FakeStream.
func (f *Fake) OnStream(name string) *FakeStream {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.streams == nil {
		f.streams = map[string]*FakeStream{}
	}
	s := &FakeStream{Lines: make(chan string, 1024), End: make(chan error, 8)}
	f.streams[name] = s
	return s
}

// Stream implements Streamer.
func (f *Fake) Stream(ctx context.Context, name string, args []string, line func([]byte)) error {
	f.mu.Lock()
	f.calls = append(f.calls, Call{Name: name, Args: append([]string(nil), args...), CtxErr: ctx.Err(), Stream: true})
	s := f.streams[name]
	_, missing := f.replies["missing\x00"+name]
	f.mu.Unlock()
	if err := CheckArgs(args); err != nil {
		return err
	}
	if missing {
		return fmt.Errorf("%w: %s", ErrNotInstalled, name)
	}
	if s == nil {
		return fmt.Errorf("fake: unexpected stream: %s", Call{Name: name, Args: args})
	}
	for {
		// What was sent before the end is delivered before the end.
		select {
		case l := <-s.Lines:
			line([]byte(l))
			continue
		default:
		}
		select {
		case l := <-s.Lines:
			line([]byte(l))
		case err := <-s.End:
			if err == nil {
				err = fmt.Errorf("%s: %w", name, ErrStreamEnded)
			}
			return err
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", name, ctx.Err())
		}
	}
}
