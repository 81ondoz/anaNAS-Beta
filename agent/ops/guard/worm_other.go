// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package guard

import (
	"context"
	"time"
)

// lockTree is Linux only: the immutable flag is a Linux file attribute.
func lockTree(_ context.Context, _, _ string, _ time.Duration, _, _ time.Time) (int, []string) {
	return 0, []string{"write-once files are locked on Linux only"}
}
