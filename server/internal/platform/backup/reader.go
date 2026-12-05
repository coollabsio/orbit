package backup

// Reads rows out of a verified snapshot without restoring it: an SQLite database.sqlite
// opened read-only, or the COPY files of a Postgres snapshot. Columns are picked by name and every value comes
// back as text, so callers do not depend on the column order or the types of the snapshot's schema version. Rows
// stream through a filter; only the kept rows are held. An encrypted snapshot is read with its data key
// (Service.SnapshotReader): the SQLite file is decrypted into a temporary directory that goes with the reader,
// and COPY files and attachments are decrypted as they are read.

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/files"
)

// SnapshotRow is one row of a snapshot table: the selected columns, by name.
type SnapshotRow struct {
	columns []string
	values  []*string
}

// Get is the text of column; false for SQL NULL or a column that was not selected.
func (r SnapshotRow) Get(column string) (string, bool) {
	for i, name := range r.columns {
		if name == column && r.values[i] != nil {
			return *r.values[i], true
		}
	}
	return "", false
}

type SnapshotReader struct {
	// sqlite is the SQLite file; empty for a Postgres snapshot.
	sqlite string
	// The database/ directory and the columns of each table of a Postgres snapshot.
	directory string
	tables    map[string][]string
	// The snapshot directory, for its attachments/.
	root string
	key  *dataKey
	// The directory of the decrypted SQLite file of an encrypted snapshot; removed by Close.
	decrypted string
}

// SnapshotReader is a reader of the verified snapshot, encrypted or not. Close it when done.
func (s *Service) SnapshotReader(snapshot BackupSnapshot) (*SnapshotReader, error) {
	key, err := s.dataKey(snapshot.Manifest)
	if err != nil {
		return nil, err
	}
	reader := &SnapshotReader{root: snapshot.Path, key: key}
	if snapshot.Manifest.Database == SqliteDatabase {
		reader.sqlite = filepath.Join(snapshot.Path, databaseFile)
		if key != nil {
			scratch := filepath.Join(s.backupRoot, ".reading")
			if err := mkdirAll(scratch); err != nil {
				return nil, err
			}
			if reader.decrypted, err = os.MkdirTemp(scratch, ""); err != nil {
				return nil, ioError(scratch, err)
			}
			reader.sqlite = filepath.Join(reader.decrypted, databaseFile)
			if err := decryptFile(filepath.Join(snapshot.Path, databaseFile), reader.sqlite, *key, databaseFile); err != nil {
				reader.Close()
				return nil, err
			}
		}
		if !isFile(reader.sqlite) {
			reader.Close()
			return nil, invalidSnapshot("the snapshot has no SQLite database")
		}
		return reader, nil
	}
	reader.directory = filepath.Join(snapshot.Path, postgresDatabaseDirectory)
	path := filepath.Join(reader.directory, tablesFile)
	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, ioError(path, err)
	}
	if key != nil {
		if contents, err = key.openBytes(postgresSnapshotPath(tablesFile), contents); err != nil {
			return nil, err
		}
	}
	var copies []tableCopy
	if err := json.Unmarshal(contents, &copies); err != nil {
		return nil, manifestError(path, err)
	}
	reader.tables = map[string][]string{}
	for _, copy := range copies {
		reader.tables[copy.Table] = copy.Columns
	}
	return reader, nil
}

// Close removes the decrypted SQLite file of an encrypted snapshot.
func (r *SnapshotReader) Close() {
	if r.decrypted != "" {
		_ = os.RemoveAll(r.decrypted)
		r.decrypted = ""
	}
}

// Attachment is the bytes of the snapshot's blob storageKey (decrypted); false when the snapshot does not have
// it.
func (r *SnapshotReader) Attachment(storageKey string) ([]byte, bool, error) {
	path, err := files.NewLocalBlobStore(filepath.Join(r.root, "attachments")).Path(storageKey)
	if err != nil {
		return nil, false, nil
	}
	contents, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, ioError(path, err)
	}
	if r.key == nil {
		return contents, true, nil
	}
	relative, err := filepath.Rel(r.root, path)
	if err != nil || strings.HasPrefix(relative, "..") {
		return nil, false, invalidSnapshot("attachment path")
	}
	plain, err := r.key.openBytes(filepath.ToSlash(relative), contents)
	return plain, err == nil, err
}

// openSqlite is a read-only connection that never writes to the file (no journal, no WAL recovery).
func (r *SnapshotReader) openSqlite() (*sql.DB, error) {
	database, err := sql.Open("sqlite", "file:"+percentEncodePath(r.sqlite)+"?mode=ro&immutable=1")
	if err != nil {
		return nil, snapshotReadError(err)
	}
	database.SetMaxOpenConns(1)
	return database, nil
}

// Columns is the columns of table; nil when the snapshot has no such table.
func (r *SnapshotReader) Columns(ctx context.Context, table string) ([]string, error) {
	if r.sqlite == "" {
		return r.tables[table], nil
	}
	database, err := r.openSqlite()
	if err != nil {
		return nil, err
	}
	defer database.Close()
	rows, err := database.QueryContext(ctx, "SELECT name FROM pragma_table_info($1) ORDER BY cid", table)
	if err != nil {
		return nil, snapshotReadError(err)
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, snapshotReadError(err)
		}
		columns = append(columns, name)
	}
	if err := rows.Err(); err != nil {
		return nil, snapshotReadError(err)
	}
	return columns, nil
}

// Rows is the rows of table that keep accepts, with columns selected by name. A table or column the snapshot
// does not have is an invalid snapshot; check optional columns with Columns first.
func (r *SnapshotReader) Rows(ctx context.Context, table string, columns []string, keep func(SnapshotRow) bool) ([]SnapshotRow, error) {
	available, err := r.Columns(ctx, table)
	if err != nil {
		return nil, err
	}
	if available == nil {
		return nil, invalidSnapshot("the snapshot has no table %s", table)
	}
	indexes := make([]int, len(columns))
	for i, column := range columns {
		indexes[i] = -1
		for j, name := range available {
			if name == column {
				indexes[i] = j
				break
			}
		}
		if indexes[i] < 0 {
			return nil, invalidSnapshot("table %s of the snapshot has no column %s", table, column)
		}
	}
	names := append([]string(nil), columns...)
	var kept []SnapshotRow
	if r.sqlite != "" {
		database, err := r.openSqlite()
		if err != nil {
			return nil, err
		}
		defer database.Close()
		selected := make([]string, len(columns))
		for i, column := range columns {
			selected[i] = fmt.Sprintf("CAST(%s AS TEXT)", quote(column))
		}
		rows, err := database.QueryContext(ctx, fmt.Sprintf("SELECT %s FROM %s", strings.Join(selected, ", "), quote(table)))
		if err != nil {
			return nil, snapshotReadError(err)
		}
		defer rows.Close()
		for rows.Next() {
			scanned := make([]sql.NullString, len(columns))
			pointers := make([]any, len(columns))
			for i := range scanned {
				pointers[i] = &scanned[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				return nil, snapshotReadError(err)
			}
			row := SnapshotRow{columns: names, values: make([]*string, len(columns))}
			for i, value := range scanned {
				if value.Valid {
					text := value.String
					row.values[i] = &text
				}
			}
			if keep(row) {
				kept = append(kept, row)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, snapshotReadError(err)
		}
		return kept, nil
	}
	reader, closeTable, err := openTable(r.directory, table, r.key)
	if err != nil {
		return nil, err
	}
	defer closeTable()
	lines := bufio.NewReader(reader)
	for {
		line, err := lines.ReadBytes('\n')
		if len(line) == 0 && err == io.EOF {
			break
		}
		if err != nil && err != io.EOF {
			var backupError *Error
			if errors.As(err, &backupError) {
				return nil, err
			}
			return nil, ioError(filepath.Join(r.directory, table), err)
		}
		line = bytes.TrimSuffix(line, []byte("\n"))
		// The end-of-data marker of older COPY output.
		if string(line) == `\.` {
			break
		}
		fields := bytes.Split(line, []byte("\t"))
		if len(fields) != len(available) {
			return nil, invalidSnapshot("a row of table %s has %d fields, expected %d", table, len(fields), len(available))
		}
		row := SnapshotRow{columns: names, values: make([]*string, len(columns))}
		for i, index := range indexes {
			row.values[i] = copyField(fields[index])
		}
		if keep(row) {
			kept = append(kept, row)
		}
		if err == io.EOF {
			break
		}
	}
	return kept, nil
}

// copyField is one field of Postgres COPY ... TO STDOUT text output: \N is NULL; backslash escapes \b \f \n \r \t
// \v \\, octal \NNN and hex \xHH give bytes; any other escaped character stands for itself. Invalid UTF-8 is
// replaced, as the server writes UTF-8.
func copyField(field []byte) *string {
	if string(field) == `\N` {
		return nil
	}
	out := make([]byte, 0, len(field))
	for i := 0; i < len(field); {
		c := field[i]
		i++
		if c != '\\' || i == len(field) {
			out = append(out, c)
			continue
		}
		escaped := field[i]
		i++
		switch {
		case escaped == 'b':
			out = append(out, 0x08)
		case escaped == 'f':
			out = append(out, 0x0c)
		case escaped == 'n':
			out = append(out, '\n')
		case escaped == 'r':
			out = append(out, '\r')
		case escaped == 't':
			out = append(out, '\t')
		case escaped == 'v':
			out = append(out, 0x0b)
		case escaped >= '0' && escaped <= '7':
			value := uint32(escaped - '0')
			for n := 0; n < 2 && i < len(field) && field[i] >= '0' && field[i] <= '7'; n++ {
				value = value*8 + uint32(field[i]-'0')
				i++
			}
			out = append(out, byte(value))
		case escaped == 'x':
			value, digits := uint32(0), 0
			for digits < 2 && i < len(field) {
				d, ok := hexDigit(field[i])
				if !ok {
					break
				}
				value = value*16 + d
				i++
				digits++
			}
			if digits == 0 {
				out = append(out, 'x')
			} else {
				out = append(out, byte(value))
			}
		default:
			out = append(out, escaped)
		}
	}
	text := string(out)
	if !utf8.ValidString(text) {
		text = strings.ToValidUTF8(text, "�")
	}
	return &text
}

func hexDigit(c byte) (uint32, bool) {
	switch {
	case c >= '0' && c <= '9':
		return uint32(c - '0'), true
	case c >= 'a' && c <= 'f':
		return uint32(c-'a') + 10, true
	case c >= 'A' && c <= 'F':
		return uint32(c-'A') + 10, true
	}
	return 0, false
}
