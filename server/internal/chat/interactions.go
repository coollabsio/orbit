package chat

// interactions.go: clicks on an integration's buttons. A click becomes a
// Slack block_actions payload for the webhook's request URL (the route sends it, signed) with a response_url: a
// token that lets the integration answer five times in thirty minutes by replacing or deleting the message,
// posting a new one, or showing a reply to the member who clicked only.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// responseTTLMillis and responseUses: how long and how often an integration may answer one click (as Slack's
	// response_url).
	responseTTLMillis = 30 * 60 * 1000
	responseUses      = 5
)

// Click is a click, ready to send: where, the secret to sign with, and the payload.
type Click struct {
	WebhookID     id.ID
	ActionID      string
	RequestURL    string
	SigningSecret string
	// Payload is a decoded JSON value: its objects encode with sorted keys.
	Payload map[string]any
}

// ResponseTarget is what an answer through a response_url acts on.
type ResponseTarget struct {
	Target HookTarget
	// The message with the button.
	MessageID id.ID
	// The member who clicked: the reader of an ephemeral reply.
	UserID id.ID
}

func tokenHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// jsonValue is v as a decoded JSON value: objects become maps, so they encode with sorted keys.
func jsonValue(v any) any {
	encoded, err := jsonx.Marshal(v)
	if err != nil {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil
	}
	return value
}

// unixSeconds is milliseconds as Slack's `1700000000.123`.
func unixSeconds(millis int64) string { return fmt.Sprintf("%d.%03d", millis/1000, millis%1000) }

// PrepareClick checks a click by actorID and makes its payload and response token. Only the button's position
// comes from the member; its value is read from the stored message.
func (s *Store) PrepareClick(ctx context.Context, workspaceID, actorID, messageID id.ID, blockID, actionID string,
	key *[32]byte, publicOrigin string) (*Click, error) {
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
	if err := a.requireOpen(); err != nil {
		return nil, err
	}
	// The assistant's buttons open links only.
	if message.Bot == nil || message.Bot.WebhookID == nil || message.Blocks == nil || message.Deleted {
		return nil, ErrNotFound
	}
	blocks, webhookID := *message.Blocks, *message.Bot.WebhookID
	button := FindButton(blocks, blockID, actionID)
	if button == nil {
		return nil, ErrNotFound
	}
	var (
		requestURL string
		stored     []byte
	)
	err = tx.QueryRowContext(ctx,
		"SELECT request_url, signing_secret FROM chat_webhooks "+
			"WHERE id = $1 AND revoked_at IS NULL AND request_url IS NOT NULL", webhookID).
		Scan(&requestURL, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, forbidden("This integration does not take clicks.")
	}
	if err != nil {
		return nil, err
	}
	signingSecret, err := decryptSigningSecret(key, stored)
	if err != nil {
		return nil, err
	}
	var displayName, workspaceName string
	if err := tx.QueryRowContext(ctx, "SELECT display_name FROM users WHERE id = $1", actorID).
		Scan(&displayName); err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(ctx, "SELECT name FROM workspaces WHERE id = $1", workspaceID).
		Scan(&workspaceName); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM chat_action_responses WHERE expires_at < $1", now); err != nil {
		return nil, err
	}
	token := identity.GenerateOpaqueToken()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO chat_action_responses (token_hash, webhook_id, message_id, conversation_id, "+
			"user_id, uses_left, expires_at, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)",
		tokenHash(token), webhookID, message.ID, message.ConversationID, actorID, int64(responseUses),
		now.Int64()+responseTTLMillis, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	var style any
	if button.Style != nil {
		style = string(*button.Style)
	}
	var value any
	if button.Value != nil {
		value = *button.Value
	}
	payload := map[string]any{
		"type":       "block_actions",
		"api_app_id": webhookID.String(),
		"token":      "",
		"trigger_id": identity.GenerateOpaqueToken(),
		"team":       map[string]any{"id": workspaceID.String(), "domain": workspaceName},
		"user": map[string]any{
			"id":       actorID.String(),
			"username": displayName,
			"name":     displayName,
			"team_id":  workspaceID.String(),
		},
		"channel": map[string]any{
			"id":   message.ConversationID.String(),
			"name": a.conversation.Name,
		},
		"container": map[string]any{
			"type":         "message",
			"message_ts":   message.ID.String(),
			"channel_id":   message.ConversationID.String(),
			"is_ephemeral": false,
		},
		"message": map[string]any{
			"type":   "message",
			"ts":     message.ID.String(),
			"text":   message.Body,
			"blocks": jsonValue(blocks),
		},
		"response_url": fmt.Sprintf("%s/api/v1/hooks/chat/%s/responses/%s",
			strings.TrimRight(publicOrigin, "/"), webhookID, token),
		"actions": []any{map[string]any{
			"type":      "button",
			"action_id": actionID,
			"block_id":  blockID,
			"text":      jsonValue(button.Text),
			"value":     value,
			"style":     style,
			"action_ts": unixSeconds(now.Int64()),
		}},
	}
	return &Click{
		WebhookID:     webhookID,
		ActionID:      actionID,
		RequestURL:    requestURL,
		SigningSecret: signingSecret,
		Payload:       payload,
	}, nil
}

// UseResponseToken spends one use of a response token. nil for an unknown, used-up or expired token, or a
// deleted webhook.
func (s *Store) UseResponseToken(ctx context.Context, webhookID id.ID, token string) (*ResponseTarget, error) {
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	response := ResponseTarget{}
	sender := &response.Target.Sender
	err = tx.QueryRowContext(ctx,
		"SELECT r.message_id, r.conversation_id, r.user_id, h.workspace_id, h.name, h.icon_url, "+
			"h.created_by FROM chat_action_responses r "+
			"JOIN chat_webhooks h ON h.id = r.webhook_id AND h.revoked_at IS NULL "+
			"JOIN workspaces w ON w.id = h.workspace_id AND w.deleted_at IS NULL "+
			"WHERE r.token_hash = $1 AND r.webhook_id = $2 AND r.uses_left > 0 AND r.expires_at >= $3",
		tokenHash(token), webhookID, now).Scan(&response.MessageID, &response.Target.ConversationID,
		&response.UserID, &response.Target.WorkspaceID, &sender.Name, &sender.IconURL, &sender.CreatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE chat_action_responses SET uses_left = uses_left - 1 WHERE token_hash = $1",
		tokenHash(token)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	// A response URL only posts; it never reads the channel.
	sender.WebhookID = webhookID
	return &response, nil
}

// original is the message with the button, if it is still this webhook's and in an open channel.
func (s *Store) original(ctx context.Context, q db.Querier, response *ResponseTarget) (*MessageRecord, error) {
	c, err := botConversation(ctx, q, &response.Target)
	if err != nil {
		return nil, err
	}
	if c.ArchivedAt != nil {
		return nil, forbidden("This channel is archived.")
	}
	message, err := s.loadMessage(ctx, q, response.MessageID)
	if err != nil {
		return nil, err
	}
	if message == nil || message.Deleted || message.Bot == nil ||
		message.Bot.WebhookID == nil || *message.Bot.WebhookID != response.Target.Sender.WebhookID {
		return nil, ErrNotFound
	}
	return message, nil
}

// ReplaceBotMessage is replace_original: the message gets the answer's text, blocks, name and icon. It is not
// marked as edited, and its mentions are counted again.
func (s *Store) ReplaceBotMessage(ctx context.Context, response *ResponseTarget, post BotPost) (*Written[MessageRecord], error) {
	maxChars, err := s.MessageMaxChars(ctx)
	if err != nil {
		return nil, err
	}
	body, bot, blocks, err := botMessageParts(post, &response.Target.Sender, maxChars)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	message, err := s.original(ctx, tx, response)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE chat_messages SET bot_name = $1, bot_icon_url = $2, bot_icon_emoji = $3 WHERE id = $4",
		bot.Name, bot.IconURL, bot.IconEmoji, message.ID); err != nil {
		return nil, err
	}
	e, next, err := s.rewriteMessage(ctx, tx, message, body, blocks, nil)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, *next)
}

// DeleteBotMessage is delete_original: the integration owns its message, so no member permission applies.
func (s *Store) DeleteBotMessage(ctx context.Context, response *ResponseTarget) (*Written[struct{}], error) {
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	message, err := s.original(ctx, tx, response)
	if err != nil {
		return nil, err
	}
	e, err := s.removeMessage(ctx, tx, response.Target.WorkspaceID, response.Target.Sender.WebhookID, message, now)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, struct{}{})
}

// EphemeralBotMessage is `ephemeral`: a message that only the member who clicked sees, live, until they
// reload. It is not stored.
func (s *Store) EphemeralBotMessage(ctx context.Context, response *ResponseTarget, post BotPost) (*Written[MessageRecord], error) {
	maxChars, err := s.MessageMaxChars(ctx)
	if err != nil {
		return nil, err
	}
	body, bot, blocks, err := botMessageParts(post, &response.Target.Sender, maxChars)
	if err != nil {
		return nil, err
	}
	if bot.Interactive, err = webhookInteractive(ctx, s.db.Pool(), *bot.WebhookID); err != nil {
		return nil, err
	}
	message := MessageRecord{
		ID:             id.New(),
		ConversationID: response.Target.ConversationID,
		Kind:           KindMessage,
		AuthorID:       response.Target.Sender.CreatedBy,
		Mentions:       MentionsRecord{UserIDs: mentionedUserIDs(body)},
		Body:           body,
		CreatedAt:      timestamp.Now(),
		Attachments:    []ChatFileRecord{},
		Reactions:      []ReactionRecord{},
		ReplyUserIDs:   []id.ID{},
		Bot:            &bot,
		Blocks:         blocksPtr(blocks),
	}
	e := &events{}
	e.user(response.UserID, MessageEphemeral{Message: message})
	return writtenOnly(e, message), nil
}
