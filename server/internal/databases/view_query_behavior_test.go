package databases

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// POST …/query: pages of a view's rows, filtered, searched, grouped and sorted on the server.

// vqBody is body as JSON.
func vqBody(t *testing.T, body map[string]any) string {
	t.Helper()
	text, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

func vqQuery(c *client, database id.ID, body map[string]any) scObject {
	c.t.Helper()
	return c.must(200, "POST", "databases/"+database.String()+"/query", vqBody(c.t, body)).(scObject)
}

// vqSeed is a database with a number, a select, a date and a checkbox property, and five rows:
//
//	title  Score  Priority  Due         Done
//	Alpha  3      High      2026-11-02  yes
//	Beta   1      Low       2026-11-20
//	Gamma  5      High      -
//	Delta  2      -         2026-12-05  yes
//	Write  4      Low       2026-11-10
type vqSeed struct {
	c                          *client
	f                          *fixture
	score, priority, due, done string
	high, low                  string
	rows                       map[string]string // row ids by title
}

func newVQSeed(t *testing.T, database *db.Database) *vqSeed {
	t.Helper()
	f := newFixture(t, database)
	c := f.http(t, f.owner)
	s := &vqSeed{c: c, f: f, rows: map[string]string{}}
	s.score = scAddProperty(c, f.database, `{"name": "Score", "type": "number"}`)["id"].(string)
	priority := scAddProperty(c, f.database,
		`{"name": "Priority", "type": "select", "config": {"options": [{"name": "High"}, {"name": "Low"}]}}`)
	s.priority = priority["id"].(string)
	s.high, s.low = scOption(priority, "High"), scOption(priority, "Low")
	s.due = scAddProperty(c, f.database, `{"name": "Due", "type": "date"}`)["id"].(string)
	s.done = scAddProperty(c, f.database, `{"name": "Done", "type": "checkbox"}`)["id"].(string)
	for _, row := range []struct {
		title    string
		score    int
		priority string
		due      string
		done     bool
	}{
		{"Alpha", 3, s.high, "2026-11-02", true},
		{"Beta", 1, s.low, "2026-11-20", false},
		{"Gamma", 5, s.high, "", false},
		{"Delta", 2, "", "2026-12-05", true},
		{"Write", 4, s.low, "2026-11-10", false},
	} {
		values := map[string]any{s.score: row.score, s.done: row.done}
		if row.priority != "" {
			values[s.priority] = row.priority
		}
		if row.due != "" {
			values[s.due] = map[string]any{"start": row.due}
		}
		created := scAddRow(c, f.database, vqBody(t, map[string]any{"title": row.title, "values": values}))
		s.rows[row.title] = created["id"].(string)
	}
	return s
}

func (s *vqSeed) query(body map[string]any) scObject {
	s.c.t.Helper()
	return vqQuery(s.c, s.f.database, body)
}

func (s *vqSeed) byScore(direction string) map[string]any {
	return map[string]any{"sorts": []any{map[string]any{"property_id": s.score, "direction": direction}}}
}

func TestQueryPagesEveryRowOnceInSortOrderAcrossEdits(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newVQSeed(t, database)
		first := s.query(map[string]any{"config": s.byScore("desc"), "limit": 2})
		if got := scNames(first["rows"]); !slices.Equal(got, []string{"Gamma", "Write"}) {
			t.Fatalf("first page %v", got)
		}
		if first["total"] != 5.0 || first["next_cursor"] == nil {
			t.Fatalf("first page total %v cursor %v", first["total"], first["next_cursor"])
		}
		// Gamma, already read, drops to the bottom: the next pages neither repeat it nor skip a row.
		if status, body := scSetValues(s.c, s.f.database, s.rows["Gamma"], `{"`+s.score+`": 0}`); status != 200 {
			t.Fatalf("edit %d %v", status, body)
		}
		var rest []string
		cursor := first["next_cursor"]
		for cursor != nil {
			page := s.query(map[string]any{"config": s.byScore("desc"), "limit": 2, "cursor": cursor})
			rest = append(rest, scNames(page["rows"])...)
			cursor = page["next_cursor"]
		}
		if !slices.Equal(rest, []string{"Alpha", "Delta", "Beta", "Gamma"}) {
			t.Fatalf("later pages %v", rest)
		}
		// Without a view or config: every row in manual order.
		all := s.query(map[string]any{})
		if got := scNames(all["rows"]); !slices.Equal(got, []string{"Alpha", "Beta", "Gamma", "Delta", "Write"}) {
			t.Fatalf("manual order %v", got)
		}
		if all["next_cursor"] != nil || all["related_pages"] == nil {
			t.Fatalf("one page %v", all)
		}
	})
}

func TestQueryRefusesAForeignOrBrokenCursorAndBadInput(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newVQSeed(t, database)
		path := "databases/" + s.f.database.String() + "/query"
		cursor := s.query(map[string]any{"config": s.byScore("asc"), "limit": 2})["next_cursor"].(string)
		for name, body := range map[string]map[string]any{
			"another sort":   {"config": s.byScore("desc"), "limit": 2, "cursor": cursor},
			"a search":       {"config": s.byScore("asc"), "search": "a", "cursor": cursor},
			"another zone":   {"config": s.byScore("asc"), "tz": "Europe/Budapest", "cursor": cursor},
			"a saved view":   {"view_id": s.f.view.String(), "cursor": cursor},
			"not base64":     {"config": s.byScore("asc"), "cursor": "%%%"},
			"not a cursor":   {"config": s.byScore("asc"), "cursor": "eyJ2IjoxfQ"},
			"over the limit": {"config": s.byScore("asc"), "cursor": strings.Repeat("a", 8_193)},
		} {
			status, response := s.c.call("POST", path, vqBody(t, body))
			scExpect(t, name, status, response, 400, "code", "invalid_cursor")
		}
		// The same query with another limit continues.
		page := s.query(map[string]any{"config": s.byScore("asc"), "limit": 10, "cursor": cursor})
		if got := scNames(page["rows"]); !slices.Equal(got, []string{"Alpha", "Write", "Gamma"}) {
			t.Fatalf("continued %v", got)
		}
		for name, c := range map[string]struct {
			body   map[string]any
			status int
			code   string
		}{
			"limit 0":        {map[string]any{"limit": 0}, 422, "validation_failed"},
			"limit 201":      {map[string]any{"limit": 201}, 422, "validation_failed"},
			"unknown view":   {map[string]any{"view_id": id.New().String()}, 404, "database_view_not_found"},
			"unknown link":   {map[string]any{"link_id": id.New().String()}, 404, "database_link_not_found"},
			"bad zone":       {map[string]any{"tz": "Mars/Olympus"}, 422, "validation_failed"},
			"unknown field":  {map[string]any{"rows": 1}, 400, "invalid_request"},
			"group, no key":  {map[string]any{"group": map[string]any{}}, 400, "invalid_request"},
			"long search":    {map[string]any{"search": strings.Repeat("a", 201)}, 422, "validation_failed"},
			"range on table": {map[string]any{"range": map[string]any{"from": "2026-11-01", "to": "2026-11-30"}}, 422, "validation_failed"},
		} {
			status, response := s.c.call("POST", path, vqBody(t, c.body))
			scExpect(t, name, status, response, c.status, "code", c.code)
		}
		stranger := testdb.User(t, database, "stranger@example.com")
		status, response := s.f.http(t, stranger).call("POST", path, `{}`)
		scExpect(t, "a non-member", status, response, 404, "code", "page_not_found")
	})
}

func TestQuerySearchesTheTitleAndShownProperties(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newVQSeed(t, database)
		for term, want := range map[string][]string{
			"  WRITE ": {"Write"},
			"low":      {"Beta", "Write"},
			"2026-11":  {"Alpha", "Beta", "Write"},
			"5":        {"Gamma", "Delta"}, // Gamma's score, Delta's due day 2026-12-05
			"nothing":  {},
		} {
			page := s.query(map[string]any{"search": term})
			if got := scNames(page["rows"]); !slices.Equal(got, want) || page["total"] != float64(len(want)) {
				t.Fatalf("search %q: %v total %v", term, got, page["total"])
			}
		}
		// A hidden column is not searched.
		config := map[string]any{"columns": []any{map[string]any{"property_id": s.priority, "hidden": true}}}
		if got := scNames(s.query(map[string]any{"search": "low", "config": config})["rows"]); len(got) != 0 {
			t.Fatalf("hidden column %v", got)
		}
	})
}

func TestQueryCountsBoardGroupsAndPagesOneColumn(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newVQSeed(t, database)
		view := s.c.must(201, "POST", "databases/"+s.f.database.String()+"/views",
			vqBody(t, map[string]any{"name": "Board", "type": "board",
				"config": map[string]any{"group_by": s.priority, "sub_group_by": s.done}})).(scObject)
		viewID := view["id"].(string)
		first := s.query(map[string]any{"view_id": viewID})
		scEqual(t, "groups", first["groups"], `[{"key": null, "count": 1, "hidden": false},
			{"key": "`+s.high+`", "count": 2, "hidden": false}, {"key": "`+s.low+`", "count": 2, "hidden": false}]`)
		lanes := scList(first["lanes"])
		if len(lanes) != 2 || lanes[0].(scObject)["key"] != "false" || lanes[1].(scObject)["count"] != 2.0 {
			t.Fatalf("lanes %v", lanes)
		}
		column := s.query(map[string]any{"view_id": viewID, "group": map[string]any{"key": s.high}})
		if got := scNames(column["rows"]); !slices.Equal(got, []string{"Alpha", "Gamma"}) || column["groups"] != nil {
			t.Fatalf("High column %v, groups %v", got, column["groups"])
		}
		lane := s.query(map[string]any{"view_id": viewID, "group": map[string]any{"key": s.high, "lane": "true"}})
		if got := scNames(lane["rows"]); !slices.Equal(got, []string{"Alpha"}) {
			t.Fatalf("High, done lane %v", got)
		}
		empty := s.query(map[string]any{"view_id": viewID, "group": map[string]any{"key": nil}})
		if got := scNames(empty["rows"]); !slices.Equal(got, []string{"Delta"}) {
			t.Fatalf("No Priority column %v", got)
		}
		path := "databases/" + s.f.database.String() + "/query"
		for name, c := range map[string]struct {
			body  map[string]any
			field string
		}{
			"unknown option": {map[string]any{"view_id": viewID, "group": map[string]any{"key": "nope"}}, "group.key"},
			"bad lane":       {map[string]any{"view_id": viewID, "group": map[string]any{"key": nil, "lane": "maybe"}}, "group.lane"},
			"a table":        {map[string]any{"group": map[string]any{"key": nil}}, "group"},
		} {
			status, response := s.c.call("POST", path, vqBody(t, c.body))
			scExpect(t, name, status, response, 422, "detail", c.field)
		}
	})
}

func TestQueryReturnsFooterCalculationsOnTheFirstPage(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newVQSeed(t, database)
		config := s.byScore("asc")
		config["calculations"] = map[string]any{s.score: "sum", s.done: "percent_checked", s.due: "earliest_date"}
		config["filter"] = map[string]any{"op": "and", "children": []any{
			map[string]any{"property_id": s.score, "operator": ">", "value": 1}}}
		first := s.query(map[string]any{"config": config, "limit": 2})
		scEqual(t, "calculations", first["calculations"], `{"`+s.score+`": {"raw": 14},
			"`+s.done+`": {"raw": 50}, "`+s.due+`": {"raw": 1793577600000, "date": "2026-11-02"}}`)
		next := s.query(map[string]any{"config": config, "limit": 2, "cursor": first["next_cursor"]})
		if next["calculations"] != nil {
			t.Fatalf("a later page has no footer: %v", next["calculations"])
		}
	})
}

func TestQueryKeepsTheRowsOfACalendarWindowOrTheUndatedOnes(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newVQSeed(t, database)
		calendar := s.c.must(201, "POST", "databases/"+s.f.database.String()+"/views",
			vqBody(t, map[string]any{"name": "Calendar", "type": "calendar",
				"config": map[string]any{"date_property_id": s.due}})).(scObject)["id"].(string)
		november := map[string]any{"from": "2026-11-01", "to": "2026-11-15"}
		window := s.query(map[string]any{"view_id": calendar, "range": november})
		if got := scNames(window["rows"]); !slices.Equal(got, []string{"Alpha", "Write"}) {
			t.Fatalf("window %v", got)
		}
		undated := s.query(map[string]any{"view_id": calendar, "undated": true})
		if got := scNames(undated["rows"]); !slices.Equal(got, []string{"Gamma"}) {
			t.Fatalf("undated %v", got)
		}
		timeline := s.c.must(201, "POST", "databases/"+s.f.database.String()+"/views",
			vqBody(t, map[string]any{"name": "Timeline", "type": "timeline",
				"config": map[string]any{"start_property_id": s.due}})).(scObject)["id"].(string)
		bars := s.query(map[string]any{"view_id": timeline, "range": november})
		scEqual(t, "bounds", bars["bounds"], `{"start": "2026-11-02", "end": "2026-12-05"}`)
		path := "databases/" + s.f.database.String() + "/query"
		for name, body := range map[string]map[string]any{
			"range and undated": {"view_id": calendar, "range": november, "undated": true},
			"to before from":    {"view_id": calendar, "range": map[string]any{"from": "2026-11-02", "to": "2026-11-01"}},
			"too long":          {"view_id": calendar, "range": map[string]any{"from": "2016-01-01", "to": "2026-11-01"}},
			"a time":            {"view_id": calendar, "range": map[string]any{"from": "2026-11-01T10:00:00Z", "to": "2026-11-02"}},
		} {
			status, response := s.c.call("POST", path, vqBody(t, body))
			scExpect(t, name, status, response, 422, "detail", "range")
		}
	})
}

func TestGetDatabaseCountsItsLiveRowsAndSendsNoRows(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newVQSeed(t, database)
		path := "databases/" + s.f.database.String()
		s.c.must(201, "POST", path+"/templates", `{"name": "Bug"}`)
		s.c.must(204, "POST", path+"/rows/trash", `{"row_ids": ["`+s.rows["Beta"]+`"]}`)
		detail := s.c.must(200, "GET", path, "").(scObject)
		if _, ok := detail["rows"]; ok {
			t.Fatal("GET sends no rows")
		}
		if detail["database"].(scObject)["row_count"] != 4.0 || len(scList(detail["templates"])) != 1 {
			t.Fatalf("row_count %v, templates %v", detail["database"], detail["templates"])
		}
		if len(scList(detail["properties"])) != 6 || len(scList(detail["views"])) != 1 {
			t.Fatalf("properties %v, views %v", detail["properties"], detail["views"])
		}
	})
}

func TestGetRowReadsOneLiveRowOfTheDatabase(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newVQSeed(t, database)
		path := "databases/" + s.f.database.String()
		got := s.c.must(200, "GET", path+"/rows/"+s.rows["Alpha"]+"?tz=Europe/Budapest", "").(scObject)
		row := got["row"].(scObject)
		if row["title"] != "Alpha" || row["values"].(scObject)[s.score] != 3.0 {
			t.Fatalf("row %v", got)
		}
		template := s.c.must(201, "POST", path+"/templates", `{"name": "Bug"}`).(scObject)["id"].(string)
		s.c.must(204, "POST", path+"/rows/trash", `{"row_ids": ["`+s.rows["Beta"]+`"]}`)
		other, _, _, _ := s.f.databasePage(t, "Other DB")
		elsewhere := scAddRow(s.c, other, `{"title": "Elsewhere"}`)["id"].(string)
		for name, rowID := range map[string]string{
			"a trashed row":             s.rows["Beta"],
			"a template":                template,
			"a row of another database": elsewhere,
			"an unknown row":            id.New().String(),
			"not an id":                 "nope",
		} {
			status, body := s.c.call("GET", path+"/rows/"+rowID, "")
			scExpect(t, name, status, body, 404, "code", "page_not_found")
		}
		stranger := testdb.User(t, database, "stranger@example.com")
		status, body := s.f.http(t, stranger).call("GET", path+"/rows/"+s.rows["Alpha"], "")
		scExpect(t, "a non-member", status, body, 404, "code", "page_not_found")
		status, body = s.c.call("GET", path+"/rows/"+s.rows["Alpha"]+"?link="+id.New().String(), "")
		scExpect(t, "an unknown link", status, body, 404, "code", "database_link_not_found")
	})
}

func TestQueryRefusesACursorAfterASortedPropertyChangesType(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newVQSeed(t, database)
		cursor := s.query(map[string]any{"config": s.byScore("asc"), "limit": 2})["next_cursor"].(string)
		s.c.must(200, "PATCH", "databases/"+s.f.database.String()+"/properties/"+s.score, `{"type": "text"}`)
		status, response := s.c.call("POST", "databases/"+s.f.database.String()+"/query",
			vqBody(t, map[string]any{"config": s.byScore("asc"), "limit": 2, "cursor": cursor}))
		scExpect(t, "retyped sort", status, response, 400, "code", "invalid_cursor")
	})
}

func TestQueryPagesRowsSortedByLongTextsOnce(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		notes := scAddProperty(c, f.database, `{"name": "Notes", "type": "text"}`)["id"].(string)
		long := strings.Repeat("<x", 4_500)
		// Rows in manual order with the text each holds; C and A share their first 9,000 characters.
		var titles []string
		for _, row := range []struct{ title, text string }{
			{"C", "b" + long + "2"}, {"D", "c" + long}, {"A", "b" + long + "1"}, {"B", "a" + long}, {"E", "d" + long},
		} {
			scAddRow(c, f.database, vqBody(t, map[string]any{"title": row.title,
				"values": map[string]any{notes: row.text}}))
			titles = append(titles, row.title)
		}
		config := map[string]any{"sorts": []any{map[string]any{"property_id": notes, "direction": "asc"}}}
		var got []string
		var cursor any
		for pages := 0; pages == 0 || cursor != nil; pages++ {
			if pages > len(titles) {
				t.Fatalf("no last page after %v", got)
			}
			page := vqQuery(c, f.database, map[string]any{"config": config, "limit": 2, "cursor": cursor})
			got = append(got, scNames(page["rows"])...)
			cursor = page["next_cursor"]
		}
		// Texts compare by their first 64 characters, so C and A keep the manual order.
		if !slices.Equal(got, []string{"B", "C", "A", "D", "E"}) {
			t.Fatalf("pages %v", got)
		}
	})
}

func TestCursorOfTheLongestKeysFitsTheLimit(t *testing.T) {
	order := make([]int, MaxCellItems)
	for i := range order {
		order[i] = MaxOptions - 1
	}
	// json escapes "<" as <: the longest text key in a cursor.
	for name, key := range map[string]*sortKey{"text": textKey(strings.Repeat("<", MaxTextChars)),
		"multi-select": {kind: keyOrder, order: order}, "number": {kind: keyNumber, number: -1.2345678901234567e-300}} {
		keys := make([]*sortKey, MaxSorts)
		for i := range keys {
			keys[i] = key
		}
		text, err := encodeCursor(queryHash(FilterGroup{}, nil, nil, nil, nil, "UTC", nil),
			RowKey{Keys: keys, Position: -1 << 63, ID: id.New()})
		if err != nil {
			t.Fatal(err)
		}
		if len(text) > maxCursorChars {
			t.Fatalf("%s keys: a cursor of %d characters", name, len(text))
		}
		if _, err := decodeCursor(&text, queryHash(FilterGroup{}, nil, nil, nil, nil, "UTC", nil)); err != nil {
			t.Fatalf("%s keys: %v", name, err)
		}
	}
}
