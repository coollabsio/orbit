package db

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/coollabsio/orbit/apps/server/migrations"
)

// The embedded catalog keeps the rules of LoadCatalog; this test is the build's check.
func TestEmbeddedCatalogFollowsTheRules(t *testing.T) {
	sqlite, postgres, err := LoadCatalog(migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	if postgres[0].Version != postgresBaselineVersion {
		t.Fatalf("the Postgres catalog starts at %d, want the baseline %d", postgres[0].Version, postgresBaselineVersion)
	}
	destructive := map[int64]bool{}
	for _, m := range sqlite {
		if m.Destructive {
			destructive[m.Version] = true
		}
	}
	if !destructive[21] || !destructive[66] {
		t.Fatalf("the .destructive suffix is lost: %v", destructive)
	}
}

func TestCatalogRules(t *testing.T) {
	file := func(sql string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(sql)} }
	valid := func() fstest.MapFS {
		return fstest.MapFS{
			"0001_platform.sql":                  file("CREATE TABLE a (id INTEGER);"),
			"0047_next.destructive.sql":          file("SELECT 1;"),
			"postgres/0046_baseline.sql":         file("CREATE TABLE a (id BIGINT);"),
			"postgres/0047_next.destructive.sql": file("SELECT 1;"),
			"20261201102949_new.sql":             file("SELECT 2;"),
			"postgres/20261201102949_new.sql":    file("SELECT 2;"),
		}
	}
	sqlite, postgres, err := LoadCatalog(valid())
	if err != nil {
		t.Fatal(err)
	}
	if len(sqlite) != 3 || len(postgres) != 3 || !sqlite[1].Destructive || sqlite[2].Version != 20261201102949 {
		t.Fatalf("sqlite %+v postgres %+v", sqlite, postgres)
	}

	for name, tc := range map[string]struct {
		edit func(fstest.MapFS)
		want string
	}{
		"a new 4-digit version": {func(f fstest.MapFS) { f["0100_late.sql"] = file("") },
			"migration 0100_late.sql: a new migration needs a UTC timestamp version"},
		"a short timestamp": {func(f fstest.MapFS) { f["2026120110294_x.sql"] = file("") },
			"needs a UTC timestamp version"},
		"no name": {func(f fstest.MapFS) { f["0002.sql"] = file("") },
			"migration 0002.sql: expected `<version>_<name>.sql`"},
		"an uppercase name": {func(f fstest.MapFS) { f["0002_Bad.sql"] = file("") },
			"migration 0002_Bad.sql: use lowercase letters, digits and `_` in the name"},
		"a version that is not a number": {func(f fstest.MapFS) { f["00x2_bad.sql"] = file("") },
			"migration 00x2_bad.sql: the version must be a number"},
		"a duplicate version": {func(f fstest.MapFS) { f["0001_again.sql"] = file("") },
			"migration version 1 appears more than once: 0001_again.sql and 0001_platform.sql"},
		"a SQLite file without its Postgres file": {func(f fstest.MapFS) { delete(f, "postgres/20261201102949_new.sql") },
			"migration 20261201102949 has no Postgres file: add apps/server/migrations/postgres/20261201102949_new.sql"},
		"a Postgres file without its SQLite file": {func(f fstest.MapFS) { f["postgres/20261202000000_pg.sql"] = file("") },
			"Postgres migration 20261202000000 has no SQLite file"},
	} {
		t.Run(name, func(t *testing.T) {
			files := valid()
			tc.edit(files)
			_, _, err := LoadCatalog(files)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error with %q", err, tc.want)
			}
		})
	}
}

func TestChecksumIsLowercaseHexSHA256(t *testing.T) {
	got := Migration{SQL: "abc"}.Checksum()
	if want := "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func openTestSqlite(t *testing.T) *Database {
	t.Helper()
	c := NewConfig(filepath.Join(t.TempDir(), "orbit.sqlite"))
	database, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return database
}

func TestRunnerValidatesWhatTheDatabaseApplied(t *testing.T) {
	ctx := context.Background()
	database := openTestSqlite(t)
	first := []Migration{
		{Version: 1, SQL: "CREATE TABLE a (id INTEGER PRIMARY KEY); CREATE TABLE b (id INTEGER PRIMARY KEY);"},
		{Version: 2, SQL: "INSERT INTO a (id) VALUES (1);"},
	}
	count, err := RunGuarded(ctx, database, NewRunner("test", first))
	if err != nil || count != 2 {
		t.Fatalf("count %d, err %v", count, err)
	}
	var rows int
	if err := database.Pool().QueryRow("SELECT COUNT(*) FROM a").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("every statement of a file runs: rows %d, err %v", rows, err)
	}

	expectError := func(runner *Runner, want string) {
		t.Helper()
		_, err := runner.Pending(ctx, database)
		if err == nil || err.Error() != want {
			t.Fatalf("got %v, want %q", err, want)
		}
	}
	changed := []Migration{first[0], {Version: 2, SQL: "INSERT INTO a (id) VALUES (2);"}}
	expectError(NewRunner("test", changed), "migration 2 checksum mismatch: expected "+changed[1].Checksum()+
		", found "+first[1].Checksum())
	expectError(NewRunner("test", first[:1]), "database schema version 2 is newer than binary schema version 1")
	expectError(NewRunner("test", []Migration{first[0], {Version: 3, SQL: "SELECT 1;"}}),
		"migration 2 is not known to this binary")
	expectError(NewRunner("test", []Migration{first[0], first[0], first[1]}), "migration version 1 appears more than once")

	// Without a backup service a destructive migration is refused, and nothing runs.
	withDestructive := append(append([]Migration(nil), first...), Migration{Version: 3, SQL: "DROP TABLE b;", Destructive: true})
	if _, err := RunGuarded(ctx, database, NewRunner("test", withDestructive)); err == nil ||
		!strings.Contains(err.Error(), "migration 3 is destructive") {
		t.Fatalf("got %v", err)
	}
	if err := database.Pool().QueryRow("SELECT COUNT(*) FROM b").Scan(&rows); err != nil {
		t.Fatalf("the destructive migration ran: %v", err)
	}
	// A failing migration leaves no row and no partial change.
	failing := append(append([]Migration(nil), first...), Migration{Version: 3, SQL: "CREATE TABLE c (id INTEGER); SELECT * FROM missing;"})
	if _, err := RunGuarded(ctx, database, NewRunner("test", failing)); err == nil ||
		!strings.HasPrefix(err.Error(), "migration 3 failed: ") {
		t.Fatalf("got %v", err)
	}
	if err := database.Pool().QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name = 'c'").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("the failed migration left table c: %d %v", rows, err)
	}
}

func TestMetadataTableIsTheRustOne(t *testing.T) {
	if got := MetadataTableSQL(Postgres); got != "CREATE TABLE IF NOT EXISTS schema_migrations (version BIGINT PRIMARY KEY,"+
		"checksum TEXT NOT NULL,applied_at BIGINT NOT NULL,app_version TEXT NOT NULL)" {
		t.Fatal(got)
	}
}
