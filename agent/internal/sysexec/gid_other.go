// SPDX-License-Identifier: AGPL-3.0-only

//go:build !unix

package sysexec

import "io/fs"

func fileGID(fs.FileInfo) (int, bool) { return 0, false }
