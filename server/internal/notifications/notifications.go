// SPDX-License-Identifier: AGPL-3.0-only

// Package notifications is the Notifications module: rules that match the typed events of every module,
// the channels they go out on (e-mail, Telegram, ntfy, webhook) and the notification centre. It listens to the
// event log and never calls another module. Channel secrets are sealed with the secret key and never returned.
package notifications

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/module"
	"github.com/81ondoz/ananas/server/internal/secrets"
)

// Service holds what the listener and the routes share.
type Service struct {
	DB     *sql.DB
	Events *eventlog.Log
	Box    *secrets.Box // nil: channels with a secret cannot be saved
	Logger *slog.Logger
	Now    func() time.Time
	HTTP   *http.Client // nil: a client with a 15 s timeout
	TLS    *tls.Config  // base TLS configuration of SMTP; nil uses the system roots (tests add their CA)
	Retry  []time.Duration
}

// New fills the defaults and starts listening to every event.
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
	if s.Retry == nil {
		s.Retry = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute}
	}
	if s.Events != nil {
		s.Events.Listen("*", s.handle)
	}
	return s
}

// Module returns the module of the registry.
func (s *Service) Module(w module.Web) *module.Module {
	h := handlers{s, w}
	return &module.Module{
		Name: "notifications",
		Capabilities: []module.Capability{
			{Name: "notifications.read", Description: "See the notification centre", User: true},
			{Name: "notifications.write", Description: "Change notification rules and channels, send a test"},
		},
		EventTypes: []string{"notifications."},
		Routes: func(r chi.Router, need module.Guard) {
			r.With(need("notifications.read")).Group(func(r chi.Router) {
				r.Get("/notifications", h.centre)
				r.Post("/notifications/read", h.markRead)
			})
			r.With(need("notifications.write")).Group(func(r chi.Router) {
				r.Get("/notifications/channels", h.channelList)
				r.Post("/notifications/channels", h.channelPut)
				r.Put("/notifications/channels/{id}", h.channelPut)
				r.Delete("/notifications/channels/{id}", h.channelDelete)
				r.Post("/notifications/channels/{id}/test", h.channelTest)
				r.Get("/notifications/rules", h.ruleList)
				r.Post("/notifications/rules", h.rulePut)
				r.Put("/notifications/rules/{id}", h.rulePut)
				r.Delete("/notifications/rules/{id}", h.ruleDelete)
			})
		},
	}
}

type handlers struct {
	*Service
	module.Web
}

var (
	idRe      = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	labelRe   = regexp.MustCompile(`^[^\x00-\x1f\x7f]{1,64}$`)
	patternRe = regexp.MustCompile(`^(\*|[a-z][a-z0-9_]*(\.[a-z0-9_]+)*\.?)$`)
)

var severities = map[string]int{eventlog.Info: 0, eventlog.Warning: 1, eventlog.Error: 2}

// ---- the engine ----

type rule struct {
	ID          string   `json:"id"`
	Pattern     string   `json:"pattern"`
	MinSeverity string   `json:"min_severity"`
	Channels    []string `json:"channels"`
	Enabled     bool     `json:"enabled"`
	RateMinutes int      `json:"rate_minutes"`
}

func (r rule) matches(ev eventlog.Event) bool {
	if !r.Enabled || severities[ev.Severity] < severities[r.MinSeverity] {
		return false
	}
	return r.Pattern == "*" || r.Pattern == ev.Type || (strings.HasSuffix(r.Pattern, ".") && strings.HasPrefix(ev.Type, r.Pattern))
}

func (s *Service) rules(ctx context.Context) ([]rule, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, pattern, min_severity, channels, enabled, rate_minutes FROM notify_rules ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []rule{}
	for rows.Next() {
		var r rule
		var ch string
		if err := rows.Scan(&r.ID, &r.Pattern, &r.MinSeverity, &ch, &r.Enabled, &r.RateMinutes); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(ch), &r.Channels)
		if r.Channels == nil {
			r.Channels = []string{}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// handle runs for every event: an item in the centre when a rule matches, and one delivery per channel of the
// matching rules that are not rate limited.
func (s *Service) handle(ev eventlog.Event) {
	if strings.HasPrefix(ev.Type, "notifications.") {
		return // the module's own changes never notify, so a failing channel cannot loop
	}
	ctx := context.Background()
	rules, err := s.rules(ctx)
	if err != nil {
		s.Logger.Warn("notification rules not read", "err", err)
		return
	}
	now := s.Now()
	matched := false
	channels := map[string]bool{}
	for _, r := range rules {
		if !r.matches(ev) {
			continue
		}
		matched = true
		if len(r.Channels) == 0 {
			continue
		}
		// One conditional update decides the rate limit, so two events at once cannot both pass.
		res, err := s.DB.ExecContext(ctx, `UPDATE notify_rules SET last_sent = ? WHERE id = ? AND last_sent <= ?`,
			now.UnixMilli(), r.ID, now.Add(-time.Duration(r.RateMinutes)*time.Minute).UnixMilli())
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		for _, c := range r.Channels {
			channels[c] = true
		}
	}
	if !matched {
		return
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO notifications (event_id, time) VALUES (?, ?)`,
		ev.ID, ev.Time.UnixMilli()); err != nil {
		s.Logger.Warn("notification not stored", "err", err)
	}
	msg := messageOf(ev)
	for c := range channels {
		go s.deliver(ctx, ev.ID, c, msg)
	}
}

// deliver sends one event on one channel, at most once, retrying with the waits of Service.Retry.
func (s *Service) deliver(ctx context.Context, eventID int64, channel string, msg message) {
	res, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO notify_deliveries (event_id, channel, state, at) VALUES (?, ?, 'pending', ?)`,
		eventID, channel, s.Now().UnixMilli())
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	for attempt := 0; ; attempt++ {
		err := s.send(ctx, channel, msg)
		state, text := "sent", ""
		if err != nil {
			state, text = "pending", err.Error()
			if attempt >= len(s.Retry) {
				state = "failed"
			}
		}
		_, _ = s.DB.ExecContext(ctx, `UPDATE notify_deliveries SET state = ?, attempts = ?, error = ?, at = ? WHERE event_id = ? AND channel = ?`,
			state, attempt+1, text, s.Now().UnixMilli(), eventID, channel)
		s.channelResult(ctx, channel, err)
		if state != "pending" {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.Retry[attempt]):
		}
	}
}

func (s *Service) channelResult(ctx context.Context, channel string, err error) {
	if err == nil {
		_, _ = s.DB.ExecContext(ctx, `UPDATE notify_channels SET last_sent = ?, last_error = '' WHERE id = ?`, s.Now().UnixMilli(), channel)
		return
	}
	_, _ = s.DB.ExecContext(ctx, `UPDATE notify_channels SET last_error = ? WHERE id = ?`, err.Error(), channel)
}

// ---- the notification centre ----

func (h handlers) centre(w http.ResponseWriter, r *http.Request) {
	user := h.User(r).Username
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 200 {
		limit = 50
	}
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	if before <= 0 {
		before = 1<<63 - 1
	}
	unreadOnly := r.URL.Query().Get("unread") == "true"
	rows, err := h.DB.QueryContext(r.Context(), `SELECT e.id, e.time, e.kind, e.level, e.actor, e.object_type, e.object_id, e.message,
		EXISTS (SELECT 1 FROM notification_reads nr WHERE nr.event_id = n.event_id AND nr.username = ?) AS seen
		FROM notifications n JOIN events e ON e.id = n.event_id
		WHERE n.event_id < ? AND (? = 0 OR NOT EXISTS (SELECT 1 FROM notification_reads nr WHERE nr.event_id = n.event_id AND nr.username = ?))
		ORDER BY n.event_id DESC LIMIT ?`, user, before, unreadOnly, user, limit)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, ms int64
		var typ, sev, actor, otype, oid, message string
		var seen bool
		if err := rows.Scan(&id, &ms, &typ, &sev, &actor, &otype, &oid, &message, &seen); err != nil {
			h.Upstream(w, r, err)
			return
		}
		var object any
		if otype != "" || oid != "" {
			object = map[string]string{"type": otype, "id": oid}
		}
		items = append(items, map[string]any{"id": id, "time": time.UnixMilli(ms).UTC(), "type": typ, "severity": sev,
			"actor": actor, "object": object, "message": message, "read": seen})
	}
	if err := rows.Err(); err != nil {
		h.Upstream(w, r, err)
		return
	}
	var unread int
	_ = h.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM notifications n JOIN events e ON e.id = n.event_id
		WHERE NOT EXISTS (SELECT 1 FROM notification_reads nr WHERE nr.event_id = n.event_id AND nr.username = ?)`, user).Scan(&unread)
	module.WriteJSON(w, 200, map[string]any{"items": items, "unread": unread})
}

func (h handlers) markRead(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IDs []int64 `json:"ids"`
		All bool    `json:"all"`
	}
	if !module.Decode(w, r, &in) {
		return
	}
	if len(in.IDs) > 500 || (len(in.IDs) == 0) == !in.All {
		module.WriteError(w, 400, "invalid_params", "Give either ids (at most 500) or all: true")
		return
	}
	user := h.User(r).Username
	var err error
	if in.All {
		_, err = h.DB.ExecContext(r.Context(), `INSERT OR IGNORE INTO notification_reads (event_id, username) SELECT event_id, ? FROM notifications`, user)
	} else {
		for _, id := range in.IDs {
			if _, err = h.DB.ExecContext(r.Context(), `INSERT OR IGNORE INTO notification_reads (event_id, username)
				SELECT event_id, ? FROM notifications WHERE event_id = ?`, user, id); err != nil {
				break
			}
		}
	}
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	w.WriteHeader(204)
}

// Prune removes the centre items and deliveries older than cutoff (the logs module calls it with its retention).
func Prune(ctx context.Context, db *sql.DB, cutoff time.Time) error {
	ms := cutoff.UnixMilli()
	if _, err := db.ExecContext(ctx, `DELETE FROM notification_reads WHERE event_id IN (SELECT event_id FROM notifications WHERE time < ?)`, ms); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM notifications WHERE time < ?`, ms); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `DELETE FROM notify_deliveries WHERE at < ?`, ms)
	return err
}

// ---- rules ----

func (h handlers) ruleList(w http.ResponseWriter, r *http.Request) {
	rules, err := h.rules(r.Context())
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	module.WriteJSON(w, 200, map[string]any{"rules": rules})
}

func (h handlers) rulePut(w http.ResponseWriter, r *http.Request) {
	var in rule
	if !module.Decode(w, r, &in) {
		return
	}
	create := r.Method == http.MethodPost
	if !create {
		in.ID = chi.URLParam(r, "id")
	}
	switch {
	case !idRe.MatchString(in.ID):
		module.WriteError(w, 400, "invalid_params", "An id is a lowercase letter followed by up to 30 letters, digits or dashes")
		return
	case len(in.Pattern) > 64 || !patternRe.MatchString(in.Pattern):
		module.WriteError(w, 400, "invalid_params", "The pattern is an event type, a prefix ending with a dot, or *")
		return
	case in.MinSeverity == "":
		in.MinSeverity = eventlog.Warning
	}
	if _, ok := severities[in.MinSeverity]; !ok {
		module.WriteError(w, 400, "invalid_params", "min_severity is info, warning or error")
		return
	}
	if in.RateMinutes < 0 || in.RateMinutes > 1440 || len(in.Channels) > 16 {
		module.WriteError(w, 400, "invalid_params", "rate_minutes is 0 to 1440 and a rule has at most 16 channels")
		return
	}
	if in.Channels == nil {
		in.Channels = []string{}
	}
	for _, c := range in.Channels {
		var n int
		if err := h.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM notify_channels WHERE id = ?`, c).Scan(&n); err != nil || n == 0 {
			module.WriteError(w, 400, "invalid_params", "Unknown channel: "+c)
			return
		}
	}
	ch, _ := json.Marshal(in.Channels)
	var res sql.Result
	var err error
	if create {
		res, err = h.DB.ExecContext(r.Context(), `INSERT OR IGNORE INTO notify_rules (id, pattern, min_severity, channels, enabled, rate_minutes) VALUES (?, ?, ?, ?, ?, ?)`,
			in.ID, in.Pattern, in.MinSeverity, string(ch), in.Enabled, in.RateMinutes)
	} else {
		res, err = h.DB.ExecContext(r.Context(), `UPDATE notify_rules SET pattern = ?, min_severity = ?, channels = ?, enabled = ?, rate_minutes = ? WHERE id = ?`,
			in.Pattern, in.MinSeverity, string(ch), in.Enabled, in.RateMinutes, in.ID)
	}
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if create {
			module.WriteError(w, 409, "already_exists", "A rule with this id exists")
		} else {
			module.WriteError(w, 404, "not_found", "No such rule")
		}
		return
	}
	h.event(r, "notifications.rule.saved", "rule", in.ID, "Notification rule "+in.ID+" saved")
	status := 200
	if create {
		status = 201
	}
	module.WriteJSON(w, status, in)
}

func (h handlers) ruleDelete(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	res, err := h.DB.ExecContext(r.Context(), `DELETE FROM notify_rules WHERE id = ?`, id)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		module.WriteError(w, 404, "not_found", "No such rule")
		return
	}
	h.event(r, "notifications.rule.deleted", "rule", id, "Notification rule "+id+" deleted")
	w.WriteHeader(204)
}

func (h handlers) event(r *http.Request, typ, otype, oid, message string) {
	if h.Events != nil {
		_ = h.Events.Add(r.Context(), eventlog.Info, typ, h.User(r).Username, eventlog.Object{Type: otype, ID: oid}, message, nil)
	}
}

var errNoBox = errors.New("the secret key is not loaded")
