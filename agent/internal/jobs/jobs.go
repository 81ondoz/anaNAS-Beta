// SPDX-License-Identifier: AGPL-3.0-only

// Package jobs runs long agent work as transient systemd units: the work survives a restart of the
// agent and of the LXC, runs with the credentials of the NAS account, writes its progress as JSON lines to a
// log file on the host, and at most one job writes a dataset at a time.
//
// State lives in two files per job: the specification in Dir (root only) and the log in LogDir, whose last
// line says how the job ended. A job whose log has no end line is running while its unit is active, and was
// interrupted otherwise.
package jobs

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

// Job states.
const (
	Running     = "running"
	Succeeded   = "succeeded"
	Failed      = "failed"
	Cancelled   = "cancelled"
	Interrupted = "interrupted"
)

const (
	// EnvSpec is the environment variable that carries the base64 JSON specification to the job process.
	EnvSpec = "ANANAS_JOB"
	// keep is how long the files of a finished job stay on the host; the backend keeps its own copy.
	keep     = 30 * 24 * time.Hour
	maxLog   = 16 << 20
	maxLines = 500
)

var randReader = rand.Reader

var idRe = regexp.MustCompile(`^[0-9a-f]{24}$`)

// ValidID reports whether s has the form of a job ID.
func ValidID(s string) bool { return idRe.MatchString(s) }

// Spec describes one job. The credentials are resolved by the agent, never given by the caller.
type Spec struct {
	ID      string          `json:"id"`
	Kind    string          `json:"kind"` // the operation that started it, for example fs.copy
	Dataset string          `json:"dataset"`
	Account string          `json:"account"`
	UID     int             `json:"uid"`
	GID     int             `json:"gid"`
	Groups  []int           `json:"groups"`
	Root    string          `json:"root"` // mountpoint of the dataset
	Params  json.RawMessage `json:"params"`
	// Worm carries the write-once rules of the dataset to an fs job (contract 1.13): the job runs as the account and
	// cannot read the rules of the guard itself.
	Worm    json.RawMessage `json:"worm,omitempty"`
	Created time.Time       `json:"created"`
	// Stdin is given to the job process on its standard input and is never saved: not in the specification
	// file, the unit or its environment. It goes through a FIFO in InDir that systemd opens for the unit and
	// that is removed before Start returns: the bytes stay in the kernel's pipe buffer only.
	Stdin []byte `json:"-"`
}

// Line is one line of a job log, as the job process writes it.
type Line struct {
	Time     time.Time       `json:"time"`
	Level    string          `json:"level,omitempty"` // info, warning, error
	Message  string          `json:"message,omitempty"`
	Progress *int            `json:"progress,omitempty"`
	End      bool            `json:"end,omitempty"`
	OK       bool            `json:"ok,omitempty"`
	Result   json.RawMessage `json:"result,omitempty"`
	Error    *apierr.Error   `json:"error,omitempty"`
}

// Summary is the public state of a job.
type Summary struct {
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	Dataset  string          `json:"dataset"`
	Account  string          `json:"account"`
	State    string          `json:"state"`
	Progress int             `json:"progress"`
	Message  string          `json:"message"`
	Error    *apierr.Error   `json:"error,omitempty"`
	Result   json.RawMessage `json:"result,omitempty"`
	Created  time.Time       `json:"created"`
	Lines    int             `json:"lines"`
}

// LogLine is a numbered message line of a job log.
type LogLine struct {
	Seq     int       `json:"seq"`
	Time    time.Time `json:"time"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
}

// Manager starts and inspects jobs.
type Manager struct {
	Sys    sysexec.System
	Dir    string // specifications, root only
	LogDir string
	Exe    string // the agent binary, run as "<Exe> fs-job"
	InDir  string // root-only directory of the FIFOs that carry Spec.Stdin, on a tmpfs
	Now    func() time.Time
	// InTimeout is how long Start waits for systemd to open the input FIFO of a new unit (default 30 s).
	InTimeout time.Duration

	mu sync.Mutex // check-then-start of the per-dataset lock
}

// NewManager returns a Manager with the production directories.
func NewManager(sys sysexec.System, exe string) *Manager {
	return &Manager{Sys: sys, Dir: "/var/lib/ananas/jobs", LogDir: "/var/log/ananas/jobs", InDir: "/run/ananas/jobs-in",
		Exe: exe, Now: time.Now}
}

func unit(id string) string { return "ananas-job-" + id + ".service" }

func newID() (string, error) {
	var b [12]byte
	if _, err := io.ReadFull(randReader, b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", b), nil
}

// Start launches spec (ID and Created are filled in) unless another job is running on the same dataset.
func (m *Manager) Start(ctx context.Context, spec Spec) (Summary, error) {
	if spec.UID < 1 || spec.GID < 1 {
		return Summary{}, apierr.New(apierr.Internal, "a job never runs as root")
	}
	for _, g := range spec.Groups {
		if g < 1 {
			return Summary{}, apierr.New(apierr.Internal, "a job never runs with group 0")
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	specs, err := m.specs()
	if err != nil {
		return Summary{}, err
	}
	for _, other := range specs {
		if overlaps(other.Dataset, spec.Dataset) && m.state(ctx, other).State == Running {
			return Summary{}, apierr.New(apierr.Busy, "another job is writing this dataset")
		}
	}
	id, err := newID()
	if err != nil {
		return Summary{}, err
	}
	spec.ID, spec.Created = id, m.Now().UTC()
	data, err := json.Marshal(spec)
	if err != nil {
		return Summary{}, err
	}
	for _, dir := range []string{m.Dir, m.LogDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return Summary{}, apierr.New(apierr.Internal, "cannot create the job directories")
		}
	}
	if err := os.WriteFile(m.specPath(id), data, 0o600); err != nil {
		return Summary{}, apierr.New(apierr.Internal, "cannot save the job")
	}
	groups := make([]string, len(spec.Groups))
	for i, g := range spec.Groups {
		groups[i] = strconv.Itoa(g)
	}
	log := m.logPath(id)
	args := []string{"--unit=" + unit(id), "--collect", "--quiet",
		"--uid=" + strconv.Itoa(spec.UID), "--gid=" + strconv.Itoa(spec.GID),
		"--property=SupplementaryGroups=" + strings.Join(groups, " "),
		"--property=NoNewPrivileges=yes", "--property=MemoryMax=1G", "--property=UMask=0007",
		"--property=StandardOutput=append:" + log, "--property=StandardError=append:" + log,
		// base64 keeps systemd from expanding "$" or "%" found in a file name.
		"--setenv=" + EnvSpec + "=" + base64.StdEncoding.EncodeToString(data)}
	fifo := ""
	if len(spec.Stdin) > 0 {
		if fifo, err = m.makeInput(id); err != nil {
			_ = os.Remove(m.specPath(id))
			return Summary{}, err
		}
		defer os.Remove(fifo)
		// systemd opens the FIFO with its own privileges when it sets up the unit, before the job's account is
		// taken: the job process gets the read end as its standard input and needs no access to InDir.
		args = append(args, "--property=StandardInput=file:"+fifo)
	}
	args = append(args, m.Exe, "fs-job")
	if _, err := m.Sys.Exec.Run(ctx, "systemd-run", args...); err != nil {
		_ = os.Remove(m.specPath(id))
		if errors.Is(err, sysexec.ErrNotInstalled) {
			return Summary{}, apierr.New(apierr.NotInstalled, "systemd-run is not installed")
		}
		return Summary{}, apierr.New(apierr.ExecFailed, "the job could not be started")
	}
	if fifo != "" {
		timeout := m.InTimeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		if err := deliver(ctx, fifo, spec.Stdin, timeout); err != nil {
			// The unit never took its input: it is stopped and forgotten, so it cannot run without it.
			_, _ = m.Sys.Exec.Run(ctx, "systemctl", "stop", unit(id))
			_ = os.Remove(m.specPath(id))
			return Summary{}, apierr.New(apierr.ExecFailed, "the job did not take its input")
		}
	}
	return m.state(ctx, spec), nil
}

// makeInput creates the FIFO of job id in InDir (root only, mode 0600) and returns its path.
func (m *Manager) makeInput(id string) (string, error) {
	if m.InDir == "" {
		return "", apierr.New(apierr.Internal, "this agent cannot give input to a job")
	}
	if err := os.MkdirAll(m.InDir, 0o700); err != nil {
		return "", apierr.New(apierr.Internal, "cannot create the job input directory")
	}
	if fi, err := os.Lstat(m.InDir); err != nil || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 {
		return "", apierr.New(apierr.Internal, "the job input directory is not private")
	}
	path := filepath.Join(m.InDir, id+".in")
	_ = os.Remove(path)
	if err := mkfifo(path); err != nil {
		return "", apierr.New(apierr.Internal, "cannot create the job input")
	}
	return path, nil
}

// List returns every job, newest first, and removes the files of jobs finished more than 30 days ago.
func (m *Manager) List(ctx context.Context) ([]Summary, error) {
	specs, err := m.specs()
	if err != nil {
		return nil, err
	}
	out := []Summary{}
	for _, s := range specs {
		sum := m.state(ctx, s)
		if sum.State != Running && m.Now().Sub(s.Created) > keep {
			for _, p := range []string{m.specPath(s.ID), m.logPath(s.ID), m.cancelPath(s.ID)} {
				_ = os.Remove(p)
			}
			continue
		}
		out = append(out, sum)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

// Status returns one job and its message lines numbered after after (at most 500).
func (m *Manager) Status(ctx context.Context, id string, after int) (Summary, []LogLine, error) {
	spec, err := m.spec(id)
	if err != nil {
		return Summary{}, nil, err
	}
	sum := m.state(ctx, spec)
	lines := []LogLine{}
	for i, l := range m.lines(id) {
		if i+1 > after && l.Message != "" && len(lines) < maxLines {
			lines = append(lines, LogLine{Seq: i + 1, Time: l.Time, Level: level(l.Level), Message: l.Message})
		}
	}
	return sum, lines, nil
}

// Cancel stops a running job.
func (m *Manager) Cancel(ctx context.Context, id string) (Summary, error) {
	spec, err := m.spec(id)
	if err != nil {
		return Summary{}, err
	}
	if m.state(ctx, spec).State != Running {
		return Summary{}, apierr.New(apierr.Busy, "the job is not running")
	}
	if err := os.WriteFile(m.cancelPath(id), nil, 0o600); err != nil {
		return Summary{}, apierr.New(apierr.Internal, "cannot mark the job cancelled")
	}
	if _, err := m.Sys.Exec.Run(ctx, "systemctl", "stop", unit(id)); err != nil {
		return Summary{}, apierr.New(apierr.ExecFailed, "the job could not be stopped")
	}
	return m.state(ctx, spec), nil
}

func (m *Manager) specPath(id string) string   { return filepath.Join(m.Dir, id+".json") }
func (m *Manager) cancelPath(id string) string { return filepath.Join(m.Dir, id+".cancelled") }
func (m *Manager) logPath(id string) string    { return filepath.Join(m.LogDir, id+".log") }

func (m *Manager) spec(id string) (Spec, error) {
	if !ValidID(id) {
		return Spec{}, apierr.New(apierr.InvalidParams, "invalid job id")
	}
	data, err := os.ReadFile(m.specPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return Spec{}, apierr.New(apierr.NotFound, "no such job")
	}
	var s Spec
	if err != nil || json.Unmarshal(data, &s) != nil {
		return Spec{}, apierr.New(apierr.Internal, "cannot read the job")
	}
	return s, nil
}

func (m *Manager) specs() ([]Spec, error) {
	entries, err := os.ReadDir(m.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, apierr.New(apierr.Internal, "cannot read the job directory")
	}
	var out []Spec
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), ".json"); ok && ValidID(id) {
			if s, err := m.spec(id); err == nil {
				out = append(out, s)
			}
		}
	}
	return out, nil
}

func (m *Manager) lines(id string) []Line {
	f, err := os.Open(m.logPath(id))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Line
	sc := bufio.NewScanner(io.LimitReader(f, maxLog))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var l Line
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			// Anything else on the unit's output (a Go panic) is kept as an error line.
			l = Line{Level: "error", Message: string(bytes.TrimSpace(sc.Bytes()))}
		}
		out = append(out, l)
	}
	return out
}

func (m *Manager) state(ctx context.Context, s Spec) Summary {
	sum := Summary{ID: s.ID, Kind: s.Kind, Dataset: s.Dataset, Account: s.Account, Created: s.Created}
	lines := m.lines(s.ID)
	sum.Lines = len(lines)
	for _, l := range lines {
		if l.Progress != nil {
			sum.Progress = *l.Progress
		}
		if l.Message != "" {
			sum.Message = l.Message
		}
		if l.End {
			sum.Result, sum.Error = l.Result, l.Error
			sum.State = Failed
			if l.OK {
				sum.State, sum.Progress = Succeeded, 100
			}
			return sum
		}
	}
	if _, err := os.Stat(m.cancelPath(s.ID)); err == nil {
		sum.State = Cancelled
		return sum
	}
	res, _ := m.Sys.Exec.Run(ctx, "systemctl", "is-active", unit(s.ID))
	switch strings.TrimSpace(string(res.Stdout)) {
	case "active", "activating", "reloading":
		sum.State = Running
	default:
		sum.State = Interrupted
		sum.Error = apierr.New(apierr.Internal, "the job stopped without finishing (host restart or crash)")
	}
	return sum
}

func level(l string) string {
	if l == "warning" || l == "error" {
		return l
	}
	return "info"
}

// Reporter writes the log lines of a running job. Progress lines are written at most once a second.
type Reporter struct {
	W    io.Writer
	Now  func() time.Time
	last time.Time
	mu   sync.Mutex
}

func (r *Reporter) write(l Line) {
	l.Time = r.Now().UTC()
	data, _ := json.Marshal(l)
	r.mu.Lock()
	defer r.mu.Unlock()
	_, _ = r.W.Write(append(data, '\n'))
}

// Progress records percent done (0-100) and what is being done; calls closer than a second apart are dropped.
func (r *Reporter) Progress(percent int, message string) {
	if now := r.Now(); now.Sub(r.last) >= time.Second {
		r.last = now
		percent = max(0, min(100, percent))
		r.write(Line{Progress: &percent, Message: message})
	}
}

// Warn records a problem that does not stop the job (a file that could not be read).
func (r *Reporter) Warn(message string) { r.write(Line{Level: "warning", Message: message}) }

// End records how the job finished; it is the last line of the log.
func (r *Reporter) End(result any, err error) {
	if err != nil {
		r.write(Line{End: true, Error: apierr.From(err), Message: "Failed"})
		return
	}
	data, _ := json.Marshal(result)
	r.write(Line{End: true, OK: true, Result: data, Message: "Done"})
}

// Fail records a failed end that also carries a result (for example the reason of the failure, for the caller
// to show); the job's state is failed.
func (r *Reporter) Fail(result any, err error) {
	data, _ := json.Marshal(result)
	r.write(Line{End: true, Error: apierr.From(err), Result: data, Message: "Failed"})
}

// DecodeSpec reads the specification a job process finds in EnvSpec.
func DecodeSpec(env string) (Spec, error) {
	var s Spec
	data, err := base64.StdEncoding.DecodeString(env)
	if err != nil || json.Unmarshal(data, &s) != nil || !ValidID(s.ID) {
		return Spec{}, apierr.New(apierr.InvalidParams, "invalid job specification")
	}
	return s, nil
}

// Ops returns jobs.list, jobs.status and jobs.cancel.
func (m *Manager) Ops() []registry.Op {
	type idParams struct {
		ID    string `json:"id"`
		After int    `json:"after"`
	}
	return []registry.Op{
		{Name: "jobs.list", Handler: func(ctx context.Context, _ json.RawMessage) (any, error) {
			list, err := m.List(ctx)
			return map[string]any{"jobs": list}, err
		}},
		{Name: "jobs.status", Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var p idParams
			_ = json.Unmarshal(raw, &p)
			sum, lines, err := m.Status(ctx, p.ID, p.After)
			return map[string]any{"job": sum, "lines": lines}, err
		}},
		{Name: "jobs.cancel", Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var p idParams
			_ = json.Unmarshal(raw, &p)
			sum, err := m.Cancel(ctx, p.ID)
			return map[string]any{"job": sum}, err
		}, NoLock: true},
	}
}

// overlaps reports whether two datasets are the same or one contains the other: a job on a parent reaches the
// children mounted below it.
func overlaps(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// Running reports whether a job is running on dataset, on a dataset below it or on one above it: a rollback or
// a destroy must never swap the data under a writer (invariant 8).
func (m *Manager) Running(ctx context.Context, dataset string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	specs, err := m.specs()
	if err != nil {
		return true // fail closed: an unreadable job list never lets a rollback through
	}
	for _, s := range specs {
		if overlaps(s.Dataset, dataset) && m.state(ctx, s).State == Running {
			return true
		}
	}
	return false
}
