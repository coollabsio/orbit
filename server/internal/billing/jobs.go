package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// SyncJob re-reads one subscription from Stripe and stores it. Webhooks only say which subscription changed,
	// so events that arrive late, twice or out of order all converge on Stripe's current state.
	SyncJob = "billing.stripe_sync"
	// CancelJob cancels the subscription of a deleted workspace at Stripe, then queues SyncJob. It carries the
	// subscription id: the workspace may be purged before it runs.
	CancelJob = "billing.stripe_cancel"
	// CustomerEmailJob sets the email of a workspace's Stripe customer to its owner's new address. A job whose
	// address is no longer the owner's skips, so jobs that run late or out of order converge.
	CustomerEmailJob = "billing.stripe_customer_email"
)

var (
	hour     = time.Hour
	delays7  = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute, hour, 3 * hour, 6 * hour}
	syncKind = jobs.NewJobKind(SyncJob).WithRetryPolicy(8, delays7)
	// cancelKind and customerEmailKind are queued inside other domains' transactions.
	cancelKind = jobs.NewJobKind(CancelJob).WithRetryPolicy(10,
		append(append([]time.Duration{}, delays7...), 12*hour, 24*hour))
	customerEmailKind = jobs.NewJobKind(CustomerEmailJob).WithRetryPolicy(8, delays7)
)

func payloadOf(values map[string]any) json.RawMessage {
	body, _ := jsonx.Marshal(values)
	return body
}

// enqueueSync queues a sync of subscriptionID. workspaceID is the checkout's client_reference_id, used when the
// subscription itself carries no workspace_id metadata.
func (b *Billing) enqueueSync(ctx context.Context, subscriptionID string, workspaceID *id.ID) error {
	var workspace any
	if workspaceID != nil {
		workspace = workspaceID.String()
	}
	job := jobs.NewJob(syncKind, payloadOf(map[string]any{"subscription_id": subscriptionID, "workspace_id": workspace}),
		timestamp.Now())
	if workspaceID != nil {
		job = job.WithWorkspace(workspaceID.String())
	}
	_, err := b.jobs.Enqueue(ctx, job)
	return err
}

func enqueueCancelIn(ctx context.Context, tx *sql.Tx, workspaceID id.ID, subscriptionID string, now timestamp.Millis) error {
	job := jobs.NewJob(cancelKind, payloadOf(map[string]any{"subscription_id": subscriptionID,
		"workspace_id": workspaceID.String()}), now).WithWorkspace(workspaceID.String())
	_, err := jobs.EnqueueIn(ctx, tx, job)
	return err
}

func enqueueCustomerEmailIn(ctx context.Context, tx *sql.Tx, customerID string, userID id.ID, email string,
	now timestamp.Millis) error {
	job := jobs.NewJob(customerEmailKind, payloadOf(map[string]any{"customer_id": customerID,
		"user_id": userID.String(), "email": email}), now)
	_, err := jobs.EnqueueIn(ctx, tx, job)
	return err
}

// JobHandler is a job kind and its handler, for Mount.Job.
type JobHandler struct {
	Kind    jobs.JobKind
	Handler jobs.Handler
}

// Jobs are the billing job handlers (register_jobs).
func (b *Billing) Jobs() []JobHandler {
	return []JobHandler{
		{syncKind, func(ctx context.Context, job jobs.JobContext) error { return b.sync(ctx, job.Job.Payload) }},
		{cancelKind, func(ctx context.Context, job jobs.JobContext) error { return b.cancel(ctx, job.Job.Payload) }},
		{customerEmailKind, func(ctx context.Context, job jobs.JobContext) error {
			return b.updateCustomerEmail(ctx, job.Job.Payload)
		}},
	}
}

// stringField is payload.get(name).and_then(Value::as_str).
func stringField(payload json.RawMessage, name string) (string, bool) {
	var fields map[string]any
	if json.Unmarshal(payload, &fields) != nil {
		return "", false
	}
	value, ok := fields[name].(string)
	return value, ok
}

func (b *Billing) sync(ctx context.Context, payload json.RawMessage) error {
	subscriptionID, ok := stringField(payload, "subscription_id")
	if !ok {
		return jobs.Permanent("billing.stripe_sync needs a subscription_id")
	}
	subscription, err := b.stripe.Subscription(ctx, subscriptionID)
	if err != nil {
		return jobs.Retryable(err.Error())
	}
	workspace, ok := subscription.Metadata["workspace_id"]
	if !ok {
		workspace, ok = stringField(payload, "workspace_id")
	}
	workspaceID, err := id.Parse(workspace)
	if !ok || err != nil {
		return jobs.Permanent(fmt.Sprintf("subscription %s names no Orbit workspace", subscriptionID))
	}
	var plan *string
	for _, item := range subscription.Items.Data {
		if found := b.planForPrice(item.Price.ID); found != nil {
			key := found.Key
			plan = &key
			break
		}
	}
	var periodEnd *int64
	if seconds := subscription.PeriodEnd(); seconds != nil {
		millis := *seconds * 1000
		periodEnd = &millis
	}
	stored, err := applySubscription(ctx, b.db, workspaceID, subscriptionSnapshot{customerID: subscription.Customer,
		subscriptionID: subscription.ID, plan: plan, status: subscription.Status,
		cancelAtPeriodEnd: subscription.Cancels(), currentPeriodEnd: periodEnd}, timestamp.Now())
	if err != nil {
		return jobs.Retryable("saving the subscription failed: " + err.Error())
	}
	if !stored {
		slog.Info("subscription of a deleted workspace ignored", "workspace_id", workspaceID.String(),
			"subscription_id", subscriptionID)
	}
	return nil
}

func (b *Billing) cancel(ctx context.Context, payload json.RawMessage) error {
	subscriptionID, ok := stringField(payload, "subscription_id")
	if !ok {
		return jobs.Permanent(CancelJob + " needs a subscription_id")
	}
	var workspaceID *id.ID
	if workspace, ok := stringField(payload, "workspace_id"); ok {
		if parsed, err := id.Parse(workspace); err == nil {
			workspaceID = &parsed
		}
	}
	if err := b.stripe.CancelSubscription(ctx, subscriptionID); err != nil {
		var stripeErr *StripeError
		switch {
		case apiStatus(err) == http.StatusNotFound:
			// No such subscription: nothing left to cancel.
			return nil
		case errors.As(err, &stripeErr) && stripeErr.kind == apiError:
			// Stripe refuses to cancel a subscription that already ended; a retry after a cancel that succeeded
			// but whose answer was lost lands here too.
			subscription, lookupErr := b.stripe.Subscription(ctx, subscriptionID)
			switch {
			case lookupErr == nil && (subscription.Status == "canceled" || subscription.Status == "incomplete_expired"):
			case apiStatus(lookupErr) == http.StatusNotFound:
				return nil
			default:
				return jobs.Retryable(err.Error())
			}
		default:
			return jobs.Retryable(err.Error())
		}
	}
	if err := b.enqueueSync(ctx, subscriptionID, workspaceID); err != nil {
		return jobs.Retryable("queueing the sync failed: " + err.Error())
	}
	return nil
}

func (b *Billing) updateCustomerEmail(ctx context.Context, payload json.RawMessage) error {
	var fields [3]string
	for i, name := range []string{"customer_id", "user_id", "email"} {
		value, ok := stringField(payload, name)
		if !ok {
			return jobs.Permanent(CustomerEmailJob + " needs a " + name)
		}
		fields[i] = value
	}
	customerID, userID, email := fields[0], fields[1], fields[2]
	var current string
	err := b.db.Pool().QueryRowContext(ctx, "SELECT email FROM users WHERE id = $1 AND deleted_at IS NULL", userID).
		Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return jobs.Retryable(err.Error())
	}
	if current != email {
		return nil
	}
	if err := b.stripe.UpdateCustomerEmail(ctx, customerID, email); err != nil && apiStatus(err) != http.StatusNotFound {
		return jobs.Retryable(err.Error())
	}
	return nil
}
