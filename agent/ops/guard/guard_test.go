// SPDX-License-Identifier: AGPL-3.0-only

package guard

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/guardstate"
	"github.com/81ondoz/ananas/agent/internal/jobs"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

// ---- the parser ----

func TestParseAudit(t *testing.T) {
	paths := map[string]string{"Docs": "/tank/docs"}
	now := time.Unix(1700000000, 0)
	a, ok := ParseAudit(now, "ananas|alice|192.168.10.5|docs|create_file|ok|0x12019f|file|open|/tank/docs/a/b.txt", paths)
	if !ok || a.User != "alice" || a.Share != "Docs" || a.Mask != 0x12019f || a.Disp != "open" || a.Path != "a/b.txt" || a.Dir {
		t.Errorf("create_file: %+v %v", a, ok)
	}
	// A name with "|" in a rename: the second name starts again with the share root.
	a, ok = ParseAudit(now, "ananas|WORKGROUP\\Bob|::1|Docs|renameat|ok|/tank/docs/x|y.txt|/tank/docs/x|y.txt.locked", paths)
	if !ok || a.User != "bob" || a.Path != "x|y.txt" || a.Path2 != "x|y.txt.locked" {
		t.Errorf("renameat: %+v %v", a, ok)
	}
	a, ok = ParseAudit(now, "ananas|alice|10.0.0.1|Docs|unlinkat|fail|/tank/docs/../../etc/passwd", paths)
	if !ok || a.OK || a.Path != "etc/passwd" {
		t.Errorf("unlinkat: %+v %v", a, ok) // cleaned: never above the share root
	}
	// Lines as Samba 4.22.11 wrote them on a test machine.
	real := map[string]string{"/tank/docs": "/testpool/nas/f10probe"}
	a, ok = ParseAudit(now, "ananas|f10probe|127.0.0.1|F10Probe|create_file|fail (No data available)|0x12019f|file|overwrite_if|/testpool/nas/f10probe/ro.txt",
		map[string]string{"F10Probe": real["/tank/docs"]})
	if !ok || a.OK || a.Disp != "overwrite_if" || a.Path != "ro.txt" {
		t.Errorf("failure with a reason: %+v %v", a, ok)
	}
	a, ok = ParseAudit(now, "ananas|f10probe|127.0.0.1|F10Probe|renameat|ok|/testpool/nas/f10probe/a.txt|/testpool/nas/f10probe/b.txt",
		map[string]string{"F10Probe": real["/tank/docs"]})
	if !ok || a.Path != "a.txt" || a.Path2 != "b.txt" {
		t.Errorf("real rename: %+v %v", a, ok)
	}
	if _, ok := ParseAudit(now, "ananas|f10probe|127.0.0.1|F10Probe|renameat|ok|/testpool/nas/f10probe/.::TMPNAME:D:1473%7722111734210795017:sub|/testpool/nas/f10probe/sub",
		map[string]string{"F10Probe": real["/tank/docs"]}); ok {
		t.Error("the temporary rename of a new folder was taken as a change")
	}
	for _, bad := range []string{
		"alice|1.2.3.4|Docs|unlinkat|ok|/tank/docs/a", // not our prefix
		"ananas||1.2.3.4|Docs|unlinkat|ok|/tank/docs/a",
		"ananas|alice|1.2.3.4|Docs|pwrite|ok|/tank/docs/a",
		"ananas|alice|1.2.3.4|Docs|unlinkat|maybe|/tank/docs/a",
		"ananas|alice|1.2.3.4|Docs|create_file|ok|zz|file|open|/tank/docs/a",
		"ananas|alice|1.2.3.4|Docs|create_file|ok|0x1|file",
		"ananas|alice|1.2.3.4|Docs|renameat|ok|nopipe",
	} {
		if _, ok := ParseAudit(now, bad, paths); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

// ---- the detector ----

type feed struct {
	d   *Detector
	now time.Time
}

func newFeed(r Rules) *feed {
	r.Defaults()
	return &feed{d: NewDetector(r), now: time.Unix(1700000000, 0)}
}

func (f *feed) do(user, op, disp string, mask uint64, ok bool, p ...string) *Hit {
	f.now = f.now.Add(10 * time.Millisecond)
	a := Access{Time: f.now, User: user, Addr: "192.168.10.5", Share: "Docs", Op: op, OK: ok, Mask: mask, Disp: disp, Path: p[0]}
	if len(p) > 1 {
		a.Path2 = p[1]
	}
	return f.d.Observe(a)
}

const (
	readMask  = 0x120089
	writeMask = 0x12019f
)

// A script that reads and rewrites files in place is stopped at the threshold, and only its account.
func TestRewritesAreStoppedAtTheThreshold(t *testing.T) {
	f := newFeed(Rules{RateFiles: 40})
	for i := 1; i <= 100; i++ {
		name := fmt.Sprintf("photos/%03d.jpg", i)
		f.do("bob", "create_file", "open", readMask, true, "other.txt") // another user's normal work
		if h := f.do("carol", "create_file", "open", readMask, true, name); h != nil {
			t.Fatalf("hit on a read: %+v", h)
		}
		h := f.do("carol", "create_file", "open", writeMask, true, name)
		if i < 40 && h != nil {
			t.Fatalf("hit after %d files: %+v", i, h)
		}
		if i == 40 {
			if h == nil || h.Account != "carol" || h.Reason != "rate" || len(h.Files) != 20 || h.Files[0] != "docs/photos/001.jpg" {
				t.Fatalf("no hit at the threshold: %+v", h)
			}
			return
		}
	}
	t.Fatal("never stopped")
}

// Rename to a new name, or write a copy and delete the original: both count.
func TestRenameAndDeleteAfterReadCount(t *testing.T) {
	f := newFeed(Rules{RateFiles: 10, ExtensionFiles: 1000})
	var hit *Hit
	for i := 0; i < 10 && hit == nil; i++ {
		name := fmt.Sprintf("d/%d.docx", i)
		if i%2 == 0 {
			hit = f.do("carol", "renameat", "", 0, true, name, name+".x")
		} else {
			f.do("carol", "create_file", "open", readMask, true, name)
			f.do("carol", "create_file", "create", writeMask, true, name+".new")
			hit = f.do("carol", "unlinkat", "", 0, true, name)
		}
	}
	if hit == nil || hit.Reason != "rate" {
		t.Fatalf("no hit: %+v", hit)
	}
}

// A large legitimate copy (new files, temp names moved into place, an overwrite without a read first) and an
// office save loop never trigger.
func TestLargeCopyAndSavesDoNotTrigger(t *testing.T) {
	f := newFeed(Rules{})
	for i := 0; i < 5000; i++ {
		name := fmt.Sprintf("copy/%05d.raw", i)
		disp := []string{"create", "overwrite_if", "supersede", "open_if"}[i%4]
		if h := f.do("dave", "create_file", disp, writeMask, true, name); h != nil {
			t.Fatalf("copy triggered at %d: %+v", i, h)
		}
		if i%3 == 0 {
			f.do("dave", "create_file", "create", writeMask, true, name+".part")
			if h := f.do("dave", "renameat", "", 0, true, name+".part", name+".done"); h != nil {
				t.Fatalf("rename of a new file triggered: %+v", h)
			}
		}
		// Explorer opens the new file again to set its times: attributes only.
		f.do("dave", "create_file", "open", 0x100, true, name)
	}
	for i := 0; i < 30; i++ { // 30 saves of one document, the Office way
		f.do("erin", "create_file", "create", writeMask, true, "~WRL0001.tmp")
		f.do("erin", "renameat", "", 0, true, "report.docx", "~WRL0002.tmp")
		f.do("erin", "renameat", "", 0, true, "~WRL0001.tmp", "report.docx")
		if h := f.do("erin", "unlinkat", "", 0, true, "~WRL0002.tmp"); h != nil {
			t.Fatalf("saving triggered: %+v", h)
		}
	}
}

func TestCanaryBlocksAtOnceButReadingItDoesNot(t *testing.T) {
	f := newFeed(Rules{Canaries: true})
	if h := f.do("frank", "create_file", "open", readMask, true, guardstate.Canaries[0]); h != nil {
		t.Fatalf("a read blocked: %+v", h)
	}
	// The canary is read-only: the write fails, and still blocks.
	h := f.do("frank", "create_file", "open", writeMask, false, guardstate.Canaries[0])
	if h == nil || h.Reason != "canary" || h.Account != "frank" {
		t.Fatalf("no canary hit: %+v", h)
	}
	if h := f.do("gina", "renameat", "", 0, true, "x.txt", "sub/"+guardstate.Canaries[1]); h == nil || h.Reason != "canary" {
		t.Fatalf("a rename onto a canary name: %+v", h)
	}
	off := newFeed(Rules{Canaries: false})
	if h := off.do("frank", "unlinkat", "", 0, true, guardstate.Canaries[0]); h != nil {
		t.Fatalf("canaries off still blocked: %+v", h)
	}
}

func TestRansomwareNamesAndNotes(t *testing.T) {
	f := newFeed(Rules{Extensions: []string{".mine"}})
	f.do("hal", "renameat", "", 0, true, "a.pdf", "a.pdf.locked")
	f.do("hal", "create_file", "create", writeMask, true, "HOW_TO_DECRYPT.txt")
	h := f.do("hal", "create_file", "overwrite_if", writeMask, true, "b.pdf.mine")
	if h == nil || h.Reason != "extension" {
		t.Fatalf("no extension hit: %+v", h)
	}
	// An extension alone is not a name: a file called ".locked" is not counted.
	g := newFeed(Rules{ExtensionFiles: 1})
	if h := g.do("hal", "create_file", "create", writeMask, true, "dir/.locked"); h != nil {
		t.Fatalf("a bare extension counted: %+v", h)
	}
}

func TestExclusions(t *testing.T) {
	r := Rules{RateFiles: 5, Canaries: true}
	r.Exclusions.Accounts = []string{"backup"}
	r.Exclusions.Addresses = []string{"10.9.0.0/16", "192.168.10.77"}
	r.Exclusions.Shares = []string{"scratch"}
	f := newFeed(r)
	for i := 0; i < 50; i++ {
		p := fmt.Sprintf("%d", i)
		for _, a := range []Access{
			{User: "backup", Addr: "192.168.10.5", Share: "Docs"},
			{User: "ivan", Addr: "10.9.3.4", Share: "Docs"},
			{User: "ivan", Addr: "::ffff:192.168.10.77", Share: "Docs"},
			{User: "ivan", Addr: "192.168.10.5", Share: "Scratch"},
		} {
			a.Time, a.Op, a.OK, a.Path, a.Path2 = f.now.Add(time.Duration(i)*time.Millisecond), "renameat", true, p, p+".locked"
			if h := f.d.Observe(a); h != nil {
				t.Fatalf("excluded %+v triggered: %+v", a, h)
			}
		}
	}
}

func TestWindowForgetsOldChanges(t *testing.T) {
	f := newFeed(Rules{RateFiles: 10, RateSeconds: 60})
	for i := 0; i < 50; i++ {
		f.now = f.now.Add(10 * time.Second) // one rewrite every ten seconds: at most 6 in a window
		if h := f.do("judy", "renameat", "", 0, true, fmt.Sprintf("%d", i), fmt.Sprintf("%d.bak", i)); h != nil {
			t.Fatalf("a slow rate triggered at %d: %+v", i, h)
		}
	}
}

// ---- the operations and the block ----

type memFS struct {
	mem  *sysexec.MemWriter
	base fstest.MapFS
}

func (m memFS) Open(name string) (fs.File, error) {
	if data, written, removed := m.mem.Read("/" + name); written && !removed {
		return fstest.MapFS{name: {Data: []byte(data)}}.Open(name)
	}
	return m.base.Open(name)
}

type fakeJobs struct {
	list      []jobs.Summary
	cancelled []string
}

func (f *fakeJobs) List(context.Context) ([]jobs.Summary, error) { return f.list, nil }
func (f *fakeJobs) Cancel(_ context.Context, id string) (jobs.Summary, error) {
	f.cancelled = append(f.cancelled, id)
	return jobs.Summary{ID: id}, nil
}

type lines struct {
	next    [][]Line
	polls   int
	resumed []time.Time
}

func (l *lines) Resume(t time.Time) { l.resumed = append(l.resumed, t) }

func (l *lines) Poll(context.Context) ([]Line, error) {
	l.polls++
	if len(l.next) == 0 {
		return nil, nil
	}
	out := l.next[0]
	l.next = l.next[1:]
	return out, nil
}

type bench struct {
	g    *Guard
	h    *optest.Harness
	fake *sysexec.Fake
	mem  *sysexec.MemWriter
	sys  sysexec.System
	jobs *fakeJobs
	src  *lines
	dir  string
	now  time.Time
}

func newBench(t *testing.T) *bench {
	b := &bench{fake: sysexec.NewFake(), mem: &sysexec.MemWriter{}, jobs: &fakeJobs{}, src: &lines{}, dir: t.TempDir(),
		now: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)}
	base := fstest.MapFS{
		"etc/passwd": {Data: []byte("alice:x:2000:990::/:/usr/sbin/nologin\nbob:x:2001:990::/:/usr/sbin/nologin\n")},
		"etc/group":  {Data: []byte("ananas-users:x:990:\n")},
	}
	b.sys = sysexec.System{Exec: b.fake, Files: memFS{mem: b.mem, base: base}, Write: b.mem}
	b.fake.On("testpool/nas/docs\tfilesystem\t"+filepath.ToSlash(b.dir)+"\tyes\n", "zfs", "list", "-H", "-o",
		"name,type,mountpoint,mounted", "-r", "-t", "filesystem,volume", "testpool/nas/docs")
	b.g = New(Deps{Sys: b.sys, Pools: validate.NewPools("testpool"), Jobs: b.jobs, Source: b.src,
		Now: func() time.Time { return b.now }})
	b.h = optest.New(t, b.g.Ops())
	return b
}

const applyDocs = `{"enabled":true,"canaries":true,"rate_files":5,"shares":[{"name":"Docs","dataset":"testpool/nas/docs"}]}`

func TestApplyPlacesCanariesAndKeepsTheRules(t *testing.T) {
	b := newBench(t)
	var res struct {
		Canaries []CanaryState `json:"canaries"`
	}
	b.h.Call("guard.apply", applyDocs, &res)
	if len(res.Canaries) != 1 || !res.Canaries[0].OK {
		t.Fatalf("canaries: %+v", res.Canaries)
	}
	for _, c := range guardstate.Canaries {
		info, err := os.Stat(filepath.Join(b.dir, c))
		if err != nil || info.Mode().Perm() != 0o444 {
			t.Errorf("canary %s: %v %v", c, info, err)
		}
	}
	saved, _, _ := b.mem.Read(guardstate.RulesFile)
	if !strings.Contains(saved, `"rate_files": 5`) || !strings.Contains(saved, `"path": "`+filepath.ToSlash(b.dir)) {
		t.Errorf("rules file: %s", saved)
	}
	// A changed canary is reported, never rewritten.
	_ = os.Chmod(filepath.Join(b.dir, guardstate.Canaries[1]), 0o644)
	_ = os.WriteFile(filepath.Join(b.dir, guardstate.Canaries[1]), []byte("encrypted"), 0o644)
	b.h.Call("guard.apply", applyDocs, &res)
	if res.Canaries[0].OK || len(res.Canaries[0].Bad) != 1 {
		t.Errorf("changed canary not reported: %+v", res.Canaries)
	}
	if data, _ := os.ReadFile(filepath.Join(b.dir, guardstate.Canaries[1])); string(data) != "encrypted" {
		t.Error("a changed canary was overwritten")
	}
	var st statusResult
	b.h.Call("guard.status", `{}`, &st)
	if !st.Enabled || st.Rules.RateFiles != 5 || len(st.Canaries) != 1 || st.Canaries[0].OK || st.CloudPaused {
		t.Errorf("status: %+v", st)
	}
}

// A planted link under a canary's name is not followed (the canary is placed as root).
func TestCanaryNeverFollowsALink(t *testing.T) {
	b := newBench(t)
	outside := filepath.Join(t.TempDir(), "target")
	if err := os.Symlink(outside, filepath.Join(b.dir, guardstate.Canaries[0])); err != nil {
		t.Skip("no symbolic links here")
	}
	var res struct {
		Canaries []CanaryState `json:"canaries"`
	}
	b.h.Call("guard.apply", applyDocs, &res)
	if _, err := os.Lstat(outside); err == nil {
		t.Fatal("the canary was written through a link")
	}
	if res.Canaries[0].OK {
		t.Error("a link counted as a canary")
	}
}

func TestApplyRejectsHostileInput(t *testing.T) {
	b := newBench(t)
	for _, name := range optest.MaliciousNames {
		b.h.Fail("guard.apply", `{"enabled":true,"shares":[{"name":"Docs","dataset":`+optest.JSONString(name)+`}]}`,
			apierr.InvalidParams, apierr.ForbiddenPool, apierr.NotFound)
	}
	for _, p := range []string{
		`{"enabled":true,"shares":[{"name":"Docs;rm -rf /","dataset":"testpool/nas/docs"}]}`,
		`{"enabled":true,"shares":[{"name":"Docs","dataset":"testpool/nas/docs"},{"name":"docs","dataset":"testpool/nas/docs"}]}`,
		`{"enabled":true,"extensions":["locked"],"shares":[]}`,
		`{"enabled":true,"extensions":[".a/b"],"shares":[]}`,
		`{"enabled":true,"rate_files":2,"shares":[]}`,
		`{"enabled":true,"exclusions":{"accounts":["root;id"]},"shares":[]}`,
		`{"enabled":true,"exclusions":{"addresses":["$(id)"]},"shares":[]}`,
		`{"enabled":true,"exclusions":{"shares":["../x"]},"shares":[]}`,
		`{"enabled":true,"shares":[],"unknown":1}`,
		`{"enabled":true,"shares":[{"name":"Pool","dataset":"testpool"}]}`,
		`{"enabled":true,"shares":[{"name":"Guest","dataset":"testpool/subvol-101-disk-0"}]}`,
	} {
		b.h.Fail("guard.apply", p, apierr.InvalidParams, apierr.ForbiddenPool)
	}
	if _, written, _ := b.mem.Read(guardstate.RulesFile); written {
		t.Error("rejected rules were saved")
	}
}

func (b *bench) onBlock(account string) {
	b.fake.On("", "smbpasswd", "-d", account)
	b.fake.On(`{"sessions":{"1":{"session_id":"1","server_id":{"pid":"4242"},"username":"`+account+`","hostname":"ipv4:192.168.10.5:5000"},
		"2":{"session_id":"2","server_id":{"pid":"4343"},"username":"bob","hostname":"ipv4:192.168.10.6:5000"}},"tcons":{}}`,
		"smbstatus", "-j")
	b.fake.On("", "smbcontrol", "4242", "shutdown")
	first := b.now.Add(-30 * time.Second)
	b.fake.On(fmt.Sprintf("testpool/nas/docs@ananas-hourly-1\t%d\ntestpool/nas/docs@ananas-hourly-2\t%d\ntestpool/nas/docs@ananas-hourly-3\t%d\n",
		first.Add(-2*time.Hour).Unix(), first.Add(-time.Hour).Unix(), first.Add(time.Second).Unix()),
		"zfs", "list", "-Hp", "-t", "snapshot", "-d", "1", "-s", "createtxg", "-o", "name,creation", "testpool/nas/docs")
	b.fake.On("", "zfs", "hold", "ananas-guard-g1", "testpool/nas/docs@ananas-hourly-2")
	b.fake.On("", "zfs", "snapshot", "testpool/nas/docs@ananas-guard-g1-20261124-120000")
	b.fake.On("", "zfs", "hold", "ananas-guard-g1", "testpool/nas/docs@ananas-guard-g1-20261124-120000")
}

func auditLine(t time.Time, user, op, args string) Line {
	return Line{Time: t, Msg: "ananas|" + user + "|192.168.10.5|Docs|" + op + "|ok|" + args}
}

// The watcher blocks: incident first, Samba account off, only its sessions ended, the newest snapshot before the
// first suspicious change and a fresh one held, running cloud jobs stopped; smb, fs and cloud refuse after.
func TestWatcherBlocksTheAccount(t *testing.T) {
	b := newBench(t)
	b.h.Call("guard.apply", applyDocs, nil)
	b.onBlock("alice")
	b.jobs.list = []jobs.Summary{{ID: "j1", Kind: "cloud.task.run", State: "running"}, {ID: "j2", Kind: "fs.copy", State: "running"},
		{ID: "j3", Kind: "cloud.task.run", State: "succeeded"}}
	var batch []Line
	first := b.now.Add(-30 * time.Second)
	for i := 0; i < 5; i++ {
		p := fmt.Sprintf("%s/f%d.txt", filepath.ToSlash(b.dir), i)
		batch = append(batch, auditLine(first.Add(time.Duration(i)*time.Second), "alice", "renameat", p+"|"+p+".x"))
	}
	b.src.next = [][]Line{batch}
	b.g.Step(context.Background())

	var st statusResult
	b.h.Call("guard.status", `{}`, &st)
	if len(st.Incidents) != 1 || !st.CloudPaused {
		t.Fatalf("status: %+v", st)
	}
	in := st.Incidents[0]
	if in.ID != "g1" || in.Account != "alice" || in.Reason != "rate" || !in.Active || len(in.Errors) != 0 ||
		!in.FirstSuspicious.Equal(first) || len(in.Holds) != 2 || in.Holds[0].Snapshot != "testpool/nas/docs@ananas-hourly-2" ||
		!in.Holds[1].Fresh {
		t.Fatalf("incident: %+v", in)
	}
	for _, c := range b.fake.Calls() {
		if c.String() == "smbcontrol 4343 shutdown" {
			t.Error("another user's session was ended")
		}
	}
	if len(b.jobs.cancelled) != 1 || b.jobs.cancelled[0] != "j1" {
		t.Errorf("cancelled jobs: %v", b.jobs.cancelled)
	}
	if err := guardstate.CheckAccount(b.sys.Files, "alice"); err == nil {
		t.Error("blocked account accepted")
	}
	if err := guardstate.CheckAccount(b.sys.Files, "bob"); err != nil {
		t.Errorf("another account refused: %v", err)
	}
	if err := guardstate.CheckCloud(b.sys.Files); err == nil {
		t.Error("cloud runs not paused")
	}
	var ev struct {
		Events  []guardstate.Event `json:"events"`
		LastSeq int64              `json:"last_seq"`
	}
	b.h.Call("guard.events", `{"after":0}`, &ev)
	types := []string{}
	for _, e := range ev.Events {
		types = append(types, e.Type)
	}
	if strings.Join(types, ",") != "detected,account_disabled,sessions_ended,snapshot_held,snapshot_held,cloud_paused" {
		t.Errorf("events: %v", types)
	}
	b.h.Call("guard.events", fmt.Sprintf(`{"after":%d}`, ev.LastSeq), &ev)
	if len(ev.Events) != 0 {
		t.Errorf("events after the last: %+v", ev.Events)
	}

	// More lines of the same account do not open a second incident.
	b.src.next = [][]Line{batch}
	b.g.Step(context.Background())
	b.h.Call("guard.status", `{}`, &st)
	if len(st.Incidents) != 1 {
		t.Errorf("second incident for a blocked account: %d", len(st.Incidents))
	}

	// Release: the account must be repeated; the Samba account comes back only with enable_account.
	b.h.Fail("guard.release", `{"incident":"g1","confirm_account":"bob"}`, apierr.InvalidParams)
	b.h.Fail("guard.release", `{"incident":"g9","confirm_account":"alice"}`, apierr.NotFound)
	b.h.Fail("guard.release", `{"incident":"g1;id","confirm_account":"alice"}`, apierr.InvalidParams)
	b.fake.On("", "smbpasswd", "-e", "alice")
	var rel struct {
		Enabled bool     `json:"account_enabled"`
		Holds   []string `json:"holds_released"`
	}
	b.h.Call("guard.release", `{"incident":"g1","confirm_account":"alice","enable_account":true}`, &rel)
	if !rel.Enabled || len(rel.Holds) != 0 {
		t.Errorf("release: %+v", rel)
	}
	if guardstate.CheckAccount(b.sys.Files, "alice") != nil || guardstate.CheckCloud(b.sys.Files) != nil {
		t.Error("still blocked after the release")
	}
	// A lock date in force on the dataset refuses the release of its holds; nothing is released.
	lockArgs := []string{"get", "-H", "-p", "-o", "name,value", "ananas:lock-until", "testpool/nas/docs"}
	b.fake.On("testpool/nas/docs\t2999-01-01T00:00:00Z\n", "zfs", lockArgs...)
	b.h.Fail("guard.release", `{"incident":"g1","confirm_account":"alice","release_holds":true}`, apierr.Locked)
	for _, c := range b.fake.Calls() {
		if c.Name == "zfs" && len(c.Args) > 0 && c.Args[0] == "release" {
			t.Fatalf("a hold was released before the lock date: %v", c.Args)
		}
	}
	b.fake.On("testpool/nas/docs\t-\n", "zfs", lockArgs...)
	// The holds stay until asked for; then they go.
	b.fake.On("", "zfs", "release", "ananas-guard-g1", "testpool/nas/docs@ananas-hourly-2")
	b.fake.On("", "zfs", "release", "ananas-guard-g1", "testpool/nas/docs@ananas-guard-g1-20261124-120000")
	b.h.Call("guard.release", `{"incident":"g1","confirm_account":"alice","release_holds":true}`, &rel)
	if len(rel.Holds) != 2 {
		t.Errorf("holds released: %v", rel.Holds)
	}
	b.h.Fail("guard.release", `{"incident":"g1","confirm_account":"alice"}`, apierr.Busy)
}

// A canary changed with no SMB client seen (NFS, the host) holds and pauses without blocking anybody.
func TestCanaryChangedByNoClient(t *testing.T) {
	b := newBench(t)
	b.h.Call("guard.apply", applyDocs, nil)
	b.onBlock("x")
	if err := os.Remove(filepath.Join(b.dir, guardstate.Canaries[0])); err != nil {
		t.Fatal(err)
	}
	b.g.CanaryStep(context.Background())
	b.g.CanaryStep(context.Background()) // once per share while in force
	var st statusResult
	b.h.Call("guard.status", `{}`, &st)
	if len(st.Incidents) != 1 || st.Incidents[0].Account != "" || st.Incidents[0].Reason != "canary_changed" || !st.CloudPaused {
		t.Fatalf("incident: %+v", st.Incidents)
	}
	for _, c := range b.fake.Calls() {
		if c.Name == "smbpasswd" || c.Name == "smbstatus" {
			t.Errorf("an account was touched: %s", c)
		}
	}
	b.h.Call("guard.release", `{"incident":"g1","confirm_account":""}`, nil)
}

// A damaged state file refuses every account and every cloud run (fail closed).
func TestDamagedStateFailsClosed(t *testing.T) {
	files := fstest.MapFS{strings.TrimPrefix(guardstate.StateFile, "/"): {Data: []byte("{not json")}}
	if guardstate.CheckAccount(files, "alice") == nil || guardstate.CheckCloud(files) == nil {
		t.Error("a damaged state let an account or a cloud run through")
	}
	if guardstate.CheckAccount(fstest.MapFS{}, "alice") != nil {
		t.Error("no state refused an account")
	}
}

// The journal is not read while the guard is off or watches no share, and when the rules need it again the reading
// starts at that moment: the lines written in between are never replayed (they would block for an old change).
func TestWatcherReadsNothingWhileOff(t *testing.T) {
	b := newBench(t)
	ctx := context.Background()
	old := []Line{auditLine(b.now, "alice", "unlinkat", filepath.ToSlash(b.dir)+"/"+guardstate.Canaries[0])}
	b.src.next = [][]Line{old}
	b.g.Step(ctx) // no rules yet
	b.h.Call("guard.apply", `{"enabled":false,"shares":[{"name":"Docs","dataset":"testpool/nas/docs"}]}`, nil)
	b.g.Step(ctx)
	b.h.Call("guard.apply", `{"enabled":true,"shares":[]}`, nil)
	b.g.Step(ctx)
	if b.src.polls != 0 || len(b.src.resumed) != 0 || len(b.src.next) != 1 {
		t.Fatalf("the source was read while the guard was off or had no share: %d polls, resumed %v", b.src.polls, b.src.resumed)
	}
	var st statusResult
	b.h.Call("guard.status", `{}`, &st)
	if st.Audit.Error != "" || st.Audit.LastLine != "" || len(st.Incidents) != 0 {
		t.Errorf("status while not watching: %+v", st)
	}

	b.now = b.now.Add(time.Hour)
	on := b.now
	b.h.Call("guard.apply", applyDocs, nil)
	b.now = b.now.Add(time.Second)
	b.src.next = nil
	b.g.Step(ctx)
	b.g.Step(ctx)
	if b.src.polls != 2 || len(b.src.resumed) != 1 || !b.src.resumed[0].Equal(on) {
		t.Fatalf("after the guard was turned on: %d polls, resumed %v, want 2 polls from %v", b.src.polls, b.src.resumed, on)
	}
	// The same rules again do not move the place; turning the guard off stops the reading at once.
	b.h.Call("guard.apply", applyDocs, nil)
	b.g.Step(ctx)
	if b.src.polls != 3 || len(b.src.resumed) != 1 {
		t.Errorf("an unchanged apply moved the place: %d polls, resumed %v", b.src.polls, b.src.resumed)
	}
	b.h.Call("guard.apply", `{"enabled":false,"shares":[{"name":"Docs","dataset":"testpool/nas/docs"}]}`, nil)
	b.g.Step(ctx)
	if b.src.polls != 3 {
		t.Errorf("the source was read after the guard was turned off: %d polls", b.src.polls)
	}
}

// An error of the source is shown while the guard watches and forgotten once it stops.
func TestWatcherForgetsTheSourceErrorWhenOff(t *testing.T) {
	b := newBench(t)
	b.g.d.Source = failing{}
	b.h.Call("guard.apply", applyDocs, nil)
	b.g.Step(context.Background())
	var st statusResult
	b.h.Call("guard.status", `{}`, &st)
	if st.Audit.Error != "journal unreadable" {
		t.Fatalf("source error not reported: %q", st.Audit.Error)
	}
	b.h.Call("guard.apply", `{"enabled":false,"shares":[]}`, nil)
	b.g.Step(context.Background())
	st = statusResult{} // an absent field would keep the old value
	b.h.Call("guard.status", `{}`, &st)
	if st.Audit.Error != "" {
		t.Errorf("source error kept while off: %q", st.Audit.Error)
	}
}

type failing struct{}

func (failing) Poll(context.Context) ([]Line, error) { return nil, errors.New("journal unreadable") }

func TestJournalParse(t *testing.T) {
	j := &Journal{}
	out := `{"__CURSOR":"s=1","__REALTIME_TIMESTAMP":"1700000000000001","MESSAGE":"ananas|a|b|c|unlinkat|ok|x"}
{"__CURSOR":"s=2","__REALTIME_TIMESTAMP":"1700000001000000","MESSAGE":[97,110,97,255]}
not json
`
	got := j.parse([]byte(out))
	if len(got) != 2 || got[0].Msg != "ananas|a|b|c|unlinkat|ok|x" || got[1].Msg != "ana\xff" || j.cursor != "s=2" ||
		got[0].Time.UnixMicro() != 1700000000000001 {
		t.Errorf("parse: %+v cursor %q", got, j.cursor)
	}
	fake := sysexec.NewFake()
	fake.On("", "journalctl", "-q", "--no-pager", "-o", "json", "--output-fields=MESSAGE", "-t", "smbd_audit", "--after-cursor=s=2")
	j.Exec = fake
	if _, err := j.Poll(context.Background()); err != nil {
		t.Errorf("poll after the cursor: %v", err)
	}
	k := &Journal{Exec: fake, Since: time.Unix(1700000000, 0)}
	fake.On("", "journalctl", "-q", "--no-pager", "-o", "json", "--output-fields=MESSAGE", "-t", "smbd_audit", "--since=@1700000000")
	if _, err := k.Poll(context.Background()); err != nil {
		t.Errorf("first poll: %v", err)
	}
	// Resume drops the cursor: the next read starts at the given time (the fake refuses any other arguments).
	j.Resume(time.Unix(1700000500, 0))
	fake.On("", "journalctl", "-q", "--no-pager", "-o", "json", "--output-fields=MESSAGE", "-t", "smbd_audit", "--since=@1700000500")
	if _, err := j.Poll(context.Background()); err != nil || j.cursor != "" {
		t.Errorf("poll after a resume: %v, cursor %q", err, j.cursor)
	}
}

// A hit whose incident cannot be recorded (damaged state) still stops the account on Samba, which does not read the
// state, and the running cloud jobs.
func TestBlockWithADamagedStateStillStopsSamba(t *testing.T) {
	b := newBench(t)
	b.h.Call("guard.apply", applyDocs, nil)
	b.onBlock("alice")
	if err := b.mem.WriteFile(guardstate.StateFile, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.g.Block(context.Background(), Hit{Account: "alice", Share: "Docs", Reason: "rate", First: b.now}); ok {
		t.Fatal("an incident was recorded in a damaged state")
	}
	var disabled, ended bool
	for _, c := range b.fake.Calls() {
		s := c.String()
		disabled = disabled || strings.Contains(s, "smbpasswd -d alice")
		ended = ended || strings.Contains(s, "smbcontrol 4242 shutdown")
	}
	if !disabled || !ended {
		t.Fatalf("Samba not stopped: disabled %v, sessions ended %v", disabled, ended)
	}
}
