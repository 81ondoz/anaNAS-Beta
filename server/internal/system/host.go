// SPDX-License-Identifier: AGPL-3.0-only

package system

import (
	"context"
	"database/sql"
	"net/http"
	"regexp"
	"slices"

	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/module"
)

func writeJSON(w http.ResponseWriter, v any) { module.WriteJSON(w, 200, v) }

// ---- UPS ----

const upsSecret = "ups-netclient"

// UPS is the stored NUT setting; the netclient password is sealed apart.
type UPS struct {
	Mode       string `json:"mode"` // off, standalone, netclient
	Driver     string `json:"driver,omitempty"`
	LowBattery int    `json:"low_battery,omitempty"`
	Host       string `json:"host,omitempty"`
	UPS        string `json:"ups,omitempty"`
	User       string `json:"user,omitempty"`
}

var (
	nutNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,31}$`)
	nutHostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$|^\[[0-9A-Fa-f:.]+\]$`)
	drivers   = []string{"usbhid-ups", "nutdrv_qx", "blazer_usb", "dummy-ups"}
)

func (s *Service) upsConfig(ctx context.Context) UPS {
	u := UPS{Mode: "off"}
	s.get(ctx, "ups", &u)
	return u
}

// upsParams returns the sys.nut.apply parameters of the stored setting; false when none was ever saved.
func (s *Service) upsParams(ctx context.Context) (map[string]any, bool) {
	var u UPS
	if !s.get(ctx, "ups", &u) {
		return nil, false
	}
	p := map[string]any{"mode": u.Mode}
	switch u.Mode {
	case "standalone":
		p["driver"], p["low_battery"] = u.Driver, u.LowBattery
	case "netclient":
		p["host"], p["ups"], p["user"] = u.Host, u.UPS, u.User
		var sealed []byte
		_ = s.DB.QueryRowContext(ctx, `SELECT secret FROM system_kv WHERE key = 'ups'`).Scan(&sealed)
		if s.Box != nil && len(sealed) > 0 {
			if plain, err := s.Box.Open(sealed, upsSecret); err == nil {
				p["password"] = string(plain)
			}
		}
	}
	return p, true
}

func (h handlers) upsGet(w http.ResponseWriter, r *http.Request) {
	var sealed []byte
	_ = h.DB.QueryRowContext(r.Context(), `SELECT secret FROM system_kv WHERE key = 'ups'`).Scan(&sealed)
	u := h.upsConfig(r.Context())
	writeJSON(w, map[string]any{"mode": u.Mode, "driver": u.Driver, "low_battery": u.LowBattery, "host": u.Host, "ups": u.UPS,
		"user": u.User, "has_password": len(sealed) > 0})
}

func (h handlers) upsPut(w http.ResponseWriter, r *http.Request) {
	var in struct {
		UPS
		Password *string `json:"password"` // absent keeps the stored one
	}
	if !module.Decode(w, r, &in) || !h.agentOK(w) {
		return
	}
	u := UPS{Mode: in.Mode}
	bad := func(msg string) { module.WriteError(w, 400, "invalid_params", msg) }
	switch in.Mode {
	case "off":
	case "standalone":
		if !slices.Contains(drivers, in.Driver) {
			bad("driver is usbhid-ups, nutdrv_qx, blazer_usb or dummy-ups")
			return
		}
		if in.LowBattery == 0 {
			in.LowBattery = 20
		}
		if in.LowBattery < 10 || in.LowBattery > 90 {
			bad("low_battery is 10 to 90 (%)")
			return
		}
		u.Driver, u.LowBattery = in.Driver, in.LowBattery
	case "netclient":
		if !nutHostRe.MatchString(in.Host) || !nutNameRe.MatchString(in.UPS.UPS) || !nutNameRe.MatchString(in.User) {
			bad("host, ups and user name the NUT server, its UPS and the monitoring user")
			return
		}
		u.Host, u.UPS, u.User = in.Host, in.UPS.UPS, in.User
	default:
		bad("mode is off, standalone or netclient")
		return
	}
	var sealed []byte
	_ = h.DB.QueryRowContext(r.Context(), `SELECT secret FROM system_kv WHERE key = 'ups'`).Scan(&sealed)
	if in.Password != nil {
		if len(*in.Password) < 1 || len(*in.Password) > 64 {
			bad("the password has 1 to 64 characters")
			return
		}
		if h.Box == nil {
			module.WriteError(w, 503, "unavailable", "The secret key is not loaded")
			return
		}
		sealed = h.Box.Seal([]byte(*in.Password), upsSecret)
	}
	if u.Mode != "netclient" {
		sealed = nil
	} else if len(sealed) == 0 {
		bad("a netclient needs the password of the monitoring user")
		return
	}
	params := map[string]any{"mode": u.Mode}
	switch u.Mode {
	case "standalone":
		params["driver"], params["low_battery"] = u.Driver, u.LowBattery
	case "netclient":
		if h.Box == nil {
			module.WriteError(w, 503, "unavailable", "The secret key is not loaded")
			return
		}
		plain, err := h.Box.Open(sealed, upsSecret)
		if err != nil {
			bad("the stored password does not open: give it again")
			return
		}
		params["host"], params["ups"], params["user"], params["password"] = u.Host, u.UPS, u.User, string(plain)
	}
	raw, err := h.Agent.Call(r.Context(), h.User(r).Username, "sys.nut.apply", params)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if err := h.put(r.Context(), "ups", u); err == nil {
		_, err = h.DB.ExecContext(r.Context(), `UPDATE system_kv SET secret = ? WHERE key = 'ups'`, sealed)
	}
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if h.Events != nil {
		_ = h.Events.Add(r.Context(), eventlog.Info, "system.ups.saved", h.User(r).Username, eventlog.Object{Type: "ups", ID: "ups"},
			"UPS set to "+u.Mode, map[string]any{"mode": u.Mode})
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(raw)
}

// ---- spindown ----

type spindownDisk struct {
	Disk    string `json:"disk"`
	Minutes int    `json:"minutes"`
}

type spindown struct {
	Disks []spindownDisk `json:"disks"`
}

var diskRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:+-]{0,199}$`)

func (h handlers) spindownGet(w http.ResponseWriter, r *http.Request) {
	sd := spindown{Disks: []spindownDisk{}}
	h.get(r.Context(), "spindown", &sd)
	writeJSON(w, sd)
}

func (h handlers) spindownPut(w http.ResponseWriter, r *http.Request) {
	var in spindown
	if !module.Decode(w, r, &in) || !h.agentOK(w) {
		return
	}
	if in.Disks == nil {
		in.Disks = []spindownDisk{}
	}
	seen := map[string]bool{}
	for _, d := range in.Disks {
		if !diskRe.MatchString(d.Disk) || d.Minutes < 0 || d.Minutes > 330 || seen[d.Disk] || len(in.Disks) > 64 {
			module.WriteError(w, 400, "invalid_params", "Each disk once, by its /dev/disk/by-id name, with 0 to 330 minutes (at most 64)")
			return
		}
		seen[d.Disk] = true
	}
	raw, err := h.Agent.Call(r.Context(), h.User(r).Username, "zfs.disk.spindown.apply", map[string]any{"disks": in.Disks})
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if err := h.put(r.Context(), "spindown", in); err != nil {
		h.Upstream(w, r, err)
		return
	}
	if h.Events != nil {
		_ = h.Events.Add(r.Context(), eventlog.Info, "system.spindown.saved", h.User(r).Username, eventlog.Object{},
			"Disk spindown saved", map[string]any{"disks": len(in.Disks)})
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(raw)
}

// ---- SMART history ----

func (h handlers) smartHistory(w http.ResponseWriter, r *http.Request) {
	disk := r.URL.Query().Get("disk")
	if !diskRe.MatchString(disk) {
		module.WriteError(w, 400, "invalid_params", "disk is a /dev/disk/by-id name")
		return
	}
	rows, err := h.DB.QueryContext(r.Context(), `SELECT day, data FROM smart_history WHERE disk = ? ORDER BY day DESC LIMIT 400`, disk)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var day string
		var data sql.RawBytes
		if err := rows.Scan(&day, &data); err != nil {
			h.Upstream(w, r, err)
			return
		}
		out = append(out, map[string]any{"day": day, "smart": jsonRaw(data)})
	}
	writeJSON(w, map[string]any{"disk": disk, "samples": out})
}
