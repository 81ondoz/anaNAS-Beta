// SPDX-License-Identifier: AGPL-3.0-only

package fs

// This file is the code of the child process: it runs with the credentials of the NAS account and reaches
// files only through an os.Root opened on the share's dataset, so the kernel confines every path.
// It never runs as root (see Exec) and never compares path prefixes.

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/guardstate"
	"github.com/81ondoz/ananas/agent/internal/jobs"
)

// Request is what the agent hands to the child: the operation, the mountpoint of the dataset and the
// parameters already checked against the schema.
type Request struct {
	Op      string          `json:"op"`
	Root    string          `json:"root"`
	Account string          `json:"account"`
	Params  json.RawMessage `json:"params"`
	// Worm are the write-once rules of the dataset (contract 1.13): the child refuses to change what they lock.
	Worm []WormRule `json:"worm,omitempty"`
}

// WormRule is one write-once rule as the child sees it: a folder relative to the root (empty: all of it).
type WormRule struct {
	Folder       string `json:"folder"`
	GraceSeconds int    `json:"grace_seconds"`
}

const (
	// UploadDir is where uploads are staged inside the dataset until complete.
	UploadDir = ".ananas-upload"
	// RecycleDir is the recycle bin, shared with Samba (recycle:repository = .recycle/%U).
	RecycleDir = ".recycle"
	maxEntries = 20000
	maxResults = 500
	maxVisited = 200000
	maxPixels  = 40_000_000
	maxImage   = 64 << 20
	staleAfter = 7 * 24 * time.Hour
)

func bad(format string, args ...any) error { return apierr.New(apierr.InvalidParams, format, args...) }

// clean checks a path relative to the share: "" is the root; no "..", ".", empty components, NUL, or a
// leading "/". Confinement is the kernel's job (os.Root); this only refuses what no client should send.
func clean(p string) (string, error) {
	if p == "" {
		return ".", nil
	}
	if len(p) > 4096 || strings.ContainsRune(p, 0) || strings.HasPrefix(p, "/") {
		return "", bad("invalid path")
	}
	for _, c := range strings.Split(p, "/") {
		if c == "" || c == "." || c == ".." || len(c) > 255 {
			return "", bad("invalid path")
		}
	}
	return p, nil
}

// cleanTarget is clean for a path that is written: not the root, not inside the staging area or .zfs.
func cleanTarget(p string) (string, error) {
	p, err := clean(p)
	if err != nil {
		return "", err
	}
	first, _, _ := strings.Cut(p, "/")
	if p == "." || first == UploadDir || first == ".zfs" {
		return "", bad("this path cannot be written")
	}
	return p, nil
}

// fail turns a file system error into a contract error without echoing host paths.
func fail(err error) error {
	var ae *apierr.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &ae):
		return ae
	case errors.Is(err, iofs.ErrNotExist):
		return apierr.New(apierr.NotFound, "no such file or folder")
	case errors.Is(err, iofs.ErrExist):
		return apierr.New(apierr.AlreadyExists, "the target exists already")
	case errors.Is(err, iofs.ErrPermission):
		return apierr.New(apierr.Forbidden, "permission denied")
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return apierr.New(apierr.NoSpace, "no space left in the dataset")
	case errors.Is(err, syscall.ENOTEMPTY), errors.Is(err, syscall.EISDIR), errors.Is(err, syscall.ENOTDIR),
		errors.Is(err, syscall.EXDEV), errors.Is(err, syscall.EINVAL):
		return apierr.New(apierr.Busy, "the operation is not possible here")
	}
	// os.Root reports a path that leaves the root (a link out of the share) with its own error text.
	if strings.Contains(err.Error(), "escapes from parent") || strings.Contains(err.Error(), "path escapes") {
		return apierr.New(apierr.Forbidden, "the path leads out of the share")
	}
	return apierr.New(apierr.Internal, "file operation failed")
}

// Entry describes one file or folder.
type Entry struct {
	Name  string    `json:"name"`
	Path  string    `json:"path,omitempty"`
	Type  string    `json:"type"` // file, dir, symlink, other
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
	Mode  string    `json:"mode"`
}

func entry(name string, fi iofs.FileInfo) Entry {
	t := "other"
	switch {
	case fi.Mode().IsRegular():
		t = "file"
	case fi.IsDir():
		t = "dir"
	case fi.Mode()&iofs.ModeSymlink != 0:
		t = "symlink"
	}
	return Entry{Name: name, Type: t, Size: fi.Size(), MTime: fi.ModTime().UTC(), Mode: fmt.Sprintf("%04o", fi.Mode().Perm())}
}

type params struct {
	Path      string   `json:"path"`
	Paths     []string `json:"paths"`
	Snapshot  string   `json:"snapshot"`
	Src       string   `json:"src"`
	Dst       string   `json:"dst"`
	Query     string   `json:"query"`
	Overwrite bool     `json:"overwrite"`
	Permanent bool     `json:"permanent"`
	UploadID  string   `json:"upload_id"`
	Offset    int64    `json:"offset"`
	Length    int64    `json:"length"`
	Final     bool     `json:"final"`
	Size      int      `json:"size"`
}

// Exec runs one file operation of the child. open is called once by the operations that reply with bytes;
// rep is set when the operation runs as a job.
func Exec(ctx context.Context, req Request, in io.Reader, open func(meta any) (io.Writer, error), rep *jobs.Reporter) (any, error) {
	if os.Geteuid() == 0 {
		return nil, apierr.New(apierr.Internal, "file operations never run as root")
	}
	var p params
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, bad("invalid parameters")
	}
	root, err := os.OpenRoot(req.Root)
	if err != nil {
		return nil, fail(err)
	}
	defer root.Close()
	x := &child{ctx: ctx, root: root, account: req.Account, rep: rep, worm: req.Worm}
	res, err := x.run(req.Op, p, in, open)
	return res, fail(err)
}

type child struct {
	ctx     context.Context
	root    *os.Root
	account string
	rep     *jobs.Reporter
	// worm are the write-once rules of the dataset; clock is nil outside the tests.
	worm  []WormRule
	clock func() time.Time
}

func (x *child) run(op string, p params, in io.Reader, open func(any) (io.Writer, error)) (any, error) {
	switch op {
	case "fs.list":
		return x.list(p)
	case "fs.stat":
		path, err := clean(p.Path)
		if err != nil {
			return nil, err
		}
		fi, err := x.root.Lstat(path)
		if err != nil {
			return nil, err
		}
		e := entry(fi.Name(), fi)
		e.Path = p.Path
		return e, nil
	case "fs.search":
		return x.search(p)
	case "fs.mkdir":
		path, err := cleanTarget(p.Path)
		if err != nil {
			return nil, err
		}
		return map[string]string{"path": p.Path}, x.root.Mkdir(path, 0o770)
	case "fs.move":
		return x.move(p)
	case "fs.delete":
		return x.delete(p)
	case "fs.recycle.empty":
		return x.empty()
	case "fs.read":
		return nil, x.read(p, open)
	case "fs.thumbnail":
		return nil, x.thumbnail(p, open)
	case "fs.write":
		return x.write(p, in)
	case "fs.upload.status":
		fi, err := x.root.Lstat(x.staging(p.UploadID))
		if errors.Is(err, iofs.ErrNotExist) {
			return map[string]int64{"size": 0}, nil
		}
		if err != nil {
			return nil, err
		}
		return map[string]int64{"size": fi.Size()}, nil
	case "fs.copy":
		return x.copy(p)
	case "fs.archive":
		return x.archive(p)
	case "fs.extract":
		return x.extract(p)
	case "fs.restore":
		return x.restore(p)
	}
	return nil, apierr.New(apierr.UnknownOp, "unknown operation")
}

func (x *child) list(p params) (any, error) {
	path, err := clean(p.Path)
	if err != nil {
		return nil, err
	}
	f, err := x.root.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	des, err := f.ReadDir(maxEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	truncated := len(des) > maxEntries
	if truncated {
		des = des[:maxEntries]
	}
	out := make([]Entry, 0, len(des))
	for _, de := range des {
		if guardstate.IsCanary(de.Name()) {
			continue // the canaries are for SMB clients; the Files app hides them so nobody deletes one by mistake
		}
		if fi, err := de.Info(); err == nil {
			out = append(out, entry(de.Name(), fi))
		}
	}
	return map[string]any{"path": p.Path, "entries": out, "truncated": truncated}, nil
}

// search walks the folder for names containing the query (case-insensitive); links are not followed.
func (x *child) search(p params) (any, error) {
	start, err := clean(p.Path)
	if err != nil {
		return nil, err
	}
	q := strings.ToLower(p.Query)
	out, visited, truncated := []Entry{}, 0, false
	err = iofs.WalkDir(x.root.FS(), start, func(name string, de iofs.DirEntry, err error) error {
		if err != nil {
			return nil // an unreadable folder is skipped, as in a desktop search
		}
		if visited++; visited > maxVisited || len(out) >= maxResults {
			truncated = true
			return iofs.SkipAll
		}
		if de.IsDir() && (de.Name() == UploadDir || de.Name() == ".zfs") {
			return iofs.SkipDir
		}
		if name != start && strings.Contains(strings.ToLower(de.Name()), q) {
			if fi, err := de.Info(); err == nil {
				e := entry(de.Name(), fi)
				e.Path = name
				out = append(out, e)
			}
		}
		return x.ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"entries": out, "truncated": truncated}, nil
}

func (x *child) exists(path string) bool {
	_, err := x.root.Lstat(path)
	return err == nil
}

func (x *child) move(p params) (any, error) {
	src, err := cleanTarget(p.Src)
	if err != nil {
		return nil, err
	}
	dst, err := cleanTarget(p.Dst)
	if err != nil {
		return nil, err
	}
	// shortcut: exists-then-rename is not atomic (os.Root has no RENAME_NOREPLACE); a race only turns a
	// refusal into an overwrite of the user's own file, never an escape.
	if !p.Overwrite && x.exists(dst) {
		return nil, apierr.New(apierr.AlreadyExists, "the target exists already")
	}
	if err := x.wormCheckRemove(src); err != nil {
		return nil, err
	}
	if err := x.wormCheckRemove(dst); err != nil {
		return nil, err
	}
	return map[string]string{"path": p.Dst}, x.root.Rename(src, dst)
}

func (x *child) bin() string { return RecycleDir + "/" + x.account }

func (x *child) delete(p params) (any, error) {
	if len(p.Paths) == 0 {
		return nil, bad("no paths")
	}
	var paths []string
	for _, raw := range p.Paths {
		path, err := cleanTarget(raw)
		if err != nil {
			return nil, err
		}
		if path == RecycleDir || (!p.Permanent && strings.HasPrefix(path, RecycleDir+"/")) {
			return nil, bad("items in the recycle bin can only be deleted permanently")
		}
		if err := x.wormCheckRemove(path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	deleted := 0
	for _, path := range paths {
		var err error
		if p.Permanent {
			err = x.root.RemoveAll(path)
		} else {
			err = x.recycle(path)
		}
		if err != nil {
			return nil, err
		}
		deleted++
	}
	return map[string]any{"deleted": deleted, "permanent": p.Permanent}, nil
}

// recycle moves path into the account's recycle bin, keeping its folder tree like Samba does.
func (x *child) recycle(path string) error {
	if _, err := x.root.Lstat(path); err != nil {
		return err
	}
	dir, name := path0(path)
	target := x.bin()
	if dir != "" {
		target += "/" + dir
	}
	if err := x.root.MkdirAll(target, 0o770); err != nil {
		return err
	}
	dst := target + "/" + name
	for i := 2; x.exists(dst); i++ {
		dst = fmt.Sprintf("%s/%s (%d)", target, name, i)
	}
	return x.root.Rename(path, dst)
}

func path0(p string) (dir, name string) {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i], p[i+1:]
	}
	return "", p
}

func (x *child) empty() (any, error) {
	f, err := x.root.Open(x.bin())
	if errors.Is(err, iofs.ErrNotExist) {
		return map[string]int{"removed": 0}, nil
	}
	if err != nil {
		return nil, err
	}
	des, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		return nil, err
	}
	for i, de := range des {
		if err := x.root.RemoveAll(x.bin() + "/" + de.Name()); err != nil {
			return map[string]int{"removed": i}, err
		}
	}
	return map[string]int{"removed": len(des)}, nil
}

func (x *child) openFile(p params) (*os.File, iofs.FileInfo, error) {
	path, err := clean(p.Path)
	if err != nil {
		return nil, nil, err
	}
	f, err := x.root.Open(path)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = apierr.New(apierr.InvalidParams, "not a regular file")
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

func (x *child) read(p params, open func(any) (io.Writer, error)) error {
	f, fi, err := x.openFile(p)
	if err != nil {
		return err
	}
	defer f.Close()
	if p.Offset < 0 || p.Offset > fi.Size() || p.Length < 0 {
		return bad("range outside the file")
	}
	n := fi.Size() - p.Offset
	if p.Length > 0 && p.Length < n {
		n = p.Length
	}
	if _, err := f.Seek(p.Offset, io.SeekStart); err != nil {
		return err
	}
	w, err := open(map[string]any{"name": fi.Name(), "size": fi.Size(), "mtime": fi.ModTime().UTC(), "offset": p.Offset, "length": n})
	if err != nil {
		return err
	}
	_, err = io.CopyN(w, f, n)
	return err
}

func (x *child) staging(id string) string { return UploadDir + "/" + x.account + "-" + id }

// write appends one chunk to the staged upload and, on the final chunk, renames it into place.
func (x *child) write(p params, in io.Reader) (any, error) {
	path, err := cleanTarget(p.Path)
	if err != nil {
		return nil, err
	}
	if err := x.root.MkdirAll(UploadDir, 0o770); err != nil {
		return nil, err
	}
	staging := x.staging(p.UploadID)
	f, err := x.root.OpenFile(staging, os.O_WRONLY|os.O_CREATE, 0o660)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && fi.Size() != p.Offset {
		err = apierr.New(apierr.Busy, "the upload is at byte %d, not %d", fi.Size(), p.Offset)
	}
	if err == nil {
		_, err = f.Seek(p.Offset, io.SeekStart)
	}
	var n int64
	if err == nil {
		n, err = io.Copy(f, in)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	size := p.Offset + n
	if !p.Final {
		return map[string]any{"path": p.Path, "size": size, "done": false}, nil
	}
	if !p.Overwrite && x.exists(path) {
		return nil, apierr.New(apierr.AlreadyExists, "the target exists already")
	}
	if err := x.wormCheckRemove(path); err != nil {
		return nil, err
	}
	if err := x.root.Rename(staging, path); err != nil {
		return nil, err
	}
	x.sweep()
	return map[string]any{"path": p.Path, "size": size, "done": true}, nil
}

// sweep removes this account's staged uploads abandoned for a week.
func (x *child) sweep() {
	f, err := x.root.Open(UploadDir)
	if err != nil {
		return
	}
	des, _ := f.ReadDir(-1)
	f.Close()
	for _, de := range des {
		if fi, err := de.Info(); err == nil && x.ownUpload(de.Name()) && time.Since(fi.ModTime()) > staleAfter {
			_ = x.root.Remove(UploadDir + "/" + de.Name())
		}
	}
}

// walk visits path and everything under it without following links, calling fn for folders and files with
// their path relative to path's parent; links and other special files are reported and skipped.
func (x *child) walk(path string, fn func(name string, de iofs.DirEntry) error) error {
	return iofs.WalkDir(x.root.FS(), path, func(name string, de iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := x.ctx.Err(); err != nil {
			return err
		}
		if !de.IsDir() && !de.Type().IsRegular() {
			x.warn("skipped %s: not a regular file or folder", name)
			return nil
		}
		return fn(name, de)
	})
}

func (x *child) warn(format string, args ...any) {
	if x.rep != nil {
		x.rep.Warn(fmt.Sprintf(format, args...))
	}
}

func (x *child) progress(done, total int64, what string) {
	if x.rep != nil && total > 0 {
		x.rep.Progress(int(done*100/total), what)
	}
}

func (x *child) total(paths ...string) int64 {
	var total int64
	for _, p := range paths {
		_ = x.walk(p, func(_ string, de iofs.DirEntry) error {
			if fi, err := de.Info(); err == nil && !de.IsDir() {
				total += fi.Size()
			}
			return nil
		})
	}
	return total
}

func (x *child) copyFile(src, dst string, flag int) (int64, error) {
	in, err := x.root.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	if flag&os.O_TRUNC != 0 {
		if err := x.wormCheckContent(dst); err != nil {
			return 0, err
		}
	}
	out, err := x.root.OpenFile(dst, os.O_WRONLY|os.O_CREATE|flag, 0o660)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return n, err
}

// copy copies a file or a folder tree; the source may be in .zfs/snapshot (a restore).
func (x *child) copy(p params) (any, error) {
	src, err := clean(p.Src)
	if err != nil {
		return nil, err
	}
	dst, err := cleanTarget(p.Dst)
	if err != nil {
		return nil, err
	}
	if src == "." {
		return nil, bad("the share root cannot be copied")
	}
	flag := os.O_EXCL
	if p.Overwrite {
		flag = os.O_TRUNC
	}
	total, done, files := x.total(src), int64(0), 0
	err = x.walk(src, func(name string, de iofs.DirEntry) error {
		target := dst + strings.TrimPrefix(name, src)
		if de.IsDir() {
			if err := x.root.Mkdir(target, 0o770); err != nil && !(errors.Is(err, iofs.ErrExist) && p.Overwrite) {
				return err
			}
			return nil
		}
		n, err := x.copyFile(name, target, flag)
		done += n
		files++
		x.progress(done, total, "Copying "+name)
		return err
	})
	return map[string]any{"path": p.Dst, "files": files, "bytes": done}, err
}

// archive writes the given files and folders into a new zip file.
func (x *child) archive(p params) (any, error) {
	dst, err := cleanTarget(p.Dst)
	if err != nil {
		return nil, err
	}
	var srcs []string
	for _, raw := range p.Paths {
		src, err := clean(raw)
		if err != nil || src == "." {
			return nil, bad("invalid path")
		}
		srcs = append(srcs, src)
	}
	out, err := x.root.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o660)
	if err != nil {
		return nil, err
	}
	zw := zip.NewWriter(out)
	total, done, files := x.total(srcs...), int64(0), 0
	for _, src := range srcs {
		base, _ := path0(src)
		err = x.walk(src, func(name string, de iofs.DirEntry) error {
			rel := strings.TrimPrefix(strings.TrimPrefix(name, base), "/")
			if de.IsDir() {
				_, err := zw.Create(rel + "/")
				return err
			}
			fi, err := de.Info()
			if err != nil {
				return err
			}
			h, err := zip.FileInfoHeader(fi)
			if err != nil {
				return err
			}
			h.Name, h.Method = rel, zip.Deflate
			w, err := zw.CreateHeader(h)
			if err != nil {
				return err
			}
			in, err := x.root.Open(name)
			if err != nil {
				return err
			}
			n, err := io.Copy(w, in)
			in.Close()
			done += n
			files++
			x.progress(done, total, "Compressing "+name)
			return err
		})
		if err != nil {
			break
		}
	}
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = x.root.Remove(dst)
		return nil, err
	}
	return map[string]any{"path": p.Dst, "files": files, "bytes": done}, nil
}

// extract unpacks a zip file into a folder. Entry names are checked like client paths and opened through
// the root, so an entry naming "../x" or an absolute path is refused; links inside the archive are skipped.
func (x *child) extract(p params) (any, error) {
	src, err := clean(p.Path)
	if err != nil {
		return nil, err
	}
	dst, err := cleanTarget(p.Dst)
	if err != nil {
		return nil, err
	}
	f, fi, err := x.openFile(params{Path: src})
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := zip.NewReader(f, fi.Size())
	if err != nil {
		return nil, bad("not a zip file")
	}
	if err := x.root.MkdirAll(dst, 0o770); err != nil {
		return nil, err
	}
	var total, done int64
	for _, zf := range zr.File {
		total += int64(zf.UncompressedSize64)
	}
	files := 0
	for _, zf := range zr.File {
		name := strings.TrimSuffix(zf.Name, "/")
		if _, err := clean(name); err != nil || name == "" {
			x.warn("skipped %q: the name leads out of the folder", zf.Name)
			continue
		}
		target := dst + "/" + name
		mode := zf.Mode()
		switch {
		case mode.IsDir():
			if err := x.root.MkdirAll(target, 0o770); err != nil {
				return nil, err
			}
			continue
		case !mode.IsRegular():
			x.warn("skipped %q: not a regular file", zf.Name)
			continue
		}
		if d, _ := path0(target); d != "" {
			if err := x.root.MkdirAll(d, 0o770); err != nil {
				return nil, err
			}
		}
		rc, err := zf.Open()
		if err != nil {
			return nil, bad("damaged zip file")
		}
		out, err := x.root.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o660)
		if err != nil {
			rc.Close()
			return nil, err
		}
		n, err := io.Copy(out, rc)
		rc.Close()
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, err
		}
		done += n
		files++
		x.progress(done, total, "Extracting "+name)
		if err := x.ctx.Err(); err != nil {
			return nil, err
		}
	}
	return map[string]any{"path": p.Dst, "files": files, "bytes": done}, nil
}

// ownUpload reports whether name is a staged upload of this account: the account, "-" and exactly the 32 hex
// digits of an upload id, so "alice" never matches the uploads of "alice-bob".
func (x *child) ownUpload(name string) bool {
	id, ok := strings.CutPrefix(name, x.account+"-")
	return ok && uploadIDRe.MatchString(id)
}

var uploadIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
