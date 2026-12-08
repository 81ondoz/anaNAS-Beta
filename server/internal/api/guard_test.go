// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/agenttest"
	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/nas"
)

// fakeGuard is a host with the guard family: its incidents and events.
type fakeGuard struct {
	mu        sync.Mutex
	incidents []map[string]any
	events    []map[string]any
	applied   []json.RawMessage
	released  []json.RawMessage
}

func (f *fakeGuard) install(e *env) {
	if f.incidents == nil {
		f.incidents = []map[string]any{}
	}
	e.agent.SetHandler("guard.status", func(json.RawMessage) (any, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return map[string]any{"enabled": true, "rules": map[string]any{"enabled": true, "shares": []any{}},
			"incidents": f.incidents, "cloud_paused": len(f.incidents) > 0, "canaries": []any{}, "audit": map[string]any{},
			"worm": map[string]any{"locked": 0, "errors": []string{}}}, nil
	})
	e.agent.SetHandler("guard.events", func(p json.RawMessage) (any, error) {
		var in struct {
			After int64 `json:"after"`
			Limit int   `json:"limit"`
		}
		_ = json.Unmarshal(p, &in)
		f.mu.Lock()
		defer f.mu.Unlock()
		out := []map[string]any{}
		last := int64(0)
		for _, ev := range f.events {
			seq := ev["seq"].(int64)
			last = seq
			if seq > in.After && len(out) < in.Limit {
				out = append(out, ev)
			}
		}
		return map[string]any{"events": out, "last_seq": last}, nil
	})
	e.agent.SetHandler("guard.apply", func(p json.RawMessage) (any, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.applied = append(f.applied, p)
		return map[string]any{"enabled": true, "shares": 1, "canaries": []any{}}, nil
	})
	e.agent.SetHandler("guard.release", func(p json.RawMessage) (any, error) {
		var in struct {
			Incident       string `json:"incident"`
			ConfirmAccount string `json:"confirm_account"`
			EnableAccount  bool   `json:"enable_account"`
		}
		_ = json.Unmarshal(p, &in)
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, inc := range f.incidents {
			if inc["id"] == in.Incident {
				if inc["account"] != in.ConfirmAccount {
					return nil, agenttest.Fail("invalid_params", "confirm_account must be the blocked account (empty for an incident without one)")
				}
				inc["active"] = false
				f.released = append(f.released, p)
				f.add("released", in.Incident, in.ConfirmAccount)
				return map[string]any{"incident": in.Incident, "account_enabled": in.EnableAccount, "holds_released": []string{}}, nil
			}
		}
		return nil, agenttest.Fail("not_found", "no such incident")
	})
}

// add appends a host event (f.mu held).
func (f *fakeGuard) add(typ, incident, account string) {
	f.events = append(f.events, map[string]any{"seq": int64(len(f.events) + 1), "time": time.Now().UTC(), "type": typ,
		"incident": incident, "account": account, "share": "Docs", "detail": typ})
}

// block opens an incident on the host as the agent does.
func (f *fakeGuard) block(id, account string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	f.incidents = append(f.incidents, map[string]any{"id": id, "opened": now, "account": account, "address": "192.0.2.7",
		"share": "Docs", "reason": "rate", "detail": "41 files renamed in 60 s", "first_suspicious": now,
		"files": []string{"a.doc"}, "holds": []map[string]any{{"snapshot": "testpool/team@ananas-hourly-1", "fresh": false}},
		"smb_was_enabled": true, "errors": []string{}, "active": true})
	f.add("detected", id, account)
	f.add("account_disabled", id, account)
	f.add("snapshot_held", id, account)
}

func (e *env) share(name, dataset string, tm bool) {
	e.t.Helper()
	cfg, _ := json.Marshal(nas.Share{Name: name, Dataset: dataset, RW: []nas.Principal{}, RO: []nas.Principal{}, TimeMachine: tm})
	if _, err := e.db.Exec(`INSERT INTO shares (name, dataset, config, rw_gid, ro_gid) VALUES (?, ?, ?, ?, ?)`, name, dataset, string(cfg),
		3000+2*len(name), 3001+2*len(name)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) eventTypes() map[string]int {
	e.t.Helper()
	rows, err := e.db.Query(`SELECT kind FROM events`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var t string
		_ = rows.Scan(&t)
		out[t]++
	}
	return out
}

func TestGuardRulesAreDesiredState(t *testing.T) {
	e := newEnv(t, nil)
	g := &fakeGuard{}
	g.install(e)
	e.share("Docs", "testpool/team", false)
	e.share("Mac", "testpool/mac", true)
	c := e.admin()

	var st struct {
		Rules struct {
			Enabled   bool `json:"enabled"`
			RateFiles int  `json:"rate_files"`
		} `json:"rules"`
		Host   *json.RawMessage `json:"host"`
		Shares []struct {
			Name        string `json:"name"`
			TimeMachine bool   `json:"time_machine"`
		} `json:"shares"`
	}
	c.expect(200, c.do("GET", "/api/v1/guard", nil)).into(t, &st)
	if !st.Rules.Enabled || st.Rules.RateFiles != 40 || st.Host == nil || len(st.Shares) != 2 {
		t.Fatalf("state %+v", st)
	}
	rules := map[string]any{"enabled": true, "rate_files": 30, "rate_seconds": 60, "delete_files": 500, "extension_files": 3,
		"extensions": []string{".LOCKY"}, "canaries": true,
		"exclusions": map[string]any{"accounts": []string{"backup"}, "addresses": []string{"192.0.2.0/24"}, "shares": []string{}},
		"worm":       []map[string]any{{"share": "docs", "folder": "Contracts/2026", "grace_seconds": 3600}}}
	c.expect(200, c.do("PUT", "/api/v1/guard/rules", rules))
	g.mu.Lock()
	last := string(g.applied[len(g.applied)-1])
	g.mu.Unlock()
	for _, want := range []string{`"rate_files":30`, `".locky"`, `"dataset":"testpool/team","folder":"Contracts/2026","grace_seconds":3600`,
		`{"dataset":"testpool/mac","name":"Mac"}`} {
		if !strings.Contains(last, want) {
			t.Errorf("guard.apply lacks %s: %s", want, last)
		}
	}
	// Refused: an unknown share, a whole Time Machine share, a bad folder, a threshold out of range.
	for _, bad := range []map[string]any{
		{"worm": []map[string]any{{"share": "Nope", "folder": "", "grace_seconds": 3600}}},
		{"worm": []map[string]any{{"share": "Mac", "folder": "", "grace_seconds": 3600}}},
		{"worm": []map[string]any{{"share": "Docs", "folder": "../etc", "grace_seconds": 3600}}},
		{"rate_files": 1},
	} {
		body := map[string]any{}
		for k, v := range rules {
			body[k] = v
		}
		for k, v := range bad {
			body[k] = v
		}
		if r := c.do("PUT", "/api/v1/guard/rules", body); r.status != 400 || r.code() != "invalid_params" {
			t.Errorf("%v: %d %s", bad, r.status, r.body)
		}
	}
	// A whole write-once share reaches Samba (vfs_worm) through smb.config.apply.
	rules["worm"] = []map[string]any{{"share": "Docs", "folder": "", "grace_seconds": 600}}
	if _, err := e.db.Exec(`INSERT INTO system_kv (key, value) VALUES ('host_adopted', '1') ON CONFLICT (key) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	c.expect(200, c.do("PUT", "/api/v1/guard/rules", rules))
	found := false
	for _, call := range e.agent.Calls() {
		raw, _ := json.Marshal(call.Params)
		if call.Op == "smb.config.apply" && strings.Contains(string(raw), `"worm_grace_seconds":600`) && !strings.Contains(string(raw), `"name":"Mac","worm`) {
			found = true
		}
	}
	if !found {
		t.Error("the whole write-once share did not reach smb.config.apply")
	}
	// The user role sees nothing of the guard.
	v := e.viewer()
	if r := v.do("GET", "/api/v1/guard", nil); r.status != 403 {
		t.Errorf("viewer: %d", r.status)
	}
	// Re-apply sends the rules again.
	g.mu.Lock()
	n := len(g.applied)
	g.mu.Unlock()
	c.expect(204, c.do("POST", "/api/v1/system/reapply", nil))
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.applied) <= n {
		t.Error("Re-apply did not send guard.apply")
	}
}

// An incident disables the interface user linked to the blocked NAS account, an administrator too (the only one), and
// ends its sessions; every cloud task is paused; the console recovery brings the administrator back.
func TestGuardIncidentBlocksTheOnlyAdministrator(t *testing.T) {
	e := newEnv(t, nil)
	g := &fakeGuard{}
	g.install(e)
	c := e.admin()
	ctx := context.Background()
	if _, err := e.db.Exec(`UPDATE users SET nas_uid = 2000 WHERE username = 'admin'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO cloud_remotes (id, type, label, created_at) VALUES ('r1', 'webdav', 'dav', 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO cloud_tasks (id, label, remote, dataset, spec, created_by, created_at)
		VALUES ('t1', 'Docs up', 'r1', 'testpool/team', '{}', 'admin', 0)`); err != nil {
		t.Fatal(err)
	}
	if err := e.guard.Poll(ctx, true); err != nil { // the first poll starts after what the host has
		t.Fatal(err)
	}
	g.block("g1", "admin")
	if err := e.guard.Poll(ctx, false); err != nil {
		t.Fatal(err)
	}
	if r := c.do("GET", "/api/v1/guard", nil); r.status != 401 {
		t.Errorf("the blocked administrator's session still works: %d", r.status)
	}
	var disabled bool
	_ = e.db.QueryRow(`SELECT disabled FROM users WHERE username = 'admin'`).Scan(&disabled)
	if !disabled {
		t.Fatal("the administrator is not disabled")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var enabled int
		var reason string
		_ = e.db.QueryRow(`SELECT enabled, disabled_reason FROM cloud_tasks WHERE id = 't1'`).Scan(&enabled, &reason)
		if enabled == 0 && reason == "guard" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the cloud task is not paused: %d %q", enabled, reason)
		}
		time.Sleep(20 * time.Millisecond)
	}
	types := e.eventTypes()
	for _, want := range []string{"guard.incident.opened", "guard.user.disabled", "guard.account.disabled", "guard.snapshot.held"} {
		if types[want] != 1 {
			t.Errorf("event %s seen %d times", want, types[want])
		}
	}
	// Polling again opens nothing twice.
	if err := e.guard.Poll(ctx, true); err != nil {
		t.Fatal(err)
	}
	if n := e.eventTypes()["guard.incident.opened"]; n != 1 {
		t.Errorf("incident opened %d times", n)
	}
	// The console recovery enables the administrator again.
	if _, err := e.auth.ResetSetup(ctx); err != nil {
		t.Fatal(err)
	}
	_ = e.db.QueryRow(`SELECT disabled FROM users WHERE username = 'admin'`).Scan(&disabled)
	if disabled {
		t.Error("recover left the administrator disabled")
	}
}

func TestGuardReleaseEnablesTheInterfaceUser(t *testing.T) {
	e := newEnv(t, nil)
	g := &fakeGuard{}
	g.install(e)
	c := e.admin()
	ctx := context.Background()
	if _, err := e.auth.CreateUser(ctx, "alice", password, auth.RoleUser); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`UPDATE users SET nas_uid = 2001 WHERE username = 'alice'`); err != nil {
		t.Fatal(err)
	}
	_ = e.guard.Poll(ctx, true)
	g.block("g2", "alice")
	if err := e.guard.Poll(ctx, false); err != nil {
		t.Fatal(err)
	}
	var st struct {
		Host struct {
			Incidents []struct {
				ID            string  `json:"id"`
				InterfaceUser *string `json:"interface_user"`
			} `json:"incidents"`
		} `json:"host"`
	}
	c.expect(200, c.do("GET", "/api/v1/guard", nil)).into(t, &st)
	if len(st.Host.Incidents) != 1 || st.Host.Incidents[0].InterfaceUser == nil || *st.Host.Incidents[0].InterfaceUser != "alice" {
		t.Fatalf("state %+v", st)
	}
	if r := c.do("POST", "/api/v1/guard/incidents/g2/release", map[string]any{"confirm_account": "bob"}); r.code() != "confirm_mismatch" {
		t.Errorf("wrong account: %d %s", r.status, r.body)
	}
	if r := c.do("POST", "/api/v1/guard/incidents/g2;x/release", map[string]any{"confirm_account": "alice"}); r.status != 400 && r.status != 404 {
		t.Errorf("bad id: %d", r.status)
	}
	var rel struct {
		InterfaceUserEnabled bool `json:"interface_user_enabled"`
	}
	c.expect(200, c.do("POST", "/api/v1/guard/incidents/g2/release",
		map[string]any{"confirm_account": "alice", "enable_account": true})).into(t, &rel)
	var disabled bool
	_ = e.db.QueryRow(`SELECT disabled FROM users WHERE username = 'alice'`).Scan(&disabled)
	if !rel.InterfaceUserEnabled || disabled {
		t.Errorf("alice not enabled again: %+v %v", rel, disabled)
	}
	if n := e.eventTypes()["guard.incident.released"]; n != 1 {
		t.Errorf("released events: %d", n)
	}
}

func TestGuardLocksAndRestore(t *testing.T) {
	e := newEnv(t, nil)
	(&fakeGuard{}).install(e)
	e.share("Docs", "testpool/team", false)
	c := e.admin()
	c.expect(200, c.do("POST", "/api/v1/guard/locks", map[string]any{"dataset": "testpool/team", "until": "2027-01-01T00:00:00Z"}))
	e.agent.SetError("zfs.dataset.lock", "invalid_params", "the lock date can only be extended")
	if r := c.do("POST", "/api/v1/guard/locks", map[string]any{"dataset": "testpool/team", "until": "2026-12-01T00:00:00Z"}); r.status != 400 {
		t.Errorf("earlier date: %d", r.status)
	}
	e.agent.SetError("zfs.snapshot.destroy", "locked", "testpool/team is locked until 2027-01-01T00:00:00Z")

	c.expect(200, c.do("GET", "/api/v1/guard/restore/changes?snapshot=testpool/team@a", nil))
	if r := c.do("GET", "/api/v1/guard/restore/changes?snapshot=../x", nil); r.status != 400 {
		t.Errorf("bad snapshot: %d", r.status)
	}
	body := map[string]any{"snapshot": "testpool/team@ananas-guard-g1-1", "paths": []string{"docs/a.txt"}}
	if r := c.do("POST", "/api/v1/guard/restore", body); r.code() != "no_nas_account" {
		t.Errorf("unlinked: %d %s", r.status, r.body)
	}
	if _, err := e.db.Exec(`UPDATE users SET nas_uid = 2000 WHERE username = 'admin'`); err != nil {
		t.Fatal(err)
	}
	c.expect(202, c.do("POST", "/api/v1/guard/restore", body))
	found := false
	for _, call := range e.agent.Calls() {
		raw, _ := json.Marshal(call.Params)
		if call.Op == "fs.restore" && strings.Contains(string(raw), `"snapshot":"ananas-guard-g1-1"`) &&
			strings.Contains(string(raw), `"account":"admin"`) {
			found = true
		}
	}
	if !found {
		t.Error("fs.restore not called as the caller's account")
	}
}

// the UID and GID counters never stay below the host's record after a restore.
func TestCountersRaisedAtStart(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.SetHandler("users.accounts.list", func(json.RawMessage) (any, error) {
		return map[string]any{"users": []any{}, "groups": []any{}, "high_uid": 5000, "high_gid": 6000}, nil
	})
	call := func(ctx context.Context, op string, params any) (json.RawMessage, error) {
		return e.ac.Call(ctx, "system", op, params)
	}
	ctx := context.Background()
	if err := nas.RaiseCounters(ctx, e.db, call); err != nil {
		t.Fatal(err)
	}
	var next int
	_ = e.db.QueryRow(`SELECT next FROM id_counters WHERE kind = 'uid'`).Scan(&next)
	if next > 5000 {
		t.Fatal("raised on a database that is not adopted")
	}
	if _, err := e.db.Exec(`INSERT INTO system_kv (key, value) VALUES ('host_adopted', '1') ON CONFLICT (key) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if err := nas.RaiseCounters(ctx, e.db, call); err != nil {
		t.Fatal(err)
	}
	var gid int
	_ = e.db.QueryRow(`SELECT next FROM id_counters WHERE kind = 'uid'`).Scan(&next)
	_ = e.db.QueryRow(`SELECT next FROM id_counters WHERE kind = 'gid'`).Scan(&gid)
	if next != 5001 || gid != 6001 {
		t.Errorf("counters %d %d", next, gid)
	}
}

// Invariant 11: a database that has not adopted the host never replaces the guard's rules there (they
// would watch no share and drop the write-once rules).
func TestGuardRulesNeverReplaceAnUnadoptedHost(t *testing.T) {
	e := newEnv(t, nil)
	g := &fakeGuard{}
	g.install(e)
	ananasShareOnHost(e)
	c := e.admin()
	r := c.expect(200, c.do("POST", "/api/v1/guard/apply", nil))
	if !strings.Contains(string(r.body), "adoption_required") {
		t.Fatalf("apply over an unadopted host: %s", r.body)
	}
	g.mu.Lock()
	n := len(g.applied)
	g.mu.Unlock()
	if n != 0 {
		t.Fatalf("guard.apply reached an unadopted host %d times", n)
	}
}

// A domain account outside the sign-in syntax: the audit's spelling has "_" for the
// apostrophe and the agent names the session's spelling; the backend disables the record of that spelling, shows
// both and the dataset made read-only, and the release with the audit's spelling enables it again.
func TestGuardBlocksADirectoryAccountBySpelling(t *testing.T) {
	e := newEnv(t, nil)
	g := &fakeGuard{}
	g.install(e)
	c := e.admin()
	ctx := context.Background()
	if _, err := e.db.Exec(`INSERT INTO users (username, role, password_hash, created_at, directory_account)
		VALUES ('dangelo@anatest', 'user', 'x', 0, ?)`, `ANATEST\D'Angelo`); err != nil {
		t.Fatal(err)
	}
	_ = e.guard.Poll(ctx, true)
	g.block("g3", `ANATEST\d_angelo`)
	g.mu.Lock()
	g.incidents[0]["names"] = []string{`ANATEST\d'angelo`}
	g.incidents[0]["read_only"] = []string{"testpool/team"}
	g.mu.Unlock()
	if err := e.guard.Poll(ctx, false); err != nil {
		t.Fatal(err)
	}
	var disabled bool
	_ = e.db.QueryRow(`SELECT disabled FROM users WHERE username = 'dangelo@anatest'`).Scan(&disabled)
	if !disabled {
		t.Fatal("the record of the session's spelling is not disabled")
	}
	var st struct {
		Host struct {
			Incidents []struct {
				Account       string   `json:"account"`
				Names         []string `json:"names"`
				ReadOnly      []string `json:"read_only"`
				InterfaceUser *string  `json:"interface_user"`
			} `json:"incidents"`
		} `json:"host"`
	}
	c.expect(200, c.do("GET", "/api/v1/guard", nil)).into(t, &st)
	if len(st.Host.Incidents) != 1 || st.Host.Incidents[0].Account != `ANATEST\d_angelo` || len(st.Host.Incidents[0].Names) != 1 ||
		len(st.Host.Incidents[0].ReadOnly) != 1 || st.Host.Incidents[0].InterfaceUser == nil {
		t.Fatalf("state %+v", st)
	}
	if r := c.do("POST", "/api/v1/guard/incidents/g3/release", map[string]any{"confirm_account": `ANATEST\d'angelo`}); r.code() != "confirm_mismatch" {
		t.Errorf("another spelling confirmed: %d %s", r.status, r.body)
	}
	var rel struct {
		InterfaceUserEnabled bool `json:"interface_user_enabled"`
	}
	c.expect(200, c.do("POST", "/api/v1/guard/incidents/g3/release",
		map[string]any{"confirm_account": `ANATEST\d_angelo`, "enable_account": true})).into(t, &rel)
	_ = e.db.QueryRow(`SELECT disabled FROM users WHERE username = 'dangelo@anatest'`).Scan(&disabled)
	if !rel.InterfaceUserEnabled || disabled {
		t.Errorf("not enabled again: %+v %v", rel, disabled)
	}
}
