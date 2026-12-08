// SPDX-License-Identifier: AGPL-3.0-only

package guard

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/directory"
	"github.com/81ondoz/ananas/agent/internal/guardstate"
	"github.com/81ondoz/ananas/agent/ops/smb"
)

type memberDir struct{}

func (memberDir) Member(fs.FS) bool                { return true }
func (memberDir) SMB(fs.FS) (directory.SMB, error) { return directory.SMB{}, nil }
func (memberDir) LookupUser(context.Context, string) (directory.Account, error) {
	return directory.Account{}, fmt.Errorf("not used")
}
func (memberDir) LookupGroup(context.Context, string) (int, error) { return 0, fmt.Errorf("not used") }

func TestParseAuditKeepsTheWorkgroupOfADirectoryAccount(t *testing.T) {
	now := time.Now()
	paths := map[string]string{"Docs": "/tank/docs"}
	msg := `ananas|ANATEST\Alice|192.168.10.5|Docs|unlinkat|ok|/tank/docs/a.txt`
	if a, ok := ParseAuditMember(now, msg, paths, true); !ok || a.User != `ANATEST\alice` {
		t.Fatalf("member: %+v %v", a, ok)
	}
	// A standalone server keeps the old reading, and a name that is not a directory name loses its prefix.
	if a, _ := ParseAuditMember(now, msg, paths, false); a.User != "alice" {
		t.Errorf("standalone: %q", a.User)
	}
	// On a member any WORKGROUP\name keeps its workgroup, whatever the name holds: stripped it could
	// name a local account or nobody.
	for in, want := range map[string]string{`NAS\x;y`: `NAS\x;y`, `ANATEST\D_Angelo`: `ANATEST\d_angelo`,
		`ANATEST\André`: `ANATEST\andré`, `ANATEST\PC01$`: `ANATEST\pc01$`, `bad wg\x`: "x", `ANATEST\`: ""} {
		a, ok := ParseAuditMember(now, "ananas|"+in+"|1.2.3.4|Docs|unlinkat|ok|/tank/docs/a", paths, true)
		if ok && a.User != want {
			t.Errorf("%q: %q, want %q", in, a.User, want)
		}
	}
	if NormUser(`anatest\Bob`) != `ANATEST\bob` || NormUser("Carol") != "carol" {
		t.Error("NormUser")
	}
}

// A directory account is blocked by Samba's "invalid users": no smbpasswd, only its own sessions end
// (never those of the local account of the same name), and the release admits it again.
func TestDirectoryAccountIsBlockedByInvalidUsers(t *testing.T) {
	t.Cleanup(func() { directory.Set(nil) })
	directory.Set(memberDir{})
	b := newBench(t)
	b.h.Call("guard.apply", applyDocs, nil)
	b.onBlock("alice") // the snapshot replies; the local alice must not be touched
	b.fake.On(`{"sessions":{"1":{"session_id":"1","server_id":{"pid":"4242"},"username":"alice","hostname":"ipv4:192.168.10.5:5000"},
		"2":{"session_id":"2","server_id":{"pid":"4545"},"username":"ANATEST\\alice","hostname":"ipv4:192.168.10.6:5000"}},"tcons":{}}`,
		"smbstatus", "-j")
	b.fake.On("", "smbcontrol", "4545", "shutdown")
	b.fake.On("", "smbcontrol", "smbd", "reload-config")
	var batch []Line
	first := b.now.Add(-30 * time.Second)
	for i := 0; i < 5; i++ {
		p := fmt.Sprintf("%s/f%d.txt", filepath.ToSlash(b.dir), i)
		batch = append(batch, auditLine(first.Add(time.Duration(i)*time.Second), `ANATEST\Alice`, "renameat", p+"|"+p+".x"))
	}
	b.src.next = [][]Line{batch}
	b.g.Step(context.Background())

	var st statusResult
	b.h.Call("guard.status", `{}`, &st)
	if len(st.Incidents) != 1 || st.Incidents[0].Account != `ANATEST\alice` || len(st.Incidents[0].Errors) != 0 {
		t.Fatalf("status: %+v", st)
	}
	var killedOwn, killedLocal, reloaded bool
	for _, c := range b.fake.Calls() {
		s := c.String()
		if c.Name == "smbpasswd" {
			t.Errorf("smbpasswd ran for a directory account: %s", s)
		}
		killedOwn = killedOwn || s == "smbcontrol 4545 shutdown"
		killedLocal = killedLocal || s == "smbcontrol 4242 shutdown"
		reloaded = reloaded || s == "smbcontrol smbd reload-config"
	}
	if !killedOwn || killedLocal || !reloaded {
		t.Errorf("sessions: own %v, local %v, reloaded %v", killedOwn, killedLocal, reloaded)
	}
	if got, _, _ := b.mem.Read(smb.BlockedConf); !strings.Contains(got, `invalid users = "ANATEST\alice"`) {
		t.Errorf("blocked.conf = %q", got)
	}
	// The Files app refuses it in any case; the local alice is not blocked.
	if guardstate.CheckAccount(b.sys.Files, `ANATEST\ALICE`) == nil || guardstate.CheckAccount(b.sys.Files, "alice") != nil {
		t.Error("fs check")
	}
	b.h.Call("guard.release", `{"incident":"g1","confirm_account":"ANATEST\\alice","enable_account":true}`, nil)
	if got, _, _ := b.mem.Read(smb.BlockedConf); got != smb.Header {
		t.Errorf("blocked.conf after the release = %q", got)
	}
}

// dirBench blocks the directory account the audit writes as logged while smbd serves it as served (pid 4545);
// the local alice (pid 4242) must not be touched. sessions false makes smbstatus fail. readonly is the answer of
// "zfs get readonly" for the share's dataset.
func dirBench(t *testing.T, logged, served string, sessions bool, readonly string) *bench {
	t.Helper()
	t.Cleanup(func() { directory.Set(nil) })
	directory.Set(memberDir{})
	b := newBench(t)
	b.h.Call("guard.apply", applyDocs, nil)
	b.onBlock("alice")
	if sessions {
		u, _ := json.Marshal(served)
		b.fake.On(`{"sessions":{"1":{"session_id":"1","server_id":{"pid":"4242"},"username":"alice","hostname":"ipv4:192.168.10.5:5000"},
		"2":{"session_id":"2","server_id":{"pid":"4545"},"username":`+string(u)+`,"hostname":"ipv4:192.168.10.6:5000"}},"tcons":{}}`,
			"smbstatus", "-j")
	} else {
		b.fake.OnExit(1, "smbstatus: cannot connect", "smbstatus", "-j")
	}
	b.fake.On("", "smbcontrol", "4545", "shutdown")
	b.fake.On("", "smbcontrol", "smbd", "reload-config")
	b.fake.On(readonly, "zfs", "get", "-H", "-o", "value,source", "readonly", "testpool/nas/docs")
	b.fake.On("", "zfs", "set", "readonly=on", "testpool/nas/docs")
	b.fake.On("", "zfs", "set", "readonly=off", "testpool/nas/docs")
	b.fake.On("", "zfs", "inherit", "readonly", "testpool/nas/docs")
	var batch []Line
	first := b.now.Add(-30 * time.Second)
	for i := 0; i < 5; i++ {
		p := fmt.Sprintf("%s/f%d.txt", filepath.ToSlash(b.dir), i)
		batch = append(batch, auditLine(first.Add(time.Duration(i)*time.Second), logged, "renameat", p+"|"+p+".x"))
	}
	b.src.next = [][]Line{batch}
	b.g.Step(context.Background())
	return b
}

func (b *bench) ran(s string) bool {
	for _, c := range b.fake.Calls() {
		if c.String() == s {
			return true
		}
	}
	return false
}

// A directory account outside NamePattern is blocked on Samba by a quoted name: Samba's
// audit writes "_" for an apostrophe, so the spelling of its session is refused too; accents and a machine
// account's "$" are kept as they are. Its session ends, the local alice's does not, and the release admits it.
func TestDirectoryAccountOutsideNamePatternIsBlocked(t *testing.T) {
	for i, c := range []struct{ logged, served, names, conf string }{
		{`ANATEST\D_Angelo`, `ANATEST\D'Angelo`, `ANATEST\d'angelo`, `"ANATEST\d'angelo" "ANATEST\d_angelo"`},
		{`ANATEST\D'Angelo`, `ANATEST\D'Angelo`, ``, `"ANATEST\d'angelo"`},
		{`ANATEST\André`, `ANATEST\André`, ``, `"ANATEST\andré"`},
		{`ANATEST\PC01$`, `ANATEST\pc01$`, ``, `"ANATEST\pc01$"`},
		{`ANATEST\o_brien`, `ANATEST\o;brien`, `ANATEST\o;brien`, `"ANATEST\o;brien" "ANATEST\o_brien"`},
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			b := dirBench(t, c.logged, c.served, true, "off\tdefault\n")
			var st statusResult
			b.h.Call("guard.status", `{}`, &st)
			account := NormUser(c.logged)
			if len(st.Incidents) != 1 || st.Incidents[0].Account != account || strings.Join(st.Incidents[0].Names, " ") != c.names ||
				len(st.Incidents[0].Errors) != 0 || len(st.Incidents[0].ReadOnly) != 0 {
				t.Fatalf("status: %+v", st.Incidents)
			}
			if got, _, _ := b.mem.Read(smb.BlockedConf); got != smb.Header+"\tinvalid users = "+c.conf+"\n" {
				t.Errorf("blocked.conf = %q", got)
			}
			if !b.ran("smbcontrol 4545 shutdown") || b.ran("smbcontrol 4242 shutdown") || b.ran("zfs set readonly=on testpool/nas/docs") {
				t.Errorf("calls: %v", b.fake.Calls())
			}
			for _, call := range b.fake.Calls() {
				if call.Name == "smbpasswd" {
					t.Errorf("smbpasswd ran for a directory account: %s", call.String())
				}
			}
			if c.names != "" && guardstate.CheckAccount(b.sys.Files, c.names) == nil {
				t.Error("the served spelling is not blocked for fs")
			}
			confirm, _ := json.Marshal(account)
			b.h.Call("guard.release", `{"incident":"g1","confirm_account":`+string(confirm)+`,"enable_account":true}`, nil)
			if got, _, _ := b.mem.Read(smb.BlockedConf); got != smb.Header {
				t.Errorf("blocked.conf after the release = %q", got)
			}
		})
	}
}

// A session whose name only looks alike (no "_" where they differ) is not ended.
func TestDirectoryAccountLeavesAnotherSpellingAlone(t *testing.T) {
	b := dirBench(t, `ANATEST\André`, `ANATEST\Andrex`, true, "off\tdefault\n")
	if b.ran("smbcontrol 4545 shutdown") {
		t.Error("another account's session ended")
	}
	var st statusResult
	b.h.Call("guard.status", `{}`, &st)
	if len(st.Incidents) != 1 || len(st.Incidents[0].Errors) != 1 || !strings.Contains(st.Incidents[0].Errors[0], "no SMB session") {
		t.Errorf("the incident does not say no session was found: %+v", st.Incidents)
	}
	if got, _, _ := b.mem.Read(smb.BlockedConf); got != smb.Header+"\tinvalid users = \"ANATEST\\andré\"\n" {
		t.Errorf("blocked.conf = %q", got)
	}
}

// An account Samba cannot be told by name (a "%" would be a substitution, a quote ends the quoting, or its session
// is not listed and its spelling has a "_" that may stand for another byte) gets the share-level block: the share's
// dataset read-only until the release, which puts readonly back as it was.
func TestDirectoryAccountThatCannotBeQuotedBlocksTheShare(t *testing.T) {
	for i, c := range []struct {
		logged, served, readonly, restore string
		sessions                          bool
	}{
		{`ANATEST\50_off`, `ANATEST\50%off`, "off\tdefault\n", "zfs inherit readonly testpool/nas/docs", true},
		{`ANATEST\x"y`, `ANATEST\x"y`, "off\tinherited from testpool/nas\n", "zfs inherit readonly testpool/nas/docs", true},
		{`ANATEST\d_angelo`, ``, "off\tlocal\n", "zfs set readonly=off testpool/nas/docs", false},
		{"ANATEST\\a\x01b", "ANATEST\\a\x01b", "off\tdefault\n", "zfs inherit readonly testpool/nas/docs", true},
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			b := dirBench(t, c.logged, c.served, c.sessions, c.readonly)
			var st statusResult
			b.h.Call("guard.status", `{}`, &st)
			if len(st.Incidents) != 1 || strings.Join(st.Incidents[0].ReadOnly, " ") != "testpool/nas/docs" {
				t.Fatalf("status: %+v", st.Incidents)
			}
			if !b.ran("zfs set readonly=on testpool/nas/docs") {
				t.Errorf("share not made read-only: %v", b.fake.Calls())
			}
			got, _, _ := b.mem.Read(smb.BlockedConf)
			if body := strings.TrimPrefix(got, smb.Header); strings.ContainsAny(body, "%\x01") || strings.Count(body, `"`)%2 != 0 {
				t.Errorf("blocked.conf = %q", got)
			}
			confirm, _ := json.Marshal(st.Incidents[0].Account)
			b.h.Call("guard.release", `{"incident":"g1","confirm_account":`+string(confirm)+`}`, nil)
			if !b.ran(c.restore) {
				t.Errorf("readonly not put back with %q: %v", c.restore, b.fake.Calls())
			}
		})
	}
}

// A dataset read-only already is left alone, at the block and at the release.
func TestShareLevelBlockLeavesAReadOnlyDatasetAlone(t *testing.T) {
	b := dirBench(t, `ANATEST\d_angelo`, ``, false, "on\tlocal\n")
	var st statusResult
	b.h.Call("guard.status", `{}`, &st)
	b.h.Call("guard.release", `{"incident":"g1","confirm_account":"ANATEST\\d_angelo"}`, nil)
	if len(st.Incidents) != 1 || len(st.Incidents[0].ReadOnly) != 0 || b.ran("zfs set readonly=on testpool/nas/docs") ||
		b.ran("zfs inherit readonly testpool/nas/docs") || b.ran("zfs set readonly=off testpool/nas/docs") {
		t.Errorf("status %+v, calls %v", st.Incidents, b.fake.Calls())
	}
}

func TestSpelled(t *testing.T) {
	for _, c := range []struct {
		logged, real string
		want         bool
	}{
		{`ANATEST\d_angelo`, `ANATEST\d'angelo`, true},
		{`ANATEST\d_angelo`, `ANATEST\d_angelo`, true},
		{`ANATEST\andr__`, `ANATEST\andré`, true}, // a sanitizer that replaces each byte
		{`ANATEST\d_angelo`, `ANATEST\dxangelo`, false},
		{`ANATEST\d_angelo`, `ANATEST\d''angelo`, false},
		{`ANATEST\alice`, `OTHER\alice`, false},
		{`ANATEST\_`, `ANATEST\\`, false},
	} {
		if got := spelled(c.logged, c.real); got != c.want {
			t.Errorf("spelled(%q, %q) = %v", c.logged, c.real, got)
		}
	}
}
