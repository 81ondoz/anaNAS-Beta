// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package server

import (
	"errors"
	"syscall"
)

// bindControl: binding to a device exists only on Linux; elsewhere a configured device is an error.
func bindControl(device string) func(network, address string, c syscall.RawConn) error {
	if device == "" {
		return nil
	}
	return func(string, string, syscall.RawConn) error {
		return errors.New("bind_device is supported only on Linux")
	}
}
