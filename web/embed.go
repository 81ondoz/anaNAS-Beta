// SPDX-License-Identifier: AGPL-3.0-only

// Package web embeds the built frontend (web/dist, produced by "npm run build") into the backend binary.
package web

import (
	"embed"
	"io/fs"
)

// dist always holds at least .gitkeep, so the package compiles before the frontend has been built.
//
//go:embed all:dist
var dist embed.FS

// Dist returns the built frontend, or nil when the binary was compiled without building it first.
func Dist() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		return nil
	}
	if _, err := fs.Stat(sub, "index.html"); err != nil {
		return nil
	}
	return sub
}
