// SPDX-License-Identifier: AGPL-3.0-only

package net

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net/netip"
	"strings"
	"testing"
)

var (
	mgmt   = netip.MustParseAddr("192.168.10.200")
	nasLAN = netip.MustParseAddr("192.168.10.230")
	leased = netip.MustParseAddr("10.22.0.105")
)

func testConf() MDNSConfig {
	c, _ := mdnsConfig(Model{Name: "Nas", Networks: []Network{
		{ID: "lan", Device: "vmbr0", Address: "192.168.10.230/24"},
		{ID: "v31", Device: "anabond0", VLAN: 31, DHCP: true},
	}})
	return c
}

// query builds a DNS query with one question per name.
func query(id uint16, flags uint16, qtype, class uint16, names ...string) []byte {
	b := header(id, flags, len(names), 0)
	for _, n := range names {
		b = append(b, encodeName(n)...)
		b = binary.BigEndian.AppendUint16(b, qtype)
		b = binary.BigEndian.AppendUint16(b, class)
	}
	return b
}

// answers reads the A records of a reply: name, class and address of each.
func dnsAnswers(t *testing.T, p []byte) (id uint16, qd int, got []string) {
	t.Helper()
	if len(p) < 12 || binary.BigEndian.Uint16(p[2:])&0x8000 == 0 {
		t.Fatalf("not a response: %x", p)
	}
	id, qd = binary.BigEndian.Uint16(p), int(binary.BigEndian.Uint16(p[4:]))
	an := int(binary.BigEndian.Uint16(p[6:]))
	off := 12
	for range qd {
		_, next, err := readName(p, off)
		if err != nil {
			t.Fatal(err)
		}
		off = next + 4
	}
	for range an {
		name, next, err := readName(p, off)
		if err != nil {
			t.Fatal(err)
		}
		class, ttl := binary.BigEndian.Uint16(p[next+2:]), binary.BigEndian.Uint32(p[next+4:])
		a, _ := netip.AddrFromSlice(p[next+10 : next+14])
		got = append(got, fmt.Sprintf("%s/%d/%s/%d", name, class>>15, a, ttl))
		off = next + 14
	}
	return id, qd, got
}

func TestMDNSConfigFromModel(t *testing.T) {
	c, ok := mdnsConfig(Model{Name: "nas", Networks: []Network{{ID: "a", Device: "vmbr0", VLAN: 30, Address: "10.30.0.1/24"}, {ID: "b", Device: "ens19", DHCP: true}}})
	if !ok || c.Name != "nas" || len(c.Links) != 2 || c.Links[0] != (MDNSLink{Link: "vmbr0.30", Address: "10.30.0.1"}) || c.Links[1] != (MDNSLink{Link: "ens19"}) {
		t.Fatalf("%+v %v", c, ok)
	}
	if _, ok := mdnsConfig(Model{Networks: c2n(c)}); ok {
		t.Error("no name: nothing to answer")
	}
	if _, ok := mdnsConfig(Model{Name: "nas"}); ok {
		t.Error("no network: nothing to answer")
	}
	files := ServiceFiles(Model{Name: "nas", Networks: []Network{{ID: "b", Device: "ens19", DHCP: true}}}, nil)
	if !strings.Contains(files[MDNSConf], `"link": "ens19"`) || files[AvahiService] == "" || strings.Contains(files[AvahiHosts], "nas") {
		t.Fatalf("a DHCP-only model: %v", files)
	}
	if _, err := ParseMDNSConfig([]byte(files[MDNSConf])); err != nil {
		t.Fatalf("the rendered configuration does not parse: %v", err)
	}
}

func c2n(MDNSConfig) []Network { return []Network{{ID: "a", Device: "vmbr0", Address: "10.0.0.1/24"}} }

func TestParseMDNSConfigRefusesBadInput(t *testing.T) {
	for _, doc := range []string{
		``, `{}`, `{"name":"nas","links":[]}`, `{"name":"-nas","links":[{"link":"eth0"}]}`,
		`{"name":"nas.local","links":[{"link":"eth0"}]}`, `{"name":"n\u0000s","links":[{"link":"eth0"}]}`,
		`{"name":"` + strings.Repeat("a", 64) + `","links":[{"link":"eth0"}]}`,
		`{"name":"nas","links":[{"link":""}]}`, `{"name":"nas","links":[{"link":"a-very-long-interface"}]}`,
		`{"name":"nas","links":[{"link":"eth0","address":"fe80::1"}]}`, `{"name":"nas","links":[{"link":"eth0","address":"1.2.3"}]}`,
	} {
		if _, err := ParseMDNSConfig([]byte(doc)); err == nil {
			t.Errorf("accepted %s", doc)
		}
	}
}

func TestAnswerAddrsNeverGivesTheManagementAddress(t *testing.T) {
	c := testConf()
	if got := c.AnswerAddrs("vmbr0", []netip.Addr{mgmt, nasLAN}); len(got) != 1 || got[0] != nasLAN {
		t.Fatalf("shared management port: %v", got)
	}
	if got := c.AnswerAddrs("vmbr0", []netip.Addr{mgmt}); len(got) != 0 {
		t.Fatalf("the NAS address is gone from the link: %v", got)
	}
	if got := c.AnswerAddrs("anabond0.31", []netip.Addr{leased, netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("fe80::1")}); len(got) != 1 || got[0] != leased {
		t.Fatalf("DHCP link: %v", got)
	}
	if got := c.AnswerAddrs("vmbr1", []netip.Addr{nasLAN}); len(got) != 0 {
		t.Fatalf("not a NAS link (the agent channel): %v", got)
	}
}

func TestMDNSReplyAnswersTheNameOnly(t *testing.T) {
	c, addrs := testConf(), []netip.Addr{nasLAN}
	// A multicast query: ID 0, no question, the cache-flush bit, TTL 120.
	b := MDNSReply(c, query(0, 0, dnsTypeA, dnsClassIN|0x8000, "_smb._tcp.local", "NAS.Local"), addrs, false)
	id, qd, got := dnsAnswers(t, b)
	if id != 0 || qd != 0 || len(got) != 1 || got[0] != "nas.local/1/192.168.10.230/120" {
		t.Fatalf("multicast reply: %d %d %v", id, qd, got)
	}
	// A one-shot query from another port: its id, its question, no cache flush, TTL 10.
	b = MDNSReply(c, query(0x4242, 0x0100, dnsTypeANY, dnsClassIN, "nas.local"), addrs, true)
	id, qd, got = dnsAnswers(t, b)
	if id != 0x4242 || qd != 1 || len(got) != 1 || got[0] != "nas.local/0/192.168.10.230/10" {
		t.Fatalf("legacy reply: %x %d %v", id, qd, got)
	}
	for name, p := range map[string][]byte{
		"another name":            query(0, 0, dnsTypeA, dnsClassIN, "pve.local"),
		"the name without .local": query(0, 0, dnsTypeA, dnsClassIN, "nas"),
		"AAAA":                    query(0, 0, 28, dnsClassIN, "nas.local"),
		"class CH":                query(0, 0, dnsTypeA, 3, "nas.local"),
		"a response":              query(0, 0x8400, dnsTypeA, dnsClassIN, "nas.local"),
		"opcode 4 (notify)":       query(0, 0x2000, dnsTypeA, dnsClassIN, "nas.local"),
	} {
		if b := MDNSReply(c, p, addrs, false); b != nil {
			t.Errorf("%s answered", name)
		}
	}
	if b := MDNSReply(c, query(0, 0, dnsTypeA, dnsClassIN, "nas.local"), nil, false); b != nil {
		t.Error("answered with no address on the link")
	}
}

func TestMDNSAnnounceAndGoodbye(t *testing.T) {
	_, _, got := dnsAnswers(t, MDNSAnnounce(testConf(), []netip.Addr{nasLAN}, 0))
	if len(got) != 1 || got[0] != "nas.local/1/192.168.10.230/0" {
		t.Fatal(got)
	}
}

func TestLLMNRReply(t *testing.T) {
	c, addrs := testConf(), []netip.Addr{nasLAN}
	for _, name := range []string{"NAS", "nas.local"} {
		b := LLMNRReply(c, query(0x1234, 0, dnsTypeA, dnsClassIN, name), addrs)
		id, qd, got := dnsAnswers(t, b)
		if id != 0x1234 || qd != 1 || len(got) != 1 || got[0] != strings.ToLower(name)+"/0/192.168.10.230/30" {
			t.Fatalf("%s: %x %d %v", name, id, qd, got)
		}
		if !bytes.Equal(b[12:12+len(encodeName(strings.ToLower(name)))], encodeName(strings.ToLower(name))) {
			t.Errorf("%s: the question is not echoed", name)
		}
	}
	for what, p := range map[string][]byte{
		"two questions": query(1, 0, dnsTypeA, dnsClassIN, "nas", "nas"),
		"truncated":     query(1, 0x0200, dnsTypeA, dnsClassIN, "nas"),
		"another name":  query(1, 0, dnsTypeA, dnsClassIN, "pve"),
		"a response":    query(1, 0x8000, dnsTypeA, dnsClassIN, "nas"),
	} {
		if b := LLMNRReply(c, p, addrs); b != nil {
			t.Errorf("%s answered", what)
		}
	}
}

func TestMalformedPacketsAreIgnored(t *testing.T) {
	c, addrs := testConf(), []netip.Addr{nasLAN}
	good := query(0, 0, dnsTypeA, dnsClassIN, "nas.local")
	loop := append(header(0, 0, 1, 0), 0xc0, 12, 0, 1, 0, 1) // a pointer to itself
	forward := append(header(0, 0, 1, 0), 0xc0, 20, 0, 1, 0, 1, 0, 0, 3, 'n', 'a', 's', 0)
	long := header(0, 0, 1, 0)
	for range 5 {
		long = append(long, 63)
		long = append(long, bytes.Repeat([]byte{'a'}, 63)...)
	}
	long = append(long, 0, 0, 1, 0, 1)
	// Question k is a pointer to question k-1, the first is "nas": the 18th takes 17 jumps.
	chain := append(header(0, 0, 18, 0), 3, 'n', 'a', 's', 0, 0, 1, 0, 1)
	for prev := 12; len(chain) < 12+9+17*6; {
		at := len(chain)
		chain = append(chain, 0xc0, byte(prev), 0, 1, 0, 1)
		prev = at
	}
	for name, p := range map[string][]byte{
		"empty": nil, "short header": good[:11], "cut in the name": good[:16], "cut in the type": good[:len(good)-2],
		"pointer loop": loop, "forward pointer": forward, "name over 255": long, "too many jumps": chain,
		"label type 0x40":    append(header(0, 0, 1, 0), 0x40, 0, 0, 1, 0, 1),
		"no question":        header(0, 0, 0, 0),
		"33 questions":       header(0, 0, 33, 0),
		"label past the end": append(header(0, 0, 1, 0), 9, 'n', 'a', 's'),
	} {
		if b := MDNSReply(c, p, addrs, true); b != nil {
			t.Errorf("mDNS answered %s", name)
		}
		if b := LLMNRReply(c, p, addrs); b != nil {
			t.Errorf("LLMNR answered %s", name)
		}
	}
	// A compressed question that is well formed is answered.
	comp := query(0, 0, dnsTypeA, dnsClassIN, "x.local")
	comp = append(comp, 3, 'n', 'a', 's', 0xc0, 14, 0, 1, 0, 1)
	binary.BigEndian.PutUint16(comp[4:], 2)
	if b := MDNSReply(c, comp, addrs, false); b == nil {
		t.Error("a compressed second question was not answered")
	}
}

// The responder answers only senders on the link (RFC 6762 section 11,).
func TestFromLinkAcceptsOnlySendersOnTheLink(t *testing.T) {
	subnets := []netip.Prefix{netip.MustParsePrefix("10.30.0.0/24"), netip.MustParsePrefix("192.168.10.0/24")}
	for _, a := range []string{"10.30.0.9", "192.168.10.50", "169.254.10.1", "::ffff:10.30.0.9"} {
		if !FromLink(netip.MustParseAddr(a), subnets) {
			t.Errorf("%s refused", a)
		}
	}
	for _, a := range []string{"10.31.0.9", "8.8.8.8", "0.0.0.0", "127.0.0.1", "224.0.0.251", "fe80::1", "2001:db8::1"} {
		if FromLink(netip.MustParseAddr(a), subnets) {
			t.Errorf("%s answered", a)
		}
	}
	if FromLink(netip.MustParseAddr("10.30.0.9"), nil) {
		t.Error("answered on a link with no subnet")
	}
}
