// SPDX-License-Identifier: AGPL-3.0-only

package nfs

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

func writeHarness(t *testing.T, files fstest.MapFS) (*optest.Harness, *sysexec.Fake, *sysexec.MemWriter) {
	fake, mem := sysexec.NewFake(), &sysexec.MemWriter{}
	if files == nil {
		files = fstest.MapFS{}
	}
	files["etc/group"] = &fstest.MapFile{Data: []byte("ananas-users:x:990:\nb-rw:x:2020:\nusers:x:100:\n")}
	deps := Deps{Sys: sysexec.System{Exec: fake, Files: files, Write: mem}, Pools: validate.NewPools("testpool")}
	return optest.New(t, Ops(deps)), fake, mem
}

func onList(fake *sysexec.Fake) {
	onServable(fake, "testpool/a\tfilesystem\t/testpool/a\tyes\n", "testpool/a")
	onServable(fake, "testpool/b\tfilesystem\t/mnt/b\tyes\n", "testpool/b")
}

const twoExports = `{"exports":[
	{"dataset":"testpool/a","clients":[{"client":"192.168.10.77/24","access":"rw"},{"client":"10.0.0.5","access":"ro"}]},
	{"dataset":"testpool/b","squash":"all","group":"b-rw","clients":[{"client":"fd00::/8","access":"rw"}]}]}`

func TestExportsApply(t *testing.T) {
	h, fake, mem := writeHarness(t, nil)
	onList(fake)
	fake.On("", "exportfs", "-ra")
	if out := string(h.Call("nfs.exports.apply", twoExports, nil)); out != `{"exports":2}` {
		t.Errorf("result %s", out)
	}
	want := header +
		"\"/testpool/a\" 192.168.10.0/24(rw,sync,no_subtree_check,mp,root_squash) 10.0.0.5(ro,sync,no_subtree_check,mp,root_squash)\n" +
		"\"/mnt/b\" fd00::/8(rw,sync,no_subtree_check,mp,all_squash,anonuid=65534,anongid=2020)\n"
	if got := mem.Files[exportsPath]; got != want {
		t.Errorf("exports file:\n%s\nwant:\n%s", got, want)
	}
	// What the agent wrote is what its own reader understands.
	if parsed := Parse(want, exportsPath); len(parsed) != 2 || parsed[0].Path != "/testpool/a" || len(parsed[0].Clients) != 2 {
		t.Errorf("parsed back: %+v", parsed)
	}

	// No export at all: the file is reduced to its header.
	h, fake, mem = writeHarness(t, nil)
	fake.On("", "exportfs", "-ra")
	h.Call("nfs.exports.apply", `{"exports":[]}`, nil)
	if mem.Files[exportsPath] != header {
		t.Errorf("empty model wrote %q", mem.Files[exportsPath])
	}
}

func TestExportsApplyRestoresThePreviousFile(t *testing.T) {
	previous := header + "\"/testpool/a\" 10.0.0.5(ro,sync,no_subtree_check,root_squash)\n"
	h, fake, mem := writeHarness(t, fstest.MapFS{"etc/exports.d/ananas.exports": {Data: []byte(previous)}})
	onList(fake)
	fake.OnExit(1, "exportfs: /etc/exports.d/ananas.exports:2: syntax error", "exportfs", "-ra")
	h.Fail("nfs.exports.apply", twoExports, apierr.ExecFailed)
	if mem.Files[exportsPath] != previous {
		t.Errorf("the previous file was not put back: %q", mem.Files[exportsPath])
	}
	if n := len(fake.Calls()); n != 4 { // zfs list per dataset, exportfs, exportfs again
		t.Errorf("%d commands, want 4", n)
	}
}

func TestExportsApplyRejects(t *testing.T) {
	h, fake, mem := writeHarness(t, nil)
	export := func(client string) string {
		return `{"exports":[{"dataset":"testpool/a","clients":[{"client":` + optest.JSONString(client) + `,"access":"rw"}]}]}`
	}
	// Host names, wildcards, netgroups and anything that could add an option or a line.
	for _, c := range []string{"*", "*.example.com", "client.lan", "@netgroup", "10.0.0.5(rw,no_root_squash)", "10.0.0.5 *(rw)",
		"10.0.0.5\n/etc *(rw)", "10.0.0.0/33", "300.1.1.1", "fe80::1%eth0", "", "-rw", "$(id)", "10.0.0.5;id"} {
		h.Fail("nfs.exports.apply", export(c), apierr.InvalidParams)
	}
	for _, n := range optest.MaliciousNames {
		h.Fail("nfs.exports.apply", `{"exports":[{"dataset":`+optest.JSONString(n)+`,"clients":[{"client":"10.0.0.5","access":"rw"}]}]}`, apierr.InvalidParams)
	}
	h.Fail("nfs.exports.apply", `{"exports":[{"dataset":"rpool/x","clients":[{"client":"10.0.0.5","access":"rw"}]}]}`, apierr.ForbiddenPool)
	h.Fail("nfs.exports.apply", `{"exports":[{"dataset":"testpool/a","clients":[]}]}`, apierr.InvalidParams)
	h.Fail("nfs.exports.apply", `{"exports":[{"dataset":"testpool/a","clients":[{"client":"10.0.0.5","access":"rw,no_root_squash"}]}]}`, apierr.InvalidParams)
	h.Fail("nfs.exports.apply", `{"exports":[{"dataset":"testpool/a","squash":"no_root_squash,insecure","clients":[{"client":"10.0.0.5","access":"rw"}]}]}`, apierr.InvalidParams)
	if len(fake.Calls()) != 0 || len(mem.Files) != 0 {
		t.Errorf("commands started or files written: %v %v", fake.Calls(), mem.Files)
	}
	// The same network twice (after masking) and the same dataset twice are refused before anything is written.
	onServable(fake, "testpool/a\tfilesystem\t/testpool/a\tyes\n", "testpool/a")
	h.Fail("nfs.exports.apply", `{"exports":[{"dataset":"testpool/a","clients":[{"client":"10.0.0.5/24","access":"rw"},{"client":"10.0.0.9/24","access":"ro"}]}]}`, apierr.InvalidParams)
	one := `{"dataset":"testpool/a","clients":[{"client":"10.0.0.5","access":"rw"}]}`
	h.Fail("nfs.exports.apply", `{"exports":[`+one+`,`+one+`]}`, apierr.InvalidParams)
	if len(mem.Files) != 0 {
		t.Errorf("files written: %v", mem.Files)
	}
}

func TestExportsApplyCheckWritesNothing(t *testing.T) {
	h, fake, mem := writeHarness(t, fstest.MapFS{"etc/exports.d/ananas.exports": {Data: []byte(header + "\"/\" *(rw)\n")}})
	onList(fake)
	if out := string(h.Call("nfs.exports.apply", strings.Replace(twoExports, `{"exports":`, `{"check":true,"exports":`, 1), nil)); out != `{"changed":["/etc/exports.d/ananas.exports"],"exports":2}` {
		t.Errorf("drift: %s", out)
	}
	if len(mem.Files) != 0 || len(fake.Calls()) != 2 { // one zfs list per dataset
		t.Errorf("a check wrote or ran: %v %v", mem.Files, fake.Calls())
	}
}

// onServable answers the recursive listing zfs.Servable runs for one dataset.
func onServable(fake *sysexec.Fake, stdout, dataset string) {
	fake.On(stdout, "zfs", "list", "-H", "-o", "name,type,mountpoint,mounted", "-r", "-t", "filesystem,volume", dataset)
}

// an export is never a pool root (the configuration backups live there), a Proxmox guest volume or
// the parent of one, a dataset with an unmounted file system below it, or the backup area; nothing is written.
func TestExportsRefuseWhatIsNotANASDataset(t *testing.T) {
	cases := map[string]struct {
		dataset, listing, code string
	}{
		"pool root":    {"testpool", "", apierr.ForbiddenPool},
		"guest volume": {"testpool/subvol-101-disk-0", "", apierr.ForbiddenPool},
		"backup area":  {"testpool/backup/ios", "", apierr.ForbiddenPool},
		"parent of a guest": {"testpool/a", "testpool/a\tfilesystem\t/testpool/a\tyes\n" +
			"testpool/a/subvol-102-disk-0\tfilesystem\t/testpool/a/subvol-102-disk-0\tyes\n", apierr.ForbiddenPool},
		"unmounted child": {"testpool/a", "testpool/a\tfilesystem\t/testpool/a\tyes\n" +
			"testpool/a/b\tfilesystem\t/testpool/a/b\tno\n", apierr.Busy},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h, fake, mem := writeHarness(t, nil)
			if c.listing != "" {
				onServable(fake, c.listing, c.dataset)
			}
			h.Fail("nfs.exports.apply", `{"exports":[{"dataset":`+optest.JSONString(c.dataset)+
				`,"squash":"none","clients":[{"client":"10.0.0.5","access":"rw"}]}]}`, c.code)
			if len(mem.Files) != 0 {
				t.Errorf("files written: %v", mem.Files)
			}
			for _, call := range fake.Calls() {
				if call.Name != "zfs" || len(call.Args) == 0 || call.Args[0] != "list" {
					t.Errorf("command started: %s %v", call.Name, call.Args)
				}
			}
		})
	}
}
