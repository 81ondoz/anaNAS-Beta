// SPDX-License-Identifier: AGPL-3.0-only

package net

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
)

// The NAS name on the local network: ananas-mdns.service runs "ananas-agent mdns", a small responder
// that answers multicast DNS (RFC 6762) for <name>.local and LLMNR (RFC 4795) for <name>, each on a NAS link only
// and only with that link's NAS address. Avahi keeps the host's own name and announces the services; it cannot
// publish a second name for addresses of the host's own links (its reverse records collide), and wsdd2 would
// answer LLMNR with every address of the link, the management address included.

// MDNSConf is the responder's configuration, written by the agent and handed to the unprivileged service as a
// systemd credential.
const MDNSConf = "/etc/ananas/net/mdns.json"

// MDNSUnit is the responder's service.
const MDNSUnit = "ananas-mdns.service"

// MDNSConfig names the NAS name and, per link, the address it answers with ("" for a DHCP link: whatever IPv4
// address the link has).
type MDNSConfig struct {
	Name  string     `json:"name"`
	Links []MDNSLink `json:"links"`
}

// MDNSLink is one NAS link of the responder.
type MDNSLink struct {
	Link    string `json:"link"`
	Address string `json:"address,omitempty"`
}

// mdnsConfig is the responder's configuration for a model; ok is false when there is nothing to answer.
func mdnsConfig(m Model) (MDNSConfig, bool) {
	c := MDNSConfig{Name: m.Name, Links: []MDNSLink{}}
	for _, n := range m.Networks {
		l := MDNSLink{Link: n.Link()}
		if !n.DHCP {
			p, err := netip.ParsePrefix(n.Address)
			if err != nil {
				continue
			}
			l.Address = p.Addr().String()
		}
		c.Links = append(c.Links, l)
	}
	return c, m.Name != "" && len(c.Links) > 0
}

// ParseMDNSConfig reads and checks the responder's configuration.
func ParseMDNSConfig(data []byte) (MDNSConfig, error) {
	var c MDNSConfig
	if err := json.Unmarshal(data, &c); err != nil {
		return c, err
	}
	if !hostLabel(c.Name) || len(c.Links) == 0 {
		return c, errors.New("the configuration needs a valid name and at least one link")
	}
	for _, l := range c.Links {
		if l.Link == "" || len(l.Link) > 15 {
			return c, errors.New("invalid link name")
		}
		if l.Address != "" {
			if a, err := netip.ParseAddr(l.Address); err != nil || !a.Is4() {
				return c, errors.New("invalid address")
			}
		}
	}
	return c, nil
}

// hostLabel accepts one DNS label of letters, digits and inner hyphens (the NAS name of the model).
func hostLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// AnswerAddrs picks the addresses to answer with on a link: the configured NAS address when the link carries it,
// every IPv4 address of a DHCP link; never another address of the link (the management address on a shared
// port), and nothing on a link that is not a NAS link.
func (c MDNSConfig) AnswerAddrs(link string, have []netip.Addr) []netip.Addr {
	var out []netip.Addr
	for _, l := range c.Links {
		if l.Link != link {
			continue
		}
		for _, a := range have {
			if a.Is4() && !a.IsLoopback() && (l.Address == "" || a.String() == l.Address) && !containsAddr(out, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

func containsAddr(l []netip.Addr, a netip.Addr) bool {
	for _, x := range l {
		if x == a {
			return true
		}
	}
	return false
}

const (
	dnsTypeA    = 1
	dnsTypeANY  = 255
	dnsClassIN  = 1
	dnsClassANY = 255
	// MDNSPort and LLMNRPort are the UDP ports of the two protocols.
	MDNSPort  = 5353
	LLMNRPort = 5355
	mdnsTTL   = 120 // RFC 6762 section 10: host records
	llmnrTTL  = 30  // RFC 4795 section 2.8 suggests 30 s
	// legacyTTL caps the TTL of a reply to a one-shot query (RFC 6762 section 6.7).
	legacyTTL = 10
)

var errPacket = errors.New("malformed packet")

type question struct {
	name  string // lower case, without the final dot
	qtype uint16
	class uint16 // without the unicast-response bit
	raw   []byte // the question as it was sent (name uncompressed), for the echo in a reply
}

// readName reads a domain name at off, following compression pointers (only backwards, at most 16, so a loop
// or a forward reference cannot keep it busy); it returns the lower-case name and the offset after it.
func readName(p []byte, off int) (string, int, error) {
	var labels []string
	end := -1
	total := 0
	for jumps := 0; ; {
		if off >= len(p) {
			return "", 0, errPacket
		}
		n := int(p[off])
		switch {
		case n == 0:
			if end < 0 {
				end = off + 1
			}
			return strings.Join(labels, "."), end, nil
		case n&0xc0 == 0xc0:
			if off+1 >= len(p) || jumps >= 16 {
				return "", 0, errPacket
			}
			ptr := int(binary.BigEndian.Uint16(p[off:]) & 0x3fff)
			if ptr >= off {
				return "", 0, errPacket
			}
			if end < 0 {
				end = off + 2
			}
			off = ptr
			jumps++
		case n&0xc0 != 0:
			return "", 0, errPacket
		default:
			if off+1+n > len(p) {
				return "", 0, errPacket
			}
			total += n + 1
			if total > 255 {
				return "", 0, errPacket
			}
			labels = append(labels, strings.ToLower(string(p[off+1:off+1+n])))
			off += 1 + n
		}
	}
}

// encodeName writes a name as uncompressed labels.
func encodeName(name string) []byte {
	var b []byte
	for _, l := range strings.Split(name, ".") {
		b = append(b, byte(len(l)))
		b = append(b, l...)
	}
	return append(b, 0)
}

// parseQuery reads the header and the questions of a query; responses and other opcodes are refused.
func parseQuery(p []byte) (id, flags uint16, qs []question, err error) {
	if len(p) < 12 {
		return 0, 0, nil, errPacket
	}
	id, flags = binary.BigEndian.Uint16(p[0:]), binary.BigEndian.Uint16(p[2:])
	if flags&0x8000 != 0 || flags&0x7800 != 0 { // a response, or an opcode other than a standard query
		return 0, 0, nil, errPacket
	}
	qd := int(binary.BigEndian.Uint16(p[4:]))
	if qd == 0 || qd > 32 {
		return 0, 0, nil, errPacket
	}
	off := 12
	for range qd {
		name, next, err := readName(p, off)
		if err != nil || next+4 > len(p) {
			return 0, 0, nil, errPacket
		}
		q := question{name: name, qtype: binary.BigEndian.Uint16(p[next:]), class: binary.BigEndian.Uint16(p[next+2:]) & 0x7fff}
		q.raw = append(encodeName(name), p[next:next+4]...)
		qs = append(qs, q)
		off = next + 4
	}
	return id, flags, qs, nil
}

func (q question) wantsA(names ...string) bool {
	if q.qtype != dnsTypeA && q.qtype != dnsTypeANY || q.class != dnsClassIN && q.class != dnsClassANY {
		return false
	}
	for _, n := range names {
		if q.name == n {
			return true
		}
	}
	return false
}

func appendA(b []byte, name string, class uint16, ttl uint32, a netip.Addr) []byte {
	b = append(b, encodeName(name)...)
	b = binary.BigEndian.AppendUint16(b, dnsTypeA)
	b = binary.BigEndian.AppendUint16(b, class)
	b = binary.BigEndian.AppendUint32(b, ttl)
	b = binary.BigEndian.AppendUint16(b, 4)
	v := a.As4()
	return append(b, v[:]...)
}

func header(id, flags uint16, qd, an int) []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint16(b[0:], id)
	binary.BigEndian.PutUint16(b[2:], flags)
	binary.BigEndian.PutUint16(b[4:], uint16(qd))
	binary.BigEndian.PutUint16(b[6:], uint16(an))
	return b
}

// MDNSReply answers an mDNS query for <name>.local with addrs; legacy is a query from a port other than 5353
// (a one-shot resolver, answered by unicast with its id and question). nil means no answer.
func MDNSReply(c MDNSConfig, p []byte, addrs []netip.Addr, legacy bool) []byte {
	if len(addrs) == 0 {
		return nil
	}
	id, _, qs, err := parseQuery(p)
	if err != nil {
		return nil
	}
	full := strings.ToLower(c.Name) + ".local"
	var match *question
	for i := range qs {
		if qs[i].wantsA(full) {
			match = &qs[i]
			break
		}
	}
	if match == nil {
		return nil
	}
	if !legacy {
		return MDNSAnnounce(c, addrs, mdnsTTL)
	}
	b := append(header(id, 0x8400, 1, len(addrs)), match.raw...)
	for _, a := range addrs {
		b = appendA(b, full, dnsClassIN, legacyTTL, a)
	}
	return b
}

// MDNSAnnounce is an unsolicited multicast response with the A records of the name (ttl 0 says goodbye).
func MDNSAnnounce(c MDNSConfig, addrs []netip.Addr, ttl uint32) []byte {
	full := strings.ToLower(c.Name) + ".local"
	b := header(0, 0x8400, 0, len(addrs))
	for _, a := range addrs {
		b = appendA(b, full, dnsClassIN|0x8000, ttl, a) // the cache-flush bit: these are all the addresses
	}
	return b
}

// LLMNRReply answers an LLMNR query for <name> (or <name>.local) with addrs, by unicast to the sender.
func LLMNRReply(c MDNSConfig, p []byte, addrs []netip.Addr) []byte {
	if len(addrs) == 0 {
		return nil
	}
	id, flags, qs, err := parseQuery(p)
	if err != nil || len(qs) != 1 || flags&0x0200 != 0 { // RFC 4795: one question; a truncated query is ignored
		return nil
	}
	short := strings.ToLower(c.Name)
	if !qs[0].wantsA(short, short+".local") {
		return nil
	}
	b := append(header(id, 0x8000, 1, len(addrs)), qs[0].raw...)
	for _, a := range addrs {
		b = appendA(b, qs[0].name, dnsClassIN, llmnrTTL, a)
	}
	return b
}

// FromLink reports whether a query from src may be answered on a link with the given subnets: only a sender on
// the link itself (one of its subnets, or an IPv4 link-local address), as RFC 6762 section 11 asks, so a query
// sent from elsewhere never learns the NAS address.
func FromLink(src netip.Addr, subnets []netip.Prefix) bool {
	src = src.Unmap()
	if !src.Is4() || src.IsUnspecified() || src.IsLoopback() || src.IsMulticast() {
		return false
	}
	if src.IsLinkLocalUnicast() {
		return true
	}
	for _, s := range subnets {
		if s.Contains(src) {
			return true
		}
	}
	return false
}
