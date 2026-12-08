// SPDX-License-Identifier: AGPL-3.0-only

package cloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/jobs"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

// The configuration backup: the backend encrypts its database and secret key with the
// user's passphrase and hands the file to the agent, which keeps the newest copies on the host and on every
// mounted NAS pool, and uploads one to the cloud accounts marked as recovery destinations. The agent never
// sees the passphrase and cannot read the content.

var backupNameRe = regexp.MustCompile(`^ananas-config-[0-9]{8}T[0-9]{6}Z\.anb$`)

const (
	backupKeep = 14
	// PoolDir is the folder on the root of each NAS pool that holds the copies (a pool root is never a share).
	PoolDir = ".ananas-config"
	// RecoveryFolder is the cloud folder of the recovery package.
	RecoveryFolder = "anaNAS-recovery"
)

// BackupOps returns sys.backup.put, sys.backup.list and sys.backup.get.
func BackupOps(d Deps) []registry.Op {
	return []registry.Op{
		{Name: "sys.backup.put", Binary: d.backupPut},
		{Name: "sys.backup.list", Handler: d.backupList},
		{Name: "sys.backup.get", Binary: d.backupGet, NoLock: true},
	}
}

// places are the folders that hold the copies: the host one first, then one per mounted NAS pool.
func (d Deps) places(ctx context.Context) []string {
	out := []string{d.Backup}
	info, _ := sysexec.ReadFile(d.Sys.Files, "proc/self/mountinfo", 8<<20)
	for _, pool := range d.Pools.Roots() { // a whole pool, or a dataset root such as rpool/nas
		res, err := d.Sys.Exec.Run(ctx, "zfs", "list", "-H", "-o", "mountpoint,mounted", pool)
		f := strings.Split(strings.TrimSpace(string(res.Stdout)), "\t")
		if err == nil && len(f) == 2 && f[1] == "yes" && strings.HasPrefix(f[0], "/") && mountedPool(info, pool) {
			out = append(out, filepath.Join(f[0], PoolDir))
		}
	}
	return out
}

func mountedPool(info []byte, pool string) bool {
	for _, line := range strings.Split(string(info), "\n") {
		if _, rest, ok := strings.Cut(line, " - "); ok {
			if f := strings.Fields(rest); len(f) >= 2 && f[0] == "zfs" && f[1] == pool {
				return true
			}
		}
	}
	return false
}

func (d Deps) backupPut(ctx context.Context, raw json.RawMessage, body io.Reader, _ func(any) (io.Writer, error)) (any, error) {
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || !backupNameRe.MatchString(p.Name) {
		return nil, badParams("invalid backup name")
	}
	data, err := io.ReadAll(io.LimitReader(body, 64<<20+1))
	if err != nil || len(data) == 0 || len(data) > 64<<20 {
		return nil, badParams("the backup is empty or larger than 64 MiB")
	}
	svc, svcErr := d.svc()
	written := []string{}
	for i, dir := range d.places(ctx) {
		root, err := openPlace(dir, true)
		if err != nil {
			continue
		}
		name := filepath.Join(dir, p.Name)
		if err := writeIn(root, p.Name, data); err != nil {
			root.Close()
			continue
		}
		if i == 0 && svcErr == nil {
			// The host copy is read by the upload job, which runs as the service user. The host folder is the
			// agent's own (/var/lib/ananas), never reachable from a share.
			_ = root.Chmod(".", 0o750)
			_ = root.Chmod(p.Name, 0o640)
			if d.Chown != nil {
				_ = d.Chown(dir, 0, svc.GID)
				_ = d.Chown(name, 0, svc.GID)
			} else {
				_ = root.Lchown(".", 0, svc.GID)
				_ = root.Lchown(p.Name, 0, svc.GID)
			}
		}
		written = append(written, name)
		prune(root)
		root.Close()
	}
	if len(written) == 0 {
		return nil, apierr.New(apierr.Internal, "the backup could not be written anywhere")
	}
	sum := sha256.Sum256(data)
	return map[string]any{"name": p.Name, "size": len(data), "sha256": hex.EncodeToString(sum[:]), "copies": written}, nil
}

// openPlace opens a folder of copies as an os.Root without following a symbolic link: the folder's parent (the
// agent's own directory, or the root of a mounted NAS pool) is opened as a root, the folder is made inside it
// when asked, and it must then be a real directory that only its owner can write. Through the returned root no
// path can leave the folder (a pool root reachable over NFS or SMB must not let a client turn
// `.ananas-config` into a link to /etc and have the agent read or write host files as root).
func openPlace(dir string, create bool) (*os.Root, error) {
	parent, err := os.OpenRoot(filepath.Dir(dir))
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	base := filepath.Base(dir)
	if create {
		if err := parent.Mkdir(base, 0o700); err != nil && !errors.Is(err, iofs.ErrExist) {
			return nil, err
		}
	}
	fi, err := parent.Lstat(base)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() || fi.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%s is not a private directory (mode %s)", dir, fi.Mode())
	}
	root, err := parent.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	// The folder could have been swapped between the check and the open: check what was opened.
	if again, err := root.Stat("."); err != nil || !os.SameFile(fi, again) {
		root.Close()
		return nil, fmt.Errorf("%s changed while it was opened", dir)
	}
	return root, nil
}

// writeIn writes a new file of the folder: a fresh temporary name (never an existing entry or link) renamed into
// place, so a link left under the final name is replaced, not followed.
func writeIn(root *os.Root, name string, data []byte) error {
	tmp := "." + name + ".tmp-" + randomHex(4)
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = root.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	if err := root.Rename(tmp, name); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	return nil
}

// openIn opens a backup of the folder for reading only when its entry is a regular file and the file opened is
// that entry.
func openIn(root *os.Root, name string) (*os.File, iofs.FileInfo, error) {
	fi, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is not a regular file", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, nil, err
	}
	if got, err := f.Stat(); err != nil || !os.SameFile(fi, got) {
		f.Close()
		return nil, nil, fmt.Errorf("%s changed while it was opened", name)
	}
	return f, fi, nil
}

// prune keeps the newest backupKeep backups of a folder (the names sort by time).
func prune(root *os.Root) {
	names := backupNames(root)
	for i := 0; i < len(names)-backupKeep; i++ {
		_ = root.Remove(names[i])
	}
}

// backupNames lists the backups of a folder: regular files with a backup name, oldest first.
func backupNames(root *os.Root) []string {
	dir, err := root.Open(".")
	if err != nil {
		return nil
	}
	defer dir.Close()
	entries, _ := dir.ReadDir(-1)
	var out []string
	for _, e := range entries {
		if backupNameRe.MatchString(e.Name()) && e.Type().IsRegular() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

type backupEntry struct {
	Name   string    `json:"name"`
	Size   int64     `json:"size"`
	Time   time.Time `json:"time"`
	Copies []string  `json:"copies"`
}

func (d Deps) backupList(ctx context.Context, _ json.RawMessage) (any, error) {
	byName := map[string]*backupEntry{}
	for _, dir := range d.places(ctx) {
		root, err := openPlace(dir, false)
		if err != nil {
			continue
		}
		for _, n := range backupNames(root) {
			fi, err := root.Lstat(n)
			if err != nil || !fi.Mode().IsRegular() {
				continue
			}
			e := byName[n]
			if e == nil {
				t, _ := time.Parse("20060102T150405Z", strings.TrimSuffix(strings.TrimPrefix(n, "ananas-config-"), ".anb"))
				e = &backupEntry{Name: n, Size: fi.Size(), Time: t, Copies: []string{}}
				byName[n] = e
			}
			e.Copies = append(e.Copies, filepath.Join(dir, n))
		}
		root.Close()
	}
	out := []backupEntry{}
	for _, e := range byName {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return map[string]any{"backups": out}, nil
}

func (d Deps) backupGet(ctx context.Context, raw json.RawMessage, _ io.Reader, open func(any) (io.Writer, error)) (any, error) {
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || (!backupNameRe.MatchString(p.Name) && p.Name != "latest") {
		return nil, badParams("invalid backup name")
	}
	for _, dir := range d.places(ctx) {
		root, err := openPlace(dir, false)
		if err != nil {
			continue
		}
		name := p.Name
		if name == "latest" {
			names := backupNames(root)
			if len(names) == 0 {
				root.Close()
				continue
			}
			name = names[len(names)-1]
		}
		f, fi, err := openIn(root, name)
		root.Close()
		if err != nil {
			continue
		}
		defer f.Close()
		w, err := open(map[string]any{"name": name, "size": fi.Size()})
		if err != nil {
			return nil, err
		}
		_, err = io.Copy(w, f)
		return nil, err
	}
	return nil, apierr.New(apierr.NotFound, "no backup %s", p.Name)
}

// backupUpload starts the job that copies one host backup to each recovery account, as the service user.
func (d Deps) backupUpload(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		Name    string   `json:"name"`
		Remotes []string `json:"remotes"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || !backupNameRe.MatchString(p.Name) || len(p.Remotes) == 0 || len(p.Remotes) > 16 {
		return nil, badParams("invalid parameters")
	}
	src := filepath.Join(d.Backup, p.Name)
	if fi, err := os.Lstat(src); err != nil || !fi.Mode().IsRegular() {
		return nil, apierr.New(apierr.NotFound, "no backup %s on the host", p.Name)
	}
	cred, err := d.svc()
	if err != nil {
		return nil, err
	}
	var runs []RunSpec
	var ids []string
	for _, remote := range p.Remotes {
		if err := checkID("remote", remote); err != nil {
			return nil, err
		}
		dir, conf, err := d.runDir(remote, cred, "")
		if err != nil {
			for _, id := range ids {
				d.finishRun(id)
			}
			return nil, err
		}
		ids = append(ids, filepath.Base(dir))
		runs = append(runs, RunSpec{Mode: "upload", Home: dir, Args: []string{"--config", conf, "--cache-dir", dir + "/cache",
			"--use-json-log", "--log-level", "NOTICE", "--stats", "10s", "--stats-one-line", "--stats-log-level", "NOTICE",
			"copyto", src, remote + ":" + RecoveryFolder + "/" + p.Name}})
	}
	params, _ := json.Marshal(runs)
	sum, err := d.Jobs.Start(ctx, jobs.Spec{Kind: "cloud.backup.upload", Dataset: "", Account: ServiceUser,
		UID: cred.UID, GID: cred.GID, Groups: cred.Groups, Root: d.Backup, Params: params})
	if err != nil {
		for _, id := range ids {
			d.finishRun(id)
		}
		return nil, err
	}
	for i, id := range ids {
		m, _ := json.Marshal(runMeta{Remote: p.Remotes[i], Job: sum.ID, Created: d.now().UTC()})
		_ = writeRoot(filepath.Join(d.Var, "runs", id+".json"), m)
	}
	return map[string]any{"job_id": sum.ID, "state": sum.State}, nil
}
