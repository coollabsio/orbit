package db

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/coollabsio/orbit/server/internal/platform/config"
)

// Transaction relies on modernc's _txlock=immediate skipping IMMEDIATE for a ReadOnly BeginTx: a plain
// transaction must not take the write lock, and must still write.
func TestSqliteWriteTransactionsTakeTheWriteLockAndPlainOnesDoNot(t *testing.T) {
	ctx := context.Background()
	database := openTestSqlite(t)
	if _, err := database.Pool().Exec("CREATE TABLE t (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	writer, err := database.ImmediateTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := database.Transaction(ctx)
	if err != nil {
		t.Fatalf("a plain transaction waits for the writer: %v", err)
	}
	var count int
	if err := plain.QueryRow("SELECT COUNT(*) FROM t").Scan(&count); err != nil {
		t.Fatal(err)
	}
	plain.Rollback()

	shortCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if second, err := database.WorkspaceTransaction(shortCtx, "018f4e4a-0000-7000-8000-000000000001"); err == nil {
		second.Rollback()
		t.Fatal("a second write transaction began while the first held the write lock")
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}

	plain, err = database.Transaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plain.Exec("INSERT INTO t (id) VALUES ($1)", 1); err != nil {
		t.Fatalf("a plain transaction cannot write: %v", err)
	}
	if err := plain.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestSqlBuilderNumbersPlaceholdersInOrder(t *testing.T) {
	query := NewSqlBuilder("SELECT id FROM tasks WHERE workspace_id = ")
	query.PushBind("workspace").Push(" AND id IN (")
	ids := query.Separated(", ")
	ids.PushUnseparated("")
	for _, id := range []string{"a", "b", "c"} {
		ids.PushBind(id)
	}
	query.Push(") LIMIT ").PushBind(int64(10))
	if got, want := query.SQL(), "SELECT id FROM tasks WHERE workspace_id = $1 AND id IN ($2, $3, $4) LIMIT $5"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if len(query.Args()) != 5 {
		t.Fatal(query.Args())
	}

	// SQLite binds $n by number, also when a number repeats or comes out of order.
	database := openTestSqlite(t)
	var answer int64
	var label string
	var flag Flag
	if err := database.Pool().QueryRow("SELECT $2 - $1, $3, $1 = $1", int64(2), int64(44), "text").
		Scan(&answer, &label, &flag); err != nil || answer != 42 || label != "text" || !flag {
		t.Fatalf("%d %q %v %v", answer, label, flag, err)
	}
}

func TestWriteLockSQLTakesTheLocksOfTheScopeInOrder(t *testing.T) {
	caller := CallSite{File: "server/internal/tasks/repository.go", Line: 42}
	prefix := "SET LOCAL lock_timeout = '30s'; SET LOCAL application_name = 'orbit:server/internal/tasks/repository.go:42'; "
	global := prefix + "SELECT 1 FROM pg_advisory_xact_lock(8030594652542121842)"
	workspace := WorkspaceScope("018f4e4a-0000-7000-8000-000000000001")
	for _, tc := range []struct {
		scope WriteScope
		mode  config.WriteLockMode
		want  string
	}{
		{GlobalScope(), config.WriteLockWorkspace, global},
		{workspace, config.WriteLockGlobal, global},
		{JobsScope(), config.WriteLockGlobal, global},
		{JobsScope(), config.WriteLockWorkspace, prefix + "SELECT 1 FROM pg_advisory_xact_lock_shared(8030594652542121842); " +
			"SELECT 1 FROM pg_advisory_xact_lock(1330790986, 0)"},
		{workspace, config.WriteLockWorkspace, prefix + "SELECT 1 FROM pg_advisory_xact_lock_shared(8030594652542121842); " +
			"SELECT 1 FROM pg_advisory_xact_lock(1330790999, hashtext('018f4e4a-0000-7000-8000-000000000001'))"},
	} {
		if got := WriteLockSQL(tc.scope, tc.mode, caller); got != tc.want {
			t.Errorf("got  %s\nwant %s", got, tc.want)
		}
	}
	long := callSiteTag(CallSite{File: strings.Repeat("a/", 40) + "it's.go", Line: 7})
	if len(long) != 63 || !strings.HasSuffix(long, "/its.go:7") || !strings.HasPrefix(long, "orbit:") {
		t.Fatalf("%q (%d bytes)", long, len(long))
	}
}

// With ORBIT_TEST_POSTGRES_URL (a server URL), a workspace transaction holds the shared global lock and its
// workspace lock, named by its call site.
func TestPostgresWorkspaceTransactionHoldsItsLocks(t *testing.T) {
	server := os.Getenv("ORBIT_TEST_POSTGRES_URL")
	if server == "" {
		t.Skip("ORBIT_TEST_POSTGRES_URL is not set")
	}
	ctx := context.Background()
	name := fmt.Sprintf("orbit_go_t_%d", time.Now().UnixNano())
	admin, err := pgx.Connect(ctx, server)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE template0 ENCODING 'UTF8' "+
		"LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'"); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	url := server[:strings.LastIndex(server, "/")+1] + name

	c := NewConfig(t.TempDir() + "/orbit.sqlite")
	c.PostgresURL = url
	database, err := Open(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := Open(ctx, c); err == nil || !strings.Contains(err.Error(), "already owned") {
		t.Fatalf("a second exclusive open: %v", err)
	}

	tx, err := database.WorkspaceTransaction(ctx, "018f4e4a-0000-7000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var applicationName string
	if err := tx.QueryRow("SELECT current_setting('application_name')").Scan(&applicationName); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(applicationName, "orbit:server/internal/platform/db/db_test.go:") {
		t.Fatalf("application_name %q", applicationName)
	}
	// pg_locks includes other databases on the same server. Check this transaction's backend only.
	var shared, workspace int
	if err := tx.QueryRow(`SELECT
		COUNT(*) FILTER (WHERE objsubid = 1 AND mode = 'ShareLock'),
		COUNT(*) FILTER (WHERE objsubid = 2 AND classid = 1330790999::oid AND mode = 'ExclusiveLock')
		FROM pg_locks WHERE pid = pg_backend_pid() AND locktype = 'advisory' AND granted`).Scan(&shared, &workspace); err != nil {
		t.Fatal(err)
	}
	if shared != 1 || workspace != 1 {
		t.Fatalf("shared global locks %d, workspace locks %d", shared, workspace)
	}
	jobs, err := database.JobsTransaction(ctx)
	if err != nil {
		t.Fatalf("the jobs lock waits for a workspace writer: %v", err)
	}
	jobs.Rollback()
}
