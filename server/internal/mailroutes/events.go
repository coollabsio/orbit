package mailroutes

// POST /api/v1/mail/events/{kind}/{route_id}: bounce, complaint and delivery events of a
// send route's provider (spec §5.5, §5.7). No session: the route's secret authenticates the request (mail/events).
// Answers: 200 once handled, for events Orbit does not know too (unknown messages, other types, events older than
// a retry), so the provider stops sending them; 401 for a bad signature or credentials or an old timestamp; 404
// for no such route of the kind; 413 for a body over the kind's limit; 503 to have the provider send it again (the
// database, the SNS certificate, or a bounce of a recipient still being sent). Neither secrets nor payloads are
// logged.

import (
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mail/events"
	"github.com/coollabsio/orbit/server/internal/mail/inbound"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	addRoutes(route{pattern: "POST /api/v1/mail/events/{kind}/{route_id}", handler: (*handlers).postMailEvents})
}

// eventsBodyLimit is the largest event request of each kind: one small JSON event (an SNS envelope can carry
// 256 KiB), a batch of up to 100 queue messages from Cloudflare's Worker.
func eventsBodyLimit(kind events.EventKind) int64 {
	const kib = 1024
	switch kind {
	case events.Resend:
		return 256 * kib
	case events.Ses:
		return 512 * kib
	}
	return 1024 * kib
}

// webhookReply is reply: a JSON {"error": message} with status.
func webhookReply(c *httpx.Ctx, status int, message string) error {
	return c.JSON(status, map[string]string{"error": message})
}

// headerValue is headers.get(name).and_then(to_str().ok()): the first value, when it is visible ASCII.
func headerValue(c *httpx.Ctx, name string) *string {
	values := c.R.Header.Values(name)
	if len(values) == 0 || !visibleASCII(values[0]) {
		return nil
	}
	value := values[0]
	return &value
}

// visibleASCII is HeaderValue::to_str: tab and visible ASCII only.
func visibleASCII(value string) bool {
	for i := 0; i < len(value); i++ {
		if b := value[i]; b != '\t' && (b < 0x20 || b > 0x7e) {
			return false
		}
	}
	return true
}

// readBody reads the request body up to limit bytes; ok false when it is larger (or does not read).
func readBody(c *httpx.Ctx, limit int64) ([]byte, bool) {
	if c.R.Body == nil {
		return []byte{}, true
	}
	body, err := io.ReadAll(io.LimitReader(c.R.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return nil, false
	}
	return body, true
}

// postMailEvents takes the events of a send route's provider. The body is the provider's own format.
func (h *handlers) postMailEvents(c *httpx.Ctx) error {
	kind := c.Path("kind")
	eventKind, okEvent := events.ParseEventKind(kind)
	routeKind, okRoute := mailstore.ParseSendRouteKind(kind)
	routeID, err := id.Parse(c.Path("route_id"))
	if !okEvent || !okRoute || err != nil {
		return eventsNotFound(c)
	}
	route, secrets, err := h.Mail.LoadRoute(c.Context(), routeID)
	if err != nil {
		slog.Warn("mail send route lookup failed", "error", err)
		return webhookReply(c, http.StatusServiceUnavailable, "try again later")
	}
	if route == nil || route.Kind != routeKind {
		return eventsNotFound(c)
	}

	// what can be checked before the body is read: anyone can post to this URL
	var secret events.EventSecret
	switch secrets.Kind {
	case "postshiba", "resend":
		if secrets.WebhookSecret == nil {
			// no events secret yet: the route sends, but its events cannot be checked
			return eventsUnauthorized(c)
		}
		secret = events.HmacSecret(*secrets.WebhookSecret)
	case "mailgun":
		secret = events.HmacSecret(secrets.WebhookSigningKey)
	case "cloudflare":
		secret = events.HmacSecret(secrets.EventSecret)
	case "postmark":
		if inbound.CheckAuth(headerValue(c, "authorization"), secrets.WebhookUser, secrets.WebhookPassword) != nil {
			return eventsUnauthorized(c)
		}
		secret = events.BasicSecret{User: secrets.WebhookUser, Password: secrets.WebhookPassword}
	case "ses":
		// the certificate is fetched once the body names it
	default:
		return eventsNotFound(c)
	}
	var signed bool
	switch eventKind {
	case events.Postshiba:
		signed = headerValue(c, "x-capsule-signature") != nil
	case events.Resend:
		signed = headerValue(c, "svix-signature") != nil
	case events.Cloudflare:
		signed = headerValue(c, "x-orbit-signature") != nil
	case events.Ses:
		signed = route.Settings.TopicArn != nil
	default:
		signed = true
	}
	if !signed {
		return eventsUnauthorized(c)
	}
	body, ok := readBody(c, eventsBodyLimit(eventKind))
	if !ok {
		return webhookReply(c, http.StatusRequestEntityTooLarge, "request too large")
	}
	now := timestamp.Now()
	nowSecs := now.Int64() / 1000

	var parsed []events.ParsedEvent
	if secret != nil {
		headers := []events.Header{}
		for name, values := range c.R.Header {
			for _, value := range values {
				if visibleASCII(value) {
					headers = append(headers, events.Header{Name: name, Value: value})
				}
			}
		}
		if parsed, err = events.VerifyAndParse(eventKind, headers, body, secret, nowSecs); err != nil {
			return eventsRefused(c, err)
		}
	} else {
		var done bool
		if parsed, done, err = h.sesEvents(c, route.Settings.TopicArn, body, nowSecs); err != nil || done {
			return err
		}
	}

	applied, ignored, busy := 0, 0, false
	for i := range parsed {
		outcome, err := h.Mail.ApplyProviderEvent(c.Context(), route.ID, &parsed[i], now)
		if err != nil {
			slog.Warn("mail provider event not applied", "error", err, "kind", kind)
			return webhookReply(c, http.StatusServiceUnavailable, "try again later")
		}
		switch outcome {
		case mailstore.EventApplied:
			applied++
		case mailstore.EventIgnored:
			ignored++
		case mailstore.EventBusy:
			busy = true
		}
	}
	if busy {
		// a bounce of a recipient still being sent; the others are applied, and applying them again changes nothing
		return webhookReply(c, http.StatusServiceUnavailable, "try again later")
	}
	return c.OK(map[string]int{"applied": applied, "ignored": ignored})
}

// sesEvents is SES through SNS: the route's topic and the signature with the certificate at the message's
// SigningCertURL (an SNS host); then it confirms a subscription, or reads the events. done: the response is
// written (or returned as err).
func (h *handlers) sesEvents(c *httpx.Ctx, topicArn *string, body []byte, nowSecs int64) ([]events.ParsedEvent,
	bool, error) {
	if topicArn == nil {
		return nil, true, eventsRefused(c, events.ErrUnauthorized)
	}
	certURL, err := events.SnsCertURL(body, *topicArn)
	if err != nil {
		return nil, true, eventsRefused(c, err)
	}
	if h.Inbound == nil {
		return nil, true, webhookReply(c, http.StatusServiceUnavailable, "mail intake is not running")
	}
	cert, err := h.Inbound.Cert(c.Context(), certURL)
	if err != nil {
		slog.Warn("SNS certificate for mail events not fetched", "error", err)
		return nil, true, webhookReply(c, http.StatusServiceUnavailable, "try again later")
	}
	verified, err := events.VerifySnsEvents(body, *topicArn, cert, nowSecs)
	if err != nil {
		return nil, true, eventsRefused(c, err)
	}
	if !verified.Confirm {
		return verified.Events, false, nil
	}
	if err := h.Inbound.ConfirmSns(c.Context(), verified.SubscribeURL); err != nil {
		slog.Warn("SNS subscription for mail events not confirmed", "error", err)
		return nil, true, webhookReply(c, http.StatusServiceUnavailable, "try again later")
	}
	return nil, true, c.OK(map[string]bool{"confirmed": true})
}

func eventsRefused(c *httpx.Ctx, err error) error {
	var eventErr events.EventError
	if errors.As(err, &eventErr) && eventErr.Kind == events.Malformed {
		return webhookReply(c, http.StatusBadRequest, eventErr.Error())
	}
	return eventsUnauthorized(c)
}

func eventsUnauthorized(c *httpx.Ctx) error {
	return webhookReply(c, http.StatusUnauthorized, "the request is not signed by the provider")
}

func eventsNotFound(c *httpx.Ctx) error {
	return webhookReply(c, http.StatusNotFound, "no such mail send route")
}
