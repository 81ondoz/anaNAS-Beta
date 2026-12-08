// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"github.com/81ondoz/ananas/agent/agenttest"
	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/api"
	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/backup"
	"github.com/81ondoz/ananas/server/internal/certs"
	"github.com/81ondoz/ananas/server/internal/cloudsync"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/files"
	"github.com/81ondoz/ananas/server/internal/guard"
	"github.com/81ondoz/ananas/server/internal/hub"
	"github.com/81ondoz/ananas/server/internal/jobs"
	"github.com/81ondoz/ananas/server/internal/metrics"
	"github.com/81ondoz/ananas/server/internal/notifications"
	"github.com/81ondoz/ananas/server/internal/pve"
	"github.com/81ondoz/ananas/server/internal/pve/pvetest"
	"github.com/81ondoz/ananas/server/internal/reconcile"
	"github.com/81ondoz/ananas/server/internal/secrets"
	"github.com/81ondoz/ananas/server/internal/store"
	"github.com/81ondoz/ananas/server/internal/system"
	"github.com/81ondoz/ananas/web"
)

const (
	setupToken = "test-setup-token"
	password   = "correct horse battery"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// env is a complete backend wired to a simulated agent and a simulated Proxmox API.
type env struct {
	t      *testing.T
	url    string
	server *httptest.Server
	agent  *agenttest.Agent
	pve    *pvetest.Server
	auth   *auth.Service
	clock  *clock
	secret string // TOTP secret of the administrator, once set up
	db     *sql.DB
	ac     *agentclient.Client
	events *eventlog.Log
	cloud  *cloudsync.Service
	notify *notifications.Service
	system *system.Service
	certs  *certs.Manager
	backup *backup.Service
	guard  *guard.Service
	logs   *syncBuffer // everything the backend logged
}

// testStatic stands in for the built frontend: the page and the script with their precompressed variants (the
// gzip ones are real, since the test client asks for gzip by itself; the brotli ones are only told apart), the
// icon without.
var testStatic fs.FS = fstest.MapFS{
	"index.html":       {Data: []byte(testIndex)},
	"index.html.gz":    {Data: gzipped(testIndex)},
	"index.html.br":    {Data: []byte("br of index.html")},
	"favicon.svg":      {Data: []byte("<svg/>")},
	"assets/app.js":    {Data: []byte(testScript)},
	"assets/app.js.gz": {Data: gzipped(testScript)},
	"assets/app.js.br": {Data: []byte("br of app.js")},
}

const (
	testIndex  = "<!doctype html><title>anaNAS</title>"
	testScript = "console.log(1)"
)

func gzipped(s string) []byte {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = w.Write([]byte(s))
	_ = w.Close()
	return b.Bytes()
}

// devListen is set only by TestDevServer: the backend then listens on that address, uses the real clock and
// serves the real frontend.
var devListen string

// diskCache is the Deps.DiskCache of the next environment.
var diskCache time.Duration

// client is one browser: its own cookie jar and CSRF token.
type client struct {
	e    *env
	http *http.Client
	csrf string
	host string // the Host header, when the browser uses a name
}

func newEnv(t *testing.T, limiter *auth.RateLimiter) *env {
	t.Helper()
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	db, err := store.Open(ctx, filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	box, err := secrets.LoadOrCreate(filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	// The fake clock starts now: the cookie jar of the test clients compares expiry dates with the real time.
	e := &env{t: t, db: db, clock: &clock{t: time.Now().UTC().Truncate(time.Second)}}
	now := e.clock.Now
	if devListen != "" {
		now = time.Now
	}
	e.auth = auth.New(db, box, auth.Options{
		Password: auth.PasswordParams{Time: 1, Memory: 64, Threads: 1}, Now: now, SetupToken: setupToken,
	})
	e.agent = agenttest.Start(t)
	e.pve = pvetest.Start(t)
	ac, err := agentclient.NewFromPEM(e.agent.URL, e.agent.CAPEM, e.agent.ClientCertPEM, e.agent.ClientKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := pve.NewFromSecret(pve.Config{URL: e.pve.URL, Node: pvetest.Node, TokenID: pvetest.TokenID},
		pvetest.Secret, e.pve.CAPEM)
	if err != nil {
		t.Fatal(err)
	}
	e.ac = ac
	h := hub.New()
	events := eventlog.New(db, h)
	rec := reconcile.New()
	jm := jobs.New(db, h, 2)
	api.RegisterJobs(jm, rec)
	jm.SetRemote(files.Remote{Agent: ac})
	e.events = events
	e.logs = &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.backup = backup.New(&backup.Service{DB: db, Agent: ac, Jobs: jm, Events: events, Logger: logger, Now: now, ListTTL: -1})
	e.cloud = cloudsync.New(&cloudsync.Service{DB: db, Agent: ac, Jobs: jm, Events: events, Box: box,
		KeyFile: filepath.Join(dir, "secret.key"), Version: "test", Now: now})
	e.notify = notifications.New(&notifications.Service{DB: db, Events: events, Box: box, Now: now,
		Retry: []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}})
	e.guard = guard.New(&guard.Service{DB: db, Agent: ac, Auth: e.auth, Jobs: jm, Events: events, Logger: logger, Now: now})
	e.system = system.New(&system.Service{DB: db, Agent: ac, Events: events, Box: box, Version: "0.10.0", Now: now})
	e.certs = &certs.Manager{DB: db, Box: box, Events: events, Now: now, Propagation: time.Millisecond,
		Logger: slog.New(slog.DiscardHandler)}
	if err := e.certs.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := jm.Start(ctx); err != nil {
		t.Fatal(err)
	}
	pump := &metrics.Pump{Agent: ac, Hub: h, Events: events, IntervalMS: 500, Retry: 20 * time.Millisecond}
	pumpDone := make(chan struct{})
	go func() { pump.Run(ctx); close(pumpDone) }()

	deps := api.Deps{
		Auth: e.auth, Agent: ac, PVE: pc, Jobs: jm, Hub: h, Events: events, Reconciler: rec,
		Version: "test", VMID: pvetest.VMID, Limiter: limiter,
		DB: db, Static: testStatic, MetricsHistory: pump.History, DiskCache: diskCache,
		Cloud: e.cloud, Notify: e.notify, System: e.system, Certs: e.certs, Backup: e.backup, Guard: e.guard, Logger: logger,
	}
	if devListen == "" {
		e.server = httptest.NewTLSServer(api.New(deps))
	} else {
		if dist := web.Dist(); dist != nil {
			deps.Static = dist
		}
		ln, err := net.Listen("tcp", devListen)
		if err != nil {
			t.Fatal(err)
		}
		e.server = httptest.NewUnstartedServer(api.New(deps))
		e.server.Listener.Close()
		e.server.Listener = ln
		e.server.StartTLS()
	}
	e.url = e.server.URL
	t.Cleanup(func() {
		e.server.CloseClientConnections()
		e.server.Close()
		cancel()
		jm.Wait()
		<-pumpDone
		db.Close()
	})
	return e
}

func (e *env) newClient() *client {
	jar, _ := cookiejar.New(nil)
	hc := e.server.Client()
	return &client{e: e, http: &http.Client{Transport: hc.Transport, Jar: jar}}
}

type reply struct {
	status int
	header http.Header
	body   []byte
}

func (r reply) code() string {
	var b struct {
		Error struct{ Code string } `json:"error"`
	}
	_ = json.Unmarshal(r.body, &b)
	return b.Error.Code
}

func (r reply) into(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
}

// do sends a request; a non-nil body is sent as JSON, and the CSRF token is added when the client has one.
func (c *client) do(method, path string, body any, header ...string) reply {
	c.e.t.Helper()
	var rd io.Reader
	if raw, ok := body.([]byte); ok {
		rd = bytes.NewReader(raw)
	} else if body != nil {
		data, _ := json.Marshal(body)
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.e.url+path, rd)
	if err != nil {
		c.e.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.csrf != "" {
		req.Header.Set(api.CSRFHeader, c.csrf)
	}
	if c.host != "" {
		req.Host = c.host
	}
	for i := 0; i+1 < len(header); i += 2 {
		if header[i+1] == "" {
			req.Header.Del(header[i])
		} else {
			req.Header.Set(header[i], header[i+1])
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	checkContract(c.e.t, method, path, resp.StatusCode, resp.Header.Get("Content-Type"), data)
	return reply{status: resp.StatusCode, header: resp.Header, body: data}
}

func (c *client) expect(status int, r reply) reply {
	c.e.t.Helper()
	if r.status != status {
		c.e.t.Fatalf("HTTP %d, want %d: %s", r.status, status, r.body)
	}
	return r
}

// setup runs the first run and leaves the administrator ready to sign in.
func (e *env) setup() {
	e.t.Helper()
	c := e.newClient()
	var enr struct {
		Secret string `json:"totp_secret"`
	}
	c.expect(200, c.do("POST", "/api/v1/setup/start",
		map[string]string{"setup_token": setupToken, "username": "admin", "password": password})).into(e.t, &enr)
	code, _ := auth.TOTPCode(enr.Secret, e.clock.Now())
	c.expect(200, c.do("POST", "/api/v1/setup/confirm", map[string]string{"setup_token": setupToken, "code": code}))
	e.secret = enr.Secret
}

// admin returns a signed-in administrator. Each sign-in uses a fresh TOTP time step.
func (e *env) admin() *client {
	e.t.Helper()
	if e.secret == "" {
		e.setup()
	}
	e.clock.Advance(31 * time.Second)
	c := e.newClient()
	code, _ := auth.TOTPCode(e.secret, e.clock.Now())
	var s struct {
		CSRF string `json:"csrf_token"`
	}
	c.expect(200, c.do("POST", "/api/v1/auth/login",
		map[string]string{"username": "admin", "password": password, "code": code})).into(e.t, &s)
	c.csrf = s.CSRF
	return c
}

// viewer returns a signed-in user with the read-only role.
func (e *env) viewer() *client {
	e.t.Helper()
	if _, err := e.auth.CreateUser(context.Background(), "viewer", password, auth.RoleUser); err != nil {
		e.t.Fatal(err)
	}
	c := e.newClient()
	var s struct {
		CSRF string `json:"csrf_token"`
	}
	c.expect(200, c.do("POST", "/api/v1/auth/login",
		map[string]string{"username": "viewer", "password": password, "code": ""})).into(e.t, &s)
	c.csrf = s.CSRF
	return c
}

func TestFirstRunAndTOTPLogin(t *testing.T) {
	e := newEnv(t, nil)
	c := e.newClient()

	var st struct {
		Needed bool `json:"setup_needed"`
	}
	c.expect(200, c.do("GET", "/api/v1/setup/status", nil)).into(t, &st)
	if !st.Needed {
		t.Fatal("setup not needed on a fresh installation")
	}
	if r := c.do("POST", "/api/v1/setup/start",
		map[string]string{"setup_token": "guess", "username": "admin", "password": password}); r.status != 403 || r.code() != "setup_token" {
		t.Fatalf("wrong setup token: %d %s", r.status, r.body)
	}
	if r := c.do("POST", "/api/v1/setup/start",
		map[string]string{"setup_token": setupToken, "username": "admin", "password": "short"}); r.status != 400 {
		t.Fatalf("weak password: %d %s", r.status, r.body)
	}
	var enr struct {
		Secret string `json:"totp_secret"`
		URI    string `json:"totp_uri"`
	}
	c.expect(200, c.do("POST", "/api/v1/setup/start",
		map[string]string{"setup_token": setupToken, "username": "admin", "password": password})).into(t, &enr)
	if !strings.HasPrefix(enr.URI, "otpauth://totp/anaNAS:admin?") {
		t.Fatalf("unexpected URI %q", enr.URI)
	}
	if r := c.do("POST", "/api/v1/setup/confirm", map[string]string{"setup_token": setupToken, "code": "000000"}); r.status != 400 || r.code() != "invalid_code" {
		t.Fatalf("wrong code: %d %s", r.status, r.body)
	}
	code, _ := auth.TOTPCode(enr.Secret, e.clock.Now())
	var done struct {
		Username string   `json:"username"`
		Codes    []string `json:"recovery_codes"`
	}
	c.expect(200, c.do("POST", "/api/v1/setup/confirm", map[string]string{"setup_token": setupToken, "code": code})).into(t, &done)
	if done.Username != "admin" || len(done.Codes) != 10 {
		t.Fatalf("confirm: %+v", done)
	}
	e.secret = enr.Secret
	c.expect(200, c.do("GET", "/api/v1/setup/status", nil)).into(t, &st)
	if st.Needed {
		t.Fatal("setup still needed")
	}
	if r := c.do("POST", "/api/v1/setup/start",
		map[string]string{"setup_token": setupToken, "username": "evil", "password": password}); r.status != 409 {
		t.Fatalf("second setup: %d %s", r.status, r.body)
	}

	// Sign-in: password and TOTP in one step, indistinguishable failures.
	e.clock.Advance(31 * time.Second)
	code, _ = auth.TOTPCode(enr.Secret, e.clock.Now())
	for name, body := range map[string]map[string]string{
		"wrong password": {"username": "admin", "password": "wrong password!", "code": code},
		"wrong code":     {"username": "admin", "password": password, "code": "000000"},
		"no code":        {"username": "admin", "password": password, "code": ""},
		"unknown user":   {"username": "nobody", "password": password, "code": code},
	} {
		r := c.do("POST", "/api/v1/auth/login", body)
		if r.status != 401 || r.code() != "invalid_credentials" || len(r.header.Values("Set-Cookie")) != 0 {
			t.Fatalf("%s: %d %s", name, r.status, r.body)
		}
	}
	if r := c.do("GET", "/api/v1/auth/session", nil); r.status != 401 {
		t.Fatalf("session without sign-in: %d", r.status)
	}
	r := c.expect(200, c.do("POST", "/api/v1/auth/login",
		map[string]string{"username": "admin", "password": password, "code": code}))
	cookie := r.header.Get("Set-Cookie")
	for _, attr := range []string{api.SessionCookie + "=", "HttpOnly", "Secure", "SameSite=Strict", "Path=/"} {
		if !strings.Contains(cookie, attr) {
			t.Fatalf("cookie %q lacks %s", cookie, attr)
		}
	}
	var sess struct {
		User struct{ Username, Role string } `json:"user"`
		CSRF string                          `json:"csrf_token"`
	}
	r.into(t, &sess)
	if sess.User.Username != "admin" || sess.User.Role != "admin" || sess.CSRF == "" {
		t.Fatalf("session: %+v", sess)
	}
	c.expect(200, c.do("GET", "/api/v1/auth/session", nil))

	// Sign-out needs the CSRF token, and ends the session on the server.
	if r := c.do("POST", "/api/v1/auth/logout", nil); r.status != 403 || r.code() != "csrf" {
		t.Fatalf("logout without CSRF token: %d %s", r.status, r.body)
	}
	c.csrf = sess.CSRF
	out := c.do("POST", "/api/v1/auth/logout", nil)
	c.expect(204, out)
	if got := out.header.Get("Clear-Site-Data"); got != `"cache"` { // what the browser kept goes too
		t.Errorf("Clear-Site-Data at sign-out: %q", got)
	}
	if r := c.do("GET", "/api/v1/auth/session", nil); r.status != 401 {
		t.Fatalf("session after sign-out: %d", r.status)
	}

	// A recovery code replaces the TOTP code once.
	e.clock.Advance(31 * time.Second)
	c.expect(200, c.do("POST", "/api/v1/auth/login",
		map[string]string{"username": "admin", "password": password, "code": done.Codes[0]}))
	if r := e.newClient().do("POST", "/api/v1/auth/login",
		map[string]string{"username": "admin", "password": password, "code": done.Codes[0]}); r.status != 401 {
		t.Fatalf("recovery code reused: %d", r.status)
	}

	// The event log recorded what happened, without the hostile names.
	e.newClient().do("POST", "/api/v1/auth/login",
		map[string]string{"username": "<script>alert(1)</script>", "password": password, "code": ""})
	a := e.admin()
	ev := a.expect(200, a.do("GET", "/api/v1/events", nil))
	for _, want := range []string{"auth.setup", "auth.login", "auth.login_failed", "auth.logout"} {
		if !bytes.Contains(ev.body, []byte(`"kind":"`+want+`"`)) {
			t.Fatalf("event %s missing: %s", want, ev.body)
		}
	}
	if bytes.Contains(ev.body, []byte("script")) {
		t.Fatal("hostile user name copied into the event log")
	}
}

func TestSessionProtection(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()
	token := a.csrf

	for _, path := range []string{"/api/v1/auth/session", "/api/v1/system/info", "/api/v1/storage/pools",
		"/api/v1/storage/disks", "/api/v1/jobs", "/api/v1/events", "/api/v1/ws"} {
		if r := e.newClient().do("GET", path, nil); r.status != 401 {
			t.Fatalf("%s without a session: %d", path, r.status)
		}
	}
	body := map[string]int{"steps": 1, "step_ms": 0}
	a.csrf = ""
	if r := a.do("POST", "/api/v1/jobs/dummy", body); r.status != 403 || r.code() != "csrf" {
		t.Fatalf("no CSRF token: %d %s", r.status, r.body)
	}
	a.csrf = "wrong"
	if r := a.do("POST", "/api/v1/jobs/dummy", body); r.status != 403 || r.code() != "csrf" {
		t.Fatalf("wrong CSRF token: %d %s", r.status, r.body)
	}
	a.csrf = token
	if r := a.do("POST", "/api/v1/jobs/dummy", body, "Origin", "https://evil.example"); r.status != 403 || r.code() != "cross_origin" {
		t.Fatalf("cross-origin request: %d %s", r.status, r.body)
	}
	a.expect(202, a.do("POST", "/api/v1/jobs/dummy", body, "Origin", e.url))

	// Strict bodies.
	if r := a.do("POST", "/api/v1/jobs/dummy", []byte(`{"steps":1,"extra":true}`)); r.status != 400 {
		t.Fatalf("unknown member: %d", r.status)
	}
	if r := a.do("POST", "/api/v1/jobs/dummy", []byte(`{"steps":1}{"steps":2}`)); r.status != 400 {
		t.Fatalf("two documents: %d", r.status)
	}
	if r := a.do("POST", "/api/v1/jobs/dummy", []byte(`{"steps":1}`), "Content-Type", "text/plain"); r.status != 415 {
		t.Fatalf("wrong content type: %d", r.status)
	}
	if r := a.do("POST", "/api/v1/jobs/dummy", []byte(`{"steps":100000}`)); r.status != 400 || r.code() != "invalid_params" {
		t.Fatalf("out of range: %d %s", r.status, r.body)
	}
	huge := append([]byte(`{"steps":1,"pad":"`), bytes.Repeat([]byte("a"), 2<<20)...)
	if r := a.do("POST", "/api/v1/jobs/dummy", append(huge, `"}`...)); r.status != 400 {
		t.Fatalf("huge body: %d", r.status)
	}

	// Responses carry the hardening headers and are never cached.
	r := a.do("GET", "/api/v1/auth/session", nil)
	for k, v := range map[string]string{"Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY"} {
		if r.header.Get(k) != v {
			t.Fatalf("header %s = %q", k, r.header.Get(k))
		}
	}
	if r := a.do("GET", "/api/v1/nothing", nil); r.status != 404 || r.code() != "not_found" {
		t.Fatalf("unknown route: %d %s", r.status, r.body)
	}
	if r := a.do("DELETE", "/api/v1/jobs", nil); r.status != 405 {
		t.Fatalf("wrong method: %d", r.status)
	}
}

func TestRoles(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()
	v := e.viewer()

	v.expect(200, v.do("GET", "/api/v1/storage/pools", nil))
	v.expect(200, v.do("GET", "/api/v1/jobs", nil))
	var created struct {
		Job jobs.Job `json:"job"`
	}
	a.expect(202, a.do("POST", "/api/v1/jobs/dummy", map[string]int{"steps": 50, "step_ms": 100})).into(t, &created)
	for _, try := range [][2]string{
		{"/api/v1/jobs/dummy", `{"steps":1}`},
		{"/api/v1/jobs/" + created.Job.ID + "/cancel", ``},
		{"/api/v1/system/reconcile", `{"dry_run":false}`},
	} {
		var body any
		if try[1] != "" {
			body = []byte(try[1])
		}
		if r := v.do("POST", try[0], body); r.status != 403 || r.code() != "forbidden" {
			t.Fatalf("viewer on %s: %d %s", try[0], r.status, r.body)
		}
	}
	// The support bundle is for administrators only.
	if r := v.do("GET", "/api/v1/system/support-bundle", nil); r.status != 403 || r.code() != "forbidden" {
		t.Fatalf("viewer support bundle: %d %s", r.status, r.body)
	}
	a.expect(202, a.do("POST", "/api/v1/jobs/"+created.Job.ID+"/cancel", nil))
	for _, id := range []string{"ffffffffffffffffffffffff", "..%2f..%2fetc", "1 OR 1=1"} {
		if r := a.do("POST", "/api/v1/jobs/"+id+"/cancel", nil); r.status != 404 {
			t.Fatalf("cancel %q: %d", id, r.status)
		}
	}
}

func TestHostReads(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()

	var info struct {
		Backend struct{ Version string }
		Agent   struct {
			Configured, Reachable bool
			AgentVersion          string `json:"agent_version"`
		}
		Proxmox struct {
			Configured, Reachable bool
			Version, Node         string
			Container             *struct{ Status string }
		}
		Host *struct{ Hostname string }
	}
	a.expect(200, a.do("GET", "/api/v1/system/info", nil)).into(t, &info)
	if !info.Agent.Reachable || info.Agent.AgentVersion != agenttest.AgentVersion || info.Host == nil || info.Host.Hostname != "testhost" {
		t.Fatalf("agent part: %+v", info)
	}
	if !info.Proxmox.Reachable || info.Proxmox.Version != "9.2.10" || info.Proxmox.Container == nil || info.Proxmox.Container.Status != "running" {
		t.Fatalf("Proxmox part: %+v", info.Proxmox)
	}

	if r := a.expect(200, a.do("GET", "/api/v1/system/services", nil)); !bytes.Contains(r.body, []byte(`"smbd"`)) {
		t.Fatalf("services: %s", r.body)
	}
	if r := a.expect(200, a.do("GET", "/api/v1/storage/pools", nil)); !bytes.Contains(r.body, []byte(`"testpool"`)) {
		t.Fatalf("pools: %s", r.body)
	}
	// The host audit log names the web user, not a service account.
	calls := e.agent.Calls()
	if last := calls[len(calls)-1]; last.Op != "zfs.pool.status" || last.User != "admin" {
		t.Fatalf("audit record: %+v", last)
	}

	var disks struct {
		Disks []struct {
			DevPath string `json:"devpath"`
			Wearout *int   `json:"wearout"`
			Temp    *int   `json:"temperature_c"`
		}
	}
	a.expect(200, a.do("GET", "/api/v1/storage/disks", nil)).into(t, &disks)
	if len(disks.Disks) != 2 || disks.Disks[0].Temp == nil || *disks.Disks[0].Temp != 31 || disks.Disks[1].Wearout != nil {
		t.Fatalf("disks: %+v", disks)
	}
	a.expect(200, a.do("GET", "/api/v1/storage/disks/smart?disk=/dev/sda", nil))
	before := len(e.pve.Requests())
	for _, disk := range []string{"", "sda", "/dev/../etc/shadow", "/dev/sda;reboot", "/dev/$(id)", "/etc/passwd"} {
		q := "/api/v1/storage/disks/smart?disk=" + strings.NewReplacer(";", "%3B", "$", "%24", "(", "%28", ")", "%29").Replace(disk)
		if r := a.do("GET", q, nil); r.status != 400 {
			t.Fatalf("disk %q: %d %s", disk, r.status, r.body)
		}
	}
	if n := len(e.pve.Requests()) - before; n != 0 {
		t.Fatalf("%d hostile requests reached Proxmox", n)
	}
	if r := a.do("GET", "/api/v1/storage/disks/smart?disk=/dev/sdz", nil); r.status != 404 {
		t.Fatalf("unknown disk: %d", r.status)
	}

	// Failures of the host are reported without internal details.
	e.agent.SetError("zfs.pool.status", "exec_failed", "zpool exited with status 1: /dev/secret-detail")
	if r := a.do("GET", "/api/v1/storage/pools", nil); r.status != 502 || r.code() != "agent_error" || bytes.Contains(r.body, []byte("secret-detail")) {
		t.Fatalf("agent failure: %d %s", r.status, r.body)
	}
	e.agent.SetRawResult("sys.services.status", `{"services":"tampered"}`)
	if r := a.do("GET", "/api/v1/system/services", nil); r.status != 502 || r.code() != "agent_incompatible" {
		t.Fatalf("result outside the contract: %d %s", r.status, r.body)
	}
	e.pve.SetPrivileges(map[string][]string{"/storage": {"Datastore.Audit"}})
	if r := a.do("GET", "/api/v1/storage/disks", nil); r.status != 502 || r.code() != "proxmox_forbidden" {
		t.Fatalf("missing privilege: %d %s", r.status, r.body)
	}
	e.pve.SetPrivileges(map[string][]string{"/nodes": {"Sys.Audit"}})
	if r := a.do("GET", "/api/v1/storage/disks/smart?disk=/dev/sda", nil); r.status != 502 || r.code() != "proxmox_forbidden" || !bytes.Contains(r.body, []byte("Sys.Audit")) {
		t.Fatalf("missing privilege on /: %d %s", r.status, r.body)
	}
}

func (c *client) dial(header ...string) (*websocket.Conn, *http.Response, error) {
	h := http.Header{}
	for i := 0; i+1 < len(header); i += 2 {
		h.Set(header[i], header[i+1])
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return websocket.Dial(ctx, "wss"+strings.TrimPrefix(c.e.url, "https")+"/api/v1/ws",
		&websocket.DialOptions{HTTPClient: c.http, HTTPHeader: h})
}

type wsMessage struct {
	Type  string          `json:"type"`
	Topic string          `json:"topic"`
	Data  json.RawMessage `json:"data"`
}

func readWS(t *testing.T, conn *websocket.Conn) wsMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("websocket read: %v", err)
	}
	var m wsMessage
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func writeWS(t *testing.T, conn *websocket.Conn, msg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
		t.Fatal(err)
	}
}

func TestDummyJobProgressOverWebSocket(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()
	conn, _, err := a.dial()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if m := readWS(t, conn); m.Type != "hello" {
		t.Fatalf("first message: %+v", m)
	}
	writeWS(t, conn, `{"type":"subscribe","topics":["jobs"]}`)
	if m := readWS(t, conn); m.Type != "subscribed" || !bytes.Contains(m.Data, []byte(`"jobs"`)) {
		t.Fatalf("subscription reply: %+v %s", m, m.Data)
	}

	var created struct {
		Job jobs.Job `json:"job"`
	}
	a.expect(202, a.do("POST", "/api/v1/jobs/dummy", map[string]int{"steps": 5, "step_ms": 10})).into(t, &created)

	var progress []int
	var states []string
	logs := 0
	for {
		m := readWS(t, conn)
		if m.Topic != "jobs" {
			t.Fatalf("message on another topic: %+v", m)
		}
		if m.Type == "job.log" {
			logs++
			continue
		}
		var j jobs.Job
		if err := json.Unmarshal(m.Data, &j); err != nil || j.ID != created.Job.ID {
			t.Fatalf("unexpected job message: %s (%v)", m.Data, err)
		}
		progress, states = append(progress, j.Progress), append(states, j.State)
		if j.State == jobs.Succeeded {
			break
		}
	}
	want := []int{0, 0, 20, 40, 60, 80, 100, 100}
	if len(progress) != len(want) || logs != 1 {
		t.Fatalf("progress %v states %v logs %d", progress, states, logs)
	}
	for i := range want {
		if progress[i] != want[i] {
			t.Fatalf("progress %v, want %v", progress, want)
		}
	}

	// The job and its log are also available over HTTP afterwards.
	var got struct {
		Job  jobs.Job       `json:"job"`
		Logs []jobs.LogLine `json:"logs"`
	}
	a.expect(200, a.do("GET", "/api/v1/jobs/"+created.Job.ID, nil)).into(t, &got)
	if got.Job.State != jobs.Succeeded || got.Job.CreatedBy != "admin" || len(got.Logs) != 1 {
		t.Fatalf("job over HTTP: %+v", got)
	}

	// The reconciler job runs too; with no resources registered yet it converges at once.
	a.expect(202, a.do("POST", "/api/v1/system/reconcile", map[string]bool{"dry_run": false})).into(t, &created)
	for {
		var j jobs.Job
		m := readWS(t, conn)
		if m.Type == "job.updated" && json.Unmarshal(m.Data, &j) == nil && j.State == jobs.Succeeded {
			if j.Kind != api.KindReconcile || !bytes.Contains(j.Result, []byte(`"converged":true`)) {
				t.Fatalf("reconcile job: %+v %s", j, j.Result)
			}
			break
		}
	}
}

func TestMetricsOverWebSocket(t *testing.T) {
	e := newEnv(t, nil)
	v := e.viewer() // read-only users see the live dashboard too
	if e.agent.ActiveStreams() != 0 {
		t.Fatal("metrics stream running with no subscriber")
	}
	conn, _, err := v.dial()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	readWS(t, conn) // hello
	writeWS(t, conn, `{"type":"subscribe","topics":["metrics"]}`)
	sawStatus, samples := false, 0
	for samples < 3 {
		m := readWS(t, conn)
		switch m.Type {
		case "agent.status":
			sawStatus = bytes.Contains(m.Data, []byte(`"connected":true`))
		case "metrics.sample":
			samples++
			var s struct {
				Network []struct{ Interface string }
				CPU     struct {
					Usage float64 `json:"usage_percent"`
				}
			}
			if err := json.Unmarshal(m.Data, &s); err != nil {
				t.Fatal(err)
			}
			if len(s.Network) != 1 || s.Network[0].Interface != "vmbr0" || s.CPU.Usage != 12.5 {
				t.Fatalf("sample not filtered: %s", m.Data)
			}
		}
	}
	if !sawStatus {
		t.Fatal("no agent.status message before the samples")
	}
	// The agent audit log shows who asked for the stream.
	found := false
	for _, c := range e.agent.Calls() {
		found = found || (c.Op == "sys.metrics.stream" && c.User == "system")
	}
	if !found {
		t.Fatal("stream not audited")
	}
	// One stream for everybody, stopped when the last client leaves.
	if n := e.agent.ActiveStreams(); n != 1 {
		t.Fatalf("%d streams", n)
	}
	conn.Close(websocket.StatusNormalClosure, "")
	deadline := time.Now().Add(5 * time.Second)
	for e.agent.ActiveStreams() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("stream still running after the last client left")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWebSocketRejections(t *testing.T) {
	e := newEnv(t, nil)
	a := e.admin()

	if _, resp, err := e.newClient().dial(); err == nil || resp == nil || resp.StatusCode != 401 {
		t.Fatalf("no session: %v %v", resp, err)
	}
	if _, resp, err := a.dial("Origin", "https://evil.example"); err == nil || resp == nil || resp.StatusCode != 403 {
		t.Fatalf("cross-origin upgrade: %v %v", resp, err)
	}
	for _, bad := range []string{`{"type":"subscribe","topics":["secrets"]}`, `{"type":"exec","topics":[]}`, `not json`} {
		conn, _, err := a.dial()
		if err != nil {
			t.Fatal(err)
		}
		readWS(t, conn) // hello
		writeWS(t, conn, bad)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, err = conn.Read(ctx)
		cancel()
		if websocket.CloseStatus(err) != websocket.StatusUnsupportedData {
			t.Fatalf("%s: connection not closed as expected: %v", bad, err)
		}
		conn.CloseNow()
	}
}

func TestRateLimitAndLockout(t *testing.T) {
	// Rate limit per client address on the unauthenticated endpoints.
	e := newEnv(t, auth.NewRateLimiter(3, 6, nil))
	c := e.newClient()
	body := map[string]string{"username": "nobody", "password": password, "code": ""}
	for i := 0; i < 3; i++ {
		c.expect(401, c.do("POST", "/api/v1/auth/login", body))
	}
	r := c.do("POST", "/api/v1/auth/login", body)
	if r.status != 429 || r.code() != "rate_limited" || r.header.Get("Retry-After") == "" {
		t.Fatalf("fourth attempt: %d %s", r.status, r.body)
	}
	c.expect(200, c.do("GET", "/api/v1/setup/status", nil)) // reads are not limited

	// Lockout per account, whatever the address.
	e = newEnv(t, nil)
	e.setup()
	c = e.newClient()
	bad := map[string]string{"username": "admin", "password": "wrong password!", "code": "000000"}
	for i := 0; i < 4; i++ {
		c.expect(401, c.do("POST", "/api/v1/auth/login", bad))
	}
	if r := c.do("POST", "/api/v1/auth/login", bad); r.status != 429 || r.code() != "account_locked" {
		t.Fatalf("fifth failure: %d %s", r.status, r.body)
	}
	e.clock.Advance(31 * time.Second)
	code, _ := auth.TOTPCode(e.secret, e.clock.Now())
	good := map[string]string{"username": "admin", "password": password, "code": code}
	if r := c.do("POST", "/api/v1/auth/login", good); r.status != 429 {
		t.Fatalf("correct sign-in while locked: %d", r.status)
	}
	e.clock.Advance(16 * time.Minute)
	good["code"], _ = auth.TOTPCode(e.secret, e.clock.Now())
	c.expect(200, c.do("POST", "/api/v1/auth/login", good))
}

// syncBuffer collects the log of the backend for the tests that look for a secret in it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
