package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// The protocol versions that the 0.5.1 server (rmcp 3.5) knew, oldest first. Versions are dated
// YYYY-MM-DD, so this server compares them as strings.
var knownVersions = []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25", "2026-07-28"}

const (
	// versionAssumed is the version of a request without MCP-Protocol-Version.
	versionAssumed = "2025-03-26"
	// versionLatestHandshake is the newest version with an initialize handshake (LATEST_WITH_INITIALIZE).
	versionLatestHandshake = "2025-11-25"
	// versionPerRequest replaced initialize with per-request _meta (SEP-2567), and brought the standard headers
	// (SEP-2243) and resultType (SEP-2322).
	versionPerRequest = "2026-07-28"
)

func knownVersion(version string) bool { return slices.Contains(knownVersions, version) }

// The request _meta keys of the per-request lifecycle.
const (
	metaProtocolVersion    = "io.modelcontextprotocol/protocolVersion"
	metaClientCapabilities = "io.modelcontextprotocol/clientCapabilities"
)

// The MCP error codes beyond JSON-RPC's.
const (
	codeHeaderMismatch     = -32020
	codeMissingCapability  = -32021
	codeUnsupportedVersion = -32022
	codeResourceNotFound   = -32002
)

type messageKind int

const (
	kindRequest messageKind = iota
	kindNotification
	kindResponse
	kindError
)

// message is a ClientJsonRpcMessage as the rmcp library of the 0.5.1 server read it (untagged). A request whose params do not
// fit the type of its method falls through to CustomRequest, which every handler answers "method not found".
type message struct {
	kind messageKind
	// id is the request id written back as the 0.5.1 server wrote it; nil for a notification.
	id     json.RawMessage
	method string
	// params is the params object, nil when absent or null.
	params json.RawMessage
	// meta is params._meta, nil when absent or null.
	meta map[string]json.RawMessage
	// typed: the request matched its method's ClientRequest variant, not CustomRequest. Only set for the
	// methods whose answer depends on it.
	typed bool
}

// is reports whether m is a request of the given typed variant.
func (m *message) is(method string) bool {
	return m.kind == kindRequest && m.typed && m.method == method
}

// param is params[key] as the 0.5.1 server read it (the last of duplicate keys); nil when absent.
func (m *message) param(key string) json.RawMessage {
	fields, _ := lastFields(m.params)
	return fields[key]
}

// metaVersion is RequestMetaObject::protocol_version: any string.
func (m *message) metaVersion() (string, bool) {
	return stringValue(m.meta[metaProtocolVersion])
}

// missingMetaKeys is missing_required_keys(2026-07-28).
func (m *message) missingMetaKeys() []string {
	var missing []string
	if _, ok := m.metaVersion(); !ok {
		missing = append(missing, metaProtocolVersion)
	}
	if raw := m.meta[metaClientCapabilities]; raw == nil || !clientCapabilities(raw) {
		missing = append(missing, metaClientCapabilities)
	}
	return missing
}

func (m *message) initializeVersion() string {
	version, _ := stringValue(m.param("protocolVersion"))
	return version
}

// parseMessage matches a JSON value against the JSON-RPC message variants in the order of the 0.5.1 server: request, response,
// notification, error.
func parseMessage(raw json.RawMessage) (*message, bool) {
	object, ok := parseObject(raw)
	if !ok {
		return parseSeqMessage(raw)
	}
	if version, ok := object.get("jsonrpc"); !ok || !isJSONRPCVersion(version) {
		return nil, false
	}
	id, idUnique := object.get("id")
	requestID := serdeRequestID(id)
	method, methodUnique := object.get("method")
	methodName, isMethod := stringValue(method)
	params, paramsUnique := object.get("params")
	meta, paramsValid := requestParams(params)
	paramsValid = paramsValid && paramsUnique
	if methodUnique && isMethod && paramsValid {
		if idUnique && requestID != nil {
			m := &message{kind: kindRequest, id: requestID, method: methodName, meta: meta}
			if jsonKind(params) == '{' {
				m.params = params
			}
			m.typed = typedRequest(methodName, m.params)
			return m, true
		}
	}
	if result, ok := object.get("result"); ok && result != nil && idUnique && requestID != nil {
		return &message{kind: kindResponse, id: requestID}, true
	}
	if methodUnique && isMethod && paramsValid {
		m := &message{kind: kindNotification, method: methodName, meta: meta}
		if jsonKind(params) == '{' {
			m.params = params
		}
		return m, true
	}
	errorData, errorUnique := object.get("error")
	if idUnique && (id == nil || jsonKind(id) == 'n' || requestID != nil) && errorUnique && isErrorData(errorData) {
		return &message{kind: kindError}, true
	}
	return nil, false
}

// parseSeqMessage: the 0.5.1 server read a message from an array too, so ["2.0", id, result] is a
// response and ["2.0", null, {error}] an error.
func parseSeqMessage(raw json.RawMessage) (*message, bool) {
	var items []json.RawMessage
	if jsonKind(raw) != '[' || json.Unmarshal(raw, &items) != nil || len(items) != 3 || !isJSONRPCVersion(items[0]) {
		return nil, false
	}
	if id := serdeRequestID(items[1]); id != nil {
		return &message{kind: kindResponse, id: id}, true
	}
	if jsonKind(items[1]) == 'n' && isErrorData(items[2]) {
		return &message{kind: kindError}, true
	}
	return nil, false
}

func isJSONRPCVersion(raw json.RawMessage) bool {
	version, ok := stringValue(raw)
	return ok && version == "2.0"
}

// requestParams checks params as WithMeta does: absent, null, or an object whose _meta is absent, null or an
// object. It returns the _meta object.
func requestParams(params json.RawMessage) (map[string]json.RawMessage, bool) {
	switch jsonKind(params) {
	case 0, 'n':
		return nil, true
	case '{':
	default:
		return nil, false
	}
	object, _ := parseObject(params)
	meta, unique := object.get("_meta")
	if !unique {
		return nil, false
	}
	switch jsonKind(meta) {
	case 0, 'n':
		return nil, true
	case '{':
		fields, _ := lastFields(meta)
		return fields, true
	}
	return nil, false
}

// typedRequest reports whether params fit the ClientRequest variant of method, for the methods whose answer
// differs from CustomRequest's. The list methods and ping take any params: a flattened Option that fails to
// parse becomes None.
func typedRequest(method string, params json.RawMessage) bool {
	switch method {
	case "ping", "tools/list", "resources/list", "resources/templates/list", "prompts/list":
		return true
	case "server/discover":
		return params != nil
	case "initialize":
		return params != nil && initializeParams(params)
	case "tools/call":
		return params != nil && callToolParams(params)
	case "completion/complete":
		return params != nil && completeParams(params)
	}
	return false
}

// isErrorData is ErrorData's shape: an i32 code, a string message, any data.
func isErrorData(raw json.RawMessage) bool {
	return structOf(required("code", isI32), required("message", isString), optional("data", anyValue))(raw)
}

// shape checks a JSON value against a message type of the 0.5.1 server.
type shape func(json.RawMessage) bool

type fieldShape struct {
	name     string
	check    shape
	optional bool
}

func required(name string, check shape) fieldShape { return fieldShape{name: name, check: check} }

// optional is an Option field: absent or null is None.
func optional(name string, check shape) fieldShape {
	return fieldShape{name: name, check: check, optional: true}
}

// structOf is a derived struct: an object with the fields; unknown keys are ignored, a known key given twice
// fails. A struct also reads from an array of exactly its fields, in order.
func structOf(fields ...fieldShape) shape {
	return func(raw json.RawMessage) bool {
		var items []json.RawMessage
		if jsonKind(raw) == '[' {
			if json.Unmarshal(raw, &items) != nil || len(items) != len(fields) {
				return false
			}
			for i, field := range fields {
				if !(field.optional && jsonKind(items[i]) == 'n') && !field.check(items[i]) {
					return false
				}
			}
			return true
		}
		object, ok := parseObject(raw)
		if !ok {
			return false
		}
		for _, field := range fields {
			value, unique := object.get(field.name)
			switch {
			case !unique:
				return false
			case value == nil || (field.optional && jsonKind(value) == 'n'):
				if !field.optional {
					return false
				}
			case !field.check(value):
				return false
			}
		}
		return true
	}
}

func anyValue(json.RawMessage) bool     { return true }
func isString(raw json.RawMessage) bool { return jsonKind(raw) == '"' }
func isBool(raw json.RawMessage) bool   { return jsonKind(raw) == 't' || jsonKind(raw) == 'f' }
func isObject(raw json.RawMessage) bool { return jsonKind(raw) == '{' }
func isI32(raw json.RawMessage) bool    { _, ok := serdeInteger(raw, 32); return ok }
func oneOf(values ...string) shape {
	return func(raw json.RawMessage) bool {
		value, ok := stringValue(raw)
		return ok && slices.Contains(values, value)
	}
}

// mapOf is a map with string keys (BTreeMap, HashMap): an object whose values all fit.
func mapOf(check shape) shape {
	return func(raw json.RawMessage) bool {
		fields, ok := lastFields(raw)
		if !ok {
			return false
		}
		for _, value := range fields {
			if !check(value) {
				return false
			}
		}
		return true
	}
}

func arrayOf(check shape) shape {
	return func(raw json.RawMessage) bool {
		var items []json.RawMessage
		if jsonKind(raw) != '[' || json.Unmarshal(raw, &items) != nil {
			return false
		}
		for _, item := range items {
			if !check(item) {
				return false
			}
		}
		return true
	}
}

// The params types of the typed requests that Orbit answers differently from a custom request.
var (
	clientCapabilities = structOf(
		optional("experimental", mapOf(isObject)),
		optional("extensions", mapOf(isObject)),
		optional("roots", structOf(optional("listChanged", isBool))),
		optional("sampling", structOf(optional("tools", isObject), optional("context", isObject))),
		optional("elicitation", structOf(
			optional("form", structOf(optional("schemaValidation", isBool))),
			optional("url", structOf()))),
	)
	implementation = structOf(
		required("name", isString),
		optional("title", isString),
		required("version", isString),
		optional("description", isString),
		optional("icons", arrayOf(structOf(
			required("src", isString),
			optional("mimeType", isString),
			optional("sizes", arrayOf(isString)),
			optional("theme", oneOf("light", "dark"))))),
		optional("websiteUrl", isString),
	)
	initializeParams = structOf(
		required("protocolVersion", isString),
		required("capabilities", clientCapabilities),
		required("clientInfo", implementation),
	)
	callToolParams = structOf(
		required("name", isString),
		optional("arguments", isObject),
		optional("inputResponses", mapOf(anyValue)),
		optional("requestState", isString),
	)
	completeParams = structOf(
		required("ref", completionReference),
		required("argument", structOf(required("name", isString), required("value", isString))),
		optional("context", structOf(optional("arguments", mapOf(isString)))),
	)
)

// completionReference is Reference, tagged by "type".
func completionReference(raw json.RawMessage) bool {
	object, ok := parseObject(raw)
	if !ok {
		return false
	}
	tag, unique := object.get("type")
	kind, isText := stringValue(tag)
	if !unique || !isText {
		return false
	}
	switch kind {
	case "ref/resource":
		return structOf(required("uri", isString))(raw)
	case "ref/prompt":
		return structOf(required("name", isString), optional("title", isString))(raw)
	}
	return false
}

// handleRequest answers one request as the 0.5.1 server did (the rmcp server handler defaults plus get_info,
// list_tools and call_tool), with its version negotiation. version is the
// protocol version of the stateless peer: initialize's, the MCP-Protocol-Version header's, or 2025-03-26.
func (s *Server) handleRequest(ctx context.Context, principals []*apitokens.Principal, m *message,
	version string) (json.RawMessage, *RPCError) {
	requested, hasRequested := m.metaVersion()
	if hasRequested {
		version = requested
	}
	initialize := m.is("initialize")
	if !initialize && hasRequested && !knownVersion(requested) {
		return nil, unsupportedVersion(requested)
	}
	requiresMeta := !initialize && (m.is("server/discover") || (hasRequested && requested >= versionPerRequest))
	if requiresMeta {
		if missing := m.missingMetaKeys(); len(missing) > 0 {
			return nil, invalidParams("request _meta is missing or has malformed required fields: " +
				strings.Join(missing, ", "))
		}
	}
	legacy := !requiresMeta && version < versionPerRequest
	// resultType (SEP-2322) exists from 2026-07-28; "complete" is stripped for older peers.
	withResultType := version >= versionPerRequest
	result, rpcErr := s.dispatch(ctx, principals, m, legacy, withResultType)
	if rpcErr != nil && rpcErr.Code == codeResourceNotFound && version >= versionPerRequest {
		rpcErr = &RPCError{Code: codeInvalidParams, Message: rpcErr.Message, Data: rpcErr.Data}
	}
	return result, rpcErr
}

func (s *Server) dispatch(ctx context.Context, principals []*apitokens.Principal, m *message, legacy,
	withResultType bool) (json.RawMessage, *RPCError) {
	if !m.typed {
		return nil, methodNotFound(m.method)
	}
	switch m.method {
	case "initialize":
		return s.initializeResult(negotiateVersion(m.initializeVersion())), nil
	case "server/discover":
		return s.discoverResult(), nil
	case "ping":
		if !legacy {
			return nil, methodNotFound("ping")
		}
		return json.RawMessage(`{}`), nil
	case "completion/complete":
		return withType(withResultType, `{"completion":{"values":[]}}`), nil
	case "prompts/list":
		return withType(withResultType, `{"prompts":[]}`), nil
	case "resources/list":
		return withType(withResultType, `{"resources":[]}`), nil
	case "resources/templates/list":
		return withType(withResultType, `{"resourceTemplates":[]}`), nil
	case "tools/list":
		var out bytes.Buffer
		out.WriteString(`{"ttlMs":0,"cacheScope":"private","tools":[`)
		for i, tool := range s.tools.ListTools(principals) {
			if i > 0 {
				out.WriteByte(',')
			}
			out.Write(tool)
		}
		out.WriteString(`]}`)
		return withType(withResultType, out.String()), nil
	case "tools/call":
		name, _ := stringValue(m.param("name"))
		var arguments map[string]json.RawMessage
		if raw := m.param("arguments"); jsonKind(raw) == '{' {
			arguments, _ = lastFields(raw)
		}
		result, rpcErr := s.tools.CallTool(ctx, principals, name, arguments)
		if rpcErr != nil {
			return nil, rpcErr
		}
		return withType(withResultType, string(result)), nil
	}
	return nil, methodNotFound(m.method)
}

// withType puts resultType "complete" first in a result object, for a 2026-07-28 peer.
func withType(include bool, result string) json.RawMessage {
	if !include {
		return json.RawMessage(result)
	}
	if result == "{}" {
		return json.RawMessage(`{"resultType":"complete"}`)
	}
	return json.RawMessage(`{"resultType":"complete",` + result[1:])
}

// negotiateVersion is negotiate_protocol_version: a known version that has the handshake is echoed, any other
// gets the newest version with a handshake.
func negotiateVersion(requested string) string {
	if requested < versionPerRequest && knownVersion(requested) {
		return requested
	}
	return versionLatestHandshake
}

func (s *Server) implementation() string {
	return `{"name":"orbit","version":` + string(serdeString(s.version)) + `}`
}

func (s *Server) initializeResult(version string) json.RawMessage {
	return json.RawMessage(`{"protocolVersion":` + string(serdeString(version)) +
		`,"capabilities":{"tools":{}},"serverInfo":` + s.implementation() +
		`,"instructions":` + string(serdeString(Instructions)) + `}`)
}

func (s *Server) discoverResult() json.RawMessage {
	versions, _ := json.Marshal(knownVersions)
	return json.RawMessage(`{"resultType":"complete","supportedVersions":` + string(versions) +
		`,"capabilities":{"tools":{}},"instructions":` + string(serdeString(Instructions)) +
		`,"ttlMs":0,"cacheScope":"private","_meta":{"io.modelcontextprotocol/serverInfo":` + s.implementation() + `}}`)
}

func methodNotFound(method string) *RPCError {
	return &RPCError{Code: codeMethodNotFound, Message: method}
}

func unsupportedVersion(requested string) *RPCError {
	versions, _ := json.Marshal(knownVersions)
	return &RPCError{Code: codeUnsupportedVersion, Message: "Unsupported protocol version",
		Data: json.RawMessage(`{"requested":` + string(serdeString(requested)) + `,"supported":` + string(versions) + `}`)}
}

// rpcHTTPStatus is jsonrpc_http_status, for a request that negotiates its version per request.
func rpcHTTPStatus(rpcErr *RPCError) int {
	if rpcErr == nil {
		return 200
	}
	switch rpcErr.Code {
	case codeUnsupportedVersion, codeMissingCapability, codeInvalidParams, codeHeaderMismatch:
		return 400
	case codeMethodNotFound:
		return 404
	}
	return 200
}

// responseBody is a JSON-RPC response as the 0.5.1 server wrote it.
func responseBody(id, result json.RawMessage) []byte {
	return []byte(`{"jsonrpc":"2.0","id":` + string(id) + `,"result":` + string(result) + `}`)
}

// errorBody is a JSON-RPC error; the id is left out when nil.
func errorBody(id json.RawMessage, rpcErr *RPCError) []byte {
	var out bytes.Buffer
	out.WriteString(`{"jsonrpc":"2.0",`)
	if id != nil {
		out.WriteString(`"id":`)
		out.Write(id)
		out.WriteByte(',')
	}
	out.WriteString(`"error":{"code":` + strconv.FormatInt(rpcErr.Code, 10) + `,"message":`)
	out.Write(serdeString(rpcErr.Message))
	if rpcErr.Data != nil {
		out.WriteString(`,"data":`)
		out.Write(rpcErr.Data)
	}
	out.WriteString(`}}`)
	return out.Bytes()
}

// serdeString writes a JSON string as the 0.5.1 server did: only '"', '\\' and control characters are escaped.
func serdeString(s string) []byte {
	const hex = "0123456789abcdef"
	out := make([]byte, 0, len(s)+2)
	out = append(out, '"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"' || c == '\\':
			out = append(out, '\\', c)
		case c == '\b':
			out = append(out, '\\', 'b')
		case c == '\f':
			out = append(out, '\\', 'f')
		case c == '\n':
			out = append(out, '\\', 'n')
		case c == '\r':
			out = append(out, '\\', 'r')
		case c == '\t':
			out = append(out, '\\', 't')
		case c < 0x20:
			out = append(out, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
		default:
			out = append(out, c)
		}
	}
	return append(out, '"')
}

// serdeRequestID is a request id: an integer that fits i64, or a string, written back as the 0.5.1 server wrote it;
// nil for anything else.
func serdeRequestID(raw json.RawMessage) json.RawMessage {
	switch jsonKind(raw) {
	case '"':
		text, _ := stringValue(raw)
		return serdeString(text)
	case 'n', 't', 'f', '{', '[', 0:
		return nil
	}
	n, ok := serdeInteger(raw, 64)
	if !ok {
		return nil
	}
	return json.RawMessage(strconv.FormatInt(n, 10))
}

// serdeInteger reads an integer as the 0.5.1 server parsed numbers: a literal without fraction or exponent, where
// -0 is a float.
func serdeInteger(raw json.RawMessage, bits int) (int64, bool) {
	text := string(bytes.TrimSpace(raw))
	if text == "" || strings.ContainsAny(text, ".eE") || text == "-0" {
		return 0, false
	}
	n, err := strconv.ParseInt(text, 10, bits)
	return n, err == nil
}

// serdeNumberText is the text of a JSON number as the 0.5.1 server wrote it.
func serdeNumberText(raw json.RawMessage) string {
	number, err := jsonx.CanonicalNumber(string(bytes.TrimSpace(raw)))
	if err != nil {
		return string(raw)
	}
	return number.String()
}

// jsonKind is the first byte of a JSON value, 0 for none.
func jsonKind(raw json.RawMessage) byte {
	raw = bytes.TrimLeft(raw, " \t\r\n")
	if len(raw) == 0 {
		return 0
	}
	return raw[0]
}

// stringValue decodes a JSON string.
func stringValue(raw json.RawMessage) (string, bool) {
	if jsonKind(raw) != '"' {
		return "", false
	}
	var text string
	if json.Unmarshal(raw, &text) != nil || !utf8.ValidString(text) {
		return "", false
	}
	return text, true
}

// jsonObject is an object's members: the last value of each key, and the keys given more than once.
type jsonObject struct {
	values     map[string]json.RawMessage
	duplicates map[string]bool
}

// get returns a member (nil when absent); unique is false when the key is given more than once, which a message struct
// refuses for its own fields.
func (o jsonObject) get(key string) (value json.RawMessage, unique bool) {
	return o.values[key], !o.duplicates[key]
}

func parseObject(raw json.RawMessage) (jsonObject, bool) {
	if jsonKind(raw) != '{' {
		return jsonObject{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if _, err := decoder.Token(); err != nil {
		return jsonObject{}, false
	}
	object := jsonObject{values: map[string]json.RawMessage{}, duplicates: map[string]bool{}}
	for decoder.More() {
		token, err := decoder.Token()
		key, isKey := token.(string)
		if err != nil || !isKey {
			return jsonObject{}, false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return jsonObject{}, false
		}
		if _, seen := object.values[key]; seen {
			object.duplicates[key] = true
		}
		object.values[key] = value
	}
	return object, true
}

// lastFields is an object as the 0.5.1 server read it: the last value of each key.
func lastFields(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	object, ok := parseObject(raw)
	return object.values, ok
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
