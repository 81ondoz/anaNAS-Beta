// SPDX-License-Identifier: AGPL-3.0-only

package app

import "github.com/81ondoz/ananas/agent/ops/zfs"

// Mounted reports whether dataset is mounted as a ZFS file system. Samba runs "ananas-agent mountcheck
// <dataset>" before every connection to a share.
func Mounted(mountinfo []byte, dataset string) bool { return zfs.Mounted(mountinfo, dataset) }
