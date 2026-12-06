package databases

// Row template routes (spec P2 item 5). A template's title, icon, body and values
// are edited through the page routes and PATCH …/rows/{template_id}/values, so its editor is the row page.

import (
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

type createTemplateBody struct {
	Name      string  `json:"name"`
	FromRowID *string `json:"from_row_id"`
}

type updateTemplateBody struct {
	Name     *string `json:"name"`
	Position *int64  `json:"position"`
}

func (h *routes) createTemplate(c *httpx.Ctx) error {
	var body createTemplateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	var input NewTemplate
	if body.FromRowID != nil {
		from, err := id.Parse(*body.FromRowID)
		if err != nil {
			return httpx.Validation("from_row_id")
		}
		input.From = &from
	}
	if input.Name, err = validName(body.Name); err != nil {
		return err
	}
	template, err := h.store.CreateTemplate(c.Context(), workspaceID, databaseID, actorID, input, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.Created(template)
}

func (h *routes) updateTemplate(c *httpx.Ctx) error {
	var body updateTemplateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	templateID, err := childID(c.Path("template_id"), ErrTemplateNotFound)
	if err != nil {
		return err
	}
	var changes TemplateChanges
	if body.Name != nil {
		name, err := validName(*body.Name)
		if err != nil {
			return err
		}
		changes.Name = &name
	}
	if body.Position != nil {
		position, err := validPosition(*body.Position)
		if err != nil {
			return err
		}
		changes.Position = &position
	}
	template, err := h.store.UpdateTemplate(c.Context(), workspaceID, databaseID, templateID, actorID, changes,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.OK(template)
}

func (h *routes) deleteTemplate(c *httpx.Ctx) error {
	workspaceID, databaseID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	templateID, err := childID(c.Path("template_id"), ErrTemplateNotFound)
	if err != nil {
		return err
	}
	if err := h.store.DeleteTemplate(c.Context(), workspaceID, databaseID, templateID, actorID, c.RequestID(),
		timestamp.Now()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}
