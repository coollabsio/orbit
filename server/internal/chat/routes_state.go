package chat

// routes_state.go: the caller's read state: cursors, notify level, favorites and thread
// follows.

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/httpx"
)

type stateBody struct {
	Notify   *NotifyLevel `json:"notify"`
	Favorite *bool        `json:"favorite"`
}

type followBody struct {
	Following bool `json:"following"`
}

// conversationCursorBody and threadCursorBody are nested: a missing or null id is a 400, checked in the
// handler.
type conversationCursorBody struct {
	ConversationID    *bodyString `json:"conversation_id"`
	LastReadMessageID *string     `json:"last_read_message_id"`
}

type threadCursorBody struct {
	RootID          *bodyString `json:"root_id"`
	LastReadReplyID *string     `json:"last_read_reply_id"`
}

// restoreBody is the read cursors to put back: the states and threads that read-all returned.
type restoreBody struct {
	States  []conversationCursorBody `json:"states"`
	Threads []threadCursorBody       `json:"threads"`
}

// listStates is the caller's state in every conversation it is a member of.
func (h *routes) listStates(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	list, err := h.store.ListStates(c.Context(), k.workspaceID, k.actorID)
	return read(c, list, err)
}

func (h *routes) updateState(c *httpx.Ctx) error {
	var body stateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	conversationID, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	update := StateUpdate{Notify: body.Notify, Favorite: body.Favorite}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[ConversationStateRecord], error) {
		return h.store.UpdateState(ctx, k.workspaceID, k.actorID, conversationID, update)
	})
	return err
}

// readConversation reads the conversation up to its newest message.
func (h *routes) readConversation(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	conversationID, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[ConversationStateRecord], error) {
		return h.store.MarkRead(ctx, k.workspaceID, k.actorID, conversationID)
	})
	return err
}

// markUnread moves the read cursor to just before the message. For a thread reply the thread's cursor moves and
// the caller follows the thread.
func (h *routes) markUnread(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	messageID, err := pathID(c, "message_id")
	if err != nil {
		return err
	}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[ConversationStateRecord], error) {
		return h.store.MarkUnread(ctx, k.workspaceID, k.actorID, messageID)
	})
	return err
}

func (h *routes) readThread(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	rootID, err := pathID(c, "root_id")
	if err != nil {
		return err
	}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[ThreadStateRecord], error) {
		return h.store.MarkThreadRead(ctx, k.workspaceID, k.actorID, rootID)
	})
	return err
}

// followThread: following starts from now: older replies do not turn unread.
func (h *routes) followThread(c *httpx.Ctx) error {
	var body followBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	rootID, err := pathID(c, "root_id")
	if err != nil {
		return err
	}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[ThreadStateRecord], error) {
		return h.store.SetThreadFollow(ctx, k.workspaceID, k.actorID, rootID, body.Following)
	})
	return err
}

// readAll reads every conversation and followed thread. result holds the states as they were, for read-restore.
func (h *routes) readAll(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[ReadSnapshot], error) {
		return h.store.MarkAllRead(ctx, k.workspaceID, k.actorID)
	})
	return err
}

// restoreRead puts read cursors back and counts again from them: the undo of read-all.
func (h *routes) restoreRead(c *httpx.Ctx) error {
	var body restoreBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	for _, cursor := range body.States {
		if cursor.ConversationID == nil {
			return httpx.NewError(400, "invalid_request", "Invalid request",
				"The request body is not valid for this endpoint.")
		}
	}
	for _, cursor := range body.Threads {
		if cursor.RootID == nil {
			return httpx.NewError(400, "invalid_request", "Invalid request",
				"The request body is not valid for this endpoint.")
		}
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	states := make([]ConversationCursor, 0, len(body.States))
	for _, cursor := range body.States {
		conversationID, err := bodyID(string(*cursor.ConversationID), "states")
		if err != nil {
			return err
		}
		last, err := optionalBodyID(cursor.LastReadMessageID, "states")
		if err != nil {
			return err
		}
		states = append(states, ConversationCursor{ConversationID: conversationID, LastReadMessageID: last})
	}
	threads := make([]ThreadCursor, 0, len(body.Threads))
	for _, cursor := range body.Threads {
		rootID, err := bodyID(string(*cursor.RootID), "threads")
		if err != nil {
			return err
		}
		last, err := optionalBodyID(cursor.LastReadReplyID, "threads")
		if err != nil {
			return err
		}
		threads = append(threads, ThreadCursor{RootID: rootID, LastReadReplyID: last})
	}
	return writeEvents(c, h, k, func(ctx context.Context) (*Written[struct{}], error) {
		return h.store.RestoreRead(ctx, k.workspaceID, k.actorID, states, threads)
	})
}
