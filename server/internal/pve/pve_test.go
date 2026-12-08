// SPDX-License-Identifier: AGPL-3.0-only

package pve_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/81ondoz/ananas/agent/agenttest"
	"github.com/81ondoz/ananas/server/internal/pve"
	"github.com/81ondoz/ananas/server/internal/pve/pvetest"
)

func newClient(t *testing.T, s *pvetest.Server) *pve.Client {
	t.Helper()
	c, err := pve.NewFromSecret(pve.Config{URL: s.URL, Node: pvetest.Node, TokenID: pvetest.TokenID},
		pvetest.Secret, s.CAPEM)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestReads(t *testing.T) {
	s := pvetest.Start(t)
	c := newClient(t, s)
	ctx := context.Background()

	v, err := c.Version(ctx)
	if err != nil || v.Version != "9.2.10" {
		t.Fatalf("version: %+v %v", v, err)
	}
	st, err := c.NodeStatus(ctx)
	if err != nil || st.CPUInfo.CPUs != 8 || st.Memory.Total != 33322790912 || len(st.LoadAvg) != 3 {
		t.Fatalf("node status: %+v %v", st, err)
	}
	disks, err := c.Disks(ctx)
	if err != nil || len(disks) != 2 {
		t.Fatalf("disks: %+v %v", disks, err)
	}
	if !disks[0].Wearout.Valid || disks[0].Wearout.Value != 92 || disks[1].Wearout.Valid {
		t.Fatalf("wearout: %+v / %+v", disks[0].Wearout, disks[1].Wearout)
	}
	if !disks[1].RPM.Valid || disks[1].RPM.Value != 5400 {
		t.Fatalf("rpm sent as a string: %+v", disks[1].RPM)
	}
	if out, _ := json.Marshal(disks[1].Wearout); string(out) != "null" {
		t.Fatalf("unknown wearout marshalled as %s", out)
	}
	for disk, want := range map[string]int{"/dev/nvme0n1": 31, "/dev/sda": 34} {
		sm, err := c.SMART(ctx, disk)
		if err != nil {
			t.Fatal(err)
		}
		if temp, ok := sm.TemperatureC(); !ok || temp != want {
			t.Fatalf("%s: temperature %d (%v), want %d", disk, temp, ok, want)
		}
	}
	pools, err := c.ZFSPools(ctx)
	if err != nil || len(pools) != 1 || pools[0].Name != "testpool" {
		t.Fatalf("pools: %+v %v", pools, err)
	}
	stor, err := c.Storages(ctx)
	if err != nil || len(stor) != 1 || stor[0].Storage != "local" {
		t.Fatalf("storages: %+v %v", stor, err)
	}
	g, err := c.LXCStatus(ctx, pvetest.VMID)
	if err != nil || g.Status != "running" || g.Name != "ananas-ui" {
		t.Fatalf("lxc: %+v %v", g, err)
	}
	perms, err := c.Permissions(ctx)
	if err != nil || len(perms["/"]) != 2 {
		t.Fatalf("permissions: %+v %v", perms, err)
	}
}

func TestLeastPrivilege(t *testing.T) {
	s := pvetest.Start(t)
	c := newClient(t, s)
	ctx := context.Background()

	// Another guest is out of reach with the anaNAS role.
	if _, err := c.LXCStatus(ctx, 101); !pve.IsForbidden(err) {
		t.Fatalf("other guest: %v", err)
	}
	// Without Sys.Audit the node endpoints fail, and the error names the missing privilege.
	s.SetPrivileges(map[string][]string{"/storage": {"Datastore.Audit"}})
	if _, err := c.Disks(ctx); !pve.IsForbidden(err) {
		t.Fatalf("disks without Sys.Audit: %v", err)
	}
	_, err := c.SMART(ctx, "/dev/sda")
	if !pve.IsForbidden(err) || !strings.Contains(err.Error(), "(/, Sys.Audit)") {
		t.Fatalf("SMART without Sys.Audit: %v", err)
	}
	// Sys.Audit on the node alone is enough for the disk list but not for SMART and the ZFS list.
	s.SetPrivileges(map[string][]string{"/nodes/" + pvetest.Node: {"Sys.Audit"}})
	if _, err := c.Disks(ctx); err != nil {
		t.Fatalf("disks with Sys.Audit on the node: %v", err)
	}
	if _, err := c.ZFSPools(ctx); !pve.IsForbidden(err) {
		t.Fatalf("ZFS pools with Sys.Audit on the node only: %v", err)
	}
	if _, err := c.Version(ctx); err != nil {
		t.Fatalf("version needs no privilege: %v", err)
	}
	// Storages are filtered, not refused.
	s.SetPrivileges(nil)
	if stor, err := c.Storages(ctx); err != nil || len(stor) != 0 {
		t.Fatalf("storages without Datastore.Audit: %+v %v", stor, err)
	}
}

func TestHostileInput(t *testing.T) {
	s := pvetest.Start(t)
	c := newClient(t, s)
	ctx := context.Background()
	before := len(s.Requests())
	for _, disk := range []string{"", "nvme0n1", "/dev/../etc/shadow", "/dev/sda; reboot", "/dev/$(id)", "/dev/sda\n",
		"/etc/passwd", "/dev/", "/dev/sda&disk=/dev/sdb", "/dev/sda?x", "/dev/-x", strings.Repeat("/dev/a", 100)} {
		if _, err := c.SMART(ctx, disk); err == nil {
			t.Fatalf("disk %q accepted", disk)
		}
	}
	for _, vmid := range []int{0, -1, 99, 1 << 40} {
		if _, err := c.LXCStatus(ctx, vmid); err == nil {
			t.Fatalf("guest %d accepted", vmid)
		}
	}
	if n := len(s.Requests()) - before; n != 0 {
		t.Fatalf("%d hostile requests reached the API", n)
	}
	if !pve.ValidDisk("/dev/disk/by-id/nvme-TEST_NVME_SN0001") || !pve.ValidDisk("/dev/nvme0n1") {
		t.Fatal("valid disk paths refused")
	}
}

func TestConfigAndTLS(t *testing.T) {
	s := pvetest.Start(t)
	ctx := context.Background()
	ok := pve.Config{URL: s.URL, Node: pvetest.Node, TokenID: pvetest.TokenID}

	bad := []struct {
		name   string
		cfg    pve.Config
		secret string
		ca     []byte
	}{
		{"plain http", pve.Config{URL: "http://127.0.0.1:8006", Node: ok.Node, TokenID: ok.TokenID}, pvetest.Secret, s.CAPEM},
		{"root token", pve.Config{URL: ok.URL, Node: ok.Node, TokenID: "root@pam!api"}, pvetest.Secret, s.CAPEM},
		{"malformed token ID", pve.Config{URL: ok.URL, Node: ok.Node, TokenID: "ananas@pve"}, pvetest.Secret, s.CAPEM},
		{"node with a path", pve.Config{URL: ok.URL, Node: "pve/../x", TokenID: ok.TokenID}, pvetest.Secret, s.CAPEM},
		{"empty secret", ok, "", s.CAPEM},
		{"secret with a newline", ok, "abc\r\nX-Injected: 1", s.CAPEM},
		{"no verification material", ok, pvetest.Secret, nil},
		{"garbage CA", ok, pvetest.Secret, []byte("not a certificate")},
	}
	for _, b := range bad {
		if _, err := pve.NewFromSecret(b.cfg, b.secret, b.ca); err == nil {
			t.Fatalf("%s: accepted", b.name)
		}
	}

	// Wrong secret: the API answers 401.
	c, err := pve.NewFromSecret(ok, "99999999-2222-3333-4444-555555555555", s.CAPEM)
	if err != nil {
		t.Fatal(err)
	}
	var perr *pve.Error
	if _, err := c.Version(ctx); !errors.As(err, &perr) || perr.Status != 401 {
		t.Fatalf("wrong secret: %v", err)
	}

	// Fingerprint pinning: the right one works, another one fails the handshake.
	pinned := ok
	pinned.Fingerprint = s.Fingerprint
	c, err = pve.NewFromSecret(pinned, pvetest.Secret, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Version(ctx); err != nil {
		t.Fatalf("pinned fingerprint: %v", err)
	}
	pinned.Fingerprint = strings.Repeat("ab", 32)
	c, _ = pve.NewFromSecret(pinned, pvetest.Secret, nil)
	if _, err := c.Version(ctx); !errors.Is(err, pve.ErrUnavailable) {
		t.Fatalf("wrong fingerprint: %v", err)
	}

	// A certificate signed by an unknown CA is refused.
	other := agenttest.Start(t) // a CA that did not sign the API certificate
	c, _ = pve.NewFromSecret(ok, pvetest.Secret, other.CAPEM)
	_, err = c.Version(ctx)
	if !errors.Is(err, pve.ErrUnavailable) {
		t.Fatalf("unknown CA: %v", err)
	}
	if strings.Contains(err.Error(), pvetest.Secret) {
		t.Fatal("secret leaked in an error message")
	}
}
