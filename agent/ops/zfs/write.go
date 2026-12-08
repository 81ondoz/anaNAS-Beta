// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

// ---- properties ----

// props are the dataset properties the agent lets the backend change. Every key is optional.
type props struct {
	Compression      *string `json:"compression"`
	Recordsize       *string `json:"recordsize"`
	Atime            *string `json:"atime"`
	QuotaBytes       *uint64 `json:"quota_bytes"`
	RefquotaBytes    *uint64 `json:"refquota_bytes"`
	ReservationBytes *uint64 `json:"reservation_bytes"`
}

var propValues = map[string]map[string]bool{
	"compression": {"lz4": true, "zstd": true, "off": true, "inherit": true},
	"recordsize": {"4K": true, "8K": true, "16K": true, "32K": true, "64K": true, "128K": true, "256K": true,
		"512K": true, "1M": true, "inherit": true},
	"atime": {"on": true, "off": true, "inherit": true},
}

// kv is one property in ZFS terms.
type kv struct{ key, value string }

// render returns the properties to set and the keys to inherit, in a fixed order. Values are re-checked here
// so the handler holds even if the schema is bypassed.
func (p props) render() (set []kv, inherit []string, err error) {
	for _, e := range []struct {
		key string
		val *string
	}{{"compression", p.Compression}, {"recordsize", p.Recordsize}, {"atime", p.Atime}} {
		switch {
		case e.val == nil:
		case !propValues[e.key][*e.val]:
			return nil, nil, apierr.New(apierr.InvalidParams, "invalid value for %s", e.key)
		case *e.val == "inherit":
			inherit = append(inherit, e.key)
		default:
			set = append(set, kv{e.key, *e.val})
		}
	}
	for _, e := range []struct {
		key string
		val *uint64
	}{{"quota", p.QuotaBytes}, {"refquota", p.RefquotaBytes}, {"reservation", p.ReservationBytes}} {
		switch {
		case e.val == nil:
		case *e.val == 0:
			set = append(set, kv{e.key, "none"})
		default:
			set = append(set, kv{e.key, strconv.FormatUint(*e.val, 10)})
		}
	}
	return set, inherit, nil
}

type datasetResult struct {
	Dataset string `json:"dataset"`
}

type snapshotResult struct {
	Snapshot string `json:"snapshot"`
}

func badParams() error { return apierr.New(apierr.InvalidParams, "invalid parameters") }

// confirm requires the confirmation to be the name, byte for byte.
func confirm(name, confirmName string) error {
	if name != confirmName {
		return apierr.New(apierr.InvalidParams, "confirmation does not match")
	}
	return nil
}

func flag(on bool, f string) []string {
	if on {
		return []string{f}
	}
	return nil
}

// guestErr is the refusal for a Proxmox guest volume or any ZFS volume.
func guestErr() error {
	return apierr.New(apierr.Forbidden, "volumes and Proxmox guest volumes are never changed by anaNAS")
}

// tree lists name and its descendants and splits them: the file systems anaNAS may write to, and whether any
// volume or guest volume sits below. The name itself must be an eligible file system. The listing runs on the
// long context of a write: it is part of it.
func (d Deps) tree(ctx context.Context, name string) (eligible []string, guests bool, err error) {
	if validate.GuestVolume(name) {
		return nil, false, guestErr()
	}
	out, err := d.runLong(ctx, "zfs", "list", "-H", "-o", "name,type", "-r", "-t", "filesystem,volume", name)
	if err != nil {
		return nil, false, err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		n, typ, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		if typ != "filesystem" || validate.GuestVolume(n) {
			if n == name {
				return nil, false, guestErr()
			}
			guests = true
			continue
		}
		eligible = append(eligible, n)
	}
	if len(eligible) == 0 || eligible[0] != name {
		return nil, false, apierr.New(apierr.NotFound, "dataset does not exist")
	}
	return eligible, guests, nil
}

// ---- zfs.dataset.create and zfs.dataset.update ----

type datasetCreateParams struct {
	Name       string `json:"name"`
	Properties props  `json:"properties"`
}

func (d Deps) datasetCreate(ctx context.Context, raw json.RawMessage) (any, error) {
	var p datasetCreateParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badParams()
	}
	if err := d.Pools.CheckDataset(p.Name); err != nil {
		return nil, err
	}
	if validate.GuestVolume(p.Name) {
		return nil, guestErr()
	}
	set, _, err := p.Properties.render()
	if err != nil {
		return nil, err
	}
	// Nothing in a NAS dataset may become a set-user-ID program or a device node.
	args := []string{"create", "-o", "setuid=off", "-o", "devices=off"}
	for _, e := range set {
		args = append(args, "-o", e.key+"="+e.value)
	}
	if _, err := d.runLong(ctx, "zfs", append(args, p.Name)...); err != nil {
		return nil, err
	}
	return datasetResult{Dataset: p.Name}, nil
}

func (d Deps) datasetUpdate(ctx context.Context, raw json.RawMessage) (any, error) {
	var p datasetCreateParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badParams()
	}
	if err := d.Pools.CheckDataset(p.Name); err != nil {
		return nil, err
	}
	set, inherit, err := p.Properties.render()
	if err != nil {
		return nil, err
	}
	if len(set)+len(inherit) == 0 {
		return nil, apierr.New(apierr.InvalidParams, "no property given")
	}
	if _, _, err := d.tree(ctx, p.Name); err != nil {
		return nil, err
	}
	if len(set) > 0 {
		args := []string{"set"}
		for _, e := range set {
			args = append(args, e.key+"="+e.value)
		}
		if _, err := d.runLong(ctx, "zfs", append(args, p.Name)...); err != nil {
			return nil, err
		}
	}
	for _, key := range inherit {
		if _, err := d.runLong(ctx, "zfs", "inherit", key, p.Name); err != nil {
			return nil, err
		}
	}
	return datasetResult{Dataset: p.Name}, nil
}

// ---- zfs.dataset.destroy ----

type datasetDestroyParams struct {
	Name        string `json:"name"`
	ConfirmName string `json:"confirm_name"`
	Recursive   bool   `json:"recursive"`
}

func (d Deps) datasetDestroy(ctx context.Context, raw json.RawMessage) (any, error) {
	var p datasetDestroyParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badParams()
	}
	if err := d.Pools.CheckDataset(p.Name); err != nil {
		return nil, err
	}
	if err := confirm(p.Name, p.ConfirmName); err != nil {
		return nil, err
	}
	if !strings.Contains(p.Name, "/") || d.Pools.IsRoot(p.Name) {
		return nil, apierr.New(apierr.InvalidParams, "a pool root or a NAS root cannot be destroyed")
	}
	if err := d.idle(ctx, p.Name); err != nil {
		return nil, err
	}
	eligible, guests, err := d.tree(ctx, p.Name)
	if err != nil {
		return nil, err
	} else if guests && p.Recursive {
		return nil, guestErr()
	}
	// A lock date in force on the dataset or one below it refuses the destroy.
	if err := d.checkUnlocked(ctx, eligible...); err != nil {
		return nil, err
	}
	args := append(append([]string{"destroy"}, flag(p.Recursive, "-r")...), p.Name)
	if _, err := d.runLong(ctx, "zfs", args...); err != nil {
		return nil, err
	}
	return datasetResult{Dataset: p.Name}, nil
}

// ---- snapshots ----

type snapshotCreateParams struct {
	Dataset   string `json:"dataset"`
	Name      string `json:"name"`
	Recursive bool   `json:"recursive"`
}

func (d Deps) snapshotCreate(ctx context.Context, raw json.RawMessage) (any, error) {
	var p snapshotCreateParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badParams()
	}
	if err := d.Pools.CheckDataset(p.Dataset); err != nil {
		return nil, err
	}
	full := p.Dataset + "@" + p.Name
	if _, _, err := d.Pools.CheckSnapshot(full); err != nil {
		return nil, err
	}
	eligible, guests, err := d.tree(ctx, p.Dataset)
	if err != nil {
		return nil, err
	}
	args := append(append([]string{"snapshot"}, flag(p.Recursive, "-r")...), full)
	if p.Recursive && guests {
		// One atomic snapshot of every eligible file system, skipping the guest volumes below.
		args = []string{"snapshot"}
		for _, ds := range eligible {
			args = append(args, ds+"@"+p.Name)
		}
	}
	if _, err := d.runLong(ctx, "zfs", args...); err != nil {
		return nil, err
	}
	return snapshotResult{Snapshot: full}, nil
}

type snapshotChangeParams struct {
	Snapshot     string `json:"snapshot"`
	ConfirmName  string `json:"confirm_name"`
	Recursive    bool   `json:"recursive"`
	DestroyNewer bool   `json:"destroy_newer"`
}

// snapshotChange builds zfs.snapshot.destroy and zfs.snapshot.rollback: both need the exact name confirmed.
func (d Deps) snapshotChange(verb string) func(context.Context, json.RawMessage) (any, error) {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p snapshotChangeParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, badParams()
		}
		dataset, snap, err := d.Pools.CheckSnapshot(p.Snapshot)
		if err != nil {
			return nil, err
		}
		if err := confirm(p.Snapshot, p.ConfirmName); err != nil {
			return nil, err
		}
		if verb == "rollback" {
			if err := d.idle(ctx, dataset); err != nil {
				return nil, err
			}
		}
		eligible, guests, err := d.tree(ctx, dataset)
		if err != nil {
			return nil, err
		}
		// Before a lock date neither the dataset can be rolled back nor any snapshot of it (or, recursively, of the
		// datasets below it) destroyed.
		locked := []string{dataset}
		if verb == "destroy" && p.Recursive {
			locked = eligible
		}
		if err := d.checkUnlocked(ctx, locked...); err != nil {
			return nil, err
		}
		if verb == "destroy" && p.Recursive && guests {
			// Destroy the snapshot on each eligible file system that has it; the guest volumes keep theirs.
			for _, ds := range eligible {
				if _, err := d.runLong(ctx, "zfs", "destroy", ds+"@"+snap); err != nil && ds == dataset {
					return nil, err
				}
			}
			return snapshotResult{Snapshot: p.Snapshot}, nil
		}
		args := []string{verb}
		if verb == "destroy" {
			args = append(args, flag(p.Recursive, "-r")...)
		} else {
			args = append(args, flag(p.DestroyNewer, "-r")...)
		}
		if _, err := d.runLong(ctx, "zfs", append(args, p.Snapshot)...); err != nil {
			return nil, err
		}
		return snapshotResult{Snapshot: p.Snapshot}, nil
	}
}

type snapshotCloneParams struct {
	Snapshot string `json:"snapshot"`
	Target   string `json:"target"`
}

func (d Deps) snapshotClone(ctx context.Context, raw json.RawMessage) (any, error) {
	var p snapshotCloneParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badParams()
	}
	src, _, err := d.Pools.CheckSnapshot(p.Snapshot)
	if err != nil {
		return nil, err
	}
	if err := d.Pools.CheckDataset(p.Target); err != nil {
		return nil, err
	}
	srcPool, _ := validate.DatasetName(src)
	if targetPool, _ := validate.DatasetName(p.Target); targetPool != srcPool {
		return nil, apierr.New(apierr.InvalidParams, "the clone must be in the pool of the snapshot")
	}
	if validate.GuestVolume(p.Target) {
		return nil, guestErr()
	}
	if _, _, err := d.tree(ctx, src); err != nil {
		return nil, err
	}
	if _, err := d.runLong(ctx, "zfs", "clone", "-o", "setuid=off", "-o", "devices=off", p.Snapshot, p.Target); err != nil {
		return nil, err
	}
	return datasetResult{Dataset: p.Target}, nil
}
