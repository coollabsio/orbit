package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/apitokens"
)

// reply is a complete HTTP answer of the transport. contentType "" sends none, as the plain-text refusals of the MCP transport do.
type reply struct {
	status      int
	contentType string
	body        []byte
}

func textReply(status int, contentType, body string) *reply {
	return &reply{status: status, contentType: contentType, body: []byte(body)}
}

func rpcErrorReply(status int, id json.RawMessage, rpcErr *RPCError) *reply {
	return &reply{status: status, contentType: "application/json", body: errorBody(id, rpcErr)}
}

func (r *reply) write(w http.ResponseWriter) {
	if r.contentType == "" {
		w.Header()["Content-Type"] = nil // no sniffed type
	} else {
		w.Header().Set("Content-Type", r.contentType)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(r.body)))
	w.WriteHeader(r.status)
	_, _ = w.Write(r.body)
}

// serveTransport is the streamable HTTP service as rmcp answered it for this server's
// configuration: stateless, JSON responses, host and origin checked against the public origin, and a body limit
// of MaxRequestBodyBytes. Only POST is served.
func (s *Server) serveTransport(w http.ResponseWriter, r *http.Request, principals []*apitokens.Principal) {
	s.post(w, r, principals).write(w)
}

func (s *Server) post(w http.ResponseWriter, r *http.Request, principals []*apitokens.Principal) *reply {
	if refusal := newDNSRebindingGuard(s.origin).check(r); refusal != nil {
		return refusal
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		return textReply(http.StatusMethodNotAllowed, "", "Method Not Allowed")
	}
	if accept, ok := firstHeaderText(r.Header, "Accept"); !ok ||
		!strings.Contains(accept, "application/json") || !strings.Contains(accept, "text/event-stream") {
		return textReply(http.StatusNotAcceptable, "",
			"Not Acceptable: Client must accept both application/json and text/event-stream")
	}
	if contentType, ok := firstHeaderText(r.Header, "Content-Type"); !ok || !strings.HasPrefix(contentType, "application/json") {
		return textReply(http.StatusUnsupportedMediaType, "", "Unsupported Media Type: Content-Type must be application/json")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxRequestBodyBytes+1))
	if err != nil {
		return textReply(http.StatusInternalServerError, "", "Failed to read request body: "+err.Error())
	}
	if len(body) > MaxRequestBodyBytes {
		return textReply(http.StatusRequestEntityTooLarge, "",
			"Payload Too Large: request body exceeds "+strconv.Itoa(MaxRequestBodyBytes)+" bytes")
	}
	m, problem := decodeMessage(body)
	if problem != "" {
		return textReply(http.StatusUnsupportedMediaType, "", "fail to deserialize request body "+problem)
	}

	// The stateless branch of handle_post.
	_, perRequestVersion := m.metaVersion()
	perRequestVersion = perRequestVersion && m.kind == kindRequest
	if m.is("initialize") {
		if refusal := validateHeaderMatchesInitBody(r.Header, m); refusal != nil {
			return refusal
		}
	} else if refusal := validateProtocolVersionHeader(r.Header, perRequestVersion); refusal != nil {
		return refusal
	}
	if refusal := s.validateStandardHeaders(r.Header, m); refusal != nil {
		return refusal
	}
	if refusal := validateRequestProtocolVersionMeta(r.Header, m); refusal != nil {
		return refusal
	}
	if m.kind != kindRequest {
		return &reply{status: http.StatusAccepted}
	}
	result, rpcErr := s.handleRequest(r.Context(), principals, m, peerVersion(r.Header, m))
	status := http.StatusOK
	if perRequestVersion || m.is("server/discover") {
		// serve_negotiated_request_directly maps protocol errors to HTTP statuses.
		status = rpcHTTPStatus(rpcErr)
	}
	if rpcErr != nil {
		return rpcErrorReply(status, m.id, rpcErr)
	}
	return &reply{status: status, contentType: "application/json", body: responseBody(m.id, result)}
}

// decodeMessage returns the JSON-RPC message, or the parse error text that clients of the 0.5.1 server saw.
func decodeMessage(body []byte) (*message, string) {
	end, problem := serdeParse(body)
	if problem != "" {
		return nil, problem
	}
	m, ok := parseMessage(body[:end])
	if !ok {
		return nil, "data did not match any variant of untagged enum JsonRpcMessage"
	}
	if trailing := serdeTrailing(body, end); trailing != "" {
		return nil, trailing
	}
	return m, ""
}

// peerVersion is peer_info_for_stateless_request's protocol version: initialize's, else the header's, else
// 2025-03-26.
func peerVersion(header http.Header, m *message) string {
	if m.is("initialize") {
		return m.initializeVersion()
	}
	if version, ok := firstHeaderText(header, headerProtocolVersion); ok {
		return version
	}
	return versionAssumed
}
