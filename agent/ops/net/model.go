// SPDX-License-Identifier: AGPL-3.0-only

// Package net implements the "net" family: the NAS networks of (a secondary address on the
// LAN bridge, spare ports, bonds, VLANs, jumbo MTU, the NAS name), applied with confirm-or-revert on the host.
//
// Nothing here edits /etc/network/interfaces, which Proxmox VE manages: the agent keeps the model in a file of
// its own (/etc/ananas/net/state.json), applies it with ip(8), and the unit ananas-net.service applies it again
// at boot. The management address, its bridge and the routes of the main table are never changed: NAS
// addresses are added with noprefixroute and reach their clients through a routing table of their own
// (source-based routing), so a NAS network has no default route in the main table.
package net

import (
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// Model is the whole NAS network configuration the backend sends; the agent keeps it as sent.
type Model struct {
	// Name is the NAS host name (shares appear as \\NAME and NAME.local); "" leaves the host's own name.
	Name string `json:"name"`
	// Exclusive makes Samba and NFS listen only on the NAS addresses (and 127.0.0.1), so the management
	// address stops serving files.
	Exclusive bool `json:"exclusive"`
	// Multichannel turns on SMB multichannel (experimental until tried on real hardware).
	Multichannel bool      `json:"multichannel"`
	Bonds        []Bond    `json:"bonds"`
	Networks     []Network `json:"networks"`
}

// Bond bonds spare ports.
type Bond struct {
	Name  string   `json:"name"`  // anabond0 to anabond9
	Mode  string   `json:"mode"`  // active-backup, or 802.3ad (LACP, needs the switch; experimental)
	Ports []string `json:"ports"` // two to eight spare ports
}

// Network is one NAS network: an address on a device, untagged or on a VLAN of it.
type Network struct {
	ID string `json:"id"`
	// Device is an existing bridge or the management port (shared: only an extra address or a VLAN on it), a
	// spare port, or a bond of the model (owned by anaNAS).
	Device  string `json:"device"`
	VLAN    int    `json:"vlan"`    // 0 untagged, 1-4094 a tagged VLAN interface <device>.<vlan>
	Address string `json:"address"` // IPv4 CIDR; empty with DHCP
	DHCP    bool   `json:"dhcp"`    // owned devices only; the lease never sets a route of the main table
	Gateway string `json:"gateway"` // optional: the default route of this network's own table, never of the main one
	MTU     int    `json:"mtu"`     // 0 keeps 1500; up to 9000 on owned devices
	// CheckTarget must answer after the change (a client or the gateway of the network); with an MTU above 1500
	// it must answer a full-size packet that may not be fragmented.
	CheckTarget string `json:"check_target"`
}

// Link is the interface a network's address lives on.
func (n Network) Link() string {
	if n.VLAN > 0 {
		return n.Device + "." + strconv.Itoa(n.VLAN)
	}
	return n.Device
}

// Facts is what the agent knows about the host when it validates a model.
type Facts struct {
	Links map[string]LinkFact
	// Management are the devices of the default routes: never owned, never given an MTU.
	Management map[string]bool
	// Used are interfaces named by the Proxmox network configuration (bridge ports, bond slaves, a method other
	// than manual): never offered.
	Used map[string]string
	// AgentDevice is the bridge of the agent channel: never touched.
	AgentDevice string
	// Addresses are the IPv4 addresses on the host, with the link that has each.
	Addresses map[netip.Addr]string
	// Subnets are the IPv4 subnets of the addresses on each link.
	Subnets map[string][]netip.Prefix
}

// overlaps names the first subnet of the links that overlaps p, if any.
func (f Facts) overlaps(p netip.Prefix, links ...string) (netip.Prefix, bool) {
	for _, l := range links {
		for _, s := range f.Subnets[l] {
			if s.Overlaps(p) {
				return s, true
			}
		}
	}
	return netip.Prefix{}, false
}

func (f Facts) managementLinks() []string {
	out := make([]string, 0, len(f.Management))
	for l := range f.Management {
		out = append(out, l)
	}
	return out
}

// LeaseRefused says why a DHCP lease may not be used on link, "" when it may: a lease that is an
// address of another link, or inside the management or agent subnets, would route that traffic out of the NAS
// port without confirm-or-revert.
func (f Facts) LeaseRefused(p netip.Prefix, link string) string {
	if l, ok := f.Addresses[p.Addr()]; ok && l != link {
		return "it is an address of " + l
	}
	if s, ok := f.overlaps(p, f.managementLinks()...); ok {
		return "it overlaps the management subnet " + s.String()
	}
	if f.AgentDevice != "" {
		if s, ok := f.overlaps(p, f.AgentDevice); ok {
			return "it overlaps the agent channel " + s.String()
		}
	}
	return ""
}

// LinkFact describes one interface of the host.
type LinkFact struct {
	Kind          string // port (a physical NIC), bridge, bond, vlan, other
	Master        string
	MTU           int
	VLANFiltering bool
	Global        int // IPv4 addresses with global scope
}

const (
	maxNetworks = 16
	// TableBase is the first routing table and rule priority; network i uses TableBase+i.
	TableBase = 4200
)

var (
	nameRe   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,13}[a-z0-9])?$`) // a DNS label short enough for NetBIOS
	idRe     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,15}$`)
	bondRe   = regexp.MustCompile(`^anabond[0-9]$`)
	ifnameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,14}$`)
)

func bad(format string, a ...any) error { return apierr.New(apierr.InvalidParams, format, a...) }

// Spare reports why a link may not be owned by anaNAS; "" means it is a spare port. ours are the ports the
// current model owns (they carry its addresses, or are bond members).
func (f Facts) Spare(name string, ours map[string]bool) string {
	l, ok := f.Links[name]
	switch {
	case !ok:
		return "no such interface"
	case l.Kind != "port":
		return "not a physical port"
	case f.Management[name]:
		return "the management port"
	case f.Used[name] != "":
		return "used by the Proxmox network configuration (" + f.Used[name] + ")"
	case ours[name]:
		return ""
	case l.Master != "":
		return "part of " + l.Master
	case l.Global > 0:
		return "has an address"
	}
	return ""
}

// Owned returns the ports a model owns: bond members and devices of networks that are ports.
func (m Model) Owned(f Facts) map[string]bool {
	out := map[string]bool{}
	for _, b := range m.Bonds {
		for _, p := range b.Ports {
			out[p] = true
		}
	}
	for _, n := range m.Networks {
		if l, ok := f.Links[n.Device]; ok && l.Kind == "port" && !f.Management[n.Device] {
			out[n.Device] = true
		}
	}
	return out
}

// Links are the interfaces a model creates: its bonds and its VLAN interfaces. Only these may exist already
// when the model is applied, and only these does a revert or a removal delete.
func (m Model) Links() map[string]bool {
	out := map[string]bool{}
	for _, b := range m.Bonds {
		out[b.Name] = true
	}
	for _, n := range m.Networks {
		if n.VLAN > 0 {
			out[n.Link()] = true
		}
	}
	return out
}

// Validate checks the model against the host. ours are the ports and addresses of the current model, which a
// new model may keep.
func (m Model) Validate(f Facts, cur Model) error {
	if m.Name != "" && !nameRe.MatchString(m.Name) {
		return bad("the NAS name is 1 to 15 lower-case letters, digits and hyphens")
	}
	if len(m.Networks) > maxNetworks || len(m.Bonds) > 10 {
		return bad("at most %d networks and 10 bonds", maxNetworks)
	}
	if (m.Exclusive || m.Multichannel || m.Name != "") && len(m.Networks) == 0 {
		return bad("the NAS name and the service settings need a NAS network")
	}
	ours := cur.Owned(f)
	ourLinks := cur.Links()
	ourAddr := map[netip.Addr]bool{}
	for _, n := range cur.Networks {
		if p, err := netip.ParsePrefix(n.Address); err == nil {
			ourAddr[p.Addr()] = true
		}
	}
	member := map[string]string{}
	bonds := map[string]bool{}
	for _, b := range m.Bonds {
		if !bondRe.MatchString(b.Name) || bonds[b.Name] {
			return bad("a bond is named anabond0 to anabond9, each once")
		}
		bonds[b.Name] = true
		if _, ok := f.Links[b.Name]; ok && !ourLinks[b.Name] {
			return bad("%s already exists on the host and is not a bond of anaNAS", b.Name)
		}
		if b.Mode != "active-backup" && b.Mode != "802.3ad" {
			return bad("the bond mode is active-backup or 802.3ad")
		}
		if len(b.Ports) < 2 || len(b.Ports) > 8 {
			return bad("a bond has two to eight ports")
		}
		for _, p := range b.Ports {
			if !ifnameRe.MatchString(p) {
				return bad("invalid port name")
			}
			if member[p] != "" {
				return bad("port %s is in two bonds", p)
			}
			if why := f.Spare(p, ours); why != "" {
				return bad("port %s cannot be used: %s", p, why)
			}
			member[p] = b.Name
		}
	}
	ids := map[string]bool{}
	links := map[string]bool{}
	untagged := map[string]bool{}
	var subnets []netip.Prefix
	for _, n := range m.Networks {
		if !idRe.MatchString(n.ID) || ids[n.ID] {
			return bad("a network id is 1 to 16 lower-case letters, digits and hyphens, each once")
		}
		ids[n.ID] = true
		if !ifnameRe.MatchString(n.Device) || n.VLAN < 0 || n.VLAN > 4094 {
			return bad("network %s: invalid device or VLAN", n.ID)
		}
		link := n.Link()
		if len(link) > 15 || links[link] {
			return bad("network %s: the interface %s is too long or used twice", n.ID, link)
		}
		links[link] = true
		if n.VLAN > 0 {
			// A VLAN interface someone else made (management on vmbr0.20, say) is never adopted: its sysctls and
			// MTU would change, and a revert would delete it.
			if _, ok := f.Links[link]; ok && !ourLinks[link] {
				return bad("network %s: %s already exists on the host and was not made by anaNAS", n.ID, link)
			}
			if f.Used[link] != "" {
				return bad("network %s: %s is in the Proxmox network configuration", n.ID, link)
			}
		}
		if member[n.Device] != "" {
			return bad("network %s: port %s is in %s, use the bond", n.ID, n.Device, member[n.Device])
		}
		owned := bonds[n.Device]
		if !owned {
			l, ok := f.Links[n.Device]
			switch {
			case !ok:
				return bad("network %s: no interface %s", n.ID, n.Device)
			case n.Device == f.AgentDevice:
				return bad("network %s: %s is the agent channel", n.ID, n.Device)
			case l.Kind == "bridge" || (l.Kind == "port" && f.Management[n.Device] && l.Master == ""):
				// Shared with Proxmox: only an extra address, or a VLAN interface of our own on it.
				if n.VLAN == 0 && (n.DHCP || n.MTU != 0) {
					return bad("network %s: %s belongs to Proxmox, it takes only an extra static address", n.ID, n.Device)
				}
				if n.VLAN > 0 && l.VLANFiltering {
					return bad("network %s: %s is VLAN-aware, a VLAN on it would change the bridge", n.ID, n.Device)
				}
				if n.VLAN > 0 && n.MTU > l.MTU {
					return bad("network %s: the MTU is above the %d of %s", n.ID, l.MTU, n.Device)
				}
			default:
				if why := f.Spare(n.Device, ours); why != "" {
					return bad("network %s: %s cannot be used: %s", n.ID, n.Device, why)
				}
				owned = true
			}
		}
		if n.VLAN == 0 {
			if untagged[n.Device] {
				return bad("network %s: %s has two untagged networks", n.ID, n.Device)
			}
			untagged[n.Device] = true
		}
		if n.MTU != 0 && (n.MTU < 1280 || n.MTU > 9000) {
			return bad("network %s: the MTU is 1280 to 9000", n.ID)
		}
		if n.MTU > 1500 && !owned {
			return bad("network %s: a jumbo MTU needs a spare port or a bond", n.ID)
		}
		var target netip.Addr
		if n.CheckTarget != "" {
			a, err := netip.ParseAddr(n.CheckTarget)
			if err != nil || !a.Is4() || !a.IsGlobalUnicast() {
				return bad("network %s: the check target is an IPv4 address", n.ID)
			}
			target = a
		} else if n.MTU > 1500 {
			return bad("network %s: a jumbo MTU needs a check target that must carry it", n.ID)
		}
		if n.DHCP {
			if n.Address != "" || n.Gateway != "" {
				return bad("network %s: DHCP takes no address or gateway", n.ID)
			}
			continue
		}
		p, err := netip.ParsePrefix(n.Address)
		a := p.Addr()
		if err != nil || !a.Is4() || p.Bits() < 8 || p.Bits() > 30 || !a.IsGlobalUnicast() ||
			a == p.Masked().Addr() || a == lastAddr(p) {
			return bad("network %s: the address is an IPv4 host address with a prefix of 8 to 30", n.ID)
		}
		if l, ok := f.Addresses[a]; ok && !ourAddr[a] {
			return bad("network %s: %s is already an address of this host (%s)", n.ID, a, l)
		}
		for _, s := range subnets {
			if s.Overlaps(p) {
				return bad("network %s: its subnet overlaps another NAS network", n.ID)
			}
		}
		if f.AgentDevice != "" {
			if _, ok := f.overlaps(p, f.AgentDevice); ok {
				return bad("network %s: its subnet overlaps the agent channel", n.ID)
			}
			for addr, l := range f.Addresses {
				if l == f.AgentDevice && p.Contains(addr) {
					return bad("network %s: its subnet is the agent channel", n.ID)
				}
			}
		}
		subnets = append(subnets, p.Masked())
		if target.IsValid() && !p.Contains(target) && n.Gateway == "" {
			return bad("network %s: the check target is outside the network and there is no gateway", n.ID)
		}
		if n.Gateway != "" {
			g, err := netip.ParseAddr(n.Gateway)
			if err != nil || !p.Contains(g) || g == a {
				return bad("network %s: the gateway is another address of the network", n.ID)
			}
		}
	}
	for _, b := range m.Bonds {
		used := false
		for _, n := range m.Networks {
			used = used || n.Device == b.Name
		}
		if !used {
			return bad("bond %s carries no network", b.Name)
		}
	}
	return nil
}

func lastAddr(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().As4()
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	v |= 1<<(32-p.Bits()) - 1
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// Step is one piece of host state with the commands that make and remove it. Applying a model removes the
// steps of the old plan whose key the new plan lacks and adds the new ones the old plan lacks, so an
// unchanged address is never touched. A command whose program starts with "-" may fail.
type Step struct {
	Key string
	Add [][]string
	Del [][]string
	// Creates is the interface the step makes with "ip link add" (a bond or a VLAN interface). That command may
	// find it already there ("File exists") only when the model that owns it is the one on the host.
	Creates string
}

// Plan renders the model as steps, in the order they are added (removal runs in reverse).
func Plan(m Model, f Facts) []Step {
	var s []Step
	add := func(key string, add, del [][]string) { s = append(s, Step{Key: key, Add: add, Del: del}) }
	creates := func(link string) { s[len(s)-1].Creates = link }
	ip := func(a ...string) []string { return append([]string{"ip"}, a...) }
	opt := func(a ...string) []string { return append([]string{"-ip"}, a...) }
	sysctl := func(link, k, v string) []string {
		return []string{"sysctl", "-q", "-w", "net/ipv4/conf/" + link + "/" + k + "=" + v}
	}
	ownedLink := func(link string) {
		// Each address answers ARP only on its own port, so two ports in one subnet do not take each other's
		// traffic.
		add("arp "+link, [][]string{sysctl(link, "arp_ignore", "1"), sysctl(link, "arp_announce", "2")}, nil)
	}
	mtu := map[string]int{}
	for _, n := range m.Networks {
		if n.MTU > mtu[n.Device] {
			mtu[n.Device] = n.MTU
		}
	}
	for _, b := range m.Bonds {
		key := "bond " + b.Name + " " + b.Mode + " " + strings.Join(b.Ports, ",")
		cmds := [][]string{ip("link", "add", b.Name, "type", "bond", "mode", b.Mode, "miimon", "100")}
		for _, p := range b.Ports {
			cmds = append(cmds, ip("link", "set", "dev", p, "down"), ip("link", "set", "dev", p, "master", b.Name))
		}
		cmds = append(cmds, ip("link", "set", "dev", b.Name, "up"))
		del := [][]string{opt("link", "del", b.Name)}
		for _, p := range b.Ports {
			del = append(del, opt("link", "set", "dev", p, "down"))
		}
		add(key, cmds, del)
		creates(b.Name)
		ownedLink(b.Name)
	}
	ports := map[string]bool{}
	for _, n := range m.Networks {
		l := f.Links[n.Device]
		if l.Kind == "port" && !f.Management[n.Device] && !ports[n.Device] {
			ports[n.Device] = true
			add("port "+n.Device, [][]string{ip("link", "set", "dev", n.Device, "up")},
				[][]string{opt("-4", "addr", "flush", "dev", n.Device), opt("link", "set", "dev", n.Device, "down")})
			ownedLink(n.Device)
		}
	}
	for dev, v := range mtu {
		if v > 0 && (f.Links[dev].Kind == "port" && !f.Management[dev] || bondRe.MatchString(dev)) {
			add("mtu "+dev+" "+strconv.Itoa(v), [][]string{ip("link", "set", "dev", dev, "mtu", strconv.Itoa(v))},
				[][]string{opt("link", "set", "dev", dev, "mtu", "1500")})
		}
	}
	for i, n := range m.Networks {
		link := n.Link()
		if n.VLAN > 0 {
			add("vlan "+link, [][]string{ip("link", "add", "link", n.Device, "name", link, "type", "vlan", "id", strconv.Itoa(n.VLAN)),
				ip("link", "set", "dev", link, "up")}, [][]string{opt("link", "del", link)})
			creates(link)
			ownedLink(link)
			if n.MTU > 0 {
				add("mtu "+link+" "+strconv.Itoa(n.MTU), [][]string{ip("link", "set", "dev", link, "mtu", strconv.Itoa(n.MTU))}, nil)
			}
		}
		table, prio := strconv.Itoa(TableBase+i), strconv.Itoa(TableBase+i)
		if n.DHCP {
			unit := DHCPUnit(link)
			add("dhcp "+link+" "+table, [][]string{
				{"-systemctl", "reset-failed", unit + ".service"},
				{"systemd-run", "--unit=" + unit, "--property=Restart=on-failure", "--property=RestartSec=10",
					"/usr/sbin/dhclient", "-d", "-4", "-sf", DHCPHook, "-pf", "/run/dhclient-" + unit + ".pid",
					"-lf", "/var/lib/dhcp/dhclient-" + unit + ".leases", link},
			}, [][]string{{"-systemctl", "stop", unit + ".service"}, opt("-4", "addr", "flush", "dev", link),
				opt("rule", "del", "priority", prio), opt("route", "flush", "table", table)})
			continue
		}
		p := netip.MustParsePrefix(n.Address)
		add("addr "+p.String()+" "+link, [][]string{ip("addr", "replace", p.String(), "dev", link, "noprefixroute")},
			[][]string{opt("addr", "del", p.String(), "dev", link)})
		key := "route " + p.String() + " " + link + " " + table + " " + n.Gateway
		routes := [][]string{opt("rule", "del", "priority", prio), ip("rule", "add", "from", p.Addr().String(), "lookup", table, "priority", prio),
			ip("route", "replace", p.Masked().String(), "dev", link, "src", p.Addr().String(), "table", table)}
		if n.Gateway != "" {
			routes = append(routes, ip("route", "replace", "default", "via", n.Gateway, "dev", link, "table", table))
		}
		add(key, routes, [][]string{opt("rule", "del", "priority", prio), opt("route", "flush", "table", table)})
	}
	return s
}

// DHCPUnit is the transient unit that runs the DHCP client of a link.
func DHCPUnit(link string) string { return "ananas-dhcp-" + link }

// DHCPHook is the dhclient script: the agent binary under another name (see HookMain).
const DHCPHook = "/opt/ananas/bin/ananas-dhcp-hook"

// Addresses are the static NAS addresses of the model.
func (m Model) Addresses() []string {
	var out []string
	for _, n := range m.Networks {
		if p, err := netip.ParsePrefix(n.Address); err == nil {
			out = append(out, p.Addr().String())
		}
	}
	return out
}

func (m Model) hasDHCP() bool {
	for _, n := range m.Networks {
		if n.DHCP {
			return true
		}
	}
	return false
}

func (m Model) String() string {
	return fmt.Sprintf("%d networks, %d bonds, name %q", len(m.Networks), len(m.Bonds), m.Name)
}
