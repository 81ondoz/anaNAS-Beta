// SPDX-License-Identifier: AGPL-3.0-only

// Package zfs implements the operations of the "zfs" family: the reads zfs.pool.status, zfs.dataset.list and
// zfs.snapshot.list, the disk and pool operations of pool.go and the dataset and snapshot writes of write.go.
// Every name is checked against the pools declared as NAS before a command is started.
package zfs

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

// Deps are the dependencies of the family.
type Deps struct {
	Sys   sysexec.System
	Pools *validate.Pools
	// Writing reports whether a job is writing a dataset (or one above or below it); nil means none ever is.
	Writing func(ctx context.Context, dataset string) bool
	// Now is the clock of the lock dates; nil means time.Now.
	Now func() time.Time
}

// idle refuses a rollback or destroy while a job writes the dataset (invariant 8).
func (d Deps) idle(ctx context.Context, dataset string) error {
	if d.Writing != nil && d.Writing(ctx, dataset) {
		return apierr.New(apierr.Busy, "a job is writing %s; stop it first", dataset)
	}
	return nil
}

// Ops returns the operations of the family.
func Ops(d Deps) []registry.Op {
	return []registry.Op{
		{Name: "zfs.pool.status", Handler: d.poolStatus},
		{Name: "zfs.dataset.list", Handler: d.datasetList},
		{Name: "zfs.snapshot.list", Handler: d.snapshotList},
		{Name: "zfs.disk.list", Handler: d.diskList},
		{Name: "zfs.disk.wipe", Handler: d.diskWipe}, // contract 1.11
		{Name: "zfs.disk.smart", Handler: d.diskSmart},
		{Name: "zfs.disk.smart.test", Handler: d.diskSmartTest},
		{Name: "zfs.disk.spindown.apply", Handler: d.spindownApply},
		{Name: "zfs.pool.events", Handler: d.poolEvents},
		{Name: "zfs.pool.create", Handler: d.poolCreate},
		{Name: "zfs.pool.attach", Handler: d.poolChange("attach")},
		{Name: "zfs.pool.replace", Handler: d.poolChange("replace")},
		{Name: "zfs.pool.scrub.start", Handler: d.scrub()},
		{Name: "zfs.pool.scrub.stop", Handler: d.scrub("-s")},
		{Name: "zfs.dataset.create", Handler: d.datasetCreate},
		{Name: "zfs.dataset.update", Handler: d.datasetUpdate},
		{Name: "zfs.dataset.destroy", Handler: d.datasetDestroy},
		{Name: "zfs.snapshot.create", Handler: d.snapshotCreate},
		{Name: "zfs.snapshot.destroy", Handler: d.snapshotChange("destroy")},
		{Name: "zfs.snapshot.rollback", Handler: d.snapshotChange("rollback")},
		{Name: "zfs.snapshot.clone", Handler: d.snapshotClone},
		{Name: "zfs.dataset.lock", Handler: d.datasetLock},   // contract 1.13
		{Name: "zfs.snapshot.diff", Handler: d.snapshotDiff}, // contract 1.13
	}
}

// runLong starts a write command: it outlives the request (a client that goes away must not kill a destroy or
// rollback halfway) and is bounded by its own ten minutes.
func (d Deps) runLong(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
	defer cancel()
	return d.run(sysexec.WithTimeout(ctx, 10*time.Minute), name, args...)
}

// run starts zfs or zpool and maps failures to contract errors.
func (d Deps) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := d.Sys.Exec.Run(ctx, name, args...)
	if err == nil {
		return out.Stdout, nil
	}
	if errors.Is(err, sysexec.ErrNotInstalled) {
		return nil, apierr.New(apierr.NotInstalled, "%s is not installed", name)
	}
	if errors.Is(err, sysexec.ErrOutputTooLarge) {
		return nil, apierr.New(apierr.Busy, "%s printed more than the agent reads (32 MiB)", name)
	}
	var ee *sysexec.ExitError
	if errors.As(err, &ee) {
		msg := sysexec.FirstLine(ee.Stderr)
		if strings.Contains(msg, "is busy") || strings.Contains(msg, "currently scrubbing") || strings.Contains(msg, "there is no active scrub") {
			return nil, apierr.New(apierr.Busy, "%s", msg)
		}
		switch {
		case strings.Contains(msg, "dataset already exists"):
			return nil, apierr.New(apierr.AlreadyExists, "%s", msg)
		case strings.Contains(msg, "has children"), strings.Contains(msg, "has dependent clones"), strings.Contains(msg, "more recent snapshots"), strings.Contains(msg, "clones of previous snapshots"):
			return nil, apierr.New(apierr.Busy, "%s", msg)
		case strings.Contains(msg, "out of space"):
			return nil, apierr.New(apierr.NoSpace, "%s", msg)
		}
		if strings.Contains(msg, "does not exist") || strings.Contains(msg, "no such pool") {
			return nil, apierr.New(apierr.NotFound, "pool or dataset does not exist")
		}
		return nil, apierr.New(apierr.ExecFailed, "%s failed: %s", name, msg)
	}
	return nil, apierr.New(apierr.ExecFailed, "%s could not be run", name)
}

// rows splits the output of a "-H" (tab-separated, no header) listing and requires n columns per row.
func rows(out []byte, n int) ([][]string, error) {
	var res [][]string
	for _, line := range strings.Split(strings.ReplaceAll(string(out), "\r", ""), "\n") {
		if line == "" {
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) != n {
			return nil, apierr.New(apierr.ExecFailed, "unexpected output format")
		}
		res = append(res, cols)
	}
	return res, nil
}

func parseUint(s string) (uint64, error) {
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, apierr.New(apierr.ExecFailed, "unexpected number in output")
	}
	return n, nil
}

// optUint returns nil for "-" (property not applicable).
func optUint(s string) (*uint64, error) {
	if s == "-" || s == "" {
		return nil, nil
	}
	n, err := parseUint(s)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// optString returns nil for "-" (property not applicable).
func optString(s string) *string {
	if s == "-" {
		return nil
	}
	return &s
}

// ---- zfs.pool.status ----

type poolParams struct {
	Pool string `json:"pool"`
}

// flexUint decodes a JSON number or a numeric string; anything else becomes 0.
type flexUint uint64

func (f *flexUint) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		n = 0
	}
	*f = flexUint(n)
	return nil
}

type rawVdev struct {
	Name           string             `json:"name"`
	Type           string             `json:"vdev_type"`
	State          string             `json:"state"`
	Class          string             `json:"class"`
	Path           string             `json:"path"`
	ReadErrors     flexUint           `json:"read_errors"`
	WriteErrors    flexUint           `json:"write_errors"`
	ChecksumErrors flexUint           `json:"checksum_errors"`
	Vdevs          map[string]rawVdev `json:"vdevs"`
}

type rawScan struct {
	Function  string   `json:"function"`
	State     string   `json:"state"`
	StartTime flexUint `json:"start_time"`
	EndTime   flexUint `json:"end_time"`
	Errors    flexUint `json:"errors"`
	Examined  flexUint `json:"examined"`
	ToExamine flexUint `json:"to_examine"`
}

type rawPool struct {
	Name       string             `json:"name"`
	State      string             `json:"state"`
	Status     string             `json:"status"`
	Action     string             `json:"action"`
	ErrorCount flexUint           `json:"error_count"`
	Scan       *rawScan           `json:"scan_stats"`
	Vdevs      map[string]rawVdev `json:"vdevs"`
	// Auxiliary vdev groups, reported outside the root vdev.
	Logs    map[string]rawVdev `json:"logs"`
	L2Cache map[string]rawVdev `json:"l2cache"`
	Spares  map[string]rawVdev `json:"spares"`
	Special map[string]rawVdev `json:"special"`
	Dedup   map[string]rawVdev `json:"dedup"`
}

type rawStatus struct {
	Pools map[string]rawPool `json:"pools"`
}

type vdev struct {
	Name           string  `json:"name"`
	Type           string  `json:"type"`
	State          string  `json:"state"`
	Class          string  `json:"class"`
	Path           *string `json:"path"`
	ReadErrors     uint64  `json:"read_errors"`
	WriteErrors    uint64  `json:"write_errors"`
	ChecksumErrors uint64  `json:"checksum_errors"`
	Children       []vdev  `json:"children"`
}

type scan struct {
	Function       string  `json:"function"`
	State          string  `json:"state"`
	StartTime      *uint64 `json:"start_time"`
	EndTime        *uint64 `json:"end_time"`
	Errors         uint64  `json:"errors"`
	ExaminedBytes  uint64  `json:"examined_bytes"`
	ToExamineBytes uint64  `json:"to_examine_bytes"`
}

type poolStatus struct {
	Name                 string  `json:"name"`
	State                string  `json:"state"`
	SizeBytes            uint64  `json:"size_bytes"`
	AllocatedBytes       uint64  `json:"allocated_bytes"`
	FreeBytes            uint64  `json:"free_bytes"`
	FragmentationPercent *uint64 `json:"fragmentation_percent"`
	CapacityPercent      *uint64 `json:"capacity_percent"`
	ErrorCount           uint64  `json:"error_count"`
	Redundant            bool    `json:"redundant"`
	Status               *string `json:"status"`
	Action               *string `json:"action"`
	Scan                 *scan   `json:"scan"`
	Vdevs                []vdev  `json:"vdevs"`
}

type poolStatusResult struct {
	Pools []poolStatus `json:"pools"`
}

func (d Deps) poolStatus(ctx context.Context, raw json.RawMessage) (any, error) {
	var p poolParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, apierr.New(apierr.InvalidParams, "invalid parameters")
	}
	pools := d.Pools.Names()
	if p.Pool != "" {
		if err := d.Pools.CheckPool(p.Pool); err != nil {
			return nil, err
		}
		pools = []string{p.Pool}
	}
	res := poolStatusResult{Pools: []poolStatus{}}
	for _, name := range pools {
		ps, err := d.onePool(ctx, name)
		if err != nil {
			return nil, err
		}
		res.Pools = append(res.Pools, ps)
	}
	return res, nil
}

func (d Deps) onePool(ctx context.Context, name string) (poolStatus, error) {
	var ps poolStatus
	out, err := d.run(ctx, "zpool", "list", "-Hp", "-o", "name,size,allocated,free,fragmentation,capacity,health", name)
	if err != nil {
		return ps, err
	}
	list, err := rows(out, 7)
	if err != nil {
		return ps, err
	}
	if len(list) != 1 || list[0][0] != name {
		return ps, apierr.New(apierr.ExecFailed, "unexpected output format")
	}
	r := list[0]
	ps.Name = name
	if ps.SizeBytes, err = parseUint(r[1]); err != nil {
		return ps, err
	}
	if ps.AllocatedBytes, err = parseUint(r[2]); err != nil {
		return ps, err
	}
	if ps.FreeBytes, err = parseUint(r[3]); err != nil {
		return ps, err
	}
	if ps.FragmentationPercent, err = optUint(r[4]); err != nil {
		return ps, err
	}
	if ps.CapacityPercent, err = optUint(r[5]); err != nil {
		return ps, err
	}
	ps.State = r[6]

	out, err = d.run(ctx, "zpool", "status", "-j", "--json-int", name)
	if err != nil {
		return ps, err
	}
	var st rawStatus
	if err := json.Unmarshal(out, &st); err != nil {
		return ps, apierr.New(apierr.ExecFailed, "zpool status returned invalid JSON")
	}
	rp, ok := st.Pools[name]
	if !ok {
		return ps, apierr.New(apierr.ExecFailed, "zpool status did not report the pool")
	}
	if rp.State != "" {
		ps.State = rp.State
	}
	ps.ErrorCount = uint64(rp.ErrorCount)
	if rp.Status != "" {
		ps.Status = &rp.Status
	}
	if rp.Action != "" {
		ps.Action = &rp.Action
	}
	if rp.Scan != nil {
		ps.Scan = &scan{
			Function: rp.Scan.Function, State: rp.Scan.State,
			Errors: uint64(rp.Scan.Errors), ExaminedBytes: uint64(rp.Scan.Examined),
			ToExamineBytes: uint64(rp.Scan.ToExamine),
		}
		if t := uint64(rp.Scan.StartTime); t > 0 {
			ps.Scan.StartTime = &t
		}
		if t := uint64(rp.Scan.EndTime); t > 0 && rp.Scan.State != "SCANNING" {
			ps.Scan.EndTime = &t
		}
	}

	// "vdevs" holds the root vdev, named after the pool; its children are the top-level data vdevs.
	ps.Vdevs = []vdev{}
	ps.Redundant = true
	data := 0
	for _, root := range rp.Vdevs {
		for _, top := range convertVdevs(root.Vdevs, "") {
			ps.Vdevs = append(ps.Vdevs, top)
			data++
			if top.Type == "disk" || top.Type == "file" {
				ps.Redundant = false
			}
		}
	}
	if data == 0 {
		ps.Redundant = false
	}
	for _, group := range []struct {
		class string
		vdevs map[string]rawVdev
	}{{"special", rp.Special}, {"dedup", rp.Dedup}, {"log", rp.Logs}, {"cache", rp.L2Cache}, {"spare", rp.Spares}} {
		for _, v := range convertVdevs(group.vdevs, group.class) {
			ps.Vdevs = append(ps.Vdevs, v)
			if (group.class == "special" || group.class == "dedup") && (v.Type == "disk" || v.Type == "file") {
				ps.Redundant = false // losing a special or dedup vdev loses the pool
			}
		}
	}
	return ps, nil
}

func convertVdevs(in map[string]rawVdev, class string) []vdev {
	out := []vdev{}
	for key, rv := range in {
		v := vdev{
			Name: rv.Name, Type: rv.Type, State: rv.State, Class: rv.Class,
			ReadErrors: uint64(rv.ReadErrors), WriteErrors: uint64(rv.WriteErrors),
			ChecksumErrors: uint64(rv.ChecksumErrors),
		}
		if v.Name == "" {
			v.Name = key
		}
		if v.Class == "" || (class != "" && v.Class == "normal") {
			v.Class = class
		}
		if v.Class == "" {
			v.Class = "normal"
		}
		if rv.Path != "" {
			path := rv.Path
			v.Path = &path
		}
		v.Children = convertVdevs(rv.Vdevs, class)
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ---- zfs.dataset.list ----

type datasetParams struct {
	Root string `json:"root"`
}

type dataset struct {
	Name             string  `json:"name"`
	Pool             string  `json:"pool"`
	Type             string  `json:"type"`
	UsedBytes        uint64  `json:"used_bytes"`
	AvailableBytes   uint64  `json:"available_bytes"`
	ReferencedBytes  uint64  `json:"referenced_bytes"`
	Mountpoint       *string `json:"mountpoint"`
	Mounted          *bool   `json:"mounted"`
	Compression      string  `json:"compression"`
	CompressRatio    float64 `json:"compress_ratio"`
	RecordSizeBytes  *uint64 `json:"record_size_bytes"`
	QuotaBytes       *uint64 `json:"quota_bytes"`
	RefquotaBytes    *uint64 `json:"refquota_bytes"`
	ReservationBytes *uint64 `json:"reservation_bytes"`
	Encryption       string  `json:"encryption"`
	KeyStatus        *string `json:"key_status"`
	Readonly         bool    `json:"readonly"`
	Atime            *string `json:"atime"`
	ShareNFS         *string `json:"sharenfs"`
	ShareSMB         *string `json:"sharesmb"`
	Origin           *string `json:"origin"`
	Created          uint64  `json:"created"`
	// LockUntil is the lock date in force (set here or inherited, contract 1.13); nil when none.
	LockUntil *string `json:"lock_until,omitempty"`
}

type datasetListResult struct {
	Datasets []dataset `json:"datasets"`
}

const datasetColumns = "name,type,used,available,referenced,mountpoint,mounted,compression,compressratio," +
	"recordsize,quota,refquota,reservation,encryption,keystatus,readonly,atime,sharenfs,sharesmb,origin,creation," + LockProperty

func (d Deps) datasetList(ctx context.Context, raw json.RawMessage) (any, error) {
	var p datasetParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, apierr.New(apierr.InvalidParams, "invalid parameters")
	}
	roots := d.Pools.Roots()
	if p.Root != "" {
		if err := d.Pools.CheckDataset(p.Root); err != nil {
			return nil, err
		}
		roots = []string{p.Root}
	}
	res := datasetListResult{Datasets: []dataset{}}
	if len(roots) == 0 {
		return res, nil
	}
	args := append([]string{"list", "-Hp", "-r", "-t", "filesystem,volume", "-o", datasetColumns}, roots...)
	out, err := d.run(ctx, "zfs", args...)
	if err != nil {
		return nil, err
	}
	list, err := rows(out, 22)
	if err != nil {
		return nil, err
	}
	for _, r := range list {
		ds := dataset{
			Name: r[0], Pool: strings.SplitN(r[0], "/", 2)[0], Type: r[1],
			Mountpoint: optString(r[5]), Compression: r[7], Encryption: r[13], KeyStatus: optString(r[14]),
			Readonly: r[15] == "on", Atime: optString(r[16]), ShareNFS: optString(r[17]),
			ShareSMB: optString(r[18]), Origin: optString(r[19]),
		}
		// Defence in depth: never report a dataset outside the NAS roots, whatever zfs printed.
		if _, ok := d.Pools.RootOf(ds.Name); !ok {
			continue
		}
		if ds.UsedBytes, err = parseUint(r[2]); err != nil {
			return nil, err
		}
		if ds.AvailableBytes, err = parseUint(r[3]); err != nil {
			return nil, err
		}
		if ds.ReferencedBytes, err = parseUint(r[4]); err != nil {
			return nil, err
		}
		switch r[6] {
		case "yes":
			t := true
			ds.Mounted = &t
		case "no":
			f := false
			ds.Mounted = &f
		}
		if ds.CompressRatio, err = strconv.ParseFloat(strings.TrimSuffix(r[8], "x"), 64); err != nil {
			return nil, apierr.New(apierr.ExecFailed, "unexpected number in output")
		}
		if ds.RecordSizeBytes, err = optUint(r[9]); err != nil {
			return nil, err
		}
		if ds.QuotaBytes, err = optUint(r[10]); err != nil {
			return nil, err
		}
		if ds.RefquotaBytes, err = optUint(r[11]); err != nil {
			return nil, err
		}
		if ds.ReservationBytes, err = optUint(r[12]); err != nil {
			return nil, err
		}
		if ds.Created, err = parseUint(r[20]); err != nil {
			return nil, err
		}
		if until := parseLock(r[21]); !until.IsZero() {
			v := until.Format(time.RFC3339)
			ds.LockUntil = &v
		}
		res.Datasets = append(res.Datasets, ds)
	}
	return res, nil
}

// ---- zfs.snapshot.list ----

type snapshotParams struct {
	Dataset   string `json:"dataset"`
	Recursive bool   `json:"recursive"`
}

type snapshot struct {
	Name            string `json:"name"`
	Dataset         string `json:"dataset"`
	Snapshot        string `json:"snapshot"`
	UsedBytes       uint64 `json:"used_bytes"`
	ReferencedBytes uint64 `json:"referenced_bytes"`
	Created         uint64 `json:"created"`
	Holds           uint64 `json:"holds"`
}

type snapshotListResult struct {
	Snapshots []snapshot `json:"snapshots"`
}

func (d Deps) snapshotList(ctx context.Context, raw json.RawMessage) (any, error) {
	var p snapshotParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, apierr.New(apierr.InvalidParams, "invalid parameters")
	}
	if err := d.Pools.CheckDataset(p.Dataset); err != nil {
		return nil, err
	}
	args := []string{"list", "-Hp", "-t", "snapshot", "-s", "createtxg", "-o", "name,used,referenced,creation,userrefs"}
	if p.Recursive {
		args = append(args, "-r")
	} else {
		args = append(args, "-d", "1")
	}
	args = append(args, p.Dataset)
	out, err := d.run(ctx, "zfs", args...)
	if err != nil {
		return nil, err
	}
	list, err := rows(out, 5)
	if err != nil {
		return nil, err
	}
	res := snapshotListResult{Snapshots: []snapshot{}}
	for _, r := range list {
		ds, snap, ok := strings.Cut(r[0], "@")
		if !ok {
			return nil, apierr.New(apierr.ExecFailed, "unexpected output format")
		}
		s := snapshot{Name: r[0], Dataset: ds, Snapshot: snap}
		if s.UsedBytes, err = parseUint(r[1]); err != nil {
			return nil, err
		}
		if s.ReferencedBytes, err = parseUint(r[2]); err != nil {
			return nil, err
		}
		if s.Created, err = parseUint(r[3]); err != nil {
			return nil, err
		}
		holds, err := optUint(r[4])
		if err != nil {
			return nil, err
		}
		if holds != nil {
			s.Holds = *holds
		}
		res.Snapshots = append(res.Snapshots, s)
	}
	return res, nil
}
