// SPDX-License-Identifier: AGPL-3.0-only

// Package validate holds the validators shared by agent operations. JSON schemas reject malformed input first;
// these functions are the second, authoritative check and the only place where the NAS pool allowlist is
// enforced.
package validate

import (
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// MaxNameLen is the longest ZFS name the agent accepts (ZFS itself allows 255).
const MaxNameLen = 255

// Patterns are deliberately stricter than ZFS: no spaces, no '%', no '#', and every component starts with an
// alphanumeric character, so "." and ".." components and option-like names ("-o") cannot be expressed.
const (
	PoolPattern      = `^[A-Za-z][A-Za-z0-9_.:-]*$`
	ComponentPattern = `^[A-Za-z0-9][A-Za-z0-9_.:-]*$`
)

var (
	poolRe      = regexp.MustCompile(PoolPattern)
	componentRe = regexp.MustCompile(ComponentPattern)
)

// PoolName checks the syntax of a pool name.
func PoolName(name string) error {
	if name == "" || len(name) > MaxNameLen || !poolRe.MatchString(name) {
		return apierr.New(apierr.InvalidParams, "invalid pool name")
	}
	return nil
}

// DatasetName checks the syntax of a dataset name (pool or pool/a/b) and returns its pool.
func DatasetName(name string) (pool string, err error) {
	if name == "" || len(name) > MaxNameLen {
		return "", apierr.New(apierr.InvalidParams, "invalid dataset name")
	}
	parts := strings.Split(name, "/")
	if !poolRe.MatchString(parts[0]) {
		return "", apierr.New(apierr.InvalidParams, "invalid dataset name")
	}
	for _, p := range parts[1:] {
		if !componentRe.MatchString(p) {
			return "", apierr.New(apierr.InvalidParams, "invalid dataset name")
		}
	}
	return parts[0], nil
}

// Pools is the set of NAS roots: the datasets the agent may work in. A root is a whole pool (nas_pools,
// and the managed pools found at start or created by the agent) or a dataset of a pool the agent does not own
// (nas_roots, for example rpool/nas on a host with Proxmox installed on ZFS, where rpool/ROOT and rpool/data stay
// out of reach). It is safe for concurrent use.
type Pools struct {
	mu    sync.RWMutex
	roots map[string]bool
}

// NewPools returns a set holding the roots given: pool names or dataset names.
func NewPools(roots ...string) *Pools {
	p := &Pools{roots: map[string]bool{}}
	for _, n := range roots {
		p.roots[n] = true
	}
	return p
}

// Add declares a root (a pool the agent created).
func (p *Pools) Add(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.roots[name] = true
}

// Roots returns the declared roots, sorted.
func (p *Pools) Roots() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.roots))
	for n := range p.roots {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Names returns the pools that hold a root, sorted: the pools whose health and I/O the agent reports.
func (p *Pools) Names() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	seen := map[string]bool{}
	out := []string{}
	for n := range p.roots {
		pool, _, _ := strings.Cut(n, "/")
		if !seen[pool] {
			seen[pool] = true
			out = append(out, pool)
		}
	}
	sort.Strings(out)
	return out
}

// Has reports whether a root lives in pool.
func (p *Pools) Has(pool string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for n := range p.roots {
		if n == pool || strings.HasPrefix(n, pool+"/") {
			return true
		}
	}
	return false
}

// Whole reports whether the whole pool is a root (the agent may change its vdevs).
func (p *Pools) Whole(pool string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.roots[pool]
}

// RootOf returns the root that holds dataset (the longest one), or false when the dataset is outside every root.
func (p *Pools) RootOf(dataset string) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	best := ""
	for n := range p.roots {
		if (dataset == n || strings.HasPrefix(dataset, n+"/")) && len(n) > len(best) {
			best = n
		}
	}
	return best, best != ""
}

// IsRoot reports whether dataset is itself a root: a root is never a share, and is never destroyed.
func (p *Pools) IsRoot(dataset string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.roots[dataset]
}

// CheckPool validates a pool name and requires a root in it: enough to read its state or scrub it.
func (p *Pools) CheckPool(name string) error {
	if err := PoolName(name); err != nil {
		return err
	}
	if !p.Has(name) {
		return apierr.New(apierr.ForbiddenPool, "pool is not declared as a NAS pool")
	}
	return nil
}

// CheckWholePool validates a pool name and requires the whole pool to be a root: needed to change its disks.
func (p *Pools) CheckWholePool(name string) error {
	if err := p.CheckPool(name); err != nil {
		return err
	}
	if !p.Whole(name) {
		return apierr.New(apierr.ForbiddenPool, "only a dataset of this pool is a NAS root: its disks are not anaNAS's")
	}
	return nil
}

// CheckDataset validates a dataset name and requires it to be a root or below one.
func (p *Pools) CheckDataset(name string) error {
	if _, err := DatasetName(name); err != nil {
		return err
	}
	if _, ok := p.RootOf(name); !ok {
		return apierr.New(apierr.ForbiddenPool, "dataset is outside the NAS roots")
	}
	return nil
}

// VdevPattern is the syntax of a device name: a /dev/disk/by-id link name or a leaf vdev name from zpool status.
const VdevPattern = `^[A-Za-z0-9][A-Za-z0-9_.:+-]{0,199}$`

var (
	vdevRe     = regexp.MustCompile(VdevPattern)
	partSuffix = regexp.MustCompile(`-part[0-9]+$`)
)

// VdevName checks the name of a leaf vdev.
func VdevName(name string) error {
	if !vdevRe.MatchString(name) {
		return apierr.New(apierr.InvalidParams, "invalid device name")
	}
	return nil
}

// DiskID checks a /dev/disk/by-id link name of a whole disk: partition links are refused.
func DiskID(id string) error {
	if err := VdevName(id); err != nil {
		return apierr.New(apierr.InvalidParams, "invalid disk id")
	}
	if partSuffix.MatchString(id) {
		return apierr.New(apierr.InvalidParams, "a partition cannot be used, give the whole disk")
	}
	return nil
}

// MaxSnapshotLen is the longest snapshot name (the part after "@") the agent accepts; the whole name stays within MaxNameLen.
const MaxSnapshotLen = 100

// SnapshotName checks a full snapshot name, dataset@snap, and returns its two parts.
func SnapshotName(full string) (dataset, snap string, err error) {
	if len(full) > MaxNameLen || strings.Count(full, "@") != 1 {
		return "", "", apierr.New(apierr.InvalidParams, "invalid snapshot name")
	}
	dataset, snap, _ = strings.Cut(full, "@")
	if _, err := DatasetName(dataset); err != nil || len(snap) > MaxSnapshotLen || !componentRe.MatchString(snap) {
		return "", "", apierr.New(apierr.InvalidParams, "invalid snapshot name")
	}
	return dataset, snap, nil
}

// CheckSnapshot validates a full snapshot name and requires its pool to be declared.
func (p *Pools) CheckSnapshot(full string) (dataset, snap string, err error) {
	dataset, snap, err = SnapshotName(full)
	if err != nil {
		return "", "", err
	}
	if err := p.CheckDataset(dataset); err != nil {
		return "", "", err
	}
	return dataset, snap, nil
}

// guestRe matches the names Proxmox VE gives to guest disks: vm-100-disk-0, subvol-101-disk-0, base-102-disk-0,
// basevol-103-disk-0, and the cloud-init and state volumes (vm-100-cloudinit, vm-100-state-x).
var guestRe = regexp.MustCompile(`^(vm|base|subvol|basevol)-[0-9]+-`)

// GuestVolume reports whether any component of a dataset name is named like a Proxmox guest volume. The agent
// never writes to one, even inside a NAS pool.
func GuestVolume(name string) bool {
	for _, p := range strings.Split(name, "/")[1:] {
		if guestRe.MatchString(p) {
			return true
		}
	}
	return false
}
