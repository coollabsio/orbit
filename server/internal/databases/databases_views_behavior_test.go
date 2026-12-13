package databases

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/integrity"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// The cases of private databases, boards,
// linked views, footer calculations, nested filters, the filter migration and property search.

var vwCtx = context.Background()

// vwCanon is value as encoding/json decodes it, so values from the store, the HTTP client and literal JSON compare.
func vwCanon(t *testing.T, value any) any {
	t.Helper()
	if text, ok := value.(string); ok && json.Valid([]byte(text)) && (strings.HasPrefix(text, "{") ||
		strings.HasPrefix(text, "[")) {
		value = json.RawMessage(text)
	}
	bytes, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(bytes, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// vwEq fails unless got and want (JSON text or a value) are the same JSON.
func vwEq(t *testing.T, got, want any, why string) {
	t.Helper()
	g, w := vwCanon(t, got), vwCanon(t, want)
	if !reflect.DeepEqual(g, w) {
		gb, _ := json.Marshal(g)
		wb, _ := json.Marshal(w)
		t.Fatalf("%s\n got %s\nwant %s", why, gb, wb)
	}
}

// vwJSON is a JSON object built from alternating keys and values.
func vwJSON(t *testing.T, value any) string {
	t.Helper()
	bytes, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(bytes)
}

type vwObj = map[string]any

// vwDetail is the database as the owner reads it (through link when set), as JSON.
func vwDetail(t *testing.T, f *fixture, database id.ID, link *id.ID) vwObj {
	t.Helper()
	detail, err := getWithRows(vwCtx, f.store, f.workspace, database, f.owner, link)
	if err != nil {
		t.Fatal(err)
	}
	return vwCanon(t, detail).(vwObj)
}

// vwNames is the name (views) or title (rows) of each item.
func vwNames(items any) []string {
	var out []string
	for _, item := range items.([]any) {
		object := item.(vwObj)
		if name, ok := object["name"].(string); ok {
			out = append(out, name)
		} else {
			out = append(out, object["title"].(string))
		}
	}
	return out
}

func vwWantNames(t *testing.T, items any, want ...string) {
	t.Helper()
	if got := vwNames(items); !slices.Equal(got, want) {
		t.Fatalf("names %v, want %v", got, want)
	}
}

// vwOption is the id of the option called name of property propertyID.
func vwOption(t *testing.T, f *fixture, database, propertyID id.ID, name string) string {
	t.Helper()
	for _, property := range vwDetail(t, f, database, nil)["properties"].([]any) {
		property := property.(vwObj)
		if property["id"] != propertyID.String() {
			continue
		}
		for _, option := range property["config"].(vwObj)["options"].([]any) {
			if option.(vwObj)["name"] == name {
				return option.(vwObj)["id"].(string)
			}
		}
	}
	t.Fatalf("no option %s", name)
	return ""
}

// vwPropertyNamed is the id of the property called name.
func vwPropertyNamed(t *testing.T, detail vwObj, name string) string {
	t.Helper()
	for _, property := range detail["properties"].([]any) {
		if property.(vwObj)["name"] == name {
			return property.(vwObj)["id"].(string)
		}
	}
	t.Fatalf("no property %s", name)
	return ""
}

// vwValues parses values JSON keyed by property id as a request sends them.
func vwValues(t *testing.T, text string) []RawValue {
	t.Helper()
	if text == "" {
		return nil
	}
	raw := map[string]any{}
	for key, value := range decodeJSON(t, text).(map[string]any) {
		raw[key] = value
	}
	parsed, err := values(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// vwRow adds a row to database, with values JSON keyed by property id ("" for none).
func vwRow(t *testing.T, f *fixture, database id.ID, title, values string) id.ID {
	t.Helper()
	row, err := f.store.CreateRow(vwCtx, f.workspace, database, f.owner,
		NewRow{Title: title, Values: vwValues(t, values)}, "req", timestamp.Now())
	if err != nil {
		t.Fatalf("%s: %v", title, err)
	}
	return row.ID
}

// vwPropertyOf adds a property to database.
func vwPropertyOf(t *testing.T, f *fixture, database id.ID, name string, propertyType PropertyType,
	config string) id.ID {
	t.Helper()
	input := NewProperty{Name: &name, Type: propertyType}
	if config != "" {
		input.Config = []byte(config)
	}
	property, err := f.store.CreateProperty(vwCtx, f.workspace, database, f.owner, input, "req", timestamp.Now())
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return property.ID
}

func vwDeleteProperty(t *testing.T, f *fixture, database, property id.ID) {
	t.Helper()
	if err := f.store.DeleteProperty(vwCtx, f.workspace, database, property, f.owner, "req",
		timestamp.Now()); err != nil {
		t.Fatal(err)
	}
}

// vwPage inserts a live page of the teamspace (or the owner's private page) under parent.
func vwPage(t *testing.T, f *fixture, title string, private bool, parent *id.ID) id.ID {
	t.Helper()
	page := id.New()
	now := timestamp.Now()
	f.exec(t, "INSERT INTO pages (id, workspace_id, parent_id, title, content_json, content_text, position, "+
		"creator_id, updated_by, version, created_at, updated_at, teamspace_id, full_width, kind, property_text) "+
		"VALUES ($1, $2, $3, $4, '[]', '', 0, $5, $6, 0, $7, $8, $9, 0, 'page', '')",
		page, f.workspace, parent, title, f.owner, f.owner, now, now, f.teamspace)
	if private {
		vwMakePrivate(t, f, page)
	}
	return page
}

// vwMakePrivate moves a page to the owner's private space.
func vwMakePrivate(t *testing.T, f *fixture, page id.ID) {
	t.Helper()
	f.exec(t, "UPDATE pages SET teamspace_id = NULL, owner_id = $1 WHERE id = $2", f.owner, page)
}

func vwLock(t *testing.T, f *fixture, page id.ID, locked bool) {
	t.Helper()
	if locked {
		f.exec(t, "UPDATE pages SET locked_at = $1 WHERE id = $2", timestamp.Now(), page)
	} else {
		f.exec(t, "UPDATE pages SET locked_at = NULL WHERE id = $1", page)
	}
}

func vwLink(t *testing.T, f *fixture, database, host id.ID) LinkedViews {
	t.Helper()
	linked, err := f.store.CreateLink(vwCtx, f.workspace, database, f.owner, host, nil, "req", timestamp.Now())
	if err != nil {
		t.Fatal(err)
	}
	return linked
}

func vwCount(t *testing.T, f *fixture, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := f.db.Pool().QueryRowContext(vwCtx, query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// vwProblem fails unless the call answered status with this code (when code is set) and detail (when set).
func vwProblem(t *testing.T, status int, body any, wantStatus int, code, detail, why string) {
	t.Helper()
	object, _ := body.(map[string]any)
	if status != wantStatus || (code != "" && object["code"] != code) || (detail != "" && object["detail"] != detail) {
		t.Fatalf("%s: %d %v, want %d %q %q", why, status, body, wantStatus, code, detail)
	}
}

func vwPropertyText(t *testing.T, f *fixture, page id.ID) *string {
	t.Helper()
	var text *string
	if err := f.db.Pool().QueryRowContext(vwCtx, "SELECT property_text FROM pages WHERE id = $1", page).
		Scan(&text); err != nil {
		t.Fatal(err)
	}
	return text
}

func vwWantText(t *testing.T, f *fixture, page id.ID, want string, why string) {
	t.Helper()
	got := vwPropertyText(t, f, page)
	if got == nil || *got != want {
		t.Fatalf("%s: property_text %v, want %q", why, got, want)
	}
}

func TestAPrivateDatabaseIsNotFoundForOtherMembers(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		vwMakePrivate(t, f, f.database)
		row := vwRow(t, f, f.database, "Entry", "")
		db, tags, view := f.database.String(), f.tags.String(), f.view.String()
		member := f.http(t, f.member)
		for _, call := range []struct{ method, path, body string }{
			{"GET", "databases/" + db, ""},
			{"POST", "databases/" + db + "/properties", `{"name": "N", "type": "text"}`},
			{"PATCH", "databases/" + db + "/properties/" + tags, `{"name": "N"}`},
			{"DELETE", "databases/" + db + "/properties/" + tags, ""},
			{"POST", "databases/" + db + "/views", `{"name": "V", "type": "table"}`},
			{"PATCH", "databases/" + db + "/views/" + view, `{"name": "V"}`},
			{"DELETE", "databases/" + db + "/views/" + view, ""},
			{"POST", "databases/" + db + "/rows", `{}`},
			{"PATCH", "databases/" + db + "/rows/" + row.String() + "/values", `{"` + tags + `": []}`},
			{"POST", "databases/" + db + "/rows/trash", `{"row_ids": ["` + row.String() + `"]}`},
			{"POST", "databases/" + db + "/rows/" + row.String() + "/move", `{"after_row_id": null}`},
		} {
			status, body := member.call(call.method, call.path, call.body)
			vwProblem(t, status, body, 404, "page_not_found", "", call.method+" "+call.path)
		}
		if rows := vwDetail(t, f, f.database, nil)["rows"].([]any); len(rows) != 1 {
			t.Fatalf("rows %v", rows)
		}
	})
}

func TestDatabaseWritesAreAuditedAndEmitRealtimeEvents(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		row := vwRow(t, f, f.database, "Row", "")
		if _, err := f.store.UpdateValues(vwCtx, f.workspace, f.database, row, f.owner,
			vwValues(t, `{"`+f.tags.String()+`": []}`), "req", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		vwPropertyOf(t, f, f.database, "Notes", TypeText, "")

		rows, err := database.Pool().QueryContext(vwCtx, "SELECT audit_events.action, "+
			"(SELECT COUNT(*) FROM outbox_events WHERE outbox_events.id = audit_events.id "+
			"AND outbox_events.topic = 'workspace.changed') "+
			"FROM audit_events WHERE workspace_id = $1 AND resource_type = 'database' AND resource_id = $2 "+
			"ORDER BY occurred_at, id", f.workspace, f.database)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var action string
			var events int64
			if err := rows.Scan(&action, &events); err != nil {
				t.Fatal(err)
			}
			got = append(got, action+" "+string(rune('0'+events)))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		want := []string{"database.row_created 1", "database.values_updated 1", "database.property_created 1"}
		if !slices.Equal(got, want) {
			t.Fatalf("audit %v, want %v", got, want)
		}
	})
}

func TestBoardViewsCheckAndRepairTheirGrouping(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		db := "databases/" + f.database.String()
		tags, name := f.tags.String(), f.title.String()

		board := c.must(201, "POST", db+"/views", `{"name": "Board", "type": "board"}`).(vwObj)
		if board["type"] != "board" {
			t.Fatalf("type %v", board["type"])
		}
		if _, ok := board["config"].(vwObj)["group_by"]; ok {
			t.Fatalf("no select or status property to group by: %v", board["config"])
		}
		view := board["id"].(string)
		status, body := c.call("POST", db+"/views", `{"name": "Mystery", "type": "spreadsheet"}`)
		if status != 400 {
			t.Fatalf("an unknown view type: %d %v", status, body)
		}

		priority := vwPropertyOf(t, f, f.database, "Priority", TypeSelect,
			`{"options": [{"name": "High"}, {"name": "Low"}]}`)
		high := vwOption(t, f, f.database, priority, "High")
		low := vwOption(t, f, f.database, priority, "Low")
		state := vwPropertyOf(t, f, f.database, "State", TypeStatus, "")
		views := vwDetail(t, f, f.database, nil)["views"].([]any)
		if got := views[1].(vwObj)["config"].(vwObj)["group_by"]; got != state.String() {
			t.Fatalf("a board without a group property groups by the first status: %v", got)
		}

		status, body = c.call("PATCH", db+"/views/"+view, `{"config": {"group_by": "`+name+`"}}`)
		vwProblem(t, status, body, 422, "", "config.group_by", "a title cannot group a board")

		saved := c.must(200, "PATCH", db+"/views/"+view, vwJSON(t, vwObj{"config": vwObj{
			"group_by":        priority.String(),
			"group_order":     []any{low, nil, "bogus", high, low},
			"hidden_groups":   []any{nil, "bogus"},
			"card_properties": []any{tags, name, tags, id.New().String()},
		}})).(vwObj)
		vwEq(t, saved["config"], vwObj{
			"columns": []any{}, "sorts": []any{}, "filter": vwObj{"op": "and", "children": []any{}},
			"wrap_cells": false, "group_by": priority.String(), "group_order": []any{low, nil, high},
			"hidden_groups": []any{nil}, "card_properties": []any{tags},
		}, "unknown groups, repeats, the title and unknown properties are dropped")

		copy := c.must(201, "POST", db+"/views", `{"name": "Board 2", "type": "table", "duplicate_of": "`+view+`"}`).(vwObj)
		if copy["type"] != "board" {
			t.Fatalf("a copy keeps its source's type: %v", copy["type"])
		}
		vwEq(t, copy["config"], saved["config"], "the copy's config")

		vwDeleteProperty(t, f, f.database, priority)
		views = vwDetail(t, f, f.database, nil)["views"].([]any)
		vwEq(t, views[1].(vwObj)["config"], vwObj{
			"columns": []any{}, "sorts": []any{}, "filter": vwObj{"op": "and", "children": []any{}},
			"wrap_cells": false, "group_by": state.String(), "card_properties": []any{tags},
		}, "a deleted group property falls back to the first status, with the default order")
	})
}

func TestMovingACardSetsItsGroupAndItsPlaceInOneRequest(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		priority := vwPropertyOf(t, f, f.database, "Priority", TypeSelect,
			`{"options": [{"name": "High"}, {"name": "Low"}]}`)
		p := priority.String()
		high := vwOption(t, f, f.database, priority, "High")
		low := vwOption(t, f, f.database, priority, "Low")
		a := vwRow(t, f, f.database, "A", vwJSON(t, vwObj{p: high}))
		b := vwRow(t, f, f.database, "B", vwJSON(t, vwObj{p: high}))
		c := vwRow(t, f, f.database, "C", vwJSON(t, vwObj{p: low}))

		moved, err := f.store.MoveRow(vwCtx, f.workspace, f.database, b, f.owner, &c,
			vwValues(t, vwJSON(t, vwObj{p: low})), "req", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		vwEq(t, moved.Values, vwObj{p: low}, "moved values")
		vwWantNames(t, vwDetail(t, f, f.database, nil)["rows"], "A", "C", "B")

		_, err = f.store.MoveRow(vwCtx, f.workspace, f.database, a, f.owner, &b,
			vwValues(t, vwJSON(t, vwObj{p: "bogus"})), "req", timestamp.Now())
		if field := invalidField(err); field != "values."+p {
			t.Fatalf("error %v", err)
		}
		detail := vwDetail(t, f, f.database, nil)
		vwWantNames(t, detail["rows"], "A", "C", "B")
		vwEq(t, detail["rows"].([]any)[0].(vwObj)["values"], vwObj{p: high}, "a bad value moves nothing")
	})
}

func TestBoardsGroupByPeopleAndLanesAndDropFormerMembers(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		db := "databases/" + f.database.String()
		tags := f.tags.String()
		owner := vwPropertyOf(t, f, f.database, "Owner", TypePerson, "").String()
		done := vwPropertyOf(t, f, f.database, "Done", TypeCheckbox, "").String()
		url := vwPropertyOf(t, f, f.database, "Link", TypeURL, "").String()
		member := f.member.String()
		formerID := testdb.User(t, database, "former@example.com")
		testdb.Member(t, database, f.workspace, formerID, "member")
		former := formerID.String()
		me := f.owner.String()
		board := c.must(201, "POST", db+"/views",
			`{"name": "Board", "type": "board", "config": {"group_by": "`+owner+`"}}`).(vwObj)
		path := db + "/views/" + board["id"].(string)
		patch := func(config vwObj) (int, any) { return c.call("PATCH", path, vwJSON(t, vwObj{"config": config})) }

		for _, bad := range []struct {
			config     vwObj
			field, why string
		}{
			{vwObj{"group_by": owner, "sub_group_by": owner}, "config.sub_group_by", "lanes by the column property"},
			{vwObj{"group_by": owner, "sub_group_by": url}, "config.sub_group_by", "a URL cannot group lanes"},
			{vwObj{"group_by": done}, "config.group_by", "a checkbox groups lanes only"},
		} {
			status, body := patch(bad.config)
			vwProblem(t, status, body, 422, "", bad.field, bad.why)
		}

		status, saved := patch(vwObj{
			"group_by":          owner,
			"group_order":       []any{member, nil, "not-an-id", former, me, member},
			"hidden_groups":     []any{former},
			"sub_group_by":      done,
			"sub_group_order":   []any{"true", "maybe", nil, "false"},
			"hidden_sub_groups": []any{"false"},
			"hide_empty_groups": true,
		})
		if status != 200 {
			t.Fatalf("%d %v", status, saved)
		}
		config := func(order, hidden []any) vwObj {
			out := vwObj{
				"columns": []any{}, "sorts": []any{}, "filter": vwObj{"op": "and", "children": []any{}},
				"wrap_cells": false, "group_by": owner, "group_order": order,
				"sub_group_by": done, "sub_group_order": []any{"true", "false"}, "hidden_sub_groups": []any{"false"},
				"hide_empty_groups": true,
			}
			if len(hidden) > 0 {
				out["hidden_groups"] = hidden
			}
			return out
		}
		vwEq(t, saved.(vwObj)["config"], config([]any{member, nil, former, me}, []any{former}),
			"bad ids, repeats and groups a checkbox does not have are dropped")

		f.exec(t, "DELETE FROM memberships WHERE user_id = $1", formerID)
		views := vwDetail(t, f, f.database, nil)["views"].([]any)
		vwEq(t, views[1].(vwObj)["config"], config([]any{member, nil, me}, nil),
			"a user who left the workspace leaves the group order")

		status, body := patch(vwObj{"group_by": tags, "sub_group_by": owner})
		if status != 200 {
			t.Fatalf("%d %v", status, body)
		}
		got := body.(vwObj)["config"].(vwObj)
		if got["group_by"] != tags || got["sub_group_by"] != owner {
			t.Fatalf("a multi-select groups the columns and a person the lanes: %v", got)
		}
		ownerID, _ := id.Parse(owner)
		vwDeleteProperty(t, f, f.database, ownerID)
		views = vwDetail(t, f, f.database, nil)["views"].([]any)
		if _, ok := views[1].(vwObj)["config"].(vwObj)["sub_group_by"]; ok {
			t.Fatalf("a deleted lane property goes: %v", views[1])
		}
	})
}

func TestOneMoveSwapsAPersonAndSetsTheLane(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		owner := vwPropertyOf(t, f, f.database, "Owner", TypePerson, "").String()
		stageID := vwPropertyOf(t, f, f.database, "Stage", TypeSelect,
			`{"options": [{"name": "Now"}, {"name": "Later"}]}`)
		stage := stageID.String()
		later := vwOption(t, f, f.database, stageID, "Later")
		now := vwOption(t, f, f.database, stageID, "Now")
		member := f.member.String()
		otherID := testdb.User(t, database, "other@example.com")
		testdb.Member(t, database, f.workspace, otherID, "member")
		other := otherID.String()
		me := f.owner.String()
		a := vwRow(t, f, f.database, "A", vwJSON(t, vwObj{owner: []any{me, member}, stage: now}))
		b := vwRow(t, f, f.database, "B", "")

		after := vwObj{owner: []any{me, other}, stage: later}
		moved, err := f.store.MoveRow(vwCtx, f.workspace, f.database, a, f.owner, &b,
			vwValues(t, vwJSON(t, after)), "req", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		vwEq(t, moved.Values, after, "the column and the lane change in one request")
		vwWantNames(t, vwDetail(t, f, f.database, nil)["rows"], "B", "A")

		_, err = f.store.MoveRow(vwCtx, f.workspace, f.database, a, f.owner, nil,
			vwValues(t, vwJSON(t, vwObj{owner: []any{id.New().String()}, stage: now})), "req", timestamp.Now())
		if field := invalidField(err); field != "values."+owner {
			t.Fatalf("not a member: %v", err)
		}
		detail := vwDetail(t, f, f.database, nil)
		vwWantNames(t, detail["rows"], "B", "A")
		vwEq(t, detail["rows"].([]any)[1].(vwObj)["values"], after, "a bad value writes neither value")
	})
}

func TestALinkedViewHasItsOwnViewsAndLeavesTheDatabaseViewsAlone(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		db := "databases/" + f.database.String()
		host := vwPage(t, f, "Host", false, nil)
		own := vwDetail(t, f, f.database, nil)["views"].([]any)
		ownView := f.view.String()

		linked := vwLink(t, f, f.database, host)
		link := linked.Link.ID
		if linked.Link.DatabaseID != f.database || linked.Link.HostPageID != host {
			t.Fatalf("link %+v", linked.Link)
		}
		linkedJSON := vwCanon(t, linked).(vwObj)
		vwWantNames(t, linkedJSON["views"], "Table")
		linkView := linked.Views[0].ID.String()
		if linkView == ownView {
			t.Fatal("the link's view is the database's view")
		}
		vwEq(t, linkedJSON["views"].([]any)[0].(vwObj)["config"], own[0].(vwObj)["config"], "copied config")

		// Changes to the link's views stay in the link.
		c.must(200, "PATCH", db+"/views/"+linkView+"?link_id="+link.String(),
			`{"name": "Mine", "config": {"wrap_cells": true}}`)
		c.must(201, "POST", db+"/views", `{"name": "Board", "type": "board", "link_id": "`+link.String()+`"}`)
		through := vwDetail(t, f, f.database, &link)
		vwWantNames(t, through["views"], "Mine", "Board")
		if through["views"].([]any)[0].(vwObj)["config"].(vwObj)["wrap_cells"] != true {
			t.Fatalf("wrap_cells %v", through["views"])
		}
		detail := vwDetail(t, f, f.database, nil)
		vwEq(t, through["rows"], detail["rows"], "the link shows the database's rows")
		vwEq(t, detail["views"], own, "the database's views are untouched")

		// An own view id is not a view of the link, and the other way around.
		status, body := c.call("PATCH", db+"/views/"+ownView+"?link_id="+link.String(), `{"name": "X"}`)
		vwProblem(t, status, body, 404, "database_view_not_found", "", "own view through the link")
		status, body = c.call("DELETE", db+"/views/"+linkView, "")
		vwProblem(t, status, body, 404, "", "", "link view as an own view")

		// The last view of a link stays.
		boardID, _ := id.Parse(through["views"].([]any)[1].(vwObj)["id"].(string))
		if err := f.store.DeleteView(vwCtx, f.workspace, f.database, boardID, &link, f.owner, "req",
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		status, body = c.call("DELETE", db+"/views/"+linkView+"?link_id="+link.String(), "")
		vwProblem(t, status, body, 409, "database_last_view", "", "the last view of a link")

		// A new property shows in the link's views too.
		notes := vwPropertyOf(t, f, f.database, "Notes", TypeText, "")
		through = vwDetail(t, f, f.database, &link)
		var columns []string
		for _, column := range through["views"].([]any)[0].(vwObj)["config"].(vwObj)["columns"].([]any) {
			columns = append(columns, column.(vwObj)["property_id"].(string))
		}
		if !slices.Contains(columns, notes.String()) {
			t.Fatalf("columns %v", columns)
		}
	})
}

func TestALinkOfAnotherDatabaseIsNotFound(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		other, _, _, _ := f.databasePage(t, "Other")
		host := vwPage(t, f, "Host", false, nil)
		link := vwLink(t, f, f.database, host).Link.ID.String()
		c := f.http(t, f.owner)
		for _, call := range []struct{ method, path, body string }{
			{"GET", "databases/" + other.String() + "?link=" + link, ""},
			{"POST", "databases/" + other.String() + "/views", `{"name": "V", "type": "table", "link_id": "` + link + `"}`},
			{"DELETE", "databases/" + other.String() + "/links/" + link, ""},
			{"GET", "databases/" + f.database.String() + "?link=not-an-id", ""},
		} {
			status, body := c.call(call.method, call.path, call.body)
			vwProblem(t, status, body, 404, "database_link_not_found", "", call.method+" "+call.path)
		}
	})
}

func TestALinkNeedsReadAccessToTheDatabaseAndEditAccessToTheHost(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		shared := f.database
		privateDB, _, _, _ := f.databasePage(t, "Diary")
		vwMakePrivate(t, f, privateDB)
		host := vwPage(t, f, "Host", false, nil)
		privateHost := vwPage(t, f, "Mine", true, nil)
		linkAs := func(user, database, host id.ID) error {
			_, err := f.store.CreateLink(vwCtx, f.workspace, database, user, host, nil, "req", timestamp.Now())
			return err
		}

		// A database the member cannot read.
		if err := linkAs(f.member, privateDB, host); err != ErrNotFound {
			t.Fatalf("private database: %v", err)
		}
		// A host page the member cannot see.
		if field := invalidField(linkAs(f.member, shared, privateHost)); field != "host_page_id" {
			t.Fatal("private host: want host_page_id")
		}
		if err := linkAs(f.member, shared, host); err != nil {
			t.Fatal(err)
		}

		// A locked host freezes its linked views, not the database's own views.
		link := vwLink(t, f, shared, host).Link.ID
		vwLock(t, f, host, true)
		createView := func(name string, link *id.ID) error {
			_, err := f.store.CreateView(vwCtx, f.workspace, shared, f.owner,
				NewView{Name: name, ViewType: ViewTable, Link: link}, "req", timestamp.Now())
			return err
		}
		if err := createView("V", &link); err != ErrLocked {
			t.Fatalf("a view of a link on a locked host: %v", err)
		}
		if err := linkAs(f.owner, shared, host); err != ErrLocked {
			t.Fatalf("a link on a locked host: %v", err)
		}
		if err := createView("Own", nil); err != nil {
			t.Fatal(err)
		}

		// A locked database freezes its own views, not a link's.
		vwLock(t, f, host, false)
		vwLock(t, f, shared, true)
		if err := createView("Linked", &link); err != nil {
			t.Fatal(err)
		}
		if err := createView("Own 2", nil); err != ErrLocked {
			t.Fatalf("an own view of a locked database: %v", err)
		}
	})
}

// The purge itself is the pages package's (permanent delete); this checks the database side, the schema's cascade
// from the host page row to its links and their views.
func TestDeletingTheHostForeverRemovesItsLinksAndTheirViews(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		host := vwPage(t, f, "Host", false, nil)
		link := vwLink(t, f, f.database, host).Link.ID
		counts := func() [2]int64 {
			return [2]int64{
				vwCount(t, f, "SELECT COUNT(*) FROM database_links WHERE id = $1", link),
				vwCount(t, f, "SELECT COUNT(*) FROM database_views WHERE link_id = $1", link),
			}
		}

		// A trashed host keeps them.
		f.exec(t, "UPDATE pages SET deleted_at = $1 WHERE id = $2", timestamp.Now(), host)
		if got := counts(); got != [2]int64{1, 1} {
			t.Fatalf("trashed host: %v", got)
		}
		f.exec(t, "UPDATE pages SET deleted_at = NULL WHERE id = $1", host)
		f.exec(t, "DELETE FROM pages WHERE id = $1", host)
		if got := counts(); got != [2]int64{0, 0} {
			t.Fatalf("purged host: %v", got)
		}
		if views := vwDetail(t, f, f.database, nil)["views"].([]any); len(views) != 1 {
			t.Fatalf("views %v", views)
		}
	})
}

// The page duplicate is the pages package's; this runs its database half (CopyDatabaseData, then CopyLinks, as
// pages/trash.go calls them) on copies of the host and its inline database. The block props rewrite is pages'.
func TestDuplicatingAPageCopiesItsInlineDatabaseAndItsLinkedViews(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		elsewhere := f.database
		host := vwPage(t, f, "Host", false, nil)
		inline, _, _, _ := f.databasePage(t, "Inline")
		f.exec(t, "UPDATE pages SET parent_id = $1 WHERE id = $2", host, inline)
		inlineLink := vwLink(t, f, inline, host)
		link := inlineLink.Link.ID
		notes := vwPropertyOf(t, f, inline, "Notes", TypeText, "")
		c.must(200, "PATCH", "databases/"+inline.String()+"/views/"+inlineLink.Views[0].ID.String()+"?link_id="+
			link.String(), `{"config": {"sorts": [{"property_id": "`+notes.String()+`", "direction": "desc"}]}}`)
		outside := vwLink(t, f, elsewhere, host).Link.ID
		content := []any{
			vwObj{"id": "a", "type": "database", "props": vwObj{"databaseId": inline.String(), "linkId": ""}},
			LinkBlock(inline, link), LinkBlock(elsewhere, outside),
		}
		if found := BlockLinks(content); !slices.Equal(found, []id.ID{link, outside}) {
			t.Fatalf("block links %v", found)
		}

		hostCopy := vwPage(t, f, "Host (copy)", false, nil)
		inlineCopy, _, _, _ := f.databasePage(t, "Inline (copy)")
		f.exec(t, "DELETE FROM database_views WHERE database_id = $1", inlineCopy)
		f.exec(t, "DELETE FROM database_properties WHERE database_id = $1", inlineCopy)
		f.exec(t, "UPDATE pages SET parent_id = $1 WHERE id = $2", hostCopy, inlineCopy)
		pages := map[id.ID]id.ID{host: hostCopy, inline: inlineCopy}
		copies := []LinkCopy{
			{LinkID: link, CopyID: id.New(), DatabaseID: inline, HostPageID: hostCopy},
			{LinkID: outside, CopyID: id.New(), DatabaseID: elsewhere, HostPageID: hostCopy},
		}
		tx, err := database.ImmediateTransaction(vwCtx)
		if err != nil {
			t.Fatal(err)
		}
		now := timestamp.Now()
		propertyIDs, err := CopyDatabaseData(vwCtx, tx, f.workspace, []id.ID{inline}, pages, nil, nil, f.owner, now)
		if err != nil {
			t.Fatal(err)
		}
		if err := CopyLinks(vwCtx, tx, f.workspace, copies, pages, propertyIDs, f.owner, now); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		// The copied link shows the copied database, its view sorted by the copied property.
		copied := vwDetail(t, f, inlineCopy, &copies[0].CopyID)
		copiedNotes := vwPropertyNamed(t, copied, "Notes")
		if copiedNotes == notes.String() {
			t.Fatal("the copy shares the original property")
		}
		vwEq(t, copied["views"].([]any)[0].(vwObj)["config"].(vwObj)["sorts"],
			[]any{vwObj{"property_id": copiedNotes, "direction": "desc"}}, "copied sorts")
		vwWantNames(t, copied["views"], "Table")
		// The copy of the outside link still shows the original database, from the copied host.
		vwWantNames(t, vwDetail(t, f, elsewhere, &copies[1].CopyID)["views"], "Table")
		var hostOfCopy string
		if err := database.Pool().QueryRowContext(vwCtx, "SELECT host_page_id FROM database_links WHERE id = $1",
			copies[1].CopyID).Scan(&hostOfCopy); err != nil {
			t.Fatal(err)
		}
		if hostOfCopy != hostCopy.String() {
			t.Fatalf("host %s, want %s", hostOfCopy, hostCopy)
		}
		// The originals are untouched.
		original := vwDetail(t, f, inline, &link)
		vwEq(t, original["views"].([]any)[0].(vwObj)["config"].(vwObj)["sorts"],
			[]any{vwObj{"property_id": notes.String(), "direction": "desc"}}, "original sorts")
	})
}

func TestFooterCalculationsFitTheirPropertyType(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		name := f.title.String()
		price := vwPropertyOf(t, f, f.database, "Price", TypeNumber, "")
		path := "databases/" + f.database.String() + "/views/" + f.view.String()

		saved := c.must(200, "PATCH", path, vwJSON(t, vwObj{"config": vwObj{"calculations": vwObj{
			price.String(): "sum", name: "count_values", id.New().String(): "count_all",
		}}})).(vwObj)
		vwEq(t, saved["config"].(vwObj)["calculations"], vwObj{name: "count_values", price.String(): "sum"},
			"a calculation of an unknown property is dropped")

		status, body := c.call("PATCH", path, vwJSON(t, vwObj{"config": vwObj{"calculations": vwObj{name: "sum"}}}))
		vwProblem(t, status, body, 422, "", "config.calculations."+name, "a sum of the title")

		// A type change to checkbox drops the sum; the title's count stays.
		checkbox := TypeCheckbox
		if _, err := f.store.UpdateProperty(vwCtx, f.workspace, f.database, price, f.owner,
			PropertyChanges{Type: &checkbox}, "req", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		views := vwDetail(t, f, f.database, nil)["views"].([]any)
		vwEq(t, views[0].(vwObj)["config"].(vwObj)["calculations"], vwObj{name: "count_values"}, "after the change")
	})
}

func TestFiltersNestAndOrGroupsThreeLevelsDeep(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		name, tags := f.title.String(), f.tags.String()
		path := "databases/" + f.database.String() + "/views/" + f.view.String()
		rule := func(property, value string) vwObj {
			return vwObj{"property_id": property, "operator": "contains", "value": value}
		}
		group := func(op string, children ...any) vwObj { return vwObj{"op": op, "children": children} }
		tagsRule := vwObj{"property_id": tags, "operator": "is_empty", "value": nil}
		setFilter := func(filter any) (int, any) {
			return c.call("PATCH", path, vwJSON(t, vwObj{"config": vwObj{"filter": filter}}))
		}
		filterOf := func() any {
			return vwDetail(t, f, f.database, nil)["views"].([]any)[0].(vwObj)["config"].(vwObj)["filter"]
		}

		filter := group("and", rule(name, "a"), group("or", rule(name, "b"), group("and", rule(name, "c"), tagsRule)))
		status, saved := setFilter(filter)
		if status != 200 {
			t.Fatalf("%d %v", status, saved)
		}
		vwEq(t, saved.(vwObj)["config"].(vwObj)["filter"], filter, "3 levels are kept as sent")

		many := func(count int) []any {
			out := make([]any, count)
			for i := range out {
				out[i] = rule(name, "x")
			}
			return out
		}
		for _, bad := range []struct {
			filter any
			field  string
		}{
			{group("and", rule(name, "a"), group("or", group("and", group("or", rule(name, "d"))))),
				"config.filter.children[1].children[0].children[0]"},
			{group("or", group("and", vwObj{"property_id": name, "operator": ">", "value": 1})),
				"config.filter.children[0].children[0].operator"},
			// A root group of 11 to 20 is an old flat filter: repair nests the overflow instead.
			{group("and", group("or", many(11)...)), "config.filter.children[0].children"},
			{group("and", group("or", many(10)...), group("or", many(10)...), rule(name, "one too many")),
				"config.filter"},
			{vwObj{"rules": []any{}}, "config"},
		} {
			status, body := setFilter(bad.filter)
			vwProblem(t, status, body, 422, "", bad.field, vwJSON(t, bad.filter))
		}

		// Deleting Tags drops its rule; the group it leaves with one rule stays.
		vwDeleteProperty(t, f, f.database, f.tags)
		vwEq(t, filterOf(), group("and", rule(name, "a"), group("or", rule(name, "b"), group("and", rule(name, "c")))),
			"repaired filter")
		// A group whose only rule goes is dropped.
		lonely := vwPropertyOf(t, f, f.database, "Lonely", TypeText, "")
		if status, body := setFilter(group("and", rule(name, "a"), group("or", rule(lonely.String(), "z")))); status != 200 {
			t.Fatalf("%d %v", status, body)
		}
		vwDeleteProperty(t, f, f.database, lonely)
		vwEq(t, filterOf(), group("and", rule(name, "a")), "the emptied group goes")
	})
}

func TestTheFilterMigrationTurnsP1RulesIntoTheRootAndGroup(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		rules := []any{vwObj{"property_id": f.title.String(), "operator": "contains", "value": "rust"}}
		// The view as P1 stored it, and the migration not yet run.
		f.exec(t, "UPDATE database_views SET config_json = $1 WHERE id = $2", vwJSON(t, vwObj{
			"columns": []any{}, "sorts": []any{}, "filter": vwObj{"rules": rules}, "wrap_cells": true}), f.view)
		f.exec(t, "DELETE FROM schema_migrations WHERE version = 89")
		runner, err := db.Embedded("test")
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.Run(vwCtx, database); err != nil {
			t.Fatal(err)
		}
		config := vwDetail(t, f, f.database, nil)["views"].([]any)[0].(vwObj)["config"].(vwObj)
		vwEq(t, config["filter"], vwObj{"op": "and", "children": rules}, "migrated filter")
		if config["wrap_cells"] != true {
			t.Fatalf("wrap_cells %v", config["wrap_cells"])
		}
	})
}

// The page search route (snippets, highlights) is the pages package's; this checks what the database side feeds
// it: pages.property_text, which the page_search triggers index, and RowSearchLines, which the snippets read.
func TestSearchFindsRowsByTheirPropertyValues(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		stage := vwPropertyOf(t, f, f.database, "Stage", TypeSelect, `{"options": [{"name": "Reading"}]}`)
		reading := vwOption(t, f, f.database, stage, "Reading")
		ticket := vwPropertyOf(t, f, f.database, "Ticket", TypeText, "")
		owner := vwPropertyOf(t, f, f.database, "Owner", TypePerson, "")
		row := vwRow(t, f, f.database, "Paper", vwJSON(t, vwObj{
			stage.String(): reading, ticket.String(): "ACME-12", owner.String(): []any{f.owner.String()},
		}))

		vwWantText(t, f, row, "Reading\nACME-12", "person names and property names are not indexed")
		lines, err := RowSearchLines(vwCtx, database, f.workspace, f.owner, []id.ID{row, f.database})
		if err != nil {
			t.Fatal(err)
		}
		want := []SearchLine{{Name: "Stage", Text: "Reading"}, {Name: "Ticket", Text: "ACME-12"}}
		if !reflect.DeepEqual(lines, map[id.ID][]SearchLine{row: want}) {
			t.Fatalf("lines %v", lines)
		}

		// A rename of the option finds the new name, not the old.
		if _, err := f.store.UpdateProperty(vwCtx, f.workspace, f.database, stage, f.owner, PropertyChanges{
			Config: []byte(`{"options": [{"id": "` + reading + `", "name": "Finished"}]}`)}, "req",
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		vwWantText(t, f, row, "Finished\nACME-12", "renamed option")

		// A value write is found at once; a property delete removes its words.
		if _, err := f.store.UpdateValues(vwCtx, f.workspace, f.database, row, f.owner,
			vwValues(t, vwJSON(t, vwObj{ticket.String(): "ZEBRA-7"})), "req", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		vwWantText(t, f, row, "Finished\nZEBRA-7", "value write")
		vwDeleteProperty(t, f, f.database, ticket)
		if ran := f.runSearchTextJobs(t); ran != 1 {
			t.Fatalf("property delete queued %d search text jobs", ran)
		}
		vwWantText(t, f, row, "Finished", "property delete")

		// A copy of the database copies the searchable values of its rows (the database half of the duplicate).
		dbCopy, _, _, _ := f.databasePage(t, "Tasks DB (copy)")
		f.exec(t, "DELETE FROM database_views WHERE database_id = $1", dbCopy)
		f.exec(t, "DELETE FROM database_properties WHERE database_id = $1", dbCopy)
		rowCopy := vwPage(t, f, "Paper", false, &dbCopy)
		f.exec(t, "UPDATE pages SET property_text = NULL WHERE id = $1", rowCopy)
		tx, err := database.ImmediateTransaction(vwCtx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := CopyDatabaseData(vwCtx, tx, f.workspace, []id.ID{f.database},
			map[id.ID]id.ID{f.database: dbCopy, row: rowCopy}, nil, nil, f.owner, timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		vwWantText(t, f, rowCopy, "Finished", "the copied row")
		if err := integrity.NewService(database).Full(vwCtx); err != nil {
			t.Fatal(err)
		}
	})
}

// The search text job that a property delete queues may die after its retries: the hourly fill alone then drops
// the deleted values from the search text.
func TestTheHourlyFillDropsTheValuesOfADeletedProperty(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		stage := vwPropertyOf(t, f, f.database, "Stage", TypeSelect, `{"options": [{"name": "Reading"}]}`)
		reading := vwOption(t, f, f.database, stage, "Reading")
		ticket := vwPropertyOf(t, f, f.database, "Ticket", TypeText, "")
		row := vwRow(t, f, f.database, "Paper", vwJSON(t, vwObj{stage.String(): reading, ticket.String(): "ACME-12"}))
		vwWantText(t, f, row, "Reading\nACME-12", "before the delete")
		vwDeleteProperty(t, f, f.database, ticket)
		f.exec(t, "DELETE FROM jobs WHERE kind = $1", SearchTextJob)
		for {
			filled, err := f.store.FillSearchText(vwCtx)
			if err != nil {
				t.Fatal(err)
			}
			if filled == 0 {
				break
			}
		}
		vwWantText(t, f, row, "Reading", "the hourly fill after a property delete")
	})
}

// The search route is the pages package's; the backfill's effect is property_text, which the page_search
// triggers index.
func TestTheSearchTextBackfillFillsMissingRowsOnce(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		note := vwPropertyOf(t, f, f.database, "Note", TypeText, "").String()
		for index := range 3 {
			vwRow(t, f, f.database, "Row "+string(rune('0'+index)),
				vwJSON(t, vwObj{note: "quokka " + string(rune('0'+index))}))
		}
		// Rows as migration 0083 leaves them.
		f.exec(t, "UPDATE pages SET property_text = NULL WHERE parent_id = $1", f.database)

		fill := func() int {
			filled, err := f.store.FillSearchText(vwCtx)
			if err != nil {
				t.Fatal(err)
			}
			return filled
		}
		if got := fill(); got != 3 {
			t.Fatalf("first run filled %d", got)
		}
		if got := fill(); got != 0 {
			t.Fatalf("second run filled %d", got)
		}
		texts := func() []string {
			rows, err := database.Pool().QueryContext(vwCtx,
				"SELECT property_text FROM pages WHERE parent_id = $1 ORDER BY title", f.database)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var out []string
			for rows.Next() {
				var text *string
				if err := rows.Scan(&text); err != nil {
					t.Fatal(err)
				}
				if text == nil {
					out = append(out, "<null>")
				} else {
					out = append(out, *text)
				}
			}
			return out
		}
		filled := texts()
		if !slices.Equal(filled, []string{"quokka 0", "quokka 1", "quokka 2"}) {
			t.Fatalf("texts %v", filled)
		}
		if got := fill(); got != 0 {
			t.Fatalf("third run filled %d", got)
		}
		if got := texts(); !slices.Equal(got, filled) {
			t.Fatalf("a second run changes nothing: %v", got)
		}
		if err := integrity.NewService(database).Full(vwCtx); err != nil {
			t.Fatal(err)
		}
	})
}
