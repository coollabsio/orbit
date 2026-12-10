package databases

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// The token API and MCP cases, on the store.

const agentOrigin = "https://orbit.example"

// agentSeed is "Tasks DB" with Stage (select Idea, Doing, Done), Points (number) and Owner (person), and five
// rows in this manual order:
//
//	| Title   | Stage | Points | Owner  |
//	| Alpha   | Idea  | 3      | owner  |
//	| Beta    | Doing | 1      | member |
//	| Gamma   | Done  | 2      |        |
//	| Delta   | Doing | 5      | owner  |
//	| Epsilon |       |        |        |
type agentSeed struct {
	*fixture
	stage, points, ownerProp id.ID
	rows                     map[string]id.ID
}

func decodeJSON(t *testing.T, text string) any {
	t.Helper()
	var value any
	if err := jsonx.Decode([]byte(text), &value); err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return value
}

func encodeJSON(t *testing.T, value any) string {
	t.Helper()
	text, err := jsonx.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

func (f *fixture) addProperty(t *testing.T, name string, propertyType PropertyType, config string) id.ID {
	t.Helper()
	input := NewProperty{Name: &name, Type: propertyType}
	if config != "" {
		input.Config = []byte(config)
	}
	property, err := f.store.CreateProperty(context.Background(), f.workspace, f.database, f.owner, input, "req",
		timestamp.Now())
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return property.ID
}

// agentRow creates a row from values as agents send them.
func (f *fixture) agentRow(t *testing.T, title, values string) id.ID {
	t.Helper()
	ctx := context.Background()
	raw := decodeJSON(t, values).(map[string]any)
	parsed, err := f.store.AgentValues(ctx, f.workspace, f.database, f.owner, raw)
	if err != nil {
		t.Fatalf("%s: %v", title, err)
	}
	row, err := f.store.CreateRow(ctx, f.workspace, f.database, f.owner, NewRow{Title: title, Values: parsed}, "req",
		timestamp.Now())
	if err != nil {
		t.Fatalf("%s: %v", title, err)
	}
	return row.ID
}

func newAgentSeed(t *testing.T, database *db.Database) *agentSeed {
	t.Helper()
	s := &agentSeed{fixture: newFixture(t, database), rows: map[string]id.ID{}}
	s.stage = s.addProperty(t, "Stage", TypeSelect, `{"options":[{"name":"Idea"},{"name":"Doing"},{"name":"Done"}]}`)
	s.points = s.addProperty(t, "Points", TypeNumber, "")
	s.ownerProp = s.addProperty(t, "Owner", TypePerson, "")
	for _, row := range [][2]string{
		{"Alpha", `{"Stage": "Idea", "Points": 3.0, "Owner": ["owner@example.com"]}`},
		{"Beta", `{"Stage": "Doing", "Points": 1, "Owner": ["member@example.com"]}`},
		{"Gamma", `{"Stage": "Done", "Points": 2}`},
		{"Delta", `{"Stage": "Doing", "Points": 5, "Owner": ["me"]}`},
		{"Epsilon", `{}`},
	} {
		s.rows[row[0]] = s.agentRow(t, row[0], row[1])
	}
	return s
}

func (s *agentSeed) query(t *testing.T, input AgentQuery) AgentRowPage {
	t.Helper()
	page, err := s.store.AgentQuery(context.Background(), s.workspace, s.database, s.owner, input, agentOrigin)
	if err != nil {
		t.Fatalf("%+v: %v", input, err)
	}
	return page
}

// queryJSON runs a query whose filter and sorts are JSON text ("" for none).
func (s *agentSeed) queryJSON(t *testing.T, filter, sorts string) []string {
	t.Helper()
	input := AgentQuery{}
	if filter != "" {
		input.Filter = decodeJSON(t, filter)
	}
	if sorts != "" {
		input.Sorts = decodeJSON(t, sorts)
	}
	return titles(s.query(t, input))
}

func titles(page AgentRowPage) []string {
	out := make([]string, len(page.Items))
	for i, row := range page.Items {
		out[i] = row.Title
	}
	return out
}

func invalidField(err error) string {
	var invalid *InvalidError
	if errors.As(err, &invalid) {
		return invalid.Field
	}
	return ""
}

func wantTitles(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("titles %v, want %v", got, want)
	}
}

func TestAgentDatabaseShowsPropertiesOptionsViewsAndTemplates(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newAgentSeed(t, database)
		ctx := context.Background()
		template, err := s.store.CreateTemplate(ctx, s.workspace, s.database, s.owner, NewTemplate{Name: "Weekly"},
			"req", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		schema, err := s.store.AgentDatabase(ctx, s.workspace, s.database, s.owner, agentOrigin)
		if err != nil {
			t.Fatal(err)
		}
		if schema.URL != agentOrigin+"/docs/"+s.database.String()+"?workspace="+s.workspace.String() ||
			schema.Title != "Tasks DB" || schema.Locked || schema.RowCount != 5 {
			t.Fatalf("schema head %+v", schema)
		}
		var names []string
		for _, property := range schema.Properties {
			names = append(names, property.Name+":"+string(property.Type))
		}
		if want := []string{"Name:title", "Tags:multi_select", "Stage:select", "Points:number", "Owner:person"}; !slices.Equal(names, want) {
			t.Fatalf("properties %v", names)
		}
		stage := schema.Properties[2]
		if stage.ID != s.stage || len(stage.Options) != 3 || stage.Options[1].Name != "Doing" {
			t.Fatalf("stage %+v", stage)
		}
		text := encodeJSON(t, schema)
		for _, part := range []string{
			`"views":[{"id":"` + s.view.String() + `","name":"Table","type":"table"}]`,
			`"templates":[{"id":"` + template.ID.String() + `","name":"Weekly"}]`,
			// Tags has no options: an empty list, no config; Points keeps the rest of its config.
			`"name":"Tags","type":"multi_select","options":[]}`,
			`"name":"Points","type":"number","config":{"format":"number"}}`,
			`"name":"Name","type":"title"}`,
			`"icon":null,"url":`,
		} {
			if !strings.Contains(text, part) {
				t.Fatalf("schema lacks %s:\n%s", part, text)
			}
		}
		if strings.Contains(text, `"group"`) {
			t.Fatalf("select options have no group: %s", text)
		}
	})
}

func TestAgentValuesTakeNamesIdsOptionsAndPeople(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newAgentSeed(t, database)
		ctx := context.Background()
		page := s.query(t, AgentQuery{})
		alpha := page.Items[0]
		if alpha.ID != s.rows["Alpha"] || alpha.URL != agentOrigin+"/docs/"+alpha.ID.String()+"?workspace="+s.workspace.String() {
			t.Fatalf("alpha %+v", alpha)
		}
		owner := `{"id":"` + s.owner.String() + `","name":"owner@example.com"}`
		if got, want := encodeJSON(t, alpha.Values),
			`{"Owner":[`+owner+`],"Points":3.0,"Stage":"Idea","Tags":null}`; got != want {
			t.Fatalf("alpha values\n got %s\nwant %s", got, want)
		}
		if got := encodeJSON(t, alpha.CreatedBy); got != owner {
			t.Fatalf("created_by %s", got)
		}
		member := `[{"id":"` + s.member.String() + `","name":"member@example.com"}]`
		if got := encodeJSON(t, page.Items[1].Values["Owner"]); got != member {
			t.Fatalf("beta owner %s", got)
		}
		if strings.Contains(encodeJSON(t, alpha), "hidden_links") {
			t.Fatal("hidden_links is left out when empty")
		}

		// Keys by id, by exact name and by a name in another letter case; an option by a name in another letter
		// case; a person by email.
		raw := decodeJSON(t, `{"`+s.points.String()+`": 8, "stage": "doNE", "OWNER": ["member@example.com"]}`).(map[string]any)
		values, err := s.store.AgentValues(ctx, s.workspace, s.database, s.owner, raw)
		if err != nil {
			t.Fatal(err)
		}
		epsilon := s.rows["Epsilon"]
		if _, err := s.store.UpdateValues(ctx, s.workspace, s.database, epsilon, s.owner, values, "req",
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		row, err := s.store.AgentRow(ctx, s.workspace, s.database, epsilon, s.owner, agentOrigin)
		if err != nil {
			t.Fatal(err)
		}
		if got := encodeJSON(t, row.Values); got != `{"Owner":`+member+`,"Points":8,"Stage":"Done","Tags":null}` &&
			got != `{"Owner":`+member+`,"Points":8.0,"Stage":"Done","Tags":null}` {
			t.Fatalf("epsilon values %s", got)
		}

		// An unknown option, an email of no member and a shared name are refused with the key the agent sent.
		for _, values := range []string{`{"stage": "Shipped"}`, `{"Owner": ["nobody@example.com"]}`} {
			_, err := s.store.AgentValues(ctx, s.workspace, s.database, s.owner, decodeJSON(t, values).(map[string]any))
			key := strings.Split(values, `"`)[1]
			if invalidField(err) != "values."+key {
				t.Fatalf("%s: %v", values, err)
			}
		}
		first := s.addProperty(t, "Note", TypeText, "")
		second := s.addProperty(t, "Note", TypeText, "")
		_, err = s.store.AgentValues(ctx, s.workspace, s.database, s.owner, map[string]any{"note": "x"})
		if invalidField(err) != "values.note" {
			t.Fatalf("shared name: %v", err)
		}
		_, err = s.store.AgentQuery(ctx, s.workspace, s.database, s.owner,
			AgentQuery{Sorts: decodeJSON(t, `[{"property_id": "Note"}]`)}, agentOrigin)
		if invalidField(err) != "sorts[0].property_id" {
			t.Fatalf("shared sort: %v", err)
		}
		values, err = s.store.AgentValues(ctx, s.workspace, s.database, s.owner,
			map[string]any{first.String(): "one", second.String(): "two"})
		if err != nil {
			t.Fatal(err)
		}
		gamma := s.rows["Gamma"]
		if _, err := s.store.UpdateValues(ctx, s.workspace, s.database, gamma, s.owner, values, "req",
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		row, err = s.store.AgentRow(ctx, s.workspace, s.database, gamma, s.owner, agentOrigin)
		if err != nil {
			t.Fatal(err)
		}
		if row.Values[first.String()] != "one" || row.Values[second.String()] != "two" || row.Values["Note"] != nil {
			t.Fatalf("shared names show by id: %v", row.Values)
		}

		// A later write error on values.<id> names the key the agent sent.
		raw = map[string]any{"Points": "many", "stage": "Idea"}
		values, err = s.store.AgentValues(ctx, s.workspace, s.database, s.owner, raw)
		if err != nil {
			t.Fatal(err)
		}
		ids := []id.ID{values[0].PropertyID, values[1].PropertyID}
		_, err = s.store.UpdateValues(ctx, s.workspace, s.database, gamma, s.owner, values, "req", timestamp.Now())
		if got := invalidField(AgentValueError(err, raw, ids)); got != "values.Points" {
			t.Fatalf("named error %q (%v)", got, err)
		}
		if _, err := s.store.AgentValues(ctx, s.workspace, s.database, s.owner, map[string]any{"Name": "x"}); invalidField(err) != "values.Name" {
			t.Fatalf("title value: %v", err)
		}
	})
}

func TestAgentQueryFiltersAndSortsByNamesAndViews(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newAgentSeed(t, database)
		ctx := context.Background()
		page := s.query(t, AgentQuery{
			Filter: decodeJSON(t, `{"op": "or", "children": [
				{"property_id": "stage", "operator": "is", "value": ["doing"]},
				{"property_id": "`+s.points.String()+`", "operator": ">=", "value": 3}]}`),
			Sorts: decodeJSON(t, `[{"property_id": "Points", "direction": "desc"}]`),
		})
		wantTitles(t, titles(page), "Delta", "Alpha", "Beta")
		if page.Total != 3 || page.NextCursor != nil {
			t.Fatalf("page %+v", page)
		}
		wantTitles(t, s.queryJSON(t, `{"property_id": "`+s.ownerProp.String()+`", "operator": "contains", "value": ["me"]}`,
			`[{"property_id": "Points"}]`), "Alpha", "Delta")
		wantTitles(t, s.queryJSON(t, `{"property_id": "Owner", "operator": "contains", "value": ["member@example.com"]}`, ""),
			"Beta")
		wantTitles(t, s.queryJSON(t, "", `[{"property_id": "Points", "direction": "asc"}]`),
			"Beta", "Gamma", "Alpha", "Delta", "Epsilon")

		// A view with a filter (Points is not empty) and a sort (Name descending).
		config := DefaultViewConfig()
		config.Columns = []ViewColumn{}
		config.Filter = AllRules([]FilterRule{{PropertyID: s.points, Operator: OpIsNotEmpty}})
		config.Sorts = []ViewSort{{PropertyID: s.title, Direction: SortDesc}}
		if _, err := s.store.UpdateView(ctx, s.workspace, s.database, s.view, s.owner,
			ViewChanges{Config: &config}, "req", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		view := s.view
		wantTitles(t, titles(s.query(t, AgentQuery{ViewID: &view})), "Gamma", "Delta", "Beta", "Alpha")
		wantTitles(t, titles(s.query(t, AgentQuery{ViewID: &view,
			Filter: decodeJSON(t, `{"property_id": "Stage", "operator": "is_not", "value": ["Done"]}`)})),
			"Delta", "Beta", "Alpha")
		wantTitles(t, titles(s.query(t, AgentQuery{ViewID: &view,
			Sorts: decodeJSON(t, `[{"property_id": "Points", "direction": "desc"}]`)})),
			"Delta", "Alpha", "Gamma", "Beta")
		wantTitles(t, titles(s.query(t, AgentQuery{ViewID: &view, Sorts: []any{}})),
			"Alpha", "Beta", "Gamma", "Delta")
		unknown := id.New()
		if _, err := s.store.AgentQuery(ctx, s.workspace, s.database, s.owner, AgentQuery{ViewID: &unknown},
			agentOrigin); !errors.Is(err, ErrViewNotFound) {
			t.Fatalf("unknown view: %v", err)
		}
	})
}

func TestAgentQueryCursorsPageOneQueryAndBadInputsNameTheirField(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newAgentSeed(t, database)
		ctx := context.Background()
		limit := func(n int) *int { return &n }
		sorts := func() any { return decodeJSON(t, `[{"property_id": "Name"}]`) }
		var cursor *string
		for _, want := range [][]string{{"Alpha", "Beta"}, {"Delta", "Epsilon"}, {"Gamma"}} {
			page := s.query(t, AgentQuery{Sorts: sorts(), Limit: limit(2), Cursor: cursor})
			wantTitles(t, titles(page), want...)
			if page.Total != 5 {
				t.Fatalf("total %d", page.Total)
			}
			cursor = page.NextCursor
		}
		if cursor != nil {
			t.Fatal("the last page has no next_cursor")
		}
		old := s.query(t, AgentQuery{Sorts: sorts(), Limit: limit(2)}).NextCursor
		if old == nil {
			t.Fatal("the first page has a next_cursor")
		}
		tz, view := "Europe/Budapest", s.view
		for i, changed := range []AgentQuery{
			{Sorts: decodeJSON(t, `[{"property_id": "Name", "direction": "desc"}]`)},
			{Sorts: sorts(), TZ: &tz},
			{Sorts: sorts(), ViewID: &view},
			{Sorts: sorts(), Filter: decodeJSON(t, `{"property_id": "Points", "operator": "is_not_empty"}`)},
		} {
			changed.Limit, changed.Cursor = limit(2), old
			_, err := s.store.AgentQuery(ctx, s.workspace, s.database, s.owner, changed, agentOrigin)
			if !errors.Is(err, ErrInvalidCursor) {
				t.Fatalf("changed query %d: %v", i, err)
			}
		}
		// A different limit is the same query: the cursor continues.
		wantTitles(t, titles(s.query(t, AgentQuery{Sorts: sorts(), Limit: limit(100), Cursor: old})),
			"Delta", "Epsilon", "Gamma")

		mars := "Mars/Olympus"
		for _, bad := range []string{"50.nope", "", strings.Repeat("a", 8_193), "eyJ2IjoiIn0"} {
			_, err := s.store.AgentQuery(ctx, s.workspace, s.database, s.owner,
				AgentQuery{Sorts: sorts(), Cursor: &bad}, agentOrigin)
			if !errors.Is(err, ErrInvalidCursor) {
				t.Fatalf("cursor %q: %v", bad, err)
			}
		}
		for _, c := range []struct {
			input AgentQuery
			field string
		}{
			{AgentQuery{Limit: limit(0)}, "limit"},
			{AgentQuery{Limit: limit(101)}, "limit"},
			{AgentQuery{TZ: &mars}, "tz"},
			{AgentQuery{Filter: decodeJSON(t, `{"property_id": "Size", "operator": "is_empty"}`)}, "filter.property_id"},
			{AgentQuery{Filter: decodeJSON(t, `{"op": "and", "children": [{"property_id": "Points", "operator": "contains", "value": "1"}]}`)},
				"filter.children[0].operator"},
			{AgentQuery{Filter: decodeJSON(t, `{"op": "xor", "children": []}`)}, "filter.op"},
			{AgentQuery{Filter: decodeJSON(t, `{"property_id": "Points", "operator": "near"}`)}, "filter.operator"},
			{AgentQuery{Sorts: decodeJSON(t, `[{"property_id": "Points", "direction": "up"}]`)}, "sorts[0].direction"},
			{AgentQuery{Sorts: decodeJSON(t, `{"property_id": "Points"}`)}, "sorts"},
		} {
			_, err := s.store.AgentQuery(ctx, s.workspace, s.database, s.owner, c.input, agentOrigin)
			if invalidField(err) != c.field {
				t.Fatalf("%+v: %v, want %s", c.input, err, c.field)
			}
		}
		page := s.query(t, AgentQuery{Limit: limit(100), TZ: &tz})
		if page.Total != 5 || len(page.Items) != 5 {
			t.Fatalf("page %+v", page)
		}
	})
}

func TestAgentTrashRowsCountsLiveRows(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newAgentSeed(t, database)
		ctx := context.Background()
		trash := func(ids ...id.ID) uint64 {
			t.Helper()
			count, err := s.store.AgentTrashRows(ctx, s.workspace, s.database, s.owner, ids, "req", timestamp.Now())
			if err != nil {
				t.Fatal(err)
			}
			return count
		}
		if got := trash(s.rows["Alpha"]); got != 1 {
			t.Fatalf("trashed %d", got)
		}
		// Alpha is in the trash already, an unknown id and the database itself are no rows.
		if got := trash(s.rows["Alpha"], s.rows["Beta"], s.rows["Beta"], id.New(), s.database); got != 1 {
			t.Fatalf("trashed %d", got)
		}
		for _, ids := range [][]id.ID{{}, make([]id.ID, 101)} {
			if _, err := s.store.AgentTrashRows(ctx, s.workspace, s.database, s.owner, ids, "req",
				timestamp.Now()); invalidField(err) != "row_ids" {
				t.Fatalf("%d ids: %v", len(ids), err)
			}
		}
		wantTitles(t, titles(s.query(t, AgentQuery{})), "Gamma", "Delta", "Epsilon")
	})
}

func TestAgentSchemaToolsKeepOptionsThatAgentsSendByName(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newAgentSeed(t, database)
		ctx := context.Background()
		owner := s.owner
		update := func(key string, changes AgentPropertyChanges) (PropertyUpdate, error) {
			return s.store.AgentUpdateProperty(ctx, s.workspace, s.database, owner, key, changes, "req", timestamp.Now())
		}
		before, err := s.store.Properties(ctx, s.workspace, s.database, owner)
		if err != nil {
			t.Fatal(err)
		}
		stage := findProperty(before, s.stage).Kind
		idOf := func(kind PropertyKind, name string) string {
			for _, option := range kind.Options {
				if option.Name == name {
					return option.ID
				}
			}
			t.Fatalf("no option %s", name)
			return ""
		}

		// add_options skips a name the property has (in any letter case) and appends the rest.
		added, err := update("stage", AgentPropertyChanges{AddOptions: decodeJSON(t, `["doing", {"name": "Blocked", "color": "red"}]`).([]any)})
		if err != nil {
			t.Fatal(err)
		}
		text := encodeJSON(t, added.Property.Config)
		for _, part := range []string{`"name":"Idea"`, `"name":"Doing"`, `"name":"Done"`, `{"color":"red","id":`} {
			if !strings.Contains(text, part) {
				t.Fatalf("added config lacks %s: %s", part, text)
			}
		}
		if strings.Count(text, `"name"`) != 4 || !strings.HasSuffix(text, `"name":"Blocked"}]}`) {
			t.Fatalf("added config %s", text)
		}

		// A config by names keeps each option's id, so values stay; a left-out option is removed.
		replaced, err := update(s.stage.String(), AgentPropertyChanges{Config: decodeJSON(t, `{"options": ["Doing", "Blocked", "Idea"]}`)})
		if err != nil {
			t.Fatal(err)
		}
		properties, err := s.store.Properties(ctx, s.workspace, s.database, owner)
		if err != nil {
			t.Fatal(err)
		}
		after := findProperty(properties, s.stage).Kind
		if idOf(after, "Doing") != idOf(stage, "Doing") || idOf(after, "Idea") != idOf(stage, "Idea") ||
			after.Options[1].Color != "red" || replaced.Cleared != 1 {
			t.Fatalf("replaced %+v, options %+v", replaced, after.Options)
		}
		var stages []any
		for _, row := range s.query(t, AgentQuery{}).Items {
			stages = append(stages, row.Values["Stage"])
		}
		if want := []any{"Idea", "Doing", nil, "Doing", nil}; !reflect.DeepEqual(stages, want) {
			t.Fatalf("stages %v", stages)
		}

		created, err := s.store.AgentCreateProperty(ctx, s.workspace, s.database, owner, " Size ", "select",
			decodeJSON(t, `{"options": ["S", "M"]}`), nil, "req", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		if created.Name != "Size" || !strings.Contains(encodeJSON(t, created.Config), `"name":"M"`) {
			t.Fatalf("created %+v", created)
		}
		deleted, err := s.store.AgentDeleteProperty(ctx, s.workspace, s.database, owner, "size", "req", timestamp.Now())
		if err != nil || deleted != created.ID {
			t.Fatalf("deleted %v, %v", deleted, err)
		}

		name, negative := "X", int64(-1)
		for _, c := range []struct {
			key     string
			changes AgentPropertyChanges
			field   string
		}{
			{"Nope", AgentPropertyChanges{Name: &name}, "property"},
			{"Stage", AgentPropertyChanges{}, "changes"},
			{"Stage", AgentPropertyChanges{DryRun: true}, "changes"},
			{"Points", AgentPropertyChanges{AddOptions: []any{"A"}}, "add_options"},
			{"Stage", AgentPropertyChanges{Config: map[string]any{}, AddOptions: []any{"A"}}, "add_options"},
			{"Stage", AgentPropertyChanges{AddOptions: []any{float64(1)}}, "add_options[0]"},
			{"Stage", AgentPropertyChanges{Config: decodeJSON(t, `{"options": [true]}`)}, "config.options[0]"},
			{"Stage", AgentPropertyChanges{Position: &negative}, "position"},
		} {
			if _, err := update(c.key, c.changes); invalidField(err) != c.field {
				t.Fatalf("%s %+v: %v, want %s", c.key, c.changes, err, c.field)
			}
		}
		for _, c := range []struct{ name, propertyType, field string }{
			{"  ", "text", "name"}, {"X", "texts", "type"},
		} {
			if _, err := s.store.AgentCreateProperty(ctx, s.workspace, s.database, owner, c.name, c.propertyType, nil,
				nil, "req", timestamp.Now()); invalidField(err) != c.field {
				t.Fatalf("%+v: %v", c, err)
			}
		}
		if _, err := s.store.AgentDeleteProperty(ctx, s.workspace, s.database, owner, "Name", "req",
			timestamp.Now()); !errors.Is(err, ErrTitleProperty) {
			t.Fatalf("title delete: %v", err)
		}
	})
}

func TestAgentViewsCreateUpdateAndNewSchema(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newAgentSeed(t, database)
		ctx := context.Background()
		owner := s.owner
		var spec AgentViewSpec
		if err := spec.UnmarshalJSON([]byte(`{"name": "Doing", "type": "list", "columns": ["stage"],
			"filter": {"property_id": "Stage", "operator": "is", "value": "Doing"}}`)); err != nil {
			t.Fatal(err)
		}
		created, err := s.store.AgentCreateView(ctx, s.workspace, s.database, owner, spec, nil, "req", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		if got := encodeJSON(t, created); got != `{"id":"`+created.ID.String()+`","name":"Doing","type":"list",`+
			`"position":1,"filter":{"children":[{"operator":"is","property_id":"Stage","value":["Doing"]}],"op":"and"},`+
			`"sorts":[],"columns":["Name","Stage"]}` {
			t.Fatalf("created view %s", got)
		}
		views, err := s.store.AgentViews(ctx, s.workspace, s.database, owner, nil)
		if err != nil || len(views) != 2 || !reflect.DeepEqual(views[1], created) {
			t.Fatalf("views %+v, %v", views, err)
		}
		wantTitles(t, titles(s.query(t, AgentQuery{ViewID: &created.ID})), "Beta", "Delta")

		var changes AgentViewChanges
		if err := changes.UnmarshalJSON([]byte(`{"name": "Sweet", "columns": ["Points", "Name"], "group_by": "Stage",
			"sorts": [{"property_id": "Points", "direction": "desc"}]}`)); err != nil {
			t.Fatal(err)
		}
		renamed, err := s.store.AgentUpdateView(ctx, s.workspace, s.database, owner, created.ID, nil, changes, "req",
			timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		if got := encodeJSON(t, renamed); !strings.Contains(got, `"name":"Sweet"`) ||
			!strings.Contains(got, `"value":["Doing"]`) || !strings.Contains(got, `"columns":["Points","Name"],"group_by":"Stage"}`) ||
			!strings.Contains(got, `"sorts":[{"direction":"desc","property_id":"Points"}]`) {
			t.Fatalf("renamed %s", got)
		}
		for _, c := range []struct {
			body  string
			field string
		}{
			{`{}`, "changes"},
			{`{"name": " "}`, "name"},
			{`{"position": -1}`, "position"},
			{`{"columns": ["Nope"]}`, "columns[0]"},
			{`{"group_by": "Nope"}`, "group_by"},
		} {
			var changes AgentViewChanges
			if err := changes.UnmarshalJSON([]byte(c.body)); err != nil {
				t.Fatal(err)
			}
			_, err := s.store.AgentUpdateView(ctx, s.workspace, s.database, owner, created.ID, nil, changes, "req",
				timestamp.Now())
			if invalidField(err) != c.field {
				t.Fatalf("%s: %v", c.body, err)
			}
		}
		if err := changes.UnmarshalJSON([]byte(`{"nam": "x"}`)); err == nil {
			t.Fatal("unknown fields are refused")
		}
		unknown := id.New()
		if _, err := s.store.AgentUpdateView(ctx, s.workspace, s.database, owner, unknown, nil,
			AgentViewChanges{Columns: []string{}}, "req", timestamp.Now()); !errors.Is(err, ErrViewNotFound) {
			t.Fatalf("unknown view: %v", err)
		}
		if _, err := s.store.AgentViews(ctx, s.workspace, s.database, owner, &unknown); !errors.Is(err, ErrLinkNotFound) {
			t.Fatalf("unknown link: %v", err)
		}

		// A new database: properties after "Name", views that name them and their options.
		var properties []AgentPropertySpec
		var newViews []AgentViewSpec
		for _, text := range []string{
			`{"name": "Type", "type": "select", "config": {"options": ["Main", "Dessert"]}}`,
			`{"name": "Tags", "type": "multi_select", "config": {"options": ["Low GI"]}}`,
		} {
			var property AgentPropertySpec
			if err := property.UnmarshalJSON([]byte(text)); err != nil {
				t.Fatal(err)
			}
			properties = append(properties, property)
		}
		for _, text := range []string{
			`{"name": "All"}`,
			`{"name": "Main", "columns": ["Type"], "sorts": [{"property_id": "Name", "direction": "desc"}],
			  "filter": {"property_id": "Type", "operator": "is", "value": "Main"}}`,
			`{"name": "Low GI", "type": "board", "group_by": "Type",
			  "filter": {"property_id": "Tags", "operator": "contains", "value": ["Low GI"]}}`,
		} {
			var view AgentViewSpec
			if err := view.UnmarshalJSON([]byte(text)); err != nil {
				t.Fatal(err)
			}
			newViews = append(newViews, view)
		}
		schema, err := s.store.AgentSchema(ctx, s.workspace, owner, properties, newViews)
		if err != nil {
			t.Fatal(err)
		}
		n := &names{properties: schema.properties}
		var got []string
		for _, property := range schema.properties {
			got = append(got, property.Name)
		}
		if !slices.Equal(got, []string{"Name", "Type", "Tags"}) || len(schema.views) != 3 {
			t.Fatalf("schema %v, %d views", got, len(schema.views))
		}
		main := n.viewDetail(schema.views[1])
		if !slices.Equal(main.Columns, []string{"Name", "Type"}) ||
			encodeJSON(t, main.Filter) != `{"children":[{"operator":"is","property_id":"Type","value":["Main"]}],"op":"and"}` {
			t.Fatalf("main %+v", main)
		}
		if board := n.viewDetail(schema.views[2]); board.Type != ViewBoard || board.GroupBy == nil || *board.GroupBy != "Type" {
			t.Fatalf("board %+v", board)
		}
		if schema.views[0].Type != ViewTable {
			t.Fatalf("default type %v", schema.views[0].Type)
		}

		defaults, err := s.store.AgentSchema(ctx, s.workspace, owner, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(defaults.properties) != 2 || defaults.properties[1].Name != "Tags" ||
			defaults.properties[1].Kind.Type != TypeMultiSelect || defaults.views[0].Name != "Table" {
			t.Fatalf("defaults %+v", defaults)
		}
		for _, c := range []struct {
			properties []AgentPropertySpec
			views      []AgentViewSpec
			field      string
		}{
			{[]AgentPropertySpec{{Name: "Key", Type: "unique_id"}}, nil, "properties[0].type"},
			{[]AgentPropertySpec{{Name: "", Type: "text"}}, nil, "properties[0].name"},
			{[]AgentPropertySpec{{Name: "S", Type: "select", Config: map[string]any{"options": []any{true}}}}, nil,
				"properties[0].config"},
			{[]AgentPropertySpec{{Name: "N", Type: "number", Config: map[string]any{"currency": "eur"}}}, nil,
				"properties[0].config.currency"},
			{make([]AgentPropertySpec, MaxProperties), nil, "properties"},
			{nil, []AgentViewSpec{}, "views"},
			{nil, []AgentViewSpec{{Name: "V", Columns: []string{"Nope"}}}, "views[0].columns[0]"},
			{nil, []AgentViewSpec{{Name: " "}}, "views[0].name"},
		} {
			if _, err := s.store.AgentSchema(ctx, s.workspace, owner, c.properties, c.views); invalidField(err) != c.field {
				t.Fatalf("%s: %v", c.field, err)
			}
		}
	})
}

func TestAgentDatesUniqueIDsFormulaPeopleAndRelations(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newAgentSeed(t, database)
		ctx := context.Background()
		owner := s.owner
		when := s.addProperty(t, "When", TypeDate, "")
		key := s.addProperty(t, "Key", TypeUniqueID, `{"prefix": "TASK"}`)
		s.addProperty(t, "Who", TypeFormula, `{"expression": "prop(\"`+s.ownerProp.String()+`\")"}`)
		projects, _, _, _ := s.databasePage(t, "Projects")
		apollo, err := s.store.CreateRow(ctx, s.workspace, projects, owner, NewRow{Title: "Apollo"}, "req",
			timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		s.addProperty(t, "Project", TypeRelation, `{"database_id": "`+projects.String()+`"}`)

		launch := s.agentRow(t, "Launch", `{"When": "2026-11-10T14:00:00+01:00", "Owner": "me", "Project": ["`+
			apollo.ID.String()+`"]}`)
		row, err := s.store.AgentRow(ctx, s.workspace, s.database, launch, owner, agentOrigin)
		if err != nil {
			t.Fatal(err)
		}
		person := `[{"id":"` + owner.String() + `","name":"owner@example.com"}]`
		for name, want := range map[string]string{
			"When":    `{"end":null,"start":"2026-11-10T13:00:00Z"}`,
			"Who":     person,
			"Owner":   person,
			"Project": `[{"id":"` + apollo.ID.String() + `","title":"Apollo"}]`,
			"Key":     `"TASK-6"`,
		} {
			if got := encodeJSON(t, row.Values[name]); got != want {
				t.Fatalf("%s: %s, want %s", name, got, want)
			}
		}
		_ = when
		holiday := s.agentRow(t, "Holiday", `{"When": "2026-11-11"}`)
		wantTitles(t, s.queryJSON(t, `{"property_id": "When", "operator": "on_or_after", "value": "2026-11-11T01:30:00+01:00"}`, ""),
			"Holiday")
		_ = holiday

		for _, value := range []string{`"TASK-2"`, `"task-2"`, `2`} {
			page := s.query(t, AgentQuery{Filter: decodeJSON(t, `{"property_id": "Key", "operator": "=", "value": `+value+`}`)})
			wantTitles(t, titles(page), "Beta")
		}
		_, err = s.store.AgentQuery(ctx, s.workspace, s.database, owner,
			AgentQuery{Filter: decodeJSON(t, `{"property_id": "Key", "operator": "=", "value": "BUG-2"}`)}, agentOrigin)
		if invalidField(err) != "filter.value" {
			t.Fatalf("BUG-2: %v", err)
		}
		page := s.query(t, AgentQuery{Sorts: decodeJSON(t, `[{"property_id": "`+key.String()+`", "direction": "desc"}]`)})
		if page.Items[0].Title != "Holiday" || page.Items[0].Values["Key"] != "TASK-7" || page.Items[0].Values["Project"] != nil {
			t.Fatalf("first %+v", page.Items[0].Values)
		}
		if _, err := s.store.AgentValues(ctx, s.workspace, s.database, owner, map[string]any{"When": "soon"}); invalidField(err) != "values.When" {
			t.Fatalf("bad date: %v", err)
		}
	})
}

func TestAgentHelpers(t *testing.T) {
	prefix := "TASK"
	kind := PropertyKind{Type: TypeUniqueID, UniqueID: UniqueIdConfig{Prefix: &prefix}}
	for text, want := range map[string]int64{"TASK-12": 12, "task-12": 12, "12": 12, "+3": 3} {
		if got, ok := uniqueIDNumber(kind, text); !ok || got != want {
			t.Fatalf("%s: %d %v", text, got, ok)
		}
	}
	for _, text := range []string{"BUG-2", "TASK2", "TASK-", ""} {
		if _, ok := uniqueIDNumber(kind, text); ok {
			t.Fatalf("%s is no number", text)
		}
	}
	// The hash is of the JSON text with sorted keys: the same query always gives the same hash.
	propertyID := id.MustParse("01900000-0000-7000-8000-000000000001")
	filter := AllRules([]FilterRule{{PropertyID: propertyID, Operator: OpIsEmpty}})
	sum := queryHash(filter, nil, nil, nil, nil, "UTC", nil)
	if len(sum) != 16 || sum != queryHash(filter, []ViewSort{}, nil, nil, nil, "UTC", nil) ||
		sum == queryHash(filter, nil, nil, nil, nil, "Europe/Budapest", nil) {
		t.Fatalf("hash %s", sum)
	}
	text, _ := jsonx.Marshal(toValue(map[string]any{"filter": filter, "sorts": []ViewSort{}, "view_id": nil, "tz": "UTC"}))
	if string(text) != `{"filter":{"children":[{"operator":"is_empty","property_id":"`+propertyID.String()+
		`","value":null}],"op":"and"},"sorts":[],"tz":"UTC","view_id":null}` {
		t.Fatalf("hash input %s", text)
	}
	for field, want := range map[string]string{
		"limit":                       "Send a limit from 1 to 100.",
		"config.options[0]":           "The config does not fit",
		"sorts[0].property_id":        "No property has this name or id, or two properties share the name: use the property id.",
		"filter.children[0].operator": "The operator does not fit the property's type.",
		"columns[2]":                  "columns takes property names",
		"views[0].name":               "A new database takes 1 to 50 views",
		"properties[1].type":          "A new database takes at most 99",
		"values.Stage":                "The value is invalid for this database",
	} {
		if got := InvalidDetail(field); !strings.HasPrefix(got, want) {
			t.Fatalf("%s: %s", field, got)
		}
	}
}
