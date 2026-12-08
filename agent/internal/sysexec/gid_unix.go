// SPDX-License-Identifier: AGPL-3.0-only

//go:build unix

package sysexec

import (
	"io/fs"
	"syscall"
)

func fileGID(st fs.FileInfo) (int, bool) {
	s, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(s.Gid), true
}
