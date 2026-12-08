// SPDX-License-Identifier: AGPL-3.0-only

// Package module is the contract every feature of the backend attaches through (DESIGN "Modules"):
// a module declares its capabilities, event types, settings document and routes, and the registry turns
// them into role checks, feature switches and validated settings. A feature module never imports another one.
package module

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"sync"

	"github.com/go-chi/chi/v5"
)

// Built-in roles. A role is a named set of capabilities: admin holds every capability, user the ones a
// module marks User. Custom roles are later only data (rows mapping a name to capabilities).
const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

// Capability is one permission a route asks for, named "<module>.<verb>", for example shares.write.
type Capability struct {
	Name        string
	Description string
	User        bool // granted to the built-in role "user"
}

// Guard returns the middleware that lets a request through only when the caller holds capability cap.
type Guard func(cap string) func(http.Handler) http.Handler

// Module is one feature, with one name in every layer.
type Module struct {
	Name string
	// Core modules (storage, snapshots, users, shares, system) cannot be switched off.
	Core         bool
	Capabilities []Capability
	// EventTypes are the event types the module emits, each "<module>." or a documented legacy prefix.
	EventTypes []string
	// Settings returns a pointer to the default settings document; nil when the module has none. A document
	// is accepted only if it decodes strictly into that type and, when the type has Validate() error, passes it.
	Settings func() any
	// Routes registers the module's routes; need guards each one with a capability.
	Routes func(r chi.Router, need Guard)
}

var (
	nameRe = regexp.MustCompile(`^[a-z][a-z0-9]{1,31}$`)
	capRe  = regexp.MustCompile(`^[a-z][a-z0-9]{1,31}\.[a-z][a-z0-9_]{1,31}$`)

	// ErrUnknown is returned for a module that is not registered.
	ErrUnknown = errors.New("unknown module")
	// ErrCore is returned when switching off a core module.
	ErrCore = errors.New("a core module cannot be switched off")
	// ErrNoSettings is returned for a module without a settings document.
	ErrNoSettings = errors.New("the module has no settings")
)

// Registry holds the modules of this build. It is safe for concurrent use once built.
type Registry struct {
	db      *sql.DB // nil: switches and settings live only in memory (tests)
	mu      sync.RWMutex
	modules []*Module
	byName  map[string]*Module
	caps    map[string]Capability
	off     map[string]bool
}

// New returns an empty registry; db stores switches and settings (table module_settings) and may be nil.
func New(db *sql.DB) *Registry {
	return &Registry{db: db, byName: map[string]*Module{}, caps: map[string]Capability{}, off: map[string]bool{}}
}

// Register adds a module. It panics on a programming error (bad or duplicate names), like http.Handle.
func (g *Registry) Register(m *Module) {
	if !nameRe.MatchString(m.Name) {
		panic(fmt.Sprintf("module: invalid name %q", m.Name))
	}
	if g.byName[m.Name] != nil {
		panic(fmt.Sprintf("module: %q registered twice", m.Name))
	}
	for _, c := range m.Capabilities {
		if !capRe.MatchString(c.Name) {
			panic(fmt.Sprintf("module %s: invalid capability %q", m.Name, c.Name))
		}
		if _, dup := g.caps[c.Name]; dup {
			panic(fmt.Sprintf("module %s: capability %q declared twice", m.Name, c.Name))
		}
		g.caps[c.Name] = c
	}
	g.modules = append(g.modules, m)
	g.byName[m.Name] = m
}

// Load reads the feature switches from the database. Call it once, after Register and before Mount.
func (g *Registry) Load(ctx context.Context) error {
	if g.db == nil {
		return nil
	}
	rows, err := g.db.QueryContext(ctx, `SELECT module, enabled FROM module_settings`)
	if err != nil {
		return err
	}
	defer rows.Close()
	g.mu.Lock()
	defer g.mu.Unlock()
	for rows.Next() {
		var name string
		var on bool
		if err := rows.Scan(&name, &on); err != nil {
			return err
		}
		if m := g.byName[name]; m != nil && !m.Core {
			g.off[name] = !on
		}
	}
	return rows.Err()
}

// Enabled reports whether a module is registered and switched on.
func (g *Registry) Enabled(name string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.byName[name] != nil && !g.off[name]
}

// SetEnabled stores a feature switch. It takes effect at the next start: an off module registers no routes.
func (g *Registry) SetEnabled(ctx context.Context, name string, on bool) error {
	m := g.byName[name]
	switch {
	case m == nil:
		return ErrUnknown
	case m.Core && !on:
		return ErrCore
	}
	if g.db != nil {
		if _, err := g.db.ExecContext(ctx, `INSERT INTO module_settings (module, enabled) VALUES (?, ?)
			ON CONFLICT (module) DO UPDATE SET enabled = excluded.enabled`, name, on); err != nil {
			return err
		}
	}
	g.mu.Lock()
	g.off[name] = !on
	g.mu.Unlock()
	return nil
}

// Mount registers the routes of every module that is on.
func (g *Registry) Mount(r chi.Router, need Guard) {
	for _, m := range g.modules {
		if m.Routes != nil && g.Enabled(m.Name) {
			m.Routes(r, need)
		}
	}
}

// Allowed reports whether role holds capability cap. An unknown capability is never allowed, so a typo in a
// route fails closed.
func (g *Registry) Allowed(role, cap string) bool {
	c, ok := g.caps[cap]
	switch {
	case !ok:
		return false
	case role == RoleAdmin:
		return true
	case role == RoleUser:
		return c.User
	}
	return false
}

// Capabilities lists, sorted, the capabilities of role in the modules that are on.
func (g *Registry) Capabilities(role string) []string {
	out := []string{}
	for _, m := range g.modules {
		if !g.Enabled(m.Name) {
			continue
		}
		for _, c := range m.Capabilities {
			if g.Allowed(role, c.Name) {
				out = append(out, c.Name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// Settings returns the stored settings document of a module, or its defaults when none is stored.
func (g *Registry) Settings(ctx context.Context, name string) (any, error) {
	m := g.byName[name]
	if m == nil {
		return nil, ErrUnknown
	}
	if m.Settings == nil {
		return nil, ErrNoSettings
	}
	doc := m.Settings()
	if err := LoadSettings(ctx, g.db, name, doc); err != nil {
		return nil, err
	}
	return doc, nil
}

// LoadSettings reads the stored settings document of a module over doc, which holds the defaults; nothing stored
// (or a nil db) leaves doc as it is. A module loop uses it to read its own settings.
func LoadSettings(ctx context.Context, db *sql.DB, name string, doc any) error {
	if db == nil {
		return nil
	}
	var raw sql.NullString
	err := db.QueryRowContext(ctx, `SELECT settings FROM module_settings WHERE module = ?`, name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !raw.Valid) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(raw.String), doc); err != nil {
		return fmt.Errorf("stored settings of %s: %w", name, err)
	}
	return nil
}

// ValidationError is a settings document the module's schema refuses.
type ValidationError struct{ Err error }

func (e *ValidationError) Error() string { return "invalid settings: " + e.Err.Error() }
func (e *ValidationError) Unwrap() error { return e.Err }

// SetSettings validates a settings document against the module's schema and stores it whole.
func (g *Registry) SetSettings(ctx context.Context, name string, raw []byte) (any, error) {
	m := g.byName[name]
	if m == nil {
		return nil, ErrUnknown
	}
	if m.Settings == nil {
		return nil, ErrNoSettings
	}
	doc := m.Settings()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(doc); err != nil || dec.More() {
		if err == nil {
			err = errors.New("more than one JSON document")
		}
		return nil, &ValidationError{err}
	}
	if v, ok := doc.(interface{ Validate() error }); ok {
		if err := v.Validate(); err != nil {
			return nil, &ValidationError{err}
		}
	}
	clean, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	if g.db != nil {
		if _, err := g.db.ExecContext(ctx, `INSERT INTO module_settings (module, enabled, settings) VALUES (?, 1, ?)
			ON CONFLICT (module) DO UPDATE SET settings = excluded.settings`, name, string(clean)); err != nil {
			return nil, err
		}
	}
	return doc, nil
}
