package publicapi

// comments.go: task comment edits and doc comments. Edits and deletes act as the
// token's user, so a service-account token gets 404.

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "PATCH "+ws+"/tasks/{task}/comments/{comment_id}", h.updateComment)
		h.handle(r, "DELETE "+ws+"/tasks/{task}/comments/{comment_id}", h.deleteComment)
		h.handle(r, "GET "+ws+"/docs/{page_id}/comments", h.docComments)
		h.handle(r, "POST "+ws+"/docs/{page_id}/comments", h.createDocComment)
	})
}

type updateCommentBody struct {
	ExpectedVersion uint64 `json:"expected_version"`
	Body            string `json:"body"`
}

type createDocCommentBody struct {
	Body     string  `json:"body"`
	ThreadID *id.ID  `json:"thread_id"`
	Quote    *string `json:"quote"`
}

func (h *routes) updateComment(c *httpx.Ctx, p *apitokens.Principal) error {
	commentID, err := pathID(c, "comment_id")
	if err != nil {
		return err
	}
	var body updateCommentBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	comment, err := api.UpdateComment(c.Context(), c.Path("task"), commentID, body.ExpectedVersion, body.Body)
	if err != nil {
		return err
	}
	return c.OK(commentOut(comment))
}

func (h *routes) deleteComment(c *httpx.Ctx, p *apitokens.Principal) error {
	commentID, err := pathID(c, "comment_id")
	if err != nil {
		return err
	}
	var q expectedVersionQuery
	if err := h.query(c, p, apitokens.TasksWrite, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteComment(c.Context(), c.Path("task"), commentID, q.ExpectedVersion); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) docComments(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	threads, err := api.DocComments(c.Context(), pageID)
	if err != nil {
		return err
	}
	return c.OK(List[tokenapi.DocThread]{Items: threads})
}

func (h *routes) createDocComment(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body createDocCommentBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	comment, err := api.CreateDocComment(c.Context(), pageID, body.ThreadID, body.Quote, body.Body)
	if err != nil {
		return err
	}
	return c.Created(comment)
}
