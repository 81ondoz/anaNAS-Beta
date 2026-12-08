// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package fs

import (
	"context"
	"io"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// SpawnChild is available on Linux only: elsewhere every file operation fails.
func SpawnChild(string) Spawner {
	return func(context.Context, Cred, Request, io.Reader, func(any) (io.Writer, error)) (any, error) {
		return nil, apierr.New(apierr.NotInstalled, "file operations need Linux")
	}
}

// ChildMain is the body of "ananas-agent fs-child" (Linux only).
func ChildMain(string, io.Reader, io.Writer) int { return 1 }
