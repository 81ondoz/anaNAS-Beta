// SPDX-License-Identifier: AGPL-3.0-only

package cloudsync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/81ondoz/ananas/server/internal/cfgbackup"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/jobs"
)

const passphraseContext = "config-backup"

// errNoPassphrase means the user has not chosen the backup passphrase yet.
var errNoPassphrase = errors.New("no backup passphrase set")

func (h handlers) backupGet(w http.ResponseWriter, r *http.Request) {
	var sealed []byte
	var name, lastErr, upload string
	var at int64
	if err := h.DB.QueryRowContext(r.Context(), `SELECT passphrase, last_name, last_at, last_error, last_upload FROM config_backup WHERE id = 1`).
		Scan(&sealed, &name, &at, &lastErr, &upload); err != nil {
		h.Upstream(w, r, err)
		return
	}
	out := map[string]any{"configured": len(sealed) > 0, "last_name": name, "last_at": at, "last_error": lastErr,
		"last_upload": upload, "recovery_remotes": h.recoveryRemotes(r.Context()), "backups": []any{}}
	if h.Agent != nil {
		if raw, err := h.Agent.Call(r.Context(), h.User(r).Username, "sys.backup.list", map[string]any{}); err == nil {
			var list struct {
				Backups []json.RawMessage `json:"backups"`
			}
			_ = json.Unmarshal(raw, &list)
			out["backups"] = list.Backups
		}
	}
	writeJSON(w, 200, out)
}

func (s *Service) recoveryRemotes(ctx context.Context) []string {
	out := []string{}
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM cloud_remotes WHERE recovery = 1 ORDER BY id`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}

func (h handlers) passphrasePut(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Passphrase string `json:"passphrase"`
	}
	if !decode(w, r, &in) || !h.Fresh(w, r) {
		return
	}
	if h.Box == nil {
		writeError(w, 503, "unavailable", "The secret key is not loaded")
		return
	}
	if len(in.Passphrase) < cfgbackup.MinPassphrase || len(in.Passphrase) > 1024 {
		writeError(w, 400, "invalid_params", "The passphrase has at least 12 characters")
		return
	}
	sealed := h.Box.Seal([]byte(in.Passphrase), passphraseContext)
	if _, err := h.DB.ExecContext(r.Context(), `UPDATE config_backup SET passphrase = ? WHERE id = 1`, sealed); err != nil {
		h.Upstream(w, r, err)
		return
	}
	h.event(r.Context(), eventlog.Info, "cloudsync.backup.passphrase", h.User(r).Username, obj("config_backup", "1"), "Backup passphrase changed", nil)
	w.WriteHeader(204)
}

func (h handlers) backupRun(w http.ResponseWriter, r *http.Request) {
	if h.Agent == nil {
		writeError(w, 503, "agent_unavailable", "The host agent is not configured")
		return
	}
	res, err := h.runBackup(r.Context(), h.User(r).Username)
	if errors.Is(err, errNoPassphrase) {
		writeError(w, 409, "no_passphrase", "Choose the backup passphrase first")
		return
	}
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	writeJSON(w, 200, res)
}

// runBackup writes a configuration backup through the agent to the host and the pools, then starts its upload
// to the recovery accounts.
func (s *Service) runBackup(ctx context.Context, user string) (map[string]any, error) {
	var sealed []byte
	if err := s.DB.QueryRowContext(ctx, `SELECT passphrase FROM config_backup WHERE id = 1`).Scan(&sealed); err != nil {
		return nil, err
	}
	if len(sealed) == 0 || s.Box == nil {
		return nil, errNoPassphrase
	}
	pass, err := s.Box.Open(sealed, passphraseContext)
	if err != nil {
		return nil, err
	}
	now := s.Now().UTC()
	name := cfgbackup.Name(now)
	fail := func(err error) (map[string]any, error) {
		_, _ = s.DB.ExecContext(ctx, `UPDATE config_backup SET last_error = ?, last_at = ? WHERE id = 1`, err.Error(), now.UnixMilli())
		s.event(ctx, eventlog.Error, EvBackupFailed, user, obj("config_backup", name), "The configuration backup failed: "+err.Error(), nil)
		return nil, err
	}
	data, err := cfgbackup.Create(ctx, s.DB, s.KeyFile, s.Version, pass, now)
	if err != nil {
		return fail(err)
	}
	raw, err := s.Agent.Send(ctx, user, "sys.backup.put", map[string]any{"name": name}, bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fail(err)
	}
	var put struct {
		Copies []string `json:"copies"`
	}
	_ = json.Unmarshal(raw, &put)
	_, _ = s.DB.ExecContext(ctx, `UPDATE config_backup SET last_name = ?, last_at = ?, last_error = '' WHERE id = 1`, name, now.UnixMilli())
	out := map[string]any{"name": name, "copies": put.Copies}
	if remotes := s.recoveryRemotes(ctx); len(remotes) > 0 {
		raw, err := s.Agent.Call(ctx, user, "cloud.backup.upload", map[string]any{"name": name, "remotes": remotes})
		if err != nil {
			return fail(err)
		}
		var started struct {
			JobID string `json:"job_id"`
		}
		_ = json.Unmarshal(raw, &started)
		job, err := s.Jobs.Track(context.WithoutCancel(ctx), "cloudsync.backup", "Upload of the configuration backup", user,
			map[string]any{"name": name, "remotes": remotes}, started.JobID)
		if err != nil {
			return fail(err)
		}
		out["job"] = job
	} else {
		s.event(ctx, eventlog.Info, EvBackupDone, user, obj("config_backup", name), "Configuration backup "+name+" kept on the host and the pool", nil)
	}
	return out, nil
}

func (s *Service) backupFinished(ctx context.Context, job jobs.Job, _ string) {
	var p struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(job.Params, &p)
	if job.State == jobs.Succeeded {
		_, _ = s.DB.ExecContext(ctx, `UPDATE config_backup SET last_upload = ? WHERE id = 1`, p.Name)
		s.event(ctx, eventlog.Info, EvBackupDone, "system", obj("config_backup", p.Name), "Configuration backup "+p.Name+" uploaded to the recovery accounts", nil)
		return
	}
	_, _ = s.DB.ExecContext(ctx, `UPDATE config_backup SET last_error = ? WHERE id = 1`, "upload: "+job.Error)
	s.event(ctx, eventlog.Error, EvBackupFailed, "system", obj("config_backup", p.Name), "The upload of the configuration backup failed: "+job.Error, nil)
}

// ---- scheduler ----

// Loop runs the scheduled tasks, the daily configuration backup and the session check until ctx ends. Like
// the snapshot scheduler it pauses while the LXC is down and catches up when it starts again.
func (s *Service) Loop(ctx context.Context) {
	if s.Agent == nil {
		return
	}
	t := time.NewTicker(time.Minute)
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

// Tick does one round of the scheduler.
func (s *Service) Tick(ctx context.Context) {
	now := s.Now()
	rows, err := s.DB.QueryContext(ctx, `SELECT `+taskCols+` FROM cloud_tasks WHERE enabled = 1 AND dry_run_ok = 1 AND schedule_minutes > 0
		AND last_state != 'running' AND last_run_at + schedule_minutes * 60000 <= ?`, now.UnixMilli())
	if err == nil {
		var due []Task
		for rows.Next() {
			if t, err := scanTask(rows); err == nil {
				due = append(due, t)
			}
		}
		rows.Close()
		for _, t := range due {
			if _, err := s.start(ctx, "scheduler", t, "run", runParams{}); err != nil {
				_, _ = s.DB.ExecContext(ctx, `UPDATE cloud_tasks SET last_run_at = ?, last_state = 'failed', last_error = ? WHERE id = ?`,
					now.UnixMilli(), err.Error(), t.ID)
				s.event(ctx, eventlog.Error, EvSyncFailed, "scheduler", obj("cloud_task", t.ID), "Cloud sync "+t.Label+" could not start: "+err.Error(), nil)
			}
		}
	}
	var last int64
	var sealed []byte
	if s.DB.QueryRowContext(ctx, `SELECT last_at, passphrase FROM config_backup WHERE id = 1`).Scan(&last, &sealed) == nil &&
		len(sealed) > 0 && now.UnixMilli()-last >= 24*time.Hour.Milliseconds() {
		_, _ = s.runBackup(ctx, "scheduler")
	}
	s.checkSessions(ctx)
}

// checkSessions warns once a day for every iCloud session that expires within a week.
func (s *Service) checkSessions(ctx context.Context) {
	raw, err := s.Agent.Call(ctx, "scheduler", "cloud.remote.list", map[string]any{})
	if err != nil {
		return
	}
	var list struct{ Remotes []hostRemote }
	_ = json.Unmarshal(raw, &list)
	now := s.Now()
	for _, r := range list.Remotes {
		if r.SessionExpiresAt == nil {
			continue
		}
		exp, err := time.Parse(time.RFC3339Nano, *r.SessionExpiresAt)
		if err != nil || exp.Sub(now) > 7*24*time.Hour {
			continue
		}
		res, err := s.DB.ExecContext(ctx, `UPDATE cloud_remotes SET warned_at = ? WHERE id = ? AND warned_at < ?`,
			now.UnixMilli(), r.Remote, now.Add(-24*time.Hour).UnixMilli())
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n == 1 {
			s.event(ctx, eventlog.Warning, EvSessionExpiring, "scheduler", obj("cloud_remote", r.Remote),
				"The iCloud session of "+r.Remote+" expires on "+exp.Format("2 Jan 2006")+": sign in again with a 2FA code", nil)
		}
	}
}
