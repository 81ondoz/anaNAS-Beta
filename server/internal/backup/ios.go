// SPDX-License-Identifier: AGPL-3.0-only

package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/jobs"
	"github.com/81ondoz/ananas/server/internal/nas"
)

// Device is a device as the interface sees it: what the host lists now and what this module keeps.
type Device struct {
	UDID          string `json:"udid"`
	Name          string `json:"name"`
	Model         string `json:"model"`
	IOSVersion    string `json:"ios_version"`
	Connected     bool   `json:"connected"`
	Paired        bool   `json:"paired"`
	Pool          string `json:"pool"`
	Dataset       string `json:"dataset"`
	Keep          int    `json:"keep"`
	StaleDays     int    `json:"stale_days"`
	Encryption    string `json:"encryption"`
	LastJob       string `json:"last_job"`
	LastKind      string `json:"last_kind"` // backup or restore: the kind of last_job
	LastState     string `json:"last_state"`
	LastError     string `json:"last_error"`
	LastReason    string `json:"last_reason"` // why a restore failed: find_my, password, locked or empty
	LastVersion   string `json:"last_version"`
	LastSuccessAt int64  `json:"last_success_at"`
	Versions      *int   `json:"versions"`
	SizeBytes     *int64 `json:"size_bytes"`
}

const deviceCols = `udid, name, model, ios_version, pool, dataset, keep, stale_days, encryption, COALESCE(last_job, ''),
	last_kind, last_state, last_error, last_reason, last_version, last_success_at`

func scanDevice(row interface{ Scan(...any) error }) (Device, error) {
	var d Device
	err := row.Scan(&d.UDID, &d.Name, &d.Model, &d.IOSVersion, &d.Pool, &d.Dataset, &d.Keep, &d.StaleDays, &d.Encryption,
		&d.LastJob, &d.LastKind, &d.LastState, &d.LastError, &d.LastReason, &d.LastVersion, &d.LastSuccessAt)
	return d, err
}

func (s *Service) device(ctx context.Context, udid string) (Device, error) {
	return scanDevice(s.DB.QueryRowContext(ctx, `SELECT `+deviceCols+` FROM ios_devices WHERE udid = ?`, udid))
}

// known answers 404 for a device the host never listed: a UDID is used exactly as ios.devices.list gave it.
func (h handlers) known(w http.ResponseWriter, r *http.Request) (Device, bool) {
	udid, ok := h.udid(w, r)
	if !ok {
		return Device{}, false
	}
	d, err := h.device(r.Context(), udid)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, 404, "not_found", "The host has never listed this device: plug it in and list the devices")
		return Device{}, false
	}
	if err != nil {
		h.Upstream(w, r, err)
		return Device{}, false
	}
	return d, true
}

func busy(state string) bool { return state == "starting" || state == jobs.Running }

// ---- the device list of the host ----

type listed struct {
	UDID       string `json:"udid"`
	Name       string `json:"name"`
	Model      string `json:"model"`
	IOSVersion string `json:"ios_version"`
	Paired     bool   `json:"paired"`
}

type deviceList struct {
	ToolsVersion string   `json:"tools_version"`
	Devices      []listed `json:"devices"`
}

// hostDevices returns the devices plugged into the host, reused for ListTTL unless fresh is set, and records every
// one it sees. ios.devices.list never pairs (ideviceinfo -s): pairing is ios.pair.start only.
func (s *Service) hostDevices(ctx context.Context, user string, fresh bool) (*deviceList, error) {
	s.mu.Lock()
	if !fresh && s.list != nil && s.Now().Sub(s.listAt) < s.ListTTL {
		l := s.list
		s.mu.Unlock()
		return l, nil
	}
	s.mu.Unlock()
	raw, err := s.Agent.Call(ctx, user, "ios.devices.list", nil)
	if err != nil {
		return nil, err
	}
	var l deviceList
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, err
	}
	now := s.Now().UnixMilli()
	for _, d := range l.Devices {
		// A locked device lists with an empty name: keep the one seen before.
		_, _ = s.DB.ExecContext(ctx, `INSERT INTO ios_devices (udid, name, model, ios_version, first_seen, last_seen) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (udid) DO UPDATE SET name = CASE WHEN excluded.name != '' THEN excluded.name ELSE name END,
			model = CASE WHEN excluded.model != '' THEN excluded.model ELSE model END,
			ios_version = CASE WHEN excluded.ios_version != '' THEN excluded.ios_version ELSE ios_version END,
			last_seen = excluded.last_seen`, d.UDID, d.Name, d.Model, d.IOSVersion, now, now)
	}
	s.mu.Lock()
	s.list, s.listAt = &l, s.Now()
	s.mu.Unlock()
	return &l, nil
}

// datasetFacts reads the versions and the size of a device dataset; nil values when the host cannot tell.
func (s *Service) datasetFacts(ctx context.Context, user, dataset string) (versions []snapshot, size *int64, err error) {
	versions, err = s.versions(ctx, user, dataset)
	if err != nil {
		return nil, nil, err
	}
	raw, err := s.Agent.Call(ctx, user, "zfs.dataset.list", map[string]string{"root": dataset})
	if err != nil {
		return versions, nil, nil
	}
	var dl struct {
		Datasets []struct {
			Name string `json:"name"`
			Used int64  `json:"used_bytes"`
		} `json:"datasets"`
	}
	if json.Unmarshal(raw, &dl) == nil {
		for _, d := range dl.Datasets {
			if d.Name == dataset {
				used := d.Used
				size = &used
			}
		}
	}
	return versions, size, nil
}

func (h handlers) deviceListRoute(w http.ResponseWriter, r *http.Request) {
	if !h.needAgent(w) {
		return
	}
	user := h.User(r).Username
	out := map[string]any{"tools_version": "", "list_error": ""}
	plugged := map[string]listed{}
	if l, err := h.hostDevices(r.Context(), user, r.URL.Query().Get("refresh") == "true"); err != nil {
		// The known devices and their history are shown even when the host cannot list (tools missing, usbmuxd down).
		msg := "The host could not list the devices"
		if aerr := agentErr(err); aerr != nil {
			msg += " (" + aerr.Code + "): " + aerr.Message
		}
		out["list_error"] = msg
	} else {
		out["tools_version"] = l.ToolsVersion
		for _, d := range l.Devices {
			plugged[d.UDID] = d
		}
	}
	rows, err := h.DB.QueryContext(r.Context(), `SELECT `+deviceCols+` FROM ios_devices ORDER BY name, udid`)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	devices := []Device{}
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			rows.Close()
			h.Upstream(w, r, err)
			return
		}
		devices = append(devices, d)
	}
	rows.Close()
	for i := range devices {
		d := &devices[i]
		if p, ok := plugged[d.UDID]; ok {
			d.Connected, d.Paired = true, p.Paired
		}
		if d.Dataset != "" {
			if v, size, err := h.datasetFacts(r.Context(), user, d.Dataset); err == nil {
				n := len(v)
				d.Versions, d.SizeBytes = &n, size
			}
		}
	}
	out["devices"] = devices
	writeJSON(w, 200, out)
}

// devicePut sets where a device backs up and what is kept. The pool is fixed once the dataset exists: another pool
// would be another dataset, so the old one is removed (or kept) by the user in the Storage app.
func (h handlers) devicePut(w http.ResponseWriter, r *http.Request) {
	d, ok := h.known(w, r)
	if !ok {
		return
	}
	var in struct {
		Pool      string `json:"pool"`
		Keep      int    `json:"keep"`
		StaleDays int    `json:"stale_days"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Keep < 0 || in.Keep > 1000 || in.StaleDays < 0 || in.StaleDays > 365 {
		writeError(w, 400, "invalid_params", "Keep 0 (all) to 1000 versions; warn after 1 to 365 days without a backup, or never (0)")
		return
	}
	if d.Dataset != "" && in.Pool != d.Pool {
		writeError(w, 409, "dataset_exists", "The backups of this device are in "+d.Dataset+": the pool cannot change")
		return
	}
	if busy(d.LastState) {
		writeError(w, 409, "busy", "A backup of this device is running")
		return
	}
	if !h.nasPool(w, r, in.Pool) {
		return
	}
	// The stale rule of a device never backed up counts from the moment its pool was first chosen.
	configured := d.Pool == ""
	if _, err := h.DB.ExecContext(r.Context(), `UPDATE ios_devices SET pool = ?, keep = ?, stale_days = ?, stale_sent_at = 0,
		configured_at = CASE WHEN ? THEN ? ELSE configured_at END WHERE udid = ?`,
		in.Pool, in.Keep, in.StaleDays, configured, h.Now().UnixMilli(), d.UDID); err != nil {
		h.Upstream(w, r, err)
		return
	}
	h.event(r.Context(), eventlog.Info, EvDevice, h.User(r).Username, d.UDID,
		fmt.Sprintf("Backups of %s: pool %s, keep %s, warn after %d days", label(d), in.Pool, keepText(in.Keep), in.StaleDays), nil)
	d, _ = h.device(r.Context(), d.UDID)
	writeJSON(w, 200, d)
}

func keepText(n int) string {
	if n == 0 {
		return "all versions"
	}
	return fmt.Sprintf("%d versions", n)
}

func label(d Device) string {
	if d.Name != "" {
		return d.Name
	}
	return d.UDID
}

// nasPool answers 400 unless pool is one of the NAS pools of the host.
func (h handlers) nasPool(w http.ResponseWriter, r *http.Request, pool string) bool {
	raw, ok := h.call(w, r, "sys.info", nil)
	if !ok {
		return false
	}
	var info struct {
		Pools []string `json:"nas_pools"`
	}
	_ = json.Unmarshal(raw, &info)
	if pool == "" || !slices.Contains(info.Pools, pool) {
		writeError(w, 400, "invalid_params", "Choose one of the NAS pools of the host")
		return false
	}
	return true
}

func (h handlers) deviceForget(w http.ResponseWriter, r *http.Request) {
	d, ok := h.known(w, r)
	if !ok {
		return
	}
	if busy(d.LastState) {
		writeError(w, 409, "busy", "A backup of this device is running")
		return
	}
	if _, err := h.DB.ExecContext(r.Context(), `DELETE FROM ios_devices WHERE udid = ?`, d.UDID); err != nil {
		h.Upstream(w, r, err)
		return
	}
	msg := "Device " + label(d) + " forgotten"
	if d.Dataset != "" {
		msg += "; its backups stay in " + d.Dataset
	}
	h.event(r.Context(), eventlog.Info, EvDevice, h.User(r).Username, d.UDID, msg, nil)
	w.WriteHeader(204)
}

// ---- pairing ----

// pairStart asks the device to trust the host: only from this explicit action of the user.
func (h handlers) pairStart(w http.ResponseWriter, r *http.Request) {
	d, ok := h.known(w, r)
	if !ok {
		return
	}
	raw, ok := h.call(w, r, "ios.pair.start", map[string]string{"udid": d.UDID})
	if !ok {
		return
	}
	h.forgetList()
	writeJSON(w, 200, raw)
}

func (h handlers) pairStatus(w http.ResponseWriter, r *http.Request) {
	d, ok := h.known(w, r)
	if !ok {
		return
	}
	if raw, ok := h.call(w, r, "ios.pair.status", map[string]string{"udid": d.UDID}); ok {
		writeJSON(w, 200, raw)
	}
}

func (s *Service) forgetList() {
	s.mu.Lock()
	s.list = nil
	s.mu.Unlock()
}

// ---- versions ----

type snapshot struct {
	Name       string `json:"name"`
	Snapshot   string `json:"snapshot"`
	Created    int64  `json:"created"`
	Used       int64  `json:"used_bytes"`
	Referenced int64  `json:"referenced_bytes"`
}

// versions lists the versions of a dataset, oldest first (the agent lists snapshots in creation order).
func (s *Service) versions(ctx context.Context, user, dataset string) ([]snapshot, error) {
	raw, err := s.Agent.Call(ctx, user, "zfs.snapshot.list", map[string]string{"dataset": dataset})
	if err != nil {
		return nil, err
	}
	var sl struct {
		Snapshots []snapshot `json:"snapshots"`
	}
	if err := json.Unmarshal(raw, &sl); err != nil {
		return nil, err
	}
	out := []snapshot{}
	for _, sn := range sl.Snapshots {
		if strings.HasPrefix(sn.Snapshot, VersionPrefix) && sn.Name == dataset+"@"+sn.Snapshot {
			out = append(out, sn)
		}
	}
	return out, nil
}

func (h handlers) versionList(w http.ResponseWriter, r *http.Request) {
	d, ok := h.known(w, r)
	if !ok || !h.needAgent(w) {
		return
	}
	out := map[string]any{"udid": d.UDID, "dataset": d.Dataset, "versions": []snapshot{}, "size_bytes": nil}
	if d.Dataset != "" {
		v, size, err := h.datasetFacts(r.Context(), h.User(r).Username, d.Dataset)
		if err != nil && agentCode(err) != "not_found" {
			h.Upstream(w, r, err)
			return
		}
		if err == nil {
			out["versions"], out["size_bytes"] = v, size
		}
	}
	writeJSON(w, 200, out)
}

// ---- backups ----

// jobParams are what a backend job of this module records: the hook knows the device and the dataset from them,
// and the storage routes refuse to change the dataset while the job runs (jobs.ActiveDatasets).
type jobParams struct {
	UDID    string `json:"udid"`
	Dataset string `json:"dataset"`
	Full    bool   `json:"full"`
}

var (
	errNotConnected = errors.New("not connected")
	errNotPaired    = errors.New("not paired")
	errShared       = errors.New("shared")
)

func (h handlers) backupRun(w http.ResponseWriter, r *http.Request) {
	d, ok := h.known(w, r)
	if !ok {
		return
	}
	var in struct {
		Full bool `json:"full"`
	}
	if r.ContentLength != 0 && !decode(w, r, &in) {
		return
	}
	if !h.needAgent(w) {
		return
	}
	if d.Pool == "" {
		writeError(w, 409, "no_pool", "Choose the pool for the backups of this device first")
		return
	}
	if !h.nasPool(w, r, d.Pool) {
		return
	}
	// One backup of a device at a time, claimed in the database before the agent is asked (the agent refuses a
	// second writer of the dataset too).
	res, err := h.DB.ExecContext(r.Context(), `UPDATE ios_devices SET last_state = 'starting' WHERE udid = ? AND last_state NOT IN ('starting', 'running')`, d.UDID)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		writeError(w, 409, "busy", "A backup of this device is running")
		return
	}
	job, err := h.start(r.Context(), h.User(r).Username, d, in.Full)
	if err != nil {
		_, _ = h.DB.ExecContext(context.WithoutCancel(r.Context()), `UPDATE ios_devices SET last_state = ? WHERE udid = ? AND last_state = 'starting'`, d.LastState, d.UDID)
		switch {
		case errors.Is(err, errNotConnected):
			writeError(w, 409, "not_connected", "The device is not plugged into the host")
		case errors.Is(err, errNotPaired):
			writeError(w, 409, "not_paired", "The device does not trust the host yet: pair it first")
		case errors.Is(err, errShared):
			writeError(w, 409, "in_use", "A share or NFS export covers the backup area of "+d.Pool+": remove it first")
		default:
			h.Upstream(w, r, err)
		}
		return
	}
	writeJSON(w, 202, job)
}

// start runs a backup of the device on the host and tracks its job.
func (s *Service) start(ctx context.Context, user string, d Device, full bool) (*jobs.Job, error) {
	l, err := s.hostDevices(ctx, user, true)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(l.Devices, func(x listed) bool { return x.UDID == d.UDID })
	switch {
	case i < 0:
		return nil, errNotConnected
	case !l.Devices[i].Paired:
		return nil, errNotPaired
	}
	if err := s.areaFree(ctx); err != nil {
		return nil, err
	}
	dataset := d.Pool + "/backup/ios/" + d.UDID
	versions, err := s.versions(ctx, user, dataset)
	if agentCode(err) == "not_found" || (err == nil && d.Dataset != dataset) {
		// The first backup on this pool: the dataset and its parents, each tolerated when it exists already (a
		// configuration restored over a host that has the backups, invariant 11: they are continued, not replaced).
		for _, ds := range []string{d.Pool + "/backup", d.Pool + "/backup/ios", dataset} {
			if _, err := s.Agent.Call(ctx, user, "zfs.dataset.create", map[string]string{"name": ds}); err != nil && agentCode(err) != "already_exists" {
				return nil, err
			}
		}
		if versions, err = s.versions(ctx, user, dataset); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	// A full backup the first time (no version in the dataset) and when the user asks; otherwise the tool continues
	// the last backup in place.
	full = full || len(versions) == 0
	p := jobParams{UDID: d.UDID, Dataset: dataset, Full: full}
	raw, err := s.Agent.Call(ctx, user, "ios.backup.start", p)
	if err != nil {
		return nil, err
	}
	var started struct {
		JobID string `json:"job_id"`
	}
	_ = json.Unmarshal(raw, &started)
	kind := "Backup"
	if full {
		kind = "Full backup"
	}
	job, err := s.Jobs.Track(context.WithoutCancel(ctx), KindIOS, kind+" of "+label(d), user, p, started.JobID)
	if err != nil {
		return nil, err
	}
	// The hook may have ended the job already (a very short job): then the state it wrote stays.
	_, _ = s.DB.ExecContext(context.WithoutCancel(ctx), `UPDATE ios_devices SET dataset = ?, last_job = ?, last_kind = 'backup', last_error = '', last_reason = '',
		last_state = CASE WHEN last_state = 'starting' THEN 'running' ELSE last_state END WHERE udid = ?`, dataset, job.ID, d.UDID)
	return job, nil
}

// areaFree refuses a backup while a share or an export covers a backup area (one made before).
func (s *Service) areaFree(ctx context.Context) error {
	shares, err := nas.Shares(ctx, s.DB)
	if err != nil {
		return err
	}
	exports, err := nas.Exports(ctx, s.DB)
	if err != nil {
		return err
	}
	for _, sh := range shares {
		if nas.BackupArea(sh.Dataset) {
			return errShared
		}
	}
	for _, e := range exports {
		if nas.BackupArea(e.Dataset) {
			return errShared
		}
	}
	return nil
}

func (h handlers) backupStop(w http.ResponseWriter, r *http.Request) {
	d, ok := h.known(w, r)
	if !ok {
		return
	}
	if d.LastJob == "" || d.LastState != jobs.Running {
		writeError(w, 409, "not_running", "No backup of this device is running")
		return
	}
	if err := h.Jobs.Cancel(r.Context(), d.LastJob); err != nil {
		if errors.Is(err, jobs.ErrFinished) || errors.Is(err, jobs.ErrNotFound) {
			writeError(w, 409, "not_running", "No backup of this device is running")
			return
		}
		h.Upstream(w, r, err)
		return
	}
	w.WriteHeader(204)
}

// finished records how a backup ended. Only a job the agent reports succeeded (exit 0, no error line and the tool's
// "Backup Successful.",) becomes a version; a failed one keeps the error line of its log.
func (s *Service) finished(job jobs.Job, code string) {
	if job.Kind == KindRestore {
		s.restoreFinished(job, code)
		return
	}
	var p jobParams
	if json.Unmarshal(job.Params, &p) != nil || !udidRe.MatchString(p.UDID) || p.Dataset == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	d, err := s.device(ctx, p.UDID)
	if err != nil {
		d = Device{UDID: p.UDID} // forgotten while it ran: the version is still kept
	}
	user := job.CreatedBy
	if user == "" {
		user = "system"
	}
	set := func(state, errText string) {
		_, _ = s.DB.ExecContext(ctx, `UPDATE ios_devices SET last_job = ?, last_state = ?, last_error = ? WHERE udid = ?`,
			job.ID, state, errText, p.UDID)
	}
	switch job.State {
	case jobs.Succeeded:
		version, err := s.keepVersion(ctx, user, p.Dataset)
		if err != nil {
			msg := "the backup finished but its version could not be kept: " + errText(err)
			set(jobs.Failed, msg)
			s.event(ctx, eventlog.Error, EvFailed, "system", p.UDID, "Backup of "+label(d)+" failed: "+msg, map[string]any{"job": job.ID})
			return
		}
		now := s.Now().UnixMilli()
		_, _ = s.DB.ExecContext(ctx, `UPDATE ios_devices SET last_job = ?, last_state = 'succeeded', last_error = '', last_version = ?,
			last_success_at = ?, stale_sent_at = 0 WHERE udid = ?`, job.ID, version, now, p.UDID)
		mode := "incremental"
		if p.Full {
			mode = "full"
		}
		s.event(ctx, eventlog.Info, EvDone, "system", p.UDID, "Backup of "+label(d)+" done: version "+version,
			map[string]any{"job": job.ID, "version": version, "mode": mode})
		s.prune(ctx, user, d, p.Dataset)
	case jobs.Cancelled:
		set(jobs.Cancelled, "")
		s.event(ctx, eventlog.Info, EvCancelled, "system", p.UDID, "Backup of "+label(d)+" stopped", map[string]any{"job": job.ID})
	default:
		msg := job.Error
		if msg == "" {
			msg = "the backup did not finish"
		}
		set(job.State, msg)
		s.event(ctx, eventlog.Error, EvFailed, "system", p.UDID, "Backup of "+label(d)+" failed: "+msg, map[string]any{"job": job.ID})
	}
}

func errText(err error) string {
	if aerr := agentErr(err); aerr != nil {
		return aerr.Message
	}
	return err.Error()
}

// keepVersion takes the snapshot of a successful backup: <dataset>@ananas-ios-<UTC>.
func (s *Service) keepVersion(ctx context.Context, user, dataset string) (string, error) {
	if s.Agent == nil {
		return "", errors.New("the host agent is not configured")
	}
	name := VersionPrefix + s.Now().UTC().Format("20060102T150405Z")
	if _, err := s.Agent.Call(ctx, user, "zfs.snapshot.create", map[string]string{"dataset": dataset, "name": name}); err != nil {
		return "", err
	}
	return dataset + "@" + name, nil
}

// prune removes the oldest versions beyond the number the user keeps (0 keeps all). Other snapshots of the dataset
// (a snapshot policy, a manual one) are not versions and are left alone.
func (s *Service) prune(ctx context.Context, user string, d Device, dataset string) {
	if d.Keep <= 0 {
		return
	}
	v, err := s.versions(ctx, user, dataset)
	if err != nil {
		s.event(ctx, eventlog.Warning, EvRetention, "system", d.UDID, "Old versions of "+label(d)+" not checked: "+errText(err), nil)
		return
	}
	for len(v) > d.Keep {
		if _, err := s.Agent.Call(ctx, user, "zfs.snapshot.destroy", map[string]string{"snapshot": v[0].Name, "confirm_name": v[0].Name}); err != nil {
			s.event(ctx, eventlog.Warning, EvRetention, "system", d.UDID, "Version "+v[0].Name+" not removed: "+errText(err), nil)
			return
		}
		v = v[1:]
	}
}

// ---- encryption ----

// validPassword is the agent's rule: 1 to 255 printable ASCII characters, space to tilde. idevicebackup2
// keeps only those bytes, so any other would give the device a password the user never typed.
func validPassword(p string) bool {
	if len(p) < 1 || len(p) > 255 {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] > 0x7e {
			return false
		}
	}
	return true
}

// encryptionPut turns the encryption of the device's backups on (with the new password) or off (with the current
// one). The password goes into the parameters of ios.backup.encryption and nowhere else: not the database, the
// log, an event, the job table or a reply; an error of the agent that contains it is not passed on.
func (h handlers) encryptionPut(w http.ResponseWriter, r *http.Request) {
	d, ok := h.known(w, r)
	if !ok {
		return
	}
	var in struct {
		Enabled  *bool  `json:"enabled"`
		Password string `json:"password"`
	}
	if !decode(w, r, &in) {
		return
	}
	pw := in.Password
	in.Password = ""
	if in.Enabled == nil {
		writeError(w, 400, "invalid_params", "Say whether encryption is turned on or off")
		return
	}
	if !validPassword(pw) {
		writeError(w, 400, "invalid_password", "The backup password is 1 to 255 characters: letters A-Z and a-z, digits, spaces and the symbols of a US keyboard (no accented letters, no emoji)")
		return
	}
	if !h.needAgent(w) || !h.Fresh(w, r) {
		return
	}
	if busy(d.LastState) {
		writeError(w, 409, "busy", "A backup of this device is running")
		return
	}
	raw, err := h.Agent.Call(r.Context(), h.User(r).Username, "ios.backup.encryption",
		map[string]any{"udid": d.UDID, "enabled": *in.Enabled, "password": pw})
	if err != nil {
		h.encryptionError(w, r, err, pw)
		return
	}
	var res struct {
		Enabled bool `json:"enabled"`
	}
	_ = json.Unmarshal(raw, &res)
	state := map[bool]string{true: "on", false: "off"}[res.Enabled]
	_, _ = h.DB.ExecContext(r.Context(), `UPDATE ios_devices SET encryption = ? WHERE udid = ?`, state, d.UDID)
	h.event(r.Context(), eventlog.Info, EvEncryption, h.User(r).Username, d.UDID, "Backup encryption of "+label(d)+" turned "+state,
		map[string]any{"enabled": res.Enabled})
	writeJSON(w, 200, map[string]any{"udid": d.UDID, "encryption": state})
}

// encryptionError answers an agent failure of ios.backup.encryption. The agent scrubs the password from its
// messages; this does it again, so an agent that echoes it still never reaches the reply, the log or the audit.
func (h handlers) encryptionError(w http.ResponseWriter, r *http.Request, err error, pw string) {
	if aerr := agentErr(err); aerr != nil {
		msg := aerr.Message
		if strings.Contains(msg, pw) {
			msg = "the device refused the change"
		}
		if aerr.Code == "exec_failed" {
			writeError(w, 409, "device_refused", "The device did not change its backup encryption: "+msg+
				" (a wrong current password, the passcode not entered, or the device locked)")
			return
		}
		h.Upstream(w, r, &agentclient.Error{Code: aerr.Code, Message: msg})
		return
	}
	if strings.Contains(err.Error(), pw) {
		err = errors.New("the request to the host agent failed")
	}
	h.Upstream(w, r, err)
}

// ---- the N-days rule ----

// Loop runs the stale check every hour while ctx lives (the backend scheduler: it pauses while the LXC is down and
// catches up when it starts again).
func (s *Service) Loop(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick emits backup.ios.stale once for every device with a pool whose last version (or, never backed up, whose
// configuration) is older than its stale_days; a new version resets it.
func (s *Service) Tick(ctx context.Context) {
	now := s.Now()
	rows, err := s.DB.QueryContext(ctx, `SELECT udid, name, stale_days, last_success_at, configured_at FROM ios_devices
		WHERE pool != '' AND stale_days > 0 AND stale_sent_at = 0`)
	if err != nil {
		return
	}
	type due struct {
		udid, name string
		days       int
		since      int64
		never      bool
	}
	var list []due
	for rows.Next() {
		var d due
		var last, configured int64
		if rows.Scan(&d.udid, &d.name, &d.days, &last, &configured) != nil {
			continue
		}
		d.since, d.never = max(last, configured), last == 0
		if d.since > 0 && now.Sub(time.UnixMilli(d.since)) >= time.Duration(d.days)*24*time.Hour {
			list = append(list, d)
		}
	}
	rows.Close()
	for _, d := range list {
		name := d.name
		if name == "" {
			name = d.udid
		}
		msg := fmt.Sprintf("%s has not been backed up for %d days: plug it into the server and run a backup", name, d.days)
		if d.never {
			msg = fmt.Sprintf("%s has never been backed up since its backups were set up %d days ago", name, d.days)
		}
		_, _ = s.DB.ExecContext(ctx, `UPDATE ios_devices SET stale_sent_at = ? WHERE udid = ?`, now.UnixMilli(), d.udid)
		s.event(ctx, eventlog.Warning, EvStale, "scheduler", d.udid, msg, map[string]any{"days": d.days})
	}
}
