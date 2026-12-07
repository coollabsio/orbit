package notion

// The stateful fake Notion server for the import API tests.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

const (
	iaToken = "ntn_good_token"

	iaHandbook    = "a0000000-0000-4000-8000-000000000001"
	iaAlpha       = "a0000000-0000-4000-8000-000000000002"
	iaBeta        = "a0000000-0000-4000-8000-000000000003"
	iaInToggle    = "a0000000-0000-4000-8000-000000000004"
	iaOrphan      = "a0000000-0000-4000-8000-000000000005"
	iaRowOne      = "a0000000-0000-4000-8000-000000000006"
	iaRowTwo      = "a0000000-0000-4000-8000-000000000007"
	iaHidden      = "a0000000-0000-4000-8000-0000000000ff"
	iaDatabase    = "d0000000-0000-4000-8000-000000000001"
	iaDataSource  = "d5000000-0000-4000-8000-000000000001"
	iaToggleOuter = "b0000000-0000-4000-8000-000000000001"
	iaToggleInner = "b0000000-0000-4000-8000-000000000002"
)

var iaPNG = []byte("\x89\x50\x4e\x47\x0d\x0a\x1a\x0a\x00\x00\x00\x0d\x49\x48\x44\x52\x00\x00\x00\x01\x00\x00\x00\x01\x08\x04\x00\x00\x00\xb5\x1c\x0c\x02\x00\x00\x00\x0b\x49\x44\x41\x54\x78\xda\x63\x64\xf8\x0f\x00\x01\x05\x01\x01\x27\x18\xe3\x66\x00\x00\x00\x00\x49\x45\x4e\x44\xae\x42\x60\x82")

type obj = map[string]any

type iaFake struct {
	base      string
	revoked   atomic.Bool
	endless   atomic.Bool // search never ends: 100 generated pages per request, always another cursor
	unavail   atomic.Bool // every API call answers 503
	pages     map[string]any
	children  map[string][]any
	blocks    map[string]any
	search    []any
	databases map[string]any
	sources   map[string]any
	queries   map[string][]any // data source id → rows
	views     map[string][]any // database id → views
	noViews   []string         // databases whose views list answers 404
	propItems map[[2]string][]any

	mu    sync.Mutex
	hits  map[string]int
	hooks map[string]func()
}

func (f *iaFake) authorized(r *http.Request) bool {
	return !f.unavail.Load() && !f.revoked.Load() && r.Header.Get("Authorization") == "Bearer "+iaToken
}

func (f *iaFake) hitsOf(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[key]
}

// onChildren runs hook once, during the next request counted under key (a page id for its children,
// "search:<cursor>", "query:<data source>", …).
func (f *iaFake) onChildren(key string, hook func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hooks[key] = hook
}

// hit counts the request and runs the hook registered for key.
func (f *iaFake) hit(key string) {
	f.mu.Lock()
	f.hits[key]++
	hook := f.hooks[key]
	delete(f.hooks, key)
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func iaWrite(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func iaUnauthorized(w http.ResponseWriter) {
	iaWrite(w, http.StatusUnauthorized, obj{"object": "error", "status": 401, "code": "unauthorized",
		"message": "API token is invalid."})
}

func iaNotFound(w http.ResponseWriter) {
	iaWrite(w, http.StatusNotFound, obj{"object": "error", "status": 404, "code": "object_not_found",
		"message": "Could not find object."})
}

func iaNotionList(results []any) obj {
	if results == nil {
		results = []any{}
	}
	return obj{"object": "list", "results": results, "next_cursor": nil, "has_more": false}
}

func iaRich(text string) []any {
	return []any{obj{"type": "text", "text": obj{"content": text, "link": nil}, "plain_text": text, "href": nil,
		"annotations": obj{"bold": false, "italic": false, "strikethrough": false, "underline": false, "code": false,
			"color": "default"}}}
}

func iaPage(id string, parent obj, title, created string) obj {
	return obj{"object": "page", "id": id, "parent": parent, "created_time": created, "in_trash": false,
		"icon": nil, "cover": nil, "url": "https://www.notion.so/" + strings.ReplaceAll(id, "-", ""),
		"properties": obj{"title": obj{"id": "title", "type": "title", "title": iaRich(title)}}}
}

func iaBlock(id, kind string, data any) obj {
	return obj{"object": "block", "id": id, "type": kind, "has_children": false, "in_trash": false, kind: data}
}

func iaParagraph(id string, richText []any) obj {
	return iaBlock(id, "paragraph", obj{"rich_text": richText, "color": "default"})
}

func iaBlockID(n int) string { return fmt.Sprintf("e0000000-0000-4000-8000-%012d", n) }

var iaWorkspaceParent = obj{"type": "workspace", "workspace": true}

// serveFake starts the fake on 127.0.0.1:0, with the database fixture when withDatabases.
func serveFake(t *testing.T, withDatabases bool) *iaFake {
	t.Helper()
	fake := &iaFake{hits: map[string]int{}, hooks: map[string]func(){}}
	server := httptest.NewUnstartedServer(nil)
	fake.base = "http://" + server.Listener.Addr().String()
	fake.build()
	if withDatabases {
		fake.addDatabaseFixture(t)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/users/me", fake.me)
	mux.HandleFunc("POST /v1/search", fake.searchHandler)
	mux.HandleFunc("GET /v1/pages/{id}", fake.retrievePage)
	mux.HandleFunc("GET /v1/blocks/{id}", fake.retrieveBlock)
	mux.HandleFunc("GET /v1/blocks/{id}/children", fake.blockChildren)
	mux.HandleFunc("GET /v1/databases/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		fake.serveObject(w, r, "database:"+id, fake.databases[id])
	})
	mux.HandleFunc("GET /v1/data_sources/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		fake.serveObject(w, r, "data_source:"+id, fake.sources[id])
	})
	mux.HandleFunc("POST /v1/data_sources/{id}/query", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var object any
		if rows, ok := fake.queries[id]; ok {
			object = iaNotionList(rows)
		}
		fake.serveObject(w, r, "query:"+id, object)
	})
	mux.HandleFunc("GET /v1/views", fake.listViews)
	mux.HandleFunc("GET /v1/views/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var object any
		for _, views := range fake.views {
			for _, view := range views {
				if view.(obj)["id"] == id {
					object = view
				}
			}
		}
		fake.serveObject(w, r, "view:"+id, object)
	})
	mux.HandleFunc("GET /v1/pages/{id}/properties/{property}", fake.propertyItems)
	mux.HandleFunc("GET /files/{name}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(iaPNG)
	})
	server.Config.Handler = mux
	server.Start()
	t.Cleanup(server.Close)
	return fake
}

func (f *iaFake) port() uint16 {
	port, _ := strconv.Atoi(f.base[strings.LastIndex(f.base, ":")+1:])
	return uint16(port)
}

func (f *iaFake) build() {
	rowParent := obj{"type": "data_source_id", "data_source_id": iaDataSource, "database_id": iaDatabase}
	handbook := iaPage(iaHandbook, iaWorkspaceParent, "Handbook", "2024-01-01T00:00:00.000Z")
	handbook["icon"] = obj{"type": "emoji", "emoji": "📘"}
	handbook["cover"] = obj{"type": "file", "file": obj{"url": f.base + "/files/cover.png?X-Amz-Signature=1",
		"expiry_time": "2030-01-01T00:00:00.000Z"}}
	rowOne := iaPage(iaRowOne, rowParent, "Row one", "2024-01-05T00:00:00.000Z")
	rowOne["properties"] = obj{
		"Name":   obj{"id": "title", "type": "title", "title": iaRich("Row one")},
		"Status": obj{"id": "st", "type": "select", "select": obj{"id": "opt-done", "name": "Done", "color": "green"}},
	}
	inTrash := iaPage(iaBlockID(99), iaWorkspaceParent, "Trashed", "2024-01-01T00:00:00.000Z")
	inTrash["in_trash"] = true
	pages := []obj{
		handbook,
		iaPage(iaAlpha, obj{"type": "page_id", "page_id": iaHandbook}, "Alpha", "2024-01-02T00:00:00.000Z"),
		iaPage(iaBeta, obj{"type": "page_id", "page_id": iaHandbook}, "Beta", "2024-01-03T00:00:00.000Z"),
		iaPage(iaInToggle, obj{"type": "block_id", "block_id": iaToggleInner}, "In toggle",
			"2024-01-04T00:00:00.000Z"),
		iaPage(iaOrphan, obj{"type": "page_id", "page_id": iaHidden}, "Orphan", "2024-02-01T00:00:00.000Z"),
		rowOne,
		iaPage(iaRowTwo, rowParent, "Row two", "2024-01-06T00:00:00.000Z"),
	}
	f.pages = map[string]any{}
	for _, page := range pages {
		f.search = append(f.search, page)
		f.pages[page["id"].(string)] = page
	}
	f.search = append(f.search, inTrash, obj{
		"object": "data_source", "id": iaDataSource, "title": iaRich("Tasks"), "properties": obj{},
		"icon":            obj{"type": "emoji", "emoji": "✅"},
		"parent":          obj{"type": "database_id", "database_id": iaDatabase},
		"database_parent": obj{"type": "page_id", "page_id": iaBeta},
	})
	mention := []any{
		obj{"type": "text", "text": obj{"content": "Back to ", "link": nil}, "plain_text": "Back to ", "href": nil},
		obj{"type": "mention", "mention": obj{"type": "page", "page": obj{"id": iaHandbook}}, "plain_text": "Handbook",
			"href": "https://www.notion.so/" + strings.ReplaceAll(iaHandbook, "-", "")},
	}
	f.children = map[string][]any{
		iaHandbook: {
			iaParagraph(iaBlockID(1), iaRich("Welcome")),
			iaBlock(iaBeta, "child_page", obj{"title": "Beta"}),
			iaBlock(iaAlpha, "child_page", obj{"title": "Alpha"}),
			iaBlock(iaBlockID(2), "image", obj{"type": "file", "caption": []any{},
				"file": obj{"url": f.base + "/files/pic.png?X-Amz-Signature=2", "expiry_time": "2030-01-01T00:00:00.000Z"}}),
			iaBlock(iaBlockID(3), "link_to_page", obj{"type": "page_id", "page_id": iaHidden}),
		},
		iaAlpha:    {iaParagraph(iaBlockID(4), mention)},
		iaBeta:     {iaBlock(iaDatabase, "child_database", obj{"title": "Tasks"})},
		iaInToggle: {iaParagraph(iaBlockID(5), iaRich("Nested"))},
		iaOrphan:   {iaParagraph(iaBlockID(6), iaRich("Lonely"))},
		iaRowOne:   {iaParagraph(iaBlockID(7), iaRich("Row body"))},
		iaRowTwo:   {},
	}
	f.blocks = map[string]any{
		iaToggleInner: obj{"object": "block", "id": iaToggleInner, "type": "toggle", "has_children": true,
			"parent": obj{"type": "block_id", "block_id": iaToggleOuter}, "toggle": obj{"rich_text": []any{}}},
		iaToggleOuter: obj{"object": "block", "id": iaToggleOuter, "type": "toggle", "has_children": true,
			"parent": obj{"type": "page_id", "page_id": iaAlpha}, "toggle": obj{"rich_text": []any{}}},
	}
	f.databases = map[string]any{iaDatabase: obj{"object": "database", "id": iaDatabase, "title": iaRich("Tasks"),
		"is_inline": true, "data_sources": []any{obj{"id": iaDataSource, "name": "Tasks"}}}}
	f.sources = map[string]any{iaDataSource: obj{"object": "data_source", "id": iaDataSource, "title": iaRich("Tasks"),
		"parent": obj{"type": "database_id", "database_id": iaDatabase},
		"properties": obj{
			"Name": obj{"id": "title", "type": "title", "title": obj{}},
			"Status": obj{"id": "st", "type": "select", "select": obj{"options": []any{
				obj{"id": "opt-done", "name": "Done", "color": "green"}}}},
		}}}
	f.queries = map[string][]any{iaDataSource: {pages[5], pages[6]}}
	f.views = map[string][]any{}
	f.propItems = map[[2]string][]any{}
}

// addDatabaseFixture adds testdata/import/databases.json: a "Coverage" database with every property type and
// three views, a page "Home" with an inline database and a full-page database with two data sources.
func (f *iaFake) addDatabaseFixture(t *testing.T) {
	t.Helper()
	text, err := os.ReadFile("testdata/import/databases.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Search        []any            `json:"search"`
		Pages         map[string]any   `json:"pages"`
		Children      map[string][]any `json:"children"`
		Databases     map[string]any   `json:"databases"`
		DataSources   map[string]any   `json:"data_sources"`
		Queries       map[string][]any `json:"queries"`
		Views         map[string][]any `json:"views"`
		MissingViews  []string         `json:"missing_views"`
		PropertyItems []struct {
			Page     string `json:"page"`
			Property string `json:"property"`
			Items    []any  `json:"items"`
		} `json:"property_items"`
	}
	if err := json.Unmarshal([]byte(strings.ReplaceAll(string(text), "__BASE__", f.base)), &fixture); err != nil {
		t.Fatal(err)
	}
	f.search = append(f.search, fixture.Search...)
	for key, value := range fixture.Pages {
		f.pages[key] = value
	}
	for key, value := range fixture.Children {
		f.children[key] = value
	}
	for key, value := range fixture.Databases {
		f.databases[key] = value
	}
	for key, value := range fixture.DataSources {
		f.sources[key] = value
	}
	for key, value := range fixture.Queries {
		f.queries[key] = value
	}
	for key, value := range fixture.Views {
		f.views[key] = value
	}
	f.noViews = fixture.MissingViews
	for _, entry := range fixture.PropertyItems {
		f.propItems[[2]string{entry.Page, entry.Property}] = entry.Items
	}
}

// serveObject answers with the object, after counting the hit and running a hook registered for key.
func (f *iaFake) serveObject(w http.ResponseWriter, r *http.Request, key string, object any) {
	if f.unavail.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if !f.authorized(r) {
		iaUnauthorized(w)
		return
	}
	f.hit(key)
	if object == nil {
		iaNotFound(w)
		return
	}
	iaWrite(w, http.StatusOK, object)
}

func (f *iaFake) me(w http.ResponseWriter, r *http.Request) {
	if !f.authorized(r) {
		iaUnauthorized(w)
		return
	}
	iaWrite(w, http.StatusOK, obj{"object": "user", "id": "9188c6a5-7381-452f-b3dc-d4865aa89bdf", "type": "bot",
		"name": "Importer", "bot": obj{"owner": obj{"type": "workspace", "workspace": true},
			"workspace_name": "Acme Notion"}})
}

func (f *iaFake) searchHandler(w http.ResponseWriter, r *http.Request) {
	if f.unavail.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if !f.authorized(r) {
		iaUnauthorized(w)
		return
	}
	var body struct {
		StartCursor *string `json:"start_cursor"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	cursor := "0"
	if body.StartCursor != nil {
		cursor = *body.StartCursor
	}
	f.mu.Lock()
	f.hits["search"]++
	hook := f.hooks["search:"+cursor]
	delete(f.hooks, "search:"+cursor)
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if !f.endless.Load() {
		iaWrite(w, http.StatusOK, iaNotionList(f.search))
		return
	}
	batch, _ := strconv.Atoi(cursor)
	results := make([]any, 0, 100)
	for n := range 100 {
		results = append(results, iaPage(fmt.Sprintf("c0000000-0000-4000-8000-%012d", batch*100+n),
			iaWorkspaceParent, "Generated", "2024-01-01T00:00:00.000Z"))
	}
	iaWrite(w, http.StatusOK, obj{"object": "list", "results": results, "next_cursor": strconv.Itoa(batch + 1),
		"has_more": true})
}

func (f *iaFake) retrievePage(w http.ResponseWriter, r *http.Request) {
	if f.unavail.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if !f.authorized(r) {
		iaUnauthorized(w)
		return
	}
	page, ok := f.pages[r.PathValue("id")]
	if !ok {
		iaNotFound(w)
		return
	}
	iaWrite(w, http.StatusOK, page)
}

func (f *iaFake) retrieveBlock(w http.ResponseWriter, r *http.Request) {
	if !f.authorized(r) {
		iaUnauthorized(w)
		return
	}
	block, ok := f.blocks[r.PathValue("id")]
	if !ok {
		iaNotFound(w)
		return
	}
	iaWrite(w, http.StatusOK, block)
}

func (f *iaFake) blockChildren(w http.ResponseWriter, r *http.Request) {
	if !f.authorized(r) {
		iaUnauthorized(w)
		return
	}
	id := r.PathValue("id")
	f.hit(id)
	children, ok := f.children[id]
	if !ok {
		iaNotFound(w)
		return
	}
	iaWrite(w, http.StatusOK, iaNotionList(children))
}

func (f *iaFake) listViews(w http.ResponseWriter, r *http.Request) {
	database := r.URL.Query().Get("database_id")
	var object any
	missing := false
	for _, id := range f.noViews {
		missing = missing || id == database
	}
	if !missing {
		ids := []any{}
		for _, view := range f.views[database] {
			ids = append(ids, obj{"object": "view", "id": view.(obj)["id"]})
		}
		object = iaNotionList(ids)
	}
	f.serveObject(w, r, "views:"+database, object)
}

// propertyItems answers property items in pages of 10 (start_cursor is the offset).
func (f *iaFake) propertyItems(w http.ResponseWriter, r *http.Request) {
	id, property := r.PathValue("id"), r.PathValue("property")
	start, _ := strconv.Atoi(r.URL.Query().Get("start_cursor"))
	var object any
	if items, ok := f.propItems[[2]string{id, property}]; ok {
		end := min(start+10, len(items))
		more := end < len(items)
		var next any
		if more {
			next = strconv.Itoa(end)
		}
		object = obj{"object": "list", "type": "property_item", "results": items[start:end], "next_cursor": next,
			"has_more": more, "property_item": obj{"id": property, "type": items[0].(obj)["type"]}}
	}
	f.serveObject(w, r, "property:"+id+":"+property, object)
}
