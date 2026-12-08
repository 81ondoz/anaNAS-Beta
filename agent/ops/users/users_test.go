// SPDX-License-Identifier: AGPL-3.0-only

package users

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

const (
	passwd = "root:x:0:0:root:/root:/bin/bash\nshare:x:1000:1000::/home/share:/bin/sh\nalice:x:2000:990:anaNAS:/home/alice:/usr/sbin/nologin\n"
	group  = "root:x:0:\nusers:x:100:share\nananas-users:x:990:\nfamily:x:2001:alice\n"
)

func harness(t *testing.T) (*optest.Harness, *sysexec.Fake) {
	fake := sysexec.NewFake()
	files := fstest.MapFS{"etc/passwd": {Data: []byte(passwd)}, "etc/group": {Data: []byte(group)}}
	return optest.New(t, Ops(Deps{Sys: sysexec.System{Exec: fake, Files: files}})), fake
}

func calls(f *sysexec.Fake) string {
	var out []string
	for _, c := range f.Calls() {
		out = append(out, c.String())
	}
	return strings.Join(out, "\n")
}

func TestUserCreate(t *testing.T) {
	h, fake := harness(t)
	fake.On("", "groupadd", "-f", "-r", "ananas-users")
	fake.On("", "useradd", "-M", "-N", "-u", "2001", "-g", "ananas-users", "-s", "/usr/sbin/nologin", "-c", "anaNAS", "bob")
	fake.On("2001\n", "id", "-u", "bob")
	if out := string(h.Call("users.user.create", `{"name":"bob","uid":2001}`, nil)); out != `{"name":"bob","uid":2001}` {
		t.Errorf("result %s", out)
	}
	// A name taken by any account, managed or not, as a user or as a group.
	for _, name := range []string{"alice", "share", "root", "users", "family"} {
		h.Fail("users.user.create", `{"name":"`+name+`","uid":2010}`, apierr.AlreadyExists)
		h.Fail("users.group.create", `{"name":"`+name+`","gid":2010}`, apierr.AlreadyExists)
	}
}

func TestUserUpdateAndDelete(t *testing.T) {
	h, fake := harness(t)
	fake.On("", "usermod", "-G", "family", "alice")
	fake.On("", "usermod", "-G", "", "alice")
	h.Call("users.user.update", `{"name":"alice","groups":["family"]}`, nil)
	h.Call("users.user.update", `{"name":"alice","groups":[]}`, nil)
	// Groups outside the anaNAS range (sudo-like groups above all) can never be given.
	h.Fail("users.user.update", `{"name":"alice","groups":["root"]}`, apierr.Forbidden)
	h.Fail("users.user.update", `{"name":"alice","groups":["users"]}`, apierr.Forbidden)
	h.Fail("users.user.update", `{"name":"alice","groups":["nogroup"]}`, apierr.NotFound)
	h.Fail("users.user.update", `{"name":"share","groups":[]}`, apierr.Forbidden)

	fake.OnExit(1, "Failed to find entry for user alice.", "smbpasswd", "-x", "alice")
	fake.On("", "userdel", "alice")
	h.Fail("users.user.delete", `{"name":"alice","confirm_name":"alic"}`, apierr.InvalidParams)
	h.Call("users.user.delete", `{"name":"alice","confirm_name":"alice"}`, nil)
	if got := calls(fake); !strings.HasSuffix(got, "smbpasswd -x alice\nuserdel alice") {
		t.Errorf("calls:\n%s", got)
	}
}

func TestUnmanagedAccountsAreOutOfReach(t *testing.T) {
	h, fake := harness(t)
	for _, name := range []string{"root", "share"} {
		h.Fail("users.user.delete", `{"name":"`+name+`","confirm_name":"`+name+`"}`, apierr.Forbidden)
	}
	h.Fail("users.user.delete", `{"name":"ghost","confirm_name":"ghost"}`, apierr.NotFound)
	for _, name := range []string{"root", "users", "ananas-users"} {
		h.Fail("users.group.delete", `{"name":"`+name+`","confirm_name":"`+name+`"}`, apierr.Forbidden)
	}
	if len(fake.Calls()) != 0 {
		t.Errorf("commands started: %s", calls(fake))
	}
}

func TestGroupCreateAndDelete(t *testing.T) {
	h, fake := harness(t)
	fake.On("", "groupadd", "-g", "2002", "friends")
	fake.On("", "groupdel", "family")
	h.Call("users.group.create", `{"name":"friends","gid":2002}`, nil)
	h.Call("users.group.delete", `{"name":"family","confirm_name":"family"}`, nil)
	h.Fail("users.group.delete", `{"name":"family","confirm_name":""}`, apierr.InvalidParams)
}

func TestMaliciousNames(t *testing.T) {
	h, fake := harness(t)
	names := append([]string{"Alice", "-x", "a:b", "a,b", "root\nx", "a b", "1abc", strings.Repeat("a", 32)}, optest.MaliciousNames...)
	for _, n := range names {
		q := optest.JSONString(n)
		h.Fail("users.user.create", `{"name":`+q+`,"uid":2010}`, apierr.InvalidParams)
		h.Fail("users.user.update", `{"name":`+q+`,"groups":[]}`, apierr.InvalidParams)
		h.Fail("users.user.update", `{"name":"alice","groups":[`+q+`]}`, apierr.InvalidParams)
		h.Fail("users.user.delete", `{"name":`+q+`,"confirm_name":`+q+`}`, apierr.InvalidParams)
		h.Fail("users.group.create", `{"name":`+q+`,"gid":2010}`, apierr.InvalidParams)
		h.Fail("users.group.delete", `{"name":`+q+`,"confirm_name":`+q+`}`, apierr.InvalidParams)
	}
	if len(fake.Calls()) != 0 {
		t.Errorf("commands started: %s", calls(fake))
	}
}
