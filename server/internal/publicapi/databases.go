package publicapi

// databases.go: docs database endpoints under /docs/{page_id}, where the page is a
// database.

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "GET "+ws+"/docs/{page_id}/database", h.database)
		h.handle(r, "POST "+ws+"/docs/{page_id}/database/query", h.queryDatabase)
		h.handle(r, "POST "+ws+"/docs/{page_id}/database/properties", h.createProperty)
		h.handle(r, "PATCH "+ws+"/docs/{page_id}/database/properties/{property}", h.updateProperty)
		h.handle(r, "DELETE "+ws+"/docs/{page_id}/database/properties/{property}", h.deleteProperty)
		h.handle(r, "POST "+ws+"/docs/{page_id}/rows", h.createRow)
		h.handle(r, "POST "+ws+"/docs/{page_id}/rows/trash", h.trashRows)
		h.handle(r, "PATCH "+ws+"/docs/{page_id}/rows/{row_id}", h.updateRow)
	})
}

type queryDatabaseBody struct {
	Filter any     `json:"filter" default:""`
	Sorts  any     `json:"sorts" default:""`
	ViewID *id.ID  `json:"view_id"`
	Limit  *uint64 `json:"limit"`
	Cursor *string `json:"cursor"`
	TZ     *string `json:"tz"`
}

type createRowBody struct {
	Title      string         `json:"title" default:""`
	Values     map[string]any `json:"values" default:""`
	Markdown   string         `json:"markdown" default:""`
	TemplateID *id.ID         `json:"template_id"`
}

type updateRowBody struct {
	Values map[string]any `json:"values" default:""`
	Title  *string        `json:"title"`
}

type trashRowsBody struct {
	RowIDs []id.ID `json:"row_ids"`
}

type trashedRows struct {
	Trashed uint64 `json:"trashed"`
}

type createPropertyBody struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Config   any    `json:"config" default:""`
	Position *int64 `json:"position"`
}

type updatePropertyBody struct {
	Name       *string `json:"name"`
	Type       *string `json:"type"`
	Config     any     `json:"config" default:""`
	AddOptions []any   `json:"add_options" default:""`
	Position   *int64  `json:"position"`
	DryRun     bool    `json:"dry_run" default:""`
}

func (h *routes) database(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	database, err := api.GetDatabase(c.Context(), pageID)
	if err != nil {
		return err
	}
	return c.OK(database)
}

func (h *routes) queryDatabase(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body queryDatabaseBody
	if err := h.body(c, p, apitokens.DocsRead, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	query := databases.AgentQuery{Filter: body.Filter, Sorts: body.Sorts, ViewID: body.ViewID, Cursor: body.Cursor,
		TZ: body.TZ}
	if body.Limit != nil {
		limit := clampInt(*body.Limit)
		query.Limit = &limit
	}
	page, err := api.QueryDatabase(c.Context(), pageID, query)
	if err != nil {
		return err
	}
	return c.OK(page)
}

func (h *routes) createRow(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body createRowBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	row, err := api.CreateDatabaseRow(c.Context(), pageID, tokenapi.NewDatabaseRow{
		Title: body.Title, Values: body.Values, Markdown: body.Markdown, TemplateID: body.TemplateID,
	})
	if err != nil {
		return err
	}
	return c.Created(row)
}

func (h *routes) updateRow(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	rowID, err := pathID(c, "row_id")
	if err != nil {
		return err
	}
	var body updateRowBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	row, err := api.UpdateDatabaseRow(c.Context(), pageID, rowID, tokenapi.DatabaseRowPatch{
		Title: body.Title, Values: body.Values,
	})
	if err != nil {
		return err
	}
	return c.OK(row)
}

func (h *routes) trashRows(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body trashRowsBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	trashed, err := api.TrashDatabaseRows(c.Context(), pageID, body.RowIDs)
	if err != nil {
		return err
	}
	return c.OK(trashedRows{Trashed: trashed})
}

func (h *routes) createProperty(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body createPropertyBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	property, err := api.CreateDatabaseProperty(c.Context(), pageID, body.Name, body.Type, body.Config,
		body.Position)
	if err != nil {
		return err
	}
	return c.Created(property)
}

func (h *routes) updateProperty(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body updatePropertyBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	addOptions := body.AddOptions
	if addOptions == nil {
		addOptions = []any{}
	}
	update, err := api.UpdateDatabaseProperty(c.Context(), pageID, c.Path("property"), databases.AgentPropertyChanges{
		Name: body.Name, Type: body.Type, Config: body.Config, AddOptions: addOptions, Position: body.Position,
		DryRun: body.DryRun,
	})
	if err != nil {
		return err
	}
	return c.OK(update)
}

func (h *routes) deleteProperty(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	if _, err := api.DeleteDatabaseProperty(c.Context(), pageID, c.Path("property")); err != nil {
		return err
	}
	return c.NoContent()
}

// clampInt is a usize as an int (a usize above the int range cannot be a valid limit anyway).
func clampInt(value uint64) int {
	const maxInt = int(^uint(0) >> 1)
	if value > uint64(maxInt) {
		return maxInt
	}
	return int(value)
}
