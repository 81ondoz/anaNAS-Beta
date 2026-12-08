// SPDX-License-Identifier: AGPL-3.0-only

package backup

// The restore of one version to the device (agent contract 1.10, ios.restore.start).
// It writes to the phone and can replace its data, so it is confirmed: backup.write, a fresh confirmation
// and the device's name typed; the device must be plugged in and paired, with no backup or restore of it running.
// The agent clones the version to <dataset>/restore and runs idevicebackup2 restore on the clone as ananas-svc;
// when the job ends, this module destroys the clone. The password of an encrypted backup is treated like the
// encryption password: the agent's rule, checked here first, passed in the parameters of ios.restore.start and
// nowhere else (never stored, logged, audited, put in an event or a job, or returned).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/jobs"
)

var versionRe = regexp.MustCompile(`^ananas-ios-[0-9]{8}T[0-9]{6}Z$`)

// restoreParams are what the backend job of a restore records. Dataset is the device's dataset, so the storage
// routes refuse to destroy or roll it back while the restore reads it (jobs.ActiveDatasets).
type restoreParams struct {
	UDID     string `json:"udid"`
	Dataset  string `json:"dataset"`
	Version  string `json:"version"`
	Clone    string `json:"clone"`
	System   bool   `json:"system"`
	Settings bool   `json:"settings"`
	Remove   bool   `json:"remove"`
	SkipApps bool   `json:"skip_apps"`
	Reboot   bool   `json:"reboot"`
}

func (h handlers) restoreRun(w http.ResponseWriter, r *http.Request) {
	d, ok := h.known(w, r)
	if !ok {
		return
	}
	var in struct {
		Version     string  `json:"version"`
		ConfirmName string  `json:"confirm_name"`
		Password    *string `json:"password"`
		System      bool    `json:"system"`
		Settings    bool    `json:"settings"`
		Remove      bool    `json:"remove"`
		SkipApps    bool    `json:"skip_apps"`
		Reboot      *bool   `json:"reboot"`
	}
	if !decode(w, r, &in) {
		return
	}
	pw, hasPW := "", in.Password != nil
	if hasPW {
		pw = *in.Password
		*in.Password, in.Password = "", nil
	}
	name := in.Version
	if i := strings.LastIndexByte(name, '@'); i >= 0 {
		name = name[i+1:]
	}
	if !versionRe.MatchString(name) || (strings.Contains(in.Version, "@") && in.Version != d.Dataset+"@"+name) {
		writeError(w, 400, "invalid_params", "The version is one of the versions of this device (ananas-ios-YYYYMMDDTHHMMSSZ)")
		return
	}
	if in.ConfirmName != label(d) {
		writeError(w, 400, "confirm_mismatch", "Type the name of the device ("+label(d)+") to confirm that its data is replaced by the version")
		return
	}
	if hasPW && !validPassword(pw) {
		writeError(w, 400, "invalid_password", "The backup password is 1 to 255 characters: letters A-Z and a-z, digits, spaces and the symbols of a US keyboard (no accented letters, no emoji)")
		return
	}
	if !h.needAgent(w) || !h.Fresh(w, r) {
		return
	}
	if d.Dataset == "" {
		writeError(w, 409, "no_backup", "This device has no backup to restore")
		return
	}
	user := h.User(r).Username
	versions, err := h.versions(r.Context(), user, d.Dataset)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if !slices.ContainsFunc(versions, func(v snapshot) bool { return v.Snapshot == name }) {
		writeError(w, 404, "not_found", "This device has no version "+name)
		return
	}
	// One job per device, claimed in the database before the agent is asked (the agent refuses a second job of
	// the device too: the clone is below its dataset).
	res, err := h.DB.ExecContext(r.Context(), `UPDATE ios_devices SET last_state = 'starting' WHERE udid = ? AND last_state NOT IN ('starting', 'running')`, d.UDID)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		writeError(w, 409, "busy", "A backup or a restore of this device is running")
		return
	}
	undo := func() {
		_, _ = h.DB.ExecContext(context.WithoutCancel(r.Context()), `UPDATE ios_devices SET last_state = ? WHERE udid = ? AND last_state = 'starting'`, d.LastState, d.UDID)
	}
	l, err := h.hostDevices(r.Context(), user, true)
	if err != nil {
		undo()
		h.Upstream(w, r, err)
		return
	}
	i := slices.IndexFunc(l.Devices, func(x listed) bool { return x.UDID == d.UDID })
	switch {
	case i < 0:
		undo()
		writeError(w, 409, "not_connected", "The device is not plugged into the host")
		return
	case !l.Devices[i].Paired:
		undo()
		writeError(w, 409, "not_paired", "The device does not trust the host yet: pair it first")
		return
	}
	p := restoreParams{UDID: d.UDID, Dataset: d.Dataset, Version: name, System: in.System, Settings: in.Settings,
		Remove: in.Remove, SkipApps: in.SkipApps, Reboot: in.Reboot == nil || *in.Reboot}
	params := map[string]any{"udid": d.UDID, "dataset": d.Dataset, "version": name, "system": p.System,
		"settings": p.Settings, "remove": p.Remove, "skip_apps": p.SkipApps, "reboot": p.Reboot}
	if hasPW {
		params["password"] = pw
	}
	raw, err := h.Agent.Call(r.Context(), user, "ios.restore.start", params)
	delete(params, "password")
	if err != nil {
		undo()
		h.restoreError(w, r, err, pw)
		return
	}
	var started struct {
		JobID string `json:"job_id"`
		Clone string `json:"clone"`
	}
	_ = json.Unmarshal(raw, &started)
	p.Clone = started.Clone
	if p.Clone != d.Dataset+"/restore" {
		p.Clone = d.Dataset + "/restore" // the agent's fixed name: never one a reply could choose
	}
	job, err := h.Jobs.Track(context.WithoutCancel(r.Context()), KindRestore, "Restore of "+label(d)+" from "+name, user, p, started.JobID)
	if err != nil {
		undo()
		h.Upstream(w, r, err)
		return
	}
	_, _ = h.DB.ExecContext(context.WithoutCancel(r.Context()), `UPDATE ios_devices SET last_job = ?, last_kind = 'restore', last_error = '',
		last_reason = '', last_state = CASE WHEN last_state = 'starting' THEN 'running' ELSE last_state END WHERE udid = ?`, job.ID, d.UDID)
	h.event(r.Context(), eventlog.Info, EvRestoreStarted, user, d.UDID, "Restore of "+label(d)+" from version "+name+" started",
		map[string]any{"job": job.ID, "version": name, "system": p.System, "settings": p.Settings, "remove": p.Remove,
			"skip_apps": p.SkipApps, "reboot": p.Reboot})
	writeJSON(w, 202, job)
}

// restoreError answers an agent failure of ios.restore.start without ever passing the password on: the agent
// scrubs it, this does it again for an agent that echoes it.
func (h handlers) restoreError(w http.ResponseWriter, r *http.Request, err error, pw string) {
	if aerr := agentErr(err); aerr != nil {
		msg := aerr.Message
		if pw != "" && strings.Contains(msg, pw) {
			msg = "the host refused the restore"
		}
		switch aerr.Code {
		case "busy":
			writeError(w, 409, "busy", "A backup or a restore of this device is running on the host: "+msg)
			return
		case "not_found":
			writeError(w, 404, "not_found", "The host does not have this version: "+msg)
			return
		}
		h.Upstream(w, r, &agentclient.Error{Code: aerr.Code, Message: msg})
		return
	}
	if pw != "" && strings.Contains(err.Error(), pw) {
		err = errors.New("the request to the host agent failed")
	}
	h.Upstream(w, r, err)
}

// restoreReasons are the reasons a failed restore job carries (agent, RunRestoreJob) and what the user does.
var restoreReasons = map[string]string{
	"find_my":  "turn off Find My on the device (Settings, your name, Find My) and restore again",
	"password": "the backup password is wrong or missing: it is the password set when encryption was turned on",
	"locked":   "unlock the device, keep it unlocked and restore again",
}

// restoreFinished records how a restore ended and destroys the clone of the version (the agent replaces a clone
// left behind, for example when the backend stopped before this hook ran).
func (s *Service) restoreFinished(job jobs.Job, _ string) {
	var p restoreParams
	if json.Unmarshal(job.Params, &p) != nil || !udidRe.MatchString(p.UDID) || p.Dataset == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	d, err := s.device(ctx, p.UDID)
	if err != nil {
		d = Device{UDID: p.UDID}
	}
	user := job.CreatedBy
	if user == "" {
		user = "system"
	}
	if s.Agent != nil && p.Clone == p.Dataset+"/restore" {
		if _, err := s.Agent.Call(ctx, user, "zfs.dataset.destroy", map[string]any{"name": p.Clone, "confirm_name": p.Clone}); err != nil && agentCode(err) != "not_found" {
			s.event(ctx, eventlog.Warning, EvRetention, "system", p.UDID, "The restore copy "+p.Clone+" was not removed: "+errText(err)+
				" (the next restore replaces it)", map[string]any{"job": job.ID})
		}
	}
	var res struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(job.Result, &res)
	if _, ok := restoreReasons[res.Reason]; !ok {
		res.Reason = ""
	}
	set := func(state, errText, reason string) {
		_, _ = s.DB.ExecContext(ctx, `UPDATE ios_devices SET last_job = ?, last_kind = 'restore', last_state = ?, last_error = ?,
			last_reason = ? WHERE udid = ?`, job.ID, state, errText, reason, p.UDID)
	}
	switch job.State {
	case jobs.Succeeded:
		set(jobs.Succeeded, "", "")
		msg := "Restore of " + label(d) + " from version " + p.Version + " done"
		if p.Reboot {
			msg += ": the device restarts"
		}
		s.event(ctx, eventlog.Info, EvRestored, "system", p.UDID, msg, map[string]any{"job": job.ID, "version": p.Version})
	case jobs.Cancelled:
		set(jobs.Cancelled, "", "")
		s.event(ctx, eventlog.Warning, EvRestoreFailed, "system", p.UDID, "Restore of "+label(d)+" stopped: the device may need to be restored again",
			map[string]any{"job": job.ID, "version": p.Version, "reason": "cancelled"})
	default:
		msg := job.Error
		if msg == "" {
			msg = "the restore did not finish"
		}
		if hint := restoreReasons[res.Reason]; hint != "" {
			msg += " (" + hint + ")"
		}
		set(job.State, msg, res.Reason)
		s.event(ctx, eventlog.Error, EvRestoreFailed, "system", p.UDID, "Restore of "+label(d)+" failed: "+msg,
			map[string]any{"job": job.ID, "version": p.Version, "reason": res.Reason})
	}
}
