package chat

// assistant.go: the Orbit assistant in chat. A member asks it with the <!orbit> mention or in their DM with it
// (OpenOrbitDm); the chat core calls AssistantAsked after the send, and the assistant package answers with
// PostAsAssistant (in the thread or the DM) or AssistantNotice (only the asker sees it). Its messages have
// bot kind "assistant", no webhook, and the asker as author.

import (
	"context"
	"strings"

	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// OrbitMention is the token of an @Orbit mention in a message body.
const OrbitMention = "<!orbit>"

// AssistantAsked is called after a member's new message that mentions Orbit (orbitDm false) or that is in their
// DM with Orbit (orbitDm true). The assistant package sets it in its mount.
var AssistantAsked = func(database *db.Database, workspaceID id.ID, message *MessageRecord, orbitDm bool) {}

// askOrbit is why a new message asks the assistant.
type askOrbit uint8

const (
	askNone askOrbit = iota
	askMention
	askDm
)

// asking is why message asks the assistant, as its send saw it: a member's new message (not a retried send) with
// the Orbit mention, or any new message in the member's DM with Orbit.
func asking(c *conversation, body string) askOrbit {
	switch {
	case c.Assistant:
		return askDm
	case strings.Contains(body, OrbitMention):
		return askMention
	}
	return askNone
}

// AsksAssistant says whether a message that SendMessage returned asks the assistant, and whether it is in the
// member's DM with Orbit.
func AsksAssistant(message *MessageRecord) (asks, orbitDm bool) {
	return message.orbit != askNone, message.orbit == askDm
}

// callAssistant calls AssistantAsked when the message asks the assistant.
func callAssistant(database *db.Database, workspaceID id.ID, message *MessageRecord) {
	if asks, orbitDm := AsksAssistant(message); asks {
		AssistantAsked(database, workspaceID, message, orbitDm)
	}
}

// AssistantPost is an answer of the assistant to a member.
type AssistantPost struct {
	WorkspaceID, ConversationID id.ID
	// The thread to answer in; nil in the member's DM with Orbit (the answer is a message of the DM).
	ThreadRootID *id.ID
	// The member who asked: the answer's author, so "Asked by" names them.
	AskerID id.ID
	// Markdown, cut to the message limit.
	Body string
	// Buttons, when set, go under the answer: the message is then a Markdown block of Body and a row of them.
	Buttons []ButtonElement
}

func (s *Store) assistantParts(ctx context.Context, body string) (string, error) {
	maxChars, err := s.MessageMaxChars(ctx)
	if err != nil {
		return "", err
	}
	return cleanBody(cut(body, maxChars), false, maxChars)
}

// PostAsAssistant posts the assistant's answer. The asker must still be able to write in the conversation; the
// answer never broadcasts (@channel, @here) and makes no inbox row.
func (s *Store) PostAsAssistant(ctx context.Context, post AssistantPost) (*Written[MessageRecord], error) {
	body, err := s.assistantParts(ctx, post.Body)
	if err != nil {
		return nil, err
	}
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, post.WorkspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := loadAccess(ctx, tx, post.WorkspaceID, post.AskerID, post.ConversationID)
	if err != nil {
		return nil, err
	}
	if _, err := a.requireMember(); err != nil {
		return nil, err
	}
	if err := a.requireOpen(); err != nil {
		return nil, err
	}
	var blocks []MessageBlock
	if len(post.Buttons) > 0 {
		blocks = []MessageBlock{{Value: MarkdownBlock{Text: body}}, {Value: ActionsBlock{Elements: post.Buttons}}}
	}
	bot := BotRecord{Kind: BotAssistant, Name: AssistantName}
	return s.insertBotMessage(ctx, tx, a.conversation, post.ThreadRootID, post.AskerID, body, bot, blocks, false, now)
}

// AssistantNotice is a short message of the assistant that only the asker sees, live, until they reload (the
// assistant is off, a limit, a failure). It is not stored.
func (s *Store) AssistantNotice(ctx context.Context, workspaceID, conversationID id.ID, threadRootID *id.ID, askerID id.ID,
	text string) (*Written[MessageRecord], error) {
	body, err := s.assistantParts(ctx, text)
	if err != nil {
		return nil, err
	}
	if _, err := loadAccess(ctx, s.db.Pool(), workspaceID, askerID, conversationID); err != nil {
		return nil, err
	}
	message := MessageRecord{
		ID:             id.New(),
		ConversationID: conversationID,
		ThreadRootID:   threadRootID,
		Kind:           KindMessage,
		AuthorID:       askerID,
		Mentions:       MentionsRecord{UserIDs: []id.ID{}},
		Body:           body,
		CreatedAt:      timestamp.Now(),
		Attachments:    []ChatFileRecord{},
		Reactions:      []ReactionRecord{},
		ReplyUserIDs:   []id.ID{},
		Bot:            &BotRecord{Kind: BotAssistant, Name: AssistantName},
	}
	e := &events{}
	e.user(askerID, MessageEphemeral{Message: message})
	return writtenOnly(e, message), nil
}

// Publish runs a chat write of a caller outside the chat routes (the assistant) and sends its events to the live
// sockets, as a route does. actorID is who caused it (their own counters are not sent to others).
func Publish[T any](ctx context.Context, store *Store, workspaceID, actorID id.ID,
	write func(context.Context) (*Written[T], error)) (*Written[T], error) {
	written, _, err := publish(ctx, &routes{store: store, hub: live.Of(store.db)}, workspaceID, actorID, write)
	return written, err
}
