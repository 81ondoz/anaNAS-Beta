// SPDX-License-Identifier: AGPL-3.0-only

// Package backup is the Backup module: the full backup of iPhones and iPads over
// USB, made on the host by the agent family ios. A device backs up into its own dataset <pool>/backup/ios/<udid>,
// created here on the first backup on the NAS pool the user chose; the agent runs idevicebackup2 as ananas-svc in
// a transient unit (invariant 8), and every job the agent reports succeeded becomes a version: a snapshot
// <dataset>@ananas-ios-<UTC>, kept by the retention the user set. The backup password is passed to the agent
// for ios.backup.encryption and nowhere else: never stored, logged, audited, put in an event or returned.
package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/jobs"
	"github.com/81ondoz/ananas/server/internal/module"
)

// Event types (notifications; the default rules are in migration 00013).
const (
	EvDone       = "backup.ios.done"       // a backup succeeded and its version was kept
	EvFailed     = "backup.ios.failed"     // a backup failed, or its version could not be kept
	EvStale      = "backup.ios.stale"      // no version for the days the user set
	EvCancelled  = "backup.ios.cancelled"  // the user stopped a backup
	EvEncryption = "backup.ios.encryption" // backup encryption turned on or off (never the password)
	EvRetention  = "backup.ios.retention"  // an old version could not be removed
	EvDevice     = "backup.ios.device"     // the settings of a device changed, or it was forgotten
	// EvRestored and EvRestoreFailed end a restore of a version to the device (the default rule of
	// the failure is in migration 00014).
	EvRestoreStarted = "backup.ios.restore_started"
	EvRestored       = "backup.ios.restored"
	EvRestoreFailed  = "backup.ios.restore_failed"
)

// KindIOS is the kind of the backend job that tracks an agent backup job; its hook sees the restores too.
const KindIOS = "backup.ios"

// KindRestore is the kind of the backend job that tracks an agent restore job.
const KindRestore = "backup.ios.restore"

// VersionPrefix names the snapshots that are versions of a device backup.
const VersionPrefix = "ananas-ios-"

// Service holds the state the routes, the job hook and the scheduler share.
type Service struct {
	DB     *sql.DB
	Agent  *agentclient.Client // nil: every route answers 503 and nothing is scheduled
	Jobs   *jobs.Manager
	Events *eventlog.Log
	Logger *slog.Logger
	Now    func() time.Time
	// ListTTL is how long the device list of the agent is reused (it starts up to five tools per device).
	ListTTL time.Duration

	mu     sync.Mutex
	listAt time.Time
	list   *deviceList
}

// New fills the defaults, attaches the job hook and settles the devices left "starting" by a previous process.
// Call it before Jobs.Start, so the hook sees the jobs the job manager re-attaches to (invariant 8).
func New(s *Service) *Service {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Logger == nil {
		s.Logger = slog.Default()
	}
	if s.ListTTL == 0 {
		s.ListTTL = 5 * time.Second
	}
	if s.Jobs != nil {
		s.Jobs.OnFinish(KindIOS, s.finished)
	}
	if s.DB != nil {
		// A process that stopped between "starting" and tracking the job left no job behind; one that stopped while
		// a job ran left it running in the jobs table, where the job manager picks it up again.
		_, _ = s.DB.Exec(`UPDATE ios_devices SET last_state = COALESCE((SELECT state FROM jobs WHERE jobs.id = ios_devices.last_job), '')
			WHERE last_state = 'starting'`)
	}
	return s
}

// Web are the services of the API the routes use.
type Web = module.Web

type handlers struct {
	*Service
	Web
}

// Module returns the module of the registry.
func (s *Service) Module(w Web) *module.Module {
	h := handlers{s, w}
	return &module.Module{
		Name: "backup",
		Capabilities: []module.Capability{
			{Name: "backup.read", Description: "See the iPhones, their backups and versions"},
			{Name: "backup.write", Description: "Pair iPhones, run their backups, set encryption and retention"},
		},
		EventTypes: []string{"backup."},
		Routes: func(r chi.Router, need module.Guard) {
			r.With(need("backup.read")).Group(func(r chi.Router) {
				r.Get("/backup/ios/devices", h.deviceListRoute)
				r.Get("/backup/ios/devices/{udid}/pair", h.pairStatus)
				r.Get("/backup/ios/devices/{udid}/versions", h.versionList)
			})
			r.With(need("backup.write")).Group(func(r chi.Router) {
				r.Put("/backup/ios/devices/{udid}", h.devicePut)
				r.Delete("/backup/ios/devices/{udid}", h.deviceForget)
				r.Post("/backup/ios/devices/{udid}/pair", h.pairStart)
				r.Post("/backup/ios/devices/{udid}/backup", h.backupRun)
				r.Post("/backup/ios/devices/{udid}/stop", h.backupStop)
				r.Put("/backup/ios/devices/{udid}/encryption", h.encryptionPut)
				r.Post("/backup/ios/devices/{udid}/restore", h.restoreRun)
			})
		},
	}
}

// ---- helpers ----

const maxBody = 64 << 10

// udidRe is the UDID rule of the agent contract (ios.*.json): 40 hexadecimal digits, or 8-16 of the newer devices.
var udidRe = regexp.MustCompile(`^(?:[0-9A-Fa-f]{40}|[0-9A-Fa-f]{8}-[0-9A-Fa-f]{16})$`)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// decode reads a JSON body strictly. Its error messages never repeat the body (it may hold the backup password).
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

func (h handlers) needAgent(w http.ResponseWriter) bool {
	if h.Agent == nil {
		writeError(w, 503, "agent_unavailable", "The host agent is not configured")
		return false
	}
	return true
}

// call sends one operation to the agent as the signed-in user; it writes the error reply and returns false.
func (h handlers) call(w http.ResponseWriter, r *http.Request, op string, params any) (json.RawMessage, bool) {
	if !h.needAgent(w) {
		return nil, false
	}
	raw, err := h.Agent.Call(r.Context(), h.User(r).Username, op, params)
	if err != nil {
		h.Upstream(w, r, err)
		return nil, false
	}
	return raw, true
}

// udid reads the device of the path: exactly as the host listed it, case included (the agent compares the
// dataset name exactly).
func (h handlers) udid(w http.ResponseWriter, r *http.Request) (string, bool) {
	u := chi.URLParam(r, "udid")
	if !udidRe.MatchString(u) {
		writeError(w, 400, "invalid_params", "A UDID is 40 hexadecimal digits, or 8 and 16 separated by a dash")
		return "", false
	}
	return u, true
}

func (s *Service) event(ctx context.Context, severity, typ, actor, udid, message string, data any) {
	if s.Events != nil {
		_ = s.Events.Add(ctx, severity, typ, actor, eventlog.Object{Type: "ios_device", ID: udid}, message, data)
	}
}

func agentErr(err error) *agentclient.Error {
	var aerr *agentclient.Error
	if errors.As(err, &aerr) {
		return aerr
	}
	return nil
}

func agentCode(err error) string {
	if aerr := agentErr(err); aerr != nil {
		return aerr.Code
	}
	return ""
}
