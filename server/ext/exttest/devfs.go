// SPDX-License-Identifier: AGPL-3.0-only

package exttest

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/81ondoz/ananas/agent/agenttest"
)

// devFS is a tiny in-memory file system for TestDevServer, so the Files app can be tried and tested end to end:
// one tree per dataset, uploads, the recycle bin per account, and jobs (copy, archive, extract) that finish at
// once. It checks no permission: that is the host's job and is tested on the real host (deploy/accept-files.sh).
type devFS struct {
	mu      sync.Mutex
	files   map[string]*devFile // "dataset\x00path"
	staged  map[string][]byte   // upload id -> bytes so far
	seen    int                 // bytes of fs.write already taken from the agent's record
	jobSeq  int
	jobKind map[string][2]string // job id -> kind, dataset
}

type devFile struct {
	dir   bool
	data  []byte
	mtime time.Time
}

type fsParams struct {
	Account, Dataset, Path, Src, Dst, Query, UploadID string
	Paths                                             []string
	Offset                                            int
	Final, Overwrite, Permanent                       bool
}

func (p *fsParams) UnmarshalJSON(b []byte) error {
	type raw fsParams
	var r struct {
		raw
		UploadID string `json:"upload_id"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	*p = fsParams(r.raw)
	p.UploadID = r.UploadID
	return nil
}

func key(dataset, path string) string { return dataset + "\x00" + path }

func parentPath(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i]
	}
	return ""
}

func (f *devFS) entry(name, path string, n *devFile) map[string]any {
	e := map[string]any{"name": name, "type": "file", "size": len(n.data), "mtime": n.mtime.UTC().Format(time.RFC3339), "mode": "0660"}
	if n.dir {
		e["type"], e["size"], e["mode"] = "dir", 0, "0770"
	}
	if path != "" {
		e["path"] = path
	}
	return e
}

func notFound() error { return agenttest.Fail("not_found", "no such file or folder") }

// get returns the node at path; "" is the root, always a folder.
func (f *devFS) get(ds, path string) *devFile {
	if path == "" {
		return &devFile{dir: true}
	}
	return f.files[key(ds, path)]
}

// put creates the parents of path as folders, then the node.
func (f *devFS) put(ds, path string, n *devFile) {
	for p := parentPath(path); p != ""; p = parentPath(p) {
		if f.files[key(ds, p)] == nil {
			f.files[key(ds, p)] = &devFile{dir: true, mtime: time.Now()}
		}
	}
	f.files[key(ds, path)] = n
}

// tree is path and everything under it, as paths relative to the dataset root.
func (f *devFS) tree(ds, path string) []string {
	var out []string
	for k := range f.files {
		d, p, _ := strings.Cut(k, "\x00")
		if d == ds && (p == path || strings.HasPrefix(p, path+"/")) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// relocate moves (or copies) path and its tree to dst.
func (f *devFS) relocate(ds, src, dst string, keep, overwrite bool) error {
	if f.get(ds, src) == nil || src == "" {
		return notFound()
	}
	if f.files[key(ds, dst)] != nil {
		if !overwrite {
			return agenttest.Fail("already_exists", "the target exists")
		}
		for _, p := range f.tree(ds, dst) {
			delete(f.files, key(ds, p))
		}
	}
	for _, p := range f.tree(ds, src) {
		n := *f.files[key(ds, p)]
		f.put(ds, dst+strings.TrimPrefix(p, src), &n)
		if !keep {
			delete(f.files, key(ds, p))
		}
	}
	return nil
}

func (f *devFS) job(kind, ds string) map[string]any {
	f.jobSeq++
	id := fmt.Sprintf("%024x", 0xf6c0000+f.jobSeq)
	f.jobKind[id] = [2]string{kind, ds}
	return map[string]any{"job_id": id, "state": "running"}
}

// devJobs holds the jobs.status answers of other simulators (none in this copy).
var devJobs sync.Map

func InstallDevFS(a *agenttest.Agent) {
	f := &devFS{files: map[string]*devFile{}, staged: map[string][]byte{}, jobKind: map[string][2]string{}}
	now := time.Now().Add(-48 * time.Hour)
	// Something to look at in every dataset a share may use.
	for _, ds := range []string{"tank/nas", "tank/backups"} {
		f.put(ds, "Documents/notes.txt", &devFile{data: []byte("Shopping list\n- bread\n- milk\n"), mtime: now})
		f.put(ds, "Documents/page.html", &devFile{data: []byte("<script>alert(1)</script>"), mtime: now})
		f.put(ds, "Photos", &devFile{dir: true, mtime: now})
		f.put(ds, ".zfs/snapshot/daily-1/Documents/notes.txt", &devFile{data: []byte("An older list\n"), mtime: now.Add(-24 * time.Hour)})
	}
	handle := func(op string, fn func(p fsParams) (any, error)) {
		a.SetHandler(op, func(raw json.RawMessage) (any, error) {
			var p fsParams
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			return fn(p)
		})
	}
	handle("fs.list", func(p fsParams) (any, error) {
		n := f.get(p.Dataset, p.Path)
		if n == nil || !n.dir {
			return nil, notFound()
		}
		entries := []map[string]any{}
		for k, c := range f.files {
			d, path, _ := strings.Cut(k, "\x00")
			if d == p.Dataset && parentPath(path) == p.Path {
				entries = append(entries, f.entry(path[strings.LastIndex(path, "/")+1:], "", c))
			}
		}
		return map[string]any{"path": p.Path, "entries": entries, "truncated": false}, nil
	})
	handle("fs.stat", func(p fsParams) (any, error) {
		n := f.get(p.Dataset, p.Path)
		if n == nil {
			return nil, notFound()
		}
		return f.entry(p.Path[strings.LastIndex(p.Path, "/")+1:], p.Path, n), nil
	})
	handle("fs.search", func(p fsParams) (any, error) {
		entries := []map[string]any{}
		for _, path := range f.tree(p.Dataset, p.Path) {
			name := path[strings.LastIndex(path, "/")+1:]
			if path != p.Path && !strings.HasPrefix(path, ".") && strings.Contains(strings.ToLower(name), strings.ToLower(p.Query)) {
				entries = append(entries, f.entry(name, path, f.files[key(p.Dataset, path)]))
			}
		}
		return map[string]any{"entries": entries, "truncated": false}, nil
	})
	handle("fs.mkdir", func(p fsParams) (any, error) {
		if f.get(p.Dataset, p.Path) != nil {
			return nil, agenttest.Fail("already_exists", "exists")
		}
		f.put(p.Dataset, p.Path, &devFile{dir: true, mtime: time.Now()})
		return map[string]any{"path": p.Path}, nil
	})
	handle("fs.move", func(p fsParams) (any, error) {
		return map[string]any{"path": p.Dst}, f.relocate(p.Dataset, p.Src, p.Dst, false, p.Overwrite)
	})
	handle("fs.delete", func(p fsParams) (any, error) {
		for _, path := range p.Paths {
			bin := ".recycle/" + p.Account
			if p.Permanent || strings.HasPrefix(path, bin+"/") {
				for _, q := range f.tree(p.Dataset, path) {
					delete(f.files, key(p.Dataset, q))
				}
			} else if err := f.relocate(p.Dataset, path, bin+"/"+path, false, true); err != nil {
				return nil, err
			}
		}
		return map[string]any{"deleted": len(p.Paths), "permanent": p.Permanent}, nil
	})
	handle("fs.recycle.empty", func(p fsParams) (any, error) {
		bin := ".recycle/" + p.Account
		removed := 0
		for _, q := range f.tree(p.Dataset, bin) {
			if q != bin {
				delete(f.files, key(p.Dataset, q))
				removed++
			}
		}
		return map[string]any{"removed": removed}, nil
	})
	handle("fs.upload.status", func(p fsParams) (any, error) {
		return map[string]any{"size": len(f.staged[p.UploadID])}, nil
	})
	handle("fs.write", func(p fsParams) (any, error) {
		all := a.Received("fs.write")
		chunk := all[f.seen:]
		f.seen = len(all)
		if p.Offset != len(f.staged[p.UploadID]) {
			return nil, agenttest.Fail("busy", "offset %d, staged %d", p.Offset, len(f.staged[p.UploadID]))
		}
		data := append(f.staged[p.UploadID], chunk...)
		f.staged[p.UploadID] = data
		if !p.Final {
			return map[string]any{"path": p.Path, "size": len(data), "done": false}, nil
		}
		if n := f.get(p.Dataset, p.Path); n != nil && !p.Overwrite {
			return nil, agenttest.Fail("already_exists", "the target exists")
		}
		delete(f.staged, p.UploadID)
		f.put(p.Dataset, p.Path, &devFile{data: data, mtime: time.Now()})
		return map[string]any{"path": p.Path, "size": len(data), "done": true}, nil
	})
	handle("fs.read", func(p fsParams) (any, error) {
		n := f.get(p.Dataset, p.Path)
		if n == nil || n.dir {
			return nil, notFound()
		}
		a.SetContent(n.data)
		return map[string]any{"name": p.Path[strings.LastIndex(p.Path, "/")+1:], "size": len(n.data), "mtime": n.mtime.UTC().Format(time.RFC3339), "offset": p.Offset, "length": len(n.data) - min(p.Offset, len(n.data))}, nil
	})
	handle("fs.copy", func(p fsParams) (any, error) {
		if err := f.relocate(p.Dataset, p.Src, p.Dst, true, p.Overwrite); err != nil {
			return nil, err
		}
		return f.job("fs.copy", p.Dataset), nil
	})
	handle("fs.archive", func(p fsParams) (any, error) {
		f.put(p.Dataset, p.Dst, &devFile{data: []byte("PK\x05\x06" + strings.Repeat("\x00", 18)), mtime: time.Now()})
		return f.job("fs.archive", p.Dataset), nil
	})
	handle("fs.extract", func(p fsParams) (any, error) {
		f.put(p.Dataset, p.Dst+"/extracted.txt", &devFile{data: []byte("from the archive\n"), mtime: time.Now()})
		return f.job("fs.extract", p.Dataset), nil
	})
	a.SetHandler("jobs.status", func(raw json.RawMessage) (any, error) {
		var p struct{ ID string }
		_ = json.Unmarshal(raw, &p)
		if j, ok := devJobs.Load(p.ID); ok { // a job of the simulated cloud (devcloud_test.go)
			return j, nil
		}
		f.mu.Lock()
		kd := f.jobKind[p.ID]
		f.mu.Unlock()
		return map[string]any{"job": map[string]any{"id": p.ID, "kind": kd[0], "dataset": kd[1], "account": "admin", "state": "succeeded",
			"progress": 100, "message": "Done", "created": time.Now().UTC().Format(time.RFC3339), "lines": 0}, "lines": []any{}}, nil
	})
}
