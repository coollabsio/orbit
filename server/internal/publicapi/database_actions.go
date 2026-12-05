package publicapi

// database_actions.go: database row moves, row templates and formula previews
// under /docs/{page_id}, where the page is a database.

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "POST "+ws+"/docs/{page_id}/rows/{row_id}/move", h.moveRow)
		h.handle(r, "POST "+ws+"/docs/{page_id}/database/templates", h.createTemplate)
		h.handle(r, "PATCH "+ws+"/docs/{page_id}/database/templates/{template_id}", h.updateTemplate)
		h.handle(r, "DELETE "+ws+"/docs/{page_id}/database/templates/{template_id}", h.deleteTemplate)
		h.handle(r, "POST "+ws+"/docs/{page_id}/database/formula/preview", h.previewFormula)
	})
}

type moveRowBody struct {
	AfterRowID *id.ID         `json:"after_row_id"`
	Values     map[string]any `json:"values" default:""`
}

type createTemplateBody struct {
	Name      string `json:"name"`
	FromRowID *id.ID `json:"from_row_id"`
}

type updateTemplateBody struct {
	Name     *string `json:"name"`
	Position *int64  `json:"position"`
}

type previewFormulaBody struct {
	Expression string  `json:"expression"`
	PropertyID *id.ID  `json:"property_id"`
	TZ         *string `json:"tz"`
}

func (h *routes) moveRow(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	rowID, err := pathID(c, "row_id")
	if err != nil {
		return err
	}
	var body moveRowBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	row, err := api.MoveDatabaseRow(c.Context(), pageID, rowID, body.AfterRowID, body.Values)
	if err != nil {
		return err
	}
	return c.OK(row)
}

func (h *routes) createTemplate(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body createTemplateBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	template, err := api.CreateDatabaseTemplate(c.Context(), pageID, body.Name, body.FromRowID)
	if err != nil {
		return err
	}
	return c.Created(template)
}

func (h *routes) updateTemplate(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	templateID, err := pathID(c, "template_id")
	if err != nil {
		return err
	}
	var body updateTemplateBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	template, err := api.UpdateDatabaseTemplate(c.Context(), pageID, templateID, body.Name, body.Position)
	if err != nil {
		return err
	}
	return c.OK(template)
}

func (h *routes) deleteTemplate(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	templateID, err := pathID(c, "template_id")
	if err != nil {
		return err
	}
	if !p.Allows(apitokens.DocsWrite) {
		return tokenapi.ErrMissingScope
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteDatabaseTemplate(c.Context(), pageID, templateID); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) previewFormula(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body previewFormulaBody
	if err := h.body(c, p, apitokens.DocsRead, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	preview, err := api.PreviewDatabaseFormula(c.Context(), pageID, body.Expression, body.PropertyID, body.TZ)
	if err != nil {
		return err
	}
	return c.OK(preview)
}
