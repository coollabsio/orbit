package chat

// bots.go posts and reads messages as an integration (PostAsBot, ReadAsBot and
// botMessageParts).

import (
	"context"
	"database/sql"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// BotPost is what an integration posts: Markdown text, and a name and icon for this message only.
type BotPost struct {
	// May be empty when Blocks is set: the body is then the blocks' plain text.
	Text string
	// Checked by ParseBlocks; nil for none.
	Blocks   []MessageBlock
	Username *string
	IconURL  *string
	// An emoji name (checked by emojiName); it takes the place of any icon URL.
	IconEmoji *string
	// The root of the thread to reply in (Slack's thread_ts); nil posts a root message.
	ThreadRootID *id.ID
}

// botMessageParts is the body, author and blocks of an integration's message: Text (cut to maxChars), or
// without it the blocks' plain text; the webhook's name and icon unless the post sets its own (an emoji wins over
// an icon URL, as in Slack).
func botMessageParts(post BotPost, sender *BotSender, maxChars int) (string, BotRecord, []MessageBlock, error) {
	var text string
	if post.Blocks != nil && rustTrim(post.Text) == "" {
		text = FallbackText(post.Blocks, maxChars)
	} else {
		text = cut(post.Text, maxChars)
	}
	if rustTrim(text) == "" {
		return "", BotRecord{}, nil, invalid("text")
	}
	body, err := cleanBody(text, false, maxChars)
	if err != nil {
		return "", BotRecord{}, nil, err
	}
	name := sender.Name
	if post.Username != nil {
		if name, err = cleanBotName(*post.Username, "username"); err != nil {
			return "", BotRecord{}, nil, err
		}
	}
	bot := BotRecord{Kind: BotWebhook, WebhookID: new(sender.WebhookID), Name: name}
	switch {
	case post.IconEmoji != nil:
		bot.IconEmoji = post.IconEmoji
	case post.IconURL != nil:
		url, err := cleanIconURL(*post.IconURL, "icon_url")
		if err != nil {
			return "", BotRecord{}, nil, err
		}
		bot.IconURL = &url
	default:
		bot.IconURL = sender.IconURL
	}
	return body, bot, post.Blocks, nil
}

func blocksPtr(blocks []MessageBlock) *[]MessageBlock {
	if blocks == nil {
		return nil
	}
	return &blocks
}

// botConversation is the webhook's channel: never a DM, and open.
func botConversation(ctx context.Context, q db.Querier, target *HookTarget) (*conversation, error) {
	c, err := loadConversation(ctx, q, target.WorkspaceID, target.ConversationID)
	if err != nil {
		return nil, err
	}
	if c == nil || c.Kind == KindDm {
		return nil, ErrNotFound
	}
	return c, nil
}

// PostAsBot posts a message as an integration into a channel, or as a reply in one of its threads. The caller
// has checked the integration's secret; the channel's membership is not checked. The message is unread for
// every member and makes no inbox notification. Incoming webhooks post through here.
func (s *Store) PostAsBot(ctx context.Context, target HookTarget, post BotPost) (*Written[MessageRecord], error) {
	threadRootID := post.ThreadRootID
	maxChars, err := s.MessageMaxChars(ctx)
	if err != nil {
		return nil, err
	}
	body, bot, blocks, err := botMessageParts(post, &target.Sender, maxChars)
	if err != nil {
		return nil, err
	}
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	c, err := botConversation(ctx, tx, &target)
	if err != nil {
		return nil, err
	}
	if c.ArchivedAt != nil {
		return nil, forbidden("This channel is archived.")
	}
	// The webhook may have been revoked since its secret was checked.
	result, err := tx.ExecContext(ctx,
		"UPDATE chat_webhooks SET last_used_at = $1 WHERE id = $2 AND revoked_at IS NULL",
		now, target.Sender.WebhookID)
	if err != nil {
		return nil, err
	}
	if live, err := result.RowsAffected(); err != nil {
		return nil, err
	} else if live == 0 {
		return nil, ErrNotFound
	}
	if bot.Interactive, err = webhookInteractive(ctx, tx, *bot.WebhookID); err != nil {
		return nil, err
	}
	return s.insertBotMessage(ctx, tx, c, threadRootID, target.Sender.CreatedBy, body, bot, blocks, true, now)
}

// insertBotMessage posts an integration's or the assistant's message in c, or as a reply in the thread of
// threadRootID, in tx: counters, mentions and thread state as for a member's message, but no inbox row and no read.
// broadcasts allows @channel and @here.
func (s *Store) insertBotMessage(ctx context.Context, tx *sql.Tx, c *conversation, threadRootID *id.ID, authorID id.ID,
	body string, bot BotRecord, blocks []MessageBlock, broadcasts bool, now timestamp.Millis) (*Written[MessageRecord], error) {
	var err error
	conversationID := c.ID
	var root *MessageRecord
	if threadRootID != nil {
		root, err = s.loadMessage(ctx, tx, *threadRootID)
		if err != nil {
			return nil, err
		}
		if root == nil || root.ConversationID != conversationID || root.ThreadRootID != nil ||
			root.Kind != KindMessage {
			return nil, invalid("thread_ts")
		}
	}
	// @channel and @here do nothing in a thread.
	broadcast := func(token string) bool { return broadcasts && root == nil && strings.Contains(body, token) }
	var rootID *id.ID
	if root != nil {
		rootID = &root.ID
	}
	message, err := s.insertMessage(ctx, tx, newMessage{
		conversationID: conversationID,
		threadRootID:   rootID,
		kind:           KindMessage,
		authorID:       authorID,
		body:           body,
		mentionChannel: broadcast("<!channel>"),
		mentionHere:    broadcast("<!here>"),
		bot:            &bot,
		blocks:         blocksPtr(blocks),
		now:            now,
	})
	if err != nil {
		return nil, err
	}
	mentioned, err := s.membersAmong(ctx, tx, conversationID, message.Mentions.UserIDs, message.senderID())
	if err != nil {
		return nil, err
	}
	// Orbit names people without notifying them: a model wrote the text, and text it read could ask it to ping
	if bot.Kind == BotAssistant {
		mentioned = nil
	}
	if err := s.insertMentionRows(ctx, tx, message, mentioned); err != nil {
		return nil, err
	}
	if err := s.adjustMentions(ctx, tx, message, mentioned, 1); err != nil {
		return nil, err
	}
	e := &events{}
	e.conversation(conversationID, MessageCreated{Message: *message})
	if root != nil {
		e.replied = &root.ID
		if err := s.afterReply(ctx, tx, c, root, message, mentioned); err != nil {
			return nil, err
		}
		updated, err := s.loadMessage(ctx, tx, root.ID)
		if err != nil {
			return nil, err
		}
		if updated == nil {
			return nil, ErrNotFound
		}
		e.conversation(conversationID, MessageUpdated{Message: *updated})
	} else {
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
		e.counted = &conversationID
	}
	return finish(ctx, tx, e, *message)
}

// ReadAsBot is a page of the webhook's channel (threadRootID nil) or of one of its threads, for an integration
// with events on. The caller has checked the secret and the events flag.
func (s *Store) ReadAsBot(ctx context.Context, target *HookTarget, threadRootID *id.ID, cursor MessageCursor) (MessagePage, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return MessagePage{}, err
	}
	defer tx.Rollback()
	if _, err := botConversation(ctx, tx, target); err != nil {
		return MessagePage{}, err
	}
	sc := scope{key: target.ConversationID}
	if threadRootID != nil {
		root, err := s.loadMessage(ctx, tx, *threadRootID)
		if err != nil {
			return MessagePage{}, err
		}
		if root == nil || root.ConversationID != target.ConversationID || root.ThreadRootID != nil {
			return MessagePage{}, invalid("thread_ts")
		}
		sc = scope{thread: true, key: *threadRootID}
	}
	items, before, after, err := s.page(ctx, tx, sc, cursor)
	if err != nil {
		return MessagePage{}, err
	}
	return MessagePage{Items: items, Before: before, After: after}, nil
}
