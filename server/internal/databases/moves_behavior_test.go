package databases

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// Pages moving into and out of a database. The move route lives in the pages package
// (which imports this one), so these tests do the page store's part with SQL, as pages/store.go does it: the new
// parent and position, then CarryRowValues in the same transaction. The page-only checks (the tree, favorites,
// a database in a database) stay with the pages tests.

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
	var position int64
	if to != nil {
		if err := tx.QueryRowContext(ctx, "SELECT CAST(COUNT(*) AS BIGINT) FROM pages WHERE parent_id = $1 AND "+
			"deleted_at IS NULL AND id <> $2", *to, page).Scan(&position); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE pages SET parent_id = $1, position = $2, version = version + 1 "+
		"WHERE id = $3", to, position, page); err != nil {
		t.Fatal(err)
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
		msSeedRows(t, f, full, MaxRows)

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
