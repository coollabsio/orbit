package databases

// CSV imports into a new or an existing database.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// importColumnBody is ImportColumnBody: name and target are required, other fields are refused. Target is untagged:
// {"property_id": id}, {"new": type} or "skip".
type importColumnBody struct {
	Name   string
	Target importTargetBody
}

type importTargetBody struct {
	propertyID *string
	newType    *PropertyType
}

func (b *importColumnBody) UnmarshalJSON(data []byte) error {
	var column struct {
		Name   string          `json:"name"`
		Target json.RawMessage `json:"target"`
	}
	if err := httpx.DecodeStrict(data, &column); err != nil {
		return err
	}
	b.Name = column.Name
	return b.Target.parse(column.Target)
}

func (t *importTargetBody) parse(data []byte) error {
	var property struct {
		PropertyID string `json:"property_id"`
	}
	if httpx.DecodeStrict(data, &property) == nil {
		t.propertyID = &property.PropertyID
		return nil
	}
	var create struct {
		New PropertyType `json:"new"`
	}
	if httpx.DecodeStrict(data, &create) == nil {
		t.newType = &create.New
		return nil
	}
	var skip string
	if json.Unmarshal(data, &skip) == nil && skip == "skip" {
		return nil
	}
	return errors.New("data did not match any variant of untagged enum ImportTargetBody")
}

// csvRows is a list of rows of strings: a null row or cell is an error, not an empty one.
type csvRows [][]string

func (r *csvRows) UnmarshalJSON(data []byte) error {
	var rows []json.RawMessage
	if err := json.Unmarshal(data, &rows); err != nil {
		return err
	}
	if rows == nil {
		return errors.New("rows is null")
	}
	out := make([][]string, len(rows))
	for i, raw := range rows {
		var cells []json.RawMessage
		if err := json.Unmarshal(raw, &cells); err != nil {
			return err
		}
		if cells == nil {
			return fmt.Errorf("row %d is null", i)
		}
		out[i] = make([]string, len(cells))
		for j, cell := range cells {
			if !bytes.HasPrefix(bytes.TrimSpace(cell), []byte(`"`)) {
				return fmt.Errorf("cell %d of row %d is not a string", j, i)
			}
			if err := json.Unmarshal(cell, &out[i][j]); err != nil {
				return err
			}
		}
	}
	*r = out
	return nil
}

// importColumns is columns(): at most MaxImportColumns, property ids parsed, names bounded.
func importColumns(input []importColumnBody) ([]ImportColumn, error) {
	if len(input) > MaxImportColumns {
		return nil, httpx.Validation("columns")
	}
	out := make([]ImportColumn, len(input))
	for index, column := range input {
		switch {
		case column.Target.propertyID != nil:
			propertyID, err := id.Parse(*column.Target.propertyID)
			if err != nil {
				return nil, httpx.Validation("columns").WithDetail(fmt.Sprintf("columns[%d].target", index))
			}
			out[index].Target.Property = &propertyID
		case column.Target.newType != nil:
			out[index].Target.NewType = *column.Target.newType
		default:
			out[index].Target.Skip = true
		}
		name, err := httpx.Bounded(column.Name, MaxNameChars*4, MaxNameChars*16, "columns")
		if err != nil {
			return nil, err
		}
		out[index].Name = name
	}
	return out, nil
}

type importIntoBody struct {
	Columns []importColumnBody `json:"columns"`
	Rows    csvRows            `json:"rows"`
	DryRun  bool               `json:"dry_run" default:""`
}

func (h *routes) importIntoDatabase(c *httpx.Ctx) error {
	var body importIntoBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	columns, err := importColumns(body.Columns)
	if err != nil {
		return err
	}
	result, err := h.store.ImportCSV(c.Context(), workspaceID, databaseID, actorID,
		CsvImport{Columns: columns, Rows: body.Rows}, body.DryRun, c.RequestID(), timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.OK(result)
}

type importNewBody struct {
	ParentID    *string            `json:"parent_id"`
	TeamspaceID *string            `json:"teamspace_id"`
	Private     *bool              `json:"private"`
	Title       string             `json:"title" default:""`
	Position    *int64             `json:"position"`
	TitleColumn uint64             `json:"title_column"`
	Columns     []importColumnBody `json:"columns"`
	Rows        csvRows            `json:"rows"`
	DryRun      bool               `json:"dry_run" default:""`
}

// csvDatabase is CsvDatabaseResponse: database is null on a dry run.
type csvDatabase struct {
	Database any          `json:"database"`
	Result   ImportResult `json:"result"`
}

func (h *routes) importNewDatabase(c *httpx.Ctx) error {
	var body importNewBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	session, err := h.auth.Require(c)
	if err != nil {
		return err
	}
	workspaceID, err := id.Parse(c.Path("workspace_id"))
	if err != nil {
		return hooks.PageNotFound()
	}
	actorID := session.User.ID
	columns, err := importColumns(body.Columns)
	if err != nil {
		return err
	}
	if body.TitleColumn >= uint64(len(columns)) {
		return httpx.Validation("title_column")
	}
	columns[body.TitleColumn].Target = ImportTarget{NewType: TypeTitle}
	page, err := hooks.PrepareCSVDatabasePage(hooks.CSVDatabasePage{ParentID: body.ParentID,
		TeamspaceID: body.TeamspaceID, Private: body.Private, Title: body.Title, Position: body.Position})
	if err != nil {
		return err
	}
	schema, result, err := h.store.CSVSchema(c.Context(), workspaceID, actorID,
		CsvImport{Columns: columns, Rows: body.Rows})
	if err != nil {
		return problem(err)
	}
	if body.DryRun {
		return c.OK(csvDatabase{Result: result})
	}
	record, err := hooks.CreateCSVDatabasePage(c.Context(), h.store.db, workspaceID, actorID, page, schema,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return err
	}
	return c.Created(csvDatabase{Database: record, Result: result})
}
