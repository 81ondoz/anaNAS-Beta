// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/nas"
)

// The fresh installation of the disk wipe, the adoption of a host by a new database (invariant
// 11,) and the state of the setup assistant.

const assistantKey = "setup_assistant_dismissed"

type agentDisk struct {
	ID          string  `json:"id"`
	Serial      *string `json:"serial"`
	Free        bool    `json:"free"`
	WipeBlocker *string `json:"wipe_blocker"`
}

func (s *server) agentDisks(w http.ResponseWriter, r *http.Request) ([]agentDisk, bool) {
	raw, ok := s.agent(w, r, "zfs.disk.list", map[string]any{})
	if !ok {
		return nil, false
	}
	var res struct {
		Disks []agentDisk `json:"disks"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		s.internal(w, r, err)
		return nil, false
	}
	return res.Disks, true
}

// diskWipe clears a whole disk after the user typed its serial (its id when it has none). The agent checks the
// guards and the serial again; this answer names the blocker before anything is sent.
func (s *server) diskWipe(w http.ResponseWriter, r *http.Request) {
	if !s.needAgent(w) || !s.fresh(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	var in struct {
		Confirm string `json:"confirm"`
	}
	if !decode(w, r, &in) {
		return
	}
	disks, ok := s.agentDisks(w, r)
	if !ok {
		return
	}
	var d *agentDisk
	for i := range disks {
		if disks[i].ID == id {
			d = &disks[i]
		}
	}
	if d == nil {
		writeError(w, 404, "not_found", "No such disk")
		return
	}
	want := d.ID
	if d.Serial != nil {
		want = *d.Serial
	}
	switch {
	case in.Confirm != want:
		writeError(w, 409, "confirm_mismatch", "Type the serial number of the disk exactly as shown")
		return
	case d.WipeBlocker != nil:
		writeError(w, 409, "disk_in_use", "The disk cannot be wiped: "+*d.WipeBlocker)
		return
	}
	s.change(w, r, "zfs.disk.wipe", map[string]string{"id": id, "confirm": in.Confirm}, 200,
		eventlog.Warning, "storage.disk.wiped", obj("disk", id), "Disk "+id+" wiped")
}

type adoption struct {
	Needed  bool          `json:"needed"`
	Adopted bool          `json:"adopted"`
	Host    nas.HostState `json:"host"`
}

func (s *server) adoptionState(w http.ResponseWriter, r *http.Request) (adoption, bool) {
	adopted, err := nas.Adopted(r.Context(), s.DB)
	if err != nil {
		s.internal(w, r, err)
		return adoption{}, false
	}
	h, err := nas.ReadHost(r.Context(), s.caller(r))
	if err != nil {
		s.upstreamError(w, r, err)
		return adoption{}, false
	}
	return adoption{Needed: !adopted && !h.Empty(), Adopted: adopted, Host: h}, true
}

func (s *server) adoptionGet(w http.ResponseWriter, r *http.Request) {
	if !s.needAgent(w) {
		return
	}
	if a, ok := s.adoptionState(w, r); ok {
		writeJSON(w, 200, a)
	}
}

func (s *server) adoptionPost(w http.ResponseWriter, r *http.Request) {
	if !s.needAgent(w) || !s.fresh(w, r) {
		return
	}
	var in struct {
		Confirm string `json:"confirm"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Confirm != "adopt" {
		invalid(w, `confirm must be the word "adopt"`)
		return
	}
	a, ok := s.adoptionState(w, r)
	if !ok {
		return
	}
	if err := nas.Adopt(r.Context(), s.DB, a.Host); err != nil {
		s.internal(w, r, err)
		return
	}
	s.event(r, eventlog.Warning, "system.host_adopted", actor(r), eventlog.Object{},
		"Host adopted by a new database: its shares and exports are replaced at the next apply, its accounts stay")
	a.Needed, a.Adopted = false, true
	writeJSON(w, 200, a)
}

// requireAdopted guards every Samba, NFS and account write (invariant 11): a database that never applied refuses
// them over a host with anaNAS state, and adopts an empty host by itself.
func (s *server) requireAdopted(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Agent == nil {
			next.ServeHTTP(w, r) // the handler answers agent_not_configured
			return
		}
		h, err := nas.RequireAdopted(r.Context(), s.DB, s.caller(r))
		switch {
		case errors.Is(err, nas.ErrAdoptionRequired):
			writeError(w, 409, "adoption_required", "This database is new and the host already has anaNAS shares, exports or accounts ("+
				summary(h)+"): restore the configuration backup, or adopt the host in System first")
			return
		case err != nil:
			s.upstreamError(w, r, err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func summary(h nas.HostState) string {
	var parts []string
	for _, p := range []struct {
		what string
		list []string
	}{{"shares", h.Shares}, {"exports", h.Exports}, {"users", h.Users}, {"groups", h.Groups}} {
		if len(p.list) > 0 {
			parts = append(parts, p.what+" "+strings.Join(p.list, ", "))
		}
	}
	return strings.Join(parts, "; ")
}

type assistantState struct {
	Dismissed bool `json:"dismissed"`
	Steps     struct {
		Pool       bool `json:"pool"`
		Share      bool `json:"share"`
		User       bool `json:"user"`
		Protection bool `json:"protection"`
	} `json:"steps"`
	Roots  []string `json:"roots"`
	System struct {
		RootFS      string  `json:"root_fs"`
		RootDataset *string `json:"root_dataset"`
	} `json:"system"`
	Disks struct {
		Free     int `json:"free"`
		Wipeable int `json:"wipeable"`
	} `json:"disks"`
	Refusal        *string `json:"refusal"`
	AdoptionNeeded bool    `json:"adoption_needed"`
}

func (s *server) assistantGet(w http.ResponseWriter, r *http.Request) {
	if !s.needAgent(w) {
		return
	}
	var st assistantState
	ctx := r.Context()
	var v string
	_ = s.DB.QueryRowContext(ctx, `SELECT value FROM system_kv WHERE key = ?`, assistantKey).Scan(&v)
	st.Dismissed = v == "1"
	raw, ok := s.agent(w, r, "sys.info", map[string]any{})
	if !ok {
		return
	}
	var info struct {
		NASRoots []string `json:"nas_roots"`
		System   struct {
			RootFS      string  `json:"root_fs"`
			RootDataset *string `json:"root_dataset"`
		} `json:"system"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		s.internal(w, r, err)
		return
	}
	st.Roots = info.NASRoots
	if st.Roots == nil {
		st.Roots = []string{}
	}
	st.System.RootFS, st.System.RootDataset = info.System.RootFS, info.System.RootDataset
	if st.System.RootFS == "" {
		st.System.RootFS = "other" // an agent before contract 1.11
	}
	disks, ok := s.agentDisks(w, r)
	if !ok {
		return
	}
	for _, d := range disks {
		switch {
		case d.Free:
			st.Disks.Free++
		case d.WipeBlocker == nil:
			st.Disks.Wipeable++
		}
	}
	st.Steps.Pool = len(st.Roots) > 0
	if !st.Steps.Pool && st.Disks.Free == 0 && st.Disks.Wipeable == 0 {
		refusal := "no_storage"
		st.Refusal = &refusal
	}
	count := func(q string) bool {
		var n int
		_ = s.DB.QueryRowContext(ctx, q).Scan(&n)
		return n > 0
	}
	st.Steps.Share = count(`SELECT COUNT(*) FROM shares`)
	st.Steps.User = count(`SELECT COUNT(*) FROM users WHERE nas_uid IS NOT NULL AND role = 'user'`)
	st.Steps.Protection = count(`SELECT COUNT(*) FROM snapshot_policies`) &&
		count(`SELECT COUNT(*) FROM config_backup WHERE id = 1 AND length(passphrase) > 0`)
	a, ok := s.adoptionState(w, r)
	if !ok {
		return
	}
	st.AdoptionNeeded = a.Needed
	writeJSON(w, 200, st)
}

func (s *server) assistantPut(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Dismissed *bool `json:"dismissed"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Dismissed == nil {
		invalid(w, "dismissed is required")
		return
	}
	v := "0"
	if *in.Dismissed {
		v = "1"
	}
	if _, err := s.DB.ExecContext(r.Context(), `INSERT INTO system_kv (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, assistantKey, v); err != nil {
		s.internal(w, r, err)
		return
	}
	s.assistantGet(w, r)
}
