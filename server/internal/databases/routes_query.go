package databases

// POST …/query and GET …/rows/{row_id}: the rows of a database, a page or one at a time.

import (
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/httpx"
)

// queryBody is what POST …/query pages through.
type queryBody struct {
	// The view whose filter and sorts apply (a view of link_id when it is set). Without it and config, all rows
	// in manual order.
	ViewID *string `json:"view_id"`
	// An unsaved view config that replaces the view's saved one for this request.
	Config *json.RawMessage `json:"config"`
	Search *string          `json:"search"`
	Group  *groupBody       `json:"group"`
	Range  *rangeBody       `json:"range"`
	// Calendar and timeline: only the rows that the view cannot place. Not with range.
	Undated *bool   `json:"undated"`
	Cursor  *string `json:"cursor"`
	// 1 to 200 rows; default 100.
	Limit  *int    `json:"limit"`
	TZ     *string `json:"tz"`
	LinkID *string `json:"link_id"`
}

// groupBody is one column of a board (key: an option id, a user id, or null for "No <property>"), or one lane of
// it (lane, as key; omitted: every lane).
type groupBody struct {
	Key  httpx.Patch[string] `json:"key"`
	Lane httpx.Patch[string] `json:"lane"`
}

type rangeBody struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func (h *routes) queryRows(c *httpx.Ctx) error {
	var body queryBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	if body.Group != nil && !body.Group.Key.Set {
		return invalidRequest()
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	input := ViewQuery{Cursor: body.Cursor, Limit: body.Limit, Undated: body.Undated != nil && *body.Undated}
	if input.Link, err = linkID(body.LinkID); err != nil {
		return err
	}
	if body.ViewID != nil {
		viewID, err := childID(*body.ViewID, ErrViewNotFound)
		if err != nil {
			return err
		}
		input.ViewID = &viewID
	}
	scope, ok := ScopeWithTZ(workspaceID, actorID, body.TZ)
	if !ok {
		return httpx.Validation("tz")
	}
	if input.Config, err = viewConfig(body.Config); err != nil {
		return err
	}
	if body.Search != nil {
		input.Search = *body.Search
	}
	if body.Group != nil {
		input.Group = &BoardPick{Key: body.Group.Key.Value, InLane: body.Group.Lane.Set, Lane: body.Group.Lane.Value}
	}
	if body.Range != nil {
		input.Range = &DayRange{From: body.Range.From, To: body.Range.To}
	}
	page, err := h.store.QueryView(c.Context(), scope, databaseID, input)
	if err != nil {
		return problem(err)
	}
	return c.OK(page)
}

func (h *routes) getRow(c *httpx.Ctx) error {
	var query linkQuery
	if err := c.DecodeQuery(&query); err != nil {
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
	link, err := linkID(query.Link)
	if err != nil {
		return err
	}
	scope, ok := ScopeWithTZ(workspaceID, actorID, query.TZ)
	if !ok {
		return httpx.Validation("tz")
	}
	row, err := h.store.GetRow(c.Context(), scope, databaseID, rowID, link)
	if err != nil {
		return problem(err)
	}
	return c.OK(row)
}
