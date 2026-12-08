// SPDX-License-Identifier: AGPL-3.0-only

// Package network is the module "network": the NAS networks, bonds, the NAS name and
// the service binding, applied by the agent family net with confirm-or-revert. The database keeps only the
// confirmed model (nas.NetKey); a change waits as a candidate until the user, back on the interface after it,
// confirms it. A change nobody confirms is put back by the host alone (invariant 10): the backend only notices.
package network

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/certs"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/module"
	"github.com/81ondoz/ananas/server/internal/nas"
)

// Event types.
const (
	EvApplied   = "network.change.applied"   // a change was applied and waits for its confirmation
	EvConfirmed = "network.change.confirmed" // the user confirmed it
	EvReverted  = "network.change.reverted"  // the user put the previous model back
	EvExpired   = "network.change.expired"   // nobody confirmed it: the host put the previous model back
	EvFailed    = "network.change.failed"    // a check failed and the agent put the previous model back at once
	EvShares    = "network.shares.failed"    // the shares could not follow a confirmed change
)

// candidateKey is the system_kv entry of the change that waits for its confirmation.
const candidateKey = "network.candidate"

// Service serves the routes.
type Service struct {
	DB     *sql.DB
	Agent  *agentclient.Client // nil: the routes answer 503
	Events *eventlog.Log
	Logger *slog.Logger
	Now    func() time.Time
	// Certs is the interface certificate; nil: its routes answer 503.
	Certs *certs.Manager

	mu sync.Mutex // one change at a time
}

// Module returns the module of the registry.
func (s *Service) Module(w module.Web) *module.Module {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Logger == nil {
		s.Logger = slog.Default()
	}
	h := handlers{s, w}
	return &module.Module{
		Name: "network",
		Capabilities: []module.Capability{
			{Name: "network.read", Description: "See the host interfaces and the NAS networks"},
			{Name: "network.write", Description: "Change the NAS networks, the NAS name, the service binding and the interface certificate"},
		},
		EventTypes: []string{"network."},
		Routes: func(r chi.Router, need module.Guard) {
			r.With(need("network.read")).Get("/network", h.status)
			r.With(need("network.read")).Get("/network/certificate", h.certStatus)
			r.Get("/network/certificate/ca", h.certCA) // any signed-in user
			r.With(need("network.write")).Group(func(r chi.Router) {
				r.Post("/network/apply", h.apply)
				r.Post("/network/confirm", h.confirm)
				r.Post("/network/revert", h.revert)
				r.Put("/network/certificate", h.certPut)
				r.Post("/network/certificate/renew", h.certRenew)
			})
		},
	}
}

type handlers struct {
	*Service
	module.Web
}

// candidate is a change waiting for its confirmation.
type candidate struct {
	Model    nas.NetModel `json:"model"`
	RevertAt time.Time    `json:"revert_at"`
	By       string       `json:"by"`
}

// hostStatus is the part of net.status the backend reads; the reply passes the rest through.
type hostStatus struct {
	Model    nas.NetModel `json:"model"`
	Pending  bool         `json:"pending"`
	RevertAt *time.Time   `json:"revert_at"`
}

func (h handlers) agentOK(w http.ResponseWriter) bool {
	if h.Agent == nil {
		module.WriteError(w, 503, "agent_unavailable", "The host agent is not configured")
		return false
	}
	return true
}

func (s *Service) event(ctx context.Context, severity, typ, actor, message string, data any) {
	if s.Events != nil {
		_ = s.Events.Add(context.WithoutCancel(ctx), severity, typ, actor, eventlog.Object{Type: "network", ID: "nas"}, message, data)
	}
}

func (s *Service) kvGet(ctx context.Context, key string, v any) bool {
	var raw string
	if err := s.DB.QueryRowContext(ctx, `SELECT value FROM system_kv WHERE key = ?`, key).Scan(&raw); err != nil {
		return false
	}
	return json.Unmarshal([]byte(raw), v) == nil
}

func (s *Service) kvPut(ctx context.Context, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO system_kv (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, string(raw))
	return err
}

func (s *Service) kvDelete(ctx context.Context, key string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM system_kv WHERE key = ?`, key)
	return err
}

// hostStatus reads net.status: the raw reply and the fields the backend uses.
func (s *Service) hostStatus(ctx context.Context, user string) (json.RawMessage, hostStatus, error) {
	var st hostStatus
	raw, err := s.Agent.Call(ctx, user, "net.status", nil)
	if err != nil {
		return nil, st, err
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, st, fmt.Errorf("net.status: %w", err)
	}
	st.Model = st.Model.Normal()
	return raw, st, nil
}

func same(a, b nas.NetModel) bool {
	x, _ := json.Marshal(a.Normal())
	y, _ := json.Marshal(b.Normal())
	return string(x) == string(y)
}

// settle compares the stored candidate with the host once nothing waits on the host any more: the host put the
// previous model back (expired) or kept the candidate (a confirmation whose reply was lost: stored now).
func (s *Service) settle(ctx context.Context, st hostStatus) {
	var c candidate
	if st.Pending || !s.kvGet(ctx, candidateKey, &c) {
		return
	}
	if same(st.Model, c.Model) {
		if err := s.kvPut(ctx, nas.NetKey, st.Model); err != nil {
			s.Logger.Warn("network model not stored", "err", err)
			return
		}
	} else {
		s.event(ctx, eventlog.Warning, EvExpired, "system",
			"The network change was not confirmed in time: the host put the previous configuration back", nil)
	}
	if err := s.kvDelete(ctx, candidateKey); err != nil {
		s.Logger.Warn("network candidate not cleared", "err", err)
	}
}

// watch settles the candidate shortly after its revert time, so an expired change is reported even when
// nobody looks at the Network page. A backend restart loses the watch; the next status read settles it.
func (s *Service) watch(at time.Time) {
	time.AfterFunc(at.Sub(s.Now())+5*time.Second, func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, st, err := s.hostStatus(ctx, "system"); err == nil {
			s.settle(ctx, st)
		}
	})
}

// ---- GET /network ----

func (h handlers) status(w http.ResponseWriter, r *http.Request) {
	if !h.agentOK(w) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	raw, st, err := h.hostStatus(r.Context(), h.User(r).Username)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	h.settle(r.Context(), st)
	confirmed, ok, err := nas.LoadNetModel(r.Context(), h.DB)
	if err != nil {
		module.WriteError(w, 500, "internal", "Internal error")
		return
	}
	uses, err := nas.NetworkUses(r.Context(), h.DB)
	if err != nil {
		module.WriteError(w, 500, "internal", "Internal error")
		return
	}
	out := map[string]any{"host": raw, "confirmed": nil, "candidate": nil, "uses": uses}
	if ok {
		out["confirmed"] = confirmed
	}
	var c candidate
	if h.kvGet(r.Context(), candidateKey, &c) {
		out["candidate"] = c
	}
	module.WriteJSON(w, 200, out)
}

// ---- POST /network/apply ----

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,15}$`)

type applyBody struct {
	Model          nas.NetModel `json:"model"`
	ConfirmSeconds int          `json:"confirm_seconds"`
}

// inUse refuses a model that drops a network a share or export is limited to, or gives it DHCP: the limit would
// be lost, widening the access.
func inUse(m nas.NetModel, uses map[string][]string) error {
	subnets := m.Subnets()
	var missing []string
	for id, by := range uses {
		if subnets[id] == "" {
			missing = append(missing, fmt.Sprintf("%s (%s)", id, strings.Join(by, ", ")))
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return fmt.Errorf("these networks limit shares or exports and need a static address: %s", strings.Join(missing, "; "))
}

func (h handlers) apply(w http.ResponseWriter, r *http.Request) {
	var in applyBody
	if !module.Decode(w, r, &in) {
		return
	}
	if in.ConfirmSeconds == 0 {
		in.ConfirmSeconds = 120
	}
	if in.ConfirmSeconds < 30 || in.ConfirmSeconds > 900 {
		module.WriteError(w, 400, "invalid_params", "confirm_seconds is 30 to 900")
		return
	}
	m := in.Model.Normal()
	for _, n := range m.Networks {
		if !idRe.MatchString(n.ID) {
			module.WriteError(w, 400, "invalid_params", "A network id is 1 to 16 lower-case letters, digits and hyphens")
			return
		}
	}
	if !h.agentOK(w) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	uses, err := nas.NetworkUses(r.Context(), h.DB)
	if err != nil {
		module.WriteError(w, 500, "internal", "Internal error")
		return
	}
	if err := inUse(m, uses); err != nil {
		module.WriteError(w, 409, "in_use", err.Error())
		return
	}
	user := h.User(r).Username
	// The agent call outlives a closed browser tab: once started, the change must be recorded.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Minute)
	defer cancel()
	raw, err := h.Agent.Call(ctx, user, "net.apply", map[string]any{"model": m, "confirm_seconds": in.ConfirmSeconds})
	if err != nil {
		var ae *agentclient.Error
		if errors.As(err, &ae) && ae.Code == "exec_failed" {
			h.event(ctx, eventlog.Warning, EvFailed, user, "Network change refused by its check: "+ae.Message, nil)
		}
		h.Upstream(w, r, err)
		return
	}
	var res struct {
		Changed  []string   `json:"changed"`
		Pending  bool       `json:"pending"`
		RevertAt *time.Time `json:"revert_at"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		h.Upstream(w, r, fmt.Errorf("net.apply: %w", err))
		return
	}
	if res.Pending && res.RevertAt != nil {
		if err := h.kvPut(ctx, candidateKey, candidate{Model: m, RevertAt: *res.RevertAt, By: user}); err != nil {
			h.Logger.Warn("network candidate not stored", "err", err)
		}
		h.watch(*res.RevertAt)
		h.event(ctx, eventlog.Info, EvApplied, user, "Network change applied: it is put back at "+
			res.RevertAt.Format(time.RFC3339)+" unless confirmed", map[string]any{"changed": res.Changed})
	} else if !res.Pending && len(res.Changed) > 0 {
		// Only the service files differed: the model was already the host's.
		if err := h.kvPut(ctx, nas.NetKey, m); err != nil {
			h.Logger.Warn("network model not stored", "err", err)
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(raw)
}

// ---- POST /network/confirm ----

func (h handlers) confirm(w http.ResponseWriter, r *http.Request) {
	if !h.agentOK(w) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	user := h.User(r).Username
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Minute)
	defer cancel()
	_, st, err := h.hostStatus(ctx, user)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if !st.Pending {
		h.settle(ctx, st)
		module.WriteError(w, 409, "not_pending", "No network change waits for confirmation (it may have been put back already)")
		return
	}
	if _, err := h.Agent.Call(ctx, user, "net.confirm", nil); err != nil {
		h.Upstream(w, r, err)
		return
	}
	// What the host keeps is the confirmed model, whoever applied it (the Network page or Re-apply).
	if err := h.kvPut(ctx, nas.NetKey, st.Model); err != nil {
		module.WriteError(w, 500, "internal", "Internal error")
		return
	}
	_ = h.kvDelete(ctx, candidateKey)
	h.event(ctx, eventlog.Info, EvConfirmed, user, "Network change confirmed", nil)
	// The subnets of the networks may have changed: the shares and exports limited to them follow.
	// Invariant 11 (invariants): a database that has not adopted the host never rewrites its shares.
	sharesErr := ""
	call := func(ctx context.Context, op string, params any) (json.RawMessage, error) {
		return h.Agent.Call(ctx, user, op, params)
	}
	if _, err := nas.RequireAdopted(ctx, h.DB, call); err != nil {
		sharesErr = err.Error()
		if errors.Is(err, nas.ErrAdoptionRequired) {
			sharesErr = "this database has not adopted the host, so its shares were not rewritten: restore the configuration backup or adopt the host in System"
		}
		h.event(ctx, eventlog.Warning, EvShares, user, "The shares could not follow the network change: "+sharesErr, nil)
	} else if err := nas.Apply(ctx, h.DB, call, false); err != nil {
		sharesErr = err.Error()
		h.event(ctx, eventlog.Warning, EvShares, user, "The shares could not follow the network change: "+sharesErr, nil)
	}
	module.WriteJSON(w, 200, map[string]any{"confirmed": true, "model": st.Model, "shares_error": sharesErr})
}

// ---- POST /network/revert ----

func (h handlers) revert(w http.ResponseWriter, r *http.Request) {
	if !h.agentOK(w) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	user := h.User(r).Username
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Minute)
	defer cancel()
	if _, err := h.Agent.Call(ctx, user, "net.revert", nil); err != nil {
		h.Upstream(w, r, err)
		return
	}
	_ = h.kvDelete(ctx, candidateKey)
	h.event(ctx, eventlog.Info, EvReverted, user, "Network change put back", nil)
	module.WriteJSON(w, 200, map[string]any{"reverted": true})
}
