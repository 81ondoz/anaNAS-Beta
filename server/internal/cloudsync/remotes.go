// SPDX-License-Identifier: AGPL-3.0-only

package cloudsync

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
)

// Remote is an account as the interface sees it: the row of the database and what the host says of it.
type Remote struct {
	ID               string  `json:"id"`
	Type             string  `json:"type"`
	Label            string  `json:"label"`
	Recovery         bool    `json:"recovery"`
	State            string  `json:"state"` // ready, pending_code, missing (the host lost it)
	Service          string  `json:"service,omitempty"`
	AuthenticatedAt  *string `json:"authenticated_at,omitempty"`
	SessionExpiresAt *string `json:"session_expires_at,omitempty"`
}

type hostRemote struct {
	Remote           string  `json:"remote"`
	Type             string  `json:"type"`
	Service          string  `json:"service"`
	State            string  `json:"state"`
	AuthenticatedAt  *string `json:"authenticated_at"`
	SessionExpiresAt *string `json:"session_expires_at"`
	Question         string  `json:"question"`
}

func (h handlers) remotes(w http.ResponseWriter, r *http.Request) ([]Remote, bool) {
	raw, ok := h.call(w, r, "cloud.remote.list", map[string]any{})
	if !ok {
		return nil, false
	}
	var host struct{ Remotes []hostRemote }
	_ = json.Unmarshal(raw, &host)
	byID := map[string]hostRemote{}
	for _, hr := range host.Remotes {
		byID[hr.Remote] = hr
	}
	rows, err := h.DB.QueryContext(r.Context(), `SELECT id, type, label, recovery FROM cloud_remotes ORDER BY label`)
	if err != nil {
		h.Upstream(w, r, err)
		return nil, false
	}
	defer rows.Close()
	out := []Remote{}
	for rows.Next() {
		var rm Remote
		if err := rows.Scan(&rm.ID, &rm.Type, &rm.Label, &rm.Recovery); err != nil {
			h.Upstream(w, r, err)
			return nil, false
		}
		rm.State = "missing"
		if hr, ok := byID[rm.ID]; ok {
			rm.State, rm.Service, rm.AuthenticatedAt, rm.SessionExpiresAt = hr.State, hr.Service, hr.AuthenticatedAt, hr.SessionExpiresAt
		}
		out = append(out, rm)
	}
	return out, true
}

func (h handlers) remoteList(w http.ResponseWriter, r *http.Request) {
	if list, ok := h.remotes(w, r); ok {
		writeJSON(w, 200, map[string]any{"remotes": list})
	}
}

func (h handlers) oauthStart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !idRe.MatchString(in.ID) {
		writeError(w, 400, "invalid_params", "Invalid account id")
		return
	}
	if raw, ok := h.call(w, r, "cloud.oauth.start", map[string]any{"remote": in.ID, "type": in.Type}); ok {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(raw)
	}
}

// credentials are the sign-in fields of an account; they go to the host and are never stored here.
type credentials struct {
	RedirectURL string `json:"redirect_url,omitempty"`
	AppleID     string `json:"apple_id,omitempty"`
	Password    string `json:"password,omitempty"`
	Service     string `json:"service,omitempty"`
	URL         string `json:"url,omitempty"`
	User        string `json:"user,omitempty"`
	Vendor      string `json:"vendor,omitempty"`
}

func (c credentials) params(id, typ string, replace bool) map[string]any {
	p := map[string]any{"remote": id, "type": typ, "replace": replace}
	for k, v := range map[string]string{"redirect_url": c.RedirectURL, "apple_id": c.AppleID, "password": c.Password,
		"service": c.Service, "url": c.URL, "user": c.User, "vendor": c.Vendor} {
		if v != "" {
			p[k] = v
		}
	}
	return p
}

type hostAnswer struct {
	State    string `json:"state"`
	Question string `json:"question"`
}

func (h handlers) remoteCreate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Label    string `json:"label"`
		Recovery bool   `json:"recovery"`
		credentials
	}
	if !decode(w, r, &in) {
		return
	}
	if !idRe.MatchString(in.ID) || !labelRe.MatchString(in.Label) {
		writeError(w, 400, "invalid_params", "Invalid account id or name")
		return
	}
	var n int
	_ = h.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM cloud_remotes WHERE id = ?`, in.ID).Scan(&n)
	if n > 0 {
		writeError(w, 409, "already_exists", "An account with this id exists already")
		return
	}
	raw, ok := h.call(w, r, "cloud.remote.create", in.credentials.params(in.ID, in.Type, false))
	if !ok {
		return
	}
	var ans hostAnswer
	_ = json.Unmarshal(raw, &ans)
	if _, err := h.DB.ExecContext(r.Context(), `INSERT INTO cloud_remotes (id, type, label, recovery, created_at) VALUES (?, ?, ?, ?, ?)`,
		in.ID, in.Type, in.Label, in.Recovery, h.Now().UnixMilli()); err != nil {
		h.Upstream(w, r, err)
		return
	}
	h.event(r.Context(), "info", "cloudsync.remote.created", h.User(r).Username, obj("cloud_remote", in.ID), "Cloud account "+in.Label+" added", nil)
	writeJSON(w, 201, map[string]any{"id": in.ID, "state": ans.State, "question": ans.Question})
}

func (h handlers) remoteReauth(w http.ResponseWriter, r *http.Request) {
	id, ok := h.id(w, r)
	if !ok {
		return
	}
	var in credentials
	if !decode(w, r, &in) {
		return
	}
	var typ string
	if err := h.DB.QueryRowContext(r.Context(), `SELECT type FROM cloud_remotes WHERE id = ?`, id).Scan(&typ); err != nil {
		writeError(w, 404, "not_found", "No such cloud account")
		return
	}
	raw, ok := h.call(w, r, "cloud.remote.create", in.params(id, typ, true))
	if !ok {
		return
	}
	var ans hostAnswer
	_ = json.Unmarshal(raw, &ans)
	_, _ = h.DB.ExecContext(r.Context(), `UPDATE cloud_remotes SET warned_at = 0 WHERE id = ?`, id)
	writeJSON(w, 200, map[string]any{"id": id, "state": ans.State, "question": ans.Question})
}

func (h handlers) remoteCode(w http.ResponseWriter, r *http.Request) {
	id, ok := h.id(w, r)
	if !ok {
		return
	}
	var in struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &in) {
		return
	}
	raw, ok := h.call(w, r, "cloud.remote.verify", map[string]any{"remote": id, "code": in.Code})
	if !ok {
		return
	}
	var ans hostAnswer
	_ = json.Unmarshal(raw, &ans)
	_, _ = h.DB.ExecContext(r.Context(), `UPDATE cloud_remotes SET warned_at = 0 WHERE id = ?`, id)
	writeJSON(w, 200, map[string]any{"id": id, "state": ans.State, "question": ans.Question})
}

func (h handlers) remoteTest(w http.ResponseWriter, r *http.Request) {
	id, ok := h.id(w, r)
	if !ok {
		return
	}
	if raw, ok := h.call(w, r, "cloud.remote.test", map[string]any{"remote": id}); ok {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(raw)
	}
}

func (h handlers) remotePatch(w http.ResponseWriter, r *http.Request) {
	id, ok := h.id(w, r)
	if !ok {
		return
	}
	var in struct {
		Label    *string `json:"label"`
		Recovery *bool   `json:"recovery"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Label != nil && !labelRe.MatchString(*in.Label) {
		writeError(w, 400, "invalid_params", "Invalid name")
		return
	}
	res, err := h.DB.ExecContext(r.Context(), `UPDATE cloud_remotes SET label = COALESCE(?, label), recovery = COALESCE(?, recovery) WHERE id = ?`,
		in.Label, in.Recovery, id)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeError(w, 404, "not_found", "No such cloud account")
		return
	}
	h.remoteList(w, r)
}

func (h handlers) remoteDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := h.id(w, r)
	if !ok {
		return
	}
	if !h.Fresh(w, r) {
		return
	}
	var tasks int
	_ = h.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM cloud_tasks WHERE remote = ?`, id).Scan(&tasks)
	if tasks > 0 {
		writeError(w, 409, "busy", "Delete the tasks that use this account first")
		return
	}
	var label string
	if err := h.DB.QueryRowContext(r.Context(), `SELECT label FROM cloud_remotes WHERE id = ?`, id).Scan(&label); errors.Is(err, sql.ErrNoRows) {
		writeError(w, 404, "not_found", "No such cloud account")
		return
	}
	if h.Agent == nil {
		writeError(w, 503, "agent_unavailable", "The host agent is not configured")
		return
	}
	if _, err := h.Agent.Call(r.Context(), h.User(r).Username, "cloud.remote.delete", map[string]any{"remote": id}); err != nil && agentCode(err) != "not_found" {
		h.Upstream(w, r, err)
		return
	}
	_, _ = h.DB.ExecContext(r.Context(), `DELETE FROM cloud_remotes WHERE id = ?`, id)
	h.event(r.Context(), "warning", "cloudsync.remote.deleted", h.User(r).Username, obj("cloud_remote", id), "Cloud account "+label+" removed", nil)
	w.WriteHeader(204)
}
