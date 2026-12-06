package publicapi

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// project setup writes: a project's name and color, its statuses and its labels.

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "PATCH "+ws+"/projects/{project_id}", h.updateProject)
		h.handle(r, "POST "+ws+"/projects/{project_id}/statuses", h.createStatus)
		h.handle(r, "PATCH "+ws+"/projects/{project_id}/statuses/{status_id}", h.updateStatus)
		h.handle(r, "POST "+ws+"/projects/{project_id}/labels", h.createLabel)
		h.handle(r, "PATCH "+ws+"/projects/{project_id}/labels/{label_id}", h.updateLabel)
	})
}

type updateProjectBody struct {
	ExpectedVersion uint64  `json:"expected_version"`
	Name            *string `json:"name"`
	Color           *string `json:"color"`
}

type createStatusBody struct {
	Name        string  `json:"name"`
	Category    string  `json:"category"`
	Color       *string `json:"color"`
	Description *string `json:"description"`
	Position    *int64  `json:"position"`
}

type updateStatusBody struct {
	ExpectedVersion uint64  `json:"expected_version"`
	Name            *string `json:"name"`
	Category        *string `json:"category"`
	Color           *string `json:"color"`
	Description     *string `json:"description"`
	Position        *int64  `json:"position"`
}

type createLabelBody struct {
	Name  string  `json:"name"`
	Color *string `json:"color"`
}

type updateLabelBody struct {
	ExpectedVersion uint64  `json:"expected_version"`
	Name            *string `json:"name"`
	Color           *string `json:"color"`
}

func (h *routes) updateProject(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	var body updateProjectBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	record, err := api.UpdateProject(c.Context(), project, body.ExpectedVersion, body.Name, body.Color)
	if err != nil {
		return err
	}
	return c.OK(projectOut(record))
}

func (h *routes) createStatus(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	var body createStatusBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	status, err := api.CreateStatus(c.Context(), project, tokenapi.StatusPatch{Name: &body.Name,
		Category: &body.Category, Color: body.Color, Description: body.Description, Position: body.Position})
	if err != nil {
		return err
	}
	return c.Created(statusOut(status))
}

func (h *routes) updateStatus(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	statusID, err := pathID(c, "status_id")
	if err != nil {
		return err
	}
	var body updateStatusBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	status, err := api.UpdateStatus(c.Context(), project, statusID, body.ExpectedVersion, tokenapi.StatusPatch{
		Name: body.Name, Category: body.Category, Color: body.Color, Description: body.Description,
		Position: body.Position})
	if err != nil {
		return err
	}
	return c.OK(statusOut(status))
}

func (h *routes) createLabel(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	var body createLabelBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	label, err := api.CreateLabel(c.Context(), project, body.Name, body.Color)
	if err != nil {
		return err
	}
	return c.Created(labelOut(label))
}

func (h *routes) updateLabel(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	labelID, err := pathID(c, "label_id")
	if err != nil {
		return err
	}
	var body updateLabelBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	label, err := api.UpdateLabel(c.Context(), project, labelID, body.ExpectedVersion, body.Name, body.Color)
	if err != nil {
		return err
	}
	return c.OK(labelOut(label))
}
