package databases

// The schema a new database starts with: its properties, views and imported rows.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// SchemaProperty is a property of a DatabaseSchema, with a caller-chosen id.
type SchemaProperty struct {
	ID   id.ID
	Name string
	Type PropertyType
	// Config as clients send it (config of POST …/properties).
	Config json.RawMessage
}

// SchemaView is a view of a DatabaseSchema. Empty columns show every property.
type SchemaView struct {
	Name   string
	Type   ViewType
	Config ViewConfig
}

// DatabaseSchema is the properties and views a new database starts with, checked by the same rules as the
// property and view routes.
type DatabaseSchema struct {
	properties []Property
	views      []DatabaseView
	// rows to create with the database (a CSV import).
	rows *ImportRows
}

// RowCount is the rows created with the database.
func (s *DatabaseSchema) RowCount() int {
	if s == nil || s.rows == nil {
		return 0
	}
	return s.rows.Len()
}

// withPrefix renames a field error: field becomes prefix + field.
func withPrefix(err error, prefix string) error {
	var invalid *InvalidError
	if errors.As(err, &invalid) {
		return fieldError(prefix + invalid.Field)
	}
	return err
}

// NewDatabaseSchema checks names, configs, limits and exactly one title property. Filter rules that do not fit
// their property are dropped (a view of another app can hold rules Orbit has no operator for); the int counts
// them. Errors name the field path.
func NewDatabaseSchema(properties []SchemaProperty, views []SchemaView) (*DatabaseSchema, int, error) {
	if len(properties) == 0 || len(properties) > MaxProperties {
		return nil, 0, fieldError("properties")
	}
	if len(views) == 0 || len(views) > MaxViews {
		return nil, 0, fieldError("views")
	}
	ids := map[id.ID]bool{}
	schema := &DatabaseSchema{}
	titles := 0
	for index, input := range properties {
		path := fmt.Sprintf("properties[%d]", index)
		name := strings.TrimSpace(input.Name)
		if name == "" || utf8.RuneCountInString(name) > MaxNameChars {
			return nil, 0, fieldError(path + ".name")
		}
		if ids[input.ID] {
			return nil, 0, fieldError(path + ".id")
		}
		ids[input.ID] = true
		kind, err := ParseKind(input.Type, input.Config)
		if err != nil {
			return nil, 0, withPrefix(err, path+".")
		}
		if kind.Type == TypeTitle {
			titles++
		}
		schema.properties = append(schema.properties, Property{ID: input.ID, Name: name, Kind: kind,
			Position: int64(index)})
	}
	if titles != 1 {
		return nil, 0, fieldError("properties")
	}
	dropped := 0
	for index, input := range views {
		name := strings.TrimSpace(input.Name)
		if name == "" || utf8.RuneCountInString(name) > MaxNameChars {
			return nil, 0, fieldError(fmt.Sprintf("views[%d].name", index))
		}
		config := input.Config
		if len(config.Columns) == 0 {
			config.Columns = configForProperties(schema.properties).Columns
		}
		dropped += config.dropUnfitRules(schema.properties)
		if err := config.Validate(input.Type, schema.properties); err != nil {
			return nil, 0, withPrefix(err, fmt.Sprintf("views[%d].", index))
		}
		schema.views = append(schema.views, DatabaseView{ID: id.New(), Name: name, Type: input.Type, Config: config,
			Position: int64(index)})
	}
	return schema, dropped, nil
}

// starterSchema is a new database's schema: a "Name" title, a "Tags" multi-select and one "Table" view.
func starterSchema() *DatabaseSchema {
	properties := []Property{
		{ID: id.New(), Name: "Name", Kind: PropertyKind{Type: TypeTitle}, Position: 0},
		{ID: id.New(), Name: "Tags", Kind: PropertyKind{Type: TypeMultiSelect, Options: []StatusOption{}}, Position: 1},
	}
	return &DatabaseSchema{properties: properties, views: []DatabaseView{{ID: id.New(), Name: "Table",
		Type: ViewTable, Config: configForProperties(properties), Position: 0}}}
}

// InsertSchema writes the starter schema of a new database page (POST /pages, insert_schema with None).
func InsertSchema(ctx context.Context, tx *sql.Tx, workspaceID, databaseID id.ID, teamspaceID *id.ID, actorID id.ID,
	now timestamp.Millis) error {
	return InsertSchemaOf(ctx, tx, workspaceID, databaseID, teamspaceID, actorID, nil, now)
}

// InsertSchemaWith writes a new database's schema; nil is the starter schema.
func InsertSchemaWith(ctx context.Context, tx *sql.Tx, workspaceID, databaseID id.ID, space pageSpace, actorID id.ID,
	schema *DatabaseSchema, now timestamp.Millis) error {
	if schema == nil {
		schema = starterSchema()
	}
	for _, property := range schema.properties {
		if err := insertProperty(ctx, tx, workspaceID, databaseID, property, now); err != nil {
			return err
		}
	}
	for _, view := range schema.views {
		if err := insertView(ctx, tx, workspaceID, databaseID, nil, view, now); err != nil {
			return err
		}
	}
	return nil
}

// InsertSchemaRows writes the rows of schema (a database created from a CSV) after the commit that made the
// database page, RowsPerTransaction rows per workspace transaction: in teamspaceID, or in actorID's private space
// when nil. A failure part way keeps the rows written so far.
func InsertSchemaRows(ctx context.Context, database *db.Database, workspaceID, databaseID id.ID, teamspaceID *id.ID,
	actorID id.ID, schema *DatabaseSchema, now timestamp.Millis) error {
	if schema == nil || schema.rows == nil || len(schema.rows.rows) == 0 {
		return nil
	}
	space := pageSpace{teamspace: teamspaceID}
	if teamspaceID == nil {
		space = pageSpace{owner: &actorID}
	}
	batches := NewWriteBatches(database, workspaceID, nil)
	defer batches.Rollback()
	if err := insertImportRows(ctx, batches, workspaceID, databaseID, space, actorID, schema.rows, nil, false,
		now); err != nil {
		return err
	}
	tx, err := batches.Finish(ctx)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// InsertSchemaOf writes schema (properties and views; InsertSchemaRows writes the rows) for the new database databaseID: in teamspaceID, or
// in actorID's private space when nil (insert_schema with a schema, for a database created from a CSV).
func InsertSchemaOf(ctx context.Context, tx *sql.Tx, workspaceID, databaseID id.ID, teamspaceID *id.ID, actorID id.ID,
	schema *DatabaseSchema, now timestamp.Millis) error {
	space := pageSpace{teamspace: teamspaceID}
	if teamspaceID == nil {
		space = pageSpace{owner: &actorID}
	}
	return InsertSchemaWith(ctx, tx, workspaceID, databaseID, space, actorID, schema, now)
}
