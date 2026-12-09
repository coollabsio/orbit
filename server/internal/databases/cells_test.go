package databases

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func TestTextKeysOrderAsCompareText(t *testing.T) {
	sign := func(order int) int { return max(-1, min(1, order)) }
	check := func(a, b string) {
		t.Helper()
		if got, want := sign(strings.Compare(TextKey(a), TextKey(b))), compareText(sortText(a), sortText(b)); got != want {
			t.Fatalf("%q vs %q: keys %q and %q compare %d, compareText %d", a, b, TextKey(a), TextKey(b), got, want)
		}
	}
	pairs := [][2]string{
		{"Item 2", "Item 10"}, {"a", "B"}, {"B", "c"}, {"x01", "x1"}, {"x1", "x01b"}, {"item", "Item 1"},
		{"a 9", "a b"}, {"a!", "a0"}, {"007", "7"}, {"v1.10", "v1.9"}, {"0", "00"}, {"Zeta", "alpha"}, {"ab", "abc"},
		{"1a", "a"}, {"2026-11-09", "2026-11-10"}, {"Ünïcode", "unicode"}, {"a:", "a9"}, {"a/", "a0"},
		// Digit runs longer than 20 digits still compare by value.
		{"n 123456789012345678901234", "n 99999999999999999999"},
		{"n " + strings.Repeat("9", 62), "n 1" + strings.Repeat("0", 61)},
		// Texts compare by their first 64 characters only, as the memory engine.
		{strings.Repeat("b", 64) + "2", strings.Repeat("b", 64) + "1"},
		{strings.Repeat("b", 63) + "12", strings.Repeat("b", 63) + "13"},
	}
	for _, pair := range pairs {
		check(pair[0], pair[1])
		check(pair[1], pair[0])
	}
	alphabet := []rune("aAbZz09 1-_.:/!éÉßİ😀")
	random := rand.New(rand.NewPCG(1, 2))
	text := func() string {
		runes := make([]rune, random.IntN(80))
		for i := range runes {
			runes[i] = alphabet[random.IntN(len(alphabet))]
		}
		return string(runes)
	}
	for range 20_000 {
		a := text()
		b := a[:random.IntN(len(a)+1)]
		if random.IntN(2) == 0 {
			b = text()
		}
		b += text()
		check(a, b)
	}
}

func TestTextKeysAreLowerPaddedAndCut(t *testing.T) {
	pad := func(digits string) string { return strings.Repeat("0", textKeyDigits-len(digits)) + digits }
	for text, want := range map[string]string{
		"A\x00b":                      "a\uFFFDb",
		"Item 2":                      "item " + pad("2"),
		"x007y":                       "x" + pad("7") + "y",
		"0":                           pad(""),
		strings.Repeat("A", 300):      strings.Repeat("a", 64),
		strings.Repeat("12a", 30):     strings.Repeat(pad("12")+"a", 21) + pad("1"),
		strings.Repeat("7", 100):      strings.Repeat("7", 64),
		"Ünïcode 10":                  "ünïcode " + pad("10"),
		"https://Orbit.test/v10":      "https://orbit.test/v" + pad("10"),
		"n 1234567890123456789012345": "n " + pad("1234567890123456789012345"),
	} {
		if got := TextKey(text); got != want {
			t.Errorf("TextKey(%q) = %q, want %q", text, got, want)
		}
	}
	// The longest key: 32 one-digit runs, each padded, between 4-byte characters.
	if got := len(TextKey(strings.Repeat("1😀", 32))); got != 32*(textKeyDigits+4) {
		t.Fatalf("longest key %d bytes", got)
	}
}

func TestKeysOfValues(t *testing.T) {
	day := func(text string) DatePoint { return DatePoint{Text: text} }
	moment := func(text string) DatePoint { return DatePoint{Moment: true, Text: text} }
	person, file := id.New(), id.New()
	end := day("2026-11-10")
	for _, c := range []struct {
		value CellValue
		want  string
	}{
		{CellValue{Kind: CellNumber, Number: 2.5}, "[2.5 <nil> <nil> <nil> <nil> 1] []"},
		{CellValue{Kind: CellNumber, Number: -3}, "[-3 <nil> <nil> <nil> <nil> 1] []"},
		{CellValue{Kind: CellUniqueID, UniqueID: 7}, "[7 <nil> <nil> <nil> <nil> 1] []"},
		{CellValue{Kind: CellChecked}, "[1 <nil> <nil> <nil> <nil> 1] []"},
		{CellValue{Kind: CellText, Text: "Item 2"}, "[<nil> item " + strings.Repeat("0", 63) + "2 <nil> <nil> <nil> 1] []"},
		{CellValue{Kind: CellChoice, Text: "Opt"}, "[<nil> Opt <nil> <nil> <nil> 1] []"},
		{CellValue{Kind: CellDate, Date: DateValue{Start: day("2026-11-09"), End: &end}},
			"[<nil> <nil> 1794182400000 1794268800000 1 1] []"},
		{CellValue{Kind: CellDate, Date: DateValue{Start: moment("2026-11-09T14:00:00Z")}},
			"[<nil> <nil> 1794232800000 <nil> 0 1] []"},
		{CellValue{Kind: CellDate, Date: DateValue{Start: moment("2026-11-09T14:00:00.250Z")}},
			"[<nil> <nil> 1794232800250 <nil> 0 1] []"},
		{CellValue{Kind: CellChoices, Choices: []string{"b", "a"}}, "[<nil> <nil> <nil> <nil> <nil> 1] [b a]"},
		{CellValue{Kind: CellPeople, People: []id.ID{person}}, "[<nil> <nil> <nil> <nil> <nil> 1] [" + person.String() + "]"},
		{CellValue{Kind: CellFiles, Files: []FileRef{{FileID: file, Name: "a.png"}}},
			"[<nil> <nil> <nil> <nil> <nil> 1] [" + file.String() + "]"},
		{CellValue{Kind: CellPages, Pages: []id.ID{person}}, "[<nil> <nil> <nil> <nil> <nil> 1] []"},
	} {
		keys := keysOf(c.value)
		if got := fmt.Sprint(keys.args(), keys.items); got != c.want {
			t.Errorf("%+v: %s, want %s", c.value, got, c.want)
		}
	}
}

// ckMismatches is the value rows and pages of workspace whose stored keys, items or title key differ from those
// of their value (under the property's kind) and title. Unless strict, value rows without keys pass (written by a
// test's SQL, or waiting for docs.cell_keys); pages without a title key always pass.
func ckMismatches(t *testing.T, database *db.Database, workspace id.ID, strict bool) []string {
	t.Helper()
	ctx := context.Background()
	items := map[[2]string][]string{}
	if err := each(ctx, database.Pool(), "SELECT i.page_id, i.property_id, i.item FROM page_property_items i "+
		"JOIN page_property_values v ON v.page_id = i.page_id AND v.property_id = i.property_id "+
		"WHERE v.workspace_id = $1 ORDER BY i.position", []any{workspace}, func(rows *sql.Rows) error {
		var page, property, item string
		if err := rows.Scan(&page, &property, &item); err != nil {
			return err
		}
		items[[2]string{page, property}] = append(items[[2]string{page, property}], item)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var mismatches []string
	if err := each(ctx, database.Pool(), "SELECT v.page_id, v.property_id, v.value_json, v.num_key, v.text_key, "+
		"v.date_key, v.date_end_key, v.date_day, v.keys_version, p.name, p.type, p.config_json, p.position "+
		"FROM page_property_values v JOIN database_properties p ON p.id = v.property_id WHERE v.workspace_id = $1",
		[]any{workspace}, func(rows *sql.Rows) error {
			var page, property, valueJSON, name, propertyType, config string
			var num sql.NullFloat64
			var text sql.NullString
			var date, dateEnd, dateDay, version sql.NullInt64
			var position int64
			if err := rows.Scan(&page, &property, &valueJSON, &num, &text, &date, &dateEnd, &dateDay, &version, &name,
				&propertyType, &config, &position); err != nil {
				return err
			}
			if !version.Valid && !strict {
				return nil
			}
			kind, err := PropertyFromStored(property, name, propertyType, config, position)
			if err != nil {
				return err
			}
			keys, _ := storedKeys(kind.Kind, valueJSON)
			value := func(valid bool, v any) any {
				if valid {
					return v
				}
				return nil
			}
			stored := []any{value(num.Valid, num.Float64), value(text.Valid, text.String), value(date.Valid, date.Int64),
				value(dateEnd.Valid, dateEnd.Int64), value(dateDay.Valid, dateDay.Int64), value(version.Valid, version.Int64)}
			got := fmt.Sprint(stored, items[[2]string{page, property}])
			if want := fmt.Sprint(keys.args(), keys.items); got != want {
				mismatches = append(mismatches, fmt.Sprintf("%s/%s %s: stored %s, want %s", page, property, valueJSON,
					got, want))
			}
			return nil
		}); err != nil {
		t.Fatal(err)
	}
	if err := each(ctx, database.Pool(), "SELECT id, title, title_key FROM pages WHERE workspace_id = $1 AND "+
		"title_key IS NOT NULL", []any{workspace}, func(rows *sql.Rows) error {
		var page, title, key string
		if err := rows.Scan(&page, &title, &key); err != nil {
			return err
		}
		if key != TextKey(title) {
			mismatches = append(mismatches, fmt.Sprintf("page %s %q: title key %q", page, title, key))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return mismatches
}

func ckExpectCurrent(t *testing.T, f *fixture, label string) {
	t.Helper()
	if mismatches := ckMismatches(t, f.db, f.workspace, true); len(mismatches) > 0 {
		t.Fatalf("after %s:\n%s", label, strings.Join(mismatches, "\n"))
	}
}

// ckKeys is num_key, text_key, date_key, date_end_key, date_day, keys_version and the items of one value row.
func ckKeys(t *testing.T, f *fixture, row, property string) string {
	t.Helper()
	var num sql.NullFloat64
	var text sql.NullString
	var date, dateEnd, dateDay, version sql.NullInt64
	if err := f.db.Pool().QueryRowContext(context.Background(), "SELECT num_key, text_key, date_key, date_end_key, "+
		"date_day, keys_version FROM page_property_values WHERE page_id = $1 AND property_id = $2", row, property).
		Scan(&num, &text, &date, &dateEnd, &dateDay, &version); err != nil {
		t.Fatal(err)
	}
	out := fmt.Sprintf("%v %v %v %v %v %v", num.Float64, text.String, date.Int64, dateEnd.Int64, dateDay.Int64,
		version.Int64)
	items := ckItems(t, f, row, property)
	if len(items) > 0 {
		out += " " + strings.Join(items, ",")
	}
	return out
}

func ckItems(t *testing.T, f *fixture, row, property string) []string {
	t.Helper()
	var items []string
	if err := each(context.Background(), f.db.Pool(), "SELECT item FROM page_property_items WHERE page_id = $1 "+
		"AND property_id = $2 ORDER BY position", []any{row, property}, func(rows *sql.Rows) error {
		var item string
		if err := rows.Scan(&item); err != nil {
			return err
		}
		items = append(items, item)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return items
}

type ckColumns struct {
	text, score, stage, tags, due, owner, done, site string
	stageAI, rust, ai                                string
}

func ckSchema(c *client, database id.ID) ckColumns {
	options := `{"options": [{"name": "Rust"}, {"name": "AI"}]}`
	add := func(name, kind, config string) scObject {
		body := `{"name": "` + name + `", "type": "` + kind + `"`
		if config != "" {
			body += `, "config": ` + config
		}
		return scAddProperty(c, database, body+"}")
	}
	stage, tags := add("Stage", "select", options), add("Labels", "multi_select", options)
	return ckColumns{
		text: add("Notes", "text", "")["id"].(string), score: add("Score", "number", "")["id"].(string),
		stage: stage["id"].(string), tags: tags["id"].(string), due: add("Due", "date", "")["id"].(string),
		owner: add("Owner", "person", "")["id"].(string), done: add("Done", "checkbox", "")["id"].(string),
		site: add("Site", "url", "")["id"].(string), stageAI: scOption(stage, "AI"), rust: scOption(tags, "Rust"),
		ai: scOption(tags, "AI"),
	}
}

func TestEveryWritePathStoresTheKeysOfItsValue(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		k := ckSchema(c, f.database)
		pad := func(digits string) string { return strings.Repeat("0", textKeyDigits-len(digits)) + digits }
		owner := f.owner.String()
		row := scAddRow(c, f.database, vqBody(t, map[string]any{"title": "A", "values": map[string]any{
			k.text: "Item 2", k.score: 7.5, k.stage: k.stageAI, k.tags: []string{k.ai, k.rust},
			k.due: map[string]any{"start": "2026-11-09", "end": "2026-11-10"}, k.owner: []string{owner},
			k.done: true, k.site: "https://Orbit.test/v10",
		}}))["id"].(string)
		ckExpectCurrent(t, f, "row create")
		for property, want := range map[string]string{
			k.text:  "0 item " + pad("2") + " 0 0 0 1",
			k.score: "7.5  0 0 0 1",
			k.stage: "0 " + k.stageAI + " 0 0 0 1",
			k.tags:  "0  0 0 0 1 " + k.ai + "," + k.rust,
			k.due:   "0  1794182400000 1794268800000 1 1",
			k.owner: "0  0 0 0 1 " + owner,
			k.done:  "1  0 0 0 1",
			k.site:  "0 https://orbit.test/v" + pad("10") + " 0 0 0 1",
		} {
			if got := ckKeys(t, f, row, property); got != want {
				t.Errorf("keys of %s: %q, want %q", property, got, want)
			}
		}

		long := strings.Repeat("Ab", 40)
		if status, body := scSetValues(c, f.database, row, vqBody(t, map[string]any{k.tags: []string{k.rust},
			k.due: map[string]any{"start": "2026-11-09T14:00:00Z"}, k.score: 3, k.text: long})); status != 200 {
			t.Fatalf("set values: %d %v", status, body)
		}
		ckExpectCurrent(t, f, "row values")
		if got := ckKeys(t, f, row, k.due); got != "0  1794232800000 0 0 1" {
			t.Fatalf("due %q", got)
		}
		if got := ckKeys(t, f, row, k.text); got != "0 "+strings.Repeat("ab", 32)+" 0 0 0 1" {
			t.Fatalf("long text %q", got)
		}

		// Removing "Rust" clears the row's labels and their items.
		c.must(200, "PATCH", "databases/"+f.database.String()+"/properties/"+k.tags,
			`{"config": {"options": [{"id": "`+k.ai+`", "name": "AI"}]}}`)
		ckExpectCurrent(t, f, "option removal")
		if items := ckItems(t, f, row, k.tags); len(items) != 0 {
			t.Fatalf("items after option removal %v", items)
		}
		if status, body := scSetValues(c, f.database, row, vqBody(t, map[string]any{k.tags: []string{k.ai}})); status != 200 {
			t.Fatalf("set labels: %d %v", status, body)
		}

		// number → text and multi-select → select rewrite the keys under the new type.
		for property, kind := range map[string]string{k.score: "text", k.tags: "select"} {
			c.must(200, "PATCH", "databases/"+f.database.String()+"/properties/"+property, `{"type": "`+kind+`"}`)
			ckExpectCurrent(t, f, "type change to "+kind)
		}
		if got := ckKeys(t, f, row, k.score); got != "0 "+pad("3")+" 0 0 0 1" {
			t.Fatalf("score as text %q", got)
		}
		if items := ckItems(t, f, row, k.tags); len(items) != 0 {
			t.Fatalf("items of a select %v", items)
		}

		template := c.must(201, "POST", "databases/"+f.database.String()+"/templates",
			`{"name": "Like A", "from_row_id": "`+row+`"}`).(scObject)["id"].(string)
		ckExpectCurrent(t, f, "template from a row")
		scAddRow(c, f.database, `{"title": "Templated", "template_id": "`+template+`"}`)
		ckExpectCurrent(t, f, "row from a template")

		rowID, err := id.Parse(row)
		if err != nil {
			t.Fatal(err)
		}
		scCopy(t, f, nil, map[id.ID]id.ID{rowID: scPage(t, f, "page", "A (copy)", &f.database, 0)})
		ckExpectCurrent(t, f, "row duplicate")
		copyDB := scPage(t, f, "database", "Copy", nil, 1)
		scCopy(t, f, []id.ID{f.database}, map[id.ID]id.ID{f.database: copyDB,
			rowID: scPage(t, f, "page", "A", &copyDB, 0)})
		ckExpectCurrent(t, f, "database duplicate")

		c.must(200, "POST", "databases/"+f.database.String()+"/import", `{"columns": [
			{"name": "Name", "target": {"property_id": "`+f.title.String()+`"}},
			{"name": "Notes", "target": {"property_id": "`+k.text+`"}},
			{"name": "Done", "target": {"property_id": "`+k.done+`"}}], "rows": [["Imported", "Imported 10", "true"]]}`)
		ckExpectCurrent(t, f, "csv import")

		scAddProperty(c, f.database, `{"name": "Key", "type": "unique_id"}`)
		ckExpectCurrent(t, f, "unique id numbering")

		other, _, _, _ := f.databasePage(t, "Other")
		otherNotes := scAddProperty(c, other, `{"name": "Notes", "type": "text"}`)["id"].(string)
		msMovePage(t, f, rowID, &f.database, &other)
		ckExpectCurrent(t, f, "row move")
		if got := ckKeys(t, f, row, otherNotes); got != "0 "+strings.Repeat("ab", 32)+" 0 0 0 1" {
			t.Fatalf("moved notes %q", got)
		}
	})
}

func TestTheJobFillsMissingKeysAndReadinessFollows(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		k := ckSchema(c, f.database)
		ctx := context.Background()
		var rows []string
		for at := range 5 {
			rows = append(rows, scAddRow(c, f.database, vqBody(t, map[string]any{"title": fmt.Sprintf("Row %d", at),
				"values": map[string]any{k.text: fmt.Sprintf("Item %d", at), k.score: at,
					k.tags: []string{k.rust, k.ai}, k.due: map[string]any{"start": "2026-11-09"}}}))["id"].(string))
		}
		ready := func() bool {
			t.Helper()
			ready, err := keysReady(ctx, f.db.Pool(), f.db.Backend(), f.database)
			if err != nil {
				t.Fatal(err)
			}
			return ready
		}
		if !ready() {
			t.Fatal("not ready after API writes")
		}

		// As rows written before keys: no keys, no items, no version.
		f.exec(t, "UPDATE page_property_values SET num_key = NULL, text_key = NULL, date_key = NULL, "+
			"date_end_key = NULL, date_day = NULL, keys_version = NULL WHERE page_id <> $1", rows[0])
		f.exec(t, "DELETE FROM page_property_items")
		// Values whose option is gone do not parse: they get no keys, once.
		f.exec(t, "UPDATE page_property_values SET value_json = '\"gone\"', keys_version = NULL "+
			"WHERE page_id = $1 AND property_id = $2", rows[0], k.tags)
		f.exec(t, "INSERT INTO page_property_values (page_id, property_id, workspace_id, value_json, updated_at) "+
			"VALUES ($1, $2, $3, '\"gone\"', 0)", rows[0], k.stage, f.workspace)
		// Postgres stores NUL in JSON text as its escape, and in a key as U+FFFD.
		f.exec(t, "UPDATE page_property_values SET value_json = $1 WHERE page_id = $2 AND property_id = $3",
			`"Nul\u0000 4"`, rows[4], k.text)
		if ready() {
			t.Fatal("ready with values without keys")
		}
		if missing := ckMismatches(t, f.db, f.workspace, true); len(missing) != 18 {
			t.Fatalf("%d values without keys:\n%s", len(missing), strings.Join(missing, "\n"))
		}

		var written []int
		for {
			count, err := f.store.FillCellKeys(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if count == 0 {
				break
			}
			written = append(written, count)
		}
		// One batch of the values of one database, then the title of the fixture's database page (written by SQL).
		if !slices.Equal(written, []int{18, 1}) {
			t.Fatalf("batches %v", written)
		}
		ckExpectCurrent(t, f, "the job")
		if !ready() {
			t.Fatal("not ready after the job")
		}
		if got := ckKeys(t, f, rows[0], k.stage); got != "0  0 0 0 1" {
			t.Fatalf("a value that does not parse: %q", got)
		}
		if got := ckKeys(t, f, rows[4], k.text); got != "0 nul\uFFFD "+strings.Repeat("0", textKeyDigits-1)+"4 0 0 0 1" {
			t.Fatalf("a text with NUL: %q", got)
		}
		if got := ckItems(t, f, rows[3], k.tags); !slices.Equal(got, []string{k.rust, k.ai}) {
			t.Fatalf("items %v", got)
		}
		if err := f.store.RunCellKeysJob(ctx); err != nil {
			t.Fatal(err)
		}
		if count, err := f.store.FillCellKeys(ctx); err != nil || count != 0 {
			t.Fatalf("a second run wrote %d: %v", count, err)
		}

		// Only live rows count.
		f.exec(t, "UPDATE pages SET deleted_at = 1 WHERE id = $1", rows[1])
		f.exec(t, "UPDATE page_property_values SET keys_version = NULL WHERE page_id = $1", rows[1])
		if !ready() {
			t.Fatal("a trashed row counts")
		}

		// A row without a title key is not ready until the job writes it.
		f.exec(t, "UPDATE pages SET title_key = NULL WHERE id = $1", rows[2])
		if ready() {
			t.Fatal("ready with a title without a key")
		}
		if err := f.store.RunCellKeysJob(ctx); err != nil {
			t.Fatal(err)
		}
		if !ready() {
			t.Fatal("not ready after the title job")
		}
		var key string
		if err := f.db.Pool().QueryRowContext(ctx, "SELECT title_key FROM pages WHERE id = $1", rows[2]).
			Scan(&key); err != nil || key != "row "+strings.Repeat("0", textKeyDigits-1)+"2" {
			t.Fatalf("title key %q: %v", key, err)
		}
	})
}

func TestTitleKeysFollowTheTitle(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		titleKey := func(page string) string {
			t.Helper()
			var key sql.NullString
			if err := f.db.Pool().QueryRowContext(context.Background(), "SELECT title_key FROM pages WHERE id = $1",
				page).Scan(&key); err != nil {
				t.Fatal(err)
			}
			return key.String
		}
		row := scAddRow(c, f.database, `{"title": "Ünïcode 10"}`)["id"].(string)
		if got := titleKey(row); got != "ünïcode "+strings.Repeat("0", textKeyDigits-2)+"10" {
			t.Fatalf("row create: %q", got)
		}
		template := c.must(201, "POST", "databases/"+f.database.String()+"/templates",
			`{"name": "T", "from_row_id": "`+row+`"}`).(scObject)["id"].(string)
		if got := titleKey(template); got != TextKey("Ünïcode 10") {
			t.Fatalf("template: %q", got)
		}
		c.must(200, "POST", "databases/"+f.database.String()+"/import", `{"columns": [
			{"name": "Name", "target": {"property_id": "`+f.title.String()+`"}}], "rows": [["Imported 7"]]}`)
		var imported string
		if err := f.db.Pool().QueryRowContext(context.Background(), "SELECT title_key FROM pages WHERE title = $1",
			"Imported 7").Scan(&imported); err != nil || imported != TextKey("Imported 7") {
			t.Fatalf("import: %q %v", imported, err)
		}
	})
}

// ckSources calls visit with the text of every non-test Go file of server/internal, string concatenations joined
// and whitespace collapsed, so that SQL split over lines reads as one statement.
func ckSources(t *testing.T, visit func(path, flat string)) {
	t.Helper()
	joins, space := regexp.MustCompile(`"\s*\+\s*"`), regexp.MustCompile(`\s+`)
	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		visit(filepath.ToSlash(path), space.ReplaceAllString(joins.ReplaceAllString(string(source), ""), " "))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Spec 5.3a: SQL that inserts or updates value or item rows lives in cells.go only, so no write path can store a
// value without its keys. Deletes stay anywhere: items go with their value row (ON DELETE CASCADE).
func TestOnlyCellsWritesValueRows(t *testing.T) {
	ckSources(t, func(path, flat string) {
		if path == "../databases/cells.go" {
			return
		}
		for _, statement := range []string{"INSERT INTO page_property_values", "UPDATE page_property_values",
			"INSERT INTO page_property_items", "UPDATE page_property_items", "DELETE FROM page_property_items"} {
			if strings.Contains(flat, statement) {
				t.Errorf("%s: %s; write value rows through databases/cells.go", path, statement)
			}
		}
	})
}

// Spec 9.12: SQL that writes pages.title writes title_key too, so a title never sorts by the key of an older title.
func TestTitleWritersWriteTheKey(t *testing.T) {
	inserts := regexp.MustCompile(`INSERT INTO pages \(([^)]*)\)`)
	updates := regexp.MustCompile(`UPDATE pages SET (.*?) WHERE `)
	ckSources(t, func(path, flat string) {
		for _, match := range inserts.FindAllStringSubmatch(flat, -1) {
			columns := strings.FieldsFunc(match[1], func(r rune) bool { return r == ',' || r == ' ' })
			if slices.Contains(columns, "title") && !slices.Contains(columns, "title_key") {
				t.Errorf("%s: %s; write title_key = databases.TextKey(title) with the title", path, match[0])
			}
		}
		for _, match := range updates.FindAllStringSubmatch(flat, -1) {
			if regexp.MustCompile(`\btitle = `).MatchString(match[1]) && !strings.Contains(match[1], "title_key") {
				t.Errorf("%s: %s; write title_key = databases.TextKey(title) with the title", path, match[0])
			}
		}
	})
}

// A text with NUL saves on both backends: its search text holds U+FFFD, which Postgres can store.
func TestATextWithNulSaves(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		notes := scAddProperty(c, f.database, `{"name": "Notes", "type": "text"}`)["id"].(string)
		row := scAddRow(c, f.database, `{"title": "Row", "values": {"`+notes+`": "n\u0000l"}}`)
		if got := row["values"].(map[string]any)[notes]; got != "n\x00l" {
			t.Fatalf("value %q", got)
		}
	})
}
