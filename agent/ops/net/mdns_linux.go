// SPDX-License-Identifier: AGPL-3.0-only

package net

import (
	"context"
	"errors"
	stdnet "net"
	"net/netip"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// ipMulticastAll is IP_MULTICAST_ALL of linux/in.h (not in package syscall).
const ipMulticastAll = 49

var (
	mdnsGroup  = netip.MustParseAddr("224.0.0.251")
	llmnrGroup = netip.MustParseAddr("224.0.0.252")
)

// responderSocket is a UDP socket bound to a multicast group (so it never takes a unicast datagram meant for
// Avahi on the same port) that reports the interface of every datagram.
type responderSocket struct {
	conn  *stdnet.UDPConn
	group netip.Addr
	port  int
}

func setOpts(fd int, ttl int) error {
	for _, o := range []struct{ level, opt, v int }{
		{syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1}, // Avahi (5353) binds the same port
		{syscall.IPPROTO_IP, syscall.IP_PKTINFO, 1},
		{syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, ttl},
		{syscall.IPPROTO_IP, syscall.IP_MULTICAST_LOOP, 1}, // the host's own Avahi hears the answers too
		{syscall.IPPROTO_IP, ipMulticastAll, 0},            // only the groups joined here, on the links joined here
	} {
		if err := syscall.SetsockoptInt(fd, o.level, o.opt, o.v); err != nil {
			return err
		}
	}
	return nil
}

func openResponder(ctx context.Context, group netip.Addr, port, ttl int) (*responderSocket, error) {
	lc := stdnet.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) { serr = setOpts(int(fd), ttl) }); err != nil {
			return err
		}
		return serr
	}}
	pc, err := lc.ListenPacket(ctx, "udp4", netip.AddrPortFrom(group, uint16(port)).String())
	if err != nil {
		return nil, err
	}
	return &responderSocket{conn: pc.(*stdnet.UDPConn), group: group, port: port}, nil
}

func (s *responderSocket) join(ifindex int) error {
	rc, err := s.conn.SyscallConn()
	if err != nil {
		return err
	}
	var jerr error
	err = rc.Control(func(fd uintptr) {
		jerr = syscall.SetsockoptIPMreqn(int(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP,
			&syscall.IPMreqn{Multiaddr: s.group.As4(), Ifindex: int32(ifindex)})
	})
	if errors.Is(jerr, syscall.EADDRINUSE) {
		jerr = nil // joined already
	}
	return errors.Join(err, jerr)
}

// pktinfo is the control message that sends a datagram out of ifindex with src as its source address.
func pktinfo(ifindex int, src netip.Addr) []byte {
	b := make([]byte, syscall.CmsgSpace(syscall.SizeofInet4Pktinfo))
	h := (*syscall.Cmsghdr)(unsafe.Pointer(&b[0]))
	h.Level = syscall.IPPROTO_IP
	h.Type = syscall.IP_PKTINFO
	h.SetLen(syscall.CmsgLen(syscall.SizeofInet4Pktinfo))
	pi := (*syscall.Inet4Pktinfo)(unsafe.Pointer(&b[syscall.CmsgLen(0)]))
	pi.Ifindex = int32(ifindex)
	pi.Spec_dst = src.As4()
	return b
}

// arrival is the interface a datagram came in on, from its IP_PKTINFO control message.
func arrival(oob []byte) (int, bool) {
	msgs, err := syscall.ParseSocketControlMessage(oob)
	if err != nil {
		return 0, false
	}
	for _, m := range msgs {
		if m.Header.Level == syscall.IPPROTO_IP && m.Header.Type == syscall.IP_PKTINFO && len(m.Data) >= syscall.SizeofInet4Pktinfo {
			pi := (*syscall.Inet4Pktinfo)(unsafe.Pointer(&m.Data[0]))
			return int(pi.Ifindex), true
		}
	}
	return 0, false
}

// linkSubnets lists the IPv4 subnets of an interface.
func linkSubnets(ifi *stdnet.Interface) []netip.Prefix {
	addrs, err := ifi.Addrs()
	if err != nil {
		return nil
	}
	var out []netip.Prefix
	for _, a := range addrs {
		if n, ok := a.(*stdnet.IPNet); ok {
			bits, size := n.Mask.Size()
			if v, ok := netip.AddrFromSlice(n.IP); ok && v.Unmap().Is4() && (size == 32 || size == 128) {
				if size == 128 {
					bits -= 96
				}
				if p, err := v.Unmap().Prefix(bits); err == nil {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

// linkAddrs lists the IPv4 addresses of an interface.
func linkAddrs(ifi *stdnet.Interface) []netip.Addr {
	addrs, err := ifi.Addrs()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, a := range addrs {
		if n, ok := a.(*stdnet.IPNet); ok {
			if v, ok := netip.AddrFromSlice(n.IP); ok && v.Unmap().Is4() {
				out = append(out, v.Unmap())
			}
		}
	}
	return out
}

type responder struct {
	conf  MDNSConfig
	mdns  *responderSocket
	llmnr *responderSocket
	logf  func(string, ...any)
	mu    sync.Mutex
	links map[string]int       // joined links and their index
	last  map[int]time.Time    // the last multicast answer per interface (RFC 6762: at most one per second)
	addrs map[int][]netip.Addr // what was last announced per interface, for the goodbye
}

func (r *responder) send(s *responderSocket, b []byte, ifindex int, src netip.Addr, dst netip.AddrPort) {
	if _, _, err := s.conn.WriteMsgUDPAddrPort(b, pktinfo(ifindex, src), dst); err != nil {
		r.logf("send to %s: %v", dst, err)
	}
}

// announce multicasts the name's records on one interface (ttl 0: goodbye).
func (r *responder) announce(ifindex int, addrs []netip.Addr, ttl uint32) {
	if len(addrs) > 0 {
		r.send(r.mdns, MDNSAnnounce(r.conf, addrs, ttl), ifindex, addrs[0], netip.AddrPortFrom(mdnsGroup, MDNSPort))
	}
}

// scan joins the NAS links that appeared (or came back with a new index) and announces the name on them.
func (r *responder) scan() {
	for _, l := range r.conf.Links {
		ifi, err := stdnet.InterfaceByName(l.Link)
		if err != nil {
			continue // not there yet (a VLAN or bond made later): the next scan tries again
		}
		addrs := r.conf.AnswerAddrs(ifi.Name, linkAddrs(ifi))
		r.mu.Lock()
		idx, joined := r.links[l.Link]
		changed := !joined || idx != ifi.Index || !sameAddrs(r.addrs[ifi.Index], addrs)
		r.mu.Unlock()
		if !changed {
			continue
		}
		if err := errors.Join(r.mdns.join(ifi.Index), r.llmnr.join(ifi.Index)); err != nil {
			r.logf("join %s: %v", l.Link, err)
			continue
		}
		r.mu.Lock()
		r.links[l.Link] = ifi.Index
		r.addrs[ifi.Index] = addrs
		r.mu.Unlock()
		if len(addrs) > 0 {
			r.logf("%s.local on %s: %v", r.conf.Name, l.Link, addrs)
			r.announce(ifi.Index, addrs, mdnsTTL)
			go func() { time.Sleep(time.Second); r.announce(ifi.Index, addrs, mdnsTTL) }()
		}
	}
}

func sameAddrs(a, b []netip.Addr) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (r *responder) serve(s *responderSocket) {
	buf := make([]byte, 9000)
	oob := make([]byte, 128)
	for {
		n, oobn, _, src, err := s.conn.ReadMsgUDPAddrPort(buf, oob)
		if err != nil {
			return
		}
		ifindex, ok := arrival(oob[:oobn])
		if !ok {
			continue
		}
		ifi, err := stdnet.InterfaceByIndex(ifindex)
		if err != nil {
			continue
		}
		addrs := r.conf.AnswerAddrs(ifi.Name, linkAddrs(ifi))
		if len(addrs) == 0 {
			continue
		}
		pkt := buf[:n]
		src = netip.AddrPortFrom(src.Addr().Unmap(), src.Port())
		if !FromLink(src.Addr(), linkSubnets(ifi)) {
			continue
		}
		if s == r.llmnr {
			if b := LLMNRReply(r.conf, pkt, addrs); b != nil {
				r.send(s, b, ifindex, addrs[0], src)
			}
			continue
		}
		legacy := src.Port() != MDNSPort
		b := MDNSReply(r.conf, pkt, addrs, legacy)
		if b == nil {
			continue
		}
		if legacy {
			r.send(s, b, ifindex, addrs[0], src)
			continue
		}
		r.mu.Lock()
		recent := time.Since(r.last[ifindex]) < time.Second
		if !recent {
			r.last[ifindex] = time.Now()
		}
		r.mu.Unlock()
		if !recent {
			r.send(s, b, ifindex, addrs[0], netip.AddrPortFrom(mdnsGroup, MDNSPort))
		}
	}
}

// RunMDNS answers for the NAS name until ctx ends, then says goodbye on every link.
func RunMDNS(ctx context.Context, conf MDNSConfig, logf func(string, ...any)) error {
	m, err := openResponder(ctx, mdnsGroup, MDNSPort, 255)
	if err != nil {
		return err
	}
	l, err := openResponder(ctx, llmnrGroup, LLMNRPort, 1)
	if err != nil {
		m.conn.Close()
		return err
	}
	r := &responder{conf: conf, mdns: m, llmnr: l, logf: logf, links: map[string]int{}, last: map[int]time.Time{},
		addrs: map[int][]netip.Addr{}}
	r.scan()
	go r.serve(m)
	go r.serve(l)
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			r.scan()
		case <-ctx.Done():
			r.mu.Lock()
			for idx, addrs := range r.addrs {
				r.announce(idx, addrs, 0)
			}
			r.mu.Unlock()
			m.conn.Close()
			l.conn.Close()
			return nil
		}
	}
}
