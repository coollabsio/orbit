package backup

// Postgres snapshots: the rows of every table, written with COPY inside
// one REPEATABLE READ transaction (so all tables show the same moment), and restored into a schema rebuilt from
// the migrations of the snapshot's version. Each table file is zstd-compressed; snapshots written before that
// hold plain <table>.copy files, which restore still reads. Postgres runs DDL in transactions, so a restore
// either replaces the whole database or changes nothing.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/klauspost/compress/zstd"

	"github.com/coollabsio/orbit/server/internal/platform/db"
)

const (
	// The snapshot directory with one <table>.copy.zst file per table and tablesFile.
	postgresDatabaseDirectory = "database"
	tablesFile                = "tables.json"
	// The schema version that added task_collab_docs (migration 0052).
	taskCollabSchemaVersion = 52
)

// tableCopy is the columns written for a table: every column except generated ones, which Postgres computes.
type tableCopy struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
}

// postgresSnapshotPath is the path of a file of the database directory in the snapshot, the associated data of
// its encryption.
func postgresSnapshotPath(name string) string { return postgresDatabaseDirectory + "/" + name }

// withPgx runs f on one pooled connection as a pgx connection.
func withPgx(ctx context.Context, database *db.Database, f func(*pgx.Conn) error) error {
	conn, err := database.Pool().Conn(ctx)
	if err != nil {
		return postgresError(err)
	}
	defer conn.Close()
	return conn.Raw(func(driverConn any) error {
		return f(driverConn.(*stdlib.Conn).Conn())
	})
}

// sealingWriter encrypts what it is given into file (or writes it as is without a key).
type sealingWriter struct {
	file   *os.File
	path   string
	sealer *sealer
	buffer []byte
}

func (w *sealingWriter) Write(p []byte) (int, error) {
	output := p
	if w.sealer != nil {
		var err error
		if w.buffer, err = w.sealer.update(p, w.buffer[:0]); err != nil {
			return 0, err
		}
		output = w.buffer
	}
	if _, err := w.file.Write(output); err != nil {
		return 0, ioError(w.path, err)
	}
	return len(p), nil
}

func (w *sealingWriter) finish() error {
	if w.sealer != nil {
		sealed, err := w.sealer.finish(w.buffer[:0])
		if err != nil {
			return err
		}
		if _, err := w.file.Write(sealed); err != nil {
			return ioError(w.path, err)
		}
	}
	if err := w.file.Sync(); err != nil {
		return ioError(w.path, err)
	}
	return nil
}

// dumpPostgres writes every table to directory; with key, every file is encrypted as it is written.
func dumpPostgres(ctx context.Context, database *db.Database, directory string, key *dataKey) error {
	if err := mkdirAll(directory); err != nil {
		return err
	}
	var tables []tableCopy
	err := withPgx(ctx, database, func(conn *pgx.Conn) error {
		tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			return postgresError(err)
		}
		defer tx.Rollback(context.Background())
		if tables, err = listTables(ctx, tx); err != nil {
			return err
		}
		for _, table := range tables {
			if ctx.Err() != nil {
				return errCancelled
			}
			if err := dumpTable(ctx, tx, directory, table, key); err != nil {
				return err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return postgresError(err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	path := filepath.Join(directory, tablesFile)
	contents, err := prettyJSON(tables)
	if err != nil {
		return manifestError(path, err)
	}
	if key != nil {
		if contents, err = key.sealBytes(postgresSnapshotPath(tablesFile), contents); err != nil {
			return err
		}
	}
	if err := os.WriteFile(path, contents, 0o644); err != nil {
		return ioError(path, err)
	}
	return nil
}

// dumpTable writes COPY rows compressed first, then encrypted.
func dumpTable(ctx context.Context, tx pgx.Tx, directory string, table tableCopy, key *dataKey) error {
	name := table.Table + ".copy.zst"
	path := filepath.Join(directory, name)
	file, err := os.Create(path)
	if err != nil {
		return ioError(path, err)
	}
	defer file.Close()
	writer := &sealingWriter{file: file, path: path}
	if key != nil {
		if writer.sealer, err = key.sealer(postgresSnapshotPath(name)); err != nil {
			return cryptoError(postgresSnapshotPath(name))
		}
	}
	encoder, err := zstd.NewWriter(writer, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return ioError(path, err)
	}
	query := fmt.Sprintf("COPY %s (%s) TO STDOUT", quote(table.Table), columnList(table.Columns))
	if _, err := tx.Conn().PgConn().CopyTo(ctx, encoder, query); err != nil {
		encoder.Close()
		var backupError *Error
		if errors.As(err, &backupError) {
			return err
		}
		return postgresError(err)
	}
	if err := encoder.Close(); err != nil {
		var backupError *Error
		if errors.As(err, &backupError) {
			return err
		}
		return ioError(path, err)
	}
	return writer.finish()
}

func prettyJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// RestorePostgres replaces every table of the Postgres database and the attachment directory with a Postgres
// snapshot. database must be open with exclusive access (its ownership keeps a server from running).
func (s *Service) RestorePostgres(ctx context.Context, id string, database *db.Database) error {
	if err := s.validateLayout(); err != nil {
		return err
	}
	snapshot, err := s.Verify(ctx, id)
	if err != nil {
		return err
	}
	if database.Backend() != db.Postgres || snapshot.Manifest.Database != PostgresDatabase {
		return wrongBackend(snapshot, databaseOf(database.Backend()))
	}
	key, err := s.dataKey(snapshot.Manifest)
	if err != nil {
		return err
	}
	attachmentPath, err := canonicalizeFuturePath(s.attachmentRoot)
	if err != nil {
		return err
	}
	attachmentParent := parentDirectory(attachmentPath)
	if err := mkdirAll(attachmentParent); err != nil {
		return err
	}
	token := uuid.Must(uuid.NewV7()).String()
	staged := filepath.Join(attachmentParent, ".orbit-restore-new-attachments-"+token)
	old := filepath.Join(attachmentParent, ".orbit-restore-old-attachments-"+token)
	defer func() { _ = removePathIfExists(staged) }()
	if err := copyDirectoryDecrypting(filepath.Join(snapshot.Path, "attachments"), staged, snapshot.Path, key); err != nil {
		return err
	}
	return withPgx(ctx, database, func(conn *pgx.Conn) error {
		tx, err := restorePostgres(ctx, conn, filepath.Join(snapshot.Path, postgresDatabaseDirectory),
			snapshot.Manifest.SchemaVersion, s.postgresMigrations, key)
		if err != nil {
			return err
		}
		defer tx.Rollback(context.Background())
		// The database commits last, so a failed switch leaves both as they were.
		oldMoved := exists(attachmentPath)
		if oldMoved {
			if err := os.Rename(attachmentPath, old); err != nil {
				return ioError(attachmentPath, err)
			}
		}
		var committed error
		newInstalled := false
		if err := os.Rename(staged, attachmentPath); err != nil {
			committed = ioError(attachmentPath, err)
		} else {
			newInstalled = true
			if err := tx.Commit(ctx); err != nil {
				committed = postgresError(err)
			}
		}
		if committed != nil {
			var rollback error
			if newInstalled {
				rollback = removePathIfExists(attachmentPath)
			}
			if oldMoved && rollback == nil {
				if err := os.Rename(old, attachmentPath); err != nil {
					rollback = ioError(attachmentPath, err)
				}
			}
			if rollback != nil {
				return newError(KindRestoreRollback, committed, "restore failed (%v) and rollback was incomplete (%v)",
					committed, rollback)
			}
			return committed
		}
		_ = removePathIfExists(old)
		return nil
	})
}

// restorePostgres replaces every table with the snapshot in directory and returns the transaction uncommitted,
// so the caller can switch the attachments before it commits.
func restorePostgres(ctx context.Context, conn *pgx.Conn, directory string, schemaVersion int64,
	migrations []db.Migration, key *dataKey) (pgx.Tx, error) {
	path := filepath.Join(directory, tablesFile)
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
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, postgresError(err)
	}
	fail := func(err error) (pgx.Tx, error) {
		tx.Rollback(context.Background())
		return nil, err
	}
	exec := func(query string, args ...any) error {
		if _, err := tx.Exec(ctx, query, args...); err != nil {
			return postgresError(err)
		}
		return nil
	}
	if err := exec("DROP SCHEMA public CASCADE; CREATE SCHEMA public;"); err != nil {
		return fail(err)
	}
	if err := exec(db.MetadataTableSQL(db.Postgres)); err != nil {
		return fail(err)
	}
	// The migration rows themselves come back with the schema_migrations table.
	for _, migration := range migrations {
		if migration.Version <= schemaVersion {
			if err := exec(migration.SQL); err != nil {
				return fail(err)
			}
		}
	}
	tables, err := listTables(ctx, tx)
	if err != nil {
		return fail(err)
	}
	schema := map[string]tableCopy{}
	var names []string
	for _, table := range tables {
		schema[table.Table] = table
		names = append(names, table.Table)
	}
	for _, copy := range copies {
		table, ok := schema[copy.Table]
		if !ok || strings.Join(table.Columns, "\x00") != strings.Join(copy.Columns, "\x00") ||
			len(table.Columns) != len(copy.Columns) {
			return fail(invalidSnapshot("table %s does not match the schema of version %d", copy.Table, schemaVersion))
		}
	}
	// The migrations seed rows (instance settings, the collab generation) that the snapshot has.
	sort.Strings(names)
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = quote(name)
	}
	if err := exec("TRUNCATE " + strings.Join(quoted, ", ")); err != nil {
		return fail(err)
	}
	// User triggers would rewrite the copied rows (versions, search rows, events); foreign keys stay on, so
	// tables are loaded parents first.
	order, err := loadOrder(ctx, tx, copies)
	if err != nil {
		return fail(err)
	}
	for _, table := range order {
		if err := exec(fmt.Sprintf("ALTER TABLE %s DISABLE TRIGGER USER", quote(table.Table))); err != nil {
			return fail(err)
		}
	}
	for _, table := range order {
		if err := loadTable(ctx, tx, directory, table, key); err != nil {
			return fail(err)
		}
	}
	// Deferred keys (the workspace owner) are checked now: a table with pending checks cannot get its triggers
	// back.
	if err := exec("SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
		return fail(err)
	}
	for _, table := range order {
		if err := exec(fmt.Sprintf("ALTER TABLE %s ENABLE TRIGGER USER", quote(table.Table))); err != nil {
			return fail(err)
		}
	}
	rows, err := tx.Query(ctx, "SELECT c.relname AS table_name, a.attname AS column_name FROM pg_attribute a "+
		"JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace "+
		"WHERE n.nspname = 'public' AND a.attidentity <> '' AND NOT a.attisdropped")
	if err != nil {
		return fail(postgresError(err))
	}
	type identity struct{ table, column string }
	var identities []identity
	for rows.Next() {
		var i identity
		if err := rows.Scan(&i.table, &i.column); err != nil {
			rows.Close()
			return fail(postgresError(err))
		}
		identities = append(identities, i)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fail(postgresError(err))
	}
	for _, i := range identities {
		if err := exec(fmt.Sprintf("SELECT setval(pg_get_serial_sequence($1, $2), COALESCE(MAX(%s), 0) + 1, false) FROM %s",
			quote(i.column), quote(i.table)), quote(i.table), i.column); err != nil {
			return fail(err)
		}
	}
	// Like the SQLite restore: clients still hold newer collaborative documents, so every document gets a new
	// epoch and they reset instead of pushing them back.
	if _, err := tx.Exec(ctx, "UPDATE page_collab_meta SET generation = md5(random()::text); "+
		"UPDATE page_collab_docs SET epoch = md5(random()::text);"); err != nil {
		return fail(collabEpochsError(err))
	}
	// Task descriptions are co-edited since schema 52; an older snapshot has no such table.
	if schemaVersion >= taskCollabSchemaVersion {
		if _, err := tx.Exec(ctx, "UPDATE task_collab_docs SET epoch = md5(random()::text)"); err != nil {
			return fail(collabEpochsError(err))
		}
	}
	return tx, nil
}

func loadTable(ctx context.Context, tx pgx.Tx, directory string, table tableCopy, key *dataKey) error {
	reader, closeTable, err := openTable(directory, table.Table, key)
	if err != nil {
		return err
	}
	defer closeTable()
	query := fmt.Sprintf("COPY %s (%s) FROM STDIN", quote(table.Table), columnList(table.Columns))
	if _, err := tx.Conn().PgConn().CopyFrom(ctx, reader, query); err != nil {
		var backupError *Error
		if errors.As(err, &backupError) {
			return err
		}
		return postgresError(err)
	}
	return nil
}

// querier is a pgx transaction or connection.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// listTables is the tables of the public schema with their non-generated columns, by name.
func listTables(ctx context.Context, q querier) ([]tableCopy, error) {
	rows, err := q.Query(ctx, "SELECT c.relname AS table_name, a.attname AS column_name FROM pg_class c "+
		"JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_attribute a ON a.attrelid = c.oid "+
		"WHERE n.nspname = 'public' AND c.relkind = 'r' AND a.attnum > 0 "+
		"AND NOT a.attisdropped AND a.attgenerated = '' "+
		"ORDER BY c.relname, a.attnum")
	if err != nil {
		return nil, postgresError(err)
	}
	defer rows.Close()
	var tables []tableCopy
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			return nil, postgresError(err)
		}
		if n := len(tables); n > 0 && tables[n-1].Table == table {
			tables[n-1].Columns = append(tables[n-1].Columns, column)
		} else {
			tables = append(tables, tableCopy{Table: table, Columns: []string{column}})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, postgresError(err)
	}
	return tables, nil
}

// loadOrder is copies with every table after the tables its immediate foreign keys reference. Deferred keys
// (the workspace owner cycle) are checked at commit and self-references at the end of the COPY, so neither
// orders tables.
func loadOrder(ctx context.Context, q querier, copies []tableCopy) ([]tableCopy, error) {
	rows, err := q.Query(ctx, "SELECT c.relname AS child, p.relname AS parent FROM pg_constraint k "+
		"JOIN pg_class c ON c.oid = k.conrelid JOIN pg_class p ON p.oid = k.confrelid "+
		"JOIN pg_namespace n ON n.oid = c.relnamespace "+
		"WHERE n.nspname = 'public' AND k.contype = 'f' AND NOT k.condeferrable "+
		"AND k.conrelid <> k.confrelid")
	if err != nil {
		return nil, postgresError(err)
	}
	parents := map[string]map[string]bool{}
	for _, copy := range copies {
		parents[copy.Table] = map[string]bool{}
	}
	for rows.Next() {
		var child, parent string
		if err := rows.Scan(&child, &parent); err != nil {
			rows.Close()
			return nil, postgresError(err)
		}
		if set, ok := parents[child]; ok {
			set[parent] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, postgresError(err)
	}
	var order []tableCopy
	loaded := map[string]bool{}
	for len(order) < len(copies) {
		var ready []tableCopy
		for _, copy := range copies {
			if loaded[copy.Table] {
				continue
			}
			isReady := true
			for parent := range parents[copy.Table] {
				if _, inSnapshot := parents[parent]; inSnapshot && !loaded[parent] {
					isReady = false
					break
				}
			}
			if isReady {
				ready = append(ready, copy)
			}
		}
		if len(ready) == 0 {
			return nil, invalidSnapshot("tables reference each other through immediate foreign keys")
		}
		for _, copy := range ready {
			loaded[copy.Table] = true
			order = append(order, copy)
		}
	}
	return order, nil
}

// openTable is the rows of table, decrypted (with key) and decompressed: <table>.copy.zst, or <table>.copy in
// older snapshots.
func openTable(directory, table string, key *dataKey) (io.Reader, func(), error) {
	path := filepath.Join(directory, table+".copy.zst")
	compressed := true
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		path = filepath.Join(directory, table+".copy")
		compressed = false
	} else if err != nil {
		return nil, nil, ioError(path, err)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, ioError(path, err)
	}
	var plain io.Reader = file
	if key != nil {
		plain = &decryptingReader{source: file, sourcePath: path, opener: key.opener(postgresSnapshotPath(filepath.Base(path)))}
	}
	if !compressed {
		return plain, func() { file.Close() }, nil
	}
	decoder, err := zstd.NewReader(plain)
	if err != nil {
		file.Close()
		return nil, nil, ioError(path, err)
	}
	return decoder, func() { decoder.Close(); file.Close() }, nil
}

func quote(identifier string) string {
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}

func columnList(columns []string) string {
	quoted := make([]string, len(columns))
	for i, column := range columns {
		quoted[i] = quote(column)
	}
	return strings.Join(quoted, ", ")
}
