package db

// The migration runner and its catalog, over the files that
// apps/server/migrations/embed.go embeds.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/coollabsio/orbit/apps/server/migrations"
)

const (
	// Versions up to this are the old 4-digit numbers; newer ones are UTC timestamps (YYYYMMDDHHMMSS).
	lastSequentialVersion = 99
	// The Postgres catalog starts with one baseline at this version.
	postgresBaselineVersion = 46
)

type Migration struct {
	Version     int64
	SQL         string
	Destructive bool
}

// Checksum is the lowercase hex SHA-256 of the file, as schema_migrations stores it.
func (m Migration) Checksum() string {
	digest := sha256.Sum256([]byte(m.SQL))
	return hex.EncodeToString(digest[:])
}

type PendingMigration struct {
	Version     int64
	Checksum    string
	Destructive bool
}

// Runner runs the migration catalog of the database's backend.
type Runner struct {
	appVersion string
	sqlite     []Migration
	postgres   []Migration
	// preMigrationBackup makes and verifies the backup that RunGuarded needs before a destructive migration.
	preMigrationBackup PreMigrationBackup
}

// PreMigrationBackup backs up the database before a destructive migration (backup.PreMigrationBackup).
type PreMigrationBackup func(ctx context.Context, d *Database) error

// WithPreMigrationBackup is the runner that calls backup before it applies a destructive migration. Without one,
// RunGuarded refuses destructive migrations.
func (r *Runner) WithPreMigrationBackup(backup PreMigrationBackup) *Runner {
	next := *r
	next.preMigrationBackup = backup
	return &next
}

// NewRunner is a runner with the same migrations for both backends.
func NewRunner(appVersion string, list []Migration) *Runner {
	sorted := append([]Migration(nil), list...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Version < sorted[j].Version })
	return &Runner{appVersion: appVersion, sqlite: sorted, postgres: sorted}
}

// Embedded is the runner of the embedded catalog. The error is a broken catalog, which the catalog test catches
// before a build ships.
func Embedded(appVersion string) (*Runner, error) {
	sqlite, postgres, err := LoadCatalog(migrations.Files)
	if err != nil {
		return nil, err
	}
	return &Runner{appVersion: appVersion, sqlite: sqlite, postgres: postgres}, nil
}

// EmbeddedCatalog is the embedded SQLite and Postgres migrations, in version order.
func EmbeddedCatalog() (sqlite, postgres []Migration, err error) {
	return LoadCatalog(migrations.Files)
}

// LatestVersion is the newest migration version that this binary knows.
func (r *Runner) LatestVersion() int64 {
	if len(r.sqlite) == 0 {
		return 0
	}
	return r.sqlite[len(r.sqlite)-1].Version
}

func (r *Runner) migrations(d *Database) []Migration {
	if d.Backend() == Postgres {
		return r.postgres
	}
	return r.sqlite
}

// Pending lists the migrations that the database has not applied, after it checks the applied ones.
func (r *Runner) Pending(ctx context.Context, d *Database) ([]PendingMigration, error) {
	list := r.migrations(d)
	for i := 1; i < len(list); i++ {
		if list[i-1].Version == list[i].Version {
			return nil, fmt.Errorf("migration version %d appears more than once", list[i].Version)
		}
	}
	if _, err := d.Pool().ExecContext(ctx, MetadataTableSQL(d.Backend())); err != nil {
		return nil, err
	}
	applied, err := validateApplied(ctx, d, list)
	if err != nil {
		return nil, err
	}
	var pending []PendingMigration
	for _, m := range list {
		if !applied[m.Version] {
			pending = append(pending, PendingMigration{Version: m.Version, Checksum: m.Checksum(), Destructive: m.Destructive})
		}
	}
	return pending, nil
}

// Run applies each pending migration in its own transaction, with its schema_migrations row.
func (r *Runner) Run(ctx context.Context, d *Database) error {
	pending, err := r.Pending(ctx, d)
	if err != nil {
		return err
	}
	for _, p := range pending {
		var migration Migration
		for _, m := range r.migrations(d) {
			if m.Version == p.Version {
				migration = m
			}
		}
		if err := r.apply(ctx, d, migration, p.Checksum); err != nil {
			return fmt.Errorf("migration %d failed: %w", migration.Version, err)
		}
	}
	return nil
}

func (r *Runner) apply(ctx context.Context, d *Database, m Migration, checksum string) error {
	tx, err := d.Transaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// No arguments: both drivers run every statement of the file.
	if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO schema_migrations (version, checksum, applied_at, app_version) VALUES ($1, $2, $3, $4)",
		m.Version, checksum, time.Now().UnixMilli(), r.appVersion); err != nil {
		return err
	}
	return tx.Commit()
}

// RunGuarded applies the pending migrations under the migration lock, so servers that start together apply each
// migration (and its backup) once. It returns how many it applied. Before a destructive migration it makes the
// runner's pre-migration backup, also of a fresh database.
func RunGuarded(ctx context.Context, d *Database, r *Runner) (int, error) {
	lock, err := d.LockMigrations(ctx)
	if err != nil {
		return 0, err
	}
	count, err := runPending(ctx, d, r)
	if releaseErr := lock.Release(ctx); err == nil && releaseErr != nil {
		return count, releaseErr
	}
	return count, err
}

func runPending(ctx context.Context, d *Database, r *Runner) (int, error) {
	pending, err := r.Pending(ctx, d)
	if err != nil {
		return 0, err
	}
	for _, p := range pending {
		if !p.Destructive {
			continue
		}
		if r.preMigrationBackup == nil {
			return 0, fmt.Errorf("pre-migration backup failed: migration %d is destructive and needs a backup "+
				"first, and this runner has no backup service", p.Version)
		}
		if err := r.preMigrationBackup(ctx, d); err != nil {
			return 0, fmt.Errorf("pre-migration backup failed: %w", err)
		}
		break
	}
	if err := r.Run(ctx, d); err != nil {
		return 0, err
	}
	return len(pending), nil
}

// MetadataTableSQL is the schema_migrations table. Existing databases already have it in this form.
func MetadataTableSQL(backend Backend) string {
	integer := "INTEGER"
	if backend == Postgres {
		integer = "BIGINT"
	}
	return "CREATE TABLE IF NOT EXISTS schema_migrations (" +
		"version " + integer + " PRIMARY KEY," +
		"checksum TEXT NOT NULL," +
		"applied_at " + integer + " NOT NULL," +
		"app_version TEXT NOT NULL" +
		")"
}

func validateApplied(ctx context.Context, d *Database, list []Migration) (map[int64]bool, error) {
	rows, err := d.Pool().QueryContext(ctx, "SELECT version, checksum FROM schema_migrations ORDER BY version")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type row struct {
		version  int64
		checksum string
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.version, &r.checksum); err != nil {
			return nil, err
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var binaryVersion, databaseVersion int64
	if len(list) > 0 {
		binaryVersion = list[len(list)-1].Version
	}
	if len(all) > 0 {
		databaseVersion = all[len(all)-1].version
	}
	if databaseVersion > binaryVersion {
		return nil, &SchemaNewerError{Database: databaseVersion, Binary: binaryVersion}
	}
	byVersion := make(map[int64]Migration, len(list))
	for _, m := range list {
		byVersion[m.Version] = m
	}
	applied := make(map[int64]bool, len(all))
	for _, r := range all {
		m, ok := byVersion[r.version]
		if !ok {
			return nil, fmt.Errorf("migration %d is not known to this binary", r.version)
		}
		if expected := m.Checksum(); r.checksum != expected {
			return nil, fmt.Errorf("migration %d checksum mismatch: expected %s, found %s", r.version, expected, r.checksum)
		}
		applied[r.version] = true
	}
	return applied, nil
}

// LoadCatalog reads the SQLite migrations at the top of files and the Postgres ones in postgres/. File name:
// <version>_<name>.sql, or <version>_<name>.destructive.sql for a migration that needs a backup first.
func LoadCatalog(files fs.FS) (sqlite, postgres []Migration, err error) {
	sqlite, sqliteNames, err := readCatalog(files, ".")
	if err != nil {
		return nil, nil, err
	}
	postgres, postgresNames, err := readCatalog(files, "postgres")
	if err != nil {
		return nil, nil, err
	}
	for _, m := range sqlite {
		if _, ok := postgresNames[m.Version]; m.Version > postgresBaselineVersion && !ok {
			return nil, nil, fmt.Errorf("migration %d has no Postgres file: add apps/server/migrations/postgres/%s "+
				"(use `SELECT 1;` if Postgres needs no change)", m.Version, sqliteNames[m.Version])
		}
	}
	for _, m := range postgres {
		if _, ok := sqliteNames[m.Version]; m.Version != postgresBaselineVersion && !ok {
			return nil, nil, fmt.Errorf("Postgres migration %d has no SQLite file in apps/server/migrations/", m.Version)
		}
	}
	return sqlite, postgres, nil
}

// readCatalog returns the migrations of dir in version order, and the file name of each version.
func readCatalog(files fs.FS, dir string) ([]Migration, map[int64]string, error) {
	entries, err := fs.ReadDir(files, dir)
	if err != nil {
		return nil, nil, fmt.Errorf("read migration directory: %w", err)
	}
	byVersion := map[int64]string{}
	var list []Migration
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		stem, ok := strings.CutSuffix(name, ".sql")
		if !ok {
			continue
		}
		stem, destructive := strings.CutSuffix(stem, ".destructive")
		version, label, ok := strings.Cut(stem, "_")
		if !ok {
			return nil, nil, fmt.Errorf("migration %s: expected `<version>_<name>.sql`", name)
		}
		if !validLabel(label) {
			return nil, nil, fmt.Errorf("migration %s: use lowercase letters, digits and `_` in the name", name)
		}
		number, err := strconv.ParseInt(version, 10, 64)
		if err != nil {
			return nil, nil, fmt.Errorf("migration %s: the version must be a number", name)
		}
		sequential := len(version) == 4 && number >= 1 && number <= lastSequentialVersion
		timestamp := len(version) == 14 && strings.HasPrefix(version, "20")
		if !sequential && !timestamp {
			return nil, nil, fmt.Errorf("migration %s: a new migration needs a UTC timestamp version (YYYYMMDDHHMMSS). "+
				"Make it with `just new-migration <name>`", name)
		}
		if other, ok := byVersion[number]; ok {
			return nil, nil, fmt.Errorf("migration version %d appears more than once: %s and %s", number, other, name)
		}
		byVersion[number] = name
		path := name
		if dir != "." {
			path = dir + "/" + name
		}
		sql, err := fs.ReadFile(files, path)
		if err != nil {
			return nil, nil, fmt.Errorf("read migration %s: %w", path, err)
		}
		list = append(list, Migration{Version: number, SQL: string(sql), Destructive: destructive})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Version < list[j].Version })
	return list, byVersion, nil
}

func validLabel(label string) bool {
	if label == "" {
		return false
	}
	for _, c := range []byte(label) {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

// SchemaNewerError is MigrationError::SchemaNewer: a newer release migrated the database (a rolling upgrade, or a
// rollback to an older image).
type SchemaNewerError struct{ Database, Binary int64 }

func (e *SchemaNewerError) Error() string {
	return fmt.Sprintf("database schema version %d is newer than binary schema version %d", e.Database, e.Binary)
}
