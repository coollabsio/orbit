package databases

// Database data copied with pages: the properties, views, templates and values of a set of pages,
// loaded for a duplicate or a backup and written back under new ids.

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// DatabaseProperty and DatabaseView of a database, keyed by the database's original id.
type databaseProperty struct {
	DatabaseID id.ID
	Property   Property
}

type databaseView struct {
	DatabaseID id.ID
	View       DatabaseView
}

// StoredValue is a page's stored value: (page, property, value_json).
type StoredValue struct {
	PageID     id.ID
	PropertyID id.ID
	ValueJSON  string
}

// DatabaseData is the database data of a set of pages, keyed by their original ids: the properties and views of
// each database, the values of each page, and the templates of the databases.
type DatabaseData struct {
	properties []databaseProperty
	views      []databaseView
	Values     []StoredValue
	templates  []TemplateCopy
}

// LoadDatabaseData is the live data of the databases in databases and the values of the pages in pages.
func LoadDatabaseData(ctx context.Context, tx *sql.Tx, databases []id.ID, pages []id.ID) (DatabaseData, error) {
	var data DatabaseData
	var err error
	if data.templates, err = loadTemplateCopies(ctx, tx, databases); err != nil {
		return DatabaseData{}, err
	}
	for _, databaseID := range databases {
		properties, err := propertiesInTx(ctx, tx, databaseID)
		if err != nil {
			return DatabaseData{}, err
		}
		for _, property := range properties {
			data.properties = append(data.properties, databaseProperty{databaseID, property})
		}
		views, err := rawViews(ctx, tx, databaseID, ownViews)
		if err != nil {
			return DatabaseData{}, err
		}
		for _, view := range views {
			data.views = append(data.views, databaseView{databaseID, view})
		}
	}
	for _, pageID := range pages {
		if err := each(ctx, tx, "SELECT property_id, value_json FROM page_property_values WHERE page_id = $1 "+
			"ORDER BY property_id", []any{pageID}, func(rows *sql.Rows) error {
			value := StoredValue{PageID: pageID}
			var propertyID string
			if err := rows.Scan(&propertyID, &value.ValueJSON); err != nil {
				return err
			}
			var err error
			value.PropertyID, err = parseID(propertyID)
			data.Values = append(data.Values, value)
			return err
		}); err != nil {
			return DatabaseData{}, err
		}
	}
	return data, nil
}

// WriteDatabaseData writes data under the copies in pages (original id → copy id): properties and views get new
// ids, views point at the copied properties, and values move to the copied property. A value of a property that
// was not copied (a duplicated row stays in its database) keeps its property. It returns original property id →
// copy id.
func WriteDatabaseData(ctx context.Context, tx *sql.Tx, workspaceID id.ID, data DatabaseData, pages map[id.ID]id.ID,
	files FileCopies, actorID id.ID, now timestamp.Millis) (map[id.ID]id.ID, error) {
	propertyIDs := make(map[id.ID]id.ID, len(data.properties))
	for _, item := range data.properties {
		propertyIDs[item.Property.ID] = id.New()
	}
	properties := make([]Property, len(data.properties))
	for i, item := range data.properties {
		properties[i] = item.Property
		copy := item.Property
		copy.ID = propertyIDs[item.Property.ID]
		copy.Kind = copiedKind(item.Property.Kind, propertyIDs)
		if err := insertProperty(ctx, tx, workspaceID, pages[item.DatabaseID], copy, now); err != nil {
			return nil, err
		}
	}
	if err := copyLinks(ctx, tx, workspaceID, properties, propertyIDs, pages, now); err != nil {
		return nil, err
	}
	if err := writeTemplateCopies(ctx, tx, workspaceID, data.templates, pages, propertyIDs, now); err != nil {
		return nil, err
	}
	for _, item := range data.views {
		view := item.View
		view.Config.remap(propertyIDs)
		remapDefault(&view.Config, pages)
		view.ID = id.New()
		if err := insertView(ctx, tx, workspaceID, pages[item.DatabaseID], nil, view, now); err != nil {
			return nil, err
		}
	}
	for _, value := range data.Values {
		valueJSON, ok := remapStored(value.ValueJSON, value.PageID, files)
		if !ok {
			continue
		}
		propertyID := value.PropertyID
		if copy, ok := propertyIDs[propertyID]; ok {
			propertyID = copy
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO page_property_values (page_id, property_id, workspace_id, "+
			"value_json, updated_by, updated_at) VALUES ($1, $2, $3, $4, $5, $6)", pages[value.PageID], propertyID,
			workspaceID, valueJSON, actorID, now); err != nil {
			return nil, err
		}
	}
	copies := make([]id.ID, 0, len(pages))
	for _, copy := range pages {
		copies = append(copies, copy)
	}
	if err := RefreshRows(ctx, tx, copies); err != nil {
		return nil, err
	}
	return propertyIDs, nil
}

// RetainFittingValues keeps only the values of pageID that fit databaseID's live properties: the property still
// exists and the stored value parses against its current type (empty ones go too).
func RetainFittingValues(ctx context.Context, tx *sql.Tx, databaseID, pageID id.ID, values []StoredValue) ([]StoredValue,
	error) {
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return nil, err
	}
	kept := values[:0]
	for _, value := range values {
		if value.PageID != pageID {
			kept = append(kept, value)
			continue
		}
		property := findProperty(properties, value.PropertyID)
		// A restored row gets a new number.
		if property == nil || property.Kind.Type == TypeUniqueID {
			continue
		}
		raw, err := decodeStored(value.ValueJSON)
		if err != nil {
			continue
		}
		if parsed, err := parseValue(property.Kind, raw); err == nil && parsed != nil {
			kept = append(kept, value)
		}
	}
	return kept, nil
}

// CopyDatabaseData copies database data for a page duplicate: the properties and views of each database in
// databases and the values of every copied page (pages: original id → copy id). It returns the copied property
// ids (original id → copy id).
func CopyDatabaseData(ctx context.Context, tx *sql.Tx, workspaceID id.ID, databases []id.ID, pages map[id.ID]id.ID,
	files FileCopies, actorID id.ID, now timestamp.Millis) (map[id.ID]id.ID, error) {
	originals := make([]id.ID, 0, len(pages))
	for original := range pages {
		originals = append(originals, original)
	}
	data, err := LoadDatabaseData(ctx, tx, databases, originals)
	if err != nil {
		return nil, err
	}
	return WriteDatabaseData(ctx, tx, workspaceID, data, pages, files, actorID, now)
}
