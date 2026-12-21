package push

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/klipy"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// ChatMessage notifies the members a new chat message is for, after the response went out.
func (s *Service) ChatMessage(message *chat.MessageRecord) {
	if message.Deleted {
		return
	}
	copied := *message
	go func() {
		if err := s.ChatMessageNow(context.Background(), &copied); err != nil {
			slog.Warn("chat push", "error", err.Error())
		}
	}()
}

// ChatMessageNow is ChatMessage, done when it returns.
func (s *Service) ChatMessageNow(ctx context.Context, message *chat.MessageRecord) error {
	pool := s.database.Pool()
	var kind, name, workspaceID, authorName string
	var avatarUpdatedAt *int64
	err := pool.QueryRowContext(ctx,
		"SELECT chat_conversations.kind, chat_conversations.name, chat_conversations.workspace_id, "+
			"users.display_name AS author, user_avatars.updated_at AS avatar_updated_at "+
			"FROM chat_conversations JOIN users ON users.id = $1 "+
			"LEFT JOIN user_avatars ON user_avatars.user_id = users.id "+
			"WHERE chat_conversations.id = $2", message.AuthorID, message.ConversationID).
		Scan(&kind, &name, &workspaceID, &authorName, &avatarUpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	dm := kind == "dm"
	// An integration's message names the integration, and its creator gets the push too.
	bot := message.Bot
	author, sender := authorName, message.AuthorID
	if bot != nil {
		author = bot.Name
		// The assistant's answer is news for its asker too.
		sender = chat.AssistantSenderID
		if bot.WebhookID != nil {
			sender = *bot.WebhookID
		}
	}
	threadOnly := message.ThreadRootID != nil && !message.AlsoInChannel
	type member struct {
		userID                      string
		notify                      string
		mentioned, following, guest db.Flag
	}
	rows, err := pool.QueryContext(ctx,
		"SELECT members.user_id, members.notify, "+
			"EXISTS (SELECT 1 FROM chat_message_mentions AS mentions "+
			"WHERE mentions.message_id = $1 AND mentions.user_id = members.user_id) AS mentioned, "+
			"EXISTS (SELECT 1 FROM chat_thread_members AS threads "+
			"WHERE threads.root_id = $2 AND threads.user_id = members.user_id "+
			"AND threads.following = 1) AS following, "+
			"EXISTS (SELECT 1 FROM memberships WHERE memberships.workspace_id = members.workspace_id "+
			"AND memberships.user_id = members.user_id AND memberships.role = 'guest') AS guest "+
			"FROM chat_members AS members WHERE members.conversation_id = $3 AND members.user_id <> $4",
		message.ID, message.ThreadRootID, message.ConversationID, sender)
	if err != nil {
		return err
	}
	var members []member
	for rows.Next() {
		var m member
		if err := rows.Scan(&m.userID, &m.notify, &m.mentioned, &m.following, &m.guest); err != nil {
			rows.Close()
			return err
		}
		members = append(members, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(members) == 0 {
		return nil
	}
	var online []id.ID
	if parsed, err := id.Parse(workspaceID); err == nil && message.Mentions.Here {
		online = s.hub.Online(parsed)
	}

	url := "/chat/" + message.ConversationID.String()
	if threadOnly {
		url += "?thread=" + message.ThreadRootID.String()
	}
	title := author
	if !dm {
		title = author + " in #" + name
	}
	var icon *string
	if bot == nil {
		icon = avatarURL(message.AuthorID, avatarUpdatedAt)
	}
	body, err := s.readable(ctx, message, workspaceID, true)
	if err != nil {
		return err
	}
	// A guest does not see public channels, so their names stay out of its notifications.
	guestBody := body
	if strings.Contains(message.Body, "<#") && slices.ContainsFunc(members, func(m member) bool { return bool(m.guest) }) {
		if guestBody, err = s.readable(ctx, message, workspaceID, false); err != nil {
			return err
		}
	}
	type notification struct {
		userID id.ID
		kind   Kind
		notice Notice
	}
	var notices []notification
	for _, m := range members {
		userID, err := id.Parse(m.userID)
		if err != nil {
			continue
		}
		broadcast := message.Mentions.Channel || message.Mentions.Here && slices.Contains(online, userID)
		kind, ok := chatKind(chatAudience{
			dm:         dm,
			notify:     m.notify,
			mentioned:  bool(m.mentioned) || !dm && !threadOnly && broadcast,
			threadOnly: threadOnly,
			following:  bool(m.following),
		})
		if !ok {
			continue
		}
		notice := Notice{Title: title, Body: body, URL: url, Tag: "chat:" + message.ConversationID.String(),
			Sound: kind.sound(), Icon: icon}
		if m.guest {
			notice.Body = guestBody
		}
		notices = append(notices, notification{userID, kind, notice})
	}
	// A few members at a time: one slow push service does not hold up a large channel, and a failure for one
	// member does not stop the others.
	slots := make(chan struct{}, concurrentMembers)
	var wg sync.WaitGroup
	for _, n := range notices {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if err := s.Notify(ctx, n.userID, n.kind, n.notice); err != nil {
				slog.Warn("chat push", "error", err.Error())
			}
		})
	}
	wg.Wait()
	return nil
}

// readable is the body of a message as a notification shows it: names for the mention tokens, one line, short. A
// user token gets the name of a member the message mentions, and a channel token the name of a public channel of
// the message's workspace when publicNames is set (not for a guest). Nothing else is looked up, so the text
// cannot name what its author may not see.
func (s *Service) readable(ctx context.Context, message *chat.MessageRecord, workspaceID string, publicNames bool) (string, error) {
	pool := s.database.Pool()
	mentioned := map[string]string{}
	if strings.Contains(message.Body, "<@") {
		rows, err := pool.QueryContext(ctx,
			"SELECT users.id, users.display_name FROM chat_message_mentions AS mentions "+
				"JOIN users ON users.id = mentions.user_id WHERE mentions.message_id = $1", message.ID)
		if err != nil {
			return "", err
		}
		for rows.Next() {
			var userID, displayName string
			if err := rows.Scan(&userID, &displayName); err != nil {
				rows.Close()
				return "", err
			}
			mentioned[userID] = displayName
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return "", err
		}
	}
	// Each channel is looked up once: the name, or nil for one that is not shown.
	channels := map[string]*string{}
	var text strings.Builder
	rest := message.Body
	for {
		start := strings.IndexByte(rest, '<')
		if start < 0 {
			break
		}
		text.WriteString(rest[:start])
		token := rest[start:]
		end := strings.IndexByte(token, '>')
		if end < 0 {
			rest = token
			break
		}
		inner := token[1:end]
		switch {
		case strings.HasPrefix(inner, "@"):
			text.WriteByte('@')
			if name, ok := mentioned[inner[1:]]; ok {
				text.WriteString(name)
			} else {
				text.WriteString("someone")
			}
		case strings.HasPrefix(inner, "#"):
			channelID := inner[1:]
			if _, looked := channels[channelID]; publicNames && !looked && len(channels) < channelLookups {
				var channelName string
				err := pool.QueryRowContext(ctx, "SELECT name FROM chat_conversations "+
					"WHERE id = $1 AND workspace_id = $2 AND kind = 'public'", channelID, workspaceID).Scan(&channelName)
				switch {
				case errors.Is(err, sql.ErrNoRows):
					channels[channelID] = nil
				case err != nil:
					return "", err
				default:
					channels[channelID] = &channelName
				}
			}
			text.WriteByte('#')
			if channelName := channels[channelID]; channelName != nil {
				text.WriteString(*channelName)
			} else {
				text.WriteString("channel")
			}
		case strings.HasPrefix(inner, "!"):
			text.WriteByte('@')
			text.WriteString(inner[1:])
		default:
			text.WriteString(token[:end+1])
		}
		rest = token[end+1:]
	}
	text.WriteString(rest)
	line := strings.Join(strings.Fields(text.String()), " ")
	switch {
	case line == "" && len(message.Attachments) > 0:
		return "Sent a file", nil
	case line == "" && (message.StickerID != nil || (message.Media != nil && message.Media.Kind == klipy.Sticker)):
		return "Sticker", nil
	case line == "" && message.Media != nil && message.Media.Kind == klipy.Gif:
		return "Sent a GIF", nil
	}
	return short(line, bodyChars), nil
}

// chatAudience is what a chat message is to one member of its conversation.
type chatAudience struct {
	dm bool
	// The member's notify level of the conversation: all, mentions or muted.
	notify string
	// The message names the member, or all members (@channel, @here).
	mentioned bool
	// A thread reply that does not show in the main list.
	threadOnly bool
	// The member follows the thread of the reply.
	following bool
}

// chatKind is the kind of event a chat message is for a member; ok is false when it does not notify them.
func chatKind(a chatAudience) (Kind, bool) {
	switch {
	case a.notify == "muted":
		return "", false
	case a.dm:
		return DirectMessages, true
	case a.mentioned:
		return ChatMentions, true
	case a.threadOnly:
		return ThreadReplies, a.following
	case a.notify == "all":
		return ChannelMessages, true
	}
	return "", false
}
