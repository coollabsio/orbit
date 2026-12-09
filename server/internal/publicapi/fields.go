package publicapi

import (
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// custom task fields (#87): the field gallery, a project's fields and a task's values. The
// rules are in tokenapi/fields.go.

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "GET "+ws+"/task-fields", h.taskFields)
		h.handle(r, "POST "+ws+"/task-fields", h.createTaskField)
		h.handle(r, "PATCH "+ws+"/task-fields/{field_id}", h.updateTaskField)
		h.handle(r, "DELETE "+ws+"/task-fields/{field_id}", h.deleteTaskField)
		h.handle(r, "GET "+ws+"/projects/{project_id}/fields", h.projectTaskFields)
		h.handle(r, "PUT "+ws+"/projects/{project_id}/fields", h.setProjectTaskFields)
		h.handle(r, "GET "+ws+"/tasks/{task}/fields", h.taskFieldValues)
		h.handle(r, "PUT "+ws+"/tasks/{task}/fields/{field_id}", h.setTaskFieldValue)
	})
}

// fieldKind is a TaskFieldKind of a body: an unknown kind fails the decode.
type fieldKind tasks.TaskFieldKind

func (k *fieldKind) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	kind, err := tasks.ParseFieldKind(text)
	if err != nil {
		return err
	}
	*k = fieldKind(kind)
	return nil
}

// optionInput is TaskFieldOptionInput as decoded: a nested struct only rejects unknown fields, so a missing or null
// name or color is checked in optionInputs (a bad option rejects the whole body).
type optionInput struct {
	ID    *string `json:"id"`
	Name  *string `json:"name"`
	Color *string `json:"color"`
}

type createTaskFieldBody struct {
	Name    string        `json:"name"`
	Kind    fieldKind     `json:"kind"`
	Options []optionInput `json:"options" default:""`
}

type updateTaskFieldBody struct {
	ExpectedVersion uint64         `json:"expected_version"`
	Name            *string        `json:"name"`
	Options         *[]optionInput `json:"options"`
}

type projectTaskFieldsBody struct {
	FieldIDs []id.ID `json:"field_ids"`
}

type taskFieldValueBody struct {
	Value httpx.Patch[json.RawMessage] `json:"value"`
}

func optionInputs(options []optionInput) ([]tasks.TaskFieldOptionInput, bool) {
	inputs := make([]tasks.TaskFieldOptionInput, 0, len(options))
	for _, option := range options {
		if option.Name == nil || option.Color == nil {
			return nil, false
		}
		inputs = append(inputs, tasks.TaskFieldOptionInput{ID: option.ID, Name: *option.Name, Color: *option.Color})
	}
	return inputs, true
}

func (h *routes) taskFields(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	fields, err := api.TaskFields(c.Context())
	if err != nil {
		return err
	}
	return c.OK(List[tasks.TaskFieldRecord]{Items: fields})
}

func (h *routes) createTaskField(c *httpx.Ctx, p *apitokens.Principal) error {
	var body createTaskFieldBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	options, ok := optionInputs(body.Options)
	if !ok {
		return invalidInput()
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	field, err := api.CreateTaskField(c.Context(), body.Name, tasks.TaskFieldKind(body.Kind), options)
	if err != nil {
		return err
	}
	return c.Created(field)
}

func (h *routes) updateTaskField(c *httpx.Ctx, p *apitokens.Principal) error {
	fieldID, err := pathID(c, "field_id")
	if err != nil {
		return err
	}
	var body updateTaskFieldBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	var options *[]tasks.TaskFieldOptionInput
	if body.Options != nil {
		inputs, ok := optionInputs(*body.Options)
		if !ok {
			return invalidInput()
		}
		options = &inputs
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	field, err := api.UpdateTaskField(c.Context(), fieldID, body.ExpectedVersion, body.Name, options)
	if err != nil {
		return err
	}
	return c.OK(field)
}

func (h *routes) deleteTaskField(c *httpx.Ctx, p *apitokens.Principal) error {
	fieldID, err := pathID(c, "field_id")
	if err != nil {
		return err
	}
	var query expectedVersionQuery
	if err := h.query(c, p, apitokens.TasksWrite, &query); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteTaskField(c.Context(), fieldID, query.ExpectedVersion); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) projectTaskFields(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	fields, err := api.ProjectTaskFields(c.Context(), project)
	if err != nil {
		return err
	}
	return c.OK(List[tasks.TaskFieldRecord]{Items: fields})
}

func (h *routes) setProjectTaskFields(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	var body projectTaskFieldsBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	fields, err := api.SetProjectTaskFields(c.Context(), project, body.FieldIDs)
	if err != nil {
		return err
	}
	return c.OK(List[tasks.TaskFieldRecord]{Items: fields})
}

func (h *routes) taskFieldValues(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	values, err := api.TaskFieldValues(c.Context(), c.Path("task"))
	if err != nil {
		return err
	}
	return c.OK(List[tasks.TaskFieldValue]{Items: values})
}

func (h *routes) setTaskFieldValue(c *httpx.Ctx, p *apitokens.Principal) error {
	fieldID, err := pathID(c, "field_id")
	if err != nil {
		return err
	}
	var body taskFieldValueBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	if !body.Value.Set {
		return invalidInput()
	}
	var value any
	if body.Value.Value != nil {
		parsed, err := doc.Parse(*body.Value.Value)
		if err != nil {
			return invalidInput()
		}
		value = parsed
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	values, err := api.SetTaskFieldValue(c.Context(), c.Path("task"), fieldID, value)
	if err != nil {
		return err
	}
	return c.OK(List[tasks.TaskFieldValue]{Items: values})
}
