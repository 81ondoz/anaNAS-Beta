// SPDX-License-Identifier: AGPL-3.0-only

package audit

import (
	"errors"
	"syscall"
	"unsafe"
)

// The inode flag ioctls of linux/fs.h (the same numbers on every 64-bit architecture Go supports here) and the
// append-only flag that `chattr +a` sets.
const (
	fsIocGetFlags = 0x80086601
	fsIocSetFlags = 0x40086602
	fsAppendFl    = 0x00000020
)

// ErrAppendOnlyUnsupported is returned when the file system of the audit log has no append-only attribute.
var ErrAppendOnlyUnsupported = errors.New("the file system does not support the append-only attribute")

// AppendOnly sets the append-only attribute on the open log (`chattr +a`): even root must remove the attribute
// before the trail can be truncated or rewritten, and the agent offers no operation that does. It keeps every
// other flag of the inode, and is a no-op when the attribute is already set. Root (CAP_LINUX_IMMUTABLE) is
// needed; logrotate removes the attribute around its copy and truncate and sets it again.
func (l *File) AppendOnly() error {
	fd := l.f.Fd()
	var flags int32
	if err := ioctl(fd, fsIocGetFlags, &flags); err != nil {
		return unsupported(err)
	}
	if flags&fsAppendFl != 0 {
		return nil
	}
	flags |= fsAppendFl
	return unsupported(ioctl(fd, fsIocSetFlags, &flags))
}

// IsAppendOnly reports whether the attribute is set on the open log.
func (l *File) IsAppendOnly() (bool, error) {
	var flags int32
	if err := ioctl(l.f.Fd(), fsIocGetFlags, &flags); err != nil {
		return false, unsupported(err)
	}
	return flags&fsAppendFl != 0, nil
}

func ioctl(fd uintptr, req uintptr, flags *int32) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(unsafe.Pointer(flags))); errno != 0 {
		return errno
	}
	return nil
}

func unsupported(err error) error {
	if errors.Is(err, syscall.ENOTTY) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EINVAL) {
		return ErrAppendOnlyUnsupported
	}
	return err
}
