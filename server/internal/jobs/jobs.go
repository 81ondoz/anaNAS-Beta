// SPDX-License-Identifier: AGPL-3.0-only

// Package jobs is the persistent queue of long-running work (scrubs, replications, backups, copies). Jobs
// live in SQLite with their progress and log lines, so the list survives a restart of the LXC; every change
// is also published on the hub for the live view.
//
// A job that was running when the process stopped is marked "interrupted" at the next start and is not run
// again by itself: handlers are not required to be idempotent.
package jobs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/81ondoz/ananas/server/internal/hub"
)

// Job states. Queued and Running are the only non-final ones.
const (
	Queued      = "queued"
	Running     = "running"
	Succeeded   = "succeeded"
	Failed      = "failed"
	Cancelled   = "cancelled"
	Interrupted = "interrupted"
)

var (
	// ErrNotFound reports an unknown job ID.
	ErrNotFound = errors.New("job not found")
	// ErrFinished reports an attempt to cancel a job that has already ended.
	ErrFinished = errors.New("job already finished")
	// ErrUnknownKind reports a kind with no registered handler.
	ErrUnknownKind = errors.New("unknown job kind")

	idRe = regexp.MustCompile(`^[0-9a-f]{24}$`)
)

// ValidID reports whether s has the form of a job ID.
func ValidID(s string) bool { return idRe.MatchString(s) }

// Job is the public state of a job.
type Job struct {
	ID         string          `json:"id"`
	Kind       string          `json:"kind"`
	State      string          `json:"state"`
	Title      string          `json:"title"`
	Progress   int             `json:"progress"`
	Message    string          `json:"message"`
	Params     json.RawMessage `json:"params"`
	Result     json.RawMessage `json:"result"`
	Error      string          `json:"error"`
	CreatedBy  string          `json:"created_by"`
	CreatedAt  time.Time       `json:"created_at"`
	StartedAt  *time.Time      `json:"started_at"`
	FinishedAt *time.Time      `json:"finished_at"`
}

// LogLine is one line of a job log.
type LogLine struct {
	Seq     int       `json:"seq"`
	Time    time.Time `json:"time"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
}

// Handler does the work of one kind of job. It must return promptly when ctx is cancelled. The returned
// value is stored as the job result (JSON).
type Handler func(ctx context.Context, run *Run) (result any, err error)

// Run is the handle a Handler uses to report on its job.
type Run struct {
	Job Job
	m   *Manager
	seq int
}

// Manager owns the queue and the workers.
type Manager struct {
	db      *sql.DB
	hub     *hub.Hub
	workers int
	now     func() time.Time

	mu       sync.Mutex
	handlers map[string]Handler
	running  map[string]*runState
	wake     chan struct{}
	remote   Remote
	finish   []finishHook
	wg       sync.WaitGroup
}

type runState struct {
	cancel    context.CancelFunc
	cancelled bool // by the user, as opposed to a shutdown
}

// New returns a Manager with the given number of concurrent workers.
func New(db *sql.DB, h *hub.Hub, workers int) *Manager {
	if workers < 1 {
		workers = 1
	}
	return &Manager{
		db: db, hub: h, workers: workers, now: time.Now,
		handlers: map[string]Handler{}, running: map[string]*runState{}, wake: make(chan struct{}, 1),
	}
}

// Register declares the handler of a kind. Call it before Start.
func (m *Manager) Register(kind string, h Handler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.handlers[kind] = h
}

func newID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand never fails on supported systems
	}
	return hex.EncodeToString(b[:])
}

const jobColumns = `id, kind, state, title, progress, message, params, result, error, created_by, created_at,
	started_at, finished_at`

type scanner interface{ Scan(...any) error }

func scanJob(row scanner) (*Job, error) {
	var j Job
	var params string
	var result sql.NullString
	var created int64
	var started, finished sql.NullInt64
	err := row.Scan(&j.ID, &j.Kind, &j.State, &j.Title, &j.Progress, &j.Message, &params, &result, &j.Error,
		&j.CreatedBy, &created, &started, &finished)
	if err != nil {
		return nil, err
	}
	j.Params = json.RawMessage(params)
	if result.Valid {
		j.Result = json.RawMessage(result.String)
	}
	j.CreatedAt = time.UnixMilli(created).UTC()
	if started.Valid {
		t := time.UnixMilli(started.Int64).UTC()
		j.StartedAt = &t
	}
	if finished.Valid {
		t := time.UnixMilli(finished.Int64).UTC()
		j.FinishedAt = &t
	}
	return &j, nil
}

// Enqueue adds a job. params is stored as JSON and handed to the handler.
func (m *Manager) Enqueue(ctx context.Context, kind, title, createdBy string, params any) (*Job, error) {
	m.mu.Lock()
	_, known := m.handlers[kind]
	m.mu.Unlock()
	if !known {
		return nil, fmt.Errorf("%w: %s", ErrUnknownKind, kind)
	}
	if params == nil {
		params = struct{}{}
	}
	data, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	id := newID()
	_, err = m.db.ExecContext(ctx, `INSERT INTO jobs (id, kind, state, title, params, created_by, created_at)
		VALUES (?, ?, 'queued', ?, ?, ?, ?)`, id, kind, title, string(data), createdBy, m.now().UnixMilli())
	if err != nil {
		return nil, err
	}
	job, err := m.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	m.publish(job)
	select {
	case m.wake <- struct{}{}:
	default:
	}
	return job, nil
}

// Get returns one job.
func (m *Manager) Get(ctx context.Context, id string) (*Job, error) {
	job, err := scanJob(m.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return job, err
}

// List returns the most recent jobs first. active limits the list to queued and running jobs.
func (m *Manager) List(ctx context.Context, active bool, limit int) ([]Job, error) {
	return m.ListBy(ctx, "", active, limit)
}

// ListBy is List with only the jobs one user started; "" is every user (what role user sees).
func (m *Manager) ListBy(ctx context.Context, createdBy string, active bool, limit int) ([]Job, error) {
	if limit < 1 || limit > 500 {
		limit = 100
	}
	q := `SELECT ` + jobColumns + ` FROM jobs WHERE (? = '' OR created_by = ?)`
	if active {
		q += ` AND state IN ('queued', 'running')`
	}
	rows, err := m.db.QueryContext(ctx, q+` ORDER BY created_at DESC, id LIMIT ?`, createdBy, createdBy, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

// Logs returns the log lines of a job with a sequence number greater than after.
func (m *Manager) Logs(ctx context.Context, id string, after int) ([]LogLine, error) {
	rows, err := m.db.QueryContext(ctx,
		`SELECT seq, time, level, message FROM job_logs WHERE job_id = ? AND seq > ? ORDER BY seq LIMIT 1000`,
		id, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LogLine{}
	for rows.Next() {
		var l LogLine
		var ms int64
		if err := rows.Scan(&l.Seq, &ms, &l.Level, &l.Message); err != nil {
			return nil, err
		}
		l.Time = time.UnixMilli(ms).UTC()
		out = append(out, l)
	}
	return out, rows.Err()
}

func (m *Manager) publish(job *Job) {
	if m.hub != nil {
		m.hub.Publish(hub.TopicJobs, "job.updated", job)
	}
}

// Cancel stops a job: a queued one never starts, a running one has its context cancelled.
func (m *Manager) Cancel(ctx context.Context, id string) error {
	res, err := m.db.ExecContext(ctx, `UPDATE jobs SET state = 'cancelled', finished_at = ?, message = 'Cancelled'
		WHERE id = ? AND state = 'queued'`, m.now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		if job, err := m.Get(ctx, id); err == nil {
			m.publish(job)
		}
		return nil
	}
	m.mu.Lock()
	rs := m.running[id]
	if rs != nil {
		rs.cancelled = true
		rs.cancel()
	}
	m.mu.Unlock()
	if rs != nil {
		return nil
	}
	var remoteID sql.NullString
	_ = m.db.QueryRowContext(ctx, `SELECT remote_id FROM jobs WHERE id = ? AND state = 'running'`, id).Scan(&remoteID)
	if remoteID.Valid && m.remote != nil {
		return m.remote.Cancel(ctx, remoteID.String)
	}
	if _, err := m.Get(ctx, id); err != nil {
		return err
	}
	return ErrFinished
}

// Start marks the jobs left running by a previous process as interrupted, then starts the workers. They stop
// when ctx is cancelled; Wait returns when they have all finished.
func (m *Manager) Start(ctx context.Context) error {
	now := m.now().UnixMilli()
	rows, err := m.db.QueryContext(ctx, `UPDATE jobs SET state = 'interrupted', finished_at = ?,
		error = 'The service stopped while the job was running' WHERE state = 'running' AND remote_id IS NULL RETURNING id`, now)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range ids {
		if job, err := m.Get(ctx, id); err == nil {
			m.publish(job)
		}
	}
	for i := 0; i < m.workers; i++ {
		m.wg.Add(1)
		go m.worker(ctx)
	}
	if m.remote != nil {
		m.wg.Add(1)
		go m.trackLoop(ctx)
	}
	return nil
}

// Wait blocks until the workers have stopped.
func (m *Manager) Wait() { m.wg.Wait() }

func (m *Manager) worker(ctx context.Context) {
	defer m.wg.Done()
	tick := time.NewTicker(5 * time.Second) // safety net if a wake-up is missed
	defer tick.Stop()
	for {
		for ctx.Err() == nil {
			job, err := m.claim(ctx)
			if err != nil || job == nil {
				break
			}
			m.run(ctx, job)
			select { // let the other workers look too
			case m.wake <- struct{}{}:
			default:
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		case <-tick.C:
		}
	}
}

// claim atomically takes the oldest queued job.
func (m *Manager) claim(ctx context.Context) (*Job, error) {
	job, err := scanJob(m.db.QueryRowContext(ctx, `UPDATE jobs SET state = 'running', started_at = ?
		WHERE id = (SELECT id FROM jobs WHERE state = 'queued' ORDER BY created_at, id LIMIT 1)
		RETURNING `+jobColumns, m.now().UnixMilli()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return job, err
}

func (m *Manager) run(ctx context.Context, job *Job) {
	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	rs := &runState{cancel: cancel}
	m.mu.Lock()
	handler := m.handlers[job.Kind]
	m.running[job.ID] = rs
	m.mu.Unlock()
	m.publish(job)

	run := &Run{Job: *job, m: m}
	var result any
	var err error
	if handler == nil {
		err = fmt.Errorf("%w: %s", ErrUnknownKind, job.Kind)
	} else {
		func() {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("job handler panicked: %v", r)
				}
			}()
			result, err = handler(jobCtx, run)
		}()
	}

	m.mu.Lock()
	userCancelled := rs.cancelled
	delete(m.running, job.ID)
	m.mu.Unlock()

	state, errText := Succeeded, ""
	var resultJSON any
	switch {
	case err == nil:
		data, merr := json.Marshal(result)
		if merr != nil {
			state, errText = Failed, "result could not be encoded: "+merr.Error()
		} else if result != nil {
			resultJSON = string(data)
		}
	case userCancelled:
		state = Cancelled
	case ctx.Err() != nil:
		state, errText = Interrupted, "The service stopped while the job was running"
	default:
		state, errText = Failed, err.Error()
	}
	// The outcome is written even during a shutdown, when ctx is already cancelled.
	wctx, wcancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer wcancel()
	progress := `progress`
	if state == Succeeded {
		progress = `100`
	}
	if _, err := m.db.ExecContext(wctx, `UPDATE jobs SET state = ?, error = ?, result = ?, finished_at = ?,
		progress = `+progress+` WHERE id = ?`, state, errText, resultJSON, m.now().UnixMilli(), job.ID); err != nil {
		return
	}
	if errText != "" {
		run.log(wctx, "error", errText)
	}
	if final, err := m.Get(wctx, job.ID); err == nil {
		m.publish(final)
	}
}

// Progress records how far the job is (0–100) and what it is doing.
func (r *Run) Progress(ctx context.Context, percent int, message string) {
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	r.Job.Progress, r.Job.Message = percent, message
	wctx := context.WithoutCancel(ctx)
	if _, err := r.m.db.ExecContext(wctx, `UPDATE jobs SET progress = ?, message = ? WHERE id = ?`,
		percent, message, r.Job.ID); err != nil {
		return
	}
	job := r.Job
	r.m.publish(&job)
}

// Logf appends an informational line to the job log.
func (r *Run) Logf(ctx context.Context, format string, args ...any) {
	r.log(context.WithoutCancel(ctx), "info", fmt.Sprintf(format, args...))
}

// Warnf appends a warning line to the job log.
func (r *Run) Warnf(ctx context.Context, format string, args ...any) {
	r.log(context.WithoutCancel(ctx), "warning", fmt.Sprintf(format, args...))
}

func (r *Run) log(ctx context.Context, level, message string) {
	r.seq++
	now := r.m.now()
	if _, err := r.m.db.ExecContext(ctx, `INSERT INTO job_logs (job_id, seq, time, level, message)
		VALUES (?, ?, ?, ?, ?)`, r.Job.ID, r.seq, now.UnixMilli(), level, message); err != nil {
		return
	}
	if r.m.hub != nil {
		r.m.hub.Publish(hub.TopicJobs, "job.log", map[string]any{
			"job_id": r.Job.ID,
			"line":   LogLine{Seq: r.seq, Time: now.UTC(), Level: level, Message: message},
		})
	}
}

// SleepParams are the parameters of the dummy job.
type SleepParams struct {
	Steps  int  `json:"steps"`   // 1–100
	StepMS int  `json:"step_ms"` // 0–5000
	Fail   bool `json:"fail"`    // end with an error after the last step
}

// KindSleep is a job that only reports progress. It exists to exercise the queue, the WebSocket and, in,
// the job centre of the interface.
const KindSleep = "debug.sleep"

// Validate checks the ranges.
func (p SleepParams) Validate() error {
	if p.Steps < 1 || p.Steps > 100 || p.StepMS < 0 || p.StepMS > 5000 {
		return errors.New("steps must be 1 to 100 and step_ms 0 to 5000")
	}
	return nil
}

// Sleep is the handler of KindSleep.
func Sleep(ctx context.Context, run *Run) (any, error) {
	var p SleepParams
	if err := json.Unmarshal(run.Job.Params, &p); err != nil {
		return nil, err
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	run.Logf(ctx, "Starting %d steps of %d ms", p.Steps, p.StepMS)
	for i := 1; i <= p.Steps; i++ {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(p.StepMS) * time.Millisecond):
		}
		run.Progress(ctx, i*100/p.Steps, fmt.Sprintf("Step %d of %d", i, p.Steps))
	}
	if p.Fail {
		return nil, errors.New("failed on request")
	}
	return map[string]int{"steps": p.Steps}, nil
}
