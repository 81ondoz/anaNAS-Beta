// SPDX-License-Identifier: AGPL-3.0-only

package net

import (
	"context"
	"encoding/binary"
	"fmt"
	stdnet "net"
	"net/netip"
	"syscall"
	"time"
)

// ARPProbe sends ARP probes for a (RFC 5227: sender address 0.0.0.0, so no neighbour learns anything) on the
// link and reports whether another device answers for it within about two seconds.
func ARPProbe(ctx context.Context, link string, a netip.Addr) (bool, error) {
	ifi, err := stdnet.InterfaceByName(link)
	if err != nil {
		return false, err
	}
	if len(ifi.HardwareAddr) != 6 {
		return false, fmt.Errorf("%s has no Ethernet address", link)
	}
	proto := int(htons(syscall.ETH_P_ARP))
	fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, proto)
	if err != nil {
		return false, err
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrLinklayer{Protocol: htons(syscall.ETH_P_ARP), Ifindex: ifi.Index}); err != nil {
		return false, err
	}
	tv := syscall.NsecToTimeval(int64(200 * time.Millisecond))
	if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv); err != nil {
		return false, err
	}
	target := a.As4()
	pkt := make([]byte, 28)
	binary.BigEndian.PutUint16(pkt[0:], 1)      // Ethernet
	binary.BigEndian.PutUint16(pkt[2:], 0x0800) // IPv4
	pkt[4], pkt[5] = 6, 4
	binary.BigEndian.PutUint16(pkt[6:], 1) // request
	copy(pkt[8:], ifi.HardwareAddr)
	copy(pkt[24:], target[:])
	to := &syscall.SockaddrLinklayer{Protocol: htons(syscall.ETH_P_ARP), Ifindex: ifi.Index, Halen: 6,
		Addr: [8]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}}
	buf := make([]byte, 128)
	deadline := time.Now().Add(2 * time.Second)
	sent := 0
	for time.Now().Before(deadline) && ctx.Err() == nil {
		if sent < 3 {
			if err := syscall.Sendto(fd, pkt, 0, to); err != nil {
				return false, err
			}
			sent++
		}
		for {
			n, from, err := syscall.Recvfrom(fd, buf, 0)
			if err != nil {
				break // the 200 ms receive timeout
			}
			if ll, ok := from.(*syscall.SockaddrLinklayer); ok && ll.Pkttype == syscall.PACKET_OUTGOING {
				continue
			}
			if answers(buf[:n], target, ifi.HardwareAddr) {
				return true, nil
			}
		}
	}
	return false, ctx.Err()
}

// answers reports whether an ARP packet comes from another device that has the address: a reply from it, or
// its own probe or announcement for it.
func answers(p []byte, target [4]byte, own stdnet.HardwareAddr) bool {
	if len(p) < 28 || binary.BigEndian.Uint16(p[2:]) != 0x0800 || p[4] != 6 || p[5] != 4 {
		return false
	}
	if string(p[8:14]) == string(own) {
		return false
	}
	op := binary.BigEndian.Uint16(p[6:])
	sender := [4]byte(p[14:18])
	tgt := [4]byte(p[24:28])
	return sender == target || (op == 1 && tgt == target && sender == [4]byte{})
}

func htons(v uint16) uint16 { return v<<8 | v>>8 }
