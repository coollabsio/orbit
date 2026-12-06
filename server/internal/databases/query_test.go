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
		for _, row := range QueryRows(slices.Clone(f.rows), f.properties, filter, sorts, &f.ctx) {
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
