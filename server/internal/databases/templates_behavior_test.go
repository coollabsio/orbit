package databases

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// The template cases, on the store. Helpers shared by the button and form tests live here.

var tbCtx = context.Background()

// tbProp adds a property to database db; config is JSON text ("" for none).
func tbProp(t *testing.T, f *fixture, db id.ID, name string, propertyType PropertyType, config string) id.ID {
	t.Helper()
	property, err := tbPropErr(f, db, name, propertyType, config)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return property.ID
}

func tbPropErr(f *fixture, db id.ID, name string, propertyType PropertyType, config string) (DatabaseProperty,
	error) {
	input := NewProperty{Name: &name, Type: propertyType}
	if config != "" {
		input.Config = []byte(config)
	}
	return f.store.CreateProperty(tbCtx, f.workspace, db, f.owner, input, "req", timestamp.Now())
}

// tbValues is a JSON object of values by property id, as a client sends it.
func tbValues(t *testing.T, text string) []RawValue {
	t.Helper()
	object := decodeJSON(t, text).(map[string]any)
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]RawValue, 0, len(keys))
	for _, key := range keys {
		out = append(out, RawValue{PropertyID: id.MustParse(key), Value: object[key]})
	}
	return out
}

func tbRow(t *testing.T, f *fixture, db id.ID, input NewRow) DatabaseRow {
	t.Helper()
	row, err := f.store.CreateRow(tbCtx, f.workspace, db, f.owner, input, "req", timestamp.Now())
	if err != nil {
		t.Fatalf("%s: %v", input.Title, err)
	}
	return row
}

func tbSetValues(f *fixture, db, row id.ID, values []RawValue) (DatabaseRow, error) {
	return f.store.UpdateValues(tbCtx, f.workspace, db, row, f.owner, values, "req", timestamp.Now())
}

func tbGet(t *testing.T, f *fixture, db id.ID) detailRows {
	t.Helper()
	detail, err := getWithRows(tbCtx, f.store, f.workspace, db, f.owner, nil)
	if err != nil {
		t.Fatal(err)
	}
	return detail
}

// tbCanon is value as JSON with sorted keys, numbers kept as written.
func tbCanon(t *testing.T, value any) string {
	t.Helper()
	text, ok := value.(string)
	if !ok {
		text = encodeJSON(t, value)
	}
	return encodeJSON(t, decodeJSON(t, text))
}

// tbSame fails unless got encodes to the JSON text want.
func tbSame(t *testing.T, what string, got any, want string) {
	t.Helper()
	if g, w := tbCanon(t, encodeJSON(t, got)), tbCanon(t, want); g != w {
		t.Fatalf("%s\n got %s\nwant %s", what, g, w)
	}
}

// tbTree is value as decoded JSON (maps, slices, json.Number), to look into a response.
func tbTree(t *testing.T, value any) any {
	t.Helper()
	return decodeJSON(t, encodeJSON(t, value))
}

func tbCount(t *testing.T, f *fixture, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := f.db.Pool().QueryRowContext(tbCtx, query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// tbSeedRows inserts count live rows straight into db, as a row import does.
func tbSeedRows(t *testing.T, f *fixture, db id.ID, count int) {
	t.Helper()
	now := timestamp.Now()
	for start := 0; start < count; start += 200 {
		var rows []string
		var args []any
		for position := start; position < count && position < start+200; position++ {
			n := len(args)
			rows = append(rows, fmt.Sprintf("($%d, $%d, $%d, $%d, 'Row', $%d, $%d, $%d, $%d, $%d)",
				n+1, n+2, n+3, n+4, n+5, n+6, n+7, n+8, n+9))
			args = append(args, id.New(), f.workspace, db, f.teamspace, int64(position), f.owner, f.owner, now, now)
		}
		f.exec(t, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, title, position, creator_id, "+
			"updated_by, created_at, updated_at) VALUES "+strings.Join(rows, ", "), args...)
	}
}

// tbEditPage sets a page's title, icon and a one-paragraph body, as PATCH /pages/{id} stores them.
func tbEditPage(t *testing.T, f *fixture, page id.ID, title string, icon *string, body string) {
	t.Helper()
	content := `[{"id":"b1","type":"paragraph","props":{"backgroundColor":"default","textColor":"default",` +
		`"textAlignment":"left"},"content":[{"type":"text","text":` + encodeJSON(t, body) +
		`,"styles":{}}],"children":[]}]`
	f.exec(t, "UPDATE pages SET title = $1, icon = $2, content_json = $3, content_text = $4, version = version + 1, "+
		"title_key = $5 WHERE id = $6", title, icon, content, body, TextKey(title), page)
}

// tbPrivate makes a page the owner's private page.
func tbPrivate(t *testing.T, f *fixture, page id.ID) {
	t.Helper()
	f.exec(t, "UPDATE pages SET teamspace_id = NULL, owner_id = $1 WHERE id = $2", f.owner, page)
}

func tbConfig(t *testing.T, text string) *ViewConfig {
	t.Helper()
	var config ViewConfig
	if err := jsonx.Decode([]byte(text), &config); err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return &config
}

func tbView(t *testing.T, f *fixture, db id.ID, name string, viewType ViewType, config string) DatabaseView {
	t.Helper()
	view, err := tbViewErr(t, f, db, name, viewType, config)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return view
}

func tbViewErr(t *testing.T, f *fixture, db id.ID, name string, viewType ViewType, config string) (DatabaseView,
	error) {
	t.Helper()
	input := NewView{Name: name, ViewType: viewType}
	if config != "" {
		input.Config = tbConfig(t, config)
	}
	return f.store.CreateView(tbCtx, f.workspace, db, f.owner, input, "req", timestamp.Now())
}

func tbRowIDs(rows []DatabaseRow) []id.ID {
	out := make([]id.ID, len(rows))
	for i, row := range rows {
		out[i] = row.ID
	}
	return out
}

func tbTemplateIDs(templates []DatabaseTemplate) []id.ID {
	out := make([]id.ID, len(templates))
	for i, template := range templates {
		out[i] = template.ID
	}
	return out
}

func tbWantIDs(t *testing.T, what string, got []id.ID, want ...id.ID) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s %v, want %v", what, got, want)
	}
}

func tbWantField(t *testing.T, err error, field string) {
	t.Helper()
	if got := invalidField(err); got != field {
		t.Fatalf("error %v (field %q), want field %q", err, got, field)
	}
}

func tbWantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error %v, want %v", err, want)
	}
}

func tbTemplate(t *testing.T, f *fixture, db id.ID, input NewTemplate) DatabaseTemplate {
	t.Helper()
	template, err := f.store.CreateTemplate(tbCtx, f.workspace, db, f.owner, input, "req", timestamp.Now())
	if err != nil {
		t.Fatalf("%s: %v", input.Name, err)
	}
	return template
}

// tbWantBody fails unless page's stored body is one paragraph of text.
func tbWantBody(t *testing.T, f *fixture, page id.ID, text string) {
	t.Helper()
	var content string
	if err := f.db.Pool().QueryRowContext(tbCtx, "SELECT content_json FROM pages WHERE id = $1", page).
		Scan(&content); err != nil {
		t.Fatal(err)
	}
	blocks, _ := decodeJSON(t, content).([]any)
	if len(blocks) == 0 || blocks[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] != text {
		t.Fatalf("body %s, want %q", content, text)
	}
}

func tbPtr[T any](value T) *T { return &value }

// tbWithTemplate is database_with_template: the fixture's database with a Notes text property, a row "Kept row"
// and a template "Weekly" titled "Hidden zebra template" whose body, title and Notes value hold "zebra".
func tbWithTemplate(t *testing.T, f *fixture) (notes, row, template id.ID) {
	t.Helper()
	notes = tbProp(t, f, f.database, "Notes", TypeText, "")
	row = tbRow(t, f, f.database, NewRow{Title: "Kept row"}).ID
	template = tbTemplate(t, f, f.database, NewTemplate{Name: "Weekly"}).ID
	tbEditPage(t, f, template, "Hidden zebra template", nil, "zebra body")
	if _, err := tbSetValues(f, f.database, template, tbValues(t, `{"`+notes.String()+`": "zebra notes"}`)); err != nil {
		t.Fatal(err)
	}
	return notes, row, template
}

// tbSetDefault sets the first view's default template (nil: none) and returns the saved view.
func tbSetDefault(t *testing.T, f *fixture, db id.ID, template *id.ID) DatabaseView {
	t.Helper()
	view := tbGet(t, f, db).Views[0]
	config := view.Config
	config.DefaultTemplateID = template
	saved, err := f.store.UpdateView(tbCtx, f.workspace, db, view.ID, f.owner, ViewChanges{Config: &config}, "req",
		timestamp.Now())
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

func TestATemplateIsNeverARow(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		_, row, template := tbWithTemplate(t, f)

		detail := tbGet(t, f, f.database)
		tbWantIDs(t, "rows", tbRowIDs(detail.Rows), row)
		if detail.Database.RowCount != 1 {
			t.Fatalf("row_count %d", detail.Database.RowCount)
		}
		tbWantIDs(t, "templates", tbTemplateIDs(detail.Templates), template)
		got := detail.Templates[0]
		if got.Name != "Weekly" || got.Title != "Hidden zebra template" || !got.HasContent {
			t.Fatalf("template %+v", got)
		}

		// The page routes ask IsTemplate to keep a template out of favorites, moves and the like.
		tx, err := database.Transaction(tbCtx)
		if err != nil {
			t.Fatal(err)
		}
		isTemplate, err := IsTemplate(tbCtx, tx, template)
		if err != nil || !isTemplate {
			t.Fatalf("IsTemplate(template) %v %v", isTemplate, err)
		}
		isTemplate, err = IsTemplate(tbCtx, tx, row)
		if err != nil || isTemplate {
			t.Fatalf("IsTemplate(row) %v %v", isTemplate, err)
		}
		tx.Rollback()

		// Row writes do not reach it: trash skips it, a move cannot go after it, and a row move does not know it.
		if err := f.store.TrashRows(tbCtx, f.workspace, f.database, f.owner, []id.ID{template}, "req",
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		tbWantIDs(t, "templates after trash", tbTemplateIDs(tbGet(t, f, f.database).Templates), template)
		_, err = f.store.MoveRow(tbCtx, f.workspace, f.database, row, f.owner, &template, nil, "req", timestamp.Now())
		tbWantField(t, err, "after_row_id")
		_, err = f.store.MoveRow(tbCtx, f.workspace, f.database, template, f.owner, nil, nil, "req", timestamp.Now())
		tbWantErr(t, err, ErrNotFound)
	})
}

func TestTemplatesDoNotCountTowardTheRowCap(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		tbTemplate(t, f, f.database, NewTemplate{Name: "A"})
		LowerRowCap(f.database, 20)
		tbSeedRows(t, f, f.database, 19)
		tbRow(t, f, f.database, NewRow{Title: "Last"})
		_, err := f.store.CreateRow(tbCtx, f.workspace, f.database, f.owner, NewRow{}, "req", timestamp.Now())
		tbWantErr(t, err, ErrRowLimit)
		if got := f.http(t, f.owner).must(409, "POST", "databases/"+f.database.String()+"/rows", "{}"); got.(map[string]any)["code"] != "database_row_limit" {
			t.Fatalf("body %v", got)
		}
		// A template is not a row: one more can still be made.
		tbTemplate(t, f, f.database, NewTemplate{Name: "B"})
	})
}

func TestARowFromATemplateCopiesTitleIconValuesAndBody(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		db := f.database
		notes := tbProp(t, f, db, "Notes", TypeText, "").String()
		owner := tbProp(t, f, db, "Owner", TypePerson, "").String()
		due := tbProp(t, f, db, "Due", TypeDate, "").String()
		score := tbProp(t, f, db, "Score", TypeNumber, "").String()
		template := tbTemplate(t, f, db, NewTemplate{Name: "Bug"}).ID
		tbEditPage(t, f, template, "Bug report", tbPtr("🐞"), "Steps to reproduce")
		saved, err := tbSetValues(f, db, template, tbValues(t, `{"`+notes+`": "Fill me in", "`+owner+`": ["me"], "`+
			due+`": {"start": "today"}, "`+score+`": 3}`))
		if err != nil {
			t.Fatal(err)
		}
		// The template reads its placeholders as they were sent; the stored values hold none.
		tbSame(t, "owner", saved.Values[owner], `["me"]`)
		tbSame(t, "due", saved.Values[due], `{"start": "today", "end": null}`)
		if stored := tbCount(t, f, "SELECT CAST(COUNT(*) AS BIGINT) FROM page_property_values WHERE page_id = $1",
			template); stored != 2 {
			t.Fatalf("stored values %d, want 2 (Notes and Score)", stored)
		}

		row, err := f.store.CreateRowFromTemplate(tbCtx, f.workspace, db, f.owner,
			NewRow{Values: tbValues(t, `{"`+score+`": 5}`)}, template, tbPtr("2026-11-10"), "req", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		// has_content (content_text) of a copied body is written by the pages hook hooks.CopyTemplateIntoRow, which
		// this package's tests do not install; the body itself is checked below.
		if row.Title != "Bug report" || row.Icon == nil || *row.Icon != "🐞" {
			t.Fatalf("row %+v", row)
		}
		tbSame(t, "values", row.Values, `{"`+notes+`": "Fill me in", "`+owner+`": ["`+f.owner.String()+`"], "`+
			due+`": {"start": "2026-11-10", "end": null}, "`+score+`": 5.0}`)
		tbWantBody(t, f, row.ID, "Steps to reproduce")

		// The request's title wins; without today the date is the UTC day.
		titled, err := f.store.CreateRowFromTemplate(tbCtx, f.workspace, db, f.owner,
			NewRow{Title: "Crash on start"}, template, nil, "req", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		if titled.Title != "Crash on start" {
			t.Fatalf("title %q", titled.Title)
		}
		if start := titled.Values[due].(map[string]any)["start"].(string); len(start) != len("2026-11-10") {
			t.Fatalf("start %q", start)
		}

		// Rows refuse the placeholders; an unknown template or a bad day is a validation error.
		_, err = tbSetValues(f, db, row.ID, tbValues(t, `{"`+owner+`": ["me"]}`))
		tbWantField(t, err, "values."+owner)
		for _, c := range []struct {
			template id.ID
			today    *string
			field    string
		}{{id.New(), nil, "template_id"}, {row.ID, nil, "template_id"}, {template, tbPtr("11/10/2026"), "today"}} {
			_, err := f.store.CreateRowFromTemplate(tbCtx, f.workspace, db, f.owner, NewRow{}, c.template, c.today,
				"req", timestamp.Now())
			tbWantField(t, err, c.field)
		}

		// Clearing a placeholder: a written date replaces "today", a person list without "me" drops it.
		saved, err = tbSetValues(f, db, template, tbValues(t, `{"`+due+`": {"start": "2026-12-01"}, "`+owner+`": []}`))
		if err != nil {
			t.Fatal(err)
		}
		tbSame(t, "due", saved.Values[due], `{"start": "2026-12-01", "end": null}`)
		if value, ok := saved.Values[owner]; ok {
			t.Fatalf("owner %v, want none", value)
		}
	})
}

func TestATemplateFromARowCopiesIt(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		notes := tbProp(t, f, f.database, "Notes", TypeText, "").String()
		row := tbRow(t, f, f.database, NewRow{Title: "Example", Icon: tbPtr("⭐"),
			Values: tbValues(t, `{"`+notes+`": "Copied"}`)})
		tbEditPage(t, f, row.ID, "Example", tbPtr("⭐"), "Body text")
		template := tbTemplate(t, f, f.database, NewTemplate{Name: "From row", From: &row.ID})
		// has_content needs the pages hook hooks.CopyPageBody (content_text); the body itself is checked instead.
		if template.Name != "From row" || template.Title != "Example" || template.Icon == nil ||
			*template.Icon != "⭐" {
			t.Fatalf("template %+v", template)
		}
		tbWantBody(t, f, template.ID, "Body text")
		tbSame(t, "values", template.Values, `{"`+notes+`": "Copied"}`)
		if count := tbGet(t, f, f.database).Database.RowCount; count != 1 {
			t.Fatalf("row_count %d", count)
		}
	})
}

func TestTemplatesRenameReorderAndStopAtTwenty(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		var made []id.ID
		for index := range 20 {
			made = append(made, tbTemplate(t, f, f.database, NewTemplate{Name: fmt.Sprintf("T%d", index)}).ID)
		}
		_, err := f.store.CreateTemplate(tbCtx, f.workspace, f.database, f.owner, NewTemplate{Name: "One too many"},
			"req", timestamp.Now())
		tbWantErr(t, err, ErrTemplateLimit)

		moved, err := f.store.UpdateTemplate(tbCtx, f.workspace, f.database, made[19], f.owner,
			TemplateChanges{Name: tbPtr("First"), Position: tbPtr(int64(0))}, "req", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		if moved.Name != "First" || moved.Position != 0 {
			t.Fatalf("moved %+v", moved)
		}
		order := tbTemplateIDs(tbGet(t, f, f.database).Templates)
		if order[0] != made[19] || order[1] != made[0] {
			t.Fatalf("order %v", order)
		}
		_, err = f.store.UpdateTemplate(tbCtx, f.workspace, f.database, id.New(), f.owner,
			TemplateChanges{Name: tbPtr("Nope")}, "req", timestamp.Now())
		tbWantErr(t, err, ErrTemplateNotFound)
	})
}

func TestDeletingATemplateClearsTheViewsThatUseIt(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		_, _, template := tbWithTemplate(t, f)
		view := tbSetDefault(t, f, f.database, &template)
		if view.Config.DefaultTemplateID == nil || *view.Config.DefaultTemplateID != template {
			t.Fatalf("default %v", view.Config.DefaultTemplateID)
		}
		// An id that is not a template of this database is dropped on save.
		if view := tbSetDefault(t, f, f.database, tbPtr(id.New())); view.Config.DefaultTemplateID != nil {
			t.Fatalf("default %v, want none", view.Config.DefaultTemplateID)
		}
		tbSetDefault(t, f, f.database, &template)

		if err := f.store.DeleteTemplate(tbCtx, f.workspace, f.database, template, f.owner, "req",
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		detail := tbGet(t, f, f.database)
		if _, ok := tbTree(t, detail).(map[string]any)["templates"]; ok {
			t.Fatal("no templates: the field is left out")
		}
		if detail.Views[0].Config.DefaultTemplateID != nil {
			t.Fatalf("default %v", detail.Views[0].Config.DefaultTemplateID)
		}
		var stored string
		if err := database.Pool().QueryRowContext(tbCtx, "SELECT config_json FROM database_views WHERE id = $1",
			detail.Views[0].ID).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(stored, "default_template_id") {
			t.Fatal(stored)
		}
		// The page is gone for good, not in the trash.
		if count := tbCount(t, f, "SELECT CAST(COUNT(*) AS BIGINT) FROM pages WHERE id = $1", template); count != 0 {
			t.Fatalf("template page rows %d", count)
		}
	})
}

// tbCopyPage inserts a copy of page original under parent (nil: the original's parent), as the page duplicate
// does before it copies the database data.
func tbCopyPage(t *testing.T, f *fixture, original, copy id.ID, parent *id.ID) {
	t.Helper()
	var parentText *string
	if parent != nil {
		parentText = tbPtr(parent.String())
	}
	f.exec(t, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, owner_id, title, icon, content_json, "+
		"content_text, position, creator_id, updated_by, version, created_at, updated_at, full_width, kind) "+
		"SELECT $1, workspace_id, COALESCE(CAST($2 AS TEXT), parent_id), teamspace_id, owner_id, title, icon, "+
		"content_json, content_text, position, creator_id, updated_by, 0, created_at, updated_at, full_width, kind "+
		"FROM pages WHERE id = $3", copy, parentText, original)
}

// tbDuplicate copies the database data of pages (original → copy) as the page duplicate does.
func tbDuplicate(t *testing.T, f *fixture, databases []id.ID, pages map[id.ID]id.ID) {
	t.Helper()
	tx, err := f.db.ImmediateTransaction(tbCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := CopyDatabaseData(tbCtx, tx, f.workspace, databases, pages, nil, FileCopies{}, f.owner,
		timestamp.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// The page half (copying the pages themselves) lives in the pages package; this runs the database half that
// pages.duplicate calls, CopyDatabaseData, on page copies made the same way.
func TestDuplicatingADatabaseCopiesItsTemplatesAsTemplates(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		notes, row, template := tbWithTemplate(t, f)
		owner := tbProp(t, f, f.database, "Owner", TypePerson, "")
		if _, err := tbSetValues(f, f.database, template, tbValues(t, `{"`+owner.String()+`": ["me"]}`)); err != nil {
			t.Fatal(err)
		}
		tbSetDefault(t, f, f.database, &template)

		dbCopy, rowCopy, templateCopy := id.New(), id.New(), id.New()
		tbCopyPage(t, f, f.database, dbCopy, nil)
		tbCopyPage(t, f, row, rowCopy, &dbCopy)
		tbCopyPage(t, f, template, templateCopy, &dbCopy)
		tbDuplicate(t, f, []id.ID{f.database}, map[id.ID]id.ID{f.database: dbCopy, row: rowCopy,
			template: templateCopy})

		detail := tbGet(t, f, dbCopy)
		tbWantIDs(t, "rows", tbRowIDs(detail.Rows), rowCopy)
		if detail.Database.RowCount != 1 {
			t.Fatalf("row_count %d", detail.Database.RowCount)
		}
		tbWantIDs(t, "templates", tbTemplateIDs(detail.Templates), templateCopy)
		copied := detail.Templates[0]
		if copied.Name != "Weekly" || copied.Title != "Hidden zebra template" {
			t.Fatalf("template %+v", copied)
		}
		var notesCopy, ownerCopy id.ID
		for _, property := range detail.Properties {
			switch property.Name {
			case "Notes":
				notesCopy = property.ID
			case "Owner":
				ownerCopy = property.ID
			}
		}
		if notesCopy == notes || ownerCopy == owner {
			t.Fatal("the copy keeps the original property ids")
		}
		tbSame(t, "values", copied.Values, `{"`+notesCopy.String()+`": "zebra notes", "`+ownerCopy.String()+
			`": ["me"]}`)
		if got := detail.Views[0].Config.DefaultTemplateID; got == nil || *got != templateCopy {
			t.Fatalf("default %v, want %s", got, templateCopy)
		}

		// A template duplicated on its own becomes a row with its stored values.
		alone := id.New()
		tbCopyPage(t, f, template, alone, nil)
		tbDuplicate(t, f, nil, map[id.ID]id.ID{template: alone})
		detail = tbGet(t, f, f.database)
		if !slices.Contains(tbRowIDs(detail.Rows), alone) {
			t.Fatalf("rows %v miss %s", tbRowIDs(detail.Rows), alone)
		}
		if len(detail.Templates) != 1 {
			t.Fatalf("templates %v", tbTemplateIDs(detail.Templates))
		}
		for _, r := range detail.Rows {
			if r.ID == alone {
				tbSame(t, "alone values", r.Values, `{"`+notes.String()+`": "zebra notes"}`)
			}
		}
	})
}
