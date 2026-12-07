package mcp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/coollabsio/orbit/server/internal/apitokens"
)

// transportServer serves the transport (no credential check) for a tasks:read token on a test origin.
func transportServer(t *testing.T) *httptest.Server {
	t.Helper()
	principals := []*apitokens.Principal{{Scopes: []apitokens.Scope{apitokens.TasksRead}}}
	var s *Server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveTransport(w, r, principals)
	}))
	t.Cleanup(server.Close)
	s = &Server{tools: NewTools(NewCalls(nil)), origin: server.URL, version: "9.9.9"}
	return server
}

// A real MCP client (the official Go SDK) talks to the transport on both lifecycles: server/discover with
// per-request _meta (2026-07-28), and the initialize handshake.
func TestGoSDKClient(t *testing.T) {
	server := transportServer(t)
	wantTools := []string{}
	for _, def := range definitions {
		if def.scope == nil || *def.scope == apitokens.TasksRead {
			wantTools = append(wantTools, def.name)
		}
	}
	for _, version := range []string{"", "2025-11-25", "2025-06-18"} {
		t.Run("version "+version, func(t *testing.T) {
			ctx := context.Background()
			client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
			session, err := client.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: server.URL},
				&sdk.ClientSessionOptions{ProtocolVersion: version})
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			info := session.InitializeResult()
			if info.ServerInfo.Name != "orbit" || info.ServerInfo.Version != "9.9.9" || info.Instructions != Instructions {
				t.Errorf("server info %+v, instructions %q", info.ServerInfo, info.Instructions)
			}
			if want := cmpVersion(version); info.ProtocolVersion != want {
				t.Errorf("protocol version %q, want %q", info.ProtocolVersion, want)
			}
			if version != "" {
				if err := session.Ping(ctx, nil); err != nil {
					t.Errorf("ping: %v", err)
				}
			}
			tools, err := session.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, tool := range tools.Tools {
				names = append(names, tool.Name)
			}
			if !slices.Equal(names, wantTools) {
				t.Errorf("tools %v, want %v", names, wantTools)
			}
			_, err = session.CallTool(ctx, &sdk.CallToolParams{Name: "no_such_tool"})
			var rpcErr *jsonrpc.Error
			if !errors.As(err, &rpcErr) || rpcErr.Code != codeInvalidParams || rpcErr.Message != "Unknown tool" {
				t.Errorf("unknown tool: %v", err)
			}
		})
	}
}

func cmpVersion(requested string) string {
	if requested == "" {
		return versionPerRequest
	}
	return requested
}

// The answers below are the 0.5.1 server's (rmcp 3.5), captured byte for byte. The diffharness scenario
// d8b-mcp-transport.json covers many more; these guard the rules that break without a visible error.
func TestTransportAnswers(t *testing.T) {
	server := transportServer(t)
	const meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`
	initialize := func(version string) string {
		return `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"` + version +
			`","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	}
	initialized := func(version string) string {
		return `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"` + version + `","capabilities":{"tools":{}},` +
			`"serverInfo":{"name":"orbit","version":"9.9.9"},"instructions":"` + Instructions + `"}}`
	}
	perRequest := func(method string) []string {
		return []string{"MCP-Protocol-Version", "2026-07-28", "Mcp-Method", method}
	}
	tests := []struct {
		name    string
		method  string
		headers []string
		body    string
		status  int
		want    string
	}{
		// Version negotiation: known handshake versions are echoed, anything else gets 2025-11-25.
		{name: "initialize 2024-11-05", body: initialize("2024-11-05"), status: 200, want: initialized("2024-11-05")},
		{name: "initialize 2025-06-18", body: initialize("2025-06-18"), status: 200, want: initialized("2025-06-18")},
		{name: "initialize 2026-07-28", body: initialize("2026-07-28"), status: 200, want: initialized("2025-11-25")},
		{name: "initialize unknown", body: initialize("1999-01-01"), status: 200, want: initialized("2025-11-25")},
		{name: "initialize without capabilities is a custom request",
			body:   `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"t","version":"1"}}}`,
			status: 200, want: `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"initialize"}}`},
		{name: "initialize header mismatch", headers: []string{"MCP-Protocol-Version", "2025-03-26"},
			body: initialize("2025-06-18"), status: 400,
			want: `{"jsonrpc":"2.0","id":1,"error":{"code":-32600,"message":"Invalid Request: MCP-Protocol-Version header (2025-03-26) does not match initialize params.protocolVersion (2025-06-18)"}}`},

		// Host and origin (DNS rebinding), before the method check.
		{name: "other host", method: "GET", headers: []string{"Host", "evil.example"}, status: 403,
			want: "Forbidden: Host header is not allowed"},
		{name: "host without port", headers: []string{"Host", "127.0.0.1"}, body: `{}`, status: 403,
			want: "Forbidden: Host header is not allowed"},
		{name: "malformed host", headers: []string{"Host", "127.0.0.1:1:2"}, body: `{}`, status: 400,
			want: "Bad Request: Invalid Host header"},
		{name: "other origin", method: "GET", headers: []string{"Origin", "http://evil.example"}, status: 403,
			want: "Forbidden: Origin header is not allowed"},
		{name: "invalid origin", method: "GET", headers: []string{"Origin", "garbage"}, status: 403,
			want: "Forbidden: Invalid Origin header"},
		{name: "GET", method: "GET", status: 405, want: "Method Not Allowed"},

		// Content negotiation and parsing.
		{name: "accept", headers: []string{"Accept", "application/json"}, body: `{}`, status: 406,
			want: "Not Acceptable: Client must accept both application/json and text/event-stream"},
		{name: "content type", headers: []string{"Content-Type", "text/plain"}, body: `{}`, status: 415,
			want: "Unsupported Media Type: Content-Type must be application/json"},
		{name: "batch", body: `[]`, status: 415,
			want: "fail to deserialize request body data did not match any variant of untagged enum JsonRpcMessage"},
		{name: "trailing", body: `{"jsonrpc":"2.0","method":"x"} x`, status: 415,
			want: "fail to deserialize request body trailing characters at line 1 column 32"},
		{name: "too large", body: `"` + strings.Repeat("x", MaxRequestBodyBytes) + `"`, status: 413,
			want: "Payload Too Large: request body exceeds 1572864 bytes"},
		{name: "notification", body: `{"jsonrpc":"2.0","method":"notifications/initialized"}`, status: 202},
		{name: "duplicate id is a notification", body: `{"jsonrpc":"2.0","id":1,"id":2,"method":"ping"}`, status: 202},
		{name: "string id", body: `{"jsonrpc":"2.0","id":"a\"é","method":"ping"}`, status: 200,
			want: `{"jsonrpc":"2.0","id":"a\"` + "é" + `","result":{}}`},

		// Legacy requests answer 200 even for errors; per-request ones map errors to statuses.
		{name: "legacy unknown method", body: `{"jsonrpc":"2.0","id":1,"method":"get_me"}`, status: 200,
			want: `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"get_me"}}`},
		{name: "legacy tools/call without params", body: `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`, status: 200,
			want: `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"tools/call"}}`},
		{name: "unsupported header", headers: []string{"MCP-Protocol-Version", "1999-01-01"},
			body: `{"jsonrpc":"2.0","id":1,"method":"ping"}`, status: 400, want: "Bad Request: Unsupported MCP-Protocol-Version: 1999-01-01"},
		{name: "per-request ping", headers: perRequest("ping"), body: `{"jsonrpc":"2.0","id":5,"method":"ping","params":{` + meta + `}}`,
			status: 404, want: `{"jsonrpc":"2.0","id":5,"error":{"code":-32601,"message":"ping"}}`},
		{name: "per-request resources/list", headers: perRequest("resources/list"),
			body: `{"jsonrpc":"2.0","id":1,"method":"resources/list","params":{` + meta + `}}`, status: 200,
			want: `{"jsonrpc":"2.0","id":1,"result":{"resultType":"complete","resources":[]}}`},
		{name: "per-request unknown tool", headers: append(perRequest("tools/call"), "Mcp-Name", "nope"),
			body: `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"nope",` + meta + `}}`, status: 400,
			want: `{"jsonrpc":"2.0","id":6,"error":{"code":-32602,"message":"Unknown tool"}}`},
		{name: "unsupported meta version", headers: []string{"MCP-Protocol-Version", "2099-01-01", "Mcp-Method", "tools/list"},
			body:   `{"jsonrpc":"2.0","id":7,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2099-01-01"}}}`,
			status: 400,
			want:   `{"jsonrpc":"2.0","id":7,"error":{"code":-32022,"message":"Unsupported protocol version","data":{"requested":"2099-01-01","supported":["2024-11-05","2025-03-26","2025-06-18","2025-11-25","2026-07-28"]}}}`},
		{name: "missing capabilities", headers: perRequest("tools/list"),
			body:   `{"jsonrpc":"2.0","id":8,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`,
			status: 400, want: `{"jsonrpc":"2.0","id":8,"error":{"code":-32602,"message":"request _meta is missing or has malformed required fields: io.modelcontextprotocol/clientCapabilities"}}`},
		{name: "missing Mcp-Method", headers: []string{"MCP-Protocol-Version", "2026-07-28"},
			body: `{"jsonrpc":"2.0","id":9,"method":"tools/list"}`, status: 400,
			want: `{"jsonrpc":"2.0","id":9,"error":{"code":-32020,"message":"missing required Mcp-Method header"}}`},
		{name: "missing _meta", headers: perRequest("tools/list"), body: `{"jsonrpc":"2.0","id":10,"method":"tools/list"}`, status: 400,
			want: `{"jsonrpc":"2.0","id":10,"error":{"code":-32602,"message":"Invalid params: request _meta is missing or has malformed required fields: io.modelcontextprotocol/protocolVersion, io.modelcontextprotocol/clientCapabilities"}}`},
		{name: "notification without Mcp-Method", headers: []string{"MCP-Protocol-Version", "2026-07-28"},
			body: `{"jsonrpc":"2.0","method":"x"}`, status: 400,
			want: `{"jsonrpc":"2.0","error":{"code":-32020,"message":"missing required Mcp-Method header"}}`},
		{name: "discover without _meta", body: `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{}}`, status: 400,
			want: `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"Invalid params: request _meta is missing or has malformed required fields: io.modelcontextprotocol/protocolVersion, io.modelcontextprotocol/clientCapabilities"}}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			method := tc.method
			if method == "" {
				method = http.MethodPost
			}
			request, err := http.NewRequest(method, server.URL, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Accept", "application/json, text/event-stream")
			request.Header.Set("Content-Type", "application/json")
			for i := 0; i < len(tc.headers); i += 2 {
				if tc.headers[i] == "Host" {
					request.Host = tc.headers[i+1]
				} else {
					request.Header.Set(tc.headers[i], tc.headers[i+1])
				}
			}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, _ := io.ReadAll(response.Body)
			if response.StatusCode != tc.status || string(body) != tc.want {
				t.Errorf("got %d %s\nwant %d %s", response.StatusCode, body, tc.status, tc.want)
			}
		})
	}
}
