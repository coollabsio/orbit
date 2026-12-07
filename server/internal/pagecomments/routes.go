package pagecomments

import (
	"errors"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

// bodyLimit: a comment body is small; this also bounds the quote.
const bodyLimit = 128 * 1024

const base = "/api/v1/workspaces/{workspace_id}/pages/{page_id}/threads"

type routes struct {
	auth  *session.Authenticator
	store *Store
}

// Register mounts the page comment routes (page_comment_router). A hidden page answers exactly like an unknown
// id (404 page_not_found).
func Register(r *httpx.Router, auth *session.Authenticator, store *Store) {
	h := &routes{auth: auth, store: store}
	r.Handle("GET "+base, h.list)
	r.Handle("POST "+base, h.createThread)
	r.Handle("DELETE "+base+"/{thread_id}", h.deleteThread)
	r.Handle("POST "+base+"/{thread_id}/comments", h.createComment)
	r.Handle("PATCH "+base+"/{thread_id}/comments/{comment_id}", h.updateComment)
	r.Handle("DELETE "+base+"/{thread_id}/comments/{comment_id}", h.deleteComment)
	r.Handle("POST "+base+"/{thread_id}/resolve", func(c *httpx.Ctx) error { return h.setResolved(c, true) })
	r.Handle("POST "+base+"/{thread_id}/reopen", func(c *httpx.Ctx) error { return h.setResolved(c, false) })
}

type createThreadBody struct {
	// The first comment: BlockNote blocks of the comment editor.
	Body any `json:"body"`
	// The selected text the thread is about (trimmed, at most 1000 characters are kept).
	Quote string `json:"quote" default:""`
}

type commentBody struct {
	Body any `json:"body"`
}

func decode(c *httpx.Ctx, dst any) error {
	c.R.Body = http.MaxBytesReader(c.W, c.R.Body, bodyLimit)
	return c.DecodeJSON(dst)
}

func (h *routes) list(c *httpx.Ctx) error {
	workspaceID, pageID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	list, err := h.store.Threads(c.Context(), workspaceID, pageID, actorID)
	if err != nil {
		return problem(err)
	}
	return c.OK(list)
}

func (h *routes) createThread(c *httpx.Ctx) error {
	var body createThreadBody
	if err := decode(c, &body); err != nil {
		return err
	}
	workspaceID, pageID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	comment, err := ParseBody(body.Body)
	if err != nil {
		return problem(err)
	}
	thread, err := h.store.CreateThread(c.Context(), workspaceID, pageID, actorID, comment, body.Quote,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.Created(thread)
}

func (h *routes) deleteThread(c *httpx.Ctx) error {
	workspaceID, pageID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	threadID, err := child(c, "thread_id")
	if err != nil {
		return err
	}
	if err := h.store.DeleteThread(c.Context(), workspaceID, pageID, threadID, actorID, c.RequestID(),
		timestamp.Now()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

func (h *routes) createComment(c *httpx.Ctx) error {
	var body commentBody
	if err := decode(c, &body); err != nil {
		return err
	}
	workspaceID, pageID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	threadID, err := child(c, "thread_id")
	if err != nil {
		return err
	}
	parsed, err := ParseBody(body.Body)
	if err != nil {
		return problem(err)
	}
	comment, err := h.store.AddComment(c.Context(), workspaceID, pageID, threadID, actorID, parsed, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.Created(comment)
}

func (h *routes) updateComment(c *httpx.Ctx) error {
	var body commentBody
	if err := decode(c, &body); err != nil {
		return err
	}
	workspaceID, pageID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	threadID, err := child(c, "thread_id")
	if err != nil {
		return err
	}
	commentID, err := child(c, "comment_id")
	if err != nil {
		return err
	}
	parsed, err := ParseBody(body.Body)
	if err != nil {
		return problem(err)
	}
	comment, err := h.store.UpdateComment(c.Context(), workspaceID, pageID, threadID, commentID, actorID, parsed,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.OK(comment)
}

func (h *routes) deleteComment(c *httpx.Ctx) error {
	workspaceID, pageID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	threadID, err := child(c, "thread_id")
	if err != nil {
		return err
	}
	commentID, err := child(c, "comment_id")
	if err != nil {
		return err
	}
	if err := h.store.DeleteComment(c.Context(), workspaceID, pageID, threadID, commentID, actorID, c.RequestID(),
		timestamp.Now()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

func (h *routes) setResolved(c *httpx.Ctx, resolved bool) error {
	workspaceID, pageID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	threadID, err := child(c, "thread_id")
	if err != nil {
		return err
	}
	thread, err := h.store.SetResolved(c.Context(), workspaceID, pageID, threadID, actorID, resolved, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.OK(thread)
}

// scope authenticates and parses the workspace and page ids (unparseable ids name no page).
func (h *routes) scope(c *httpx.Ctx) (workspaceID, pageID, actorID id.ID, err error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return
	}
	if workspaceID, err = httpx.ParseID(c.Path("workspace_id"), pages.NotFound()); err != nil {
		return
	}
	pageID, err = httpx.ParseID(c.Path("page_id"), pages.NotFound())
	return workspaceID, pageID, s.User.ID, err
}

// child is an unparseable thread or comment id. The repository checks the page first for valid ids, so
// answering page_not_found here keeps hidden pages indistinguishable.
func child(c *httpx.Ctx, name string) (id.ID, error) {
	return httpx.ParseID(c.Path(name), pages.NotFound())
}

func problem(err error) error {
	var invalid *InvalidError
	switch {
	case errors.Is(err, ErrPageNotFound):
		return pages.NotFound()
	case errors.Is(err, ErrNotFound):
		return httpx.NewError(http.StatusNotFound, "page_comment_not_found", "Comment not found",
			"The requested thread or comment was not found.")
	case errors.Is(err, ErrForbidden):
		return httpx.NewError(http.StatusForbidden, "page_comment_forbidden", "Comment action forbidden",
			"Only the author may edit or delete this comment or thread.")
	case errors.Is(err, ErrThreadHasReplies):
		return httpx.NewError(http.StatusConflict, "page_thread_has_replies", "Thread has replies",
			"Others have replied in this thread. Delete your own comments instead, or ask an admin to delete the thread.")
	case errors.As(err, &invalid):
		return httpx.Validation(invalid.Field)
	}
	return httpx.Internal(err)
}
