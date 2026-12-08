// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

// LockProperty is the ZFS user property that holds a dataset's lock date (contract 1.13): before it the agent
// itself refuses to destroy or roll back the dataset, to destroy its snapshots and to release their holds (guard.release
// included), whatever the backend asks. ZFS inherits it, so the datasets below a locked one are locked too. It is
// written only by zfs.dataset.lock, which moves it later and never earlier; it does not hold against root on the host.
const LockProperty = "ananas:lock-until"

// maxLockYears bounds a lock date: far enough for any retention, near enough that a typo is not forever.
const maxLockYears = 100

// unreadable stands for a lock value the agent cannot parse (written by hand on the host): it locks (fail closed).
var unreadable = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// parseLock reads one value of the property: "-" or empty is no lock.
func parseLock(v string) time.Time {
	v = strings.TrimSpace(v)
	if v == "" || v == "-" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return unreadable
	}
	return t.UTC()
}

// Locks returns the lock date in force (set on the dataset or inherited) of each name; a dataset without one maps to
// the zero time.
func Locks(ctx context.Context, sys sysexec.System, names ...string) (map[string]time.Time, error) {
	return locks(ctx, func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return sysexec.Op(ctx, sys.Exec, name, args...)
	}, names...)
}

type runFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

func locks(ctx context.Context, run runFunc, names ...string) (map[string]time.Time, error) {
	res := map[string]time.Time{}
	if len(names) == 0 {
		return res, nil
	}
	args := append([]string{"get", "-H", "-p", "-o", "name,value", LockProperty}, names...)
	out, err := run(ctx, "zfs", args...)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name, value, ok := strings.Cut(line, "\t")
		if ok {
			res[name] = parseLock(value)
		}
	}
	for _, n := range names {
		if _, ok := res[n]; !ok {
			return nil, apierr.New(apierr.ExecFailed, "unexpected output format")
		}
	}
	return res, nil
}

// CheckUnlocked refuses with "locked" when any of the names has a lock date after now.
func CheckUnlocked(ctx context.Context, sys sysexec.System, now time.Time, names ...string) error {
	l, err := Locks(ctx, sys, names...)
	if err != nil {
		return err
	}
	return refuseLocked(l, now, names)
}

func refuseLocked(locks map[string]time.Time, now time.Time, names []string) error {
	for _, n := range names {
		if until := locks[n]; until.After(now) {
			if until.Equal(unreadable) {
				return apierr.New(apierr.Locked, "%s carries a lock date the agent cannot read: it stays locked", n)
			}
			return apierr.New(apierr.Locked, "%s is locked until %s", n, until.Format(time.RFC3339))
		}
	}
	return nil
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// checkUnlocked runs on the long context of the write it guards: it is part of it.
func (d Deps) checkUnlocked(ctx context.Context, names ...string) error {
	l, err := locks(ctx, d.runLong, names...)
	if err != nil {
		return err
	}
	return refuseLocked(l, d.now(), names)
}

// ---- zfs.dataset.lock ----

type lockParams struct {
	Dataset string `json:"dataset"`
	Until   string `json:"until"`
}

type lockResult struct {
	Dataset   string `json:"dataset"`
	LockUntil string `json:"lock_until"`
}

func (d Deps) datasetLock(ctx context.Context, raw json.RawMessage) (any, error) {
	var p lockParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badParams()
	}
	if err := d.Pools.CheckDataset(p.Dataset); err != nil {
		return nil, err
	}
	if !strings.Contains(p.Dataset, "/") || d.Pools.IsRoot(p.Dataset) {
		return nil, apierr.New(apierr.InvalidParams, "a pool root or a NAS root cannot be locked: lock a dataset below it")
	}
	until, err := time.Parse(time.RFC3339, p.Until)
	if err != nil {
		return nil, apierr.New(apierr.InvalidParams, "until must be an RFC 3339 time")
	}
	until = until.UTC().Truncate(time.Second)
	now := d.now()
	if !until.After(now) {
		return nil, apierr.New(apierr.InvalidParams, "the lock date must be in the future")
	}
	if until.After(now.AddDate(maxLockYears, 0, 0)) {
		return nil, apierr.New(apierr.InvalidParams, "the lock date may be at most %d years ahead", maxLockYears)
	}
	if _, _, err := d.tree(ctx, p.Dataset); err != nil {
		return nil, err
	}
	locks, err := Locks(ctx, d.Sys, p.Dataset)
	if err != nil {
		return nil, err
	}
	// Extend only: the date in force, set here or inherited, may be moved later, never earlier.
	if cur := locks[p.Dataset]; cur.After(until) {
		return nil, apierr.New(apierr.InvalidParams, "the lock date can only be extended: %s is locked until %s",
			p.Dataset, cur.Format(time.RFC3339))
	}
	value := until.Format(time.RFC3339)
	if _, err := d.runLong(ctx, "zfs", "set", LockProperty+"="+value, p.Dataset); err != nil {
		return nil, err
	}
	return lockResult{Dataset: p.Dataset, LockUntil: value}, nil
}
