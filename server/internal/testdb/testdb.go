// Package testdb gives tests a fresh, migrated database: a SQLite file always, and a new Postgres database when
// ORBIT_TEST_POSTGRES_URL is set (a server URL such as postgres://orbit:orbit@127.0.0.1:15432/orbit). Run a
// test on both with EachBackend; every change must work on both (AGENTS.md).
package testdb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// EachBackend runs test on SQLite and, with ORBIT_TEST_POSTGRES_URL, on Postgres, as subtests named after them.
func EachBackend(t *testing.T, test func(t *testing.T, database *db.Database)) {
	t.Run("sqlite", func(t *testing.T) { test(t, Sqlite(t)) })
	if server := os.Getenv("ORBIT_TEST_POSTGRES_URL"); server != "" {
		t.Run("postgres", func(t *testing.T) { test(t, Postgres(t, server)) })
	}
}

// OnPostgres reports whether ORBIT_TEST_POSTGRES_URL is set. A test that only makes sense on SQLite uses Sqlite
// instead of EachBackend and says why in one line.
func OnPostgres() bool { return os.Getenv("ORBIT_TEST_POSTGRES_URL") != "" }

var (
	templateOnce  sync.Once
	templateBytes []byte
	templateErr   error
)

// Sqlite is a migrated SQLite database in t.TempDir(), copied from one migrated template per test process.
func Sqlite(t *testing.T) *db.Database {
	t.Helper()
	templateOnce.Do(func() { templateBytes, templateErr = migratedSqlite() })
	if templateErr != nil {
		t.Fatal(templateErr)
	}
	path := filepath.Join(t.TempDir(), "orbit.sqlite")
	if err := os.WriteFile(path, templateBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(context.Background(), db.NewConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return database
}

func migratedSqlite() ([]byte, error) {
	dir, err := os.MkdirTemp("", "orbit-testdb")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "orbit.sqlite")
	database, err := db.Open(context.Background(), db.NewConfig(path))
	if err != nil {
		return nil, err
	}
	if err := migrate(database); err != nil {
		database.Close()
		return nil, err
	}
	if _, err := database.Pool().Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		database.Close()
		return nil, err
	}
	database.Close()
	return os.ReadFile(path)
}

// Postgres is a new migrated database on the server of serverURL, dropped when the test ends.
func Postgres(t *testing.T, serverURL string) *db.Database {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("orbit_test_%d", time.Now().UnixNano())
	admin, err := pgx.Connect(ctx, serverURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE template0 ENCODING 'UTF8' "+
		"LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'"); err != nil {
		admin.Close(ctx)
		t.Fatal(err)
	}
	config := db.NewConfig(filepath.Join(t.TempDir(), "orbit.sqlite"))
	config.PostgresURL = serverURL[:strings.LastIndex(serverURL, "/")+1] + name
	database, err := db.Open(ctx, config)
	t.Cleanup(func() {
		if database != nil {
			database.Close()
		}
		admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := migrate(database); err != nil {
		t.Fatal(err)
	}
	return database
}

func migrate(database *db.Database) error {
	runner, err := db.Embedded("test")
	if err != nil {
		return err
	}
	return runner.Run(context.Background(), database)
}
