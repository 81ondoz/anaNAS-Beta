// SPDX-License-Identifier: AGPL-3.0-only

// Package exttest is the test bench of the backend modules of the paid editions: a whole API
// with the modules given, on a fresh database, the simulated agent (agent/agenttest, real registry and mutual TLS)
// and the simulated Proxmox API (pvetest), and HTTP clients signed in as the administrator or a role-user. Every
// reply is checked against api/openapi.yaml. Go's internal rule keeps pro/ out of server/internal, so this package
// is the one door its tests have. Only tests import it.
package exttest

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/agenttest"
	"github.com/81ondoz/ananas/server/ext"
	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/api"
	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/hub"
	"github.com/81ondoz/ananas/server/internal/jobs"
	"github.com/81ondoz/ananas/server/internal/pve"
	"github.com/81ondoz/ananas/server/internal/pve/pvetest"
	"github.com/81ondoz/ananas/server/internal/reconcile"
	"github.com/81ondoz/ananas/server/internal/secrets"
	"github.com/81ondoz/ananas/server/internal/store"
	"github.com/81ondoz/ananas/web"
)

// SetupToken and Password are the first-run token and the password of every account the bench makes.
const (
	SetupToken = "test-setup-token"
	Password   = "correct horse battery"
)

// Clock is the bench's clock; Advance moves it (a new TOTP time step for each administrator sign-in).
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

// Now returns the time of the clock.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the clock forward.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// Env is one API under test.
type Env struct {
	T      testing.TB
	URL    string
	DB     *sql.DB
	Agent  *agenttest.Agent
	Clock  *Clock
	Auth   *auth.Service
	Events *eventlog.Log
	server *httptest.Server
	secret string
	mu     sync.Mutex // api.Extra is global: one bench is built at a time
}

var build sync.Mutex

// New starts an API with the modules of an edition.
func New(t *testing.T, mods ...ext.Factory) *Env { return start(t, "", mods) }

// Listen is New on a fixed address with the real clock and the built frontend: the development server of an
// edition (its interface tests run against it).
func Listen(t *testing.T, addr string, mods ...ext.Factory) *Env { return start(t, addr, mods) }

func start(t *testing.T, addr string, mods []ext.Factory) *Env {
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
	e := &Env{T: t, DB: db, Clock: &Clock{t: time.Now().UTC().Truncate(time.Second)}}
	now := e.Clock.Now
	if addr != "" {
		now = time.Now
	}
	e.Auth = auth.New(db, box, auth.Options{Password: auth.PasswordParams{Time: 1, Memory: 64, Threads: 1}, Now: now,
		SetupToken: SetupToken})
	e.Agent = agenttest.Start(t)
	pv := pvetest.Start(t)
	ac, err := agentclient.NewFromPEM(e.Agent.URL, e.Agent.CAPEM, e.Agent.ClientCertPEM, e.Agent.ClientKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := pve.NewFromSecret(pve.Config{URL: pv.URL, Node: pvetest.Node, TokenID: pvetest.TokenID}, pvetest.Secret, pv.CAPEM)
	if err != nil {
		t.Fatal(err)
	}
	h := hub.New()
	e.Events = eventlog.New(db, h)
	rec := reconcile.New()
	jm := jobs.New(db, h, 2)
	api.RegisterJobs(jm, rec)
	if err := jm.Start(ctx); err != nil {
		t.Fatal(err)
	}
	deps := api.Deps{Auth: e.Auth, Agent: ac, PVE: pc, Jobs: jm, Hub: h, Events: e.Events, Reconciler: rec,
		Version: "test", VMID: pvetest.VMID, DB: db, Logger: slog.New(slog.DiscardHandler)}
	if addr != "" {
		deps.Static = web.Dist()
	}
	build.Lock()
	saved := api.Extra
	ext.Install(mods...)
	handler := api.New(deps)
	api.Extra = saved
	build.Unlock()
	if addr == "" {
		e.server = httptest.NewTLSServer(handler)
	} else {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		e.server = httptest.NewUnstartedServer(handler)
		e.server.Listener.Close()
		e.server.Listener = ln
		e.server.StartTLS()
	}
	e.URL = e.server.URL
	t.Cleanup(func() {
		e.server.CloseClientConnections()
		e.server.Close()
		cancel()
		jm.Wait()
		db.Close()
	})
	return e
}

// Client is a browser: a cookie jar and the CSRF token of its session.
type Client struct {
	e    *Env
	http *http.Client
	CSRF string
}

// Reply is an HTTP answer.
type Reply struct {
	Status int
	Header http.Header
	Body   []byte
}

// Code is the error code of an error reply.
func (r Reply) Code() string {
	var b struct {
		Error struct{ Code string } `json:"error"`
	}
	_ = json.Unmarshal(r.Body, &b)
	return b.Error.Code
}

// Into decodes the body.
func (r Reply) Into(t testing.TB, v any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, v); err != nil {
		t.Fatalf("decode %s: %v", r.Body, err)
	}
}

// NewClient returns a client without a session.
func (e *Env) NewClient() *Client {
	jar, _ := cookiejar.New(nil)
	return &Client{e: e, http: &http.Client{Transport: e.server.Client().Transport, Jar: jar}}
}

// Do sends a request (a non-nil body as JSON) and checks the reply against the contract.
func (c *Client) Do(method, path string, body any) Reply {
	t := c.e.T
	t.Helper()
	var rd io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.e.URL+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.CSRF != "" {
		req.Header.Set(api.CSRFHeader, c.CSRF)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	CheckContract(t, method, path, resp.StatusCode, resp.Header.Get("Content-Type"), data)
	return Reply{Status: resp.StatusCode, Header: resp.Header, Body: data}
}

// Expect fails the test unless the reply has the status.
func (c *Client) Expect(status int, r Reply) Reply {
	c.e.T.Helper()
	if r.Status != status {
		c.e.T.Fatalf("HTTP %d, want %d: %s", r.Status, status, r.Body)
	}
	return r
}

// Login signs the client in; it returns the reply (200 sets the CSRF token).
func (c *Client) Login(username, password, code string) Reply {
	c.e.T.Helper()
	r := c.Do("POST", "/api/v1/auth/login", map[string]string{"username": username, "password": password, "code": code})
	if r.Status == 200 {
		var s struct {
			CSRF string `json:"csrf_token"`
		}
		r.Into(c.e.T, &s)
		c.CSRF = s.CSRF
	}
	return r
}

// Setup runs the first run: administrator "admin" with Password and a second factor.
func (e *Env) Setup() {
	e.T.Helper()
	c := e.NewClient()
	var enr struct {
		Secret string `json:"totp_secret"`
	}
	c.Expect(200, c.Do("POST", "/api/v1/setup/start",
		map[string]string{"setup_token": SetupToken, "username": "admin", "password": Password})).Into(e.T, &enr)
	code, _ := auth.TOTPCode(enr.Secret, e.Clock.Now())
	c.Expect(200, c.Do("POST", "/api/v1/setup/confirm", map[string]string{"setup_token": SetupToken, "code": code}))
	e.secret = enr.Secret
}

// Code is a current TOTP code of the administrator (after Setup), on a new time step.
func (e *Env) Code() string {
	e.Clock.Advance(31 * time.Second)
	code, _ := auth.TOTPCode(e.secret, e.Clock.Now())
	return code
}

// Admin returns a signed-in administrator (a sign-in is a fresh confirmation).
func (e *Env) Admin() *Client {
	e.T.Helper()
	e.mu.Lock()
	if e.secret == "" {
		e.Setup()
	}
	e.mu.Unlock()
	c := e.NewClient()
	c.Expect(200, c.Login("admin", Password, e.Code()))
	return c
}

// Viewer returns a signed-in local user with the role "user" (made on first use).
func (e *Env) Viewer() *Client {
	e.T.Helper()
	if _, err := e.Auth.User(context.Background(), "viewer"); err != nil {
		if _, err := e.Auth.CreateUser(context.Background(), "viewer", Password, auth.RoleUser); err != nil {
			e.T.Fatal(err)
		}
	}
	c := e.NewClient()
	c.Expect(200, c.Login("viewer", Password, ""))
	return c
}
