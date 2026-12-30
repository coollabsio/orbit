package chat

// messages.go: messages, thread replies, reactions and pins, and the lists
// that read them. PostAsBot, ReadAsBot and botMessageParts (incoming webhooks) are in bots.go; they use
// insertMessage, page and the counters here.

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/klipy"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	defaultPage = 50
	maxPage     = 100
	// listLimit: lists that the client reads whole (threads, pins, followed threads).
	listLimit     = 100
	followedLimit = 200
	maxReactions  = 20
	nonceMaxBytes = 64
	emojiMaxBytes = 64
	replyAuthors  = 5
)

// MessageCursor: at most one of Before, After and Around. Without one: the newest page.
type MessageCursor struct {
	Before *id.ID
	After  *id.ID
	Around *id.ID
	Limit  *uint64
}

type SendInput struct {
	ConversationID id.ID
	ThreadRootID   *id.ID
	// The message this one quotes: a message of the same conversation.
	ReplyToID *id.ID
	// May be blank when the message has files, a sticker or media.
	Body      string
	StickerID *id.ID
	// A GIF or sticker from KLIPY; not with StickerID or files.
	Media   *MediaInput
	FileIDs []id.ID
	// Who is online now: @here notifies these members only.
	Online        []id.ID
	AlsoInChannel bool
	Nonce         string
}

// MediaInput is a GIF or sticker from KLIPY, as the sender's client picked it. Checked by checkMedia.
type MediaInput struct {
	Kind klipy.Kind
	// An https URL on klipy.com or one of its subdomains.
	URL    string
	Width  int64
	Height int64
	Title  string
}

// checkMedia is the media to store, or invalid("media"): a URL that is not a KLIPY image, a width or height outside
// 1–4096, or a title over 200 characters.
func checkMedia(input *MediaInput) (*MessageMediaRecord, error) {
	url, ok := klipy.MediaURL(input.URL)
	if !ok || !klipy.ValidSide(input.Width) || !klipy.ValidSide(input.Height) {
		return nil, invalid("media")
	}
	if _, ok := klipy.ParseKind(string(input.Kind)); !ok {
		return nil, invalid("media")
	}
	title := strings.TrimSpace(input.Title)
	if !klipy.ValidTitle(title) {
		return nil, invalid("media")
	}
	return &MessageMediaRecord{Kind: input.Kind, URL: url, Width: input.Width, Height: input.Height,
		Title: title}, nil
}

type ForwardInput struct {
	MessageID      id.ID
	ConversationID id.ID
	Nonce          string
}

// scope is which list a page is read from: the main list of a conversation, or the replies of one root.
type scope struct {
	thread bool
	key    id.ID
}

func (s scope) filter() string {
	if s.thread {
		return "m.thread_root_id = $1"
	}
	return "m.conversation_id = $1 AND (m.thread_root_id IS NULL OR m.also_in_channel = 1)"
}

func (s *Store) ListMessages(ctx context.Context, workspaceID, actorID, conversationID id.ID, cursor MessageCursor) (MessagePage, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return MessagePage{}, err
	}
	defer tx.Rollback()
	if _, err := loadAccess(ctx, tx, workspaceID, actorID, conversationID); err != nil {
		return MessagePage{}, err
	}
	items, before, after, err := s.page(ctx, tx, scope{key: conversationID}, cursor)
	if err != nil {
		return MessagePage{}, err
	}
	return MessagePage{Items: items, Before: before, After: after}, nil
}

func (s *Store) GetThread(ctx context.Context, workspaceID, actorID, rootID id.ID, cursor MessageCursor) (ThreadPage, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return ThreadPage{}, err
	}
	defer tx.Rollback()
	_, root, err := s.loadMessageAccess(ctx, tx, workspaceID, actorID, rootID)
	if err != nil {
		return ThreadPage{}, err
	}
	if root.ThreadRootID != nil {
		return ThreadPage{}, ErrNotFound
	}
	items, before, after, err := s.page(ctx, tx, scope{thread: true, key: rootID}, cursor)
	if err != nil {
		return ThreadPage{}, err
	}
	state, err := threadState(ctx, tx, root, actorID)
	if err != nil {
		return ThreadPage{}, err
	}
	return ThreadPage{Items: items, Before: before, After: after, Root: *root, State: state}, nil
}

// ListThreads is the roots that have replies, newest reply first.
func (s *Store) ListThreads(ctx context.Context, workspaceID, actorID, conversationID id.ID) ([]MessageRecord, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadAccess(ctx, tx, workspaceID, actorID, conversationID); err != nil {
		return nil, err
	}
	return s.queryMessages(ctx, tx, threadsSQL(), conversationID, int64(listLimit))
}

// ListPins is the pinned messages, newest message first.
func (s *Store) ListPins(ctx context.Context, workspaceID, actorID, conversationID id.ID) ([]MessageRecord, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadAccess(ctx, tx, workspaceID, actorID, conversationID); err != nil {
		return nil, err
	}
	return s.queryMessages(ctx, tx, pinsSQL(), conversationID, int64(listLimit))
}

// ListFollowedThreads is the threads the caller follows in conversations it can still read: unread first, then
// newest reply first.
func (s *Store) ListFollowedThreads(ctx context.Context, workspaceID, actorID id.ID) ([]FollowedThreadRecord, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx,
		"SELECT t.root_id, t.last_read_reply_id, t.read_reply_count, t.mention_count, "+
			"r.last_reply_id "+
			"FROM chat_thread_members t "+
			"JOIN chat_messages r ON r.id = t.root_id "+
			"JOIN chat_conversations c ON c.id = t.conversation_id "+
			"WHERE t.workspace_id = $1 AND t.user_id = $2 AND t.following = 1 "+
			"AND ("+publicFor("t.user_id")+" OR EXISTS (SELECT 1 FROM chat_members "+
			"WHERE chat_members.conversation_id = c.id AND chat_members.user_id = t.user_id)) "+
			"AND "+reachableDm+" "+
			"ORDER BY (r.reply_count > t.read_reply_count) DESC, r.last_reply_id DESC, r.id DESC "+
			"LIMIT $3",
		workspaceID, actorID, int64(followedLimit))
	if err != nil {
		return nil, err
	}
	type follow struct {
		rootID      id.ID
		member      threadMember
		lastReplyID *id.ID
	}
	var follows []follow
	for rows.Next() {
		f := follow{member: threadMember{Following: true}}
		if err := rows.Scan(&f.rootID, &f.member.LastReadReplyID, &f.member.ReadReplyCount,
			&f.member.MentionCount, &f.lastReplyID); err != nil {
			rows.Close()
			return nil, err
		}
		follows = append(follows, f)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(follows) == 0 {
		return []FollowedThreadRecord{}, nil
	}
	ids := make([]id.ID, 0, len(follows)*2)
	for _, f := range follows {
		ids = append(ids, f.rootID)
		if f.lastReplyID != nil {
			ids = append(ids, *f.lastReplyID)
		}
	}
	messages, err := s.queryMessages(ctx, tx, messageSelect+" WHERE m.id "+s.inIDs(1), idList(ids))
	if err != nil {
		return nil, err
	}
	threads := make([]FollowedThreadRecord, 0, len(follows))
	for _, f := range follows {
		root := findMessage(messages, f.rootID)
		if root == nil {
			continue
		}
		var lastReply *MessageRecord
		if root.lastReplyID != nil {
			lastReply = findMessage(messages, *root.lastReplyID)
		}
		threads = append(threads, FollowedThreadRecord{
			Root:           *root,
			ConversationID: root.ConversationID,
			State:          f.member.state(root),
			LastReply:      lastReply,
		})
	}
	return threads, nil
}

// findMessage is a copy of the message with id in messages, or nil.
func findMessage(messages []MessageRecord, messageID id.ID) *MessageRecord {
	for _, message := range messages {
		if message.ID == messageID {
			return &message
		}
	}
	return nil
}

// ListUnreadThreads is the threads with unread replies for the Unreads view: followed or not, in the
// conversations the caller is a member of and has not muted, newest reply first.
func (s *Store) ListUnreadThreads(ctx context.Context, workspaceID, actorID id.ID) ([]FollowedThreadRecord, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	unread, err := s.unreadThreads(ctx, tx, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	if len(unread) > followedLimit {
		unread = unread[:followedLimit]
	}
	if len(unread) == 0 {
		return []FollowedThreadRecord{}, nil
	}
	var ids []id.ID
	for _, thread := range unread {
		ids = append(ids, thread.state.RootID)
		if thread.lastReplyID != nil {
			ids = append(ids, *thread.lastReplyID)
		}
	}
	messages, err := s.queryMessages(ctx, tx, messageSelect+" WHERE m.id "+s.inIDs(1), idList(ids))
	if err != nil {
		return nil, err
	}
	threads := []FollowedThreadRecord{}
	for _, thread := range unread {
		root := findMessage(messages, thread.state.RootID)
		if root == nil {
			continue
		}
		var lastReply *MessageRecord
		if thread.lastReplyID != nil {
			lastReply = findMessage(messages, *thread.lastReplyID)
		}
		threads = append(threads, FollowedThreadRecord{
			Root:           *root,
			ConversationID: thread.state.ConversationID,
			State:          thread.state,
			LastReply:      lastReply,
		})
	}
	return threads, nil
}

// SendMessage: a send that is tried again with the same nonce returns the first message.
func (s *Store) SendMessage(ctx context.Context, workspaceID, actorID id.ID, input SendInput) (*Written[MessageRecord], error) {
	maxChars, err := s.MessageMaxChars(ctx)
	if err != nil {
		return nil, err
	}
	body, err := cleanBody(input.Body, len(input.FileIDs) > 0 || input.StickerID != nil || input.Media != nil, maxChars)
	if err != nil {
		return nil, err
	}
	var media *MessageMediaRecord
	if input.Media != nil {
		if media, err = checkMedia(input.Media); err != nil {
			return nil, err
		}
		if input.StickerID != nil || len(input.FileIDs) > 0 {
			return nil, invalid("media")
		}
	}
	if len(input.FileIDs) > maxMessageFiles {
		return nil, invalid("file_ids")
	}
	if input.Nonce == "" || len(input.Nonce) > nonceMaxBytes {
		return nil, invalid("nonce")
	}
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := loadAccess(ctx, tx, workspaceID, actorID, input.ConversationID)
	if err != nil {
		return nil, err
	}
	if _, err := a.requireMember(); err != nil {
		return nil, err
	}
	if err := a.requireOpen(); err != nil {
		return nil, err
	}
	conversationID := a.conversation.ID
	if a.conversation.Kind == KindDm {
		if err := requireDmNotBlocked(ctx, tx, conversationID, actorID); err != nil {
			return nil, err
		}
	}
	e := &events{}
	earlier, err := s.sentBefore(ctx, tx, conversationID, actorID, input.Nonce)
	if err != nil {
		return nil, err
	}
	if earlier != nil {
		e.user(actorID, MessageCreated{Message: *earlier})
		return writtenOnly(e, *earlier), nil
	}

	var root *MessageRecord
	if input.ThreadRootID != nil {
		root, err = s.loadMessage(ctx, tx, *input.ThreadRootID)
		if err != nil {
			return nil, err
		}
		if root == nil || root.ConversationID != conversationID || root.ThreadRootID != nil || root.Kind != KindMessage {
			return nil, ErrNotFound
		}
	}
	// A quote notifies nobody and counts nothing: it is only shown above the message.
	var replyTo *ReplyToRecord
	if input.ReplyToID != nil {
		target, err := s.loadMessage(ctx, tx, *input.ReplyToID)
		if err != nil {
			return nil, err
		}
		if target != nil && target.ConversationID == conversationID && target.Kind == KindMessage {
			replyTo = replyToOf(target)
		}
		if replyTo == nil {
			return nil, ErrNotFound
		}
	}
	var sticker *StickerRecord
	if input.StickerID != nil {
		if sticker, err = loadSticker(ctx, tx, workspaceID, *input.StickerID); err != nil {
			return nil, err
		}
	}
	// @channel and @here do nothing in a thread.
	broadcast := func(token string) bool { return root == nil && strings.Contains(body, token) }
	var threadRootID, stickerID *id.ID
	if root != nil {
		threadRootID = &root.ID
	}
	if sticker != nil {
		stickerID = &sticker.ID
	}
	nonce := input.Nonce
	message, err := s.insertMessage(ctx, tx, newMessage{
		conversationID: conversationID,
		threadRootID:   threadRootID,
		kind:           KindMessage,
		authorID:       actorID,
		body:           body,
		mentionChannel: broadcast("<!channel>"),
		mentionHere:    broadcast("<!here>"),
		alsoInChannel:  root != nil && input.AlsoInChannel,
		nonce:          &nonce,
		replyTo:        replyTo,
		stickerID:      stickerID,
		sticker:        sticker,
		media:          media,
		now:            now,
	})
	if err != nil {
		return nil, err
	}
	if err := attachFiles(ctx, s, tx, message, input.FileIDs); err != nil {
		return nil, err
	}
	mentioned, err := s.membersAmong(ctx, tx, conversationID, message.Mentions.UserIDs, actorID)
	if err != nil {
		return nil, err
	}
	if err := s.insertMentionRows(ctx, tx, message, mentioned); err != nil {
		return nil, err
	}
	if err := s.adjustMentions(ctx, tx, message, mentioned, 1); err != nil {
		return nil, err
	}
	e.conversation(conversationID, MessageCreated{Message: *message})

	if message.inMain() {
		e.counted = &conversationID
		if _, err := tx.ExecContext(ctx,
			"UPDATE chat_conversations SET message_count = message_count + 1, last_message_at = $1 WHERE id = $2",
			now, conversationID); err != nil {
			return nil, err
		}
		if message.Mentions.Channel || message.Mentions.Here {
			if err := adjustBroadcast(ctx, tx, message, 1); err != nil {
				return nil, err
			}
		}
		if e.inbox, err = notifyMentions(ctx, tx, a, message, mentioned, input.Online); err != nil {
			return nil, err
		}
		// Sending a message reads the conversation up to it.
		marked, err := markReadTo(ctx, tx, conversationID, actorID, &message.ID)
		if err != nil {
			return nil, err
		}
		if marked {
			e.inbox = append(e.inbox, actorID)
		}
	}
	if root != nil {
		e.replied = &root.ID
		if err := s.afterReply(ctx, tx, a.conversation, root, message, mentioned); err != nil {
			return nil, err
		}
		updated, err := s.loadMessage(ctx, tx, root.ID)
		if err != nil {
			return nil, err
		}
		if updated == nil {
			return nil, ErrNotFound
		}
		// The other followers get their states from the live socket (replied).
		m, err := loadThreadMember(ctx, tx, updated.ID, actorID)
		if err != nil {
			return nil, err
		}
		if m != nil {
			e.user(actorID, ThreadChanged{State: m.state(updated)})
		}
		e.conversation(conversationID, MessageUpdated{Message: *updated})
	}
	if message.inMain() {
		state, err := currentState(ctx, tx, workspaceID, conversationID, actorID)
		if err != nil {
			return nil, err
		}
		if state != nil {
			e.user(actorID, StateChanged{State: *state})
		}
	}
	return finish(ctx, tx, e, *message)
}

// ForwardMessage copies a message the caller can read into the main list of a conversation the caller can
// write to. The copy is the caller's message: it has the body and the files of the original as they are now,
// and says where they came from. It mentions nobody. Tried again with the same nonce, it returns the first copy.
func (s *Store) ForwardMessage(ctx context.Context, workspaceID, actorID id.ID, input ForwardInput) (*Written[MessageRecord], error) {
	if input.Nonce == "" || len(input.Nonce) > nonceMaxBytes {
		return nil, invalid("nonce")
	}
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := loadAccess(ctx, tx, workspaceID, actorID, input.ConversationID)
	if err != nil {
		return nil, err
	}
	if _, err := a.requireMember(); err != nil {
		return nil, err
	}
	if err := a.requireOpen(); err != nil {
		return nil, err
	}
	conversationID := a.conversation.ID
	if a.conversation.Kind == KindDm {
		if err := requireDmNotBlocked(ctx, tx, conversationID, actorID); err != nil {
			return nil, err
		}
	}
	e := &events{}
	// The destination and the nonce first: a retry finds its copy after the original is gone.
	earlier, err := s.sentBefore(ctx, tx, conversationID, actorID, input.Nonce)
	if err != nil {
		return nil, err
	}
	var source *MessageRecord
	_, found, err := s.loadMessageAccess(ctx, tx, workspaceID, actorID, input.MessageID)
	switch {
	case err == nil:
		if !found.Deleted && found.Kind == KindMessage {
			source = found
		}
	case !errors.Is(err, ErrNotFound):
		return nil, err
	}
	// A forward of a forward names the first original, not the copy.
	var origin *ForwardedRecord
	if source != nil {
		if source.Forwarded != nil {
			copied := *source.Forwarded
			origin = &copied
		} else {
			origin = &ForwardedRecord{
				MessageID:      source.ID,
				ConversationID: source.ConversationID,
				AuthorID:       source.AuthorID,
				CreatedAt:      source.CreatedAt,
			}
			if source.Bot != nil {
				name := source.Bot.Name
				origin.BotName = &name
			}
		}
	}
	if earlier != nil {
		// The nonce is this forward's only when the earlier message is a forward of the same original; an
		// original that is gone cannot be compared.
		same := false
		switch {
		case earlier.Forwarded != nil && origin != nil:
			same = earlier.Forwarded.MessageID == origin.MessageID
		case earlier.Forwarded != nil:
			same = true
		}
		if !same {
			return nil, invalid("nonce")
		}
		e.user(actorID, MessageCreated{Message: *earlier})
		return writtenOnly(e, *earlier), nil
	}
	if source == nil || origin == nil {
		return nil, ErrNotFound
	}
	nonce := input.Nonce
	message, err := s.insertMessage(ctx, tx, newMessage{
		conversationID: conversationID,
		kind:           KindMessage,
		authorID:       actorID,
		body:           source.Body,
		nonce:          &nonce,
		forwarded:      origin,
		// The id of a deleted sticker is copied too.
		stickerID: source.StickerID,
		sticker:   source.Sticker,
		media:     source.Media,
		// The copy shows the same card.
		blocks: source.Blocks,
		now:    now,
	})
	if err != nil {
		return nil, err
	}
	if err := copyFiles(ctx, s, tx, source, message); err != nil {
		return nil, err
	}
	e.conversation(conversationID, MessageCreated{Message: *message})
	e.counted = &conversationID
	if _, err := tx.ExecContext(ctx,
		"UPDATE chat_conversations SET message_count = message_count + 1, last_message_at = $1 WHERE id = $2",
		now, conversationID); err != nil {
		return nil, err
	}
	// Sending a message reads the conversation up to it.
	marked, err := markReadTo(ctx, tx, conversationID, actorID, &message.ID)
	if err != nil {
		return nil, err
	}
	if marked {
		e.inbox = append(e.inbox, actorID)
	}
	state, err := currentState(ctx, tx, workspaceID, conversationID, actorID)
	if err != nil {
		return nil, err
	}
	if state != nil {
		e.user(actorID, StateChanged{State: *state})
	}
	return finish(ctx, tx, e, *message)
}

// EditMessage: only the author edits a message. A forward is a copy and is never edited. The new body is not
// blank, whatever the message has besides it; its files and its sticker stay.
func (s *Store) EditMessage(ctx context.Context, workspaceID, actorID, messageID id.ID, body string) (*Written[MessageRecord], error) {
	maxChars, err := s.MessageMaxChars(ctx)
	if err != nil {
		return nil, err
	}
	body, err = cleanBody(body, false, maxChars)
	if err != nil {
		return nil, err
	}
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, message, err := s.loadMessageAccess(ctx, tx, workspaceID, actorID, messageID)
	if err != nil {
		return nil, err
	}
	if message.Deleted || message.Kind != KindMessage {
		return nil, ErrNotFound
	}
	if message.Bot != nil {
		return nil, forbidden("Messages from integrations cannot be edited.")
	}
	if message.Call != nil {
		return nil, forbidden("The row of a call cannot be edited.")
	}
	if !a.actor.CanEditChatMessage(message.AuthorID) {
		return nil, forbidden("Only the author can edit a message.")
	}
	if message.Forwarded != nil {
		return nil, forbidden("A forwarded message cannot be edited.")
	}
	if _, err := a.requireMember(); err != nil {
		return nil, err
	}
	if err := a.requireOpen(); err != nil {
		return nil, err
	}
	e, next, err := s.rewriteMessage(ctx, tx, message, body, nil, &now)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, *next)
}

// DeleteMessage: the author and chat managers delete a message. A root that has replies stays in the list with
// an empty body; every other message is removed.
func (s *Store) DeleteMessage(ctx context.Context, workspaceID, actorID, messageID id.ID) (*Written[struct{}], error) {
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, message, err := s.loadMessageAccess(ctx, tx, workspaceID, actorID, messageID)
	if err != nil {
		return nil, err
	}
	if message.Deleted || message.Kind != KindMessage {
		return nil, ErrNotFound
	}
	// An integration's message belongs to the channel, not to the member who set it up.
	if message.Bot != nil {
		if err := a.requireManage(); err != nil {
			return nil, err
		}
	} else if !a.actor.CanDeleteChatMessage(message.AuthorID) {
		return nil, forbidden("Only the author and workspace owners and admins can delete a message.")
	}
	e, err := s.removeMessage(ctx, tx, workspaceID, actorID, message, now)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, struct{}{})
}

// SetReaction adds (on) or removes the caller's reaction. Both are idempotent.
func (s *Store) SetReaction(ctx context.Context, workspaceID, actorID, messageID id.ID, emoji string, on bool) (*Written[MessageRecord], error) {
	if emoji == "" || len(emoji) > emojiMaxBytes ||
		strings.ContainsFunc(emoji, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return nil, invalid("emoji")
	}
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, message, err := s.loadMessageAccess(ctx, tx, workspaceID, actorID, messageID)
	if err != nil {
		return nil, err
	}
	if _, err := a.requireMember(); err != nil {
		return nil, err
	}
	if err := a.requireOpen(); err != nil {
		return nil, err
	}
	if message.Deleted || message.Kind != KindMessage {
		return nil, ErrNotFound
	}
	if on {
		known := slices.ContainsFunc(message.Reactions, func(r ReactionRecord) bool { return r.Emoji == emoji })
		if !known && len(message.Reactions) >= maxReactions {
			return nil, conflict("This message has the maximum number of different reactions.")
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO chat_reactions (message_id, emoji, user_id, created_at) VALUES ($1, $2, $3, $4) "+
				"ON CONFLICT DO NOTHING", message.ID, emoji, actorID, now); err != nil {
			return nil, err
		}
	} else if _, err := tx.ExecContext(ctx,
		"DELETE FROM chat_reactions WHERE message_id = $1 AND emoji = $2 AND user_id = $3",
		message.ID, emoji, actorID); err != nil {
		return nil, err
	}
	next, err := s.loadMessage(ctx, tx, message.ID)
	if err != nil {
		return nil, err
	}
	if next == nil {
		return nil, ErrNotFound
	}
	e := &events{}
	e.conversation(message.ConversationID, MessageUpdated{Message: *next})
	return finish(ctx, tx, e, *next)
}

// SetPinned: pinning adds a system row to the conversation; unpinning does not.
func (s *Store) SetPinned(ctx context.Context, workspaceID, actorID, messageID id.ID, pinned bool) (*Written[MessageRecord], error) {
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, message, err := s.loadMessageAccess(ctx, tx, workspaceID, actorID, messageID)
	if err != nil {
		return nil, err
	}
	if _, err := a.requireMember(); err != nil {
		return nil, err
	}
	if message.Deleted || message.Kind != KindMessage {
		return nil, ErrNotFound
	}
	e := &events{}
	if message.Pinned == pinned {
		return writtenOnly(e, *message), nil
	}
	if err := a.requireOpen(); err != nil {
		return nil, err
	}
	var pinnedAt *timestamp.Millis
	var pinnedBy *id.ID
	if pinned {
		pinnedAt, pinnedBy = &now, &actorID
	}
	if _, err := tx.ExecContext(ctx, "UPDATE chat_messages SET pinned_at = $1, pinned_by = $2 WHERE id = $3",
		pinnedAt, pinnedBy, message.ID); err != nil {
		return nil, err
	}
	next, err := s.loadMessage(ctx, tx, message.ID)
	if err != nil {
		return nil, err
	}
	if next == nil {
		return nil, ErrNotFound
	}
	conversationID := message.ConversationID
	e.conversation(conversationID, MessageUpdated{Message: *next})
	if pinned {
		row, err := s.addSystemRow(ctx, tx, conversationID, KindPin, actorID, now)
		if err != nil {
			return nil, err
		}
		e.conversation(conversationID, MessageCreated{Message: *row})
		state, err := currentState(ctx, tx, workspaceID, conversationID, actorID)
		if err != nil {
			return nil, err
		}
		if state != nil {
			e.user(actorID, StateChanged{State: *state})
		}
	}
	return finish(ctx, tx, e, *next)
}

// cleanBody is the stored body: without the two control characters that the search index uses as highlight
// markers, without empty lines and spaces at its start and end, at most max characters (Admin → Limits), and
// not blank (unless the message has files, a sticker or media).
func cleanBody(body string, mayBeBlank bool, max int) (string, error) {
	body = strings.TrimSpace(strings.NewReplacer("\x02", "", "\x03", "").Replace(body))
	if utf8.RuneCountInString(body) > max {
		return "", &TooLongError{Max: max}
	}
	if body == "" && !mayBeBlank {
		return "", invalid("body")
	}
	return body, nil
}

func threadsSQL() string {
	return messageSelect + " WHERE m.conversation_id = $1 AND m.reply_count > 0 ORDER BY m.last_reply_id DESC LIMIT $2"
}

func pinsSQL() string {
	return messageSelect + " WHERE m.conversation_id = $1 AND m.pinned_at IS NOT NULL ORDER BY m.id DESC LIMIT $2"
}

func olderSQL(sc scope, bounded bool) string {
	bound, limit := "", "$2"
	if bounded {
		bound, limit = "AND m.id < $2", "$3"
	}
	return messageSelect + " WHERE " + sc.filter() + " " + bound + " ORDER BY m.id DESC LIMIT " + limit
}

func newerSQL(sc scope, inclusive bool) string {
	compare := ">"
	if inclusive {
		compare = ">="
	}
	return messageSelect + " WHERE " + sc.filter() + " AND m.id " + compare + " $2 ORDER BY m.id LIMIT $3"
}

// page is one page in ascending order, with the cursors of the pages next to it.
func (s *Store) page(ctx context.Context, q db.Querier, sc scope, cursor MessageCursor) ([]MessageRecord, *id.ID, *id.ID, error) {
	limit := defaultPage
	if cursor.Limit != nil {
		limit = int(min(max(*cursor.Limit, 1), maxPage))
	}
	var (
		items              []MessageRecord
		hasOlder, hasNewer bool
		err                error
	)
	switch {
	case cursor.Around != nil:
		// Half a page before the message, the rest from it on; a short first half gives its room to the second.
		items, hasOlder, err = s.older(ctx, q, sc, cursor.Around, limit/2)
		if err != nil {
			return nil, nil, nil, err
		}
		var newer []MessageRecord
		newer, hasNewer, err = s.newer(ctx, q, sc, *cursor.Around, true, limit-len(items))
		items = append(items, newer...)
	case cursor.Before != nil:
		items, hasOlder, err = s.older(ctx, q, sc, cursor.Before, limit)
		hasNewer = len(items) > 0
	case cursor.After != nil:
		items, hasNewer, err = s.newer(ctx, q, sc, *cursor.After, false, limit)
		hasOlder = len(items) > 0
	default:
		items, hasOlder, err = s.older(ctx, q, sc, nil, limit)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	if items == nil {
		items = []MessageRecord{}
	}
	var before, after *id.ID
	if hasOlder && len(items) > 0 {
		before = &items[0].ID
	}
	if hasNewer && len(items) > 0 {
		after = &items[len(items)-1].ID
	}
	return items, before, after, nil
}

// older is up to take messages below bound in ascending order, and whether older ones exist.
func (s *Store) older(ctx context.Context, q db.Querier, sc scope, bound *id.ID, take int) ([]MessageRecord, bool, error) {
	args := []any{sc.key}
	if bound != nil {
		args = append(args, *bound)
	}
	args = append(args, int64(take)+1)
	rows, err := s.queryMessages(ctx, q, olderSQL(sc, bound != nil), args...)
	if err != nil {
		return nil, false, err
	}
	more := len(rows) > take
	rows = rows[:min(len(rows), take)]
	slices.Reverse(rows)
	return rows, more, nil
}

// newer is up to take messages above bound (or from it on) in ascending order, and whether newer ones exist.
func (s *Store) newer(ctx context.Context, q db.Querier, sc scope, bound id.ID, inclusive bool, take int) ([]MessageRecord, bool, error) {
	rows, err := s.queryMessages(ctx, q, newerSQL(sc, inclusive), sc.key, bound, int64(take)+1)
	if err != nil {
		return nil, false, err
	}
	more := len(rows) > take
	return rows[:min(len(rows), take)], more, nil
}

// sentBefore is the message that authorID sent to the conversation with this nonce, if there is one.
func (s *Store) sentBefore(ctx context.Context, q db.Querier, conversationID, authorID id.ID, nonce string) (*MessageRecord, error) {
	var existing id.ID
	err := q.QueryRowContext(ctx,
		"SELECT id FROM chat_messages WHERE conversation_id = $1 AND author_id = $2 AND nonce = $3",
		conversationID, authorID, nonce).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	message, err := s.loadMessage(ctx, q, existing)
	if err != nil {
		return nil, err
	}
	if message == nil {
		return nil, ErrNotFound
	}
	return message, nil
}

// rewriteMessage writes a new body (and, on an integration's message, new blocks) over a message, and corrects
// the mention and broadcast counters of the members it gains or loses. editedAt marks a member's edit; an
// integration's rewrite is not marked. Returns the events and the new record.
func (s *Store) rewriteMessage(ctx context.Context, q db.Querier, message *MessageRecord, body string, blocks []MessageBlock, editedAt *timestamp.Millis) (*events, *MessageRecord, error) {
	conversationID := message.ConversationID
	// Members who gain or lose a mention get their unread mention counters corrected.
	before, err := mentionRowUsers(ctx, q, message.ID)
	if err != nil {
		return nil, nil, err
	}
	after, err := s.membersAmong(ctx, q, conversationID, mentionedUserIDs(body), message.senderID())
	if err != nil {
		return nil, nil, err
	}
	var removed, added []id.ID
	for _, userID := range before {
		if !containsID(after, userID) {
			removed = append(removed, userID)
		}
	}
	for _, userID := range after {
		if !containsID(before, userID) {
			added = append(added, userID)
		}
	}
	if err := s.adjustMentions(ctx, q, message, removed, -1); err != nil {
		return nil, nil, err
	}
	if _, err := q.ExecContext(ctx,
		"DELETE FROM chat_message_mentions WHERE message_id = $1 AND user_id "+s.inIDs(2),
		message.ID, idList(removed)); err != nil {
		return nil, nil, err
	}
	if err := s.insertMentionRows(ctx, q, message, added); err != nil {
		return nil, nil, err
	}
	if err := s.adjustMentions(ctx, q, message, added, 1); err != nil {
		return nil, nil, err
	}
	isRoot := message.ThreadRootID == nil
	channel := isRoot && strings.Contains(body, "<!channel>")
	here := isRoot && strings.Contains(body, "<!here>")
	wasBroadcast := message.Mentions.Channel || message.Mentions.Here
	if wasBroadcast != (channel || here) {
		delta := int64(1)
		if wasBroadcast {
			delta = -1
		}
		if err := adjustBroadcast(ctx, q, message, delta); err != nil {
			return nil, nil, err
		}
	}
	e := &events{}
	if len(removed) > 0 || len(added) > 0 || wasBroadcast != (channel || here) {
		if message.inMain() {
			e.counted = &conversationID
		}
		e.replied = message.ThreadRootID
	}
	var stored *string
	if blocks != nil {
		text := blocksToJSON(blocks)
		stored = &text
	}
	if _, err := q.ExecContext(ctx,
		"UPDATE chat_messages SET body = $1, mention_channel = $2, mention_here = $3, "+
			"edited_at = COALESCE($4, edited_at), blocks = $5 WHERE id = $6",
		body, db.Flag(channel), db.Flag(here), editedAt, stored, message.ID); err != nil {
		return nil, nil, err
	}
	next, err := s.loadMessage(ctx, q, message.ID)
	if err != nil {
		return nil, nil, err
	}
	if next == nil {
		return nil, nil, ErrNotFound
	}
	e.conversation(conversationID, MessageUpdated{Message: *next})
	// The root shows a preview of its newest reply.
	if message.ThreadRootID != nil {
		root, err := s.loadMessage(ctx, q, *message.ThreadRootID)
		if err != nil {
			return nil, nil, err
		}
		if root != nil && root.lastReplyID != nil && *root.lastReplyID == message.ID {
			e.conversation(conversationID, MessageUpdated{Message: *root})
		}
	}
	return e, next, nil
}

// removeMessage deletes a message the caller may delete, with its counters: a root that has replies stays empty
// in the list, every other message is removed. actorID gets its new read state.
func (s *Store) removeMessage(ctx context.Context, q db.Querier, workspaceID, actorID id.ID, message *MessageRecord, now timestamp.Millis) (*events, error) {
	conversationID := message.ConversationID
	e := &events{}
	mentioned, err := mentionRowUsers(ctx, q, message.ID)
	if err != nil {
		return nil, err
	}
	if err := s.adjustMentions(ctx, q, message, mentioned, -1); err != nil {
		return nil, err
	}
	if message.inMain() {
		e.counted = &conversationID
		if err := uncountMain(ctx, q, message); err != nil {
			return nil, err
		}
	}
	e.replied = message.ThreadRootID

	if message.ThreadRootID == nil && message.ReplyCount > 0 {
		if _, err := q.ExecContext(ctx, "DELETE FROM notifications WHERE chat_message_id = $1", message.ID); err != nil {
			return nil, err
		}
		for _, table := range []string{"chat_message_mentions", "chat_reactions", "chat_message_files"} {
			if _, err := q.ExecContext(ctx, "DELETE FROM "+table+" WHERE message_id = $1", message.ID); err != nil {
				return nil, err
			}
		}
		if _, err := q.ExecContext(ctx,
			"UPDATE chat_messages SET body = '', deleted_at = $1, pinned_at = NULL, pinned_by = NULL, "+
				"mention_channel = 0, mention_here = 0, sticker_id = NULL, media_kind = NULL, media_url = NULL, "+
				"media_width = NULL, media_height = NULL, media_title = NULL WHERE id = $2",
			now, message.ID); err != nil {
			return nil, err
		}
		next, err := s.loadMessage(ctx, q, message.ID)
		if err != nil {
			return nil, err
		}
		if next == nil {
			return nil, ErrNotFound
		}
		e.conversation(conversationID, MessageUpdated{Message: *next})
	} else {
		if message.ThreadRootID != nil {
			if _, err := q.ExecContext(ctx,
				"UPDATE chat_thread_members SET read_reply_count = "+
					"CASE WHEN read_reply_count > 0 THEN read_reply_count - 1 ELSE 0 END "+
					"WHERE root_id = $1 AND (user_id = $2 OR last_read_reply_id >= $3)",
				message.ThreadRootID, message.AuthorID, message.ID); err != nil {
				return nil, err
			}
		}
		if err := deleteRow(ctx, q, message, e); err != nil {
			return nil, err
		}
		if message.ThreadRootID != nil {
			if err := s.afterReplyRemoved(ctx, q, *message.ThreadRootID, actorID, e); err != nil {
				return nil, err
			}
		}
	}
	state, err := currentState(ctx, q, workspaceID, conversationID, actorID)
	if err != nil {
		return nil, err
	}
	if state != nil {
		e.user(actorID, StateChanged{State: *state})
	}
	return e, nil
}

// webhookInteractive is whether a webhook's buttons send clicks now.
func webhookInteractive(ctx context.Context, q db.Querier, webhookID id.ID) (bool, error) {
	var interactive db.Flag
	err := q.QueryRowContext(ctx,
		"SELECT request_url IS NOT NULL AND revoked_at IS NULL FROM chat_webhooks WHERE id = $1",
		webhookID).Scan(&interactive)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return bool(interactive), err
}

type newMessage struct {
	conversationID id.ID
	threadRootID   *id.ID
	kind           MessageKind
	authorID       id.ID
	body           string
	mentionChannel bool
	mentionHere    bool
	alsoInChannel  bool
	nonce          *string
	replyTo        *ReplyToRecord
	// Set on a forward. Its body mentions nobody.
	forwarded *ForwardedRecord
	// The id alone on a forward of a message whose sticker is deleted.
	stickerID *id.ID
	sticker   *StickerRecord
	// A GIF or sticker from KLIPY.
	media *MessageMediaRecord
	// Set when an integration posts the message.
	bot    *BotRecord
	blocks *[]MessageBlock
	now    timestamp.Millis
}

// insertMessage: the id is made inside the write transaction, so id order is commit order and a page read with
// after cannot miss a message.
func (s *Store) insertMessage(ctx context.Context, q db.Querier, n newMessage) (*MessageRecord, error) {
	messageID := id.New()
	var (
		replyToID                                     *id.ID
		forwardOf, forwardConversation, forwardAuthor *id.ID
		forwardCreatedAt                              *timestamp.Millis
		forwardBotName                                *string
		webhookID                                     *id.ID
		botName, botIconURL, botIconEmoji             *string
		blocks                                        *string
		mediaKind, mediaURL, mediaTitle               *string
		mediaWidth, mediaHeight                       *int64
	)
	if m := n.media; m != nil {
		kind, width, height := string(m.Kind), m.Width, m.Height
		mediaKind, mediaURL, mediaTitle, mediaWidth, mediaHeight = &kind, &m.URL, &m.Title, &width, &height
	}
	if n.replyTo != nil {
		replyToID = &n.replyTo.ID
	}
	if f := n.forwarded; f != nil {
		forwardOf, forwardConversation, forwardAuthor = &f.MessageID, &f.ConversationID, &f.AuthorID
		forwardCreatedAt, forwardBotName = &f.CreatedAt, f.BotName
	}
	if b := n.bot; b != nil {
		webhookID, botName, botIconURL, botIconEmoji = &b.WebhookID, &b.Name, b.IconURL, b.IconEmoji
	}
	if n.blocks != nil {
		text := blocksToJSON(*n.blocks)
		blocks = &text
	}
	if _, err := q.ExecContext(ctx,
		"INSERT INTO chat_messages (id, conversation_id, thread_root_id, kind, author_id, body, "+
			"mention_channel, mention_here, also_in_channel, nonce, reply_to_id, forward_of_id, "+
			"forward_conversation_id, forward_author_id, forward_created_at, forward_bot_name, "+
			"sticker_id, webhook_id, bot_name, bot_icon_url, bot_icon_emoji, blocks, created_at, "+
			"media_kind, media_url, media_width, media_height, media_title) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, "+
			"$19, $20, $21, $22, $23, $24, $25, $26, $27, $28)",
		messageID, n.conversationID, n.threadRootID, string(n.kind), n.authorID, n.body,
		db.Flag(n.mentionChannel), db.Flag(n.mentionHere), db.Flag(n.alsoInChannel), n.nonce, replyToID,
		forwardOf, forwardConversation, forwardAuthor, forwardCreatedAt, forwardBotName,
		n.stickerID, webhookID, botName, botIconURL, botIconEmoji, blocks, n.now,
		mediaKind, mediaURL, mediaWidth, mediaHeight, mediaTitle); err != nil {
		return nil, err
	}
	mentioned := []id.ID{}
	if n.forwarded == nil {
		mentioned = mentionedUserIDs(n.body)
	}
	return &MessageRecord{
		ID:             messageID,
		ConversationID: n.conversationID,
		ThreadRootID:   n.threadRootID,
		Kind:           n.kind,
		AuthorID:       n.authorID,
		Body:           n.body,
		Mentions:       MentionsRecord{UserIDs: mentioned, Channel: n.mentionChannel, Here: n.mentionHere},
		CreatedAt:      n.now,
		Attachments:    []ChatFileRecord{},
		Reactions:      []ReactionRecord{},
		AlsoInChannel:  n.alsoInChannel,
		Nonce:          n.nonce,
		ReplyUserIDs:   []id.ID{},
		ReplyToID:      replyToID,
		ReplyTo:        n.replyTo,
		Forwarded:      n.forwarded,
		StickerID:      n.stickerID,
		Sticker:        n.sticker,
		Media:          n.media,
		Bot:            n.bot,
		Blocks:         n.blocks,
	}, nil
}

// addSystemRow is a pin, join or leave row about authorID. System rows are never unread, and the row reads the
// conversation for the member it is about.
func (s *Store) addSystemRow(ctx context.Context, q db.Querier, conversationID id.ID, kind MessageKind, authorID id.ID, now timestamp.Millis) (*MessageRecord, error) {
	message, err := s.insertMessage(ctx, q, newMessage{
		conversationID: conversationID,
		kind:           kind,
		authorID:       authorID,
		now:            now,
	})
	if err != nil {
		return nil, err
	}
	if _, err := q.ExecContext(ctx, "UPDATE chat_conversations SET last_message_at = $1 WHERE id = $2",
		now, conversationID); err != nil {
		return nil, err
	}
	if _, err := markReadTo(ctx, q, conversationID, authorID, &message.ID); err != nil {
		return nil, err
	}
	return message, nil
}

// The body of a call's chat row while the call is open, after it, and when nobody answered. Clients show their own
// text from MessageRecord.Call; the body is for previews and search.
const (
	callStartedBody = "started a call"
	callEndedBody   = "Call ended"
	callMissedBody  = "Missed call"
)

// addCallRow is the chat row of a new call, by its caller. Unlike a system row it counts as unread for the
// others, so a missed call shows.
func (s *Store) addCallRow(ctx context.Context, q db.Querier, conversationID, authorID, callID id.ID, now timestamp.Millis) (*MessageRecord, error) {
	message, err := s.insertMessage(ctx, q, newMessage{
		conversationID: conversationID,
		kind:           KindMessage,
		authorID:       authorID,
		body:           callStartedBody,
		now:            now,
	})
	if err != nil {
		return nil, err
	}
	if _, err := q.ExecContext(ctx, "UPDATE chat_messages SET call_id = $1 WHERE id = $2", callID, message.ID); err != nil {
		return nil, err
	}
	if _, err := q.ExecContext(ctx,
		"UPDATE chat_conversations SET message_count = message_count + 1, last_message_at = $1 WHERE id = $2",
		now, conversationID); err != nil {
		return nil, err
	}
	if _, err := markReadTo(ctx, q, conversationID, authorID, &message.ID); err != nil {
		return nil, err
	}
	row, err := s.loadMessage(ctx, q, message.ID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, ErrNotFound
	}
	return row, nil
}

// markReadTo moves a member's cursor to the newest message: nothing is unread after it. Returns whether that
// also marked inbox notifications of chat mentions as read.
func markReadTo(ctx context.Context, q db.Querier, conversationID, userID id.ID, messageID *id.ID) (bool, error) {
	if _, err := q.ExecContext(ctx,
		"UPDATE chat_members SET last_read_message_id = $1, mention_count = 0, broadcast_count = 0, "+
			"read_count = (SELECT message_count FROM chat_conversations "+
			"WHERE chat_conversations.id = chat_members.conversation_id) "+
			"WHERE conversation_id = $2 AND user_id = $3",
		messageID, conversationID, userID); err != nil {
		return false, err
	}
	result, err := q.ExecContext(ctx,
		"UPDATE notifications SET read_at = $1 "+
			"WHERE chat_conversation_id = $2 AND recipient_user_id = $3 AND read_at IS NULL",
		timestamp.Now(), conversationID, userID)
	if err != nil {
		return false, err
	}
	marked, err := result.RowsAffected()
	return marked > 0, err
}

// notifyMentions makes inbox notifications for a message in the main list of a channel: for the members it
// mentions, and with @channel for every member who has not muted the channel (@here: of those, the members who
// are online). Returns who was notified.
func notifyMentions(ctx context.Context, q db.Querier, a *accessInfo, message *MessageRecord, mentioned, online []id.ID) ([]id.ID, error) {
	c := a.conversation
	if c.Kind == KindDm || message.ThreadRootID != nil {
		return []id.ID{}, nil
	}
	recipients := slices.Clone(mentioned)
	if message.Mentions.Channel || message.Mentions.Here {
		listening, err := scanIDs(ctx, q,
			"SELECT user_id FROM chat_members WHERE conversation_id = $1 AND user_id <> $2 AND notify <> 'muted'",
			c.ID, message.AuthorID)
		if err != nil {
			return nil, err
		}
		for _, userID := range listening {
			if message.Mentions.Channel || containsID(online, userID) {
				recipients = append(recipients, userID)
			}
		}
	}
	recipients = sortedUnique(recipients)
	for _, recipient := range recipients {
		if _, err := q.ExecContext(ctx,
			"INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, "+
				"kind, chat_conversation_id, chat_message_id, dedupe_key, created_at) "+
				"VALUES ($1, $2, $3, $4, 'chat_mentioned', $5, $6, $7, $8) ON CONFLICT DO NOTHING",
			id.New(), c.WorkspaceID, recipient, message.AuthorID, c.ID, message.ID,
			c.WorkspaceID.String()+":"+recipient.String()+":chat_mentioned:"+message.ID.String(),
			message.CreatedAt); err != nil {
			return nil, err
		}
	}
	return recipients, nil
}

// membersAmong is the members of the conversation among userIDs, without except (nobody mentions themselves).
func (s *Store) membersAmong(ctx context.Context, q db.Querier, conversationID id.ID, userIDs []id.ID, except id.ID) ([]id.ID, error) {
	if len(userIDs) == 0 {
		return []id.ID{}, nil
	}
	return scanIDs(ctx, q,
		"SELECT user_id FROM chat_members WHERE conversation_id = $1 AND user_id <> $2 AND user_id "+s.inIDs(3),
		conversationID, except, idList(userIDs))
}

func mentionRowUsers(ctx context.Context, q db.Querier, messageID id.ID) ([]id.ID, error) {
	return scanIDs(ctx, q, "SELECT user_id FROM chat_message_mentions WHERE message_id = $1", messageID)
}

func (s *Store) insertMentionRows(ctx context.Context, q db.Querier, message *MessageRecord, userIDs []id.ID) error {
	if len(userIDs) == 0 {
		return nil
	}
	_, err := q.ExecContext(ctx,
		"INSERT INTO chat_message_mentions (message_id, user_id, conversation_id, thread_root_id, in_main) "+
			"SELECT $1, value, $2, $3, $4 FROM "+s.jsonValues(5, "users"),
		message.ID, message.ConversationID, message.ThreadRootID, db.Flag(message.inMain()), idList(userIDs))
	return err
}

// adjustMentions adds delta to the unread mention counters of userIDs: in the conversation when the message is
// in the main list, and in the thread for the members who follow it. Only for members whose cursor is before the
// message.
func (s *Store) adjustMentions(ctx context.Context, q db.Querier, message *MessageRecord, userIDs []id.ID, delta int64) error {
	if len(userIDs) == 0 {
		return nil
	}
	users := idList(userIDs)
	if message.inMain() {
		if _, err := q.ExecContext(ctx,
			"UPDATE chat_members SET mention_count = "+
				"CASE WHEN mention_count + $1 > 0 THEN mention_count + $1 ELSE 0 END "+
				"WHERE conversation_id = $2 AND user_id "+s.inIDs(3)+" "+
				"AND (last_read_message_id IS NULL OR last_read_message_id < $4)",
			delta, message.ConversationID, users, message.ID); err != nil {
			return err
		}
	}
	if message.ThreadRootID != nil {
		if _, err := q.ExecContext(ctx,
			"UPDATE chat_thread_members SET mention_count = "+
				"CASE WHEN mention_count + $1 > 0 THEN mention_count + $1 ELSE 0 END "+
				"WHERE root_id = $2 AND following = 1 AND user_id "+s.inIDs(3)+" "+
				"AND (last_read_reply_id IS NULL OR last_read_reply_id < $4)",
			delta, *message.ThreadRootID, users, message.ID); err != nil {
			return err
		}
	}
	return nil
}

// adjustBroadcast adds delta to the @channel/@here counter of every member but the author for whom the message
// is unread. The caller decides whether the message has (or had) such a mention.
func adjustBroadcast(ctx context.Context, q db.Querier, message *MessageRecord, delta int64) error {
	if !message.inMain() {
		return nil
	}
	_, err := q.ExecContext(ctx,
		"UPDATE chat_members SET broadcast_count = "+
			"CASE WHEN broadcast_count + $1 > 0 THEN broadcast_count + $1 ELSE 0 END "+
			"WHERE conversation_id = $2 AND user_id <> $3 "+
			"AND (last_read_message_id IS NULL OR last_read_message_id < $4)",
		delta, message.ConversationID, message.senderID(), message.ID)
	return err
}

// uncountMain takes a main-list message out of the counters: the conversation's total, and read_count of the
// members for whom it was not unread (its author, and everyone who read past it).
func uncountMain(ctx context.Context, q db.Querier, message *MessageRecord) error {
	if _, err := q.ExecContext(ctx,
		"UPDATE chat_conversations SET message_count = "+
			"CASE WHEN message_count > 0 THEN message_count - 1 ELSE 0 END WHERE id = $1",
		message.ConversationID); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx,
		"UPDATE chat_members SET read_count = CASE WHEN read_count > 0 THEN read_count - 1 ELSE 0 END "+
			"WHERE conversation_id = $1 AND (user_id = $2 OR last_read_message_id >= $3)",
		message.ConversationID, message.senderID(), message.ID); err != nil {
		return err
	}
	if message.Mentions.Channel || message.Mentions.Here {
		return adjustBroadcast(ctx, q, message, -1)
	}
	return nil
}

func deleteRow(ctx context.Context, q db.Querier, message *MessageRecord, e *events) error {
	// Reactions, mention rows and thread states go with it through ON DELETE CASCADE.
	if _, err := q.ExecContext(ctx, "DELETE FROM chat_messages WHERE id = $1", message.ID); err != nil {
		return err
	}
	e.conversation(message.ConversationID, MessageDeleted{
		ConversationID: message.ConversationID,
		MessageID:      message.ID,
		ThreadRootID:   message.ThreadRootID,
	})
	return nil
}

// afterReply is the root's summary and the followers after a reply. An integration's reply adds no author
// avatar and makes the member who set it up follow nothing.
func (s *Store) afterReply(ctx context.Context, q db.Querier, c *conversation, root, reply *MessageRecord, mentioned []id.ID) error {
	fromBot := reply.Bot != nil
	replyCount := root.ReplyCount + 1
	authors := slices.Clone(root.ReplyUserIDs)
	if !fromBot && !containsID(authors, reply.AuthorID) && len(authors) < replyAuthors {
		authors = append(authors, reply.AuthorID)
	}
	if _, err := q.ExecContext(ctx,
		"UPDATE chat_messages SET reply_count = $1, last_reply_id = $2, reply_user_ids = $3 WHERE id = $4",
		replyCount, reply.ID, idList(authors), root.ID); err != nil {
		return err
	}
	// The author follows, and has read the thread up to the reply.
	if !fromBot {
		if err := upsertThreadMember(ctx, q, c.WorkspaceID, root, reply.AuthorID, &threadMember{
			Following:       true,
			LastReadReplyID: &reply.ID,
			ReadReplyCount:  replyCount,
		}); err != nil {
			return err
		}
	}
	// Members who start to follow with this reply: mentioned in it, or (if they have no thread state yet) the
	// root's author, members the root mentions, and both sides of a 1:1 DM. The reply is their first unread one.
	// An integration's root makes nobody follow: its author only set the integration up.
	automatic := []id.ID{root.senderID()}
	rootMentions, err := mentionRowUsers(ctx, q, root.ID)
	if err != nil {
		return err
	}
	automatic = append(automatic, rootMentions...)
	if c.Kind == KindDm {
		members, err := memberIDs(ctx, q, c.ID)
		if err != nil {
			return err
		}
		if len(members) <= 2 {
			automatic = append(automatic, members...)
		}
	}
	candidates := slices.Clone(mentioned)
	among, err := s.membersAmong(ctx, q, c.ID, automatic, reply.senderID())
	if err != nil {
		return err
	}
	candidates = sortedUnique(append(candidates, among...))
	for _, userID := range candidates {
		isMentioned := containsID(mentioned, userID)
		m, err := loadThreadMember(ctx, q, root.ID, userID)
		if err != nil {
			return err
		}
		starts := m == nil || (!m.Following && isMentioned)
		if starts {
			mentions := int64(0)
			if isMentioned {
				mentions = 1
			}
			if err := upsertThreadMember(ctx, q, c.WorkspaceID, root, userID, &threadMember{
				Following:       true,
				LastReadReplyID: root.lastReplyID,
				ReadReplyCount:  replyCount - 1,
				MentionCount:    mentions,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// upsertThreadMember writes a member's state in a thread.
func upsertThreadMember(ctx context.Context, q db.Querier, workspaceID id.ID, root *MessageRecord, userID id.ID, m *threadMember) error {
	_, err := q.ExecContext(ctx,
		"INSERT INTO chat_thread_members (root_id, user_id, workspace_id, conversation_id, following, "+
			"last_read_reply_id, read_reply_count, mention_count) VALUES ($1, $2, $3, $4, $5, $6, $7, $8) "+
			"ON CONFLICT (root_id, user_id) DO UPDATE SET following = excluded.following, "+
			"last_read_reply_id = excluded.last_read_reply_id, "+
			"read_reply_count = excluded.read_reply_count, mention_count = excluded.mention_count",
		root.ID, userID, workspaceID, root.ConversationID, db.Flag(m.Following), m.LastReadReplyID,
		m.ReadReplyCount, m.MentionCount)
	return err
}

// afterReplyRemoved is the root's summary after one of its replies was removed. A deleted root goes with its
// last reply.
func (s *Store) afterReplyRemoved(ctx context.Context, q db.Querier, rootID, actorID id.ID, e *events) error {
	root, err := s.loadMessage(ctx, q, rootID)
	if err != nil || root == nil {
		return err
	}
	var lastReplyID *id.ID
	var last id.ID
	err = q.QueryRowContext(ctx,
		"SELECT id FROM chat_messages WHERE thread_root_id = $1 ORDER BY id DESC LIMIT 1", rootID).Scan(&last)
	switch {
	case err == nil:
		lastReplyID = &last
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	if lastReplyID == nil && root.Deleted {
		return deleteRow(ctx, q, root, e)
	}
	rows, err := q.QueryContext(ctx,
		"SELECT author_id FROM chat_messages WHERE thread_root_id = $1 GROUP BY author_id ORDER BY MIN(id) LIMIT $2",
		rootID, int64(replyAuthors))
	if err != nil {
		return err
	}
	authors := []string{}
	for rows.Next() {
		var author string
		if err := rows.Scan(&author); err != nil {
			rows.Close()
			return err
		}
		authors = append(authors, author)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	authorsJSON, _ := jsonStrings(authors)
	if _, err := q.ExecContext(ctx,
		"UPDATE chat_messages SET reply_count = "+
			"CASE WHEN reply_count > 0 THEN reply_count - 1 ELSE 0 END, last_reply_id = $1, "+
			"reply_user_ids = $2 WHERE id = $3",
		lastReplyID, authorsJSON, rootID); err != nil {
		return err
	}
	updated, err := s.loadMessage(ctx, q, rootID)
	if err != nil {
		return err
	}
	if updated == nil {
		return ErrNotFound
	}
	m, err := loadThreadMember(ctx, q, rootID, actorID)
	if err != nil {
		return err
	}
	if m != nil {
		e.user(actorID, ThreadChanged{State: m.state(updated)})
	}
	e.conversation(updated.ConversationID, MessageUpdated{Message: *updated})
	return nil
}
