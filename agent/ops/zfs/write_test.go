// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

// writeCase is one successful call: the parameters, the one command it must start and the result.
type writeCase struct {
	op, params string
	argv       string // "zfs ..." command line, argv joined by spaces (no value in these tests holds a space)
	result     string
}

func (c writeCase) run(t *testing.T) {
	t.Helper()
	h, fake := harness(t, "testpool")
	fields := strings.Fields(c.argv)
	fake.On("", fields[0], fields[1:]...)
	out := string(h.Call(c.op, c.params, nil))
	if out != c.result {
		t.Errorf("%s %s: result %s, want %s", c.op, c.params, out, c.result)
	}
	calls := names(fake)
	if len(calls) != 1 || calls[0] != c.argv {
		t.Errorf("%s %s: calls %q, want [%q]", c.op, c.params, calls, c.argv)
	}
}

func TestDatasetCreate(t *testing.T) {
	for _, c := range []writeCase{
		{"zfs.dataset.create", `{"name":"testpool/nas"}`, "zfs create -o setuid=off -o devices=off testpool/nas", `{"dataset":"testpool/nas"}`},
		{"zfs.dataset.create", `{"name":"testpool/nas","properties":{}}`, "zfs create -o setuid=off -o devices=off testpool/nas", `{"dataset":"testpool/nas"}`},
		{"zfs.dataset.create",
			`{"name":"testpool/nas","properties":{"compression":"zstd","recordsize":"1M","atime":"off","quota_bytes":1073741824,"refquota_bytes":0,"reservation_bytes":4096}}`,
			"zfs create -o setuid=off -o devices=off -o compression=zstd -o recordsize=1M -o atime=off -o quota=1073741824 -o refquota=none -o reservation=4096 testpool/nas",
			`{"dataset":"testpool/nas"}`},
		{"zfs.dataset.create", `{"name":"testpool/nas","properties":{"compression":"inherit","atime":"on"}}`,
			"zfs create -o setuid=off -o devices=off -o atime=on testpool/nas", `{"dataset":"testpool/nas"}`},
	} {
		c.run(t)
	}
}

func TestDatasetUpdate(t *testing.T) {
	writeCase{"zfs.dataset.update", `{"name":"testpool/nas","properties":{"compression":"off","quota_bytes":0}}`,
		"zfs set compression=off quota=none testpool/nas", `{"dataset":"testpool/nas"}`}.run(t)

	// inherit: one set for the values, one inherit per key.
	h, fake := harness(t, "testpool")
	fake.On("", "zfs", "set", "atime=on", "testpool/nas")
	fake.On("", "zfs", "inherit", "compression", "testpool/nas")
	fake.On("", "zfs", "inherit", "recordsize", "testpool/nas")
	h.Call("zfs.dataset.update", `{"name":"testpool/nas","properties":{"compression":"inherit","atime":"on","recordsize":"inherit"}}`, nil)
	want := []string{"zfs set atime=on testpool/nas", "zfs inherit compression testpool/nas", "zfs inherit recordsize testpool/nas"}
	if got := names(fake); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("calls %q, want %q", got, want)
	}
}

func TestDatasetUpdateOnlyInherit(t *testing.T) {
	h, fake := harness(t, "testpool")
	fake.On("", "zfs", "inherit", "compression", "testpool/nas")
	h.Call("zfs.dataset.update", `{"name":"testpool/nas","properties":{"compression":"inherit"}}`, nil)
	if got := names(fake); len(got) != 1 || got[0] != "zfs inherit compression testpool/nas" {
		t.Errorf("calls %q", got)
	}
}

func TestDatasetPropertiesRejected(t *testing.T) {
	for _, props := range []string{
		`{}`, `{"compression":"gzip-9"}`, `{"recordsize":"3K"}`, `{"recordsize":"1G"}`, `{"atime":"yes"}`,
		`{"quota_bytes":-1}`, `{"quota_bytes":1.5}`, `{"quota_bytes":"10"}`, `{"mountpoint":"/etc"}`, `{"sharenfs":"on"}`,
		`{"compression":"lz4; id"}`, `{"compression":null}`,
	} {
		h, fake := harness(t, "testpool")
		h.Fail("zfs.dataset.update", `{"name":"testpool/nas","properties":`+props+`}`, apierr.InvalidParams)
		if props != `{}` {
			h.Fail("zfs.dataset.create", `{"name":"testpool/nas","properties":`+props+`}`, apierr.InvalidParams)
		}
		if len(fake.Calls()) != 0 {
			t.Errorf("properties %s started %v", props, fake.Calls())
		}
	}
	h, _ := harness(t, "testpool")
	h.Fail("zfs.dataset.update", `{"name":"testpool/nas"}`, apierr.InvalidParams)
}

func TestDatasetDestroy(t *testing.T) {
	writeCase{"zfs.dataset.destroy", `{"name":"testpool/nas","confirm_name":"testpool/nas"}`,
		"zfs destroy testpool/nas", `{"dataset":"testpool/nas"}`}.run(t)
	writeCase{"zfs.dataset.destroy", `{"name":"testpool/nas","confirm_name":"testpool/nas","recursive":true}`,
		"zfs destroy -r testpool/nas", `{"dataset":"testpool/nas"}`}.run(t)
	writeCase{"zfs.dataset.destroy", `{"name":"testpool/nas","confirm_name":"testpool/nas","recursive":false}`,
		"zfs destroy testpool/nas", `{"dataset":"testpool/nas"}`}.run(t)
}

// Review Focus 4 and 5: a confirmation that is not byte for byte the name, and a pool root, start nothing.
func TestDestructiveConfirmationAndPoolRoot(t *testing.T) {
	cases := []struct{ op, params, msg string }{
		{"zfs.dataset.destroy", `{"name":"testpool/a","confirm_name":"testpool/ab"}`, "confirmation does not match"},
		{"zfs.dataset.destroy", `{"name":"testpool/ab","confirm_name":"testpool/a"}`, "confirmation does not match"},
		{"zfs.dataset.destroy", `{"name":"testpool/a","confirm_name":"Testpool/A"}`, "confirmation does not match"},
		{"zfs.dataset.destroy", `{"name":"testpool/a","confirm_name":"testpool/a "}`, "confirmation does not match"},
		{"zfs.dataset.destroy", `{"name":"testpool/a","confirm_name":" testpool/a"}`, "confirmation does not match"},
		{"zfs.dataset.destroy", `{"name":"testpool/a","confirm_name":"testpool/a\n"}`, "confirmation does not match"},
		{"zfs.dataset.destroy", `{"name":"testpool/a","confirm_name":""}`, "confirmation does not match"},
		{"zfs.dataset.destroy", `{"name":"testpool","confirm_name":"testpool"}`, "a pool root or a NAS root cannot be destroyed"},
		{"zfs.dataset.destroy", `{"name":"testpool","confirm_name":"testpool","recursive":true}`, "a pool root or a NAS root cannot be destroyed"},
		{"zfs.snapshot.destroy", `{"snapshot":"testpool/a@s","confirm_name":"testpool/a@S"}`, "confirmation does not match"},
		{"zfs.snapshot.destroy", `{"snapshot":"testpool/a@s","confirm_name":"testpool/a@s "}`, "confirmation does not match"},
		{"zfs.snapshot.destroy", `{"snapshot":"testpool/a@s","confirm_name":"testpool/a@sx"}`, "confirmation does not match"},
		{"zfs.snapshot.destroy", `{"snapshot":"testpool/ab@s","confirm_name":"testpool/a@s"}`, "confirmation does not match"},
		{"zfs.snapshot.rollback", `{"snapshot":"testpool/a@s","confirm_name":"testpool/a@S"}`, "confirmation does not match"},
		{"zfs.snapshot.rollback", `{"snapshot":"testpool/a@s","confirm_name":"testpool/a@s "}`, "confirmation does not match"},
		{"zfs.snapshot.rollback", `{"snapshot":"testpool/ab@s","confirm_name":"testpool/a@s"}`, "confirmation does not match"},
		{"zfs.snapshot.rollback", `{"snapshot":"testpool/a@s","confirm_name":"testpool/a"}`, "confirmation does not match"},
	}
	for _, c := range cases {
		h, fake := harness(t, "testpool")
		aerr := h.Fail(c.op, c.params, apierr.InvalidParams)
		if aerr.Message != c.msg {
			t.Errorf("%s %s: message %q, want %q", c.op, c.params, aerr.Message, c.msg)
		}
		if calls := fake.Calls(); len(calls) != 0 {
			t.Errorf("%s %s: started %v", c.op, c.params, calls)
		}
		if e := h.Audit.Entries(); len(e) != 1 || e[0].OK {
			t.Errorf("%s %s: rejection not audited: %+v", c.op, c.params, e)
		}
	}
	// Missing confirm_name is refused by the schema.
	h, fake := harness(t, "testpool")
	h.Fail("zfs.dataset.destroy", `{"name":"testpool/a"}`, apierr.InvalidParams)
	h.Fail("zfs.snapshot.destroy", `{"snapshot":"testpool/a@s"}`, apierr.InvalidParams)
	h.Fail("zfs.snapshot.rollback", `{"snapshot":"testpool/a@s"}`, apierr.InvalidParams)
	if len(fake.Calls()) != 0 {
		t.Errorf("started %v", fake.Calls())
	}
}

func TestSnapshotCreate(t *testing.T) {
	writeCase{"zfs.snapshot.create", `{"dataset":"testpool/nas","name":"manual-1"}`,
		"zfs snapshot testpool/nas@manual-1", `{"snapshot":"testpool/nas@manual-1"}`}.run(t)
	writeCase{"zfs.snapshot.create", `{"dataset":"testpool/nas","name":"manual-1","recursive":true}`,
		"zfs snapshot -r testpool/nas@manual-1", `{"snapshot":"testpool/nas@manual-1"}`}.run(t)
	writeCase{"zfs.snapshot.create", `{"dataset":"testpool","name":"x"}`,
		"zfs snapshot testpool@x", `{"snapshot":"testpool@x"}`}.run(t)
}

func TestSnapshotDestroy(t *testing.T) {
	writeCase{"zfs.snapshot.destroy", `{"snapshot":"testpool/nas@s1","confirm_name":"testpool/nas@s1"}`,
		"zfs destroy testpool/nas@s1", `{"snapshot":"testpool/nas@s1"}`}.run(t)
	writeCase{"zfs.snapshot.destroy", `{"snapshot":"testpool/nas@s1","confirm_name":"testpool/nas@s1","recursive":true}`,
		"zfs destroy -r testpool/nas@s1", `{"snapshot":"testpool/nas@s1"}`}.run(t)
}

func TestSnapshotRollback(t *testing.T) {
	writeCase{"zfs.snapshot.rollback", `{"snapshot":"testpool/nas@s1","confirm_name":"testpool/nas@s1"}`,
		"zfs rollback testpool/nas@s1", `{"snapshot":"testpool/nas@s1"}`}.run(t)
	writeCase{"zfs.snapshot.rollback", `{"snapshot":"testpool/nas@s1","confirm_name":"testpool/nas@s1","destroy_newer":true}`,
		"zfs rollback -r testpool/nas@s1", `{"snapshot":"testpool/nas@s1"}`}.run(t)
}

func TestSnapshotClone(t *testing.T) {
	writeCase{"zfs.snapshot.clone", `{"snapshot":"testpool/nas@s1","target":"testpool/other/copy"}`,
		"zfs clone -o setuid=off -o devices=off testpool/nas@s1 testpool/other/copy", `{"dataset":"testpool/other/copy"}`}.run(t)
}

func TestCloneRejected(t *testing.T) {
	for _, c := range []struct{ params, code string }{
		{`{"snapshot":"testpool/nas@s1","target":"rpool/copy"}`, apierr.ForbiddenPool},
		{`{"snapshot":"testpool/nas@s1","target":"testpool/nas@s2"}`, apierr.InvalidParams},
		{`{"snapshot":"testpool/nas","target":"testpool/copy"}`, apierr.InvalidParams},
	} {
		// "other" is a second declared pool: the clone must still stay in the pool of the snapshot.
		h, fake := harness(t, "testpool", "other")
		h.Fail("zfs.snapshot.clone", c.params, c.code)
		if len(fake.Calls()) != 0 {
			t.Errorf("%s started %v", c.params, fake.Calls())
		}
	}
	h, fake := harness(t, "testpool", "other")
	h.Fail("zfs.snapshot.clone", `{"snapshot":"testpool/nas@s1","target":"other/copy"}`, apierr.InvalidParams)
	if len(fake.Calls()) != 0 {
		t.Errorf("cross-pool clone started %v", fake.Calls())
	}
}

func TestWriteStderrMapping(t *testing.T) {
	cases := []struct{ stderr, code string }{
		{"cannot create 'testpool/nas': dataset already exists\n", apierr.AlreadyExists},
		{"cannot destroy 'testpool/nas': filesystem has children\nuse '-r' to destroy the following datasets:\n", apierr.Busy},
		{"cannot destroy 'testpool/nas': filesystem has dependent clones\n", apierr.Busy},
		{"cannot rollback to 'testpool/nas@s': more recent snapshots or bookmarks exist\n", apierr.Busy},
		{"cannot rollback to 'testpool/nas@s': clones of previous snapshots exist\n", apierr.Busy},
		{"cannot unmount '/testpool/nas': pool or dataset is busy\n", apierr.Busy},
		{"cannot create 'testpool/nas': out of space\n", apierr.NoSpace},
		{"cannot create 'testpool/nas': permission denied\n", apierr.ExecFailed},
		{"cannot open 'testpool/nas': dataset does not exist\n", apierr.NotFound},
	}
	for _, c := range cases {
		h, fake := harness(t, "testpool")
		fake.OnExit(1, c.stderr, "zfs", "create", "-o", "setuid=off", "-o", "devices=off", "testpool/nas")
		h.Fail("zfs.dataset.create", `{"name":"testpool/nas"}`, c.code)
	}
	h, fake := harness(t, "testpool")
	fake.OnMissing("zfs")
	h.Fail("zfs.dataset.create", `{"name":"testpool/nas"}`, apierr.NotInstalled)
}

func TestUpdateStopsAtFirstFailure(t *testing.T) {
	h, fake := harness(t, "testpool")
	fake.OnExit(1, "cannot set property: out of space\n", "zfs", "set", "quota=10", "testpool/nas")
	h.Fail("zfs.dataset.update", `{"name":"testpool/nas","properties":{"quota_bytes":10,"compression":"inherit"}}`, apierr.NoSpace)
	if got := names(fake); len(got) != 1 {
		t.Errorf("calls after a failed set: %q", got)
	}
}

func TestWriteOpsOutsideDeclaredPools(t *testing.T) {
	for _, c := range []struct{ op, params string }{
		{"zfs.dataset.create", `{"name":"rpool/x"}`},
		{"zfs.dataset.update", `{"name":"rpool/x","properties":{"atime":"on"}}`},
		{"zfs.dataset.destroy", `{"name":"rpool/x","confirm_name":"rpool/x"}`},
		{"zfs.dataset.destroy", `{"name":"testpool2/x","confirm_name":"testpool2/x"}`},
		{"zfs.dataset.destroy", `{"name":"Testpool/x","confirm_name":"Testpool/x"}`},
		{"zfs.snapshot.create", `{"dataset":"rpool/ROOT/pve-1","name":"x"}`},
		{"zfs.snapshot.destroy", `{"snapshot":"rpool/x@s","confirm_name":"rpool/x@s"}`},
		{"zfs.snapshot.rollback", `{"snapshot":"rpool/x@s","confirm_name":"rpool/x@s"}`},
		{"zfs.snapshot.clone", `{"snapshot":"rpool/x@s","target":"testpool/y"}`},
		{"zfs.snapshot.clone", `{"snapshot":"testpool/x@s","target":"rpool/y"}`},
	} {
		h, fake := harness(t, "testpool")
		h.Fail(c.op, c.params, apierr.ForbiddenPool)
		if len(fake.Calls()) != 0 {
			t.Errorf("%s %s: started %v", c.op, c.params, fake.Calls())
		}
	}
}

// datasetParams lists the parameters that take a dataset name, snapshotParamsOf those that take a full snapshot
// name, in the shape {"op": ..., "param": ..., "rest": other required members}.
var datasetParamCases = []struct{ op, param, rest string }{
	{"zfs.dataset.create", "name", ``},
	{"zfs.dataset.update", "name", `,"properties":{"atime":"on"}`},
	{"zfs.dataset.destroy", "name", `,"confirm_name":"testpool/a"`},
	{"zfs.snapshot.create", "dataset", `,"name":"s"`},
	{"zfs.snapshot.clone", "target", `,"snapshot":"testpool/a@s"`},
}

var snapshotParamCases = []struct{ op, param, rest string }{
	{"zfs.snapshot.destroy", "snapshot", `,"confirm_name":"testpool/a@s"`},
	{"zfs.snapshot.rollback", "snapshot", `,"confirm_name":"testpool/a@s"`},
	{"zfs.snapshot.clone", "snapshot", `,"target":"testpool/c"`},
}

func params(param, value, rest string) string {
	return `{"` + param + `":` + optest.JSONString(value) + rest + `}`
}

func requireRejectedWithoutExec(t *testing.T, op, p string, h *optest.Harness, fake *sysexec.Fake) {
	t.Helper()
	h.Fail(op, p, apierr.InvalidParams, apierr.ForbiddenPool)
	if calls := fake.Calls(); len(calls) != 0 {
		t.Errorf("%s %s: started %v", op, p, calls)
	}
	if e := h.Audit.Entries(); len(e) != 1 || e[0].OK || e[0].ErrorCode == "" {
		t.Errorf("%s %s: rejection not audited: %+v", op, p, e)
	}
}

func TestWriteMaliciousNames(t *testing.T) {
	for _, c := range datasetParamCases {
		for _, name := range optest.MaliciousNames {
			h, fake := harness(t, "testpool")
			requireRejectedWithoutExec(t, c.op, params(c.param, name, c.rest), h, fake)
		}
	}
	// A snapshot is not a dataset name.
	for _, c := range datasetParamCases {
		h, fake := harness(t, "testpool")
		requireRejectedWithoutExec(t, c.op, params(c.param, "testpool/a@s", c.rest), h, fake)
	}
}

func TestWriteMaliciousSnapshots(t *testing.T) {
	for _, c := range snapshotParamCases {
		for _, name := range optest.MaliciousSnapshots {
			h, fake := harness(t, "testpool")
			requireRejectedWithoutExec(t, c.op, params(c.param, name, c.rest), h, fake)
		}
	}
	// A hostile snapshot short name given to snapshot.create, and a hostile dataset@name built from it.
	for _, name := range append([]string{"a@b", "-r", "b c", "b;id", "$(id)", "b/c", "..", "x\x00", "x\n", strings.Repeat("x", 101), ""},
		"testpool/a@b") {
		h, fake := harness(t, "testpool")
		requireRejectedWithoutExec(t, "zfs.snapshot.create", `{"dataset":"testpool/a","name":`+optest.JSONString(name)+`}`, h, fake)
	}
}

// TestWriteHandlersValidateWithoutSchema bypasses the registry: the Go validators must hold on their own.
func TestWriteHandlersValidateWithoutSchema(t *testing.T) {
	fake := sysexec.NewFake()
	d := Deps{Sys: sysexec.System{Exec: fake}, Pools: validate.NewPools("testpool")}
	for _, name := range optest.MaliciousNames {
		js := optest.JSONString(name)
		for op, p := range map[string]string{
			"create":  `{"name":` + js + `}`,
			"update":  `{"name":` + js + `,"properties":{"atime":"on"}}`,
			"destroy": `{"name":` + js + `,"confirm_name":` + js + `}`,
			"snap":    `{"dataset":` + js + `,"name":"s"}`,
			"clone":   `{"snapshot":"testpool/a@s","target":` + js + `}`,
		} {
			var err error
			switch op {
			case "create":
				_, err = d.datasetCreate(t.Context(), []byte(p))
			case "update":
				_, err = d.datasetUpdate(t.Context(), []byte(p))
			case "destroy":
				_, err = d.datasetDestroy(t.Context(), []byte(p))
			case "snap":
				_, err = d.snapshotCreate(t.Context(), []byte(p))
			case "clone":
				_, err = d.snapshotClone(t.Context(), []byte(p))
			}
			if err == nil {
				t.Errorf("%s accepted %q", op, name)
			}
		}
	}
	for _, name := range optest.MaliciousSnapshots {
		js := optest.JSONString(name)
		if _, err := d.snapshotChange("destroy")(t.Context(), []byte(`{"snapshot":`+js+`,"confirm_name":`+js+`}`)); err == nil {
			t.Errorf("snapshotDestroy accepted %q", name)
		}
		if _, err := d.snapshotChange("rollback")(t.Context(), []byte(`{"snapshot":`+js+`,"confirm_name":`+js+`}`)); err == nil {
			t.Errorf("snapshotRollback accepted %q", name)
		}
		if _, err := d.snapshotClone(t.Context(), []byte(`{"snapshot":`+js+`,"target":"testpool/c"}`)); err == nil {
			t.Errorf("snapshotClone accepted %q", name)
		}
	}
	for _, p := range []string{`{"name":"testpool/a","properties":{"compression":"x"}}`, `{"name":"testpool/a","properties":{}}`} {
		if _, err := d.datasetUpdate(t.Context(), []byte(p)); err == nil {
			t.Errorf("datasetUpdate accepted %s", p)
		}
	}
	if calls := fake.Calls(); len(calls) != 0 {
		t.Errorf("commands started: %v", calls)
	}
}

// A write command must not die with the request: it runs on a context that outlives a cancelled caller and
// has its own long deadline, while the checks before it keep the caller's context.
func TestWriteCommandsOutliveTheRequest(t *testing.T) {
	cases := []struct {
		op, params, name string
		args             []string
	}{
		{"zfs.snapshot.rollback", `{"snapshot":"testpool/nas@s1","confirm_name":"testpool/nas@s1","destroy_newer":true}`, "zfs", []string{"rollback", "-r", "testpool/nas@s1"}},
		{"zfs.snapshot.destroy", `{"snapshot":"testpool/nas@s1","confirm_name":"testpool/nas@s1","recursive":true}`, "zfs", []string{"destroy", "-r", "testpool/nas@s1"}},
		{"zfs.dataset.destroy", `{"name":"testpool/nas","confirm_name":"testpool/nas","recursive":true}`, "zfs", []string{"destroy", "-r", "testpool/nas"}},
		{"zfs.snapshot.create", `{"dataset":"testpool/nas","name":"s1"}`, "zfs", []string{"snapshot", "testpool/nas@s1"}},
		{"zfs.snapshot.clone", `{"snapshot":"testpool/nas@s1","target":"testpool/c"}`, "zfs", []string{"clone", "-o", "setuid=off", "-o", "devices=off", "testpool/nas@s1", "testpool/c"}},
		{"zfs.dataset.create", `{"name":"testpool/n"}`, "zfs", []string{"create", "-o", "setuid=off", "-o", "devices=off", "testpool/n"}},
		{"zfs.dataset.update", `{"name":"testpool/nas","properties":{"quota_bytes":10,"compression":"inherit"}}`, "zfs", []string{"set", "quota=10", "testpool/nas"}},
	}
	for _, c := range cases {
		h, fake := harness(t, "testpool")
		fake.On("", c.name, c.args...).On("", "zfs", "inherit", "compression", "testpool/nas")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, aerr := h.Reg.Invoke(ctx, c.op, registry.Request{ID: "test-1", User: "tester", Client: "ananas-api", Params: json.RawMessage(c.params)}); aerr != nil {
			t.Errorf("%s: %v", c.op, aerr)
			continue
		}
		for _, call := range fake.Calls() {
			if call.CtxErr != nil {
				t.Errorf("%s: %s started with a dead context: %v", c.op, call, call.CtxErr)
			}
			if time.Until(call.Deadline) < 9*time.Minute {
				t.Errorf("%s: %s deadline %v", c.op, call, call.Deadline)
			}
		}
		if len(fake.Calls()) == 0 {
			t.Errorf("%s: no command run", c.op)
		}
	}
}

// a Proxmox guest volume, or any volume, is never written to, even inside a NAS pool; a recursive
// snapshot skips them and a recursive destroy over them is refused.
func TestGuestVolumesAreOutOfReach(t *testing.T) {
	const tree = "testpool/nas\tfilesystem\ntestpool/nas/docs\tfilesystem\ntestpool/nas/vm-100-disk-0\tvolume\n" +
		"testpool/nas/subvol-101-disk-0\tfilesystem\ntestpool/nas/zvol\tvolume\n"
	for _, c := range []struct{ op, params string }{
		{"zfs.dataset.create", `{"name":"testpool/vm-100-disk-1"}`},
		{"zfs.dataset.create", `{"name":"testpool/subvol-101-disk-0/x"}`},
		{"zfs.dataset.update", `{"name":"testpool/base-102-disk-0","properties":{"atime":"on"}}`},
		{"zfs.dataset.destroy", `{"name":"testpool/vm-100-disk-0","confirm_name":"testpool/vm-100-disk-0"}`},
		{"zfs.dataset.destroy", `{"name":"testpool/nas","confirm_name":"testpool/nas","recursive":true}`},
		{"zfs.dataset.destroy", `{"name":"testpool/nas/zvol","confirm_name":"testpool/nas/zvol"}`},
		{"zfs.snapshot.create", `{"dataset":"testpool/nas/zvol","name":"s1"}`},
		{"zfs.snapshot.create", `{"dataset":"testpool/subvol-101-disk-0","name":"s1"}`},
		{"zfs.snapshot.rollback", `{"snapshot":"testpool/vm-100-disk-0@s1","confirm_name":"testpool/vm-100-disk-0@s1"}`},
		{"zfs.snapshot.destroy", `{"snapshot":"testpool/basevol-1-disk-0@s1","confirm_name":"testpool/basevol-1-disk-0@s1"}`},
		{"zfs.snapshot.clone", `{"snapshot":"testpool/nas@s1","target":"testpool/vm-100-disk-9"}`},
		{"zfs.snapshot.clone", `{"snapshot":"testpool/nas/zvol@s1","target":"testpool/copy"}`},
	} {
		h, fake := harness(t, "testpool")
		fake.On(tree, "zfs", treeArgs("testpool/nas")...)
		fake.On("testpool/nas/zvol\tvolume\n", "zfs", treeArgs("testpool/nas/zvol")...)
		h.Fail(c.op, c.params, apierr.Forbidden)
		if got := names(fake); len(got) != 0 {
			t.Errorf("%s %s started %v", c.op, c.params, got)
		}
	}

	h, fake := harness(t, "testpool")
	fake.On(tree, "zfs", treeArgs("testpool/nas")...)
	fake.On("", "zfs", "snapshot", "testpool/nas@s1", "testpool/nas/docs@s1")
	h.Call("zfs.snapshot.create", `{"dataset":"testpool/nas","name":"s1","recursive":true}`, nil)
	fake.On("testpool/nas\t-\ntestpool/nas/docs\t-\n", "zfs", lockArgs("testpool/nas", "testpool/nas/docs")...)
	fake.On("", "zfs", "destroy", "testpool/nas@s1")
	fake.OnExit(1, "could not find any snapshots to destroy\n", "zfs", "destroy", "testpool/nas/docs@s1")
	h.Call("zfs.snapshot.destroy", `{"snapshot":"testpool/nas@s1","confirm_name":"testpool/nas@s1","recursive":true}`, nil)
	want := "zfs snapshot testpool/nas@s1 testpool/nas/docs@s1|zfs destroy testpool/nas@s1|zfs destroy testpool/nas/docs@s1"
	if got := strings.Join(names(fake), "|"); got != want {
		t.Errorf("calls %s", got)
	}
}

func TestRollbackAndDestroyWaitForJobs(t *testing.T) {
	fake := sysexec.NewFake().
		On("tank/team\tfilesystem\n", "zfs", "list", "-H", "-o", "name,type", "-r", "-t", "filesystem,volume", "tank/team")
	d := Deps{Sys: sysexec.System{Exec: fake}, Pools: validate.NewPools("tank"),
		Writing: func(_ context.Context, ds string) bool { return ds == "tank/team" }}
	h := optest.New(t, Ops(d))
	h.Fail("zfs.snapshot.rollback", `{"snapshot":"tank/team@a","confirm_name":"tank/team@a"}`, apierr.Busy)
	h.Fail("zfs.dataset.destroy", `{"name":"tank/team","confirm_name":"tank/team"}`, apierr.Busy)
	for _, c := range fake.Calls() {
		if len(c.Args) > 0 && (c.Args[0] == "rollback" || c.Args[0] == "destroy") {
			t.Fatalf("ran %v while a job writes", c.Args)
		}
	}
}
