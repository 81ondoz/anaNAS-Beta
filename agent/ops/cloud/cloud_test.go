// SPDX-License-Identifier: AGPL-3.0-only

package cloud

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/jobs"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
	"github.com/81ondoz/ananas/agent/ops/fs"
)

// host answers zfs from a table, and systemd-run and systemctl like a host where units stay active.
type host struct {
	mu     sync.Mutex
	zfs    map[string]string
	active map[string]bool
	calls  [][]string
}

func (h *host) Run(_ context.Context, name string, args ...string) (sysexec.Result, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, append([]string{name}, args...))
	switch {
	case name == "systemd-run":
		h.active[strings.TrimPrefix(args[0], "--unit=")] = true
	case name == "systemctl" && args[0] == "is-active":
		if h.active[args[1]] {
			return sysexec.Result{Stdout: []byte("active\n")}, nil
		}
		return sysexec.Result{Stdout: []byte("inactive\n")}, &sysexec.ExitError{Name: name, ExitCode: 3}
	case name == "zfs":
		if out, ok := h.zfs[strings.Join(args, " ")]; ok {
			return sysexec.Result{Stdout: []byte(out)}, nil
		}
		if args[0] == "snapshot" || args[0] == "destroy" {
			return sysexec.Result{}, nil
		}
		return sysexec.Result{}, &sysexec.ExitError{Name: name, ExitCode: 1, Stderr: "dataset does not exist"}
	}
	return sysexec.Result{}, nil
}

func (h *host) ran(prefix string) [][]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out [][]string
	for _, c := range h.calls {
		if strings.HasPrefix(strings.Join(c, " "), prefix) {
			out = append(out, c)
		}
	}
	return out
}

type fixture struct {
	d    Deps
	h    *host
	mp   string
	reg  *optest.Harness
	rc   []map[string]any
	runs [][]string
}

var plainPath = regexp.MustCompile(`^(/[A-Za-z0-9_.:-]+)+$`)

func setup(t *testing.T) *fixture {
	base := t.TempDir()
	mp := filepath.ToSlash(filepath.Join(base, "team"))
	if !plainPath.MatchString(mp) {
		t.Skip("the temporary directory is not a plain Unix path")
	}
	if err := os.MkdirAll(mp+"/Docs/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	h := &host{active: map[string]bool{}, zfs: map[string]string{
		"list -H -o name,type,mountpoint,mounted -r -t filesystem,volume tank/team": "tank/team\tfilesystem\t" + mp + "\tyes\n",
	}}
	files := fstest.MapFS{
		"etc/passwd":          {Data: []byte("alice:x:2001:2000::/:/usr/sbin/nologin\nananas-svc:x:998:998::/nonexistent:/usr/sbin/nologin\n")},
		"etc/group":           {Data: []byte("ananas-users:x:2000:\nananas-svc:x:998:\n")},
		"proc/self/mountinfo": {Data: []byte("90 1 0:50 / " + mp + " rw - zfs tank/team rw\n")},
	}
	sys := sysexec.System{Exec: h, Files: files}
	jm := &jobs.Manager{Sys: sys, Dir: base + "/jobs", LogDir: base + "/logs", Exe: "/opt/ananas/bin/ananas-agent", Now: time.Now}
	f := &fixture{h: h, mp: mp}
	f.d = Deps{Sys: sys, Pools: validate.NewPools("tank"), Jobs: jm, Etc: base + "/etc", Var: base + "/var", Tmp: base + "/run",
		Backup: base + "/backup", Rclone: "/opt/ananas/bin/rclone", Chown: func(string, int, int) error { return nil }, Now: time.Now,
		Endpoints: map[string]string{}, HTTP: http.DefaultClient,
		Lookup: func(_ context.Context, host string) ([]net.IP, error) {
			switch host {
			case "dav.example":
				return []net.IP{net.ParseIP("203.0.113.7")}, nil
			case "rebind.example":
				return []net.IP{net.ParseIP("203.0.113.8"), net.ParseIP("127.0.0.1")}, nil
			case "nas.example":
				return []net.IP{net.ParseIP("192.168.10.200")}, nil
			}
			return nil, errors.New("no such host")
		},
		LocalAddrs: func() ([]net.IP, error) {
			return []net.IP{net.ParseIP("192.168.10.200"), net.ParseIP("10.255.255.1"), net.ParseIP("fd00::5")}, nil
		},
		Run: func(_ context.Context, c fs.Cred, _ string, args ...string) ([]byte, error) {
			if c.UID < 1 {
				t.Fatal("rclone as root")
			}
			f.runs = append(f.runs, args)
			if args[len(args)-2] == "about" || (len(args) > 1 && args[len(args)-3] == "about") {
				return []byte(`{"total":100,"used":40,"free":60}`), nil
			}
			return []byte("[]"), nil
		},
	}
	f.reg = optest.New(t, append(Ops(f.d), BackupOps(f.d)...))
	return f
}

func (f *fixture) webdav(t *testing.T, id string) {
	t.Helper()
	f.reg.Call("cloud.remote.create", `{"remote":"`+id+`","type":"webdav","url":"http://10.0.0.5:8080/dav","user":"bob","password":"pw-secret","vendor":"rclone"}`, nil)
}

func TestWebdavAccountNeverShowsItsPassword(t *testing.T) {
	f := setup(t)
	f.webdav(t, "dav")
	var list struct{ Remotes []Remote }
	f.reg.Call("cloud.remote.list", `{}`, &list)
	raw, _ := json.Marshal(list)
	if len(list.Remotes) != 1 || strings.Contains(string(raw), "pw-secret") || strings.Contains(string(raw), "pass") {
		t.Fatalf("list: %s", raw)
	}
	conf, _ := os.ReadFile(f.d.confPath("dav"))
	s, _ := parseSection(conf, "dav")
	if p, err := reveal(s["pass"]); err != nil || p != "pw-secret" || strings.Contains(string(conf), "pw-secret") {
		t.Fatalf("saved: %s", conf)
	}
	for _, e := range f.reg.Audit.Entries() {
		if b, _ := json.Marshal(e); strings.Contains(string(b), "pw-secret") {
			t.Fatal("the password reached the audit log")
		}
	}
	f.reg.Fail("cloud.remote.create", `{"remote":"dav","type":"webdav","url":"http://x"}`, apierr.AlreadyExists)
}

func TestHostileRemoteParameters(t *testing.T) {
	f := setup(t)
	for _, bad := range optest.MaliciousNames {
		f.reg.Fail("cloud.remote.create", `{"remote":`+optest.JSONString(bad)+`,"type":"webdav","url":"http://x"}`, apierr.InvalidParams)
		f.reg.Fail("cloud.remote.test", `{"remote":`+optest.JSONString(bad)+`}`, apierr.InvalidParams)
	}
	for _, u := range []string{"http://x\n[evil]\ntype = local", "file:///etc", "http://x/a b", "javascript:alert(1)"} {
		f.reg.Fail("cloud.remote.create", `{"remote":"dav","type":"webdav","url":`+optest.JSONString(u)+`}`, apierr.InvalidParams)
	}
	f.reg.Fail("cloud.remote.create", `{"remote":"dav","type":"webdav","url":"http://x","password":"a\nb"}`, apierr.InvalidParams)
	f.reg.Fail("cloud.remote.create", `{"remote":"dav","type":"local","url":"http://x"}`, apierr.InvalidParams)
	if _, err := (section{"url": "a\n[x]"}).render("dav"); err == nil {
		t.Fatal("a line break reached the configuration file")
	}
}

func TestOAuthPasteFlow(t *testing.T) {
	f := setup(t)
	var gotCode, gotVerifier string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			gotCode, gotVerifier = r.Form.Get("code"), r.Form.Get("code_verifier")
			if r.Form.Get("client_secret") == "" || r.Form.Get("redirect_uri") != "http://localhost:53682/" {
				w.WriteHeader(400)
				_, _ = io.WriteString(w, `{"error":"invalid_client"}`)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"AT","refresh_token":"RT","token_type":"Bearer","expires_in":3600}`)
		case "/drive":
			if r.Header.Get("Authorization") != "Bearer AT" {
				w.WriteHeader(401)
			}
			_, _ = io.WriteString(w, `{"id":"b!abc123","driveType":"personal"}`)
		}
	}))
	defer srv.Close()
	f.d.Endpoints = map[string]string{"onedrive.auth": srv.URL + "/auth", "onedrive.token": srv.URL + "/token", "onedrive.drive": srv.URL + "/drive"}
	f.reg = optest.New(t, Ops(f.d))
	var start struct {
		AuthURL string `json:"auth_url"`
	}
	f.reg.Call("cloud.oauth.start", `{"remote":"od","type":"onedrive"}`, &start)
	u, _ := url.Parse(start.AuthURL)
	state := u.Query().Get("state")
	if state == "" || u.Query().Get("code_challenge") == "" || u.Query().Get("client_id") != oauthClients["onedrive"].id {
		t.Fatalf("auth url: %s", start.AuthURL)
	}
	paste := func(addr string) string {
		return `{"remote":"od","type":"onedrive","redirect_url":` + optest.JSONString(addr) + `}`
	}
	f.reg.Fail("cloud.remote.create", paste("http://localhost:53682/?code=C&state=wrong"), apierr.InvalidParams)
	f.reg.Fail("cloud.remote.create", paste("http://evil.example/?code=C&state="+state), apierr.InvalidParams)
	f.reg.Fail("cloud.remote.create", paste("https://localhost:53682/?code=C&state="+state), apierr.InvalidParams)
	f.reg.Fail("cloud.remote.create", paste("http://localhost:53682/?error=access_denied&state="+state), apierr.Forbidden)
	f.reg.Call("cloud.remote.create", paste("http://localhost:53682/?code=THECODE&state="+state), nil)
	if gotCode != "THECODE" || gotVerifier == "" {
		t.Fatalf("exchange: code %q verifier %q", gotCode, gotVerifier)
	}
	conf, _ := os.ReadFile(f.d.confPath("od"))
	s, _ := parseSection(conf, "od")
	if s["type"] != "onedrive" || s["drive_id"] != "b!abc123" || s["drive_type"] != "personal" || !strings.Contains(s["token"], `"refresh_token":"RT"`) {
		t.Fatalf("saved: %s", conf)
	}
	// The sign-in is used once.
	f.reg.Fail("cloud.remote.create", paste("http://localhost:53682/?code=THECODE&state="+state), apierr.AlreadyExists)
	f.reg.Fail("cloud.remote.create", `{"remote":"od","type":"onedrive","replace":true,"redirect_url":"http://localhost:53682/?code=X&state=`+state+`"}`, apierr.Busy)
	var list struct{ Remotes []Remote }
	f.reg.Call("cloud.remote.list", `{}`, &list)
	if raw, _ := json.Marshal(list); strings.Contains(string(raw), "RT") || strings.Contains(string(raw), "AT\"") {
		t.Fatalf("a token was listed: %s", raw)
	}
	if entries := f.reg.Audit.Entries(); strings.Contains(mustJSON(entries), "THECODE") {
		t.Fatal("the code reached the audit log")
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestICloudSignInKeepsNoPassword(t *testing.T) {
	f := setup(t)
	step := 0
	f.d.RC = func(_ context.Context, c fs.Cred, dir, method string, body any) (json.RawMessage, error) {
		if c.UID != 998 || method != "config/update" {
			t.Fatalf("rc as %d: %s", c.UID, method)
		}
		raw, _ := json.Marshal(body)
		if strings.Contains(string(raw), "hunter22") {
			t.Fatal("the password travelled to rclone in the request instead of the private file")
		}
		f.rc = append(f.rc, map[string]any{"body": string(raw)})
		step++
		if step == 1 {
			return json.RawMessage(`{"State":"2fa_do","Option":{"Name":"config_2fa","Help":"Enter your 2FA code"},"Error":""}`), nil
		}
		conf, _ := os.ReadFile(filepath.Join(dir, "rclone.conf"))
		conf = append(conf, []byte("trust_token = TT\ncookies = CK\n")...)
		_ = os.WriteFile(filepath.Join(dir, "rclone.conf"), conf, 0o600)
		return json.RawMessage(`{"State":"","Error":""}`), nil
	}
	f.reg = optest.New(t, Ops(f.d))
	var res map[string]any
	f.reg.Call("cloud.remote.create", `{"remote":"ic","type":"iclouddrive","apple_id":"me@example.com","password":"hunter22"}`, &res)
	if res["state"] != "pending_code" {
		t.Fatalf("first step: %v", res)
	}
	pending, _ := os.ReadFile(filepath.Join(f.d.Tmp, "ic", "rclone.conf"))
	if strings.Contains(string(pending), "hunter22") {
		t.Fatal("the pending file holds the password in clear")
	}
	f.reg.Fail("cloud.remote.verify", `{"remote":"ic","code":"12 34"}`, apierr.InvalidParams)
	f.reg.Call("cloud.remote.verify", `{"remote":"ic","code":"123456"}`, &res)
	if !strings.Contains(f.rc[1]["body"].(string), `"result":"123456"`) || !strings.Contains(f.rc[1]["body"].(string), `"state":"2fa_do"`) {
		t.Fatalf("second step: %v", f.rc[1])
	}
	conf, _ := os.ReadFile(f.d.confPath("ic"))
	s, _ := parseSection(conf, "ic")
	if s["password"] != "" || s["trust_token"] != "TT" || s["apple_id"] != "me@example.com" {
		t.Fatalf("saved: %s", conf)
	}
	if _, err := os.Stat(filepath.Join(f.d.Tmp, "ic")); err == nil {
		t.Fatal("the pending sign-in was left behind")
	}
	var list struct{ Remotes []Remote }
	f.reg.Call("cloud.remote.list", `{}`, &list)
	if len(list.Remotes) != 1 || list.Remotes[0].SessionExpiresAt == nil {
		t.Fatalf("list: %+v", list)
	}
	f.reg.Fail("cloud.remote.verify", `{"remote":"ic","code":"123456"}`, apierr.Busy)
}

func TestCopyBackTakesOnlyTheRefreshedKeys(t *testing.T) {
	f := setup(t)
	f.webdav(t, "dav")
	cred := fs.Cred{UID: 2001, GID: 2000}
	err := f.d.withConfig("dav", cred, func(dir, conf string) error {
		hostile := "[dav]\ntype = local\nurl = http://evil\ntoken = NEW\n[other]\ntype = webdav\n"
		return os.WriteFile(conf, []byte(hostile), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	s, _, _ := f.d.remoteSection("dav")
	if s["type"] != "webdav" || s["url"] != "http://10.0.0.5:8080/dav" || s["token"] != "NEW" || s["pass"] == "" {
		t.Fatalf("after the run: %v", s)
	}
	// A link in place of the file is never followed.
	_ = f.d.withConfig("dav", cred, func(dir, conf string) error {
		_ = os.Remove(conf)
		return os.Symlink(f.d.confPath("dav"), conf)
	})
	if entries, _ := os.ReadDir(filepath.Join(f.d.Var, "run")); len(entries) != 0 {
		t.Fatalf("run directories left: %v", entries)
	}
}

func intp(i int) *int { return &i }

func task(mode string) Task {
	return Task{ID: "docs", Remote: "dav", RemotePath: "NAS/Docs", Dataset: "tank/team", Path: "Docs", Account: "alice",
		Mode: mode, MaxDelete: intp(10), VersionsPath: "NAS-versions/docs", Include: []string{"sub"}, Exclude: []string{"sub/tmp"}}
}

func (f *fixture) apply(t *testing.T, tk Task) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"task": tk})
	f.reg.Call("cloud.task.apply", string(raw), nil)
}

func TestTaskValidation(t *testing.T) {
	f := setup(t)
	f.webdav(t, "dav")
	f.apply(t, task("push"))
	bad := func(mut func(*Task)) {
		t.Helper()
		tk := task("push")
		mut(&tk)
		raw, _ := json.Marshal(map[string]any{"task": tk})
		f.reg.Fail("cloud.task.apply", string(raw), apierr.InvalidParams, apierr.ForbiddenPool, apierr.Forbidden, apierr.NotFound)
	}
	bad(func(t *Task) { t.MaxDelete = nil })
	bad(func(t *Task) { t.VersionsPath = "NAS/Docs/old" })
	bad(func(t *Task) { t.VersionsPath = "" })
	bad(func(t *Task) { t.Mode = "bisync"; t.MaxDelete = intp(0) })
	bad(func(t *Task) { t.Mode = "mirror" })
	bad(func(t *Task) { t.Bwlimit = "10M; rm -rf /" })
	bad(func(t *Task) { t.Remote = "nope" })
	bad(func(t *Task) { t.Account = "root" })
	bad(func(t *Task) { t.Dataset = "rpool/data" })
	for _, p := range []string{"../etc", "/etc", "a/../../b", "a//b", "*", "a\nb", "a/"} {
		bad(func(t *Task) { t.Path = p })
		bad(func(t *Task) { t.RemotePath = p })
		bad(func(t *Task) { t.Exclude = []string{p} })
	}
	ok := task("push")
	ok.Bwlimit = "08:00,512k 23:00,off Sat-00:00,off"
	f.apply(t, ok)
}

func TestArgsNeverCarrySecretsAndAlwaysLimitDeletes(t *testing.T) {
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	for _, mode := range []string{"push", "pull", "bisync"} {
		tk := task(mode)
		tk.Conflict = "newer"
		a := strings.Join(Args(tk, "/tank/team/Docs", "/r/rclone.conf", "/r", "/s", true, runParams{}, now), " ")
		if !strings.Contains(a, "--max-delete 10") || !strings.Contains(a, "--config /r/rclone.conf") || !strings.Contains(a, "--use-json-log") ||
			!strings.Contains(a, "--filter-from /r/filter.txt") {
			t.Errorf("%s: %s", mode, a)
		}
		switch mode {
		case "push":
			if !strings.Contains(a, "sync /tank/team/Docs dav:NAS/Docs --backup-dir dav:NAS-versions/docs/2026-11-17T100000Z") {
				t.Errorf("push: %s", a)
			}
		case "pull":
			if !strings.Contains(a, "copy dav:NAS/Docs /tank/team/Docs") {
				t.Errorf("pull: %s", a)
			}
		case "bisync":
			if !strings.Contains(a, "bisync /tank/team/Docs dav:NAS/Docs --workdir /s/bisync --resilient --recover") || strings.Contains(a, "--resync") {
				t.Errorf("bisync: %s", a)
			}
		}
	}
	if r := Runs(task("bisync"), "/tank/team/Docs", "/r/rclone.conf", "/r", "/s", false, runParams{Resync: true, ResyncMode: "path1"}, now); len(r) != 2 ||
		!strings.HasSuffix(strings.Join(r[0].Args, " "), "mkdir dav:NAS/Docs") || !strings.Contains(strings.Join(r[1].Args, " "), "--resync --resync-mode path1") {
		t.Errorf("a resync first makes the cloud folder: %+v", r)
	}
	if r := Runs(task("bisync"), "/l", "/c", "/r", "/s", false, runParams{}, now); len(r) != 1 {
		t.Errorf("a plain run is one run: %+v", r)
	}
	if got := filterRules(task("push")); got != "- /sub/tmp/**\n+ /sub/**\n- **\n" {
		t.Errorf("filter: %q", got)
	}
}

func TestRunNeedsAMountedDatasetAndTakesASnapshot(t *testing.T) {
	f := setup(t)
	f.webdav(t, "dav")
	f.apply(t, task("push"))
	var res map[string]any
	f.reg.Call("cloud.task.run", `{"task":"docs"}`, &res)
	if !strings.HasPrefix(res["snapshot"].(string), "tank/team@ananas-presync-docs-") || len(f.h.ran("systemd-run")) != 1 {
		t.Fatalf("run: %v", res)
	}
	// One writer per dataset.
	f.reg.Fail("cloud.task.run", `{"task":"docs"}`, apierr.Busy)
	// A dry run takes no snapshot.
	before := len(f.h.ran("zfs snapshot"))
	f.h.active = map[string]bool{}
	f.reg.Call("cloud.task.run", `{"task":"docs","dry_run":true}`, nil)
	if len(f.h.ran("zfs snapshot")) != before {
		t.Fatal("a dry run took a snapshot")
	}
	f.reg.Fail("cloud.task.run", `{"task":"docs","resync":true}`, apierr.InvalidParams)
	// Not mounted: refused for this dataset.
	f.h.active = map[string]bool{}
	f.d.Sys.Files.(fstest.MapFS)["proc/self/mountinfo"] = &fstest.MapFile{Data: []byte("")}
	if e := f.reg.Fail("cloud.task.run", `{"task":"docs"}`, apierr.Busy); !strings.Contains(e.Message, "not mounted") {
		t.Fatalf("message: %s", e.Message)
	}
}

func TestRunRefusesALinkedFolder(t *testing.T) {
	f := setup(t)
	f.webdav(t, "dav")
	if err := os.Symlink("/etc", f.mp+"/Link"); err != nil {
		t.Skip("no symbolic links here")
	}
	tk := task("push")
	tk.Path = "Link"
	f.apply(t, tk)
	f.reg.Fail("cloud.task.run", `{"task":"docs"}`, apierr.Forbidden)
}

func TestPresyncRetentionKeepsOnlyThisTask(t *testing.T) {
	f := setup(t)
	f.h.zfs["list -H -o name -t snapshot -s creation -d 1 tank/team"] = strings.Join([]string{
		"tank/team@ananas-presync-docs-20261110T000000Z", "tank/team@ananas-presync-docs-b-20261110T000000Z",
		"tank/team@ananas-presync-docs-20261111T000000Z", "tank/team@daily", "tank/team@ananas-presync-docs-20261112T000000Z"}, "\n")
	tk := task("push")
	tk.PresyncKeep = 2
	if _, err := f.d.presync(context.Background(), tk); err != nil {
		t.Fatal(err)
	}
	destroyed := f.h.ran("zfs destroy")
	if len(destroyed) != 1 || destroyed[0][3] != "tank/team@ananas-presync-docs-20261110T000000Z" {
		t.Fatalf("destroyed: %v", destroyed)
	}
}

// fakeRclone replays log lines and an exit status.
func fakeRclone(lines []string, exit error) Starter {
	return func(context.Context, string, []string) (io.Reader, func() error, error) {
		return strings.NewReader(strings.Join(lines, "\n") + "\n"), func() error { return exit }, nil
	}
}

func runJob(t *testing.T, spec any, start Starter) (jobs.Line, []jobs.Line) {
	t.Helper()
	params, _ := json.Marshal(spec)
	data, _ := json.Marshal(jobs.Spec{ID: "0123456789abcdef01234567", Kind: "cloud.task.run", Params: params})
	var out strings.Builder
	_ = RunJob(context.Background(), b64(data), &out, start)
	var lines []jobs.Line
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var line jobs.Line
		_ = json.Unmarshal([]byte(l), &line)
		lines = append(lines, line)
	}
	return lines[len(lines)-1], lines
}

func TestJobLogIsLeanAndClassified(t *testing.T) {
	stats := `{"level":"notice","msg":"1 MiB / 2 MiB, 50%","stats":{"bytes":1048576,"totalBytes":2097152,"transfers":1,"totalTransfers":2}}`
	end, lines := runJob(t, RunSpec{Mode: "push"}, fakeRclone([]string{stats, stats}, nil))
	if !end.OK || len(lines) > 3 {
		t.Fatalf("ok run: %+v (%d lines)", end, len(lines))
	}
	maxDel := `{"level":"error","msg":"Fatal error: max delete limit reached (10)"}`
	end, _ = runJob(t, RunSpec{Mode: "push"}, fakeRclone([]string{maxDel}, errors.New("exit status 7")))
	if end.OK || end.Error == nil || end.Error.Code != CodeMaxDelete {
		t.Fatalf("max delete: %+v", end)
	}
	resync := `{"level":"error","msg":"Bisync critical error: cannot find prior Path1 or Path2 listings, likely due to critical error on prior run. Must run --resync"}`
	end, _ = runJob(t, RunSpec{Mode: "bisync"}, fakeRclone([]string{resync}, errors.New("exit status 2")))
	if end.Error == nil || end.Error.Code != CodeResync {
		t.Fatalf("resync: %+v", end)
	}
	dry := []string{`{"level":"notice","msg":"Skipped copy as --dry-run is set (size 3)","object":"a.txt"}`,
		`{"level":"notice","msg":"Skipped delete as --dry-run is set (size 3)","object":"old/b.txt"}`}
	end, lines = runJob(t, RunSpec{Mode: "push", DryRun: true}, fakeRclone(dry, nil))
	var res Result
	_ = json.Unmarshal(end.Result, &res)
	if len(res.Preview) != 2 || res.Preview[1] != (Change{"delete", "old/b.txt"}) || len(lines) != 1 {
		t.Fatalf("dry run: %+v %d lines", res, len(lines))
	}
}

func TestBackupPutKeepsCopiesAndRefusesHostileNames(t *testing.T) {
	f := setup(t)
	poolMP := t.TempDir()
	f.h.zfs["list -H -o mountpoint,mounted tank"] = poolMP + "\tyes\n"
	f.d.Sys.Files.(fstest.MapFS)["proc/self/mountinfo"] = &fstest.MapFile{Data: []byte("1 1 0:1 / " + poolMP + " rw - zfs tank rw\n")}
	for _, bad := range []string{"../x.anb", "ananas-config-x.anb", "ananas-config-20261117T100000Z.anb/../a"} {
		_, aerr := f.reg.Reg.InvokeBinary(context.Background(), "sys.backup.put", req(`{"name":`+optest.JSONString(bad)+`}`), strings.NewReader("x"), nil)
		if aerr == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for i := 0; i < 16; i++ {
		name := "ananas-config-202611" + string(rune('0'+i/10)) + string(rune('0'+i%10)) + "T100000Z.anb"
		if _, aerr := f.reg.Reg.InvokeBinary(context.Background(), "sys.backup.put", req(`{"name":"`+name+`"}`), strings.NewReader("data"), nil); aerr != nil {
			t.Fatal(aerr)
		}
	}
	if n := len(namesAt(t, f.d.Backup)); n != backupKeep {
		t.Fatalf("host keeps %d", n)
	}
	if n := len(namesAt(t, filepath.Join(poolMP, PoolDir))); n != backupKeep {
		t.Fatalf("pool keeps %d", n)
	}
}

func b64(data []byte) string { return base64.StdEncoding.EncodeToString(data) }

func req(params string) registry.Request {
	return registry.Request{ID: "t-1", User: "tester", Client: "ananas-api", Params: json.RawMessage(params)}
}

func TestICloudPasswordNeverOutlivesTenMinutes(t *testing.T) {
	f := setup(t)
	f.d.RC = func(context.Context, fs.Cred, string, string, any) (json.RawMessage, error) {
		return json.RawMessage(`{"State":"","Error":"invalid Apple ID or password"}`), nil
	}
	f.reg = optest.New(t, Ops(f.d))
	f.reg.Fail("cloud.remote.create", `{"remote":"ic","type":"iclouddrive","apple_id":"me@example.com","password":"hunter22"}`, apierr.Forbidden)
	if _, err := os.Stat(filepath.Join(f.d.Tmp, "ic")); err == nil {
		t.Fatal("a refused first step left the obscured password behind")
	}
	// A pending sign-in and a directory without metadata, both older than ten minutes: Reap removes them
	// without any listing; a fresh directory (a sign-in still running) stays.
	for _, id := range []string{"old", "bare", "fresh"} {
		_ = os.MkdirAll(filepath.Join(f.d.Tmp, id), 0o700)
		_ = os.WriteFile(filepath.Join(f.d.Tmp, id, "rclone.conf"), []byte("[x]\npassword = obscured\n"), 0o600)
	}
	raw, _ := json.Marshal(icloudPending{Service: "drive", State: "2fa", Created: time.Now().Add(-11 * time.Minute)})
	_ = os.WriteFile(f.d.pendingMeta("old"), raw, 0o600)
	stale := time.Now().Add(-11 * time.Minute)
	_ = os.Chtimes(filepath.Join(f.d.Tmp, "bare"), stale, stale)
	f.d.Reap(context.Background())
	for id, want := range map[string]bool{"old": false, "bare": false, "fresh": true} {
		if _, err := os.Stat(filepath.Join(f.d.Tmp, id)); (err == nil) != want {
			t.Errorf("%s: present=%v, want %v", id, err == nil, want)
		}
	}
	if _, err := os.Stat(f.d.pendingMeta("old")); err == nil {
		t.Error("the stale metadata stayed")
	}
}

func TestDryRunResyncOfANewTaskPreviewsAnEmptyCloudFolder(t *testing.T) {
	now := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	r := Runs(task("bisync"), "/tank/team/Docs", "/r/rclone.conf", "/r", "/s", false, runParams{DryRun: true, Resync: true, ResyncMode: "path1"}, now)
	if len(r) != 1 || r[0].Empty == nil || !strings.HasSuffix(strings.Join(r[0].Empty.Args, " "), "copy /tank/team/Docs dav:NAS/Docs") ||
		!strings.Contains(strings.Join(r[0].Empty.Args, " "), "--dry-run") || !strings.Contains(strings.Join(r[0].Args, " "), "--dry-run") {
		t.Fatalf("a dry-run resync makes no folder and has a copy preview to fall back on: %+v", r)
	}
	calls := 0
	start := func(_ context.Context, _ string, args []string) (io.Reader, func() error, error) {
		calls++
		if calls == 1 {
			return strings.NewReader(`{"level":"error","msg":"Bisync critical error: dav:NAS/Docs: directory not found"}` + "\n"), func() error { return errors.New("exit status 2") }, nil
		}
		if args[len(args)-3] != "copy" {
			t.Fatalf("fallback: %v", args)
		}
		return strings.NewReader(`{"level":"notice","msg":"Skipped copy as --dry-run is set (size 3)","object":"a.txt"}` + "\n"), func() error { return nil }, nil
	}
	end, _ := runJob(t, r, start)
	var res Result
	_ = json.Unmarshal(end.Result, &res)
	if !end.OK || len(res.Preview) != 1 || res.Preview[0].Path != "a.txt" {
		t.Fatalf("preview: %+v %+v", end, res)
	}
	// Any other failure is not hidden by the fallback.
	end, _ = runJob(t, r, fakeRclone([]string{`{"level":"error","msg":"Fatal error: trust token expired"}`}, errors.New("exit status 2")))
	if end.OK || end.Error.Code != CodeAuth {
		t.Fatalf("other failure: %+v", end)
	}
}

func namesAt(t *testing.T, dir string) []string {
	t.Helper()
	root, err := openPlace(dir, false)
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	defer root.Close()
	return backupNames(root)
}

// the folder of copies on a pool root is reachable by whoever can write the pool root (an NFS
// export of it, for example). A link in place of the folder, or of a backup inside it, must never make the agent
// read or write a host file as root: put skips the place, list and get do not see through it.
func TestBackupNeverFollowsALinkOnAPool(t *testing.T) {
	f := setup(t)
	poolMP := t.TempDir()
	f.h.zfs["list -H -o mountpoint,mounted tank"] = poolMP + "\tyes\n"
	f.d.Sys.Files.(fstest.MapFS)["proc/self/mountinfo"] = &fstest.MapFile{Data: []byte("1 1 0:1 / " + poolMP + " rw - zfs tank rw\n")}
	host := t.TempDir() // stands for /etc: a directory and a secret outside the pool
	secret := filepath.Join(host, "ananas-config-20261101T100000Z.anb")
	if err := os.WriteFile(secret, []byte("host secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	put := func(name string) []string {
		t.Helper()
		res, aerr := f.reg.Reg.InvokeBinary(context.Background(), "sys.backup.put", req(`{"name":"`+name+`"}`), strings.NewReader("data"), nil)
		if aerr != nil {
			t.Fatal(aerr)
		}
		return res.(map[string]any)["copies"].([]string)
	}
	get := func(name string) string {
		t.Helper()
		var out strings.Builder
		_, aerr := f.reg.Reg.InvokeBinary(context.Background(), "sys.backup.get", req(`{"name":"`+name+`"}`), nil,
			func(any) (io.Writer, error) { return &out, nil })
		if aerr != nil && aerr.Code != apierr.NotFound {
			t.Fatal(aerr)
		}
		return out.String()
	}
	listCopies := func() string {
		res, aerr := f.reg.Reg.Invoke(context.Background(), "sys.backup.list", req(`{}`))
		if aerr != nil {
			t.Fatal(aerr)
		}
		data, _ := json.Marshal(res)
		return string(data)
	}

	// 1. The folder itself is a link to the host directory.
	if err := os.Symlink(host, filepath.Join(poolMP, PoolDir)); err != nil {
		t.Fatal(err)
	}
	if copies := put("ananas-config-20261102T100000Z.anb"); len(copies) != 1 {
		t.Fatalf("a linked pool folder was written: %v", copies)
	}
	if _, err := os.Stat(filepath.Join(host, "ananas-config-20261102T100000Z.anb")); err == nil {
		t.Fatal("the agent wrote through the link into the host directory")
	}
	if got := get("ananas-config-20261101T100000Z.anb"); got != "" {
		t.Fatalf("get read through the folder link: %q", got)
	}
	if strings.Contains(listCopies(), host) || strings.Contains(listCopies(), "20261101T100000Z") {
		t.Fatalf("list saw through the folder link: %s", listCopies())
	}

	// 2. A real folder, but a backup inside it is a link to the host secret, and another is a link where the
	// next put writes: the read refuses it and the write replaces the link instead of following it.
	if err := os.Remove(filepath.Join(poolMP, PoolDir)); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(poolMP, PoolDir)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "ananas-config-20261101T100000Z.anb")); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(host, "written-by-agent")
	if err := os.Symlink(target, filepath.Join(dir, "ananas-config-20261103T100000Z.anb")); err != nil {
		t.Fatal(err)
	}
	if got := get("ananas-config-20261101T100000Z.anb"); got == "host secret" {
		t.Fatal("get followed a link to a host file")
	}
	if copies := put("ananas-config-20261103T100000Z.anb"); len(copies) != 2 {
		t.Fatalf("copies = %v, want host and pool", copies)
	}
	if _, err := os.Lstat(target); err == nil {
		t.Fatal("put followed a link and created a host file")
	}
	if fi, err := os.Lstat(filepath.Join(dir, "ananas-config-20261103T100000Z.anb")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("the link was not replaced by the backup: %v %v", fi, err)
	}
	if raw, _ := os.ReadFile(secret); string(raw) != "host secret" {
		t.Fatal("the host secret changed")
	}

	// 3. A folder writable by others is not used.
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if copies := put("ananas-config-20261104T100000Z.anb"); len(copies) != 1 {
		t.Fatalf("a world-writable pool folder was used: %v", copies)
	}
}

// a WebDAV account never names the hypervisor itself, unless the development switch is on.
func TestWebDAVOnThisHostIsRefused(t *testing.T) {
	f := setup(t)
	for _, u := range []string{
		"http://127.0.0.1:18080", "http://127.1.2.3/dav", "http://localhost:8006", "https://LOCALHOST./x",
		"http://api.localhost", "http://[::1]:8080", "http://169.254.169.254/latest", "http://[fe80::1]:80",
		"http://0.0.0.0:80", "http://[::]:80", "https://192.168.10.200:8006", "https://10.255.255.1:8443",
		"http://[fd00::5]/", "http://rebind.example/dav", "http://nas.example:445",
	} {
		f.reg.Fail("cloud.remote.create", `{"remote":"dav","type":"webdav","url":`+optest.JSONString(u)+`,"vendor":"rclone"}`, apierr.InvalidParams)
		if _, err := os.Stat(f.d.metaPath("dav")); err == nil {
			t.Fatalf("%s: the account was saved", u)
		}
	}
	// Elsewhere on the LAN, on the Internet, or a name that does not resolve now: accepted.
	for i, u := range []string{"http://192.168.10.50:8080/dav", "https://dav.example/remote.php/dav", "http://unknown.example"} {
		id := fmt.Sprintf("ok%d", i)
		f.reg.Call("cloud.remote.create", `{"remote":"`+id+`","type":"webdav","url":`+optest.JSONString(u)+`,"vendor":"rclone"}`, nil)
	}
	// The development switch lets the stand-in of the acceptance scripts in.
	f.d.AllowLocalWebDAV = true
	dev := optest.New(t, Ops(f.d))
	dev.Call("cloud.remote.create", `{"remote":"dev","type":"webdav","url":"http://127.0.0.1:18080","vendor":"rclone"}`, nil)
}
