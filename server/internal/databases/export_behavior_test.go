package databases

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// The export test, on the store: the CSV, the markdown table and a row's property list a
// page export writes, against the golden files. The file names, front matter and headings around them are the
// page export's (package pageexport) and are not checked here.

const rlGoldens = "../../testdata/fixtures/export/"

// rlGolden is a golden file of the export tests.
func rlGolden(t *testing.T, name string) string {
	t.Helper()
	text, err := os.ReadFile(rlGoldens + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// rlNormalize normalizes text: lines joined with \n (a \r before \n dropped), a final \n, and
// the volatile strings replaced by stable names.
func rlNormalize(text string, replacements [][2]string) string {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	text = strings.Join(lines, "\n") + "\n"
	for _, pair := range replacements {
		text = strings.ReplaceAll(text, pair[0], pair[1])
	}
	return text
}

// rlSection is the lines of golden from the first one starting with prefix to the end.
func rlSection(t *testing.T, golden, prefix string) string {
	t.Helper()
	i := strings.Index(golden, prefix)
	if i < 0 {
		t.Fatalf("no %q in %s", prefix, golden)
	}
	return golden[i:]
}

func TestDatabasesExportAsMarkdownTablesCsvAndRowPropertyLists(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		tasks, _, tags, view := f.databasePage(t, "Tasks | 2026")
		property := func(name string, kind PropertyType, config string) map[string]any {
			return f.rlAddProperty(t, f.owner, tasks, name, kind, config)
		}
		notes := property("Notes", TypeText, "")
		score := property("Score", TypeNumber, `{"format":"percent"}`)
		kind := property("Kind", TypeSelect, `{"options":[{"name":"Bug"},{"name":"=Feature"}]}`)
		status := property("Status", TypeStatus, "")
		due := property("Due", TypeDate, "")
		owner := property("Owner", TypePerson, "")
		done := property("Done", TypeCheckbox, "")
		link := property("Link", TypeURL, "")
		property("Created", TypeCreatedTime, "")
		property("Created by", TypeCreatedBy, "")

		// The first view hides "Notes", so the table leaves it out; the CSV has every property.
		detail, err := f.store.Get(ctx, f.workspace, tasks, f.owner, nil)
		if err != nil {
			t.Fatal(err)
		}
		config := detail.Views[0].Config
		for i := range config.Columns {
			if config.Columns[i].PropertyID == rlID(t, notes) {
				config.Columns[i].Hidden = true
			}
		}
		if _, err := f.store.UpdateView(ctx, f.workspace, tasks, view, f.owner, ViewChanges{Config: &config}, "req",
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}

		option := func(property map[string]any, index int) string {
			return property["config"].(map[string]any)["options"].([]any)[index].(map[string]any)["id"].(string)
		}
		key := func(property map[string]any) string { return property["id"].(string) }
		values := encodeJSON(t, map[string]any{
			key(notes):  "=HYPERLINK(\"x\")\nsecond line",
			key(score):  -0.125,
			key(kind):   option(kind, 1),
			key(status): option(status, 2),
			key(due):    map[string]any{"start": "2026-11-09", "end": "2026-11-12"},
			key(done):   true,
			key(link):   "https://example.com/a?b=c,d",
		})
		first := f.rlRow(t, f.owner, tasks, "Fix | login", values)
		if err := f.rlSet(t, f.owner, tasks, first, `{"`+key(owner)+`":["`+f.owner.String()+`"]}`); err != nil {
			t.Fatal(err)
		}
		second := f.rlRow(t, f.owner, tasks, "", `{"`+tags.String()+`":[]}`)

		read := f.rlGet(t, f.owner, tasks)
		replacements := [][2]string{{tasks.String(), "<database>"}}
		for index, row := range read["rows"].([]any) {
			row := row.(map[string]any)
			replacements = append(replacements, [2]string{row["id"].(string), "<row-" + string(rune('0'+index)) + ">"})
			for _, field := range []string{"created_at", "updated_at"} {
				replacements = append(replacements, [2]string{row[field].(string), "<time>"})
			}
		}
		if rlRowOf(t, read, second)["title"] != "" {
			t.Fatal("the second row has no title")
		}

		exported, err := ExportData(ctx, database, map[id.ID]map[id.ID]bool{tasks: {}},
			UTCScope(f.workspace, f.owner))
		if err != nil {
			t.Fatal(err)
		}
		data := exported[tasks]
		if data == nil {
			t.Fatal("the database is not exported")
		}
		members := map[id.ID]string{f.owner: "Owner"}

		csv := data.CSV(members)
		if !strings.HasPrefix(csv, "\uFEFF") || !strings.Contains(csv, "\r\n") {
			t.Fatalf("CSV without a BOM or CRLF: %q", csv)
		}
		if got, want := rlNormalize(csv, replacements), rlGolden(t, "database.csv"); got != want {
			t.Fatalf("database.csv\n got %q\nwant %q", got, want)
		}

		// The database page's table links each row to its file next to the page.
		files := map[id.ID]string{first: "Tasks - 2026/Fix - login.md", second: "Tasks - 2026/Untitled.md"}
		table, ok := data.Table(nil, members, func(row id.ID) string { return files[row] })
		if !ok {
			t.Fatal("no table")
		}
		want := rlSection(t, rlGolden(t, "database_page.md"), "| Name")
		if got := rlNormalize(table, replacements); got != want {
			t.Fatalf("database_page.md table\n got %q\nwant %q", got, want)
		}

		list, ok := data.PropertyList(first, members)
		if !ok {
			t.Fatal("no property list")
		}
		want = rlSection(t, rlGolden(t, "database_row.md"), "- **")
		if got := rlNormalize(list, replacements); got != want {
			t.Fatalf("database_row.md list\n got %q\nwant %q", got, want)
		}

		// A database block in another page links the rows to their pages in the app.
		block, ok := data.Table(nil, members, func(row id.ID) string {
			return (&url.URL{Scheme: "https", Host: "orbit.example", Path: "/docs/" + row.String()}).String()
		})
		if !ok {
			t.Fatal("no block table")
		}
		want = rlSection(t, rlGolden(t, "database_block.md"), "| Name")
		if got := rlNormalize(block, replacements); got != want {
			t.Fatalf("database_block.md table\n got %q\nwant %q", got, want)
		}
	})
}
