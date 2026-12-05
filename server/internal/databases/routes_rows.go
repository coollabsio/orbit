package databases

// Rows.

import (
	"encoding/json"
	"net/http"
	"sort"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

type createRowBody struct {
	Title string  `json:"title" default:""`
	Icon  *string `json:"icon"`
	// Values by property id, as in PATCH …/rows/{row_id}/values.
	Values map[string]json.RawMessage `json:"values" default:""`
	// Omitted: the row goes last. null: first. Otherwise right after that row.
	AfterRowID httpx.Patch[string] `json:"after_row_id"`
	TemplateID *string             `json:"template_id"`
	Today      *string             `json:"today"`
}

func invalidRequest() error {
	return httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request",
		"The request body is not valid for this endpoint.")
}

// rawValues decodes the Values of a body field (a JSON value each).
func rawValues(input map[string]json.RawMessage) (map[string]any, error) {
	out := make(map[string]any, len(input))
	for key, raw := range input {
		var value any
		if err := jsonx.Decode(raw, &value); err != nil {
			return nil, invalidRequest()
		}
		out[key] = value
	}
	return out, nil
}

// values is the values of a request in property id order: at most 100, keys property ids.
func values(input map[string]any) ([]RawValue, error) {
	if len(input) > MaxCellItems {
		return nil, httpx.Validation("values")
	}
	keys := make([]string, 0, len(input))
	for key := range input {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]RawValue, 0, len(keys))
	for _, key := range keys {
		propertyID, err := id.Parse(key)
		if err != nil {
			return nil, httpx.Validation("values").WithDetail("values." + key)
		}
		out = append(out, RawValue{PropertyID: propertyID, Value: input[key]})
	}
	return out, nil
}

func (h *routes) createRow(c *httpx.Ctx) error {
	var body createRowBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	decoded, err := rawValues(body.Values)
	if err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	var placement RowPlacement
	switch {
	case !body.AfterRowID.Set:
	case body.AfterRowID.Value == nil:
		placement.First = true
	default:
		after, err := id.Parse(*body.AfterRowID.Value)
		if err != nil {
			return httpx.Validation("after_row_id")
		}
		placement.After = &after
	}
	title, err := httpx.Bounded(body.Title, 500, 2000, "title")
	if err != nil {
		return err
	}
	input := NewRow{Title: title, Placement: placement}
	if body.Icon != nil {
		icon, err := httpx.Bounded(*body.Icon, 64, 256, "icon")
		if err != nil {
			return err
		}
		input.Icon = &icon
	}
	if input.Values, err = values(decoded); err != nil {
		return err
	}
	var row DatabaseRow
	if body.TemplateID != nil {
		templateID, err := id.Parse(*body.TemplateID)
		if err != nil {
			return httpx.Validation("template_id")
		}
		row, err = h.store.CreateRowFromTemplate(c.Context(), workspaceID, databaseID, actorID, input, templateID,
			body.Today, c.RequestID(), timestamp.Now())
		if err != nil {
			return problem(err)
		}
	} else {
		row, err = h.store.CreateRow(c.Context(), workspaceID, databaseID, actorID, input, c.RequestID(),
			timestamp.Now())
		if err != nil {
			return problem(err)
		}
	}
	return c.Created(row)
}

func (h *routes) updateRowValues(c *httpx.Ctx) error {
	body, err := c.DecodeJSONObject()
	if err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	rowID, err := childID(c.Path("row_id"), ErrNotFound)
	if err != nil {
		return err
	}
	input, err := values(body)
	if err != nil {
		return err
	}
	row, err := h.store.UpdateValues(c.Context(), workspaceID, databaseID, rowID, actorID, input, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.OK(row)
}

type trashRowsBody struct {
	RowIDs []string `json:"row_ids"`
}

func (h *routes) trashRows(c *httpx.Ctx) error {
	var body trashRowsBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	if len(body.RowIDs) == 0 || len(body.RowIDs) > MaxTrashRows {
		return httpx.Validation("row_ids")
	}
	rowIDs := make([]id.ID, len(body.RowIDs))
	for i, text := range body.RowIDs {
		if rowIDs[i], err = id.Parse(text); err != nil {
			return httpx.Validation("row_ids")
		}
	}
	if err := h.store.TrashRows(c.Context(), workspaceID, databaseID, actorID, rowIDs, c.RequestID(),
		timestamp.Now()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

type moveRowBody struct {
	// Required: null moves the row first; otherwise right after that row.
	AfterRowID httpx.Patch[string]        `json:"after_row_id"`
	Values     map[string]json.RawMessage `json:"values" default:""`
}

func (h *routes) moveRow(c *httpx.Ctx) error {
	var body moveRowBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	if !body.AfterRowID.Set {
		return invalidRequest()
	}
	decoded, err := rawValues(body.Values)
	if err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	rowID, err := childID(c.Path("row_id"), ErrNotFound)
	if err != nil {
		return err
	}
	var after *id.ID
	if body.AfterRowID.Value != nil {
		parsed, err := id.Parse(*body.AfterRowID.Value)
		if err != nil {
			return httpx.Validation("after_row_id")
		}
		after = &parsed
	}
	input, err := values(decoded)
	if err != nil {
		return err
	}
	row, err := h.store.MoveRow(c.Context(), workspaceID, databaseID, rowID, actorID, after, input, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.OK(row)
}
