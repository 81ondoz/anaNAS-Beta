// SPDX-License-Identifier: AGPL-3.0-only

package net

import (
	"context"
	"os"
	"syscall"
)

// flock takes the exclusive lock of path, waiting for it (or for ctx), and returns its release.
func flock(ctx context.Context, path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- syscall.Flock(int(f.Fd()), syscall.LOCK_EX) }()
	select {
	case err := <-done:
		if err != nil {
			f.Close()
			return nil, err
		}
		return func() { f.Close() }, nil
	case <-ctx.Done():
		// Closing the file ends the wait; a lock taken meanwhile goes with it.
		go func() { <-done; f.Close() }()
		return nil, ctx.Err()
	}
}
