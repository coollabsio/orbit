package integrity

// Set ORBIT_PROOF_DB to a copy of a real SQLite database: Quick and Full pass on it (the FTS5 findings that
// SQLite reports for updated rows are confirmed with FTS5's own check). The test skips without it.

import (
	"context"
	"os"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
)

func TestChecksPassOnARealDatabase(t *testing.T) {
	path := os.Getenv("ORBIT_PROOF_DB")
	if path == "" {
		t.Skip("set ORBIT_PROOF_DB")
	}
	ctx := context.Background()
	database, err := db.Open(ctx, db.NewConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	s := NewService(database)
	if err := s.Quick(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Full(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestFTS5FindingsNameOnlyPlainTables(t *testing.T) {
	if s, tbl, ok := fts5Table("malformed inverted index for FTS5 table main.page_search"); !ok || s != "main" || tbl != "page_search" {
		t.Fatal("plain table")
	}
	if _, _, ok := fts5Table(`malformed inverted index for FTS5 table main.x"; DROP`); ok {
		t.Fatal("quoted name accepted")
	}
}
