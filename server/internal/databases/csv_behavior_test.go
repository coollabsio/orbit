package databases

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// CSV imports into an existing database and into a new one, on the store.

// msCsvFixture is the fixture's database with a "Stage" select (option "Open") and a "Score" number, and an owner
// named "Owner Person".
func msCsvFixture(t *testing.T, database *db.Database) *fixture {
	t.Helper()
	f := newFixture(t, database)
	f.exec(t, "UPDATE users SET display_name = 'Owner Person' WHERE id = $1", f.owner)
	f.addProperty(t, "Stage", TypeSelect, `{"options": [{"name": "Open"}]}`)
	f.addProperty(t, "Score", TypeNumber, "")
	return f
}

func msPropertyNames(detail map[string]any) []string {
	var out []string
	for _, item := range msItems(detail["properties"]) {
		out = append(out, item.(map[string]any)["name"].(string))
	}
	return out
}

func msOptionNames(property map[string]any) []string {
	var out []string
	for _, option := range msItems(property["config"].(map[string]any)["options"]) {
		out = append(out, option.(map[string]any)["name"].(string))
	}
	return out
}

func msInto(propertyID string) ImportTarget {
	parsed, err := id.Parse(propertyID)
	if err != nil {
		panic(err)
	}
	return ImportTarget{Property: &parsed}
}

func msImport(f *fixture, input CsvImport, dryRun bool) (ImportResult, error) {
	return f.store.ImportCSV(context.Background(), f.workspace, f.database, f.owner, input, dryRun, "req",
		timestamp.Now())
}

func TestMergeAddsRowsOptionsAndNewProperties(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := msCsvFixture(t, database)
		detail := msDetail(t, f, f.database)
		title := msPropertyNamed(t, detail, "Name")["id"].(string)
		stage := msPropertyNamed(t, detail, "Stage")["id"].(string)
		score := msPropertyNamed(t, detail, "Score")["id"].(string)
		input := func() CsvImport {
			return CsvImport{
				Columns: []ImportColumn{
					{Name: "Title", Target: msInto(title)},
					{Name: "Stage", Target: msInto(stage)},
					{Name: "Score", Target: msInto(score)},
					{Name: "Owner", Target: ImportTarget{NewType: TypePerson}},
					{Name: "Ignored", Target: ImportTarget{Skip: true}},
					{Name: "Due", Target: ImportTarget{NewType: TypeDate}},
				},
				Rows: [][]string{
					{"First", "open", "1.5", "owner@example.com", "x", "2026-11-09"},
					{"Second", "Closed", "many", "OWNER PERSON", "y", "soon"},
					{"Third"},
				},
			}
		}
		dry, err := msImport(f, input(), true)
		if err != nil {
			t.Fatal(err)
		}
		afterDry := msDetail(t, f, f.database)
		if len(msItems(afterDry["rows"])) != 0 {
			t.Fatal("a dry run writes no rows")
		}
		msSame(t, msPropertyNames(afterDry), []string{"Name", "Tags", "Stage", "Score"})

		result, err := msImport(f, input(), false)
		if err != nil {
			t.Fatal(err)
		}
		msSame(t, result, dry)
		msSame(t, result, map[string]any{
			"created_rows": 3, "converted": 9, "cleared": 2, "created_options": 1, "values_truncated": 0,
			"columns": []any{
				map[string]any{"converted": 3, "cleared": 0, "created_options": 0, "values_truncated": 0},
				map[string]any{"converted": 2, "cleared": 0, "created_options": 1, "values_truncated": 0},
				map[string]any{"converted": 1, "cleared": 1, "created_options": 0, "values_truncated": 0},
				map[string]any{"converted": 2, "cleared": 0, "created_options": 0, "values_truncated": 0},
				map[string]any{"converted": 0, "cleared": 0, "created_options": 0, "values_truncated": 0},
				map[string]any{"converted": 1, "cleared": 1, "created_options": 0, "values_truncated": 0},
			},
		})

		detail = msDetail(t, f, f.database)
		msSame(t, msPropertyNames(detail), []string{"Name", "Tags", "Stage", "Score", "Owner", "Due"})
		stageProperty := msPropertyNamed(t, detail, "Stage")
		msSame(t, msOptionNames(stageProperty), []string{"Open", "Closed"})
		open := msItems(stageProperty["config"].(map[string]any)["options"])[0].(map[string]any)["id"]
		owner := msPropertyNamed(t, detail, "Owner")["id"].(string)
		due := msPropertyNamed(t, detail, "Due")["id"].(string)
		rows := msItems(detail["rows"])
		var titles []string
		for _, row := range rows {
			titles = append(titles, row.(map[string]any)["title"].(string))
		}
		msSame(t, titles, []string{"First", "Second", "Third"})
		values := func(index int) map[string]any { return rows[index].(map[string]any)["values"].(map[string]any) }
		msSame(t, values(0)[stage], open)
		msSame(t, values(0)[score], 1.5)
		msSame(t, values(0)[owner], []string{f.owner.String()})
		msSame(t, values(0)[due], map[string]any{"start": "2026-11-09", "end": nil})
		msSame(t, values(1)[owner], []string{f.owner.String()})
		if _, ok := values(1)[score]; ok {
			t.Fatalf("a cleared score: %v", values(1))
		}
		msSame(t, values(2), map[string]any{})
		// Every view shows the new properties.
		columns := encodeJSON(t, msItems(detail["views"])[0].(map[string]any)["config"].(map[string]any)["columns"])
		if !strings.Contains(columns, owner) || !strings.Contains(columns, due) {
			t.Fatalf("columns %s", columns)
		}
	})
}

func TestABadRowOrAMissingTitleWritesNothing(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := msCsvFixture(t, database)
		title := f.title.String()
		_, err := msImport(f, CsvImport{
			Columns: []ImportColumn{{Name: "Name", Target: msInto(title)},
				{Name: "Kind", Target: ImportTarget{NewType: TypeSelect}}},
			Rows: [][]string{{"ok", "a"}, {"too", "many", "cells"}},
		}, false)
		msWantField(t, err, "rows[1]")

		_, err = msImport(f, CsvImport{
			Columns: []ImportColumn{{Name: "Kind", Target: ImportTarget{NewType: TypeSelect}}},
			Rows:    [][]string{{"a"}},
		}, false)
		msWantField(t, err, "columns")

		_, err = msImport(f, CsvImport{
			Columns: []ImportColumn{{Name: "Name", Target: msInto(title)}, {Name: "Again", Target: msInto(title)}},
			Rows:    [][]string{},
		}, false)
		var invalid *InvalidError
		if !errors.As(err, &invalid) {
			t.Fatalf("one column per property: %v", err)
		}

		after := msDetail(t, f, f.database)
		if len(msItems(after["rows"])) != 0 {
			t.Fatal("nothing written")
		}
		msSame(t, msPropertyNames(after), []string{"Name", "Tags", "Stage", "Score"})
	})
}

func TestRowsPastTheCapRollBackTheWholeImport(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := msCsvFixture(t, database)
		input := func(count int) CsvImport {
			rows := make([][]string, count)
			for index := range rows {
				rows[index] = []string{fmt.Sprintf("Row %d", index), "x"}
			}
			return CsvImport{
				Columns: []ImportColumn{{Name: "Name", Target: msInto(f.title.String())},
					{Name: "Extra", Target: ImportTarget{NewType: TypeText}}},
				Rows: rows,
			}
		}
		LowerRowCap(f.database, 20)
		result, err := msImport(f, input(19), false)
		if err != nil {
			t.Fatal(err)
		}
		if result.CreatedRows != 19 {
			t.Fatalf("created %d", result.CreatedRows)
		}
		for _, dryRun := range []bool{true, false} {
			_, err := msImport(f, input(2), dryRun)
			if !errors.Is(err, ErrRowLimit) {
				t.Fatalf("dry run %v: %v", dryRun, err)
			}
		}
		detail := msDetail(t, f, f.database)
		rows := msItems(detail["rows"])
		if len(rows) != 19 {
			t.Fatalf("rows %d", len(rows))
		}
		extras := 0
		for _, name := range msPropertyNames(detail) {
			if name == "Extra" {
				extras++
			}
		}
		if extras != 1 {
			t.Fatalf("properties %v", msPropertyNames(detail))
		}
		if last := rows[len(rows)-1].(map[string]any)["title"]; last != "Row 18" {
			t.Fatalf("last row %v", last)
		}
	})
}

func TestCsvCreatesADatabaseInOneStep(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		f := newFixture(t, database)
		// An unknown property type is a bad request body.
		f.http(t, f.owner).must(400, "POST", "databases/import", `{"title": "Contacts", "title_column": 1, `+
			`"columns": [{"name": "Email", "target": {"new": "email_is_not_a_type"}}], "rows": []}`)

		// The route makes column title_column the new title.
		input := CsvImport{
			Columns: []ImportColumn{
				{Name: "Site", Target: ImportTarget{NewType: TypeURL}},
				{Name: "Name", Target: ImportTarget{NewType: TypeTitle}},
				{Name: "Status", Target: ImportTarget{NewType: TypeStatus}},
				{Name: "Tags", Target: ImportTarget{NewType: TypeMultiSelect}},
			},
			Rows: [][]string{
				{"https://example.com", "Ada", "Done", "math, poetry"},
				{"not a url", "Grace", "Blocked", "navy"},
			},
		}
		pagesBefore := msCount(t, f, "SELECT CAST(COUNT(*) AS BIGINT) FROM pages")
		schema, result, err := f.store.CSVSchema(ctx, f.workspace, f.owner, input)
		if err != nil {
			t.Fatal(err)
		}
		if pages := msCount(t, f, "SELECT CAST(COUNT(*) AS BIGINT) FROM pages"); pages != pagesBefore {
			t.Fatal("the schema alone (a dry run) writes nothing")
		}
		msSame(t, result.CreatedOptions, 4)
		msSame(t, result.Cleared, 1)

		// The page store creates the database page and writes the schema in one transaction, then the rows.
		contacts := id.New()
		now := timestamp.Now()
		msWrite(t, f, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, "INSERT INTO pages (id, workspace_id, parent_id, title, content_json, "+
				"content_text, position, creator_id, updated_by, version, created_at, updated_at, teamspace_id, kind) "+
				"VALUES ($1, $2, NULL, 'Contacts', '[]', '', 1, $3, $4, 0, $5, $6, $7, 'database')",
				contacts, f.workspace, f.owner, f.owner, now, now, f.teamspace); err != nil {
				return err
			}
			return InsertSchemaOf(ctx, tx, f.workspace, contacts, &f.teamspace, f.owner, schema, now)
		})
		if err := InsertSchemaRows(ctx, database, f.workspace, contacts, &f.teamspace, f.owner, schema, now); err != nil {
			t.Fatal(err)
		}
		detail := msDetail(t, f, contacts)
		msSame(t, msPropertyNames(detail), []string{"Name", "Site", "Status", "Tags"})
		msSame(t, msPropertyNamed(t, detail, "Name")["type"], "title")
		// "Done" matches the default status option; "Blocked" is new.
		msSame(t, msOptionNames(msPropertyNamed(t, detail, "Status")),
			[]string{"Not started", "In progress", "Done", "Blocked"})
		msSame(t, msOptionNames(msPropertyNamed(t, detail, "Tags")), []string{"math", "poetry", "navy"})
		rows := msItems(detail["rows"])
		if len(rows) != 2 || rows[0].(map[string]any)["title"] != "Ada" {
			t.Fatalf("rows %v", rows)
		}
		site := msPropertyNamed(t, detail, "Site")["id"].(string)
		msSame(t, rows[0].(map[string]any)["values"].(map[string]any)[site], "https://example.com")
		if _, ok := rows[1].(map[string]any)["values"].(map[string]any)[site]; ok {
			t.Fatalf("not a url is cleared: %v", rows[1])
		}
		views := msItems(detail["views"])
		if len(views) != 1 || len(msItems(views[0].(map[string]any)["config"].(map[string]any)["columns"])) != 4 {
			t.Fatalf("views %v", views)
		}
	})
}

// An import writes RowsPerTransaction rows per transaction (spec 9.13): more than one batch, into an existing
// database and into a new one, gives every row once, in order, with its values.
func TestAnImportLargerThanAWriteBatchWritesEveryRowInOrder(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		f := msCsvFixture(t, database)
		count := 2*RowsPerTransaction + 50
		rows := make([][]string, count)
		for index := range rows {
			rows[index] = []string{fmt.Sprintf("Row %d", index), fmt.Sprint(index)}
		}
		check := func(databaseID id.ID, number string) {
			t.Helper()
			got := msItems(msDetail(t, f, databaseID)["rows"])
			if len(got) != count {
				t.Fatalf("%d rows, want %d", len(got), count)
			}
			for index, row := range got {
				row := row.(map[string]any)
				value, _ := strconv.ParseFloat(fmt.Sprint(row["values"].(map[string]any)[number]), 64)
				if row["title"] != fmt.Sprintf("Row %d", index) || value != float64(index) {
					t.Fatalf("row %d: %v", index, row)
				}
			}
		}

		score := msPropertyNamed(t, msDetail(t, f, f.database), "Score")["id"].(string)
		result, err := msImport(f, CsvImport{Columns: []ImportColumn{{Name: "Name", Target: msInto(f.title.String())},
			{Name: "Score", Target: msInto(score)}}, Rows: rows}, false)
		if err != nil || result.CreatedRows != uint64(count) {
			t.Fatalf("import: %v %v", result.CreatedRows, err)
		}
		check(f.database, score)

		schema, _, err := f.store.CSVSchema(ctx, f.workspace, f.owner, CsvImport{Columns: []ImportColumn{
			{Name: "Name", Target: ImportTarget{NewType: TypeTitle}}, {Name: "N", Target: ImportTarget{NewType: TypeNumber}}},
			Rows: rows})
		if err != nil {
			t.Fatal(err)
		}
		created, now := id.New(), timestamp.Now()
		msWrite(t, f, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, "INSERT INTO pages (id, workspace_id, parent_id, title, content_json, "+
				"content_text, position, creator_id, updated_by, version, created_at, updated_at, teamspace_id, kind) "+
				"VALUES ($1, $2, NULL, 'Imported', '[]', '', 1, $3, $4, 0, $5, $6, $7, 'database')",
				created, f.workspace, f.owner, f.owner, now, now, f.teamspace); err != nil {
				return err
			}
			return InsertSchemaOf(ctx, tx, f.workspace, created, &f.teamspace, f.owner, schema, now)
		})
		if err := InsertSchemaRows(ctx, database, f.workspace, created, &f.teamspace, f.owner, schema, now); err != nil {
			t.Fatal(err)
		}
		check(created, msPropertyNamed(t, msDetail(t, f, created), "N")["id"].(string))
	})
}

// msImportTitles is an import of rows titled "Row 000", "Row 001", … into the title of f's database, as a body.
func msImportTitles(t *testing.T, f *fixture, count int) string {
	rows := make([][]string, count)
	for at := range rows {
		rows[at] = []string{fmt.Sprintf("Row %03d", at)}
	}
	return vqBody(t, map[string]any{"rows": rows,
		"columns": []map[string]any{{"name": "Name", "target": map[string]any{"property_id": f.title.String()}}}})
}

func msLiveRows(t *testing.T, f *fixture) int64 {
	t.Helper()
	var live int64
	if err := f.db.Pool().QueryRow("SELECT CAST(COUNT(*) AS BIGINT) FROM pages WHERE parent_id = $1 "+
		"AND deleted_at IS NULL", f.database).Scan(&live); err != nil {
		t.Fatal(err)
	}
	return live
}

// Each batch of an import checks the row cap: a row created between two batches counts, and the import stops at
// the cap with 409, keeping the batches it committed.
func TestAnImportStopsAtTheCapWhenARowLandsBetweenItsBatches(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		before := msLiveRows(t, f)
		LowerRowCap(f.database, before+RowsPerTransaction+5)
		afterImportBatches.Store(f.database, func() { scAddRow(c, f.database, `{"title": "Between"}`) })
		defer afterImportBatches.Delete(f.database)
		status, body := c.call("POST", "databases/"+f.database.String()+"/import",
			msImportTitles(t, f, RowsPerTransaction+5))
		if status != 409 || body.(map[string]any)["code"] != "database_row_limit" {
			t.Fatalf("import: %d %v", status, body)
		}
		if live := msLiveRows(t, f); live != before+RowsPerTransaction+1 {
			t.Fatalf("%d live rows, want %d", live, before+RowsPerTransaction+1)
		}
	})
}

// An import of more than one batch numbers its rows in their order, each batch in its own transaction: with a row
// created between two batches, the numbers still run 1..n with no gap.
func TestAnImportOfManyBatchesNumbersItsRowsInOrder(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		key := scAddProperty(c, f.database, `{"name": "Key", "type": "unique_id"}`)["id"].(string)
		before := msLiveRows(t, f)
		afterImportBatches.Store(f.database, func() { scAddRow(c, f.database, `{"title": "Between"}`) })
		defer afterImportBatches.Delete(f.database)
		imported := 2*RowsPerTransaction + 50
		c.must(200, "POST", "databases/"+f.database.String()+"/import", msImportTitles(t, f, imported))
		rows, err := database.Pool().Query("SELECT pages.title, CAST(v.value_json AS BIGINT) FROM pages "+
			"JOIN page_property_values v ON v.page_id = pages.id AND v.property_id = $1 "+
			"WHERE pages.parent_id = $2 ORDER BY 2", key, f.database)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var titles []string
		for number := int64(1); rows.Next(); number++ {
			var title string
			var got int64
			if err := rows.Scan(&title, &got); err != nil {
				t.Fatal(err)
			}
			if got != number {
				t.Fatalf("number %d is %d (%s)", number, got, title)
			}
			if strings.HasPrefix(title, "Row ") {
				titles = append(titles, title)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if want := before + int64(imported) + 2; msLiveRows(t, f) != want {
			t.Fatalf("%d live rows, want %d", msLiveRows(t, f), want)
		}
		if len(titles) != imported || !slices.IsSorted(titles) {
			t.Fatalf("imported rows by number: %d, sorted %v", len(titles), slices.IsSorted(titles))
		}
		var config string
		if err := database.Pool().QueryRow("SELECT config_json FROM database_properties WHERE id = $1", key).
			Scan(&config); err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf(`"next":%d`, before+int64(imported)+3); !strings.Contains(config, want) {
			t.Fatalf("config %s, want %s", config, want)
		}
	})
}
