package db

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

// BenchmarkSqliteMultiRowInsert runs one multi-row INSERT of the given number of bound values (10 per row) per op,
// inside a transaction that is rolled back, so the table stays empty and every op does the same work. driver=dollar
// sends the $N text to modernc as it is (a plain sql.Open on the same file); driver=positional is Open's pool.
func BenchmarkSqliteMultiRowInsert(b *testing.B) {
	ctx := context.Background()
	path := filepath.Join(b.TempDir(), "orbit.sqlite")
	database, err := Open(ctx, NewConfig(path))
	if err != nil {
		b.Fatal(err)
	}
	defer database.Close()
	dollar, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		b.Fatal(err)
	}
	defer dollar.Close()
	pools := []struct {
		name string
		pool *sql.DB
	}{{"dollar", dollar}, {"positional", database.Pool()}}
	if _, err := database.Pool().Exec("CREATE TABLE t (c0 TEXT, c1 TEXT, c2 TEXT, c3 TEXT, c4 TEXT, " +
		"c5 INTEGER, c6 INTEGER, c7 INTEGER, c8 INTEGER, c9 INTEGER)"); err != nil {
		b.Fatal(err)
	}
	for _, values := range []int{500, 2000, 5000} {
		query := NewSqlBuilder("INSERT INTO t (c0, c1, c2, c3, c4, c5, c6, c7, c8, c9) VALUES ")
		for row := 0; row < values/10; row++ {
			if row > 0 {
				query.Push(", ")
			}
			query.Push("(")
			for column := 0; column < 10; column++ {
				if column > 0 {
					query.Push(", ")
				}
				if column < 5 {
					query.PushBind(fmt.Sprintf("value %d %d", row, column))
				} else {
					query.PushBind(int64(row*10 + column))
				}
			}
			query.Push(")")
		}
		for _, side := range pools {
			b.Run(fmt.Sprintf("values=%d/driver=%s", values, side.name), func(b *testing.B) {
				for b.Loop() {
					tx, err := side.pool.BeginTx(ctx, nil)
					if err != nil {
						b.Fatal(err)
					}
					result, err := tx.ExecContext(ctx, query.SQL(), query.Args()...)
					if err != nil {
						b.Fatal(err)
					}
					if n, _ := result.RowsAffected(); n != int64(values/10) {
						b.Fatalf("inserted %d rows", n)
					}
					tx.Rollback()
				}
			})
		}
	}
}
