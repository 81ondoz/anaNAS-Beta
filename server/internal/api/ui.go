// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/server/internal/agentclient"
)

// This file holds what the web interface needs beyond the routes: the embedded frontend, the preferences
// of the signed-in user, and history for the charts.

const maxPrefs = 64 << 10

// uiCSP lets the interface load only its own scripts, fonts and images. Styles also allow inline ones because
// the component library injects small <style> elements; scripts stay strict.
const uiCSP = "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; " +
	"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

// encodings are the precompressed variants the build leaves next to a text file of the frontend
// (web/precompress.mjs), best first: the file name ending and the content coding it is served as.
var encodings = []struct{ ext, coding string }{{".br", "br"}, {".gz", "gzip"}}

// precompressed reports whether name is such a variant: it is served only in place of its file, never by name.
func precompressed(name string) bool {
	for _, e := range encodings {
		if strings.HasSuffix(name, e.ext) {
			return true
		}
	}
	return false
}

// accepts reports whether the Accept-Encoding header lets the answer use the content coding.
func accepts(header, coding string) bool {
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(name), coding) {
			continue
		}
		q, value, ok := strings.Cut(strings.TrimSpace(params), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(q), "q") {
			return true
		}
		weight, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		return err == nil && weight > 0
	}
	return false
}

// serveStatic sends one file of the frontend, in the smallest precompressed variant the client accepts. The type
// is the one of the file itself, and every answer of a file that has a variant says that it depends on
// Accept-Encoding, so a cache never gives a compressed body to a client that did not ask for one. A variant is
// always sent whole, with its length: a range of compressed bytes is of no use to a browser.
func (s *server) serveStatic(w http.ResponseWriter, r *http.Request, name string) {
	h := w.Header()
	header := strings.Join(r.Header.Values("Accept-Encoding"), ",")
	for _, e := range encodings {
		info, err := fs.Stat(s.Static, name+e.ext)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		h.Set("Vary", "Accept-Encoding")
		if !accepts(header, e.coding) {
			continue
		}
		f, err := s.Static.Open(name + e.ext)
		if err != nil {
			continue
		}
		defer f.Close()
		// The type of the file itself, never guessed from the compressed bytes.
		ctype := mime.TypeByExtension(path.Ext(name))
		if ctype == "" {
			ctype = "application/octet-stream"
		}
		h.Set("Content-Type", ctype)
		h.Set("Content-Encoding", e.coding)
		h.Set("Content-Length", strconv.FormatInt(info.Size(), 10))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, f)
		}
		return
	}
	http.ServeFileFS(w, r, s.Static, name)
}

// static serves the embedded frontend: real files as they are, every other path as index.html, so that the
// client-side router can handle it. Paths under /api/ never fall back to the interface.
func (s *server) static(w http.ResponseWriter, r *http.Request) {
	if s.Static == nil || strings.HasPrefix(r.URL.Path, "/api/") || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		writeError(w, 404, "not_found", "No such route")
		return
	}
	h := w.Header()
	h.Set("Content-Security-Policy", uiCSP)
	h.Set("Cache-Control", "no-cache")
	name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if info, err := fs.Stat(s.Static, name); name != "" && err == nil && !info.IsDir() && !precompressed(name) {
		if strings.HasPrefix(name, "assets/") { // file names carry a content hash
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		s.serveStatic(w, r, name)
		return
	}
	if strings.HasPrefix(name, "assets/") {
		writeError(w, 404, "not_found", "No such file")
		return
	}
	s.serveStatic(w, r, "index.html")
}

func (s *server) prefsGet(w http.ResponseWriter, r *http.Request) {
	data := "{}"
	err := s.DB.QueryRowContext(r.Context(), `SELECT data FROM user_prefs WHERE user_id = ?`, sessionOf(r).User.ID).Scan(&data)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]json.RawMessage{"preferences": json.RawMessage(data)})
}

// prefsPut replaces the preferences of the signed-in user. The backend does not interpret them; it only
// requires a JSON object of bounded size.
func (s *server) prefsPut(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Preferences json.RawMessage `json:"preferences"`
	}
	if !decode(w, r, &in) {
		return
	}
	var obj map[string]json.RawMessage
	if len(in.Preferences) > maxPrefs || json.Unmarshal(in.Preferences, &obj) != nil || obj == nil {
		writeError(w, 400, "invalid_params", "preferences must be a JSON object of at most 64 KiB")
		return
	}
	_, err := s.DB.ExecContext(r.Context(),
		`INSERT INTO user_prefs (user_id, data, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT (user_id) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at`,
		sessionOf(r).User.ID, string(in.Preferences), time.Now().UnixMilli())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	w.WriteHeader(204)
}

// metricsHistory returns the samples the pump has kept, oldest first, so a chart is not empty when it opens.
func (s *server) metricsHistory(w http.ResponseWriter, _ *http.Request) {
	samples := []map[string]any{}
	if s.MetricsHistory != nil {
		samples = s.MetricsHistory()
	}
	writeJSON(w, 200, map[string]any{"samples": samples})
}

type capacitySample struct {
	Pool      string `json:"pool"`
	Day       string `json:"day"`
	Size      int64  `json:"size_bytes"`
	Allocated int64  `json:"allocated_bytes"`
}

func (s *server) poolHistory(w http.ResponseWriter, r *http.Request) {
	days := min(max(intParam(r, "days", 90), 1), 730)
	since := time.Now().UTC().AddDate(0, 0, -days).Format(time.DateOnly)
	rows, err := s.DB.QueryContext(r.Context(),
		`SELECT pool, day, size_bytes, allocated_bytes FROM pool_capacity WHERE day >= ? ORDER BY day, pool`, since)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	defer rows.Close()
	out := []capacitySample{}
	for rows.Next() {
		var c capacitySample
		if err := rows.Scan(&c.Pool, &c.Day, &c.Size, &c.Allocated); err != nil {
			s.internal(w, r, err)
			return
		}
		out = append(out, c)
	}
	writeJSON(w, 200, map[string]any{"samples": out})
}

// SampleCapacity stores today's size and allocation of every NAS pool, replacing an earlier sample of the day.
func SampleCapacity(ctx context.Context, db *sql.DB, agent *agentclient.Client, now time.Time) error {
	raw, err := agent.Call(ctx, "system", "zfs.pool.status", nil)
	if err != nil {
		return err
	}
	var st struct {
		Pools []struct {
			Name      string `json:"name"`
			Size      int64  `json:"size_bytes"`
			Allocated int64  `json:"allocated_bytes"`
		} `json:"pools"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	for _, p := range st.Pools {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO pool_capacity (pool, day, size_bytes, allocated_bytes) VALUES (?, ?, ?, ?)
			 ON CONFLICT (pool, day) DO UPDATE SET size_bytes = excluded.size_bytes, allocated_bytes = excluded.allocated_bytes`,
			p.Name, now.UTC().Format(time.DateOnly), p.Size, p.Allocated); err != nil {
			return err
		}
	}
	return nil
}

// CapacityLoop samples the pools at start and then every six hours, until ctx is cancelled.
func CapacityLoop(ctx context.Context, db *sql.DB, agent *agentclient.Client, log *slog.Logger) {
	for {
		sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if err := SampleCapacity(sctx, db, agent, time.Now()); err != nil && ctx.Err() == nil {
			log.Warn("pool capacity sample failed", "err", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-time.After(6 * time.Hour):
		}
	}
}
