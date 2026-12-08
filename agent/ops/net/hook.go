// SPDX-License-Identifier: AGPL-3.0-only

package net

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"

	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

// HookMain is the dhclient script (DHCPHook, the agent binary under another name). It replaces
// dhclient-script for the DHCP networks of the model: it sets the leased address on the link and the routes of
// the network's own table, never a route of the main table, the DNS servers or the host name. A lease that is an
// address of another link, or inside the management or agent subnets, is refused and dropped: a rogue
// DHCP server could otherwise route that traffic out of the NAS port, at any renewal and without confirm-or-revert.
// d.AgentDevice is the bridge of the agent channel. It takes no lock: net.apply waits for the lease holding it.
func HookMain(ctx context.Context, d Deps, env func(string) string) error {
	sys := d.Sys
	st, err := d.load()
	if err != nil {
		return err
	}
	link := env("interface")
	idx := -1
	for i, n := range st.Current.Networks {
		if n.DHCP && n.Link() == link {
			idx = i
		}
	}
	if idx < 0 {
		return fmt.Errorf("%s is not a DHCP network of anaNAS", link)
	}
	table := strconv.Itoa(TableBase + idx)
	ip := func(args ...string) error {
		_, err := sysexec.Op(ctx, sys.Exec, "ip", args...)
		return err
	}
	drop := func(addr, mask string) {
		if p, ok := lease(addr, mask); ok {
			_ = ip("addr", "del", p.String(), "dev", link)
		}
		_ = ip("rule", "del", "priority", table)
		_ = ip("route", "flush", "table", table)
	}
	switch env("reason") {
	case "PREINIT":
		return ip("link", "set", "dev", link, "up")
	case "BOUND", "RENEW", "REBIND", "REBOOT":
		p, ok := lease(env("new_ip_address"), env("new_subnet_mask"))
		if !ok {
			return fmt.Errorf("invalid lease %q/%q", env("new_ip_address"), env("new_subnet_mask"))
		}
		v, err := d.facts(ctx)
		if err != nil {
			return err
		}
		if why := v.LeaseRefused(p, link); why != "" {
			drop(env("new_ip_address"), env("new_subnet_mask"))
			if old := env("old_ip_address"); old != "" && old != env("new_ip_address") {
				drop(old, env("old_subnet_mask"))
			}
			return fmt.Errorf("lease %s on %s refused: %s", p, link, why)
		}
		if old := env("old_ip_address"); old != "" && old != env("new_ip_address") {
			drop(old, env("old_subnet_mask"))
		}
		if err := ip("addr", "replace", p.String(), "dev", link, "noprefixroute"); err != nil {
			return err
		}
		_ = ip("rule", "del", "priority", table)
		if err := ip("rule", "add", "from", p.Addr().String(), "lookup", table, "priority", table); err != nil {
			return err
		}
		if err := ip("route", "replace", p.Masked().String(), "dev", link, "src", p.Addr().String(), "table", table); err != nil {
			return err
		}
		if r, err := netip.ParseAddr(firstField(env("new_routers"))); err == nil && r.Is4() && p.Contains(r) {
			return ip("route", "replace", "default", "via", r.String(), "dev", link, "table", table)
		}
	case "EXPIRE", "FAIL", "RELEASE", "STOP":
		drop(env("old_ip_address"), env("old_subnet_mask"))
	}
	return nil
}

func lease(addr, mask string) (netip.Prefix, bool) {
	a, err1 := netip.ParseAddr(addr)
	m, err2 := netip.ParseAddr(mask)
	if err1 != nil || err2 != nil || !a.Is4() || !m.Is4() || !a.IsGlobalUnicast() {
		return netip.Prefix{}, false
	}
	b := m.As4()
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	bits := 0
	for v&0x80000000 != 0 {
		bits++
		v <<= 1
	}
	if v != 0 || bits < 8 || bits > 30 {
		return netip.Prefix{}, false
	}
	return netip.PrefixFrom(a, bits), true
}

func firstField(s string) string {
	for i, c := range s {
		if c == ' ' {
			return s[:i]
		}
	}
	return s
}
