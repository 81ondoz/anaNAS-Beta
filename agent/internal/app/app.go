// SPDX-License-Identifier: AGPL-3.0-only

// Package app wires the agent together: it is the single place that decides which operations exist.
package app

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/audit"
	"github.com/81ondoz/ananas/agent/internal/config"
	"github.com/81ondoz/ananas/agent/internal/jobs"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
	"github.com/81ondoz/ananas/agent/ops/cloud"
	"github.com/81ondoz/ananas/agent/ops/fs"
	"github.com/81ondoz/ananas/agent/ops/guard"
	"github.com/81ondoz/ananas/agent/ops/ios"
	nasnet "github.com/81ondoz/ananas/agent/ops/net"
	"github.com/81ondoz/ananas/agent/ops/nfs"
	"github.com/81ondoz/ananas/agent/ops/smb"
	"github.com/81ondoz/ananas/agent/ops/sys"
	"github.com/81ondoz/ananas/agent/ops/users"
	"github.com/81ondoz/ananas/agent/ops/zfs"
)

// Version is the agent version, set at build time with -ldflags "-X ...app.Version=...".
var Version = "0.0.0-dev"

// discoverManaged adds to pools every pool whose root dataset carries ananas:managed=on, i.e. the pools the
// agent created itself. Any failure (ZFS missing, no pool) is ignored: the configured pools still work.
func discoverManaged(system sysexec.System, pools *validate.Pools) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := system.Exec.Run(ctx, "zfs", "get", "-H", "-o", "name,value", "-d", "0", "-s", "local", "ananas:managed")
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(out.Stdout), "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && value == "on" && validate.PoolName(name) == nil {
			pools.Add(name)
		}
	}
}

// systemSafe drops every root that is the dataset of the running system or holds it (rpool, rpool/ROOT on a host
// with Proxmox installed on ZFS): nas_roots names a dataset beside the system, such as rpool/nas.
func systemSafe(system sysexec.System, roots []string) []string {
	_, rootDS := zfs.SystemRoot(system.Files)
	out := []string{}
	for _, r := range roots {
		if rootDS != "" && (rootDS == r || strings.HasPrefix(rootDS, r+"/")) {
			fmt.Fprintf(os.Stderr, "ananas-agent: %s holds the running system (%s): not used as a NAS root\n", r, rootDS)
			continue
		}
		out = append(out, r)
	}
	return out
}

// seedRecord writes the record of the anaNAS accounts on a host upgraded from an agent that kept none.
// install.sh writes an empty one before the first start, so a new host takes in no hand-made account.
func seedRecord(system sysexec.System) {
	if system.Write == nil {
		return
	}
	validate.RecordMu.Lock()
	defer validate.RecordMu.Unlock()
	if _, exists, err := validate.ReadRecord(system.Files); err != nil || exists {
		return
	}
	rec := validate.Seed(system.Files)
	if err := system.Write.WriteFile(validate.RecordFile, rec.Marshal(), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "ananas-agent: cannot write %s: %v\n", validate.RecordFile, err)
	}
}

// guardWatcher is the guard of the last registry made; serve runs its watcher (RunGuard), the self-test does not.
var guardWatcher *guard.Guard

// RunGuard runs the watcher of the ransomware guard until ctx ends.
func RunGuard(ctx context.Context) {
	if guardWatcher != nil {
		guardWatcher.Run(ctx)
	}
}

// Module is an agent module compiled in by an edition (agent/ext): its operations are registered after
// the core's, with the same registry, validation and audit.
type Module struct {
	Name string
	Ops  func(ModuleDeps) []registry.Op
}

// ModuleDeps are what the core gives a module.
type ModuleDeps struct {
	Sys sysexec.System
	// ReapplySMB renders smb.conf again from the last model, with the member lines of now (a join or a leave).
	ReapplySMB func(ctx context.Context) error
	// OnServe registers a function the agent runs once when it starts serving, before it answers, and never in the
	// self-test: a module's recovery of a change cut half-way.
	OnServe func(func(ctx context.Context))
}

// Modules are the modules of the edition; the Base command adds none.
var Modules []Module

// onServe are the functions the modules of the last registry made registered with ModuleDeps.OnServe.
var onServe []func(context.Context)

// StartModules runs them; serve calls it once, before it answers.
func StartModules(ctx context.Context) {
	for _, f := range onServe {
		f(ctx)
	}
}

// jobRoot, set only by tests, moves the job directories out of /var/lib/ananas (a test VM has the real ones,
// readable only by root).
var jobRoot string

// NewRegistry registers every operation of the agent.
func NewRegistry(cfg *config.Config, system sysexec.System, log audit.Logger) (*registry.Registry, error) {
	pools := validate.NewPools(systemSafe(system, cfg.Roots())...)
	discoverManaged(system, pools)
	seedRecord(system)
	reg := registry.New(log)
	var ops []registry.Op
	ops = append(ops, sys.Ops(sys.Deps{Sys: system, Pools: pools, AgentVersion: Version, AuditLog: cfg.AuditLog})...)
	ops = append(ops, smb.Ops(smb.Deps{Sys: system, Pools: pools})...)
	ops = append(ops, nfs.Ops(nfs.Deps{Sys: system, Pools: pools})...)
	ops = append(ops, users.Ops(users.Deps{Sys: system})...)
	ops = append(ops, nasnet.Ops(nasnet.Deps{Sys: system, AgentDevice: cfg.BindDevice})...)
	// The child of a file operation and a job run this very binary as the NAS account.
	exe, err := os.Executable()
	if err != nil {
		exe = "/opt/ananas/bin/ananas-agent"
	}
	jobManager := jobs.NewManager(system, exe)
	if jobRoot != "" {
		jobManager.Dir, jobManager.LogDir = jobRoot+"/jobs", jobRoot+"/log"
	}
	ops = append(ops, zfs.Ops(zfs.Deps{Sys: system, Pools: pools, Writing: jobManager.Running})...)
	ops = append(ops, fs.Ops(fs.Deps{Sys: system, Pools: pools, Jobs: jobManager, Spawn: fs.SpawnChild(exe)})...)
	ops = append(ops, jobManager.Ops()...)
	cloudDeps := cloud.Production(system, pools, jobManager)
	cloudDeps.AllowLocalWebDAV = cfg.DevAllowLocalWebDAV
	ops = append(ops, cloud.Ops(cloudDeps)...)
	ops = append(ops, cloud.BackupOps(cloudDeps)...)
	ops = append(ops, ios.Ops(ios.Production(system, pools, jobManager))...) // (contract 1.9; the restore 1.10)
	// (contract 1.12): the ransomware guard; its watcher reads the Samba audit and blocks on the host.
	g := guard.New(guard.Deps{Sys: system, Pools: pools, Jobs: jobManager, Audit: log})
	ops = append(ops, g.Ops()...)
	guardWatcher = g
	smbDeps := smb.Deps{Sys: system, Pools: pools}
	onServe = nil
	for _, m := range Modules {
		ops = append(ops, m.Ops(ModuleDeps{Sys: system, ReapplySMB: smbDeps.Reapply,
			OnServe: func(f func(context.Context)) { onServe = append(onServe, f) }})...)
	}
	// Copies refreshed tokens back from the runs that ended; idle when there is no run.
	go cloudDeps.ReapLoop(context.Background())
	if err := reg.Register(ops...); err != nil {
		return nil, err
	}
	return reg, nil
}
