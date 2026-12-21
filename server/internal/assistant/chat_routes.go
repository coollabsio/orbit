package assistant

import (
	"errors"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
)

type chatRoutes struct {
	auth    *session.Authenticator
	answers *Chat
}

// RegisterChat adds what the asker answers in chat: their prompts, approvals and held answers.
func RegisterChat(r *httpx.Router, auth *session.Authenticator, answers *Chat) {
	h := &chatRoutes{auth: auth, answers: answers}
	const base = "/api/v1/workspaces/{workspace_id}/assistant"
	r.Handle("GET "+base+"/chat/prompts", h.prompts)
	r.Handle("POST "+base+"/conversations/{conversation_id}/approval", h.approval)
	r.Handle("POST "+base+"/runs/{run_id}/reply", h.reply)
}

// caller is the member and the path's workspace; guest is true for workspace guests.
func (h *chatRoutes) caller(c *httpx.Ctx) (ws, user id.ID, guest bool, err error) {
	ws, actor, err := memberOf(c, h.auth, h.answers.runner.store.db)
	if err != nil {
		return ws, user, false, err
	}
	return ws, actor.UserID, actor.IsGuest(), nil
}

type chatPrompts struct {
	Prompts []ChatPrompt `json:"prompts"`
}

func (h *chatRoutes) prompts(c *httpx.Ctx) error {
	ws, user, guest, err := h.caller(c)
	if err != nil {
		return err
	}
	where, err := httpx.ParseID(c.R.URL.Query().Get("conversation_id"),
		httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request", "conversation_id is a chat conversation id."))
	if err != nil {
		return err
	}
	if guest {
		return c.OK(chatPrompts{Prompts: []ChatPrompt{}})
	}
	prompts, err := h.answers.Prompts(c.Context(), ws, user, where)
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(chatPrompts{Prompts: prompts})
}

type approvalRequest struct {
	Approved bool `json:"approved"`
}

type approvalResponse struct {
	RunID id.ID `json:"run_id"`
}

// approval approves or denies every call that the caller's conversation waits for.
func (h *chatRoutes) approval(c *httpx.Ctx) error {
	ws, user, guest, err := h.caller(c)
	if err != nil {
		return err
	}
	conv, err := httpx.ParseID(c.Path("conversation_id"), notFound())
	if err != nil || guest {
		return notFound()
	}
	var body approvalRequest
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	run, err := h.answers.runner.AnswerApprovals(c.Context(), ws, user, conv, body.Approved)
	if errors.Is(err, ErrNeedsAssistant) {
		return httpx.NewError(http.StatusConflict, "assistant_answer_in_panel", "Answer in the assistant",
			"The assistant asks a question that is answered in the assistant panel.")
	}
	if err != nil {
		return runError(err)
	}
	h.answers.typeWhile(ws, user, conv, run) // the run goes on: the channel sees Orbit type again
	return c.OK(approvalResponse{RunID: run})
}

type replyRequest struct {
	// "channel" posts the held answer in its thread; "private" sends it to the member's DM with Orbit.
	To string `json:"to"`
}

// reply posts a held answer, or keeps it private.
func (h *chatRoutes) reply(c *httpx.Ctx) error {
	ws, user, guest, err := h.caller(c)
	if err != nil {
		return err
	}
	run, err := httpx.ParseID(c.Path("run_id"), notFound())
	if err != nil || guest {
		return notFound()
	}
	var body replyRequest
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	if body.To != "channel" && body.To != "private" {
		return httpx.NewError(http.StatusUnprocessableEntity, "assistant_reply_invalid", "Choose where the answer goes",
			`to is "channel" or "private".`)
	}
	switch err := h.answers.Reply(c.Context(), ws, user, run, body.To == "channel"); {
	case errors.Is(err, ErrNotFound):
		return notFound()
	case errors.Is(err, ErrReplyUnavailable):
		return httpx.NewError(http.StatusConflict, "assistant_reply_unavailable", "Orbit can no longer post there",
			"You can no longer write in this conversation. Keep the answer private instead.")
	case err != nil:
		return httpx.Internal(err)
	}
	return c.NoContent()
}
