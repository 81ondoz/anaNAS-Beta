// SPDX-License-Identifier: AGPL-3.0-only

//go:build unix

package jobs

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"
)

func mkfifo(path string) error { return syscall.Mkfifo(path, 0o600) }

// deliver writes data into the FIFO at path once its reader (systemd setting up the unit's standard input) has
// opened it, then closes it, so the reader sees the data and the end of the input. The writer is opened without
// blocking and retried: with no reader yet the kernel answers ENXIO, so nothing waits on a unit that never
// started. The FIFO never holds the data after the reader has it, and it is removed by the caller.
func deliver(ctx context.Context, path string, data []byte, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
		if err == nil {
			f := os.NewFile(uintptr(fd), path)
			// Blocking again: a write of at most a few hundred bytes fits the pipe buffer, but the rule must
			// not depend on it.
			if err := syscall.SetNonblock(fd, false); err != nil {
				_ = f.Close()
				return err
			}
			_, werr := f.Write(data)
			cerr := f.Close()
			return errors.Join(werr, cerr)
		}
		if !errors.Is(err, syscall.ENXIO) && !errors.Is(err, syscall.EINTR) {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("the job did not open its input")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
