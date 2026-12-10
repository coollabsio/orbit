package databases

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// fixture is a workspace with an owner, a member and a database page with the starter schema of POST /pages
// (a "Name" title property, a "Tags" multi-select and one table view), written with SQL as the server writes them.
type fixture struct {
	db    *db.Database
	store *Store
	// A bench's fixture skips the stored values check, which computes every row in three zones.
	bench     bool
	workspace id.ID
	teamspace id.ID
	owner     id.ID
	member    id.ID
	database  id.ID
	title     id.ID // the title property
	tags      id.ID // the Tags multi-select
	view      id.ID // the Table view
}

func newFixture(t *testing.T, database *db.Database) *fixture {
	t.Helper()
	f := &fixture{db: database, store: NewStore(database)}
	f.owner = testdb.User(t, database, "owner@example.com")
	f.member = testdb.User(t, database, "member@example.com")
	f.workspace = testdb.Workspace(t, database, f.owner, "Acme")
	testdb.Member(t, database, f.workspace, f.member, "member")
	f.teamspace = id.New()
	now := timestamp.Now()
	f.exec(t, "INSERT INTO teamspaces (id, workspace_id, name, position, version, created_at, updated_at) "+
		"VALUES ($1, $2, 'General', 0, 0, $3, $4)", f.teamspace, f.workspace, now, now)
	f.database, f.title, f.tags, f.view = f.databasePage(t, "Tasks DB")
	// Every write a test makes leaves the keys of the values it wrote current (spec 5.3a), and the job leaves every
	// stored formula and rollup value equal to a fresh compute (9.19).
	t.Cleanup(func() {
		if mismatches := ckMismatches(t, database, f.workspace, false); len(mismatches) > 0 {
			t.Errorf("stale cell keys:\n%s", strings.Join(mismatches, "\n"))
		}
		if f.bench {
			return
		}
		if _, err := f.store.RunComputedValuesJob(context.Background(), nil); err != nil {
			t.Errorf("computed values job: %v", err)
		} else if mismatches := storedMismatches(t, database, f.workspace, f.owner); len(mismatches) > 0 {
			t.Errorf("stale stored values:\n%s", strings.Join(mismatches, "\n"))
		}
	})
	return f
}

// databasePage inserts a live database page in the teamspace with the starter schema; it returns the page,
// the title property, the Tags property and the table view.
func (f *fixture) databasePage(t *testing.T, title string) (page, titleProperty, tags, view id.ID) {
	t.Helper()
	page, titleProperty, tags, view = id.New(), id.New(), id.New(), id.New()
	now := timestamp.Now()
	f.exec(t, "INSERT INTO pages (id, workspace_id, parent_id, title, content_json, content_text, position, "+
		"creator_id, updated_by, version, created_at, updated_at, teamspace_id, full_width, kind, property_text) "+
		"VALUES ($1, $2, NULL, $3, '[]', '', 0, $4, $5, 0, $6, $7, $8, 0, 'database', '')",
		page, f.workspace, title, f.owner, f.owner, now, now, f.teamspace)
	f.exec(t, "INSERT INTO database_properties (id, workspace_id, database_id, name, type, config_json, position, "+
		"created_at, updated_at) VALUES ($1, $2, $3, 'Name', 'title', '{}', 0, $4, $5)",
		titleProperty, f.workspace, page, now, now)
	f.exec(t, "INSERT INTO database_properties (id, workspace_id, database_id, name, type, config_json, position, "+
		"created_at, updated_at) VALUES ($1, $2, $3, 'Tags', 'multi_select', '{\"options\":[]}', 1, $4, $5)",
		tags, f.workspace, page, now, now)
	config := DefaultViewConfig()
	config.Columns = []ViewColumn{{PropertyID: titleProperty, Width: titleWidth}, {PropertyID: tags, Width: defaultWidth}}
	text, err := jsonx.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, "INSERT INTO database_views (id, workspace_id, database_id, name, type, config_json, position, "+
		"created_at, updated_at) VALUES ($1, $2, $3, 'Table', 'table', $4, 0, $5, $6)",
		view, f.workspace, page, string(text), now, now)
	return page, titleProperty, tags, view
}

// client calls the database routes (Register) as one signed-in user, for what only the HTTP layer checks
// (body validation, status codes, rate limits). Paths are relative to /api/v1/workspaces/{workspace}/, as in
// "databases/<id>/rows".
type client struct {
	t      *testing.T
	f      *fixture
	router *httpx.Router
	token  string
}

// http is a client of the database routes signed in as user. Each call builds a new router, so rate limiters
// start empty; reuse one client to share them.
func (f *fixture) http(t *testing.T, user id.ID) *client {
	t.Helper()
	router := httpx.NewRouter()
	Register(router, session.NewAuthenticator(f.db, session.SecureCookies()), f.store)
	return &client{t: t, f: f, router: router, token: testdb.Session(t, f.db, user)}
}

// call sends body (JSON, or "" for none) and returns the status and the decoded JSON body (nil when empty).
func (c *client) call(method, path, body string) (int, any) {
	c.t.Helper()
	url := "/api/v1/workspaces/" + c.f.workspace.String() + "/" + path
	request := httptest.NewRequest(method, url, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	response := httptest.NewRecorder()
	c.router.ServeHTTP(response, request)
	var decoded any
	if response.Body.Len() > 0 {
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			c.t.Fatalf("%s %s: %v: %s", method, path, err, response.Body)
		}
	}
	return response.Code, decoded
}

// must is call that fails the test unless the status is want.
func (c *client) must(want int, method, path, body string) any {
	c.t.Helper()
	status, decoded := c.call(method, path, body)
	if status != want {
		c.t.Fatalf("%s %s: %d %v, want %d", method, path, status, decoded, want)
	}
	return decoded
}

func (f *fixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.db.Pool().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// TestFixtureStarterSchema checks the fixture's view config bytes against what a new database stores.
func TestFixtureStarterSchema(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		var config string
		if err := database.Pool().QueryRowContext(context.Background(),
			"SELECT config_json FROM database_views WHERE id = $1", f.view).Scan(&config); err != nil {
			t.Fatal(err)
		}
		want := `{"columns":[{"property_id":"` + f.title.String() + `","width":280,"hidden":false},{"property_id":"` +
			f.tags.String() + `","width":200,"hidden":false}],"sorts":[],"filter":{"op":"and","children":[]},"wrap_cells":false}`
		if config != want {
			t.Fatalf("config_json\n got %s\nwant %s", config, want)
		}
	})
}

func TestFixtureHTTPClientReadsTheDatabase(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		body := f.http(t, f.owner).must(200, "GET", "databases/"+f.database.String(), "").(map[string]any)
		if body["database"].(map[string]any)["id"] != f.database.String() {
			t.Fatalf("body %v", body)
		}
		f.http(t, f.owner).must(404, "GET", "databases/"+id.New().String(), "")
	})
}

// detailRows is the database as a client reads it: GET …/databases/{id}, and its rows from every page of
// POST …/query in manual order (their related pages merged into RelatedPages).
type detailRows struct {
	DatabaseDetail
	Rows []DatabaseRow `json:"rows"`
}

func getWithRows(ctx context.Context, store *Store, workspaceID, databaseID, actorID id.ID,
	link *id.ID) (detailRows, error) {
	detail, err := store.Get(ctx, workspaceID, databaseID, actorID, link)
	if err != nil {
		return detailRows{}, err
	}
	out := detailRows{DatabaseDetail: detail, Rows: []DatabaseRow{}}
	limit := maxViewQueryRows
	input := ViewQuery{Limit: &limit, Link: link}
	for {
		page, err := store.QueryView(ctx, UTCScope(workspaceID, actorID), databaseID, input)
		if err != nil {
			return detailRows{}, err
		}
		out.Rows = append(out.Rows, page.Rows...)
		for pageID, related := range page.RelatedPages {
			if out.RelatedPages == nil {
				out.RelatedPages = map[string]RelatedPage{}
			}
			out.RelatedPages[pageID] = related
		}
		if page.NextCursor == nil {
			return out, nil
		}
		input.Cursor = page.NextCursor
	}
}

// getRows is the HTTP getWithRows: GET …/databases/{id}, with "rows" from every page of POST …/query.
func (c *client) getRows(database id.ID) map[string]any {
	c.t.Helper()
	detail := c.must(200, "GET", "databases/"+database.String(), "").(map[string]any)
	rows := []any{}
	body := map[string]any{"limit": maxViewQueryRows}
	for {
		text, _ := json.Marshal(body)
		page := c.must(200, "POST", "databases/"+database.String()+"/query", string(text)).(map[string]any)
		rows = append(rows, page["rows"].([]any)...)
		if related, _ := page["related_pages"].(map[string]any); len(related) > 0 {
			merged, _ := detail["related_pages"].(map[string]any)
			if merged == nil {
				merged = map[string]any{}
			}
			for pageID, value := range related {
				merged[pageID] = value
			}
			detail["related_pages"] = merged
		}
		if page["next_cursor"] == nil {
			detail["rows"] = rows
			return detail
		}
		body["cursor"] = page["next_cursor"]
	}
}

// runSearchTextJobs runs and removes the queued search text jobs, as the worker would; it returns how many ran.
func (f *fixture) runSearchTextJobs(t *testing.T) int {
	t.Helper()
	rows, err := f.db.Pool().QueryContext(context.Background(),
		"SELECT id, payload_json FROM jobs WHERE kind = $1 AND state = 'queued' ORDER BY created_at, id", SearchTextJob)
	if err != nil {
		t.Fatal(err)
	}
	type queued struct{ id, payload string }
	var jobs []queued
	for rows.Next() {
		var job queued
		if err := rows.Scan(&job.id, &job.payload); err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, job)
	}
	rows.Close()
	for _, job := range jobs {
		if err := f.store.RunSearchTextJob(context.Background(), json.RawMessage(job.payload)); err != nil {
			t.Fatal(err)
		}
		f.exec(t, "DELETE FROM jobs WHERE id = $1", job.id)
	}
	return len(jobs)
}
