package databases

// The form view route (spec P3 item 16). POST …/databases/{database_id}/forms/{view_id}/
// submit adds a row from a member's answers. The form's layout is the view's config, changed with the view
// routes.

import (
	"encoding/json"
	"net/http"
	"sort"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

type submitFormBody struct {
	// Answers by property id, in the shape of row values; the title's answer is its text. Leave out (or send null)
	// what the member skipped.
	Answers map[string]json.RawMessage `json:"answers"`
}

func (h *routes) submitForm(c *httpx.Ctx) error {
	var body submitFormBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	if body.Answers == nil {
		return httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request",
			"The request body is not valid for this endpoint.")
	}
	decoded, err := rawValues(body.Answers)
	if err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	viewID, err := childID(c.Path("view_id"), ErrViewNotFound)
	if err != nil {
		return err
	}
	if len(decoded) > MaxProperties {
		return httpx.Validation("answers")
	}
	keys := make([]string, 0, len(decoded))
	for key := range decoded {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	submission := FormSubmission{ViewID: viewID}
	for _, key := range keys {
		propertyID, err := id.Parse(key)
		if err != nil {
			return httpx.Validation("answers").WithDetail("answers." + key)
		}
		submission.Answers = append(submission.Answers, FormAnswer{PropertyID: propertyID, Value: decoded[key]})
	}
	row, err := h.store.SubmitForm(c.Context(), workspaceID, databaseID, actorID, submission, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.Created(row)
}
