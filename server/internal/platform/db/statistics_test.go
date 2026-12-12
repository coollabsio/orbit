package db

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

// SQLite only: on Postgres RefreshStatistics does nothing, autovacuum analyzes.
func TestRefreshStatisticsAnalyzesATableWhoseSizeMovedOrWithANewIndex(t *testing.T) {
	ctx := context.Background()
	database := openTestSqlite(t)
	exec := func(query string) {
		t.Helper()
		if _, err := database.Pool().ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	refresh := func() []string {
		t.Helper()
		tables, err := database.RefreshStatistics(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(tables, func(table string) bool { return table != "stats_probe" })
	}
	insert := func(from, to int) {
		exec(fmt.Sprintf("WITH RECURSIVE n(i) AS (SELECT %d UNION ALL SELECT i + 1 FROM n WHERE i < %d) "+
			"INSERT INTO stats_probe SELECT i, 'k' || (i %% 3) FROM n", from, to))
	}
	exec("CREATE TABLE stats_probe (id INTEGER PRIMARY KEY, kind TEXT)")
	exec("CREATE INDEX stats_probe_kind ON stats_probe (kind)")
	if got := refresh(); len(got) != 0 {
		t.Fatalf("an empty table has nothing to analyze: %q", got)
	}
	insert(1, 1000)
	if got := refresh(); !slices.Equal(got, []string{"stats_probe"}) {
		t.Fatalf("statistics were missing: %q", got)
	}
	var stat string
	if err := database.Pool().QueryRowContext(ctx, "SELECT stat FROM sqlite_stat1 WHERE idx = 'stats_probe_kind'").
		Scan(&stat); err != nil {
		t.Fatal(err)
	}
	if stat != "1000 334" {
		t.Fatalf("a full ANALYZE counts 1,000 rows of 3 kinds, got %q", stat)
	}
	if got := refresh(); len(got) != 0 {
		t.Fatalf("the statistics are current: %q", got)
	}
	exec("CREATE INDEX stats_probe_kind_id ON stats_probe (kind, id)")
	if got := refresh(); !slices.Equal(got, []string{"stats_probe"}) {
		t.Fatalf("an index had no statistics: %q", got)
	}
	insert(1001, 1200)
	if got := refresh(); len(got) != 0 {
		t.Fatalf("20%% more rows: %q", got)
	}
	insert(1201, 1300)
	if got := refresh(); !slices.Equal(got, []string{"stats_probe"}) {
		t.Fatalf("30%% more rows: %q", got)
	}
}
