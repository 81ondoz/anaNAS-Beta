// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/nas"
	"github.com/81ondoz/ananas/server/internal/snapsched"
)

// These patterns are the ones of the agent contract (agent/proto/ops/zfs.*.json): a hostile value is refused
// here, before it costs an agent call.
var (
	poolRe     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]*$`)
	datasetRe  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]*(/[A-Za-z0-9][A-Za-z0-9_.:-]*)*$`)
	snapNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]*$`)
	diskRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:+-]{0,199}$`)
)

func validPool(s string) bool    { return len(s) <= 255 && poolRe.MatchString(s) }
func validDataset(s string) bool { return len(s) <= 255 && datasetRe.MatchString(s) }
func validSnapshot(s string) bool {
	d, n, ok := strings.Cut(s, "@")
	return ok && len(s) <= 356 && validDataset(d) && len(n) <= 100 && snapNameRe.MatchString(n)
}

func invalid(w http.ResponseWriter, what string) {
	writeError(w, 400, "invalid_params", what)
}

// agent runs one agent operation for the signed-in user; on failure the reply has been written.
func (s *server) agent(w http.ResponseWriter, r *http.Request, op string, params any) (json.RawMessage, bool) {
	if !s.needAgent(w) {
		return nil, false
	}
	// Reads are short; a write may run for the ten minutes the agent gives it.
	timeout := 30 * time.Second
	if r.Method != http.MethodGet {
		timeout = 11 * time.Minute
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	raw, err := s.Agent.Call(ctx, sessionOf(r).User.Username, op, params)
	if err != nil {
		s.upstreamError(w, r, err)
		return nil, false
	}
	return raw, true
}

// change runs a write operation, logs the event and answers status with the agent result (204: no body).
func (s *server) change(w http.ResponseWriter, r *http.Request, op string, params any, status int, level, kind string, o eventlog.Object, msg string) {
	raw, ok := s.agent(w, r, op, params)
	if !ok {
		return
	}
	s.event(r, level, kind, sessionOf(r).User.Username, o, msg)
	if status == 204 {
		w.WriteHeader(204)
		return
	}
	writeJSON(w, status, raw)
}

func (s *server) poolParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	p := chi.URLParam(r, "pool")
	if !validPool(p) {
		invalid(w, "Invalid pool name")
		return "", false
	}
	return p, true
}

// ---- pools and disks ----

func (s *server) poolCreate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name   string   `json:"name"`
		Layout string   `json:"layout"`
		Disks  []string `json:"disks"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !validPool(in.Name) || !slices.Contains([]string{"single", "mirror", "raidz1", "raidz2", "raidz3"}, in.Layout) ||
		len(in.Disks) == 0 || len(in.Disks) > 16 || slices.ContainsFunc(in.Disks, func(d string) bool { return !diskRe.MatchString(d) }) {
		invalid(w, "Invalid pool name, layout or disks")
		return
	}
	s.change(w, r, "zfs.pool.create", in, 201, eventlog.Info, "storage.pool.created", obj("pool", in.Name), "Pool "+in.Name+" created ("+in.Layout+")")
}

// poolDisk serves attach and replace, which take the same parameters.
func (s *server) poolDisk(op, kind, verb string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pool, ok := s.poolParam(w, r)
		if !ok {
			return
		}
		var in struct {
			Device string `json:"device"`
			Disk   string `json:"disk"`
		}
		if !decode(w, r, &in) {
			return
		}
		if !diskRe.MatchString(in.Device) || !diskRe.MatchString(in.Disk) {
			invalid(w, "Invalid device or disk")
			return
		}
		s.change(w, r, op, map[string]string{"pool": pool, "device": in.Device, "disk": in.Disk}, 204,
			eventlog.Info, kind, obj("pool", pool), "Pool "+pool+": "+verb+" "+in.Disk+" ("+in.Device+")")
	}
}

func (s *server) scrub(op, kind, msg string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pool, ok := s.poolParam(w, r)
		if !ok {
			return
		}
		s.change(w, r, op, map[string]string{"pool": pool}, 204, eventlog.Info, kind, obj("pool", pool), "Pool "+pool+": scrub "+msg)
	}
}

// ---- datasets ----

func (s *server) datasetList(w http.ResponseWriter, r *http.Request) {
	params := map[string]string{}
	if root := r.URL.Query().Get("root"); root != "" {
		if !validDataset(root) {
			invalid(w, "Invalid dataset name")
			return
		}
		params["root"] = root
	}
	raw, ok := s.agent(w, r, "zfs.dataset.list", params)
	if ok {
		writeJSON(w, 200, raw)
	}
}

type datasetBody struct {
	Name       string                     `json:"name"`
	Properties map[string]json.RawMessage `json:"properties,omitempty"`
}

func (s *server) datasetWrite(op, kind, verb string, status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in datasetBody
		if !decode(w, r, &in) {
			return
		}
		if !validDataset(in.Name) {
			invalid(w, "Invalid dataset name")
			return
		}
		if op == "zfs.dataset.update" && s.backupBusy(w, r, func(ds string) bool { return ds == in.Name }) {
			return
		}
		s.change(w, r, op, in, status, eventlog.Info, kind, obj("dataset", in.Name), "Dataset "+in.Name+" "+verb)
	}
}

// backupBusy answers 409 busy, and returns true, while an iPhone backup job writes a dataset that hit selects: the
// agent checks the mount of a device dataset only when the job starts.
func (s *server) backupBusy(w http.ResponseWriter, r *http.Request, hit func(dataset string) bool) bool {
	if s.Jobs == nil {
		return false
	}
	list, err := s.Jobs.ActiveDatasets(r.Context(), "backup.")
	if err != nil {
		s.internal(w, r, err)
		return true
	}
	for _, ds := range list {
		if hit(ds) {
			writeError(w, 409, "busy", "An iPhone backup is writing "+ds+": wait until it ends")
			return true
		}
	}
	return false
}

// datasetFacts is what destroying a dataset takes away, from the host as it is now.
type datasetFacts struct {
	Name      string   `json:"name"`
	Used      int64    `json:"used_bytes"`
	Children  []string `json:"children"`
	Snapshots int      `json:"snapshots"`
	Shared    bool     `json:"shared"`
	// Shares and Exports are the anaNAS shares and exported datasets on it or below it: they block the destroy.
	Shares  []string `json:"shares"`
	Exports []string `json:"exports"`
}

func under(root, name string) bool { return name == root || strings.HasPrefix(name, root+"/") }

// destroyFacts builds the preview; it answers (and returns false) when the dataset is missing or the host fails.
func (s *server) destroyFacts(w http.ResponseWriter, r *http.Request, name string) (*datasetFacts, bool) {
	raw, ok := s.agent(w, r, "zfs.dataset.list", map[string]string{"root": name})
	if !ok {
		return nil, false
	}
	var dl struct {
		Datasets []struct {
			Name       string  `json:"name"`
			Used       int64   `json:"used_bytes"`
			Mountpoint *string `json:"mountpoint"`
			NFS        *string `json:"sharenfs"`
			SMB        *string `json:"sharesmb"`
		} `json:"datasets"`
	}
	if err := json.Unmarshal(raw, &dl); err != nil {
		s.internal(w, r, err)
		return nil, false
	}
	f := &datasetFacts{Name: name, Children: []string{}}
	found := false
	var mounts []string
	for _, d := range dl.Datasets {
		if !under(name, d.Name) {
			continue
		}
		if d.Name == name {
			found, f.Used = true, d.Used
		} else {
			f.Children = append(f.Children, d.Name)
		}
		for _, share := range []*string{d.NFS, d.SMB} {
			f.Shared = f.Shared || (share != nil && *share != "" && *share != "off")
		}
		if d.Mountpoint != nil && strings.HasPrefix(*d.Mountpoint, "/") {
			mounts = append(mounts, strings.TrimSuffix(*d.Mountpoint, "/")+"/")
		}
	}
	if !found {
		writeError(w, 404, "not_found", "No such dataset")
		return nil, false
	}
	raw, ok = s.agent(w, r, "zfs.snapshot.list", map[string]any{"dataset": name, "recursive": true})
	if !ok {
		return nil, false
	}
	var sl struct {
		Snapshots []struct {
			Dataset string `json:"dataset"`
		} `json:"snapshots"`
	}
	if err := json.Unmarshal(raw, &sl); err != nil {
		s.internal(w, r, err)
		return nil, false
	}
	for _, sn := range sl.Snapshots {
		if under(name, sn.Dataset) {
			f.Snapshots++
		}
	}
	// A dataset exported only through /etc/exports has no sharenfs property. A failing read is not fatal.
	if !f.Shared && s.Agent != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if raw, err := s.Agent.Call(ctx, sessionOf(r).User.Username, "nfs.exports.read", nil); err == nil {
			var ex struct {
				Exports []struct {
					Path string `json:"path"`
				} `json:"exports"`
			}
			if json.Unmarshal(raw, &ex) == nil {
				for _, e := range ex.Exports {
					for _, m := range mounts {
						f.Shared = f.Shared || strings.HasPrefix(strings.TrimSuffix(e.Path, "/")+"/", m)
					}
				}
			}
		}
	}
	var err error
	if f.Shares, f.Exports, err = nas.Uses(r.Context(), s.DB, name); err != nil {
		s.internal(w, r, err)
		return nil, false
	}
	f.Shared = f.Shared || len(f.Shares)+len(f.Exports) > 0
	return f, true
}

func (s *server) destroyPreview(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if !validDataset(name) {
		invalid(w, "Invalid dataset name")
		return
	}
	if f, ok := s.destroyFacts(w, r, name); ok {
		writeJSON(w, 200, f)
	}
}

func (s *server) datasetDestroy(w http.ResponseWriter, r *http.Request) {
	if !s.fresh(w, r) {
		return
	}
	var in struct {
		Name        string `json:"name"`
		ConfirmName string `json:"confirm_name"`
		Recursive   bool   `json:"recursive"`
		Seen        *struct {
			Children  []string `json:"children"`
			Snapshots int      `json:"snapshots"`
		} `json:"seen"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !validDataset(in.Name) || in.Seen == nil {
		invalid(w, "Invalid dataset name, or the previewed impact is missing")
		return
	}
	if s.backupBusy(w, r, func(ds string) bool { return under(in.Name, ds) }) {
		return
	}
	f, ok := s.destroyFacts(w, r, in.Name)
	if !ok {
		return
	}
	if len(f.Shares)+len(f.Exports) > 0 {
		writeError(w, 409, "in_use", "Delete the shares and NFS exports of this dataset first")
		return
	}
	if f.Snapshots != in.Seen.Snapshots || !sameSet(f.Children, in.Seen.Children) {
		writeError(w, 409, "changed", "The dataset changed since the preview; review it again")
		return
	}
	s.change(w, r, "zfs.dataset.destroy",
		map[string]any{"name": in.Name, "confirm_name": in.ConfirmName, "recursive": in.Recursive}, 204,
		eventlog.Warning, "storage.dataset.destroyed", obj("dataset", in.Name), "Dataset "+in.Name+" destroyed")
}

func sameSet(a, b []string) bool {
	a, b = slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b))
	return slices.Equal(a, b)
}

// ---- snapshots ----

func (s *server) snapshotList(w http.ResponseWriter, r *http.Request) {
	ds := r.URL.Query().Get("dataset")
	if !validDataset(ds) {
		invalid(w, "Invalid dataset name")
		return
	}
	p := map[string]any{"dataset": ds}
	if r.URL.Query().Get("recursive") == "true" {
		p["recursive"] = true
	}
	if raw, ok := s.agent(w, r, "zfs.snapshot.list", p); ok {
		writeJSON(w, 200, raw)
	}
}

func (s *server) snapshotCreate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Dataset   string `json:"dataset"`
		Name      string `json:"name"`
		Recursive bool   `json:"recursive,omitempty"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !validDataset(in.Dataset) || len(in.Name) > 100 || !snapNameRe.MatchString(in.Name) {
		invalid(w, "Invalid dataset or snapshot name")
		return
	}
	s.change(w, r, "zfs.snapshot.create", in, 201, eventlog.Info, "snapshot.created", obj("snapshot", in.Dataset+"@"+in.Name), "Snapshot "+in.Dataset+"@"+in.Name+" created")
}

func (s *server) snapshotDestroy(w http.ResponseWriter, r *http.Request) {
	if !s.fresh(w, r) {
		return
	}
	var in struct {
		Snapshot    string `json:"snapshot"`
		ConfirmName string `json:"confirm_name"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !validSnapshot(in.Snapshot) {
		invalid(w, "Invalid snapshot name")
		return
	}
	s.change(w, r, "zfs.snapshot.destroy", in, 204, eventlog.Warning, "snapshot.destroyed", obj("snapshot", in.Snapshot), "Snapshot "+in.Snapshot+" destroyed")
}

// newerThan lists the snapshots created after the target: those after it in the list, which the agent
// returns in creation order (never compare `created`, several snapshots can share a second).
func (s *server) newerThan(w http.ResponseWriter, r *http.Request, snapshot string) ([]string, bool) {
	ds, _, _ := strings.Cut(snapshot, "@")
	raw, ok := s.agent(w, r, "zfs.snapshot.list", map[string]any{"dataset": ds})
	if !ok {
		return nil, false
	}
	var sl struct {
		Snapshots []struct {
			Name string `json:"name"`
		} `json:"snapshots"`
	}
	if err := json.Unmarshal(raw, &sl); err != nil {
		s.internal(w, r, err)
		return nil, false
	}
	newer, found := []string{}, false
	for _, sn := range sl.Snapshots {
		if found {
			newer = append(newer, sn.Name)
		}
		found = found || sn.Name == snapshot
	}
	if !found {
		writeError(w, 404, "not_found", "No such snapshot")
		return nil, false
	}
	return newer, true
}

func (s *server) rollbackPreview(w http.ResponseWriter, r *http.Request) {
	snap := r.URL.Query().Get("snapshot")
	if !validSnapshot(snap) {
		invalid(w, "Invalid snapshot name")
		return
	}
	if newer, ok := s.newerThan(w, r, snap); ok {
		writeJSON(w, 200, map[string]any{"snapshot": snap, "newer": newer})
	}
}

func (s *server) snapshotRollback(w http.ResponseWriter, r *http.Request) {
	if !s.fresh(w, r) {
		return
	}
	var in struct {
		Snapshot    string   `json:"snapshot"`
		ConfirmName string   `json:"confirm_name"`
		SeenNewer   []string `json:"seen_newer"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !validSnapshot(in.Snapshot) || in.SeenNewer == nil {
		invalid(w, "Invalid snapshot name, or the previewed impact is missing")
		return
	}
	if target, _, _ := strings.Cut(in.Snapshot, "@"); s.backupBusy(w, r, func(ds string) bool { return under(target, ds) }) {
		return
	}
	newer, ok := s.newerThan(w, r, in.Snapshot)
	if !ok {
		return
	}
	if !slices.Equal(newer, in.SeenNewer) {
		writeError(w, 409, "changed", "The snapshots changed since the preview; review them again")
		return
	}
	s.change(w, r, "zfs.snapshot.rollback",
		map[string]any{"snapshot": in.Snapshot, "confirm_name": in.ConfirmName, "destroy_newer": len(newer) > 0}, 204,
		eventlog.Warning, "snapshot.rolledback", obj("snapshot", in.Snapshot), "Rolled back to snapshot "+in.Snapshot)
}

func (s *server) snapshotClone(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Snapshot string `json:"snapshot"`
		Target   string `json:"target"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !validSnapshot(in.Snapshot) || !validDataset(in.Target) {
		invalid(w, "Invalid snapshot or target name")
		return
	}
	s.change(w, r, "zfs.snapshot.clone", in, 201, eventlog.Info, "snapshot.cloned", obj("snapshot", in.Snapshot), "Snapshot "+in.Snapshot+" cloned to "+in.Target)
}

// ---- snapshot policies ----

func (s *server) policyList(w http.ResponseWriter, r *http.Request) {
	list, err := snapsched.List(r.Context(), s.DB)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"policies": list})
}

func (s *server) policyPut(w http.ResponseWriter, r *http.Request) {
	var p snapsched.Policy
	if !decode(w, r, &p) {
		return
	}
	if err := snapsched.Put(r.Context(), s.DB, p); err != nil {
		if errors.Is(err, snapsched.ErrInvalid) {
			invalid(w, err.Error())
		} else {
			s.internal(w, r, err)
		}
		return
	}
	s.event(r, eventlog.Info, "snapshot.policy.saved", sessionOf(r).User.Username, obj("dataset", p.Dataset), "Snapshot policy of "+p.Dataset+" saved")
	writeJSON(w, 200, p)
}

func (s *server) policyDelete(w http.ResponseWriter, r *http.Request) {
	ds := r.URL.Query().Get("dataset")
	if !validDataset(ds) {
		invalid(w, "Invalid dataset name")
		return
	}
	if err := snapsched.Delete(r.Context(), s.DB, ds); err != nil {
		s.internal(w, r, err)
		return
	}
	s.event(r, eventlog.Info, "snapshot.policy.deleted", sessionOf(r).User.Username, obj("dataset", ds), "Snapshot policy of "+ds+" deleted")
	w.WriteHeader(204)
}
