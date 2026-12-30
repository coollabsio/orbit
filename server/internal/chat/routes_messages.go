package chat

// routes_messages.go: messages, threads, reactions and pins.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/klipy"
	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// messageQuery: at most one of before, after and around. Without one: the newest page.
type messageQuery struct {
	// Messages older than this message id.
	Before *string `json:"before"`
	// Messages newer than this message id.
	After *string `json:"after"`
	// A window with this message in the middle.
	Around *string `json:"around"`
	// 1–100; default 50.
	Limit *uint64 `json:"limit"`
}

func (q *messageQuery) cursor() (MessageCursor, error) {
	given := 0
	for _, value := range []*string{q.Before, q.After, q.Around} {
		if value != nil {
			given++
		}
	}
	if given > 1 {
		return MessageCursor{}, problem(invalid("cursor"))
	}
	cursor := MessageCursor{Limit: q.Limit}
	var err error
	if cursor.Before, err = optionalBodyID(q.Before, "cursor"); err != nil {
		return MessageCursor{}, err
	}
	if cursor.After, err = optionalBodyID(q.After, "cursor"); err != nil {
		return MessageCursor{}, err
	}
	if cursor.Around, err = optionalBodyID(q.Around, "cursor"); err != nil {
		return MessageCursor{}, err
	}
	return cursor, nil
}

type sendBody struct {
	// Markdown source, at most the message limit (Admin → Limits).
	Body string `json:"body"`
	// The root message, for a thread reply.
	ThreadRootID *string `json:"thread_root_id"`
	// The message this one quotes (an inline reply): a message of the same conversation.
	ReplyToID *string `json:"reply_to_id"`
	// A thread reply that also shows in the conversation.
	AlsoInChannel bool `json:"also_in_channel" default:""`
	// Files the caller uploaded for this message (at most 10).
	FileIDs []bodyString `json:"file_ids" default:""`
	// A custom sticker of the workspace.
	StickerID *string `json:"sticker_id"`
	// A GIF or sticker from KLIPY (an item of GET …/chat/klipy/{catalog}). With media the body may be empty; it
	// cannot go with sticker_id or file_ids.
	Media *mediaBody `json:"media"`
	// Made by the caller (1–64 bytes). A send that is tried again with the same nonce returns the first message.
	Nonce string `json:"nonce"`
}

// mediaKind is ChatMediaKind in a request: gif or sticker.
type mediaKind klipy.Kind

func (k *mediaKind) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	kind, ok := klipy.ParseKind(value)
	if !ok {
		return fmt.Errorf("unknown variant %s", data)
	}
	*k = mediaKind(kind)
	return nil
}

// mediaBody is a GIF or sticker from KLIPY: the full image of a KlipyItem, its kind and title.
type mediaBody struct {
	Kind mediaKind `json:"kind"`
	// An https URL on klipy.com or one of its subdomains, at most 2048 bytes.
	URL string `json:"url"`
	// 1–4096.
	Width int64 `json:"width"`
	// 1–4096.
	Height int64 `json:"height"`
	// At most 200 characters; may be empty.
	Title string `json:"title" default:""`
}

// UnmarshalJSON refuses a missing or null kind, url, width or height, and an unknown field.
func (m *mediaBody) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, name := range []string{"kind", "url", "width", "height"} {
		if raw, ok := fields[name]; !ok || string(bytes.TrimSpace(raw)) == "null" {
			return fmt.Errorf("missing field `%s`", name)
		}
	}
	type plain mediaBody
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode((*plain)(m)); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("trailing data")
	}
	return nil
}

type forwardBody struct {
	// Where the copy goes: a conversation the caller can write to.
	ConversationID string `json:"conversation_id"`
	Nonce          string `json:"nonce"`
}

type editBody struct {
	Body string `json:"body"`
}

type pinBody struct {
	Pinned bool `json:"pinned"`
}

// listMessages is the main list of a conversation: root messages, system rows and "also in channel" replies.
func (h *routes) listMessages(c *httpx.Ctx) error {
	var query messageQuery
	if err := c.DecodeQuery(&query); err != nil {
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
	cursor, err := query.cursor()
	if err != nil {
		return err
	}
	page, err := h.store.ListMessages(c.Context(), k.workspaceID, k.actorID, conversationID, cursor)
	return read(c, page, err)
}

func (h *routes) sendMessage(c *httpx.Ctx) error {
	var body sendBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	input := SendInput{Body: body.Body, AlsoInChannel: body.AlsoInChannel, Nonce: body.Nonce}
	if input.ConversationID, err = pathID(c, "conversation_id"); err != nil {
		return err
	}
	if input.ThreadRootID, err = optionalBodyID(body.ThreadRootID, "thread_root_id"); err != nil {
		return err
	}
	if input.ReplyToID, err = optionalBodyID(body.ReplyToID, "reply_to_id"); err != nil {
		return err
	}
	if input.FileIDs, err = bodyIDs(body.FileIDs, "file_ids"); err != nil {
		return err
	}
	if input.StickerID, err = optionalBodyID(body.StickerID, "sticker_id"); err != nil {
		return err
	}
	if m := body.Media; m != nil {
		input.Media = &MediaInput{Kind: klipy.Kind(m.Kind), URL: m.URL, Width: m.Width, Height: m.Height, Title: m.Title}
	}
	input.Online = h.hub.Online(k.workspaceID)
	written, err := write(c, h, k, func(ctx context.Context) (*Written[MessageRecord], error) {
		return h.store.SendMessage(ctx, k.workspaceID, k.actorID, input)
	})
	if written != nil {
		PushChatMessage(h.store.db, &written.Value)
		sendMessageEvents(h, k.workspaceID, &written.Value)
	}
	return err
}

// forwardMessage sends a copy of a message the caller can read to the main list of another conversation (or the
// same one), as the caller's own message.
func (h *routes) forwardMessage(c *httpx.Ctx) error {
	var body forwardBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	input := ForwardInput{Nonce: body.Nonce}
	if input.MessageID, err = pathID(c, "message_id"); err != nil {
		return err
	}
	if input.ConversationID, err = bodyID(body.ConversationID, "conversation_id"); err != nil {
		return err
	}
	written, err := write(c, h, k, func(ctx context.Context) (*Written[MessageRecord], error) {
		return h.store.ForwardMessage(ctx, k.workspaceID, k.actorID, input)
	})
	if written != nil {
		PushChatMessage(h.store.db, &written.Value)
	}
	return err
}

// messageWrite is a write on one message of the path that answers with the message.
func (h *routes) messageWrite(c *httpx.Ctx, run func(context.Context, call, id.ID) (*Written[MessageRecord], error)) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	messageID, err := pathID(c, "message_id")
	if err != nil {
		return err
	}
	_, err = write(c, h, k, func(ctx context.Context) (*Written[MessageRecord], error) {
		return run(ctx, k, messageID)
	})
	return err
}

func (h *routes) editMessage(c *httpx.Ctx) error {
	var body editBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	return h.messageWrite(c, func(ctx context.Context, k call, messageID id.ID) (*Written[MessageRecord], error) {
		return h.store.EditMessage(ctx, k.workspaceID, k.actorID, messageID, body.Body)
	})
}

// deleteMessage: a root that has replies stays in the list with an empty body; every other message is removed.
func (h *routes) deleteMessage(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	messageID, err := pathID(c, "message_id")
	if err != nil {
		return err
	}
	return writeEvents(c, h, k, func(ctx context.Context) (*Written[struct{}], error) {
		return h.store.DeleteMessage(ctx, k.workspaceID, k.actorID, messageID)
	})
}

func (h *routes) addReaction(c *httpx.Ctx) error {
	emoji := c.Path("emoji")
	return h.messageWrite(c, func(ctx context.Context, k call, messageID id.ID) (*Written[MessageRecord], error) {
		return h.store.SetReaction(ctx, k.workspaceID, k.actorID, messageID, emoji, true)
	})
}

func (h *routes) removeReaction(c *httpx.Ctx) error {
	emoji := c.Path("emoji")
	return h.messageWrite(c, func(ctx context.Context, k call, messageID id.ID) (*Written[MessageRecord], error) {
		return h.store.SetReaction(ctx, k.workspaceID, k.actorID, messageID, emoji, false)
	})
}

// pinMessage: pinning adds a system row to the conversation.
func (h *routes) pinMessage(c *httpx.Ctx) error {
	var body pinBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	return h.messageWrite(c, func(ctx context.Context, k call, messageID id.ID) (*Written[MessageRecord], error) {
		return h.store.SetPinned(ctx, k.workspaceID, k.actorID, messageID, body.Pinned)
	})
}

// listPins is the pinned messages, newest message first (at most 100).
func (h *routes) listPins(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	conversationID, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	list, err := h.store.ListPins(c.Context(), k.workspaceID, k.actorID, conversationID)
	return read(c, list, err)
}

// listThreads is the root messages that have replies, newest reply first (at most 100).
func (h *routes) listThreads(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	conversationID, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	list, err := h.store.ListThreads(c.Context(), k.workspaceID, k.actorID, conversationID)
	return read(c, list, err)
}

// listFollowedThreads is the threads the caller follows: unread first, then newest reply first (at most 200).
func (h *routes) listFollowedThreads(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	list, err := h.store.ListFollowedThreads(c.Context(), k.workspaceID, k.actorID)
	return read(c, list, err)
}

// listUnreadThreads is the threads with unread replies, followed or not, in the conversations the caller is a
// member of and has not muted: newest reply first (at most 200).
func (h *routes) listUnreadThreads(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	list, err := h.store.ListUnreadThreads(c.Context(), k.workspaceID, k.actorID)
	return read(c, list, err)
}

// getThread is a root message, a page of its replies and the caller's state in the thread.
func (h *routes) getThread(c *httpx.Ctx) error {
	var query messageQuery
	if err := c.DecodeQuery(&query); err != nil {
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
	cursor, err := query.cursor()
	if err != nil {
		return err
	}
	page, err := h.store.GetThread(c.Context(), k.workspaceID, k.actorID, rootID, cursor)
	return read(c, page, err)
}

type searchQuery struct {
	// Every word must match; the last one matches as a prefix. May be empty with a filter.
	Query string `json:"query" default:""`
	// Only this conversation.
	ConversationID *string `json:"conversation_id"`
	// Only messages of this member.
	AuthorID *string `json:"author_id"`
	// Only messages with a file.
	HasFile bool `json:"has_file" default:""`
	// The cursor of the page before.
	Cursor *string `json:"cursor"`
	// Most relevant first (one page, no cursor) instead of newest first.
	Relevant bool `json:"relevant" default:""`
}

// search is the messages in the conversations the caller can read, newest first, 20 for each page.
func (h *routes) search(c *httpx.Ctx) error {
	var query searchQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	input := SearchInput{Query: query.Query, HasFile: query.HasFile, Relevant: query.Relevant}
	if input.ConversationID, err = optionalBodyID(query.ConversationID, "conversation_id"); err != nil {
		return err
	}
	if input.AuthorID, err = optionalBodyID(query.AuthorID, "author_id"); err != nil {
		return err
	}
	if input.Cursor, err = optionalBodyID(query.Cursor, "cursor"); err != nil {
		return err
	}
	page, err := h.store.SearchMessages(c.Context(), k.workspaceID, k.actorID, input)
	return read(c, page, err)
}

// SendAgentMessage uses the same membership checks and live updates as the chat composer.
func (s *Store) SendAgentMessage(ctx context.Context, workspaceID, actorID id.ID, input SendInput) (MessageRecord, error) {
	h := &routes{store: s, hub: live.Of(s.db)}
	input.Online = h.hub.Online(workspaceID)
	written, _, err := publish(ctx, h, workspaceID, actorID, func(ctx context.Context) (*Written[MessageRecord], error) {
		return s.SendMessage(ctx, workspaceID, actorID, input)
	})
	if err != nil {
		return MessageRecord{}, err
	}
	// A nonce replay only echoes the original message to its author.
	if written.Counted != nil || written.Replied != nil {
		PushChatMessage(s.db, &written.Value)
	}
	return written.Value, nil
}
