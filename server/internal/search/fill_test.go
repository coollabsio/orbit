package search_test

import (
	"context"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/search"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func TestTheBackfillStopsOnADamagedCursor(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		f.message(f.general(), "walrus spotted")
		for _, source := range []string{"chat", "mail"} {
			f.exec("UPDATE search_fill SET done = 1, cursor = ''")
			f.exec("UPDATE search_fill SET done = 0, cursor = 'x' WHERE source = '" + source + "'")
			if _, err := search.FillBatchOnce(context.Background(), database); err == nil {
				t.Fatalf("%s: a damaged cursor is an error", source)
			}
			// The source stays pending: it is not marked done with its items unindexed.
			if undone := f.integer("SELECT COUNT(*) FROM search_fill WHERE done = 0 AND source = '" + source + "'"); undone != 1 {
				t.Fatalf("%s: marked done", source)
			}
		}
	})
}
