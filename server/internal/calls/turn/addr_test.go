package turn

import (
	"net/netip"
	"testing"
)

func TestPrivateAddresses(t *testing.T) {
	for _, private := range []string{"10.0.0.1", "192.168.1.1", "172.16.0.1", "127.0.0.1", "169.254.1.1",
		"100.64.0.1", "0.0.0.0", "::1", "fd00::1", "fe80::1", "::ffff:10.0.0.1", "203.0.113.7", "198.18.0.1",
		"255.255.255.255", "224.0.0.1", "240.0.0.1"} {
		if !IsPrivate(netip.MustParseAddr(private)) {
			t.Errorf("%s is private", private)
		}
	}
	for _, public := range []string{"203.0.112.1", "8.8.8.8", "2001:4860:4860::8888", "::ffff:8.8.8.8", "100.128.0.1"} {
		if IsPrivate(netip.MustParseAddr(public)) {
			t.Errorf("%s is public", public)
		}
	}
}

func TestRelaysRefuseTheServersOwnAddress(t *testing.T) {
	own := netip.MustParseAddr("203.0.113.7")
	at := netip.MustParseAddrPort
	for _, c := range []struct {
		address      string
		port         uint16
		allowPrivate bool
		refused      bool
	}{
		{"203.0.113.7:22", 0, false, true},
		{"10.0.0.1:5000", 0, false, true},
		{"192.168.1.5:5000", 0, false, true},
		{"8.8.8.8:5000", 0, false, false},
		{"10.0.0.1:5000", 0, true, false},
		{"192.168.1.5:5000", 0, true, false},
		// The SFU and the open relays on the same address take relayed devices on their ports, and only there.
		{"203.0.113.7:3479", 3479, false, false},
		{"203.0.113.7:3480", 3479, false, true},
		// Another address on a port the server reaches is still refused when private.
		{"10.0.0.1:3479", 3479, false, true},
	} {
		reach := func(port uint16) bool { return c.port != 0 && port == c.port }
		if got := Refuses(at(c.address), own, reach, c.allowPrivate); got != c.refused {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

func TestTurnListensOnTheFamilyOfItsAddress(t *testing.T) {
	if got := ListenAddress(netip.MustParseAddr("203.0.113.7"), 3478); got != netip.MustParseAddrPort("0.0.0.0:3478") {
		t.Fatal(got)
	}
	if got := ListenAddress(netip.MustParseAddr("2001:db8::7"), 3478); got != netip.MustParseAddrPort("[::]:3478") {
		t.Fatal(got)
	}
}
