package databases

// The database as GET …/databases/{id} returns it, and one row as GET …/rows/{row_id} returns it. A view's rows
// come from POST …/query (view_query.go).

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// Get is the database with its own views, or with the views of link (a linked view block), with the computed
// values of its templates in UTC.
func (s *Store) Get(ctx context.Context, workspaceID, databaseID, actorID id.ID, link *id.ID) (DatabaseDetail, error) {
	return s.GetWith(ctx, UTCScope(workspaceID, actorID), databaseID, link)
}

// GetWith is Get with the reader's scope (its time zone for the computed values of templates). It reads no row:
// row_count is a count.
func (s *Store) GetWith(ctx context.Context, scope ComputeScope, databaseID id.ID, link *id.ID) (DatabaseDetail, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return DatabaseDetail{}, err
	}
	defer tx.Rollback()
	page, err := open(ctx, tx, scope.WorkspaceID, databaseID, scope.ActorID)
	if err != nil {
		return DatabaseDetail{}, err
	}
	set := ownViews
	if link != nil {
		if _, err := requireLink(ctx, tx, databaseID, *link); err != nil {
			return DatabaseDetail{}, err
		}
		set = linkViews(*link)
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return DatabaseDetail{}, err
	}
	views, err := viewsInTx(ctx, tx, databaseID, set, properties)
	if err != nil {
		return DatabaseDetail{}, err
	}
	templates, computed, err := templatesInTx(ctx, tx, scope, databaseID, properties, nil)
	if err != nil {
		return DatabaseDetail{}, err
	}
	repairDefaults(views, templates)
	rowCount, err := liveRowCount(ctx, tx, scope.WorkspaceID, databaseID)
	if err != nil {
		return DatabaseDetail{}, err
	}
	out := DatabaseDetail{
		Database: DatabaseHead{ID: page.ID, Title: page.Title, Icon: page.Icon, Locked: page.LockedAt != nil,
			RowCount: rowCount},
		Properties:   make([]DatabaseProperty, len(properties)),
		Views:        views,
		Templates:    templates,
		RelatedPages: computed.RelatedPages,
	}
	for i, property := range properties {
		out.Properties[i] = property.Output()
	}
	return out, nil
}

// liveRowCount is how many live rows (not templates) the database holds, from the index of a page's live
// children.
func liveRowCount(ctx context.Context, tx *sql.Tx, workspaceID, databaseID id.ID) (uint64, error) {
	var count int64
	if err := tx.QueryRowContext(ctx, "SELECT CAST(COUNT(*) AS BIGINT) FROM pages WHERE workspace_id = $1 "+
		"AND parent_id = $2 AND deleted_at IS NULL AND "+notTemplate, workspaceID, databaseID).Scan(&count); err != nil {
		return 0, err
	}
	if count < 0 {
		return 0, ErrCorrupt
	}
	return uint64(count), nil
}

// RowDetail is one live row with its computed values.
type RowDetail struct {
	Row DatabaseRow `json:"row"`
	// Every page that a relation value of Row links to, by page id. Absent: none.
	RelatedPages map[string]RelatedPage `json:"related_pages,omitempty"`
}

// GetRow is one live row of the database (not a template), with its computed values in the reader's time zone
// and the pages its relation values link to. Access is Get's: a trashed row, a template, a row of another
// database and a reader who cannot see the database get ErrNotFound.
func (s *Store) GetRow(ctx context.Context, scope ComputeScope, databaseID, rowID id.ID, link *id.ID) (RowDetail,
	error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return RowDetail{}, err
	}
	defer tx.Rollback()
	if _, err := open(ctx, tx, scope.WorkspaceID, databaseID, scope.ActorID); err != nil {
		return RowDetail{}, err
	}
	if link != nil {
		if _, err := requireLink(ctx, tx, databaseID, *link); err != nil {
			return RowDetail{}, err
		}
	}
	detail, err := rowDetail(ctx, tx, scope, databaseID, rowID)
	if err != nil {
		return RowDetail{}, err
	}
	return detail, tx.Rollback()
}
