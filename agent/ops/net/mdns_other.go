// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package net

import (
	"context"
	"errors"
)

// RunMDNS needs Linux (IP_PKTINFO and per-interface multicast membership).
func RunMDNS(context.Context, MDNSConfig, func(string, ...any)) error {
	return errors.New("the NAS name responder needs Linux")
}
