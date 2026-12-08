// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package guard

import (
	"context"
	"errors"
	iofs "io/fs"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// fsImmutableFL is FS_IMMUTABLE_FL of linux/fs.h (golang.org/x/sys has the ioctls, not the flag).
const fsImmutableFL = 0x00000010

// lockTree sets the immutable flag on the files under folder of the dataset mounted at mount whose grace is over. The
// mount is opened as an os.Root, so a link cannot lead the sweep out of it; each file is opened without following a
// final link and checked to be the entry the walk saw before its flags are changed.
func lockTree(ctx context.Context, mount, folder string, grace time.Duration, now, since time.Time) (int, []string) {
	if mount == "" {
		return 0, []string{"the dataset is not mounted"}
	}
	root, err := os.OpenRoot(mount)
	if err != nil {
		return 0, []string{"cannot open the dataset: " + err.Error()}
	}
	defer root.Close()
	top, err := root.Stat(".")
	if err != nil {
		return 0, []string{err.Error()}
	}
	dev := top.Sys().(*syscall.Stat_t).Dev
	start := "."
	if folder != "" {
		start = folder
		if fi, err := root.Lstat(folder); errors.Is(err, iofs.ErrNotExist) {
			return 0, nil // the folder is made later; nothing to lock yet
		} else if err != nil || !fi.IsDir() {
			return 0, []string{folder + " is not a folder"}
		}
	}
	locked, errs := 0, []string{}
	note := func(m string) {
		if len(errs) < 10 {
			errs = append(errs, m)
		}
	}
	_ = iofs.WalkDir(root.FS(), start, func(name string, de iofs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			note(name + ": " + err.Error())
			return nil
		}
		if name != "." && wormExempt(name) {
			if de.IsDir() {
				return iofs.SkipDir
			}
			return nil
		}
		info, err := de.Info()
		if err != nil {
			return nil
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil
		}
		if de.IsDir() {
			if st.Dev != dev {
				return iofs.SkipDir // another dataset mounted below
			}
			return nil
		}
		if !info.Mode().IsRegular() || !lockable(time.Unix(st.Ctim.Sec, st.Ctim.Nsec), grace, now, since) {
			return nil
		}
		done, err := setImmutable(root, name, st)
		if err != nil {
			note(name + ": " + err.Error())
		} else if done {
			locked++
		}
		return nil
	})
	return locked, errs
}

// setImmutable adds FS_IMMUTABLE_FL to one file; false when it had it already.
func setImmutable(root *os.Root, name string, want *syscall.Stat_t) (bool, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return false, err
	}
	if st.Dev != want.Dev || st.Ino != want.Ino || st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return false, errors.New("changed while being locked")
	}
	flags, err := unix.IoctlGetUint32(int(f.Fd()), unix.FS_IOC_GETFLAGS)
	if err != nil {
		return false, err
	}
	if flags&fsImmutableFL != 0 {
		return false, nil
	}
	if err := unix.IoctlSetPointerInt(int(f.Fd()), unix.FS_IOC_SETFLAGS, int(flags|fsImmutableFL)); err != nil {
		return false, err
	}
	return true, nil
}
