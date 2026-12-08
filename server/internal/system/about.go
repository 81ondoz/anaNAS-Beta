// SPDX-License-Identifier: AGPL-3.0-only

package system

import (
	"context"
	"net/http"
	"time"

	"github.com/81ondoz/ananas"
)

// SourceURL is where the source of this build is published: AGPL-3.0 section 13 asks a program used over a network
// to offer its source to those users, and the About page links it.
const SourceURL = "https://github.com/81ondoz/anaNAS-Beta"

// Affiliation is the sentence every description of anaNAS carries.
const Affiliation = "anaNAS is an independent project for Proxmox VE. It is not affiliated with, endorsed by or sponsored by Proxmox Server Solutions GmbH."

// about answers the About page: versions, edition, licence, source and the non-affiliation sentence. The notices
// themselves are a separate, larger read (GET /system/notices).
func (h handlers) about(w http.ResponseWriter, r *http.Request) {
	agent := ""
	if h.Agent != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		if v, err := h.Agent.Version(ctx); err == nil {
			agent = v.AgentVersion
		}
		cancel()
	}
	writeJSON(w, map[string]any{
		"version":       h.Version,
		"agent_version": agent,
		"edition":       "Base",
		"licence":       "AGPL-3.0-only",
		"source_url":    SourceURL,
		"affiliation":   Affiliation,
	})
}

// notices sends THIRD_PARTY_NOTICES as embedded in this binary (deploy/licenses.sh).
func (h handlers) notices(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	_, _ = w.Write([]byte(ananas.Notices))
}
