// SPDX-License-Identifier: AGPL-3.0-only

// Package ext is the public facade of the agent for the modules of the paid editions: Go's internal rule
// keeps pro/ and promax/ out of agent/internal, so the types a module needs are aliased here and Main is the one
// body of every edition's ananas-agent. A module brings its operation schemas, the host programs and files it
// needs, and optionally the account directory of agent/internal/directory; it is compiled in, never loaded at run
// time (invariant 2). The Base command calls Main with no module.
package ext

import (
	"fmt"
	"io/fs"
	"log"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/app"
	"github.com/81ondoz/ananas/agent/internal/cli"
	"github.com/81ondoz/ananas/agent/internal/directory"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/ops/smb"
	"github.com/81ondoz/ananas/agent/proto"
)

// Operations and the host door.
type (
	Op         = registry.Op
	Handler    = registry.Handler
	ModuleDeps = app.ModuleDeps
	System     = sysexec.System
	Runner     = sysexec.Runner
	Result     = sysexec.Result
	ExitError  = sysexec.ExitError
	Writer     = sysexec.Writer
	MemWriter  = sysexec.MemWriter
	Fake       = sysexec.Fake
	Call       = sysexec.Call
	Error      = apierr.Error
)

// The account directory (agent/internal/directory).
type (
	Provider         = directory.Provider
	DirectoryAccount = directory.Account
	SMB              = directory.SMB
)

// Error codes of the contract (agent/proto/README.md).
const (
	InvalidParams = apierr.InvalidParams
	Forbidden     = apierr.Forbidden
	NotFound      = apierr.NotFound
	AlreadyExists = apierr.AlreadyExists
	Busy          = apierr.Busy
	NotInstalled  = apierr.NotInstalled
	ExecFailed    = apierr.ExecFailed
	Precondition  = apierr.Precondition
	Internal      = apierr.Internal
)

// The reserved range of directory IDs.
const (
	DirectoryMinID = directory.MinID
	DirectoryMaxID = directory.MaxID
)

var (
	// NewError makes a contract error.
	NewError = apierr.New
	// Run runs an allowed program under the write timeout and turns its failure into a contract error.
	Run = sysexec.Op
	// WithStdin feeds a secret to the standard input of the next command; WithEnv adds variables (PASSWD_FD=0).
	WithStdin = sysexec.WithStdin
	WithEnv   = sysexec.WithEnv
	// WithTimeout raises the bound of the next command above the default 30 s.
	WithTimeout = sysexec.WithTimeout
	// ReadFile reads a file of the System file tree with a size limit.
	ReadFile = sysexec.ReadFile
	// FirstLine is the first line of a command's output, shortened.
	FirstLine = sysexec.FirstLine
	// NewFake is the simulated host runner of the tests.
	NewFake = sysexec.NewFake
	// CheckMemberSMB says whether the renderer of smb.conf accepts the additions of a member.
	CheckMemberSMB = smb.CheckMember
	// IsDirectoryName is the syntax check of "WORKGROUP\name".
	IsDirectoryName = directory.IsName
)

// Module is one agent module of an edition.
type Module struct {
	Name string
	// Schemas holds ops/<operation>.json for every operation the module registers.
	Schemas fs.FS
	// Programs are the host programs it runs (added to the allowlist), Writes the files it replaces (exact paths, or
	// directories ending in "/").
	Programs []string
	Writes   []string
	// Directory, when set, is the account directory of the core hooks (smb.conf of a member, directory principals
	// in share ACLs, the fs child of a directory account). At most one module sets it.
	Directory Provider
	Ops       func(ModuleDeps) []Op
}

// Install adds the modules to the agent. It is for Main and the tests of an edition.
func Install(mods ...Module) error {
	dirs := 0
	for _, m := range mods {
		if m.Name == "" || m.Ops == nil {
			return fmt.Errorf("module %q: a name and its operations are required", m.Name)
		}
		if m.Schemas != nil {
			if err := proto.AddOps(m.Schemas); err != nil {
				return fmt.Errorf("module %s: %w", m.Name, err)
			}
		}
		sysexec.Allow(m.Programs...)
		sysexec.AllowWrite(m.Writes...)
		if m.Directory != nil {
			if dirs++; dirs > 1 {
				return fmt.Errorf("module %s: a second account directory", m.Name)
			}
			directory.Set(m.Directory)
		}
		app.Modules = append(app.Modules, app.Module{Name: m.Name, Ops: m.Ops})
	}
	return nil
}

// Main is the body of ananas-agent for every edition.
func Main(mods ...Module) {
	if err := Install(mods...); err != nil {
		log.Fatalf("ananas-agent: %v", err)
	}
	cli.Main()
}
