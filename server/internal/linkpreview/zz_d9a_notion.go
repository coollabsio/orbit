package linkpreview

// WebURLParts is the part of an http(s) URL that the Notion converter reads to find a Notion page id in a
// link.
type WebURLParts struct {
	// Host is a domain in ASCII lower case, an IPv6 address in brackets.
	Host string
	// Segments is the path segments.
	Segments []string
	// Query is the query (percent-encoded), nil when the URL has none.
	Query *string
}

// ParseWebURLParts parses an http(s) URL; ok is false for anything that does not parse as
// http(s).
func ParseWebURLParts(input string) (WebURLParts, bool) {
	u, ok := parseWebURL(input)
	if !ok {
		return WebURLParts{}, false
	}
	return WebURLParts{Host: u.host, Segments: u.pathSegments(), Query: u.query}, true
}
