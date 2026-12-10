package databases

import (
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// The button cases, on the store (the press limiter through the route).

func tbPress(f *fixture, actor, db, row, button id.ID, today *string, now timestamp.Millis) (ButtonPress, error) {
	return f.store.PressButton(tbCtx, f.workspace, db, row, button, actor, today, "req", now)
}

// tbRowIn is the row id of detail.
func tbRowIn(t *testing.T, detail detailRows, row id.ID) DatabaseRow {
	t.Helper()
	for _, r := range detail.Rows {
		if r.ID == row {
			return r
		}
	}
	t.Fatalf("no row %s", row)
	return DatabaseRow{}
}

func tbUTCDay(now timestamp.Millis) string {
	return time.UnixMilli(int64(now)).UTC().Format("2006-01-02")
}

func TestAPressSetsValuesAddsRowsAndReturnsTheURL(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		db := f.database
		done := tbProp(t, f, db, "Done", TypeCheckbox, "").String()
		owner := tbProp(t, f, db, "Owner", TypePerson, "").String()
		due := tbProp(t, f, db, "Due", TypeDate, "").String()
		closed := tbProp(t, f, db, "Closed", TypeDate, "").String()
		note := tbProp(t, f, db, "Note", TypeText, "").String()
		log, logTitle, _, _ := f.databasePage(t, "Log")
		when := tbProp(t, f, log, "When", TypeDate, "").String()
		title := f.title.String()

		run := tbProp(t, f, db, "Run", TypeButton, `{"label": "  Close  ", "confirm": "Close this task?", "actions": [
			{"type": "set_values", "values": {"`+done+`": true, "`+owner+`": "me", "`+due+`": "today", "`+closed+
			`": {"start": "now", "end": null}, "`+note+`": "closed"}},
			{"type": "add_row", "database_id": "`+db.String()+`", "values": {"`+title+`": "Follow-up", "`+owner+`": ["me"]}},
			{"type": "add_row", "database_id": "`+log.String()+`", "values": {"`+logTitle.String()+
			`": "Closed a task", "`+when+`": "today"}},
			{"type": "open_url", "url": "https://orbit.so/done"}]}`)
		for _, property := range tbGet(t, f, db).Properties {
			if property.ID == run {
				tbSame(t, "label", tbTree(t, property.Config).(map[string]any)["label"], `"Close"`)
			}
		}
		task := tbRow(t, f, db, NewRow{Title: "Ship"}).ID

		now := timestamp.Now()
		pressed, err := tbPress(f, f.owner, db, task, run, tbPtr("2026-11-09"), now)
		if err != nil {
			t.Fatal(err)
		}
		me := f.owner.String()
		values := pressed.Row.Values
		if pressed.Row.ID != task {
			t.Fatalf("row %s", pressed.Row.ID)
		}
		tbSame(t, "done", values[done], `true`)
		tbSame(t, "owner", values[owner], `["`+me+`"]`)
		tbSame(t, "due", values[due], `{"start": "2026-11-09", "end": null}`)
		tbSame(t, "note", values[note], `"closed"`)
		// "now" is the press time in UTC, to the second.
		moment := values[closed].(map[string]any)["start"].(string)
		parsed, err := time.Parse(time.RFC3339, moment)
		if err != nil || parsed.UnixMilli() != int64(now)/1000*1000 || !strings.HasSuffix(moment, "Z") {
			t.Fatalf("now %q for %d: %v", moment, now, err)
		}
		if pressed.OpenURL == nil || *pressed.OpenURL != "https://orbit.so/done" {
			t.Fatalf("open_url %v", pressed.OpenURL)
		}
		created := pressed.CreatedRows
		if len(created) != 2 || created[0].DatabaseID != db || created[0].Row.Title != "Follow-up" ||
			created[1].DatabaseID != log || created[1].Row.Title != "Closed a task" {
			t.Fatalf("created %+v", created)
		}
		tbSame(t, "follow-up owner", created[0].Row.Values[owner], `["`+me+`"]`)
		tbSame(t, "log when", created[1].Row.Values[when], `{"start": "2026-11-09", "end": null}`)

		// The writes are stored; the new row goes last.
		detail := tbGet(t, f, db)
		tbSame(t, "stored values", tbRowIn(t, detail, task).Values, encodeJSON(t, values))
		var titles []string
		for _, row := range detail.Rows {
			titles = append(titles, row.Title)
		}
		if strings.Join(titles, ",") != "Ship,Follow-up" {
			t.Fatalf("titles %v", titles)
		}
		if rows := len(tbGet(t, f, log).Rows); rows != 1 {
			t.Fatalf("log rows %d", rows)
		}

		// Without today, "today" is the UTC day.
		other := tbRow(t, f, db, NewRow{Title: "Other"}).ID
		now = timestamp.Now()
		pressed, err = tbPress(f, f.owner, db, other, run, nil, now)
		if err != nil {
			t.Fatal(err)
		}
		tbSame(t, "UTC day", pressed.Row.Values[due], `{"start": "`+tbUTCDay(now)+`", "end": null}`)
		_, err = tbPress(f, f.owner, db, other, run, tbPtr("tomorrow"), timestamp.Now())
		tbWantField(t, err, "today")
	})
}

func TestAFailedActionRollsBackEveryEarlierOne(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		db := f.database
		done := tbProp(t, f, db, "Done", TypeCheckbox, "").String()
		score := tbProp(t, f, db, "Score", TypeNumber, "").String()
		run := tbProp(t, f, db, "Run", TypeButton, `{"actions": [
			{"type": "set_values", "values": {"`+done+`": true}},
			{"type": "add_row", "database_id": "`+db.String()+`", "values": {"`+f.title.String()+`": "Made"}},
			{"type": "set_values", "values": {"`+score+`": "not a number"}}]}`)
		task := tbRow(t, f, db, NewRow{Title: "Ship"}).ID
		_, err := tbPress(f, f.owner, db, task, run, nil, timestamp.Now())
		tbWantField(t, err, "actions[2].values."+score)
		detail := tbGet(t, f, db)
		if len(detail.Rows) != 1 {
			t.Fatalf("rows %d, want no new row", len(detail.Rows))
		}
		tbSame(t, "Done stays unset", detail.Rows[0].Values, `{}`)
		if count := tbCount(t, f, "SELECT CAST(COUNT(*) AS BIGINT) FROM audit_events WHERE action = "+
			"'database.button_pressed' AND workspace_id = $1", f.workspace); count != 0 {
			t.Fatalf("audit events %d", count)
		}

		// A full target database also rolls the press back.
		LowerRowCap(db, 20)
		tbSeedRows(t, f, db, 19)
		_, err = tbPress(f, f.owner, db, task, run, nil, timestamp.Now())
		tbWantErr(t, err, ErrRowLimit)
		tbSame(t, "values after row limit", tbRowIn(t, tbGet(t, f, db), task).Values, `{}`)
	})
}

func TestAddRowNeedsAccessToItsTargetDatabase(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		db := f.database
		done := tbProp(t, f, db, "Done", TypeCheckbox, "")
		private, _, _, _ := f.databasePage(t, "Diary")
		tbPrivate(t, f, private)
		run := tbProp(t, f, db, "Run", TypeButton, `{"actions": [
			{"type": "set_values", "values": {"`+done.String()+`": true}},
			{"type": "add_row", "database_id": "`+private.String()+`"}]}`)
		task := tbRow(t, f, db, NewRow{Title: "Ship"}).ID

		_, err := tbPress(f, f.member, db, task, run, nil, timestamp.Now())
		tbWantErr(t, err, ErrNotFound)
		tbSame(t, "values", tbRowIn(t, tbGet(t, f, db), task).Values, `{}`)
		if rows := len(tbGet(t, f, private).Rows); rows != 0 {
			t.Fatalf("private rows %d", rows)
		}

		// The owner can read both, so the same press works for them.
		pressed, err := tbPress(f, f.owner, db, task, run, nil, timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		if pressed.CreatedRows[0].DatabaseID != private {
			t.Fatalf("created %+v", pressed.CreatedRows)
		}

		// A non-button property and an unknown row are not found.
		_, err = tbPress(f, f.owner, db, task, done, nil, timestamp.Now())
		tbWantErr(t, err, ErrPropertyNotFound)
		_, err = tbPress(f, f.owner, db, db, run, nil, timestamp.Now())
		tbWantErr(t, err, ErrNotFound)
	})
}

func TestPressesPastTenASecondAre429(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		run := tbProp(t, f, f.database, "Run", TypeButton, `{"actions": []}`)
		task := tbRow(t, f, f.database, NewRow{Title: "Ship"}).ID
		c := f.http(t, f.owner)
		path := "databases/" + f.database.String() + "/rows/" + task.String() + "/press/" + run.String()
		// Start at the beginning of a second, so all presses land in one window.
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
		start := time.Now()
		var statuses []int
		var last any
		for range 11 {
			status, body := c.call("POST", path, "{}")
			statuses = append(statuses, status)
			last = body
		}
		if elapsed := time.Since(start); elapsed >= 900*time.Millisecond {
			t.Fatalf("the presses took %v", elapsed)
		}
		for _, status := range statuses[:10] {
			if status != 200 {
				t.Fatalf("statuses %v", statuses)
			}
		}
		if statuses[10] != 429 || last.(map[string]any)["code"] != "database_button_rate_limit" {
			t.Fatalf("11th press %d %v", statuses[10], last)
		}
		time.Sleep(time.Second)
		c.must(200, "POST", path, "{}") // the next second admits again
	})
}

func TestButtonConfigsAreCheckedWhenSaved(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		url := `{"type": "open_url", "url": "https://orbit.so"}`
		set := `{"type": "set_values", "values": {}}`
		for _, c := range []struct{ config, field string }{
			{`{"actions": [` + strings.Repeat(set+",", 5) + set + `]}`, "config.actions"},
			{`{"actions": [` + url + `, ` + url + `]}`, "config.actions[1].url"},
			{`{"actions": [{"type": "open_url", "url": "javascript:alert(1)"}]}`, "config.actions[0].url"},
			{`{"label": "` + strings.Repeat("x", 201) + `"}`, "config.label"},
			{`{"confirm": "` + strings.Repeat("x", 501) + `"}`, "config.confirm"},
			{`{"actions": [{"type": "notify"}]}`, "config"},
		} {
			_, err := tbPropErr(f, f.database, "Run", TypeButton, c.config)
			tbWantField(t, err, c.field)
		}
		saved, err := tbPropErr(f, f.database, "Run", TypeButton, `{"confirm": "   ", "actions": [`+
			strings.Repeat(set+",", 4)+url+`]}`)
		if err != nil {
			t.Fatal(err)
		}
		config := tbTree(t, saved.Config).(map[string]any)
		if config["confirm"] != nil || len(config["actions"].([]any)) != 5 {
			t.Fatalf("config %v", config)
		}
	})
}

func TestAButtonIsNotAValueAFilterACsvColumnOrAFormQuestion(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		db := f.database
		run := tbProp(t, f, db, "Run", TypeButton, `{"actions": []}`).String()
		task := tbRow(t, f, db, NewRow{Title: "Ship"}).ID
		name := f.title.String()

		_, err := tbSetValues(f, db, task, tbValues(t, `{"`+run+`": "pressed"}`))
		tbWantField(t, err, "values."+run)
		_, err = f.store.CreateRow(tbCtx, f.workspace, db, f.owner, NewRow{Title: "New",
			Values: tbValues(t, `{"`+run+`": true}`)}, "req", timestamp.Now())
		tbWantField(t, err, "values."+run)

		for _, operator := range []string{"is", "contains"} {
			config := tbConfig(t, `{"filter": {"op": "and", "children": [{"property_id": "`+run+`", "operator": "`+
				operator+`", "value": "x"}]}}`)
			_, err := f.store.UpdateView(tbCtx, f.workspace, db, f.view, f.owner, ViewChanges{Config: config}, "req",
				timestamp.Now())
			if invalidField(err) == "" {
				t.Fatalf("filter %s on a button: %v, want a validation error", operator, err)
			}
		}

		// The import body maps columns at the route.
		c := f.http(t, f.owner)
		for _, target := range []string{`{"property_id": "` + run + `"}`, `{"new": "button"}`} {
			status, body := c.call("POST", "databases/"+db.String()+"/import", `{"columns": [
				{"name": "Name", "target": {"property_id": "`+name+`"}},
				{"name": "Run", "target": `+target+`}], "rows": [["Imported", "x"]]}`)
			if status != 422 {
				t.Fatalf("import to %s: %d %v", target, status, body)
			}
		}

		form := tbView(t, f, db, "Form", ViewForm, `{"form": {"questions": [
			{"property_id": "`+name+`", "required": true}, {"property_id": "`+run+`"}]}}`)
		tbSame(t, "questions", form.Config.Form.Questions, `[{"property_id": "`+name+`", "required": true}]`)
		if rows := len(tbGet(t, f, db).Rows); rows != 1 {
			t.Fatalf("rows %d", rows)
		}
	})
}
