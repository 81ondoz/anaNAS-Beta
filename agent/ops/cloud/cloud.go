// SPDX-License-Identifier: AGPL-3.0-only

// Package cloud implements the Cloud operations: cloud accounts
// ("remotes") whose credentials stay on the host and are never returned, sync tasks saved on the host and run
// by id as jobs with the credentials of the NAS account that owns the task, the snapshot taken before every
// run, and the upload of the configuration backup. rclone is the pinned binary of the agent package and never
// runs as root; no secret reaches its command line: each run gets a copy of its remote's section in a 0600
// file owned by the run's account, and a refreshed token is copied back when the run ends.
package cloud

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/jobs"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
	"github.com/81ondoz/ananas/agent/ops/fs"
)

// ServiceUser runs the rclone work that owns no data: sign-ins, account tests, the backup upload.
const ServiceUser = "ananas-svc"

// Runner runs the pinned rclone with args as cred, in dir (its HOME), and returns its standard output.
type Runner func(ctx context.Context, cred fs.Cred, dir string, args ...string) ([]byte, error)

// RCRunner starts "rclone rcd" on a unix socket in dir as cred with the configuration file dir/rclone.conf,
// posts body to the remote-control method and stops it: the values travel in the request body, never on a
// command line.
type RCRunner func(ctx context.Context, cred fs.Cred, dir, method string, body any) (json.RawMessage, error)

// Deps are what the operations need. The directories are the production ones unless a test changes them.
type Deps struct {
	Sys   sysexec.System
	Pools *validate.Pools
	Jobs  *jobs.Manager
	Etc   string // /etc/ananas/rclone: remotes and tasks, root only
	Var   string // /var/lib/ananas/rclone: run directories and task state
	Tmp   string // /run/ananas/rclone: sign-ins waiting for a 2FA code (tmpfs, gone at reboot)
	// Backup is where the configuration backups are kept on the host.
	Backup string
	Rclone string
	Run    Runner
	RC     RCRunner
	HTTP   *http.Client
	// Endpoints of the OAuth providers; tests point them at a local server.
	Endpoints map[string]string
	// Chown gives a path to an account; nil means os.Lchown.
	Chown func(path string, uid, gid int) error
	Now   func() time.Time
	// AllowLocalWebDAV lets a WebDAV account name this host itself (loopback, link-local, one of its own
	// addresses): the development switch dev_allow_local_webdav of agent.yaml, for a stand-in served on the host
	//. Off, such an account is refused: its runs would be requests from the hypervisor.
	AllowLocalWebDAV bool
	// Lookup resolves a host name and LocalAddrs lists this host's addresses; nil means the system's.
	Lookup     func(ctx context.Context, host string) ([]net.IP, error)
	LocalAddrs func() ([]net.IP, error)
}

// Production returns the Deps of the real host.
func Production(sys sysexec.System, pools *validate.Pools, jm *jobs.Manager) Deps {
	return Deps{Sys: sys, Pools: pools, Jobs: jm, Etc: "/etc/ananas/rclone", Var: "/var/lib/ananas/rclone",
		Tmp: "/run/ananas/rclone", Backup: "/var/lib/ananas/backup", Rclone: "/opt/ananas/bin/rclone",
		Run: RunRclone("/opt/ananas/bin/rclone"), RC: RunRC("/opt/ananas/bin/rclone"),
		HTTP: &http.Client{Timeout: 30 * time.Second}, Endpoints: DefaultEndpoints, Now: time.Now}
}

var idRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

func badParams(format string, args ...any) error {
	return apierr.New(apierr.InvalidParams, format, args...)
}

func checkID(kind, id string) error {
	if !idRe.MatchString(id) {
		return badParams("invalid %s id", kind)
	}
	return nil
}

func (d Deps) now() time.Time {
	if d.Now == nil {
		return time.Now()
	}
	return d.Now()
}

func (d Deps) chown(path string, c fs.Cred) error {
	if d.Chown != nil {
		return d.Chown(path, c.UID, c.GID)
	}
	return os.Lchown(path, c.UID, c.GID)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x", b)
}

// writeRoot replaces a root-only file atomically.
func writeRoot(name string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		return err
	}
	tmp := name + ".tmp-" + randomHex(4)
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, name)
}

func readJSON(name string, v any) error {
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// svc resolves the service user; it is a system account, so fs.Account (anaNAS range only) does not apply.
func (d Deps) svc() (fs.Cred, error) {
	uid, ok := validate.AccountID(d.Sys.Files, "etc/passwd", ServiceUser)
	if !ok || uid < 1 {
		return fs.Cred{}, apierr.New(apierr.NotInstalled, "the user %s is missing: reinstall the agent package", ServiceUser)
	}
	passwd, _ := iofs.ReadFile(d.Sys.Files, "etc/passwd")
	for _, line := range strings.Split(string(passwd), "\n") {
		if f := strings.Split(line, ":"); len(f) >= 4 && f[0] == ServiceUser {
			if gid, err := strconv.Atoi(f[3]); err == nil && gid > 0 {
				return fs.Cred{UID: uid, GID: gid, Groups: []int{gid}}, nil
			}
		}
	}
	return fs.Cred{}, apierr.New(apierr.Internal, "the user %s has no valid group", ServiceUser)
}

// Ops returns the cloud operations. They take the family lock except the run, which only starts a job.
func Ops(d Deps) []registry.Op {
	return []registry.Op{
		{Name: "cloud.oauth.start", Handler: d.oauthStart},
		{Name: "cloud.remote.create", Handler: d.remoteCreate, Sensitive: true},
		{Name: "cloud.remote.verify", Handler: d.remoteVerify, Sensitive: true},
		{Name: "cloud.remote.list", Handler: d.remoteList},
		{Name: "cloud.remote.test", Handler: d.remoteTest},
		{Name: "cloud.remote.delete", Handler: d.remoteDelete},
		{Name: "cloud.task.apply", Handler: d.taskApply},
		{Name: "cloud.task.delete", Handler: d.taskDelete},
		{Name: "cloud.task.list", Handler: d.taskList},
		{Name: "cloud.task.run", Handler: d.taskRun, NoLock: true},
		{Name: "cloud.backup.upload", Handler: d.backupUpload, NoLock: true},
	}
}

// ---- remotes ----

// Remote is what the agent tells about an account: never a token, a password or a cookie.
type Remote struct {
	Remote          string     `json:"remote"`
	Type            string     `json:"type"`
	Service         string     `json:"service,omitempty"`
	State           string     `json:"state"` // ready, pending_code
	AuthenticatedAt *time.Time `json:"authenticated_at,omitempty"`
	// SessionExpiresAt is when an iCloud trust token runs out (30 days after the sign-in, rclone v1.75).
	SessionExpiresAt *time.Time `json:"session_expires_at,omitempty"`
}

type remoteMeta struct {
	Type            string    `json:"type"`
	Service         string    `json:"service,omitempty"`
	AuthenticatedAt time.Time `json:"authenticated_at"`
}

func (d Deps) confPath(id string) string { return filepath.Join(d.Etc, "remotes", id+".conf") }
func (d Deps) metaPath(id string) string { return filepath.Join(d.Etc, "remotes", id+".json") }

// remoteSection reads the saved section of a remote.
func (d Deps) remoteSection(id string) (section, remoteMeta, error) {
	var meta remoteMeta
	if err := readJSON(d.metaPath(id), &meta); err != nil {
		return nil, meta, apierr.New(apierr.NotFound, "no cloud account %s", id)
	}
	data, err := os.ReadFile(d.confPath(id))
	if err != nil {
		return nil, meta, apierr.New(apierr.NotFound, "no cloud account %s", id)
	}
	s, ok := parseSection(data, id)
	if !ok {
		return nil, meta, apierr.New(apierr.Internal, "the configuration of %s is damaged", id)
	}
	return s, meta, nil
}

// saveRemote writes the section and the facts the interface may see. An iCloud password is never kept: it
// was needed only to sign in.
func (d Deps) saveRemote(id string, s section, meta remoteMeta) error {
	if meta.Type == "iclouddrive" {
		delete(s, "password")
	}
	data, err := s.render(id)
	if err != nil {
		return err
	}
	if err := writeRoot(d.confPath(id), data); err != nil {
		return apierr.New(apierr.Internal, "cannot save the cloud account")
	}
	raw, _ := json.Marshal(meta)
	if err := writeRoot(d.metaPath(id), raw); err != nil {
		return apierr.New(apierr.Internal, "cannot save the cloud account")
	}
	return nil
}

type remoteParams struct {
	Remote      string `json:"remote"`
	Type        string `json:"type"`
	RedirectURL string `json:"redirect_url"` // OAuth: the address the browser landed on (secret: it holds the code)
	AppleID     string `json:"apple_id"`
	Password    string `json:"password"` // iCloud or WebDAV (secret)
	Service     string `json:"service"`  // iCloud: drive or photos
	URL         string `json:"url"`      // WebDAV
	User        string `json:"user"`     // WebDAV
	Vendor      string `json:"vendor"`   // WebDAV: rclone, nextcloud, owncloud, other
	Code        string `json:"code"`     // iCloud 2FA (secret)
	Replace     bool   `json:"replace"`  // sign in again to an existing account (re-authentication)
}

var (
	appleIDRe = regexp.MustCompile(`^[^\s@:]{1,64}@[A-Za-z0-9.-]{1,190}$`)
	codeRe    = regexp.MustCompile(`^([0-9]{1,8}|sms)$`) // the code, "sms", or the number of a phone in the list
	urlRe     = regexp.MustCompile(`^https?://[A-Za-z0-9.:\[\]-]+(/[A-Za-z0-9._~%/-]*)?$`)
	userRe    = regexp.MustCompile(`^[A-Za-z0-9._@+-]{1,128}$`)
)

func (d Deps) remoteCreate(ctx context.Context, raw json.RawMessage) (any, error) {
	var p remoteParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badParams("invalid parameters")
	}
	if err := checkID("remote", p.Remote); err != nil {
		return nil, err
	}
	_, statErr := os.Stat(d.metaPath(p.Remote))
	if exists := statErr == nil; exists != p.Replace {
		if exists {
			return nil, apierr.New(apierr.AlreadyExists, "the cloud account %s exists already", p.Remote)
		}
		return nil, apierr.New(apierr.NotFound, "no cloud account %s", p.Remote)
	}
	if p.Replace {
		if _, meta, err := d.remoteSection(p.Remote); err != nil {
			return nil, err
		} else if meta.Type != p.Type {
			return nil, badParams("the account %s is of type %s", p.Remote, meta.Type)
		}
	}
	switch p.Type {
	case "onedrive", "drive":
		return d.oauthFinish(ctx, p)
	case "iclouddrive":
		return d.icloudStart(ctx, p)
	case "webdav":
		return d.webdavCreate(ctx, p)
	}
	return nil, badParams("unknown account type")
}

// localHost reports whether a WebDAV host names this machine: a loopback, link-local or unspecified address, a
// "localhost" name, one of the host's own addresses, or a name that resolves to any of those now. A name that does
// not resolve is let through (rclone fails on it later); one resolved again to a local address at run time (DNS
// rebinding) is not caught here.
func (d Deps) localHost(ctx context.Context, host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ips := []net.IP{}
	if ip := net.ParseIP(h); ip != nil {
		ips = append(ips, ip)
	} else {
		lookup := d.Lookup
		if lookup == nil {
			lookup = func(ctx context.Context, host string) ([]net.IP, error) {
				return net.DefaultResolver.LookupIP(ctx, "ip", host)
			}
		}
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		got, err := lookup(c, h)
		if err != nil {
			return false
		}
		ips = append(ips, got...)
	}
	local := d.LocalAddrs
	if local == nil {
		local = func() ([]net.IP, error) {
			addrs, err := net.InterfaceAddrs()
			out := []net.IP{}
			for _, a := range addrs {
				if n, ok := a.(*net.IPNet); ok {
					out = append(out, n.IP)
				}
			}
			return out, err
		}
	}
	mine, _ := local()
	for _, ip := range ips {
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() ||
			ip.IsInterfaceLocalMulticast() {
			return true
		}
		for _, m := range mine {
			if m.Equal(ip) {
				return true
			}
		}
	}
	return false
}

func (d Deps) webdavCreate(ctx context.Context, p remoteParams) (any, error) {
	if !urlRe.MatchString(p.URL) || len(p.URL) > 512 {
		return nil, badParams("invalid WebDAV address")
	}
	u, err := url.Parse(p.URL)
	if err != nil || u.Hostname() == "" {
		return nil, badParams("invalid WebDAV address")
	}
	if !d.AllowLocalWebDAV && d.localHost(ctx, u.Hostname()) {
		return nil, badParams("a WebDAV account cannot name this host itself (loopback, link-local or its own address)")
	}
	if p.User != "" && !userRe.MatchString(p.User) {
		return nil, badParams("invalid WebDAV user")
	}
	if strings.ContainsAny(p.Password, "\r\n\x00") || len(p.Password) > 256 {
		return nil, badParams("invalid WebDAV password")
	}
	vendor := p.Vendor
	if vendor == "" {
		vendor = "other"
	}
	if vendor != "rclone" && vendor != "nextcloud" && vendor != "owncloud" && vendor != "other" {
		return nil, badParams("invalid WebDAV vendor")
	}
	s := section{"type": "webdav", "url": p.URL, "vendor": vendor}
	if p.User != "" {
		s["user"] = p.User
	}
	if p.Password != "" {
		s["pass"] = obscure(p.Password) // the only credential of a WebDAV account: kept, in the root-only file
	}
	if err := d.saveRemote(p.Remote, s, remoteMeta{Type: "webdav", AuthenticatedAt: d.now().UTC()}); err != nil {
		return nil, err
	}
	return Remote{Remote: p.Remote, Type: "webdav", State: "ready"}, nil
}

func (d Deps) remoteList(ctx context.Context, _ json.RawMessage) (any, error) {
	d.Reap(ctx)
	entries, _ := os.ReadDir(filepath.Join(d.Etc, "remotes"))
	out := []Remote{}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !idRe.MatchString(id) {
			continue
		}
		var meta remoteMeta
		if readJSON(d.metaPath(id), &meta) != nil {
			continue
		}
		out = append(out, d.describe(id, meta))
	}
	// Sign-ins that wait for their 2FA code and have no saved account yet.
	pending, _ := os.ReadDir(d.Tmp)
	for _, e := range pending {
		id := e.Name()
		if !idRe.MatchString(id) {
			continue
		}
		if _, err := os.Stat(d.metaPath(id)); err != nil && d.pendingFresh(id) {
			out = append(out, Remote{Remote: id, Type: "iclouddrive", State: "pending_code"})
		}
	}
	return map[string]any{"remotes": out}, nil
}

func (d Deps) describe(id string, meta remoteMeta) Remote {
	at := meta.AuthenticatedAt
	r := Remote{Remote: id, Type: meta.Type, Service: meta.Service, State: "ready", AuthenticatedAt: &at}
	if meta.Type == "iclouddrive" {
		exp := at.Add(30 * 24 * time.Hour)
		r.SessionExpiresAt = &exp
	}
	if d.pendingFresh(id) {
		r.State = "pending_code"
	}
	return r
}

func (d Deps) remoteDelete(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		Remote string `json:"remote"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || checkID("remote", p.Remote) != nil {
		return nil, badParams("invalid remote id")
	}
	if _, _, err := d.remoteSection(p.Remote); err != nil {
		return nil, err
	}
	tasks, _ := d.tasks()
	for _, t := range tasks {
		if t.Remote == p.Remote {
			return nil, apierr.New(apierr.Busy, "the task %s uses this account", t.ID)
		}
	}
	_ = os.Remove(d.confPath(p.Remote))
	_ = os.Remove(d.metaPath(p.Remote))
	_ = os.RemoveAll(filepath.Join(d.Tmp, p.Remote))
	return map[string]string{"remote": p.Remote}, nil
}

// remoteTest signs in with the saved credentials as the service user and reports the used space when the
// backend knows it. A refreshed token is kept.
func (d Deps) remoteTest(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		Remote string `json:"remote"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || checkID("remote", p.Remote) != nil {
		return nil, badParams("invalid remote id")
	}
	cred, err := d.svc()
	if err != nil {
		return nil, err
	}
	res := map[string]any{"remote": p.Remote, "ok": true}
	err = d.withConfig(p.Remote, cred, func(dir, conf string) error {
		base := []string{"--config", conf, "--cache-dir", filepath.Join(dir, "cache"), "--low-level-retries", "2", "--retries", "1"}
		if _, err := d.Run(ctx, cred, dir, append(base, "lsjson", "--max-depth", "1", p.Remote+":")...); err != nil {
			return err
		}
		if out, err := d.Run(ctx, cred, dir, append(base, "about", "--json", p.Remote+":")...); err == nil {
			var about struct {
				Total *int64 `json:"total"`
				Used  *int64 `json:"used"`
				Free  *int64 `json:"free"`
			}
			if json.Unmarshal(out, &about) == nil {
				res["total_bytes"], res["used_bytes"], res["free_bytes"] = about.Total, about.Used, about.Free
			}
		}
		return nil
	})
	if err != nil {
		var ae *apierr.Error
		if errors.As(err, &ae) && ae.Code != apierr.ExecFailed {
			return nil, err
		}
		return map[string]any{"remote": p.Remote, "ok": false, "message": sysexec.FirstLine(err.Error())}, nil
	}
	return res, nil
}

// ---- per-run copies of a remote's section ----

// keepKeys are the keys a run may change in its copy and that are copied back: the token rclone refreshes and
// the iCloud session state. A run can never change the type, the address or the account of a remote.
var keepKeys = []string{"token", "cookies", "trust_token", "auth_session"}

// runDir creates a private directory for one run, owned by cred, with the remote's section in rclone.conf
// (0600). meta is the root-only record that ties the directory to its remote for the copy-back.
func (d Deps) runDir(remote string, cred fs.Cred, job string) (dir, conf string, err error) {
	s, _, err := d.remoteSection(remote)
	if err != nil {
		return "", "", err
	}
	data, err := s.render(remote)
	if err != nil {
		return "", "", apierr.New(apierr.Internal, "the configuration of %s is damaged", remote)
	}
	for _, p := range []string{d.Var, filepath.Join(d.Var, "run")} {
		if err := os.MkdirAll(p, 0o711); err != nil {
			return "", "", apierr.New(apierr.Internal, "cannot create the run directory")
		}
		_ = os.Chmod(p, 0o711) // traversable by the run's account, not listable
	}
	id := randomHex(12)
	dir = filepath.Join(d.Var, "run", id)
	conf = filepath.Join(dir, "rclone.conf")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", "", apierr.New(apierr.Internal, "cannot create the run directory")
	}
	if err := os.WriteFile(conf, data, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", apierr.New(apierr.Internal, "cannot write the run configuration")
	}
	m, _ := json.Marshal(runMeta{Remote: remote, Job: job, Created: d.now().UTC()})
	if err := writeRoot(filepath.Join(d.Var, "runs", id+".json"), m); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", apierr.New(apierr.Internal, "cannot record the run")
	}
	for _, p := range []string{conf, dir} {
		if err := d.chown(p, cred); err != nil {
			_ = os.RemoveAll(dir)
			return "", "", apierr.New(apierr.Internal, "cannot give the run directory to its account")
		}
	}
	return dir, conf, nil
}

type runMeta struct {
	Remote  string    `json:"remote"`
	Job     string    `json:"job,omitempty"`
	Created time.Time `json:"created"`
}

// withConfig runs fn with a per-run copy of the remote's section and copies the refreshed keys back.
func (d Deps) withConfig(remote string, cred fs.Cred, fn func(dir, conf string) error) error {
	dir, conf, err := d.runDir(remote, cred, "")
	if err != nil {
		return err
	}
	defer d.finishRun(filepath.Base(dir))
	return fn(dir, conf)
}

// finishRun copies the keys a run may refresh back into the saved remote and removes the run directory. The
// file was writable by the run's account: it is opened beneath the directory (no link out of it), read with a
// size limit and only keepKeys are taken from it.
func (d Deps) finishRun(id string) {
	metaFile := filepath.Join(d.Var, "runs", id+".json")
	dir := filepath.Join(d.Var, "run", id)
	defer os.Remove(metaFile)
	defer os.RemoveAll(dir)
	var meta runMeta
	if readJSON(metaFile, &meta) != nil || !idRe.MatchString(meta.Remote) {
		return
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()
	fi, err := root.Lstat("rclone.conf")
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 1<<20 {
		return
	}
	data, err := root.ReadFile("rclone.conf")
	if err != nil {
		return
	}
	run, ok := parseSection(data, meta.Remote)
	saved, _, err := d.remoteSection(meta.Remote)
	if !ok || err != nil {
		return
	}
	changed := false
	for _, k := range keepKeys {
		if v, ok := run[k]; ok && v != saved[k] && !strings.ContainsAny(v, "\r\n\x00") {
			saved[k], changed = v, true
		}
	}
	if !changed {
		return
	}
	if out, err := saved.render(meta.Remote); err == nil {
		_ = writeRoot(d.confPath(meta.Remote), out)
	}
}

// Reap finishes the runs of jobs that have ended (the copy-back of a refreshed token) and the directories of
// runs that never started. It is cheap and idempotent: the agent calls it on its own and before listing.
func (d Deps) Reap(ctx context.Context) {
	d.reapPending()
	entries, _ := os.ReadDir(filepath.Join(d.Var, "runs"))
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		var meta runMeta
		if readJSON(filepath.Join(d.Var, "runs", e.Name()), &meta) != nil {
			continue
		}
		if meta.Job == "" {
			if d.now().Sub(meta.Created) > time.Hour {
				d.finishRun(id)
			}
			continue
		}
		if d.Jobs == nil {
			continue
		}
		sum, _, err := d.Jobs.Status(ctx, meta.Job, 1<<30)
		if err != nil || sum.State != jobs.Running {
			d.finishRun(id)
		}
	}
}

// ReapLoop calls Reap every minute until ctx ends.
func (d Deps) ReapLoop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		d.Reap(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
