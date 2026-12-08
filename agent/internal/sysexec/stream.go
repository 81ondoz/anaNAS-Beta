// SPDX-License-Identifier: AGPL-3.0-only

package sysexec

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Streamer starts a host program that keeps running and hands its standard output over line by line.
// It is the Runner's door for a long-lived reader: the same allowlist, absolute path, argument array, clean
// environment and missing shell; no standard input, no extra environment, no timeout.
type Streamer interface {
	// Stream runs the program until it exits or ctx ends, calling line for every line of its standard output
	// (without the line end; the slice is reused, so line must copy what it keeps). line runs on the calling
	// goroutine: while it blocks, the program is not read and waits on its pipe. A line longer than
	// MaxStreamLine is dropped. Stream returns ctx.Err() when ctx ended it, *ExitError when the program exited
	// with a non-zero status, ErrStreamEnded when it exited with status 0, ErrNotInstalled, ErrNotAllowed or
	// ErrBadArgument when it was not started.
	Stream(ctx context.Context, name string, args []string, line func([]byte)) error
}

// ErrStreamEnded reports that a streamed program ended by itself with status 0: for a reader that should
// never end, that is a failure too.
var ErrStreamEnded = errors.New("the program ended")

const (
	// MaxStreamLine bounds one line of a streamed program.
	MaxStreamLine = 1 << 20
	// maxStreamStderr is how much of its standard error is kept for the error.
	maxStreamStderr = 4 << 10
)

// headBuffer keeps the first bytes written to it and drops the rest, so a program that complains for ever
// cannot grow the agent.
type headBuffer struct {
	buf []byte
	max int
}

func (b *headBuffer) Write(p []byte) (int, error) {
	if room := b.max - len(b.buf); room > 0 {
		b.buf = append(b.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// Stream implements Streamer.
func (r *Real) Stream(ctx context.Context, name string, args []string, line func([]byte)) error {
	path, err := r.Lookup(name)
	if err != nil {
		return err
	}
	if err := CheckArgs(args); err != nil {
		return err
	}
	stderr := &headBuffer{max: maxStreamStderr}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = []string{"LC_ALL=C", "LANG=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	cmd.Dir = "/"
	cmd.Stderr = stderr
	// Asked to end first, killed when it does not within the delay.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	rd := bufio.NewReaderSize(out, 64<<10)
	var long []byte
	for {
		chunk, err := rd.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// A line longer than the buffer is put together, up to the limit; beyond it the line is dropped.
			if len(long) <= MaxStreamLine {
				long = append(long, chunk...)
			}
			continue
		}
		if len(chunk) > 0 {
			full := chunk
			if long != nil {
				full = append(long, chunk...)
			}
			if n := len(full); n > 0 && full[n-1] == '\n' {
				full = full[:n-1]
			}
			if len(full) <= MaxStreamLine {
				line(full)
			}
			long = nil
		}
		if err != nil {
			break // end of the output, or the pipe closed by Wait after ctx ended
		}
	}
	werr := cmd.Wait()
	if ctx.Err() != nil {
		return fmt.Errorf("%s: %w", name, ctx.Err())
	}
	var ee *exec.ExitError
	switch {
	case werr == nil:
		return fmt.Errorf("%s: %w", name, ErrStreamEnded)
	case errors.As(werr, &ee):
		return &ExitError{Name: name, ExitCode: ee.ExitCode(), Stderr: string(stderr.buf)}
	case errors.Is(werr, os.ErrDeadlineExceeded), errors.Is(werr, exec.ErrWaitDelay):
		return fmt.Errorf("%s: %w", name, ErrStreamEnded)
	}
	return fmt.Errorf("%s: %w", name, werr)
}
