// SPDX-License-Identifier: AGPL-3.0-only

package system

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/nas"
)

func jsonRaw(b []byte) json.RawMessage { return append(json.RawMessage{}, b...) }

// ---- protection status ----

type item struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Object string `json:"object"`
	Done   bool   `json:"done"`
	Reason string `json:"reason"`
}

func (h handlers) protection(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	items := []item{}
	add := func(kind, object string, done bool, reason string) {
		id := kind
		if object != "" {
			id += ":" + object
		}
		items = append(items, item{ID: id, Kind: kind, Object: object, Done: done, Reason: reason})
	}
	if h.Agent != nil {
		pools, err := h.poolList(ctx)
		if err != nil {
			add("redundancy", "", false, "The pools could not be read: "+err.Error())
		}
		for _, p := range pools {
			if p.Redundant {
				add("redundancy", p.Name, true, "Pool "+p.Name+" survives the loss of a disk")
			} else {
				add("redundancy", p.Name, false, "Pool "+p.Name+" has no redundancy: one failed disk loses it; add a mirror disk")
			}
		}
	}

	// A snapshot policy for every shared dataset (its own, or a recursive one above it).
	policies := map[string]bool{} // dataset -> recursive
	if rows, err := h.DB.QueryContext(ctx, `SELECT dataset, recursive FROM snapshot_policies WHERE enabled = 1`); err == nil {
		for rows.Next() {
			var d string
			var rec bool
			if rows.Scan(&d, &rec) == nil {
				policies[d] = rec
			}
		}
		rows.Close()
	}
	shared := map[string]bool{}
	if shares, err := nas.Shares(ctx, h.DB); err == nil {
		for _, s := range shares {
			shared[s.Dataset] = true
		}
	}
	if exports, err := nas.Exports(ctx, h.DB); err == nil {
		for _, e := range exports {
			shared[e.Dataset] = true
		}
	}
	for _, d := range sortedKeys(shared) {
		covered := false
		if _, ok := policies[d]; ok {
			covered = true
		}
		for p, rec := range policies {
			if rec && strings.HasPrefix(d, p+"/") {
				covered = true
			}
		}
		if covered {
			add("snapshots", d, true, "Snapshots of "+d+" are taken on a schedule")
		} else {
			add("snapshots", d, false, "No snapshot policy covers "+d+": a deleted or encrypted file cannot be brought back")
		}
	}

	var copies int
	_ = h.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM cloud_tasks WHERE enabled = 1 AND last_state = 'succeeded'`).Scan(&copies)
	if copies > 0 {
		add("cloud_copy", "", true, fmt.Sprintf("%d cloud tasks keep a copy off the NAS", copies))
	} else {
		add("cloud_copy", "", false, "No cloud task has copied data off the NAS yet")
	}

	var restore struct {
		At int64 `json:"at"`
	}
	if h.get(ctx, "restore.verified", &restore) && restore.At > 0 {
		add("restore", "", true, "A configuration backup was restored on "+time.Unix(restore.At, 0).UTC().Format(time.DateOnly))
	} else {
		add("restore", "", false, "No configuration backup has been restored yet: a backup never restored is not proven")
	}

	var admins, without int
	_ = h.DB.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(totp_secret IS NULL), 0) FROM users WHERE role = 'admin'`).Scan(&admins, &without)
	if without == 0 {
		add("second_factor", "", true, "Every administrator signs in with a second factor")
	} else {
		add("second_factor", "", false, fmt.Sprintf("%d of %d administrators sign in without a second factor", without, admins))
	}

	if u := h.upsConfig(ctx); u.Mode != "off" {
		add("ups", "", true, "A UPS shuts the host down cleanly on a power cut ("+u.Mode+")")
	} else {
		add("ups", "", false, "No UPS: a power cut stops the pools and the guests abruptly")
	}
	done := 0
	for _, it := range items {
		if it.Done {
			done++
		}
	}
	writeJSON(w, map[string]any{"items": items, "done": done, "total": len(items)})
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---- support bundle ----

// secretKey matches the field names whose values never go into a support bundle. An ntfy topic is a bearer
// secret by itself (anyone who knows it may read and post), and so is a Telegram chat with its bot.
var secretKey = regexp.MustCompile(`(?i)pass|secret|token|key|credential|totp|cookie|session|csrf|auth|topic|chat_id`)

// redact replaces the values of secret-looking fields anywhere in a JSON document, and keeps only the scheme and
// host of every URL value: the path and query of a webhook or ntfy address are often the secret.
func redact(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if secretKey.MatchString(k) {
				x[k] = "<redacted>"
			} else {
				x[k] = redact(e)
			}
		}
	case []any:
		for i, e := range x {
			x[i] = redact(e)
		}
	case string:
		return redactURL(x)
	}
	return v
}

// urlRe finds the URLs inside a string (a whole value, or one quoted in an error such as `Post "https://…": …`).
var urlRe = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s"'<>]+`)

// userInfoRe finds the user part of a URL up to its "@", spaces and quotes included: a password with a space or a
// quote would otherwise end the URL early and leave its tail in the text.
var userInfoRe = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/@\r\n]{0,256}@`)

// bareRe finds a host name followed by a path without a scheme ("ntfy.sh/topic"): the path may be the secret.
var bareRe = regexp.MustCompile(`(?i)(^|[\s"'(=,;])((?:[a-z0-9-]+\.)+[a-z]{2,63}(?::[0-9]{1,5})?)/[^\s"'<>]+`)

// redactURL shortens every URL with a path, query, fragment or user part inside a string to
// "scheme://host/<redacted>", drops every user part, and shortens "host.name/path" without a scheme to
// "host.name/<redacted>"; the rest of the string is kept.
func redactURL(s string) string {
	s = bareRe.ReplaceAllString(s, "$1$2/<redacted>")
	if !strings.Contains(s, "://") {
		return s
	}
	s = userInfoRe.ReplaceAllString(s, "$1<redacted>@")
	return urlRe.ReplaceAllStringFunc(s, func(m string) string {
		u, err := url.Parse(m)
		if err != nil {
			return "<redacted-url>"
		}
		if u.Host == "" || ((u.Path == "" || u.Path == "/") && u.RawQuery == "" && u.User == nil && u.Fragment == "") {
			if u.User != nil {
				return "<redacted-url>"
			}
			return m
		}
		return u.Scheme + "://" + u.Host + "/<redacted>"
	})
}

func (h handlers) supportBundle(w http.ResponseWriter, r *http.Request) {
	if !h.Fresh(w, r) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	now := h.Now().UTC()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	file := func(name string, data []byte) {
		_ = tw.WriteHeader(&tar.Header{Name: "ananas-support/" + name, Mode: 0o600, Size: int64(len(data)), ModTime: now})
		_, _ = tw.Write(data)
	}
	jsonFile := func(name string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			return
		}
		var doc any
		if json.Unmarshal(raw, &doc) != nil {
			return
		}
		out, _ := json.MarshalIndent(redact(doc), "", "  ")
		file(name, out)
	}

	versions := map[string]any{"ananas_api": h.Version, "created": now}
	if h.Agent != nil {
		if v, err := h.Agent.Version(ctx); err == nil {
			versions["agent"] = v
		} else {
			versions["agent_error"] = err.Error()
		}
	}
	jsonFile("versions.json", versions)
	if h.Check != nil {
		var out bytes.Buffer
		h.Check(ctx, &out)
		file("check.txt", []byte(redactURL(out.String())))
	}
	if h.Events != nil {
		if evs, err := h.Events.List(ctx, 500, 0); err == nil {
			jsonFile("events.json", evs)
		}
	}
	jsonFile("jobs.json", h.query(ctx, `SELECT id, kind, state, title, progress, message, error, created_by, created_at, started_at, finished_at
		FROM jobs ORDER BY created_at DESC LIMIT 200`))
	jsonFile("module-settings.json", h.query(ctx, `SELECT module, enabled, settings FROM module_settings ORDER BY module`))
	jsonFile("notification-rules.json", h.query(ctx, `SELECT id, pattern, min_severity, channels, enabled, rate_minutes FROM notify_rules ORDER BY id`))
	jsonFile("notification-channels.json", h.query(ctx, `SELECT id, type, label, enabled, config, last_sent, last_error FROM notify_channels ORDER BY id`))
	jsonFile("system-state.json", h.query(ctx, `SELECT key AS name, value FROM system_kv ORDER BY key`))
	models := map[string]any{"ups": h.upsConfig(ctx)}
	if smb, nfs, err := nas.Models(ctx, h.DB); err == nil {
		models["smb"], models["nfs"] = smb, nfs
	}
	var sd spindown
	h.get(ctx, "spindown", &sd)
	models["spindown"] = sd
	jsonFile("models.json", models)
	if h.Agent != nil {
		for _, op := range []string{"sys.info", "zfs.pool.status", "sys.services.status"} {
			if raw, err := h.Agent.Call(ctx, h.User(r).Username, op, nil); err == nil {
				var v any
				_ = json.Unmarshal(raw, &v)
				jsonFile("host/"+op+".json", v)
			}
		}
		for _, src := range []string{"audit", "ananas-agent", "smbd", "nfs-server", "zfs-zed", "nut-monitor", "kernel"} {
			raw, err := h.Agent.Call(ctx, h.User(r).Username, "sys.logs.read", map[string]any{"source": src, "lines": 1000})
			if err != nil {
				continue
			}
			var v any
			_ = json.Unmarshal(raw, &v)
			jsonFile("logs/"+src+".json", v)
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	if h.Events != nil {
		_ = h.Events.Add(r.Context(), eventlog.Info, "system.support_bundle", h.User(r).Username, eventlog.Object{}, "Support bundle downloaded", nil)
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="ananas-support-`+now.Format("20060102T150405Z")+`.tar.gz"`)
	w.WriteHeader(200)
	_, _ = w.Write(buf.Bytes())
}

// query returns the rows of a read as objects; JSON text columns stay JSON.
func (s *Service) query(ctx context.Context, q string) []map[string]any {
	out := []map[string]any{}
	rows, err := s.DB.QueryContext(ctx, q)
	if err != nil {
		return out
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if rows.Scan(ptrs...) != nil {
			continue
		}
		m := map[string]any{}
		for i, c := range cols {
			v := vals[i]
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			if str, ok := v.(string); ok && json.Valid([]byte(str)) && (strings.HasPrefix(str, "{") || strings.HasPrefix(str, "[")) {
				v = json.RawMessage(str)
			}
			m[c] = v
		}
		out = append(out, m)
	}
	return out
}
