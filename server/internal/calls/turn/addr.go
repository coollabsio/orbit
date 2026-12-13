// Package turn is the built-in TURN server (UDP): it relays the media of two devices that cannot reach each other
// directly. Credentials are short-lived and in the coturn REST format (calls.TurnCredentials), so the same code
// makes them for an external coturn. Relays never go to loopback, private or link-local addresses unless
// ORBIT_CALLS_TURN_ALLOW_PRIVATE is set: a TURN server must not let a caller reach the server's own network.
package turn

import (
	"net"
	"net/netip"
)

// DetectPublicIP is the address of the default route (no packet is sent). Behind NAT this is a private address:
// then ORBIT_CALLS_PUBLIC_IP is needed, and Admin says so.
func DetectPublicIP() (netip.Addr, bool) {
	conn, err := net.Dial("udp", "1.1.1.1:53")
	if err != nil {
		return netip.Addr{}, false
	}
	defer conn.Close()
	address, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return netip.Addr{}, false
	}
	ip, ok := netip.AddrFromSlice(address.IP)
	return ip.Unmap(), ok
}

// IsPrivate is loopback, private, link-local, shared (CGNAT), documentation, multicast and other non-public
// addresses.
func IsPrivate(ip netip.Addr) bool {
	if ip.Is4In6() || ip.Is4() {
		return privateV4(ip.Unmap().As4())
	}
	return privateV6(ip)
}

func privateV4(ip [4]byte) bool {
	a, b, c := ip[0], ip[1], ip[2]
	return a == 10 || (a == 172 && b&0xf0 == 16) || (a == 192 && b == 168) || // private
		a == 127 || // loopback
		(a == 169 && b == 254) || // link-local
		ip == [4]byte{255, 255, 255, 255} || // broadcast
		a&0xf0 == 224 || // multicast
		(a == 192 && b == 0 && c == 2) || (a == 198 && b == 51 && c == 100) || (a == 203 && b == 0 && c == 113) ||
		a == 0 || // unspecified and "this network"
		(a == 100 && b >= 64 && b < 128) || // shared (CGNAT)
		(a == 198 && (b == 18 || b == 19)) || // benchmarking
		a >= 240 // reserved
}

func privateV6(ip netip.Addr) bool {
	bytes := ip.As16()
	first := uint16(bytes[0])<<8 | uint16(bytes[1])
	return ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || first&0xfe00 == 0xfc00 || first&0xffc0 == 0xfe80
}

// Refuses: a relay never reaches private addresses or this server's own address (services the firewall keeps from
// the internet), unless the instance is on a LAN (allowPrivate). The exceptions are the ports of this server that
// reach says it serves to relays: its SFU port, and the ports of its open relays (two devices that can only use
// TURN reach each other relay to relay).
func Refuses(address netip.AddrPort, own netip.Addr, reach func(port uint16) bool, allowPrivate bool) bool {
	ip := address.Addr().Unmap()
	if ip == own && reach(address.Port()) {
		return false
	}
	return !allowPrivate && (IsPrivate(ip) || ip == own)
}

// ListenAddress is where the TURN listener binds: every address of the family of the address devices reach it at.
func ListenAddress(public netip.Addr, port uint16) netip.AddrPort {
	if public.Unmap().Is4() {
		return netip.AddrPortFrom(netip.IPv4Unspecified(), port)
	}
	return netip.AddrPortFrom(netip.IPv6Unspecified(), port)
}
