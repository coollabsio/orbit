package custompages

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// parseHTTPS parses an https URL with the WHATWG parser (no base URL) and serializes it, or returns false when
// the input does not parse or is not https. The serialization is the one the stored page URLs already have
// (the test cases were made with the rust-url 2.5.8 parser of Orbit 0.5.1). Only the special-scheme path of the
// parser is implemented. hasCredentials is a username or a password in the URL; the serialization leaves them out.
func parseHTTPS(input string) (serialized string, hasCredentials bool, ok bool) {
	// Trim C0 control characters and spaces; ASCII tab and newline are skipped everywhere.
	input = strings.TrimFunc(input, func(r rune) bool { return r <= ' ' })
	input = strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, input)

	scheme, rest, ok := parseScheme(input)
	if !ok || scheme != "https" {
		return "", false, false
	}
	// special authority ignore slashes state
	rest = strings.TrimLeft(rest, `/\`)

	// authority state: the userinfo ends at the last @ before the first /, ?, # or \.
	authorityEnd := strings.IndexAny(rest, `/?#\`)
	if authorityEnd < 0 {
		authorityEnd = len(rest)
	}
	if at := strings.LastIndexByte(rest[:authorityEnd], '@'); at >= 0 {
		userinfo := rest[:at]
		rest = rest[at+1:]
		if at == 0 && rest != "" && strings.ContainsRune(`/?#\`, rune(rest[0])) {
			return "", false, false
		}
		// The username is what comes before the first ':'; a password is anything after it.
		hasCredentials = userinfo != "" && userinfo != ":"
	}

	// host state: the host ends at the first ':' outside brackets, or at /, ?, # or \.
	hostEnd := len(rest)
	inBrackets := false
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c == ':' && !inBrackets || c == '/' || c == '?' || c == '#' || c == '\\' {
			hostEnd = i
			break
		}
		switch c {
		case '[':
			inBrackets = true
		case ']':
			inBrackets = false
		}
	}
	rawHost := rest[:hostEnd]
	rest = rest[hostEnd:]
	if rawHost == "" {
		return "", false, false
	}
	host, ok := parseHost(rawHost)
	if !ok {
		return "", false, false
	}
	var out strings.Builder
	out.WriteString("https://")
	out.WriteString(host)

	if strings.HasPrefix(rest, ":") {
		rest = rest[1:]
		port, digits := 0, 0
		for rest != "" && rest[0] >= '0' && rest[0] <= '9' {
			port = port*10 + int(rest[0]-'0')
			if port > 65535 {
				return "", false, false
			}
			digits++
			rest = rest[1:]
		}
		if rest != "" && !strings.ContainsRune(`/\?#`, rune(rest[0])) {
			return "", false, false
		}
		if digits > 0 && port != 443 {
			out.WriteString(":" + strconv.Itoa(port))
		}
	}

	// path start state: a special URL always has a path.
	pathEnd := strings.IndexAny(rest, "?#")
	if pathEnd < 0 {
		pathEnd = len(rest)
	}
	rawPath := rest[:pathEnd]
	rest = rest[pathEnd:]
	if rawPath != "" && (rawPath[0] == '/' || rawPath[0] == '\\') {
		rawPath = rawPath[1:]
	}
	out.WriteString(serializePath(rawPath))

	if strings.HasPrefix(rest, "?") {
		query := rest[1:]
		fragment := ""
		hasFragment := false
		if hash := strings.IndexByte(query, '#'); hash >= 0 {
			query, fragment, hasFragment = query[:hash], query[hash+1:], true
		}
		out.WriteString("?")
		out.WriteString(percentEncode(query, inSpecialQuerySet))
		if hasFragment {
			out.WriteString("#")
			out.WriteString(percentEncode(fragment, inFragmentSet))
		}
	} else if strings.HasPrefix(rest, "#") {
		out.WriteString("#")
		out.WriteString(percentEncode(rest[1:], inFragmentSet))
	}
	return out.String(), hasCredentials, true
}

// parseScheme is the scheme state: an ASCII letter, then letters, digits, +, - and ., up to ':'; lower-cased.
func parseScheme(input string) (string, string, bool) {
	if input == "" || !isASCIIAlpha(input[0]) {
		return "", "", false
	}
	for i := 0; i < len(input); i++ {
		c := input[i]
		switch {
		case c == ':':
			return strings.ToLower(input[:i]), input[i+1:], true
		case isASCIIAlpha(c) || c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.':
		default:
			return "", "", false
		}
	}
	return "", "", false
}

func isASCIIAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// serializePath is parse_path for a special URL: segments split at / and \, each percent-encoded with the path
// set, then the single-dot and double-dot segments (also as %2e) resolved. The result starts with '/'.
func serializePath(raw string) string {
	var segments []string
	start := 0
	for i := 0; i <= len(raw); i++ {
		if i < len(raw) && raw[i] != '/' && raw[i] != '\\' {
			continue
		}
		segment := percentEncode(raw[start:i], inPathSet)
		endsWithSlash := i < len(raw)
		switch strings.ToLower(segment) {
		case "..", "%2e%2e", "%2e.", ".%2e":
			if len(segments) > 0 {
				segments = segments[:len(segments)-1]
			}
			if !endsWithSlash {
				segments = append(segments, "")
			}
		case ".", "%2e":
			if !endsWithSlash {
				segments = append(segments, "")
			}
		default:
			segments = append(segments, segment)
		}
		start = i + 1
	}
	return "/" + strings.Join(segments, "/")
}

// The percent-encode sets of the WHATWG parser (CONTROLS and every non-ASCII byte are always encoded).
func inFragmentSet(c byte) bool {
	return c < 0x20 || c == 0x7f || c == ' ' || c == '"' || c == '<' || c == '>' || c == '`'
}

func inPathSet(c byte) bool {
	return inFragmentSet(c) || c == '#' || c == '?' || c == '{' || c == '}'
}

func inSpecialQuerySet(c byte) bool {
	return c < 0x20 || c == 0x7f || c == ' ' || c == '"' || c == '#' || c == '<' || c == '>' || c == '\''
}

func percentEncode(value string, inSet func(byte) bool) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 0x80 || inSet(c) {
			fmt.Fprintf(&out, "%%%02X", c)
		} else {
			out.WriteByte(c)
		}
	}
	return out.String()
}

// parseHost parses the host of a special URL and serializes it.
func parseHost(input string) (string, bool) {
	if strings.HasPrefix(input, "[") {
		if !strings.HasSuffix(input, "]") || len(input) < 2 {
			return "", false
		}
		pieces, ok := parseIPv6(input[1 : len(input)-1])
		if !ok {
			return "", false
		}
		return "[" + serializeIPv6(pieces) + "]", true
	}
	domain, ok := domainToASCII(percentDecode(input))
	if !ok || domain == "" {
		return "", false
	}
	if endsInANumber(domain) {
		address, ok := parseIPv4(domain)
		if !ok {
			return "", false
		}
		return fmt.Sprintf("%d.%d.%d.%d", address>>24, address>>16&0xff, address>>8&0xff, address&0xff), true
	}
	return domain, true
}

func percentDecode(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			high, _ := strconv.ParseUint(s[i+1:i+3], 16, 8)
			out = append(out, byte(high))
			i += 2
			continue
		}
		out = append(out, s[i])
	}
	return string(out)
}

func isHex(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }

// urlIDNA is the WHATWG "domain to ASCII" profile (UTS 46 non-transitional, CheckHyphens=false, CheckBidi and
// CheckJoiners on, no DNS length check); forbidden domain code points are checked separately. The same profile as the mail sanitizer's port.
var urlIDNA = idna.New(
	idna.MapForLookup(),
	idna.Transitional(false),
	idna.CheckHyphens(false),
	idna.CheckJoiners(true),
	idna.BidiRule(),
	idna.StrictDomainName(false),
	idna.VerifyDNSLength(false),
)

// domainToASCII converts a domain to ASCII with urlIDNA and checks its forbidden code points.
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
	punycode := false
	for _, label := range strings.Split(domain, ".") {
		if len(label) >= 4 && strings.EqualFold(label[:4], "xn--") {
			punycode = true
			// idna refuses a Punycode label that ends with a hyphen before decoding it ("xn--" alone included).
			if strings.HasSuffix(label, "-") {
				return "", false
			}
		}
	}
	if ascii && !punycode {
		lower := strings.ToLower(domain)
		if forbiddenDomain(lower) {
			return "", false
		}
		return lower, true
	}
	out, err := urlIDNA.ToASCII(domain)
	if err != nil || forbiddenDomain(out) {
		return "", false
	}
	return out, true
}

// forbiddenDomain reports a forbidden domain code point: C0 controls, space, DEL and %#/:<>?@[\]^|.
func forbiddenDomain(domain string) bool {
	for _, r := range domain {
		if r <= ' ' || r == 0x7f || strings.ContainsRune("%#/:<>?@[\\]^|", r) {
			return true
		}
	}
	return false
}

// endsInANumber is the WHATWG ends-in-a-number checker.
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
	_, _, err := parseIPv4Number(last)
	return err == nil
}

type invalidNumber struct{}

func (invalidNumber) Error() string { return "invalid IPv4 number" }

// parseIPv4Number returns the value, or overflow when it does not fit a u32.
func parseIPv4Number(input string) (value uint32, overflow bool, err error) {
	if input == "" {
		return 0, false, invalidNumber{}
	}
	radix := 10
	if strings.HasPrefix(input, "0x") || strings.HasPrefix(input, "0X") {
		input, radix = input[2:], 16
	} else if len(input) >= 2 && input[0] == '0' {
		input, radix = input[1:], 8
	}
	if input == "" {
		return 0, false, nil
	}
	for i := 0; i < len(input); i++ {
		c := input[i]
		valid := false
		switch radix {
		case 8:
			valid = c >= '0' && c <= '7'
		case 10:
			valid = c >= '0' && c <= '9'
		case 16:
			valid = isHex(c)
		}
		if !valid {
			return 0, false, invalidNumber{}
		}
	}
	number, err := strconv.ParseUint(input, radix, 32)
	if err != nil {
		return 0, true, nil
	}
	return uint32(number), false, nil
}

// parseIPv4 is the WHATWG IPv4 parser.
func parseIPv4(input string) (uint32, bool) {
	parts := strings.Split(input, ".")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > 4 || len(parts) == 0 {
		return 0, false
	}
	numbers := make([]uint32, 0, len(parts))
	for _, part := range parts {
		n, overflow, err := parseIPv4Number(part)
		if err != nil || overflow {
			return 0, false
		}
		numbers = append(numbers, n)
	}
	address := numbers[len(numbers)-1]
	numbers = numbers[:len(numbers)-1]
	if uint64(address) > uint64(^uint32(0))>>(8*uint(len(numbers))) {
		return 0, false
	}
	for counter, n := range numbers {
		if n > 255 {
			return 0, false
		}
		address += n << (8 * (3 - uint(counter)))
	}
	return address, true
}

// parseIPv6 is the WHATWG IPv6 parser.
func parseIPv6(s string) ([8]uint16, bool) {
	var pieces [8]uint16
	input := []byte(s)
	n := len(input)
	if n < 2 {
		return pieces, false
	}
	pointer, compress, i := 0, -1, 0
	if input[0] == ':' {
		if input[1] != ':' {
			return pieces, false
		}
		i, pointer, compress = 2, 1, 1
	}
	isIPv4 := false
	for i < n {
		if pointer == 8 {
			return pieces, false
		}
		if input[i] == ':' {
			if compress >= 0 {
				return pieces, false
			}
			i++
			pointer++
			compress = pointer
			continue
		}
		start := i
		end := min(n, start+4)
		var value uint16
		for i < end && isHex(input[i]) {
			digit, _ := strconv.ParseUint(string(input[i]), 16, 8)
			value = value*16 + uint16(digit)
			i++
		}
		if i < n {
			switch input[i] {
			case '.':
				if i == start || pointer > 6 {
					return pieces, false
				}
				i = start
				isIPv4 = true
			case ':':
				i++
				if i == n {
					return pieces, false
				}
			default:
				return pieces, false
			}
		}
		if isIPv4 {
			break
		}
		pieces[pointer] = value
		pointer++
	}
	if isIPv4 {
		if pointer > 6 {
			return pieces, false
		}
		seen := 0
		for i < n {
			if seen > 0 {
				if seen < 4 && input[i] == '.' {
					i++
				} else {
					return pieces, false
				}
			}
			piece := -1
			for i < n && input[i] >= '0' && input[i] <= '9' {
				digit := int(input[i] - '0')
				switch piece {
				case -1:
					piece = digit
				case 0:
					return pieces, false
				default:
					piece = piece*10 + digit
					if piece > 255 {
						return pieces, false
					}
				}
				i++
			}
			if piece < 0 {
				return pieces, false
			}
			pieces[pointer] = pieces[pointer]*0x100 + uint16(piece)
			seen++
			if seen == 2 || seen == 4 {
				pointer++
			}
		}
		if seen != 4 {
			return pieces, false
		}
	}
	if i < n {
		return pieces, false
	}
	if compress >= 0 {
		swaps := pointer - compress
		pointer = 7
		for swaps > 0 {
			pieces[pointer], pieces[compress+swaps-1] = pieces[compress+swaps-1], pieces[pointer]
			swaps--
			pointer--
		}
	} else if pointer != 8 {
		return pieces, false
	}
	return pieces, true
}

// serializeIPv6 writes lower-case hex, the longest run of two or more zero pieces (the first on a
// tie) compressed.
func serializeIPv6(pieces [8]uint16) string {
	longest, longestLength, start := -1, -1, -1
	finish := func(end int) {
		if start >= 0 && end-start > longestLength {
			longest, longestLength = start, end-start
		}
	}
	for i := range 8 {
		if pieces[i] == 0 {
			if start < 0 {
				start = i
			}
		} else {
			finish(i)
			start = -1
		}
	}
	finish(8)
	compressStart, compressEnd := -1, -2
	if longestLength >= 2 {
		compressStart, compressEnd = longest, longest+longestLength
	}
	var out strings.Builder
	for i := 0; i < 8; i++ {
		if i == compressStart {
			out.WriteString(":")
			if i == 0 {
				out.WriteString(":")
			}
			if compressEnd >= 8 {
				break
			}
			i = compressEnd
		}
		out.WriteString(strconv.FormatUint(uint64(pieces[i]), 16))
		if i < 7 {
			out.WriteString(":")
		}
	}
	return out.String()
}
