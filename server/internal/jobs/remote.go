// SPDX-License-Identifier: AGPL-3.0-only

package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Remote runs jobs outside this process: the agent, whose jobs are transient systemd units. The
// backend tracks them without holding a worker and re-attaches to them when it starts again.
type Remote interface {
	// Status returns the state of a remote job and its log lines numbered after after. ErrRemoteGone means
	// the remote no longer knows the job.
	Status(ctx context.Context, id string, after int) (RemoteStatus, error)
	Cancel(ctx context.Context, id string) error
}

// ErrRemoteGone is returned by Remote.Status for a job the remote does not know.
var ErrRemoteGone = errors.New("remote job not found")

// RemoteStatus is what a Remote reports about one job.
type RemoteStatus struct {
	State    string // running, succeeded, failed, cancelled, interrupted
	Progress int
	Message  string
	Error    string
	Result   json.RawMessage
	// Code is the error code of a failed job (for example max_delete); it is given to the OnFinish hooks only.
	Code  string
	Lines []LogLine // numbered by the remote, after the requested one
}

// TrackEvery is the pause between two polls of the running remote jobs.
var TrackEvery = 2 * time.Second

// keepLines is how many log lines a job keeps in the database; the full log stays on the host.
const keepLines = 2000

// SetRemote attaches the remote whose jobs Track follows. Call it before Start.
func (m *Manager) SetRemote(r Remote) { m.remote = r }

// OnFinish calls fn when a tracked job whose kind starts with prefix ends, with the error code of the remote (empty
// when it succeeded). A module learns how its jobs ended without polling (cloud runs).
func (m *Manager) OnFinish(prefix string, fn func(job Job, code string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finish = append(m.finish, finishHook{prefix, fn})
}

type finishHook struct {
	prefix string
	fn     func(Job, string)
}

// Track records a job already started on the remote under remoteID; it is updated by polling until it ends.
func (m *Manager) Track(ctx context.Context, kind, title, createdBy string, params any, remoteID string) (*Job, error) {
	data, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	id, now := newID(), m.now().UnixMilli()
	_, err = m.db.ExecContext(ctx, `INSERT INTO jobs (id, kind, state, title, params, created_by, created_at, started_at,
		remote_id) VALUES (?, ?, 'running', ?, ?, ?, ?, ?, ?)`, id, kind, title, string(data), createdBy, now, now, remoteID)
	if err != nil {
		return nil, err
	}
	job, err := m.Get(ctx, id)
	if err == nil {
		m.publish(job)
	}
	return job, err
}

func (m *Manager) trackLoop(ctx context.Context) {
	defer m.wg.Done()
	tick := time.NewTicker(TrackEvery)
	defer tick.Stop()
	for {
		m.trackOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (m *Manager) trackOnce(ctx context.Context) {
	rows, err := m.db.QueryContext(ctx, `SELECT j.id, j.remote_id, COALESCE((SELECT MAX(seq) FROM job_logs l
		WHERE l.job_id = j.id), 0) FROM jobs j WHERE j.state = 'running' AND j.remote_id IS NOT NULL`)
	if err != nil {
		return
	}
	type tracked struct {
		id, remote string
		seq        int
	}
	var list []tracked
	for rows.Next() {
		var t tracked
		if rows.Scan(&t.id, &t.remote, &t.seq) == nil {
			list = append(list, t)
		}
	}
	rows.Close()
	for _, t := range list {
		st, err := m.remote.Status(ctx, t.remote, t.seq)
		if errors.Is(err, ErrRemoteGone) {
			st = RemoteStatus{State: Interrupted, Error: "The host no longer knows this job"}
		} else if err != nil {
			continue // the agent is unreachable: try again at the next tick
		}
		m.apply(ctx, t.id, st)
	}
}

func (m *Manager) apply(ctx context.Context, id string, st RemoteStatus) {
	ctx = context.WithoutCancel(ctx)
	for _, l := range st.Lines {
		if _, err := m.db.ExecContext(ctx, `INSERT OR IGNORE INTO job_logs (job_id, seq, time, level, message)
			VALUES (?, ?, ?, ?, ?)`, id, l.Seq, l.Time.UnixMilli(), l.Level, l.Message); err != nil {
			return
		}
	}
	progress := max(0, min(100, st.Progress))
	var err error
	ended := false // this poll is the one that ended the job: the hooks run once
	switch st.State {
	case Running:
		_, err = m.db.ExecContext(ctx, `UPDATE jobs SET progress = ?, message = ? WHERE id = ?`, progress, st.Message, id)
	case Succeeded, Failed, Cancelled, Interrupted:
		var result sql.NullString
		if len(st.Result) > 0 && string(st.Result) != "null" {
			result = sql.NullString{String: string(st.Result), Valid: true}
		}
		var res sql.Result
		res, err = m.db.ExecContext(ctx, `UPDATE jobs SET state = ?, progress = ?, message = ?, result = ?, error = ?,
			finished_at = ? WHERE id = ? AND state = 'running'`, st.State, progress, st.Message, result, st.Error,
			m.now().UnixMilli(), id)
		if err == nil {
			n, _ := res.RowsAffected()
			ended = n == 1
		}
	default:
		return
	}
	if err != nil {
		return
	}
	job, err := m.Get(ctx, id)
	if err != nil {
		return
	}
	m.publish(job)
	if ended {
		m.mu.Lock()
		hooks := append([]finishHook(nil), m.finish...)
		m.mu.Unlock()
		for _, h := range hooks {
			if strings.HasPrefix(job.Kind, h.prefix) {
				h.fn(*job, st.Code)
			}
		}
	}
}

// ActiveDatasets lists the datasets ("dataset" in the parameters) of the queued and running jobs whose kind starts
// with prefix, so a route can refuse to change a dataset while such a job writes it (the iPhone backup).
func (m *Manager) ActiveDatasets(ctx context.Context, prefix string) ([]string, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT kind, COALESCE(json_extract(params, '$.dataset'), '') FROM jobs
		WHERE state IN ('queued', 'running')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var kind, ds string
		if err := rows.Scan(&kind, &ds); err != nil {
			return nil, err
		}
		if strings.HasPrefix(kind, prefix) && ds != "" {
			out = append(out, ds)
		}
	}
	return out, rows.Err()
}

// Prune removes the jobs finished before cutoff with their logs, and keeps the last 2,000 log lines of every
// other job.
func (m *Manager) Prune(ctx context.Context, cutoff time.Time) error {
	old := `SELECT id FROM jobs WHERE state NOT IN ('queued', 'running') AND COALESCE(finished_at, created_at) < ?`
	if _, err := m.db.ExecContext(ctx, `DELETE FROM job_logs WHERE job_id IN (`+old+`)`, cutoff.UnixMilli()); err != nil {
		return err
	}
	if _, err := m.db.ExecContext(ctx, `DELETE FROM jobs WHERE id IN (`+old+`)`, cutoff.UnixMilli()); err != nil {
		return err
	}
	_, err := m.db.ExecContext(ctx, `DELETE FROM job_logs WHERE seq <= (SELECT MAX(seq) FROM job_logs l
		WHERE l.job_id = job_logs.job_id) - ?`, keepLines)
	return err
}
