package mailroutes

// POST /api/v1/mail/inbound/{kind}/{provider_id}: mail from a provider (provider intake
// design §4). No session: the provider's signature or credentials authenticate the request. The replies tell each
// provider whether to send again: 200 once stored (or when nothing can be delivered), 503 to retry, and the
// provider's own "do not retry" code for a refused request (Postmark 403, Mailgun 406, others 401 or 413).

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mail/inbound"
	"github.com/coollabsio/orbit/server/internal/mailinbound"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	addRoutes(
		route{pattern: "POST /api/v1/mail/inbound/{kind}/{provider_id}", handler: (*handlers).postInbound},
		// Mailgun posts the raw message only to a URL that ends in `mime`
		route{pattern: "POST /api/v1/mail/inbound/{kind}/{provider_id}/mime", handler: (*handlers).postInbound,
			undocumented: true},
	)
}

// postInbound takes a message from a provider's webhook. The body is the provider's own format.
func (h *handlers) postInbound(c *httpx.Ctx) error {
	intake := h.Inbound
	if intake == nil {
		return webhookReply(c, http.StatusServiceUnavailable, "mail intake is not running")
	}
	kind, okKind := mailstore.ParseProviderKind(c.Path("kind"))
	providerID, err := id.Parse(c.Path("provider_id"))
	if !okKind || err != nil {
		return inboundNotFound(c)
	}
	ctx := c.Context()
	provider, secrets, err := intake.Mail().LoadProvider(ctx, providerID)
	if err != nil {
		slog.Warn("mail provider lookup failed", "error", err)
		return webhookReply(c, http.StatusServiceUnavailable, "try again later")
	}
	if provider == nil || provider.Kind != kind {
		return inboundNotFound(c)
	}
	now := timestamp.Now()
	nowSecs := now.Int64() / 1000
	maxBytes := intake.MaxMessageBytes()
	maxRaw := math.MaxInt
	if maxBytes < uint64(math.MaxInt) {
		maxRaw = int(maxBytes)
	}
	header := func(name string) *string { return headerValue(c, name) }
	refused := func(err error, checked bool) error { return h.inboundRefused(c, intake, provider, err, now, checked) }

	// what can be checked before the body is read: anyone can post to this URL
	var signed bool
	switch secrets.Kind {
	case mailstore.ProviderKindPostmark:
		signed = inbound.CheckAuth(header("authorization"), secrets.BasicUser, secrets.BasicPassword) == nil
	case mailstore.ProviderKindCloudflare:
		signed = header("x-orbit-signature") != nil && header("x-orbit-timestamp") != nil &&
			header("x-orbit-from") != nil && header("x-orbit-to") != nil
	case mailstore.ProviderKindPostshiba:
		signed = header("x-capsule-signature") != nil
	case mailstore.ProviderKindResend:
		signed = header("svix-signature") != nil
	default:
		signed = true
	}
	if !signed {
		return refused(inbound.ErrUnauthorized, false)
	}
	release, ok := intake.BodyPermit(ctx)
	if !ok {
		return webhookReply(c, http.StatusServiceUnavailable, "try again later")
	}
	defer release()
	body, ok := readBody(c, int64(inboundBodyLimit(kind, maxRaw)))
	if !ok {
		// only Postmark's credentials are checked before the body
		return refused(inbound.ErrTooLarge, kind == mailstore.ProviderKindPostmark)
	}

	var delivery inbound.Delivery
	switch secrets.Kind {
	case mailstore.ProviderKindCloudflare:
		delivery, err = inbound.CloudflareVerifyAndParse(inbound.CloudflareEnvelope{
			Timestamp: header("x-orbit-timestamp"), Signature: header("x-orbit-signature"),
			From: header("x-orbit-from"), To: header("x-orbit-to")}, body, []byte(secrets.SigningSecret), nowSecs, maxRaw)
	case mailstore.ProviderKindPostmark:
		delivery, err = inbound.PostmarkVerifyAndParse(header("authorization"), body, secrets.BasicUser,
			secrets.BasicPassword, maxRaw)
	case mailstore.ProviderKindMailgun:
		contentType := ""
		if value := header("content-type"); value != nil {
			contentType = *value
		}
		var form []inbound.FormField
		if strings.HasPrefix(contentType, "multipart/form-data") {
			parsed, ok := multipartForm(contentType, body)
			if !ok {
				return refused(inbound.ErrMalformed("form"), false)
			}
			form = parsed
		} else {
			form = inbound.ParseUrlencoded(body)
		}
		parsed, token, err := inbound.MailgunVerifyAndParse(form, []byte(secrets.SigningKey), nowSecs, maxRaw)
		if err != nil {
			return refused(err, true)
		}
		if intake.TokenSeen(token, nowSecs) {
			return refused(inbound.ErrReplay, true)
		}
		result := intake.Deliver(ctx, provider, parsed, now)
		if result.Kind == mailinbound.DeliveryStored || result.Kind == mailinbound.DeliveryNothingDeliverable {
			intake.RememberToken(token, nowSecs)
		}
		return delivered(c, kind, result)
	case mailstore.ProviderKindPostshiba:
		event, err := inbound.PostshibaVerifyWebhook(header("x-capsule-timestamp"), header("x-capsule-signature"),
			body, secrets.WebhookSecret, nowSecs)
		if err != nil {
			return refused(err, true)
		}
		return delivered(c, kind, intake.ReceivePostshiba(ctx, provider, secrets.APIKey, event, now))
	case mailstore.ProviderKindResend:
		event, err := inbound.ResendVerifyWebhook(header("svix-id"), header("svix-timestamp"),
			header("svix-signature"), body, secrets.WebhookSecret, nowSecs)
		if err != nil {
			// a Resend event of another type (sent, bounced, …): nothing to receive
			if errors.Is(err, inbound.ErrMalformed("event_type")) {
				return c.OK(map[string]bool{"ignored": true})
			}
			return refused(err, true)
		}
		for i := 0; i < len(event.EmailID); i++ {
			if b := event.EmailID[i]; !(b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' ||
				b == '-') {
				return refused(inbound.ErrMalformed("email_id"), true)
			}
		}
		return delivered(c, kind, intake.ReceiveResend(ctx, provider, secrets.APIKey, event, now))
	case mailstore.ProviderKindSes:
		result, err := intake.ReceiveSes(ctx, provider, secrets.AccessKeyID, secrets.SecretAccessKey, body, now)
		if err != nil {
			// ReceiveSes notes the errors that come after the SNS signature
			return refused(err, false)
		}
		return delivered(c, kind, result)
	}
	if err != nil {
		return refused(err, true)
	}
	return delivered(c, kind, intake.Deliver(ctx, provider, delivery, now))
}

// inboundRefused is a request the provider must not send again. When checked (the request passed the signature or
// credential check), its error shows on the provider in settings: anyone can post to the URL, so an unchecked
// request, a bad signature or a replay must not hide the provider's real status.
func (h *handlers) inboundRefused(c *httpx.Ctx, intake *mailinbound.ProviderIntake, provider *mailstore.MailProvider,
	err error, now timestamp.Millis, checked bool) error {
	var inboundErr inbound.InboundError
	if !errors.As(err, &inboundErr) {
		inboundErr = inbound.ErrMalformed(err.Error())
	}
	if checked && inboundErr.Kind != inbound.Unauthorized && inboundErr.Kind != inbound.Replay {
		intake.Note(c.Context(), provider, now, inboundErr.Error())
	}
	status := http.StatusUnauthorized
	switch {
	case provider.Kind == mailstore.ProviderKindPostmark:
		status = http.StatusForbidden
	case provider.Kind == mailstore.ProviderKindMailgun:
		status = http.StatusNotAcceptable
	case inboundErr.Kind == inbound.TooLarge:
		status = http.StatusRequestEntityTooLarge
	case inboundErr.Kind == inbound.Malformed:
		status = http.StatusBadRequest
	}
	return webhookReply(c, status, inboundErr.Error())
}

func delivered(c *httpx.Ctx, kind mailstore.ProviderKind, result mailinbound.DeliveryResult) error {
	switch result.Kind {
	case mailinbound.DeliveryStored:
		return c.OK(map[string]int{"stored": result.Receipts, "rejected": result.Rejected})
	case mailinbound.DeliveryNothingDeliverable:
		// Cloudflare's Worker turns `reject` into a bounce while the sender is still connected
		return c.OK(map[string]any{"stored": 0, "reject": mailinbound.RejectText(result.Reason, result.Recipient)})
	case mailinbound.DeliveryConfirmed:
		return c.OK(map[string]bool{"confirmed": true})
	case mailinbound.DeliveryAlreadyHandled:
		return c.OK(map[string]int{"stored": 0})
	case mailinbound.DeliveryTemporary:
		slog.Warn("provider mail not stored", "error", result.Error, "provider", string(kind))
		return webhookReply(c, http.StatusServiceUnavailable, "try again later")
	}
	switch kind {
	case mailstore.ProviderKindPostmark:
		return webhookReply(c, http.StatusForbidden, "message too large")
	case mailstore.ProviderKindMailgun:
		return webhookReply(c, http.StatusNotAcceptable, "message too large")
	}
	return webhookReply(c, http.StatusRequestEntityTooLarge, "message too large")
}

// inboundBodyLimit is the largest body each provider's request may have: JSON escapes (Postmark) and
// percent-encoding (Mailgun) grow a message; Cloudflare sends the raw message; Resend and SES send small events.
func inboundBodyLimit(kind mailstore.ProviderKind, max int) int {
	const mib = 1024 * 1024
	saturatingAdd := func(a, b int) int {
		if a > math.MaxInt-b {
			return math.MaxInt
		}
		return a + b
	}
	saturatingMul := func(a, b int) int {
		if a > math.MaxInt/b {
			return math.MaxInt
		}
		return a * b
	}
	switch kind {
	case mailstore.ProviderKindCloudflare:
		return saturatingAdd(max, 64*1024)
	case mailstore.ProviderKindPostmark:
		return saturatingAdd(saturatingMul(max, 2), mib)
	case mailstore.ProviderKindMailgun:
		return saturatingAdd(saturatingMul(max, 3), mib)
	case mailstore.ProviderKindPostshiba:
		// the JSON event carries the attachments in base64 up to 4 MB
		return 8 * mib
	}
	return 256 * 1024
}

// multipartForm is a multipart/form-data body as name and bytes; ok false when it does not parse.
func multipartForm(contentType string, body []byte) ([]inbound.FormField, bool) {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil || params["boundary"] == "" {
		return nil, false
	}
	reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	form := []inbound.FormField{}
	for {
		part, err := reader.NextRawPart()
		if errors.Is(err, io.EOF) {
			return form, true
		}
		if err != nil {
			return nil, false
		}
		name := part.FormName()
		if name == "" {
			return nil, false
		}
		value, err := io.ReadAll(part)
		if err != nil {
			return nil, false
		}
		form = append(form, inbound.FormField{Name: name, Value: value})
	}
}

func inboundNotFound(c *httpx.Ctx) error {
	return webhookReply(c, http.StatusNotFound, "no such mail provider")
}
