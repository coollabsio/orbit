package webhooks

// delivery.go: webhook.deliver sends one delivery, signed as Standard Webhooks signs it
// (https://www.standardwebhooks.com/). Any 2xx answer delivers it; anything else is retried with the default
// backoff until the last attempt, which marks it failed. Redirects are not followed.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/linkpreview"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	sendTimeout  = 10 * time.Second
	userAgent    = "Orbit-Webhooks/1.0"
	secretPrefix = "whsec_"
)

// Deliverer sends deliveries. Outside development it reaches public https addresses only.
type Deliverer struct {
	database    *db.Database
	appKey      *[32]byte
	client      *http.Client
	development bool
}

func NewDeliverer(database *db.Database, appKey *[32]byte, development bool) *Deliverer {
	dialer := &net.Dialer{Timeout: sendTimeout}
	transport := &http.Transport{
		Proxy:              nil,
		DialContext:        dialer.DialContext,
		ForceAttemptHTTP2:  true,
		DisableCompression: true,
	}
	if !development {
		transport.DialContext = files.PublicDialer(dialer)
	}
	return &Deliverer{
		database: database,
		appKey:   appKey,
		client: &http.Client{
			Transport: transport,
			Timeout:   sendTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		development: development,
	}
}

// send posts body and returns the answer's status, or why there was none.
func (d *Deliverer) send(ctx context.Context, url, secret, eventID, eventType, body string) (int, string) {
	scheme, _, ip, ok := linkpreview.ParseWebURL(url)
	if !ok {
		return 0, "blocked_address"
	}
	// chat_routes::interactions::sendable
	if !d.development && (scheme != "https" || ip.IsValid() && !files.IsPublicIP(ip)) {
		return 0, "blocked_address"
	}
	key, ok := secretKey(secret)
	if !ok {
		return 0, "secret_unreadable"
	}
	timestamp := strconv.FormatInt(floorDiv(time.Now().UnixMilli(), 1000), 10)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return 0, "failed"
	}
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("Accept", "*/*")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("webhook-id", eventID)
	request.Header.Set("webhook-timestamp", timestamp)
	request.Header.Set("webhook-signature", sign(key, eventID, timestamp, body))
	request.Header.Set("orbit-event-type", eventType)
	response, err := d.client.Do(request)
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

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// Deliver is the webhook.deliver job handler.
func (d *Deliverer) Deliver(ctx context.Context, job jobs.JobContext) error {
	// A running send finishes during the drain (30 s, above the 10 s send timeout): shutdown does
	// not cut a send short and record it as a failed attempt.
	ctx = context.WithoutCancel(ctx)
	var payload map[string]json.RawMessage
	_ = json.Unmarshal(job.Job.Payload, &payload)
	var text string
	var deliveryID id.ID
	parsed := json.Unmarshal(payload["delivery_id"], &text) == nil
	if parsed {
		var err error
		deliveryID, err = id.Parse(text)
		parsed = err == nil
	}
	if !parsed {
		return jobs.Permanent(DeliverJob + " needs a delivery_id")
	}
	jobID := job.Job.ID.String()
	retryable := func(err error) error { return jobs.Retryable("webhook delivery: " + err.Error()) }
	var (
		state, body, eventID, eventType, subscriptionID, url string
		currentJob                                           *string
		signingSecret                                        []byte
		enabled, workspaceLive, projectLive, agentSuspended  int64
	)
	err := d.database.Pool().QueryRowContext(ctx, "SELECT d.state, d.job_id, d.body, d.event_id, d.event_type, "+
		"d.subscription_id, s.url, s.signing_secret, s.enabled, "+
		"(SELECT COUNT(*) FROM workspaces w WHERE w.id = d.workspace_id AND w.deleted_at IS NULL) AS workspace_live, "+
		"CASE WHEN d.event_type IN ('agent.dm','agent.chat_mention') THEN (SELECT COUNT(*) FROM chat_members m JOIN chat_messages msg ON msg.conversation_id=m.conversation_id WHERE m.conversation_id=d.project_id AND m.user_id=s.agent_id AND m.workspace_id=d.workspace_id AND msg.id=d.resource_id AND msg.deleted_at IS NULL) ELSE "+
		"(SELECT COUNT(*) FROM projects p JOIN webhook_subscription_projects sp "+
		"ON sp.project_id = p.id AND sp.subscription_id = d.subscription_id "+
		"WHERE p.id = d.project_id AND p.deleted_at IS NULL AND (s.agent_id IS NULL OR "+access.UserSeesProjectSQL("p.id", "s.agent_id")+")) END AS project_live, "+
		"(SELECT COUNT(*) FROM users u WHERE u.id = s.agent_id AND u.suspended_at IS NOT NULL) AS agent_suspended "+
		"FROM webhook_deliveries d JOIN webhook_subscriptions s ON s.id = d.subscription_id WHERE d.id = $1",
		deliveryID).Scan(&state, &currentJob, &body, &eventID, &eventType, &subscriptionID, &url, &signingSecret,
		&enabled, &workspaceLive, &projectLive, &agentSuspended)
	if errors.Is(err, sql.ErrNoRows) {
		// The subscription was deleted with its deliveries.
		return nil
	}
	if err != nil {
		return retryable(err)
	}
	// Only the delivery's current job sends it: an older one was cancelled or replaced.
	if state != "pending" || currentJob == nil || *currentJob != jobID {
		return nil
	}
	subscription, err := id.Parse(subscriptionID)
	if err != nil {
		return jobs.Permanent("invalid webhook identifier")
	}
	now := timestamp.Now()
	if enabled == 0 || workspaceLive == 0 || projectLive == 0 || agentSuspended != 0 {
		if _, err := d.database.Pool().ExecContext(ctx, "UPDATE webhook_deliveries SET state = 'cancelled', "+
			"updated_at = $1 WHERE id = $2 AND state = 'pending' AND job_id = $3", now, deliveryID, jobID); err != nil {
			return retryable(err)
		}
		return nil
	}

	var secret, reason string
	switch {
	case d.appKey == nil:
		reason = "app_key_missing"
	default:
		if secret, err = secretbox.DecryptSecret(d.appKey, signingSecret); err != nil {
			reason = "secret_unreadable"
		}
	}
	secretFailed := reason != ""
	status := 0
	if !secretFailed {
		status, reason = d.send(ctx, url, secret, eventID, eventType, body)
	}
	delivered := reason == "" && status >= 200 && status < 300
	// A server without its key cannot sign until an operator fixes it: no point retrying.
	lastAttempt := secretFailed || job.Claim.Attempt >= job.Job.MaxAttempts
	newState := "pending"
	if delivered {
		newState = "succeeded"
	} else if lastAttempt {
		newState = "failed"
	}
	var lastStatus *int64
	var lastError *string
	switch {
	case reason != "":
		lastError = &reason
	case delivered:
		lastStatus = ptr(int64(status))
	default:
		lastStatus = ptr(int64(status))
		lastError = ptr("http_status")
	}
	var deliveredAt *timestamp.Millis
	if delivered {
		deliveredAt = &now
	}
	if _, err := d.database.Pool().ExecContext(ctx, "UPDATE webhook_deliveries SET attempt_count = attempt_count + 1, "+
		"last_status = $1, last_error = $2, last_attempt_at = $3, state = $4, delivered_at = $5, updated_at = $6 "+
		"WHERE id = $7 AND job_id = $8 AND state = 'pending'",
		lastStatus, lastError, now, newState, deliveredAt, now, deliveryID, jobID); err != nil {
		return retryable(err)
	}
	if newState != "pending" {
		if err := prune(ctx, d.database, subscription, now); err != nil {
			slog.Warn("webhook delivery pruning", "error", err)
		}
	}
	failure := reason
	if lastStatus != nil {
		failure = fmt.Sprintf("the endpoint answered HTTP %d", *lastStatus)
	}
	switch newState {
	case "succeeded":
		return nil
	case "failed":
		return jobs.Permanent(failure)
	}
	return jobs.Retryable(failure)
}

func ptr[T any](value T) *T { return &value }

// NewSecret is a new signing secret: whsec_ and 32 random bytes in base64.
func NewSecret() string {
	var bytes [32]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		panic(err)
	}
	return secretPrefix + base64.StdEncoding.EncodeToString(bytes[:])
}

// secretKey is the HMAC key of a whsec_ secret.
func secretKey(secret string) ([]byte, bool) {
	encoded, ok := strings.CutPrefix(secret, secretPrefix)
	if !ok {
		return nil, false
	}
	key, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(key) == 0 {
		return nil, false
	}
	return key, true
}

// sign is `v1,` and the base64 HMAC-SHA256 of `{id}.{timestamp}.{body}`.
func sign(key []byte, eventID, timestamp, body string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(eventID + "." + timestamp + "." + body))
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
