// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"strings"

	"github.com/81ondoz/ananas/agent/internal/validate"
)

// Mounted reports whether dataset is mounted as a ZFS file system, reading /proc/self/mountinfo. An unmounted
// dataset leaves an empty folder on the parent file system, which must never be served or written.
func Mounted(mountinfo []byte, dataset string) bool {
	if _, err := validate.DatasetName(dataset); err != nil {
		return false
	}
	for _, line := range strings.Split(string(mountinfo), "\n") {
		// "<id> <parent> <dev> <root> <mountpoint> <options> [optional fields] - <fstype> <source> <super options>"
		_, rest, ok := strings.Cut(line, " - ")
		if f := strings.Fields(rest); ok && len(f) >= 2 && f[0] == "zfs" && f[1] == dataset {
			return true
		}
	}
	return false
}
