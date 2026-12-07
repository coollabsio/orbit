package linkpreview

import "net/netip"

// ParseWebURL parses an http(s) URL (D6 chat: webhook request URLs and their SSRF checks): the
// scheme, the host as the WHATWG parser serializes it (a domain in ASCII lower case, an IPv6 address in brackets), and the
// address of an IP host (invalid for a domain). ok is false for anything that does not parse as http(s).
func ParseWebURL(input string) (scheme, host string, ip netip.Addr, ok bool) {
	u, ok := parseWebURL(input)
	if !ok {
		return "", "", netip.Addr{}, false
	}
	return u.scheme, u.host, u.ip, true
}
