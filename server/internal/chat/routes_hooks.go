package chat

// routes_hooks.go: incoming webhooks. Channel managers make, rotate and delete them; an
// external tool posts a message with POST /api/v1/hooks/chat/{webhook_id}/{secret} and no session. The secret is
// in the path, so error bodies name /api/v1/hooks/chat/{webhook_id} only.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// maxHookBodyBytes is the largest hook body: far above the 40,000-character message ceiling and the Slack fields
// Orbit ignores.
const maxHookBodyBytes = 256 * 1024

// readOnlyDetail is the detail of the error for a read-only workspace.
const readOnlyDetail = "This workspace is read-only because it has no active subscription. Its data stays " +
	"readable and exportable; the owner can subscribe in Settings → Billing."

func init() {
	extraRoutes = append(extraRoutes, func(r *httpx.Router, h *routes) {
		const webhooks = "/api/v1/workspaces/{workspace_id}/chat/conversations/{conversation_id}/webhooks"
		r.Handle("GET "+webhooks, h.listWebhooks)
		r.Handle("POST "+webhooks, h.createWebhook)
		r.Handle("PATCH "+webhooks+"/{webhook_id}", h.updateWebhook)
		r.Handle("DELETE "+webhooks+"/{webhook_id}", h.deleteWebhook)
		r.Handle("POST "+webhooks+"/{webhook_id}/rotate", h.rotateWebhook)
		r.Handle("POST /api/v1/hooks/chat/{webhook_id}/{secret}", h.postIncomingWebhook)
		r.Handle("POST /api/v1/hooks/chat/{webhook_id}/responses/{token}", h.postActionResponse)
	})
}

type webhookBody struct {
	// The author name of its messages: 1–80 characters.
	Name string `json:"name"`
	// An https image for the avatar of its messages.
	IconURL *string `json:"icon_url"`
}

func (b webhookBody) input() WebhookInput { return WebhookInput{Name: b.Name, IconURL: b.IconURL} }

// webhookWithURL is a webhook with its URL. The URL holds the secret and is returned only here.
type webhookWithURL struct {
	Webhook WebhookRecord `json:"webhook"`
	URL     string        `json:"url"`
}

func (h *routes) withURL(created *WebhookWithSecret) webhookWithURL {
	return webhookWithURL{
		Webhook: created.Webhook,
		URL: strings.TrimRight(h.services.PublicOrigin, "/") + "/api/v1/hooks/chat/" + created.Webhook.ID.String() +
			"/" + created.Secret,
	}
}

// listWebhooks is the live incoming webhooks of a channel. Only its creator and workspace owners and admins.
func (h *routes) listWebhooks(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	conversationID, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	webhooks, err := h.store.ListWebhooks(c.Context(), k.workspaceID, k.actorID, conversationID)
	return read(c, webhooks, err)
}

// createWebhook makes an incoming webhook for a channel (at most 10). The response has its URL, once.
func (h *routes) createWebhook(c *httpx.Ctx) error {
	var body webhookBody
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
	created, err := h.store.CreateWebhook(c.Context(), k.workspaceID, k.actorID, conversationID, body.input())
	if err != nil {
		return problem(err)
	}
	return c.Created(h.withURL(created))
}

// updateWebhook renames a webhook or changes its icon. Its URL stays.
func (h *routes) updateWebhook(c *httpx.Ctx) error {
	var body webhookBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, conversationID, webhookID, err := h.webhookPath(c)
	if err != nil {
		return err
	}
	webhook, err := h.store.UpdateWebhook(c.Context(), k.workspaceID, k.actorID, conversationID, webhookID,
		body.input())
	return read(c, webhook, err)
}

// rotateWebhook is a new URL for a webhook. The old URL stops working at once.
func (h *routes) rotateWebhook(c *httpx.Ctx) error {
	k, conversationID, webhookID, err := h.webhookPath(c)
	if err != nil {
		return err
	}
	rotated, err := h.store.RotateWebhook(c.Context(), k.workspaceID, k.actorID, conversationID, webhookID)
	if err != nil {
		return problem(err)
	}
	return c.OK(h.withURL(rotated))
}

// deleteWebhook deletes a webhook. Its URL stops working; the messages it posted stay.
func (h *routes) deleteWebhook(c *httpx.Ctx) error {
	k, conversationID, webhookID, err := h.webhookPath(c)
	if err != nil {
		return err
	}
	if err := h.store.RevokeWebhook(c.Context(), k.workspaceID, k.actorID, conversationID, webhookID); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// hookOK is Slack's answer to a hook: 200 and the text `ok`.
func hookOK(c *httpx.Ctx) error {
	plainText(c.W, http.StatusOK, "ok")
	return nil
}

// incomingPayload is IncomingWebhookPayload: the payload of a Slack incoming webhook. Fields that Orbit does not
// use (channel, unfurl_links) are ignored, so a Slack payload posts as it is. Blocks and attachments are kept as
// decoded JSON values.
type incomingPayload struct {
	text, username, iconURL, iconEmoji, threadTS *string
	mrkdwn                                       *bool
	blocks, attachments                          any
}

// actionResponsePayload is ActionResponsePayload: the message (flattened) and what to do with it.
type actionResponsePayload struct {
	message                         incomingPayload
	replaceOriginal, deleteOriginal bool
	responseType                    *string
}

func (p *incomingPayload) fields() []structField {
	text := func(name string, target **string) structField {
		return structField{name, true, func(v any) (err error) { *target, err = decodeOption(v, decodeString); return }}
	}
	raw := func(name string, target *any) structField {
		return structField{name, true, func(v any) error { *target = v; return nil }}
	}
	return []structField{
		text("text", &p.text),
		{"mrkdwn", true, func(v any) (err error) { p.mrkdwn, err = decodeOption(v, decodeBool); return }},
		raw("blocks", &p.blocks),
		raw("attachments", &p.attachments),
		text("username", &p.username),
		text("icon_url", &p.iconURL),
		text("icon_emoji", &p.iconEmoji),
		text("thread_ts", &p.threadTS),
	}
}

func decodeIncoming(value any) (incomingPayload, error) {
	var p incomingPayload
	fields := p.fields()
	// A JSON array reads field by field (the old server's decoding): an optional field is missing only from a map.
	if seq, ok := value.([]any); ok && len(seq) < len(fields) {
		return p, invalidLength(len(seq), "struct IncomingWebhookPayload with 8 elements")
	}
	return p, decodeStruct(value, "struct IncomingWebhookPayload", fields)
}

// decodeActionResponse reads the flattened payload: a map only.
func decodeActionResponse(value any) (actionResponsePayload, error) {
	var p actionResponsePayload
	if _, ok := value.(map[string]any); !ok {
		return p, invalidType(value, "struct ActionResponsePayload")
	}
	fields := append(p.message.fields(),
		structField{"replace_original", true, func(v any) (err error) { p.replaceOriginal, err = decodeBool(v); return }},
		structField{"delete_original", true, func(v any) (err error) { p.deleteOriginal, err = decodeBool(v); return }},
		structField{"response_type", true, func(v any) (err error) { p.responseType, err = decodeOption(v, decodeString); return }},
	)
	return p, decodeStruct(value, "struct ActionResponsePayload", fields)
}

// readHookJSON is the JSON of a hook body: a JSON body, or a form with the JSON in `payload` (as Slack takes).
func readHookJSON(c *httpx.Ctx) (any, error) {
	contentType, _ := headerText(c.R.Header, "Content-Type")
	mediaType, _, _ := strings.Cut(contentType, ";")
	var form bool
	switch asciiLower(strings.TrimSpace(mediaType)) {
	case "application/json":
	case "application/x-www-form-urlencoded":
		form = true
	default:
		return nil, httpx.NewError(http.StatusUnsupportedMediaType, "unsupported_media_type",
			"Unsupported media type",
			"Send the message as JSON (Content-Type: application/json), or as a form with the JSON in `payload`.")
	}
	data, err := io.ReadAll(io.LimitReader(c.R.Body, maxHookBodyBytes+1))
	if err != nil || len(data) > maxHookBodyBytes {
		return nil, httpx.NewError(http.StatusRequestEntityTooLarge, "payload_too_large", "Payload too large",
			"A webhook message can be at most 64 KiB of JSON.")
	}
	if form {
		data = formPayload(data)
	}
	var value any
	if err := jsonx.Decode(data, &value); err != nil {
		return nil, httpx.NewError(http.StatusBadRequest, "invalid_json", "Invalid JSON",
			"The body must be a JSON object with `text`, `blocks` or `attachments`.")
	}
	return value, nil
}

func invalidHookJSON() *httpx.Error {
	return httpx.NewError(http.StatusBadRequest, "invalid_json", "Invalid JSON",
		"The body must be a JSON object with `text`, `blocks` or `attachments`.")
}

// formPayload is the value of the first `payload` pair of a form, or nothing.
func formPayload(data []byte) []byte {
	for _, pair := range strings.Split(string(data), "&") {
		if pair == "" {
			continue
		}
		name, value, _ := strings.Cut(pair, "=")
		if formDecode(name) == "payload" {
			return []byte(formDecode(value))
		}
	}
	return nil
}

// headerText is the first value when it is visible ASCII.
func headerText(header http.Header, name string) (string, bool) {
	values := header.Values(name)
	if len(values) == 0 {
		return "", false
	}
	for i := 0; i < len(values[0]); i++ {
		if b := values[0][i]; b != '\t' && (b < 0x20 || b > 0x7e) {
			return "", false
		}
	}
	return values[0], true
}

// buildPost is a Slack payload as an integration's post: blocks and attachments checked, mrkdwn converted, what
// Orbit cannot show cut or left out.
func buildPost(payload incomingPayload) (BotPost, error) {
	invalidBlocks := func(err error) error {
		var blocksErr *BlocksError
		detail := err.Error()
		if errors.As(err, &blocksErr) {
			detail = blocksErr.Detail
		}
		return httpx.NewError(http.StatusUnprocessableEntity, "validation_failed", "Validation failed", detail)
	}
	blocks := []MessageBlock{}
	if payload.blocks != nil {
		parsed, err := ParseBlocks(payload.blocks)
		if err != nil {
			return BotPost{}, invalidBlocks(err)
		}
		blocks = parsed
	}
	var attachments []MessageBlock
	if payload.attachments != nil {
		parsed, err := AttachmentBlocks(payload.attachments)
		if err != nil {
			return BotPost{}, invalidBlocks(err)
		}
		attachments = parsed
	}
	var text *string
	if payload.text != nil && rustTrim(*payload.text) != "" {
		text = new(MrkdwnToMarkdown(*payload.text, payload.mrkdwn == nil || *payload.mrkdwn))
	}
	// Without blocks Slack shows text above the attachments; blocks take its place.
	if len(blocks) == 0 && len(attachments) > 0 && text != nil {
		blocks = append(blocks, MessageBlock{MarkdownBlock{Text: cut(*text, MarkdownMaxChars)}})
	}
	blocks = append(blocks, attachments...)
	if err := CheckMessageBlocks(blocks); err != nil {
		return BotPost{}, invalidBlocks(err)
	}
	post := BotPost{}
	if payload.threadTS != nil {
		if ts := rustTrim(*payload.threadTS); ts != "" {
			rootID, err := id.Parse(ts)
			if err != nil {
				return BotPost{}, invalidBlocks(&BlocksError{Detail: "thread_ts: not a message id"})
			}
			post.ThreadRootID = &rootID
		}
	}
	if text != nil {
		// Cut to the instance limit by botMessageParts.
		post.Text = *text
	}
	if len(blocks) > 0 {
		post.Blocks = blocks
	}
	// Slack takes any name and icon; Orbit cuts the name and leaves out what it cannot show.
	if payload.username != nil {
		if name := cut(rustTrim(*payload.username), botNameMaxChars); name != "" {
			post.Username = &name
		}
	}
	if payload.iconURL != nil && urlSchemeIs(rustTrim(*payload.iconURL), "https") && len(*payload.iconURL) <= 2048 {
		post.IconURL = payload.iconURL
	}
	if payload.iconEmoji != nil {
		if name, ok := emojiName(*payload.iconEmoji); ok {
			post.IconEmoji = &name
		}
	}
	return post, nil
}

// requireWritable refuses writes to a read-only workspace (Orbit Cloud without a subscription).
func requireWritable(ctx context.Context, workspaceID id.ID) error {
	readOnly, err := hooks.WorkspaceReadOnly(ctx, workspaceID)
	if err != nil {
		return problem(err)
	}
	if readOnly {
		return httpx.NewError(http.StatusPaymentRequired, "workspace_read_only", "Workspace is read-only",
			readOnlyDetail)
	}
	return nil
}

// hookInstance names the hook without its secret.
func hookInstance(c *httpx.Ctx, suffix string) string {
	return "/api/v1/hooks/chat/" + c.Path("webhook_id") + suffix
}

// postIncomingWebhook posts a message into the webhook's channel as the webhook, and answers `ok` as Slack does.
// No session: the secret in the path is the credential. An unknown id, a wrong secret and a deleted webhook all
// answer 404. The body is JSON, or a form with the JSON in `payload`.
func (h *routes) postIncomingWebhook(c *httpx.Ctx) error {
	instance := hookInstance(c, "")
	fail := func(err error) error { return withInstance(hookProblem(err), instance) }
	webhookID, err := id.Parse(c.Path("webhook_id"))
	if err != nil {
		return fail(ErrNotFound)
	}
	target, err := h.store.FindWebhook(c.Context(), webhookID, c.Path("secret"))
	if err != nil {
		return fail(err)
	}
	if target == nil {
		return fail(ErrNotFound)
	}
	value, err := readHookJSON(c)
	if err != nil {
		return withInstance(err, instance)
	}
	payload, err := decodeIncoming(value)
	if err != nil {
		return withInstance(invalidHookJSON(), instance)
	}
	post, err := buildPost(payload)
	if err != nil {
		return withInstance(err, instance)
	}
	if err := requireWritable(c.Context(), target.WorkspaceID); err != nil {
		return withInstance(err, instance)
	}
	// The webhook is no member, so publish refreshes the states of every connected member, the webhook's creator
	// too.
	written, _, err := publish(c.Context(), h, target.WorkspaceID, target.Sender.WebhookID,
		func(ctx context.Context) (*Written[MessageRecord], error) {
			return h.store.PostAsBot(ctx, *target, post)
		})
	if err != nil {
		return fail(err)
	}
	PushChatMessage(h.store.db, &written.Value)
	return hookOK(c)
}

// postActionResponse is an integration's answer to a click. The token in the path is valid for 30 minutes and 5
// answers; any other token answers 404.
func (h *routes) postActionResponse(c *httpx.Ctx) error {
	instance := hookInstance(c, "/responses")
	fail := func(err error) error {
		if errors.Is(err, ErrNotFound) {
			return httpx.NewError(http.StatusNotFound, "response_url_not_found", "Response URL not found",
				"This response URL is not valid: it was used 5 times, it is older than 30 minutes, or its message is "+
					"gone.").WithInstance(instance)
		}
		return withInstance(hookProblem(err), instance)
	}
	webhookID, err := id.Parse(c.Path("webhook_id"))
	if err != nil {
		return fail(ErrNotFound)
	}
	response, err := h.store.UseResponseToken(c.Context(), webhookID, c.Path("token"))
	if err != nil {
		return fail(err)
	}
	if response == nil {
		return fail(ErrNotFound)
	}
	value, err := readHookJSON(c)
	if err != nil {
		return withInstance(err, instance)
	}
	payload, err := decodeActionResponse(value)
	if err != nil {
		return withInstance(invalidHookJSON(), instance)
	}
	if err := requireWritable(c.Context(), response.Target.WorkspaceID); err != nil {
		return withInstance(err, instance)
	}
	workspaceID, actorID := response.Target.WorkspaceID, response.Target.Sender.WebhookID
	if payload.deleteOriginal {
		if _, _, err := publish(c.Context(), h, workspaceID, actorID,
			func(ctx context.Context) (*Written[struct{}], error) {
				return h.store.DeleteBotMessage(ctx, response)
			}); err != nil {
			return fail(err)
		}
		return hookOK(c)
	}
	post, err := buildPost(payload.message)
	if err != nil {
		return withInstance(err, instance)
	}
	var write func(ctx context.Context) (*Written[MessageRecord], error)
	inChannel := false
	switch {
	case payload.replaceOriginal:
		write = func(ctx context.Context) (*Written[MessageRecord], error) {
			return h.store.ReplaceBotMessage(ctx, response, post)
		}
	case payload.responseType != nil && *payload.responseType == "in_channel":
		inChannel = true
		write = func(ctx context.Context) (*Written[MessageRecord], error) {
			return h.store.PostAsBot(ctx, response.Target, post)
		}
	default:
		write = func(ctx context.Context) (*Written[MessageRecord], error) {
			return h.store.EphemeralBotMessage(ctx, response, post)
		}
	}
	written, _, err := publish(c.Context(), h, workspaceID, actorID, write)
	if err != nil {
		return fail(err)
	}
	if inChannel {
		PushChatMessage(h.store.db, &written.Value)
	}
	return hookOK(c)
}

// hookProblem is the problem of a hook: a not found and an archived channel have their own.
func hookProblem(err error) error {
	var forbiddenErr *ForbiddenError
	switch {
	case errors.Is(err, ErrNotFound):
		return httpx.NewError(http.StatusNotFound, "webhook_not_found", "Webhook not found",
			"This webhook URL is not valid. It may have been deleted or rotated.")
	case errors.As(err, &forbiddenErr):
		return httpx.NewError(http.StatusForbidden, "chat_channel_archived", "Channel archived",
			"The channel of this webhook is archived.")
	}
	return problem(err)
}

// withInstance names instance in the problem of err (the hook path without its secret).
func withInstance(err error, instance string) error {
	var apiErr *httpx.Error
	if errors.As(err, &apiErr) {
		return apiErr.WithInstance(instance)
	}
	return err
}
