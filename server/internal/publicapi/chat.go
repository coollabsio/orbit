package publicapi

// Chat reads and agent replies.

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "GET "+ws+"/chat/conversations", h.conversations)
		h.handle(r, "GET "+ws+"/chat/conversations/{conversation_id}/messages", h.messages)
		h.handle(r, "POST "+ws+"/chat/conversations/{conversation_id}/messages", h.sendMessage)
		h.handle(r, "GET "+ws+"/chat/threads/{message_id}", h.thread)
		h.handle(r, "GET "+ws+"/chat/search", h.searchMessages)
	})
}

type messagesQuery struct {
	Before *id.ID  `json:"before"`
	Limit  *uint64 `json:"limit"`
}

type chatSearchQuery struct {
	Q              string `json:"q" default:""`
	ConversationID *id.ID `json:"conversation_id"`
	AuthorID       *id.ID `json:"author_id"`
	HasFile        bool   `json:"has_file" default:""`
	Cursor         *id.ID `json:"cursor"`
}

func (h *routes) conversations(c *httpx.Ctx, p *apitokens.Principal) error {
	a, err := h.api.Authorize(c.Context(), p, apitokens.ChatRead, c.RequestID())
	if err != nil {
		return err
	}
	items, err := a.Conversations(c.Context())
	if err != nil {
		return err
	}
	return c.OK(List[chat.ConversationRecord]{Items: nonNil(items)})
}

func (h *routes) messages(c *httpx.Ctx, p *apitokens.Principal) error {
	conversation, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	var q messagesQuery
	if err := h.query(c, p, apitokens.ChatRead, &q); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.ChatRead, c.RequestID())
	if err != nil {
		return err
	}
	page, err := a.Messages(c.Context(), conversation, q.Before, limitOf(q.Limit))
	if err != nil {
		return err
	}
	return c.OK(page)
}

func (h *routes) thread(c *httpx.Ctx, p *apitokens.Principal) error {
	message, err := pathID(c, "message_id")
	if err != nil {
		return err
	}
	var q messagesQuery
	if err := h.query(c, p, apitokens.ChatRead, &q); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.ChatRead, c.RequestID())
	if err != nil {
		return err
	}
	page, err := a.Thread(c.Context(), message, q.Before, limitOf(q.Limit))
	if err != nil {
		return err
	}
	return c.OK(page)
}

func (h *routes) searchMessages(c *httpx.Ctx, p *apitokens.Principal) error {
	var q chatSearchQuery
	if err := h.query(c, p, apitokens.ChatRead, &q); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.ChatRead, c.RequestID())
	if err != nil {
		return err
	}
	page, err := a.SearchMessages(c.Context(), chat.SearchInput{Query: q.Q, ConversationID: q.ConversationID,
		AuthorID: q.AuthorID, HasFile: q.HasFile, Cursor: q.Cursor})
	if err != nil {
		return err
	}
	return c.OK(page)
}

func nonNil[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

func (h *routes) sendMessage(c *httpx.Ctx, p *apitokens.Principal) error {
	conversation, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	var input struct {
		Body  string `json:"body"`
		Nonce string `json:"nonce"`
		Root  *id.ID `json:"thread_root_id"`
	}
	if err = h.body(c, p, apitokens.ChatWrite, &input); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.ChatWrite, c.RequestID())
	if err != nil {
		return err
	}
	message, err := a.SendMessage(c.Context(), conversation, input.Body, input.Nonce, input.Root)
	if err != nil {
		return err
	}
	return c.OK(message)
}
