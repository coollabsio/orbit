package publicapi

// trash.go: the task and doc trash (list, read and restore). Items stay in the trash for
// 30 days.

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "GET "+ws+"/tasks/trash", h.taskTrash)
		h.handle(r, "GET "+ws+"/tasks/trash/{task}", h.trashedTask)
		h.handle(r, "POST "+ws+"/tasks/{task}/restore", h.restoreTask)
		h.handle(r, "GET "+ws+"/docs/trash", h.docTrash)
		h.handle(r, "POST "+ws+"/docs/{page_id}/restore", h.restoreDoc)
	})
}

type restoreBody struct {
	ExpectedVersion uint64 `json:"expected_version"`
}

func (h *routes) taskTrash(c *httpx.Ctx, p *apitokens.Principal) error {
	var q pageQuery
	if err := h.query(c, p, apitokens.TasksRead, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	page, err := api.TaskTrash(c.Context(), q.Cursor, limitOf(q.Limit))
	if err != nil {
		return err
	}
	return c.OK(List[tokenapi.TrashedTaskView]{Items: page.Items, NextCursor: page.NextCursor})
}

func (h *routes) trashedTask(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	task, err := api.GetTrashedTask(c.Context(), c.Path("task"))
	if err != nil {
		return err
	}
	return c.OK(task)
}

func (h *routes) restoreTask(c *httpx.Ctx, p *apitokens.Principal) error {
	var body restoreBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	task, err := api.RestoreTask(c.Context(), c.Path("task"), body.ExpectedVersion)
	if err != nil {
		return err
	}
	return c.OK(task)
}

func (h *routes) docTrash(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	trash, err := api.DocTrash(c.Context())
	if err != nil {
		return err
	}
	return c.OK(List[pages.TrashedPage]{Items: trash.Items})
}

func (h *routes) restoreDoc(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body restoreBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	doc, err := api.RestoreDoc(c.Context(), pageID, body.ExpectedVersion)
	if err != nil {
		return err
	}
	return c.OK(doc)
}
