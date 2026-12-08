// SPDX-License-Identifier: AGPL-3.0-only

package system

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/nas"
)

// Loop runs the monitor every minute and the drift check every 15 minutes until ctx is cancelled.
func (s *Service) Loop(ctx context.Context) {
	if s.Agent == nil {
		return
	}
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	lastDrift := time.Time{}
	for {
		s.Tick(ctx)
		if time.Since(lastDrift) >= 15*time.Minute {
			if err := s.CheckDrift(ctx); err != nil && ctx.Err() == nil {
				s.Logger.Warn("drift check failed", "err", err)
			}
			lastDrift = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Tick is one pass of the monitor: the ZFS event queue, the pools, the sensors, the UPS, and the daily tasks
// once their hour has come.
func (s *Service) Tick(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	for name, fn := range map[string]func(context.Context) error{
		"zfs events": s.zfsEvents, "pools": s.pools, "sensors": s.sensors, "ups": s.ups,
	} {
		if err := fn(ctx); err != nil && ctx.Err() == nil {
			s.Logger.Debug("monitor step failed", "step", name, "err", err)
		}
	}
	st := s.settings(ctx)
	now := s.Now()
	if now.Hour() < st.TaskHour {
		return
	}
	for _, t := range []struct {
		key string
		fn  func(context.Context, *Settings, time.Time) error
	}{{"smart", s.smartDaily}, {"selftest", s.selfTests}, {"scrub", s.scrubs}, {"certificate", s.certificate},
		{"update", s.updateCheck}, {"prune", s.prune}} {
		day := now.Format(time.DateOnly)
		var done string
		if s.get(ctx, "daily."+t.key, &done) && done == day {
			continue
		}
		if err := t.fn(ctx, st, now); err != nil {
			s.Logger.Warn("daily task failed", "task", t.key, "err", err)
			continue // tried again at the next tick
		}
		_ = s.put(ctx, "daily."+t.key, day)
	}
}

// ---- ZFS events and pools ----

type eidState struct {
	EID  int64     `json:"eid"`
	Time time.Time `json:"time"`
}

type zfsEvent struct {
	EID       int64     `json:"eid"`
	Time      time.Time `json:"time"`
	Class     string    `json:"class"`
	Pool      string    `json:"pool"`
	VdevPath  string    `json:"vdev_path"`
	VdevState string    `json:"vdev_state"`
}

func (s *Service) zfsEvents(ctx context.Context) error {
	var last eidState
	s.get(ctx, "zfs.eid", &last)
	var res struct {
		Events  []zfsEvent `json:"events"`
		LastEID int64      `json:"last_eid"`
	}
	if err := s.call(ctx, "zfs.pool.events", map[string]any{"after": last.EID}, &res); err != nil {
		return err
	}
	if res.LastEID < last.EID {
		// The queue started again at boot: read it from the start and skip what was already seen.
		if err := s.call(ctx, "zfs.pool.events", map[string]any{"after": 0}, &res); err != nil {
			return err
		}
	}
	next := eidState{EID: res.LastEID, Time: last.Time}
	for _, ev := range res.Events {
		if !last.Time.IsZero() && !ev.Time.After(last.Time) {
			continue
		}
		if ev.Time.After(next.Time) {
			next.Time = ev.Time
		}
		if strings.HasSuffix(ev.Class, ".statechange") && slices.Contains([]string{"REMOVED", "FAULTED", "UNAVAIL"}, ev.VdevState) {
			dev := ev.VdevPath
			if dev == "" {
				dev = "a disk"
			}
			s.event(ctx, eventlog.Error, EvDiskRemoved, eventlog.Object{Type: "pool", ID: ev.Pool},
				fmt.Sprintf("Pool %s: %s is %s", ev.Pool, dev, ev.VdevState), map[string]any{"pool": ev.Pool, "device": ev.VdevPath, "state": ev.VdevState})
		}
	}
	return s.put(ctx, "zfs.eid", next)
}

type poolStatus struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	Capacity  int    `json:"capacity_percent"`
	Redundant bool   `json:"redundant"`
	Scan      *struct {
		Function string `json:"function"`
		State    string `json:"state"`
		EndTime  *int64 `json:"end_time"`
		Errors   int64  `json:"errors"`
	} `json:"scan"`
}

func (s *Service) poolList(ctx context.Context) ([]poolStatus, error) {
	var res struct {
		Pools []poolStatus `json:"pools"`
	}
	err := s.call(ctx, "zfs.pool.status", nil, &res)
	return res.Pools, err
}

func (s *Service) pools(ctx context.Context) error {
	pools, err := s.poolList(ctx)
	if err != nil {
		return err
	}
	limit := s.settings(ctx).CapacityPercent
	for _, p := range pools {
		obj := eventlog.Object{Type: "pool", ID: p.Name}
		var was string
		s.get(ctx, "pool.state."+p.Name, &was)
		switch {
		case p.State != "ONLINE" && p.State != was:
			sev := eventlog.Warning
			if p.State == "FAULTED" || p.State == "UNAVAIL" || p.State == "SUSPENDED" {
				sev = eventlog.Error
			}
			s.event(ctx, sev, EvPoolDegraded, obj, "Pool "+p.Name+" is "+p.State, map[string]any{"pool": p.Name, "state": p.State, "was": was})
		case p.State == "ONLINE" && was != "" && was != "ONLINE":
			s.event(ctx, eventlog.Info, EvPoolRecovered, obj, "Pool "+p.Name+" is ONLINE again", map[string]any{"pool": p.Name, "was": was})
		}
		_ = s.put(ctx, "pool.state."+p.Name, p.State)

		var full bool
		s.get(ctx, "pool.full."+p.Name, &full)
		switch {
		case p.Capacity >= limit && !full:
			s.event(ctx, eventlog.Warning, EvCapacity, obj, fmt.Sprintf("Pool %s is %d %% full", p.Name, p.Capacity),
				map[string]any{"pool": p.Name, "capacity_percent": p.Capacity, "limit_percent": limit})
			_ = s.put(ctx, "pool.full."+p.Name, true)
		case p.Capacity < limit-5 && full:
			_ = s.put(ctx, "pool.full."+p.Name, false)
		}

		if p.Scan != nil && p.Scan.Function == "scrub" && p.Scan.EndTime != nil {
			var seen int64
			s.get(ctx, "pool.scrub."+p.Name, &seen)
			if *p.Scan.EndTime != seen {
				if p.Scan.Errors > 0 {
					s.event(ctx, eventlog.Error, EvScrubErrors, obj, fmt.Sprintf("The scrub of %s found %d errors", p.Name, p.Scan.Errors),
						map[string]any{"pool": p.Name, "errors": p.Scan.Errors})
				}
				_ = s.put(ctx, "pool.scrub."+p.Name, *p.Scan.EndTime)
			}
		}
	}
	return nil
}

// ---- sensors and UPS ----

func (s *Service) sensors(ctx context.Context) error {
	var res struct {
		Sensors []struct {
			Chip    string  `json:"chip"`
			Label   string  `json:"label"`
			Celsius float64 `json:"celsius"`
			High    float64 `json:"high"`
		} `json:"sensors"`
	}
	if err := s.call(ctx, "sys.sensors", nil, &res); err != nil {
		return err
	}
	set := float64(s.settings(ctx).TemperatureC)
	for _, x := range res.Sensors {
		limit := set
		if limit == 0 {
			limit = x.High
		}
		if limit <= 0 {
			limit = 80
		}
		key := "sensor.hot." + x.Chip + "/" + x.Label
		var hot bool
		s.get(ctx, key, &hot)
		switch {
		case x.Celsius >= limit && !hot:
			s.event(ctx, eventlog.Warning, EvTemperature, eventlog.Object{Type: "sensor", ID: x.Chip + "/" + x.Label},
				fmt.Sprintf("%s %s is at %.0f °C (limit %.0f °C)", x.Chip, x.Label, x.Celsius, limit),
				map[string]any{"chip": x.Chip, "label": x.Label, "celsius": x.Celsius, "limit": limit})
			_ = s.put(ctx, key, true)
		case x.Celsius < limit-5 && hot:
			_ = s.put(ctx, key, false)
		}
	}
	return nil
}

func (s *Service) ups(ctx context.Context) error {
	cfg := s.upsConfig(ctx)
	if cfg.Mode == "off" {
		return nil
	}
	var st struct {
		Reachable  bool    `json:"reachable"`
		OnBattery  bool    `json:"on_battery"`
		LowBattery bool    `json:"low_battery"`
		Charge     float64 `json:"battery_charge"`
	}
	if err := s.call(ctx, "sys.nut.status", nil, &st); err != nil {
		return err
	}
	state := "online"
	switch {
	case !st.Reachable:
		state = "unreachable"
	case st.LowBattery:
		state = "low"
	case st.OnBattery:
		state = "battery"
	}
	var was string
	s.get(ctx, "ups.state", &was)
	if state != was && !(was == "" && state == "online") {
		obj := eventlog.Object{Type: "ups", ID: "ups"}
		data := map[string]any{"state": state, "battery_charge": st.Charge}
		switch state {
		case "unreachable":
			s.event(ctx, eventlog.Warning, EvUPSLost, obj, "The UPS does not answer", data)
		case "low":
			s.event(ctx, eventlog.Error, EvUPSLow, obj, "The UPS battery is low: the host shuts down", data)
		case "battery":
			s.event(ctx, eventlog.Warning, EvUPSBattery, obj, fmt.Sprintf("Power cut: the UPS runs on battery (%.0f %%)", st.Charge), data)
		default:
			s.event(ctx, eventlog.Info, EvUPSOnline, obj, "The UPS is back on mains power", data)
		}
	}
	return s.put(ctx, "ups.state", state)
}

// ---- daily tasks ----

// smartCounters are the fields whose rise means a worse disk.
var smartCounters = []string{"reallocated_sectors", "pending_sectors", "uncorrectable_sectors", "media_errors", "critical_warning"}

func (s *Service) disks(ctx context.Context) ([]string, error) {
	var res struct {
		Disks []struct {
			ID string `json:"id"`
		} `json:"disks"`
	}
	if err := s.call(ctx, "zfs.disk.list", nil, &res); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(res.Disks))
	for _, d := range res.Disks {
		out = append(out, d.ID)
	}
	return out, nil
}

func (s *Service) smartDaily(ctx context.Context, _ *Settings, now time.Time) error {
	disks, err := s.disks(ctx)
	if err != nil {
		return err
	}
	day := now.UTC().Format(time.DateOnly)
	var failed error
	read := 0
	for _, d := range disks {
		raw, err := s.Agent.Call(ctx, actor, "zfs.disk.smart", map[string]any{"disk": d})
		if err != nil {
			s.Logger.Debug("SMART not read", "disk", d, "err", err)
			failed = err
			continue
		}
		read++
		var cur map[string]any
		if json.Unmarshal(raw, &cur) != nil {
			continue
		}
		var prevRaw string
		err = s.DB.QueryRowContext(ctx, `SELECT data FROM smart_history WHERE disk = ? AND day < ? ORDER BY day DESC LIMIT 1`, d, day).Scan(&prevRaw)
		if err == nil {
			var prev map[string]any
			if json.Unmarshal([]byte(prevRaw), &prev) == nil {
				if why := worse(prev, cur); len(why) > 0 {
					sev := eventlog.Warning
					if cur["passed"] == false {
						sev = eventlog.Error
					}
					s.event(ctx, sev, EvSmartWorse, eventlog.Object{Type: "disk", ID: d},
						"SMART of "+d+" is worse: "+strings.Join(why, ", "), map[string]any{"disk": d, "changes": why})
				}
			}
		}
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO smart_history (disk, day, data) VALUES (?, ?, ?)
			ON CONFLICT (disk, day) DO UPDATE SET data = excluded.data`, d, day, string(raw)); err != nil {
			return err
		}
	}
	if read == 0 && failed != nil {
		return failed // no disk answered: tried again at the next tick
	}
	return nil
}

// worse lists what got worse between two SMART samples.
func worse(prev, cur map[string]any) []string {
	num := func(m map[string]any, k string) (float64, bool) {
		v, ok := m[k].(float64)
		return v, ok
	}
	var why []string
	if cur["passed"] == false && prev["passed"] != false {
		why = append(why, "health check failed")
	}
	for _, k := range smartCounters {
		c, ok1 := num(cur, k)
		p, ok2 := num(prev, k)
		if ok1 && ok2 && c > p {
			why = append(why, fmt.Sprintf("%s %v → %v", k, p, c))
		}
	}
	// NVMe wear: each 10 % step from 70 % on.
	if c, ok := num(cur, "percentage_used"); ok && c >= 70 {
		if p, ok := num(prev, "percentage_used"); ok && int(c)/10 > int(p)/10 {
			why = append(why, fmt.Sprintf("wear %v %% used", c))
		}
	}
	return why
}

func (s *Service) selfTests(ctx context.Context, st *Settings, now time.Time) error {
	typ := ""
	if st.SmartShortWeekday >= 0 && int(now.Weekday()) == st.SmartShortWeekday {
		typ = "short"
	}
	if st.SmartLongDay > 0 && now.Day() == st.SmartLongDay {
		typ = "long"
	}
	if typ == "" {
		return nil
	}
	disks, err := s.disks(ctx)
	if err != nil {
		return err
	}
	started := []string{}
	for _, d := range disks {
		if err := s.call(ctx, "zfs.disk.smart.test", map[string]any{"disk": d, "type": typ}, nil); err != nil {
			s.Logger.Debug("self-test not started", "disk", d, "err", err)
			continue
		}
		started = append(started, d)
	}
	if len(started) > 0 {
		s.event(ctx, eventlog.Info, EvSmartTest, eventlog.Object{}, fmt.Sprintf("Scheduled %s SMART self-test started on %d disks", typ, len(started)),
			map[string]any{"type": typ, "disks": started})
	}
	return nil
}

func (s *Service) scrubs(ctx context.Context, st *Settings, now time.Time) error {
	pools, err := s.poolList(ctx)
	if err != nil {
		return err
	}
	for _, p := range pools {
		days, ok := st.ScrubPools[p.Name]
		if !ok {
			days = st.ScrubDays
		}
		if days == 0 {
			continue
		}
		var last int64
		if !s.get(ctx, "scrub.started."+p.Name, &last) {
			_ = s.put(ctx, "scrub.started."+p.Name, now.Unix()) // a new pool waits one full interval
			continue
		}
		if now.Sub(time.Unix(last, 0)) < time.Duration(days)*24*time.Hour-time.Hour {
			continue
		}
		if p.Scan != nil && p.Scan.State == "scanning" {
			continue
		}
		if err := s.call(ctx, "zfs.pool.scrub.start", map[string]any{"pool": p.Name}, nil); err != nil {
			s.Logger.Warn("scheduled scrub not started", "pool", p.Name, "err", err)
			continue
		}
		_ = s.put(ctx, "scrub.started."+p.Name, now.Unix())
		s.event(ctx, eventlog.Info, EvScrubStarted, eventlog.Object{Type: "pool", ID: p.Name}, "Scheduled scrub of "+p.Name+" started",
			map[string]any{"pool": p.Name, "every_days": days})
	}
	return nil
}

func (s *Service) certificate(ctx context.Context, _ *Settings, now time.Time) error {
	if s.Cert == nil {
		return nil
	}
	cert := s.Cert()
	if cert == nil || cert.NotAfter.Sub(now) > 30*24*time.Hour {
		return nil
	}
	var warned int64
	if s.get(ctx, "certificate.warned", &warned) && warned == cert.NotAfter.Unix() {
		return nil
	}
	s.event(ctx, eventlog.Warning, EvCertificate, eventlog.Object{Type: "certificate", ID: "interface"},
		"The certificate of the interface expires on "+cert.NotAfter.UTC().Format(time.DateOnly), map[string]any{"not_after": cert.NotAfter.UTC()})
	return s.put(ctx, "certificate.warned", cert.NotAfter.Unix())
}

// ---- update notice ----

type updateState struct {
	Latest    string `json:"latest"`
	URL       string `json:"url"`
	Notes     string `json:"notes"`
	CheckedAt int64  `json:"checked_at"`
	Error     string `json:"error"`
	Notified  string `json:"notified"`
}

func httpURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || len(raw) > 512 {
		return fmt.Errorf("an http or https URL without credentials")
	}
	return nil
}

func (s *Service) updateCheck(ctx context.Context, st *Settings, now time.Time) error {
	if st.ReleaseURL == "" {
		return nil
	}
	var u updateState
	s.get(ctx, "update", &u)
	u.CheckedAt, u.Error = now.Unix(), ""
	err := func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, st.ReleaseURL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "ananas-api/"+s.Version)
		resp, err := s.HTTP.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		var rel struct {
			Version string `json:"version"`
			URL     string `json:"url"`
			Notes   string `json:"notes"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&rel); err != nil {
			return err
		}
		if _, ok := semver(rel.Version); !ok {
			return fmt.Errorf("not a version: %q", rel.Version)
		}
		if rel.URL != "" && httpURL(rel.URL) != nil {
			rel.URL = ""
		}
		if len(rel.Notes) > 2000 {
			rel.Notes = rel.Notes[:2000]
		}
		u.Latest, u.URL, u.Notes = rel.Version, rel.URL, rel.Notes
		return nil
	}()
	if err != nil {
		u.Error = err.Error()
	} else if newer(u.Latest, s.Version) && u.Notified != u.Latest {
		s.event(ctx, eventlog.Info, EvUpdate, eventlog.Object{Type: "release", ID: u.Latest}, "anaNAS "+u.Latest+" is available",
			map[string]any{"version": u.Latest, "url": u.URL})
		u.Notified = u.Latest
	}
	return s.put(ctx, "update", u)
}

func semver(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3)
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		p, _, _ = strings.Cut(p, "-")
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// newer reports whether version a is above b (both x.y.z).
func newer(a, b string) bool {
	x, ok1 := semver(a)
	y, ok2 := semver(b)
	return ok1 && ok2 && slices.Compare(x[:], y[:]) > 0
}

func (h handlers) updateGet(w http.ResponseWriter, r *http.Request) {
	var u updateState
	h.get(r.Context(), "update", &u)
	st := h.settings(r.Context())
	writeJSON(w, map[string]any{"current": h.Version, "latest": u.Latest, "url": u.URL, "notes": u.Notes,
		"checked_at": u.CheckedAt, "error": u.Error, "enabled": st.ReleaseURL != "", "available": newer(u.Latest, h.Version)})
}

// ---- pruning ----

// prune keeps two years of SMART samples and pool capacity samples.
func (s *Service) prune(ctx context.Context, _ *Settings, now time.Time) error {
	cutoff := now.AddDate(-2, 0, 0).UTC().Format(time.DateOnly)
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM smart_history WHERE day < ?`, cutoff); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, `DELETE FROM pool_capacity WHERE day < ?`, cutoff)
	return err
}

// ---- drift ----

type driftState struct {
	Files     []string `json:"files"`
	CheckedAt int64    `json:"checked_at"`
	Error     string   `json:"error"`
}

// CheckDrift renders every generated host file from the stored state with check: true and reports the files
// that differ, once per change.
func (s *Service) CheckDrift(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	files, err := s.driftFiles(ctx)
	var prev driftState
	s.get(ctx, "drift", &prev)
	cur := driftState{Files: files, CheckedAt: s.Now().Unix()}
	if err != nil {
		cur.Files, cur.Error = prev.Files, err.Error()
	} else if len(files) > 0 && !slices.Equal(files, prev.Files) {
		s.event(ctx, eventlog.Warning, EvDrift, eventlog.Object{}, "Generated files changed on the host: "+strings.Join(files, ", "),
			map[string]any{"files": files})
	}
	if perr := s.put(ctx, "drift", cur); perr != nil {
		return perr
	}
	return err
}

func (s *Service) driftFiles(ctx context.Context) ([]string, error) {
	smb, nfs, err := nas.Models(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	type check struct {
		op     string
		params map[string]any
	}
	checks := []check{{"smb.config.apply", smb}, {"nfs.exports.apply", nfs}}
	if p, ok := s.upsParams(ctx); ok {
		checks = append(checks, check{"sys.nut.apply", p})
	}
	var sd spindown
	if s.get(ctx, "spindown", &sd) {
		checks = append(checks, check{"zfs.disk.spindown.apply", map[string]any{"disks": sd.Disks}})
	}
	if p, ok, err := nas.NetParams(ctx, s.DB); err != nil {
		return nil, err
	} else if ok {
		checks = append(checks, check{"net.apply", p})
	}
	set := map[string]bool{}
	for _, c := range checks {
		c.params["check"] = true
		var res struct {
			Changed []string `json:"changed"`
		}
		if err := s.call(ctx, c.op, c.params, &res); err != nil {
			return nil, fmt.Errorf("%s: %w", c.op, err)
		}
		for _, f := range res.Changed {
			set[f] = true
		}
	}
	out := make([]string, 0, len(set))
	for f := range set {
		out = append(out, f)
	}
	sort.Strings(out)
	return out, nil
}

func (h handlers) driftGet(w http.ResponseWriter, r *http.Request) {
	var d driftState
	h.get(r.Context(), "drift", &d)
	if d.Files == nil {
		d.Files = []string{}
	}
	writeJSON(w, d)
}

func (h handlers) driftCheck(w http.ResponseWriter, r *http.Request) {
	if !h.agentOK(w) {
		return
	}
	if err := h.CheckDrift(r.Context()); err != nil {
		h.Upstream(w, r, err)
		return
	}
	h.driftGet(w, r)
}

// ApplyHost re-applies the UPS, spindown and NAS network settings (Re-apply configuration calls it after Samba and NFS) and
// checks the drift again.
func (s *Service) ApplyHost(ctx context.Context, user string) error {
	if p, ok := s.upsParams(ctx); ok {
		if _, err := s.Agent.Call(ctx, user, "sys.nut.apply", p); err != nil {
			return err
		}
	}
	var sd spindown
	if s.get(ctx, "spindown", &sd) {
		if _, err := s.Agent.Call(ctx, user, "zfs.disk.spindown.apply", map[string]any{"disks": sd.Disks}); err != nil {
			return err
		}
	}
	// The confirmed NAS network model: unchanged, only its service files are written again; a model the host lost
	// comes back as a change waiting for its confirmation (the Network page shows it). A change already waiting
	// (busy) is left to its own confirm-or-revert.
	p, ok, err := nas.NetParams(ctx, s.DB)
	if err != nil {
		return err
	}
	if ok {
		var ae *agentclient.Error
		if _, err := s.Agent.Call(ctx, user, "net.apply", p); err != nil && !(errors.As(err, &ae) && ae.Code == "busy") {
			return err
		}
	}
	if err := s.CheckDrift(ctx); err != nil {
		s.Logger.Warn("drift check after re-apply failed", "err", err)
	}
	return nil
}
