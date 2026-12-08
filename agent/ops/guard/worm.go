// SPDX-License-Identifier: AGPL-3.0-only

package guard

import (
	"context"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/81ondoz/ananas/agent/internal/guardstate"
)

// The write-once sweep (contract 1.13,). Every minute the watcher walks the folders of each rule and
// sets the immutable flag (FS_IMMUTABLE_FL) on every regular file whose last change is older than the grace period,
// so NFS, the Files app and the host obey the rule as Samba's vfs_worm does. The flag is never cleared by the agent:
// removing a rule only stops new files from being locked. Only regular files are locked (a folder stays open for new
// files), on the dataset's own file system (a dataset mounted below is not crossed), never in .zfs, the recycle bins,
// the upload area or the canaries.

// WormStatus is the sweep's part of guard.status.
type WormStatus struct {
	LastSweep string   `json:"last_sweep,omitempty"`
	Locked    int      `json:"locked"`
	Errors    []string `json:"errors"`
}

// fullSweepEvery is how often every file is looked at again, not only the ones whose grace ended since the last sweep
// (a file the sweep could not lock before is tried again).
const fullSweepEvery = 24 * time.Hour

// validFolder checks a rule's folder: empty, or a clean relative path outside the names no rule covers.
func validFolder(f string) bool {
	if f == "" {
		return true
	}
	if len(f) > 1024 || strings.HasPrefix(f, "/") || path.Clean(f) != f || f == "." || f == ".." ||
		strings.HasPrefix(f, "../") {
		return false
	}
	for _, r := range f {
		if unicode.IsControl(r) {
			return false
		}
	}
	first, _, _ := strings.Cut(f, "/")
	return first != ".zfs" && first != ".recycle" && first != ".ananas-upload"
}

// wormExempt reports the names the sweep never locks, relative to the dataset root.
func wormExempt(rel string) bool {
	first, _, _ := strings.Cut(rel, "/")
	if first == ".zfs" || first == ".recycle" || first == ".ananas-upload" {
		return true
	}
	return !strings.Contains(rel, "/") && guardstate.IsCanary(rel)
}

// WormStep runs one sweep over every rule.
func (g *Guard) WormStep(ctx context.Context) {
	g.mu.Lock()
	rules := append([]guardstate.Worm(nil), g.r.Worm...)
	prev, full := g.wormPrev, g.wormFull
	g.mu.Unlock()
	now := g.d.Now()
	since := prev
	if full.IsZero() || now.Sub(full) >= fullSweepEvery {
		since, full = time.Time{}, now
	}
	locked, errs := 0, []string{}
	for _, w := range rules {
		if ctx.Err() != nil {
			return
		}
		n, e := lockTree(ctx, w.Path, w.Folder, time.Duration(w.GraceSeconds)*time.Second, now, since)
		locked += n
		for _, m := range e {
			if len(errs) < 20 {
				errs = append(errs, w.Dataset+": "+m)
			}
		}
	}
	g.mu.Lock()
	g.wormPrev, g.wormFull = now, full
	g.worm.LastSweep = now.UTC().Format(time.RFC3339)
	g.worm.Locked += locked
	g.worm.Errors = errs
	g.mu.Unlock()
}

// lockable reports whether a file under a rule must be locked now: its grace is over, and it was not over at the last
// sweep already (since; the zero time means every file).
func lockable(changed time.Time, grace time.Duration, now, since time.Time) bool {
	end := changed.Add(grace)
	if now.Before(end) {
		return false
	}
	return since.IsZero() || end.After(since.Add(-time.Minute))
}
