// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/81ondoz/ananas/agent/agenttest"
)

// callsOf returns the audited calls of one operation.
func callsOf(e *env, op string) []agenttest.Call {
	var out []agenttest.Call
	for _, c := range e.agent.Calls() {
		if c.Op == op {
			out = append(out, c)
		}
	}
	return out
}

// norm gives JSON a canonical form, so that the key order does not matter.
func norm(t *testing.T, v any) string {
	t.Helper()
	raw, ok := v.(json.RawMessage)
	if !ok {
		var err error
		if raw, err = json.Marshal(v); err != nil {
			t.Fatal(err)
		}
	}
	var x any
	if err := json.Unmarshal(raw, &x); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(x)
	return string(out)
}

// wantCall checks that the operation was called exactly once with exactly these parameters.
func wantCall(t *testing.T, e *env, op string, params any) {
	t.Helper()
	got := callsOf(e, op)
	if len(got) != 1 || norm(t, got[0].Params) != norm(t, params) {
		t.Fatalf("%s: calls %d, params %s, want %s", op, len(got), func() string {
			if len(got) == 0 {
				return "-"
			}
			return string(got[0].Params)
		}(), norm(t, params))
	}
}

// writeOps are the agent operations that change the host.
var writeOps = []string{"zfs.pool.create", "zfs.pool.attach", "zfs.pool.replace", "zfs.pool.scrub.start",
	"zfs.pool.scrub.stop", "zfs.dataset.create", "zfs.dataset.update", "zfs.dataset.destroy",
	"zfs.snapshot.create", "zfs.snapshot.destroy", "zfs.snapshot.rollback", "zfs.snapshot.clone"}

func writeCalls(e *env) (n int) {
	for _, op := range writeOps {
		n += len(callsOf(e, op))
	}
	return n
}

func hasEvent(t *testing.T, c *client, kind string) {
	t.Helper()
	r := c.expect(200, c.do("GET", "/api/v1/events?limit=200", nil))
	if !bytes.Contains(r.body, []byte(`"kind":"`+kind+`"`)) {
		t.Fatalf("event %s missing: %s", kind, r.body)
	}
}

func ds(name, mount string, used int, extra map[string]any) map[string]any {
	d := map[string]any{
		"name": name, "pool": strings.SplitN(name, "/", 2)[0], "type": "filesystem", "used_bytes": used,
		"available_bytes": 1 << 30, "referenced_bytes": used, "mountpoint": mount, "mounted": true,
		"compression": "lz4", "compress_ratio": 1.0, "record_size_bytes": 131072, "quota_bytes": 0,
		"refquota_bytes": 0, "reservation_bytes": 0, "encryption": "off", "key_status": nil, "readonly": false,
		"atime": "on", "sharenfs": "off", "sharesmb": "off", "origin": nil, "created": 1700000000,
	}
	for k, v := range extra {
		d[k] = v
	}
	return d
}

func snap(dataset, name string, created int) map[string]any {
	return map[string]any{"name": dataset + "@" + name, "dataset": dataset, "snapshot": name, "used_bytes": 0,
		"referenced_bytes": 0, "created": created, "holds": 0}
}

func TestStorageRoles(t *testing.T) {
	e := newEnv(t, nil)
	v := e.viewer()
	for _, p := range []string{"/storage/free-disks", "/storage/datasets", "/storage/datasets?root=testpool",
		"/storage/datasets/destroy-preview?name=testpool", "/snapshots?dataset=testpool",
		"/snapshots/rollback-preview?snapshot=testpool@x", "/snapshots/policies"} {
		r := v.do("GET", "/api/v1"+p, nil)
		if r.status == 403 || r.status == 401 || r.status >= 500 {
			t.Errorf("viewer GET %s: %d %s", p, r.status, r.body)
		}
	}
	v.expect(200, v.do("GET", "/api/v1/storage/free-disks", nil))
	v.expect(200, v.do("GET", "/api/v1/snapshots/policies", nil))

	before := len(e.agent.Calls())
	for _, w := range [][3]string{
		{"POST", "/storage/pools", `{"name":"p","layout":"single","disks":["a"]}`},
		{"POST", "/storage/pools/tank/attach", `{"device":"a","disk":"b"}`},
		{"POST", "/storage/pools/tank/replace", `{"device":"a","disk":"b"}`},
		{"POST", "/storage/pools/tank/scrub", ``},
		{"DELETE", "/storage/pools/tank/scrub", ``},
		{"POST", "/storage/datasets", `{"name":"tank/x"}`},
		{"PATCH", "/storage/datasets", `{"name":"tank/x","properties":{"atime":"off"}}`},
		{"POST", "/storage/datasets/destroy", `{"name":"tank/x","confirm_name":"tank/x","recursive":false,"seen":{"children":[],"snapshots":0}}`},
		{"POST", "/snapshots", `{"dataset":"tank/x","name":"s"}`},
		{"POST", "/snapshots/destroy", `{"snapshot":"tank/x@s","confirm_name":"tank/x@s"}`},
		{"POST", "/snapshots/rollback", `{"snapshot":"tank/x@s","confirm_name":"tank/x@s","seen_newer":[]}`},
		{"POST", "/snapshots/clone", `{"snapshot":"tank/x@s","target":"tank/y"}`},
		{"PUT", "/snapshots/policies", `{"dataset":"tank/x","recursive":false,"enabled":true,"hourly":1,"daily":0,"weekly":0,"monthly":0}`},
		{"DELETE", "/snapshots/policies?dataset=tank/x", ``},
	} {
		var body any
		if w[2] != "" {
			body = []byte(w[2])
		}
		if r := v.do(w[0], "/api/v1"+w[1], body); r.status != 403 || r.code() != "forbidden" {
			t.Errorf("viewer %s %s: %d %s", w[0], w[1], r.status, r.body)
		}
	}
	if len(e.agent.Calls()) != before {
		t.Fatal("a refused request reached the agent")
	}
}

func TestStoragePools(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()

	e.agent.SetResult("zfs.disk.list", map[string]any{"disks": []map[string]any{{
		"id": "ata-X", "dev": "/dev/sdx", "size_bytes": 10, "model": nil, "serial": nil, "free": false, "reason": "partitioned",
		"contents": []any{}, "guests": []int{}, "wipe_blocker": nil}}})
	if r := a.expect(200, a.do("GET", "/api/v1/storage/free-disks", nil)); !bytes.Contains(r.body, []byte(`"partitioned"`)) {
		t.Fatalf("free-disks: %s", r.body)
	}

	r := a.expect(201, a.do("POST", "/api/v1/storage/pools",
		map[string]any{"name": "tank", "layout": "mirror", "disks": []string{"ata-A", "ata-B"}}))
	if !bytes.Contains(r.body, []byte(`"pool":`)) {
		t.Fatalf("create reply: %s", r.body)
	}
	wantCall(t, e, "zfs.pool.create", map[string]any{"name": "tank", "layout": "mirror", "disks": []string{"ata-A", "ata-B"}})
	hasEvent(t, a, "storage.pool.created")

	a.expect(204, a.do("POST", "/api/v1/storage/pools/tank/attach", map[string]string{"device": "ata-A", "disk": "ata-C"}))
	wantCall(t, e, "zfs.pool.attach", map[string]string{"pool": "tank", "device": "ata-A", "disk": "ata-C"})
	a.expect(204, a.do("POST", "/api/v1/storage/pools/tank/replace", map[string]string{"device": "ata-A", "disk": "ata-D"}))
	wantCall(t, e, "zfs.pool.replace", map[string]string{"pool": "tank", "device": "ata-A", "disk": "ata-D"})
	a.expect(204, a.do("POST", "/api/v1/storage/pools/tank/scrub", nil))
	wantCall(t, e, "zfs.pool.scrub.start", map[string]string{"pool": "tank"})
	a.expect(204, a.do("DELETE", "/api/v1/storage/pools/tank/scrub", nil))
	wantCall(t, e, "zfs.pool.scrub.stop", map[string]string{"pool": "tank"})
	for _, k := range []string{"storage.pool.attach", "storage.pool.replace", "storage.scrub.started", "storage.scrub.stopped"} {
		hasEvent(t, a, k)
	}

	// Strict bodies.
	n := writeCalls(e)
	for _, w := range [][2]string{
		{"/storage/pools", `{"name":"t","layout":"single","disks":["a"],"force":true}`},
		{"/storage/pools/tank/attach", `{"device":"a","disk":"b","force":true}`},
		{"/storage/pools/tank/replace", `{"device":"a"}`},
	} {
		if r := a.do("POST", "/api/v1"+w[0], []byte(w[1])); r.status != 400 {
			t.Errorf("%s: %d %s", w[0], r.status, r.body)
		}
	}
	if writeCalls(e) != n {
		t.Fatal("a malformed body reached the agent")
	}

	// Agent refusals keep their meaning.
	for _, c := range []struct {
		code   string
		status int
	}{{"already_exists", 409}, {"busy", 409}, {"disk_in_use", 409}, {"forbidden_pool", 403}, {"no_space", 507}, {"not_found", 404}} {
		for op, req := range map[string][2]string{
			"zfs.pool.create": {"POST /storage/pools", `{"name":"t","layout":"single","disks":["a"]}`},
			"zfs.pool.attach": {"POST /storage/pools/tank/attach", `{"device":"a","disk":"b"}`},
		} {
			e.agent.SetError(op, c.code, "refused")
			m := strings.SplitN(req[0], " ", 2)
			if r := a.do(m[0], "/api/v1"+m[1], []byte(req[1])); r.status != c.status || r.code() != c.code {
				t.Errorf("%s %s: %d %s", op, c.code, r.status, r.body)
			}
		}
	}
}

func TestStorageHostileNames(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()
	n := len(e.agent.Calls())

	for _, pool := range []string{"1bad", "-x", "a%20b", "a%3Bb", "a%24%28id%29", strings.Repeat("a", 300), "..", "a%2Fb"} {
		for _, req := range [][2]string{{"POST", "attach"}, {"POST", "replace"}} {
			r := a.do(req[0], "/api/v1/storage/pools/"+pool+"/"+req[1], map[string]string{"device": "a", "disk": "b"})
			if r.status != 400 && r.status != 404 {
				t.Errorf("pool %q %s: %d %s", pool, req[1], r.status, r.body)
			}
		}
		for _, m := range []string{"POST", "DELETE"} {
			if r := a.do(m, "/api/v1/storage/pools/"+pool+"/scrub", nil); r.status != 400 && r.status != 404 {
				t.Errorf("pool %q scrub %s: %d %s", pool, m, r.status, r.body)
			}
		}
	}
	bad := []string{"", "tank/../x", "tank/a b", "/tank", "tank//a", "tank/a;reboot", "tank/$(id)", "1tank", "tank/", strings.Repeat("a", 256)}
	post := func(path, body string) {
		t.Helper()
		if r := a.do("POST", "/api/v1"+path, []byte(body)); r.status != 400 || r.code() != "invalid_params" {
			t.Errorf("%s %s: %d %s", path, body, r.status, r.body)
		}
	}
	for _, name := range bad {
		q, _ := json.Marshal(name)
		post("/storage/datasets", `{"name":`+string(q)+`}`)
		post("/snapshots", `{"dataset":`+string(q)+`,"name":"s"}`)
		post("/snapshots/clone", `{"snapshot":"tank/a@s","target":`+string(q)+`}`)
		post("/storage/pools", `{"name":`+string(q)+`,"layout":"single","disks":["a"]}`)
	}
	for _, name := range []string{"", "a b", "a@b", "-x", "a/b", "a;b"} {
		q, _ := json.Marshal(name)
		post("/snapshots", `{"dataset":"tank/a","name":`+string(q)+`}`)
	}
	for _, s := range []string{"", "tank/a", "tank/a@", "@s", "tank/a@s@t", "tank/a@s b", "tank/../a@s", "tank/a@s;x"} {
		q, _ := json.Marshal(s)
		post("/snapshots/destroy", `{"snapshot":`+string(q)+`,"confirm_name":`+string(q)+`}`)
		post("/snapshots/rollback", `{"snapshot":`+string(q)+`,"confirm_name":`+string(q)+`,"seen_newer":[]}`)
		post("/snapshots/clone", `{"snapshot":`+string(q)+`,"target":"tank/b"}`)
	}
	post("/storage/pools", `{"name":"t","layout":"raid0","disks":["a"]}`)
	post("/storage/pools", `{"name":"t","layout":"single","disks":[]}`)
	post("/storage/pools", `{"name":"t","layout":"single","disks":["../etc/passwd"]}`)
	post("/storage/pools/tank/attach", `{"device":"a;b","disk":"c"}`)
	post("/storage/pools/tank/replace", `{"device":"a","disk":"/dev/sda"}`)
	post("/storage/datasets/destroy", `{"name":"tank/a b","confirm_name":"x","recursive":false,"seen":{"children":[],"snapshots":0}}`)

	for _, q := range []string{"/storage/datasets?root=tank/../x", "/storage/datasets/destroy-preview?name=",
		"/storage/datasets/destroy-preview?name=" + url.QueryEscape("a;b"), "/snapshots",
		"/snapshots?dataset=" + url.QueryEscape("x y"), "/snapshots/rollback-preview?snapshot=tank/a",
		"/snapshots/rollback-preview?snapshot=" + url.QueryEscape("tank/a@s;x")} {
		if r := a.do("GET", "/api/v1"+q, nil); r.status != 400 {
			t.Errorf("GET %s: %d %s", q, r.status, r.body)
		}
	}
	if len(e.agent.Calls()) != n {
		t.Fatalf("hostile input reached the agent: %v", e.agent.Calls()[n:])
	}
}

func TestStorageDatasets(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()

	e.agent.SetResult("zfs.dataset.list", map[string]any{"datasets": []any{ds("tank", "/tank", 1, nil)}})
	a.expect(200, a.do("GET", "/api/v1/storage/datasets", nil))
	wantCall(t, e, "zfs.dataset.list", map[string]any{})
	a.expect(200, a.do("GET", "/api/v1/storage/datasets?root=tank/nas", nil))
	if c := callsOf(e, "zfs.dataset.list"); norm(t, c[1].Params) != `{"root":"tank/nas"}` {
		t.Fatalf("root not passed: %s", c[1].Params)
	}

	props := map[string]any{"compression": "zstd", "quota_bytes": 1 << 30}
	a.expect(201, a.do("POST", "/api/v1/storage/datasets", map[string]any{"name": "tank/nas", "properties": props}))
	a.expect(201, a.do("POST", "/api/v1/storage/datasets", map[string]any{"name": "tank/plain"}))
	if c := callsOf(e, "zfs.dataset.create"); len(c) != 2 ||
		norm(t, c[0].Params) != norm(t, map[string]any{"name": "tank/nas", "properties": props}) ||
		norm(t, c[1].Params) != `{"name":"tank/plain"}` {
		t.Fatalf("create calls: %+v", c)
	}
	hasEvent(t, a, "storage.dataset.created")

	a.expect(200, a.do("PATCH", "/api/v1/storage/datasets", map[string]any{"name": "tank/nas", "properties": map[string]any{"atime": "off"}}))
	if c := callsOf(e, "zfs.dataset.update"); len(c) != 1 || norm(t, c[0].Params) != `{"name":"tank/nas","properties":{"atime":"off"}}` {
		t.Fatalf("update call: %+v", c)
	}
	hasEvent(t, a, "storage.dataset.updated")

	if r := a.do("POST", "/api/v1/storage/datasets", []byte(`{"name":"tank/x","mountpoint":"/etc"}`)); r.status != 400 {
		t.Errorf("unknown member: %d", r.status)
	}
	// Unknown properties are refused by the agent contract and come back as 400.
	if r := a.do("POST", "/api/v1/storage/datasets", []byte(`{"name":"tank/x","properties":{"mountpoint":"/etc"}}`)); r.status != 400 {
		t.Errorf("unknown property: %d %s", r.status, r.body)
	}
	e.agent.SetError("zfs.dataset.create", "already_exists", "exists")
	if r := a.do("POST", "/api/v1/storage/datasets", map[string]string{"name": "tank/nas"}); r.status != 409 || r.code() != "already_exists" {
		t.Errorf("exists: %d %s", r.status, r.body)
	}
	e.agent.SetError("zfs.dataset.create", "forbidden_pool", "no")
	if r := a.do("POST", "/api/v1/storage/datasets", map[string]string{"name": "other/x"}); r.status != 403 {
		t.Errorf("forbidden pool: %d", r.status)
	}
}

func TestStorageDestroy(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()
	e.agent.SetResult("zfs.dataset.list", map[string]any{"datasets": []any{
		ds("tank/nas", "/tank/nas", 300, nil),
		ds("tank/nas/photos", "/tank/nas/photos", 200, nil),
		ds("tank/nas/docs", "/tank/nas/docs", 100, nil),
		ds("tank/nasty", "/tank/nasty", 5, map[string]any{"sharenfs": "on"}), // a sibling, not a child
	}})
	e.agent.SetResult("zfs.snapshot.list", map[string]any{"snapshots": []any{
		snap("tank/nas", "a", 1), snap("tank/nas/photos", "b", 2), snap("tank/nasty", "c", 3),
	}})
	e.agent.SetResult("nfs.exports.read", map[string]any{"installed": true, "exports": []any{}})

	type preview struct {
		Name      string   `json:"name"`
		Used      int      `json:"used_bytes"`
		Children  []string `json:"children"`
		Snapshots int      `json:"snapshots"`
		Shared    bool     `json:"shared"`
	}
	var p preview
	a.expect(200, a.do("GET", "/api/v1/storage/datasets/destroy-preview?name=tank/nas", nil)).into(t, &p)
	if p.Name != "tank/nas" || p.Used != 300 || strings.Join(p.Children, ",") != "tank/nas/photos,tank/nas/docs" || p.Snapshots != 2 || p.Shared {
		t.Fatalf("preview: %+v", p)
	}
	if c := callsOf(e, "zfs.snapshot.list"); len(c) != 1 || norm(t, c[0].Params) != `{"dataset":"tank/nas","recursive":true}` {
		t.Fatalf("snapshot list params: %+v", c)
	}
	if r := a.do("GET", "/api/v1/storage/datasets/destroy-preview?name=tank/missing", nil); r.status != 404 {
		t.Errorf("missing dataset: %d %s", r.status, r.body)
	}

	// Shared through the dataset property.
	a.expect(200, a.do("GET", "/api/v1/storage/datasets/destroy-preview?name=tank/nasty", nil)).into(t, &p)
	if !p.Shared {
		t.Error("sharenfs=on not seen as shared")
	}
	// Shared only through /etc/exports: the export is below the dataset mountpoint, or on it.
	for _, path := range []string{"/tank/nas/photos", "/tank/nas", "/tank/nas/photos/sub"} {
		e.agent.SetResult("nfs.exports.read", map[string]any{"installed": true, "exports": []any{map[string]any{
			"path": path, "source": "/etc/exports", "line": 1, "default_options": []string{}, "clients": []any{}}}})
		a.expect(200, a.do("GET", "/api/v1/storage/datasets/destroy-preview?name=tank/nas", nil)).into(t, &p)
		if !p.Shared {
			t.Errorf("export %s not seen as shared", path)
		}
	}
	e.agent.SetResult("nfs.exports.read", map[string]any{"installed": true, "exports": []any{map[string]any{
		"path": "/tank/nasty/x", "source": "/etc/exports", "line": 1, "default_options": []string{}, "clients": []any{}}}})
	a.expect(200, a.do("GET", "/api/v1/storage/datasets/destroy-preview?name=tank/nas", nil)).into(t, &p)
	if p.Shared {
		t.Error("an export of a sibling made the dataset shared")
	}
	// A failing nfs.exports.read does not fail the preview.
	e.agent.SetError("nfs.exports.read", "internal", "boom")
	a.expect(200, a.do("GET", "/api/v1/storage/datasets/destroy-preview?name=tank/nas", nil))

	// Destroy.
	seen := map[string]any{"children": []string{"tank/nas/photos", "tank/nas/docs"}, "snapshots": 2}
	body := func(mod func(map[string]any)) map[string]any {
		b := map[string]any{"name": "tank/nas", "confirm_name": "tank/nas", "recursive": true, "seen": seen}
		if mod != nil {
			mod(b)
		}
		return b
	}
	for name, s := range map[string]map[string]any{
		"children differ":  {"children": []string{"tank/nas/photos"}, "snapshots": 2},
		"snapshots differ": {"children": []string{"tank/nas/photos", "tank/nas/docs"}, "snapshots": 1},
		"both empty":       {"children": []string{}, "snapshots": 0},
	} {
		r := a.do("POST", "/api/v1/storage/datasets/destroy", body(func(b map[string]any) { b["seen"] = s }))
		if r.status != 409 || r.code() != "changed" {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	if r := a.do("POST", "/api/v1/storage/datasets/destroy", body(func(b map[string]any) { delete(b, "seen") })); r.status != 400 {
		t.Errorf("no seen: %d %s", r.status, r.body)
	}
	if r := a.do("POST", "/api/v1/storage/datasets/destroy", body(func(b map[string]any) { b["name"] = "tank/gone" })); r.status != 404 {
		t.Errorf("missing: %d %s", r.status, r.body)
	}
	if len(callsOf(e, "zfs.dataset.destroy")) != 0 {
		t.Fatal("destroy reached the agent although the user confirmed something else")
	}

	// confirm_name goes to the agent untouched; it decides.
	a.expect(204, a.do("POST", "/api/v1/storage/datasets/destroy", body(func(b map[string]any) { b["confirm_name"] = "tank/nas " })))
	wantCall(t, e, "zfs.dataset.destroy", map[string]any{"name": "tank/nas", "confirm_name": "tank/nas ", "recursive": true})
	hasEvent(t, a, "storage.dataset.destroyed")
	e.agent.SetError("zfs.dataset.destroy", "invalid_params", "confirm_name does not match")
	if r := a.do("POST", "/api/v1/storage/datasets/destroy", body(nil)); r.status != 400 {
		t.Errorf("agent refusal: %d %s", r.status, r.body)
	}
}

func TestSnapshots(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()

	list := []any{
		snap("tank/nas", "old", 100),
		snap("tank/nas", "ananas-daily-20260101-0000", 200),
		snap("tank/nas", "ananas-hourly-20260101-0000", 200), // same second, later in the list: newer
		snap("tank/nas", "last", 300),
	}
	e.agent.SetResult("zfs.snapshot.list", map[string]any{"snapshots": list})
	a.expect(200, a.do("GET", "/api/v1/snapshots?dataset=tank/nas&recursive=true", nil))
	wantCall(t, e, "zfs.snapshot.list", map[string]any{"dataset": "tank/nas", "recursive": true})

	var pv struct {
		Snapshot string   `json:"snapshot"`
		Newer    []string `json:"newer"`
	}
	const target = "tank/nas@ananas-daily-20260101-0000"
	a.expect(200, a.do("GET", "/api/v1/snapshots/rollback-preview?snapshot="+target, nil)).into(t, &pv)
	want := []string{"tank/nas@ananas-hourly-20260101-0000", "tank/nas@last"}
	if pv.Snapshot != target || strings.Join(pv.Newer, ",") != strings.Join(want, ",") {
		t.Fatalf("preview: %+v", pv)
	}
	a.expect(200, a.do("GET", "/api/v1/snapshots/rollback-preview?snapshot=tank/nas@last", nil)).into(t, &pv)
	if len(pv.Newer) != 0 || pv.Newer == nil {
		t.Fatalf("newest snapshot: %+v (newer must be an empty array)", pv)
	}
	if r := a.do("GET", "/api/v1/snapshots/rollback-preview?snapshot=tank/nas@nope", nil); r.status != 404 {
		t.Errorf("missing snapshot: %d", r.status)
	}

	// Rollback: changed list, then the real thing.
	roll := func(snapshot string, seen []string) reply {
		return a.do("POST", "/api/v1/snapshots/rollback",
			map[string]any{"snapshot": snapshot, "confirm_name": snapshot, "seen_newer": seen})
	}
	for name, seen := range map[string][]string{
		"fewer": {"tank/nas@last"}, "empty": {}, "other": {"tank/nas@last", "tank/nas@x"},
		"order": {"tank/nas@last", "tank/nas@ananas-hourly-20260101-0000"},
	} {
		if r := roll(target, seen); r.status != 409 || r.code() != "changed" {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	if r := a.do("POST", "/api/v1/snapshots/rollback", []byte(`{"snapshot":"`+target+`","confirm_name":"`+target+`"}`)); r.status != 400 {
		t.Errorf("no seen_newer: %d", r.status)
	}
	if len(callsOf(e, "zfs.snapshot.rollback")) != 0 {
		t.Fatal("rollback reached the agent although the list changed")
	}
	a.expect(204, roll(target, want))
	a.expect(204, roll("tank/nas@last", []string{}))
	if c := callsOf(e, "zfs.snapshot.rollback"); len(c) != 2 ||
		norm(t, c[0].Params) != norm(t, map[string]any{"snapshot": target, "confirm_name": target, "destroy_newer": true}) ||
		norm(t, c[1].Params) != norm(t, map[string]any{"snapshot": "tank/nas@last", "confirm_name": "tank/nas@last", "destroy_newer": false}) {
		t.Fatalf("rollback calls: %+v", c)
	}
	hasEvent(t, a, "snapshot.rolledback")

	a.expect(201, a.do("POST", "/api/v1/snapshots", map[string]any{"dataset": "tank/nas", "name": "manual", "recursive": true}))
	wantCall(t, e, "zfs.snapshot.create", map[string]any{"dataset": "tank/nas", "name": "manual", "recursive": true})
	a.expect(204, a.do("POST", "/api/v1/snapshots/destroy", map[string]any{"snapshot": "tank/nas@old", "confirm_name": "tank/nas@old"}))
	wantCall(t, e, "zfs.snapshot.destroy", map[string]any{"snapshot": "tank/nas@old", "confirm_name": "tank/nas@old"})
	a.expect(201, a.do("POST", "/api/v1/snapshots/clone", map[string]any{"snapshot": "tank/nas@old", "target": "tank/copy"}))
	wantCall(t, e, "zfs.snapshot.clone", map[string]any{"snapshot": "tank/nas@old", "target": "tank/copy"})
	for _, k := range []string{"snapshot.created", "snapshot.destroyed", "snapshot.cloned"} {
		hasEvent(t, a, k)
	}

	if r := a.do("POST", "/api/v1/snapshots", []byte(`{"dataset":"tank/nas","name":"x","hold":true}`)); r.status != 400 {
		t.Errorf("unknown member: %d", r.status)
	}
	e.agent.SetError("zfs.snapshot.create", "already_exists", "exists")
	if r := a.do("POST", "/api/v1/snapshots", map[string]any{"dataset": "tank/nas", "name": "manual"}); r.status != 409 || r.code() != "already_exists" {
		t.Errorf("exists: %d %s", r.status, r.body)
	}
	e.agent.SetError("zfs.snapshot.destroy", "busy", "held")
	if r := a.do("POST", "/api/v1/snapshots/destroy", map[string]any{"snapshot": "tank/nas@old", "confirm_name": "tank/nas@old"}); r.status != 409 || r.code() != "busy" {
		t.Errorf("busy: %d %s", r.status, r.body)
	}
}

func TestSnapshotPolicies(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()
	var out struct {
		Policies []map[string]any `json:"policies"`
	}
	a.expect(200, a.do("GET", "/api/v1/snapshots/policies", nil)).into(t, &out)
	if out.Policies == nil || len(out.Policies) != 0 {
		t.Fatalf("empty list: %+v", out)
	}
	p := map[string]any{"dataset": "tank/nas", "recursive": true, "enabled": true, "hourly": 24, "daily": 7, "weekly": 4, "monthly": 12}
	a.expect(200, a.do("PUT", "/api/v1/snapshots/policies", p))
	p["hourly"] = 12
	a.expect(200, a.do("PUT", "/api/v1/snapshots/policies", p))
	a.expect(200, a.do("GET", "/api/v1/snapshots/policies", nil)).into(t, &out)
	if len(out.Policies) != 1 || out.Policies[0]["hourly"] != float64(12) || out.Policies[0]["dataset"] != "tank/nas" {
		t.Fatalf("policies: %+v", out)
	}
	hasEvent(t, a, "snapshot.policy.saved")

	for name, mod := range map[string]func(map[string]any){
		"bad name":      func(m map[string]any) { m["dataset"] = "tank/a b" },
		"negative":      func(m map[string]any) { m["daily"] = -1 },
		"too many":      func(m map[string]any) { m["hourly"] = 100000 },
		"covered child": func(m map[string]any) { m["dataset"] = "tank/nas/photos"; m["recursive"] = false },
	} {
		q := map[string]any{"dataset": "tank/other", "recursive": false, "enabled": true, "hourly": 1, "daily": 1, "weekly": 1, "monthly": 1}
		mod(q)
		if r := a.do("PUT", "/api/v1/snapshots/policies", q); r.status != 400 || r.code() != "invalid_params" {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	if r := a.do("PUT", "/api/v1/snapshots/policies", []byte(`{"dataset":"tank/z","enabled":true,"extra":1}`)); r.status != 400 {
		t.Errorf("unknown member: %d", r.status)
	}

	a.expect(204, a.do("DELETE", "/api/v1/snapshots/policies?dataset=tank/nas", nil))
	a.expect(204, a.do("DELETE", "/api/v1/snapshots/policies?dataset=tank/nas", nil)) // already gone
	if r := a.do("DELETE", "/api/v1/snapshots/policies", nil); r.status != 400 {
		t.Errorf("no dataset: %d", r.status)
	}
	hasEvent(t, a, "snapshot.policy.deleted")
	a.expect(200, a.do("GET", "/api/v1/snapshots/policies", nil)).into(t, &out)
	if len(out.Policies) != 0 {
		t.Fatalf("not deleted: %+v", out)
	}
}
