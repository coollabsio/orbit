package files

import (
	"context"
	"net"
	"net/netip"
)

// IsPublicIP is orbit_platform::is_public_ip (D7b: mail delivery and the image proxy).
func IsPublicIP(ip netip.Addr) bool { return isPublicIP(ip) }

// PublicDialer is a DialContext that connects only to public addresses (orbit_platform::PublicResolver).
func PublicDialer(dialer *net.Dialer) func(ctx context.Context, network, address string) (net.Conn, error) {
	return publicDialer(dialer)
}
