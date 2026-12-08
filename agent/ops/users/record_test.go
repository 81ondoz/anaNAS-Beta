// SPDX-License-Identifier: AGPL-3.0-only

package users

import (
	"encoding/json"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

// mapWriter writes into the MapFS the operations read, so the record round-trips.
type mapWriter struct{ files fstest.MapFS }

func (w mapWriter) WriteFile(name string, data []byte, _ fs.FileMode) error {
	if !sysexec.Writable(name) {
		return sysexec.ErrNotAllowed
	}
	w.files[strings.TrimPrefix(name, "/")] = &fstest.MapFile{Data: append([]byte{}, data...)}
	return nil
}
func (mapWriter) Chown(string, int, int, fs.FileMode) error { return nil }
func (w mapWriter) Remove(name string) error {
	delete(w.files, strings.TrimPrefix(name, "/"))
	return nil
}

const recordPath = "etc/ananas/accounts.json"

// recordHarness has alice (2000) and family (2001) made by anaNAS, and bob (2002) and handmade (2003) made by hand
// in the same range; the highest IDs anaNAS ever made are 2010 and 2011 (accounts deleted since).
func recordHarness(t *testing.T) (*optest.Harness, *sysexec.Fake, fstest.MapFS) {
	fake := sysexec.NewFake()
	files := fstest.MapFS{
		"etc/passwd": {Data: []byte(passwd + "bob:x:2002:990::/:/usr/sbin/nologin\n")},
		"etc/group":  {Data: []byte(group + "handmade:x:2003:\n")},
		recordPath:   {Data: []byte(`{"users":{"alice":2000},"groups":{"family":2001},"high_uid":2010,"high_gid":2011}`)},
	}
	h := optest.New(t, Ops(Deps{Sys: sysexec.System{Exec: fake, Files: files, Write: mapWriter{files}}}))
	return h, fake, files
}

func readRecord(t *testing.T, files fstest.MapFS) validate.Record {
	t.Helper()
	var r validate.Record
	if err := json.Unmarshal(files[recordPath].Data, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAccountsNotRecordedAreOutOfReach(t *testing.T) {
	h, fake, _ := recordHarness(t)
	for _, c := range []struct{ op, params string }{
		{"users.user.update", `{"name":"bob","groups":["family"]}`},
		{"users.user.delete", `{"name":"bob","confirm_name":"bob"}`},
		{"users.user.update", `{"name":"alice","groups":["handmade"]}`},
		{"users.group.delete", `{"name":"handmade","confirm_name":"handmade"}`},
	} {
		if e := h.Fail(c.op, c.params, apierr.Forbidden); !strings.Contains(e.Message, "not made by anaNAS") {
			t.Errorf("%s %s: %q", c.op, c.params, e.Message)
		}
	}
	if len(fake.Calls()) != 0 {
		t.Fatalf("commands ran: %v", fake.Calls())
	}
	fake.On("", "usermod", "-G", "family", "alice")
	h.Call("users.user.update", `{"name":"alice","groups":["family"]}`, nil)
}

func TestIDsAreNeverHandedOutTwice(t *testing.T) {
	h, fake, files := recordHarness(t)
	// 2005 is free on the host but below the highest UID ever made: a backend that lost its database asks for it.
	h.Fail("users.user.create", `{"name":"carol","uid":2005}`, apierr.AlreadyExists)
	h.Fail("users.group.create", `{"name":"team","gid":2011}`, apierr.AlreadyExists)
	if len(fake.Calls()) != 0 {
		t.Fatalf("commands ran: %v", fake.Calls())
	}
	fake.On("", "groupadd", "-f", "-r", "ananas-users")
	fake.On("", "useradd", "-M", "-N", "-u", "2020", "-g", "ananas-users", "-s", "/usr/sbin/nologin", "-c", "anaNAS", "carol")
	fake.On("", "groupadd", "-g", "2021", "team")
	h.Call("users.user.create", `{"name":"carol","uid":2020}`, nil)
	h.Call("users.group.create", `{"name":"team","gid":2021}`, nil)
	r := readRecord(t, files)
	if r.Users["carol"] != 2020 || r.Groups["team"] != 2021 || r.HighUID != 2020 || r.HighGID != 2021 {
		t.Fatalf("record after create: %+v", r)
	}
	// Deleting forgets the account and keeps the high-water marks.
	files["etc/passwd"] = &fstest.MapFile{Data: []byte(passwd + "carol:x:2020:990::/:/usr/sbin/nologin\n")}
	files["etc/group"] = &fstest.MapFile{Data: []byte(group + "team:x:2021:\n")}
	fake.On("", "smbpasswd", "-x", "carol")
	fake.On("", "userdel", "carol")
	fake.On("", "groupdel", "team")
	h.Call("users.user.delete", `{"name":"carol","confirm_name":"carol"}`, nil)
	h.Call("users.group.delete", `{"name":"team","confirm_name":"team"}`, nil)
	r = readRecord(t, files)
	if _, ok := r.Users["carol"]; ok || r.HighUID != 2020 || r.HighGID != 2021 {
		t.Fatalf("record after delete: %+v", r)
	}
	var list struct {
		Users   []map[string]any `json:"users"`
		HighUID int              `json:"high_uid"`
	}
	h.Call("users.accounts.list", `{}`, &list)
	if len(list.Users) != 1 || list.Users[0]["name"] != "alice" || list.HighUID != 2020 {
		t.Fatalf("accounts.list: %+v", list)
	}
}

func TestSeedTakesTheAnaNASAccountsOnly(t *testing.T) {
	files := fstest.MapFS{
		"etc/passwd": {Data: []byte(passwd + "bob:x:2002:2003::/:/bin/sh\nsvc:x:999:990::/:/usr/sbin/nologin\n")},
		"etc/group":  {Data: []byte(group + "share-rw:x:2004:alice\n")},
	}
	r := validate.Seed(files)
	if len(r.Users) != 1 || r.Users["alice"] != 2000 || r.HighUID != 2000 {
		t.Fatalf("users: %+v", r)
	}
	if r.Groups["family"] != 2001 || r.Groups["share-rw"] != 2004 || r.HighGID != 2004 || len(r.Groups) != 2 {
		t.Fatalf("groups: %+v", r)
	}
}

func TestDamagedRecordRefusesWrites(t *testing.T) {
	h, fake, files := recordHarness(t)
	files[recordPath] = &fstest.MapFile{Data: []byte("{not json")}
	h.Fail("users.user.create", `{"name":"carol","uid":2020}`, apierr.Internal)
	h.Fail("users.user.update", `{"name":"alice","groups":["family"]}`, apierr.Internal)
	if len(fake.Calls()) != 0 {
		t.Fatalf("commands ran: %v", fake.Calls())
	}
}

// the high mark is saved before the account is made, so a failed useradd (or a record that cannot
// be saved after it) never lets the UID be handed out again; the failed account is not recorded.
func TestHighMarkIsSavedBeforeTheAccount(t *testing.T) {
	h, fake, files := recordHarness(t)
	fake.On("", "groupadd", "-f", "-r", "ananas-users")
	fake.OnExit(1, "useradd: failure", "useradd", "-M", "-N", "-u", "2030", "-g", "ananas-users", "-s", "/usr/sbin/nologin", "-c", "anaNAS", "carol")
	fake.OnExit(1, "groupadd: failure", "groupadd", "-g", "2031", "team")
	h.Fail("users.user.create", `{"name":"carol","uid":2030}`, apierr.ExecFailed)
	h.Fail("users.group.create", `{"name":"team","gid":2031}`, apierr.ExecFailed)
	r := readRecord(t, files)
	if _, ok := r.Users["carol"]; ok || r.HighUID != 2030 || r.HighGID != 2031 {
		t.Fatalf("record after a failed create: %+v", r)
	}
}
