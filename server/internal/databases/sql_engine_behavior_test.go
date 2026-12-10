package databases

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// The SQL engine of POST …/query (spec 9.18): which engine answers, cursors, and search on a large database.

// engineSeed is a database with a number, a text, a select and a date, and rows that tie on every key.
type engineSeed struct {
	f                      *fixture
	c                      *client
	score, note, kind, due string
	high, low              string
	scope                  ComputeScope
}

func newEngineSeed(t *testing.T, database *db.Database) *engineSeed {
	t.Helper()
	f := newFixture(t, database)
	c := f.http(t, f.owner)
	s := &engineSeed{f: f, c: c,
		scope: ComputeScope{WorkspaceID: f.workspace, ActorID: f.owner, TZ: "Europe/Budapest"}}
	s.score = scAddProperty(c, f.database, `{"name": "Score", "type": "number"}`)["id"].(string)
	s.note = scAddProperty(c, f.database, `{"name": "Note", "type": "text"}`)["id"].(string)
	kind := scAddProperty(c, f.database,
		`{"name": "Kind", "type": "select", "config": {"options": [{"name": "High"}, {"name": "Low"}]}}`)
	s.kind, s.high, s.low = kind["id"].(string), scOption(kind, "High"), scOption(kind, "Low")
	s.due = scAddProperty(c, f.database, `{"name": "Due", "type": "date"}`)["id"].(string)
	for i := range 11 {
		values := map[string]any{}
		if i%4 != 3 {
			values[s.score] = i % 3
		}
		if i%3 != 2 {
			values[s.note] = fmt.Sprintf("Item %d", 2+8*(i%2))
		}
		values[s.kind] = []string{s.high, s.low}[i%2]
		if i%5 != 4 {
			// Days around the October 2026 change of Budapest, and one time on the day of the change.
			values[s.due] = map[string]any{"start": []string{"2026-10-24", "2026-10-25", "2026-10-25T21:30:00Z",
				"2026-10-26"}[i%4]}
		}
		scAddRow(c, f.database, vqBody(t, map[string]any{"title": fmt.Sprintf("Row %d", i%4), "values": values}))
	}
	return s
}

func (s *engineSeed) query(t *testing.T, input ViewQuery) RowPage {
	t.Helper()
	page, err := s.f.store.QueryView(context.Background(), s.scope, s.f.database, input)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	return page
}

// pages is every row of input in pages of limit, the engine of each page, and how many pages it took.
func (s *engineSeed) pages(t *testing.T, input ViewQuery, limit int) ([]string, []string) {
	t.Helper()
	input.Limit = &limit
	var ids, engines []string
	for {
		page := s.query(t, input)
		ids = append(ids, idsOfRows(page.Rows)...)
		engines = append(engines, page.engine)
		if page.NextCursor == nil {
			return ids, engines
		}
		input.Cursor = page.NextCursor
	}
}

// withoutKeys runs run with one row's title key missing, as before docs.cell_keys reaches it.
func (s *engineSeed) withoutKeys(t *testing.T, run func()) {
	t.Helper()
	s.f.exec(t, "UPDATE pages SET title_key = NULL WHERE parent_id = $1 AND title = 'Row 1'", s.f.database)
	defer func() {
		if _, err := s.f.store.FillCellKeys(context.Background()); err != nil {
			t.Fatal(err)
		}
	}()
	run()
}

func TestTheSQLEngineAndTheMemoryEnginePageTiesTheSameWay(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newEngineSeed(t, database)
		sortBy := func(pairs ...string) []ViewSort {
			var sorts []ViewSort
			for i := 0; i < len(pairs); i += 2 {
				sorts = append(sorts, ViewSort{PropertyID: id.MustParse(pairs[i]), Direction: SortDirection(pairs[i+1])})
			}
			return sorts
		}
		title := s.f.title.String()
		for name, sorts := range map[string][]ViewSort{
			"score and note":   sortBy(s.score, "asc", s.note, "desc"),
			"kind and due":     sortBy(s.kind, "desc", s.due, "asc"),
			"title":            sortBy(title, "asc"),
			"due and score":    sortBy(s.due, "desc", s.score, "desc"),
			"no sorts at all":  nil,
			"every key at all": sortBy(s.kind, "asc", s.score, "desc", s.note, "asc", s.due, "desc", title, "asc"),
		} {
			input := ViewQuery{Config: &ViewConfig{Sorts: sorts, Filter: FilterGroup{Op: GroupOr, Children: []FilterNode{
				{Rule: &FilterRule{PropertyID: id.MustParse(s.score), Operator: OpLe, Value: jsonNumber(1)}},
				{Rule: &FilterRule{PropertyID: id.MustParse(s.note), Operator: OpContains, Value: "10"}},
				{Rule: &FilterRule{PropertyID: id.MustParse(s.due), Operator: OpIs, Value: "2026-10-25"}},
			}}}}
			sqlIDs, sqlEngines := s.pages(t, input, 2)
			if len(sqlEngines) < 3 || slices.ContainsFunc(sqlEngines, func(e string) bool { return e != engineSQL }) {
				t.Fatalf("%s: engines %v, want sql on more than two pages", name, sqlEngines)
			}
			var memoryIDs, memoryEngines []string
			s.withoutKeys(t, func() { memoryIDs, memoryEngines = s.pages(t, input, 2) })
			if slices.ContainsFunc(memoryEngines, func(e string) bool { return e != engineMemory }) {
				t.Fatalf("%s: engines without keys %v", name, memoryEngines)
			}
			whole, _ := s.pages(t, input, 200)
			if !slices.Equal(sqlIDs, memoryIDs) || !slices.Equal(sqlIDs, whole) || len(whole) < 5 {
				t.Errorf("%s:\n sql    %v\n memory %v\n whole  %v", name, sqlIDs, memoryIDs, whole)
			}
		}
	})
}

func jsonNumber(n int) any { return jsonValue(n) }

func TestACursorOfOneEngineIsRefusedByTheOther(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newEngineSeed(t, database)
		two := 2
		input := ViewQuery{Config: &ViewConfig{Sorts: []ViewSort{{PropertyID: id.MustParse(s.score)}}}, Limit: &two}
		sqlFirst := s.query(t, input)
		if sqlFirst.engine != engineSQL || sqlFirst.NextCursor == nil {
			t.Fatalf("first page on %s, cursor %v", sqlFirst.engine, sqlFirst.NextCursor)
		}
		s.withoutKeys(t, func() {
			next := input
			next.Cursor = sqlFirst.NextCursor
			if _, err := s.f.store.QueryView(context.Background(), s.scope, s.f.database, next); !errors.Is(err,
				ErrInvalidCursor) {
				t.Errorf("an SQL cursor on the memory engine: %v", err)
			}
			memoryFirst := s.query(t, input)
			if memoryFirst.engine != engineMemory {
				t.Fatalf("engine %s without keys", memoryFirst.engine)
			}
			input.Cursor = memoryFirst.NextCursor
		})
		if _, err := s.f.store.QueryView(context.Background(), s.scope, s.f.database, input); !errors.Is(err,
			ErrInvalidCursor) {
			t.Errorf("a memory cursor on the SQL engine: %v", err)
		}
	})
}

func TestTheQueryOfTheAgentRunsOnTheSameEngines(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newEngineSeed(t, database)
		limit := 3
		query := AgentQuery{Sorts: []any{map[string]any{"property_id": "Score", "direction": "desc"}},
			Filter: map[string]any{"property_id": "Kind", "operator": "is", "value": "High"}, Limit: &limit}
		read := func() []string {
			var names []string
			for {
				page, err := s.f.store.AgentQuery(context.Background(), s.f.workspace, s.f.database, s.f.owner, query,
					"http://x")
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range page.Items {
					names = append(names, row.ID.String())
				}
				if page.NextCursor == nil {
					return names
				}
				query.Cursor = page.NextCursor
			}
		}
		onSQL := read()
		query.Cursor = nil
		var inMemory []string
		s.withoutKeys(t, func() { inMemory = read() })
		if len(onSQL) != 6 || !slices.Equal(onSQL, inMemory) {
			t.Errorf("sql %v, memory %v", onSQL, inMemory)
		}
	})
}

func TestAViewQueryRunsInMemoryUntilTheKeysAreFilled(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newEngineSeed(t, database)
		input := ViewQuery{Config: &ViewConfig{Calculations: map[id.ID]Calculation{id.MustParse(s.score): "sum"}}}
		ready := s.query(t, input)
		s.f.exec(t, "UPDATE page_property_values SET keys_version = NULL WHERE property_id = $1", s.score)
		missing := s.query(t, input)
		if _, err := s.f.store.FillCellKeys(context.Background()); err != nil {
			t.Fatal(err)
		}
		filled := s.query(t, input)
		if ready.engine != engineSQL || missing.engine != engineMemory || filled.engine != engineSQL ||
			missing.blocker == nil || missing.blocker.Kind != blockKeys {
			t.Fatalf("engines %s, %s (%v), %s", ready.engine, missing.engine, missing.blocker, filled.engine)
		}
		sum := func(page RowPage) float64 { return *page.Calculations[s.score].Raw }
		if sum(ready) != sum(missing) || sum(missing) != sum(filled) || sum(ready) == 0 {
			t.Errorf("sums %v %v %v", sum(ready), sum(missing), sum(filled))
		}
	})
}

// A search keeps the memory engine's substring match up to 5,000 rows; above, the SQL engine matches the words
// of the title by prefix (spec 9.12).
func TestASearchOfALargeDatabaseMatchesWordPrefixes(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		number := scAddProperty(f.http(t, f.owner), f.database, `{"name": "N", "type": "number"}`)["id"].(string)
		rows := benchSeedRows(t, f, f.database, smallSearchRows+1, func(i int) map[string]string {
			return map[string]string{number: fmt.Sprint(i)}
		})
		for i, title := range []string{"Acme rocket", "Plan launch", "Ocme"} {
			f.exec(t, "UPDATE pages SET title = $1, title_key = $2 WHERE id = $3", title, TextKey(title), rows[i])
		}
		for {
			filled, err := f.store.FillCellKeys(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if filled == 0 {
				break
			}
		}
		search := func(term string) ([]string, string) {
			page, err := f.store.QueryView(context.Background(), UTCScope(f.workspace, f.owner), f.database,
				ViewQuery{Search: term})
			if err != nil {
				t.Fatal(err)
			}
			titles := []string{}
			for _, row := range page.Rows {
				titles = append(titles, row.Title)
			}
			slices.Sort(titles)
			return titles, page.engine
		}
		for term, want := range map[string]string{"acm": "Acme rocket", "cme": "", "launch pl": "Plan launch",
			"ROCK": "Acme rocket", "-": ""} {
			got, engine := search(term)
			if engine != engineSQL || strings.Join(got, ",") != want {
				t.Errorf("above 5,000 rows, %q: %v on %s, want %q", term, got, engine, want)
			}
		}
		f.exec(t, "UPDATE pages SET deleted_at = 1 WHERE id = $1", rows[len(rows)-1])
		if got, engine := search("cme"); engine != engineMemory || strings.Join(got, ",") != "Acme rocket,Ocme" {
			t.Errorf("5,000 rows: %v on %s", got, engine)
		}
	})
}

func TestThePlannerNamesTheTermThatKeepsAQueryInMemory(t *testing.T) {
	f := loadQueryCases(t, "filter")
	property := func(kind PropertyType) id.ID {
		for _, p := range f.properties {
			if p.Kind.Type == kind {
				return p.ID
			}
		}
		t.Fatalf("no %s", kind)
		return id.ID{}
	}
	formula, rollup, relation, text := property(TypeFormula), property(TypeRollup), property(TypeRelation),
		property(TypeText)
	rule := func(propertyID id.ID, operator FilterOperator, value any) FilterGroup {
		return FilterGroup{Op: GroupAnd, Children: []FilterNode{{Rule: &FilterRule{PropertyID: propertyID,
			Operator: operator, Value: value}}}}
	}
	find := func(propertyID id.ID) *Property { return findProperty(f.properties, propertyID) }
	budapest, _ := time.LoadLocation("Europe/Budapest")
	decades := planFacts{dateSpans: map[id.ID][2]int64{property(TypeDate): {0, 4_000_000_000_000}}}
	for _, c := range []struct {
		name  string
		input planInput
		want  *Blocker
	}{
		{"keys", planInput{}, &Blocker{Kind: blockKeys}},
		{"formula filter", planInput{keysReady: true, filter: rule(formula, OpIsEmpty, nil)},
			&Blocker{Kind: blockFilter, Property: formula, Reason: reasonNotReady}},
		{"rollup sort", planInput{keysReady: true, sorts: []ViewSort{{PropertyID: rollup}}},
			&Blocker{Kind: blockSort, Property: rollup, Reason: reasonNotReady}},
		{"a rollup that is never stored", planInput{keysReady: true, sorts: []ViewSort{{PropertyID: rollup}},
			unstored: map[id.ID]string{rollup: "related pages that some readers cannot read"}},
			&Blocker{Kind: blockSort, Property: rollup, Reason: "related pages that some readers cannot read"}},
		{"a stored formula sorts in SQL", planInput{keysReady: true, sorts: []ViewSort{{PropertyID: formula}},
			stored: map[id.ID]storedForm{formula: formNumber}}, nil},
		{"relation filter", planInput{keysReady: true, filter: rule(relation, OpContains, "a")},
			&Blocker{Kind: blockFilter, Property: relation, Reason: reasonRelation}},
		{"a relation sort sorts nothing", planInput{keysReady: true, sorts: []ViewSort{{PropertyID: relation}}}, nil},
		{"non-ASCII text", planInput{keysReady: true, filter: rule(text, OpContains, "é")},
			&Blocker{Kind: blockFilter, Property: text, Reason: "a text rule with a non-ASCII value"}},
		{"rollup footer", planInput{keysReady: true, calcs: []footerCalc{{find(rollup), "count_all"}}},
			&Blocker{Kind: blockCalculation, Property: rollup, Reason: reasonNotReady}},
		{"files unique", planInput{keysReady: true, calcs: []footerCalc{{find(property(TypeFiles)), "count_unique"}}},
			&Blocker{Kind: blockCalculation, Property: property(TypeFiles), Reason: "files are unique by their whole list"}},
		{"board by text", planInput{keysReady: true, columns: find(text)},
			&Blocker{Kind: blockBoard, Property: text, Reason: "not a group property"}},
		{"search shows a created time", planInput{keysReady: true,
			search: newSearch("a", ViewTable, ViewConfig{}, f.properties)},
			&Blocker{Kind: blockSearch, Property: property(TypeCreatedTime), Reason: "times are not indexed"}},
		{"search shows a relation", planInput{keysReady: true, search: newSearch("a", ViewTable,
			ViewConfig{Columns: hiddenColumns(f.properties, TypeCreatedTime, TypeLastEditedTime)}, f.properties)},
			&Blocker{Kind: blockSearch, Property: relation, Reason: reasonRelation}},
		{"long names of many people", planInput{keysReady: true, sorts: []ViewSort{{PropertyID: property(TypePerson)}},
			facts: planFacts{mostPeople: map[id.ID]int{property(TypePerson): 30}}},
			&Blocker{Kind: blockSort, Property: property(TypePerson),
				Reason: "the names of one value can pass the compared length"}},
		{"a date sort over a century of offset changes", planInput{keysReady: true, facts: decades,
			sorts: []ViewSort{{PropertyID: property(TypeDate)}}},
			&Blocker{Kind: blockSort, Property: property(TypeDate), Reason: reasonShifts}},
	} {
		c.input.properties = f.properties
		ctx := f.ctx
		ctx.Location = budapest
		c.input.ctx = &ctx
		_, got := plan(c.input)
		if !(got == nil && c.want == nil || got != nil && c.want != nil && *got == *c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	utc := f.ctx
	utc.Location = time.UTC
	if _, blocker := plan(planInput{keysReady: true, properties: f.properties, ctx: &utc, facts: decades,
		sorts: []ViewSort{{PropertyID: property(TypeDate)}}}); blocker != nil {
		t.Errorf("a date sort in UTC: %v", blocker)
	}
}

func TestADayOfTheZoneIsOneSpanOfInstants(t *testing.T) {
	budapest, _ := time.LoadLocation("Europe/Budapest")
	santiago, _ := time.LoadLocation("America/Santiago")
	ms := func(text string) int64 {
		at, _ := time.Parse(time.RFC3339, text)
		return at.UnixMilli()
	}
	day := func(text string) time.Time {
		at, _ := time.Parse(time.DateOnly, text)
		return at
	}
	bounds, ok := dayBoundsOf(day("2026-10-25"), budapest)
	if !ok || bounds.time != [2]int64{ms("2026-10-24T22:00:00Z"), ms("2026-10-25T23:00:00Z")} ||
		bounds.day != [2]int64{ms("2026-10-25T00:00:00Z"), ms("2026-10-26T00:00:00Z")} {
		t.Errorf("the day the clock falls back lasts 25 hours: %v %v", bounds, ok)
	}
	// Santiago springs forward at 00:00 → 01:00 (2026-09-06): the day starts at the end of the gap.
	if bounds, ok := dayBoundsOf(day("2026-09-06"), santiago); !ok || bounds.time[0] != ms("2026-09-06T04:00:00Z") {
		t.Errorf("a midnight in a gap: %v %v", bounds, ok)
	}
	s, ok := dayShifts(ms("2026-03-01T00:00:00Z"), ms("2026-12-01T00:00:00Z"), budapest)
	if !ok || s.base != -3_600_000 || !slices.Equal(s.changes, [][2]int64{{ms("2026-03-30T00:00:00Z"), -7_200_000},
		{ms("2026-10-26T00:00:00Z"), -3_600_000}}) {
		t.Errorf("shifts %v %v", s, ok)
	}
}

// hiddenColumns is a hidden column for each property of the types.
func hiddenColumns(properties []Property, types ...PropertyType) []ViewColumn {
	var columns []ViewColumn
	for _, property := range properties {
		if slices.Contains(types, property.Kind.Type) {
			columns = append(columns, ViewColumn{PropertyID: property.ID, Width: defaultWidth, Hidden: true})
		}
	}
	return columns
}

// The SQL engine counts the matching rows in the scan of a sorted page (spec 9.20): every page has the total, also
// a page after a cursor whose later rows are gone.
func TestTheSQLEngineGivesTheTotalOnEveryPage(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s := newEngineSeed(t, database)
		config := &ViewConfig{Sorts: []ViewSort{{PropertyID: id.MustParse(s.score), Direction: SortDesc}},
			Filter: FilterGroup{Op: GroupAnd, Children: []FilterNode{
				{Rule: &FilterRule{PropertyID: id.MustParse(s.note), Operator: OpContains, Value: "10"}}}}}
		limit := 1
		input := ViewQuery{Config: config, Limit: &limit}
		var ids []string
		for {
			page := s.query(t, input)
			if page.engine != engineSQL || page.Total != 4 {
				t.Fatalf("page %d: engine %s, total %d, want sql and 4", len(ids)+1, page.engine, page.Total)
			}
			ids = append(ids, idsOfRows(page.Rows)...)
			if page.NextCursor == nil {
				break
			}
			input.Cursor = page.NextCursor
		}
		if len(ids) != 4 {
			t.Fatalf("got %d rows, want 4", len(ids))
		}
		limit = 3
		first := s.query(t, ViewQuery{Config: config, Limit: &limit})
		s.f.exec(t, "UPDATE pages SET deleted_at = $1 WHERE id = $2", time.Now().UnixMilli(), ids[3])
		last := s.query(t, ViewQuery{Config: config, Limit: &limit, Cursor: first.NextCursor})
		if len(last.Rows) != 0 || last.Total != 3 || last.NextCursor != nil {
			t.Fatalf("after the trashed last row: %d rows, total %d, more %v; want 0, 3, none", len(last.Rows),
				last.Total, last.NextCursor != nil)
		}
	})
}
