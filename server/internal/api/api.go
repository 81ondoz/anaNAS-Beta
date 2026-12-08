// SPDX-License-Identifier: AGPL-3.0-only

// Package api is the HTTP interface of ananas-api, described in api/openapi.yaml: the first run, sign-in and
// sessions, read access to the host through the agent and the Proxmox API, jobs, events and the WebSocket.
package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/backup"
	"github.com/81ondoz/ananas/server/internal/certs"
	"github.com/81ondoz/ananas/server/internal/cloudsync"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/guard"
	"github.com/81ondoz/ananas/server/internal/hub"
	"github.com/81ondoz/ananas/server/internal/jobs"
	"github.com/81ondoz/ananas/server/internal/module"
	"github.com/81ondoz/ananas/server/internal/notifications"
	"github.com/81ondoz/ananas/server/internal/pve"
	"github.com/81ondoz/ananas/server/internal/reconcile"
	"github.com/81ondoz/ananas/server/internal/system"
)

const (
	// SessionCookie uses the __Host- prefix: browsers accept it only with Secure, Path=/ and no Domain.
	SessionCookie = "__Host-ananas_session"
	// CSRFHeader carries the CSRF token of the session on every request that changes something.
	CSRFHeader = "X-CSRF-Token"
	// KindReconcile is the job that re-applies the desired state.
	KindReconcile = "reconcile.apply"

	maxBody = 1 << 20
)

// Deps are the services the API exposes. Agent and PVE are nil when not configured: their routes answer 503.
type Deps struct {
	Auth       *auth.Service
	Agent      *agentclient.Client
	PVE        *pve.Client
	Jobs       *jobs.Manager
	Hub        *hub.Hub
	Events     *eventlog.Log
	Reconciler *reconcile.Reconciler
	// Cloud is the Cloud module (its scheduler runs in app.Run); nil makes one without the backup key.
	Cloud *cloudsync.Service
	// Backup is the Backup module (the iPhone backup, its stale check runs in app.Run); nil makes one here.
	Backup *backup.Service
	// Notify is the Notifications module and System the part of the system module (its loops run in app.Run);
	// nil makes them here.
	Notify *notifications.Service
	System *system.Service
	// Guard is the ransomware guard (its poller runs in app.Run); nil makes one here.
	Guard *guard.Service
	// Certs is the interface certificate: its name is the relying party of the passkeys; nil: no
	// certificate routes and no passkeys.
	Certs *certs.Manager
	// DB holds the preferences and the capacity samples.
	DB *sql.DB
	// Static is the built frontend; nil when the binary was built without it (everything outside /api is 404).
	Static fs.FS
	// MetricsHistory returns the recent metric samples, oldest first; nil without an agent.
	MetricsHistory func() []map[string]any
	// DiskCache is how long the disk list with its SMART data is reused; zero asks Proxmox every time.
	DiskCache time.Duration
	Version   string
	VMID      int // the anaNAS container, 0 when unknown
	// Limiter throttles the unauthenticated endpoints per client address.
	Limiter *auth.RateLimiter
	// OnSetupDone is called once the first administrator is confirmed (to delete the setup token file).
	OnSetupDone func()
	Logger      *slog.Logger
}

type server struct {
	Deps

	// SMART wakes the disks, so the list is reused for Deps.DiskCache.
	diskMu    sync.Mutex
	diskAt    time.Time
	diskReply any

	reg *module.Registry // the modules of this build, their capabilities and switches
}

type ctxKey struct{}

func sessionOf(r *http.Request) *auth.Session {
	s, _ := r.Context().Value(ctxKey{}).(*auth.Session)
	return s
}

// New returns the handler of the whole API, rooted at /api/v1.
func New(d Deps) http.Handler {
	if d.Logger == nil {
		d.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if d.Cloud == nil {
		d.Cloud = cloudsync.New(&cloudsync.Service{DB: d.DB, Agent: d.Agent, Jobs: d.Jobs, Events: d.Events, Version: d.Version, Logger: d.Logger})
	}
	if d.Backup == nil {
		d.Backup = backup.New(&backup.Service{DB: d.DB, Agent: d.Agent, Jobs: d.Jobs, Events: d.Events, Logger: d.Logger})
	}
	if d.Notify == nil {
		d.Notify = notifications.New(&notifications.Service{DB: d.DB, Events: d.Events, Logger: d.Logger})
	}
	if d.Guard == nil {
		d.Guard = guard.New(&guard.Service{DB: d.DB, Agent: d.Agent, Auth: d.Auth, Jobs: d.Jobs, Events: d.Events, Logger: d.Logger})
	}
	if d.System == nil {
		d.System = system.New(&system.Service{DB: d.DB, Agent: d.Agent, Events: d.Events, Version: d.Version, Logger: d.Logger})
	}
	s := &server{Deps: d, reg: module.New(d.DB)}
	for _, m := range s.modules() {
		s.reg.Register(m)
	}
	if err := s.reg.Load(context.Background()); err != nil {
		d.Logger.Error("feature switches not read: every module is on", "err", err)
	}
	r := chi.NewRouter()
	r.Use(s.recoverer, securityHeaders, sameOrigin)
	r.NotFound(s.static)
	r.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, 405, "method_not_allowed", "Method not allowed")
	})
	r.Route("/api/v1", func(r chi.Router) {
		r.Get("/health", s.health)
		r.Group(func(r chi.Router) {
			r.Use(s.rateLimit)
			r.Get("/setup/status", s.setupStatus)
			r.Post("/setup/start", s.setupStart)
			r.Post("/setup/confirm", s.setupConfirm)
			r.Post("/auth/login", s.login)
			r.Post("/auth/passkey/options", s.passkeyLoginOptions)
			r.Post("/auth/passkey/login", s.passkeyLogin)
			r.Post("/auth/approvals", s.approvalStart)
			r.Get("/auth/approvals/{id}", s.approvalGet)
			r.Post("/auth/approvals/{id}", s.approvalDecide)
		})
		r.Group(func(r chi.Router) {
			r.Use(s.authenticated)
			r.Get("/auth/session", s.session)
			r.Post("/auth/logout", s.logout)
			r.Get("/me/preferences", s.prefsGet)
			r.Put("/me/preferences", s.prefsPut)
			r.Post("/me/totp/start", s.totpStart)
			r.Post("/me/totp/confirm", s.totpConfirm)
			r.With(s.rateLimit).Post("/me/totp/disable", s.totpDisable)
			r.With(s.rateLimit).Post("/auth/confirm", s.confirm)
			r.Get("/me/passkeys", s.passkeyList)
			r.Post("/me/passkeys/options", s.passkeyCreateOptions)
			r.Post("/me/passkeys", s.passkeyAdd)
			r.Delete("/me/passkeys/{id}", s.passkeyDelete)
			r.Get("/me/devices", s.deviceList)
			r.With(s.rateLimit).Post("/me/devices", s.deviceAdd)
			r.Delete("/me/devices/{id}", s.deviceDelete)
			r.Get("/ws", s.websocket)
			s.reg.Mount(r, s.need)
		})
	})
	return r
}

// RegisterJobs declares the job kinds the API can start.
func RegisterJobs(m *jobs.Manager, rec *reconcile.Reconciler) {
	m.Register(jobs.KindSleep, jobs.Sleep)
	m.Register(KindReconcile, func(ctx context.Context, run *jobs.Run) (any, error) {
		var p struct {
			DryRun bool `json:"dry_run"`
		}
		if err := json.Unmarshal(run.Job.Params, &p); err != nil {
			return nil, err
		}
		report, err := rec.Run(ctx, p.DryRun, func(done, total int, name string) {
			run.Progress(ctx, done*100/total, name)
		})
		if err != nil {
			return nil, err
		}
		for _, rr := range report.Resources {
			if rr.Error != "" {
				run.Warnf(ctx, "%s: %s", rr.Name, rr.Error)
			}
		}
		if !report.Converged && !p.DryRun {
			return report, errors.New("the host did not converge to the desired state; see the job log")
		}
		return report, nil
	})
}

// ---- helpers ----

type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	var b errorBody
	b.Error.Code, b.Error.Message = code, message
	writeJSON(w, status, b)
}

func (s *server) internal(w http.ResponseWriter, r *http.Request, err error) {
	s.Logger.Error("internal error", "path", r.URL.Path, "err", err)
	writeError(w, 500, "internal", "Internal error")
}

// decode reads a JSON body strictly: right content type, bounded size, no unknown members, one document.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		writeError(w, 415, "unsupported_media_type", "The body must be application/json")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil || dec.More() {
		writeError(w, 400, "bad_request", "Malformed JSON body")
		return false
	}
	return true
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func obj(typ, id string) eventlog.Object { return eventlog.Object{Type: typ, ID: id} }

func (s *server) event(r *http.Request, level, kind, actor string, o eventlog.Object, message string) {
	if s.Events != nil {
		_ = s.Events.Add(r.Context(), level, kind, actor, o, message, map[string]string{"remote": clientIP(r)})
	}
}

// ---- middleware ----

func (s *server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(rec)
				}
				s.Logger.Error("panic", "path", r.URL.Path, "panic", rec)
				writeError(w, 500, "internal", "Internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		next.ServeHTTP(w, r)
	})
}

// sameOrigin refuses requests that change something and come from another origin. Browsers always send
// Origin on such requests; clients that are not browsers send none and are not exposed to CSRF.
func sameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if origin := r.Header.Get("Origin"); origin != "" {
				u, err := url.Parse(origin)
				if err != nil || !strings.EqualFold(u.Host, r.Host) {
					writeError(w, 403, "cross_origin", "Cross-origin request refused")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) rateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Limiter != nil && r.Method != http.MethodGet {
			if ok, wait := s.Limiter.Allow(clientIP(r)); !ok {
				w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
				writeError(w, 429, "rate_limited", "Too many attempts; try again later")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// authenticated requires a valid session and, on requests that change something, its CSRF token.
func (s *server) authenticated(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(SessionCookie)
		if err != nil {
			writeError(w, 401, "unauthenticated", "Sign in first")
			return
		}
		sess, err := s.Auth.Authenticate(r.Context(), c.Value)
		if errors.Is(err, auth.ErrNoSession) {
			clearCookie(w)
			writeError(w, 401, "unauthenticated", "Sign in first")
			return
		}
		if err != nil {
			s.internal(w, r, err)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !sess.CheckCSRF(r.Header.Get(CSRFHeader)) {
			writeError(w, 403, "csrf", "Missing or wrong CSRF token")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, sess)))
	})
}

func setCookie(w http.ResponseWriter, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name: SessionCookie, Value: token, Path: "/", Expires: expires,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
}

func clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: SessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
}

// ---- first run and sign-in ----

func (s *server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]string{"status": "ok", "version": s.Version})
}

func (s *server) setupStatus(w http.ResponseWriter, r *http.Request) {
	needed, err := s.Auth.SetupNeeded(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"setup_needed": needed})
}

func (s *server) setupError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, auth.ErrSetupDone):
		writeError(w, 409, "setup_done", "The first run has already been completed")
	case errors.Is(err, auth.ErrSetupToken):
		writeError(w, 403, "setup_token", "Wrong setup token")
	case errors.Is(err, auth.ErrNoPendingSetup):
		writeError(w, 409, "no_pending_setup", "Start the setup first")
	case errors.Is(err, auth.ErrInvalidCode):
		writeError(w, 400, "invalid_code", "Wrong verification code")
	case errors.Is(err, auth.ErrBadUsername), errors.Is(err, auth.ErrWeakPassword):
		writeError(w, 400, "invalid_params", err.Error())
	default:
		s.internal(w, r, err)
	}
}

func (s *server) setupStart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SetupToken string `json:"setup_token"`
		Username   string `json:"username"`
		Password   string `json:"password"`
	}
	if !decode(w, r, &in) {
		return
	}
	enr, err := s.Auth.SetupStart(r.Context(), in.SetupToken, in.Username, in.Password)
	if err != nil {
		s.setupError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]string{"totp_secret": enr.Secret, "totp_uri": enr.URI})
}

func (s *server) setupConfirm(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SetupToken  string `json:"setup_token"`
		Code        string `json:"code"`
		WithoutTOTP bool   `json:"without_totp"` // the second factor is optional, recommended
	}
	if !decode(w, r, &in) {
		return
	}
	var u *auth.User
	codes := []string{}
	var err error
	if in.WithoutTOTP {
		u, err = s.Auth.SetupConfirmWithoutTOTP(r.Context(), in.SetupToken)
	} else {
		u, codes, err = s.Auth.SetupConfirm(r.Context(), in.SetupToken, in.Code)
	}
	if err != nil {
		s.setupError(w, r, err)
		return
	}
	if s.OnSetupDone != nil {
		s.OnSetupDone()
	}
	s.event(r, eventlog.Info, "auth.setup", u.Username, obj("user", u.Username), "First run completed: administrator "+u.Username+" created")
	writeJSON(w, 200, map[string]any{"username": u.Username, "recovery_codes": codes})
}

func (s *server) sessionBody(sess *auth.Session) map[string]any {
	return map[string]any{
		// The interface warns permanently while an administrator has totp_enabled false.
		"user":       s.sessionUser(sess.User),
		"csrf_token": sess.CSRFToken,
		"expires_at": sess.ExpiresAt,
	}
}

// sessionUser is the user part of a session body: a domain user carries its source and account.
func (s *server) sessionUser(u auth.User) map[string]any {
	m := map[string]any{"username": u.Username, "role": u.Role, "totp_enabled": u.TOTP, "source": "local",
		"capabilities": s.reg.Capabilities(u.Role)} // what the interface may show
	if u.Account != "" {
		m["source"], m["account"] = "domain", u.Account
	}
	return m
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Code     string `json:"code"`
		// Approval is an approval id from an enrolled phone, in place of the code.
		Approval string `json:"approval"`
	}
	if !decode(w, r, &in) {
		return
	}
	login := s.Auth.Login
	factor := in.Code
	if in.Approval != "" {
		login, factor = s.Auth.LoginApproved, in.Approval
	}
	token, sess, err := login(r.Context(), in.Username, in.Password, factor, clientIP(r), r.UserAgent())
	actor := in.Username
	switch {
	case sess != nil:
		actor = sess.User.Username
	case auth.IsDirectoryAccount(actor):
		actor = auth.DirectoryUsername(actor) // the record name it has or would have
	case !auth.ValidUsername(actor):
		actor = "(invalid name)" // never copy arbitrary text into the event log
	}
	switch {
	case errors.Is(err, auth.ErrInvalidCredentials):
		s.event(r, eventlog.Warning, "auth.login_failed", actor, obj("user", actor), "Failed sign-in for "+actor)
		writeError(w, 401, "invalid_credentials", "Wrong user name, password or verification code")
	case errors.Is(err, auth.ErrLocked):
		s.event(r, eventlog.Warning, "auth.locked", actor, obj("user", actor), "Sign-in refused: account "+actor+" is locked")
		writeError(w, 429, "account_locked", "Too many failed attempts; the account is locked for a while")
	case errors.Is(err, auth.ErrDirectoryUnavailable):
		s.Logger.Warn("domain sign-in: the directory cannot be reached", "err", err)
		writeError(w, 503, "directory_unavailable", "The domain cannot be reached now; local users can still sign in")
	case err != nil:
		s.internal(w, r, err)
	default:
		setCookie(w, token, sess.ExpiresAt)
		if sess.NewUser {
			s.event(r, eventlog.Info, "users.directory_created", actor, obj("user", actor),
				"User "+actor+" made at the first sign-in of "+sess.User.Account+" (role user)")
		}
		s.event(r, eventlog.Info, "auth.login", actor, obj("user", actor), actor+" signed in")
		writeJSON(w, 200, s.sessionBody(sess))
	}
}

func (s *server) session(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.sessionBody(sessionOf(r)))
}

// ---- optional second factor ----

func (s *server) totpError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, auth.ErrTOTPOn):
		writeError(w, 409, "totp_on", "The second factor is already on")
	case errors.Is(err, auth.ErrTOTPOff):
		writeError(w, 409, "totp_off", "The second factor is off")
	case errors.Is(err, auth.ErrNoPendingTOTP):
		writeError(w, 409, "no_pending_totp", "Start the enrolment first")
	case errors.Is(err, auth.ErrInvalidCode):
		writeError(w, 400, "invalid_code", "Wrong verification code")
	case errors.Is(err, auth.ErrInvalidCredentials):
		writeError(w, 401, "invalid_credentials", "Wrong password or verification code")
	case errors.Is(err, auth.ErrLocked):
		writeError(w, 429, "account_locked", "Too many failed attempts; the account is locked for a while")
	default:
		s.internal(w, r, err)
	}
}

func (s *server) totpStart(w http.ResponseWriter, r *http.Request) {
	enr, err := s.Auth.TOTPStart(r.Context(), sessionOf(r).User)
	if err != nil {
		s.totpError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]string{"totp_secret": enr.Secret, "totp_uri": enr.URI})
}

func (s *server) totpConfirm(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &in) {
		return
	}
	u := sessionOf(r).User
	codes, err := s.Auth.TOTPConfirm(r.Context(), u, in.Code)
	if err != nil {
		s.totpError(w, r, err)
		return
	}
	s.event(r, eventlog.Info, "auth.totp_on", u.Username, obj("user", u.Username), "Second factor turned on for "+u.Username)
	writeJSON(w, 200, map[string]any{"recovery_codes": codes})
}

func (s *server) totpDisable(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if !decode(w, r, &in) {
		return
	}
	u := sessionOf(r).User
	if err := s.Auth.TOTPDisable(r.Context(), u, in.Password, in.Code); err != nil {
		if errors.Is(err, auth.ErrInvalidCredentials) || errors.Is(err, auth.ErrLocked) {
			s.event(r, eventlog.Warning, "auth.totp_off_failed", u.Username, obj("user", u.Username), "Failed attempt to turn off the second factor of "+u.Username)
		}
		s.totpError(w, r, err)
		return
	}
	s.event(r, eventlog.Warning, "auth.totp_off", u.Username, obj("user", u.Username), "Second factor turned off for "+u.Username)
	w.WriteHeader(204)
}

// ---- fresh confirmation ----

// confirm accepts the password, or a current code when the account has a second factor, and lets the session
// run destructive actions for five minutes.
func (s *server) confirm(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if !decode(w, r, &in) {
		return
	}
	sess := sessionOf(r)
	if err := s.Auth.Confirm(r.Context(), sess, in.Password, in.Code); err != nil {
		if errors.Is(err, auth.ErrInvalidCredentials) || errors.Is(err, auth.ErrLocked) {
			u := sess.User.Username
			s.event(r, eventlog.Warning, "auth.confirm_failed", u, obj("user", u), "Failed confirmation by "+u)
		}
		s.totpError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"confirmed_until": sess.ConfirmedAt.Add(auth.FreshFor).UTC()})
}

// fresh lets a destructive action through only within five minutes of a confirmation or a sign-in.
func (s *server) fresh(w http.ResponseWriter, r *http.Request) bool {
	if s.Auth.Fresh(sessionOf(r)) {
		return true
	}
	writeError(w, 403, "confirmation_required", "Confirm with your password, or your second-factor code, first")
	return false
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	sess := sessionOf(r)
	if err := s.Auth.Logout(r.Context(), sess); err != nil {
		s.internal(w, r, err)
		return
	}
	clearCookie(w)
	// What the browser kept for this user (thumbnails are kept for weeks) goes with the session.
	w.Header().Set("Clear-Site-Data", `"cache"`)
	s.event(r, eventlog.Info, "auth.logout", sess.User.Username, obj("user", sess.User.Username), sess.User.Username+" signed out")
	w.WriteHeader(204)
}

// ---- host: agent and Proxmox ----

// upstreamError maps a failure of the agent or of the Proxmox API to a reply. Details that could help an
// attacker (addresses, TLS errors) go to the log, not to the client.
func (s *server) upstreamError(w http.ResponseWriter, r *http.Request, err error) {
	var aerr *agentclient.Error
	var perr *pve.Error
	switch {
	case errors.As(err, &aerr):
		switch aerr.Code {
		case "invalid_params", "bad_request":
			writeError(w, 400, "invalid_params", aerr.Message)
		case "not_found":
			writeError(w, 404, "not_found", aerr.Message)
		case "forbidden_pool", "forbidden", "blocked", "locked":
			writeError(w, 403, aerr.Code, aerr.Message)
		case "already_exists", "disk_in_use", "busy":
			writeError(w, 409, aerr.Code, aerr.Message)
		case "no_space":
			writeError(w, 507, "no_space", aerr.Message)
		case "precondition":
			writeError(w, 412, "precondition", aerr.Message)
		case "not_installed":
			writeError(w, 503, "not_installed", aerr.Message)
		default:
			s.Logger.Error("agent error", "path", r.URL.Path, "code", aerr.Code, "message", aerr.Message)
			writeError(w, 502, "agent_error", "The host agent reported an error ("+aerr.Code+")")
		}
	case errors.Is(err, agentclient.ErrUnavailable):
		s.Logger.Warn("agent unavailable", "err", err)
		writeError(w, 502, "agent_unavailable", "The host agent is not reachable")
	case errors.Is(err, agentclient.ErrContract):
		s.Logger.Error("agent contract", "err", err)
		writeError(w, 502, "agent_incompatible", "The host agent speaks an incompatible contract version")
	case errors.As(err, &perr) && perr.Status == http.StatusForbidden:
		s.Logger.Error("Proxmox permission", "err", err)
		writeError(w, 502, "proxmox_forbidden", "The Proxmox API token lacks a privilege: "+perr.Message)
	case errors.As(err, &perr):
		s.Logger.Error("Proxmox error", "err", err)
		writeError(w, 502, "proxmox_error", "The Proxmox API reported an error (HTTP "+strconv.Itoa(perr.Status)+")")
	case errors.Is(err, pve.ErrUnavailable):
		s.Logger.Warn("Proxmox unavailable", "err", err)
		writeError(w, 502, "proxmox_unavailable", "The Proxmox API is not reachable")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeError(w, 504, "timeout", "The host did not answer in time")
	default:
		s.internal(w, r, err)
	}
}

func (s *server) needAgent(w http.ResponseWriter) bool {
	if s.Agent == nil {
		writeError(w, 503, "agent_not_configured", "The host agent is not configured")
		return false
	}
	return true
}

func (s *server) needPVE(w http.ResponseWriter) bool {
	if s.PVE == nil {
		writeError(w, 503, "proxmox_not_configured", "The Proxmox API is not configured")
		return false
	}
	return true
}

// agentRead exposes a parameterless read operation of the agent as is: the result has already been checked
// against the contract by the client.
func (s *server) agentRead(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.needAgent(w) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		raw, err := s.Agent.Call(ctx, sessionOf(r).User.Username, op, nil)
		if err != nil {
			s.upstreamError(w, r, err)
			return
		}
		writeJSON(w, 200, raw)
	}
}

type link struct {
	Configured bool   `json:"configured"`
	Reachable  bool   `json:"reachable"`
	Error      string `json:"error,omitempty"`
}

func (s *server) linkError(l *link, err error) {
	switch {
	case errors.Is(err, agentclient.ErrUnavailable), errors.Is(err, pve.ErrUnavailable):
		l.Error = "unreachable"
	case errors.Is(err, agentclient.ErrContract):
		l.Reachable, l.Error = true, "incompatible contract version"
	case pve.IsForbidden(err):
		l.Reachable, l.Error = true, "missing privilege"
	default:
		var perr *pve.Error
		if errors.As(err, &perr) && perr.Status == 401 {
			l.Reachable, l.Error = true, "token refused"
		} else {
			l.Error = "error"
		}
	}
	s.Logger.Warn("upstream check failed", "err", err)
}

// systemInfo never fails because of the host: it reports what is reachable, so the interface can always show
// a status page.
func (s *server) systemInfo(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	user := sessionOf(r).User.Username

	type agentInfo struct {
		link
		AgentVersion    string `json:"agent_version,omitempty"`
		ContractVersion string `json:"contract_version,omitempty"`
	}
	type pveInfo struct {
		link
		Node      string      `json:"node,omitempty"`
		Version   string      `json:"version,omitempty"`
		Container interface{} `json:"container"`
	}
	out := struct {
		Backend map[string]string `json:"backend"`
		Agent   agentInfo         `json:"agent"`
		Proxmox pveInfo           `json:"proxmox"`
		Host    json.RawMessage   `json:"host"`
	}{Backend: map[string]string{"version": s.Version}, Host: json.RawMessage("null")}

	if s.Agent != nil {
		out.Agent.Configured = true
		if v, err := s.Agent.Version(ctx); err != nil {
			s.linkError(&out.Agent.link, err)
			if v != nil {
				out.Agent.AgentVersion, out.Agent.ContractVersion = v.AgentVersion, v.ContractVersion
			}
		} else {
			out.Agent.Reachable = true
			out.Agent.AgentVersion, out.Agent.ContractVersion = v.AgentVersion, v.ContractVersion
			if raw, err := s.Agent.Call(ctx, user, "sys.info", nil); err != nil {
				s.linkError(&out.Agent.link, err)
			} else {
				out.Host = raw
			}
		}
	}
	if s.PVE != nil {
		out.Proxmox.Configured, out.Proxmox.Node = true, s.PVE.Node()
		if v, err := s.PVE.Version(ctx); err != nil {
			s.linkError(&out.Proxmox.link, err)
		} else {
			out.Proxmox.Reachable, out.Proxmox.Version = true, v.Version
			if s.VMID != 0 {
				if g, err := s.PVE.LXCStatus(ctx, s.VMID); err == nil {
					out.Proxmox.Container = g
				}
			}
		}
	}
	writeJSON(w, 200, out)
}

func (s *server) disks(w http.ResponseWriter, r *http.Request) {
	if !s.needPVE(w) {
		return
	}
	s.diskMu.Lock()
	defer s.diskMu.Unlock()
	if s.diskReply != nil && time.Since(s.diskAt) < s.DiskCache {
		writeJSON(w, 200, s.diskReply)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	list, err := s.PVE.Disks(ctx)
	if err != nil {
		s.upstreamError(w, r, err)
		return
	}
	type disk struct {
		pve.Disk
		TemperatureC *int `json:"temperature_c"`
	}
	out := make([]disk, len(list))
	done := make(chan struct{})
	for i := range list {
		out[i].Disk = list[i]
		go func(i int) { // SMART wakes each disk: ask them in parallel
			defer func() { done <- struct{}{} }()
			if sm, err := s.PVE.SMART(ctx, list[i].DevPath); err == nil {
				if t, ok := sm.TemperatureC(); ok {
					out[i].TemperatureC = &t
				}
			}
		}(i)
	}
	for range list {
		<-done
	}
	s.diskReply, s.diskAt = map[string]any{"disks": out}, time.Now()
	writeJSON(w, 200, s.diskReply)
}

func (s *server) smart(w http.ResponseWriter, r *http.Request) {
	if !s.needPVE(w) {
		return
	}
	disk := r.URL.Query().Get("disk")
	if !pve.ValidDisk(disk) {
		writeError(w, 400, "invalid_params", "disk must be a device path such as /dev/sda")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	// Only disks Proxmox itself lists can be queried.
	list, err := s.PVE.Disks(ctx)
	if err != nil {
		s.upstreamError(w, r, err)
		return
	}
	known := false
	for _, d := range list {
		known = known || d.DevPath == disk
	}
	if !known {
		writeError(w, 404, "not_found", "No such disk")
		return
	}
	sm, err := s.PVE.SMART(ctx, disk)
	if err != nil {
		s.upstreamError(w, r, err)
		return
	}
	out := struct {
		*pve.SMART
		TemperatureC *int `json:"temperature_c"`
	}{SMART: sm}
	if t, ok := sm.TemperatureC(); ok {
		out.TemperatureC = &t
	}
	writeJSON(w, 200, out)
}

// ---- jobs, events, reconciler ----

func intParam(r *http.Request, name string, def int) int {
	n, err := strconv.Atoi(r.URL.Query().Get(name))
	if err != nil {
		return def
	}
	return n
}

// ownOnly is "" for a session that may see every user's jobs and events (system.audit), else its own user name:
// role user sees only what it did.
func (s *server) ownOnly(r *http.Request) string {
	u := sessionOf(r).User
	if s.reg.Allowed(u.Role, "system.audit") {
		return ""
	}
	return u.Username
}

func (s *server) jobList(w http.ResponseWriter, r *http.Request) {
	list, err := s.Jobs.ListBy(r.Context(), s.ownOnly(r), r.URL.Query().Get("active") == "true", intParam(r, "limit", 100))
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"jobs": list})
}

func (s *server) jobByID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := chi.URLParam(r, "id")
	if !jobs.ValidID(id) {
		writeError(w, 404, "not_found", "No such job")
		return "", false
	}
	return id, true
}

func (s *server) jobGet(w http.ResponseWriter, r *http.Request) {
	id, ok := s.jobByID(w, r)
	if !ok {
		return
	}
	job, err := s.Jobs.Get(r.Context(), id)
	if errors.Is(err, jobs.ErrNotFound) || err == nil && s.ownOnly(r) != "" && job.CreatedBy != s.ownOnly(r) {
		writeError(w, 404, "not_found", "No such job")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	logs, err := s.Jobs.Logs(r.Context(), id, intParam(r, "after", 0))
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"job": job, "logs": logs})
}

func (s *server) jobCancel(w http.ResponseWriter, r *http.Request) {
	id, ok := s.jobByID(w, r)
	if !ok {
		return
	}
	switch err := s.Jobs.Cancel(r.Context(), id); {
	case errors.Is(err, jobs.ErrNotFound):
		writeError(w, 404, "not_found", "No such job")
	case errors.Is(err, jobs.ErrFinished):
		writeError(w, 409, "job_finished", "The job has already finished")
	case err != nil:
		s.internal(w, r, err)
	default:
		w.WriteHeader(202)
	}
}

func (s *server) jobDummy(w http.ResponseWriter, r *http.Request) {
	p := jobs.SleepParams{Steps: 10, StepMS: 500}
	if !decode(w, r, &p) {
		return
	}
	if err := p.Validate(); err != nil {
		writeError(w, 400, "invalid_params", err.Error())
		return
	}
	job, err := s.Jobs.Enqueue(r.Context(), jobs.KindSleep, "Dummy job", sessionOf(r).User.Username, p)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 202, map[string]any{"job": job})
}

func (s *server) reconcile(w http.ResponseWriter, r *http.Request) {
	var p struct {
		DryRun bool `json:"dry_run"`
	}
	if !decode(w, r, &p) {
		return
	}
	title := "Re-apply configuration"
	if p.DryRun {
		title = "Check configuration"
	}
	job, err := s.Jobs.Enqueue(r.Context(), KindReconcile, title, sessionOf(r).User.Username, p)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 202, map[string]any{"job": job})
}

func (s *server) eventList(w http.ResponseWriter, r *http.Request) {
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	list, err := s.Events.ListBy(r.Context(), s.ownOnly(r), intParam(r, "limit", 100), before)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"events": list})
}
