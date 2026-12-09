package databases

// Database data copied with pages: the properties, views, templates and values of a set of pages,
// loaded for a duplicate or a backup and written back under new ids.

import (
	"context"
	"database/sql"
	"slices"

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
	propertyIDs, err := WriteDatabaseSchema(ctx, tx, workspaceID, data, pages, now)
	if err != nil {
		return nil, err
	}
	return propertyIDs, WriteRowValues(ctx, tx, workspaceID, data, data.Values, pages, propertyIDs, files, actorID, now)
}

// WriteDatabaseSchema is the schema part of WriteDatabaseData: the properties, templates and views of the
// databases of data under their copies in pages. It returns original property id → copy id.
func WriteDatabaseSchema(ctx context.Context, tx *sql.Tx, workspaceID id.ID, data DatabaseData,
	pages map[id.ID]id.ID, now timestamp.Millis) (map[id.ID]id.ID, error) {
	propertyIDs := make(map[id.ID]id.ID, len(data.properties))
	for _, item := range data.properties {
		propertyIDs[item.Property.ID] = id.New()
	}
	for _, item := range data.properties {
		copy := item.Property
		copy.ID = propertyIDs[item.Property.ID]
		copy.Kind = copiedKind(item.Property.Kind, propertyIDs)
		if err := insertProperty(ctx, tx, workspaceID, pages[item.DatabaseID], copy, now); err != nil {
			return nil, err
		}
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
	return propertyIDs, nil
}

// WriteRowValues is the row part of WriteDatabaseData for the copies in pages (a batch of a large write): the
// relation links of the copied pages under the copied properties of data, values (of pages in pages) under
// propertyIDs, and the search text of the copied rows.
func WriteRowValues(ctx context.Context, tx *sql.Tx, workspaceID id.ID, data DatabaseData, values []StoredValue,
	pages map[id.ID]id.ID, propertyIDs map[id.ID]id.ID, files FileCopies, actorID id.ID, now timestamp.Millis) error {
	properties := make([]Property, len(data.properties))
	for i, item := range data.properties {
		properties[i] = item.Property
	}
	if err := copyLinks(ctx, tx, workspaceID, properties, propertyIDs, pages, now); err != nil {
		return err
	}
	copied := make([]StoredValue, 0, len(values))
	for _, value := range values {
		copy, ok := pages[value.PageID]
		if !ok {
			continue
		}
		valueJSON, ok := remapStored(value.ValueJSON, value.PageID, files)
		if !ok {
			continue
		}
		propertyID := value.PropertyID
		if mapped, ok := propertyIDs[propertyID]; ok {
			propertyID = mapped
		}
		copied = append(copied, StoredValue{PageID: copy, PropertyID: propertyID, ValueJSON: valueJSON})
	}
	if err := insertStoredValues(ctx, tx, workspaceID, actorID, now, copied); err != nil {
		return err
	}
	copies := make([]id.ID, 0, len(pages))
	for _, copy := range pages {
		copies = append(copies, copy)
	}
	return RefreshRows(ctx, tx, copies)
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

// RowsInto names rows copied into a copy of their database made before (a batch of a large duplicate):
// Properties maps the database's properties to the copy's.
type RowsInto struct {
	DatabaseID id.ID
	Properties map[id.ID]id.ID
}

// CopyDatabaseData copies database data for a page duplicate: the properties and views of each database in
// databases and the values of every copied page (pages: original id → copy id). With into, the copied rows of that
// database get their values and relation links under the copy's properties, and values of other properties are
// left out. It returns the copied property ids (original id → copy id).
func CopyDatabaseData(ctx context.Context, tx *sql.Tx, workspaceID id.ID, databases []id.ID, pages map[id.ID]id.ID,
	into *RowsInto, files FileCopies, actorID id.ID, now timestamp.Millis) (map[id.ID]id.ID, error) {
	originals := make([]id.ID, 0, len(pages))
	for original := range pages {
		originals = append(originals, original)
	}
	data, err := LoadDatabaseData(ctx, tx, databases, originals)
	if err != nil {
		return nil, err
	}
	if into == nil {
		return WriteDatabaseData(ctx, tx, workspaceID, data, pages, files, actorID, now)
	}
	ours := map[id.ID]bool{}
	for _, item := range data.properties {
		ours[item.Property.ID] = true
	}
	data.Values = slices.DeleteFunc(data.Values, func(value StoredValue) bool {
		_, copied := into.Properties[value.PropertyID]
		return !copied && !ours[value.PropertyID]
	})
	propertyIDs, err := WriteDatabaseSchema(ctx, tx, workspaceID, data, pages, now)
	if err != nil {
		return nil, err
	}
	for original, copy := range into.Properties {
		propertyIDs[original] = copy
	}
	if err := WriteRowValues(ctx, tx, workspaceID, data, data.Values, pages, propertyIDs, files, actorID,
		now); err != nil {
		return nil, err
	}
	properties, err := propertiesInTx(ctx, tx, into.DatabaseID)
	if err != nil {
		return nil, err
	}
	return propertyIDs, copyLinks(ctx, tx, workspaceID, properties, into.Properties, pages, now)
}
