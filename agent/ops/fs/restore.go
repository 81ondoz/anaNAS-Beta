// SPDX-License-Identifier: AGPL-3.0-only

package fs

import (
	"fmt"
	iofs "io/fs"
	"os"
	"regexp"
	"strings"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

var snapNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,99}$`)

// restore copies paths from .zfs/snapshot/<snapshot> back into place (contract 1.13,), as the account: a path
// it may not read in the snapshot or write in the share fails and is logged, and the others go on. Existing files are
// replaced (the write-once rule still applies); missing ones are created.
func (x *child) restore(p params) (any, error) {
	if !snapNameRe.MatchString(p.Snapshot) {
		return nil, bad("invalid snapshot name")
	}
	if len(p.Paths) == 0 || len(p.Paths) > 1000 {
		return nil, bad("give 1 to 1000 paths")
	}
	rels := make([]string, 0, len(p.Paths))
	for _, raw := range p.Paths {
		rel, err := cleanTarget(raw)
		if err != nil {
			return nil, err
		}
		rels = append(rels, rel)
	}
	base := ".zfs/snapshot/" + p.Snapshot
	if fi, err := x.root.Lstat(base); err != nil || !fi.IsDir() {
		return nil, apierr.New(apierr.NotFound, "no such snapshot")
	}
	srcs := make([]string, len(rels))
	for i, rel := range rels {
		srcs[i] = base + "/" + rel
	}
	total, done, files := x.total(srcs...), int64(0), 0
	failed := []string{}
	for i, rel := range rels {
		src := srcs[i]
		err := x.walk(src, func(name string, de iofs.DirEntry) error {
			target := rel + strings.TrimPrefix(name, src)
			if de.IsDir() {
				if err := x.root.Mkdir(target, 0o770); err != nil && !os.IsExist(err) {
					return err
				}
				return nil
			}
			n, err := x.copyFile(name, target, os.O_TRUNC)
			done += n
			files++
			x.progress(done, total, "Restoring "+target)
			return err
		})
		if err != nil {
			msg := sysexec.FirstLine(fail(err).Error())
			failed = append(failed, p.Paths[i]+": "+msg)
			x.warn("could not restore %s: %s", p.Paths[i], msg)
		}
	}
	res := map[string]any{"files": files, "bytes": done, "failed": failed}
	if len(failed) > 0 {
		return res, fmt.Errorf("%d of %d paths could not be restored", len(failed), len(rels))
	}
	return res, nil
}
