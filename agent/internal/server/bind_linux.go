// SPDX-License-Identifier: AGPL-3.0-only

package server

import (
	"syscall"
)

// bindControl returns a socket hook that binds the listener to a network device before it is bound to its
// address (SO_BINDTODEVICE); nil when no device is configured.
func bindControl(device string) func(network, address string, c syscall.RawConn) error {
	if device == "" {
		return nil
	}
	return func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptString(int(fd), syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, device)
		}); err != nil {
			return err
		}
		return serr
	}
}
