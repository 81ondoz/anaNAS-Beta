// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/agenttest"
)

// devZFS is a tiny in-memory ZFS for TestDevServer: creates, destroys, attach/replace (with a resilver that
// advances for five seconds), snapshots, rollback, clone and scrub show up in the next list.
type devZFS struct {
	mu       sync.Mutex
	pools    []*devPool
	disks    []devDisk
	datasets []map[string]any
	snaps    []map[string]any // in creation order
}

type devPool struct {
	name, layout    string
	disks           []string
	resilver, scrub time.Time
	scrubbing       bool
}

type devDisk struct {
	id, dev string
	reason  string // "" for a free disk
}

const resilverFor = 5 * time.Second

func installDevZFS(a *agenttest.Agent) {
	z := &devZFS{
		pools: []*devPool{{name: "tank", layout: "mirror", disks: []string{"ata-TANK1", "ata-TANK2"}},
			{name: "solo", layout: "single", disks: []string{"ata-SOLO1"}}},
		disks: []devDisk{{"ata-FREE1", "/dev/sdf", ""}, {"ata-FREE2", "/dev/sdg", ""}, {"ata-FREE3", "/dev/sdh", ""},
			{"ata-OLD1", "/dev/sdi", "partitioned"}},
	}
	for _, d := range []string{"tank", "tank/nas", "tank/nas/photos", "tank/nas/docs", "tank/backups", "solo"} {
		z.datasets = append(z.datasets, ds(d, "/"+d, 1<<20, nil))
	}
	now := time.Now().Unix()
	for _, s := range [][3]any{{"tank/nas", "before-upgrade", now - 86400}, {"tank/nas", "ananas-daily-20260101-0000", now - 7200},
		{"tank/nas", "ananas-hourly-20260101-0000", now - 7200}, {"tank/nas/photos", "holiday", now - 3600},
		{"tank/backups", "weekly", now - 600}} {
		z.snaps = append(z.snaps, snap(s[0].(string), s[1].(string), int(s[2].(int64))))
	}

	on := func(op string, p any, fn func() (any, error)) {
		a.SetHandler(op, func(raw json.RawMessage) (any, error) {
			z.mu.Lock()
			defer z.mu.Unlock()
			reflect.ValueOf(p).Elem().SetZero()
			if err := json.Unmarshal(raw, p); err != nil {
				return nil, err
			}
			return fn()
		})
	}
	// One parameter struct for every operation.
	var raw struct {
		Pool, Name, Layout, Device, Disk, Root, Dataset, Snapshot, Target string
		Confirm                                                           string `json:"confirm_name"`
		Disks                                                             []string
		Properties                                                        map[string]any
		Recursive                                                         bool
		DestroyNewer                                                      bool `json:"destroy_newer"`
	}
	pool := func(n string) (*devPool, error) {
		for _, x := range z.pools {
			if x.name == n {
				return x, nil
			}
		}
		return nil, fmt.Errorf("no such pool %s", n)
	}
	find := func(l []map[string]any, key, v string) int {
		return slices.IndexFunc(l, func(m map[string]any) bool { return m[key] == v })
	}
	on("zfs.disk.list", &raw, func() (any, error) {
		out := []map[string]any{}
		add := func(d devDisk, free bool, reason any) {
			out = append(out, map[string]any{"id": d.id, "dev": d.dev, "size_bytes": 1 << 40, "model": "DEV DISK",
				"serial": strings.TrimPrefix(d.id, "ata-"), "free": free, "reason": reason, "contents": []any{}, "guests": []int{}, "wipe_blocker": nil})
		}
		for _, x := range z.pools {
			for _, id := range x.disks {
				add(devDisk{id, "/dev/" + id, ""}, false, "in_use")
			}
		}
		for _, d := range z.disks {
			add(d, d.reason == "", map[bool]any{true: nil, false: d.reason}[d.reason == ""])
		}
		return map[string]any{"disks": out}, nil
	})
	// takeDisk removes a free disk from the free list.
	takeDisk := func(id string) error {
		i := slices.IndexFunc(z.disks, func(d devDisk) bool { return d.id == id && d.reason == "" })
		if i < 0 {
			return fmt.Errorf("disk %s is not free", id)
		}
		z.disks = slices.Delete(z.disks, i, i+1)
		return nil
	}
	on("zfs.pool.create", &raw, func() (any, error) {
		if _, err := pool(raw.Name); err == nil {
			return nil, fmt.Errorf("pool %s exists", raw.Name)
		}
		for _, d := range raw.Disks {
			if err := takeDisk(d); err != nil {
				return nil, err
			}
		}
		z.pools = append(z.pools, &devPool{name: raw.Name, layout: raw.Layout, disks: raw.Disks})
		z.datasets = append(z.datasets, ds(raw.Name, "/"+raw.Name, 1<<20, nil))
		return map[string]any{"pool": raw.Name}, nil
	})
	swap := func(replace bool) func() (any, error) {
		return func() (any, error) {
			x, err := pool(raw.Pool)
			if err != nil {
				return nil, err
			}
			i := slices.Index(x.disks, raw.Device)
			if i < 0 {
				return nil, fmt.Errorf("no device %s", raw.Device)
			}
			if err := takeDisk(raw.Disk); err != nil {
				return nil, err
			}
			if replace {
				z.disks = append(z.disks, devDisk{raw.Device, "/dev/" + raw.Device, ""})
				x.disks[i] = raw.Disk
			} else {
				x.disks = append(x.disks, raw.Disk)
				x.layout = map[bool]string{true: "mirror", false: x.layout}[x.layout == "single"]
			}
			x.resilver = time.Now()
			return map[string]any{"pool": x.name}, nil
		}
	}
	on("zfs.pool.attach", &raw, swap(false))
	on("zfs.pool.replace", &raw, swap(true))
	scrub := func(start bool) func() (any, error) {
		return func() (any, error) {
			x, err := pool(raw.Pool)
			if err != nil {
				return nil, err
			}
			x.scrubbing, x.scrub = start, time.Now()
			return map[string]any{"pool": x.name}, nil
		}
	}
	on("zfs.pool.scrub.start", &raw, scrub(true))
	on("zfs.pool.scrub.stop", &raw, scrub(false))
	on("zfs.pool.status", &raw, func() (any, error) {
		out := []map[string]any{}
		for _, x := range z.pools {
			if raw.Pool != "" && raw.Pool != x.name {
				continue
			}
			leaf := func(id string) map[string]any {
				return map[string]any{"name": id, "type": "disk", "state": "ONLINE", "class": "normal", "path": "/dev/disk/by-id/" + id,
					"read_errors": 0, "write_errors": 0, "checksum_errors": 0, "children": []any{}}
			}
			kids := []any{}
			for _, id := range x.disks {
				kids = append(kids, leaf(id))
			}
			vdev := leaf(x.disks[0])
			if x.layout != "single" {
				vdev = map[string]any{"name": x.layout + "-0", "type": strings.TrimRight(x.layout, "0123456789"), "state": "ONLINE",
					"class": "normal", "path": nil, "read_errors": 0, "write_errors": 0, "checksum_errors": 0, "children": kids}
			}
			var scan any
			total := int64(1 << 30)
			scanOf := func(fn, state string, start time.Time, done int64) any {
				var end any
				if state == "finished" {
					end = start.Add(resilverFor).Unix()
				}
				return map[string]any{"function": fn, "state": state, "start_time": start.Unix(), "end_time": end,
					"errors": 0, "examined_bytes": done, "to_examine_bytes": total}
			}
			if !x.resilver.IsZero() {
				age := time.Since(x.resilver)
				if age < resilverFor {
					scan = scanOf("RESILVER", "scanning", x.resilver, total*int64(age)/int64(resilverFor))
				} else {
					scan = scanOf("RESILVER", "finished", x.resilver, total)
				}
			}
			if !x.scrub.IsZero() && x.scrub.After(x.resilver) {
				state := map[bool]string{true: "scanning", false: "canceled"}[x.scrubbing]
				scan = scanOf("SCRUB", state, x.scrub, total/3)
			}
			out = append(out, map[string]any{"name": x.name, "state": "ONLINE", "size_bytes": 2 << 40, "allocated_bytes": 1 << 30,
				"free_bytes": 2<<40 - 1<<30, "fragmentation_percent": 1, "capacity_percent": 1, "error_count": 0,
				"redundant": x.layout != "single", "status": nil, "action": nil, "scan": scan, "vdevs": []any{vdev}})
		}
		return map[string]any{"pools": out}, nil
	})

	on("zfs.dataset.list", &raw, func() (any, error) {
		out := []map[string]any{}
		for _, d := range z.datasets {
			if n := d["name"].(string); raw.Root == "" || n == raw.Root || strings.HasPrefix(n, raw.Root+"/") {
				out = append(out, d)
			}
		}
		return map[string]any{"datasets": out}, nil
	})
	apply := func(d map[string]any) {
		for k, v := range raw.Properties {
			switch k {
			case "recordsize":
				if s, _ := v.(string); s != "inherit" {
					n := int64(1024)
					fmt.Sscanf(strings.TrimRight(s, "KM"), "%d", &n)
					d["record_size_bytes"] = n * map[bool]int64{true: 1 << 20, false: 1 << 10}[strings.HasSuffix(s, "M")]
				}
			case "quota_bytes", "refquota_bytes", "reservation_bytes":
				d[k] = v
			default:
				if v != "inherit" {
					d[k] = v
				}
			}
		}
	}
	on("zfs.dataset.create", &raw, func() (any, error) {
		parent, _, _ := strings.Cut(raw.Name, "/")
		if i := strings.LastIndex(raw.Name, "/"); i > 0 {
			parent = raw.Name[:i]
		}
		if find(z.datasets, "name", raw.Name) >= 0 || find(z.datasets, "name", parent) < 0 {
			return nil, fmt.Errorf("cannot create %s", raw.Name)
		}
		d := ds(raw.Name, "/"+raw.Name, 96<<10, nil)
		apply(d)
		z.datasets = append(z.datasets, d)
		return map[string]any{"dataset": raw.Name}, nil
	})
	on("zfs.dataset.update", &raw, func() (any, error) {
		i := find(z.datasets, "name", raw.Name)
		if i < 0 {
			return nil, fmt.Errorf("no such dataset")
		}
		apply(z.datasets[i])
		return map[string]any{"dataset": raw.Name}, nil
	})
	gone := func(root string, deep bool) func(string) bool {
		return func(n string) bool { return n == root || (deep && strings.HasPrefix(n, root+"/")) }
	}
	on("zfs.dataset.destroy", &raw, func() (any, error) {
		if raw.Confirm != raw.Name || !strings.Contains(raw.Name, "/") {
			return nil, fmt.Errorf("refused")
		}
		g := gone(raw.Name, true)
		if !raw.Recursive && slices.ContainsFunc(z.datasets, func(d map[string]any) bool { return g(d["name"].(string)) && d["name"] != raw.Name }) {
			return nil, fmt.Errorf("dataset has children")
		}
		z.datasets = slices.DeleteFunc(z.datasets, func(d map[string]any) bool { return g(d["name"].(string)) })
		z.snaps = slices.DeleteFunc(z.snaps, func(s map[string]any) bool { return g(s["dataset"].(string)) })
		return map[string]any{"dataset": raw.Name}, nil
	})

	on("zfs.snapshot.list", &raw, func() (any, error) {
		out := []map[string]any{}
		for _, s := range z.snaps {
			if g := gone(raw.Dataset, raw.Recursive); g(s["dataset"].(string)) {
				out = append(out, s)
			}
		}
		return map[string]any{"snapshots": out}, nil
	})
	on("zfs.snapshot.create", &raw, func() (any, error) {
		for _, d := range z.datasets {
			if n := d["name"].(string); gone(raw.Dataset, raw.Recursive)(n) {
				if slices.ContainsFunc(z.snaps, func(s map[string]any) bool { return s["name"] == n+"@"+raw.Name }) {
					return nil, fmt.Errorf("snapshot exists")
				}
				z.snaps = append(z.snaps, snap(n, raw.Name, int(time.Now().Unix())))
			}
		}
		return map[string]any{"snapshot": raw.Dataset + "@" + raw.Name}, nil
	})
	on("zfs.snapshot.destroy", &raw, func() (any, error) {
		if raw.Confirm != raw.Snapshot {
			return nil, fmt.Errorf("refused")
		}
		z.snaps = slices.DeleteFunc(z.snaps, func(s map[string]any) bool { return s["name"] == raw.Snapshot })
		return map[string]any{"snapshot": raw.Snapshot}, nil
	})
	on("zfs.snapshot.rollback", &raw, func() (any, error) {
		i := find(z.snaps, "name", raw.Snapshot)
		if raw.Confirm != raw.Snapshot || i < 0 {
			return nil, fmt.Errorf("refused")
		}
		dset := z.snaps[i]["dataset"]
		newer := func(j int) bool { return j > i && z.snaps[j]["dataset"] == dset }
		var keep []map[string]any
		for j, s := range z.snaps {
			if newer(j) && !raw.DestroyNewer {
				return nil, fmt.Errorf("newer snapshots exist")
			}
			if !newer(j) {
				keep = append(keep, s)
			}
		}
		z.snaps = keep
		return map[string]any{"snapshot": raw.Snapshot}, nil
	})
	on("zfs.snapshot.clone", &raw, func() (any, error) {
		if find(z.snaps, "name", raw.Snapshot) < 0 || find(z.datasets, "name", raw.Target) >= 0 {
			return nil, fmt.Errorf("cannot clone")
		}
		z.datasets = append(z.datasets, ds(raw.Target, "/"+raw.Target, 96<<10, map[string]any{"origin": raw.Snapshot}))
		return map[string]any{"dataset": raw.Target}, nil
	})
}

// TestDevZFS drives the fake through the API: every result is checked against the agent contract.
func TestDevZFS(t *testing.T) {
	e := newEnv(t, nil)
	installDevZFS(e.agent)
	a := e.admin()
	get := func(path string) string { return string(a.expect(200, a.do("GET", "/api/v1"+path, nil)).body) }

	a.expect(201, a.do("POST", "/api/v1/storage/pools", map[string]any{"name": "fresh", "layout": "single", "disks": []string{"ata-FREE1"}}))
	a.expect(204, a.do("POST", "/api/v1/storage/pools/fresh/attach", map[string]string{"device": "ata-FREE1", "disk": "ata-FREE2"}))
	if s := get("/storage/pools"); !strings.Contains(s, `"RESILVER"`) || !strings.Contains(s, `"scanning"`) || !strings.Contains(s, "mirror-0") {
		t.Fatalf("no resilver after attach: %s", s)
	}
	a.expect(204, a.do("POST", "/api/v1/storage/pools/tank/scrub", nil))
	a.expect(204, a.do("DELETE", "/api/v1/storage/pools/tank/scrub", nil))
	if s := get("/storage/free-disks"); strings.Count(s, `"free":true`) != 1 {
		t.Fatalf("free disks: %s", s)
	}
	a.expect(201, a.do("POST", "/api/v1/storage/datasets", map[string]any{"name": "tank/new", "properties": map[string]any{"recordsize": "1M", "compression": "zstd"}}))
	a.expect(200, a.do("PATCH", "/api/v1/storage/datasets", map[string]any{"name": "tank/new", "properties": map[string]any{"quota_bytes": 1 << 30}}))
	if s := get("/storage/datasets?root=tank/new"); !strings.Contains(s, `"tank/new"`) || !strings.Contains(s, `"zstd"`) {
		t.Fatalf("created dataset: %s", s)
	}
	a.expect(201, a.do("POST", "/api/v1/snapshots", map[string]any{"dataset": "tank/new", "name": "one"}))
	a.expect(201, a.do("POST", "/api/v1/snapshots", map[string]any{"dataset": "tank/new", "name": "two"}))
	var pv struct{ Newer []string }
	a.expect(200, a.do("GET", "/api/v1/snapshots/rollback-preview?snapshot=tank/new@one", nil)).into(t, &pv)
	if len(pv.Newer) != 1 {
		t.Fatalf("newer: %v", pv.Newer)
	}
	a.expect(204, a.do("POST", "/api/v1/snapshots/rollback", map[string]any{"snapshot": "tank/new@one", "confirm_name": "tank/new@one", "seen_newer": pv.Newer}))
	a.expect(201, a.do("POST", "/api/v1/snapshots/clone", map[string]any{"snapshot": "tank/new@one", "target": "tank/cl"}))
	var f struct{ Snapshots int }
	a.expect(200, a.do("GET", "/api/v1/storage/datasets/destroy-preview?name=tank/new", nil)).into(t, &f)
	if f.Snapshots != 1 {
		t.Fatalf("snapshots after rollback: %d", f.Snapshots)
	}
	a.expect(204, a.do("POST", "/api/v1/storage/datasets/destroy", map[string]any{"name": "tank/new", "confirm_name": "tank/new", "recursive": true,
		"seen": map[string]any{"children": []string{}, "snapshots": 1}}))
	if s := get("/storage/datasets?root=tank/new"); strings.Contains(s, `"tank/new"`) {
		t.Fatalf("destroyed dataset still listed: %s", s)
	}
}
