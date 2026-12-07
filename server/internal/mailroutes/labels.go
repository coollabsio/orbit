package mailroutes

// Mail labels of the workspace: members list them, owners and admins change them.

import (
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	addRoutes(
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/labels", handler: (*handlers).listMailLabels},
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/labels", handler: (*handlers).createMailLabel},
		route{pattern: "PATCH /api/v1/workspaces/{workspace_id}/mail/labels/{label_id}",
			handler: (*handlers).updateMailLabel},
		route{pattern: "DELETE /api/v1/workspaces/{workspace_id}/mail/labels/{label_id}",
			handler: (*handlers).deleteMailLabel},
	)
}

// mailLabel is MailLabel.
type mailLabel struct {
	ID   id.ID  `json:"id"`
	Name string `json:"name"`
	// #rrggbb, lower case.
	Color     string           `json:"color"`
	CreatedAt timestamp.Millis `json:"created_at"`
	UpdatedAt timestamp.Millis `json:"updated_at"`
}

// labelView is labels::view (other route files use it for the labels of a thread).
func labelView(label *mailstore.Label) mailLabel {
	return mailLabel{ID: label.ID, Name: label.Name, Color: label.Color, CreatedAt: label.CreatedAt,
		UpdatedAt: label.UpdatedAt}
}

type createMailLabelBody struct {
	Name  string `json:"name"`
	Color string `json:"color"`
}

type updateMailLabelBody struct {
	Name  *string `json:"name"`
	Color *string `json:"color"`
}

// listMailLabels is the mail labels of the workspace by name, for any member.
func (h *handlers) listMailLabels(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	labels, err := h.Mail.ListLabels(c.Context(), call.WorkspaceID, call.ActorID)
	if err != nil {
		return problem(err)
	}
	views := []mailLabel{}
	for index := range labels {
		views = append(views, labelView(&labels[index]))
	}
	return c.OK(views)
}

func (h *handlers) createMailLabel(c *httpx.Ctx) error {
	var body createMailLabelBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	label, err := h.Mail.CreateLabel(c.Context(), call.WorkspaceID, call.ActorID, body.Name, body.Color,
		call.RequestID)
	if err != nil {
		return problem(err)
	}
	return c.Created(labelView(label))
}

// updateMailLabel renames a label or changes its color.
func (h *handlers) updateMailLabel(c *httpx.Ctx) error {
	var body updateMailLabelBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	labelID, err := pathID(c, "label_id")
	if err != nil {
		return err
	}
	label, err := h.Mail.UpdateLabel(c.Context(), call.WorkspaceID, call.ActorID, labelID, body.Name, body.Color,
		call.RequestID)
	if err != nil {
		return problem(err)
	}
	return c.OK(labelView(label))
}

// deleteMailLabel deletes a label; threads lose it.
func (h *handlers) deleteMailLabel(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	labelID, err := pathID(c, "label_id")
	if err != nil {
		return err
	}
	if err := h.Mail.DeleteLabel(c.Context(), call.WorkspaceID, call.ActorID, labelID, call.RequestID); err != nil {
		return problem(err)
	}
	return c.NoContent()
}
