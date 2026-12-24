package orbitimport

import (
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/taskimport"
)

type databaseColumn struct {
	ID     string                 `json:"id"`
	Name   string                 `json:"name"`
	Type   databases.PropertyType `json:"type"`
	Config json.RawMessage        `json:"config"`
}
type databaseCell struct {
	PropertyID string `json:"property_id"`
	Value      any    `json:"value"`
}

// Only accept standalone columns. Never run a button, follow a relation or reuse a file ID from an archive.
func portableColumn(t databases.PropertyType) bool {
	switch t {
	case databases.TypeTitle, databases.TypeText, databases.TypeNumber, databases.TypeSelect,
		databases.TypeMultiSelect, databases.TypeStatus, databases.TypeCheckbox, databases.TypeDate,
		databases.TypePerson, databases.TypeURL, databases.TypeEmail, databases.TypePhone:
		return true
	}
	return false
}

func (s *Service) createDatabasePage(ctx context.Context, r *run, pageID id.ID, input pages.CreatePage, page Page) error {
	now := sourceTime(page.CreatedAt)
	if page.DatabaseColumns != nil {
		props := make([]databases.SchemaProperty, 0, len(page.DatabaseColumns))
		seen := map[string]bool{}
		for _, col := range page.DatabaseColumns {
			if _, err := id.Parse(col.ID); err != nil || seen[col.ID] || !portableColumn(col.Type) {
				return taskimport.ItemFailure("Unsupported database column.")
			}
			seen[col.ID] = true
			props = append(props, databases.SchemaProperty{ID: id.New(), Name: col.Name, Type: col.Type, Config: col.Config})
		}
		schema, _, err := databases.NewDatabaseSchema(props, []databases.SchemaView{{Name: "Table", Type: databases.ViewTable}})
		if err != nil {
			return taskimport.ItemFailure("Invalid database columns.")
		}
		// Reserve mappings before creation so a restart can resolve columns even after a rename.
		for i, col := range page.DatabaseColumns {
			if err := s.recordLink(ctx, r, "database_property/"+pageID.String(), col.ID, props[i].ID); err != nil {
				return err
			}
		}
		_, err = s.pages.CreateDatabaseWithID(ctx, pageID, r.workspaceID, r.userID, input, schema, r.requestID, now)
		return err
	}
	if input.ParentID == nil {
		return taskimport.ItemFailure("The row's database was not imported.")
	}
	parent := *input.ParentID
	// Read the destination IDs again on a retry. The row store checks access and validates every value.
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT l.source_id,p.id,p.type FROM orbit_import_links l "+
		"JOIN database_properties p ON p.workspace_id = l.workspace_id AND p.id = l.orbit_id "+
		"WHERE l.workspace_id = $1 AND l.source_workspace_id = $2 AND l.scope = $3 AND l.kind = $4 AND p.database_id = $5",
		r.workspaceID, r.sourceWorkspaceID, r.linkScope, "database_property/"+parent.String(), parent)
	if err != nil {
		return err
	}
	type column struct {
		id   id.ID
		kind databases.PropertyType
	}
	columns := map[string]column{}
	for rows.Next() {
		var source string
		var col column
		if err := rows.Scan(&source, &col.id, &col.kind); err != nil {
			rows.Close()
			return err
		}
		columns[source] = col
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	row := databases.NewRow{Title: input.Title, Icon: input.Icon}
	for _, cell := range page.DatabaseCells {
		col, ok := columns[cell.PropertyID]
		if !ok || !portableColumn(col.kind) || col.kind == databases.TypeTitle {
			return taskimport.ItemFailure("The row does not match the database columns.")
		}
		value := cell.Value
		if col.kind == databases.TypePerson {
			var people []any
			source, _ := value.([]any)
			for _, raw := range source {
				person, _ := raw.(string)
				if member := r.member(person, nil); member != nil {
					people = append(people, member.String())
				}
			}
			if len(people) == 0 {
				continue
			}
			value = people
		}
		row.Values = append(row.Values, databases.RawValue{PropertyID: col.id, Value: value})
	}
	_, err = databases.NewStore(s.db).CreateRowWithID(ctx, pageID, r.workspaceID, parent, r.userID, row, r.requestID, now)
	if err != nil && !databases.IsUnavailable(err) {
		return taskimport.ItemFailure("Orbit could not restore the database row. Check the column types and values.")
	}
	return err
}
