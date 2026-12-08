// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package audit

import "errors"

// ErrAppendOnlyUnsupported is returned when the file system of the audit log has no append-only attribute.
var ErrAppendOnlyUnsupported = errors.New("the append-only attribute is only set on Linux")

// AppendOnly is a no-op outside Linux; the agent runs on Linux only.
func (l *File) AppendOnly() error { return ErrAppendOnlyUnsupported }

// IsAppendOnly is always false outside Linux.
func (l *File) IsAppendOnly() (bool, error) { return false, ErrAppendOnlyUnsupported }
