package chat

// routes_interactions.go: clicks on an integration's buttons, and the settings that
// make them work. A click is sent at once, signed as Slack signs it, to the webhook's request URL: one try, 3
// seconds, no redirects. The integration answers later through the click's response_url (routes_hooks.go).

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/linkpreview"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

const (
	clickTimeout = 3 * time.Second
	// maxSends is the clicks sent at the same time by one server. More wait.
	maxSends       = 16
	clickUserAgent = "Orbit-Interactivity/1.0 (+https://orbit.dev)"
)

// clickSender sends clicks. Outside development it reaches public addresses only: the dialer refuses the others,
// and an IP address in a URL is checked here.
type clickSender struct {
	client      *http.Client
	sends       chan struct{}
	development bool
}

func newClickSender(development bool) *clickSender {
	dialer := &net.Dialer{Timeout: clickTimeout}
	transport := &http.Transport{Proxy: nil, DialContext: dialer.DialContext}
	if !development {
		transport.DialContext = files.PublicDialer(dialer)
	}
	return &clickSender{
		client: &http.Client{
			Transport: transport,
			Timeout:   clickTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		sends:       make(chan struct{}, maxSends),
		development: development,
	}
}

// send sends one click as a form with the JSON in `payload`, as Slack does.
func (s *clickSender) send(ctx context.Context, click *Click) (int, string) {
	payload, err := jsonx.Marshal(click.Payload)
	if err != nil {
		return 0, "failed"
	}
	return s.postSigned(ctx, click.RequestURL, click.SigningSecret, "application/x-www-form-urlencoded",
		"payload="+formEncode(string(payload)))
}

// formEncode is form_urlencoded's byte serializer: ASCII letters, digits and *-._ stay, a space is +, the rest
// is %XX.
func formEncode(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.IndexByte("*-._", c) >= 0:
			out.WriteByte(c)
		case c == ' ':
			out.WriteByte('+')
		default:
			fmt.Fprintf(&out, "%%%02X", c)
		}
	}
	return out.String()
}

// postSigned posts a body signed with signingSecret to a request URL. The status for any answer; a reason when
// there was none ("" with a status).
func (s *clickSender) postSigned(ctx context.Context, requestURL, signingSecret, contentType, body string) (int, string) {
	scheme, _, ip, ok := linkpreview.ParseWebURL(requestURL)
	if !ok {
		return 0, "invalid_url"
	}
	if !s.sendable(scheme, ip) {
		return 0, "blocked_address"
	}
	select {
	case s.sends <- struct{}{}:
	case <-ctx.Done():
		return 0, "unavailable"
	}
	defer func() { <-s.sends }()
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	signature := sign(signingSecret, timestamp, body)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, strings.NewReader(body))
	if err != nil {
		return 0, "invalid_url"
	}
	request.Header.Set("User-Agent", clickUserAgent)
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("X-Slack-Request-Timestamp", timestamp)
	request.Header.Set("X-Slack-Signature", signature)
	request.Header.Set("X-Orbit-Request-Timestamp", timestamp)
	request.Header.Set("X-Orbit-Signature", signature)
	response, err := s.client.Do(request)
	if err != nil {
		return 0, sendFailure(err)
	}
	response.Body.Close()
	return response.StatusCode, ""
}

// sendFailure is the reqwest error kind of a request that got no answer: a timeout, no connection, or else.
func sendFailure(err error) string {
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" || errors.Is(err, syscall.ECONNREFUSED) {
		return "unreachable"
	}
	return "failed"
}

// sendable is whether an outgoing request may go to a URL: in development anywhere, else https to a public IP
// address or a name (the dialer checks the name's addresses).
func (s *clickSender) sendable(scheme string, ip netip.Addr) bool {
	if s.development {
		return true
	}
	return scheme == "https" && (!ip.IsValid() || files.IsPublicIP(ip))
}

// sign is Slack's request signature: `v0=` and the hex HMAC-SHA256 of `v0:{timestamp}:{body}`.
func sign(secret, timestamp, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + timestamp + ":" + body))
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

func init() {
	extraRoutes = append(extraRoutes, func(r *httpx.Router, h *routes) {
		const ws = "/api/v1/workspaces/{workspace_id}"
		const webhook = ws + "/chat/conversations/{conversation_id}/webhooks/{webhook_id}"
		r.Handle("POST "+ws+"/chat/messages/{message_id}/actions", h.clickAction)
		r.Handle("PUT "+webhook+"/interactivity", h.setInteractivity)
		r.Handle("GET "+webhook+"/signing-secret", func(c *httpx.Ctx) error { return h.signingSecret(c, false) })
		r.Handle("POST "+webhook+"/signing-secret/rotate", func(c *httpx.Ctx) error { return h.signingSecret(c, true) })
		r.Handle("GET "+webhook+"/deliveries", h.listDeliveries)
	})
}

type actionBody struct {
	// The block_id of the block with the button.
	BlockID string `json:"block_id"`
	// The button's action_id.
	ActionID string `json:"action_id"`
}

type actionResult struct {
	OK bool `json:"ok"`
}

type interactivityBody struct {
	// Where clicks go: https (http and local hosts in development). Null turns clicks and events off.
	RequestURL *string `json:"request_url"`
	// Also send each member's message in the channel to the request URL (event_callback), and let the webhook's
	// secret read the channel. Needs a request URL.
	Events bool `json:"events" default:""`
}

type signingSecretBody struct {
	// Checks the X-Slack-Signature of each click.
	SigningSecret string `json:"signing_secret"`
}

func (h *routes) appKey() (*[32]byte, error) {
	if h.services.AppKey == nil {
		return nil, httpx.NewError(http.StatusServiceUnavailable, "app_key_missing", "App key missing",
			"Interactive buttons need the server's app key (ORBIT_APP_KEY).")
	}
	return h.services.AppKey, nil
}

// clickAction sends a click on an integration's button to the integration. The answer comes later through the
// click's response_url; this only says whether the integration took the click.
func (h *routes) clickAction(c *httpx.Ctx) error {
	var body actionBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	messageID, err := pathID(c, "message_id")
	if err != nil {
		return err
	}
	key, err := h.appKey()
	if err != nil {
		return err
	}
	if body.BlockID == alertBlock {
		handled, err := h.alertClick(c, k, messageID, body.ActionID)
		if handled || err != nil {
			return err
		}
	}
	click, err := h.store.PrepareClick(c.Context(), k.workspaceID, k.actorID, messageID, body.BlockID, body.ActionID,
		key, h.services.PublicOrigin)
	if err != nil {
		return problem(err)
	}
	started := time.Now()
	status, reason := h.clicks.send(context.WithoutCancel(c.Context()), click)
	h.recordDelivery(c.Context(), click.WebhookID, click.ActionID, status, reason, started, "chat click delivery record")
	if reason == "" && status >= 200 && status < 300 {
		return c.OK(actionResult{OK: true})
	}
	var detail string
	switch {
	case reason == "":
		detail = fmt.Sprintf("The integration answered HTTP %d.", status)
	case reason == "timeout":
		detail = "The integration did not answer in 3 seconds."
	case reason == "blocked_address":
		detail = "The request URL is not a public https address."
	default:
		detail = "The integration could not be reached."
	}
	return httpx.NewError(http.StatusBadGateway, "integration_failed", "Integration failed", detail)
}

// recordDelivery keeps the result of one send; a failure is only logged.
func (h *routes) recordDelivery(ctx context.Context, webhookID id.ID, actionID string, status int, reason string,
	started time.Time, what string) {
	durationMs := time.Since(started).Milliseconds()
	var statusValue *int64
	var failure *string
	if reason == "" {
		statusValue = new(int64(status))
	} else {
		failure = &reason
	}
	if err := h.store.RecordDelivery(context.WithoutCancel(ctx), webhookID, actionID, statusValue, failure,
		durationMs); err != nil {
		slog.Warn(what, "error", err.Error())
	}
}

// setInteractivity sets where clicks on a webhook's buttons go, or turns clicks off (request_url: null).
func (h *routes) setInteractivity(c *httpx.Ctx) error {
	var body interactivityBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	k, conversationID, webhookID, err := h.webhookPath(c)
	if err != nil {
		return err
	}
	key, err := h.appKey()
	if err != nil {
		return err
	}
	webhook, err := h.store.SetRequestURL(c.Context(), k.workspaceID, k.actorID, conversationID, webhookID,
		body.RequestURL, body.Events, key, h.clicks.development)
	return read(c, webhook, err)
}

// signingSecret is the signing secret that checks this webhook's clicks; rotate makes a new one first, and clicks
// are signed with it at once.
func (h *routes) signingSecret(c *httpx.Ctx, rotate bool) error {
	k, conversationID, webhookID, err := h.webhookPath(c)
	if err != nil {
		return err
	}
	key, err := h.appKey()
	if err != nil {
		return err
	}
	secret, err := h.store.SigningSecret(c.Context(), k.workspaceID, k.actorID, conversationID, webhookID, key, rotate)
	return read(c, signingSecretBody{SigningSecret: secret}, err)
}

// listDeliveries is the last 20 clicks sent to a webhook, newest first.
func (h *routes) listDeliveries(c *httpx.Ctx) error {
	k, conversationID, webhookID, err := h.webhookPath(c)
	if err != nil {
		return err
	}
	deliveries, err := h.store.ListDeliveries(c.Context(), k.workspaceID, k.actorID, conversationID, webhookID)
	return read(c, deliveries, err)
}

// webhookPath is the call and the conversation and webhook ids of a webhook route.
func (h *routes) webhookPath(c *httpx.Ctx) (call, id.ID, id.ID, error) {
	k, err := h.enter(c)
	if err != nil {
		return k, id.ID{}, id.ID{}, err
	}
	conversationID, err := pathID(c, "conversation_id")
	if err != nil {
		return k, id.ID{}, id.ID{}, err
	}
	webhookID, err := pathID(c, "webhook_id")
	return k, conversationID, webhookID, err
}
