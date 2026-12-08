// SPDX-License-Identifier: AGPL-3.0-only

// Package logs is the Logs module: the interface audit (the events table) and the host logs the agent reads
// (its own audit log, the NAS service journals, the kernel), with filters and export, and the retention of the
// history tables, set in its settings.
package logs

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/module"
)

// Sources the agent reads (sys.logs.read); "events" is the interface audit in the database.
var agentSources = []string{"audit", "kernel", "ananas-agent", "smbd", "nmbd", "nfs-server", "nut-monitor", "nut-server",
	"zfs-zed", "wsdd2", "avahi-daemon"}

// Settings is the settings document of the module.
type Settings struct {
	RetentionDays int `json:"retention_days"` // events, jobs, job logs and notifications older than this are removed
}

// DefaultSettings keeps 180 days.
func DefaultSettings() any { return &Settings{RetentionDays: 180} }

// Validate checks the document.
func (s *Settings) Validate() error {
	if s.RetentionDays < 7 || s.RetentionDays > 3650 {
		return errors.New("retention_days is 7 to 3650")
	}
	return nil
}

// Retention returns how long the history is kept, from the stored settings.
func Retention(ctx context.Context, db *sql.DB) time.Duration {
	st := DefaultSettings().(*Settings)
	if module.LoadSettings(ctx, db, "logs", st) != nil || st.Validate() != nil {
		st = DefaultSettings().(*Settings)
	}
	return time.Duration(st.RetentionDays) * 24 * time.Hour
}

// Service serves the routes.
type Service struct {
	DB    *sql.DB
	Agent *agentclient.Client // nil: only the events source answers
}

// Module returns the module of the registry.
func (s *Service) Module(w module.Web) *module.Module {
	h := handlers{s, w}
	return &module.Module{
		Name: "logs",
		Capabilities: []module.Capability{
			{Name: "logs.read", Description: "Read and export the interface audit and the host logs"},
		},
		Settings: DefaultSettings,
		Routes: func(r chi.Router, need module.Guard) {
			r.With(need("logs.read")).Get("/logs/{source}", h.read)
		},
	}
}

type handlers struct {
	*Service
	module.Web
}

// Entry is one line of any source.
type Entry struct {
	Time     time.Time       `json:"time"`
	Severity string          `json:"severity"`
	Type     string          `json:"type,omitempty"`
	Actor    string          `json:"actor,omitempty"`
	Unit     string          `json:"unit,omitempty"`
	Message  string          `json:"message"`
	Data     json.RawMessage `json:"data,omitempty"`
}

var sevRank = map[string]int{"info": 0, "warning": 1, "error": 2}

type filter struct {
	since, until   time.Time
	severity       string
	q, user, typ   string
	limit          int
	format, source string
}

func parse(r *http.Request) (filter, string) {
	q := r.URL.Query()
	f := filter{severity: q.Get("severity"), q: q.Get("q"), user: q.Get("user"), typ: q.Get("type"), format: q.Get("format"),
		source: chi.URLParam(r, "source"), limit: 500, until: time.Unix(1<<40, 0)}
	if v := q.Get("since"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return f, "since is Unix seconds"
		}
		f.since = time.Unix(n, 0)
	}
	if v := q.Get("until"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return f, "until is Unix seconds"
		}
		f.until = time.Unix(n, 0)
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 5000 {
			return f, "limit is 1 to 5000"
		}
		f.limit = n
	}
	if _, ok := sevRank[f.severity]; f.severity != "" && !ok {
		return f, "severity is info, warning or error"
	}
	if len(f.q) > 200 || len(f.user) > 64 || len(f.typ) > 64 {
		return f, "q has at most 200 characters, user and type at most 64"
	}
	if f.format == "" {
		f.format = "json"
	}
	if !slices.Contains([]string{"json", "ndjson", "csv"}, f.format) {
		return f, "format is json, ndjson or csv"
	}
	if f.source != "events" && !slices.Contains(agentSources, f.source) {
		return f, "Unknown log source"
	}
	return f, ""
}

func (h handlers) read(w http.ResponseWriter, r *http.Request) {
	f, bad := parse(r)
	if bad != "" {
		module.WriteError(w, 400, "invalid_params", bad)
		return
	}
	var entries []Entry
	var err error
	if f.source == "events" {
		entries, err = h.events(r.Context(), f)
	} else {
		entries, err = h.host(r, f)
	}
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	write(w, f, entries)
}

func (h handlers) events(ctx context.Context, f filter) ([]Entry, error) {
	levels := []string{}
	for s, n := range sevRank {
		if n >= sevRank[f.severity] {
			levels = append(levels, s)
		}
	}
	slices.Sort(levels)
	ph := strings.Repeat(",?", len(levels))[1:]
	args := []any{f.since.UnixMilli(), f.until.UnixMilli()}
	for _, l := range levels {
		args = append(args, l)
	}
	args = append(args, f.q, f.q, f.user, f.user, f.typ, f.typ, f.typ, f.limit)
	rows, err := h.DB.QueryContext(ctx, `SELECT time, level, kind, actor, message, data FROM events
		WHERE time >= ? AND time < ? AND level IN (`+ph+`)
		AND (? = '' OR instr(lower(message), lower(?)) > 0)
		AND (? = '' OR actor = ?)
		AND (? = '' OR substr(kind, 1, length(?)) = ?)
		ORDER BY id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		var ms int64
		var e Entry
		var data string
		if err := rows.Scan(&ms, &e.Severity, &e.Type, &e.Actor, &e.Message, &data); err != nil {
			return nil, err
		}
		e.Time, e.Data = time.UnixMilli(ms).UTC(), json.RawMessage(data)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (h handlers) host(r *http.Request, f filter) ([]Entry, error) {
	if h.Agent == nil {
		return nil, agentclient.ErrUnavailable
	}
	params := map[string]any{"source": f.source, "lines": min(f.limit, 2000)}
	if !f.since.IsZero() {
		params["since"] = f.since.Unix()
	}
	if p, ok := map[string]int{"error": 3, "warning": 4}[f.severity]; ok {
		params["priority"] = p
	}
	raw, err := h.Agent.Call(r.Context(), h.User(r).Username, "sys.logs.read", params)
	if err != nil {
		return nil, err
	}
	var res struct {
		Entries []struct {
			Time     time.Time       `json:"time"`
			Priority int             `json:"priority"`
			Unit     string          `json:"unit"`
			Message  string          `json:"message"`
			Audit    json.RawMessage `json:"audit"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	out := []Entry{}
	q := strings.ToLower(f.q)
	// Newest first, as the events source.
	for i := len(res.Entries) - 1; i >= 0; i-- {
		x := res.Entries[i]
		e := Entry{Time: x.Time.UTC(), Severity: "info", Unit: x.Unit, Message: x.Message}
		switch {
		case x.Priority <= 3:
			e.Severity = "error"
		case x.Priority == 4:
			e.Severity = "warning"
		}
		if len(x.Audit) > 0 {
			var a struct {
				User string `json:"user"`
				Op   string `json:"op"`
			}
			_ = json.Unmarshal(x.Audit, &a)
			e.Actor, e.Type, e.Data = a.User, a.Op, x.Audit
		}
		if !e.Time.Before(f.until) || (q != "" && !strings.Contains(strings.ToLower(e.Message), q)) ||
			(f.user != "" && e.Actor != f.user) || (f.typ != "" && !strings.HasPrefix(e.Type, f.typ)) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

func write(w http.ResponseWriter, f filter, entries []Entry) {
	name := "ananas-" + f.source + "-" + time.Now().UTC().Format("20060102T150405Z")
	switch f.format {
	case "ndjson":
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.ndjson"`)
		enc := json.NewEncoder(w)
		for _, e := range entries {
			_ = enc.Encode(e)
		}
	case "csv":
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.csv"`)
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"time", "severity", "type", "actor", "unit", "message", "data"})
		for _, e := range entries {
			_ = cw.Write([]string{e.Time.Format(time.RFC3339), e.Severity, e.Type, safeCell(e.Actor), e.Unit, safeCell(e.Message), string(e.Data)})
		}
		cw.Flush()
	default:
		module.WriteJSON(w, 200, map[string]any{"source": f.source, "entries": entries})
	}
}

// safeCell keeps a spreadsheet from reading a cell as a formula (CSV injection).
func safeCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}
