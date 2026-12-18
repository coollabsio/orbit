package chat

// routes_events.go: two-way integrations. With events on, a webhook gets each member's
// message in its channel as a Slack event_callback, signed as its clicks are (routes_interactions.go), and its
// secret reads the channel and its threads with GET /api/v1/hooks/chat/{webhook_id}/messages. The integration
// answers by posting to the webhook URL, with thread_ts for a reply in a thread (routes_hooks.go).

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

func init() {
	extraRoutes = append(extraRoutes, func(r *httpx.Router, h *routes) {
		r.Handle("GET /api/v1/hooks/chat/{webhook_id}/messages", h.readHookMessages)
	})
}

// sendMessageEvents sends a member's new message to each webhook of its channel that has events on. It runs in
// the background: the sender does not wait for the integrations, and a failed send is only recorded in the
// webhook's deliveries.
func sendMessageEvents(h *routes, workspaceID id.ID, message *MessageRecord) {
	if message.Bot != nil || message.Kind != KindMessage {
		return
	}
	key := h.services.AppKey
	if key == nil {
		return
	}
	message = new(*message)
	go func() {
		ctx := context.Background()
		targets, err := h.store.EventTargets(ctx, message.ConversationID, key)
		if err != nil {
			slog.Warn("chat event targets", "error", err.Error())
			return
		}
		if len(targets) == 0 {
			return
		}
		names, _ := h.store.DisplayNames(ctx, []id.ID{message.AuthorID})
		var userName *string
		if name, ok := names[message.AuthorID]; ok {
			userName = &name
		}
		for _, target := range targets {
			kind, event := eventPayload(workspaceID, &target, message, userName)
			body, err := jsonx.Marshal(event)
			if err != nil {
				continue
			}
			started := time.Now()
			status, reason := h.clicks.postSigned(ctx, target.RequestURL, target.SigningSecret, "application/json",
				strings.TrimSuffix(string(body), "\n"))
			h.recordDelivery(ctx, target.WebhookID, kind, status, reason, started, "chat event delivery record")
		}
	}()
}

// mentionsBot is whether text names the integration as @name (any letter case), not as the start of a longer
// word.
func mentionsBot(text, name string) bool {
	text = strings.ToLower(text)
	needle := "@" + strings.ToLower(name)
	for start := 0; ; {
		at := strings.Index(text[start:], needle)
		if at < 0 {
			return false
		}
		end := start + at + len(needle)
		next, size := utf8.DecodeRuneInString(text[end:])
		if size == 0 || !unicode.IsLetter(next) && !unicode.IsNumber(next) && next != '_' && next != '-' {
			return true
		}
		start = end
	}
}

// eventPayload is the Slack Events API body for one message, and its event type: app_mention when it names the
// integration, message otherwise. Ids are Orbit ids: ts is the message id, thread_ts its thread's root.
func eventPayload(workspaceID id.ID, target *EventTarget, message *MessageRecord, userName *string) (string,
	map[string]any) {
	kind := "message"
	if mentionsBot(message.Body, target.Name) {
		kind = "app_mention"
	}
	event := map[string]any{
		"type":     kind,
		"channel":  message.ConversationID.String(),
		"user":     message.AuthorID.String(),
		"text":     message.Body,
		"ts":       message.ID.String(),
		"event_ts": message.ID.String(),
	}
	if message.ThreadRootID != nil {
		event["thread_ts"] = message.ThreadRootID.String()
	}
	if userName != nil {
		event["user_profile"] = map[string]any{"name": *userName, "display_name": *userName, "real_name": *userName}
	}
	return kind, map[string]any{
		"type":       "event_callback",
		"team_id":    workspaceID.String(),
		"api_app_id": target.WebhookID.String(),
		"event_id":   "Ev" + message.ID.String(),
		"event_time": int64(message.CreatedAt) / 1000,
		"event":      event,
	}
}

// hookMessagesQuery is the query of the hook messages route: unknown parameters are ignored.
type hookMessagesQuery struct {
	// The root of a thread: its replies, oldest first. Without it, the channel's main list.
	threadTS *string
	// Messages older than this message id, for the next page.
	before *string
	// 1–100 messages; 50 by default.
	limit *uint64
}

// parseHookMessagesQuery reads the pairs in order; unknown parameters are ignored, a repeated or unparsable one
// is the error text.
func parseHookMessagesQuery(raw string) (hookMessagesQuery, string) {
	var q hookMessagesQuery
	const prefix = "Failed to deserialize query string: "
	for _, pair := range strings.Split(raw, "&") {
		if pair == "" {
			continue
		}
		name, value, _ := strings.Cut(pair, "=")
		name, value = formDecode(name), formDecode(value)
		var text **string
		switch name {
		case "thread_ts":
			text = &q.threadTS
		case "before":
			text = &q.before
		case "limit":
			if q.limit != nil {
				return q, prefix + "duplicate field `limit`"
			}
			n, problem := parseU64(value)
			if problem != "" {
				return q, prefix + "limit: " + problem
			}
			q.limit = &n
			continue
		default:
			continue
		}
		if *text != nil {
			return q, prefix + "duplicate field `" + name + "`"
		}
		*text = &value
	}
	return q, ""
}

// HookMessage is one message as an integration reads it, in Slack's shape.
type HookMessage struct {
	// Always message.
	Type string `json:"type"`
	// The message id.
	TS string `json:"ts"`
	// The root of its thread; for a root with replies, its own id.
	ThreadTS *string `json:"thread_ts,omitempty"`
	// The member who wrote it; for an integration's message, the member who set it up.
	User string `json:"user"`
	// The display name of user, or the integration's name for its messages.
	Username *string `json:"username"`
	// The webhook that posted it; absent for members' messages.
	BotID *string `json:"bot_id,omitempty"`
	// Markdown with mention tokens (<@user_id>); empty for a deleted message.
	Text       string `json:"text"`
	ReplyCount *int64 `json:"reply_count,omitempty"`
}

type HookMessages struct {
	OK bool `json:"ok"`
	// Oldest first.
	Messages []HookMessage `json:"messages"`
	// Send it as before for the older page; null on the oldest page.
	NextBefore *string `json:"next_before"`
}

// readHookMessages reads the webhook's channel, or one thread of it, for an integration with events on. The
// credential is the webhook URL's secret in Authorization: Bearer <secret>.
func (h *routes) readHookMessages(c *httpx.Ctx) error {
	query, rejection := parseHookMessagesQuery(c.R.URL.RawQuery)
	if rejection != "" {
		plainText(c.W, http.StatusBadRequest, rejection)
		return nil
	}
	instance := hookInstance(c, "/messages")
	fail := func(err error) error {
		if errors.Is(err, ErrNotFound) {
			return withInstance(hookProblem(err), instance)
		}
		return withInstance(problem(err), instance)
	}
	authorization, _ := headerText(c.R.Header, "Authorization")
	secret, found := strings.CutPrefix(authorization, "Bearer ")
	if !found {
		secret = ""
	}
	webhookID, err := id.Parse(c.Path("webhook_id"))
	if err != nil {
		return fail(ErrNotFound)
	}
	// A webhook without events can only post: its URL may sit in a CI config, so it must not also read the
	// channel.
	target, err := h.store.FindWebhook(c.Context(), webhookID, rustTrim(secret))
	if err != nil {
		return fail(err)
	}
	if target == nil || !target.Events {
		return fail(ErrNotFound)
	}
	parse := func(value *string, field string) (*id.ID, error) {
		if value == nil {
			return nil, nil
		}
		parsed, err := id.Parse(*value)
		if err != nil {
			return nil, withInstance(problem(invalid(field)), instance)
		}
		return &parsed, nil
	}
	threadRootID, err := parse(query.threadTS, "thread_ts")
	if err != nil {
		return err
	}
	before, err := parse(query.before, "before")
	if err != nil {
		return err
	}
	page, err := h.store.ReadAsBot(c.Context(), target, threadRootID, MessageCursor{Before: before, Limit: query.limit})
	if err != nil {
		return fail(err)
	}
	authors := make([]id.ID, 0, len(page.Items))
	for _, message := range page.Items {
		authors = append(authors, message.AuthorID)
	}
	slices.SortFunc(authors, func(a, b id.ID) int { return strings.Compare(a.String(), b.String()) })
	authors = slices.Compact(authors)
	names, err := h.store.DisplayNames(c.Context(), authors)
	if err != nil {
		return fail(err)
	}
	messages := []HookMessage{}
	for _, message := range page.Items {
		if message.Kind != KindMessage {
			continue
		}
		hook := HookMessage{Type: "message", TS: message.ID.String(), User: message.AuthorID.String()}
		if message.ThreadRootID != nil {
			hook.ThreadTS = new(message.ThreadRootID.String())
		} else if message.ReplyCount > 0 {
			hook.ThreadTS = new(message.ID.String())
			hook.ReplyCount = new(message.ReplyCount)
		}
		if message.Bot != nil {
			hook.Username = new(message.Bot.Name)
			hook.BotID = new(BotAssistant)
			if message.Bot.WebhookID != nil {
				hook.BotID = new(message.Bot.WebhookID.String())
			}
		} else if name, ok := names[message.AuthorID]; ok {
			hook.Username = &name
		}
		if !message.Deleted {
			hook.Text = message.Body
		}
		messages = append(messages, hook)
	}
	var nextBefore *string
	if page.Before != nil {
		nextBefore = new(page.Before.String())
	}
	return c.OK(HookMessages{OK: true, Messages: messages, NextBefore: nextBefore})
}
