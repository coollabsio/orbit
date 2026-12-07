package databases

// Relations and rollups from a Notion import. The import plans every Notion relation as a
// text property of related titles, and every rollup as static values; once all databases exist, these methods
// turn the ones whose target came with the import into live relation and rollup properties. Each call is one
// transaction and does nothing when its new property already exists, so a resumed import converges.

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// ImportedSide is one side of an imported relation: the planned text property it replaces.
type ImportedSide struct {
	DatabaseID id.ID
	// The text property of related titles that the plan made for the Notion property.
	TextPropertyID id.ID
	// The id of the relation property to create (derived, so a retry finds it).
	RelationID id.ID
	Name       string
	// Titles of related pages outside the import, per row: the text property keeps only these, as
	// "<name> (titles)". All nil: the text property goes.
	Outside []OutsideTitles
}

type OutsideTitles struct {
	Row  id.ID
	Text *string
}

type ImportedRelation struct {
	Primary ImportedSide
	// The other side of a Notion dual_property (in the target database).
	Synced *ImportedSide
	// The target database of the primary side.
	TargetID id.ID
	// Links of the primary side: row → related rows of the target, in Notion's order.
	Links []RelationLinks
}

type RelationLinks struct {
	Row   id.ID
	Pages []id.ID
}

type ImportedRollup struct {
	DatabaseID id.ID
	// The property of static values that the plan made for the Notion rollup.
	StaticPropertyID id.ID
	RollupID         id.ID
	Config           RollupConfig
}

// ImportRelation turns a planned text property (and, for a two-way pair, the one of the target) into a relation
// with its links. It returns whether it changed anything.
func (s *Store) ImportRelation(ctx context.Context, workspaceID, actorID id.ID, relation ImportedRelation,
	requestID string, now timestamp.Millis) (bool, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if exists, err := propertyExists(ctx, tx, relation.Primary.RelationID); err != nil || exists {
		return false, err
	}
	source := relation.Primary.DatabaseID
	primary := Property{ID: relation.Primary.RelationID, Name: relation.Primary.Name, Kind: PropertyKind{
		Type: TypeRelation, Relation: RelationConfig{DatabaseID: relation.TargetID, Limit: RelationNone,
			Primary: true}}}
	if relation.Synced != nil {
		synced := relation.Synced.RelationID
		primary.Kind.Relation.SyncedPropertyID = &synced
	}
	replaced, err := replacePlanned(ctx, tx, workspaceID, relation.Primary, primary, actorID, now)
	if err != nil || !replaced {
		return false, err
	}
	if side := relation.Synced; side != nil {
		primaryID := relation.Primary.RelationID
		synced := Property{ID: side.RelationID, Name: side.Name, Kind: PropertyKind{Type: TypeRelation,
			Relation: RelationConfig{DatabaseID: source, Limit: RelationNone, SyncedPropertyID: &primaryID}}}
		if _, err := replacePlanned(ctx, tx, workspaceID, *side, synced, actorID, now); err != nil {
			return false, err
		}
	}
	for _, link := range relation.Links {
		for position, page := range link.Pages {
			if _, err := tx.ExecContext(ctx, "INSERT INTO page_relations (property_id, page_id, related_page_id, "+
				"workspace_id, position, created_at) SELECT $1, $2, $3, $4, $5, $6 WHERE EXISTS (SELECT 1 FROM pages "+
				"WHERE id = $7 AND parent_id = $8) ON CONFLICT (property_id, page_id, related_page_id) DO NOTHING",
				relation.Primary.RelationID, link.Row, page, workspaceID, int64(position), now, page,
				relation.TargetID); err != nil {
				return false, err
			}
		}
	}
	changed := []id.ID{source}
	if relation.Synced != nil && relation.Synced.DatabaseID != source {
		changed = append(changed, relation.Synced.DatabaseID)
	}
	for _, databaseID := range changed {
		if err := recordWith(ctx, tx, workspaceID, actorID, "database.property_created", databaseID,
			map[string]any{}, requestID, now); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// ImportRollup turns a property of static rollup values into a live rollup when its config checks; otherwise the
// static values stay. It returns whether it changed anything.
func (s *Store) ImportRollup(ctx context.Context, workspaceID, actorID id.ID, rollup ImportedRollup,
	requestID string, now timestamp.Millis) (bool, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if exists, err := propertyExists(ctx, tx, rollup.RollupID); err != nil || exists {
		return false, err
	}
	properties, err := propertiesInTx(ctx, tx, rollup.DatabaseID)
	if err != nil {
		return false, err
	}
	planned := findProperty(properties, rollup.StaticPropertyID)
	if planned == nil {
		return false, nil
	}
	if rollupsCheck(ctx, tx, rollup.DatabaseID, properties, &rollup.Config) != nil {
		return false, nil
	}
	side := ImportedSide{DatabaseID: rollup.DatabaseID, TextPropertyID: planned.ID, RelationID: rollup.RollupID,
		Name: planned.Name}
	live := Property{ID: rollup.RollupID, Name: planned.Name, Kind: PropertyKind{Type: TypeRollup,
		Rollup: rollup.Config}}
	if _, err := replacePlanned(ctx, tx, workspaceID, side, live, actorID, now); err != nil {
		return false, err
	}
	if err := recordWith(ctx, tx, workspaceID, actorID, "database.property_created", rollup.DatabaseID,
		map[string]any{}, requestID, now); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func propertyExists(ctx context.Context, tx *sql.Tx, propertyID id.ID) (bool, error) {
	var count int64
	err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM database_properties WHERE id = $1", propertyID).Scan(&count)
	return count > 0, err
}

// replacePlanned puts property where the planned property side.TextPropertyID is (its place in the property order
// and in every view). The planned property goes, unless some rows keep text in it (side.Outside): then it is
// renamed "<name> (titles)" and holds only that text. It returns false when the planned property is gone or the
// database is full.
func replacePlanned(ctx context.Context, tx *sql.Tx, workspaceID id.ID, side ImportedSide, property Property,
	actorID id.ID, now timestamp.Millis) (bool, error) {
	databaseID := side.DatabaseID
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return false, err
	}
	index := -1
	for i, candidate := range properties {
		if candidate.ID == side.TextPropertyID {
			index = i
			break
		}
	}
	if index < 0 {
		return false, nil
	}
	keep := false
	for _, outside := range side.Outside {
		keep = keep || outside.Text != nil
	}
	if keep && len(properties) >= MaxProperties {
		return false, nil
	}
	planned := properties[index]
	if keep {
		name := takeChars(planned.Name+" (titles)", MaxNameChars)
		if _, err := tx.ExecContext(ctx, "UPDATE database_properties SET name = $1, updated_at = $2 WHERE id = $3",
			name, now, planned.ID); err != nil {
			return false, err
		}
		// A row named twice keeps its last text.
		texts := map[id.ID]*string{}
		for _, outside := range side.Outside {
			texts[outside.Row] = outside.Text
		}
		for row, text := range texts {
			if text != nil {
				err = upsertValue(ctx, tx, workspaceID, row.String(), planned.ID, CellValue{Kind: CellText, Text: *text},
					actorID, now)
			} else {
				err = deleteValue(ctx, tx, row.String(), planned.ID)
			}
			if err != nil {
				return false, err
			}
		}
	} else {
		if _, err := tx.ExecContext(ctx, "DELETE FROM database_properties WHERE id = $1", planned.ID); err != nil {
			return false, err
		}
		properties = append(properties[:index], properties[index+1:]...)
	}
	property.Position = int64(index)
	if err := insertProperty(ctx, tx, workspaceID, databaseID, property, now); err != nil {
		return false, err
	}
	properties = append(properties[:index], append([]Property{property}, properties[index:]...)...)
	if err := renumberRows(ctx, tx, "database_properties", propertiesIDs(properties)); err != nil {
		return false, err
	}
	views, err := rawViews(ctx, tx, databaseID, allViews)
	if err != nil {
		return false, err
	}
	for _, view := range views {
		columns := view.Config.Columns
		at := -1
		for i, column := range columns {
			if column.PropertyID == planned.ID {
				at = i
				break
			}
		}
		switch {
		case at >= 0 && !keep:
			columns[at].PropertyID = property.ID
		case at >= 0:
			column := columns[at]
			column.PropertyID = property.ID
			columns = append(columns[:at], append([]ViewColumn{column}, columns[at:]...)...)
		default:
			columns = append(columns, property.column())
		}
		view.Config.Columns = columns
		view.Config.repair(view.Type, properties)
		if err := writeViewConfig(ctx, tx, view.ID, view.Config, now); err != nil {
			return false, err
		}
	}
	return true, nil
}
