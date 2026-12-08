// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type userRow struct {
	Username string   `json:"username"`
	Role     string   `json:"role"`
	Disabled bool     `json:"disabled"`
	NAS      bool     `json:"nas"`
	Groups   []string `json:"groups"`
}

func users(t *testing.T, c *client) map[string]userRow {
	t.Helper()
	var out struct {
		Users []userRow `json:"users"`
	}
	c.expect(200, c.do("GET", "/api/v1/users", nil)).into(t, &out)
	m := map[string]userRow{}
	for _, u := range out.Users {
		m[u.Username] = u
	}
	return m
}

func shareNames(t *testing.T, c *client) string {
	t.Helper()
	var out struct {
		Shares []struct {
			Name string                  `json:"name"`
			RW   []struct{ Name string } `json:"rw"`
		} `json:"shares"`
	}
	c.expect(200, c.do("GET", "/api/v1/shares", nil)).into(t, &out)
	var names []string
	for _, s := range out.Shares {
		var rw []string
		for _, p := range s.RW {
			rw = append(rw, p.Name)
		}
		names = append(names, s.Name+"("+strings.Join(rw, "+")+")")
	}
	return strings.Join(names, ",")
}

func lastParams(t *testing.T, e *env, op string) string {
	t.Helper()
	c := callsOf(e, op)
	if len(c) == 0 {
		t.Fatalf("%s was never called", op)
	}
	return norm(t, c[len(c)-1].Params)
}

const goodPassword = "a long passphrase"

func TestUsersAndGroups(t *testing.T) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()

	a.expect(201, a.do("POST", "/api/v1/groups", map[string]string{"name": "family"}))
	if r := a.do("POST", "/api/v1/groups", map[string]string{"name": "family"}); r.status != 409 || r.code() != "already_exists" {
		t.Fatalf("duplicate group: %d %s", r.status, r.body)
	}
	a.expect(201, a.do("POST", "/api/v1/users", map[string]any{"username": "alice", "password": goodPassword, "groups": []string{"family"}}))
	if got := lastParams(t, e, "users.user.update"); got != `{"groups":["family"],"name":"alice"}` {
		t.Errorf("users.user.update params: %s", got)
	}
	// The password reaches the agent once (the real agent keeps it out of its audit log: agent/ops/smb tests).
	if c := callsOf(e, "smb.user.setpassword"); len(c) != 1 {
		t.Errorf("smb.user.setpassword calls: %+v", c)
	}
	if u := users(t, a)["alice"]; !u.NAS || u.Role != "user" || strings.Join(u.Groups, ",") != "family" {
		t.Errorf("alice: %+v", u)
	}

	for _, bad := range []map[string]any{
		{"username": "Alice", "password": goodPassword}, {"username": "a.b", "password": goodPassword},
		{"username": "root;id", "password": goodPassword}, {"username": "bob", "password": "short"},
		{"username": "bob", "password": goodPassword, "groups": []string{"nogroup"}},
	} {
		if r := a.do("POST", "/api/v1/users", bad); r.status != 400 {
			t.Errorf("%v: %d %s", bad, r.status, r.body)
		}
	}
	if r := a.do("POST", "/api/v1/users", map[string]any{"username": "alice", "password": goodPassword}); r.status != 409 {
		t.Errorf("duplicate user: %d %s", r.status, r.body)
	}
	// The host refuses the name (taken by a system account): nothing stays in the database.
	e.agent.SetError("users.user.create", "already_exists", "the name is already taken on the host")
	if r := a.do("POST", "/api/v1/users", map[string]any{"username": "daemon", "password": goodPassword}); r.status != 409 {
		t.Errorf("name taken on the host: %d %s", r.status, r.body)
	}
	if _, ok := users(t, a)["daemon"]; ok {
		t.Error("a user the host refused is listed")
	}

	// Disabling: the Samba account is disabled and the open sessions of that user, and only those, are closed.
	e.agent.SetResult("smb.sessions.list", map[string]any{"sessions": []any{
		session("alice", 77), session("carol", 78), session("alice", 79),
	}})
	a.expect(204, a.do("PATCH", "/api/v1/users/alice", map[string]any{"disabled": true}))
	if got := lastParams(t, e, "smb.user.setenabled"); got != `{"enabled":false,"name":"alice"}` {
		t.Errorf("smb.user.setenabled params: %s", got)
	}
	var killed []string
	for _, c := range callsOf(e, "smb.session.kill") {
		killed = append(killed, string(c.Params))
	}
	if strings.Join(killed, " ") != `{"pid":77} {"pid":79}` {
		t.Errorf("sessions closed: %v", killed)
	}
	if !users(t, a)["alice"].Disabled {
		t.Error("alice is not disabled")
	}
	// A new password must not enable the account again.
	n := len(callsOf(e, "smb.user.setenabled"))
	a.expect(204, a.do("POST", "/api/v1/users/alice/password", map[string]string{"password": goodPassword + "2"}))
	if len(callsOf(e, "smb.user.setpassword")) != 2 || len(callsOf(e, "smb.user.setenabled")) != n+1 {
		t.Error("the password change did not keep the account disabled")
	}
	if r := a.do("POST", "/api/v1/users/alice/password", map[string]string{"password": "short"}); r.status != 400 {
		t.Errorf("weak password: %d", r.status)
	}
	a.expect(204, a.do("PATCH", "/api/v1/users/alice", map[string]any{"disabled": false, "groups": []string{}}))

	// The administrator is out of reach of these routes.
	for _, r := range []reply{
		a.do("PATCH", "/api/v1/users/admin", map[string]any{"disabled": true}),
		a.do("POST", "/api/v1/users/admin/delete", map[string]string{"confirm_name": "admin"}),
		a.do("POST", "/api/v1/users/admin/password", map[string]string{"password": goodPassword}),
	} {
		if r.status != 409 || r.code() != "is_admin" {
			t.Errorf("administrator: %d %s", r.status, r.body)
		}
	}

	// An administrator gets a NAS account of its own, once, and then groups like anyone else.
	if r := a.do("POST", "/api/v1/users/admin/nas", map[string]string{"password": "short"}); r.status != 400 {
		t.Errorf("link with a weak password: %d %s", r.status, r.body)
	}
	if r := a.do("POST", "/api/v1/users/nobody/nas", map[string]string{"password": goodPassword}); r.status != 404 {
		t.Errorf("link of an unknown user: %d %s", r.status, r.body)
	}
	e.agent.SetResult("users.user.create", map[string]any{"name": "admin", "uid": 2001})
	e.agent.SetError("smb.user.setpassword", "agent_error", "smbpasswd failed")
	if r := a.do("POST", "/api/v1/users/admin/nas", map[string]string{"password": goodPassword}); r.status < 500 {
		t.Errorf("link with Samba failing: %d %s", r.status, r.body)
	}
	if users(t, a)["admin"].NAS || lastParams(t, e, "users.user.delete") != `{"confirm_name":"admin","name":"admin"}` {
		t.Error("a failed link left the host account")
	}
	e.agent.SetResult("smb.user.setpassword", map[string]any{"name": "admin"})
	a.expect(201, a.do("POST", "/api/v1/users/admin/nas", map[string]string{"password": goodPassword}))
	if r := a.do("POST", "/api/v1/users/admin/nas", map[string]string{"password": goodPassword}); r.status != 409 || r.code() != "already_exists" {
		t.Errorf("linked twice: %d %s", r.status, r.body)
	}
	a.expect(201, a.do("POST", "/api/v1/groups", map[string]string{"name": "staff"}))
	a.expect(204, a.do("PATCH", "/api/v1/users/admin", map[string]any{"groups": []string{"staff"}}))
	if u := users(t, a)["admin"]; !u.NAS || u.Role != "admin" || strings.Join(u.Groups, ",") != "staff" {
		t.Errorf("linked admin: %+v", u)
	}
	if got := lastParams(t, e, "users.user.update"); got != `{"groups":["staff"],"name":"admin"}` {
		t.Errorf("admin groups on the host: %s", got)
	}

	// Deleting a user or a group takes it out of the shares and applies the configuration again.
	a.expect(201, a.do("PUT", "/api/v1/shares/Docs", map[string]any{"dataset": "tank/nas/docs", "rw": []any{user("alice")}, "ro": []any{group("family")}}))
	if r := a.do("POST", "/api/v1/users/alice/delete", map[string]string{"confirm_name": "alic"}); r.status != 400 {
		t.Errorf("wrong confirmation: %d", r.status)
	}
	a.expect(204, a.do("POST", "/api/v1/users/alice/delete", map[string]string{"confirm_name": "alice"}))
	a.expect(204, a.do("POST", "/api/v1/groups/family/delete", map[string]string{"confirm_name": "family"}))
	if got := lastParams(t, e, "smb.config.apply"); strings.Contains(got, "alice") || strings.Contains(got, "family") {
		t.Errorf("deleted accounts still in the model: %s", got)
	}
	if got := lastParams(t, e, "users.user.delete"); got != `{"confirm_name":"alice","name":"alice"}` {
		t.Errorf("users.user.delete params: %s", got)
	}
	if r := a.do("POST", "/api/v1/users/alice/delete", map[string]string{"confirm_name": "alice"}); r.status != 404 {
		t.Errorf("deleted twice: %d", r.status)
	}

	// A user who is not an administrator reads the shares, not the users, and changes nothing.
	v := e.viewer()
	v.expect(403, v.do("GET", "/api/v1/users", nil))
	v.expect(403, v.do("GET", "/api/v1/groups", nil))
	v.expect(403, v.do("GET", "/api/v1/shares/sessions", nil))
	v.expect(200, v.do("GET", "/api/v1/shares", nil))
	before := len(e.agent.Calls())
	for _, w := range [][2]string{
		{"POST", "/users"}, {"PATCH", "/users/x"}, {"POST", "/users/x/password"}, {"POST", "/users/x/nas"}, {"POST", "/users/x/delete"},
		{"POST", "/groups"}, {"POST", "/groups/x/delete"}, {"PUT", "/shares/x"}, {"DELETE", "/shares/x"},
		{"POST", "/shares/sessions/kill"}, {"PUT", "/nfs/exports"}, {"DELETE", "/nfs/exports?dataset=tank/x"},
		{"POST", "/system/reapply"},
	} {
		if r := v.do(w[0], "/api/v1"+w[1], map[string]string{}); r.status != 403 {
			t.Errorf("viewer %s %s: %d %s", w[0], w[1], r.status, r.body)
		}
	}
	if len(e.agent.Calls()) != before {
		t.Error("a refused request reached the agent")
	}
}

func session(user string, pid int) map[string]any {
	return map[string]any{"session_id": "s", "pid": pid, "user": user, "machine": "pc", "address": "192.168.10.9",
		"dialect": "SMB3_11", "encrypted": false, "signed": true, "connected_at": "2026-11-16T10:00:00Z", "shares": []string{"Docs"}}
}

func TestShares(t *testing.T) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	a.expect(201, a.do("POST", "/api/v1/users", map[string]any{"username": "alice", "password": goodPassword}))

	share := map[string]any{"dataset": "tank/nas/docs", "comment": "Family documents", "rw": []any{user("alice")},
		"recycle": true, "previous_versions": true}
	var res struct {
		Name     string `json:"name"`
		Prepared bool   `json:"prepared"`
	}
	a.expect(201, a.do("PUT", "/api/v1/shares/Docs", share)).into(t, &res)
	if res.Name != "Docs" || !res.Prepared {
		t.Errorf("create reply: %+v", res)
	}
	if got := lastParams(t, e, "smb.share.prepare"); got != `{"dataset":"tank/nas/docs","ro_group":"docs-ro","rw_group":"docs-rw"}` {
		t.Errorf("prepare params: %s", got)
	}
	var model struct {
		Shares []map[string]any `json:"shares"`
	}
	_ = json.Unmarshal([]byte(lastParams(t, e, "smb.config.apply")), &model)
	if len(model.Shares) != 1 || model.Shares[0]["name"] != "Docs" || model.Shares[0]["previous_versions"] != true ||
		norm(t, model.Shares[0]["rw_users"]) != `["alice"]` || model.Shares[0]["guest_group"] != nil {
		t.Errorf("model sent to the agent: %+v", model)
	}
	// A guest share names its read-only group, which the guest account joins on the host.
	share["guest"] = true
	a.expect(200, a.do("PUT", "/api/v1/shares/Docs", share))
	_ = json.Unmarshal([]byte(lastParams(t, e, "smb.config.apply")), &model)
	if len(model.Shares) != 1 || model.Shares[0]["guest"] != true || model.Shares[0]["guest_group"] != "docs-ro" {
		t.Errorf("guest share sent to the agent: %+v", model)
	}
	delete(share, "guest")

	// Replacing it (any case of the name) prepares nothing and keeps the name.
	share["read_only"] = true
	a.expect(200, a.do("PUT", "/api/v1/shares/docs", share)).into(t, &res)
	if res.Name != "Docs" || len(callsOf(e, "smb.share.prepare")) != 1 || shareNames(t, a) != "Docs(alice)" {
		t.Errorf("replace: %+v, shares %s", res, shareNames(t, a))
	}

	for name, bad := range map[string]map[string]any{
		"unknown user": {"dataset": "tank/nas/x", "rw": []any{user("ghost")}},
		"admin user":   {"dataset": "tank/nas/x", "ro": []any{user("admin")}},
		"unknown grp":  {"dataset": "tank/nas/x", "rw": []any{group("ghosts")}},
		"domain user":  {"dataset": "tank/nas/x", "rw": []any{map[string]string{"kind": "user", "source": "domain", "name": "alice"}}},
		"bare name":    {"dataset": "tank/nas/x", "rw": []any{"alice"}},
		"bad kind":     {"dataset": "tank/nas/x", "rw": []any{map[string]string{"kind": "machine", "source": "local", "name": "alice"}}},
		"twice":        {"dataset": "tank/nas/x", "rw": []any{user("alice")}, "ro": []any{user("alice")}},
		"old shape":    {"dataset": "tank/nas/x", "rw_users": []string{"alice"}},
		"pool root":    {"dataset": "tank"},
		"bad dataset":  {"dataset": "tank/../etc"},
	} {
		if r := a.do("PUT", "/api/v1/shares/x", bad); r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}

	// The host refuses the configuration: the database goes back to what the host has.
	e.agent.SetError("smb.config.apply", "exec_failed", "testparm failed: Error loading services.")
	if r := a.do("PUT", "/api/v1/shares/Photos", map[string]any{"dataset": "tank/nas/photos"}); r.status != 502 {
		t.Errorf("refused by the host: %d %s", r.status, r.body)
	}
	share["read_only"] = false
	share["comment"] = "changed"
	if r := a.do("PUT", "/api/v1/shares/Docs", share); r.status != 502 {
		t.Errorf("refused by the host: %d %s", r.status, r.body)
	}
	if r := a.do("DELETE", "/api/v1/shares/Docs", nil); r.status != 502 {
		t.Errorf("refused by the host: %d %s", r.status, r.body)
	}
	var list struct {
		Shares []struct {
			Name     string `json:"name"`
			ReadOnly bool   `json:"read_only"`
			Comment  string `json:"comment"`
		} `json:"shares"`
	}
	a.expect(200, a.do("GET", "/api/v1/shares", nil)).into(t, &list)
	if len(list.Shares) != 1 || !list.Shares[0].ReadOnly || list.Shares[0].Comment != "Family documents" {
		t.Errorf("after three refused changes: %+v", list.Shares)
	}
	e.agent.SetResult("smb.config.apply", map[string]any{"shares": 1, "reloaded": true})

	// A dataset with a share cannot be destroyed, whatever was previewed.
	e.agent.SetResult("zfs.dataset.list", map[string]any{"datasets": []any{ds("tank/nas", "/tank/nas", 100, nil), ds("tank/nas/docs", "/tank/nas/docs", 50, nil)}})
	var p struct {
		Shared  bool     `json:"shared"`
		Shares  []string `json:"shares"`
		Exports []string `json:"exports"`
	}
	a.expect(200, a.do("GET", "/api/v1/storage/datasets/destroy-preview?name=tank/nas", nil)).into(t, &p)
	if !p.Shared || strings.Join(p.Shares, ",") != "Docs" {
		t.Errorf("preview: %+v", p)
	}
	destroy := map[string]any{"name": "tank/nas", "confirm_name": "tank/nas", "recursive": true,
		"seen": map[string]any{"children": []string{"tank/nas/docs"}, "snapshots": 0}}
	if r := a.do("POST", "/api/v1/storage/datasets/destroy", destroy); r.status != 409 || r.code() != "in_use" {
		t.Errorf("destroy of a shared dataset: %d %s", r.status, r.body)
	}
	if len(callsOf(e, "zfs.dataset.destroy")) != 0 {
		t.Error("zfs.dataset.destroy reached the agent")
	}

	a.expect(204, a.do("POST", "/api/v1/shares/sessions/kill", map[string]int{"pid": 77}))
	a.expect(200, a.do("GET", "/api/v1/shares/sessions", nil))
	a.expect(204, a.do("DELETE", "/api/v1/shares/DOCS", nil))
	var gone []string
	for _, c := range callsOf(e, "users.group.delete") {
		gone = append(gone, norm(t, c.Params))
	}
	// Photos was refused by the host: its groups were taken away again at once.
	if strings.Join(gone, " ") != `{"confirm_name":"photos-rw","name":"photos-rw"} {"confirm_name":"photos-ro","name":"photos-ro"} {"confirm_name":"docs-rw","name":"docs-rw"} {"confirm_name":"docs-ro","name":"docs-ro"}` {
		t.Errorf("share groups deleted: %v", gone)
	}
	if got := lastParams(t, e, "smb.config.apply"); got != `{"shares":[]}` {
		t.Errorf("model after the delete: %s", got)
	}
	if r := a.do("DELETE", "/api/v1/shares/Docs", nil); r.status != 404 {
		t.Errorf("deleted twice: %d", r.status)
	}
	a.expect(204, a.do("POST", "/api/v1/storage/datasets/destroy", destroy))
}

func TestExports(t *testing.T) {
	e := newEnv(t, nil)
	e.setup()
	if _, err := e.db.Exec(`INSERT INTO system_kv (key, value) VALUES ('host_adopted', '1')`); err != nil { // the export below is this database's
		t.Fatal(err)
	}
	a := e.admin()
	e.agent.SetResult("nfs.exports.read", map[string]any{"installed": true, "exports": []any{
		map[string]any{"path": "/tank/media", "source": "/etc/exports", "line": 3, "default_options": []string{},
			"clients": []any{map[string]any{"client": "192.168.10.214", "options": []string{"rw", "all_squash"}}}},
		map[string]any{"path": "/tank/nas/docs", "source": "/etc/exports.d/ananas.exports", "line": 2, "default_options": []string{},
			"clients": []any{map[string]any{"client": "192.168.10.0/24", "options": []string{"rw"}}}},
	}})
	export := map[string]any{"dataset": "tank/nas/docs", "clients": []any{map[string]string{"client": "192.168.10.0/24", "access": "rw"}}}
	a.expect(200, a.do("PUT", "/api/v1/nfs/exports", export))
	if got := lastParams(t, e, "nfs.exports.apply"); got != `{"exports":[{"clients":[{"access":"rw","client":"192.168.10.0/24"}],"dataset":"tank/nas/docs","squash":"root"}]}` {
		t.Errorf("model sent to the agent: %s", got)
	}
	var list struct {
		Exports  []struct{ Dataset, Squash string } `json:"exports"`
		External []struct{ Path, Source string }    `json:"external"`
	}
	a.expect(200, a.do("GET", "/api/v1/nfs/exports", nil)).into(t, &list)
	if len(list.Exports) != 1 || list.Exports[0].Squash != "root" || len(list.External) != 1 || list.External[0].Path != "/tank/media" {
		t.Errorf("list: %+v", list)
	}
	for name, bad := range map[string]map[string]any{
		"no client": {"dataset": "tank/nas/x", "clients": []any{}},
		"pool root": {"dataset": "tank", "clients": export["clients"]},
		"host name": {"dataset": "tank/nas/x", "clients": []any{map[string]string{"client": "*.lan", "access": "rw"}}},
		"options":   {"dataset": "tank/nas/x", "clients": []any{map[string]string{"client": "10.0.0.1", "access": "rw,no_root_squash"}}},
	} {
		if r := a.do("PUT", "/api/v1/nfs/exports", bad); r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	a.expect(200, a.do("GET", "/api/v1/nfs/exports", nil)).into(t, &list)
	if len(list.Exports) != 1 {
		t.Errorf("a refused export was kept: %+v", list.Exports)
	}
	a.expect(204, a.do("POST", "/api/v1/system/reapply", nil))
	a.expect(204, a.do("DELETE", "/api/v1/nfs/exports?dataset=tank/nas/docs", nil))
	if got := lastParams(t, e, "nfs.exports.apply"); got != `{"exports":[]}` {
		t.Errorf("model after the delete: %s", got)
	}
	if r := a.do("DELETE", "/api/v1/nfs/exports?dataset=tank/nas/docs", nil); r.status != 404 {
		t.Errorf("deleted twice: %d", r.status)
	}
}

// The recovery command: the administrator is signed out and the first run opens again; other users stay.
func TestResetSetup(t *testing.T) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	a.expect(201, a.do("POST", "/api/v1/users", map[string]any{"username": "alice", "password": goodPassword}))
	if n, err := e.auth.ResetSetup(context.Background()); err != nil || n != 1 {
		t.Fatalf("ResetSetup: %d %v", n, err)
	}
	if r := a.do("GET", "/api/v1/users", nil); r.status != 401 {
		t.Errorf("the administrator is still signed in: %d", r.status)
	}
	var st struct {
		Needed bool `json:"setup_needed"`
	}
	c := e.newClient()
	c.expect(200, c.do("GET", "/api/v1/setup/status", nil)).into(t, &st)
	if !st.Needed {
		t.Error("the first run did not open again")
	}
	if needed, _ := e.auth.SetupNeeded(context.Background()); !needed {
		t.Error("SetupNeeded is false")
	}
	if u, err := e.auth.User(context.Background(), "alice"); err != nil || !u.NAS {
		t.Errorf("alice after the reset: %+v %v", u, err)
	}
}

func user(name string) map[string]string {
	return map[string]string{"kind": "user", "source": "local", "name": name}
}

func group(name string) map[string]string {
	return map[string]string{"kind": "group", "source": "local", "name": name}
}

// numbers come from counters that only grow; a share has two groups whose members are
// derived from its access list, and a change of membership ends the SMB sessions of that user.
func TestIDsAndShareGroups(t *testing.T) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	a.expect(201, a.do("POST", "/api/v1/groups", map[string]string{"name": "family"}))
	a.expect(201, a.do("POST", "/api/v1/users", map[string]any{"username": "alice", "password": goodPassword, "groups": []string{"family"}}))
	a.expect(201, a.do("POST", "/api/v1/users", map[string]any{"username": "bob", "password": goodPassword}))
	if got := norm(t, callsOf(e, "users.user.create")[1].Params); got != `{"name":"bob","uid":2001}` {
		t.Errorf("second user: %s", got)
	}
	if got := lastParams(t, e, "users.group.create"); got != `{"gid":2000,"name":"family"}` {
		t.Errorf("group: %s", got)
	}
	for _, name := range []string{"docs-rw", "x-ro"} {
		if r := a.do("POST", "/api/v1/groups", map[string]string{"name": name}); r.status != 400 {
			t.Errorf("group %s: %d", name, r.status)
		}
		if r := a.do("POST", "/api/v1/users", map[string]any{"username": name, "password": goodPassword}); r.status != 400 {
			t.Errorf("user %s: %d", name, r.status)
		}
	}
	for _, name := range []string{"1docs", "a.b", strings.Repeat("a", 29)} {
		if r := a.do("PUT", "/api/v1/shares/"+name, map[string]any{"dataset": "tank/nas/x"}); r.status != 400 {
			t.Errorf("share %s: %d", name, r.status)
		}
	}

	// alice writes through the group family, bob only reads.
	a.expect(201, a.do("PUT", "/api/v1/shares/Docs", map[string]any{"dataset": "tank/nas/docs",
		"rw": []any{group("family")}, "ro": []any{user("bob")}}))
	var created []string
	for _, c := range callsOf(e, "users.group.create") {
		created = append(created, norm(t, c.Params))
	}
	if got := strings.Join(created[1:], " "); !strings.Contains(got, `{"gid":2001,"name":"docs-rw"}`) || !strings.Contains(got, `{"gid":2002,"name":"docs-ro"}`) {
		t.Errorf("share groups: %s", got)
	}
	updates := map[string]string{}
	for _, c := range callsOf(e, "users.user.update") {
		var p struct {
			Name   string   `json:"name"`
			Groups []string `json:"groups"`
		}
		_ = json.Unmarshal(c.Params, &p)
		updates[p.Name] = strings.Join(p.Groups, ",")
	}
	if updates["alice"] != "docs-rw,family" || updates["bob"] != "docs-ro" {
		t.Errorf("memberships: %v", updates)
	}
	if r := a.do("PUT", "/api/v1/shares/Other", map[string]any{"dataset": "tank/nas/docs"}); r.status != 409 {
		t.Errorf("second share on one dataset: %d", r.status)
	}

	// bob is moved to read-write: his sessions end, alice keeps hers.
	e.agent.SetResult("smb.sessions.list", map[string]any{"sessions": []any{session("alice", 77), session("bob", 78)}})
	a.expect(200, a.do("PUT", "/api/v1/shares/Docs", map[string]any{"dataset": "tank/nas/docs",
		"rw": []any{group("family"), user("bob")}}))
	var killed []string
	for _, c := range callsOf(e, "smb.session.kill") {
		killed = append(killed, string(c.Params))
	}
	if strings.Join(killed, " ") != `{"pid":78}` {
		t.Errorf("sessions closed: %v", killed)
	}

	// Deleted numbers are never handed out again.
	a.expect(204, a.do("DELETE", "/api/v1/shares/Docs", nil))
	a.expect(204, a.do("POST", "/api/v1/users/bob/delete", map[string]string{"confirm_name": "bob"}))
	a.expect(201, a.do("POST", "/api/v1/users", map[string]any{"username": "carol", "password": goodPassword}))
	if got := lastParams(t, e, "users.user.create"); got != `{"name":"carol","uid":2002}` {
		t.Errorf("after a delete: %s", got)
	}
	a.expect(201, a.do("PUT", "/api/v1/shares/Docs", map[string]any{"dataset": "tank/nas/docs"}))
	if got := lastParams(t, e, "smb.share.prepare"); got != `{"dataset":"tank/nas/docs","ro_group":"docs-ro","rw_group":"docs-rw"}` {
		t.Errorf("prepare: %s", got)
	}
	if got := lastParams(t, e, "users.group.create"); got != `{"gid":2004,"name":"docs-ro"}` && got != `{"gid":2003,"name":"docs-rw"}` {
		t.Errorf("new share groups reuse numbers: %s", got)
	}
	// An all-squash export of a shared dataset maps the clients to the read-write group of the share.
	a.expect(200, a.do("PUT", "/api/v1/nfs/exports", map[string]any{"dataset": "tank/nas/docs", "squash": "all",
		"clients": []any{map[string]string{"client": "192.168.10.0/24", "access": "rw"}}}))
	if got := lastParams(t, e, "nfs.exports.apply"); !strings.Contains(got, `"group":"docs-rw"`) {
		t.Errorf("export model: %s", got)
	}
}
