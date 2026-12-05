package sanitize

import (
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// urlStatus is what ammonia learns from `url::Url::parse` (rust-url 2.5, the WHATWG URL parser without a base):
// a scheme, a relative URL, or a URL that does not parse.
type urlStatus int

const (
	urlAbsolute urlStatus = iota
	urlRelative
	urlInvalid
)

// parseURL returns the lower-case scheme of an absolute URL and whether the URL parses. Only the outcome is
// ported, not the serialization: ammonia never uses the parsed URL itself. The checks follow rust-url's
// `Parser::parse_url`, `after_double_slash`, `parse_userinfo`, `parse_host`, `parse_port` and `Host::parse`.
func parseURL(input string) (string, urlStatus) {
	input = strings.TrimFunc(input, func(r rune) bool { return r <= ' ' })
	chars := make([]rune, 0, len(input))
	for _, r := range input {
		if r != '\t' && r != '\n' && r != '\r' {
			chars = append(chars, r)
		}
	}
	scheme, rest, ok := parseScheme(chars)
	if !ok {
		return "", urlRelative
	}
	switch scheme {
	case "file":
		// Never on a scheme list here: whether it parses does not change the outcome.
		return scheme, urlAbsolute
	case "http", "https", "ws", "wss", "ftp":
		for len(rest) > 0 && (rest[0] == '/' || rest[0] == '\\') {
			rest = rest[1:]
		}
		if !afterDoubleSlash(rest, true) {
			return scheme, urlInvalid
		}
	default:
		if len(rest) >= 2 && rest[0] == '/' && rest[1] == '/' && !afterDoubleSlash(rest[2:], false) {
			return scheme, urlInvalid
		}
	}
	return scheme, urlAbsolute
}

func parseScheme(chars []rune) (string, []rune, bool) {
	if len(chars) == 0 || !isASCIIAlpha(chars[0]) {
		return "", nil, false
	}
	var scheme strings.Builder
	for i, c := range chars {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '+', c == '-', c == '.':
			scheme.WriteRune(c)
		case c >= 'A' && c <= 'Z':
			scheme.WriteRune(c + 'a' - 'A')
		case c == ':':
			return scheme.String(), chars[i+1:], true
		default:
			return "", nil, false
		}
	}
	return "", nil, false
}

func isASCIIAlpha(c rune) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// afterDoubleSlash reports whether the authority (and so the URL) parses.
func afterDoubleSlash(input []rune, special bool) bool {
	// userinfo
	lastAt := -1
	for i, c := range input {
		if c == '@' {
			lastAt = i
			continue
		}
		if c == '/' || c == '?' || c == '#' || special && c == '\\' {
			break
		}
	}
	hasAuthority := false
	if lastAt == 0 {
		if len(input) > 1 {
			c := input[1]
			if c == '/' || c == '?' || c == '#' || special && c == '\\' {
				return false
			}
		}
	} else if lastAt > 0 {
		hasUsername, hasPassword, sawColon := false, false, false
		for i, c := range input[:lastAt] {
			if c == ':' && !sawColon {
				sawColon = true
				hasPassword = i < lastAt-1
				continue
			}
			if !hasPassword {
				hasUsername = true
			}
		}
		hasAuthority = hasUsername || hasPassword
	}
	if lastAt >= 0 {
		input = input[lastAt+1:]
	}

	// host
	end := len(input)
	inBrackets := false
	for i, c := range input {
		if c == ':' && !inBrackets || special && c == '\\' || c == '/' || c == '?' || c == '#' {
			end = i
			break
		}
		if c == '[' {
			inBrackets = true
		} else if c == ']' {
			inBrackets = false
		}
	}
	host, rest := string(input[:end]), input[end:]
	if special && host == "" {
		return false
	}
	var empty, ok bool
	if special {
		ok = parseSpecialHost(host)
	} else {
		empty, ok = parseOpaqueHost(host)
	}
	if !ok {
		return false
	}
	if empty && len(rest) > 0 && rest[0] == ':' {
		return false
	}

	// port
	if len(rest) > 0 && rest[0] == ':' {
		port := 0
		for _, c := range rest[1:] {
			if c >= '0' && c <= '9' {
				port = port*10 + int(c-'0')
				if port > 65535 {
					return false
				}
				continue
			}
			if c != '/' && c != '\\' && c != '?' && c != '#' {
				return false
			}
			break
		}
	}
	return !(empty && hasAuthority)
}

// parseOpaqueHost is rust-url's `Host::parse_opaque`: it reports whether the host is empty and whether it parses.
func parseOpaqueHost(host string) (bool, bool) {
	if strings.HasPrefix(host, "[") {
		if !strings.HasSuffix(host, "]") || len(host) < 2 {
			return false, false
		}
		return false, parseIPv6(host[1 : len(host)-1])
	}
	if strings.ContainsAny(host, "\x00\t\n\r #/:<>?@[\\]^|") {
		return false, false
	}
	return host == "", true
}

// parseSpecialHost is rust-url's `Host::parse` for http(s), ws(s) and ftp.
func parseSpecialHost(host string) bool {
	if strings.HasPrefix(host, "[") {
		if !strings.HasSuffix(host, "]") || len(host) < 2 {
			return false
		}
		return parseIPv6(host[1 : len(host)-1])
	}
	domain, ok := domainToASCII(percentDecode(host))
	if !ok || domain == "" {
		return false
	}
	if endsInANumber(domain) {
		return parseIPv4(domain)
	}
	return true
}

func percentDecode(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			out = append(out, unhex(s[i+1])<<4|unhex(s[i+2]))
			i += 2
			continue
		}
		out = append(out, s[i])
	}
	return string(out)
}

func isHex(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }

func unhex(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

// urlIDNA is the WHATWG "domain to ASCII" profile (UTS 46 non-transitional, CheckHyphens=false, CheckBidi and
// CheckJoiners on, no DNS length check). Forbidden domain code points are checked separately, as rust-url's
// `AsciiDenyList::URL` does.
var urlIDNA = idna.New(
	idna.MapForLookup(),
	idna.Transitional(false),
	idna.CheckHyphens(false),
	idna.CheckJoiners(true),
	idna.BidiRule(),
	idna.StrictDomainName(false),
	idna.VerifyDNSLength(false),
)

// domainToASCII is `idna::domain_to_ascii_from_cow(domain, AsciiDenyList::URL)`. Only success matters here.
func domainToASCII(domain string) (string, bool) {
	if !utf8.ValidString(domain) {
		return "", false
	}
	ascii := true
	for i := 0; i < len(domain); i++ {
		if domain[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii && !hasPunycodeLabel(domain) {
		// rust idna's ASCII fast path: lower-case, then the deny list.
		lower := strings.ToLower(domain)
		if forbiddenDomain(lower) {
			return "", false
		}
		return lower, true
	}
	for _, label := range strings.Split(domain, ".") {
		// rust idna refuses a Punycode label that ends with a hyphen before decoding it ("xn--" alone included).
		if len(label) >= 4 && strings.EqualFold(label[:4], "xn--") && strings.HasSuffix(label, "-") {
			return "", false
		}
	}
	out, err := urlIDNA.ToASCII(domain)
	if err != nil || forbiddenDomain(out) {
		return "", false
	}
	return out, true
}

func hasPunycodeLabel(domain string) bool {
	for _, label := range strings.Split(domain, ".") {
		if len(label) >= 4 && strings.EqualFold(label[:4], "xn--") {
			return true
		}
	}
	return false
}

// forbiddenDomain reports a forbidden domain code point: C0 controls, space, DEL and `%#/:<>?@[\]^|`.
func forbiddenDomain(domain string) bool {
	for _, r := range domain {
		if r <= ' ' || r == 0x7f || strings.ContainsRune("%#/:<>?@[\\]^|", r) {
			return true
		}
	}
	return false
}

func endsInANumber(domain string) bool {
	parts := strings.Split(domain, ".")
	last := parts[len(parts)-1]
	if last == "" {
		if len(parts) == 1 {
			return false
		}
		last = parts[len(parts)-2]
	}
	if last != "" && strings.Trim(last, "0123456789") == "" {
		return true
	}
	_, err := parseIPv4Number(last)
	return err == nil
}

// parseIPv4Number returns (value, nil), (-1, nil) on u32 overflow, or an error.
func parseIPv4Number(input string) (int64, error) {
	if input == "" {
		return 0, errInvalid
	}
	radix := 10
	if strings.HasPrefix(input, "0x") || strings.HasPrefix(input, "0X") {
		input, radix = input[2:], 16
	} else if len(input) >= 2 && input[0] == '0' {
		input, radix = input[1:], 8
	}
	if input == "" {
		return 0, nil
	}
	var value int64
	for i := 0; i < len(input); i++ {
		c := input[i]
		var digit int64
		switch {
		case c >= '0' && c <= '9':
			digit = int64(c - '0')
		case c >= 'a' && c <= 'f':
			digit = int64(c-'a') + 10
		case c >= 'A' && c <= 'F':
			digit = int64(c-'A') + 10
		default:
			return 0, errInvalid
		}
		if digit >= int64(radix) {
			return 0, errInvalid
		}
		if value >= 0 {
			value = value*int64(radix) + digit
			if value > 0xffffffff {
				value = -1
			}
		}
	}
	return value, nil
}

type parseError struct{}

func (parseError) Error() string { return "invalid" }

var errInvalid error = parseError{}

func parseIPv4(domain string) bool {
	parts := strings.Split(domain, ".")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > 4 {
		return false
	}
	numbers := make([]int64, 0, len(parts))
	for _, part := range parts {
		n, err := parseIPv4Number(part)
		if err != nil || n < 0 {
			return false
		}
		numbers = append(numbers, n)
	}
	last := numbers[len(numbers)-1]
	numbers = numbers[:len(numbers)-1]
	if last > int64(uint32(0xffffffff)>>(8*uint(len(numbers)))) {
		return false
	}
	for _, n := range numbers {
		if n > 255 {
			return false
		}
	}
	return true
}

// parseIPv6 is rust-url's `parse_ipv6addr` (validity only).
func parseIPv6(s string) bool {
	input := []byte(s)
	n := len(input)
	if n < 2 {
		return false
	}
	pieces := 0
	compress := -1
	i := 0
	if input[0] == ':' {
		if input[1] != ':' {
			return false
		}
		i, pieces, compress = 2, 1, 1
	}
	isIPv4 := false
	for i < n {
		if pieces == 8 {
			return false
		}
		if input[i] == ':' {
			if compress >= 0 {
				return false
			}
			i++
			pieces++
			compress = pieces
			continue
		}
		start := i
		end := min(n, start+4)
		for i < end && isHex(input[i]) {
			i++
		}
		if i < n {
			switch input[i] {
			case '.':
				if i == start {
					return false
				}
				i = start
				if pieces > 6 {
					return false
				}
				isIPv4 = true
			case ':':
				i++
				if i == n {
					return false
				}
			default:
				return false
			}
		}
		if isIPv4 {
			break
		}
		pieces++
	}
	if isIPv4 {
		if pieces > 6 {
			return false
		}
		seen := 0
		for i < n {
			if seen > 0 {
				if seen < 4 && input[i] == '.' {
					i++
				} else {
					return false
				}
			}
			value := -1
			for i < n && input[i] >= '0' && input[i] <= '9' {
				digit := int(input[i] - '0')
				switch value {
				case -1:
					value = digit
				case 0:
					return false
				default:
					value = value*10 + digit
					if value > 255 {
						return false
					}
				}
				i++
			}
			if value < 0 {
				return false
			}
			seen++
			if seen == 2 || seen == 4 {
				pieces++
			}
		}
		if seen != 4 {
			return false
		}
	}
	if i < n {
		return false
	}
	return compress >= 0 || pieces == 8
}
