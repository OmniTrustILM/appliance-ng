// Command segdhcp is the shared network segment of the three-node boot test: a learning switch for QEMU dgram
// netdevs, where every UDP datagram is one Ethernet frame, plus a DHCP server and ARP responder at <net>.254.
//
//	segdhcp [-port 17700] [-vms 3] [-net 10.0.1]
//
// The switch listens on 127.0.0.1:port; the gateway sends from port+10 and VM n from port+10+n. The DHCP server leases
// <net>.1n to MAC 52:54:00:77:00:1n (n = 1..9) for a day, with router <net>.1 and DNS <net>.3, the gateway's QEMU
// user network, whose own DHCP answers are dropped. It logs every lease and every new MAC and ARP sender.
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"log"
	"net"
)

const (
	etherARP  = 0x0806
	etherIPv4 = 0x0800
	udpProto  = 17
	dhcpOffer = 2
	dhcpAck   = 5
)

var serverMAC = net.HardwareAddr{0x52, 0x54, 0x00, 0x77, 0x00, 0x01}

type segment struct {
	conn  *net.UDPConn
	base  string
	ports []*net.UDPAddr
	where map[string]*net.UDPAddr // MAC -> port it was last seen on
	arps  map[string]bool
}

func main() {
	listen := flag.Int("port", 17700, "UDP port of the switch on 127.0.0.1; VM n sends from port+10+n")
	vms := flag.Int("vms", 3, "number of VMs")
	base := flag.String("net", "10.0.1", "first three octets of the /24")
	flag.Parse()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: *listen})
	if err != nil {
		log.Fatal(err)
	}
	s := &segment{conn: conn, base: *base, where: map[string]*net.UDPAddr{}, arps: map[string]bool{}}
	// The ports are known up front, so a frame reaches a VM that has not sent anything yet. Port+10 is the gateway.
	for n := 0; n <= *vms; n++ {
		s.ports = append(s.ports, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: *listen + 10 + n})
	}
	log.Printf("switch on 127.0.0.1:%d, ports %v, net %s.0/24, server %s", *listen, s.ports, *base, s.ip(254))
	buf := make([]byte, 65536)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			log.Fatal(err)
		}
		if n < 14 {
			continue
		}
		f := make([]byte, n)
		copy(f, buf[:n])
		s.handle(f, from, from.Port == *listen+10)
	}
}

func (s *segment) ip(last byte) net.IP {
	p := net.ParseIP(s.base + ".0").To4()
	p[3] = last
	return p
}

// handle switches frame f that arrived from port from and answers ARP and DHCP requests for the server.
func (s *segment) handle(f []byte, from *net.UDPAddr, gateway bool) {
	src := string(f[6:12])
	if _, ok := s.where[src]; !ok {
		log.Printf("learned %s on %s", net.HardwareAddr(f[6:12]), from)
	}
	s.where[src] = from
	if gateway && fromDHCPServer(f) {
		return
	}
	s.send(f, from)
	switch binary.BigEndian.Uint16(f[12:14]) {
	case etherARP:
		s.logARP(f)
		if r := s.arp(f); r != nil {
			s.send(r, nil)
		}
	case etherIPv4:
		if r := s.dhcp(f); r != nil {
			s.send(r, nil)
		}
	}
}

// send forwards f to the port its destination MAC was last seen on, or floods it to every port but from.
func (s *segment) send(f []byte, from *net.UDPAddr) {
	if to, ok := s.where[string(f[0:6])]; ok && f[0]&1 == 0 {
		if from == nil || to.String() != from.String() {
			s.write(f, to)
		}
		return
	}
	for _, p := range s.ports {
		if from == nil || p.String() != from.String() {
			s.write(f, p)
		}
	}
}

func (s *segment) write(f []byte, to *net.UDPAddr) {
	// A port whose VM is not running refuses the datagram; the frame is lost, as on a cable without a peer.
	_, _ = s.conn.WriteToUDP(f, to)
}

func (s *segment) logARP(f []byte) {
	a := f[14:]
	if len(a) < 28 {
		return
	}
	key := fmt.Sprintf("%d %s %s %s", binary.BigEndian.Uint16(a[6:8]), net.IP(a[14:18]), net.HardwareAddr(a[8:14]), net.IP(a[24:28]))
	if !s.arps[key] {
		s.arps[key] = true
		log.Printf("arp op %d: %s is at %s, asks for %s", binary.BigEndian.Uint16(a[6:8]), net.IP(a[14:18]),
			net.HardwareAddr(a[8:14]), net.IP(a[24:28]))
	}
}

// arp answers an ARP request for the server's address.
func (s *segment) arp(f []byte) []byte {
	a := f[14:]
	if len(a) < 28 || binary.BigEndian.Uint16(a[6:8]) != 1 || !net.IP(a[24:28]).Equal(s.ip(254)) {
		return nil
	}
	r := make([]byte, 42)
	copy(r[0:6], a[8:14])
	copy(r[6:12], serverMAC)
	binary.BigEndian.PutUint16(r[12:14], etherARP)
	copy(r[14:20], a[0:6]) // htype, ptype, hlen, plen
	binary.BigEndian.PutUint16(r[20:22], 2)
	copy(r[22:28], serverMAC)
	copy(r[28:32], s.ip(254))
	copy(r[32:38], a[8:14])
	copy(r[38:42], a[14:18])
	return r
}

// dhcp answers a DHCP discover with an offer and a request with an ack of VM n's address.
func (s *segment) dhcp(f []byte) []byte {
	b := dhcpPayload(f)
	if b == nil {
		return nil
	}
	mac := net.HardwareAddr(b[28:34])
	if mac[0] != 0x52 || mac[1] != 0x54 || mac[2] != 0 || mac[3] != 0x77 || mac[4] != 0 || mac[5] < 0x11 || mac[5] > 0x19 {
		return nil
	}
	var reply byte
	switch messageType(b[240:]) {
	case 1:
		reply = dhcpOffer
	case 3:
		reply = dhcpAck
	default:
		return nil
	}
	yours := s.ip(10 + mac[5] - 0x10)
	bootp := make([]byte, 240)
	bootp[0], bootp[1], bootp[2] = 2, 1, 6
	copy(bootp[4:8], b[4:8]) // xid
	copy(bootp[10:12], b[10:12])
	copy(bootp[16:20], yours)
	copy(bootp[20:24], s.ip(254))
	copy(bootp[28:44], b[28:44])
	copy(bootp[236:240], []byte{99, 130, 83, 99})
	opts := []byte{53, 1, reply, 54, 4}
	opts = append(opts, s.ip(254)...)
	opts = append(opts, 51, 4, 0, 1, 0x51, 0x80) // a day
	opts = append(opts, 1, 4, 255, 255, 255, 0)
	opts = append(opts, 3, 4)
	opts = append(opts, s.ip(1)...)
	opts = append(opts, 6, 4)
	opts = append(opts, s.ip(3)...)
	opts = append(opts, 255)
	bootp = append(bootp, opts...)
	log.Printf("dhcp %s to %s: %s", map[byte]string{dhcpOffer: "offer", dhcpAck: "ack"}[reply], mac, yours)
	return s.frame(bootp)
}

// dhcpPayload is the BOOTP request in f, a UDP datagram to port 67, or nil.
func dhcpPayload(f []byte) []byte {
	p := f[14:]
	if len(p) < 20 || p[9] != udpProto {
		return nil
	}
	ihl := int(p[0]&0x0f) * 4
	if len(p) < ihl+8 {
		return nil
	}
	u := p[ihl:]
	if binary.BigEndian.Uint16(u[2:4]) != 67 {
		return nil
	}
	b := u[8:]
	if len(b) < 240 || b[0] != 1 {
		return nil
	}
	return b
}

// messageType is the DHCP message type among options o.
func messageType(o []byte) byte {
	for len(o) >= 2 && o[0] != 255 {
		if o[0] == 0 {
			o = o[1:]
			continue
		}
		if o[0] == 53 && o[1] >= 1 && len(o) > 2 {
			return o[2]
		}
		o = o[2+int(o[1]):]
	}
	return 0
}

// frame wraps bootp in a UDP datagram from the server's port 67 to the broadcast address's port 68.
func (s *segment) frame(bootp []byte) []byte {
	udp := make([]byte, 8+len(bootp))
	binary.BigEndian.PutUint16(udp[0:2], 67)
	binary.BigEndian.PutUint16(udp[2:4], 68)
	binary.BigEndian.PutUint16(udp[4:6], uint16(len(udp)))
	copy(udp[8:], bootp)
	iph := make([]byte, 20)
	iph[0], iph[8], iph[9] = 0x45, 64, udpProto
	binary.BigEndian.PutUint16(iph[2:4], uint16(20+len(udp)))
	copy(iph[12:16], s.ip(254))
	copy(iph[16:20], net.IPv4bcast.To4())
	binary.BigEndian.PutUint16(iph[10:12], checksum(iph))
	fr := make([]byte, 0, 14+20+len(udp))
	fr = append(fr, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
	fr = append(fr, serverMAC...)
	fr = append(fr, 0x08, 0x00)
	fr = append(fr, iph...)
	return append(fr, udp...)
}

func checksum(b []byte) uint16 {
	var s uint32
	for i := 0; i+1 < len(b); i += 2 {
		s += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	for s > 0xffff {
		s = (s >> 16) + (s & 0xffff)
	}
	return ^uint16(s)
}

// fromDHCPServer reports whether f is an IPv4 UDP datagram from port 67.
func fromDHCPServer(f []byte) bool {
	if binary.BigEndian.Uint16(f[12:14]) != etherIPv4 || len(f) < 34 || f[23] != udpProto {
		return false
	}
	ihl := int(f[14]&0x0f) * 4
	return len(f) >= 14+ihl+4 && binary.BigEndian.Uint16(f[14+ihl:]) == 67
}
