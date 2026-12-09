package publicapi

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// Time logged on tasks. POST /tasks/{task}/time-entries is idempotent with an
// Idempotency-Key.

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handleIdempotent(r, "GET "+ws+"/tasks/{task}/time-entries", h.timeEntries)
		h.handleIdempotent(r, "POST "+ws+"/tasks/{task}/time-entries", h.logTime)
		h.handle(r, "PATCH "+ws+"/time-entries/{entry_id}", h.updateTimeEntry)
		h.handle(r, "DELETE "+ws+"/time-entries/{entry_id}", h.deleteTimeEntry)
	})
}

type logTimeBody struct {
	Minutes  uint32  `json:"minutes"`
	WorkedOn *string `json:"worked_on"`
	Note     string  `json:"note" default:""`
	Billable bool    `json:"billable" default:""`
	UserID   *id.ID  `json:"user_id"`
}

type updateTimeEntryBody struct {
	Minutes         *uint32 `json:"minutes"`
	WorkedOn        *string `json:"worked_on"`
	Note            *string `json:"note"`
	Billable        *bool   `json:"billable"`
	UserID          *id.ID  `json:"user_id"`
	ExpectedVersion *uint64 `json:"expected_version"`
}

func (h *routes) timeEntries(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	entries, err := api.TimeEntries(c.Context(), c.Path("task"))
	if err != nil {
		return err
	}
	return c.OK(entries)
}

func (h *routes) logTime(c *httpx.Ctx, p *apitokens.Principal) error {
	var body logTimeBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	entry, err := api.LogTime(c.Context(), c.Path("task"), tasks.NewTimeEntry{UserID: body.UserID,
		Minutes: body.Minutes, WorkedOn: body.WorkedOn, Note: body.Note, Billable: body.Billable})
	if err != nil {
		return err
	}
	return c.Created(entry)
}

func (h *routes) updateTimeEntry(c *httpx.Ctx, p *apitokens.Principal) error {
	entryID, err := pathID(c, "entry_id")
	if err != nil {
		return err
	}
	var body updateTimeEntryBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	entry, err := api.UpdateTimeEntry(c.Context(), entryID, tasks.TimeEntryChanges{UserID: body.UserID,
		Minutes: body.Minutes, WorkedOn: body.WorkedOn, Note: body.Note, Billable: body.Billable},
		body.ExpectedVersion)
	if err != nil {
		return err
	}
	return c.OK(entry)
}

func (h *routes) deleteTimeEntry(c *httpx.Ctx, p *apitokens.Principal) error {
	entryID, err := pathID(c, "entry_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteTimeEntry(c.Context(), entryID); err != nil {
		return err
	}
	return c.NoContent()
}
