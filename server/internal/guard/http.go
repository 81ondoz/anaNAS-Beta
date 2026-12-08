// SPDX-License-Identifier: AGPL-3.0-only

package guard

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/module"
	"github.com/81ondoz/ananas/server/internal/nas"
)

// ---- the host's state, in the shape of the API ----

type hold struct {
	Snapshot string `json:"snapshot"`
	Fresh    bool   `json:"fresh"`
}

type incident struct {
	ID              string     `json:"id"`
	Opened          time.Time  `json:"opened"`
	Account         string     `json:"account"`
	Address         string     `json:"address"`
	Share           string     `json:"share"`
	Reason          string     `json:"reason"`
	Detail          string     `json:"detail"`
	FirstSuspicious time.Time  `json:"first_suspicious"`
	Files           []string   `json:"files"`
	Holds           []hold     `json:"holds"`
	Errors          []string   `json:"errors"`
	Active          bool       `json:"active"`
	Released        *time.Time `json:"released"`
	InterfaceUser   *string    `json:"interface_user"`
	Names           []string   `json:"names,omitempty"`
	ReadOnly        []string   `json:"read_only,omitempty"`
}

type canaries struct {
	Share string   `json:"share"`
	OK    bool     `json:"ok"`
	Bad   []string `json:"bad"`
}

type hostState struct {
	Enabled     bool       `json:"enabled"`
	CloudPaused bool       `json:"cloud_paused"`
	Incidents   []incident `json:"incidents"`
	Canaries    []canaries `json:"canaries"`
	Audit       struct {
		LastLine string `json:"last_line,omitempty"`
		Error    string `json:"error,omitempty"`
	} `json:"audit"`
	Worm struct {
		LastSweep string   `json:"last_sweep,omitempty"`
		Locked    int      `json:"locked"`
		Errors    []string `json:"errors"`
	} `json:"worm"`
}

// hostStatus reads guard.status; the fields the API does not show (the host's rules, smb_was_enabled) are dropped.
func (s *Service) hostStatus(ctx context.Context, user string) (*hostState, error) {
	raw, err := s.call(ctx, user, "guard.status", nil)
	if err != nil {
		return nil, err
	}
	st := &hostState{}
	if err := json.Unmarshal(raw, st); err != nil {
		return nil, err
	}
	if st.Incidents == nil {
		st.Incidents = []incident{}
	}
	if st.Canaries == nil {
		st.Canaries = []canaries{}
	}
	if st.Worm.Errors == nil {
		st.Worm.Errors = []string{}
	}
	for i := range st.Incidents {
		in := &st.Incidents[i]
		for _, l := range []*[]string{&in.Files, &in.Errors} {
			if *l == nil {
				*l = []string{}
			}
		}
		if in.Holds == nil {
			in.Holds = []hold{}
		}
	}
	return st, nil
}

type dataset struct {
	Name      string   `json:"name"`
	Shares    []string `json:"shares"`
	LockUntil *string  `json:"lock_until"`
	Root      bool     `json:"root"`
}

type share struct {
	Name        string `json:"name"`
	Dataset     string `json:"dataset"`
	TimeMachine bool   `json:"time_machine"`
}

type state struct {
	Rules     Rules      `json:"rules"`
	Applied   Applied    `json:"applied"`
	Host      *hostState `json:"host"`
	HostError string     `json:"host_error"`
	Datasets  []dataset  `json:"datasets"`
	Shares    []share    `json:"shares"`
}

func (h handlers) agentOK(w http.ResponseWriter) bool {
	if h.Agent == nil {
		module.WriteError(w, 503, "agent_unavailable", "The host agent is not configured")
		return false
	}
	return true
}

func (h handlers) collect(r *http.Request) (*state, error) {
	ctx := r.Context()
	rules, err := loadRules(ctx, h.DB)
	if err != nil {
		return nil, err
	}
	st := &state{Rules: rules, Datasets: []dataset{}, Shares: []share{}}
	if _, err := kvGet(ctx, h.DB, appliedKey, &st.Applied); err != nil {
		return nil, err
	}
	shares, err := nas.Shares(ctx, h.DB)
	if err != nil {
		return nil, err
	}
	byDataset := map[string][]string{}
	for _, sh := range shares {
		st.Shares = append(st.Shares, share{Name: sh.Name, Dataset: sh.Dataset, TimeMachine: sh.TimeMachine})
		byDataset[sh.Dataset] = append(byDataset[sh.Dataset], sh.Name)
	}
	user := h.User(r).Username
	host, err := h.hostStatus(ctx, user)
	if err != nil {
		st.HostError = err.Error()
		return st, nil
	}
	if h.Auth != nil {
		if blocked, err := h.Auth.BlockedBy(ctx); err == nil {
			for i := range host.Incidents {
				if u, ok := blocked[host.Incidents[i].ID]; ok {
					host.Incidents[i].InterfaceUser = &u
				}
			}
		}
	}
	st.Host = host
	raw, err := h.call(ctx, user, "zfs.dataset.list", map[string]any{})
	if err != nil {
		st.HostError = err.Error()
		return st, nil
	}
	var list struct {
		Datasets []struct {
			Name      string  `json:"name"`
			Type      string  `json:"type"`
			LockUntil *string `json:"lock_until"`
		} `json:"datasets"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, d := range list.Datasets {
		names[d.Name] = true
	}
	for _, d := range list.Datasets {
		if d.Type != "filesystem" {
			continue
		}
		parent := d.Name[:max(strings.LastIndex(d.Name, "/"), 0)]
		ds := dataset{Name: d.Name, Shares: byDataset[d.Name], LockUntil: d.LockUntil,
			Root: !strings.Contains(d.Name, "/") || !names[parent]}
		if ds.Shares == nil {
			ds.Shares = []string{}
		}
		st.Datasets = append(st.Datasets, ds)
	}
	return st, nil
}

func (h handlers) state(w http.ResponseWriter, r *http.Request) {
	st, err := h.collect(r)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	module.WriteJSON(w, 200, st)
}

func (h handlers) putRules(w http.ResponseWriter, r *http.Request) {
	var in Rules
	if !module.Decode(w, r, &in) || !h.Fresh(w, r) {
		return
	}
	// The rules are saved even when the host does not take them: the state says why (applied.error).
	_, err := h.SaveRules(r.Context(), h.User(r).Username, in)
	var inv errInvalid
	switch {
	case errors.As(err, &inv):
		module.WriteError(w, 400, "invalid_params", inv.Error())
		return
	case err != nil:
		h.Upstream(w, r, err)
		return
	}
	h.state(w, r)
}

func (h handlers) apply(w http.ResponseWriter, r *http.Request) {
	if !h.agentOK(w) {
		return
	}
	_ = h.Apply(r.Context(), h.User(r).Username)
	var a Applied
	if _, err := kvGet(r.Context(), h.DB, appliedKey, &a); err != nil {
		h.Upstream(w, r, err)
		return
	}
	module.WriteJSON(w, 200, a)
}

func (h handlers) events(w http.ResponseWriter, r *http.Request) {
	if !h.agentOK(w) {
		return
	}
	after, limit := int64(0), 200
	if v := r.URL.Query().Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			module.WriteError(w, 400, "invalid_params", "after is a sequence number")
			return
		}
		after = n
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1000 {
			module.WriteError(w, 400, "invalid_params", "limit is 1 to 1000")
			return
		}
		limit = n
	}
	raw, err := h.call(r.Context(), h.User(r).Username, "guard.events", map[string]any{"after": after, "limit": limit})
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	var res hostEvents
	if err := json.Unmarshal(raw, &res); err != nil {
		h.Upstream(w, r, err)
		return
	}
	if res.Events == nil {
		res.Events = []hostEvent{}
	}
	module.WriteJSON(w, 200, map[string]any{"events": res.Events})
}

var incidentRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,40}$`)

func (h handlers) release(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var in struct {
		ConfirmAccount string `json:"confirm_account"`
		EnableAccount  bool   `json:"enable_account"`
		ReleaseHolds   bool   `json:"release_holds"`
	}
	if !incidentRe.MatchString(id) {
		module.WriteError(w, 400, "invalid_params", "Invalid incident id")
		return
	}
	if !module.Decode(w, r, &in) || !h.agentOK(w) || !h.Fresh(w, r) {
		return
	}
	user := h.User(r).Username
	raw, err := h.call(r.Context(), user, "guard.release", map[string]any{"incident": id, "confirm_account": in.ConfirmAccount,
		"enable_account": in.EnableAccount, "release_holds": in.ReleaseHolds})
	if err != nil {
		if strings.Contains(err.Error(), "confirm_account must be") {
			module.WriteError(w, 400, "confirm_mismatch", "confirm_account is not the blocked account")
			return
		}
		h.Upstream(w, r, err)
		return
	}
	var res struct {
		Incident       string   `json:"incident"`
		AccountEnabled bool     `json:"account_enabled"`
		HoldsReleased  []string `json:"holds_released"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		h.Upstream(w, r, err)
		return
	}
	out := map[string]any{"incident": id, "account_enabled": res.AccountEnabled, "interface_user_enabled": false,
		"holds_released": res.HoldsReleased}
	if res.HoldsReleased == nil {
		out["holds_released"] = []string{}
	}
	if in.EnableAccount && h.Auth != nil {
		names, err := h.Auth.Unblock(r.Context(), id)
		if err != nil {
			h.Upstream(w, r, err)
			return
		}
		for _, n := range names {
			out["interface_user_enabled"] = true
			h.event(r.Context(), eventlog.Info, EvUserEnabled, user, eventlog.Object{Type: "guard_incident", ID: id},
				"The interface user "+n+" was enabled again by the release of incident "+id,
				map[string]any{"incident": id, "account": n})
		}
	}
	// Mirror the host's events now rather than at the next poll.
	_ = h.Poll(context.WithoutCancel(r.Context()), true)
	module.WriteJSON(w, 200, out)
}

func (h handlers) lock(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Dataset string `json:"dataset"`
		Until   string `json:"until"`
	}
	if !module.Decode(w, r, &in) || !h.agentOK(w) || !h.Fresh(w, r) {
		return
	}
	user := h.User(r).Username
	raw, err := h.call(r.Context(), user, "zfs.dataset.lock", map[string]any{"dataset": in.Dataset, "until": in.Until})
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	var res struct {
		Dataset   string `json:"dataset"`
		LockUntil string `json:"lock_until"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		h.Upstream(w, r, err)
		return
	}
	h.event(r.Context(), eventlog.Info, EvLock, user, eventlog.Object{Type: "dataset", ID: res.Dataset},
		"The dataset "+res.Dataset+" is locked until "+res.LockUntil, map[string]any{"dataset": res.Dataset, "lock_until": res.LockUntil})
	module.WriteJSON(w, 200, res)
}

// ---- the guided restore ----

var snapshotRe = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_.:-]*(?:/[A-Za-z0-9][A-Za-z0-9_.:-]*)*)@([A-Za-z0-9][A-Za-z0-9_.:-]{0,99})$`)

func (h handlers) shareOf(r *http.Request, dataset string) (*string, error) {
	var name string
	err := h.DB.QueryRowContext(r.Context(), `SELECT name FROM shares WHERE dataset = ? ORDER BY name LIMIT 1`, dataset).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &name, nil
}

func (h handlers) changes(w http.ResponseWriter, r *http.Request) {
	snap := r.URL.Query().Get("snapshot")
	m := snapshotRe.FindStringSubmatch(snap)
	if m == nil {
		module.WriteError(w, 400, "invalid_params", "snapshot is dataset@name")
		return
	}
	if !h.agentOK(w) {
		return
	}
	raw, err := h.call(r.Context(), h.User(r).Username, "zfs.snapshot.diff", map[string]any{"snapshot": snap})
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	var res struct {
		Snapshot  string            `json:"snapshot"`
		Dataset   string            `json:"dataset"`
		Changes   []json.RawMessage `json:"changes"`
		Truncated bool              `json:"truncated"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		h.Upstream(w, r, err)
		return
	}
	sh, err := h.shareOf(r, m[1])
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if res.Changes == nil {
		res.Changes = []json.RawMessage{}
	}
	module.WriteJSON(w, 200, map[string]any{"snapshot": snap, "dataset": m[1], "share": sh, "changes": res.Changes,
		"truncated": res.Truncated})
}

func (h handlers) restore(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Snapshot string   `json:"snapshot"`
		Paths    []string `json:"paths"`
	}
	if !module.Decode(w, r, &in) || !h.agentOK(w) {
		return
	}
	m := snapshotRe.FindStringSubmatch(in.Snapshot)
	if m == nil || len(in.Paths) == 0 || len(in.Paths) > 1000 {
		module.WriteError(w, 400, "invalid_params", "snapshot is dataset@name and paths holds 1 to 1000 paths")
		return
	}
	if !h.Fresh(w, r) {
		return
	}
	u := h.User(r)
	var linked bool
	if err := h.DB.QueryRowContext(r.Context(), `SELECT nas_uid IS NOT NULL FROM users WHERE id = ?`, u.ID).Scan(&linked); err != nil {
		h.Upstream(w, r, err)
		return
	}
	if !linked {
		module.WriteError(w, 403, "no_nas_account", "The restore runs as your NAS account: link one to your user first")
		return
	}
	sh, err := h.shareOf(r, m[1])
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if sh == nil {
		module.WriteError(w, 404, "not_found", "No share is served from "+m[1])
		return
	}
	raw, err := h.call(r.Context(), u.Username, "fs.restore", map[string]any{"account": u.Username, "dataset": m[1],
		"snapshot": m[2], "paths": in.Paths})
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	var started struct {
		JobID string `json:"job_id"`
	}
	_ = json.Unmarshal(raw, &started)
	if h.Jobs == nil {
		module.WriteError(w, 503, "unavailable", "The job manager is not running")
		return
	}
	job, err := h.Jobs.Track(context.WithoutCancel(r.Context()), "guard.restore", "Restore in "+*sh, u.Username,
		map[string]any{"share": *sh, "snapshot": in.Snapshot, "paths": len(in.Paths)}, started.JobID)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	h.event(r.Context(), eventlog.Info, EvRestore, u.Username, eventlog.Object{Type: "share", ID: *sh},
		"Restore from "+in.Snapshot+" started", map[string]any{"share": *sh, "snapshot": in.Snapshot})
	module.WriteJSON(w, 202, job)
}
