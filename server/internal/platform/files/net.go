package files

// Public IP checks and a dialer that connects only to public addresses, for S3Bucket.NewPublic. Move them to a
// shared net package when one exists.

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"syscall"
)

// isPublicIP: an address on the public internet, not loopback, private, link-local, shared, reserved, multicast
// or documentation space.
func isPublicIP(ip netip.Addr) bool {
	ip = ip.WithZone("")
	if ip.Is4() {
		return isPublicV4(ip.As4())
	}
	if ip.Is4In6() {
		return isPublicV4(ip.Unmap().As4())
	}
	b := ip.As16()
	seg := func(i int) uint16 { return uint16(b[2*i])<<8 | uint16(b[2*i+1]) }
	embedded := func(at int) [4]byte { return [4]byte{b[at], b[at+1], b[at+2], b[at+3]} }
	first6Are := func(want [6]uint16) bool {
		for i := range 6 {
			if seg(i) != want[i] {
				return false
			}
		}
		return true
	}
	// NAT64 (64:ff9b::/96) carries an IPv4 address in its last 32 bits.
	if first6Are([6]uint16{0x64, 0xff9b}) {
		return isPublicV4(embedded(12))
	}
	// IPv4-compatible (::a.b.c.d, deprecated). Also `::` and `::1`, which embed 0.0.0.x.
	if first6Are([6]uint16{}) {
		return isPublicV4(embedded(12))
	}
	// 6to4 (2002::/16) carries an IPv4 address in bits 16..48.
	if seg(0) == 0x2002 {
		return isPublicV4(embedded(2))
	}
	return !(ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() ||
		seg(0)&0xfe00 == 0xfc00 || // unique local fc00::/7
		seg(0)&0xffc0 == 0xfe80 || // link-local fe80::/10
		seg(0)&0xffc0 == 0xfec0 || // site-local fec0::/10 (deprecated)
		(seg(0) == 0x64 && seg(1) == 0xff9b && seg(2) == 1) || // local-use NAT64 64:ff9b:1::/48
		(seg(0) == 0x100 && seg(1) == 0 && seg(2) == 0 && seg(3) == 0) || // discard 100::/64
		(seg(0) == 0x2001 && seg(1) == 0) || // Teredo 2001::/32
		(seg(0) == 0x3fff && seg(1) < 0x1000) || // documentation 3fff::/20
		(seg(0) == 0x2001 && seg(1) == 0x0db8)) // documentation
}

func isPublicV4(ip [4]byte) bool {
	a, b, c := ip[0], ip[1], ip[2]
	private := a == 10 || (a == 172 && b&0xf0 == 16) || (a == 192 && b == 168)
	documentation := (a == 192 && b == 0 && c == 2) || (a == 198 && b == 51 && c == 100) ||
		(a == 203 && b == 0 && c == 113)
	return !(private ||
		a == 127 || // loopback
		(a == 169 && b == 254) || // link-local
		a == 0 || // unspecified and "this network"
		(a >= 224 && a < 240) || // multicast
		documentation ||
		(a == 100 && b&0xc0 == 64) || // shared address space 100.64.0.0/10
		(a == 192 && b == 0 && c == 0) || // protocol assignments 192.0.0.0/24
		(a == 192 && b == 88 && c == 99) || // 6to4 relay anycast 192.88.99.0/24
		(a == 198 && b&0xfe == 18) || // benchmarks 198.18.0.0/15
		a >= 240) // reserved and broadcast
}

// publicDialer connects only to public addresses: each resolved address that is not public is refused, so a name
// that resolves to a local address cannot be reached (PublicResolver).
func publicDialer(dialer *net.Dialer) func(ctx context.Context, network, address string) (net.Conn, error) {
	dialer.Control = func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !isPublicIP(ip) {
			return fmt.Errorf("the host has no public address")
		}
		return nil
	}
	return dialer.DialContext
}
