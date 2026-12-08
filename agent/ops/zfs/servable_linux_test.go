// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package zfs

// Hostile layouts on a real ZFS pool. The test builds a throw-away pool on a file,
// so it needs root and ZFS: run it on a test machine with "sudo ./zfs.test -test.run Linux" (cross-compiled with
// GOOS=linux go test -c). Elsewhere it skips.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

func TestLinuxServableRefusesHostileLayouts(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root (a test machine)")
	}
	if _, err := exec.LookPath("zpool"); err != nil {
		t.Skip("needs ZFS")
	}
	const pool = "ananashostile"
	img := filepath.Join(t.TempDir(), "pool.img")
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	run("truncate", "-s", "256M", img)
	run("zpool", "create", "-m", "/var/tmp/"+pool, pool, img)
	t.Cleanup(func() { _ = exec.Command("zpool", "destroy", "-f", pool).Run() })
	for _, ds := range []string{"clean", "clean/child", "guest", "zvol", "unmounted", "unmounted/child"} {
		run("zfs", "create", pool+"/"+ds)
	}
	run("zfs", "create", pool+"/guest/subvol-101-disk-0")
	run("zfs", "create", "-V", "16M", pool+"/zvol/data")
	run("zfs", "unmount", pool+"/unmounted/child")

	sys, pools := sysexec.RealSystem(), validate.NewPools(pool)
	if mp, err := Servable(context.Background(), sys, pools, pool+"/clean"); err != nil || mp != "/var/tmp/"+pool+"/clean" {
		t.Fatalf("clean layout: %q %v", mp, err)
	}
	for ds, code := range map[string]string{
		pool:                apierr.ForbiddenPool, // a pool root
		pool + "/guest":     apierr.ForbiddenPool, // a guest volume below
		pool + "/zvol":      apierr.ForbiddenPool, // a zvol below
		pool + "/unmounted": apierr.Busy,          // a child not mounted
	} {
		_, err := Servable(context.Background(), sys, pools, ds)
		var ae *apierr.Error
		if !errors.As(err, &ae) || ae.Code != code {
			t.Errorf("%s: %v, want %s", ds, err, code)
		}
	}
}
