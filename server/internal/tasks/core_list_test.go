package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/taskfilter"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// readsClient calls the task routes as one user, through the router (without the platform middleware).
type readsClient struct {
	t      *testing.T
	router *httpx.Router
	token  string
}

func (c readsClient) call(method, path, body string) (int, map[string]any) {
	c.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		request.Header.Set("Authorization", "Bearer "+c.token)
	}
	response := httptest.NewRecorder()
	c.router.ServeHTTP(response, request)
	var decoded map[string]any
	if response.Body.Len() > 0 {
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			c.t.Fatalf("%s %s: %v: %s", method, path, err, response.Body)
		}
	}
	return response.Code, decoded
}

// readsFixture is a workspace with a public project ENG (statuses open and done), a private project SEC that only
// the owner sees, a member and a guest, and a client for each of them and an outsider.
type readsFixture struct {
	database                           *db.Database
	ws, owner, member                  id.ID
	eng, sec, open, done, secOpen      id.ID
	ownerC, memberC, guestC, outsiderC readsClient
	base                               string
	now                                timestamp.Millis
}

func readsSetup(t *testing.T, database *db.Database) *readsFixture {
	t.Helper()
	router := httpx.NewRouter()
	Register(router, session.NewAuthenticator(database, session.SecureCookies()), NewStore(database))
	f := &readsFixture{database: database, now: timestamp.Now()}
	f.owner = testdb.User(t, database, "owner@example.com")
	f.member = testdb.User(t, database, "member@example.com")
	guest := testdb.User(t, database, "guest@example.com")
	outsider := testdb.User(t, database, "outsider@example.com")
	f.ws = testdb.Workspace(t, database, f.owner, "Acme")
	testdb.Member(t, database, f.ws, f.member, "member")
	testdb.Member(t, database, f.ws, guest, "guest")
	testdb.Workspace(t, database, outsider, "Elsewhere")
	client := func(user id.ID) readsClient { return readsClient{t, router, testdb.Session(t, database, user)} }
	f.ownerC, f.memberC, f.guestC, f.outsiderC = client(f.owner), client(f.member), client(guest), client(outsider)
	f.base = "/api/v1/workspaces/" + f.ws.String() + "/tasks"
	f.eng, f.open, f.done = f.project(t, "Engineering", "ENG", false)
	f.sec, f.secOpen, _ = f.project(t, "Security", "SEC", true)
	return f
}

// project inserts a project with an unstarted and a completed status.
func (f *readsFixture) project(t *testing.T, name, key string, private bool) (project, open, done id.ID) {
	t.Helper()
	project, open, done = id.New(), id.New(), id.New()
	exec(t, f.database, "INSERT INTO projects (id, workspace_id, name, project_key, color, private, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, '#112233', $5, $6, $7)", project, f.ws, name, key, boolFlag(private), f.now, f.now)
	for i, status := range []struct {
		id       id.ID
		category string
	}{{open, "unstarted"}, {done, "completed"}} {
		exec(t, f.database, "INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, "+
			"position, created_at, updated_at) VALUES ($1, $2, $3, $4, '', '#000000', $4, $5, $6, $7)",
			status.id, f.ws, project, status.category, int64(i), f.now, f.now)
	}
	return project, open, done
}

// readTask is a task to insert; zero fields take the defaults (ENG, open, priority none).
type readTask struct {
	title             string
	project, status   id.ID
	priority          string
	position          int64
	due, estimate     *int64
	parent            *id.ID
	createdAt, delete int64
}

func (f *readsFixture) insert(t *testing.T, task readTask) id.ID {
	t.Helper()
	if task.project.IsZero() {
		task.project, task.status = f.eng, f.open
	}
	if task.priority == "" {
		task.priority = "none"
	}
	if task.createdAt == 0 {
		task.createdAt = f.now.Int64()
	}
	var deletedAt *int64
	if task.delete != 0 {
		deletedAt = &task.delete
	}
	taskID := id.New()
	exec(t, f.database, "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, priority, position, "+
		"creator_id, parent_task_id, due_at, estimate, deleted_at, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)",
		taskID, f.ws, task.project, task.status, task.title, task.priority, task.position, f.owner, task.parent,
		task.due, task.estimate, deletedAt, task.createdAt, task.createdAt)
	return taskID
}

func int64Ptr(value int64) *int64 { return &value }

// titlesOf is the titles of a page's items.
func titlesOf(t *testing.T, page map[string]any) []string {
	t.Helper()
	items, ok := page["items"].([]any)
	if !ok {
		t.Fatalf("no items: %v", page)
	}
	titles := []string{}
	for _, item := range items {
		titles = append(titles, item.(map[string]any)["title"].(string))
	}
	return titles
}

// allPages follows next_cursor from path (a GET with a query, or a POST /query body with a cursor slot) and
// returns every title.
func allPages(t *testing.T, c readsClient, page func(cursor string) (int, map[string]any)) []string {
	t.Helper()
	var titles []string
	cursor := ""
	for range 20 {
		status, body := page(cursor)
		if status != http.StatusOK {
			t.Fatalf("page: %d %v", status, body)
		}
		titles = append(titles, titlesOf(t, body)...)
		next, ok := body["next_cursor"].(string)
		if !ok {
			return titles
		}
		cursor = next
	}
	t.Fatal("too many pages")
	return nil
}

// sortTasks are five tasks whose sort values tie and lack values in each column. Ids rise in insertion order.
func sortTasks(t *testing.T, f *readsFixture) {
	day := int64(86_400_000)
	for _, task := range []readTask{
		{title: "Zebra", priority: "low", position: 3, estimate: int64Ptr(5), createdAt: 1_000},
		{title: "apple", priority: "urgent", position: 1, due: int64Ptr(2 * day), createdAt: 2_000},
		{title: "Banana", priority: "urgent", position: 2, due: int64Ptr(day), estimate: int64Ptr(1), createdAt: 3_000},
		{title: "A", position: 0, estimate: int64Ptr(3), createdAt: 4_000},
		{title: "AA", priority: "high", position: 0, due: int64Ptr(day), createdAt: 5_000},
	} {
		f.insert(t, task)
	}
}

// Every sort pages one task at a time in its order: ties break by id in the sort's direction, titles ignore
// case, a prefix sorts before its extensions, and missing due dates and estimates come last both ways.
func TestReadsListPagesEverySortInOrder(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d3_core_reads_", func(t *testing.T, database *db.Database) {
		f := readsSetup(t, database)
		sortTasks(t, f)
		for _, c := range []struct {
			sort, order string
			want        []string
		}{
			{"position", "asc", []string{"A", "AA", "apple", "Banana", "Zebra"}},
			{"position", "desc", []string{"Zebra", "Banana", "apple", "AA", "A"}},
			{"priority", "asc", []string{"apple", "Banana", "AA", "Zebra", "A"}},
			{"priority", "desc", []string{"A", "Zebra", "AA", "Banana", "apple"}},
			{"title", "asc", []string{"A", "AA", "apple", "Banana", "Zebra"}},
			{"title", "desc", []string{"Zebra", "Banana", "apple", "AA", "A"}},
			{"created_at", "desc", []string{"AA", "A", "Banana", "apple", "Zebra"}},
			{"updated_at", "asc", []string{"Zebra", "apple", "Banana", "A", "AA"}},
			{"due_date", "asc", []string{"Banana", "AA", "apple", "Zebra", "A"}},
			{"due_date", "desc", []string{"apple", "AA", "Banana", "A", "Zebra"}},
			{"estimate", "asc", []string{"Banana", "A", "Zebra", "apple", "AA"}},
			{"estimate", "desc", []string{"Zebra", "A", "Banana", "AA", "apple"}},
		} {
			got := allPages(t, f.ownerC, func(cursor string) (int, map[string]any) {
				path := f.base + "?sort=" + c.sort + "&order=" + c.order + "&limit=1"
				if cursor != "" {
					path += "&cursor=" + cursor
				}
				return f.ownerC.call("GET", path, "")
			})
			if !slices.Equal(got, c.want) {
				t.Errorf("%s %s: %v, want %v", c.sort, c.order, got, c.want)
			}
		}
	})
}

func cursorOf(t *testing.T, value map[string]any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(encoded)
}

// A cursor works only for the query it came from: another filter, another workspace, a broken hex or JSON text,
// the wrong key arity and a key that does not parse are 400 invalid_cursor.
func TestReadsListRejectsForeignAndMalformedCursors(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d3_core_reads_", func(t *testing.T, database *db.Database) {
		f := readsSetup(t, database)
		sortTasks(t, f)
		_, first := f.ownerC.call("GET", f.base+"?priority=urgent&sort=title&limit=1", "")
		cursor, _ := first["next_cursor"].(string)
		if titles := titlesOf(t, first); !slices.Equal(titles, []string{"apple"}) || cursor == "" {
			t.Fatalf("first page: %v", first)
		}
		if status, second := f.ownerC.call("GET", f.base+"?priority=urgent&sort=title&limit=1&cursor="+cursor, ""); status != http.StatusOK ||
			!slices.Equal(titlesOf(t, second), []string{"Banana"}) {
			t.Fatalf("second page: %d %v", status, second)
		}
		other := testdb.Workspace(t, database, f.owner, "Other")
		fingerprint := func(sort string) string {
			return "tasks:w=" + f.ws.String() + ":f=" + hashOfTree(t, taskfilter.FilterGroup{Op: taskfilter.GroupAnd,
				Children: []taskfilter.FilterNode{}}) + ":c=All:sort=" + sort + ":order=Asc:p=None:s=Nested"
		}
		taskID := id.New().String()
		for _, path := range []string{
			f.base + "?priority=low&sort=title&cursor=" + cursor,
			"/api/v1/workspaces/" + other.String() + "/tasks?priority=urgent&sort=title&cursor=" + cursor,
			f.base + "?cursor=abc",
			f.base + "?cursor=zz",
			f.base + "?cursor=" + hex.EncodeToString([]byte("not json")),
			f.base + "?cursor=" + cursorOf(t, map[string]any{"version": 1, "fingerprint": fingerprint("Position"),
				"key": []string{"1"}}),
			f.base + "?cursor=" + cursorOf(t, map[string]any{"version": 1, "fingerprint": fingerprint("Position"),
				"key": []string{"x", taskID}}),
			f.base + "?cursor=" + cursorOf(t, map[string]any{"version": 2, "fingerprint": fingerprint("Position"),
				"key": []string{"1", taskID}}),
			f.base + "?sort=title&cursor=" + cursorOf(t, map[string]any{"version": 1, "fingerprint": fingerprint("Title"),
				"key": []string{"a", "nope"}}),
		} {
			status, body := f.ownerC.call("GET", path, "")
			if status != http.StatusBadRequest || body["code"] != "invalid_cursor" {
				t.Errorf("%s: %d %v", path, status, body)
			}
		}
		// The handmade fingerprint is the one the list writes: a well-formed key pages on.
		path := f.base + "?cursor=" + cursorOf(t, map[string]any{"version": 1, "fingerprint": fingerprint("Position"),
			"key": []string{"1", taskID}})
		if status, body := f.ownerC.call("GET", path, ""); status != http.StatusOK ||
			!slices.Equal(titlesOf(t, body), []string{"Banana", "Zebra"}) {
			t.Errorf("handmade cursor: %d %v", status, body)
		}
	})
}

func hashOfTree(t *testing.T, tree taskfilter.FilterGroup) string {
	t.Helper()
	fingerprint := taskFingerprint(id.ID{}, &TaskFilter{Tree: tree})
	_, rest, _ := strings.Cut(fingerprint, ":f=")
	digest, _, _ := strings.Cut(rest, ":")
	return digest
}

// The fingerprint names every part of the query in the form of Orbit 0.5.1 and hashes the tree's JSON, so cursors
// of that version keep working.
func TestReadsFingerprintMatchesRust(t *testing.T) {
	ws := id.MustParse("01900000-0000-7000-8000-000000000001")
	field := id.MustParse("01900000-0000-7000-8000-000000000002")
	tree := taskfilter.FilterGroup{Op: taskfilter.GroupAnd, Children: []taskfilter.FilterNode{
		taskfilter.Condition{Field: taskfilter.FieldAssignee, Operator: taskfilter.OpIsEmpty},
		taskfilter.Condition{Field: taskfilter.FieldText, Operator: taskfilter.OpContains, Value: "a<b"}}}
	digest := sha256.Sum256([]byte(`{"op":"and","children":[{"field":"assignee","operator":"is_empty"},` +
		`{"field":"text","operator":"contains","value":"a<b"}]}`))
	got := taskFingerprint(ws, &TaskFilter{Tree: tree, ShowCompleted: taskfilter.ShowCompletedPastWeek,
		Sort: TaskSort{Kind: SortCustomField, FieldID: field}, Order: SortDesc, ParentTaskID: &field,
		SubIssues: taskfilter.SubIssuesHidden})
	want := "tasks:w=" + ws.String() + ":f=" + hex.EncodeToString(digest[:]) + ":c=PastWeek:sort=CustomField(" +
		field.String() + "):order=Desc:p=Some(\"" + field.String() + "\"):s=Hidden"
	if got != want {
		t.Fatalf("fingerprint %s, want %s", got, want)
	}
}

// Legacy query parameters each narrow the list, assignee_id is ignored with view=mine and my_week, an empty
// search adds nothing, and each bad parameter has its own error.
func TestReadsLegacyParametersAndViews(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d3_core_reads_", func(t *testing.T, database *db.Database) {
		f := readsSetup(t, database)
		ops, opsOpen, _ := f.project(t, "Operations", "OPS", false)
		label := id.New()
		exec(t, database, "INSERT INTO labels (id, workspace_id, project_id, name, color, created_at, updated_at) "+
			"VALUES ($1, $2, $3, 'Bug', '#ff0000', $4, $5)", label, f.ws, f.eng, f.now, f.now)
		mine := f.insert(t, readTask{title: "Mine", priority: "high", position: 1})
		f.insert(t, readTask{title: "Done", status: f.done, project: f.eng, position: 2})
		labelled := f.insert(t, readTask{title: "Labelled", position: 3})
		f.insert(t, readTask{title: "Ops task", project: ops, status: opsOpen, position: 4})
		exec(t, database, "INSERT INTO task_assignees (task_id, membership_id, user_id) "+
			"SELECT $1, id, user_id FROM memberships WHERE workspace_id = $2 AND user_id = $3", mine, f.ws, f.member)
		exec(t, database, "INSERT INTO task_labels (task_id, label_id) VALUES ($1, $2)", labelled, label)
		for _, c := range []struct {
			query string
			want  []string
		}{
			{"", []string{"Mine", "Done", "Labelled", "Ops task"}},
			{"project_id=" + ops.String(), []string{"Ops task"}},
			{"status_id=" + f.done.String(), []string{"Done"}},
			{"priority=high", []string{"Mine"}},
			{"assignee_id=" + f.member.String(), []string{"Mine"}},
			{"assignee_id=" + f.owner.String(), []string{}},
			{"unassigned=true", []string{"Done", "Labelled", "Ops task"}},
			{"label_id=" + label.String(), []string{"Labelled"}},
			{"search=lab", []string{"Labelled"}},
			{"search=", []string{"Mine", "Done", "Labelled", "Ops task"}},
			{"search=eng-1", []string{"Mine"}},
			{"view=", []string{"Mine", "Done", "Labelled", "Ops task"}},
			{"view=mine", []string{}},
			{"view=mine&assignee_id=" + f.member.String(), []string{}},
			{"project_id=" + f.eng.String() + "&priority=none", []string{"Done", "Labelled"}},
		} {
			status, body := f.ownerC.call("GET", f.base+"?"+c.query, "")
			if status != http.StatusOK || !slices.Equal(titlesOf(t, body), c.want) {
				t.Errorf("%s: %d %v, want %v", c.query, status, body, c.want)
			}
		}
		if status, body := f.memberC.call("GET", f.base+"?view=mine&assignee_id="+f.owner.String(), ""); status != http.StatusOK ||
			!slices.Equal(titlesOf(t, body), []string{"Mine"}) {
			t.Errorf("member mine: %d %v", status, body)
		}
		for _, c := range []struct {
			query  string
			status int
			detail string
		}{
			{"view=everything", 422, "view"},
			{"sort=random", 422, "sort"},
			{"order=up", 422, "order"},
			{"priority=huge", 422, "priority"},
			{"search=" + strings.Repeat("x", 201), 422, "search"},
			{"project_id=nope&sort=random", 404, ""},
			{"label_id=nope", 404, ""},
			{"limit=-1", 400, ""},
			{"unassigned=1", 400, ""},
			{"bogus=1", 400, ""},
		} {
			status, body := f.ownerC.call("GET", f.base+"?"+c.query, "")
			if status != c.status || (c.detail != "" && body["detail"] != c.detail) {
				t.Errorf("%s: %d %v", c.query, status, body)
			}
		}
	})
}

// A query with a custom-field sort pages by the field's value with tasks without one last in both directions,
// for numbers, texts and options.
func TestReadsQuerySortsByCustomFieldsAcrossPages(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d3_core_reads_", func(t *testing.T, database *db.Database) {
		f := readsSetup(t, database)
		number, text, choice := id.New(), id.New(), id.New()
		for _, field := range []struct {
			id            id.ID
			kind, options string
		}{{number, "number", "[]"}, {text, "text", "[]"},
			{choice, "select", `[{"id":"y","name":"Y","color":"#000000"},{"id":"x","name":"X","color":"#000000"}]`}} {
			exec(t, database, "INSERT INTO task_fields (id, workspace_id, name, kind, options_json, version, created_at, "+
				"updated_at) VALUES ($1, $2, $3, $4, $5, 0, $6, $7)", field.id, f.ws, field.kind, field.kind,
				field.options, f.now, f.now)
		}
		values := map[string][3]string{
			"Zebra": {"2.5", `"beta"`, `"x"`}, "apple": {"10", `"Alpha"`, ""}, "Banana": {"", "", `"y"`},
			"A": {"2.5", `"alpha"`, ""}, "AA": {"-1", "", `"x"`},
		}
		for _, title := range []string{"Zebra", "apple", "Banana", "A", "AA"} {
			taskID := f.insert(t, readTask{title: title})
			for i, field := range []id.ID{number, text, choice} {
				if value := values[title][i]; value != "" {
					exec(t, database, "INSERT INTO task_field_values (task_id, field_id, value_json, updated_at) "+
						"VALUES ($1, $2, $3, $4)", taskID, field, value, f.now)
				}
			}
		}
		for _, c := range []struct {
			field     id.ID
			direction string
			want      []string
		}{
			{number, "asc", []string{"AA", "Zebra", "A", "apple", "Banana"}},
			{number, "desc", []string{"apple", "A", "Zebra", "AA", "Banana"}},
			{text, "asc", []string{"apple", "A", "Zebra", "Banana", "AA"}},
			{text, "desc", []string{"Zebra", "A", "apple", "AA", "Banana"}},
			{choice, "asc", []string{"Banana", "Zebra", "AA", "apple", "A"}},
			{choice, "desc", []string{"AA", "Zebra", "Banana", "A", "apple"}},
		} {
			got := allPages(t, f.ownerC, func(cursor string) (int, map[string]any) {
				body := map[string]any{"filter": map[string]any{"op": "and", "children": []any{}},
					"order_by": "custom_field", "order_direction": c.direction, "order_field_id": c.field.String(),
					"show_completed": "all", "limit": 1}
				if cursor != "" {
					body["cursor"] = cursor
				}
				encoded, _ := json.Marshal(body)
				return f.ownerC.call("POST", f.base+"/query", string(encoded))
			})
			if !slices.Equal(got, c.want) {
				t.Errorf("%s %s: %v, want %v", c.field, c.direction, got, c.want)
			}
		}
		// A key that does not parse as the field's type is a bad cursor.
		filter := TaskFilter{Tree: taskfilter.FilterGroup{Op: taskfilter.GroupAnd, Children: []taskfilter.FilterNode{}},
			ShowCompleted: taskfilter.ShowCompletedAll, Sort: TaskSort{Kind: SortCustomField, FieldID: number},
			Order: SortAsc, SubIssues: taskfilter.SubIssuesNested}
		fingerprint := taskFingerprint(f.ws, &filter)
		for _, key := range [][]string{{"1", "0x1p3", id.New().String()}, {"1", "inf", id.New().String()},
			{"2", "", id.New().String()}, {"1", "1", id.New().String(), "x"}} {
			value := cursorOf(t, map[string]any{"version": 1, "fingerprint": fingerprint, "key": key})
			if _, err := NewStore(database).Tasks(t.Context(), f.ws, f.owner, &filter, &value, 10, f.now); err != ErrInvalidCursor {
				t.Errorf("%v: %v", key, err)
			}
		}
	})
}

// POST /tasks/query: a filter that does not parse or does not fit its field is 422 invalid_filter with the
// path of the bad node; a body that does not decode is 400 before the session is checked.
func TestReadsQueryRejectsInvalidFilters(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d3_core_reads_", func(t *testing.T, database *db.Database) {
		f := readsSetup(t, database)
		number := id.New()
		exec(t, database, "INSERT INTO task_fields (id, workspace_id, name, kind, options_json, version, created_at, "+
			"updated_at) VALUES ($1, $2, 'Points', 'number', '[]', 0, $3, $4)", number, f.ws, f.now, f.now)
		invalidOp := taskfilter.OpContains
		if slices.Contains(taskfilter.CustomOperators(taskfilter.KindNumber), invalidOp) {
			t.Fatal("contains fits number fields")
		}
		rest := `,"order_by":"manual","order_direction":"asc","show_completed":"all"}`
		for _, c := range []struct {
			body, path string
		}{
			{`{"filter":null` + rest, "filter"},
			{`{"filter":[]` + rest, "filter"},
			{`{"filter":{"op":"and","children":[{"field":"priority","operator":"is","value":["huge"]}]}` + rest,
				"filter.children[0].value[0]"},
			{`{"filter":{"op":"and","children":[{"field":"custom_field","field_id":"` + number.String() +
				`","operator":"` + string(invalidOp) + `","value":"x"}]}` + rest, "filter.children[0].operator"},
		} {
			status, body := f.ownerC.call("POST", f.base+"/query", c.body)
			if status != http.StatusUnprocessableEntity || body["code"] != "invalid_filter" ||
				!strings.HasPrefix(body["path"].(string), "filter") {
				t.Errorf("%s: %d %v", c.body, status, body)
			}
		}
		empty := `{"filter":{"op":"and","children":[]}`
		for _, body := range []string{
			`{"order_by":"manual","order_direction":"asc","show_completed":"all"}`,
			empty + `,"order_by":"random","order_direction":"asc","show_completed":"all"}`,
			empty + `,"order_by":"manual","order_direction":"asc","show_completed":"all","sub_issues":null}`,
			empty + `,"order_by":"manual","order_direction":"asc","show_completed":"never"}`,
			empty + `,"order_by":"manual","order_direction":"asc","show_completed":"all","limit":-1}`,
			empty + `,"order_by":"manual","order_direction":"asc","show_completed":"all","extra":1}`,
		} {
			if status, decoded := (readsClient{t: t, router: f.ownerC.router}).call("POST", f.base+"/query", body); status != http.StatusBadRequest {
				t.Errorf("%s: %d %v", body, status, decoded)
			}
		}
		if status, body := f.ownerC.call("POST", f.base+"/query", empty+
			`,"order_by":"custom_field","order_direction":"asc","show_completed":"all"}`); status != 422 ||
			body["detail"] != "order_field_id" {
			t.Errorf("custom sort without field: %d %v", status, body)
		}
		if status, _ := f.ownerC.call("POST", f.base+"/query", empty+
			`,"order_by":"manual","order_direction":"asc","show_completed":"all","parent_task_id":"nope"}`); status != 404 {
			t.Errorf("bad parent: %d", status)
		}
		if status, _ := (readsClient{t: t, router: f.ownerC.router}).call("POST", f.base+"/query", empty+rest); status != 401 {
			t.Errorf("no session: %d", status)
		}
	})
}

// Members see no task of a private project they are not in, and sub_issues hidden lists only tasks without a
// visible parent: a sub-issue under a parent the reader cannot see lists as top-level.
func TestReadsQueryHidesSubIssuesAndPrivateProjects(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d3_core_reads_", func(t *testing.T, database *db.Database) {
		f := readsSetup(t, database)
		parent := f.insert(t, readTask{title: "Parent", position: 1})
		f.insert(t, readTask{title: "Child", position: 2, parent: &parent})
		secret := f.insert(t, readTask{title: "Secret", project: f.sec, status: f.secOpen, position: 3})
		f.insert(t, readTask{title: "Orphan", position: 4, parent: &secret})
		trashed := f.insert(t, readTask{title: "Trashed parent", position: 5, delete: f.now.Int64()})
		f.insert(t, readTask{title: "Under trash", position: 6, parent: &trashed})
		query := func(c readsClient, subIssues string) []string {
			status, body := c.call("POST", f.base+"/query", `{"filter":{"op":"and","children":[]},"order_by":"manual",`+
				`"order_direction":"asc","show_completed":"all","sub_issues":"`+subIssues+`"}`)
			if status != http.StatusOK {
				t.Fatalf("query: %d %v", status, body)
			}
			return titlesOf(t, body)
		}
		for _, c := range []struct {
			client    readsClient
			subIssues string
			want      []string
		}{
			{f.ownerC, "nested", []string{"Parent", "Child", "Secret", "Orphan", "Under trash"}},
			{f.ownerC, "hidden", []string{"Parent", "Secret", "Under trash"}},
			{f.memberC, "flat", []string{"Parent", "Child", "Orphan", "Under trash"}},
			{f.memberC, "hidden", []string{"Parent", "Orphan", "Under trash"}},
		} {
			if got := query(c.client, c.subIssues); !slices.Equal(got, c.want) {
				t.Errorf("%s: %v, want %v", c.subIssues, got, c.want)
			}
		}
		status, body := f.ownerC.call("POST", f.base+"/query", `{"filter":{"op":"and","children":[]},"order_by":"manual",`+
			`"order_direction":"asc","show_completed":"all","parent_task_id":"`+parent.String()+`"}`)
		if status != http.StatusOK || !slices.Equal(titlesOf(t, body), []string{"Child"}) {
			t.Errorf("parent_task_id: %d %v", status, body)
		}
		for _, c := range []readsClient{f.outsiderC} {
			if status, body := c.call("GET", f.base, ""); status != http.StatusNotFound || body["code"] != "task_resource_not_found" {
				t.Errorf("no access: %d %v", status, body)
			}
		}
		if status, _ := (readsClient{t: t, router: f.ownerC.router}).call("GET", f.base, ""); status != http.StatusUnauthorized {
			t.Errorf("no session: %d", status)
		}
		if status, _ := f.ownerC.call("GET", "/api/v1/workspaces/nope/tasks", ""); status != http.StatusNotFound {
			t.Errorf("bad workspace: %d", status)
		}
	})
}
