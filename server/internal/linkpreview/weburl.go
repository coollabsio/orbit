package linkpreview

import (
	"net/netip"
	"strconv"
	"strings"
)

// webURL is an http or https URL as the WHATWG parser parses and serializes it: the parts a link
// preview reads. Other schemes do not parse here; a link preview never reads them.
type webURL struct {
	scheme             string
	username, password string // serialized (percent-encoded)
	host               string // serialized; an IPv6 address in brackets
	// ip is the address of an IPv4 or IPv6 host; invalid for a domain.
	ip       netip.Addr
	port     int // 0: the scheme's default
	path     string
	query    *string
	fragment *string
}

func defaultPort(scheme string) int {
	if scheme == "https" {
		return 443
	}
	return 80
}

// cleanInput cleans the input as the WHATWG parser does: C0 controls and spaces at both ends go, and ASCII tab and
// newline go everywhere.
func cleanInput(input string) string {
	input = strings.TrimFunc(input, func(r rune) bool { return r <= ' ' })
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, input)
}

// parseWebURL parses an http(s) URL as the WHATWG parser does.
func parseWebURL(input string) (*webURL, bool) {
	scheme, rest, ok := parseScheme(cleanInput(input))
	if !ok || scheme != "http" && scheme != "https" {
		return nil, false
	}
	return parseAfterScheme(scheme, rest)
}

// parseAfterScheme parses what follows "<special scheme>:" when there is no base (special authority ignore
// slashes state onwards).
func parseAfterScheme(scheme, rest string) (*webURL, bool) {
	u := &webURL{scheme: scheme}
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
			return nil, false
		}
		username, password, _ := strings.Cut(userinfo, ":")
		u.username = percentEncode(username, inUserinfoSet)
		u.password = percentEncode(password, inUserinfoSet)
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
		return nil, false
	}
	host, ok := parseHost(rawHost)
	if !ok {
		return nil, false
	}
	u.host = host
	if address, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		u.ip = address
	}
	if strings.HasPrefix(rest, ":") {
		rest = rest[1:]
		port, digits := 0, 0
		for rest != "" && rest[0] >= '0' && rest[0] <= '9' {
			port = port*10 + int(rest[0]-'0')
			if port > 65535 {
				return nil, false
			}
			digits++
			rest = rest[1:]
		}
		if rest != "" && !strings.ContainsRune(`/\?#`, rune(rest[0])) {
			return nil, false
		}
		if digits > 0 && port != defaultPort(scheme) {
			u.port = port
		}
	}
	u.setPathQueryFragment(rest)
	return u, true
}

// setPathQueryFragment is the path start state onwards: a special URL always has a path.
func (u *webURL) setPathQueryFragment(rest string) {
	pathEnd := strings.IndexAny(rest, "?#")
	if pathEnd < 0 {
		pathEnd = len(rest)
	}
	rawPath := rest[:pathEnd]
	rest = rest[pathEnd:]
	if rawPath != "" && (rawPath[0] == '/' || rawPath[0] == '\\') {
		rawPath = rawPath[1:]
	}
	u.path = serializePath(rawPath)
	u.query, u.fragment = nil, nil
	if strings.HasPrefix(rest, "?") {
		query := rest[1:]
		if hash := strings.IndexByte(query, '#'); hash >= 0 {
			fragment := percentEncode(query[hash+1:], inFragmentSet)
			u.fragment = &fragment
			query = query[:hash]
		}
		encoded := percentEncode(query, inSpecialQuerySet)
		u.query = &encoded
	} else if strings.HasPrefix(rest, "#") {
		fragment := percentEncode(rest[1:], inFragmentSet)
		u.fragment = &fragment
	}
}

// inUserinfoSet is the userinfo percent-encode set.
func inUserinfoSet(c byte) bool {
	return inPathSet(c) || strings.IndexByte("/:;=@[\\]^|", c) >= 0
}

// authority is //userinfo@host:port.
func (u *webURL) authority() string {
	var out strings.Builder
	out.WriteString("//")
	if u.username != "" || u.password != "" {
		out.WriteString(u.username)
		if u.password != "" {
			out.WriteString(":" + u.password)
		}
		out.WriteString("@")
	}
	out.WriteString(u.host)
	if u.port != 0 {
		out.WriteString(":" + strconv.Itoa(u.port))
	}
	return out.String()
}

// String is the serialized URL.
func (u *webURL) String() string {
	text := u.scheme + ":" + u.authority() + u.path
	if u.query != nil {
		text += "?" + *u.query
	}
	if u.fragment != nil {
		text += "#" + *u.fragment
	}
	return text
}

// join parses input parsed with u as its base. Only http(s) results parse here; an input of another
// scheme gives false (a link preview keeps https URLs only).
func (u *webURL) join(input string) (*webURL, bool) {
	input = cleanInput(input)
	if scheme, rest, ok := parseScheme(input); ok {
		if scheme != "http" && scheme != "https" {
			return nil, false
		}
		// The base's scheme continues relative to it (special relative or authority state: "http:x" is a path,
		// "http://x" a host); the other special scheme is absolute.
		if scheme != u.scheme {
			return parseAfterScheme(scheme, rest)
		}
		input = rest
	}
	slash := func(c byte) bool { return c == '/' || c == '\\' }
	switch {
	case len(input) >= 2 && slash(input[0]) && slash(input[1]):
		return parseAfterScheme(u.scheme, input)
	case input != "" && slash(input[0]):
		return u.withRest(input), true
	case strings.HasPrefix(input, "?"):
		return u.withRest(u.path + input), true
	case strings.HasPrefix(input, "#"):
		joined := *u
		fragment := percentEncode(input[1:], inFragmentSet)
		joined.fragment = &fragment
		return &joined, true
	case input == "":
		joined := *u
		joined.fragment = nil
		return &joined, true
	}
	// A path relative to the base's folder: its last segment goes.
	directory := u.path[:strings.LastIndexByte(u.path, '/')+1]
	return u.withRest(directory + input), true
}

// withRest is u's scheme and authority with rest parsed as the path, query and fragment.
func (u *webURL) withRest(rest string) *webURL {
	joined := *u
	joined.setPathQueryFragment(rest)
	return &joined
}

// pathSegments is the path split at '/', without the leading one.
func (u *webURL) pathSegments() []string { return strings.Split(u.path[1:], "/") }

// queryPair is the first value of key in the query (application/x-www-form-urlencoded, as query_pairs reads).
func (u *webURL) queryPair(key string) (string, bool) {
	if u.query == nil {
		return "", false
	}
	for _, pair := range strings.Split(*u.query, "&") {
		if pair == "" {
			continue
		}
		name, value, _ := strings.Cut(pair, "=")
		if formDecode(name) == key {
			return formDecode(value), true
		}
	}
	return "", false
}

// formDecode is form_urlencoded's decode: '+' is a space, then percent-decoding, as lossy UTF-8.
func formDecode(text string) string {
	return strings.ToValidUTF8(percentDecode(strings.ReplaceAll(text, "+", " ")), "�")
}

// setHTTPS changes the scheme of an http URL to https: a port that is https's default goes.
func (u *webURL) setHTTPS() {
	u.scheme = "https"
	if u.port == 443 {
		u.port = 0
	}
}
