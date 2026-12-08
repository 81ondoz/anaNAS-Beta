// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package ios

import (
	"context"
	"fmt"
	"io"

	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/ops/fs"
)

// RunTool is available on Linux only (the tools run as another account there).
func RunTool(bin string) Runner {
	return func(context.Context, fs.Cred, string, []byte, ...string) (Output, error) {
		return Output{}, fmt.Errorf("%w: iOS tools need Linux", sysexec.ErrNotInstalled)
	}
}

// PrepareRoot is available on Linux only.
func PrepareRoot(string, fs.Cred) error {
	return fmt.Errorf("%w: iOS backups need Linux", sysexec.ErrNotInstalled)
}

// Exec is available on Linux only.
func Exec(bin string) Starter {
	return func(context.Context, string, string, []string) (io.Reader, func() error, error) {
		return nil, nil, fmt.Errorf("%w: iOS tools need Linux", sysexec.ErrNotInstalled)
	}
}

// ExecInput is available on Linux only.
func ExecInput(bin string) InputStarter {
	return func(context.Context, string, string, []string, io.Reader) (io.Reader, func() error, error) {
		return nil, nil, fmt.Errorf("%w: iOS tools need Linux", sysexec.ErrNotInstalled)
	}
}
