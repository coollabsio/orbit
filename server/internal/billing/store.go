package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// WorkspaceSubscription is a workspace's billing row as stored, with its trial start.
type WorkspaceSubscription struct {
	// Exempt: the root user's first workspace, which needs no subscription.
	Exempt bool
	// TrialStartedAt is copied from the creator's account (Unix milliseconds).
	TrialStartedAt   int64
	StripeCustomerID *string
	Plan             *string
	// Status is nil without a subscription, or for a status this server does not know.
	Status            *SubscriptionStatus
	CancelAtPeriodEnd bool
	// CurrentPeriodEnd is Unix milliseconds.
	CurrentPeriodEnd *int64
}

func (s WorkspaceSubscription) Access(now timestamp.Millis, trial config.TrialConfig) WorkspaceAccess {
	return Access(s.Exempt, s.Status, s.TrialStartedAt, now.Int64(), TrialMillis(trial))
}

// TrialEndsAt is when the trial ends (or ended), Unix milliseconds.
func (s WorkspaceSubscription) TrialEndsAt(trial config.TrialConfig) int64 {
	return saturatingAdd(s.TrialStartedAt, TrialMillis(trial))
}

// subscriptionSnapshot is a subscription as Stripe reports it, mapped to Orbit's names.
type subscriptionSnapshot struct {
	customerID, subscriptionID string
	plan                       *string
	// status is Stripe's status string, stored as is (an unknown one reads as read-only).
	status            string
	cancelAtPeriodEnd bool
	currentPeriodEnd  *int64
}

// subscription is the workspace's subscription; the default (no trial left) when the workspace does not exist.
func subscription(ctx context.Context, q db.Querier, workspaceID id.ID) (WorkspaceSubscription, error) {
	var (
		s                 WorkspaceSubscription
		exempt            int64
		status            sql.NullString
		cancelAtPeriodEnd sql.NullInt64
		customerID, plan  sql.NullString
		currentPeriodEnd  sql.NullInt64
	)
	err := q.QueryRowContext(ctx, "SELECT workspaces.trial_started_at, workspaces.billing_exempt, s.stripe_customer_id, "+
		"s.plan, s.status, s.cancel_at_period_end, s.current_period_end FROM workspaces "+
		"LEFT JOIN workspace_subscriptions s ON s.workspace_id = workspaces.id WHERE workspaces.id = $1", workspaceID).
		Scan(&s.TrialStartedAt, &exempt, &customerID, &plan, &status, &cancelAtPeriodEnd, &currentPeriodEnd)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkspaceSubscription{}, nil
	}
	if err != nil {
		return WorkspaceSubscription{}, err
	}
	s.Exempt = exempt != 0
	if customerID.Valid {
		s.StripeCustomerID = &customerID.String
	}
	if plan.Valid {
		s.Plan = &plan.String
	}
	if status.Valid {
		s.Status = ParseStatus(status.String)
	}
	s.CancelAtPeriodEnd = cancelAtPeriodEnd.Valid && cancelAtPeriodEnd.Int64 != 0
	if currentPeriodEnd.Valid {
		s.CurrentPeriodEnd = &currentPeriodEnd.Int64
	}
	return s, nil
}

// workspaceAccess is the access of one workspace; one primary-key lookup, run by the guard on each write.
func workspaceAccess(ctx context.Context, database *db.Database, workspaceID id.ID, trial config.TrialConfig) (WorkspaceAccess, error) {
	s, err := subscription(ctx, database.Pool(), workspaceID)
	if err != nil {
		return "", err
	}
	return s.Access(timestamp.Now(), trial), nil
}

// trialUsage is how much of limit the workspace uses.
func trialUsage(ctx context.Context, q db.Querier, workspaceID id.ID, limit hooks.TrialLimit, now timestamp.Millis) (int64, error) {
	var used int64
	var err error
	switch limit {
	case hooks.TrialLimitTasks:
		err = q.QueryRowContext(ctx, "SELECT CAST(COUNT(*) AS BIGINT) FROM tasks "+
			"WHERE workspace_id = $1 AND deleted_at IS NULL", workspaceID).Scan(&used)
	case hooks.TrialLimitPages:
		err = q.QueryRowContext(ctx, "SELECT CAST(COUNT(*) AS BIGINT) FROM pages "+
			"WHERE workspace_id = $1 AND deleted_at IS NULL", workspaceID).Scan(&used)
	default:
		err = q.QueryRowContext(ctx, "SELECT CAST((SELECT COUNT(*) FROM memberships JOIN users ON users.id = memberships.user_id "+
			"WHERE memberships.workspace_id = $1 AND memberships.role <> 'guest' AND users.agent = 0) "+
			"+ (SELECT COUNT(*) FROM workspace_invitations WHERE workspace_id = $1 AND role <> 'guest' "+
			"AND accepted_at IS NULL AND revoked_at IS NULL AND replaced_at IS NULL "+
			"AND expires_at > $2) AS BIGINT)", workspaceID, now).Scan(&used)
	}
	return used, err
}

// ensureTrialCapacity refuses, inside the transaction that adds `added` records of limit, when a trial workspace
// would then hold more than the trial allows. Free for workspaces with full access. Writers serialize on their
// write transaction, so concurrent creates cannot pass the limit together.
func ensureTrialCapacity(ctx context.Context, tx *sql.Tx, trial config.TrialConfig, workspaceID id.ID,
	limit hooks.TrialLimit, added int64) error {
	if added <= 0 {
		return nil
	}
	now := timestamp.Now()
	s, err := subscription(ctx, tx, workspaceID)
	if err != nil {
		return err
	}
	if s.Access(now, trial) != Trial {
		return nil
	}
	allowed := limitOf(limit, trial)
	used, err := trialUsage(ctx, tx, workspaceID, limit, now)
	if err != nil {
		return err
	}
	if saturatingAdd(used, added) > allowed {
		return &hooks.TrialLimitReached{Limit: limit, Allowed: allowed}
	}
	return nil
}

// cancelOnDelete queues, inside the transaction that moves a workspace to the trash, the cancellation of its
// Stripe subscription unless that has already ended.
func cancelOnDelete(ctx context.Context, tx *sql.Tx, workspaceID id.ID, now timestamp.Millis) error {
	var subscriptionID string
	err := tx.QueryRowContext(ctx, "SELECT stripe_subscription_id FROM workspace_subscriptions WHERE workspace_id = $1 "+
		"AND stripe_subscription_id IS NOT NULL "+
		"AND (status IS NULL OR status NOT IN ('canceled', 'incomplete_expired'))", workspaceID).Scan(&subscriptionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return enqueueCancelIn(ctx, tx, workspaceID, subscriptionID, now)
}

// trialEmailKey is the key under which rememberTrial keeps an address's trial: a SHA-256 of the mailbox, not the
// address. Case, a +tag and (for Gmail) dots do not make a new mailbox.
func trialEmailKey(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	local, domain := email, ""
	if at := strings.LastIndex(email, "@"); at >= 0 {
		local, domain = email[:at], email[at+1:]
	}
	local, _, _ = strings.Cut(local, "+")
	mailbox := local + "@" + domain
	if domain == "gmail.com" || domain == "googlemail.com" {
		mailbox = strings.ReplaceAll(local, ".", "") + "@gmail.com"
	}
	sum := sha256.Sum256([]byte(mailbox))
	return hex.EncodeToString(sum[:])
}

// accountTrialStart is when the account's trial started: its own, else the trial of its mailbox by an account that
// no longer uses it. nil when the mailbox has had no trial.
func accountTrialStart(ctx context.Context, q db.Querier, userID id.ID) (*int64, error) {
	var email string
	var started sql.NullInt64
	err := q.QueryRowContext(ctx, "SELECT email, trial_started_at FROM users WHERE id = $1", userID).Scan(&email, &started)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if started.Valid {
		return &started.Int64, nil
	}
	var used int64
	err = q.QueryRowContext(ctx, "SELECT trial_started_at FROM used_trials WHERE email_key = $1", trialEmailKey(email)).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &used, nil
}

// rememberTrial keeps, in the transaction where an account stops using its email (account deletion, email
// change), the account's trial under the old mailbox, so a new account with it continues that trial. The earlier
// trial wins.
func rememberTrial(ctx context.Context, tx *sql.Tx, userID id.ID) error {
	var email string
	var started sql.NullInt64
	err := tx.QueryRowContext(ctx, "SELECT email, trial_started_at FROM users WHERE id = $1", userID).Scan(&email, &started)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !started.Valid {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO used_trials (email_key, trial_started_at) VALUES ($1, $2) ON CONFLICT (email_key) "+
		"DO UPDATE SET trial_started_at = CASE WHEN excluded.trial_started_at < used_trials.trial_started_at "+
		"THEN excluded.trial_started_at ELSE used_trials.trial_started_at END", trialEmailKey(email), started.Int64)
	return err
}

// enqueueCustomerEmails queues, in the transaction that confirms an email change, the Stripe customer email change
// of each live workspace the account owns (the billing part of apply_email_change).
func enqueueCustomerEmails(ctx context.Context, tx *sql.Tx, userID id.ID, email string, now timestamp.Millis) error {
	rows, err := tx.QueryContext(ctx, "SELECT workspace_subscriptions.stripe_customer_id FROM workspace_subscriptions "+
		"JOIN workspaces ON workspaces.id = workspace_subscriptions.workspace_id "+
		"JOIN memberships ON memberships.id = workspaces.owner_membership_id "+
		"WHERE memberships.user_id = $1 AND workspaces.deleted_at IS NULL "+
		"ORDER BY workspace_subscriptions.stripe_customer_id", userID)
	if err != nil {
		return err
	}
	var customers []string
	for rows.Next() {
		var customerID string
		if err := rows.Scan(&customerID); err != nil {
			rows.Close()
			return err
		}
		customers = append(customers, customerID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, customerID := range customers {
		if err := enqueueCustomerEmailIn(ctx, tx, customerID, userID, email, now); err != nil {
			return err
		}
	}
	return nil
}

// trialCounts are the workspaces by trial state, for the Admin area. Deleted workspaces are not counted
// (repositories::billing::trial_counts).
func trialCounts(ctx context.Context, database *db.Database, trial config.TrialConfig) (*hooks.TrialCounts, error) {
	rows, err := database.Pool().QueryContext(ctx, "SELECT workspaces.trial_started_at, workspaces.billing_exempt, s.status "+
		"FROM workspaces LEFT JOIN workspace_subscriptions s ON s.workspace_id = workspaces.id "+
		"WHERE workspaces.deleted_at IS NULL")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := timestamp.Now().Int64()
	counts := &hooks.TrialCounts{}
	for rows.Next() {
		var started, exempt int64
		var status sql.NullString
		if err := rows.Scan(&started, &exempt, &status); err != nil {
			return nil, err
		}
		var parsed *SubscriptionStatus
		if status.Valid {
			parsed = ParseStatus(status.String)
		}
		switch Access(exempt != 0, parsed, started, now, TrialMillis(trial)) {
		case Trial:
			counts.Ongoing++
		case ReadOnly:
			counts.Expired++
		}
	}
	return counts, rows.Err()
}

// saveCustomer saves the workspace's Stripe customer unless it already has one; it returns the one it has.
func saveCustomer(ctx context.Context, database *db.Database, workspaceID id.ID, customerID string, now timestamp.Millis) (string, error) {
	if _, err := database.Pool().ExecContext(ctx, "INSERT INTO workspace_subscriptions (workspace_id, stripe_customer_id, updated_at) "+
		"VALUES ($1, $2, $3) ON CONFLICT (workspace_id) DO NOTHING", workspaceID, customerID, now); err != nil {
		return "", err
	}
	var saved string
	err := database.Pool().QueryRowContext(ctx,
		"SELECT stripe_customer_id FROM workspace_subscriptions WHERE workspace_id = $1", workspaceID).Scan(&saved)
	return saved, err
}

// recordAudit records a billing action of a member (checkout started, portal opened) in the audit log.
func recordAudit(ctx context.Context, database *db.Database, workspaceID, actorID id.ID, action, requestID string,
	metadata any, now timestamp.Millis) error {
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: action, Outcome: audit.Success,
		ResourceType: "workspace", ResourceID: &workspaceID, RequestID: requestID, Metadata: metadata, Now: now}); err != nil {
		return err
	}
	return tx.Commit()
}

// recordEvent records a webhook event; false when it was already recorded (a redelivery).
func recordEvent(ctx context.Context, database *db.Database, eventID string, now timestamp.Millis) (bool, error) {
	const keepMillis = 30 * 24 * 60 * 60 * 1000
	result, err := database.Pool().ExecContext(ctx, "INSERT INTO stripe_events (event_id, received_at) VALUES ($1, $2) "+
		"ON CONFLICT (event_id) DO NOTHING", eventID, now)
	if err != nil {
		return false, err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if _, err := database.Pool().ExecContext(ctx, "DELETE FROM stripe_events WHERE received_at < $1",
		now.Int64()-keepMillis); err != nil {
		return false, err
	}
	return inserted == 1, nil
}

// forgetEvent forgets an event, so Stripe's next delivery of it is processed again.
func forgetEvent(ctx context.Context, database *db.Database, eventID string) error {
	_, err := database.Pool().ExecContext(ctx, "DELETE FROM stripe_events WHERE event_id = $1", eventID)
	return err
}

// applySubscription stores the subscription of a workspace and audits a status change. A workspace that has a
// different subscription keeps it unless this one grants access: a late event about an old, cancelled
// subscription must not lock a workspace that subscribed again. It returns false when the workspace no longer
// exists. A change of access re-checks the workspace's co-editing sockets.
func applySubscription(ctx context.Context, database *db.Database, workspaceID id.ID, snapshot subscriptionSnapshot,
	now timestamp.Millis) (bool, error) {
	grants := GrantsAccess(ParseStatus(snapshot.status))
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var exists string
	err = tx.QueryRowContext(ctx, "SELECT id FROM workspaces WHERE id = $1", workspaceID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, tx.Rollback()
	}
	if err != nil {
		return false, err
	}
	var previous sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT status FROM workspace_subscriptions WHERE workspace_id = $1", workspaceID).
		Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	result, err := tx.ExecContext(ctx, "INSERT INTO workspace_subscriptions (workspace_id, stripe_customer_id, "+
		"stripe_subscription_id, plan, status, cancel_at_period_end, current_period_end, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, $8) "+
		"ON CONFLICT (workspace_id) DO UPDATE SET stripe_customer_id = excluded.stripe_customer_id, "+
		"stripe_subscription_id = excluded.stripe_subscription_id, plan = excluded.plan, "+
		"status = excluded.status, cancel_at_period_end = excluded.cancel_at_period_end, "+
		"current_period_end = excluded.current_period_end, updated_at = excluded.updated_at "+
		"WHERE workspace_subscriptions.stripe_subscription_id IS NULL "+
		"OR workspace_subscriptions.stripe_subscription_id = excluded.stripe_subscription_id "+
		"OR $9 = 1",
		workspaceID, snapshot.customerID, snapshot.subscriptionID, snapshot.plan, snapshot.status,
		flag(snapshot.cancelAtPeriodEnd), snapshot.currentPeriodEnd, now, flag(grants))
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	written := affected == 1
	if written && (!previous.Valid || previous.String != snapshot.status) {
		var from any
		if previous.Valid {
			from = previous.String
		}
		var plan any
		if snapshot.plan != nil {
			plan = *snapshot.plan
		}
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{Action: "billing.subscription_status_changed",
			Outcome: audit.Success, ResourceType: "workspace", ResourceID: &workspaceID, RequestID: "stripe-webhook",
			Metadata: map[string]any{"from": from, "to": snapshot.status, "plan": plan}, Now: now}); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	var previousStatus *SubscriptionStatus
	if previous.Valid {
		previousStatus = ParseStatus(previous.String)
	}
	if written && grants != GrantsAccess(previousStatus) {
		// Open co-editing sockets on every server check their access again: one that may edit a workspace that
		// just became read-only closes, and the client reconnects read-only.
		hooks.RevalidateDocs(&workspaceID)
	}
	return true, nil
}

func flag(value bool) int64 {
	if value {
		return 1
	}
	return 0
}
