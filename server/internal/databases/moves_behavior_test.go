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

// Pages moving into and out of a database. The move route lives in the pages package
// (which imports this one), so these tests do the page store's part as pages/store.go does it: the new parent with
// SQL, the position with PlaceRows, then CarryRowValues in the same transaction. The page-only checks (the tree,
// favorites, a database in a database) stay with the pages tests.

// msWrite runs body in a write transaction and commits it.
func msWrite(t *testing.T, f *fixture, body func(tx *sql.Tx) error) {
	t.Helper()
	tx, err := f.db.ImmediateTransaction(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := body(tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// msMovePage moves page from database from (nil: not a row) under parent to (nil: the top level), last among the
// new siblings as a new row goes, and returns the dropped values. A dry run rolls back.
func msMovePage(t *testing.T, f *fixture, page id.ID, from, to *id.ID) uint64 {
	t.Helper()
	return msMove(t, f, page, from, to, false)
}

func msMove(t *testing.T, f *fixture, page id.ID, from, to *id.ID, dryRun bool) uint64 {
	t.Helper()
	ctx := context.Background()
	tx, err := f.db.ImmediateTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE pages SET parent_id = $1, version = version + 1 WHERE id = $2", to,
		page); err != nil {
		t.Fatal(err)
	}
	if to != nil {
		rows, err := ids1(ctx, tx, "SELECT id FROM pages WHERE parent_id = $1 AND deleted_at IS NULL AND id <> $2 "+
			"ORDER BY position, id", *to, page)
		if err != nil {
			t.Fatal(err)
		}
		if err := PlaceRows(ctx, tx, *to, append(rows, page), page); err != nil {
			t.Fatal(err)
		}
	}
	dropped, err := CarryRowValues(ctx, tx, f.workspace, page, from, to, f.owner, "req", timestamp.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !dryRun {
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	return dropped
}

// msPage inserts a live page under parent (nil: the top level) of the teamspace, as POST /pages does.
func msPage(t *testing.T, f *fixture, parent *id.ID, title string) id.ID {
	t.Helper()
	page := id.New()
	now := timestamp.Now()
	f.exec(t, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, title, content_json, content_text, "+
		"position, creator_id, updated_by, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, '[]', '', 0, $6, $7, 0, $8, $9)",
		page, f.workspace, parent, f.teamspace, title, f.owner, f.owner, now, now)
	return page
}

func msRowIDs(t *testing.T, f *fixture, database id.ID) []string {
	t.Helper()
	var out []string
	for _, item := range msItems(msDetail(t, f, database)["rows"]) {
		out = append(out, item.(map[string]any)["id"].(string))
	}
	return out
}

func msPropertyText(t *testing.T, f *fixture, page id.ID) *string {
	t.Helper()
	var text sql.NullString
	if err := f.db.Pool().QueryRowContext(context.Background(), "SELECT property_text FROM pages WHERE id = $1",
		page).Scan(&text); err != nil {
		t.Fatal(err)
	}
	if !text.Valid {
		return nil
	}
	return &text.String
}

func msWantPropertyText(t *testing.T, f *fixture, page id.ID, want *string) {
	t.Helper()
	got := msPropertyText(t, f, page)
	if (got == nil) != (want == nil) || (got != nil && *got != *want) {
		t.Fatalf("property_text %v, want %v", msDeref(got), msDeref(want))
	}
}

func msDeref(text *string) any {
	if text == nil {
		return nil
	}
	return *text
}

func msCount(t *testing.T, f *fixture, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := f.db.Pool().QueryRowContext(context.Background(), query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func msStoredValues(t *testing.T, f *fixture, page id.ID) int64 {
	t.Helper()
	return msCount(t, f, "SELECT CAST(COUNT(*) AS BIGINT) FROM page_property_values WHERE page_id = $1", page)
}

func msOptionID(t *testing.T, property DatabaseProperty, name string) string {
	t.Helper()
	config := decodeJSON(t, encodeJSON(t, property.Config)).(map[string]any)
	for _, option := range msItems(config["options"]) {
		if option.(map[string]any)["name"] == name {
			return option.(map[string]any)["id"].(string)
		}
	}
	t.Fatalf("no option %s", name)
	return ""
}

func msProperty(t *testing.T, f *fixture, database id.ID, name string, propertyType PropertyType,
	config string) DatabaseProperty {
	t.Helper()
	property, err := msAddErr(f, database, name, propertyType, config)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return property
}

func msText(text string) *string { return &text }

func TestAPageMovedIntoADatabaseIsItsLastRowWithNoValues(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		list := msDatabase(t, f, "Reading list")
		first := msRow(t, f, list, "First", nil)
		second := msRow(t, f, list, "Second", nil)
		page := msPage(t, f, nil, "Loose notes")
		child := msPage(t, f, &page, "Child")

		if dropped := msMovePage(t, f, page, nil, &list); dropped != 0 {
			t.Fatalf("dropped %d", dropped)
		}
		msSame(t, msRowIDs(t, f, list), []string{first.String(), second.String(), page.String()})
		msSame(t, msRowOf(t, msDetail(t, f, list), page)["values"], map[string]any{})
		msWantPropertyText(t, f, page, msText(""))
		// Its sub-page stays its sub-page, and is not a row.
		msWantPropertyText(t, f, child, nil)

		// A page created under a database is a row too: POST /pages carries its (no) values in.
		made := msPage(t, f, &list, "Made here")
		msWrite(t, f, func(tx *sql.Tx) error {
			_, err := CarryRowValues(context.Background(), tx, f.workspace, made, nil, &list, f.owner, "req",
				timestamp.Now())
			return err
		})
		if rows := msRowIDs(t, f, list); len(rows) != 4 {
			t.Fatalf("rows %v", rows)
		}
		msWantPropertyText(t, f, made, msText(""))
	})
}

func TestAFullDatabaseRefusesAPageMovingIn(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		f := newFixture(t, database)
		full := msDatabase(t, f, "Full")
		LowerRowCap(full, 20)
		msSeedRows(t, f, full, 20)

		capacity := func(adding int64) error {
			tx, err := f.db.Transaction(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			return EnsureRowCapacity(ctx, tx, full, adding)
		}
		err := capacity(1)
		if !errors.Is(err, ErrRowLimit) {
			t.Fatalf("one more row: %v", err)
		}
		if problem := problem(err); problem.Status != 409 || problem.Code != "database_row_limit" {
			t.Fatalf("problem %+v", problem)
		}
		f.exec(t, "UPDATE pages SET deleted_at = $1 WHERE id = (SELECT id FROM pages WHERE parent_id = $2 "+
			"ORDER BY id LIMIT 1)", timestamp.Now(), full)
		if err := capacity(1); err != nil {
			t.Fatalf("trashed rows do not count: %v", err)
		}
	})
}

// msSeedRows inserts count bare rows into database with SQL, in batches.
func msSeedRows(t *testing.T, f *fixture, database id.ID, count int) {
	t.Helper()
	now := timestamp.Now()
	msWrite(t, f, func(tx *sql.Tx) error {
		for start := 0; start < count; start += 250 {
			query := "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, title, position, creator_id, " +
				"updated_by, created_at, updated_at) VALUES "
			var args []any
			for position := start; position < min(start+250, count); position++ {
				if position > start {
					query += ", "
				}
				n := len(args)
				query += "($" + strconv.Itoa(n+1) + ", $" + strconv.Itoa(n+2) + ", $" + strconv.Itoa(n+3) + ", $" + strconv.Itoa(n+4) +
					", 'Row', $" + strconv.Itoa(n+5) + ", $" + strconv.Itoa(n+6) + ", $" + strconv.Itoa(n+7) + ", $" + strconv.Itoa(n+8) +
					", $" + strconv.Itoa(n+9) + ")"
				args = append(args, id.New(), f.workspace, database, f.teamspace, int64(position), f.owner, f.owner,
					now, now)
			}
			if _, err := tx.ExecContext(context.Background(), query, args...); err != nil {
				return err
			}
		}
		return nil
	})
}

func TestARowMovedOutLosesItsValuesAndSearchTextAndCanMoveBack(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		research := msDatabase(t, f, "Research")
		stage := msProperty(t, f, research, "Stage", TypeSelect, `{"options": [{"name": "Reading"}]}`)
		ticket := msAdd(t, f, research, "Ticket", TypeText, "")
		row := msRow(t, f, research, "Paper", map[string]any{
			stage.ID.String(): msOptionID(t, stage, "Reading"), ticket.String(): "ACME-12"})
		child := msPage(t, f, &row, "Notes")
		if text := msPropertyText(t, f, row); text == nil || !strings.Contains(*text, "ACME-12") {
			t.Fatalf("search text %v", msDeref(text))
		}
		audited := func() int64 {
			return msCount(t, f, "SELECT CAST(COUNT(*) AS BIGINT) FROM audit_events WHERE resource_id = $1", research)
		}
		auditBefore := audited()

		// A dry run counts the values and changes nothing.
		if dropped := msMove(t, f, row, &research, nil, true); dropped != 2 {
			t.Fatalf("dry run dropped %d", dropped)
		}
		if stored := msStoredValues(t, f, row); stored != 2 {
			t.Fatalf("stored %d", stored)
		}
		msSame(t, msRowIDs(t, f, research), []string{row.String()})
		if audited() != auditBefore {
			t.Fatal("a dry run is not audited")
		}

		if dropped := msMovePage(t, f, row, &research, nil); dropped != 2 {
			t.Fatalf("dropped %d", dropped)
		}
		if stored := msStoredValues(t, f, row); stored != 0 {
			t.Fatalf("stored %d", stored)
		}
		msWantPropertyText(t, f, row, nil)
		if rows := msRowIDs(t, f, research); len(rows) != 0 {
			t.Fatalf("rows %v", rows)
		}
		if parent := msCount(t, f, "SELECT CAST(COUNT(*) AS BIGINT) FROM pages WHERE id = $1 AND parent_id = $2",
			child, row); parent != 1 {
			t.Fatal("the sub-page stays")
		}
		if audited() != auditBefore+1 {
			t.Fatalf("audit %d, want %d: the database hears of it", audited(), auditBefore+1)
		}

		// Undo: moving it back makes it a row again, with no values.
		if dropped := msMovePage(t, f, row, nil, &research); dropped != 0 {
			t.Fatalf("back dropped %d", dropped)
		}
		msSame(t, msRowOf(t, msDetail(t, f, research), row)["values"], map[string]any{})
		msWantPropertyText(t, f, row, msText(""))
	})
}

func TestARowMovedToAnotherDatabaseKeepsValuesOfSameNameAndType(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		from := msDatabase(t, f, "From")
		to := msDatabase(t, f, "To")
		stage := msProperty(t, f, from, "Stage", TypeSelect, `{"options": [{"name": "Reading"}, {"name": "Done"}]}`)
		labels := msProperty(t, f, from, "Labels", TypeMultiSelect, `{"options": [{"name": "Rust"}, {"name": "Go"}]}`)
		notes := msAdd(t, f, from, "Notes", TypeText, "")
		score := msAdd(t, f, from, "Score", TypeNumber, "")
		owner := msAdd(t, f, from, "Owner", TypePerson, "")
		row := msRow(t, f, from, "Paper", map[string]any{
			stage.ID.String():  msOptionID(t, stage, "Done"),
			labels.ID.String(): []any{msOptionID(t, labels, "Rust"), msOptionID(t, labels, "Go")},
			notes.String():     "hello",
			score.String():     3,
			owner.String():     []any{f.owner.String()},
		})

		// Same name in another case and type: kept, options matched by name. Notes is a number there, Score is
		// missing, and only "Rust" exists among the labels (a partial value counts as removed).
		toStage := msProperty(t, f, to, "stage", TypeSelect, `{"options": [{"name": "Done"}]}`)
		toLabels := msProperty(t, f, to, "Labels", TypeMultiSelect, `{"options": [{"name": "Rust"}]}`)
		msAdd(t, f, to, "Notes", TypeNumber, "")
		toOwner := msAdd(t, f, to, "OWNER", TypePerson, "")

		if dropped := msMove(t, f, row, &from, &to, true); dropped != 3 {
			t.Fatalf("dry run dropped %d", dropped)
		}
		if stored := msStoredValues(t, f, row); stored != 5 {
			t.Fatalf("stored %d", stored)
		}
		if dropped := msMovePage(t, f, row, &from, &to); dropped != 3 {
			t.Fatalf("dropped %d", dropped)
		}
		msSame(t, msRowOf(t, msDetail(t, f, to), row)["values"], map[string]any{
			toStage.ID.String():  msOptionID(t, toStage, "Done"),
			toLabels.ID.String(): []any{msOptionID(t, toLabels, "Rust")},
			toOwner.String():     []any{f.owner.String()},
		})
		if stored := msStoredValues(t, f, row); stored != 3 {
			t.Fatalf("stored %d", stored)
		}
		msWantPropertyText(t, f, row, msText("Done\nRust"))
		if rows := msRowIDs(t, f, from); len(rows) != 0 {
			t.Fatalf("rows %v", rows)
		}
	})
}

// Row order: a create or a move puts the row between its neighbours (spec 2026-11-24 section 4.3).

// msAddRow creates a row through the API: after "" goes last, after "top" goes first, else after that row title.
func msAddRow(c *client, rows map[string]string, title, after string) {
	c.t.Helper()
	body := fmt.Sprintf(`{"title": %q}`, title)
	switch after {
	case "":
	case "top":
		body = fmt.Sprintf(`{"title": %q, "after_row_id": null}`, title)
	default:
		body = fmt.Sprintf(`{"title": %q, "after_row_id": %q}`, title, rows[after])
	}
	rows[title] = scAddRow(c, c.f.database, body)["id"].(string)
}

func msMoveRow(c *client, rows map[string]string, title, after string) {
	c.t.Helper()
	body := `{"after_row_id": null}`
	if after != "top" {
		body = fmt.Sprintf(`{"after_row_id": %q}`, rows[after])
	}
	c.must(200, "POST", "databases/"+c.f.database.String()+"/rows/"+rows[title]+"/move", body)
}

func msOrder(c *client) []string {
	c.t.Helper()
	return scNames(scGet(c, c.f.database)["rows"])
}

// msPositions is the position of each row title, as GET returns it.
func msPositions(c *client) map[string]float64 {
	c.t.Helper()
	out := map[string]float64{}
	for _, row := range scList(scGet(c, c.f.database)["rows"]) {
		out[row.(scObject)["title"].(string)] = row.(scObject)["position"].(float64)
	}
	return out
}

func TestRowsCreatedAtTheTopMiddleAndEndKeepTheOrderAndMoveNoOtherRow(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		rows := map[string]string{}
		for _, title := range []string{"A", "B", "C"} {
			msAddRow(c, rows, title, "")
		}
		before := msPositions(c)
		msAddRow(c, rows, "Top", "top")
		msAddRow(c, rows, "AfterA", "A")
		msAddRow(c, rows, "End", "")
		if got, want := msOrder(c), []string{"Top", "A", "AfterA", "B", "C", "End"}; !slices.Equal(got, want) {
			t.Fatalf("order %v, want %v", got, want)
		}
		after := msPositions(c)
		for title, position := range before {
			if after[title] != position {
				t.Fatalf("row %s moved from %v to %v", title, position, after[title])
			}
		}
	})
}

func TestManyRowsPutIntoOneGapKeepTheOrder(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		rows := map[string]string{}
		msAddRow(c, rows, "A", "")
		msAddRow(c, rows, "B", "")
		// 40 rows right after A halve one gap until it has no room, so the rows around it spread again.
		want := []string{"A"}
		for i := 1; i <= 40; i++ {
			title := fmt.Sprintf("N%02d", i)
			msAddRow(c, rows, title, "A")
			want = slices.Insert(want, 1, title)
		}
		want = append(want, "B")
		if got := msOrder(c); !slices.Equal(got, want) {
			t.Fatalf("order %v, want %v", got, want)
		}
		// And 40 more, each right after the one before.
		previous := "B"
		for i := 1; i <= 40; i++ {
			title := fmt.Sprintf("M%02d", i)
			msAddRow(c, rows, title, previous)
			want = append(want, title)
			previous = title
		}
		msAddRow(c, rows, "Z", "")
		if got := msOrder(c); !slices.Equal(got, append(want, "Z")) {
			t.Fatalf("order %v, want %v", got, append(want, "Z"))
		}
	})
}

func TestMovedRowsKeepTheOrder(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		rows := map[string]string{}
		want := []string{}
		for i := range 8 {
			title := fmt.Sprintf("R%d", i)
			msAddRow(c, rows, title, "")
			want = append(want, title)
		}
		move := func(title, after string) {
			t.Helper()
			msMoveRow(c, rows, title, after)
			want = slices.DeleteFunc(want, func(s string) bool { return s == title })
			at := 0
			if after != "top" {
				at = slices.Index(want, after) + 1
			}
			want = slices.Insert(want, at, title)
			if got := msOrder(c); !slices.Equal(got, want) {
				t.Fatalf("after moving %s after %s: %v, want %v", title, after, got, want)
			}
		}
		move("R7", "R2")
		move("R0", "top")
		move("R3", "R7")
		move("R1", "R6")
		for range 30 {
			move("R5", "R2")
			move("R4", "R2")
		}
	})
}

// Rows numbered 0..n by older code get gaps on the first write that needs room.
func TestRowsWithoutGapsKeepTheOrderOnCreateAndMove(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		rows := map[string]string{}
		var want []string
		now := timestamp.Now()
		for i := range 300 {
			title := fmt.Sprintf("R%03d", i)
			row := id.New()
			f.exec(t, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, title, position, creator_id, "+
				"updated_by, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
				row, f.workspace, f.database, f.teamspace, title, int64(i), f.owner, f.owner, now, now)
			rows[title] = row.String()
			want = append(want, title)
		}
		msAddRow(c, rows, "New", "R010")
		want = slices.Insert(want, 11, "New")
		msMoveRow(c, rows, "R299", "R150")
		want = slices.DeleteFunc(want, func(s string) bool { return s == "R299" })
		want = slices.Insert(want, slices.Index(want, "R150")+1, "R299")
		msMoveRow(c, rows, "R000", "R298")
		want = append(want[1:], "R000")
		if got := msOrder(c); !slices.Equal(got, want) {
			t.Fatalf("order %v, want %v", got, want)
		}
	})
}

// Rows that share a position (older data) keep their order, as (position, id) gives it, and get positions of
// their own on the first create among them.
func TestRowsThatSharePositionKeepTheOrder(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		c := f.http(t, f.owner)
		rows := map[string]string{}
		now := timestamp.Now()
		ids := make([]id.ID, 20)
		for i := range ids {
			ids[i] = id.New()
		}
		slices.SortFunc(ids, func(a, b id.ID) int { return strings.Compare(a.String(), b.String()) })
		var want []string
		for i, row := range ids {
			title := fmt.Sprintf("R%02d", i)
			f.exec(t, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, title, position, creator_id, "+
				"updated_by, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
				row, f.workspace, f.database, f.teamspace, title, int64(i/5), f.owner, f.owner, now, now)
			rows[title] = row.String()
			want = append(want, title)
		}
		msAddRow(c, rows, "New", "R07")
		want = slices.Insert(want, 8, "New")
		msMoveRow(c, rows, "R02", "R13")
		want = slices.DeleteFunc(want, func(s string) bool { return s == "R02" })
		want = slices.Insert(want, slices.Index(want, "R13")+1, "R02")
		if got := msOrder(c); !slices.Equal(got, want) {
			t.Fatalf("order %v, want %v", got, want)
		}
		positions := msPositions(c)
		seen := map[float64]string{}
		for title, position := range positions {
			if other, ok := seen[position]; ok {
				t.Fatalf("%s and %s share position %v", title, other, position)
			}
			seen[position] = title
		}
	})
}
