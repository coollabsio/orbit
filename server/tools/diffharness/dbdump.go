package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

// Table is a dump of one table: each row as normalized canonical JSON.
type Table []string

func listTables(ctx context.Context, db *sql.DB, postgres bool) ([]string, error) {
	query := "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name"
	if postgres {
		query = "SELECT table_name FROM information_schema.tables WHERE table_schema='public' AND table_type='BASE TABLE' ORDER BY table_name"
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		tables = append(tables, name)
	}
	return tables, rows.Err()
}

// dumpStore reads every table that the config does not ignore, normalized with the side's normalizer.
func dumpStore(store Store, cfg *Config, norm *Normalizer) (map[string]Table, error) {
	db, err := store.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	tables, err := listTables(ctx, db, store.PGName != "")
	if err != nil {
		return nil, err
	}
	dump := map[string]Table{}
	for _, table := range tables {
		if cfg.ignoresTable(table) {
			continue
		}
		rows, err := dumpTable(ctx, db, table, cfg, norm)
		if err != nil {
			return nil, fmt.Errorf("table %s: %w", table, err)
		}
		dump[table] = rows
	}
	return dump, nil
}

func dumpTable(ctx context.Context, db *sql.DB, table string, cfg *Config, norm *Normalizer) (Table, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`SELECT * FROM "%s"`, table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out Table
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		row := map[string]any{}
		for i, column := range columns {
			if cfg.ignoresColumn(table, column) {
				continue
			}
			if blob, isBlob := binaryCell(values[i]); isBlob {
				row[column] = norm.blobText(blob)
				continue
			}
			row[column] = norm.Value(column, cellValue(values[i]), true)
		}
		encoded, _ := json.Marshal(row)
		out = append(out, string(encoded))
	}
	sort.Strings(out)
	return out, rows.Err()
}

// binaryCell reports a binary column value (text columns also scan as bytes on SQLite).
func binaryCell(value any) ([]byte, bool) {
	data, ok := value.([]byte)
	return data, ok && !(utf8.Valid(data) && isText(data))
}

// cellValue turns a scanned value into a JSON-friendly one: text stays text, binary becomes a digest.
func cellValue(value any) any {
	switch v := value.(type) {
	case []byte:
		return string(v)
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano)
	case int:
		return int64(v)
	case int32:
		return int64(v)
	default:
		return v
	}
}

// diffDumps compares two dumps table by table, as multisets of rows. It returns the report lines and the
// number of tables that differ.
func diffDumps(a, b map[string]Table) ([]string, int) {
	names := map[string]bool{}
	for name := range a {
		names[name] = true
	}
	for name := range b {
		names[name] = true
	}
	var out []string
	differing := 0
	for _, name := range sortedSet(names) {
		tableA, inA := a[name]
		tableB, inB := b[name]
		if !inA || !inB {
			differing++
			out = append(out, fmt.Sprintf("== db %s: table present A=%t B=%t", name, inA, inB))
			continue
		}
		onlyA, onlyB := multisetDiff(tableA, tableB)
		if len(onlyA) == 0 && len(onlyB) == 0 {
			continue
		}
		differing++
		out = append(out, fmt.Sprintf("== db %s: %d rows only in A, %d only in B", name, len(onlyA), len(onlyB)))
		out = append(out, rowDiffs(onlyA, onlyB)...)
	}
	return out, differing
}

// rowDiffs shows rows with the same id as column differences, and the other rows whole (5 per side).
func rowDiffs(onlyA, onlyB []string) []string {
	byID := map[string]map[string]any{}
	for _, row := range onlyB {
		if decoded, id := rowID(row); id != "" {
			byID[id] = decoded
		}
	}
	var out, restA []string
	paired := map[string]bool{}
	for _, row := range onlyA {
		decoded, id := rowID(row)
		other, found := byID[id]
		if id == "" || !found || paired[id] {
			restA = append(restA, row)
			continue
		}
		paired[id] = true
		var lines []string
		diffJSON("", decoded, other, &lines)
		out = append(out, fmt.Sprintf("   row id=%s: %s", id, strings.Join(lines, "; ")))
	}
	var restB []string
	for _, row := range onlyB {
		if _, id := rowID(row); !paired[id] || id == "" {
			restB = append(restB, row)
		}
	}
	for label, rows := range map[string][]string{"A": restA, "B": restB} {
		for i, row := range rows {
			if i == 5 {
				out = append(out, fmt.Sprintf("   ... %d more only in %s", len(rows)-5, label))
				break
			}
			out = append(out, "   "+label+" "+row)
		}
	}
	return out
}

func rowID(row string) (map[string]any, string) {
	decoded, err := decodeJSON([]byte(row))
	if err != nil {
		return nil, ""
	}
	object, _ := decoded.(map[string]any)
	id, _ := object["id"].(string)
	return object, id
}

func multisetDiff(a, b []string) (onlyA, onlyB []string) {
	count := map[string]int{}
	for _, row := range a {
		count[row]++
	}
	for _, row := range b {
		if count[row] > 0 {
			count[row]--
		} else {
			onlyB = append(onlyB, row)
		}
	}
	for _, row := range a {
		if count[row] > 0 {
			count[row]--
			onlyA = append(onlyA, row)
		}
	}
	return onlyA, onlyB
}
