package tokenapi

// Chat reads and agent replies.

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// hiddenChat is hidden_chat: chat refusals read as not available; a failing database stays an error.
func hiddenChat(err error) error {
	if err == nil {
		return nil
	}
	var forbidden *chat.ForbiddenError
	var conflict *chat.ConflictError
	var field *chat.InvalidError
	var tooLong *chat.TooLongError
	for _, known := range []error{chat.ErrNotFound, chat.ErrEmojiNameTaken, chat.ErrEmojiLimit, chat.ErrStickerNameTaken,
		chat.ErrStickerLimit, access.ErrNotFound, access.ErrForbidden} {
		if errors.Is(err, known) {
			return ErrNotAvailable
		}
	}
	if errors.As(err, &forbidden) || errors.As(err, &conflict) || errors.As(err, &field) || errors.As(err, &tooLong) {
		return ErrNotAvailable
	}
	return err
}

func (a *Authorized) chatStore() *chat.Store {
	store := chat.NewStore(a.api.db)
	if a.api.uploads != nil {
		store = store.WithUploads(a.api.uploads)
	}
	return store
}

func (a *Authorized) Conversations(ctx context.Context) ([]chat.ConversationRecord, error) {
	if err := a.content(apitokens.ChatRead); err != nil {
		return nil, err
	}
	p := a.principal
	list, err := a.chatStore().ListConversations(ctx, p.WorkspaceID, p.ActorID)
	return list, hiddenChat(err)
}

// messageCursor is message_cursor: a limit of 1 to 100.
func messageCursor(before *id.ID, limit *int) (chat.MessageCursor, error) {
	cursor := chat.MessageCursor{Before: before}
	if limit != nil {
		if *limit < 1 || *limit > 100 {
			return cursor, invalid("Invalid limit")
		}
		n := uint64(*limit)
		cursor.Limit = &n
	}
	return cursor, nil
}

func (a *Authorized) Messages(ctx context.Context, conversationID id.ID, before *id.ID, limit *int) (chat.MessagePage, error) {
	if err := a.content(apitokens.ChatRead); err != nil {
		return chat.MessagePage{}, err
	}
	cursor, err := messageCursor(before, limit)
	if err != nil {
		return chat.MessagePage{}, err
	}
	p := a.principal
	page, err := a.chatStore().ListMessages(ctx, p.WorkspaceID, p.ActorID, conversationID, cursor)
	return page, hiddenChat(err)
}

func (a *Authorized) Thread(ctx context.Context, messageID id.ID, before *id.ID, limit *int) (chat.ThreadPage, error) {
	if err := a.content(apitokens.ChatRead); err != nil {
		return chat.ThreadPage{}, err
	}
	cursor, err := messageCursor(before, limit)
	if err != nil {
		return chat.ThreadPage{}, err
	}
	p := a.principal
	page, err := a.chatStore().GetThread(ctx, p.WorkspaceID, p.ActorID, messageID, cursor)
	return page, hiddenChat(err)
}

func (a *Authorized) SearchMessages(ctx context.Context, input chat.SearchInput) (chat.SearchPage, error) {
	if err := a.content(apitokens.ChatRead); err != nil {
		return chat.SearchPage{}, err
	}
	if utf8.RuneCountInString(input.Query) > 500 {
		return chat.SearchPage{}, invalid("Invalid query length")
	}
	p := a.principal
	page, err := a.chatStore().SearchMessages(ctx, p.WorkspaceID, p.ActorID, input)
	return page, hiddenChat(err)
}

func (a *Authorized) SendMessage(ctx context.Context, conversationID id.ID, body, nonce string, root *id.ID) (chat.MessageRecord, error) {
	if err := a.content(apitokens.ChatWrite); err != nil {
		return chat.MessageRecord{}, err
	}
	p := a.principal
	if !p.Agent {
		return chat.MessageRecord{}, ErrMissingScope
	}
	if nonce == "" || len(nonce) > 64 || strings.ContainsRune(nonce, 0) || strings.TrimSpace(body) == "" {
		return chat.MessageRecord{}, invalid("Invalid message or nonce")
	}
	message, err := a.chatStore().SendAgentMessage(ctx, p.WorkspaceID, p.ActorID, chat.SendInput{ConversationID: conversationID, Body: body, Nonce: nonce, ThreadRootID: root})
	// The store checks the message before the conversation, so these errors do not show that it exists.
	var tooLong *chat.TooLongError
	var field *chat.InvalidError
	if errors.As(err, &tooLong) {
		return chat.MessageRecord{}, invalid(tooLong.Error())
	}
	if errors.As(err, &field) {
		return chat.MessageRecord{}, invalid("Invalid message or nonce")
	}
	return message, hiddenChat(err)
}
