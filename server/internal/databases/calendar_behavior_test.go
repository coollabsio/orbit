package databases

import (
	"context"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// List and calendar views, their configs and repairs, on the store.

// msPatchView sets a view's config, decoded from config as PATCH …/views/{id} decodes it.
func msPatchView(t *testing.T, f *fixture, database, view id.ID, config map[string]any) error {
	t.Helper()
	var parsed ViewConfig
	if err := jsonx.Decode([]byte(encodeJSON(t, config)), &parsed); err != nil {
		t.Fatalf("%v: %v", config, err)
	}
	_, err := f.store.UpdateView(context.Background(), f.workspace, database, view, f.owner,
		ViewChanges{Config: &parsed}, "req", timestamp.Now())
	return err
}

func TestACalendarPlacesRowsByItsDatePropertyOrTheFirstDateProperty(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		events := msDatabase(t, f, "Events")
		notes := msAdd(t, f, events, "Notes", TypeText, "").String()
		created := msMustView(t, f, events, "Calendar", ViewCalendar, "")
		view, err := id.Parse(created["id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		config := msViewConfig(t, f, events, view.String())
		msAbsent(t, config, "date_property_id", "no date property: none (the client asks to choose one)")
		msAbsent(t, config, "calendar_mode", "month")

		due := msAdd(t, f, events, "Due", TypeDate, "").String()
		start := msAdd(t, f, events, "Start", TypeDate, "")
		createdTime := msAdd(t, f, events, "Created", TypeCreatedTime, "")
		msSame(t, msViewConfig(t, f, events, view.String())["date_property_id"], due,
			"repair takes the first date property")

		config = msViewConfig(t, f, events, view.String())
		config["date_property_id"] = start.String()
		config["calendar_mode"] = "week"
		config["card_properties"] = []string{notes}
		if err := msPatchView(t, f, events, view, config); err != nil {
			t.Fatal(err)
		}
		saved := msViewConfig(t, f, events, view.String())
		msSame(t, []any{saved["date_property_id"], saved["calendar_mode"], saved["card_properties"]},
			[]any{start.String(), "week", []string{notes}})

		config["calendar_mode"] = "month"
		config["date_property_id"] = createdTime.String()
		if err := msPatchView(t, f, events, view, config); err != nil {
			t.Fatalf("a created time places rows too: %v", err)
		}
		saved = msViewConfig(t, f, events, view.String())
		msSame(t, saved["date_property_id"], createdTime.String())
		msAbsent(t, saved, "calendar_mode", "month is the default")

		config["date_property_id"] = notes
		msWantField(t, msPatchView(t, f, events, view, config), "config.date_property_id")

		dueID, _ := id.Parse(due)
		for _, gone := range []id.ID{createdTime, dueID} {
			msDeleteProperty(t, f, events, gone)
		}
		msSame(t, msViewConfig(t, f, events, view.String())["date_property_id"], start.String(),
			"a deleted date property gives way to the first one left")
		msDeleteProperty(t, f, events, start)
		config = msViewConfig(t, f, events, view.String())
		msAbsent(t, config, "date_property_id")
		msSame(t, config["card_properties"], []string{notes})
	})
}

func TestAListViewKeepsItsColumnsSortsAndFilter(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		reading := msDatabase(t, f, "Reading")
		detail := msDetail(t, f, reading)
		name := msPropertyNamed(t, detail, "Name")["id"].(string)
		tags := msPropertyNamed(t, detail, "Tags")["id"].(string)
		pages := msAdd(t, f, reading, "Pages", TypeNumber, "")
		config := map[string]any{
			"columns": []any{
				map[string]any{"property_id": name, "width": 280, "hidden": false},
				map[string]any{"property_id": pages.String(), "width": 120, "hidden": false},
				map[string]any{"property_id": tags, "width": 200, "hidden": true},
			},
			"sorts": []any{map[string]any{"property_id": pages.String(), "direction": "desc"}},
			"filter": map[string]any{"op": "and", "children": []any{
				map[string]any{"property_id": pages.String(), "operator": ">", "value": 100.0},
			}},
			"wrap_cells": false,
		}
		view := msMustView(t, f, reading, "List", ViewList, encodeJSON(t, config))
		msSame(t, view["type"], "list")
		msSame(t, msViewConfig(t, f, reading, view["id"]), config)

		msDeleteProperty(t, f, reading, pages)
		msSame(t, msViewConfig(t, f, reading, view["id"]), map[string]any{
			"columns": []any{
				map[string]any{"property_id": name, "width": 280, "hidden": false},
				map[string]any{"property_id": tags, "width": 200, "hidden": true},
			},
			"sorts":      []any{},
			"filter":     map[string]any{"op": "and", "children": []any{}},
			"wrap_cells": false,
		}, "a deleted property leaves the list's columns, sorts and filter")
	})
}
