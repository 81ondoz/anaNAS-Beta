// SPDX-License-Identifier: AGPL-3.0-only

// Package fs implements the Files operations. The agent resolves the NAS account
// from its name (never a number from the caller, never root), checks that the dataset is a mounted NAS
// dataset with nothing unmounted or a guest volume below it, and runs the work in a child process with the credentials of the account, which reaches files
// only through an os.Root opened on the dataset (exec.go). Copies, archives and extractions are jobs.
package fs

import (
	"context"
	"encoding/json"
	"io"
	iofs "io/fs"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/directory"
	"github.com/81ondoz/ananas/agent/internal/guardstate"
	"github.com/81ondoz/ananas/agent/internal/jobs"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
	"github.com/81ondoz/ananas/agent/ops/zfs"
)

// EnvRequest carries the base64 JSON Request to "ananas-agent fs-child".
const EnvRequest = "ANANAS_FS"

// Cred are the credentials of a NAS account.
type Cred struct {
	UID, GID int
	Groups   []int
}

// Spawner runs Exec in a child process with cred (see SpawnChild); tests run it in-process.
type Spawner func(ctx context.Context, cred Cred, req Request, in io.Reader, open func(any) (io.Writer, error)) (any, error)

// Deps are what the operations need.
type Deps struct {
	Sys   sysexec.System
	Pools *validate.Pools
	Jobs  *jobs.Manager
	Spawn Spawner
}

// Account resolves a NAS account from the host account database: its UID must be in the anaNAS range, its
// primary group is never 0, and only its groups in the anaNAS range are kept (a host group such as "disk"
// added by hand never reaches the child).
func Account(files iofs.FS, name string) (Cred, error) {
	if err := validate.Managed(files, "etc/passwd", name); err != nil {
		return Cred{}, err
	}
	var c Cred
	passwd, _ := iofs.ReadFile(files, "etc/passwd")
	for _, line := range strings.Split(string(passwd), "\n") {
		if f := strings.Split(line, ":"); len(f) >= 4 && f[0] == name {
			c.UID, _ = strconv.Atoi(f[2])
			c.GID, _ = strconv.Atoi(f[3])
			break
		}
	}
	if c.UID < validate.MinAccountID || c.UID > validate.MaxAccountID || c.GID <= 0 {
		return Cred{}, apierr.New(apierr.Forbidden, "the account is not managed by anaNAS")
	}
	group, err := iofs.ReadFile(files, "etc/group")
	if err != nil {
		return Cred{}, apierr.New(apierr.Internal, "cannot read the group database")
	}
	// The primary group is ananas-users or a group in the anaNAS range, never a host group such as "disk".
	if c.GID < validate.MinAccountID || c.GID > validate.MaxAccountID {
		if id, ok := validate.AccountID(files, "etc/group", validate.NASGroup); !ok || id != c.GID {
			return Cred{}, apierr.New(apierr.Forbidden, "the primary group of the account is not managed by anaNAS")
		}
	}
	c.Groups = []int{c.GID}
	for _, line := range strings.Split(string(group), "\n") {
		f := strings.Split(line, ":")
		if len(f) < 4 {
			continue
		}
		gid, err := strconv.Atoi(f[2])
		if err != nil || gid < validate.MinAccountID || gid > validate.MaxAccountID || gid == c.GID {
			continue
		}
		for _, m := range strings.Split(f[3], ",") {
			if m == name {
				c.Groups = append(c.Groups, gid)
				break
			}
		}
	}
	return c, nil
}

// account resolves a NAS account, or a directory account ("WORKGROUP\name") of a domain member through the
// module that provides the directory: its IDs only in the reserved range, its groups only those in that range
// (agent/internal/directory). The child still refuses to run as root.
func (d Deps) account(ctx context.Context, name string) (Cred, error) {
	if directory.IsName(name) {
		a, err := directory.User(ctx, d.Sys.Files, name)
		if err != nil {
			return Cred{}, err
		}
		return Cred{UID: a.UID, GID: a.GID, Groups: a.Groups}, nil
	}
	return Account(d.Sys.Files, name)
}

// mountpoint checks that dataset is a NAS file system, not a guest volume, mounted (the kernel says so, not only
// zfs) and servable (zfs.Servable); only that dataset fails when it is not.
func (d Deps) mountpoint(ctx context.Context, dataset string) (string, error) {
	if err := d.Pools.CheckDataset(dataset); err != nil {
		return "", err
	}
	if validate.GuestVolume(dataset) {
		return "", apierr.New(apierr.ForbiddenPool, "Proxmox guest volumes are not NAS datasets")
	}
	info, err := sysexec.ReadFile(d.Sys.Files, "proc/self/mountinfo", 8<<20)
	if err != nil {
		return "", apierr.New(apierr.Internal, "cannot read the mount table")
	}
	if !zfs.Mounted(info, dataset) {
		return "", apierr.New(apierr.Busy, "the dataset %s is not mounted", dataset)
	}
	return zfs.Servable(ctx, d.Sys, d.Pools, dataset)
}

type target struct {
	Account string `json:"account"`
	Dataset string `json:"dataset"`
}

func (d Deps) prepare(ctx context.Context, op string, raw json.RawMessage) (Cred, Request, target, error) {
	var t target
	if err := json.Unmarshal(raw, &t); err != nil {
		return Cred{}, Request{}, t, apierr.New(apierr.InvalidParams, "invalid parameters")
	}
	cred, err := d.account(ctx, t.Account)
	if err != nil {
		return Cred{}, Request{}, t, err
	}
	// A NAS account blocked by the ransomware guard reaches no file through the Files app either.
	if err := guardstate.CheckAccount(d.Sys.Files, t.Account); err != nil {
		return Cred{}, Request{}, t, err
	}
	root, err := d.mountpoint(ctx, t.Dataset)
	if err != nil {
		return Cred{}, Request{}, t, err
	}
	worm, err := guardstate.WormFor(d.Sys.Files, t.Dataset)
	if err != nil {
		return Cred{}, Request{}, t, err
	}
	req := Request{Op: op, Root: root, Account: t.Account, Params: raw}
	for _, w := range worm {
		req.Worm = append(req.Worm, WormRule{Folder: w.Folder, GraceSeconds: w.GraceSeconds})
	}
	return cred, req, t, nil
}

func (d Deps) binary(op string) registry.BinaryHandler {
	return func(ctx context.Context, raw json.RawMessage, body io.Reader, open func(any) (io.Writer, error)) (any, error) {
		cred, req, _, err := d.prepare(ctx, op, raw)
		if err != nil {
			return nil, err
		}
		return d.Spawn(ctx, cred, req, body, open)
	}
}

func (d Deps) handler(op string) registry.Handler {
	b := d.binary(op)
	return func(ctx context.Context, raw json.RawMessage) (any, error) { return b(ctx, raw, nil, nil) }
}

// job starts op as a job with the credentials of the account; one job at a time per dataset.
func (d Deps) job(op string) registry.Handler {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		cred, req, t, err := d.prepare(ctx, op, raw)
		if err != nil {
			return nil, err
		}
		sum, err := d.Jobs.Start(ctx, jobs.Spec{Kind: op, Dataset: t.Dataset, Account: t.Account,
			UID: cred.UID, GID: cred.GID, Groups: cred.Groups, Root: req.Root, Params: raw, Worm: wormJSON(req.Worm)})
		if err != nil {
			return nil, err
		}
		return map[string]string{"job_id": sum.ID, "state": sum.State}, nil
	}
}

// Ops returns the fs operations. None takes the family lock: they run as the user and the kernel orders them.
func Ops(d Deps) []registry.Op {
	var ops []registry.Op
	for _, name := range []string{"fs.list", "fs.stat", "fs.search", "fs.mkdir", "fs.move", "fs.delete", "fs.recycle.empty", "fs.upload.status"} {
		ops = append(ops, registry.Op{Name: name, Handler: d.handler(name), NoLock: true})
	}
	for _, name := range []string{"fs.copy", "fs.archive", "fs.extract", "fs.restore"} {
		ops = append(ops, registry.Op{Name: name, Handler: d.job(name), NoLock: true})
	}
	return append(ops,
		registry.Op{Name: "fs.read", Binary: d.binary("fs.read"), NoLock: true},
		registry.Op{Name: "fs.thumbnail", Binary: inTurn(d.binary("fs.thumbnail"), make(chan struct{}, MaxThumbnails)), NoLock: true},
		registry.Op{Name: "fs.write", Binary: d.binary("fs.write"), NoLock: true, AuditIf: func(raw json.RawMessage, _ any) bool {
			var p struct {
				Final bool `json:"final"`
			}
			_ = json.Unmarshal(raw, &p)
			return p.Final
		}},
	)
}

// RunJob is the body of "ananas-agent fs-job": it runs the job described in the environment and writes its
// log lines to w. systemd has already applied the credentials of the account.
func RunJob(ctx context.Context, env string, w io.Writer) error {
	spec, err := jobs.DecodeSpec(env)
	if err != nil {
		return err
	}
	rep := &jobs.Reporter{W: w, Now: time.Now}
	req := Request{Op: spec.Kind, Root: spec.Root, Account: spec.Account, Params: spec.Params}
	if len(spec.Worm) > 0 {
		if err := json.Unmarshal(spec.Worm, &req.Worm); err != nil {
			return err
		}
	}
	res, err := Exec(ctx, req, nil, nil, rep)
	rep.End(res, err)
	return err
}

func wormJSON(w []WormRule) json.RawMessage {
	if len(w) == 0 {
		return nil
	}
	data, _ := json.Marshal(w)
	return data
}
