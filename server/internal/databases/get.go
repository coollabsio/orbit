package databases

// The database as GET …/databases/{id} returns it.

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// Get is the database with its own views, or with the views of link (a linked view block), with computed values
// in UTC.
func (s *Store) Get(ctx context.Context, workspaceID, databaseID, actorID id.ID, link *id.ID) (DatabaseDetail, error) {
	return s.GetWith(ctx, UTCScope(workspaceID, actorID), databaseID, link)
}

// GetWith is Get with the reader's scope (its time zone for computed values).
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
	rows, err := rowsInTx(ctx, tx, databaseID, nil)
	if err != nil {
		return DatabaseDetail{}, err
	}
	computed, err := computedFill(ctx, tx, scope, databaseID, properties, rows)
	if err != nil {
		return DatabaseDetail{}, err
	}
	if err := galleryFill(ctx, tx, databaseID, views, rows); err != nil {
		return DatabaseDetail{}, err
	}
	templates, templateComputed, err := templatesInTx(ctx, tx, scope, databaseID, properties, nil)
	if err != nil {
		return DatabaseDetail{}, err
	}
	computed.merge(templateComputed)
	repairDefaults(views, templates)
	out := DatabaseDetail{
		Database: DatabaseHead{ID: page.ID, Title: page.Title, Icon: page.Icon, Locked: page.LockedAt != nil,
			RowCount: uint64(len(rows))},
		Properties:   make([]DatabaseProperty, len(properties)),
		Views:        views,
		Rows:         nonNil(rows),
		Templates:    templates,
		RelatedPages: computed.RelatedPages,
	}
	for i, property := range properties {
		out.Properties[i] = property.Output()
	}
	return out, nil
}
