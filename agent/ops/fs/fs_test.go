// SPDX-License-Identifier: AGPL-3.0-only

package fs

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

func writeZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		must(t, err)
		_, _ = w.Write([]byte(body))
	}
	must(t, zw.Close())
	must(t, os.WriteFile(path, buf.Bytes(), 0o644))
}

func result(t *testing.T, res any, err error) map[string]any {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(res)
	var m map[string]any
	_ = json.Unmarshal(data, &m)
	return m
}

func TestListStatMkdirMove(t *testing.T) {
	root, _ := share(t)
	res, _, err := call(root, "fs.list", map[string]any{"path": "docs"}, nil)
	m := result(t, res, err)
	if entries := m["entries"].([]any); len(entries) != 1 || entries[0].(map[string]any)["name"] != "a.txt" {
		t.Fatalf("list: %v", m)
	}
	_, _, err = call(root, "fs.mkdir", map[string]any{"path": "docs/new"}, nil)
	must(t, err)
	if _, _, err := call(root, "fs.mkdir", map[string]any{"path": "docs/new"}, nil); code(err) != apierr.AlreadyExists {
		t.Fatalf("mkdir twice: %v", err)
	}
	must(t, os.WriteFile(filepath.Join(root, "b.txt"), []byte("b"), 0o644))
	if _, _, err := call(root, "fs.move", map[string]any{"src": "b.txt", "dst": "docs/a.txt"}, nil); code(err) != apierr.AlreadyExists {
		t.Fatalf("move over a file: %v", err)
	}
	if _, _, err := call(root, "fs.move", map[string]any{"src": "b.txt", "dst": "docs/a.txt", "overwrite": true}, nil); err != nil {
		t.Fatal(err)
	}
	if data, _ := read(root, "docs/a.txt"); string(data) != "b" {
		t.Fatalf("after overwrite: %q", data)
	}
	res, _, err = call(root, "fs.search", map[string]any{"path": "", "query": "A.T"}, nil)
	if m := result(t, res, err); len(m["entries"].([]any)) != 1 {
		t.Fatalf("search: %v", m)
	}
	if _, _, err := call(root, "fs.read", map[string]any{"path": "docs"}, nil); code(err) != apierr.InvalidParams {
		t.Fatalf("read a folder: %v", err)
	}
	if _, _, err := call(root, "fs.stat", map[string]any{"path": "nothing"}, nil); code(err) != apierr.NotFound {
		t.Fatalf("stat missing: %v", err)
	}
}

func TestReadRange(t *testing.T) {
	root, _ := share(t)
	res, data, err := call(root, "fs.read", map[string]any{"path": "docs/a.txt", "offset": 2, "length": 3}, nil)
	if err != nil || string(data) != "sid" || res != nil {
		t.Fatalf("range: %q %v %v", data, res, err)
	}
	if _, _, err := call(root, "fs.read", map[string]any{"path": "docs/a.txt", "offset": 99}, nil); code(err) != apierr.InvalidParams {
		t.Fatalf("offset past the end: %v", err)
	}
}

func TestUploadResumesAndStagesInsideTheDataset(t *testing.T) {
	root, _ := share(t)
	id := strings.Repeat("ab", 16)
	chunk := func(off int64, body string, final bool) (map[string]any, error) {
		res, _, err := call(root, "fs.write", map[string]any{"path": "docs/big.bin", "upload_id": id, "offset": off, "final": final}, strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		return result(t, res, nil), nil
	}
	if _, err := chunk(0, "hello ", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, UploadDir, "alice-"+id)); err != nil {
		t.Fatalf("not staged inside the dataset: %v", err)
	}
	// The connection dropped: the client asks where to continue.
	res, _, err := call(root, "fs.upload.status", map[string]any{"upload_id": id}, nil)
	if m := result(t, res, err); m["size"].(float64) != 6 {
		t.Fatalf("status: %v", m)
	}
	if _, err := chunk(0, "again", false); code(err) != apierr.Busy {
		t.Fatalf("wrong offset: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "docs", "big.bin")); err == nil {
		t.Fatal("visible before the final chunk")
	}
	m, err := chunk(6, "world", true)
	if err != nil || m["size"].(float64) != 11 || m["done"] != true {
		t.Fatalf("final: %v %v", m, err)
	}
	if data, _ := read(root, "docs/big.bin"); string(data) != "hello world" {
		t.Fatalf("content: %q", data)
	}
	if _, err := chunk(0, "x", true); code(err) != apierr.AlreadyExists {
		t.Fatalf("upload over an existing file: %v", err)
	}
}

func TestRecycleBin(t *testing.T) {
	root, _ := share(t)
	_, _, err := call(root, "fs.delete", map[string]any{"paths": []string{"docs/a.txt"}}, nil)
	must(t, err)
	if _, err := os.Stat(filepath.Join(root, RecycleDir, "alice", "docs", "a.txt")); err != nil {
		t.Fatalf("not in the recycle bin: %v", err)
	}
	must(t, os.WriteFile(filepath.Join(root, "docs", "a.txt"), []byte("2"), 0o644))
	_, _, err = call(root, "fs.delete", map[string]any{"paths": []string{"docs/a.txt"}}, nil)
	must(t, err)
	if _, err := os.Stat(filepath.Join(root, RecycleDir, "alice", "docs", "a.txt (2)")); err != nil {
		t.Fatalf("second copy: %v", err)
	}
	if _, _, err := call(root, "fs.delete", map[string]any{"paths": []string{RecycleDir + "/alice/docs"}}, nil); code(err) != apierr.InvalidParams {
		t.Fatalf("recycle inside the bin: %v", err)
	}
	res, _, err := call(root, "fs.recycle.empty", map[string]any{}, nil)
	if m := result(t, res, err); m["removed"].(float64) != 1 {
		t.Fatalf("empty: %v", m)
	}
	if _, err := os.Stat(filepath.Join(root, RecycleDir, "alice", "docs")); err == nil {
		t.Fatal("bin not emptied")
	}
}

func TestCopyArchiveExtract(t *testing.T) {
	root, _ := share(t)
	must(t, os.MkdirAll(filepath.Join(root, "docs", "sub"), 0o755))
	must(t, os.WriteFile(filepath.Join(root, "docs", "sub", "b.txt"), []byte("bee"), 0o644))
	_, _, err := call(root, "fs.copy", map[string]any{"src": "docs", "dst": "copy"}, nil)
	must(t, err)
	if data, _ := read(root, "copy/sub/b.txt"); string(data) != "bee" {
		t.Fatalf("copy: %q", data)
	}
	if _, _, err := call(root, "fs.copy", map[string]any{"src": "docs", "dst": "copy"}, nil); code(err) != apierr.AlreadyExists {
		t.Fatalf("copy over: %v", err)
	}
	_, _, err = call(root, "fs.archive", map[string]any{"paths": []string{"docs"}, "dst": "docs.zip"}, nil)
	must(t, err)
	_, _, err = call(root, "fs.extract", map[string]any{"path": "docs.zip", "dst": "out"}, nil)
	must(t, err)
	if data, _ := read(root, "out/docs/sub/b.txt"); string(data) != "bee" {
		t.Fatalf("round trip: %q", data)
	}
}

func TestThumbnail(t *testing.T) {
	root, _ := share(t)
	img := image.NewRGBA(image.Rect(0, 0, 400, 200))
	img.Set(10, 10, color.White)
	f, _ := os.Create(filepath.Join(root, "p.png"))
	must(t, png.Encode(f, img))
	f.Close()
	_, data, err := call(root, "fs.thumbnail", map[string]any{"path": "p.png", "size": 100}, nil)
	must(t, err)
	got, format, err := image.Decode(bytes.NewReader(data))
	if err != nil || format != "jpeg" || got.Bounds().Dx() != 100 || got.Bounds().Dy() != 50 {
		t.Fatalf("thumbnail: %v %s %v", got.Bounds(), format, err)
	}
	if _, _, err := call(root, "fs.thumbnail", map[string]any{"path": "docs/a.txt"}, nil); code(err) != apierr.InvalidParams {
		t.Fatalf("not an image: %v", err)
	}
}

// ---- the agent side: account resolution, mount check, registry ----

var hostFiles = fstest.MapFS{
	"etc/passwd":          {Data: []byte("root:x:0:0::/root:/bin/bash\nalice:x:2001:2000::/:/usr/sbin/nologin\nroot2:x:0:2000::/:/bin/sh\nsys:x:999:999::/:/bin/sh\nbadgid:x:2003:0::/:/bin/sh\ndiskgid:x:2004:6::/:/bin/sh\nteamgid:x:2007:2005::/:/usr/sbin/nologin\n")},
	"etc/group":           {Data: []byte("root:x:0:alice\ndisk:x:6:alice\nananas-users:x:2000:\nteam-rw:x:2005:alice,bob\nother:x:2006:bob\n")},
	"proc/self/mountinfo": {Data: []byte("90 1 0:50 / /tank/team rw - zfs tank/team rw\n")},
}

func TestAccountIsResolvedOnTheHostNeverRoot(t *testing.T) {
	c, err := Account(hostFiles, "alice")
	if err != nil || c.UID != 2001 || c.GID != 2000 || len(c.Groups) != 2 || c.Groups[1] != 2005 {
		t.Fatalf("alice: %+v %v", c, err)
	}
	for _, name := range append([]string{"root", "root2", "sys", "badgid", "diskgid", "nobody", "0"}, optest.MaliciousNames...) {
		if _, err := Account(hostFiles, name); err == nil {
			t.Errorf("account %q accepted", name)
		}
	}
}

type spawnRecord struct {
	cred Cred
	req  Request
}

func harness(t *testing.T, mounted string) (*optest.Harness, *[]spawnRecord) {
	files := fstest.MapFS{}
	for k, v := range hostFiles {
		files[k] = v
	}
	files["proc/self/mountinfo"] = &fstest.MapFile{Data: []byte(mounted)}
	fake := sysexec.NewFake().
		On("tank/team\tfilesystem\t/tank/team\tyes\n", "zfs", "list", "-H", "-o", "name,type,mountpoint,mounted", "-r", "-t", "filesystem,volume", "tank/team")
	var calls []spawnRecord
	d := Deps{Sys: sysexec.System{Exec: fake, Files: files}, Pools: validate.NewPools("tank"),
		Spawn: func(_ context.Context, c Cred, r Request, _ io.Reader, _ func(any) (io.Writer, error)) (any, error) {
			calls = append(calls, spawnRecord{c, r})
			return map[string]any{"path": "x", "entries": []any{}, "truncated": false}, nil
		}}
	return optest.New(t, Ops(d)), &calls
}

func TestOperationsCheckAccountAndDataset(t *testing.T) {
	h, calls := harness(t, "90 1 0:50 / /tank/team rw - zfs tank/team rw\n")
	h.Call("fs.list", `{"account":"alice","dataset":"tank/team","path":""}`, nil)
	if len(*calls) != 1 || (*calls)[0].cred.UID != 2001 || (*calls)[0].req.Root != "/tank/team" {
		t.Fatalf("spawn: %+v", *calls)
	}
	h.Fail("fs.list", `{"account":"root","dataset":"tank/team","path":""}`, apierr.InvalidParams, apierr.Forbidden)
	h.Fail("fs.list", `{"account":"alice","dataset":"rpool/data","path":""}`, apierr.ForbiddenPool)
	h.Fail("fs.list", `{"account":"alice","dataset":"tank/vm-100-disk-0","path":""}`, apierr.ForbiddenPool)
	h.Fail("fs.list", `{"account":"alice","dataset":"tank/team","path":"","uid":0}`, apierr.InvalidParams)
	for _, bad := range optest.MaliciousNames {
		h.Fail("fs.list", `{"account":"alice","dataset":`+optest.JSONString(bad)+`,"path":""}`, apierr.InvalidParams, apierr.ForbiddenPool)
		h.Fail("fs.list", `{"account":`+optest.JSONString(bad)+`,"dataset":"tank/team","path":""}`, apierr.InvalidParams)
	}
	if len(*calls) != 1 {
		t.Fatalf("a refused request reached the child: %+v", (*calls)[1:])
	}
}

func TestUnmountedDatasetFailsAlone(t *testing.T) {
	h, calls := harness(t, "")
	if e := h.Fail("fs.list", `{"account":"alice","dataset":"tank/team","path":""}`, apierr.Busy); !strings.Contains(e.Message, "not mounted") {
		t.Fatalf("message: %s", e.Message)
	}
	if len(*calls) != 0 {
		t.Fatal("an unmounted dataset reached the child")
	}
}

func TestUploadChunksAreAuditedOncePerFile(t *testing.T) {
	h, _ := harness(t, "90 1 0:50 / /tank/team rw - zfs tank/team rw\n")
	for _, final := range []string{"false", "false", "true"} {
		req := `{"account":"alice","dataset":"tank/team","path":"a","upload_id":"` + strings.Repeat("a", 32) + `","offset":0,"final":` + final + `}`
		_, aerr := h.Reg.InvokeBinary(context.Background(), "fs.write", requestOf(req), strings.NewReader("x"), nil)
		if aerr != nil {
			t.Fatal(aerr)
		}
	}
	if n := len(h.Audit.Entries()); n != 1 {
		t.Fatalf("%d audit lines for one file, want 1", n)
	}
}

func requestOf(params string) registry.Request {
	return registry.Request{ID: "t-1", User: "tester", Client: "ananas-api", Params: json.RawMessage(params)}
}

func TestPrimaryGroupMustBeManaged(t *testing.T) {
	if c, err := Account(hostFiles, "teamgid"); err != nil || c.GID != 2005 {
		t.Fatalf("a primary group in the range: %+v %v", c, err)
	}
	if _, err := Account(hostFiles, "diskgid"); err == nil {
		t.Fatal("primary group disk accepted")
	}
}

// Hostile layouts below a share root: a guest volume or zvol anywhere below, a
// child that is not mounted, a pool root.
func TestHostileLayoutsBelowTheShareAreRefused(t *testing.T) {
	list := []string{"zfs", "list", "-H", "-o", "name,type,mountpoint,mounted", "-r", "-t", "filesystem,volume"}
	cases := []struct {
		dataset, out, code string
	}{
		{"tank/team", "tank/team\tfilesystem\t/tank/team\tyes\ntank/team/subvol-101-disk-0\tfilesystem\t/tank/team/subvol-101-disk-0\tyes\n", apierr.ForbiddenPool},
		{"tank/team", "tank/team\tfilesystem\t/tank/team\tyes\ntank/team/data\tvolume\t-\t-\n", apierr.ForbiddenPool},
		{"tank/team", "tank/team\tfilesystem\t/tank/team\tyes\ntank/team/child\tfilesystem\t/tank/team/child\tno\n", apierr.Busy},
		{"tank/team", "tank/team\tfilesystem\t/tank/te am\tyes\n", apierr.InvalidParams},
		{"tank", "tank\tfilesystem\t/tank\tyes\n", apierr.ForbiddenPool},
	}
	for _, c := range cases {
		files := fstest.MapFS{}
		for k, v := range hostFiles {
			files[k] = v
		}
		files["proc/self/mountinfo"] = &fstest.MapFile{Data: []byte("90 1 0:50 / /" + c.dataset + " rw - zfs " + c.dataset + " rw\n")}
		fake := sysexec.NewFake().On(c.out, list[0], append(list[1:], c.dataset)...)
		spawned := false
		d := Deps{Sys: sysexec.System{Exec: fake, Files: files}, Pools: validate.NewPools("tank"),
			Spawn: func(context.Context, Cred, Request, io.Reader, func(any) (io.Writer, error)) (any, error) {
				spawned = true
				return nil, nil
			}}
		h := optest.New(t, Ops(d))
		h.Fail("fs.list", `{"account":"alice","dataset":"`+c.dataset+`","path":""}`, c.code)
		if spawned {
			t.Fatalf("%q reached the child", c.out)
		}
	}
}

func TestSweepMatchesOnlyTheExactAccount(t *testing.T) {
	x := &child{account: "alice"}
	id := strings.Repeat("0a", 16)
	for name, want := range map[string]bool{"alice-" + id: true, "alice-bob-" + id: false, "alice-" + id + "x": false, "alice-": false, "bob-" + id: false} {
		if x.ownUpload(name) != want {
			t.Errorf("%q: got %v", name, !want)
		}
	}
}
