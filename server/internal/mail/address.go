package mail

import (
	"errors"
	"strings"

	"golang.org/x/net/idna"
)

// MaxAddressLen is the longest address Orbit accepts (RFC 5321 path limit minus the angle brackets).
const MaxAddressLen = 254

const (
	maxLocalLen  = 64
	maxDomainLen = 253
	maxLabelLen  = 63
)

// Address is a normalized address: lowercase local part and lowercase A-label domain without a trailing dot.
type Address struct {
	Local  string
	Domain string
}

func (a Address) String() string { return a.Local + "@" + a.Domain }

// AddressError values; their texts are the error texts of Orbit 0.5.1.
var (
	ErrAddressEmpty         = errors.New("the address is empty")
	ErrAddressTooLong       = errors.New("the address is too long")
	ErrAddressAtSign        = errors.New("the address must have exactly one @")
	ErrAddressSourceRoute   = errors.New("source routes are not accepted")
	ErrAddressQuoted        = errors.New("quoted local parts are not accepted")
	ErrAddressRouting       = errors.New("% and ! routing is not accepted")
	ErrAddressInvalidLocal  = errors.New("the local part is not valid")
	ErrAddressInvalidDomain = errors.New("the domain is not valid")
)

// NormalizeAddress normalizes `local@domain`: lowercase, IDNA A-label domain, no trailing dot. Source routes,
// quoted local parts and `%`/`!` routing are refused, so no address can make Orbit relay.
func NormalizeAddress(input string) (Address, error) {
	switch {
	case input == "":
		return Address{}, ErrAddressEmpty
	case len(input) > MaxAddressLen:
		return Address{}, ErrAddressTooLong
	case strings.HasPrefix(input, "@"):
		return Address{}, ErrAddressSourceRoute
	case strings.Contains(input, `"`):
		return Address{}, ErrAddressQuoted
	case strings.ContainsAny(input, "%!"):
		return Address{}, ErrAddressRouting
	}
	pieces := strings.Split(input, "@")
	if len(pieces) != 2 {
		return Address{}, ErrAddressAtSign
	}
	local, err := normalizeLocal(pieces[0])
	if err != nil {
		return Address{}, err
	}
	domain, err := NormalizeDomain(pieces[1])
	if err != nil {
		return Address{}, err
	}
	if len(local)+1+len(domain) > MaxAddressLen {
		return Address{}, ErrAddressTooLong
	}
	return Address{Local: local, Domain: domain}, nil
}

// BaseLocal removes a `+tag` from a local part (`ann+news` → `ann`). A local part that starts with `+` is
// returned unchanged.
func BaseLocal(local string) string {
	if index := strings.IndexByte(local, '+'); index > 0 {
		return local[:index]
	}
	return local
}

// idnaProfile is UTS #46 processing as `idna::domain_to_ascii` of Orbit 0.5.1 does it: non-transitional, any ASCII
// allowed (the host-name rules are checked by NormalizeDomain), hyphens anywhere, no DNS length check.
var idnaProfile = idna.New(idna.MapForLookup(), idna.StrictDomainName(false), idna.CheckHyphens(false),
	idna.Transitional(false), idna.BidiRule())

// NormalizeDomain normalizes a domain name: lowercase IDNA A-labels, no trailing dot, letters, digits and
// inner hyphens only.
func NormalizeDomain(input string) (string, error) {
	trimmed := strings.TrimSuffix(input, ".")
	if trimmed == "" || len(trimmed) > maxDomainLen*4 {
		return "", ErrAddressInvalidDomain
	}
	ascii, err := idnaProfile.ToASCII(trimmed)
	if err != nil || ascii == "" || len(ascii) > maxDomainLen {
		return "", ErrAddressInvalidDomain
	}
	for _, label := range strings.Split(ascii, ".") {
		if label == "" || len(label) > maxLabelLen || label[0] == '-' || label[len(label)-1] == '-' {
			return "", ErrAddressInvalidDomain
		}
		for i := 0; i < len(label); i++ {
			if c := label[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return "", ErrAddressInvalidDomain
			}
		}
	}
	return ascii, nil
}

// normalizeLocal accepts a dot-atom local part (RFC 5322 §3.2.3) in ASCII and lowercases it.
func normalizeLocal(local string) (string, error) {
	if local == "" || len(local) > maxLocalLen || strings.HasPrefix(local, ".") || strings.HasSuffix(local, ".") ||
		strings.Contains(local, "..") {
		return "", ErrAddressInvalidLocal
	}
	for i := 0; i < len(local); i++ {
		c := local[i]
		// atext without `%` and `!` (refused earlier as routing), plus the dot.
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.IndexByte("#$&'*+-/=?^_`{|}~.", c) >= 0) {
			return "", ErrAddressInvalidLocal
		}
	}
	return strings.ToLower(local), nil
}
