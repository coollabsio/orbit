package webhooks

// store.go: the SQL of webhook subscriptions and deliveries. Callers own the transactions.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// deliveryRetentionMillis is how long finished deliveries are kept.
	deliveryRetentionMillis = 30 * 24 * 60 * 60 * 1000
	// deliveryPage is the deliveries the API lists, newest first.
	deliveryPage = 50
)

// Subscription is WebhookSubscription.
type Subscription struct {
	AgentID    *id.ID           `json:"agent_id,omitempty"`
	ID         id.ID            `json:"id"`
	Name       string           `json:"name"`
	URL        string           `json:"url"`
	EventTypes []EventType      `json:"event_types"`
	ProjectIDs []id.ID          `json:"project_ids"`
	Enabled    bool             `json:"enabled"`
	CreatedAt  timestamp.Millis `json:"created_at"`
	UpdatedAt  timestamp.Millis `json:"updated_at"`
}

// Delivery is WebhookDelivery: pending until a 2xx answer (succeeded), the last retry (failed), or a cancel (the
// subscription was turned off, or its project left the subscription or went to the trash).
type Delivery struct {
	ID id.ID `json:"id"`
	// The webhook-id header: the same on every retry and for every subscription.
	EventID   id.ID     `json:"event_id"`
	EventType EventType `json:"event_type"`
	// The task's id.
	ResourceID id.ID `json:"resource_id"`
	// pending, succeeded, failed or cancelled.
	State        string `json:"state"`
	AttemptCount int64  `json:"attempt_count"`
	// The HTTP status of the last answer; null when there was none.
	LastStatus *int64 `json:"last_status"`
	// Why the last attempt failed: http_status, timeout, unreachable, blocked_address, app_key_missing,
	// secret_unreadable or failed.
	LastError     *string           `json:"last_error"`
	CreatedAt     timestamp.Millis  `json:"created_at"`
	LastAttemptAt *timestamp.Millis `json:"last_attempt_at"`
	DeliveredAt   *timestamp.Millis `json:"delivered_at"`
}

type newSubscription struct {
	agent      *id.ID
	name       string
	url        string
	eventTypes []EventType
	projectIDs []id.ID
	enabled    bool
}

// eventTypes reads the event types stored as a JSON array; unknown ones are skipped.
func eventTypes(stored string) []EventType {
	var values []json.RawMessage
	_ = json.Unmarshal([]byte(stored), &values)
	types := []EventType{}
	for _, value := range values {
		var eventType EventType
		if err := json.Unmarshal(value, &eventType); err == nil {
			types = append(types, eventType)
		}
	}
	return types
}

// coversProject is whether the subscription takes events of projectID's tasks.
func coversProject(ctx context.Context, q db.Querier, subscriptionID, projectID id.ID) (bool, error) {
	var found string
	err := q.QueryRowContext(ctx, "SELECT project_id FROM webhook_subscription_projects "+
		"WHERE subscription_id = $1 AND project_id = $2", subscriptionID, projectID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// projectsExist is whether every id is a live project of the workspace.
func projectsExist(ctx context.Context, q db.Querier, workspaceID id.ID, projectIDs []id.ID) (bool, error) {
	for _, projectID := range projectIDs {
		var found string
		err := q.QueryRowContext(ctx, "SELECT id FROM projects WHERE id = $1 AND workspace_id = $2 AND deleted_at IS NULL",
			projectID, workspaceID).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

const subscriptionColumns = "agent_id,id, name, url, event_types, enabled, created_at, updated_at"

func listSubscriptions(ctx context.Context, q db.Querier, workspaceID id.ID) ([]Subscription, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+subscriptionColumns+" FROM webhook_subscriptions "+
		"WHERE workspace_id = $1 ORDER BY created_at, id", workspaceID)
	if err != nil {
		return nil, err
	}
	subscriptions := []Subscription{}
	for rows.Next() {
		subscription, err := scanSubscription(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		subscriptions = append(subscriptions, subscription)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range subscriptions {
		if subscriptions[i].ProjectIDs, err = subscriptionProjects(ctx, q, subscriptions[i].ID); err != nil {
			return nil, err
		}
	}
	return subscriptions, nil
}

// getSubscription is the workspace's subscription, or nil.
func getSubscription(ctx context.Context, q db.Querier, workspaceID, subscriptionID id.ID) (*Subscription, error) {
	subscription, err := scanSubscription(q.QueryRowContext(ctx, "SELECT "+subscriptionColumns+
		" FROM webhook_subscriptions WHERE id = $1 AND workspace_id = $2", subscriptionID, workspaceID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if subscription.ProjectIDs, err = subscriptionProjects(ctx, q, subscription.ID); err != nil {
		return nil, err
	}
	return &subscription, nil
}

func scanSubscription(row interface{ Scan(...any) error }) (Subscription, error) {
	var s Subscription
	var storedTypes string
	var enabled int64
	if err := row.Scan(&s.AgentID, &s.ID, &s.Name, &s.URL, &storedTypes, &enabled, &s.CreatedAt, &s.UpdatedAt); err != nil {
		return s, err
	}
	s.EventTypes = eventTypes(storedTypes)
	s.Enabled = enabled != 0
	return s, nil
}

func subscriptionProjects(ctx context.Context, q db.Querier, subscriptionID id.ID) ([]id.ID, error) {
	rows, err := q.QueryContext(ctx, "SELECT project_id FROM webhook_subscription_projects "+
		"WHERE subscription_id = $1 ORDER BY project_id", subscriptionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	projectIDs := []id.ID{}
	for rows.Next() {
		var projectID id.ID
		if err := rows.Scan(&projectID); err != nil {
			return nil, err
		}
		projectIDs = append(projectIDs, projectID)
	}
	return projectIDs, rows.Err()
}

func insertSubscription(ctx context.Context, tx *sql.Tx, workspaceID, createdBy id.ID, input newSubscription,
	sealedSecret []byte, now timestamp.Millis) (id.ID, error) {
	subscriptionID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO webhook_subscriptions (id, workspace_id, name, url, "+
		"signing_secret, event_types, enabled, created_by, created_at, updated_at,agent_id) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10,$11)",
		subscriptionID, workspaceID, input.name, input.url, sealedSecret, storedEventTypes(input.eventTypes),
		flag(input.enabled), createdBy, now, now, input.agent); err != nil {
		return id.ID{}, err
	}
	return subscriptionID, setProjects(ctx, tx, subscriptionID, input.projectIDs)
}

func updateSubscription(ctx context.Context, tx *sql.Tx, subscriptionID id.ID, input newSubscription,
	now timestamp.Millis) error {
	if _, err := tx.ExecContext(ctx, "UPDATE webhook_subscriptions SET name = $1, url = $2, event_types = $3, "+
		"enabled = $4, updated_at = $5 WHERE id = $6", input.name, input.url, storedEventTypes(input.eventTypes),
		flag(input.enabled), now, subscriptionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM webhook_subscription_projects WHERE subscription_id = $1",
		subscriptionID); err != nil {
		return err
	}
	if err := setProjects(ctx, tx, subscriptionID, input.projectIDs); err != nil {
		return err
	}
	if !input.enabled {
		_, err := tx.ExecContext(ctx, "UPDATE webhook_deliveries SET state = 'cancelled', updated_at = $1 "+
			"WHERE subscription_id = $2 AND state = 'pending'", now, subscriptionID)
		return err
	}
	return nil
}

func setProjects(ctx context.Context, tx *sql.Tx, subscriptionID id.ID, projectIDs []id.ID) error {
	for _, projectID := range projectIDs {
		if _, err := tx.ExecContext(ctx, "INSERT INTO webhook_subscription_projects (subscription_id, project_id) "+
			"VALUES ($1, $2) ON CONFLICT DO NOTHING", subscriptionID, projectID); err != nil {
			return err
		}
	}
	return nil
}

func storedEventTypes(types []EventType) string {
	encoded, err := jsonx.Marshal(types)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

func flag(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

func setSecret(ctx context.Context, tx *sql.Tx, subscriptionID id.ID, sealedSecret []byte, now timestamp.Millis) error {
	_, err := tx.ExecContext(ctx, "UPDATE webhook_subscriptions SET signing_secret = $1, updated_at = $2 WHERE id = $3",
		sealedSecret, now, subscriptionID)
	return err
}

func deleteSubscription(ctx context.Context, tx *sql.Tx, subscriptionID id.ID) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM webhook_subscriptions WHERE id = $1", subscriptionID)
	return err
}

const deliveryColumns = "id, event_id, event_type, resource_id, state, attempt_count, last_status, last_error, " +
	"created_at, last_attempt_at, delivered_at"

func listDeliveries(ctx context.Context, q db.Querier, subscriptionID id.ID) ([]Delivery, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+deliveryColumns+" FROM webhook_deliveries WHERE subscription_id = $1 "+
		"ORDER BY created_at DESC, id DESC LIMIT $2", subscriptionID, int64(deliveryPage))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	deliveries := []Delivery{}
	for rows.Next() {
		delivery, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		deliveries = append(deliveries, delivery)
	}
	return deliveries, rows.Err()
}

// getDelivery is the subscription's delivery, or nil.
func getDelivery(ctx context.Context, q db.Querier, subscriptionID, deliveryID id.ID) (*Delivery, error) {
	delivery, err := scanDelivery(q.QueryRowContext(ctx, "SELECT "+deliveryColumns+
		" FROM webhook_deliveries WHERE id = $1 AND subscription_id = $2", deliveryID, subscriptionID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &delivery, nil
}

// resetDelivery sets a failed or cancelled delivery back to pending with no attempts. The caller queues its job.
func resetDelivery(ctx context.Context, tx *sql.Tx, deliveryID id.ID, now timestamp.Millis) error {
	_, err := tx.ExecContext(ctx, "UPDATE webhook_deliveries SET state = 'pending', attempt_count = 0, "+
		"last_status = NULL, last_error = NULL, delivered_at = NULL, updated_at = $1 WHERE id = $2", now, deliveryID)
	return err
}

// prune removes the subscription's finished deliveries older than 30 days.
func prune(ctx context.Context, database *db.Database, subscriptionID id.ID, now timestamp.Millis) error {
	cutoff := now.Int64() - deliveryRetentionMillis
	if cutoff > now.Int64() { // saturating_sub
		cutoff = -1 << 63
	}
	_, err := database.Pool().ExecContext(ctx, "DELETE FROM webhook_deliveries WHERE subscription_id = $1 "+
		"AND state <> 'pending' AND created_at < $2", subscriptionID, cutoff)
	return err
}

func scanDelivery(row interface{ Scan(...any) error }) (Delivery, error) {
	var d Delivery
	var eventType string
	if err := row.Scan(&d.ID, &d.EventID, &eventType, &d.ResourceID, &d.State, &d.AttemptCount, &d.LastStatus,
		&d.LastError, &d.CreatedAt, &d.LastAttemptAt, &d.DeliveredAt); err != nil {
		return d, err
	}
	parsed, ok := parseEventType(eventType)
	if !ok {
		return d, fmt.Errorf("invalid webhook event type")
	}
	d.EventType = parsed
	return d, nil
}
