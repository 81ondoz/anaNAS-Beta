// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package fs

import (
	iofs "io/fs"
	"syscall"
	"time"
)

// ctime is the time of the last change of an entry (contents or metadata), the clock of vfs_worm.
func ctime(fi iofs.FileInfo) time.Time {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return time.Unix(st.Ctim.Sec, st.Ctim.Nsec)
	}
	return fi.ModTime()
}
