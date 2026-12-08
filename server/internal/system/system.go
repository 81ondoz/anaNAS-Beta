// SPDX-License-Identifier: AGPL-3.0-only

// Package system holds the parts of the core module "system" (the older handlers are still in package api):
// the monitor of pools, disks, sensors and the UPS, the SMART history and scheduled self-tests, the scrub
// schedule, the drift check of the generated host files, the UPS and spindown settings, the update notice, the
// protection status and the support bundle. It talks to the host only through the agent; the Proxmox token is
// not used.
package system

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/module"
	"github.com/81ondoz/ananas/server/internal/secrets"
)

// Event types.
const (
	EvPoolDegraded  = "storage.pool.degraded"
	EvPoolRecovered = "storage.pool.recovered"
	EvDiskRemoved   = "storage.disk.removed"
	EvScrubErrors   = "storage.scrub.errors"
	EvScrubStarted  = "storage.scrub.scheduled"
	EvCapacity      = "storage.pool.capacity"
	EvSmartWorse    = "storage.smart.worse"
	EvSmartTest     = "storage.smart.test"
	EvTemperature   = "system.temperature.high"
	EvDrift         = "system.drift.detected"
	EvCertificate   = "system.certificate.expiring"
	EvUpdate        = "system.update.available"
	EvUPSBattery    = "system.ups.onbattery"
	EvUPSLow        = "system.ups.lowbattery"
	EvUPSOnline     = "system.ups.online"
	EvUPSLost       = "system.ups.unreachable"
)

// Actor of the events the loops emit.
const actor = "system"

// Service is shared by the loops and the routes.
type Service struct {
	DB      *sql.DB
	Agent   *agentclient.Client // nil: the routes answer 503 and the loops do nothing
	Events  *eventlog.Log
	Box     *secrets.Box
	Logger  *slog.Logger
	Now     func() time.Time
	Version string
	HTTP    *http.Client                           // the update check; nil: a client with a 15 s timeout
	Cert    func() *x509.Certificate               // the interface certificate in use, watched for expiry; nil skips it
	Check   func(ctx context.Context, w io.Writer) // the output of "ananas-api check" for the support bundle; nil skips it
}

// New fills the defaults.
func New(s *Service) *Service {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Logger == nil {
		s.Logger = slog.Default()
	}
	if s.HTTP == nil {
		s.HTTP = &http.Client{Timeout: 15 * time.Second}
	}
	return s
}

// Settings is the settings document of the module "system".
type Settings struct {
	SmartShortWeekday int            `json:"smart_short_weekday"` // 0 (Sunday) to 6; -1 off
	SmartLongDay      int            `json:"smart_long_day"`      // day of the month 1-28; 0 off
	ScrubDays         int            `json:"scrub_days"`          // days between scrubs of each pool; 0 off
	ScrubPools        map[string]int `json:"scrub_pools"`         // per-pool days (0 off), over scrub_days
	TaskHour          int            `json:"task_hour"`           // hour (local time) from which the daily tasks run
	CapacityPercent   int            `json:"capacity_percent"`    // a pool above it is reported
	TemperatureC      int            `json:"temperature_c"`       // 0: each sensor's own high mark, 80 without one
	ReleaseURL        string         `json:"release_url"`         // where the update notice reads the latest release; "" off
}

// DefaultSettings returns the defaults: short self-tests on Sundays, long ones on the 1st, a scrub every 30 days,
// daily tasks from 03:00, pools reported above 80 %, no update check.
func DefaultSettings() any {
	return &Settings{SmartShortWeekday: 0, SmartLongDay: 1, ScrubDays: 30, ScrubPools: map[string]int{}, TaskHour: 3,
		CapacityPercent: 80}
}

var poolRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]{0,63}$`)

// Validate checks the document.
func (s *Settings) Validate() error {
	switch {
	case s.SmartShortWeekday < -1 || s.SmartShortWeekday > 6:
		return errors.New("smart_short_weekday is -1 (off) or 0 to 6")
	case s.SmartLongDay < 0 || s.SmartLongDay > 28:
		return errors.New("smart_long_day is 0 (off) or 1 to 28")
	case s.ScrubDays < 0 || s.ScrubDays > 365:
		return errors.New("scrub_days is 0 (off) to 365")
	case s.TaskHour < 0 || s.TaskHour > 23:
		return errors.New("task_hour is 0 to 23")
	case s.CapacityPercent < 50 || s.CapacityPercent > 99:
		return errors.New("capacity_percent is 50 to 99")
	case s.TemperatureC != 0 && (s.TemperatureC < 30 || s.TemperatureC > 120):
		return errors.New("temperature_c is 0 (the sensor's own mark) or 30 to 120")
	case len(s.ScrubPools) > 64:
		return errors.New("at most 64 pools in scrub_pools")
	}
	for p, d := range s.ScrubPools {
		if !poolRe.MatchString(p) || d < 0 || d > 365 {
			return fmt.Errorf("scrub_pools: %q needs a pool name and 0 to 365 days", p)
		}
	}
	if s.ScrubPools == nil {
		s.ScrubPools = map[string]int{}
	}
	if s.ReleaseURL != "" {
		if err := httpURL(s.ReleaseURL); err != nil {
			return fmt.Errorf("release_url: %w", err)
		}
	}
	return nil
}

func (s *Service) settings(ctx context.Context) *Settings {
	st := DefaultSettings().(*Settings)
	if err := module.LoadSettings(ctx, s.DB, "system", st); err != nil {
		s.Logger.Warn("system settings not read: defaults used", "err", err)
		st = DefaultSettings().(*Settings)
	}
	return st
}

// Routes registers the routes of the module "system".
func (s *Service) Routes(r chi.Router, need module.Guard, w module.Web) {
	h := handlers{s, w}
	r.With(need("system.read")).Group(func(r chi.Router) {
		r.Get("/system/sensors", h.read("sys.sensors", nil))
		r.Get("/system/ups", h.upsGet)
		r.Get("/system/ups/status", h.read("sys.nut.status", nil))
		r.Get("/system/spindown", h.spindownGet)
		r.Get("/system/drift", h.driftGet)
		r.Get("/system/update", h.updateGet)
		r.Get("/system/protection", h.protection)
		r.Get("/system/smart/history", h.smartHistory)
		r.Get("/system/about", h.about)
		r.Get("/system/notices", h.notices)
	})
	r.With(need("system.write")).Group(func(r chi.Router) {
		// An administrator only: the bundle holds events, webhook addresses and host logs.
		r.Get("/system/support-bundle", h.supportBundle)
		r.Put("/system/ups", h.upsPut)
		r.Put("/system/spindown", h.spindownPut)
		r.Post("/system/drift/check", h.driftCheck)
	})
}

type handlers struct {
	*Service
	module.Web
}

func (h handlers) agentOK(w http.ResponseWriter) bool {
	if h.Agent == nil {
		module.WriteError(w, 503, "agent_unavailable", "The host agent is not configured")
		return false
	}
	return true
}

// read passes an agent read through as the reply.
func (h handlers) read(op string, params any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.agentOK(w) {
			return
		}
		raw, err := h.Agent.Call(r.Context(), h.User(r).Username, op, params)
		if err != nil {
			h.Upstream(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(raw)
	}
}

// ---- state ----

// get reads a state entry into v; it reports whether one is stored.
func (s *Service) get(ctx context.Context, key string, v any) bool {
	var raw string
	if err := s.DB.QueryRowContext(ctx, `SELECT value FROM system_kv WHERE key = ?`, key).Scan(&raw); err != nil {
		return false
	}
	return json.Unmarshal([]byte(raw), v) == nil
}

func (s *Service) put(ctx context.Context, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO system_kv (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, string(raw))
	return err
}

func (s *Service) call(ctx context.Context, op string, params any, out any) error {
	if s.Agent == nil {
		return errors.New("no host agent is configured")
	}
	raw, err := s.Agent.Call(ctx, actor, op, params)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func (s *Service) event(ctx context.Context, severity, typ string, obj eventlog.Object, message string, data any) {
	if s.Events != nil {
		_ = s.Events.Add(ctx, severity, typ, actor, obj, message, data)
	}
}

// MarkRestored records a verified restore in a database (ananas-api restore calls it on the restored copy).
func MarkRestored(ctx context.Context, db *sql.DB, at time.Time, source string) error {
	return (&Service{DB: db}).put(ctx, "restore.verified", map[string]any{"at": at.Unix(), "source": source})
}
