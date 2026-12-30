package webhooks

// routes.go: /api/v1/workspaces/{workspace_id}/webhooks, where workspace owners and admins
// (integrations.manage) manage subscriptions and look at their deliveries. The public API serves the same
// handlers to personal tokens with webhooks:manage: each handler takes the token's principal, nil for a session.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/session"
)

const (
	base           = "/api/v1/workspaces/{workspace_id}/webhooks"
	maxNameChars   = 100
	maxProjects    = 200
	webhookPathKey = "webhook_id"
)

// Handlers holds the webhook handlers and their state.
type Handlers struct {
	db          *db.Database
	auth        *session.Authenticator
	appKey      *[32]byte
	development bool
}

func NewHandlers(database *db.Database, auth *session.Authenticator, appKey *[32]byte, development bool) *Handlers {
	return &Handlers{db: database, auth: auth, appKey: appKey, development: development}
}

// Register adds the web app's routes (webhook_router): the session caller.
func Register(r *httpx.Router, h *Handlers) {
	session := func(handler func(*httpx.Ctx, *apitokens.Principal) error) httpx.Handler {
		return func(c *httpx.Ctx) error { return handler(c, nil) }
	}
	r.Handle("GET "+base, session(h.List))
	r.Handle("POST "+base, session(h.Create))
	r.Handle("GET "+base+"/{webhook_id}", session(h.Get))
	r.Handle("PATCH "+base+"/{webhook_id}", session(h.Update))
	r.Handle("DELETE "+base+"/{webhook_id}", session(h.Delete))
	r.Handle("POST "+base+"/{webhook_id}/rotate-secret", session(h.RotateSecret))
	r.Handle("GET "+base+"/{webhook_id}/deliveries", session(h.ListDeliveries))
	r.Handle("POST "+base+"/{webhook_id}/deliveries/{delivery_id}/retry", session(h.RetryDelivery))
}

// CreateBody is WebhookCreateBody.
type CreateBody struct {
	AgentID *id.ID `json:"agent_id"`
	// 1 to 100 characters.
	Name string `json:"name"`
	// A public https URL (development also takes http and local hosts).
	URL string `json:"url"`
	// At least one.
	EventTypes []EventType `json:"event_types"`
	// Live projects of the workspace whose tasks send events; at least one.
	ProjectIDs []idText `json:"project_ids"`
	Enabled    bool     `json:"enabled" default:""`
}

// UpdateBody is WebhookUpdateBody: omitted fields keep their value. Turning a subscription off cancels its
// pending deliveries.
type UpdateBody struct {
	Name       *string      `json:"name"`
	URL        *string      `json:"url"`
	EventTypes *[]EventType `json:"event_types"`
	ProjectIDs *[]idText    `json:"project_ids"`
	Enabled    *bool        `json:"enabled"`
}

// idText is one string of a list of ids: null is a 400.
type idText string

func (t *idText) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return fmt.Errorf("invalid type: null, expected a string")
	}
	return json.Unmarshal(data, (*string)(t))
}

// Created is WebhookCreated: a subscription and its signing secret, which is shown only here.
type Created struct {
	Subscription
	// whsec_…: verifies the webhook-signature header. Shown once.
	SigningSecret string `json:"signing_secret"`
}

// SigningSecret is WebhookSigningSecret.
type SigningSecret struct {
	// whsec_…: verifies the webhook-signature header from now on. Shown once.
	SigningSecret string `json:"signing_secret"`
}

// call is one authorized request (Call): the caller manages integrations of the workspace. The caller is the
// signed-in member, or, on the public API, the creator of a personal token with webhooks:manage. Both are checked
// for integrations.manage on every request, so a creator who lost it is refused.
type call struct {
	h           *Handlers
	c           *httpx.Ctx
	workspaceID id.ID
	actorID     id.ID
}

func (h *Handlers) call(c *httpx.Ctx, token *apitokens.Principal) (*call, error) {
	var actorID id.ID
	if token != nil {
		// Service accounts act as the workspace owner, so they never manage webhooks.
		if !token.Allows(apitokens.WebhooksManage) || token.ServiceAccount != nil {
			return nil, httpx.NewError(http.StatusForbidden, "insufficient_scope", "Insufficient scope",
				"The API token does not have the scope that this request needs.")
		}
		actorID = token.ActorID
	} else {
		s, err := h.auth.Require(c)
		if err != nil {
			return nil, err
		}
		actorID = s.User.ID
	}
	workspaceID, err := id.Parse(c.Path("workspace_id"))
	if err != nil || token != nil && token.WorkspaceID != workspaceID {
		return nil, notFound()
	}
	actor, err := access.Actor(c.Context(), h.db.Pool(), workspaceID, actorID)
	if err != nil {
		return nil, httpx.Internal(err)
	}
	if actor == nil {
		return nil, notFound()
	}
	if !actor.Can(policy.IntegrationsManage) {
		return nil, httpx.NewError(http.StatusForbidden, "webhook_manager_required", "Manager required",
			"Only workspace owners and admins can manage webhooks.")
	}
	return &call{h: h, c: c, workspaceID: workspaceID, actorID: actorID}, nil
}

func notFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "webhook_not_found", "Webhook not found", "The webhook was not found.")
}

func (k *call) id(value string) (id.ID, error) {
	parsed, err := id.Parse(value)
	if err != nil {
		return id.ID{}, notFound()
	}
	return parsed, nil
}

func (k *call) seal(secret string) ([]byte, error) {
	if k.h.appKey == nil {
		return nil, httpx.NewError(http.StatusServiceUnavailable, "app_key_missing", "App key missing",
			"Webhook signing secrets need the server's app key (ORBIT_APP_KEY).")
	}
	sealed, err := secretbox.EncryptSecret(k.h.appKey, secret)
	if err != nil {
		return nil, httpx.Internal(fmt.Errorf("could not encrypt the secret: %w", err))
	}
	return sealed, nil
}

func (k *call) ctx() context.Context { return k.c.Context() }

func (k *call) subscription(q db.Querier, webhook string) (*Subscription, error) {
	subscriptionID, err := k.id(webhook)
	if err != nil {
		return nil, err
	}
	found, err := getSubscription(k.ctx(), q, k.workspaceID, subscriptionID)
	if err != nil {
		return nil, httpx.Internal(err)
	}
	if found == nil {
		return nil, notFound()
	}
	return found, nil
}

func (k *call) audit(tx *sql.Tx, action string, webhookID id.ID, metadata map[string]any, now timestamp.Millis) error {
	if err := audit.Record(k.ctx(), tx, k.workspaceID, audit.Entry{ActorID: &k.actorID, Action: action,
		Outcome: audit.Success, ResourceType: "webhook", ResourceID: &webhookID, RequestID: k.c.RequestID(),
		Metadata: metadata, Now: now}); err != nil {
		return httpx.Internal(err)
	}
	return nil
}

func (k *call) commit(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return httpx.Internal(err)
	}
	return nil
}

// checked checks a full set of fields, as stored.
func (k *call) checked(tx *sql.Tx, name, url string, types []EventType, projectIDs []idText) (newSubscription, error) {
	name = strings.TrimFunc(name, unicode.IsSpace)
	if name == "" || utf8.RuneCountInString(name) > maxNameChars {
		return newSubscription{}, httpx.Validation("name")
	}
	url, ok := chat.CleanRequestURL(url, k.h.development)
	if !ok {
		return newSubscription{}, httpx.Validation("url")
	}
	types = slices.Clone(types)
	slices.Sort(types)
	types = slices.Compact(types)
	if len(types) == 0 {
		return newSubscription{}, httpx.Validation("event_types")
	}
	projects := make([]id.ID, 0, len(projectIDs))
	for _, text := range projectIDs {
		projectID, err := id.Parse(string(text))
		if err != nil {
			return newSubscription{}, httpx.Validation("project_ids")
		}
		projects = append(projects, projectID)
	}
	slices.SortFunc(projects, func(a, b id.ID) int { return strings.Compare(a.String(), b.String()) })
	projects = slices.Compact(projects)
	if len(projects) == 0 || len(projects) > maxProjects {
		return newSubscription{}, httpx.Validation("project_ids")
	}
	exist, err := projectsExist(k.ctx(), tx, k.workspaceID, projects)
	if err != nil {
		return newSubscription{}, httpx.Internal(err)
	}
	if !exist {
		return newSubscription{}, httpx.Validation("project_ids")
	}
	return newSubscription{name: name, url: url, eventTypes: types, projectIDs: projects}, nil
}

func (k *call) read() (*sql.Tx, error) {
	tx, err := k.h.db.Transaction(k.ctx())
	if err != nil {
		return nil, httpx.Internal(err)
	}
	return tx, nil
}

func (k *call) write() (*sql.Tx, error) {
	tx, err := k.h.db.ImmediateTransaction(k.ctx())
	if err != nil {
		return nil, httpx.Internal(err)
	}
	return tx, nil
}

// List is the workspace's webhook subscriptions, oldest first.
func (h *Handlers) List(c *httpx.Ctx, token *apitokens.Principal) error {
	k, err := h.call(c, token)
	if err != nil {
		return err
	}
	tx, err := k.read()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	subscriptions, err := listSubscriptions(k.ctx(), tx, k.workspaceID)
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(subscriptions)
}

// Create subscribes a URL to task events of some projects. The answer holds the signing secret, once.
func (h *Handlers) Create(c *httpx.Ctx, token *apitokens.Principal) error {
	k, err := h.call(c, token)
	if err != nil {
		return err
	}
	body := CreateBody{Enabled: true}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	signingSecret := NewSecret()
	sealed, err := k.seal(signingSecret)
	if err != nil {
		return err
	}
	now := timestamp.Now()
	tx, err := k.write()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	input, err := k.checked(tx, body.Name, body.URL, body.EventTypes, body.ProjectIDs)
	if err != nil {
		return err
	}
	if err = k.checkAgent(tx, body.AgentID, input, true); err != nil {
		return err
	}
	input.agent = body.AgentID
	input.enabled = body.Enabled
	subscriptionID, err := insertSubscription(k.ctx(), tx, k.workspaceID, k.actorID, input, sealed, now)
	if err != nil {
		return httpx.Internal(err)
	}
	if err := k.audit(tx, "webhook.created", subscriptionID,
		map[string]any{"name": input.name, "event_types": input.eventTypes}, now); err != nil {
		return err
	}
	subscription, err := getSubscription(k.ctx(), tx, k.workspaceID, subscriptionID)
	if err != nil || subscription == nil {
		return httpx.Internal(fmt.Errorf("webhook missing after insert: %v", err))
	}
	if err := k.commit(tx); err != nil {
		return err
	}
	return c.Created(Created{Subscription: *subscription, SigningSecret: signingSecret})
}

// Get is one subscription.
func (h *Handlers) Get(c *httpx.Ctx, token *apitokens.Principal) error {
	k, err := h.call(c, token)
	if err != nil {
		return err
	}
	tx, err := k.read()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	subscription, err := k.subscription(tx, c.Path(webhookPathKey))
	if err != nil {
		return err
	}
	return c.OK(subscription)
}

// Update changes a subscription. Turning it off cancels its pending deliveries.
func (h *Handlers) Update(c *httpx.Ctx, token *apitokens.Principal) error {
	k, err := h.call(c, token)
	if err != nil {
		return err
	}
	var body UpdateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	now := timestamp.Now()
	tx, err := k.write()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	webhook := c.Path(webhookPathKey)
	current, err := k.subscription(tx, webhook)
	if err != nil {
		return err
	}
	name, url, types := current.Name, current.URL, current.EventTypes
	if body.Name != nil {
		name = *body.Name
	}
	if body.URL != nil {
		url = *body.URL
	}
	if body.EventTypes != nil {
		types = *body.EventTypes
	}
	var projectIDs []idText
	if body.ProjectIDs != nil {
		projectIDs = *body.ProjectIDs
	} else {
		for _, projectID := range current.ProjectIDs {
			projectIDs = append(projectIDs, idText(projectID.String()))
		}
	}
	input, err := k.checked(tx, name, url, types, projectIDs)
	if err != nil {
		return err
	}
	input.enabled = current.Enabled
	if body.Enabled != nil {
		input.enabled = *body.Enabled
	}
	if err = k.checkAgent(tx, current.AgentID, input, input.enabled); err != nil {
		return err
	}
	if err := updateSubscription(k.ctx(), tx, current.ID, input, now); err != nil {
		return httpx.Internal(err)
	}
	if err := k.audit(tx, "webhook.updated", current.ID,
		map[string]any{"name": input.name, "enabled": input.enabled, "event_types": input.eventTypes}, now); err != nil {
		return err
	}
	subscription, err := k.subscription(tx, webhook)
	if err != nil {
		return err
	}
	if err := k.commit(tx); err != nil {
		return err
	}
	return c.OK(subscription)
}

// Delete deletes a subscription with its deliveries; pending ones are not sent.
func (h *Handlers) Delete(c *httpx.Ctx, token *apitokens.Principal) error {
	k, err := h.call(c, token)
	if err != nil {
		return err
	}
	now := timestamp.Now()
	tx, err := k.write()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := k.subscription(tx, c.Path(webhookPathKey))
	if err != nil {
		return err
	}
	if err := deleteSubscription(k.ctx(), tx, current.ID); err != nil {
		return httpx.Internal(err)
	}
	if err := k.audit(tx, "webhook.deleted", current.ID, map[string]any{"name": current.Name}, now); err != nil {
		return err
	}
	if err := k.commit(tx); err != nil {
		return err
	}
	return c.NoContent()
}

// RotateSecret replaces the signing secret. Deliveries sent from now on, retries included, use the new one.
func (h *Handlers) RotateSecret(c *httpx.Ctx, token *apitokens.Principal) error {
	k, err := h.call(c, token)
	if err != nil {
		return err
	}
	signingSecret := NewSecret()
	sealed, err := k.seal(signingSecret)
	if err != nil {
		return err
	}
	now := timestamp.Now()
	tx, err := k.write()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := k.subscription(tx, c.Path(webhookPathKey))
	if err != nil {
		return err
	}
	if err := setSecret(k.ctx(), tx, current.ID, sealed, now); err != nil {
		return httpx.Internal(err)
	}
	if err := k.audit(tx, "webhook.secret_rotated", current.ID, map[string]any{}, now); err != nil {
		return err
	}
	if err := k.commit(tx); err != nil {
		return err
	}
	return c.OK(SigningSecret{SigningSecret: signingSecret})
}

// ListDeliveries is the subscription's newest 50 deliveries. Finished ones are kept for 30 days.
func (h *Handlers) ListDeliveries(c *httpx.Ctx, token *apitokens.Principal) error {
	k, err := h.call(c, token)
	if err != nil {
		return err
	}
	tx, err := k.read()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := k.subscription(tx, c.Path(webhookPathKey))
	if err != nil {
		return err
	}
	deliveries, err := listDeliveries(k.ctx(), tx, current.ID)
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(deliveries)
}

// RetryDelivery sends a failed or cancelled delivery again, with the same body and webhook-id, and a fresh set
// of retries. 409 for a pending or delivered one.
func (h *Handlers) RetryDelivery(c *httpx.Ctx, token *apitokens.Principal) error {
	k, err := h.call(c, token)
	if err != nil {
		return err
	}
	deliveryID, err := k.id(c.Path("delivery_id"))
	if err != nil {
		return err
	}
	now := timestamp.Now()
	tx, err := k.write()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := k.subscription(tx, c.Path(webhookPathKey))
	if err != nil {
		return err
	}
	found, err := getDelivery(k.ctx(), tx, current.ID, deliveryID)
	if err != nil {
		return httpx.Internal(err)
	}
	if found == nil {
		return notFound()
	}
	if found.State != "failed" && found.State != "cancelled" {
		return httpx.NewError(http.StatusConflict, "webhook_delivery_not_retryable", "Delivery not retryable",
			"Only a failed or cancelled delivery can be sent again.")
	}
	if err := resetDelivery(k.ctx(), tx, deliveryID, now); err != nil {
		return httpx.Internal(err)
	}
	if err := enqueueIn(k.ctx(), tx, k.workspaceID, deliveryID, now); err != nil {
		return httpx.Internal(err)
	}
	updated, err := getDelivery(k.ctx(), tx, current.ID, deliveryID)
	if err != nil || updated == nil {
		return httpx.Internal(fmt.Errorf("delivery missing after retry: %v", err))
	}
	if err := k.commit(tx); err != nil {
		return err
	}
	return c.OK(updated)
}
