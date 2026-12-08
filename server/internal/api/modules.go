// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/cloudsync"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/files"
	"github.com/81ondoz/ananas/server/internal/logs"
	"github.com/81ondoz/ananas/server/internal/module"
	"github.com/81ondoz/ananas/server/internal/network"
	"github.com/81ondoz/ananas/server/internal/system"
)

// The core modules of the backend. Their paths predate the module contract and are kept as they
// are: users also owns /groups, shares also owns /nfs, and system owns /jobs, /events and /metrics.
// shortcut: their handlers stay in package api; move each to server/internal/<module>/ when it is next
// changed (the Files app is the first module built in its own package).

// Extra are the modules of a paid edition (server/ext), each made from the dependencies of the API; the
// Base command adds none.
var Extra []func(d Deps, w module.Web) *module.Module

func (s *server) modules() []*module.Module {
	mods := s.coreModules()
	for _, f := range Extra {
		mods = append(mods, f(s.Deps, s.web()))
	}
	return mods
}

func (s *server) coreModules() []*module.Module {
	return []*module.Module{
		files.Module(files.Deps{
			DB: s.DB, Agent: s.Agent, Jobs: s.Jobs, Events: s.Events, Logger: s.Logger, Fresh: s.fresh, Upstream: s.upstreamError,
			User: func(r *http.Request) auth.User { return sessionOf(r).User },
		}),
		s.Cloud.Module(cloudsync.Web{Fresh: s.fresh, Upstream: s.upstreamError,
			User: func(r *http.Request) auth.User { return sessionOf(r).User }}),
		s.Backup.Module(s.web()),
		s.Notify.Module(s.web()),
		(&logs.Service{DB: s.DB, Agent: s.Agent}).Module(s.web()),
		s.Guard.Module(s.web()),
		(&network.Service{DB: s.DB, Agent: s.Agent, Events: s.Events, Logger: s.Logger, Certs: s.Certs}).Module(s.web()),
		{
			Name: "system", Core: true,
			Capabilities: []module.Capability{
				{Name: "system.read", Description: "See the host, services, metrics, jobs and events", User: true},
				{Name: "system.write", Description: "Re-apply the configuration and cancel jobs"},
				// Review L8 and without it a role sees only its own jobs and events.
				{Name: "system.audit", Description: "See every user's jobs and events, the adoption state and the first-run assistant"},
			},
			EventTypes: []string{"auth.", "agent.", "metrics.", "job.", "system.", "storage.pool.", "storage.disk.", "storage.scrub.", "storage.smart."},
			Settings:   system.DefaultSettings,
			Routes: func(r chi.Router, need module.Guard) {
				r.With(need("system.read")).Group(func(r chi.Router) {
					r.Get("/system/info", s.systemInfo)
					r.Get("/system/services", s.agentRead("sys.services.status"))
					r.Get("/metrics/history", s.metricsHistory)
					r.Get("/jobs", s.jobList)
					r.Get("/jobs/{id}", s.jobGet)
					r.Get("/events", s.eventList)
					r.Get("/modules/{name}/settings", s.settingsGet)
				})
				r.With(need("system.audit")).Group(func(r chi.Router) {
					r.Get("/system/adoption", s.adoptionGet) // invariant 11
					r.Get("/setup/assistant", s.assistantGet)
				})
				r.With(need("system.write")).Group(func(r chi.Router) {
					r.Post("/jobs/dummy", s.jobDummy)
					r.Post("/jobs/{id}/cancel", s.jobCancel)
					r.Post("/system/reconcile", s.reconcile)
					r.Put("/modules/{name}/settings", s.settingsPut)
					r.Post("/system/adoption", s.adoptionPost)
					r.Put("/setup/assistant", s.assistantPut)
				})
				s.System.Routes(r, need, s.web())
			},
		},
		{
			Name: "storage", Core: true,
			Capabilities: []module.Capability{
				{Name: "storage.read", Description: "See pools, disks and datasets", User: true},
				{Name: "storage.write", Description: "Create pools and datasets, change them, run scrubs"},
				{Name: "storage.destroy", Description: "Destroy datasets"},
			},
			EventTypes: []string{"storage."},
			Routes: func(r chi.Router, need module.Guard) {
				r.With(need("storage.read")).Group(func(r chi.Router) {
					r.Get("/storage/pools", s.agentRead("zfs.pool.status"))
					r.Get("/storage/pools/history", s.poolHistory)
					r.Get("/storage/disks", s.disks)
					r.Get("/storage/disks/smart", s.smart)
					r.Get("/storage/free-disks", s.agentRead("zfs.disk.list"))
					r.Get("/storage/datasets", s.datasetList)
					r.Get("/storage/datasets/destroy-preview", s.destroyPreview)
				})
				r.With(need("storage.write")).Group(func(r chi.Router) {
					r.Post("/storage/pools", s.poolCreate)
					r.Post("/storage/pools/{pool}/attach", s.poolDisk("zfs.pool.attach", "storage.pool.attach", "attached"))
					r.Post("/storage/pools/{pool}/replace", s.poolDisk("zfs.pool.replace", "storage.pool.replace", "replaced with"))
					r.Post("/storage/pools/{pool}/scrub", s.scrub("zfs.pool.scrub.start", "storage.scrub.started", "started"))
					r.Delete("/storage/pools/{pool}/scrub", s.scrub("zfs.pool.scrub.stop", "storage.scrub.stopped", "stopped"))
					r.Post("/storage/datasets", s.datasetWrite("zfs.dataset.create", "storage.dataset.created", "created", 201))
					r.Patch("/storage/datasets", s.datasetWrite("zfs.dataset.update", "storage.dataset.updated", "updated", 200))
				})
				r.With(need("storage.destroy")).Post("/storage/datasets/destroy", s.datasetDestroy)
				r.With(need("storage.destroy")).Post("/storage/disks/{id}/wipe", s.diskWipe)
			},
		},
		{
			Name: "snapshots", Core: true,
			Capabilities: []module.Capability{
				{Name: "snapshots.read", Description: "See snapshots and policies", User: true},
				{Name: "snapshots.write", Description: "Take and clone snapshots, edit policies"},
				{Name: "snapshots.destroy", Description: "Destroy snapshots and roll back"},
			},
			EventTypes: []string{"snapshot."},
			Routes: func(r chi.Router, need module.Guard) {
				r.With(need("snapshots.read")).Group(func(r chi.Router) {
					r.Get("/snapshots", s.snapshotList)
					r.Get("/snapshots/rollback-preview", s.rollbackPreview)
					r.Get("/snapshots/policies", s.policyList)
				})
				r.With(need("snapshots.write")).Group(func(r chi.Router) {
					r.Post("/snapshots", s.snapshotCreate)
					r.Post("/snapshots/clone", s.snapshotClone)
					r.Put("/snapshots/policies", s.policyPut)
					r.Delete("/snapshots/policies", s.policyDelete)
				})
				r.With(need("snapshots.destroy")).Group(func(r chi.Router) {
					r.Post("/snapshots/destroy", s.snapshotDestroy)
					r.Post("/snapshots/rollback", s.snapshotRollback)
				})
			},
		},
		{
			Name: "users", Core: true,
			Capabilities: []module.Capability{
				{Name: "users.read", Description: "See users and groups"}, // administrators only
				{Name: "users.write", Description: "Create, change and delete users and groups"},
			},
			EventTypes: []string{"users.", "groups."},
			Routes: func(r chi.Router, need module.Guard) {
				r.With(need("users.read")).Group(func(r chi.Router) {
					r.Get("/users", s.userList)
					r.Get("/groups", s.groupList)
				})
				r.With(need("users.write"), s.requireAdopted).Group(func(r chi.Router) {
					r.Post("/users", s.userCreate)
					r.Patch("/users/{name}", s.userPatch)
					r.Post("/users/{name}/password", s.userPassword)
					r.Post("/users/{name}/nas", s.userLink)
					r.Post("/users/{name}/delete", s.userDelete)
					r.Post("/groups", s.groupCreate)
					r.Post("/groups/{name}/delete", s.groupDelete)
				})
			},
		},
		{
			Name: "shares", Core: true,
			Capabilities: []module.Capability{
				{Name: "shares.read", Description: "See shares and NFS exports", User: true},
				{Name: "shares.sessions", Description: "See the open SMB sessions with their client addresses"},
				{Name: "shares.write", Description: "Create, change and delete shares and exports; close sessions"},
			},
			EventTypes: []string{"shares.", "nfs.", "system.reapplied"},
			Routes: func(r chi.Router, need module.Guard) {
				r.With(need("shares.read")).Group(func(r chi.Router) {
					r.Get("/shares", s.shareList)
					r.Get("/nfs/exports", s.exportList)
				})
				r.With(need("shares.sessions")).Get("/shares/sessions", s.agentRead("smb.sessions.list"))
				r.With(need("shares.write")).Post("/shares/sessions/kill", s.sessionKill)
				r.With(need("shares.write"), s.requireAdopted).Group(func(r chi.Router) {
					r.Put("/shares/{name}", s.sharePut)
					r.Delete("/shares/{name}", s.shareDelete)
					r.Put("/nfs/exports", s.exportPut)
					r.Delete("/nfs/exports", s.exportDelete)
					r.Post("/system/reapply", s.reapply)
				})
			},
		},
	}
}

// need is the module.Guard of this API: the role of the signed-in user must hold the capability.
func (s *server) need(cap string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !s.reg.Allowed(sessionOf(r).User.Role, cap) {
				writeError(w, 403, "forbidden", "Administrator role required")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// web are the services of this API a module's routes use.
func (s *server) web() module.Web {
	return module.Web{Fresh: s.fresh, Upstream: s.upstreamError, User: func(r *http.Request) auth.User { return sessionOf(r).User }}
}

func (s *server) settingsError(w http.ResponseWriter, r *http.Request, err error) {
	var verr *module.ValidationError
	switch {
	case errors.Is(err, module.ErrUnknown), errors.Is(err, module.ErrNoSettings):
		writeError(w, 404, "not_found", err.Error())
	case errors.As(err, &verr):
		writeError(w, 400, "invalid_params", verr.Error())
	default:
		s.internal(w, r, err)
	}
}

func (s *server) settingsGet(w http.ResponseWriter, r *http.Request) {
	doc, err := s.reg.Settings(r.Context(), chi.URLParam(r, "name"))
	if err != nil {
		s.settingsError(w, r, err)
		return
	}
	writeJSON(w, 200, doc)
}

func (s *server) settingsPut(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, 400, "bad_request", "The body is too large")
		return
	}
	doc, err := s.reg.SetSettings(r.Context(), name, raw)
	if err != nil {
		s.settingsError(w, r, err)
		return
	}
	s.event(r, eventlog.Info, "system.settings.saved", sessionOf(r).User.Username, obj("module", name), "Settings of "+name+" saved")
	writeJSON(w, 200, doc)
}
