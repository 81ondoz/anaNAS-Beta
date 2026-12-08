// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

const byID = "/dev/disk/by-id/"

// requireFree refuses, with disk_in_use, any id that is unknown or carries data. This is the only gate before
// a disk is handed to zpool, which is never run with -f.
func (d Deps) requireFree(ctx context.Context, ids ...string) error {
	disks, err := d.disks(ctx)
	if err != nil {
		return err
	}
	byName := map[string]diskInfo{}
	for _, dk := range disks {
		byName[dk.ID] = dk
	}
	for _, id := range ids {
		dk, ok := byName[id]
		switch {
		case !ok:
			return apierr.New(apierr.DiskInUse, "disk %s was not found", id)
		case !dk.Free:
			return apierr.New(apierr.DiskInUse, "disk %s is not free (%s)", id, *dk.Reason)
		}
	}
	return nil
}

// ---- zfs.pool.create ----

type createParams struct {
	Name   string   `json:"name"`
	Layout string   `json:"layout"`
	Disks  []string `json:"disks"`
}

type poolResult struct {
	Pool string `json:"pool"`
}

var layouts = map[string]struct {
	keyword string
	min     int
}{
	"single": {"", 1}, "mirror": {"mirror", 2}, "raidz1": {"raidz1", 3}, "raidz2": {"raidz2", 4}, "raidz3": {"raidz3", 5},
}

// reservedPoolPrefixes are words zpool create reads as vdev keywords instead of a pool name.
var reservedPoolPrefixes = []string{"mirror", "raidz", "draid", "spare", "log", "cache", "special", "dedup"}

// systemDirs are top-level directories: the default mountpoint is /<name>, so a pool of that name would shadow one.
var systemDirs = map[string]bool{"bin": true, "boot": true, "dev": true, "etc": true, "home": true, "lib": true, "lib32": true,
	"lib64": true, "libx32": true, "lost+found": true, "media": true, "mnt": true, "opt": true, "proc": true, "root": true,
	"run": true, "sbin": true, "srv": true, "sys": true, "tmp": true, "usr": true, "var": true}

func (d Deps) poolCreate(ctx context.Context, raw json.RawMessage) (any, error) {
	var p createParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, apierr.New(apierr.InvalidParams, "invalid parameters")
	}
	if err := validate.PoolName(p.Name); err != nil {
		return nil, err
	}
	lower := strings.ToLower(p.Name)
	for _, w := range reservedPoolPrefixes {
		if strings.HasPrefix(lower, w) {
			return nil, apierr.New(apierr.InvalidParams, "this pool name is reserved by zpool")
		}
	}
	if systemDirs[p.Name] {
		return nil, apierr.New(apierr.InvalidParams, "this pool name would shadow a system directory")
	}
	lay, ok := layouts[p.Layout]
	if !ok {
		return nil, apierr.New(apierr.InvalidParams, "unknown layout")
	}
	if len(p.Disks) > 16 || len(p.Disks) < lay.min || (p.Layout == "single" && len(p.Disks) != 1) {
		return nil, apierr.New(apierr.InvalidParams, "layout %s does not fit %d disks", p.Layout, len(p.Disks))
	}
	seen := map[string]bool{}
	for _, id := range p.Disks {
		if err := validate.DiskID(id); err != nil {
			return nil, err
		}
		if seen[id] {
			return nil, apierr.New(apierr.InvalidParams, "duplicate disk")
		}
		seen[id] = true
	}
	if err := d.requireFree(ctx, p.Disks...); err != nil {
		return nil, err
	}
	out, err := d.run(ctx, "zpool", "list", "-H", "-o", "name")
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == p.Name {
			return nil, apierr.New(apierr.AlreadyExists, "a pool with this name exists already")
		}
	}
	args := []string{"create", "-o", "ashift=12", "-O", "compression=lz4", "-O", "acltype=posixacl", "-O", "xattr=sa",
		"-O", "atime=off", "-O", "ananas:managed=on", p.Name}
	if lay.keyword != "" {
		args = append(args, lay.keyword)
	}
	for _, id := range p.Disks {
		args = append(args, byID+id)
	}
	if _, err := d.runLong(ctx, "zpool", args...); err != nil {
		return nil, err
	}
	d.Pools.Add(p.Name)
	return poolResult{Pool: p.Name}, nil
}

// ---- zfs.pool.attach and zfs.pool.replace ----

type deviceParams struct {
	Pool   string `json:"pool"`
	Device string `json:"device"`
	Disk   string `json:"disk"`
}

// hasLeaf reports whether name is a leaf data vdev (no children, normal class) anywhere in the tree.
func hasLeaf(tree map[string]rawVdev, name string) bool {
	for key, v := range tree {
		n := v.Name
		if n == "" {
			n = key
		}
		if len(v.Vdevs) > 0 {
			if hasLeaf(v.Vdevs, name) {
				return true
			}
			continue
		}
		if n == name && (v.Class == "" || v.Class == "normal") {
			return true
		}
	}
	return false
}

func (d Deps) poolChange(verb string) func(context.Context, json.RawMessage) (any, error) {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p deviceParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, apierr.New(apierr.InvalidParams, "invalid parameters")
		}
		if err := d.Pools.CheckWholePool(p.Pool); err != nil {
			return nil, err
		}
		if err := validate.VdevName(p.Device); err != nil {
			return nil, err
		}
		if err := validate.DiskID(p.Disk); err != nil {
			return nil, err
		}
		out, err := d.run(ctx, "zpool", "status", "-j", "--json-int", p.Pool)
		if err != nil {
			return nil, err
		}
		var st rawStatus
		if err := json.Unmarshal(out, &st); err != nil {
			return nil, apierr.New(apierr.ExecFailed, "zpool status returned invalid JSON")
		}
		rp, ok := st.Pools[p.Pool]
		if !ok {
			return nil, apierr.New(apierr.ExecFailed, "zpool status did not report the pool")
		}
		found := false
		for _, root := range rp.Vdevs {
			found = found || hasLeaf(root.Vdevs, p.Device)
		}
		if !found {
			return nil, apierr.New(apierr.NotFound, "the pool has no such device")
		}
		if err := d.requireFree(ctx, p.Disk); err != nil {
			return nil, err
		}
		if _, err := d.runLong(ctx, "zpool", verb, p.Pool, p.Device, byID+p.Disk); err != nil {
			return nil, err
		}
		return poolResult{Pool: p.Pool}, nil
	}
}

// ---- zfs.pool.scrub.start and zfs.pool.scrub.stop ----

func (d Deps) scrub(args ...string) func(context.Context, json.RawMessage) (any, error) {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p poolParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, apierr.New(apierr.InvalidParams, "invalid parameters")
		}
		if err := d.Pools.CheckPool(p.Pool); err != nil {
			return nil, err
		}
		if _, err := d.runLong(ctx, "zpool", append(append([]string{"scrub"}, args...), p.Pool)...); err != nil {
			return nil, err
		}
		return poolResult{Pool: p.Pool}, nil
	}
}
