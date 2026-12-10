package databases

// The shared cases of packages/database/cases/ on both engines (spec 9.18): each fixture's properties and rows go
// into a fresh database (values through cells.go, so the keys are real), and every case runs through QueryView on
// the engine the planner picks, then on the memory engine with the keys marked missing. Both must return the
// case's expected ids, in one page and in pages of two. The number of cases that stay on the memory engine is
// pinned, so a case that leaves SQL is a decision, not an accident.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// casesDB is a case file seeded into a database.
type casesDB struct {
	t         *testing.T
	f         queryFixture
	db        *db.Database
	store     *Store
	workspace id.ID
	teamspace id.ID
	database  id.ID
	scope     ComputeScope
	// The cases that ran on the memory engine, with their blocker.
	memory []string
}

func seedCases(t *testing.T, database *db.Database, name string) *casesDB {
	t.Helper()
	f := loadQueryCases(t, name)
	c := &casesDB{t: t, f: f, db: database, store: NewStore(database), database: id.New(), teamspace: id.New()}
	c.store.now = func() time.Time { return f.ctx.Now }
	actor := f.ctx.UserID
	users := map[id.ID]bool{actor: true}
	for member := range f.ctx.Members {
		users[member] = true
	}
	for _, row := range f.rows {
		users[row.CreatedBy], users[row.UpdatedBy] = true, true
	}
	for user := range users {
		c.exec("INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) "+
			"VALUES ($1, $2, $3, $4, 'x', 0, 0)", user, user.String()+"@cases.test", user.String()+"@cases.test",
			f.ctx.Members[user])
	}
	c.workspace = testdb.Workspace(t, database, actor, "Cases")
	for member := range f.ctx.Members {
		if member != actor {
			testdb.Member(t, database, c.workspace, member, "member")
		}
	}
	c.scope = ComputeScope{WorkspaceID: c.workspace, ActorID: actor, TZ: f.ctx.Location.String()}
	now := timestamp.Now()
	c.exec("INSERT INTO teamspaces (id, workspace_id, name, position, version, created_at, updated_at) "+
		"VALUES ($1, $2, 'General', 0, 0, $3, $4)", c.teamspace, c.workspace, now, now)
	page := "INSERT INTO pages (id, workspace_id, parent_id, title, title_key, content_json, content_text, position, " +
		"creator_id, updated_by, version, created_at, updated_at, teamspace_id, full_width, kind, property_text) " +
		"VALUES ($1, $2, $3, $4, $5, '[]', $6, $7, $8, $9, 0, $10, $11, $12, 0, $13, $14)"
	c.exec(page, c.database, c.workspace, nil, "Cases", TextKey("Cases"), "", 0, actor, actor, now, now, c.teamspace,
		"database", "")
	ctx := context.Background()
	tx, err := database.WorkspaceTransaction(ctx, c.workspace.String())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, property := range f.properties {
		if err := insertProperty(ctx, tx, c.workspace, c.database, property, now); err != nil {
			t.Fatal(err)
		}
	}
	var cells []newCell
	for _, row := range f.rows {
		parsed := map[id.ID]CellValue{}
		for _, property := range f.properties {
			raw, ok := row.Values[property.ID.String()]
			if !ok || IsComputed(property.Kind) || !storedKind(property.Kind.Type) {
				continue
			}
			value, err := parseValue(property.Kind, jsonValue(raw))
			switch {
			case err != nil:
				// A value that no longer parses (a deleted option) has no keys, as the job leaves it.
				text, _ := jsonx.Marshal(jsonValue(raw))
				cells = append(cells, newCell{page: row.ID.String(), property: property.ID.String(),
					valueJSON: string(text)})
			case value != nil:
				cells = append(cells, newCellOf(row.ID.String(), property.ID, *value))
				parsed[property.ID] = *value
			}
		}
		content := ""
		if row.HasContent {
			content = "Body"
		}
		if _, err := tx.ExecContext(ctx, page, row.ID, c.workspace, c.database, row.Title, TextKey(row.Title),
			content, row.Position, row.CreatedBy, row.UpdatedBy, row.CreatedAt, row.UpdatedAt, c.teamspace, "page",
			searchText(f.properties, parsed)); err != nil {
			t.Fatal(err)
		}
	}
	if err := insertCells(ctx, tx, c.workspace, actor, now, cells); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	c.storeComputed()
	return c
}

// storeComputed stores the fixture's formula and rollup values, so both engines read them. The targets of the
// relations become teamspace databases with the rolled-up properties, and the job's sync writes the entries. The
// values are the fixture's, written by the job's writer: they are results that no set of related rows gives (a
// related page rolls up to "gamma" for one row and to nothing for another).
func (c *casesDB) storeComputed() {
	c.t.Helper()
	ctx := context.Background()
	now := timestamp.Now()
	page := "INSERT INTO pages (id, workspace_id, parent_id, title, title_key, content_json, content_text, position, " +
		"creator_id, updated_by, version, created_at, updated_at, teamspace_id, full_width, kind, property_text) " +
		"VALUES ($1, $2, NULL, 'Target', $3, '[]', '', 0, $4, $5, 0, $6, $7, $8, 0, 'database', '') " +
		"ON CONFLICT (id) DO NOTHING"
	for _, property := range c.f.properties {
		if property.Kind.Type == TypeRelation {
			c.exec(page, property.Kind.Relation.DatabaseID, c.workspace, TextKey("Target"), c.f.ctx.UserID,
				c.f.ctx.UserID, now, now, c.teamspace)
		}
	}
	tx, err := c.db.WorkspaceTransaction(ctx, c.workspace.String())
	if err != nil {
		c.t.Fatal(err)
	}
	defer tx.Rollback()
	for _, property := range c.f.properties {
		relation := rollupRelation(c.f.properties, property)
		if relation == nil {
			continue
		}
		kind := map[rollupClass]PropertyType{rollupNumberClass: TypeNumber, rollupDateClass: TypeDate,
			rollupCheckboxClass: TypeCheckbox}[property.Kind.Rollup.Function.resultClass()]
		if rollupResult(property.Kind.Rollup.Function) == rollupList {
			kind = TypeText
		}
		if err := insertProperty(ctx, tx, c.workspace, relation.Kind.Relation.DatabaseID, Property{
			ID: property.Kind.Rollup.TargetPropertyID, Name: "Rolled " + property.Name, Kind: DefaultKind(kind),
			Position: property.Position}, now); err != nil {
			c.t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		c.t.Fatal(err)
	}
	if err := c.store.syncComputed(ctx, c.database, &ComputedValuesRun{}); err != nil {
		c.t.Fatal(err)
	}
	tx, err = c.db.WorkspaceTransaction(ctx, c.workspace.String())
	if err != nil {
		c.t.Fatal(err)
	}
	defer tx.Rollback()
	entries, err := computedEntries(ctx, tx, c.database)
	if err != nil {
		c.t.Fatal(err)
	}
	for propertyID, entry := range entries {
		property := *findProperty(c.f.properties, propertyID)
		var values []pageValue
		for _, row := range c.f.rows {
			raw, present := row.Values[propertyID.String()]
			value, err := storedValueOf(property, jsonValue(raw), present)
			if err != nil {
				c.t.Fatal(err)
			}
			values = append(values, pageValue{page: row.ID.String(), value: value})
		}
		if err := writeComputedValues(ctx, tx, propertyID, entry.epoch, values); err != nil {
			c.t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE page_computed_properties SET ready = 1 WHERE property_id = $1",
			propertyID); err != nil {
			c.t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		c.t.Fatal(err)
	}
}

// storedKind: values of a property of type t are rows of page_property_values.
func storedKind(t PropertyType) bool {
	switch t {
	case TypeTitle, TypeCreatedTime, TypeCreatedBy, TypeLastEditedTime, TypeLastEditedBy, TypeButton:
		return false
	}
	return true
}

func (c *casesDB) exec(query string, args ...any) {
	c.t.Helper()
	if _, err := c.db.Pool().ExecContext(context.Background(), query, args...); err != nil {
		c.t.Fatal(err)
	}
}

// view saves a view of the database with config (the JSON of a case) and the extra fields set.
func (c *casesDB) view(viewType ViewType, config json.RawMessage, extra map[string]any) *id.ID {
	c.t.Helper()
	fields := map[string]any{}
	if len(config) > 0 {
		if err := json.Unmarshal(config, &fields); err != nil {
			c.t.Fatal(err)
		}
	}
	for key, value := range extra {
		fields[key] = value
	}
	text, err := json.Marshal(fields)
	if err != nil {
		c.t.Fatal(err)
	}
	viewID := id.New()
	now := timestamp.Now()
	c.exec("INSERT INTO database_views (id, workspace_id, database_id, name, type, config_json, position, "+
		"created_at, updated_at) VALUES ($1, $2, $3, 'Case', $4, $5, 0, $6, $7)", viewID, c.workspace, c.database,
		string(viewType), string(text), now, now)
	return &viewID
}

func (c *casesDB) query(input ViewQuery) RowPage {
	c.t.Helper()
	page, err := c.store.QueryView(context.Background(), c.scope, c.database, input)
	if err != nil {
		c.t.Fatalf("query: %v", err)
	}
	return page
}

// pages is the ids of every page of input in pages of two, and the totals of the pages.
func (c *casesDB) pages(input ViewQuery) ([]string, []uint64) {
	c.t.Helper()
	two := 2
	input.Limit = &two
	var ids []string
	var totals []uint64
	for {
		page := c.query(input)
		ids = append(ids, idsOfRows(page.Rows)...)
		totals = append(totals, page.Total)
		if page.NextCursor == nil {
			return ids, totals
		}
		input.Cursor = page.NextCursor
	}
}

// onMemory runs run with the title keys of the rows marked missing, so the planner picks the memory engine.
func (c *casesDB) onMemory(run func()) {
	c.t.Helper()
	c.exec("UPDATE pages SET title_key = NULL WHERE parent_id = $1", c.database)
	defer func() {
		for _, row := range c.f.rows {
			c.exec("UPDATE pages SET title_key = $1 WHERE id = $2", TextKey(row.Title), row.ID)
		}
	}()
	run()
}

func idsOfRows(rows []DatabaseRow) []string {
	out := []string{}
	for _, row := range rows {
		out = append(out, row.ID.String())
	}
	return out
}

// check runs input on the planned engine and on the memory engine and wants the expected ids from both, in one
// page and in pages of two. A case on the memory engine is listed with its blocker.
func (c *casesDB) check(name string, input ViewQuery, expected []string) RowPage {
	c.t.Helper()
	limit := maxViewQueryRows
	input.Limit = &limit
	planned := c.query(input)
	if planned.engine != engineSQL {
		// The seeded database holds no relation links, so only the memory tests of the fixture check these.
		c.memory = append(c.memory, fmt.Sprintf("%s: %s", name, planned.blocker))
		return planned
	}
	paged, totals := c.pages(input)
	want := func(engine string, whole RowPage, paged []string, totals []uint64) {
		got := idsOfRows(whole.Rows)
		if !slices.Equal(got, expected) || !slices.Equal(paged, expected) || whole.Total != uint64(len(expected)) ||
			slices.ContainsFunc(totals, func(total uint64) bool { return total != whole.Total }) {
			c.t.Errorf("%s (%s): got %v, in pages of two %v, totals %d %v; want %v", name, engine, got, paged,
				whole.Total, totals, expected)
		}
	}
	want(planned.engine, planned, paged, totals)
	c.onMemory(func() {
		memory := c.query(input)
		if memory.engine != engineMemory {
			// Keys of trashed rows do not count: with no live row the SQL engine still answers.
			if len(expected) > 0 {
				c.t.Fatalf("%s: keys not ready, engine %s", name, memory.engine)
			}
			return
		}
		paged, totals := c.pages(input)
		want(engineMemory, memory, paged, totals)
	})
	return planned
}

// report pins how many cases stayed on the memory engine.
func (c *casesDB) report(file string, expected int) {
	c.t.Helper()
	c.t.Logf("%s: %d cases on the memory engine", file, len(c.memory))
	for _, line := range c.memory {
		c.t.Logf("  %s", line)
	}
	if len(c.memory) != expected {
		c.t.Errorf("%s: %d cases on the memory engine, want %d:\n%s", file, len(c.memory), expected,
			strings.Join(c.memory, "\n"))
	}
}

func caseIDs(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	ids := []string{}
	if err := json.Unmarshal(raw, &ids); err != nil {
		t.Fatal(err)
	}
	return ids
}

func caseName(raw json.RawMessage) string {
	var name string
	_ = json.Unmarshal(raw, &name)
	return name
}

func TestSQLEngineFilterCases(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		c := seedCases(t, database, "filter")
		for _, cs := range c.f.cases {
			var filter FilterGroup
			if err := json.Unmarshal(cs["filter"], &filter); err != nil {
				t.Fatal(err)
			}
			c.check(caseName(cs["name"]), ViewQuery{Config: &ViewConfig{Filter: filter}}, caseIDs(t, cs["expected_ids"]))
		}
		c.report("filter", 4)
	})
}

func TestSQLEngineSortCases(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		c := seedCases(t, database, "sort")
		for _, cs := range c.f.cases {
			var sorts []ViewSort
			if err := json.Unmarshal(cs["sorts"], &sorts); err != nil {
				t.Fatal(err)
			}
			c.check(caseName(cs["name"]), ViewQuery{Config: &ViewConfig{Sorts: sorts}}, caseIDs(t, cs["expected_ids"]))
		}
		c.report("sort", 0)
	})
}

// The search cases on the SQL engine, which a database of at most 5,000 rows does not use (spec 9.12): words
// match by prefix there, so only the cases whose terms are word prefixes can run on both.
func TestSQLEngineSearchCases(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		c := seedCases(t, database, "search")
		c.store.searchMemoryRows = 0
		for _, cs := range c.f.cases {
			var view struct {
				Type   ViewType        `json:"type"`
				Config json.RawMessage `json:"config"`
			}
			if err := json.Unmarshal(cs["view"], &view); err != nil {
				t.Fatal(err)
			}
			var term string
			if err := json.Unmarshal(cs["search"], &term); err != nil {
				t.Fatal(err)
			}
			c.check(caseName(cs["name"]), ViewQuery{ViewID: c.view(view.Type, view.Config, nil), Search: term},
				caseIDs(t, cs["expected_ids"]))
		}
		c.report("search", 17)
	})
}

// The search cases with the columns that keep a search in memory (relation, files, a formula whose values are never
// stored) hidden: the engines must agree, and the cases whose terms are no word prefixes are listed (spec 9.18).
// Stored formulas and rollups stay shown (9.19).
func TestSQLEngineSearchCasesWithoutComputedColumns(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		c := seedCases(t, database, "search")
		c.store.searchMemoryRows = 0
		blocked := func(property Property) bool {
			switch property.Kind.Type {
			case TypeRelation, TypeFiles:
				return true
			}
			_, stored := formOf(property.Kind)
			return IsComputed(property.Kind) && !stored
		}
		var differ []string
		for _, cs := range c.f.cases {
			var view struct {
				Type   ViewType        `json:"type"`
				Config json.RawMessage `json:"config"`
			}
			if err := json.Unmarshal(cs["view"], &view); err != nil {
				t.Fatal(err)
			}
			var config ViewConfig
			if err := json.Unmarshal(view.Config, &config); err != nil {
				t.Fatal(err)
			}
			config.repair(view.Type, c.f.properties)
			for _, property := range c.f.properties {
				if !blocked(property) {
					continue
				}
				at := slices.IndexFunc(config.Columns, func(column ViewColumn) bool {
					return column.PropertyID == property.ID
				})
				if at < 0 {
					config.Columns = append(config.Columns, ViewColumn{PropertyID: property.ID, Width: defaultWidth})
					at = len(config.Columns) - 1
				}
				config.Columns[at].Hidden = true
			}
			config.CardProperties = slices.DeleteFunc(config.CardProperties, func(propertyID id.ID) bool {
				property := findProperty(c.f.properties, propertyID)
				return property != nil && blocked(*property)
			})
			text, err := jsonx.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			var term string
			if err := json.Unmarshal(cs["search"], &term); err != nil {
				t.Fatal(err)
			}
			input := ViewQuery{ViewID: c.view(view.Type, text, nil), Search: term}
			planned := c.query(input)
			if planned.engine != engineSQL {
				t.Errorf("%s: %s", caseName(cs["name"]), planned.blocker)
				continue
			}
			var memory []string
			c.onMemory(func() { memory = idsOfRows(c.query(input).Rows) })
			if got := idsOfRows(planned.Rows); !slices.Equal(got, memory) {
				differ = append(differ, fmt.Sprintf("%s (%q): sql %v, memory %v", caseName(cs["name"]), term, got,
					memory))
			}
		}
		for _, line := range differ {
			t.Logf("word prefix, not substring: %s", line)
		}
		if len(differ) != 0 {
			t.Errorf("%d search cases differ between the engines, want 0", len(differ))
		}
	})
}

// The board cases: the column and lane counts of the first page, and the rows of each column and lane cell.
func TestSQLEngineBoardCases(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		c := seedCases(t, database, "board")
		// A view's person groups keep only members (repairMembers); the cases name a person no row names.
		for _, cs := range c.f.cases {
			var config struct {
				GroupOrder []*string `json:"group_order"`
			}
			_ = json.Unmarshal(cs["config"], &config)
			for _, group := range config.GroupOrder {
				user, err := id.Parse(derefOr(group))
				if err != nil || c.f.ctx.Members[user] != "" {
					continue
				}
				c.exec("INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, "+
					"updated_at) VALUES ($1, $2, $3, '', 'x', 0, 0) ON CONFLICT (id) DO NOTHING", user,
					user.String()+"@cases.test", user.String()+"@cases.test")
				testdb.Member(t, database, c.workspace, user, "member")
			}
		}
		for _, cs := range c.f.cases {
			name := caseName(cs["name"])
			extra := map[string]any{"group_by": json.RawMessage(cs["group_by"])}
			if lanes, ok := cs["sub_group_by"]; ok {
				extra["sub_group_by"] = json.RawMessage(lanes)
			}
			viewID := c.view(ViewBoard, cs["config"], extra)
			type group struct {
				Key    *string  `json:"key"`
				IDs    []string `json:"ids"`
				Hidden bool     `json:"hidden"`
			}
			var groups []group
			if err := json.Unmarshal(cs["groups"], &groups); err != nil {
				t.Fatal(err)
			}
			first := c.check(name, ViewQuery{ViewID: viewID}, idsOfRows(c.query(ViewQuery{ViewID: viewID}).Rows))
			gotGroups := []any{}
			for _, g := range first.Groups {
				gotGroups = append(gotGroups, map[string]any{"key": g.Key, "count": g.Count, "hidden": g.Hidden})
			}
			wantGroups := []any{}
			for _, g := range groups {
				wantGroups = append(wantGroups, map[string]any{"key": g.Key, "count": len(g.IDs), "hidden": g.Hidden})
				key := g.Key
				c.check(name+" column", ViewQuery{ViewID: viewID, Group: &BoardPick{Key: key}}, g.IDs)
			}
			wantJSON(t, cs["name"], gotGroups, wantGroups)
			if raw, ok := cs["lanes"]; ok {
				var lanes []struct {
					group
					Columns []group `json:"columns"`
				}
				if err := json.Unmarshal(raw, &lanes); err != nil {
					t.Fatal(err)
				}
				gotLanes, wantLanes := []any{}, []any{}
				for _, lane := range first.Lanes {
					columns := []any{}
					for _, column := range lane.Columns {
						columns = append(columns, map[string]any{"key": column.Key, "count": column.Count})
					}
					gotLanes = append(gotLanes, map[string]any{"key": lane.Key, "count": lane.Count,
						"hidden": lane.Hidden, "columns": columns})
				}
				for _, lane := range lanes {
					columns := []any{}
					for _, column := range lane.Columns {
						columns = append(columns, map[string]any{"key": column.Key, "count": len(column.IDs)})
						c.check(name+" cell", ViewQuery{ViewID: viewID, Group: &BoardPick{Key: column.Key, InLane: true,
							Lane: lane.Key}}, column.IDs)
					}
					wantLanes = append(wantLanes, map[string]any{"key": lane.Key, "count": len(lane.IDs),
						"hidden": lane.Hidden, "columns": columns})
				}
				wantJSON(t, cs["name"], gotLanes, wantLanes)
			}
		}
		c.report("board", 0)
	})
}

// The footer cases over the case's rows: the others are trashed for the case, and its rows are put in its
// order, so a tie goes to the first of them as in memory.
func TestSQLEngineCalculateCases(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		c := seedCases(t, database, "calculate")
		for _, cs := range c.f.cases {
			name := caseName(cs["name"])
			var function Calculation
			if err := json.Unmarshal(cs["calculation"], &function); err != nil {
				t.Fatal(err)
			}
			property := c.f.property(t, cs["property_id"])
			rows := idsOfRows(c.f.rows)
			if raw, ok := cs["row_ids"]; ok {
				rows = caseIDs(t, raw)
				for _, row := range c.f.rows {
					if !slices.Contains(rows, row.ID.String()) {
						c.exec("UPDATE pages SET deleted_at = 1 WHERE id = $1", row.ID)
					}
				}
				for position, row := range rows {
					c.exec("UPDATE pages SET position = $1 WHERE id = $2", position, row)
				}
			}
			input := ViewQuery{Config: &ViewConfig{Calculations: map[id.ID]Calculation{property.ID: function}}}
			planned := c.check(name, input, rows)
			if planned.engine == engineSQL {
				wantJSON(t, cs["name"], planned.Calculations[property.ID.String()], cs["expected"])
				c.onMemory(func() {
					wantJSON(t, cs["name"], c.query(input).Calculations[property.ID.String()], cs["expected"])
				})
			}
			for _, row := range c.f.rows {
				c.exec("UPDATE pages SET deleted_at = NULL, position = $1 WHERE id = $2", row.Position, row.ID)
			}
			// A restore marks the restored rows for the job; they kept their stored values.
			c.exec("DELETE FROM page_computed_dirty WHERE page_id IN (SELECT id FROM pages WHERE parent_id = $1)",
				c.database)
		}
		c.report("calculate", 3)
	})
}

// The calendar and timeline cases: the rows of a range or the undated rows, and a timeline's bounds.
func TestSQLEngineRangeCases(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		c := seedCases(t, database, "range")
		for _, cs := range c.f.cases {
			var view struct {
				Type   ViewType        `json:"type"`
				Config json.RawMessage `json:"config"`
			}
			if err := json.Unmarshal(cs["view"], &view); err != nil {
				t.Fatal(err)
			}
			input := ViewQuery{ViewID: c.view(view.Type, view.Config, nil)}
			if raw, ok := cs["range"]; ok {
				input.Range = &DayRange{}
				if err := json.Unmarshal(raw, input.Range); err != nil {
					t.Fatal(err)
				}
			} else {
				input.Undated = true
			}
			planned := c.check(caseName(cs["name"]), input, caseIDs(t, cs["expected_ids"]))
			if raw, ok := cs["bounds"]; ok {
				wantJSON(t, cs["name"], planned.Bounds, raw)
			}
		}
		c.report("range", 0)
	})
}

func derefOr(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}

// Texts whose JSON escapes hold backslashes and NUL (cases/text_escapes.json): every text operator, the search and
// count_unique read the text on both engines, the stored formula's display text included.
func TestSQLEngineTextEscapeCases(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		c := seedCases(t, database, "text_escapes")
		c.store.searchMemoryRows = 0
		for _, cs := range c.f.cases {
			name := caseName(cs["name"])
			switch {
			case cs["filter"] != nil:
				var filter FilterGroup
				if err := json.Unmarshal(cs["filter"], &filter); err != nil {
					t.Fatal(err)
				}
				c.check(name, ViewQuery{Config: &ViewConfig{Filter: filter}}, caseIDs(t, cs["expected_ids"]))
			case cs["search"] != nil:
				var term string
				if err := json.Unmarshal(cs["search"], &term); err != nil {
					t.Fatal(err)
				}
				c.check(name, ViewQuery{ViewID: c.view(ViewTable, json.RawMessage(`{}`), nil), Search: term},
					caseIDs(t, cs["expected_ids"]))
			default:
				var function Calculation
				if err := json.Unmarshal(cs["calculation"], &function); err != nil {
					t.Fatal(err)
				}
				property := c.f.property(t, cs["property_id"])
				input := ViewQuery{Config: &ViewConfig{Calculations: map[id.ID]Calculation{property.ID: function}}}
				if planned := c.check(name, input, idsOfRows(c.f.rows)); planned.engine == engineSQL {
					wantJSON(t, cs["name"], planned.Calculations[property.ID.String()], cs["expected"])
				}
			}
		}
		c.report("text_escapes", 0)
	})
}
