// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/81ondoz/ananas/agent/ops/fs"
)

var errLinux = errors.New("rclone runs only on Linux")

// RunRclone is Linux-only.
func RunRclone(string) Runner {
	return func(context.Context, fs.Cred, string, ...string) ([]byte, error) { return nil, errLinux }
}

// RunRC is Linux-only.
func RunRC(string) RCRunner {
	return func(context.Context, fs.Cred, string, string, any) (json.RawMessage, error) { return nil, errLinux }
}

// Exec is Linux-only.
func Exec(string) Starter {
	return func(context.Context, string, []string) (io.Reader, func() error, error) { return nil, nil, errLinux }
}
