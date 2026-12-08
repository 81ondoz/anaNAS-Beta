// SPDX-License-Identifier: AGPL-3.0-only

// Package files is the Files module: the backend side of the files of a
// share. It never touches a file itself: every operation goes to the agent, which runs it with the credentials
// of the NAS account linked to the signed-in user. Bytes are streamed between the browser and the agent and
// never stored in the LXC, and every file reply carries the sandbox headers.
package files

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/jobs"
	"github.com/81ondoz/ananas/server/internal/module"
)

// Deps are the services of the API the module uses.
type Deps struct {
	DB     *sql.DB
	Agent  *agentclient.Client // nil: every route answers 503
	Jobs   *jobs.Manager
	Events *eventlog.Log
	// User returns the signed-in user of an authenticated request.
	User func(r *http.Request) auth.User
	// Fresh lets a destructive action through only after a recent confirmation; otherwise it writes
	// 403 confirmation_required and returns false.
	Fresh func(w http.ResponseWriter, r *http.Request) bool
	// Upstream writes the reply for an error of the agent.
	Upstream func(w http.ResponseWriter, r *http.Request, err error)
	Logger   *slog.Logger
}

const (
	maxBody  = 1 << 20
	maxChunk = 64 << 20 // the agent's limit for one fs.write call
)

var uploadIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Module returns the Files module.
func Module(d Deps) *module.Module {
	return &module.Module{
		Name: "files",
		Capabilities: []module.Capability{
			{Name: "files.read", Description: "Browse, search, preview and download files of the shares", User: true},
			{Name: "files.write", Description: "Upload, create, move, copy, compress and extract files", User: true},
			{Name: "files.delete", Description: "Delete files and empty the recycle bin", User: true},
		},
		EventTypes: []string{"files."},
		Routes: func(r chi.Router, need module.Guard) {
			r.With(need("files.read")).Group(func(r chi.Router) {
				r.Get("/files/shares", d.shares)
				r.Get("/files/{share}/list", d.read("fs.list", "path"))
				r.Get("/files/{share}/stat", d.read("fs.stat", "path"))
				r.Get("/files/{share}/search", d.read("fs.search", "path", "query"))
				r.Get("/files/{share}/download", d.download)
				r.Get("/files/{share}/thumbnail", d.thumbnail)
				r.Get("/files/{share}/uploads/{id}", d.uploadStatus)
			})
			r.With(need("files.write")).Group(func(r chi.Router) {
				r.Post("/files/{share}/mkdir", d.write("fs.mkdir"))
				r.Post("/files/{share}/move", d.write("fs.move"))
				r.Put("/files/{share}/uploads/{id}", d.upload)
				r.Post("/files/{share}/copy", d.job("fs.copy", "Copy"))
				r.Post("/files/{share}/archive", d.job("fs.archive", "Compress"))
				r.Post("/files/{share}/extract", d.job("fs.extract", "Extract"))
			})
			r.With(need("files.delete")).Group(func(r chi.Router) {
				r.Post("/files/{share}/delete", d.write("fs.delete"))
				r.Post("/files/{share}/recycle/empty", d.write("fs.recycle.empty"))
			})
		},
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// target is the NAS account and dataset of a request: the user must be linked to a NAS account
// and the share must exist.
type target struct {
	user, account, share, dataset string
}

// linked answers 403 no_nas_account and false when the user has no NAS account and is no domain user
// .
func (d Deps) linked(w http.ResponseWriter, r *http.Request) bool {
	var linked bool
	if err := d.DB.QueryRowContext(r.Context(), `SELECT nas_uid IS NOT NULL OR directory_account IS NOT NULL FROM users WHERE id = ?`, d.User(r).ID).Scan(&linked); err != nil {
		d.Upstream(w, r, err)
		return false
	}
	if !linked {
		writeError(w, 403, "no_nas_account", "The Files app needs a NAS account linked to your user")
	}
	return linked
}

func (d Deps) target(w http.ResponseWriter, r *http.Request) (target, bool) {
	if d.Agent == nil {
		writeError(w, 503, "agent_not_configured", "The host agent is not configured")
		return target{}, false
	}
	if !d.linked(w, r) {
		return target{}, false
	}
	u := d.User(r)
	t := target{user: u.Username, account: u.Username, share: chi.URLParam(r, "share")}
	if u.Account != "" {
		t.account = u.Account // a domain user: the fs child runs with the domain account
	}
	err := d.DB.QueryRowContext(r.Context(), `SELECT name, dataset FROM shares WHERE name = ?`, t.share).Scan(&t.share, &t.dataset)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, 404, "not_found", "No such share")
		return target{}, false
	}
	if err != nil {
		d.Upstream(w, r, err)
		return target{}, false
	}
	return t, true
}

func (t target) params(extra map[string]any) map[string]any {
	p := map[string]any{"account": t.account, "dataset": t.dataset}
	for k, v := range extra {
		p[k] = v
	}
	return p
}

func (d Deps) event(r *http.Request, t target, severity, typ, message string) {
	if d.Events != nil {
		_ = d.Events.Add(r.Context(), severity, typ, t.user, eventlog.Object{Type: "share", ID: t.share}, message, nil)
	}
}

func (d Deps) shares(w http.ResponseWriter, r *http.Request) {
	if !d.linked(w, r) {
		return
	}
	rows, err := d.DB.QueryContext(r.Context(), `SELECT name FROM shares ORDER BY name`)
	if err != nil {
		d.Upstream(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]string{}
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil {
			out = append(out, map[string]string{"name": name})
		}
	}
	writeJSON(w, 200, map[string]any{"shares": out})
}

// read exposes a read operation whose parameters are query values.
func (d Deps) read(op string, keys ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := d.target(w, r)
		if !ok {
			return
		}
		extra := map[string]any{}
		for _, k := range keys {
			extra[k] = r.URL.Query().Get(k)
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		raw, err := d.Agent.Call(ctx, t.user, op, t.params(extra))
		if err != nil {
			d.Upstream(w, r, err)
			return
		}
		writeJSON(w, 200, raw)
	}
}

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

// body are the members the write routes accept; each route passes on only the ones its operation takes.
type body struct {
	Path      *string  `json:"path,omitempty"`
	Paths     []string `json:"paths,omitempty"`
	Src       *string  `json:"src,omitempty"`
	Dst       *string  `json:"dst,omitempty"`
	Overwrite bool     `json:"overwrite,omitempty"`
	Permanent bool     `json:"permanent,omitempty"`
}

func (b body) params() map[string]any {
	data, _ := json.Marshal(b)
	var m map[string]any
	_ = json.Unmarshal(data, &m)
	return m
}

// destructive reports whether an operation with these parameters loses data: it then needs a fresh
// confirmation.
func destructive(op string, b body) bool {
	return op == "fs.recycle.empty" || (op == "fs.delete" && b.Permanent) || b.Overwrite
}

func (d Deps) write(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var b body
		if op != "fs.recycle.empty" && !decode(w, r, &b) {
			return
		}
		if destructive(op, b) && !d.Fresh(w, r) {
			return
		}
		t, ok := d.target(w, r)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
		defer cancel()
		raw, err := d.Agent.Call(ctx, t.user, op, t.params(b.params()))
		if err != nil {
			d.Upstream(w, r, err)
			return
		}
		switch {
		case op == "fs.recycle.empty":
			d.event(r, t, eventlog.Warning, "files.recycle_emptied", t.user+" emptied the recycle bin of "+t.share)
		case op == "fs.delete" && b.Permanent:
			d.event(r, t, eventlog.Warning, "files.deleted", t.user+" permanently deleted "+strconv.Itoa(len(b.Paths))+" items in "+t.share)
		case b.Overwrite:
			d.event(r, t, eventlog.Warning, "files.overwritten", t.user+" replaced existing files in "+t.share)
		}
		writeJSON(w, 200, raw)
	}
}

// job starts an agent job and tracks it as a backend job; the reply is the backend job.
func (d Deps) job(op, verb string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var b body
		if !decode(w, r, &b) {
			return
		}
		if destructive(op, b) && !d.Fresh(w, r) {
			return
		}
		t, ok := d.target(w, r)
		if !ok {
			return
		}
		raw, err := d.Agent.Call(r.Context(), t.user, op, t.params(b.params()))
		if err != nil {
			d.Upstream(w, r, err)
			return
		}
		var started struct {
			JobID string `json:"job_id"`
		}
		_ = json.Unmarshal(raw, &started)
		title := verb + " in " + t.share
		job, err := d.Jobs.Track(context.WithoutCancel(r.Context()), "files."+strings.TrimPrefix(op, "fs."), title, t.user,
			map[string]any{"share": t.share, "request": b.params()}, started.JobID)
		if err != nil {
			d.Upstream(w, r, err)
			return
		}
		writeJSON(w, 202, job)
	}
}

func (d Deps) uploadStatus(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !uploadIDRe.MatchString(id) {
		writeError(w, 400, "invalid_params", "The upload id is 32 lowercase hexadecimal digits")
		return
	}
	t, ok := d.target(w, r)
	if !ok {
		return
	}
	raw, err := d.Agent.Call(r.Context(), t.user, "fs.upload.status", t.params(map[string]any{"upload_id": id}))
	if err != nil {
		d.Upstream(w, r, err)
		return
	}
	writeJSON(w, 200, raw)
}

// upload streams one chunk of a resumable upload to the agent, which stages it inside the target dataset
// ; the LXC never stores it. Query: path, offset, final, overwrite.
func (d Deps) upload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id := chi.URLParam(r, "id")
	offset, err := strconv.ParseInt(q.Get("offset"), 10, 64)
	if !uploadIDRe.MatchString(id) || err != nil || offset < 0 || q.Get("path") == "" {
		writeError(w, 400, "invalid_params", "An upload needs a 32-digit id, a path and an offset")
		return
	}
	final, overwrite := q.Get("final") == "true", q.Get("overwrite") == "true"
	// Only the final chunk replaces a file; the others only append to the staged upload.
	if final && overwrite && !d.Fresh(w, r) {
		return
	}
	if r.ContentLength > maxChunk {
		writeError(w, 413, "too_large", "A chunk is at most 64 MiB")
		return
	}
	t, ok := d.target(w, r)
	if !ok {
		return
	}
	// A chunk from a slow connection may take longer than the server read timeout.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(30 * time.Minute))
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	params := t.params(map[string]any{"path": q.Get("path"), "upload_id": id, "offset": offset, "final": final, "overwrite": overwrite})
	raw, err := d.Agent.Send(ctx, t.user, "fs.write", params, http.MaxBytesReader(w, r.Body, maxChunk), r.ContentLength)
	if err != nil {
		d.Upstream(w, r, err)
		return
	}
	if final && overwrite {
		d.event(r, t, eventlog.Warning, "files.overwritten", t.user+" replaced a file in "+t.share)
	}
	writeJSON(w, 200, raw)
}

// inlineTypes are the only types shown in the browser instead of downloaded: raster images, audio,
// video, PDF and plain text. HTML, SVG and everything else are always attachments.
var inlineTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp",
	".avif": "image/avif", ".bmp": "image/bmp",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg",
	".wav": "audio/wav", ".flac": "audio/flac",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime",
	".pdf": "application/pdf",
	".txt": "text/plain; charset=utf-8", ".log": "text/plain; charset=utf-8", ".md": "text/plain; charset=utf-8",
	".csv": "text/plain; charset=utf-8",
}

// sandbox sets the headers every file reply carries: the content can never run script in the
// interface origin, whatever its type.
func sandbox(w http.ResponseWriter, name string, wantInline bool) {
	h := w.Header()
	ctype, ok := inlineTypes[strings.ToLower(path.Ext(name))]
	disposition := "attachment"
	if ok && wantInline {
		disposition = "inline"
		h.Set("X-Frame-Options", "SAMEORIGIN") // a preview may be framed by the interface
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'; img-src 'self'; media-src 'self'; frame-ancestors 'self'")
	} else {
		ctype = "application/octet-stream"
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'; frame-ancestors 'none'")
	}
	h.Set("Content-Type", ctype)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Disposition", disposition+"; filename*=UTF-8''"+url.PathEscape(name))
	h.Set("Cache-Control", "private, no-store")
}

func (d Deps) download(w http.ResponseWriter, r *http.Request) {
	t, ok := d.target(w, r)
	if !ok {
		return
	}
	p := r.URL.Query().Get("path")
	raw, err := d.Agent.Call(r.Context(), t.user, "fs.stat", t.params(map[string]any{"path": p}))
	if err != nil {
		d.Upstream(w, r, err)
		return
	}
	var st struct {
		Name  string    `json:"name"`
		Type  string    `json:"type"`
		Size  int64     `json:"size"`
		MTime time.Time `json:"mtime"`
	}
	_ = json.Unmarshal(raw, &st)
	if st.Type == "dir" {
		writeError(w, 400, "invalid_params", "A folder cannot be downloaded; compress it first")
		return
	}
	f := &agentFile{ctx: r.Context(), d: d, t: t, path: p, size: st.Size}
	defer f.Close()
	sandbox(w, st.Name, r.URL.Query().Get("inline") == "1")
	http.ServeContent(w, r, "", st.MTime, f)
}

func (d Deps) thumbnail(w http.ResponseWriter, r *http.Request) {
	t, ok := d.target(w, r)
	if !ok {
		return
	}
	size, _ := strconv.Atoi(r.URL.Query().Get("size"))
	if size == 0 {
		size = 256
	}
	meta, rc, err := d.Agent.Fetch(r.Context(), t.user, "fs.thumbnail", t.params(map[string]any{"path": r.URL.Query().Get("path"), "size": size}))
	if err != nil {
		d.Upstream(w, r, err)
		return
	}
	defer rc.Close()
	var m struct {
		Size int64 `json:"size"`
	}
	_ = json.Unmarshal(meta, &m)
	sandbox(w, "thumbnail.jpg", true)
	// A request that names the version of the file (its size and time) is for those bytes: the browser keeps
	// the answer and asks again only when the file changes. Kept for the session that asked only (Vary), so another
	// user of the same browser is checked by the server; signing out clears the browser's copies.
	cache := "private, max-age=300"
	if v := r.URL.Query().Get("v"); v != "" && len(v) <= 64 {
		cache = "private, max-age=2592000, immutable"
	}
	w.Header().Set("Cache-Control", cache)
	w.Header().Set("Vary", "Cookie")
	w.Header().Set("Content-Length", strconv.FormatInt(m.Size, 10))
	_, _ = io.Copy(w, rc)
}

// agentFile is an io.ReadSeeker over fs.read for http.ServeContent (Range, If-Range, HEAD): a read after a
// seek asks the agent for the bytes from that offset; nothing is buffered beyond the copy in progress.
type agentFile struct {
	ctx  context.Context
	d    Deps
	t    target
	path string
	size int64
	off  int64
	body io.ReadCloser
}

func (f *agentFile) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += f.off
	case io.SeekEnd:
		offset += f.size
	}
	if offset < 0 {
		return 0, errors.New("negative offset")
	}
	if offset != f.off {
		f.Close()
	}
	f.off = offset
	return offset, nil
}

func (f *agentFile) Read(p []byte) (int, error) {
	if f.off >= f.size {
		return 0, io.EOF
	}
	if f.body == nil {
		_, rc, err := f.d.Agent.Fetch(f.ctx, f.t.user, "fs.read", f.t.params(map[string]any{"path": f.path, "offset": f.off}))
		if err != nil {
			return 0, err
		}
		f.body = rc
	}
	n, err := f.body.Read(p)
	f.off += int64(n)
	return n, err
}

func (f *agentFile) Close() error {
	if f.body != nil {
		err := f.body.Close()
		f.body = nil
		return err
	}
	return nil
}

// Remote follows the jobs of the agent for the job manager.
type Remote struct{ Agent *agentclient.Client }

// Status implements jobs.Remote.
func (rm Remote) Status(ctx context.Context, id string, after int) (jobs.RemoteStatus, error) {
	raw, err := rm.Agent.Call(ctx, "system", "jobs.status", map[string]any{"id": id, "after": after})
	var aerr *agentclient.Error
	if errors.As(err, &aerr) && aerr.Code == "not_found" {
		return jobs.RemoteStatus{}, jobs.ErrRemoteGone
	}
	if err != nil {
		return jobs.RemoteStatus{}, err
	}
	var st struct {
		Job struct {
			State    string          `json:"state"`
			Progress int             `json:"progress"`
			Message  string          `json:"message"`
			Result   json.RawMessage `json:"result"`
			Error    *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		} `json:"job"`
		Lines []jobs.LogLine `json:"lines"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return jobs.RemoteStatus{}, err
	}
	out := jobs.RemoteStatus{State: st.Job.State, Progress: st.Job.Progress, Message: st.Job.Message, Result: st.Job.Result, Lines: st.Lines}
	if st.Job.Error != nil {
		out.Error = st.Job.Error.Message
		out.Code = st.Job.Error.Code
	}
	return out, nil
}

// Cancel implements jobs.Remote.
func (rm Remote) Cancel(ctx context.Context, id string) error {
	_, err := rm.Agent.Call(ctx, "system", "jobs.cancel", map[string]any{"id": id})
	return err
}
