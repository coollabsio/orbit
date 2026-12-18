// Package chat is repositories/chat and chat_routes: channels, direct messages, threads, reactions, pins and
// each member's read state, and the live socket route.
//
// Access: a public channel is readable by every workspace member and writable by its members; a private
// channel or DM exists only for its members (everyone else gets ErrNotFound).
//
// Counting: a member's unread count is the conversation's message_count minus the member's read_count, so a
// send writes no row for the other members. The counters stay exact because every change to them happens in
// the transaction of the message it belongs to.
//
// Chat writes are not audited: an audit row makes every open tab refetch the whole workspace. Each write
// returns the chat events it caused, with their audience, for the caller's response and for the live socket.
package chat

import (
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/klipy"
	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// MessageMaxCharsCeiling is the highest message limit an admin can set (Admin → Limits), as in Slack. Imported
// messages are cut to this, not to the instance limit, so that history stays whole.
const MessageMaxCharsCeiling = 40_000

// MessageMaxCharsFloor is the lowest message limit an admin can set.
const MessageMaxCharsFloor = 100

// ChatError is the error of the chat store. Sentinels for the unit variants, types for the ones with a value. Any
// other error is Unavailable (500).
var (
	ErrNotFound         = errors.New("chat resource was not found")
	ErrEmojiNameTaken   = errors.New("an emoji with this name exists")
	ErrEmojiLimit       = errors.New("the workspace has its full number of emoji")
	ErrStickerNameTaken = errors.New("a sticker with this name exists")
	ErrStickerLimit     = errors.New("the workspace has its full number of stickers")
)

// ForbiddenError is 403 chat_forbidden with Detail.
type ForbiddenError struct{ Detail string }

func (e *ForbiddenError) Error() string { return e.Detail }

// ConflictError is 409 chat_conflict with Detail.
type ConflictError struct{ Detail string }

func (e *ConflictError) Error() string { return e.Detail }

// InvalidError is 422 validation of Field.
type InvalidError struct{ Field string }

func (e *InvalidError) Error() string { return "chat input is invalid: " + e.Field }

// TooLongError is a value over its maximum.
type TooLongError struct{ Max int }

func (e *TooLongError) Error() string {
	return fmt.Sprintf("the message is longer than %d characters", e.Max)
}

func forbidden(detail string) error { return &ForbiddenError{Detail: detail} }
func conflict(detail string) error  { return &ConflictError{Detail: detail} }
func invalid(field string) error    { return &InvalidError{Field: field} }

// corrupt is a stored value that the schema should have made impossible.
func corrupt(what string) error { return fmt.Errorf("stored chat %s is invalid", what) }

type ConversationKind string

const (
	KindPublic  ConversationKind = "public"
	KindPrivate ConversationKind = "private"
	KindDm      ConversationKind = "dm"
)

func parseConversationKind(value string) (ConversationKind, error) {
	switch ConversationKind(value) {
	case KindPublic, KindPrivate, KindDm:
		return ConversationKind(value), nil
	}
	return "", corrupt("conversation kind")
}

// UnmarshalJSON accepts the JSON names only.
func (k *ConversationKind) UnmarshalJSON(data []byte) error {
	var text string
	if err := jsonx.Decode(data, &text); err != nil {
		return err
	}
	switch ConversationKind(text) {
	case KindPublic, KindPrivate, KindDm:
		*k = ConversationKind(text)
		return nil
	}
	return fmt.Errorf("unknown conversation kind %q", text)
}

type NotifyLevel string

const (
	NotifyAll      NotifyLevel = "all"
	NotifyMentions NotifyLevel = "mentions"
	NotifyMuted    NotifyLevel = "muted"
)

func parseNotifyLevel(value string) (NotifyLevel, error) {
	switch NotifyLevel(value) {
	case NotifyAll, NotifyMentions, NotifyMuted:
		return NotifyLevel(value), nil
	}
	return "", corrupt("notify level")
}

func (n *NotifyLevel) UnmarshalJSON(data []byte) error {
	var text string
	if err := jsonx.Decode(data, &text); err != nil {
		return err
	}
	switch NotifyLevel(text) {
	case NotifyAll, NotifyMentions, NotifyMuted:
		*n = NotifyLevel(text)
		return nil
	}
	return fmt.Errorf("unknown notify level %q", text)
}

// MessageKind: pin, join and leave are one-line system rows; author_id is the member they are about.
type MessageKind string

const (
	KindMessage MessageKind = "message"
	KindPin     MessageKind = "pin"
	KindJoin    MessageKind = "join"
	KindLeave   MessageKind = "leave"
)

func parseMessageKind(value string) (MessageKind, error) {
	switch MessageKind(value) {
	case KindMessage, KindPin, KindJoin, KindLeave:
		return MessageKind(value), nil
	}
	return "", corrupt("message kind")
}

type ConversationRecord struct {
	ID   id.ID            `json:"id"`
	Kind ConversationKind `json:"kind"`
	// Empty for a DM: its title is made from the other members' names.
	Name       string `json:"name"`
	Topic      string `json:"topic"`
	CategoryID *id.ID `json:"category_id"`
	// Order inside its category.
	Position  int64   `json:"position"`
	MemberIDs []id.ID `json:"member_ids"`
	// #general: every member is in it and it cannot be left, archived or made private.
	IsDefault bool `json:"is_default"`
	// A DM that was opened with its creator alone: their own place for notes.
	SelfDm bool `json:"self_dm"`
	// The member's DM with the Orbit assistant (OpenOrbitDm): its one member is the member.
	Assistant     bool              `json:"assistant"`
	Archived      bool              `json:"archived"`
	CreatedBy     id.ID             `json:"created_by"`
	CreatedAt     timestamp.Millis  `json:"created_at"`
	LastMessageAt *timestamp.Millis `json:"last_message_at"`
}

type CategoryRecord struct {
	ID       id.ID  `json:"id"`
	Name     string `json:"name"`
	Position int64  `json:"position"`
}

// ChatFileRecord is a file of a message.
type ChatFileRecord struct {
	ID id.ID `json:"id"`
	// Same-origin download path; usable as an image src or a file link.
	URL      string `json:"url"`
	FileName string `json:"file_name"`
	// Detected from the file's bytes, not taken from the client.
	MimeType  string `json:"mime_type"`
	SizeBytes int64  `json:"size_bytes"`
	// Of an image, as the uploader's browser measured it.
	Width  *int64 `json:"width"`
	Height *int64 `json:"height"`
	// An admin deleted the stored file.
	Deleted bool `json:"deleted"`
}

type ReactionRecord struct {
	Emoji   string  `json:"emoji"`
	UserIDs []id.ID `json:"user_ids"`
}

// MentionsRecord is who the body mentions, parsed from its tokens.
type MentionsRecord struct {
	UserIDs []id.ID `json:"user_ids"`
	Channel bool    `json:"channel"`
	Here    bool    `json:"here"`
}

// ReplyPreviewRecord is the newest reply of a thread, shown under its root.
type ReplyPreviewRecord struct {
	AuthorID id.ID  `json:"author_id"`
	Body     string `json:"body"`
	// The reply has a sticker (a custom one or one from KLIPY): a preview with no text says so.
	Sticker bool `json:"sticker"`
	// The reply has a GIF: a preview with no text says so.
	Gif       bool             `json:"gif"`
	CreatedAt timestamp.Millis `json:"created_at"`
	BotName   *string          `json:"bot_name"`
	// What posted the reply when a bot did: `webhook` or `assistant` (Orbit).
	BotKind *string `json:"bot_kind"`
}

// ReplyToRecord is the message that a message quotes, shown above it.
type ReplyToRecord struct {
	ID       id.ID `json:"id"`
	AuthorID id.ID `json:"author_id"`
	// The first 200 characters of the quoted body.
	Body string `json:"body"`
	// The quoted message has a sticker (a custom one or one from KLIPY): a quote with no text says so.
	Sticker bool `json:"sticker"`
	// The quoted message has a GIF: a quote with no text says so.
	Gif     bool    `json:"gif"`
	BotName *string `json:"bot_name"`
}

// replyToBodyChars is the characters of the quoted body in a ReplyToRecord.
const replyToBodyChars = 200

// replyToOf is the reply-to record of a message: nil for a deleted target.
func replyToOf(target *MessageRecord) *ReplyToRecord {
	if target.Deleted {
		return nil
	}
	record := &ReplyToRecord{
		ID:       target.ID,
		AuthorID: target.AuthorID,
		Body:     takeChars(target.Body, replyToBodyChars),
		Sticker:  target.StickerID != nil || target.mediaKind() == klipy.Sticker,
		Gif:      target.mediaKind() == klipy.Gif,
	}
	if target.Bot != nil {
		name := target.Bot.Name
		record.BotName = &name
	}
	return record
}

// takeChars is the first n characters (Unicode scalar values) of s.
func takeChars(s string, n int) string {
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// ForwardedRecord is where a forwarded message came from: the original as it was when it was forwarded.
type ForwardedRecord struct {
	MessageID      id.ID            `json:"message_id"`
	ConversationID id.ID            `json:"conversation_id"`
	AuthorID       id.ID            `json:"author_id"`
	CreatedAt      timestamp.Millis `json:"created_at"`
	BotName        *string          `json:"bot_name"`
}

// Bot kinds: an integration (an incoming webhook) or the built-in Orbit assistant.
const (
	BotWebhook   = "webhook"
	BotAssistant = "assistant"
)

// AssistantName is the name the Orbit assistant posts under.
const AssistantName = "Orbit"

// AssistantSenderID counts as the sender of the Orbit assistant's messages: no member, so the asker reads its answer
// as unread, as a reply of someone else.
var AssistantSenderID = id.MustParse("00000000-0000-7000-8000-00000000a551")

// BotRecord is the integration that posted a message, or the Orbit assistant.
type BotRecord struct {
	// BotWebhook or BotAssistant.
	Kind string `json:"kind"`
	// The integration's webhook; null for the assistant.
	WebhookID *id.ID  `json:"webhook_id"`
	Name      string  `json:"name"`
	IconURL   *string `json:"icon_url"`
	IconEmoji *string `json:"icon_emoji"`
	// Its buttons without a url send clicks: the webhook is live and has a request URL.
	Interactive bool `json:"interactive"`
}

// StickerRecord is the sticker of a message.
type StickerRecord struct {
	ID   id.ID  `json:"id"`
	Name string `json:"name"`
	// Same-origin image path. The image of an id never changes.
	URL string `json:"url"`
}

// MessageMediaRecord is a GIF or sticker from KLIPY that a message shows, straight from KLIPY's CDN.
type MessageMediaRecord struct {
	Kind klipy.Kind `json:"kind"`
	// An https URL on klipy.com or one of its subdomains.
	URL    string `json:"url"`
	Width  int64  `json:"width"`
	Height int64  `json:"height"`
	// May be empty.
	Title string `json:"title"`
}

// stickerImageURL is the URL of a sticker's image.
func stickerImageURL(workspaceID, stickerID id.ID) string {
	return "/api/v1/workspaces/" + workspaceID.String() + "/chat/stickers/" + stickerID.String() + "/image"
}

type MessageRecord struct {
	// UUIDv7: message ids sort by creation time, and every list orders by them.
	ID             id.ID       `json:"id"`
	ConversationID id.ID       `json:"conversation_id"`
	ThreadRootID   *id.ID      `json:"thread_root_id"`
	Kind           MessageKind `json:"kind"`
	AuthorID       id.ID       `json:"author_id"`
	// Markdown source. Mentions are tokens: <@user_id>, <#conversation_id>, <!channel>, <!here>.
	Body      string            `json:"body"`
	Mentions  MentionsRecord    `json:"mentions"`
	CreatedAt timestamp.Millis  `json:"created_at"`
	EditedAt  *timestamp.Millis `json:"edited_at"`
	// A deleted root that still has replies stays in the list with an empty body.
	Deleted     bool             `json:"deleted"`
	Attachments []ChatFileRecord `json:"attachments"`
	Reactions   []ReactionRecord `json:"reactions"`
	Pinned      bool             `json:"pinned"`
	// A thread reply that also shows in the conversation's main list.
	AlsoInChannel bool `json:"also_in_channel"`
	// Echo of the sender's nonce.
	Nonce *string `json:"nonce"`
	// Thread summary; meaningful on a root only.
	ReplyCount   int64               `json:"reply_count"`
	LastReplyAt  *timestamp.Millis   `json:"last_reply_at"`
	ReplyUserIDs []id.ID             `json:"reply_user_ids"`
	LastReply    *ReplyPreviewRecord `json:"last_reply"`
	ReplyToID    *id.ID              `json:"reply_to_id"`
	ReplyTo      *ReplyToRecord      `json:"reply_to"`
	Forwarded    *ForwardedRecord    `json:"forwarded"`
	StickerID    *id.ID              `json:"sticker_id"`
	Sticker      *StickerRecord      `json:"sticker"`
	// A GIF or sticker from KLIPY; its body may be empty. Null when the message has none, or is deleted.
	Media *MessageMediaRecord `json:"media"`
	Bot   *BotRecord          `json:"bot"`
	// Layout blocks that show as a card in place of body; body is then their plain text.
	Blocks *[]MessageBlock `json:"blocks"`

	lastReplyID *id.ID
	// Set on a new message that asks the Orbit assistant (SendMessage).
	orbit askOrbit
}

// mediaKind is the kind of the message's KLIPY media; empty without media.
func (m *MessageRecord) mediaKind() klipy.Kind {
	if m.Media == nil {
		return ""
	}
	return m.Media.Kind
}

// inMain is whether the message shows in the conversation's main list.
func (m *MessageRecord) inMain() bool { return m.ThreadRootID == nil || m.AlsoInChannel }

// senderID is who counts as the sender: the author, for an integration's message the webhook, and for the
// assistant's message AssistantSenderID.
func (m *MessageRecord) senderID() id.ID {
	if m.Bot != nil {
		if m.Bot.WebhookID != nil {
			return *m.Bot.WebhookID
		}
		return AssistantSenderID
	}
	return m.AuthorID
}

// ConversationStateRecord is the caller's state in one conversation.
type ConversationStateRecord struct {
	ConversationID    id.ID  `json:"conversation_id"`
	LastReadMessageID *id.ID `json:"last_read_message_id"`
	// Unread messages in the main list, written by other members.
	UnreadCount int64 `json:"unread_count"`
	// Unread @user mentions, plus @channel and @here unless the conversation is muted.
	MentionCount int64       `json:"mention_count"`
	Notify       NotifyLevel `json:"notify"`
	Favorite     bool        `json:"favorite"`
}

// ThreadStateRecord is the caller's state in one thread.
type ThreadStateRecord struct {
	RootID          id.ID  `json:"root_id"`
	ConversationID  id.ID  `json:"conversation_id"`
	Following       bool   `json:"following"`
	LastReadReplyID *id.ID `json:"last_read_reply_id"`
	UnreadReplies   int64  `json:"unread_replies"`
	MentionCount    int64  `json:"mention_count"`
}

type FollowedThreadRecord struct {
	Root           MessageRecord     `json:"root"`
	ConversationID id.ID             `json:"conversation_id"`
	State          ThreadStateRecord `json:"state"`
	LastReply      *MessageRecord    `json:"last_reply"`
}

// MessagePage is messages in ascending order. A nil cursor means there is nothing more in that direction.
type MessagePage struct {
	Items  []MessageRecord `json:"items"`
	Before *id.ID          `json:"before"`
	After  *id.ID          `json:"after"`
}

type ThreadPage struct {
	Items  []MessageRecord `json:"items"`
	Before *id.ID          `json:"before"`
	After  *id.ID          `json:"after"`
	Root   MessageRecord   `json:"root"`
	// Null until the caller follows the thread or has read it.
	State *ThreadStateRecord `json:"state"`
}

// ChatEvent is one change, as the live socket sends it and as a write's response lists it (tag
// "type"). The variants are the types below.
type ChatEvent interface{ chatEvent() string }

// MessageCreated is message.created.
type MessageCreated struct{ Message MessageRecord }

// MessageUpdated is message.updated: edits, reactions, pins and thread summary changes.
type MessageUpdated struct{ Message MessageRecord }

// MessageDeleted is message.deleted.
type MessageDeleted struct {
	ConversationID id.ID
	MessageID      id.ID
	ThreadRootID   *id.ID
}

// ConversationChanged is conversation.changed.
type ConversationChanged struct{ Conversation ConversationRecord }

// ConversationRemoved is conversation.removed: the receiver lost access.
type ConversationRemoved struct{ ConversationID id.ID }

// CategoriesChanged is categories.changed.
type CategoriesChanged struct{ Categories []CategoryRecord }

// StateChanged is state.changed.
type StateChanged struct{ State ConversationStateRecord }

// ThreadChanged is thread.changed.
type ThreadChanged struct{ State ThreadStateRecord }

// EmojiChanged is emoji.changed: a custom emoji was added or deleted.
type EmojiChanged struct{}

// StickersChanged is stickers.changed.
type StickersChanged struct{}

// MessageEphemeral is message.ephemeral: an integration's reply that only this member sees; not stored.
type MessageEphemeral struct{ Message MessageRecord }

func (MessageCreated) chatEvent() string      { return "message.created" }
func (MessageUpdated) chatEvent() string      { return "message.updated" }
func (MessageDeleted) chatEvent() string      { return "message.deleted" }
func (ConversationChanged) chatEvent() string { return "conversation.changed" }
func (ConversationRemoved) chatEvent() string { return "conversation.removed" }
func (CategoriesChanged) chatEvent() string   { return "categories.changed" }
func (StateChanged) chatEvent() string        { return "state.changed" }
func (ThreadChanged) chatEvent() string       { return "thread.changed" }
func (EmojiChanged) chatEvent() string        { return "emoji.changed" }
func (StickersChanged) chatEvent() string     { return "stickers.changed" }
func (MessageEphemeral) chatEvent() string    { return "message.ephemeral" }

type typed struct {
	Type string `json:"type"`
}

func (e MessageCreated) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(struct {
		typed
		Message MessageRecord `json:"message"`
	}{typed{e.chatEvent()}, e.Message})
}

func (e MessageUpdated) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(struct {
		typed
		Message MessageRecord `json:"message"`
	}{typed{e.chatEvent()}, e.Message})
}

func (e MessageDeleted) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(struct {
		typed
		ConversationID id.ID  `json:"conversation_id"`
		MessageID      id.ID  `json:"message_id"`
		ThreadRootID   *id.ID `json:"thread_root_id"`
	}{typed{e.chatEvent()}, e.ConversationID, e.MessageID, e.ThreadRootID})
}

func (e ConversationChanged) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(struct {
		typed
		Conversation ConversationRecord `json:"conversation"`
	}{typed{e.chatEvent()}, e.Conversation})
}

func (e ConversationRemoved) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(struct {
		typed
		ConversationID id.ID `json:"conversation_id"`
	}{typed{e.chatEvent()}, e.ConversationID})
}

func (e CategoriesChanged) MarshalJSON() ([]byte, error) {
	categories := e.Categories
	if categories == nil {
		categories = []CategoryRecord{}
	}
	return jsonx.Marshal(struct {
		typed
		Categories []CategoryRecord `json:"categories"`
	}{typed{e.chatEvent()}, categories})
}

func (e StateChanged) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(struct {
		typed
		State ConversationStateRecord `json:"state"`
	}{typed{e.chatEvent()}, e.State})
}

func (e ThreadChanged) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(struct {
		typed
		State ThreadStateRecord `json:"state"`
	}{typed{e.chatEvent()}, e.State})
}

func (e EmojiChanged) MarshalJSON() ([]byte, error)    { return jsonx.Marshal(typed{e.chatEvent()}) }
func (e StickersChanged) MarshalJSON() ([]byte, error) { return jsonx.Marshal(typed{e.chatEvent()}) }

func (e MessageEphemeral) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(struct {
		typed
		Message MessageRecord `json:"message"`
	}{typed{e.chatEvent()}, e.Message})
}

// audienceKind is who an event is for, as the write that made it sees it.
type audienceKind int

const (
	// audienceWorkspace: every workspace member.
	audienceWorkspace audienceKind = iota
	// audienceConversation: everyone who can read the conversation: its members, and for a public channel every
	// workspace member.
	audienceConversation
	// audienceOutsiders: workspace members who are not in the conversation (it became private).
	audienceOutsiders
	audienceUser
)

type audience struct {
	kind audienceKind
	// The conversation, or the user for audienceUser.
	id id.ID
}

// Emitted is an event with its resolved recipients.
type Emitted struct {
	Recipients live.Recipients
	Event      ChatEvent
}

// LiveTopic is the topic of chat events on the live socket.
const LiveTopic = "chat"

// Live is the event as the live socket numbers and sends it.
func (e Emitted) Live() live.NewEvent { return LiveEvent(e.Recipients, e.Event) }

// LiveEvent is a chat event for the live socket (live_event).
func LiveEvent(recipients live.Recipients, event ChatEvent) live.NewEvent {
	return live.NewEvent{Recipients: recipients, Topic: LiveTopic, Event: event}
}

// Written is the result of a write and the events it caused.
type Written[T any] struct {
	Value  T
	Events []Emitted
	// A conversation whose unread or mention counters changed for members other than the caller. Their states
	// are not in Events: the publisher asks for the states of the members who are connected (StatesFor).
	Counted *id.ID
	// A thread root whose followers have a new unread count, in the same way (ThreadStatesFor).
	Replied *id.ID
	// Members whose inbox changed: a mention made a notification, or a read marked one.
	Inbox []id.ID
}

// EventsFor is the events the caller itself sees. Only managers write workspace-wide events and guests only
// write in their own conversations, so the caller counts as a member here.
func (w *Written[T]) EventsFor(userID id.ID) []ChatEvent {
	events := []ChatEvent{}
	for _, emitted := range w.Events {
		if emitted.Recipients.Includes(userID, false) {
			events = append(events, emitted.Event)
		}
	}
	return events
}

type pendingEvent struct {
	audience audience
	event    ChatEvent
}

// events collects the events of a write.
type events struct {
	list    []pendingEvent
	counted *id.ID
	replied *id.ID
	inbox   []id.ID
}

func (e *events) conversation(conversationID id.ID, event ChatEvent) {
	e.list = append(e.list, pendingEvent{audience{audienceConversation, conversationID}, event})
}

func (e *events) outsiders(conversationID id.ID, event ChatEvent) {
	e.list = append(e.list, pendingEvent{audience{audienceOutsiders, conversationID}, event})
}

func (e *events) workspace(event ChatEvent) {
	e.list = append(e.list, pendingEvent{audience{kind: audienceWorkspace}, event})
}

func (e *events) user(userID id.ID, event ChatEvent) {
	e.list = append(e.list, pendingEvent{audience{audienceUser, userID}, event})
}

// written is the result of a call that changed nothing, or nothing that another member sees: only events for
// single users are kept.
func writtenOnly[T any](e *events, value T) *Written[T] {
	emitted := []Emitted{}
	for _, pending := range e.list {
		if pending.audience.kind == audienceUser {
			emitted = append(emitted, Emitted{Recipients: live.Users(pending.audience.id), Event: pending.event})
		}
	}
	return &Written[T]{Value: value, Events: emitted, Inbox: []id.ID{}}
}
