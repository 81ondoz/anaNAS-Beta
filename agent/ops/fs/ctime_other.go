// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package fs

import (
	iofs "io/fs"
	"time"
)

// ctime falls back to the modification time where the change time is not available (the agent runs on Linux).
func ctime(fi iofs.FileInfo) time.Time { return fi.ModTime() }
