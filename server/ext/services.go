// SPDX-License-Identifier: AGPL-3.0-only

package ext

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/module"
	"github.com/81ondoz/ananas/server/internal/nas"
)

// The shared services a module of an edition uses: replies, events, the agent's errors, and the
// two hooks of an account directory (share principals and the interface sign-in).

type (
	// Object is the object of an event.
	Object = eventlog.Object
	// AgentError is an error answered by the agent (its Code is the contract's).
	AgentError = agentclient.Error
	// Directory is the account directory of the share principals (nas.Directory).
	Directory = nas.Directory
	// SignIn checks a directory account's password for the interface sign-in (auth.Directory).
	SignIn = auth.Directory
)

// Event severities.
const (
	Info    = eventlog.Info
	Warning = eventlog.Warning
	Error   = eventlog.Error
)

// Errors of the directory hooks.
var (
	ErrUnknownPrincipal     = nas.ErrUnknownPrincipal
	ErrInvalidCredentials   = auth.ErrInvalidCredentials
	ErrDirectoryUnavailable = auth.ErrDirectoryUnavailable
	ErrAgentUnavailable     = agentclient.ErrUnavailable
)

// WriteJSON, WriteError and Decode are the reply and body helpers of every module.
func WriteJSON(w http.ResponseWriter, status int, v any) { module.WriteJSON(w, status, v) }

func WriteError(w http.ResponseWriter, status int, code, message string) {
	module.WriteError(w, status, code, message)
}

func Decode(w http.ResponseWriter, r *http.Request, v any) bool { return module.Decode(w, r, v) }

// SetDirectory installs the account directory of the share principals (one per process, nil in Base).
func SetDirectory(d Directory) { nas.Dir = d }

// IsDirectoryAccount reports whether a name has the form WORKGROUP\name.
func IsDirectoryAccount(name string) bool { return auth.IsDirectoryAccount(name) }

// ApplyShares sends the whole NAS state (accounts, Samba, NFS) to the host again as user, as every share change does;
// after a join or a leave it renders the domain principals in or out.
func ApplyShares(ctx context.Context, d Deps, user string) error {
	if d.Agent == nil {
		return nas.Apply(ctx, d.DB, nil, false)
	}
	call := func(ctx context.Context, op string, params any) (json.RawMessage, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
		defer cancel()
		return d.Agent.Call(ctx, user, op, params)
	}
	return nas.Apply(ctx, d.DB, call, false)
}
