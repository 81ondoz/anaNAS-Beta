// SPDX-License-Identifier: AGPL-3.0-only

package cloudsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/jobs"
	"github.com/81ondoz/ananas/server/internal/nas"
)

func obj(typ, id string) eventlog.Object { return eventlog.Object{Type: typ, ID: id} }

// Spec is the task definition the agent validates and keeps (agent/ops/cloud.Task).
type Spec struct {
	ID           string   `json:"id"`
	Remote       string   `json:"remote"`
	RemotePath   string   `json:"remote_path"`
	Dataset      string   `json:"dataset"`
	Path         string   `json:"path"`
	Account      string   `json:"account"`
	Mode         string   `json:"mode"`
	Include      []string `json:"include"`
	Exclude      []string `json:"exclude"`
	MaxDelete    *int     `json:"max_delete"`
	VersionsPath string   `json:"versions_path,omitempty"`
	Bwlimit      string   `json:"bwlimit,omitempty"`
	Conflict     string   `json:"conflict,omitempty"`
	PresyncKeep  int      `json:"presync_keep,omitempty"`
	Experimental bool     `json:"experimental,omitempty"`
}

// Task is a task as the interface sees it.
type Task struct {
	ID              string `json:"id"`
	Label           string `json:"label"`
	Spec            Spec   `json:"spec"`
	ScheduleMinutes int    `json:"schedule_minutes"`
	Enabled         bool   `json:"enabled"`
	DisabledReason  string `json:"disabled_reason"`
	DryRunOK        bool   `json:"dry_run_ok"`
	LastJob         string `json:"last_job"`
	LastRunAt       int64  `json:"last_run_at"`
	LastState       string `json:"last_state"`
	LastError       string `json:"last_error"`
	Conflicts       int    `json:"conflicts"`
}

const taskCols = `id, label, spec, schedule_minutes, enabled, disabled_reason, dry_run_ok, COALESCE(last_job, ''), last_run_at,
	last_state, last_error, (SELECT COUNT(*) FROM cloud_conflicts c WHERE c.task = cloud_tasks.id AND resolved_at IS NULL)`

func scanTask(row interface{ Scan(...any) error }) (Task, error) {
	var t Task
	var spec string
	err := row.Scan(&t.ID, &t.Label, &spec, &t.ScheduleMinutes, &t.Enabled, &t.DisabledReason, &t.DryRunOK, &t.LastJob,
		&t.LastRunAt, &t.LastState, &t.LastError, &t.Conflicts)
	if err == nil {
		err = json.Unmarshal([]byte(spec), &t.Spec)
	}
	return t, err
}

func (s *Service) task(ctx context.Context, id string) (Task, error) {
	return scanTask(s.DB.QueryRowContext(ctx, `SELECT `+taskCols+` FROM cloud_tasks WHERE id = ?`, id))
}

func (h handlers) taskList(w http.ResponseWriter, r *http.Request) {
	rows, err := h.DB.QueryContext(r.Context(), `SELECT `+taskCols+` FROM cloud_tasks ORDER BY label`)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			h.Upstream(w, r, err)
			return
		}
		out = append(out, t)
	}
	writeJSON(w, 200, map[string]any{"tasks": out})
}

func (h handlers) taskPut(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Label           string `json:"label"`
		ScheduleMinutes int    `json:"schedule_minutes"`
		Spec
	}
	if !decode(w, r, &in) {
		return
	}
	creating := r.Method == http.MethodPost
	if !creating {
		id, ok := h.id(w, r)
		if !ok {
			return
		}
		in.Spec.ID = id
	}
	if !idRe.MatchString(in.Spec.ID) || !labelRe.MatchString(in.Label) {
		writeError(w, 400, "invalid_params", "Invalid task id or name")
		return
	}
	if in.ScheduleMinutes != 0 && (in.ScheduleMinutes < 15 || in.ScheduleMinutes > 7*24*60) {
		writeError(w, 400, "invalid_params", "A schedule runs every 15 minutes to every week, or never (0)")
		return
	}
	// The iPhone backups are the module backup's alone: no task on them or on a whole pool that holds them.
	if place := strings.Trim(in.Dataset+"/"+in.Path, "/"); nas.BackupArea(place) || (in.Dataset != "" && !strings.Contains(place, "/")) {
		writeError(w, 400, "invalid_params", "A cloud task cannot cover the iPhone backups (<pool>/backup/ios) or a whole pool")
		return
	}
	if in.Mode == "push" && in.VersionsPath == "" {
		in.VersionsPath = "anaNAS-versions/" + in.Spec.ID
	}
	var exists int
	_ = h.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM cloud_tasks WHERE id = ?`, in.Spec.ID).Scan(&exists)
	switch {
	case creating && exists > 0:
		writeError(w, 409, "already_exists", "A task with this id exists already")
		return
	case !creating && exists == 0:
		writeError(w, 404, "not_found", "No such task")
		return
	}
	var known int
	_ = h.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM cloud_remotes WHERE id = ?`, in.Remote).Scan(&known)
	if known == 0 {
		writeError(w, 400, "invalid_params", "No such cloud account")
		return
	}
	raw, ok := h.call(w, r, "cloud.task.apply", map[string]any{"task": in.Spec})
	if !ok {
		return
	}
	var saved struct {
		Task json.RawMessage `json:"task"`
	}
	_ = json.Unmarshal(raw, &saved)
	now := h.Now().UnixMilli()
	var err error
	if creating {
		_, err = h.DB.ExecContext(r.Context(), `INSERT INTO cloud_tasks (id, label, remote, dataset, spec, schedule_minutes, created_by, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, in.Spec.ID, in.Label, in.Remote, in.Dataset, string(saved.Task), in.ScheduleMinutes, h.User(r).Username, now)
	} else {
		// A changed task must be previewed again before it runs (every task starts with a dry run).
		_, err = h.DB.ExecContext(r.Context(), `UPDATE cloud_tasks SET label = ?, remote = ?, dataset = ?, spec = ?, schedule_minutes = ?,
			dry_run_ok = 0 WHERE id = ?`, in.Label, in.Remote, in.Dataset, string(saved.Task), in.ScheduleMinutes, in.Spec.ID)
	}
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	t, err := h.task(r.Context(), in.Spec.ID)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	status := 200
	if creating {
		status = 201
	}
	writeJSON(w, status, t)
}

func (h handlers) taskDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := h.id(w, r)
	if !ok || !h.Fresh(w, r) {
		return
	}
	t, err := h.task(r.Context(), id)
	if err != nil {
		writeError(w, 404, "not_found", "No such task")
		return
	}
	if t.LastState == jobs.Running {
		writeError(w, 409, "busy", "Stop the running task first")
		return
	}
	if h.Agent == nil {
		writeError(w, 503, "agent_unavailable", "The host agent is not configured")
		return
	}
	if _, err := h.Agent.Call(r.Context(), h.User(r).Username, "cloud.task.delete", map[string]any{"task": id}); err != nil && agentCode(err) != "not_found" {
		h.Upstream(w, r, err)
		return
	}
	_, _ = h.DB.ExecContext(r.Context(), `DELETE FROM cloud_tasks WHERE id = ?`, id)
	w.WriteHeader(204)
}

// runParams are what a backend job of this module records, so its hook knows the task.
type runParams struct {
	Task       string `json:"task"`
	DryRun     bool   `json:"dry_run,omitempty"`
	Resync     bool   `json:"resync,omitempty"`
	ResyncMode string `json:"resync_mode,omitempty"`
}

var errDisabled = errors.New("disabled")

// start runs a task on the host and tracks the job. kind is dryrun, run or resync.
func (s *Service) start(ctx context.Context, user string, t Task, kind string, p runParams) (*jobs.Job, error) {
	if kind != "dryrun" && !t.Enabled && kind != "resync" {
		return nil, errDisabled
	}
	p.Task, p.DryRun = t.ID, kind == "dryrun"
	raw, err := s.Agent.Call(ctx, user, "cloud.task.run", p)
	if err != nil {
		return nil, err
	}
	var started struct {
		JobID string `json:"job_id"`
	}
	_ = json.Unmarshal(raw, &started)
	verb := map[string]string{"dryrun": "Preview of", "run": "Sync", "resync": "Resync of"}[kind]
	job, err := s.Jobs.Track(context.WithoutCancel(ctx), "cloudsync."+kind, verb+" "+t.Label, user, p, started.JobID)
	if err != nil {
		return nil, err
	}
	_, _ = s.DB.ExecContext(ctx, `UPDATE cloud_tasks SET last_job = ?, last_state = 'running', last_error = '', last_run_at = ? WHERE id = ?`,
		job.ID, s.Now().UnixMilli(), t.ID)
	return job, nil
}

func (h handlers) runTask(w http.ResponseWriter, r *http.Request, kind string, p runParams) {
	id, ok := h.id(w, r)
	if !ok {
		return
	}
	t, err := h.task(r.Context(), id)
	if err != nil {
		writeError(w, 404, "not_found", "No such task")
		return
	}
	switch {
	case h.Agent == nil:
		writeError(w, 503, "agent_unavailable", "The host agent is not configured")
		return
	case t.LastState == jobs.Running:
		writeError(w, 409, "busy", "The task is running")
		return
	case kind == "run" && !t.Enabled:
		writeError(w, 409, "task_disabled", "The task is disabled: "+t.DisabledReason)
		return
	case kind == "run" && !t.DryRunOK:
		writeError(w, 409, "dry_run_required", "Preview the task with a dry run first")
		return
	}
	job, err := h.start(r.Context(), h.User(r).Username, t, kind, p)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	writeJSON(w, 202, job)
}

func (h handlers) taskRun(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { h.runTask(w, r, kind, runParams{}) }
}

// taskDryRun previews a task; with a body {"resync_mode"} it previews the resync of a two-way task, which changes
// nothing either (a cloud folder that does not exist yet is previewed as empty).
func (h handlers) taskDryRun(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ResyncMode string `json:"resync_mode"`
	}
	if r.ContentLength != 0 && !decode(w, r, &in) {
		return
	}
	if in.ResyncMode != "" && in.ResyncMode != "path1" && in.ResyncMode != "path2" && in.ResyncMode != "newer" {
		writeError(w, 400, "invalid_params", "The mode is path1 (the NAS wins), path2 (the cloud wins) or newer")
		return
	}
	h.runTask(w, r, "dryrun", runParams{Resync: in.ResyncMode != "", ResyncMode: in.ResyncMode})
}

// taskResync starts a resync of a two-way task, which the user asks for explicitly: path1 means the
// NAS wins, path2 the cloud.
func (h handlers) taskResync(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Mode string `json:"mode"`
	}
	if !decode(w, r, &in) || !h.Fresh(w, r) {
		return
	}
	if in.Mode != "path1" && in.Mode != "path2" && in.Mode != "newer" {
		writeError(w, 400, "invalid_params", "The mode is path1 (the NAS wins), path2 (the cloud wins) or newer")
		return
	}
	h.runTask(w, r, "resync", runParams{Resync: true, ResyncMode: in.Mode})
}

// taskEnable turns a task on again after a rollback, once the user has chosen which side wins.
func (h handlers) taskEnable(w http.ResponseWriter, r *http.Request) {
	id, ok := h.id(w, r)
	if !ok {
		return
	}
	var in struct {
		Winner string `json:"winner"` // nas or cloud
	}
	if !decode(w, r, &in) {
		return
	}
	t, err := h.task(r.Context(), id)
	if err != nil {
		writeError(w, 404, "not_found", "No such task")
		return
	}
	if in.Winner != "nas" && in.Winner != "cloud" {
		writeError(w, 400, "invalid_params", "Choose which side wins: nas or cloud")
		return
	}
	if t.Spec.Mode == "push" && in.Winner == "cloud" {
		writeError(w, 409, "use_download", "A NAS-to-cloud task always makes the cloud like the NAS: restore from the cloud with a download task")
		return
	}
	if !h.Fresh(w, r) {
		return
	}
	_, _ = h.DB.ExecContext(r.Context(), `UPDATE cloud_tasks SET enabled = 1, disabled_reason = '' WHERE id = ?`, id)
	h.event(r.Context(), "info", "cloudsync.task.enabled", h.User(r).Username, obj("cloud_task", id), "Cloud task "+t.Label+" enabled again ("+in.Winner+" wins)", nil)
	if t.Spec.Mode == "bisync" {
		mode := map[string]string{"nas": "path1", "cloud": "path2"}[in.Winner]
		h.runTask(w, r, "resync", runParams{Resync: true, ResyncMode: mode})
		return
	}
	t, _ = h.task(r.Context(), id)
	writeJSON(w, 200, t)
}

func (h handlers) taskStop(w http.ResponseWriter, r *http.Request) {
	id, ok := h.id(w, r)
	if !ok {
		return
	}
	t, err := h.task(r.Context(), id)
	if err != nil || t.LastJob == "" {
		writeError(w, 404, "not_found", "The task has no run")
		return
	}
	if err := h.Jobs.Cancel(r.Context(), t.LastJob); err != nil {
		writeError(w, 409, "busy", "The run is not running")
		return
	}
	w.WriteHeader(204)
}

func (h handlers) conflictList(w http.ResponseWriter, r *http.Request) {
	id, ok := h.id(w, r)
	if !ok {
		return
	}
	rows, err := h.DB.QueryContext(r.Context(), `SELECT path, found_at FROM cloud_conflicts WHERE task = ? AND resolved_at IS NULL ORDER BY path`, id)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var p string
		var at int64
		if rows.Scan(&p, &at) == nil {
			out = append(out, map[string]any{"path": p, "found_at": at})
		}
	}
	writeJSON(w, 200, map[string]any{"conflicts": out})
}

func (h handlers) conflictResolve(w http.ResponseWriter, r *http.Request) {
	id, ok := h.id(w, r)
	if !ok {
		return
	}
	var in struct {
		Path string `json:"path"`
	}
	if !decode(w, r, &in) {
		return
	}
	res, err := h.DB.ExecContext(r.Context(), `UPDATE cloud_conflicts SET resolved_at = ? WHERE task = ? AND path = ? AND resolved_at IS NULL`,
		h.Now().UnixMilli(), id, in.Path)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeError(w, 404, "not_found", "No such pending conflict")
		return
	}
	w.WriteHeader(204)
}

// ---- hooks ----

type runResult struct {
	Transfers int64    `json:"transfers"`
	Deletes   int64    `json:"deletes"`
	Conflicts []string `json:"conflicts"`
}

// finished records how a job of this module ended and emits the events of.
func (s *Service) finished(job jobs.Job, code string) {
	ctx := context.Background()
	if job.Kind == "cloudsync.backup" {
		s.backupFinished(ctx, job, code)
		return
	}
	var p runParams
	if json.Unmarshal(job.Params, &p) != nil || p.Task == "" {
		return
	}
	t, err := s.task(ctx, p.Task)
	if err != nil {
		return
	}
	_, _ = s.DB.ExecContext(ctx, `UPDATE cloud_tasks SET last_state = ?, last_error = ? WHERE id = ? AND last_job = ?`, job.State, job.Error, t.ID, job.ID)
	switch job.State {
	case jobs.Succeeded:
		if job.Kind == "cloudsync.dryrun" {
			_, _ = s.DB.ExecContext(ctx, `UPDATE cloud_tasks SET dry_run_ok = 1 WHERE id = ?`, t.ID)
		}
		var res runResult
		_ = json.Unmarshal(job.Result, &res)
		if len(res.Conflicts) > 0 && job.Kind != "cloudsync.dryrun" {
			for _, c := range res.Conflicts {
				_, _ = s.DB.ExecContext(ctx, `INSERT INTO cloud_conflicts (task, path, found_at) VALUES (?, ?, ?)
					ON CONFLICT (task, path) DO UPDATE SET found_at = excluded.found_at, resolved_at = NULL`, t.ID, c, s.Now().UnixMilli())
			}
			s.event(ctx, eventlog.Warning, EvConflicts, "system", obj("cloud_task", t.ID),
				fmt.Sprintf("%d conflicts in %s: both versions were kept", len(res.Conflicts), t.Label), map[string]any{"conflicts": len(res.Conflicts)})
		}
	case jobs.Failed, jobs.Interrupted:
		msg := "Cloud sync " + t.Label + " failed: " + job.Error
		switch code {
		case "max_delete":
			msg = "Cloud sync " + t.Label + " stopped: it would have deleted more files than allowed"
		case "resync_required":
			msg = "Two-way sync " + t.Label + " needs a resync: choose which side wins"
		case "auth_required":
			s.event(ctx, eventlog.Error, EvSessionExpired, "system", obj("cloud_remote", t.Spec.Remote),
				"The cloud account of "+t.Label+" must sign in again", nil)
		}
		s.event(ctx, eventlog.Error, EvSyncFailed, "system", obj("cloud_task", t.ID), msg, map[string]any{"code": code, "job": job.ID})
	}
}

// rolledBack disables the tasks of a dataset that was rolled back, until the user chooses which side wins
// : a two-way task would otherwise spread the old state, a one-way one would delete the newer files
// in the cloud.
func (s *Service) rolledBack(ev eventlog.Event) {
	if ev.Object == nil {
		return
	}
	dataset, _, ok := strings.Cut(ev.Object.ID, "@")
	if !ok {
		return
	}
	ctx := context.Background()
	rows, err := s.DB.QueryContext(ctx, `SELECT id, label, dataset FROM cloud_tasks WHERE enabled = 1`)
	if err != nil {
		return
	}
	var ids, labels []string
	for rows.Next() {
		var id, label, ds string
		if rows.Scan(&id, &label, &ds) == nil && overlaps(ds, dataset) {
			ids, labels = append(ids, id), append(labels, label)
		}
	}
	rows.Close()
	for _, id := range ids {
		_, _ = s.DB.ExecContext(ctx, `UPDATE cloud_tasks SET enabled = 0, disabled_reason = 'rollback' WHERE id = ?`, id)
	}
	if len(ids) > 0 {
		s.event(ctx, eventlog.Warning, EvTasksDisabled, "system", obj("dataset", dataset),
			"Cloud tasks disabled after the rollback of "+dataset+": "+strings.Join(labels, ", ")+". Choose which side wins to enable them again.",
			map[string]any{"tasks": ids})
	}
}

// guardPaused disables every enabled task when the ransomware guard opens an incident (the path):
// the host refuses cloud runs already; this keeps them off after the release too, until the user enables each one
// and chooses which side wins.
func (s *Service) guardPaused(ev eventlog.Event) {
	ctx := context.Background()
	rows, err := s.DB.QueryContext(ctx, `SELECT id, label FROM cloud_tasks WHERE enabled = 1`)
	if err != nil {
		return
	}
	var ids, labels []string
	for rows.Next() {
		var id, label string
		if rows.Scan(&id, &label) == nil {
			ids, labels = append(ids, id), append(labels, label)
		}
	}
	rows.Close()
	for _, id := range ids {
		_, _ = s.DB.ExecContext(ctx, `UPDATE cloud_tasks SET enabled = 0, disabled_reason = 'guard' WHERE id = ?`, id)
	}
	if len(ids) > 0 {
		incident := ""
		if ev.Object != nil {
			incident = ev.Object.ID
		}
		s.event(ctx, eventlog.Warning, EvTasksDisabled, "guard", obj("guard_incident", incident),
			"Cloud tasks paused by the ransomware guard: "+strings.Join(labels, ", ")+". Enable each again once the incident is resolved.",
			map[string]any{"tasks": ids})
	}
}
