package notion

import (
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func TestDerivedIDsAreStableV7IDs(t *testing.T) {
	database := id.MustParse("01900000-0000-7000-8000-000000000001")
	propertyID := PropertyID(database, "%3B%60IZ")
	if propertyID != PropertyID(database, ";`IZ") {
		t.Fatal("encoded or not")
	}
	if propertyID == PropertyID(database, "title") {
		t.Fatal("different Notion ids give different ids")
	}
	if !strings.HasPrefix(propertyID.String(), "01900000-0000-7") {
		t.Fatalf("time prefix: %s", propertyID)
	}
	option := OptionID(propertyID, "abc")
	if len(option) != 25 || strings.Trim(option, "abcdefghijklmnopqrstuvwxyz0123456789") != "" {
		t.Fatalf("option id: %q", option)
	}
	// Stored ids: computed outside Go (sha256 of "<database>/<decoded id>").
	for notionID, want := range map[string]string{
		"%3B%60IZ": "01900000-0000-7889-9174-3e783226ea97",
		"title":    "01900000-0000-7eff-b732-510f856ce6f8",
		"%E2%82a":  "01900000-0000-7891-ae71-dc502e029cea",
	} {
		if got := PropertyID(database, notionID).String(); got != want {
			t.Errorf("PropertyID(%q) = %s, want %s", notionID, got, want)
		}
	}
	if option != "nf6123ad8fe0005133c792755" {
		t.Errorf("OptionID = %s", option)
	}
}

func TestDatesBecomeUTC(t *testing.T) {
	for raw, want := range map[string]string{
		"2026-11-09":                    "2026-11-09",
		"2026-11-09T00:30:00.000+01:00": "2026-11-08T23:30:00Z",
		"2026-12-31T23:00:00-02:00":     "2027-01-01T01:00:00Z",
		"2026-11-06T20:17:00.000Z":      "2026-11-06T20:17:00Z",
	} {
		if got, ok := datePoint(raw); !ok || got != want {
			t.Errorf("datePoint(%q) = %q, %v; want %q", raw, got, ok, want)
		}
	}
	if got, ok := datePoint("soon"); ok {
		t.Errorf("datePoint(soon) = %q", got)
	}
}

func TestFiltersKeepAndOrGroupsUpToThreeLevels(t *testing.T) {
	planned := []plannedProperty{{notionID: "a", notionType: "checkbox", name: "A", id: id.New(),
		propertyType: databases.TypeCheckbox}}
	mapping := filterMapping{planned: planned, users: map[string]string{}, complete: true}
	leaf := map[string]any{"property": "A", "checkbox": map[string]any{"equals": true}}
	unknown := map[string]any{"property": "B", "checkbox": map[string]any{"equals": true}}
	node, err := mapping.node(map[string]any{"or": []any{leaf, map[string]any{"and": []any{leaf, unknown}},
		map[string]any{"and": []any{unknown}}}}, 1)
	if err != nil || node == nil || node.Group == nil {
		t.Fatalf("an or group maps to a group: %+v, %v", node, err)
	}
	group := node.Group
	if group.Op != databases.GroupOr {
		t.Errorf("op = %s", group.Op)
	}
	if len(group.Children) != 2 {
		t.Fatalf("a group left empty goes: %d children", len(group.Children))
	}
	if inner := group.Children[1].Group; inner == nil || len(inner.Children) != 1 {
		t.Errorf("the inner and group keeps its known rule: %+v", group.Children[1])
	}
	if mapping.complete {
		t.Error("the unknown property is reported")
	}

	var deep any = leaf
	for range 4 {
		deep = map[string]any{"and": []any{deep}}
	}
	if _, err := mapping.node(deep, 1); err == nil {
		t.Error("4 levels are dropped whole")
	}
}

func TestNotionIDsDecode(t *testing.T) {
	for raw, want := range map[string]string{"%3B%60IZ": ";`IZ", "title": "title", "100%": "100%",
		"%E2%82a": "�a", "%FF%FFx": "��x"} {
		if got := decodePropertyID(raw); got != want {
			t.Errorf("decodePropertyID(%q) = %q, want %q", raw, got, want)
		}
	}
}

// The plan of a data source is a schema that the databases package accepts, in the first view's column order,
// and a Notion formula over imported properties stays live.
func TestPlanDatabaseIsAValidSchema(t *testing.T) {
	var source Source
	if err := DecodeValue([]byte(`{
		"id": "11111111-1111-1111-1111-111111111111",
		"properties": {
			"Name": {"id": "title", "type": "title", "title": {}},
			"Price": {"id": "p%3Ar", "type": "number", "number": {"format": "euro"}},
			"Total": {"id": "tot", "type": "formula", "formula": {
				"expression": "{{notion:block_property:p%3Ar:00000000-0000-0000-0000-000000000000:abc}} * 2"}},
			"Stage": {"id": "st", "type": "status", "status": {
				"options": [{"id": "o1", "name": "Open", "color": "red"}, {"id": "o2", "name": "Shipped"}],
				"groups": [{"name": "In progress", "option_ids": ["o1"]}, {"name": "Complete", "option_ids": ["o2"]}]}},
			"Button": {"id": "btn", "type": "button", "button": {}}
		}}`), &source.DataSource); err != nil {
		t.Fatal(err)
	}
	var views []NotionView
	if err := DecodeValue([]byte(`[{"id": "v1", "data_source_id": "11111111111111111111111111111111",
		"name": "Board", "type": "board",
		"configuration": {"properties": [{"property_id": "st"}, {"property_id": "p:r", "visible": false}],
			"group_by": {"property_id": "st"}},
		"filter": {"property": "Price", "number": {"greater_than": 5}},
		"sorts": [{"property": "Name", "direction": "descending"}, {"property": "Gone"}]}]`), &views); err != nil {
		t.Fatal(err)
	}
	source.Views = &views
	database := id.MustParse("01900000-0000-7000-8000-000000000001")
	plan := PlanDatabase(database, &source, Members{})

	var names []string
	for _, property := range plan.Properties {
		names = append(names, property.Name)
	}
	if got := strings.Join(names, ","); got != "Stage,Price,Name,Total" {
		t.Errorf("property order = %s", got)
	}
	if plan.Properties[3].Type != databases.TypeFormula {
		t.Errorf("formula stays live: %s %s", plan.Properties[3].Type, plan.Properties[3].Config)
	}
	if plan.Report.Lossy["formula_values"] != 0 || plan.Report.Skipped["property:button"] != 1 ||
		plan.Report.Lossy["view_sort"] != 1 {
		t.Errorf("report = %+v", plan.Report)
	}
	view := plan.Views[0].Config
	stage := PropertyID(database, "st")
	if view.GroupBy == nil || *view.GroupBy != stage || len(view.Sorts) != 1 || len(view.Filter.Children) != 1 {
		t.Errorf("view config = %+v", view)
	}
	if rule := view.Filter.Children[0].Rule; rule == nil || rule.Operator != databases.OpGt ||
		rule.Value != doc.Float(5) {
		t.Errorf("filter rule = %+v", view.Filter.Children[0])
	}
	if _, dropped, err := databases.NewDatabaseSchema(plan.Properties, plan.Views); err != nil || dropped != 0 {
		t.Fatalf("NewDatabaseSchema: %v (dropped %d)", err, dropped)
	}

	// A row's values are accepted by their properties.
	var row NotionPage
	if err := DecodeValue([]byte(`{"id": "22222222222222222222222222222222", "properties": {
		"Name": {"id": "title", "type": "title", "title": [{"plain_text": "Lamp"}]},
		"Price": {"id": "p%3Ar", "type": "number", "number": 12},
		"Stage": {"id": "st", "type": "status", "status": {"id": "o2", "name": "Shipped"}}}}`), &row); err != nil {
		t.Fatal(err)
	}
	properties := make([]databases.Property, len(plan.Properties))
	for i, planned := range plan.Properties {
		kind, err := databases.ParseKind(planned.Type, planned.Config)
		if err != nil {
			t.Fatalf("ParseKind(%s): %v", planned.Name, err)
		}
		properties[i] = databases.Property{ID: planned.ID, Name: planned.Name, Kind: kind, Position: int64(i)}
	}
	rowPlan := PlanRow(database, &row, properties, Members{}, map[string]string{})
	if rowPlan.Title != "Lamp" || len(rowPlan.Values) != 2 || !rowPlan.Report.IsClean() {
		t.Fatalf("row plan = %+v", rowPlan)
	}
	if rowPlan.Values[0].Value != doc.Float(12) || rowPlan.Values[1].Value != OptionID(stage, "o2") {
		t.Errorf("row values = %+v", rowPlan.Values)
	}
}
