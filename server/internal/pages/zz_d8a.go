package pages

// zz_d8a.go is written by D8a (the public API): the database create of the public API.

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// CreateDatabaseWithID makes a database page (input.Kind is ignored) with
// schema instead of the starter schema, with a caller-chosen id.
func (s *Store) CreateDatabaseWithID(ctx context.Context, pageID, workspaceID, actorID id.ID, input CreatePage,
	schema *databases.DatabaseSchema, requestID string, now timestamp.Millis) (Record, error) {
	input.Kind = KindDatabase
	return insertCSVDatabase(ctx, s.db, pageID, workspaceID, actorID, input, schema, requestID, now)
}
