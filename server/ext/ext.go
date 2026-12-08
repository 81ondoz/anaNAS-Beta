// SPDX-License-Identifier: AGPL-3.0-only

// Package ext is the public facade of the backend for the modules of the paid editions: Go's internal
// rule keeps pro/ and promax/ out of server/internal, so the module contract of is aliased here and Main is
// the one body of every edition's ananas-api. A module attaches only through that contract (routes, capabilities,
// event types, settings); the core never imports it and holds no licence check. The Base command calls Main with no
// module.
package ext

import (
	"github.com/81ondoz/ananas/server/internal/api"
	"github.com/81ondoz/ananas/server/internal/cli"
	"github.com/81ondoz/ananas/server/internal/module"
)

// The module contract.
type (
	Module     = module.Module
	Capability = module.Capability
	Guard      = module.Guard
	Web        = module.Web
	// Deps are the shared services a module is made from (database, agent client, jobs, events, logger).
	Deps = api.Deps
)

// Factory makes a module from the shared services.
type Factory func(d Deps, w Web) *Module

// Install adds the modules to the API. It is for Main and the tests of an edition.
func Install(mods ...Factory) {
	for _, f := range mods {
		api.Extra = append(api.Extra, f)
	}
}

// Main is the body of ananas-api for every edition.
func Main(mods ...Factory) {
	Install(mods...)
	cli.Main()
}
