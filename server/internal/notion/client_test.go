package notion

// Tests of the Notion client against a fake Notion API.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	pageA = "59833787-2cf9-4fdf-8782-e53db20768a5"
	dbID  = "b8595b75-abd1-4cad-8dfe-f935a8ef57cb"
	dsID  = "1a44be12-0953-4631-b498-9e5817518db8"
)

func serveNotion(t *testing.T, handler http.Handler) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server.URL
}

func testConfig(baseURL string) NotionClientConfig {
	config := DefaultNotionClientConfig()
	config.BaseURL = baseURL
	config.RequestsPerSecond = 1000
	config.InitialBackoff = 5 * time.Millisecond
	config.MaxBackoff = 40 * time.Millisecond
	return config
}

func newTestClient(t *testing.T, config NotionClientConfig) *NotionClient {
	t.Helper()
	client, err := NewNotionClient("ntn_test_token", config)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"object": "error", "status": status, "code": code, "message": message})
}

func blockJSON(id, kind string, hasChildren bool) map[string]any {
	return map[string]any{
		"object": "block", "id": id, "type": kind, "has_children": hasChildren, "in_trash": false,
		kind: map[string]any{
			"rich_text": []any{map[string]any{"type": "text", "text": map[string]any{"content": id}, "plain_text": id}},
			"title":     id,
		},
	}
}

func uuidN(n int) string { return fmt.Sprintf("c0000000-0000-4000-8000-%012d", n) }

func readBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Errorf("body: %v", err)
	}
	return body
}

func requireKind(t *testing.T, err error, kind ErrorKind) *NotionError {
	t.Helper()
	notionErr, ok := err.(*NotionError)
	if !ok || notionErr.Kind != kind {
		t.Fatalf("want kind %d, got %#v (%v)", kind, err, err)
	}
	return notionErr
}

func TestClientMeSendsAuthAndVersionHeaders(t *testing.T) {
	var seen http.Header
	base := serveNotion(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/users/me" || r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		seen = r.Header.Clone()
		fmt.Fprint(w, `{"object":"user","id":"9188c6a5-7381-452f-b3dc-d4865aa89bdf","name":"Test Connection",
			"avatar_url":null,"type":"bot","bot":{"owner":{"type":"workspace","workspace":true},
			"workspace_name":"Ada Lovelace’s Notion","workspace_id":"w1",
			"workspace_limits":{"max_file_upload_size_in_bytes":5}},"future_field":1}`)
	}))
	me, err := newTestClient(t, testConfig(base)).Me(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if me.Kind == nil || *me.Kind != "bot" {
		t.Fatalf("kind %v", me.Kind)
	}
	if name, _ := me.WorkspaceName(); name != "Ada Lovelace’s Notion" {
		t.Fatalf("workspace name %q", name)
	}
	if got := seen.Get("Authorization"); got != "Bearer ntn_test_token" {
		t.Fatalf("authorization %q", got)
	}
	if got := seen.Get("Notion-Version"); got != NotionVersion || NotionVersion != "2026-03-11" {
		t.Fatalf("version %q", got)
	}
	if _, ok := seen["User-Agent"]; ok {
		t.Fatalf("reqwest sends no User-Agent, got %q", seen.Get("User-Agent"))
	}
}

func TestClientInvalidTokenIsADistinctError(t *testing.T) {
	base := serveNotion(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "API token is invalid.")
	}))
	_, err := newTestClient(t, testConfig(base)).Me(context.Background())
	notionErr := requireKind(t, err, KindUnauthorized)
	if notionErr.Message != "API token is invalid." {
		t.Fatalf("message %q", notionErr.Message)
	}
	if err.Error() != "the Notion token is invalid or was revoked: API token is invalid." {
		t.Fatalf("text %q", err.Error())
	}
	if !IsKind(fmt.Errorf("wrapped: %w", err), KindUnauthorized) {
		t.Fatal("IsKind does not see through wrapping")
	}
}

func TestClientRestrictedAndMissingObjectsMapToVariants(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/pages/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusForbidden, "restricted_resource", "no access")
	})
	mux.HandleFunc("GET /v1/databases/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "object_not_found", "Could not find database")
	})
	mux.HandleFunc("GET /v1/data_sources/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusBadRequest, "validation_error", "bad")
	})
	client := newTestClient(t, testConfig(serveNotion(t, mux)))
	ctx := context.Background()
	_, err := client.RetrievePage(ctx, pageA)
	requireKind(t, err, KindRestrictedResource)
	_, err = client.RetrieveDatabase(ctx, dbID)
	requireKind(t, err, KindObjectNotFound)
	_, err = client.RetrieveDataSource(ctx, dsID)
	apiErr := requireKind(t, err, KindAPI)
	if apiErr.Status != 400 || apiErr.Code != "validation_error" {
		t.Fatalf("%#v", apiErr)
	}
	if err.Error() != "Notion API error 400 (validation_error): bad" {
		t.Fatalf("text %q", err.Error())
	}
	_, err = client.RetrievePage(ctx, "../users/me")
	requireKind(t, err, KindInvalidID)
}

func TestClientSearchAllFollowsCursorsInTheBody(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	var raws []string
	base := serveNotion(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/search" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("content type %q", r.Header.Get("Content-Type"))
		}
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		bodies = append(bodies, body)
		raws = append(raws, string(raw))
		mu.Unlock()
		switch body["start_cursor"] {
		case nil:
			fmt.Fprintf(w, `{"object":"list","type":"page_or_data_source","page_or_data_source":{},"results":[
				{"object":"page","id":%q,"parent":{"type":"workspace","workspace":true},
				 "properties":{"title":{"id":"title","type":"title","title":[]}}},
				{"object":"page","id":%q,"parent":{"type":"block_id","block_id":%q}}],
				"next_cursor":"cursor-2","has_more":true}`, pageA, uuidN(1), uuidN(9))
		case "cursor-2":
			fmt.Fprintf(w, `{"object":"list","results":[
				{"object":"data_source","id":%q,"title":[],"properties":{},
				 "parent":{"type":"database_id","database_id":%q},
				 "database_parent":{"type":"page_id","page_id":%q}},
				{"object":"future_thing","id":"x"}],"next_cursor":"cursor-3","has_more":true}`, dsID, dbID, pageA)
		default:
			fmt.Fprintf(w, `{"object":"list","results":[{"object":"page","id":%q,"parent":{"type":"agent_id","agent_id":"a"}}],
				"next_cursor":null,"has_more":false,
				"request_status":{"type":"incomplete","incomplete_reason":"query_result_limit_reached"}}`, uuidN(2))
		}
	}))
	results, err := newTestClient(t, testConfig(base)).SearchAll(context.Background(), SearchAll)
	if err != nil {
		t.Fatal(err)
	}
	if len(results.Results) != 4 {
		t.Fatalf("unknown objects are dropped: %d results", len(results.Results))
	}
	if !results.Incomplete {
		t.Fatal("want incomplete")
	}
	dataSource := results.Results[2].DataSource
	if dataSource == nil {
		t.Fatal("expected a data source")
	}
	if id, _ := dataSource.DatabaseID(); id != dbID {
		t.Fatalf("database id %q", id)
	}
	if len(bodies) != 3 {
		t.Fatalf("%d requests", len(bodies))
	}
	if bodies[0]["page_size"] != float64(100) {
		t.Fatalf("page_size %v", bodies[0]["page_size"])
	}
	if _, ok := bodies[0]["filter"]; ok {
		t.Fatal("filter sent for SearchAll")
	}
	if bodies[2]["start_cursor"] != "cursor-3" {
		t.Fatalf("cursor %v", bodies[2]["start_cursor"])
	}
	// The body keys are in sorted order.
	if raws[1] != `{"page_size":100,"start_cursor":"cursor-2"}` {
		t.Fatalf("body bytes %s", raws[1])
	}
}

func TestClientSearchFiltersByKind(t *testing.T) {
	var raws []string
	base := serveNotion(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		raws = append(raws, string(raw))
		fmt.Fprint(w, `{"object":"list","results":[],"next_cursor":null,"has_more":false}`)
	}))
	client := newTestClient(t, testConfig(base))
	if _, err := client.SearchAll(context.Background(), SearchPages); err != nil {
		t.Fatal(err)
	}
	if _, err := client.SearchAll(context.Background(), SearchDataSources); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`{"filter":{"property":"object","value":"page"},"page_size":100}`,
		`{"filter":{"property":"object","value":"data_source"},"page_size":100}`,
	}
	if !reflect.DeepEqual(raws, want) {
		t.Fatalf("bodies %q", raws)
	}
}

func TestClientSearchPageStopsOnRepeatedCursor(t *testing.T) {
	base := serveNotion(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"object":"list","results":[{"object":"future"}],"next_cursor":"same","has_more":true}`)
	}))
	client := newTestClient(t, testConfig(base))
	page, err := client.SearchPage(context.Background(), SearchPages, nil)
	if err != nil {
		t.Fatal(err)
	}
	if page.NextCursor == nil || *page.NextCursor != "same" || len(page.Results) != 0 || page.Results == nil {
		t.Fatalf("%#v", page)
	}
	page, err = client.SearchPage(context.Background(), SearchPages, page.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	if page.NextCursor != nil {
		t.Fatalf("a repeated cursor ends the stream: %q", *page.NextCursor)
	}
}

func TestClientBlockTreeRecursesButNotIntoChildPages(t *testing.T) {
	var mu sync.Mutex
	var requested []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/blocks/{id}/children", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		mu.Lock()
		requested = append(requested, id)
		mu.Unlock()
		query := r.URL.Query()
		if query.Get("page_size") != "100" {
			t.Errorf("page_size %q", query.Get("page_size"))
		}
		cursor, hasCursor := query["start_cursor"]
		list := func(next any, blocks ...map[string]any) map[string]any {
			return map[string]any{"object": "list", "results": blocks, "next_cursor": next, "has_more": next != nil}
		}
		switch {
		case id == pageA && !hasCursor:
			writeJSON(w, 200, list("p2", blockJSON(uuidN(1), "toggle", true), blockJSON(uuidN(2), "child_page", true)))
		case id == pageA:
			if cursor[0] != "p2" {
				t.Errorf("cursor %q", cursor)
			}
			writeJSON(w, 200, list(nil, blockJSON(uuidN(3), "synced_block", true),
				blockJSON(uuidN(4), "child_database", true)))
		case id == uuidN(1):
			writeJSON(w, 200, list(nil, blockJSON(uuidN(5), "paragraph", true)))
		case id == uuidN(5):
			writeJSON(w, 200, list(nil, blockJSON(uuidN(6), "paragraph", false)))
		case id == uuidN(3):
			writeError(w, http.StatusNotFound, "object_not_found", "original not shared")
		default:
			t.Errorf("unexpected children request for %s", id)
			w.WriteHeader(500)
		}
	})
	tree, err := newTestClient(t, testConfig(serveNotion(t, mux))).FetchBlockTree(context.Background(), pageA)
	if err != nil {
		t.Fatal(err)
	}
	if tree.Truncated || tree.BlockCount != 6 {
		t.Fatalf("truncated %v count %d", tree.Truncated, tree.BlockCount)
	}
	var kinds []string
	for _, node := range tree.Blocks {
		kinds = append(kinds, node.Block.Kind)
	}
	if !reflect.DeepEqual(kinds, []string{"toggle", "child_page", "synced_block", "child_database"}) {
		t.Fatalf("kinds %v", kinds)
	}
	if tree.Blocks[0].Children[0].Children[0].Block.ID != uuidN(6) {
		t.Fatal("grandchild missing")
	}
	if len(tree.Blocks[1].Children) != 0 || len(tree.Blocks[2].Children) != 0 {
		t.Fatal("child pages and inaccessible children are left empty")
	}
	for _, id := range requested {
		if id == uuidN(2) || id == uuidN(4) {
			t.Fatalf("fetched children of page boundary %s", id)
		}
	}
}

func TestClientBlockTreeRespectsCaps(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/blocks/{id}/children", func(w http.ResponseWriter, r *http.Request) {
		// Every block has one child: an endless chain.
		id := r.PathValue("id")
		child := id[:24] + "999999999999"
		if strings.HasSuffix(id, "999999999999") {
			child = uuidN(7)
		}
		writeJSON(w, 200, map[string]any{"object": "list", "results": []any{blockJSON(child, "toggle", true)},
			"next_cursor": nil, "has_more": false})
	})
	config := testConfig(serveNotion(t, mux))
	config.MaxTreeDepth = 3
	tree, err := newTestClient(t, config).FetchBlockTree(context.Background(), pageA)
	if err != nil {
		t.Fatal(err)
	}
	if !tree.Truncated || tree.BlockCount != 3 {
		t.Fatalf("truncated %v count %d", tree.Truncated, tree.BlockCount)
	}

	config.MaxTreeDepth = 24
	config.MaxTreeBlocks = 2
	tree, err = newTestClient(t, config).FetchBlockTree(context.Background(), pageA)
	if err != nil {
		t.Fatal(err)
	}
	if !tree.Truncated || tree.BlockCount != 2 {
		t.Fatalf("block cap: truncated %v count %d", tree.Truncated, tree.BlockCount)
	}
}

func TestClientRateLimitWaitsForRetryAfterThenRetries(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/pages/{id}", func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "0.2")
			writeJSON(w, 429, map[string]any{"object": "error", "code": "rate_limited", "message": "slow down",
				"additional_data": map[string]any{"rate_limit_reason": "public_api_request_rate_limit", "retry_after": "0"}})
		case 2:
			writeJSON(w, 529, map[string]any{"object": "error", "code": "service_overload", "message": "overloaded",
				"additional_data": map[string]any{"retry_after": "0.1"}})
		default:
			writeJSON(w, 200, map[string]any{"object": "page", "id": pageA, "properties": map[string]any{}})
		}
	})
	started := time.Now()
	page, err := newTestClient(t, testConfig(serveNotion(t, mux))).RetrievePage(context.Background(), pageA)
	if err != nil {
		t.Fatal(err)
	}
	if page.ID != pageA || calls.Load() != 3 {
		t.Fatalf("id %q calls %d", page.ID, calls.Load())
	}
	if elapsed := time.Since(started); elapsed < 300*time.Millisecond {
		t.Fatalf("waited only %v", elapsed)
	}
}

func TestClientRateLimitGivesUpAfterMaxAttempts(t *testing.T) {
	var calls atomic.Int32
	base := serveNotion(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "0.01")
		w.WriteHeader(429)
		fmt.Fprint(w, "{}")
	}))
	config := testConfig(base)
	config.MaxAttempts = 3
	_, err := newTestClient(t, config).Me(context.Background())
	if requireKind(t, err, KindRateLimited).RetryAfter == nil {
		t.Fatal("retry_after missing")
	}
	if err.Error() != "Notion kept rate limiting the requests" {
		t.Fatalf("text %q", err.Error())
	}
	if calls.Load() != 3 {
		t.Fatalf("calls %d", calls.Load())
	}
}

func TestClientLongRetryAfterAndBlockedConnectionsFailFast(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/users/me", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(429)
	})
	mux.HandleFunc("GET /v1/pages/{id}", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "1")
		writeJSON(w, 429, map[string]any{"object": "error", "code": "rate_limited", "message": "blocked",
			"additional_data": map[string]any{"rate_limit_reason": "public_api_request_blocked"}})
	})
	client := newTestClient(t, testConfig(serveNotion(t, mux)))
	started := time.Now()
	_, err := client.Me(context.Background())
	if wait := requireKind(t, err, KindRateLimited).RetryAfter; wait == nil || *wait != 600*time.Second {
		t.Fatalf("retry after %v", wait)
	}
	_, err = client.RetrievePage(context.Background(), pageA)
	requireKind(t, err, KindBlocked)
	if err.Error() != "Notion blocked API access for this connection: blocked" {
		t.Fatalf("text %q", err.Error())
	}
	if calls.Load() != 1 {
		t.Fatalf("calls %d", calls.Load())
	}
	if elapsed := time.Since(started); elapsed >= time.Second {
		t.Fatalf("took %v", elapsed)
	}
}

func TestClientServerErrorsRetryWithBackoff(t *testing.T) {
	var calls, failing atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/databases/{id}", func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			writeError(w, http.StatusBadGateway, "bad_gateway", "Bad Gateway")
			return
		}
		fmt.Fprintf(w, `{"object":"database","id":%q,"title":[],"data_sources":[{"id":%q,"name":"Tasks"}]}`, dbID, dsID)
	})
	mux.HandleFunc("GET /v1/users/me", func(w http.ResponseWriter, r *http.Request) {
		failing.Add(1)
		writeError(w, http.StatusInternalServerError, "internal_server_error", "boom")
	})
	client := newTestClient(t, testConfig(serveNotion(t, mux)))
	database, err := client.RetrieveDatabase(context.Background(), dbID)
	if err != nil {
		t.Fatal(err)
	}
	if database.DataSources[0].ID != dsID || calls.Load() != 3 {
		t.Fatalf("data source %q calls %d", database.DataSources[0].ID, calls.Load())
	}
	_, err = client.Me(context.Background())
	if requireKind(t, err, KindAPI).Status != 500 {
		t.Fatalf("%v", err)
	}
	if failing.Load() != 5 {
		t.Fatalf("default max_attempts: %d calls", failing.Load())
	}
}

func TestClientNetworkErrorsAreRetriedThenReported(t *testing.T) {
	// Nothing listens on this port.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	listener.Close()
	_, err = newTestClient(t, testConfig(base)).Me(context.Background())
	notionErr := requireKind(t, err, KindHTTP)
	if strings.Contains(err.Error(), base) || !strings.HasPrefix(err.Error(), "the request to Notion failed: ") {
		t.Fatalf("text %q (%#v)", err.Error(), notionErr)
	}
}

func TestClientQueryDataSourcePaginatesAndKeepsPages(t *testing.T) {
	var bodies []map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/data_sources/{id}/query", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != dsID {
			t.Errorf("id %q", r.PathValue("id"))
		}
		body := readBody(t, r)
		bodies = append(bodies, body)
		row := func(n int) string {
			return fmt.Sprintf(`{"object":"page","id":%q,"parent":{"type":"data_source_id","data_source_id":%q,
				"database_id":%q},"properties":{"Name":{"id":"title","type":"title","title":[]}}}`, uuidN(n), dsID, dbID)
		}
		if _, ok := body["start_cursor"]; !ok {
			fmt.Fprintf(w, `{"object":"list","results":[%s,%s],"next_cursor":"c2","has_more":true}`, row(1), row(2))
		} else {
			fmt.Fprintf(w, `{"object":"list","results":[%s,{"object":"data_source","id":%q}],"next_cursor":null,
				"has_more":false}`, row(3), uuidN(9))
		}
	})
	rows, err := newTestClient(t, testConfig(serveNotion(t, mux))).QueryDataSourceAll(context.Background(), dsID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows.Pages) != 3 || rows.Incomplete {
		t.Fatalf("%d pages, incomplete %v", len(rows.Pages), rows.Incomplete)
	}
	sorts := bodies[0]["sorts"].([]any)
	if sorts[0].(map[string]any)["timestamp"] != "created_time" {
		t.Fatalf("sorts %v", sorts)
	}
	if bodies[1]["start_cursor"] != "c2" {
		t.Fatalf("cursor %v", bodies[1]["start_cursor"])
	}
}

func TestClientViewsAndPropertyItemsUseQueryAndEncodedPath(t *testing.T) {
	var seen []string
	base := serveNotion(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RequestURI())
		if strings.HasPrefix(r.URL.Path, "/v1/views") {
			fmt.Fprint(w, `{"object":"list","results":[{"object":"view","id":"v1"},{"object":"view","id":"v2"}],
				"next_cursor":"a b","has_more":true}`)
			return
		}
		fmt.Fprint(w, `{"object":"list","results":[{"object":"property_item","number":1.0}],"has_more":false}`)
	}))
	client := newTestClient(t, testConfig(base))
	views, err := client.ListViewIDs(context.Background(), strings.ReplaceAll(dbID, "-", ""))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(views, []string{"v1", "v2", "v1", "v2"}) {
		t.Fatalf("views %v", views)
	}
	items, err := client.PropertyItemsAll(context.Background(), pageA, "a%3A b/c")
	if err != nil {
		t.Fatal(err)
	}
	if number := items[0].(map[string]any)["number"]; fmt.Sprint(number) != "1.0" {
		t.Fatalf("number keeps serde_json's text form: %v", number)
	}
	want := []string{
		"/v1/views?database_id=" + dbID + "&page_size=100",
		"/v1/views?database_id=" + dbID + "&page_size=100&start_cursor=a+b",
		"/v1/pages/" + pageA + "/properties/a%3A%20b%2Fc?page_size=100",
	}
	if !reflect.DeepEqual(seen, want) {
		t.Fatalf("requests %q", seen)
	}
}

func TestClientRequestsAreSpacedByTheRateLimiter(t *testing.T) {
	base := serveNotion(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"object":"user","id":"u","type":"person","person":{}}`)
	}))
	config := testConfig(base)
	config.RequestsPerSecond = 20
	client := newTestClient(t, config)
	started := time.Now()
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 3 {
				if _, err := client.Me(context.Background()); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	// Six requests 50 ms apart: the last starts at least 250 ms after the first.
	if elapsed := time.Since(started); elapsed < 250*time.Millisecond {
		t.Fatalf("took %v", elapsed)
	}
}

func TestClientDownloadRejectsNonNotionURLs(t *testing.T) {
	client := newTestClient(t, DefaultNotionClientConfig())
	for _, raw := range []string{
		"http://prod-files-secure.s3.us-west-2.amazonaws.com/a.png",
		"https://example.com/a.png",
		"https://s3.us-west-2.amazonaws.com/someone-elses-bucket/a.png",
		"ftp://file.notion.so/a",
		"/relative/a.png",
	} {
		_, err := client.DownloadFile(context.Background(), raw, 10)
		if !IsKind(err, KindFileNotAllowed) {
			t.Fatalf("%s: %v", raw, err)
		}
	}
}

// ---- file downloads against a loopback file server ----

func fileServer(t *testing.T) (*NotionClient, uint16) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /files/small.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png; charset=binary")
		_, _ = w.Write([]byte{7, 7, 7, 7, 7, 7, 7, 7, 7, 7})
	})
	mux.HandleFunc("GET /files/big.bin", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, 4096))
	})
	mux.HandleFunc("GET /files/stream.bin", func(w http.ResponseWriter, r *http.Request) {
		for range 8 {
			_, _ = w.Write([]byte(strings.Repeat("\x01", 512)))
			w.(http.Flusher).Flush()
		}
	})
	mux.HandleFunc("GET /files/redirect-out", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/evil.png", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("GET /files/redirect-in", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/files/small.png", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("GET /files/loop", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/files/loop", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("GET /files/flaky", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	base := serveNotion(t, mux)
	parsed, _ := url.Parse(base)
	port, _ := strconv.ParseUint(parsed.Port(), 10, 16)
	config := testConfig(base)
	config.MaxBackoff = DefaultNotionClientConfig().MaxBackoff
	config.LoopbackFilePort = uint16(port)
	client, err := NewNotionClient("secret_token", config)
	if err != nil {
		t.Fatal(err)
	}
	return client, uint16(port)
}

func TestClientDownloadsAllowedFileWithTypeAndName(t *testing.T) {
	client, port := fileServer(t)
	file, err := client.DownloadFile(context.Background(), fmt.Sprintf("http://127.0.0.1:%d/files/small.png", port), 100)
	if err != nil {
		t.Fatal(err)
	}
	if string(file.Bytes) != strings.Repeat("\x07", 10) {
		t.Fatalf("bytes %v", file.Bytes)
	}
	if file.ContentType == nil || *file.ContentType != "image/png" {
		t.Fatalf("content type %v", file.ContentType)
	}
	if file.FileName != "small.png" {
		t.Fatalf("name %q", file.FileName)
	}
}

func TestClientDownloadEnforcesSizeCapByLengthAndStream(t *testing.T) {
	client, port := fileServer(t)
	for _, name := range []string{"big.bin", "stream.bin"} {
		_, err := client.DownloadFile(context.Background(), fmt.Sprintf("http://127.0.0.1:%d/files/%s", port, name), 1000)
		if requireKind(t, err, KindFileTooLarge).Limit != 1000 {
			t.Fatalf("%s: %v", name, err)
		}
		if err.Error() != "the file is larger than 1000 bytes" {
			t.Fatalf("text %q", err.Error())
		}
	}
	file, err := client.DownloadFile(context.Background(), fmt.Sprintf("http://127.0.0.1:%d/files/stream.bin", port), 4096)
	if err != nil || len(file.Bytes) != 4096 {
		t.Fatalf("exact limit: %v", err)
	}
}

func TestClientDownloadFollowsOnlyAllowlistedRedirects(t *testing.T) {
	client, port := fileServer(t)
	file, err := client.DownloadFile(context.Background(), fmt.Sprintf("http://127.0.0.1:%d/files/redirect-in", port), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(file.Bytes) != 10 || file.FileName != "redirect-in" {
		t.Fatalf("%d bytes, name %q", len(file.Bytes), file.FileName)
	}
	for _, name := range []string{"redirect-out", "loop"} {
		_, err = client.DownloadFile(context.Background(), fmt.Sprintf("http://127.0.0.1:%d/files/%s", port, name), 100)
		requireKind(t, err, KindFileNotAllowed)
	}
}

func TestClientDownloadRejectsNonAllowlistedURLsBeforeFetching(t *testing.T) {
	client, port := fileServer(t)
	for _, raw := range []string{
		"https://example.com/a.png",
		fmt.Sprintf("http://localhost:%d/files/small.png", port),
		fmt.Sprintf("http://127.0.0.1:%d/files/small.png", port+1),
	} {
		_, err := client.DownloadFile(context.Background(), raw, 100)
		requireKind(t, err, KindFileNotAllowed)
	}
	// The production policy rejects plain HTTP and non-Notion hosts too.
	production := newTestClient(t, DefaultNotionClientConfig())
	_, err := production.DownloadFile(context.Background(), fmt.Sprintf("http://127.0.0.1:%d/files/small.png", port), 100)
	requireKind(t, err, KindFileNotAllowed)
	if err.Error() != "the file URL is not an allowed Notion file host" {
		t.Fatalf("text %q", err.Error())
	}
}

func TestClientDownloadGivesUpOnPersistent5xx(t *testing.T) {
	client, port := fileServer(t)
	_, err := client.DownloadFile(context.Background(), fmt.Sprintf("http://127.0.0.1:%d/files/flaky", port), 100)
	notionErr := requireKind(t, err, KindAPI)
	if notionErr.Status != 503 || notionErr.Code != "file_download_failed" {
		t.Fatalf("%#v", notionErr)
	}
	if err.Error() != "Notion API error 503 (file_download_failed): the file host answered 503 Service Unavailable" {
		t.Fatalf("text %q", err.Error())
	}
}

func TestClientParsesRetryAfterAndBackoff(t *testing.T) {
	duration := func(d time.Duration) *time.Duration { return &d }
	for raw, want := range map[string]*time.Duration{
		"2":                             duration(2 * time.Second),
		"0.05":                          duration(50 * time.Millisecond),
		" 1 ":                           duration(time.Second),
		"Wed, 21 Oct 2015 07:28:00 GMT": nil,
		"-1":                            nil,
		"inf":                           nil,
		"0x10":                          nil,
		"999999":                        duration(86_400 * time.Second),
	} {
		got := parseSeconds(raw)
		if (got == nil) != (want == nil) || got != nil && *got != *want {
			t.Fatalf("parseSeconds(%q) = %v, want %v", raw, got, want)
		}
	}
	config := DefaultNotionClientConfig()
	config.InitialBackoff = 100 * time.Millisecond
	config.MaxBackoff = 350 * time.Millisecond
	client := newTestClient(t, config)
	for attempt, want := range map[uint32]time.Duration{1: 100, 2: 200, 3: 350, 40: 350} {
		if got := client.backoff(attempt); got != want*time.Millisecond {
			t.Fatalf("backoff(%d) = %v", attempt, got)
		}
	}
}

func TestClientDebugOutputHidesTheToken(t *testing.T) {
	client, err := NewNotionClient("secret_abc", DefaultNotionClientConfig())
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		if text := fmt.Sprintf(format, client); strings.Contains(text, "secret_abc") {
			t.Fatalf("%s shows the token: %s", format, text)
		}
	}
	for _, token := range []string{"  ", "bad\ntoken"} {
		_, err := NewNotionClient(token, DefaultNotionClientConfig())
		requireKind(t, err, KindConfig)
	}
	config := DefaultNotionClientConfig()
	config.BaseURL = "ftp://api.notion.com"
	_, err = NewNotionClient("t", config)
	if requireKind(t, err, KindConfig); err.Error() != "invalid Notion client configuration: base URL must be http(s)" {
		t.Fatalf("text %q", err.Error())
	}
}

func TestClientContextCancelStopsWaiting(t *testing.T) {
	base := serveNotion(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, 503, "service_unavailable", "down")
	}))
	config := testConfig(base)
	config.InitialBackoff = time.Hour
	config.MaxBackoff = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := newTestClient(t, config).Me(ctx)
	requireKind(t, err, KindHTTP)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v does not wrap the context error", err)
	}
}
