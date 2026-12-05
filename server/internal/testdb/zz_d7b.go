package testdb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// EachBackendNamed is EachBackend with Postgres databases named prefix + a number (an agent's own database
// names, such as go_d7b_dns_), dropped when the test ends.
func EachBackendNamed(t *testing.T, prefix string, test func(t *testing.T, database *db.Database)) {
	t.Run("sqlite", func(t *testing.T) { test(t, Sqlite(t)) })
	if server := os.Getenv("ORBIT_TEST_POSTGRES_URL"); server != "" {
		t.Run("postgres", func(t *testing.T) { test(t, postgresNamed(t, server, prefix)) })
	}
}

func postgresNamed(t *testing.T, serverURL, prefix string) *db.Database {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("%s%d", prefix, time.Now().UnixNano())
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
