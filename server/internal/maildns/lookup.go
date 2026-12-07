// Package maildns has the DNS lookups of mail (DnsLookup, the
// system resolver, FakeDns for tests), the records Orbit asks an admin to publish and their checks (the
// mail.dns_check job), the PTR check of the health card, and the mail server's host name (MailHostname).
package maildns

import (
	"context"
	"errors"
	"net/netip"
)

// TxtStringMax is the largest string in a TXT record (RFC 1035 §3.3.14).
const TxtStringMax = 255

// MxPreference is the MX preference Orbit suggests.
const MxPreference uint16 = 10

// DnsError values. ErrNotFound: NXDOMAIN, or the name has no records of this type.
var (
	ErrNotFound = errors.New("no such record")
	ErrTimeout  = errors.New("the DNS lookup timed out")
)

// OtherError is DnsError::Other.
type OtherError struct{ Text string }

func (e *OtherError) Error() string { return "the DNS lookup failed: " + e.Text }

// Mx is one MX record: preference and exchange (lower case, no trailing dot; "" for the root).
type Mx struct {
	Preference uint16
	Exchange   string
}

// DnsLookup is the lookups of mail. Every error is ErrNotFound, ErrTimeout or *OtherError.
type DnsLookup interface {
	// Txt returns the TXT records of name, each with its strings joined.
	Txt(ctx context.Context, name string) ([]string, error)
	// Mx returns the MX records of name.
	Mx(ctx context.Context, name string) ([]Mx, error)
	// A returns the A records of name.
	A(ctx context.Context, name string) ([]netip.Addr, error)
	// AAAA returns the AAAA records of name.
	AAAA(ctx context.Context, name string) ([]netip.Addr, error)
	// Ptr returns the PTR names of ip (lower case, no trailing dot).
	Ptr(ctx context.Context, ip netip.Addr) ([]string, error)
	// Ns returns the NS hosts of name (lower case, no trailing dot).
	Ns(ctx context.Context, name string) ([]string, error)
	// AtServers returns the same lookups sent to servers (a zone's own name servers, port 53) instead of the
	// resolver; nil when such a lookup cannot be set up.
	AtServers(servers []netip.Addr) DnsLookup
}
