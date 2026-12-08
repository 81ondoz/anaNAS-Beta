// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package net

import (
	"context"
	"errors"
	"net/netip"
)

// ARPProbe needs Linux packet sockets.
func ARPProbe(context.Context, string, netip.Addr) (bool, error) {
	return false, errors.New("ARP probes need Linux")
}
