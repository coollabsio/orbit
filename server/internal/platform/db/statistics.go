package db

import (
	"context"
	"database/sql"
	"math"
	"strconv"
	"strings"
)

// statisticsDrift: RefreshStatistics analyzes a table again when its row count moved this fraction away from the
// count of its statistics.
const statisticsDrift = 0.25

// RefreshStatistics gives the SQLite planner current statistics: a full ANALYZE of each table whose statistics
// are missing (also those of one index: the planner does not pick an index it has none for) or whose row count
// moved statisticsDrift away from them, one table per write transaction. It returns the tables it analyzed. On
// Postgres it does nothing: autovacuum analyzes.
//
// A connection plans with the statistics it read when it opened, so the pool replaces connections after 30
// minutes (configurePool).
//
// Not PRAGMA optimize (https://sqlite.org/pragma.html#pragma_optimize): it analyzes a table again only after a
// tenfold change of its size. Not an approximate ANALYZE with analysis_limit (https://sqlite.org/lang_analyze.html):
// for an index that leads with a few values (property_id) it counts about one value per sampled row, and plans
// with it were slower than without statistics (Rust 93a95c1e).
func (d *Database) RefreshStatistics(ctx context.Context) ([]string, error) {
	if d.backend != Sqlite {
		return nil, nil
	}
	tables, err := d.column(ctx, "SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%' "+
		"AND sql NOT LIKE 'CREATE VIRTUAL TABLE%' ORDER BY name")
	if err != nil {
		return nil, err
	}
	var hasStats bool
	if err := d.pool.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE name = 'sqlite_stat1')").
		Scan(&hasStats); err != nil {
		return nil, err
	}
	var analyzed []string
	for _, table := range tables {
		quoted := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
		// The first number of a stat is the entries of its index: the most is the table's rows (a partial index
		// holds fewer).
		known := -1.0
		unknown := "SELECT COUNT(*) FROM sqlite_schema WHERE type = 'index' AND tbl_name = $1"
		if hasStats {
			stats, err := d.column(ctx, "SELECT stat FROM sqlite_stat1 WHERE tbl = $1", table)
			if err != nil {
				return nil, err
			}
			for _, stat := range stats {
				first, _, _ := strings.Cut(stat, " ")
				if n, err := strconv.ParseFloat(first, 64); err == nil {
					known = max(known, n)
				}
			}
			unknown += " AND name NOT IN (SELECT idx FROM sqlite_stat1 WHERE tbl = $1 AND idx IS NOT NULL)"
		}
		var counted, missing float64
		if err := d.pool.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+quoted).Scan(&counted); err != nil {
			return nil, err
		}
		if err := d.pool.QueryRowContext(ctx, unknown, table).Scan(&missing); err != nil {
			return nil, err
		}
		stale := counted > 0 && (known < 0 || missing > 0)
		if known >= 0 && math.Abs(counted-known) > known*statisticsDrift {
			stale = true
		}
		if !stale {
			continue
		}
		if err := d.analyze(ctx, quoted); err != nil {
			return analyzed, err
		}
		analyzed = append(analyzed, table)
	}
	return analyzed, nil
}

// analyze runs ANALYZE of one table in a write transaction, which writes sqlite_stat1.
func (d *Database) analyze(ctx context.Context, quoted string) error {
	tx, err := d.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "ANALYZE "+quoted); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *Database) column(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := d.pool.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var value sql.NullString
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value.String)
	}
	return out, rows.Err()
}
