package db

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// The SQLite pool sends $N placeholders as ?, in the order they appear, and leaves every $ that is not a
// placeholder alone. The statements run on a real SQLite connection, so a wrong rewrite shows as a wrong value
// or an error.
func TestSqliteBindsDollarPlaceholdersByNumber(t *testing.T) {
	ctx := context.Background()
	database := openTestSqlite(t)
	pool := database.Pool()
	if _, err := pool.Exec(`CREATE TABLE q ("$1" TEXT, [b$2] TEXT, c TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `INSERT INTO q ("$1", [b$2], c) VALUES ($2, $1, $2 || '$1')`, "one", "two"); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		query string
		args  []any
		want  []string
	}{
		{"repeated", "SELECT $1, $1 || $1", []any{"a"}, []string{"a", "aa"}},
		{"out of order", "SELECT $2, $1", []any{"a", "b"}, []string{"b", "a"}},
		{"in a string", "SELECT '$1 it''s $2', $1", []any{"a"}, []string{"$1 it's $2", "a"}},
		{"quoted identifiers", `SELECT "$1", [b$2], c FROM q WHERE "$1" = $1`, []any{"two"}, []string{"two", "one", "two$1"}},
		{"line comment", "SELECT $1 -- $2\n, $2", []any{"a", "b"}, []string{"a", "b"}},
		{"block comment", "SELECT /* $2, '$1 */ $1", []any{"a", "b"}, []string{"a"}},
		{"$10 is not $1", "SELECT $10, $1", []any{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10"}, []string{"10", "1"}},
		{"trailing semicolon", "SELECT $1;\n", []any{"a"}, []string{"a"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := make([]string, len(test.want))
			dest := make([]any, len(got))
			for i := range got {
				dest[i] = &got[i]
			}
			if err := pool.QueryRowContext(ctx, test.query, test.args...).Scan(dest...); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("got %q, want %q", got, test.want)
			}
			// A prepared statement and a transaction bind the same way.
			stmt, err := pool.PrepareContext(ctx, test.query)
			if err != nil {
				t.Fatal(err)
			}
			defer stmt.Close()
			if err := stmt.QueryRowContext(ctx, test.args...).Scan(dest...); err != nil || !reflect.DeepEqual(got, test.want) {
				t.Fatalf("prepared: got %q, %v", got, err)
			}
			tx, err := database.Transaction(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := tx.QueryRowContext(ctx, test.query, test.args...).Scan(dest...); err != nil || !reflect.DeepEqual(got, test.want) {
				t.Fatalf("in a transaction: got %q, %v", got, err)
			}
		})
	}
}

func TestPositionalSQL(t *testing.T) {
	tests := []struct {
		query string
		want  string
		order []int
	}{
		{"SELECT $1, $1", "SELECT ?, ?", []int{1, 1}},
		{"SELECT $2, $1", "SELECT ?, ?", []int{2, 1}},
		{"SELECT '$1', $1", "SELECT '$1', ?", []int{1}},
		{`SELECT "a""$1", $1`, `SELECT "a""$1", ?`, []int{1}},
		{"SELECT `$1`, [$2], $1", "SELECT `$1`, [$2], ?", []int{1}},
		{"SELECT $1 -- $2\n, $3", "SELECT ? -- $2\n, ?", []int{1, 3}},
		{"SELECT /* $2 ' */ $1", "SELECT /* $2 ' */ ?", []int{1}},
		{"SELECT $10,$1", "SELECT ?,?", []int{10, 1}},
		{"SELECT a$1, $1", "SELECT a$1, ?", []int{1}},
		{"SELECT $1;", "SELECT ?;", []int{1}},
	}
	for _, test := range tests {
		got, order, ok := positionalSQL(test.query)
		if !ok || got != test.want || !reflect.DeepEqual(order, test.order) {
			t.Errorf("%q: got %q %v %v, want %q %v", test.query, got, order, ok, test.want, test.order)
		}
	}
	// Left to the driver as they are: no placeholder, or a query the rewrite could misread.
	for _, query := range []string{
		"SELECT 1",
		"SELECT $1, ?",
		"SELECT $1, :name",
		"SELECT $1, @name",
		"SELECT $1::text",
		"SELECT $1abc",
		"SELECT $1(x)",
		"SELECT $0",
		"SELECT $01",
		"SELECT $123456",
		"SELECT $a",
		"SELECT $$x$$",
		"SELECT $1; SELECT $1",
		"SELECT '$1, $1",
		`SELECT "$1, $1`,
		"SELECT [$1, $1",
		"SELECT $1 /* $1",
	} {
		if got, order, ok := positionalSQL(query); ok {
			t.Errorf("%q: rewritten to %q %v", query, got, order)
		}
	}
}

// A statement whose $N has no value fails as it did before the rewrite.
func TestSqliteReportsAMissingValue(t *testing.T) {
	database := openTestSqlite(t)
	err := database.Pool().QueryRow("SELECT $1, $2", "a").Scan(new(sql.NullString), new(sql.NullString))
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("got %v", err)
	}
}

// Many values bind in order (the case the rewrite is for).
func TestSqliteBindsThousandsOfValues(t *testing.T) {
	database := openTestSqlite(t)
	query := NewSqlBuilder("SELECT SUM(column1 * column2) FROM (VALUES ")
	want := 0
	for i := 0; i < 1500; i++ {
		if i > 0 {
			query.Push(", ")
		}
		query.Push("(").PushBind(int64(i)).Push(", ").PushBind(int64(i % 7)).Push(")")
		want += i * (i % 7)
	}
	query.Push(")")
	var got int
	if err := database.Pool().QueryRow(query.SQL(), query.Args()...).Scan(&got); err != nil || got != want {
		t.Fatal(fmt.Sprint(got, " ", want, " ", err))
	}
}
