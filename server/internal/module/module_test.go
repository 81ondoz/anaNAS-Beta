// SPDX-License-Identifier: AGPL-3.0-only

package module_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/module"
	"github.com/81ondoz/ananas/server/internal/store"
)

type demoSettings struct {
	Retention int `json:"retention_days"`
}

func (d *demoSettings) Validate() error {
	if d.Retention < 1 || d.Retention > 365 {
		return errors.New("retention_days must be 1 to 365")
	}
	return nil
}

func registry(t *testing.T) *module.Registry {
	t.Helper()
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	g := module.New(db)
	g.Register(&module.Module{Name: "core", Core: true,
		Capabilities: []module.Capability{{Name: "core.read", User: true}, {Name: "core.write"}}})
	g.Register(&module.Module{Name: "demo",
		Capabilities: []module.Capability{{Name: "demo.read", User: true}},
		Settings:     func() any { return &demoSettings{Retention: 30} },
		Routes: func(r chi.Router, need module.Guard) {
			r.Get("/demo", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
		}})
	return g
}

func TestRolesAreSetsOfCapabilities(t *testing.T) {
	g := registry(t)
	cases := []struct {
		role, cap string
		want      bool
	}{
		{module.RoleAdmin, "core.write", true},
		{module.RoleAdmin, "demo.read", true},
		{module.RoleUser, "core.read", true},
		{module.RoleUser, "core.write", false},
		{module.RoleAdmin, "core.typo", false}, // an unknown capability fails closed, even for admin
		{"stranger", "core.read", false},
		{"", "core.read", false},
	}
	for _, c := range cases {
		if got := g.Allowed(c.role, c.cap); got != c.want {
			t.Errorf("Allowed(%q, %q) = %v", c.role, c.cap, got)
		}
	}
	if got := g.Capabilities(module.RoleUser); len(got) != 2 || got[0] != "core.read" || got[1] != "demo.read" {
		t.Errorf("user capabilities = %v", got)
	}
}

func TestSwitchedOffModuleRegistersNoRoutes(t *testing.T) {
	ctx := context.Background()
	g := registry(t)
	if err := g.SetEnabled(ctx, "core", false); !errors.Is(err, module.ErrCore) {
		t.Fatalf("core switched off: %v", err)
	}
	if err := g.SetEnabled(ctx, "nope", false); !errors.Is(err, module.ErrUnknown) {
		t.Fatalf("unknown module: %v", err)
	}
	if err := g.SetEnabled(ctx, "demo", false); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	g.Mount(r, func(string) func(http.Handler) http.Handler { return func(h http.Handler) http.Handler { return h } })
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/demo", nil))
	if rec.Code != 404 {
		t.Fatalf("off module answered %d", rec.Code)
	}
	for _, c := range g.Capabilities(module.RoleAdmin) {
		if c == "demo.read" {
			t.Fatal("an off module still lists its capabilities")
		}
	}
}

func TestSettingsAreValidatedAndPersisted(t *testing.T) {
	ctx := context.Background()
	g := registry(t)
	doc, err := g.Settings(ctx, "demo")
	if err != nil || doc.(*demoSettings).Retention != 30 {
		t.Fatalf("defaults: %v %v", doc, err)
	}
	for _, bad := range []string{
		`{"retention_days": 0}`,                // refused by Validate
		`{"retention_days": 7, "extra": true}`, // unknown member
		`{"retention_days": "7"}`,              // wrong type
		`{"retention_days": 7} {}`,             // two documents
		`not json`,
	} {
		var verr *module.ValidationError
		if _, err := g.SetSettings(ctx, "demo", []byte(bad)); !errors.As(err, &verr) {
			t.Errorf("%s accepted: %v", bad, err)
		}
	}
	if _, err := g.SetSettings(ctx, "demo", []byte(`{"retention_days": 7}`)); err != nil {
		t.Fatal(err)
	}
	doc, err = g.Settings(ctx, "demo")
	if err != nil || doc.(*demoSettings).Retention != 7 {
		t.Fatalf("stored: %v %v", doc, err)
	}
	if _, err := g.SetSettings(ctx, "core", []byte(`{}`)); !errors.Is(err, module.ErrNoSettings) {
		t.Fatalf("module without settings: %v", err)
	}
}

func TestSwitchesSurviveARestart(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mk := func() *module.Registry {
		g := module.New(db)
		g.Register(&module.Module{Name: "demo"})
		return g
	}
	if err := mk().SetEnabled(ctx, "demo", false); err != nil {
		t.Fatal(err)
	}
	g := mk()
	if err := g.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if g.Enabled("demo") {
		t.Fatal("switch lost across a restart")
	}
}

func TestBadDeclarationsPanic(t *testing.T) {
	for name, m := range map[string]*module.Module{
		"bad name":       {Name: "Bad-Name"},
		"bad capability": {Name: "x1", Capabilities: []module.Capability{{Name: "write"}}},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			module.New(nil).Register(m)
		}()
	}
}
