// SPDX-License-Identifier: AGPL-3.0-only

// Package cloudsync is the Cloud module: cloud accounts whose
// credentials live only on the host, sync tasks on folders the user picks, run by the agent as jobs, their
// schedule, the conflicts of two-way tasks, the encrypted configuration backup and its upload to the accounts
// marked as recovery destinations. It reacts to a snapshot rollback by disabling the tasks of that dataset
// (an event of the snapshots module, never a call) and emits the events the notifications consume.
package cloudsync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/jobs"
	"github.com/81ondoz/ananas/server/internal/module"
	"github.com/81ondoz/ananas/server/internal/secrets"
)

// Event types (notifications).
const (
	EvSyncFailed      = "cloudsync.sync.failed"
	EvConflicts       = "cloudsync.conflicts.pending"
	EvSessionExpiring = "cloudsync.session.expiring"
	EvSessionExpired  = "cloudsync.session.expired"
	EvTasksDisabled   = "cloudsync.tasks.disabled"
	EvBackupDone      = "cloudsync.backup.done"
	EvBackupFailed    = "cloudsync.backup.failed"
)

// Service holds the state the routes, the scheduler and the hooks share.
type Service struct {
	DB      *sql.DB
	Agent   *agentclient.Client // nil: every route answers 503 and nothing is scheduled
	Jobs    *jobs.Manager
	Events  *eventlog.Log
	Box     *secrets.Box
	KeyFile string // the secret key that goes into the configuration backup
	Version string
	Logger  *slog.Logger
	Now     func() time.Time
}

// New returns the service and attaches its hooks: how its jobs end, and snapshot rollbacks.
func New(s *Service) *Service {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Logger == nil {
		s.Logger = slog.Default()
	}
	if s.Jobs != nil {
		s.Jobs.OnFinish("cloudsync.", s.finished)
	}
	if s.Events != nil {
		s.Events.Listen("snapshot.rolledback", s.rolledBack)
		// An incident of the ransomware guard pauses every task: the damage is not uploaded, nor the
		// state of the cloud brought back over the NAS, until the user enables each task again.
		s.Events.Listen("guard.incident.opened", s.guardPaused)
	}
	return s
}

// Web are the services of the API the routes use.
type Web struct {
	User     func(r *http.Request) auth.User
	Fresh    func(w http.ResponseWriter, r *http.Request) bool
	Upstream func(w http.ResponseWriter, r *http.Request, err error)
}

type handlers struct {
	*Service
	Web
}

// Module returns the module of the registry.
func (s *Service) Module(w Web) *module.Module {
	h := handlers{s, w}
	return &module.Module{
		Name: "cloudsync",
		Capabilities: []module.Capability{
			{Name: "cloudsync.read", Description: "See cloud accounts, sync tasks, their runs and the configuration backup"},
			{Name: "cloudsync.write", Description: "Add cloud accounts, change and run sync tasks, set the backup passphrase"},
		},
		EventTypes: []string{"cloudsync."},
		Routes: func(r chi.Router, need module.Guard) {
			r.With(need("cloudsync.read")).Group(func(r chi.Router) {
				r.Get("/cloudsync/remotes", h.remoteList)
				r.Get("/cloudsync/tasks", h.taskList)
				r.Get("/cloudsync/tasks/{id}/conflicts", h.conflictList)
				r.Get("/cloudsync/backup", h.backupGet)
			})
			r.With(need("cloudsync.write")).Group(func(r chi.Router) {
				r.Post("/cloudsync/remotes/oauth", h.oauthStart)
				r.Post("/cloudsync/remotes", h.remoteCreate)
				r.Post("/cloudsync/remotes/{id}/reauth", h.remoteReauth)
				r.Post("/cloudsync/remotes/{id}/code", h.remoteCode)
				r.Post("/cloudsync/remotes/{id}/test", h.remoteTest)
				r.Patch("/cloudsync/remotes/{id}", h.remotePatch)
				r.Delete("/cloudsync/remotes/{id}", h.remoteDelete)
				r.Post("/cloudsync/tasks", h.taskPut)
				r.Put("/cloudsync/tasks/{id}", h.taskPut)
				r.Delete("/cloudsync/tasks/{id}", h.taskDelete)
				r.Post("/cloudsync/tasks/{id}/dryrun", h.taskDryRun)
				r.Post("/cloudsync/tasks/{id}/run", h.taskRun("run"))
				r.Post("/cloudsync/tasks/{id}/resync", h.taskResync)
				r.Post("/cloudsync/tasks/{id}/enable", h.taskEnable)
				r.Post("/cloudsync/tasks/{id}/stop", h.taskStop)
				r.Post("/cloudsync/tasks/{id}/conflicts/resolve", h.conflictResolve)
				r.Put("/cloudsync/backup/passphrase", h.passphrasePut)
				r.Post("/cloudsync/backup/run", h.backupRun)
			})
		},
	}
}

// ---- helpers ----

const maxBody = 1 << 20

var (
	idRe    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	labelRe = regexp.MustCompile(`^[^\x00-\x1f\x7f]{1,64}$`)
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		writeError(w, 415, "unsupported_media_type", "The body must be application/json")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil || dec.More() {
		writeError(w, 400, "bad_request", "Malformed JSON body")
		return false
	}
	return true
}

// call sends one operation to the agent as the signed-in user; it writes the error reply and returns false.
func (h handlers) call(w http.ResponseWriter, r *http.Request, op string, params any) (json.RawMessage, bool) {
	if h.Agent == nil {
		writeError(w, 503, "agent_unavailable", "The host agent is not configured")
		return nil, false
	}
	raw, err := h.Agent.Call(r.Context(), h.User(r).Username, op, params)
	if err != nil {
		h.Upstream(w, r, err)
		return nil, false
	}
	return raw, true
}

func (h handlers) id(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := chi.URLParam(r, "id")
	if !idRe.MatchString(id) {
		writeError(w, 400, "invalid_params", "An id is a lowercase letter followed by up to 30 letters, digits or dashes")
		return "", false
	}
	return id, true
}

func (s *Service) event(ctx context.Context, severity, typ, actor string, obj eventlog.Object, message string, data any) {
	if s.Events != nil {
		_ = s.Events.Add(ctx, severity, typ, actor, obj, message, data)
	}
}

func agentCode(err error) string {
	var aerr *agentclient.Error
	if errors.As(err, &aerr) {
		return aerr.Code
	}
	return ""
}

func overlaps(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}
