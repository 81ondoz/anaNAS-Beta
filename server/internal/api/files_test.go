// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/jobs"
)

func init() { jobs.TrackEvery = 20 * time.Millisecond }

// signIn signs in a user without a second factor.
func (e *env) signIn(name, pw string) *client {
	e.t.Helper()
	c := e.newClient()
	var s struct {
		CSRF string `json:"csrf_token"`
	}
	c.expect(200, c.do("POST", "/api/v1/auth/login", map[string]string{"username": name, "password": pw, "code": ""})).into(e.t, &s)
	c.csrf = s.CSRF
	return c
}

// filesEnv has a share Team on tank/nas/team and alice, a user with a NAS account, signed in.
func filesEnv(t *testing.T) (*env, *client) {
	e := newEnv(t, nil)
	e.setup()
	a := e.admin()
	a.expect(201, a.do("POST", "/api/v1/users", map[string]any{"username": "alice", "password": goodPassword}))
	a.expect(201, a.do("PUT", "/api/v1/shares/Team", map[string]any{"dataset": "tank/nas/team", "rw": []any{user("alice")}}))
	return e, e.signIn("alice", goodPassword)
}

func TestFilesNeedANASAccountAndAShare(t *testing.T) {
	e, alice := filesEnv(t)
	var shares struct {
		Shares []struct{ Name string } `json:"shares"`
	}
	alice.expect(200, alice.do("GET", "/api/v1/files/shares", nil)).into(t, &shares)
	if len(shares.Shares) != 1 || shares.Shares[0].Name != "Team" {
		t.Fatalf("shares: %+v", shares)
	}
	alice.expect(200, alice.do("GET", "/api/v1/files/team/list?path=docs", nil))
	if got := lastParams(t, e, "fs.list"); got != `{"account":"alice","dataset":"tank/nas/team","path":"docs"}` {
		t.Fatalf("fs.list params: %s", got)
	}
	if r := alice.do("GET", "/api/v1/files/Nope/list?path=", nil); r.status != 404 {
		t.Fatalf("unknown share: %d", r.status)
	}
	v := e.viewer() // a web user without a NAS account
	if r := v.do("GET", "/api/v1/files/shares", nil); r.status != 403 || r.code() != "no_nas_account" {
		t.Fatalf("shares without a NAS account: %d %s", r.status, r.body)
	}
	if r := v.do("GET", "/api/v1/files/Team/list?path=", nil); r.status != 403 || r.code() != "no_nas_account" {
		t.Fatalf("user without a NAS account: %d %s", r.status, r.body)
	}
	if r := alice.do("GET", "/api/v1/storage/datasets", nil); r.status != 200 {
		t.Logf("storage.read is a user capability: %d", r.status)
	}
	// The agent refusal (a permission the account lacks) reaches the user as 403.
	e.agent.SetError("fs.list", "forbidden", "permission denied")
	if r := alice.do("GET", "/api/v1/files/Team/list?path=", nil); r.status != 403 {
		t.Fatalf("forbidden by the host: %d", r.status)
	}
}

func TestUploadIsStreamedToTheAgent(t *testing.T) {
	e, alice := filesEnv(t)
	id := strings.Repeat("0f", 16)
	r := alice.do("PUT", "/api/v1/files/Team/uploads/"+id+"?path=docs/a.bin&offset=0&final=false", []byte("hello "),
		"Content-Type", "application/octet-stream")
	alice.expect(200, r)
	alice.expect(200, alice.do("PUT", "/api/v1/files/Team/uploads/"+id+"?path=docs/a.bin&offset=6&final=true", []byte("world"),
		"Content-Type", "application/octet-stream"))
	if got := string(e.agent.Received("fs.write")); got != "hello world" {
		t.Fatalf("agent received %q", got)
	}
	if got := lastParams(t, e, "fs.write"); got != `{"account":"alice","dataset":"tank/nas/team","final":true,"offset":6,"overwrite":false,"path":"docs/a.bin","upload_id":"`+id+`"}` {
		t.Fatalf("fs.write params: %s", got)
	}
	alice.expect(200, alice.do("GET", "/api/v1/files/Team/uploads/"+id, nil))
	for _, bad := range []string{"/uploads/xyz?path=a&offset=0", "/uploads/" + id + "?path=a&offset=-1", "/uploads/" + id + "?offset=0"} {
		if r := alice.do("PUT", "/api/v1/files/Team"+bad, []byte("x"), "Content-Type", "application/octet-stream"); r.status != 400 {
			t.Errorf("%s: %d", bad, r.status)
		}
	}
	// Replacing a file needs a fresh confirmation.
	e.clock.Advance(6 * time.Minute)
	alice.expect(200, alice.do("PUT", "/api/v1/files/Team/uploads/"+id+"?path=a&offset=0&final=false&overwrite=true", []byte("x"),
		"Content-Type", "application/octet-stream")) // a chunk that is not the last replaces nothing
	if r := alice.do("PUT", "/api/v1/files/Team/uploads/"+id+"?path=a&offset=0&final=true&overwrite=true", []byte("x"),
		"Content-Type", "application/octet-stream"); r.code() != "confirmation_required" {
		t.Fatalf("overwrite without confirmation: %d %s", r.status, r.body)
	}
}

func download(t *testing.T, c *client, path string, header ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", c.e.url+path, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	checkContract(t, "GET", path, resp.StatusCode, resp.Header.Get("Content-Type"), data)
	return resp, string(data)
}

// User content never runs in the interface origin: an HTML or SVG file is always an attachment of
// type application/octet-stream with a sandbox policy, even when a preview is asked for.
func TestDownloadsCarryTheSandboxHeaders(t *testing.T) {
	e, alice := filesEnv(t)
	page := `<html><script>fetch("/api/v1/auth/session")</script></html>`
	e.agent.SetContent([]byte(page))
	for _, name := range []string{"evil.html", "evil.svg", "evil.htm", "evil.xhtml", "evil", "evil.PNG.html"} {
		e.agent.SetResult("fs.stat", map[string]any{"name": name, "type": "file", "size": len(page), "mtime": "2026-11-17T10:00:00Z", "mode": "0660"})
		resp, body := download(t, alice, "/api/v1/files/Team/download?inline=1&path="+name)
		h := resp.Header
		if resp.StatusCode != 200 || body != page || !strings.HasPrefix(h.Get("Content-Security-Policy"), "sandbox") ||
			h.Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") ||
			h.Get("Content-Type") != "application/octet-stream" {
			t.Errorf("%s: %d %v", name, resp.StatusCode, h)
		}
	}
	e.agent.SetResult("fs.stat", map[string]any{"name": "photo.png", "type": "file", "size": len(page), "mtime": "2026-11-17T10:00:00Z", "mode": "0660"})
	resp, _ := download(t, alice, "/api/v1/files/Team/download?inline=1&path=photo.png")
	if h := resp.Header; h.Get("Content-Type") != "image/png" || !strings.HasPrefix(h.Get("Content-Disposition"), "inline") ||
		!strings.HasPrefix(h.Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("inline image: %v", h)
	}
	resp, _ = download(t, alice, "/api/v1/files/Team/download?path=photo.png")
	if !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Errorf("without inline=1: %v", resp.Header)
	}
	resp, _ = download(t, alice, "/api/v1/files/Team/thumbnail?path=photo.png")
	if h := resp.Header; resp.StatusCode != 200 || h.Get("Content-Type") != "image/jpeg" || !strings.HasPrefix(h.Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("thumbnail: %d %v", resp.StatusCode, h)
	}
	// Without the version of the file the browser keeps it five minutes; with it, for weeks, and only for the
	// session that asked.
	if h := resp.Header; h.Get("Cache-Control") != "private, max-age=300" || h.Get("Vary") != "Cookie" {
		t.Errorf("thumbnail without a version: %v", h)
	}
	resp, _ = download(t, alice, "/api/v1/files/Team/thumbnail?path=photo.png&size=128&v=1z-abc")
	if h := resp.Header; resp.StatusCode != 200 || h.Get("Cache-Control") != "private, max-age=2592000, immutable" || h.Get("Vary") != "Cookie" {
		t.Errorf("thumbnail with a version: %d %v", resp.StatusCode, h)
	}
	if got := lastParams(t, e, "fs.thumbnail"); strings.Contains(got, "1z-abc") || !strings.Contains(got, `"size":128`) {
		t.Errorf("what the agent was asked: %s", got)
	}
	resp, _ = download(t, alice, "/api/v1/files/Team/thumbnail?path=photo.png&v="+strings.Repeat("v", 65))
	if h := resp.Header; resp.StatusCode != 200 || h.Get("Cache-Control") != "private, max-age=300" {
		t.Errorf("thumbnail with an overlong version: %d %v", resp.StatusCode, h)
	}
}

func TestDownloadRange(t *testing.T) {
	e, alice := filesEnv(t)
	e.agent.SetContent([]byte("0123456789"))
	e.agent.SetResult("fs.stat", map[string]any{"name": "n.txt", "type": "file", "size": 10, "mtime": "2026-11-17T10:00:00Z", "mode": "0660"})
	resp, body := download(t, alice, "/api/v1/files/Team/download?path=n.txt", "Range", "bytes=3-5")
	if resp.StatusCode != 206 || body != "345" || resp.Header.Get("Content-Range") != "bytes 3-5/10" {
		t.Fatalf("range: %d %q %v", resp.StatusCode, body, resp.Header)
	}
	if got := lastParams(t, e, "fs.read"); !strings.Contains(got, `"offset":3`) {
		t.Fatalf("the agent was not asked from the offset: %s", got)
	}
	resp, body = download(t, alice, "/api/v1/files/Team/download?path=n.txt", "Range", "bytes=-2")
	if resp.StatusCode != 206 || body != "89" {
		t.Fatalf("suffix range: %d %q", resp.StatusCode, body)
	}
	resp, body = download(t, alice, "/api/v1/files/Team/download?path=n.txt")
	if resp.StatusCode != 200 || body != "0123456789" || resp.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("whole file: %d %q", resp.StatusCode, body)
	}
}

// permanent deletion, emptying the recycle bin and overwriting moves need a password or code given
// in the last five minutes; a sign-in counts.
func TestDestructiveActionsNeedAFreshConfirmation(t *testing.T) {
	e, alice := filesEnv(t)
	del := map[string]any{"paths": []string{"docs/a.txt"}, "permanent": true}
	alice.expect(200, alice.do("POST", "/api/v1/files/Team/delete", del)) // just signed in
	e.clock.Advance(6 * time.Minute)
	for _, req := range []struct {
		path string
		body any
	}{
		{"/api/v1/files/Team/delete", del},
		{"/api/v1/files/Team/recycle/empty", nil},
		{"/api/v1/files/Team/move", map[string]any{"src": "a", "dst": "b", "overwrite": true}},
		{"/api/v1/files/Team/copy", map[string]any{"src": "a", "dst": "b", "overwrite": true}},
	} {
		if r := alice.do("POST", req.path, req.body); r.status != 403 || r.code() != "confirmation_required" {
			t.Errorf("%s: %d %s", req.path, r.status, r.body)
		}
	}
	// Moving to the recycle bin is not destructive.
	alice.expect(200, alice.do("POST", "/api/v1/files/Team/delete", map[string]any{"paths": []string{"docs/a.txt"}}))
	if r := alice.do("POST", "/api/v1/auth/confirm", map[string]string{"password": "wrong password!"}); r.status != 401 {
		t.Fatalf("wrong password: %d", r.status)
	}
	alice.expect(200, alice.do("POST", "/api/v1/auth/confirm", map[string]string{"password": goodPassword}))
	alice.expect(200, alice.do("POST", "/api/v1/files/Team/delete", del))
	alice.expect(200, alice.do("POST", "/api/v1/files/Team/recycle/empty", nil))
	var ev struct {
		Events []struct{ Type string } `json:"events"`
	}
	a := e.admin()
	a.expect(200, a.do("GET", "/api/v1/events?limit=50", nil)).into(t, &ev)
	found := map[string]bool{}
	for _, x := range ev.Events {
		found[x.Type] = true
	}
	if !found["files.deleted"] || !found["files.recycle_emptied"] {
		t.Errorf("events: %+v", ev.Events)
	}
	// The core destroys are guarded too; an administrator with a second factor confirms with a code.
	e.clock.Advance(6 * time.Minute)
	if r := a.do("POST", "/api/v1/snapshots/destroy", map[string]any{"snapshot": "tank/nas@x", "confirm_name": "tank/nas@x"}); r.code() != "confirmation_required" {
		t.Errorf("snapshot destroy: %d %s", r.status, r.body)
	}
}

func TestCopyIsAnAgentJobTrackedByTheBackend(t *testing.T) {
	e, alice := filesEnv(t)
	var job struct {
		ID, Kind, State string
	}
	alice.expect(202, alice.do("POST", "/api/v1/files/Team/copy", map[string]any{"src": "docs", "dst": "docs-copy"})).into(t, &job)
	if job.Kind != "files.copy" || job.State != "running" {
		t.Fatalf("job: %+v", job)
	}
	if got := lastParams(t, e, "fs.copy"); got != `{"account":"alice","dataset":"tank/nas/team","dst":"docs-copy","src":"docs"}` {
		t.Fatalf("fs.copy params: %s", got)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var j struct{ State string }
		r := alice.do("GET", "/api/v1/jobs/"+job.ID, nil)
		var wrap struct {
			Job json.RawMessage `json:"job"`
		}
		r.into(t, &wrap)
		_ = json.Unmarshal(wrap.Job, &j)
		if j.State == "succeeded" { // the default agent answer of jobs.status
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job state %s: %s", j.State, r.body)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(callsOf(e, "jobs.status")) == 0 {
		t.Fatal("the backend never asked the agent")
	}
}
