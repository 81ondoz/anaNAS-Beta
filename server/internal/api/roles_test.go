// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"bytes"
	"testing"

	"github.com/81ondoz/ananas/server/internal/jobs"
)

// Review L8 and role user sees only its own jobs and events, over HTTP and the WebSocket,
// and neither the adoption state nor the first-run assistant.
func TestRoleUserSeesItsOwn(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()
	v := e.viewer()
	for _, p := range []string{"/api/v1/system/adoption", "/api/v1/setup/assistant", "/api/v1/users", "/api/v1/groups",
		"/api/v1/shares/sessions"} {
		if r := v.do("GET", p, nil); r.status != 403 {
			t.Errorf("viewer GET %s: %d", p, r.status)
		}
	}
	a.expect(200, a.do("GET", "/api/v1/system/adoption", nil))

	// The viewer's socket hears its own events only and no job of the administrator.
	conn, _, err := v.dial()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if m := readWS(t, conn); m.Type != "hello" {
		t.Fatalf("first message: %+v", m)
	}
	writeWS(t, conn, `{"type":"subscribe","topics":["jobs","events"]}`)
	if m := readWS(t, conn); m.Type != "subscribed" {
		t.Fatalf("subscription reply: %+v", m)
	}
	var created struct {
		Job jobs.Job `json:"job"`
	}
	a.expect(202, a.do("POST", "/api/v1/jobs/dummy", map[string]int{"steps": 2, "step_ms": 1})).into(t, &created)
	e.admin() // an event of the administrator (its sign-in)
	v2 := e.newClient()
	v2.expect(200, v2.do("POST", "/api/v1/auth/login", map[string]string{"username": "viewer", "password": password, "code": ""}))
	// The first message the viewer gets is its own sign-in: nothing of the job or of the administrator before it.
	m := readWS(t, conn)
	if m.Topic != "events" || !bytes.Contains(m.Data, []byte(`"actor":"viewer"`)) {
		t.Fatalf("viewer received %s %s %s", m.Topic, m.Type, m.Data)
	}

	var jl struct {
		Jobs []jobs.Job `json:"jobs"`
	}
	v.expect(200, v.do("GET", "/api/v1/jobs", nil)).into(t, &jl)
	if len(jl.Jobs) != 0 {
		t.Errorf("viewer lists %d jobs of others", len(jl.Jobs))
	}
	if r := v.do("GET", "/api/v1/jobs/"+created.Job.ID, nil); r.status != 404 {
		t.Errorf("viewer reads the administrator's job: %d", r.status)
	}
	a.expect(200, a.do("GET", "/api/v1/jobs/"+created.Job.ID, nil))
	var ev struct {
		Events []struct{ Actor string } `json:"events"`
	}
	v.expect(200, v.do("GET", "/api/v1/events", nil)).into(t, &ev)
	if len(ev.Events) == 0 {
		t.Fatal("viewer sees none of its own events")
	}
	for _, x := range ev.Events {
		if x.Actor != "viewer" {
			t.Errorf("viewer sees an event of %q", x.Actor)
		}
	}
}

// The Base edition has no account directory: a domain principal and a domain sign-in are refused.
func TestBaseRefusesDomainAccounts(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()
	r := a.do("PUT", "/api/v1/shares/Docs", map[string]any{"dataset": "tank/docs", "ro": []any{},
		"rw": []any{map[string]string{"kind": "group", "source": "domain", "name": `ANATEST\nas-staff`}}})
	if r.status != 400 || r.code() != "invalid_params" {
		t.Fatalf("domain principal in Base: %d %s", r.status, r.body)
	}
	c := e.newClient()
	if r := c.do("POST", "/api/v1/auth/login", map[string]string{"username": `ANATEST\alice`, "password": password, "code": ""}); r.status != 401 {
		t.Fatalf("domain sign-in in Base: %d %s", r.status, r.body)
	}
}
