package databases

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// The schema, value, row-limit, lock, duplicate and trash cases. Their assertions are on the JSON the routes
// send, so most go through the routes.

type scObject = map[string]any

// scJSON decodes text as the client decodes a response body (numbers are float64).
func scJSON(t *testing.T, text string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return value
}

func scEqual(t *testing.T, what string, got any, want string) {
	t.Helper()
	if expected := scJSON(t, want); !reflect.DeepEqual(got, expected) {
		gotText, _ := json.Marshal(got)
		wantText, _ := json.Marshal(expected)
		t.Fatalf("%s\n got %s\nwant %s", what, gotText, wantText)
	}
}

func scGet(c *client, database id.ID) scObject {
	c.t.Helper()
	return c.getRows(database)
}

func scList(value any) []any {
	list, _ := value.([]any)
	return list
}

func scProperty(detail scObject, name string) scObject {
	for _, property := range scList(detail["properties"]) {
		if property.(scObject)["name"] == name {
			return property.(scObject)
		}
	}
	panic("no property " + name)
}

func scOption(property scObject, name string) string {
	for _, option := range scList(property["config"].(scObject)["options"]) {
		if option.(scObject)["name"] == name {
			return option.(scObject)["id"].(string)
		}
	}
	panic("no option " + name)
}

// scNames is each item's name, else its title.
func scNames(items any) []string {
	out := []string{}
	for _, item := range scList(items) {
		object := item.(scObject)
		if name, ok := object["name"].(string); ok {
			out = append(out, name)
		} else {
			out = append(out, object["title"].(string))
		}
	}
	return out
}

func scRow(detail scObject, rowID string) scObject {
	for _, row := range scList(detail["rows"]) {
		if row.(scObject)["id"] == rowID {
			return row.(scObject)
		}
	}
	panic("no row " + rowID)
}

func scCode(body any) any {
	if object, ok := body.(scObject); ok {
		return object["code"]
	}
	return nil
}

func scDetail(body any) any {
	if object, ok := body.(scObject); ok {
		return object["detail"]
	}
	return nil
}

func scExpect(t *testing.T, what string, status int, body any, wantStatus int, key, want string) {
	t.Helper()
	got := scCode(body)
	if key == "detail" {
		got = scDetail(body)
	}
	if status != wantStatus || got != want {
		t.Fatalf("%s: %d %v, want %d %s=%s", what, status, body, wantStatus, key, want)
	}
}

func scAddRow(c *client, database id.ID, body string) scObject {
	c.t.Helper()
	return c.must(201, "POST", "databases/"+database.String()+"/rows", body).(scObject)
}

func scAddProperty(c *client, database id.ID, body string) scObject {
	c.t.Helper()
	return c.must(201, "POST", "databases/"+database.String()+"/properties", body).(scObject)
}

func scSetValues(c *client, database id.ID, row, body string) (int, any) {
	c.t.Helper()
	return c.call("PATCH", "databases/"+database.String()+"/rows/"+row+"/values", body)
}

// scSeedRows is seed_rows: count live rows inserted with SQL (the API would take minutes).
func scSeedRows(t *testing.T, f *fixture, database id.ID, count int) []id.ID {
	t.Helper()
	ctx := context.Background()
	tx, err := f.db.Pool().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	now := timestamp.Now()
	ids := make([]id.ID, 0, count)
	for position := range count {
		row := id.New()
		if _, err := tx.ExecContext(ctx, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, title, "+
			"position, creator_id, updated_by, created_at, updated_at) VALUES ($1, $2, $3, $4, 'Row', $5, $6, $7, $8, $9)",
			row, f.workspace, database, f.teamspace, int64(position), f.owner, f.owner, now, now); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, row)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// scPage inserts a live page (kind "page" or "database", no schema) under parent (nil: top level).
func scPage(t *testing.T, f *fixture, kind, title string, parent *id.ID, position int64) id.ID {
	t.Helper()
	page := id.New()
	now := timestamp.Now()
	f.exec(t, "INSERT INTO pages (id, workspace_id, parent_id, title, content_json, content_text, position, "+
		"creator_id, updated_by, version, created_at, updated_at, teamspace_id, full_width, kind, property_text) "+
		"VALUES ($1, $2, $3, $4, '[]', '', $5, $6, $7, 0, $8, $9, $10, 0, $11, '')",
		page, f.workspace, parent, title, position, f.owner, f.owner, now, now, f.teamspace, kind)
	return page
}

func scCount(t *testing.T, f *fixture, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := f.db.Pool().QueryRowContext(context.Background(), query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestANewDatabaseHasATitleTagsAndOneTableViewAndNoBody(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		detail := scGet(c, f.database)
		meta := detail["database"].(scObject)
		if meta["title"] != "Tasks DB" || meta["row_count"] != 0.0 || meta["locked"] != false {
			t.Fatalf("database %v", meta)
		}
		var properties []string
		for _, property := range scList(detail["properties"]) {
			p := property.(scObject)
			properties = append(properties, fmt.Sprintf("%s %s %v", p["name"], p["type"], p["position"]))
		}
		if !slices.Equal(properties, []string{"Name title 0", "Tags multi_select 1"}) {
			t.Fatalf("properties %v", properties)
		}
		scEqual(t, "Tags config", scProperty(detail, "Tags")["config"], `{"options": []}`)
		views := scList(detail["views"])
		if len(views) != 1 || views[0].(scObject)["name"] != "Table" || views[0].(scObject)["type"] != "table" {
			t.Fatalf("views %v", views)
		}
		scEqual(t, "view config", views[0].(scObject)["config"], `{"columns": [
			{"property_id": "`+f.title.String()+`", "width": 280, "hidden": false},
			{"property_id": "`+f.tags.String()+`", "width": 200, "hidden": false}],
			"sorts": [], "filter": {"op": "and", "children": []}, "wrap_cells": false}`)
		scEqual(t, "rows", detail["rows"], `[]`)

		// A plain page is not a database.
		plain := scPage(t, f, "page", "Plain", nil, 1)
		status, body := c.call("GET", "databases/"+plain.String(), "")
		scExpect(t, "plain page", status, body, 404, "code", "page_not_found")
	})
}

func TestValuesAreCheckedAgainstEachPropertyType(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		db := f.database
		ids := map[string]string{}
		for _, p := range [][2]string{{"Notes", "text"}, {"Score", "number"}, {"Stage", "select"},
			{"Status", "status"}, {"Due", "date"}, {"Owner", "person"}, {"Done", "checkbox"}, {"Link", "url"},
			{"Created", "created_time"}} {
			config := "null"
			if p[1] == "select" {
				config = `{"options": [{"id": "s1", "name": "One", "color": "blue"}]}`
			}
			created := scAddProperty(c, db, fmt.Sprintf(`{"name": %q, "type": %q, "config": %s}`, p[0], p[1], config))
			ids[p[0]] = created["id"].(string)
		}
		detail := scGet(c, db)
		status := scProperty(detail, "Status")
		var groups []string
		for _, option := range scList(status["config"].(scObject)["options"]) {
			o := option.(scObject)
			groups = append(groups, fmt.Sprint(o["name"], "/", o["group"]))
		}
		if !slices.Equal(groups, []string{"Not started/todo", "In progress/in_progress", "Done/done"}) {
			t.Fatalf("status options %v", groups)
		}
		done := scOption(status, "Done")
		tags, name := f.tags.String(), f.title.String()
		// A view lists every property, the new ones appended.
		columns := scList(scList(detail["views"])[0].(scObject)["config"].(scObject)["columns"])
		if len(columns) != 11 {
			t.Fatalf("columns %v", columns)
		}

		row := scAddRow(c, db, `{"title": "Task"}`)
		scEqual(t, "new row values", row["values"], `{}`)
		rowID := row["id"].(string)
		people := fmt.Sprintf(`[%q, %q]`, f.member, f.owner)
		code, updated := scSetValues(c, db, rowID, fmt.Sprintf(`{%q: "plain text", %q: 12.5, %q: "s1", %q: %q,
			%q: {"start": "2026-11-09T14:00Z", "end": "2026-11-10T09:30:00Z"}, %q: %s, %q: true,
			%q: "https://example.com/a?b=c"}`, ids["Notes"], ids["Score"], ids["Stage"], ids["Status"], done,
			ids["Due"], ids["Owner"], people, ids["Done"], ids["Link"]))
		if code != 200 {
			t.Fatalf("set values: %d %v", code, updated)
		}
		scEqual(t, "values", updated.(scObject)["values"], fmt.Sprintf(`{%q: "plain text", %q: 12.5, %q: "s1",
			%q: %q, %q: {"start": "2026-11-09T14:00:00Z", "end": "2026-11-10T09:30:00Z"}, %q: %s, %q: true,
			%q: "https://example.com/a?b=c"}`, ids["Notes"], ids["Score"], ids["Stage"], ids["Status"], done,
			ids["Due"], ids["Owner"], people, ids["Done"], ids["Link"]))
		if updated.(scObject)["version"] != row["version"] {
			t.Fatalf("a value write keeps the version: %v -> %v", row["version"], updated.(scObject)["version"])
		}
		if updated.(scObject)["updated_at"].(string) < row["updated_at"].(string) {
			t.Fatalf("updated_at went back: %v -> %v", row["updated_at"], updated.(scObject)["updated_at"])
		}

		stranger := id.New().String()
		tooMany := make([]string, 101)
		for i := range tooMany {
			tooMany[i] = id.New().String()
		}
		tooManyJSON, _ := json.Marshal(tooMany)
		for _, bad := range [][2]string{
			{ids["Notes"], `5`},
			{ids["Notes"], `"` + strings.Repeat("x", 10_001) + `"`},
			{ids["Score"], `"12"`},
			{ids["Stage"], `"missing-option"`},
			{ids["Status"], `["s1"]`},
			{ids["Due"], `{"start": "2026-02-30"}`},
			{ids["Due"], `{"start": "2026-11-10", "end": "2026-11-09"}`},
			{ids["Due"], `{"start": "2026-11-10", "end": "2026-11-11T10:00Z"}`},
			{ids["Owner"], `["` + stranger + `"]`},
			{ids["Owner"], fmt.Sprintf(`[%q, %q]`, f.member, f.member)},
			{ids["Owner"], string(tooManyJSON)},
			{ids["Done"], `"yes"`},
			{ids["Link"], `"javascript:alert(1)"`},
			{ids["Link"], `"https://example.com/` + strings.Repeat("a", 2_000) + `"`},
			{ids["Created"], `"2026-11-09"`},
			{name, `"A title is not a value"`},
			{tags, `["not-an-option"]`},
			{stranger, `"unknown property"`},
		} {
			status, body := scSetValues(c, db, rowID, fmt.Sprintf(`{%q: %s}`, bad[0], bad[1]))
			value := bad[1]
			if len(value) > 60 {
				value = value[:60]
			}
			scExpect(t, bad[0]+" "+value, status, body, 422, "detail", "values."+bad[0])
		}

		// null, false and "" clear; the rest stays.
		_, cleared := scSetValues(c, db, rowID, fmt.Sprintf(`{%q: "", %q: false, %q: null}`, ids["Notes"],
			ids["Done"], ids["Score"]))
		var keys []string
		for key := range cleared.(scObject)["values"].(scObject) {
			keys = append(keys, key)
		}
		want := []string{ids["Stage"], ids["Status"], ids["Due"], ids["Owner"], ids["Link"]}
		slices.Sort(keys)
		slices.Sort(want)
		if !slices.Equal(keys, want) {
			t.Fatalf("kept %v, want %v", keys, want)
		}
		// Values can be given when the row is made.
		second := scAddRow(c, db, fmt.Sprintf(`{"title": "Second", "values": {%q: 3}}`, ids["Score"]))
		scEqual(t, "second values", second["values"], fmt.Sprintf(`{%q: 3.0}`, ids["Score"]))
	})
}

func TestTypeChangesConvertValuesAsTheTableSays(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		db := f.database
		text := scAddProperty(c, db, `{"name": "Raw", "type": "text"}`)["id"].(string)
		originals := []string{"12.5", "AI, Rust", "yes", "https://orbit.dev", "2026-11-09", "AI, Rust"}
		var rows []string
		for _, value := range originals {
			row := scAddRow(c, db, fmt.Sprintf(`{"title": %q, "values": {%q: %q}}`, value, text, value))
			rows = append(rows, row["id"].(string))
		}
		retype := func(to string) scObject {
			t.Helper()
			return c.must(200, "PATCH", "databases/"+db.String()+"/properties/"+text,
				fmt.Sprintf(`{"type": %q}`, to)).(scObject)
		}
		valueOf := func(row int) any {
			t.Helper()
			return scRow(scGet(c, db), rows[row])["values"].(scObject)[text]
		}
		counts := func(update scObject) string { return fmt.Sprint(update["converted"], "/", update["cleared"]) }
		reset := func(from int) {
			t.Helper()
			for row := from; row < 6; row++ {
				scSetValues(c, db, rows[row], fmt.Sprintf(`{%q: %q}`, text, originals[row]))
			}
		}

		// text → multi_select makes options from the comma-separated values.
		update := retype("multi_select")
		if counts(update) != "6/0" {
			t.Fatalf("multi_select counts %s", counts(update))
		}
		property := update["property"].(scObject)
		if got := scNames(property["config"].(scObject)["options"]); !slices.Equal(got,
			[]string{"12.5", "AI", "Rust", "yes", "https://orbit.dev", "2026-11-09"}) {
			t.Fatalf("options %v", got)
		}
		ai, rust := scOption(property, "AI"), scOption(property, "Rust")
		scEqual(t, "row 1", valueOf(1), fmt.Sprintf(`[%q, %q]`, ai, rust))
		scEqual(t, "row 5", valueOf(5), fmt.Sprintf(`[%q, %q]`, ai, rust))

		// multi → single keeps the first option and the options.
		update = retype("select")
		if n := len(scList(update["property"].(scObject)["config"].(scObject)["options"])); n != 6 {
			t.Fatalf("select options %d", n)
		}
		scEqual(t, "select row 1", valueOf(1), fmt.Sprintf(`%q`, ai))

		// select → text writes the option names.
		retype("text")
		scEqual(t, "text row 1", valueOf(1), `"AI"`)
		scEqual(t, "text row 2", valueOf(2), `"yes"`)

		// text → number keeps what parses.
		update = retype("number")
		if counts(update) != "1/5" {
			t.Fatalf("number counts %s", counts(update))
		}
		scEqual(t, "number row 0", valueOf(0), `12.5`)

		// Back to text, then to checkbox, url and date.
		retype("text")
		reset(1)
		if update = retype("checkbox"); update["converted"] != 1.0 {
			t.Fatalf("checkbox counts %s", counts(update))
		}
		scEqual(t, "checkbox row 2", valueOf(2), `true`)
		retype("text")
		scEqual(t, "checkbox back to text", valueOf(2), `"true"`)

		reset(0)
		if update = retype("url"); update["converted"] != 1.0 {
			t.Fatalf("url counts %s", counts(update))
		}
		scEqual(t, "url row 3", valueOf(3), `"https://orbit.dev"`)
		retype("text")
		scSetValues(c, db, rows[4], fmt.Sprintf(`{%q: "2026-11-09"}`, text))
		if update = retype("date"); update["converted"] != 1.0 {
			t.Fatalf("date counts %s", counts(update))
		}
		scEqual(t, "date row 4", valueOf(4), `{"start": "2026-11-09", "end": null}`)

		// To person (and to a computed type) clears every value.
		if update = retype("person"); counts(update) != "0/1" {
			t.Fatalf("person counts %s", counts(update))
		}
		scEqual(t, "person row 4", scRow(scGet(c, db), rows[4])["values"], `{}`)

		// A type change derives the config; sending one with it is refused, as is a second title.
		status, body := c.call("PATCH", "databases/"+db.String()+"/properties/"+text,
			`{"type": "select", "config": {"options": []}}`)
		scExpect(t, "type with config", status, body, 422, "detail", "config")
		status, body = c.call("PATCH", "databases/"+db.String()+"/properties/"+f.title.String(), `{"type": "text"}`)
		scExpect(t, "retype title", status, body, 409, "code", "database_title_property")
		status, body = c.call("POST", "databases/"+db.String()+"/properties", `{"name": "Second title", "type": "title"}`)
		if status != 422 {
			t.Fatalf("second title: %d %v", status, body)
		}
	})
}

func TestADryRunTypeChangeReportsTheCountsAndChangesNothing(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		db := f.database
		raw := scAddProperty(c, db, `{"name": "Raw", "type": "text"}`)["id"].(string)
		for _, value := range []string{"12", "abc", "7.5"} {
			scAddRow(c, db, fmt.Sprintf(`{"title": %q, "values": {%q: %q}}`, value, raw, value))
		}
		before := scGet(c, db)
		auditCount := func() int64 {
			return scCount(t, f, "SELECT COUNT(*) FROM audit_events WHERE resource_id = $1", db.String())
		}
		audited := auditCount()

		preview := c.must(200, "PATCH", "databases/"+db.String()+"/properties/"+raw,
			`{"type": "number", "dry_run": true}`).(scObject)
		if got := fmt.Sprint(preview["property"].(scObject)["type"], " ", preview["converted"], "/",
			preview["cleared"]); got != "number 2/1" {
			t.Fatalf("number preview %s", got)
		}
		if after := scGet(c, db); !reflect.DeepEqual(after, before) {
			t.Fatalf("a dry run changed the database\n%v\n%v", before, after)
		}
		if n := auditCount(); n != audited {
			t.Fatalf("a dry run audited: %d -> %d", audited, n)
		}

		// A lossless change previews no cleared values.
		preview = c.must(200, "PATCH", "databases/"+db.String()+"/properties/"+raw,
			`{"type": "select", "dry_run": true}`).(scObject)
		if got := fmt.Sprint(preview["converted"], "/", preview["cleared"]); got != "3/0" {
			t.Fatalf("select preview %s", got)
		}
		if after := scGet(c, db); !reflect.DeepEqual(after, before) {
			t.Fatalf("a dry run changed the database")
		}
	})
}

func TestDuplicatingAPropertyCopiesItsOptionsAndValuesNextToIt(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		db := f.database
		stage := scAddProperty(c, db,
			`{"name": "Stage", "type": "select", "config": {"options": [{"name": "Idea"}, {"name": "Live", "color": "green"}]}}`)
		stageID := stage["id"].(string)
		notes := scAddProperty(c, db, `{"name": "Notes", "type": "text"}`)["id"].(string)
		live := scOption(stage, "Live")
		row := scAddRow(c, db, fmt.Sprintf(`{"title": "A", "values": {%q: %q, %q: "hello"}}`, stageID, live, notes))
		c.must(201, "POST", "databases/"+db.String()+"/views", `{"name": "Second", "type": "table"}`)

		path := "databases/" + db.String() + "/properties"
		if status, body := c.call("POST", path, fmt.Sprintf(`{"duplicate_of": %q, "type": "text"}`, stageID)); status != 422 {
			t.Fatalf("duplicate with a type: %d %v", status, body)
		}
		if status, body := c.call("POST", path, fmt.Sprintf(`{"duplicate_of": %q}`, f.title)); status != 422 {
			t.Fatalf("duplicate the title: %d %v", status, body)
		}

		copied := scAddProperty(c, db, fmt.Sprintf(`{"duplicate_of": %q}`, stageID))
		copyID := copied["id"].(string)
		if copied["name"] != "Stage (copy)" || copied["type"] != "select" {
			t.Fatalf("copy %v", copied)
		}
		if copied["position"] != stage["position"].(float64)+1 {
			t.Fatalf("copy position %v, stage %v", copied["position"], stage["position"])
		}
		copiedLive := scOption(copied, "Live")
		if copiedLive == live {
			t.Fatal("the copied option kept its id")
		}
		if a, b := scNames(copied["config"].(scObject)["options"]), scNames(stage["config"].(scObject)["options"]); !slices.Equal(a, b) {
			t.Fatalf("options %v, want %v", a, b)
		}

		detail := scGet(c, db)
		if got := scNames(detail["properties"]); !slices.Equal(got,
			[]string{"Name", "Tags", "Stage", "Stage (copy)", "Notes"}) {
			t.Fatalf("properties %v", got)
		}
		stored := scRow(detail, row["id"].(string))["values"].(scObject)
		if stored[copyID] != copiedLive || stored[stageID] != live {
			t.Fatalf("values %v", stored)
		}
		for _, view := range scList(detail["views"]) {
			var columns []string
			for _, column := range scList(view.(scObject)["config"].(scObject)["columns"]) {
				columns = append(columns, column.(scObject)["property_id"].(string))
			}
			at := slices.Index(columns, stageID)
			if at < 0 || at+1 >= len(columns) || columns[at+1] != copyID {
				t.Fatalf("view %v columns %v", view.(scObject)["name"], columns)
			}
		}

		named := scAddProperty(c, db, fmt.Sprintf(`{"duplicate_of": %q, "name": "More notes"}`, notes))
		if named["name"] != "More notes" {
			t.Fatalf("named copy %v", named)
		}
		values := scList(scGet(c, db)["rows"])[0].(scObject)["values"].(scObject)
		if values[named["id"].(string)] != "hello" {
			t.Fatalf("values %v", values)
		}
	})
}

func TestRemovingOptionsAndPropertiesCleansValuesAndViews(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		db := f.database
		tags, name, view := f.tags.String(), f.title.String(), f.view.String()
		base := "databases/" + db.String()
		update := c.must(200, "PATCH", base+"/properties/"+tags,
			`{"config": {"options": [{"name": "AI"}, {"name": "Rust", "color": "red"}]}}`).(scObject)
		ai, rust := scOption(update["property"].(scObject), "AI"), scOption(update["property"].(scObject), "Rust")
		onlyAI := scAddRow(c, db, fmt.Sprintf(`{"title": "A", "values": {%q: [%q]}}`, tags, ai))
		both := scAddRow(c, db, fmt.Sprintf(`{"title": "B", "values": {%q: [%q, %q]}}`, tags, ai, rust))

		// Removing "AI" clears the row that had only it and keeps "Rust" on the other.
		update = c.must(200, "PATCH", base+"/properties/"+tags,
			fmt.Sprintf(`{"config": {"options": [{"id": %q, "name": "Rust", "color": "red"}]}}`, rust)).(scObject)
		if update["cleared"] != 1.0 {
			t.Fatalf("cleared %v", update["cleared"])
		}
		detail := scGet(c, db)
		scEqual(t, "only AI", scRow(detail, onlyAI["id"].(string))["values"], `{}`)
		scEqual(t, "both", scRow(detail, both["id"].(string))["values"], fmt.Sprintf(`{%q: [%q]}`, tags, rust))

		// A view that sorts, filters and shows the property drops it when the property goes.
		saved := c.must(200, "PATCH", base+"/views/"+view, fmt.Sprintf(`{"config": {
			"columns": [{"property_id": %[1]q, "width": 120}, {"property_id": %[2]q}],
			"sorts": [{"property_id": %[1]q, "direction": "asc"}, {"property_id": %[2]q, "direction": "desc"}],
			"filter": {"op": "and", "children": [
				{"property_id": %[1]q, "operator": "contains", "value": [%[3]q]},
				{"property_id": %[2]q, "operator": "contains", "value": "B"},
				{"property_id": %[4]q, "operator": "is_empty"}]}}}`, tags, name, rust, id.New())).(scObject)
		if n := len(scList(saved["config"].(scObject)["filter"].(scObject)["children"])); n != 2 {
			t.Fatalf("unknown property not dropped: %d children", n)
		}
		c.must(204, "DELETE", base+"/properties/"+tags, "")
		detail = scGet(c, db)
		if got := scNames(detail["properties"]); !slices.Equal(got, []string{"Name"}) {
			t.Fatalf("properties %v", got)
		}
		lastConfig := scList(detail["views"])[0].(scObject)["config"]
		scEqual(t, "view config", lastConfig, fmt.Sprintf(`{
			"columns": [{"property_id": %[1]q, "width": 200, "hidden": false}],
			"sorts": [{"property_id": %[1]q, "direction": "desc"}],
			"filter": {"op": "and", "children": [{"property_id": %[1]q, "operator": "contains", "value": "B"}]},
			"wrap_cells": false}`, name))
		scEqual(t, "row B values", scList(detail["rows"])[1].(scObject)["values"], `{}`)
		if n := scCount(t, f, "SELECT COUNT(*) FROM page_property_values WHERE property_id = $1", tags); n != 0 {
			t.Fatalf("%d stored values of the deleted property", n)
		}
		status, body := c.call("DELETE", base+"/properties/"+name, "")
		scExpect(t, "delete title", status, body, 409, "code", "database_title_property")

		// Bad view configs name their field; the last view stays.
		sorts := make([]string, 11)
		for i := range sorts {
			sorts[i] = fmt.Sprintf(`{"property_id": %q, "direction": "asc"}`, name)
		}
		for _, bad := range [][2]string{
			{fmt.Sprintf(`{"columns": [{"property_id": %q, "width": 20}]}`, name), "config.columns[0].width"},
			{fmt.Sprintf(`{"filter": {"op": "and", "children": [{"property_id": %q, "operator": ">", "value": 1}]}}`, name),
				"config.filter.children[0].operator"},
			{fmt.Sprintf(`{"filter": {"op": "and", "children": [{"property_id": %q, "operator": "contains", "value": 1}]}}`, name),
				"config.filter.children[0].value"},
			{`{"sorts": [` + strings.Join(sorts, ",") + `]}`, "config.sorts"},
			{fmt.Sprintf(`{"filter": {"op": "and", "children": [{"property_id": %q, "operator": "nope"}]}}`, name), "config"},
		} {
			status, body := c.call("PATCH", base+"/views/"+view, `{"config": `+bad[0]+`}`)
			scExpect(t, bad[0], status, body, 422, "detail", bad[1])
		}
		status, body = c.call("DELETE", base+"/views/"+view, "")
		scExpect(t, "delete last view", status, body, 409, "code", "database_last_view")
		copied := c.must(201, "POST", base+"/views",
			fmt.Sprintf(`{"name": "Copy", "type": "table", "duplicate_of": %q}`, view)).(scObject)
		if !reflect.DeepEqual(copied["config"], lastConfig) || copied["position"] != 1.0 {
			t.Fatalf("copy %v, want config %v at 1", copied, lastConfig)
		}
		c.must(204, "DELETE", base+"/views/"+view, "")
		if got := scNames(scGet(c, db)["views"]); !slices.Equal(got, []string{"Copy"}) {
			t.Fatalf("views %v", got)
		}
	})
}

// The cap is MaxRows; the test lowers it for its database so that a few rows reach it.
func TestADatabaseHoldsAtMostItsCapOfLiveRows(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		LowerRowCap(f.database, 20)
		rows := scSeedRows(t, f, f.database, 20)
		base := "databases/" + f.database.String()
		status, body := c.call("POST", base+"/rows", `{}`)
		scExpect(t, "row 21", status, body, 409, "code", "database_row_limit")
		scExpect(t, "row 21", status, body, 409, "detail", "A database holds at most 50,000 rows.")

		c.must(204, "POST", base+"/rows/trash", fmt.Sprintf(`{"row_ids": [%q]}`, rows[0]))
		row := c.must(201, "POST", base+"/rows", `{"after_row_id": null}`).(scObject)
		if first := scList(scGet(c, f.database)["rows"])[0].(scObject); first["id"] != row["id"] {
			t.Fatalf("first row %v, want %v", first["id"], row["id"])
		}
	})
}

// The page restore and duplicate routes live in the pages package; their database half is EnsureRowCapacity.
func TestRestoringOrDuplicatingARowOfAFullDatabaseIsRefused(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		LowerRowCap(f.database, 20)
		rows := scSeedRows(t, f, f.database, 20)
		capacity := func() error {
			t.Helper()
			tx, err := f.db.Pool().BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			return EnsureRowCapacity(ctx, tx, f.database, 1)
		}
		if err := capacity(); !errors.Is(err, ErrRowLimit) {
			t.Fatalf("full database: %v", err)
		}
		// With room again, a row can come back.
		if err := f.store.TrashRows(ctx, f.workspace, f.database, f.owner, rows[:1], "req", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if err := capacity(); err != nil {
			t.Fatalf("with room: %v", err)
		}
	})
}

func TestTheLockFreezesPropertiesAndViewsButNotRowsOrValues(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		base := "databases/" + f.database.String()
		tags, view := f.tags.String(), f.view.String()
		// POST pages/{id}/lock (pages package) sets locked_at.
		f.exec(t, "UPDATE pages SET locked_at = $1 WHERE id = $2", timestamp.Now(), f.database)
		if scGet(c, f.database)["database"].(scObject)["locked"] != true {
			t.Fatal("not locked")
		}
		for _, call := range [][3]string{
			{"POST", base + "/properties", `{"name": "Notes", "type": "text"}`},
			{"PATCH", base + "/properties/" + tags, `{"name": "Labels"}`},
			{"DELETE", base + "/properties/" + tags, ""},
			{"POST", base + "/views", `{"name": "Second", "type": "table"}`},
			{"PATCH", base + "/views/" + view, `{"name": "Renamed"}`},
			{"DELETE", base + "/views/" + view, ""},
		} {
			status, body := c.call(call[0], call[1], call[2])
			scExpect(t, call[0]+" "+call[1], status, body, 423, "code", "page_locked")
		}

		row := scAddRow(c, f.database, `{"title": "Still allowed"}`)
		if status, body := scSetValues(c, f.database, row["id"].(string), fmt.Sprintf(`{%q: []}`, tags)); status != 200 {
			t.Fatalf("values on a locked database: %d %v", status, body)
		}
		other := scAddRow(c, f.database, `{"title": "Second"}`)
		c.must(200, "POST", base+"/rows/"+row["id"].(string)+"/move", fmt.Sprintf(`{"after_row_id": %q}`, other["id"]))
		if got := scNames(scGet(c, f.database)["rows"]); !slices.Equal(got, []string{"Second", "Still allowed"}) {
			t.Fatalf("rows %v", got)
		}

		f.exec(t, "UPDATE pages SET locked_at = NULL WHERE id = $1", f.database)
		scAddProperty(c, f.database, `{"name": "Notes", "type": "text"}`)
	})
}

// The tree and the page routes live in the pages package; the database half is that a row keeps its icon in the
// database's rows after the database page moves.
func TestRowsStayOutOfTheTree(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		scAddRow(c, f.database, `{"title": "Row", "icon": "📄"}`)
		other := scPage(t, f, "page", "Other", nil, 1)
		f.exec(t, "UPDATE pages SET parent_id = $1, position = 0 WHERE id = $2", other, f.database)
		if icon := scList(scGet(c, f.database)["rows"])[0].(scObject)["icon"]; icon != "📄" {
			t.Fatalf("icon %v", icon)
		}
	})
}

// POST pages/{id}/duplicate lives in the pages package: it copies the page records, then calls
// CopyDatabaseData. This test makes the copied page records with SQL and checks CopyDatabaseData.
func TestDuplicatingCopiesPropertiesViewsRowsAndValuesWithNewIds(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		db := f.database
		base := "databases/" + db.String()
		tags, view := f.tags.String(), f.view.String()
		update := c.must(200, "PATCH", base+"/properties/"+tags,
			`{"config": {"options": [{"id": "ai", "name": "AI"}]}}`).(scObject)
		if id := scList(update["property"].(scObject)["config"].(scObject)["options"])[0].(scObject)["id"]; id != "ai" {
			t.Fatalf("option id %v", id)
		}
		notes := scAddProperty(c, db, `{"name": "Notes", "type": "text"}`)["id"].(string)
		c.must(200, "PATCH", base+"/views/"+view, fmt.Sprintf(`{"config": {
			"columns": [{"property_id": %q}, {"property_id": %q}, {"property_id": %q}],
			"sorts": [{"property_id": %q, "direction": "asc"}]}}`, f.title, tags, notes, notes))
		paper := scAddRow(c, db, fmt.Sprintf(`{"title": "Paper", "values": {%q: ["ai"], %q: "read"}}`, tags, notes))
		empty := scAddRow(c, db, `{"title": "Empty"}`)
		paperID, emptyID := id.MustParse(paper["id"].(string)), id.MustParse(empty["id"].(string))

		copyDB := scPage(t, f, "database", "Original (copy)", nil, 1)
		pages := map[id.ID]id.ID{
			db:      copyDB,
			paperID: scPage(t, f, "page", "Paper", &copyDB, int64(paper["position"].(float64))),
			emptyID: scPage(t, f, "page", "Empty", &copyDB, int64(empty["position"].(float64))),
		}
		scCopy(t, f, []id.ID{db}, pages)

		copied, original := scGet(c, copyDB), scGet(c, db)
		if got := scNames(copied["properties"]); !slices.Equal(got, []string{"Name", "Tags", "Notes"}) {
			t.Fatalf("properties %v", got)
		}
		copiedTags := scProperty(copied, "Tags")["id"].(string)
		copiedNotes := scProperty(copied, "Notes")["id"].(string)
		if copiedTags == tags || copiedNotes == notes {
			t.Fatal("copied properties kept their ids")
		}
		if !reflect.DeepEqual(scProperty(copied, "Tags")["config"], scProperty(original, "Tags")["config"]) {
			t.Fatalf("Tags config %v", scProperty(copied, "Tags")["config"])
		}
		copiedView := scList(copied["views"])[0].(scObject)
		if copiedView["id"] == view {
			t.Fatal("the copied view kept its id")
		}
		scEqual(t, "sorts", copiedView["config"].(scObject)["sorts"],
			fmt.Sprintf(`[{"property_id": %q, "direction": "asc"}]`, copiedNotes))
		if got := scList(copiedView["config"].(scObject)["columns"])[2].(scObject)["property_id"]; got != copiedNotes {
			t.Fatalf("column 2 %v", got)
		}
		if got := scNames(copied["rows"]); !slices.Equal(got, []string{"Paper", "Empty"}) {
			t.Fatalf("rows %v", got)
		}
		copiedRows := scList(copied["rows"])
		if copiedRows[0].(scObject)["id"] == paper["id"] {
			t.Fatal("the copied row kept its id")
		}
		scEqual(t, "copied values", copiedRows[0].(scObject)["values"],
			fmt.Sprintf(`{%q: ["ai"], %q: "read"}`, copiedTags, copiedNotes))
		scEqual(t, "original values", scList(original["rows"])[0].(scObject)["values"],
			fmt.Sprintf(`{%q: ["ai"], %q: "read"}`, tags, notes))

		// A duplicated row stays in its database with its values.
		rowCopy := scPage(t, f, "page", "Paper (copy)", &db, 0)
		scCopy(t, f, nil, map[id.ID]id.ID{paperID: rowCopy})
		scEqual(t, "row copy values", scRow(scGet(c, db), rowCopy.String())["values"],
			fmt.Sprintf(`{%q: ["ai"], %q: "read"}`, tags, notes))
	})
}

func scCopy(t *testing.T, f *fixture, databases []id.ID, pages map[id.ID]id.ID) {
	t.Helper()
	ctx := context.Background()
	tx, err := f.db.Pool().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := CopyDatabaseData(ctx, tx, f.workspace, databases, pages, nil, nil, f.owner, timestamp.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// Trashing and restoring the database page goes through the pages package; this checks the database half:
// a trashed database is not found, bulk trash skips unknown ids and keeps the values for a restore.
func TestTrashAndRestoreBringBackRowsAndValues(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		db := f.database
		base := "databases/" + db.String()
		tags := f.tags.String()
		c.must(200, "PATCH", base+"/properties/"+tags, `{"config": {"options": [{"id": "a", "name": "A"}]}}`)
		first := scAddRow(c, db, fmt.Sprintf(`{"title": "First", "values": {%q: ["a"]}}`, tags))["id"].(string)
		second := scAddRow(c, db, `{"title": "Second"}`)["id"].(string)
		third := scAddRow(c, db, `{"title": "Third"}`)["id"].(string)

		f.exec(t, "UPDATE pages SET deleted_at = $1 WHERE id = $2", timestamp.Now(), db)
		if status, body := c.call("GET", base, ""); status != 404 {
			t.Fatalf("trashed database: %d %v", status, body)
		}
		f.exec(t, "UPDATE pages SET deleted_at = NULL WHERE id = $1", db)

		// Bulk trash: one trash entry per row; unknown ids are skipped.
		c.must(204, "POST", base+"/rows/trash", fmt.Sprintf(`{"row_ids": [%q, %q, %q]}`, first, third, id.New()))
		detail := scGet(c, db)
		if got := scNames(detail["rows"]); !slices.Equal(got, []string{"Second"}) {
			t.Fatalf("rows %v", got)
		}
		if n := detail["database"].(scObject)["row_count"]; n != 1.0 {
			t.Fatalf("row_count %v", n)
		}
		if n := scCount(t, f, "SELECT COUNT(*) FROM pages WHERE parent_id = $1 AND deleted_at IS NOT NULL "+
			"AND trashed_with = id", db); n != 2 {
			t.Fatalf("%d trash entries", n)
		}
		// A restore (pages package) clears deleted_at; the values are still there.
		f.exec(t, "UPDATE pages SET deleted_at = NULL WHERE id = $1", first)
		detail = scGet(c, db)
		if got := scNames(detail["rows"]); !slices.Equal(got, []string{"First", "Second"}) {
			t.Fatalf("rows %v", got)
		}
		scEqual(t, "first values", scList(detail["rows"])[0].(scObject)["values"], fmt.Sprintf(`{%q: ["a"]}`, tags))
		if got := scList(detail["rows"])[1].(scObject)["id"]; got != second {
			t.Fatalf("second row %v", got)
		}
	})
}

// A property's values go 1,000 per transaction before the property itself (spec 2026-11-24 section 9.14).
func TestDeletingAPropertyWithManyValuesLeavesNoValue(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		owner, outsider := f.http(t, f.owner), f.http(t, testdb.User(t, database, "outsider@example.com"))
		note := scAddProperty(owner, f.database, `{"name": "Note", "type": "text"}`)["id"].(string)
		rows := scSeedRows(t, f, f.database, 2_500)
		now := timestamp.Now()
		for start := 0; start < len(rows); start += 250 {
			query := db.NewSqlBuilder("INSERT INTO page_property_values (page_id, property_id, workspace_id, " +
				"value_json, updated_by, updated_at) VALUES ")
			for i, row := range rows[start:min(start+250, len(rows))] {
				if i > 0 {
					query.Push(", ")
				}
				query.Push("(").PushBind(row).Push(", ").PushBind(note).Push(", ").PushBind(f.workspace).
					Push(`, '"text"', `).PushBind(f.owner).Push(", ").PushBind(now).Push(")")
			}
			f.exec(t, query.SQL(), query.Args()...)
		}
		count := func() int64 {
			var n int64
			if err := f.db.Pool().QueryRow("SELECT CAST(COUNT(*) AS BIGINT) FROM page_property_values "+
				"WHERE property_id = $1", note).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}

		status, _ := outsider.call("DELETE", "databases/"+f.database.String()+"/properties/"+note, "")
		if status != 404 || count() != 2_500 {
			t.Fatalf("outsider delete: %d, %d values left", status, count())
		}
		owner.must(204, "DELETE", "databases/"+f.database.String()+"/properties/"+note, "")
		if n := count(); n != 0 {
			t.Fatalf("%d values left", n)
		}
		if names := scNames(scGet(owner, f.database)["properties"]); slices.Contains(names, "Note") {
			t.Fatalf("properties %v", names)
		}
	})
}

// A property delete leaves the search text of every row to the search text job, which then shows the other
// values only. 1,000 rows cross two job batches.
func TestDeletingAPropertyLeavesTheSearchTextOfEveryRowRight(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		owner := f.http(t, f.owner)
		note := scAddProperty(owner, f.database, `{"name": "Note", "type": "text"}`)["id"].(string)
		keep := scAddProperty(owner, f.database, `{"name": "Keep", "type": "text"}`)["id"].(string)
		rows := scSeedRows(t, f, f.database, 2*SearchTextBatch)
		now := timestamp.Now()
		for start := 0; start < len(rows); start += 250 {
			query := db.NewSqlBuilder("INSERT INTO page_property_values (page_id, property_id, workspace_id, " +
				"value_json, updated_by, updated_at) VALUES ")
			for i, row := range rows[start:min(start+250, len(rows))] {
				for property, value := range map[string]string{note: "gone", keep: fmt.Sprintf("kept %d", start+i)} {
					if len(query.Args()) > 0 {
						query.Push(", ")
					}
					query.Push("(").PushBind(row).Push(", ").PushBind(property).Push(", ").PushBind(f.workspace).
						Push(", ").PushBind(`"` + value + `"`).Push(", ").PushBind(f.owner).Push(", ").PushBind(now).
						Push(")")
				}
			}
			f.exec(t, query.SQL(), query.Args()...)
		}
		// The search text as the rows had it before the delete.
		f.exec(t, "UPDATE pages SET property_text = 'gone' WHERE parent_id = $1", f.database)

		owner.must(204, "DELETE", "databases/"+f.database.String()+"/properties/"+note, "")
		if ran := f.runSearchTextJobs(t); ran != 1 {
			t.Fatalf("%d search text jobs", ran)
		}
		texts := map[string]string{}
		query, err := f.db.Pool().Query("SELECT id, property_text FROM pages WHERE parent_id = $1", f.database)
		if err != nil {
			t.Fatal(err)
		}
		defer query.Close()
		for query.Next() {
			var row string
			var text *string
			if err := query.Scan(&row, &text); err != nil {
				t.Fatal(err)
			}
			texts[row] = fmt.Sprint(text)
			if text != nil {
				texts[row] = *text
			}
		}
		for i, row := range rows {
			if want := fmt.Sprintf("kept %d", i); texts[row.String()] != want {
				t.Fatalf("row %d: search text %q, want %q", i, texts[row.String()], want)
			}
		}
	})
}
