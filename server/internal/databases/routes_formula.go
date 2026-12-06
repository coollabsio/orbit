package databases

// Formula preview (spec P2/P3 15.10). POST …/databases/{database_id}/formula/preview
// checks an expression and runs it on the first rows; formulas only run on the server (D-P3-3), so this is how
// clients see a formula before they save it.

import (
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

type formulaPreviewBody struct {
	// The expression; prop("…") takes a property name or id.
	Expression string `json:"expression"`
	// The formula property being edited (so it cannot read itself); omitted for a new one.
	PropertyID *string `json:"property_id"`
}

type formulaPreviewQuery struct {
	// The reader's IANA time zone for date functions; default UTC.
	TZ *string `json:"tz"`
}

func (h *routes) previewFormula(c *httpx.Ctx) error {
	var query formulaPreviewQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	var body formulaPreviewBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	scope, ok := ScopeWithTZ(workspaceID, actorID, query.TZ)
	if !ok {
		return httpx.Validation("tz")
	}
	var propertyID *id.ID
	if body.PropertyID != nil {
		parsed, err := id.Parse(*body.PropertyID)
		if err != nil {
			return httpx.Validation("property_id")
		}
		propertyID = &parsed
	}
	preview, err := h.store.PreviewFormula(c.Context(), scope, databaseID, propertyID, body.Expression)
	if err != nil {
		return problem(err)
	}
	return c.OK(preview)
}
