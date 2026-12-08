// SPDX-License-Identifier: AGPL-3.0-only

package smb

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/directory"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

type fakeDir struct{ x directory.SMB }

func (f fakeDir) Member(fs.FS) bool                { return true }
func (f fakeDir) SMB(fs.FS) (directory.SMB, error) { return f.x, nil }
func (f fakeDir) LookupUser(_ context.Context, n string) (directory.Account, error) {
	if n == `ANATEST\bob` {
		return directory.Account{UID: 10001104, GID: 10000513}, nil
	}
	return directory.Account{}, apierr.New(apierr.NotFound, "no such account")
}
func (f fakeDir) LookupGroup(_ context.Context, n string) (int, error) {
	if n == `ANATEST\nas-staff` {
		return 10001105, nil
	}
	return 0, apierr.New(apierr.NotFound, "no such group")
}

var memberSMB = directory.SMB{Global: [][2]string{{"workgroup", "ANATEST"}, {"server role", "member server"},
	{"security", "ADS"}, {"realm", "AD.ANANAS.TEST"}, {"idmap config ANATEST : backend", "rid"},
	{"idmap config ANATEST : range", "10000000-18999999"}, {"template shell", "/usr/sbin/nologin"},
	{"kerberos method", "secrets and keytab"}, {"acl_xattr:ignore system acls", "no"}},
	ShareVFS: []string{"acl_xattr"}}

func TestRenderMember(t *testing.T) {
	paths := map[string]string{"testpool/a": "/testpool/a"}
	m := Model{Shares: []ShareModel{{Name: "x", Dataset: "testpool/a", RWUsers: []string{"alice", `ANATEST\bob`},
		ROGroups: []string{`ANATEST\Domain Users`}, Recycle: true}}}
	if _, err := Render(m, paths); err == nil {
		t.Fatal("a standalone server accepted a directory name")
	}
	conf, err := RenderMember(m, paths, memberSMB, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"\tworkgroup = ANATEST\n", "\tserver role = member server\n", "\tsecurity = ADS\n",
		"\trealm = AD.ANANAS.TEST\n", "\tidmap config ANATEST : range = 10000000-18999999\n",
		"\tinclude = " + BlockedConf + "\n", `valid users = alice "ANATEST\bob" @"ANATEST\Domain Users"`,
		`write list = alice "ANATEST\bob"`, "vfs objects = full_audit acl_xattr recycle catia fruit streams_xattr"} {
		if !strings.Contains(conf, want) {
			t.Errorf("missing %q in\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "standalone server") || strings.Count(conf, "workgroup =") != 1 {
		t.Errorf("a core line was not replaced:\n%s", conf)
	}
	// Lines that would run a program, include a file or change what is served are refused, and so are values that
	// carry a substitution or a quote.
	for _, kv := range [][2]string{{"root preexec", "/bin/sh"}, {"include", "/tmp/x"}, {"path", "/"}, {"winbind exec", "x"},
		{"realm", "A%u"}, {"realm", `A"B`}, {"realm", "A\nB"}, {"idmap config * : script", "/bin/sh"},
		{"add user script", "/bin/x"}, {"guest ok", "yes"}, {"workgroup", ""}} {
		if _, err := RenderMember(m, paths, directory.SMB{Global: [][2]string{kv}}, true); err == nil {
			t.Errorf("member line %q = %q accepted", kv[0], kv[1])
		}
	}
	if _, err := RenderMember(m, paths, directory.SMB{ShareVFS: []string{"preopen"}}, true); err == nil {
		t.Error("a share VFS module other than acl_xattr was accepted")
	}
}

func TestBlockedFile(t *testing.T) {
	content := RenderBlocked([]string{"carol", `ANATEST\Bob Smith`, "carol", "bad name", "x;y", `ANATEST\alice`})
	want := Header + "\tinvalid users = \"ANATEST\\Bob Smith\" \"ANATEST\\alice\" carol\n"
	if content != want {
		t.Fatalf("RenderBlocked = %q, want %q", content, want)
	}
	got := ParseBlocked(content)
	if strings.Join(got, "|") != `ANATEST\Bob Smith|ANATEST\alice|carol` {
		t.Fatalf("ParseBlocked = %q", got)
	}
	if RenderBlocked(nil) != Header || len(ParseBlocked(Header)) != 0 {
		t.Error("an empty list is not an empty file")
	}
}

func TestSharePrepareWithDirectoryPrincipals(t *testing.T) {
	groups := "ananas-users:x:990:\ndocs-rw:x:2010:alice\ndocs-ro:x:2011:\n"
	h, fake, _ := writeHarnessGroups(t, groups)
	params := `{"dataset":"testpool/nas/docs","rw_group":"docs-rw","ro_group":"docs-ro","directory":[
		{"kind":"group","name":"ANATEST\\nas-staff","access":"rw"},{"kind":"user","name":"ANATEST\\bob","access":"ro"}]}`
	t.Cleanup(func() { directory.Set(nil) })
	directory.Set(nil)
	onList(fake)
	fake.On("", "zfs", "set", "xattr=sa", "acltype=posixacl", "testpool/nas/docs")
	h.Fail("smb.share.prepare", params, apierr.InvalidParams) // Base: no directory
	directory.Set(fakeDir{x: memberSMB})
	spec := "u::rwx,g::---,o::---,g:docs-rw:rwx,g:docs-ro:r-x,m::rwx,d:u::rwx,d:g::---,d:o::---,d:g:docs-rw:rwx,d:g:docs-ro:r-x,d:m::rwx" +
		",g:10001105:rwx,d:g:10001105:rwx,u:10001104:r-x,d:u:10001104:r-x"
	fake.On("", "setfacl", "--set", spec, "/testpool/nas/docs")
	var res prepareResult
	h.Call("smb.share.prepare", params, &res)
	for _, c := range []struct{ entry, code string }{
		{`{"kind":"group","name":"ANATEST\\ghost","access":"rw"}`, apierr.NotFound},
		{`{"kind":"user","name":"ANATEST\\nas-staff","access":"rw"}`, apierr.NotFound},
		{`{"kind":"group","name":"ANATEST\\nas-staff","access":"rwx"}`, apierr.InvalidParams},
		{`{"kind":"group","name":"alice","access":"rw"}`, apierr.InvalidParams},
		{`{"kind":"other","name":"ANATEST\\bob","access":"rw"}`, apierr.InvalidParams},
		{`{"kind":"user","name":"ANATEST\\bob:rwx,o::rwx","access":"rw"}`, apierr.InvalidParams},
		{`{"kind":"user","name":"ANATEST\\bob","access":"ro"},{"kind":"user","name":"ANATEST\\bob","access":"rw"}`, apierr.InvalidParams},
	} {
		h.Fail("smb.share.prepare", `{"dataset":"testpool/nas/docs","rw_group":"docs-rw","ro_group":"docs-ro","directory":[`+c.entry+`]}`, c.code)
	}
}

// After a leave the kept model still names directory principals: Reapply renders a standalone smb.conf without them
// (a share left with nobody is switched off) instead of failing and leaving the member lines in place.
func TestReapplyAfterALeaveDropsDirectoryPrincipals(t *testing.T) {
	model := `{"shares":[{"name":"Docs","dataset":"testpool/nas/docs","rw_users":["alice","ANATEST\\bob"],"ro_groups":["ANATEST\\staff"]},
		{"name":"Dom","dataset":"testpool/nas/docs","rw_groups":["ANATEST\\staff"]}]}`
	fake, mem := sysexec.NewFake(), &sysexec.MemWriter{}
	files := fstest.MapFS{"etc/ananas/samba/model.json": {Data: []byte(model)},
		"etc/passwd": {Data: []byte("alice:x:2000:990::/:/usr/sbin/nologin\n")}, "etc/group": {Data: []byte("ananas-users:x:990:\n")}}
	d := Deps{Sys: sysexec.System{Exec: fake, Files: files, Write: mem}, Pools: validate.NewPools("testpool")}
	t.Cleanup(func() { directory.Set(nil) })
	directory.Set(nil)
	onList(fake)
	fake.On("", "testparm", "-s", candidatePath)
	fake.On("", "smbcontrol", "smbd", "reload-config")
	if err := d.Reapply(context.Background()); err != nil {
		t.Fatal(err)
	}
	conf := mem.Files[confPath]
	if strings.Contains(conf, "ANATEST") || !strings.Contains(conf, "valid users = alice\n") ||
		!strings.Contains(conf, "[Dom]\n") || !strings.Contains(conf, "available = no") {
		t.Errorf("smb.conf:\n%s", conf)
	}
	if mem.Files[ModelPath] != model {
		t.Errorf("the kept model lost its directory principals: %s", mem.Files[ModelPath])
	}
}

func TestConfigApplyWritesTheBlockedAccounts(t *testing.T) {
	state := `{"next_id":3,"next_seq":1,"incidents":[{"id":"g1","opened":"2026-11-29T10:00:00Z","account":"ANATEST\\bob","active":true},
		{"id":"g2","opened":"2026-11-29T10:00:00Z","account":"carol","active":false}],"events":[]}`
	h, fake, mem := writeHarness(t, fstest.MapFS{"etc/ananas/guard/state.json": {Data: []byte(state)}})
	onList(fake)
	fake.On("", "testparm", "-s", candidatePath)
	fake.On("", "smbcontrol", "smbd", "reload-config")
	h.Call("smb.config.apply", `{"shares":[]}`, nil)
	if got := mem.Files[BlockedConf]; got != Header+"\tinvalid users = \"ANATEST\\bob\"\n" {
		t.Errorf("blocked.conf = %q", got)
	}
	if got := mem.Files[ModelPath]; !strings.Contains(got, `"shares":[]`) {
		t.Errorf("model not kept: %q", got)
	}
}
