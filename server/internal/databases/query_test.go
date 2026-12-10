package databases

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// The cases that @orbit/database also runs (packages/database/cases/, spec P3 14.4), so the engines cannot drift
// apart.

type queryFixture struct {
	properties []Property
	rows       []DatabaseRow
	ctx        QueryContext
	cases      []map[string]json.RawMessage
}

func loadQueryCases(t *testing.T, name string) queryFixture {
	t.Helper()
	text, err := os.ReadFile("../../../packages/database/cases/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Ctx struct {
			UserID   id.ID            `json:"user_id"`
			Now      time.Time        `json:"now"`
			TimeZone string           `json:"time_zone"`
			Members  map[id.ID]string `json:"members"`
		} `json:"ctx"`
		Related    map[string]struct{ Title string } `json:"related_pages"`
		Properties []struct {
			ID       string          `json:"id"`
			Name     string          `json:"name"`
			Type     string          `json:"type"`
			Config   json.RawMessage `json:"config"`
			Position int64           `json:"position"`
		} `json:"properties"`
		Rows []struct {
			ID         id.ID          `json:"id"`
			Title      string         `json:"title"`
			Icon       *string        `json:"icon"`
			Position   int64          `json:"position"`
			Version    uint64         `json:"version"`
			CreatedAt  time.Time      `json:"created_at"`
			CreatedBy  id.ID          `json:"created_by"`
			UpdatedAt  time.Time      `json:"updated_at"`
			UpdatedBy  id.ID          `json:"updated_by"`
			HasContent bool           `json:"has_content"`
			Values     map[string]any `json:"values"`
		} `json:"rows"`
		Cases []map[string]json.RawMessage `json:"cases"`
	}
	if err := jsonx.Decode(text, &file); err != nil {
		t.Fatal(err)
	}
	var f queryFixture
	for _, p := range file.Properties {
		property, err := PropertyFromStored(p.ID, p.Name, p.Type, string(p.Config), p.Position)
		if err != nil {
			t.Fatalf("property %s: %v", p.Name, err)
		}
		f.properties = append(f.properties, property)
	}
	for _, r := range file.Rows {
		f.rows = append(f.rows, DatabaseRow{ID: r.ID, Title: r.Title, Icon: r.Icon, Position: r.Position,
			Version: r.Version, CreatedAt: timestamp.Millis(r.CreatedAt.UnixMilli()), CreatedBy: r.CreatedBy,
			UpdatedAt: timestamp.Millis(r.UpdatedAt.UnixMilli()), UpdatedBy: r.UpdatedBy, HasContent: r.HasContent,
			Values: r.Values})
	}
	location, err := time.LoadLocation(file.Ctx.TimeZone)
	if err != nil {
		t.Fatal(err)
	}
	related := map[string]string{}
	for pageID, page := range file.Related {
		related[pageID] = page.Title
	}
	f.ctx = QueryContext{UserID: file.Ctx.UserID, Now: file.Ctx.Now, Location: location, Members: file.Ctx.Members,
		Related: related}
	f.cases = file.Cases
	return f
}

func queryFailures(t *testing.T, f queryFixture, query func(map[string]json.RawMessage) (FilterGroup, []ViewSort)) {
	t.Helper()
	for _, c := range f.cases {
		filter, sorts := query(c)
		var got []string
		rows := filterRows(slices.Clone(f.rows), f.properties, filter, &f.ctx)
		for _, row := range sortedRows(t, rows, f.properties, sorts, &f.ctx) {
			got = append(got, row.ID.String())
		}
		var expected []string
		if err := json.Unmarshal(c["expected_ids"], &expected); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, expected) {
			t.Errorf("%s: got %v want %v", c["name"], got, expected)
		}
	}
}

func TestQueryFilterCases(t *testing.T) {
	f := loadQueryCases(t, "filter")
	if len(f.cases) <= 40 {
		t.Fatal("the cases load")
	}
	queryFailures(t, f, func(c map[string]json.RawMessage) (FilterGroup, []ViewSort) {
		var filter FilterGroup
		if err := json.Unmarshal(c["filter"], &filter); err != nil {
			t.Fatal(err)
		}
		return filter, nil
	})
}

func TestQuerySortCases(t *testing.T) {
	f := loadQueryCases(t, "sort")
	if len(f.cases) <= 10 {
		t.Fatal("the cases load")
	}
	queryFailures(t, f, func(c map[string]json.RawMessage) (FilterGroup, []ViewSort) {
		var sorts []ViewSort
		if err := json.Unmarshal(c["sorts"], &sorts); err != nil {
			t.Fatal(err)
		}
		return FilterGroup{Op: GroupAnd}, sorts
	})
}

// sortedRows is every row of rows in sort order.
func sortedRows(t *testing.T, rows []DatabaseRow, properties []Property, sorts []ViewSort,
	ctx *QueryContext) []DatabaseRow {
	t.Helper()
	page, err := sortPage(rows, properties, sorts, ctx, nil, len(rows))
	if err != nil {
		t.Fatal(err)
	}
	return page.rows
}

// fixtureRow is the fixture's row with this id.
func (f queryFixture) row(t *testing.T, rowID string) DatabaseRow {
	t.Helper()
	for _, row := range f.rows {
		if row.ID.String() == rowID {
			return row
		}
	}
	t.Fatalf("no row %s", rowID)
	return DatabaseRow{}
}

func (f queryFixture) property(t *testing.T, raw json.RawMessage) *Property {
	t.Helper()
	var propertyID string
	if err := json.Unmarshal(raw, &propertyID); err != nil {
		t.Fatal(err)
	}
	for i := range f.properties {
		if f.properties[i].ID.String() == propertyID {
			return &f.properties[i]
		}
	}
	t.Fatalf("no property %s", propertyID)
	return nil
}

// caseView is a case's view type and its repaired config.
func (f queryFixture) caseView(t *testing.T, c map[string]json.RawMessage) (ViewType, ViewConfig) {
	t.Helper()
	var view struct {
		Type   ViewType        `json:"type"`
		Config json.RawMessage `json:"config"`
	}
	if err := json.Unmarshal(c["view"], &view); err != nil {
		t.Fatal(err)
	}
	var config ViewConfig
	if err := json.Unmarshal(view.Config, &config); err != nil {
		t.Fatal(err)
	}
	config.repair(view.Type, f.properties)
	return view.Type, config
}

// wantJSON fails unless got and want are the same JSON value (numbers compare as float64).
func wantJSON(t *testing.T, name json.RawMessage, got, want any) {
	t.Helper()
	canon := func(value any) string {
		text, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var decoded any
		if err := json.Unmarshal(text, &decoded); err != nil {
			t.Fatal(err)
		}
		text, _ = json.Marshal(decoded)
		return string(text)
	}
	g, w := canon(got), canon(want)
	if g != w {
		t.Errorf("%s:\n got %s\nwant %s", name, g, w)
	}
}

// As applyView: the repaired config's filter, then the search, then its sorts.
func TestQuerySearchCases(t *testing.T) {
	f := loadQueryCases(t, "search")
	if len(f.cases) <= 20 {
		t.Fatal("the cases load")
	}
	for _, c := range f.cases {
		viewType, config := f.caseView(t, c)
		rows := filterRows(slices.Clone(f.rows), f.properties, config.Filter, &f.ctx)
		var term string
		if err := json.Unmarshal(c["search"], &term); err != nil {
			t.Fatal(err)
		}
		if search := newSearch(term, viewType, config, f.properties); search != nil {
			rows = slices.DeleteFunc(rows, func(row DatabaseRow) bool { return !search.matches(&row, &f.ctx) })
		}
		got := []string{}
		for _, row := range sortedRows(t, rows, f.properties, config.Sorts, &f.ctx) {
			got = append(got, row.ID.String())
		}
		wantJSON(t, c["name"], got, c["expected_ids"])
	}
}

// As groupRows and laneRows of board.ts, on the rows in their file order.
func TestQueryBoardCases(t *testing.T) {
	f := loadQueryCases(t, "board")
	if len(f.cases) <= 8 {
		t.Fatal("the cases load")
	}
	group := func(g boardGroup) map[string]any {
		ids := []string{}
		for _, row := range g.rows {
			ids = append(ids, f.rows[row].ID.String())
		}
		return map[string]any{"key": g.key, "ids": ids, "hidden": g.hidden}
	}
	for _, c := range f.cases {
		var config ViewConfig
		if err := json.Unmarshal(c["config"], &config); err != nil {
			t.Fatal(err)
		}
		columns := f.property(t, c["group_by"])
		groups := []any{}
		for _, g := range groupRows(f.rows, columns, config, f.ctx.Members) {
			groups = append(groups, group(g))
		}
		got := map[string]any{"groups": groups, "lanes": nil}
		want := map[string]any{"groups": c["groups"], "lanes": nil}
		if laneProperty, ok := c["sub_group_by"]; ok {
			lanes := []any{}
			for _, lane := range laneRows(f.rows, columns, f.property(t, laneProperty), config, f.ctx.Members) {
				value := group(lane.group)
				laneColumns := []any{}
				for _, column := range lane.columns {
					laneColumns = append(laneColumns, group(column))
				}
				value["columns"] = laneColumns
				lanes = append(lanes, value)
			}
			got["lanes"], want["lanes"] = lanes, c["lanes"]
		}
		wantJSON(t, c["name"], got, want)
	}
}

// As calculationResult of calculate.ts, over the case's rows (all rows when it names none).
func TestQueryCalculateCases(t *testing.T) {
	f := loadQueryCases(t, "calculate")
	if len(f.cases) <= 40 {
		t.Fatal("the cases load")
	}
	for _, c := range f.cases {
		var function Calculation
		if err := json.Unmarshal(c["calculation"], &function); err != nil {
			t.Fatal(err)
		}
		rows := f.rows
		if raw, ok := c["row_ids"]; ok {
			var ids []string
			if err := json.Unmarshal(raw, &ids); err != nil {
				t.Fatal(err)
			}
			rows = nil
			for _, rowID := range ids {
				rows = append(rows, f.row(t, rowID))
			}
		}
		got := calculationResult(rows, f.property(t, c["property_id"]), function, f.ctx.Location)
		wantJSON(t, c["name"], got, c["expected"])
	}
}

// As rowSpan and undatedRows of calendar.ts, and barOf of timeline.ts, with the bounds that timelineRange reads.
func TestQueryRangeCases(t *testing.T) {
	f := loadQueryCases(t, "range")
	if len(f.cases) <= 10 {
		t.Fatal("the cases load")
	}
	for _, c := range f.cases {
		viewType, config := f.caseView(t, c)
		p := placementOf(viewType, config, f.properties)
		if p == nil {
			t.Fatalf("%s: no placement", c["name"])
		}
		var w window
		if raw, ok := c["range"]; ok {
			var r struct{ From, To string }
			if err := json.Unmarshal(raw, &r); err != nil {
				t.Fatal(err)
			}
			from, _ := time.Parse(time.DateOnly, r.From)
			to, _ := time.Parse(time.DateOnly, r.To)
			w.days = &daySpan{start: from, end: to}
		}
		ids := []string{}
		for _, row := range windowRows(f.rows, p, w, f.ctx.Location) {
			ids = append(ids, row.ID.String())
		}
		got := map[string]any{"ids": ids, "bounds": nil}
		want := map[string]any{"ids": c["expected_ids"], "bounds": nil}
		if raw, ok := c["bounds"]; ok {
			want["bounds"] = raw
		}
		if p.timeline {
			if span, ok := bounds(f.rows, p, f.ctx.Location); ok {
				got["bounds"] = map[string]string{"start": span.start.Format(time.DateOnly),
					"end": span.end.Format(time.DateOnly)}
			}
		}
		wantJSON(t, c["name"], got, want)
	}
}

func TestCleanRoundsATieAwayFromZeroAsToPrecisionDoes(t *testing.T) {
	for number, want := range map[float64]float64{0.1 + 0.2: 0.3, 1_234_567_890_123_445: 1_234_567_890_123_450,
		-1_234_567_890_123_445: -1_234_567_890_123_450, 10.0 / 3.0: 3.333_333_333_333_33} {
		if got := clean(number); got != want {
			t.Errorf("clean(%v) = %v, want %v", number, got, want)
		}
	}
	if got := []float64{jsRound(2.5), jsRound(-2.5), jsRound(0.49)}; !slices.Equal(got, []float64{3, -2, 0}) {
		t.Errorf("jsRound %v", got)
	}
}
