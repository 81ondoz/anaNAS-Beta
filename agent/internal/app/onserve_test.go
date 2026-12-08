// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"context"
	"testing"
	"testing/fstest"

	"github.com/81ondoz/ananas/agent/internal/audit"
	"github.com/81ondoz/ananas/agent/internal/config"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

// A module's OnServe function runs only when serve starts the modules, never while a registry is made (the
// self-test makes one and must change nothing on the host).
func TestOnServeRunsOnlyWhenServing(t *testing.T) {
	ran := 0
	old := Modules
	t.Cleanup(func() { Modules, onServe = old, nil })
	Modules = append(Modules, Module{Name: "probe", Ops: func(md ModuleDeps) []registry.Op {
		md.OnServe(func(context.Context) { ran++ })
		return nil
	}})
	cfg := &config.Config{NASPools: []string{"testpool"}}
	if _, err := NewRegistry(cfg, sysexec.System{Exec: sysexec.NewFake(), Files: fstest.MapFS{}}, &audit.Memory{}); err != nil {
		t.Fatal(err)
	}
	if ran != 0 {
		t.Fatalf("OnServe ran while the registry was made")
	}
	StartModules(context.Background())
	if ran != 1 {
		t.Errorf("OnServe ran %d times", ran)
	}
}
