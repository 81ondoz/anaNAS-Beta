// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

// ---- zfs.disk.list (contents, guests and wipe blockers since contract 1.11,) ----

type lsblkDev struct {
	Name        string     `json:"name"`
	Type        string     `json:"type"`
	Size        flexUint   `json:"size"`
	Model       *string    `json:"model"`
	Serial      *string    `json:"serial"`
	FSType      *string    `json:"fstype"`
	Label       *string    `json:"label"`
	UUID        *string    `json:"uuid"`
	PartUUID    *string    `json:"partuuid"`
	PartLabel   *string    `json:"partlabel"`
	Mountpoints []*string  `json:"mountpoints"`
	IDLink      *string    `json:"id-link"`
	Children    []lsblkDev `json:"children"`
}

type diskPart struct {
	Dev         string   `json:"dev"`
	Type        string   `json:"type"`
	SizeBytes   uint64   `json:"size_bytes"`
	FSType      *string  `json:"fstype"`
	Label       *string  `json:"label"`
	Mountpoints []string `json:"mountpoints"`
}

type diskInfo struct {
	ID          string     `json:"id"`
	Dev         string     `json:"dev"`
	SizeBytes   uint64     `json:"size_bytes"`
	Model       *string    `json:"model"`
	Serial      *string    `json:"serial"`
	Free        bool       `json:"free"`
	Reason      *string    `json:"reason"`
	Contents    []diskPart `json:"contents"`
	Guests      []int      `json:"guests"`
	WipeBlocker *string    `json:"wipe_blocker"`
}

type diskListResult struct {
	Disks []diskInfo `json:"disks"`
}

func nonEmpty(s *string) *string {
	if s == nil {
		return nil
	}
	t := strings.TrimSpace(*s)
	if t == "" {
		return nil
	}
	return &t
}

func strp(s string) *string { return &s }

// classify says whether a whole disk may be given to ZFS. Anything that suggests data makes it not free.
func classify(b lsblkDev) *string {
	reason := ""
	switch {
	case len(b.Children) > 0:
		reason = "in_use"
		for _, c := range b.Children {
			if c.Type == "part" {
				reason = "partitioned"
			}
		}
	case nonEmpty(b.FSType) != nil:
		reason = "filesystem"
	default:
		for _, m := range b.Mountpoints {
			if nonEmpty(m) != nil {
				reason = "mounted"
			}
		}
	}
	if reason == "" {
		return nil
	}
	return &reason
}

// walk calls f for the disk and every device below it (partitions, LVM volumes, RAID and crypt devices).
func walk(b lsblkDev, f func(lsblkDev)) {
	f(b)
	for _, c := range b.Children {
		walk(c, f)
	}
}

func mounts(b lsblkDev) []string {
	out := []string{}
	for _, m := range b.Mountpoints {
		if v := nonEmpty(m); v != nil {
			out = append(out, *v)
		}
	}
	return out
}

// systemMounts are the mount points that make a disk hold the running system.
var systemMounts = map[string]bool{"/": true, "/boot": true, "/boot/efi": true, "/usr": true, "/var": true, "[SWAP]": true}

// hostFacts are what the wipe guards need beyond lsblk: the imported pools, the pool of the system, and the
// devices named by the configuration of each Proxmox guest.
type hostFacts struct {
	imported   map[string]bool
	poolsKnown bool // false when zpool list failed: every ZFS member then counts as part of an imported pool
	systemPool string
	guestDevs  map[string][]int // kernel name (sdb, sdb1, nvme0n1) -> guest IDs
	// storagePools are the ZFS pools a Proxmox storage names (/etc/pve/storage.cfg): imported or not, their disks
	// may hold guest volumes.
	storagePools map[string]bool
	// configured are the file systems the host mounts by its own configuration (/etc/fstab, systemd mount units):
	// "UUID=...", "LABEL=...", "PARTUUID=...", "PARTLABEL=..." and kernel names. A "dir" storage that is not
	// mounted right now is one of them.
	configured map[string]bool
}

// blocker says why zfs.disk.wipe must leave a disk alone, or nil. The order gives the most useful reason first.
func blocker(b lsblkDev, h hostFacts) *string {
	var system, mounted, pool, lvm, raid bool
	guest := false
	var visit func(n lsblkDev, top bool)
	visit = func(n lsblkDev, top bool) {
		for _, c := range n.Children {
			visit(c, false)
		}
		// A child that is not a partition is a stacked device (device-mapper, multipath, bcache, a loop device, md):
		// something on the host uses the disk through it, so it is never wiped.
		if !top && n.Type != "part" {
			raid = true
		}
		if h.configuredDev(n) {
			mounted = true
		}
		for _, m := range mounts(n) {
			mounted = true
			if systemMounts[m] {
				system = true
			}
		}
		fstype, label := "", ""
		if v := nonEmpty(n.FSType); v != nil {
			fstype = *v
		}
		if v := nonEmpty(n.Label); v != nil {
			label = *v
		}
		switch {
		case fstype == "zfs_member" && label != "" && label == h.systemPool:
			system = true
		case fstype == "zfs_member" && label != "" && h.storagePools[label]:
			guest = true // a pool a Proxmox storage names holds guest volumes, imported or not
		case fstype == "zfs_member" && (h.imported[label] || !h.poolsKnown):
			pool = true
		case fstype == "LVM2_member" || n.Type == "lvm":
			lvm = true
		case fstype == "linux_raid_member" || fstype == "crypto_LUKS" || strings.HasPrefix(n.Type, "raid") ||
			n.Type == "crypt" || n.Type == "md":
			raid = true
		}
		if len(h.guestDevs[n.Name]) > 0 {
			guest = true
		}
	}
	visit(b, true)
	switch {
	case system:
		return strp("system")
	case guest:
		return strp("guest")
	case pool:
		return strp("pool")
	case lvm:
		return strp("lvm")
	case raid:
		return strp("raid")
	case mounted:
		return strp("mounted")
	}
	return nil
}

func (d Deps) facts(ctx context.Context) hostFacts {
	h := hostFacts{imported: map[string]bool{}, guestDevs: map[string][]int{}}
	out, err := d.Sys.Exec.Run(ctx, "zpool", "list", "-H", "-o", "name")
	if err == nil {
		h.poolsKnown = true
		for _, n := range strings.Fields(string(out.Stdout)) {
			h.imported[n] = true
		}
	} else if errors.Is(err, sysexec.ErrNotInstalled) {
		h.poolsKnown = true // no ZFS on the host: no pool is imported
	}
	if _, ds := SystemRoot(d.Sys.Files); ds != "" {
		h.systemPool, _, _ = strings.Cut(ds, "/")
	}
	h.guestDevs = GuestDevices(d.Sys.Files)
	h.storagePools = storagePools(d.Sys.Files)
	h.configured = configuredFS(d.Sys.Files)
	return h
}

// storagePools reads the pools of the zfspool storages of /etc/pve/storage.cfg ("pool tank/vmdata" names tank).
func storagePools(files fs.FS) map[string]bool {
	out := map[string]bool{}
	data, err := sysexec.ReadFile(files, "etc/pve/storage.cfg", 1<<20)
	if err != nil {
		return out
	}
	zfspool := false
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" && line[0] != ' ' && line[0] != '\t' {
			kind, _, _ := strings.Cut(line, ":")
			zfspool = strings.TrimSpace(kind) == "zfspool"
			continue
		}
		if f := strings.Fields(line); zfspool && len(f) == 2 && f[0] == "pool" {
			name, _, _ := strings.Cut(f[1], "/")
			out[name] = true
		}
	}
	return out
}

// configuredFS reads the devices the host mounts by its own configuration: /etc/fstab and the systemd mount
// units of /etc/systemd/system. Device paths are resolved to kernel names through the /dev/disk links.
func configuredFS(files fs.FS) map[string]bool {
	out := map[string]bool{}
	links := diskLinks(files)
	add := func(spec string) {
		spec = strings.Trim(strings.TrimSpace(spec), "\"")
		switch {
		case strings.HasPrefix(spec, "/dev/"):
			rest := strings.TrimPrefix(spec, "/dev/")
			if k, ok := links[rest]; ok {
				out[k] = true
			} else {
				out[path.Base(rest)] = true
			}
		case strings.Contains(spec, "="):
			key, value, _ := strings.Cut(spec, "=")
			out[strings.ToUpper(key)+"="+value] = true
		}
	}
	if data, err := sysexec.ReadFile(files, "etc/fstab", 1<<20); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if f := strings.Fields(line); len(f) >= 2 && !strings.HasPrefix(f[0], "#") {
				add(f[0])
			}
		}
	}
	if entries, err := fs.ReadDir(files, "etc/systemd/system"); err == nil {
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".mount") {
				continue
			}
			data, err := sysexec.ReadFile(files, "etc/systemd/system/"+e.Name(), 1<<20)
			if err != nil {
				continue
			}
			for _, line := range strings.Split(string(data), "\n") {
				if v, ok := strings.CutPrefix(strings.TrimSpace(line), "What="); ok {
					add(v)
				}
			}
		}
	}
	return out
}

// configuredDev reports a device the host configuration mounts, by kernel name or by file system identity.
func (h hostFacts) configuredDev(n lsblkDev) bool {
	if h.configured[n.Name] {
		return true
	}
	for key, v := range map[string]*string{"UUID=": n.UUID, "LABEL=": n.Label, "PARTUUID=": n.PartUUID, "PARTLABEL=": n.PartLabel} {
		if s := nonEmpty(v); s != nil && h.configured[key+*s] {
			return true
		}
	}
	return false
}

// diskLinks maps every link under /dev/disk (by-id, by-path, by-uuid, by-label, by-partuuid, by-partlabel,
// by-diskseq, ...) and /dev/mapper to the kernel name it points at.
func diskLinks(files fs.FS) map[string]string {
	links := map[string]string{}
	dirs := []string{"dev/mapper"}
	if entries, err := fs.ReadDir(files, "dev/disk"); err == nil {
		for _, e := range entries {
			dirs = append(dirs, "dev/disk/"+e.Name())
		}
	}
	for _, dir := range dirs {
		entries, err := fs.ReadDir(files, dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if target, err := fs.ReadLink(files, dir+"/"+e.Name()); err == nil {
				links[strings.TrimPrefix(dir, "dev/")+"/"+e.Name()] = path.Base(target)
			}
		}
	}
	return links
}

var (
	guestConfRe = regexp.MustCompile(`^([1-9][0-9]{0,8})\.conf$`)
	devTokenRe  = regexp.MustCompile(`/dev/[A-Za-z0-9/_.:+@-]+`)
)

// GuestDevices reads the configuration of every Proxmox guest of this node (/etc/pve/qemu-server and lxc) and
// returns, for each kernel device name a guest names (a disk passed through by /dev/disk/by-id, by-path or
// /dev/sdX, a partition bound into a container), the IDs of those guests. A host without Proxmox gives none.
func GuestDevices(files fs.FS) map[string][]int {
	links := diskLinks(files) // "disk/by-id/X" -> kernel name
	out := map[string][]int{}
	for _, dir := range []string{"etc/pve/qemu-server", "etc/pve/lxc"} {
		entries, err := fs.ReadDir(files, dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			m := guestConfRe.FindStringSubmatch(e.Name())
			if m == nil {
				continue
			}
			id, _ := strconv.Atoi(m[1])
			data, err := sysexec.ReadFile(files, dir+"/"+e.Name(), 1<<20)
			if err != nil {
				continue
			}
			seen := map[string]bool{}
			for _, tok := range devTokenRe.FindAllString(string(data), -1) {
				rest := strings.TrimPrefix(tok, "/dev/")
				var names []string
				if k, ok := links[rest]; ok {
					names = append(names, k)
				}
				switch m, mapper := strings.CutPrefix(rest, "mapper/"); {
				case mapper:
					names = append(names, m) // lsblk names a device-mapper child by its mapper name
				case !strings.Contains(rest, "/"):
					names = append(names, rest)
				case strings.Count(rest, "/") == 1 && !strings.HasPrefix(rest, "disk/"):
					// /dev/<vg>/<lv>: the mapper name doubles the dashes of each part.
					vg, lv, _ := strings.Cut(rest, "/")
					names = append(names, strings.ReplaceAll(vg, "-", "--")+"-"+strings.ReplaceAll(lv, "-", "--"))
				}
				for _, name := range names {
					if !seen[name] {
						seen[name] = true
						out[name] = append(out[name], id)
					}
				}
			}
		}
	}
	return out
}

// SystemRoot reads where "/" is mounted from: the file system type ("zfs", "lvm" for a device-mapper volume, or
// "other") and, for ZFS, the dataset (rpool/ROOT/pve-1).
func SystemRoot(files fs.FS) (rootFS, dataset string) {
	info, err := sysexec.ReadFile(files, "proc/self/mountinfo", 8<<20)
	if err != nil {
		return "other", ""
	}
	for _, line := range strings.Split(string(info), "\n") {
		pre, post, ok := strings.Cut(line, " - ")
		f := strings.Fields(pre)
		if !ok || len(f) < 5 || f[4] != "/" {
			continue
		}
		g := strings.Fields(post)
		if len(g) < 2 {
			continue
		}
		switch {
		case g[0] == "zfs":
			return "zfs", g[1]
		case strings.HasPrefix(g[1], "/dev/mapper/") || strings.HasPrefix(g[1], "/dev/dm-"):
			return "lvm", ""
		}
		return "other", ""
	}
	return "other", ""
}

func (d Deps) lsblk(ctx context.Context) ([]lsblkDev, error) {
	out, err := d.run(ctx, "lsblk", "-J", "-b", "-o", "NAME,TYPE,SIZE,MODEL,SERIAL,FSTYPE,LABEL,UUID,PARTUUID,PARTLABEL,MOUNTPOINTS,ID-LINK")
	if err != nil {
		return nil, err
	}
	var doc struct {
		Blockdevices []lsblkDev `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, apierr.New(apierr.ExecFailed, "lsblk returned invalid JSON")
	}
	return doc.Blockdevices, nil
}

type diskEntry struct {
	info diskInfo
	dev  lsblkDev
}

func (d Deps) diskEntries(ctx context.Context) ([]diskEntry, error) {
	devs, err := d.lsblk(ctx)
	if err != nil {
		return nil, err
	}
	h := d.facts(ctx)
	res := []diskEntry{}
	for _, b := range devs {
		id := nonEmpty(b.IDLink)
		if b.Type != "disk" || b.Size == 0 || id == nil || validate.DiskID(*id) != nil {
			continue
		}
		info := diskInfo{
			ID: *id, Dev: "/dev/" + b.Name, SizeBytes: uint64(b.Size), Model: nonEmpty(b.Model),
			Serial: nonEmpty(b.Serial), Contents: []diskPart{}, Guests: []int{},
		}
		guests := map[int]bool{}
		walk(b, func(n lsblkDev) {
			for _, g := range h.guestDevs[n.Name] {
				guests[g] = true
			}
			if n.Name == b.Name && nonEmpty(n.FSType) == nil && len(mounts(n)) == 0 {
				return // the bare disk itself says nothing
			}
			info.Contents = append(info.Contents, diskPart{Dev: "/dev/" + n.Name, Type: n.Type, SizeBytes: uint64(n.Size),
				FSType: nonEmpty(n.FSType), Label: nonEmpty(n.Label), Mountpoints: mounts(n)})
		})
		for g := range guests {
			info.Guests = append(info.Guests, g)
		}
		sort.Ints(info.Guests)
		info.WipeBlocker = blocker(b, h)
		info.Reason = classify(b)
		switch {
		case info.WipeBlocker != nil && *info.WipeBlocker == "system":
			info.Reason = strp("system")
		case len(info.Guests) > 0:
			info.Reason = strp("guest") // a disk passed raw to a VM looks empty to lsblk
		}
		info.Free = info.Reason == nil
		res = append(res, diskEntry{info: info, dev: b})
	}
	sort.Slice(res, func(i, j int) bool { return res[i].info.ID < res[j].info.ID })
	return res, nil
}

func (d Deps) disks(ctx context.Context) ([]diskInfo, error) {
	entries, err := d.diskEntries(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]diskInfo, len(entries))
	for i, e := range entries {
		out[i] = e.info
	}
	return out, nil
}

func (d Deps) diskList(ctx context.Context, _ json.RawMessage) (any, error) {
	disks, err := d.disks(ctx)
	if err != nil {
		return nil, err
	}
	return diskListResult{Disks: disks}, nil
}

// ---- zfs.disk.wipe (contract 1.11,) ----

type wipeParams struct {
	ID      string `json:"id"`
	Confirm string `json:"confirm"`
}

type wipeResult struct {
	ID      string   `json:"id"`
	Cleared []string `json:"cleared"`
}

// diskWipe clears a whole disk named by its by-id link: the ZFS labels of every zfs_member on it, then every
// signature of each partition and of the disk (wipefs -a also erases both GPT headers). It refuses anything the
// guards of blocker find, and needs the serial (or the id of a disk without one) typed again.
func (d Deps) diskWipe(ctx context.Context, raw json.RawMessage) (any, error) {
	var p wipeParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, apierr.New(apierr.InvalidParams, "invalid parameters")
	}
	if err := validate.DiskID(p.ID); err != nil {
		return nil, err
	}
	entries, err := d.diskEntries(ctx)
	if err != nil {
		return nil, err
	}
	var e *diskEntry
	for i := range entries {
		if entries[i].info.ID == p.ID {
			e = &entries[i]
		}
	}
	if e == nil {
		return nil, apierr.New(apierr.NotFound, "disk %s was not found", p.ID)
	}
	want := p.ID
	if e.info.Serial != nil {
		want = *e.info.Serial
	}
	if p.Confirm != want {
		return nil, apierr.New(apierr.InvalidParams, "confirm must be the serial number of the disk (its id when it has none)")
	}
	if e.info.WipeBlocker != nil {
		return nil, apierr.New(apierr.DiskInUse, "disk %s cannot be wiped (%s)", p.ID, *e.info.WipeBlocker)
	}
	ctx = sysexec.WithTimeout(ctx, 2*time.Minute)
	cleared := []string{}
	targets := []lsblkDev{}
	for _, c := range e.dev.Children {
		targets = append(targets, c)
	}
	targets = append(targets, e.dev)
	for _, t := range targets {
		dev := "/dev/" + t.Name
		if v := nonEmpty(t.FSType); v != nil && *v == "zfs_member" {
			// An exported pool's labels: -f is needed for a pool that is not imported here; an imported one
			// was refused above, and zpool refuses an active device anyway.
			if _, err := d.run(ctx, "zpool", "labelclear", "-f", dev); err != nil {
				return nil, err
			}
		}
		if _, err := d.run(ctx, "wipefs", "-a", dev); err != nil {
			return nil, err
		}
		cleared = append(cleared, dev)
	}
	_, _ = d.run(ctx, "udevadm", "settle", "--timeout=10")
	return wipeResult{ID: p.ID, Cleared: cleared}, nil
}

// StorageCheck prints where NAS storage can come from on this host, as key=value lines for install.sh: the system
// file system and dataset, the number of free and of wipeable disks, and refusal=no_storage when there is none
// (one disk with Proxmox on LVM:). It returns the exit code: 0, or 3 for the refusal, 1 on an error.
func StorageCheck(ctx context.Context, sys sysexec.System, w io.Writer) int {
	d := Deps{Sys: sys, Pools: validate.NewPools()}
	rootFS, rootDS := SystemRoot(sys.Files)
	disks, err := d.disks(ctx)
	if err != nil {
		fmt.Fprintf(w, "error=%v\n", err)
		return 1
	}
	free, wipeable := 0, 0
	for _, dk := range disks {
		switch {
		case dk.Free:
			free++
		case dk.WipeBlocker == nil:
			wipeable++
		}
	}
	fmt.Fprintf(w, "root_fs=%s\nroot_dataset=%s\nfree_disks=%d\nwipeable_disks=%d\n", rootFS, rootDS, free, wipeable)
	if rootFS != "zfs" && free == 0 && wipeable == 0 {
		fmt.Fprintln(w, "refusal=no_storage")
		return 3
	}
	return 0
}
