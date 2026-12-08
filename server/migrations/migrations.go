// SPDX-License-Identifier: AGPL-3.0-only

// Package migrations embeds the goose migrations of the ananas-api database.
package migrations

import "embed"

// FS holds the *.sql migration files, applied in name order by store.Open.
//
//go:embed *.sql
var FS embed.FS
