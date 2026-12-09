package pages

// zz_d10.go (D10 backup items): the sibling ids of a page, for the backup items.

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// SiblingIDs is siblingIDs for other domains: the live siblings in space under parentID (the space's root when
// nil), without exclude, in order.
func SiblingIDs(ctx context.Context, tx *sql.Tx, workspaceID id.ID, space Space, parentID *id.ID,
	exclude id.ID) ([]id.ID, error) {
	return siblingIDs(ctx, tx, workspaceID, space, parentID, exclude)
}
