// SPDX-License-Identifier: AGPL-3.0-only

package fs

import (
	"errors"
	iofs "io/fs"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// The write-once refusal of the fs operations (contract 1.13,). It mirrors Samba's vfs_worm: an
// entry under a write-once rule whose last change (ctime) is older than the grace period can no longer be changed,
// renamed, moved or deleted, and a folder is refused when anything below it is. A write-once folder, and every folder
// above it, cannot be moved or deleted at all (that would take its files out of the rule). The guard's sweep later sets
// the immutable flag, after which the kernel refuses the same on every path; this covers the minute in between, and
// the Files app's own message.

// maxWormWalk bounds the entries looked at under a folder about to be moved or deleted.
const maxWormWalk = 200000

// wormExempt are the top-level names no rule covers: the snapshot directory, the recycle bins and the upload area.
func wormExempt(rel string) bool {
	first, _, _ := strings.Cut(rel, "/")
	return first == ".zfs" || first == RecycleDir || first == UploadDir
}

// wormRule returns the rule with the shortest grace that covers rel.
func (x *child) wormRule(rel string) (time.Duration, bool) {
	if rel == "." || wormExempt(rel) {
		return 0, false
	}
	var grace time.Duration
	found := false
	for _, w := range x.worm {
		if w.Folder == "" || rel == w.Folder || strings.HasPrefix(rel, w.Folder+"/") {
			g := time.Duration(w.GraceSeconds) * time.Second
			if !found || g < grace {
				grace, found = g, true
			}
		}
	}
	return grace, found
}

func wormRefusal(rel string) error {
	return apierr.New(apierr.Forbidden, "%s is write-once: its grace period is over, so it can no longer be changed, moved or deleted", rel)
}

// lockedNow reports whether an entry under a rule of grace is past it.
func (x *child) lockedNow(fi iofs.FileInfo, grace time.Duration) bool {
	return !x.now().Before(ctime(fi).Add(grace))
}

func (x *child) now() time.Time {
	if x.clock != nil {
		return x.clock()
	}
	return time.Now()
}

// wormCheckContent refuses to overwrite rel when it is locked.
func (x *child) wormCheckContent(rel string) error {
	if len(x.worm) == 0 {
		return nil
	}
	grace, ok := x.wormRule(rel)
	if !ok {
		return nil
	}
	fi, err := x.root.Lstat(rel)
	if errors.Is(err, iofs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if x.lockedNow(fi, grace) {
		return wormRefusal(rel)
	}
	return nil
}

// wormCheckRemove refuses to move or delete rel when it is a write-once folder or one above it, when it is locked,
// or when it is a folder with anything locked below it.
func (x *child) wormCheckRemove(rel string) error {
	if len(x.worm) == 0 || wormExempt(rel) {
		return nil
	}
	for _, w := range x.worm {
		if w.Folder == "" {
			continue
		}
		if rel == w.Folder || rel == "." || strings.HasPrefix(w.Folder, rel+"/") {
			return apierr.New(apierr.Forbidden, "%s is or holds a write-once folder: it cannot be moved or deleted", rel)
		}
	}
	if err := x.wormCheckContent(rel); err != nil {
		return err
	}
	fi, err := x.root.Lstat(rel)
	if err != nil || !fi.IsDir() {
		return nil
	}
	seen := 0
	return iofs.WalkDir(x.root.FS(), rel, func(name string, de iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if seen++; seen > maxWormWalk {
			return apierr.New(apierr.Forbidden, "%s holds too many entries to check against its write-once rule", rel)
		}
		grace, ok := x.wormRule(name)
		if !ok {
			return nil
		}
		info, err := de.Info()
		if err != nil {
			return err
		}
		if x.lockedNow(info, grace) {
			return wormRefusal(name)
		}
		return nil
	})
}
