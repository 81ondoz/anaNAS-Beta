// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

// A mountpoint ends up in smb.conf and in the exports file: anything but plain path characters is refused.
var mountpointRe = regexp.MustCompile(`^(/[A-Za-z0-9_.:-]+)+$`)

// ShareRoots returns the mountpoint of every dataset a Samba share or an NFS export is to serve. Each must be
// Servable (a NAS file system below a pool root, no volume or Proxmox guest volume at or below it, every file
// system below it mounted: invariants 5 and 6) and outside the backup area `<pool>/backup`, which holds the
// iPhone backups and is never shared (the Samba and NFS operations used to check only that a
// dataset was mounted, so a pool root, a container's root file system or the backup area could be shared).
// Every name is checked against the NAS pools before any command runs.
func ShareRoots(ctx context.Context, sys sysexec.System, pools *validate.Pools, datasets []string) (map[string]string, error) {
	out := map[string]string{}
	for _, ds := range datasets {
		if err := pools.CheckDataset(ds); err != nil {
			return nil, err
		}
		root, _ := pools.RootOf(ds)
		if rest := strings.TrimPrefix(ds, root+"/"); rest != ds && (rest == "backup" || strings.HasPrefix(rest, "backup/")) {
			return nil, apierr.New(apierr.ForbiddenPool, "the backup area %s/backup is never shared", root)
		}
	}
	for _, ds := range datasets {
		if _, done := out[ds]; done {
			continue
		}
		mp, err := Servable(ctx, sys, pools, ds)
		if err != nil {
			return nil, err
		}
		out[ds] = mp
	}
	return out, nil
}

// Servable returns the mountpoint of a dataset that may be the root of a share or a sync task: a NAS file system
// below a pool root, with no volume or Proxmox guest volume anywhere below it (os.Root, Samba and rclone cross
// mount points: invariant 6) and every file system below it mounted (an unmounted child leaves an empty folder
// of the parent, and writes there land in the parent: invariant 5).
func Servable(ctx context.Context, sys sysexec.System, pools *validate.Pools, dataset string) (string, error) {
	if err := pools.CheckDataset(dataset); err != nil {
		return "", err
	}
	if !strings.Contains(dataset, "/") || pools.IsRoot(dataset) {
		return "", apierr.New(apierr.ForbiddenPool, "a pool root or a NAS root is never a share")
	}
	if validate.GuestVolume(dataset) {
		return "", apierr.New(apierr.ForbiddenPool, "Proxmox guest volumes are not NAS datasets")
	}
	res, err := sys.Exec.Run(ctx, "zfs", "list", "-H", "-o", "name,type,mountpoint,mounted", "-r", "-t", "filesystem,volume", dataset)
	if err != nil {
		var ee *sysexec.ExitError
		switch {
		case errors.Is(err, sysexec.ErrNotInstalled):
			return "", apierr.New(apierr.NotInstalled, "zfs is not installed")
		case errors.As(err, &ee) && strings.Contains(ee.Stderr, "does not exist"):
			return "", apierr.New(apierr.NotFound, "dataset does not exist")
		}
		return "", apierr.New(apierr.ExecFailed, "zfs list failed")
	}
	mp := ""
	for _, line := range strings.Split(strings.TrimSpace(string(res.Stdout)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			continue
		}
		switch {
		case f[1] != "filesystem" || validate.GuestVolume(f[0]):
			return "", apierr.New(apierr.ForbiddenPool, "a volume or Proxmox guest volume (%s) is below %s", f[0], dataset)
		case f[3] != "yes" && f[0] == dataset:
			return "", apierr.New(apierr.Busy, "the dataset %s is not mounted", dataset)
		case f[3] != "yes":
			return "", apierr.New(apierr.Busy, "the dataset %s below %s is not mounted", f[0], dataset)
		case f[0] == dataset:
			if !mountpointRe.MatchString(f[2]) || strings.Contains(f[2], "/../") || strings.HasSuffix(f[2], "/..") {
				return "", apierr.New(apierr.InvalidParams, "dataset %s is not mounted at a plain path", dataset)
			}
			mp = f[2]
		}
	}
	if mp == "" {
		return "", apierr.New(apierr.NotFound, "dataset does not exist")
	}
	return mp, nil
}
