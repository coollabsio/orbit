package mcp

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The HTTP headers of the MCP streamable HTTP transport.
const (
	headerProtocolVersion = "MCP-Protocol-Version"
	headerMethod          = "Mcp-Method"
	headerName            = "Mcp-Name"
	headerParamPrefix     = "Mcp-Param-"
)

// headerText is http::HeaderValue::to_str: the value when every byte is visible ASCII or a tab.
func headerText(value string) (string, bool) {
	for i := 0; i < len(value); i++ {
		if c := value[i]; c != '\t' && (c < 0x20 || c > 0x7e) {
			return "", false
		}
	}
	return value, true
}

// firstHeader is HeaderMap::get: the first value of the header, if any.
func firstHeader(header http.Header, name string) (string, bool) {
	values := header.Values(name)
	if len(values) == 0 {
		return "", false
	}
	return values[0], true
}

// firstHeaderText is headers.get(name).and_then(|v| v.to_str().ok()).
func firstHeaderText(header http.Header, name string) (string, bool) {
	value, ok := firstHeader(header, name)
	if !ok {
		return "", false
	}
	return headerText(value)
}

// lossy is String::from_utf8_lossy, one U+FFFD for each byte of an invalid sequence.
func lossy(value string) string {
	if utf8.ValidString(value) {
		return value
	}
	var out strings.Builder
	for i := 0; i < len(value); {
		r, size := utf8.DecodeRuneInString(value[i:])
		if r == utf8.RuneError && size == 1 {
			out.WriteRune(utf8.RuneError)
		} else {
			out.WriteString(value[i : i+size])
		}
		i += size
	}
	return out.String()
}

// authority is a host and an optional port, as the MCP transport defines it: the host in lower case without
// IPv6 brackets.
type authority struct {
	host    string
	port    uint16
	hasPort bool
}

// uriChars marks the bytes that http::uri accepts in an authority (URI_CHARS); '/', '?' and '#' end it.
var uriChars = func() (table [256]bool) {
	for _, c := range []byte("!#$&'()*+,-./0123456789:;=?@ABCDEFGHIJKLMNOPQRSTUVWXYZ[]_abcdefghijklmnopqrstuvwxyz~") {
		table[c] = true
	}
	return table
}()

// authorityEnd is http's validate_authority_bytes: the end of the authority in s, or false when s is not one.
func authorityEnd(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	colons, startBracket, endBracket, percent := 0, false, false, false
	end, at := len(s), len(s)
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b == '/' || b == '?' || b == '#' {
			end = i
			break
		}
		switch {
		case !uriChars[b]:
			if b != '%' {
				return 0, false
			}
			percent = true
		case b == ':':
			if colons >= 8 {
				return 0, false
			}
			colons++
		case b == '[':
			if percent || startBracket {
				return 0, false
			}
			startBracket = true
		case b == ']':
			if !startBracket || endBracket {
				return 0, false
			}
			endBracket = true
			colons, percent = 0, false
		case b == '@':
			at = i
			colons, percent = 0, false
		}
	}
	if startBracket != endBracket || colons > 1 || (end > 0 && at == end-1) || percent {
		return 0, false
	}
	return end, true
}

// parseAuthority is http::uri::Authority::try_from followed by host() and port_u16(), normalized.
func parseAuthority(s string) (authority, bool) {
	end, ok := authorityEnd(s)
	if !ok || end != len(s) {
		return authority{}, false
	}
	return authorityOf(s), true
}

// authorityOf splits a valid authority into its normalized host and its port.
func authorityOf(s string) authority {
	hostPort := s[strings.LastIndexByte(s, '@')+1:]
	var host string
	if hostPort[0] == '[' {
		host = hostPort[:strings.IndexByte(hostPort, ']')+1]
	} else {
		host, _, _ = strings.Cut(hostPort, ":")
	}
	out := authority{host: normalizeHost(host)}
	if i := strings.LastIndexByte(s, ':'); i >= 0 {
		out.port, out.hasPort = parseU16(s[i+1:])
	}
	return out
}

// parseU16 parses a u16 port: an optional '+', then decimal digits.
func parseU16(s string) (uint16, bool) {
	s = strings.TrimPrefix(s, "+")
	if s == "" || strings.ContainsFunc(s, func(r rune) bool { return r < '0' || r > '9' }) {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 16)
	return uint16(n), err == nil
}

func normalizeHost(host string) string {
	return strings.ToLower(strings.Trim(host, "[]"))
}

// origin is a normalized origin: null, or a scheme, a host and an optional port.
type origin struct {
	null   bool
	scheme string
	authority
}

// parseOrigin is parse_origin_value: the scheme and authority of an absolute URI, or "null".
func parseOrigin(value string) (origin, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return origin{}, false
	}
	if strings.EqualFold(value, "null") {
		return origin{null: true}, true
	}
	scheme, rest, ok := strings.Cut(value, "://")
	if !ok || scheme == "" || len(scheme) > 64 || strings.ContainsFunc(scheme, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '+' || r == '-' || r == '.')
	}) {
		return origin{}, false
	}
	end, ok := authorityEnd(rest)
	if !ok || end == 0 {
		return origin{}, false
	}
	for i := end; i < len(rest); i++ {
		if c := rest[i]; !uriChars[c] && c != '%' {
			return origin{}, false
		}
	}
	return origin{scheme: strings.ToLower(scheme), authority: authorityOf(rest[:end])}, true
}

// allowedOrigin is parse_allowed_origin for the one origin this server allows (the public origin): a port that
// is absent matches any port, as the 0.5.1 server did for an entry without a port.
type allowedOrigin struct {
	origin
	valid bool
}

func (a allowedOrigin) allows(o origin) bool {
	switch {
	case !a.valid:
		return false
	case a.null || o.null:
		return a.null && o.null
	case a.scheme != o.scheme || a.host != o.host:
		return false
	case !a.hasPort:
		return true
	}
	port, hasPort := o.port, o.hasPort
	if !hasPort {
		switch o.scheme {
		case "http":
			port, hasPort = 80, true
		case "https":
			port, hasPort = 443, true
		}
	}
	return hasPort && port == a.port
}

// dnsRebindingGuard is the host and origin part of StreamableHttpServerConfig for this server: allowed_hosts is
// the authority of the public origin, allowed_origins the public origin, with enforced origin validation.
type dnsRebindingGuard struct {
	host       authority
	hostValid  bool
	allowed    allowedOrigin
	allowedRaw string
}

func newDNSRebindingGuard(publicOrigin string) dnsRebindingGuard {
	hostPart := publicOrigin
	if _, rest, ok := strings.Cut(publicOrigin, "://"); ok {
		hostPart = rest
	}
	hostPart = strings.TrimRight(hostPart, "/")
	guard := dnsRebindingGuard{allowedRaw: publicOrigin}
	// parse_allowed_authority: a value that is not an authority is compared as a host without a port.
	if trimmed := strings.TrimSpace(hostPart); trimmed != "" {
		guard.hostValid = true
		if parsed, ok := parseAuthority(trimmed); ok {
			guard.host = parsed
		} else {
			guard.host = authority{host: normalizeHost(trimmed)}
		}
	}
	if parsed, ok := parseOrigin(publicOrigin); ok {
		guard.allowed = allowedOrigin{origin: parsed, valid: true}
	}
	return guard
}

// check is validate_dns_rebinding_headers.
func (g dnsRebindingGuard) check(r *http.Request) *reply {
	host, ok := headerText(r.Host)
	if !ok {
		return textReply(http.StatusBadRequest, "text/plain; charset=utf-8", "Bad Request: Invalid Host header encoding")
	}
	if host == "" {
		return textReply(http.StatusBadRequest, "text/plain; charset=utf-8", "Bad Request: missing Host header")
	}
	parsed, ok := parseAuthority(host)
	if !ok {
		return textReply(http.StatusBadRequest, "text/plain; charset=utf-8", "Bad Request: Invalid Host header")
	}
	if !g.hostValid || parsed.host != g.host.host || (g.host.hasPort && (!parsed.hasPort || parsed.port != g.host.port)) {
		return textReply(http.StatusForbidden, "", "Forbidden: Host header is not allowed")
	}
	value, present := firstHeader(r.Header, "Origin")
	if !present {
		return nil
	}
	text, ok := headerText(value)
	if !ok {
		return textReply(http.StatusForbidden, "", "Forbidden: Invalid Origin header encoding")
	}
	o, ok := parseOrigin(text)
	if !ok {
		return textReply(http.StatusForbidden, "", "Forbidden: Invalid Origin header")
	}
	if !g.allowed.allows(o) {
		return textReply(http.StatusForbidden, "", "Forbidden: Origin header is not allowed")
	}
	return nil
}

// uniqueHeader is mcp_headers::header_str: the only value of a header (as text, if it is text), or a refusal
// when it is given more than once.
func uniqueHeader(header http.Header, name string) (value string, present bool, reason string) {
	values := header.Values(name)
	switch len(values) {
	case 0:
		return "", false, ""
	case 1:
		value, ok := headerText(values[0])
		return value, ok, ""
	default:
		return "", false, "duplicate " + name + " header"
	}
}

// decodeHeaderValue reverses the client's =?base64?…?= wrapping; false for invalid Base64 or UTF-8.
func decodeHeaderValue(value string) (string, bool) {
	inner, ok := strings.CutPrefix(value, "=?base64?")
	if ok {
		inner, ok = strings.CutSuffix(inner, "?=")
	}
	if !ok {
		return value, true
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(inner)
	if err != nil || !utf8.Valid(decoded) {
		return "", false
	}
	return string(decoded), true
}

// nameKey is the params key that Mcp-Name repeats (extract_name).
func nameKey(method string) string {
	switch method {
	case "tools/call", "prompts/get":
		return "name"
	case "resources/read", "resources/subscribe", "resources/unsubscribe":
		return "uri"
	case "tasks/get", "tasks/update", "tasks/cancel":
		return "taskId"
	}
	return ""
}

// validateStandardHeaders is validate_standard_headers (SEP-2243): from protocol version 2026-07-28, Mcp-Method
// (and Mcp-Name, Mcp-Param-*) must repeat the body.
func (s *Server) validateStandardHeaders(header http.Header, m *message) *reply {
	version, ok := firstHeaderText(header, headerProtocolVersion)
	if !ok || version < versionPerRequest {
		return nil
	}
	var id json.RawMessage
	switch {
	case m.is("initialize"):
		values := header.Values(headerMethod)
		switch {
		case len(values) == 0:
			return nil
		case len(values) > 1:
			return headerMismatch(m.id, "multiple Mcp-Method header values supplied; initialize requires exactly one")
		case values[0] != "initialize":
			return headerMismatch(m.id, fmt.Sprintf("Mcp-Method header `%s` does not match body method `initialize`",
				lossy(values[0])))
		}
		return nil
	case m.kind == kindRequest:
		id = m.id
	case m.kind != kindNotification:
		return nil
	}
	if reason := s.requestHeaderMismatch(header, m); reason != "" {
		return headerMismatch(id, reason)
	}
	return nil
}

// requestHeaderMismatch is mcp_headers::validate_request_headers: the reason the headers do not match the body.
func (s *Server) requestHeaderMismatch(header http.Header, m *message) string {
	value, present, reason := uniqueHeader(header, headerMethod)
	switch {
	case reason != "":
		return reason
	case !present:
		return "missing required Mcp-Method header"
	case value != m.method:
		return fmt.Sprintf("Mcp-Method header `%s` does not match body method `%s`", value, m.method)
	}
	if key := nameKey(m.method); key != "" {
		if expected, ok := stringValue(m.param(key)); ok {
			raw, present, reason := uniqueHeader(header, headerName)
			switch {
			case reason != "":
				return reason
			case !present:
				return fmt.Sprintf("missing required Mcp-Name header for `%s`", m.method)
			}
			decoded, ok := decodeHeaderValue(raw)
			if !ok {
				return "Mcp-Name header is not valid Base64"
			}
			if decoded != expected {
				return fmt.Sprintf("Mcp-Name header `%s` does not match body value `%s`", decoded, expected)
			}
		}
	}
	if m.method != "tools/call" {
		return ""
	}
	name, ok := stringValue(m.param("name"))
	if !ok {
		return ""
	}
	schema := s.tools.Schema(name)
	if schema == nil {
		return ""
	}
	arguments, _ := lastFields(m.param("arguments"))
	for _, annotation := range paramHeaderAnnotations(schema) {
		full := headerParamPrefix + annotation.header
		raw, present, reason := uniqueHeader(header, full)
		if reason != "" {
			return reason
		}
		expected, hasValue := primitiveText(arguments[annotation.property])
		switch {
		case !present && !hasValue:
		case present && !hasValue:
			return fmt.Sprintf("unexpected %s header for absent or null `%s`", full, annotation.property)
		case !present:
			return fmt.Sprintf("missing %s header for `%s`", full, annotation.property)
		default:
			decoded, ok := decodeHeaderValue(raw)
			if !ok {
				return full + " header is not valid Base64"
			}
			if decoded != expected {
				return fmt.Sprintf("%s header `%s` does not match body value `%s`", full, decoded, expected)
			}
		}
	}
	return ""
}

type paramAnnotation struct{ property, header string }

// paramHeaderAnnotations is param_header_annotations: the top-level properties with an x-mcp-header, in the
// order of the schema's (sorted) properties.
func paramHeaderAnnotations(schema json.RawMessage) []paramAnnotation {
	var parsed struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(schema, &parsed) != nil {
		return nil
	}
	var out []paramAnnotation
	for _, property := range sortedKeys(parsed.Properties) {
		var annotated struct {
			Header *string `json:"x-mcp-header"`
		}
		if json.Unmarshal(parsed.Properties[property], &annotated) == nil && annotated.Header != nil && *annotated.Header != "" {
			out = append(out, paramAnnotation{property, *annotated.Header})
		}
	}
	return out
}

// primitiveText is primitive_to_string for a value that is present and not null.
func primitiveText(raw json.RawMessage) (string, bool) {
	switch jsonKind(raw) {
	case '"':
		return stringValue(raw)
	case 't', 'f':
		return string(raw), true
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return serdeNumberText(raw), true
	}
	return "", false
}

// validateProtocolVersionHeader is validate_protocol_version_header: a present MCP-Protocol-Version must be text
// and, unless the request names its version in _meta, a version this server knows.
func validateProtocolVersionHeader(header http.Header, allowUnknown bool) *reply {
	value, present := firstHeader(header, headerProtocolVersion)
	if !present {
		return nil
	}
	version, ok := headerText(value)
	if !ok {
		return textReply(http.StatusBadRequest, "", "Bad Request: Invalid MCP-Protocol-Version header encoding")
	}
	if !allowUnknown && !knownVersion(version) {
		return textReply(http.StatusBadRequest, "", "Bad Request: Unsupported MCP-Protocol-Version: "+version)
	}
	return nil
}

// validateHeaderMatchesInitBody is validate_header_matches_init_body: a present MCP-Protocol-Version must equal
// the version that initialize asks for.
func validateHeaderMatchesInitBody(header http.Header, m *message) *reply {
	value, present := firstHeader(header, headerProtocolVersion)
	if !present {
		return nil
	}
	version, ok := headerText(value)
	if !ok {
		return rpcErrorReply(http.StatusBadRequest, m.id, &RPCError{Code: codeInvalidRequest,
			Message: "Invalid Request: MCP-Protocol-Version header is not valid UTF-8"})
	}
	if requested := m.initializeVersion(); version != requested {
		return rpcErrorReply(http.StatusBadRequest, m.id, &RPCError{Code: codeInvalidRequest, Message: fmt.Sprintf(
			"Invalid Request: MCP-Protocol-Version header (%s) does not match initialize params.protocolVersion (%s)",
			version, requested)})
	}
	return nil
}

// validateRequestProtocolVersionMeta is validate_request_protocol_version_meta: the version in _meta and the
// MCP-Protocol-Version header must agree, and server/discover (or a 2026-07-28 header) needs the _meta fields.
func validateRequestProtocolVersionMeta(header http.Header, m *message) *reply {
	if m.kind != kindRequest || m.is("initialize") {
		return nil
	}
	headerVersion, hasHeader := firstHeaderText(header, headerProtocolVersion)
	metaVersion, hasMeta := m.metaVersion()
	if !hasMeta {
		if m.is("server/discover") || (hasHeader && headerVersion >= versionPerRequest) {
			return rpcErrorReply(http.StatusBadRequest, m.id, invalidParams(
				"Invalid params: request _meta is missing or has malformed required fields: "+
					strings.Join(m.missingMetaKeys(), ", ")))
		}
		return nil
	}
	if !hasHeader {
		return headerMismatch(m.id, "request _meta protocolVersion requires MCP-Protocol-Version header")
	}
	if headerVersion != metaVersion {
		return headerMismatch(m.id, fmt.Sprintf(
			"MCP-Protocol-Version header (%s) does not match request _meta protocolVersion (%s)", headerVersion, metaVersion))
	}
	return nil
}

func headerMismatch(id json.RawMessage, message string) *reply {
	return rpcErrorReply(http.StatusBadRequest, id, &RPCError{Code: codeHeaderMismatch, Message: message})
}
