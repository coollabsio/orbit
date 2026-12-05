// Package billing is Orbit Cloud billing: one flat-price Stripe
// subscription per workspace. A new workspace is on a trial: writable, within the trial limits. After that, a
// workspace whose subscription does not grant access is read-only: reads work, writes answer 402
// workspace_read_only (Guard). On a self-hosted server none of this is mounted.
package billing

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
)

// SubscriptionStatus is a Stripe subscription status (subscription.status).
type SubscriptionStatus string

const (
	Incomplete        SubscriptionStatus = "incomplete"
	IncompleteExpired SubscriptionStatus = "incomplete_expired"
	Trialing          SubscriptionStatus = "trialing"
	Active            SubscriptionStatus = "active"
	PastDue           SubscriptionStatus = "past_due"
	Canceled          SubscriptionStatus = "canceled"
	Unpaid            SubscriptionStatus = "unpaid"
	Paused            SubscriptionStatus = "paused"
)

// ParseStatus is a known status, or nil (SubscriptionStatus::parse).
func ParseStatus(value string) *SubscriptionStatus {
	switch s := SubscriptionStatus(value); s {
	case Incomplete, IncompleteExpired, Trialing, Active, PastDue, Canceled, Unpaid, Paused:
		return &s
	}
	return nil
}

// WorkspaceAccess is what members of a workspace may do.
type WorkspaceAccess string

const (
	Full WorkspaceAccess = "full"
	// Trial: writable within the trial limits until the trial ends.
	Trial    WorkspaceAccess = "trial"
	ReadOnly WorkspaceAccess = "read_only"
)

// GrantsAccess: past_due keeps full access while Stripe retries the card; no subscription, or any other status,
// does not.
func GrantsAccess(status *SubscriptionStatus) bool {
	if status == nil {
		return false
	}
	switch *status {
	case Active, Trialing, PastDue:
		return true
	}
	return false
}

// Access is the only rule that maps a workspace to access: the billing-exempt workspace (the root user's first)
// and a granting subscription are full access, otherwise the workspace is on a trial until trialMillis after
// trialStartedAt, then read-only.
func Access(exempt bool, status *SubscriptionStatus, trialStartedAt, now, trialMillis int64) WorkspaceAccess {
	switch {
	case exempt || GrantsAccess(status):
		return Full
	case now < saturatingAdd(trialStartedAt, trialMillis):
		return Trial
	}
	return ReadOnly
}

func saturatingAdd(a, b int64) int64 {
	sum := a + b
	if a > 0 && b > 0 && sum < 0 {
		return 1<<63 - 1
	}
	if a < 0 && b < 0 && sum >= 0 {
		return -1 << 63
	}
	return sum
}

// TrialMillis is TrialConfig::millis.
func TrialMillis(trial config.TrialConfig) int64 { return int64(trial.Days) * 24 * 60 * 60 * 1000 }

// limitOf is TrialLimit::limit.
func limitOf(limit hooks.TrialLimit, trial config.TrialConfig) int64 {
	switch limit {
	case hooks.TrialLimitTasks:
		return trial.Tasks
	case hooks.TrialLimitPages:
		return trial.Pages
	}
	return trial.Members
}

// Billing holds what the routes, the guard and the jobs share (billing::Billing).
type Billing struct {
	config       config.BillingConfig
	db           *db.Database
	jobs         *jobs.JobStore
	stripe       *StripeClient
	publicOrigin string

	// plans is Stripe's description of the configured prices, fetched once per process.
	plansMu sync.Mutex
	plans   []PlanView
}

// New is Billing::new.
func New(cfg config.BillingConfig, database *db.Database, jobStore *jobs.JobStore, publicOrigin string) *Billing {
	return &Billing{config: cfg, db: database, jobs: jobStore, stripe: NewStripeClient(cfg),
		publicOrigin: strings.TrimRight(publicOrigin, "/")}
}

func (b *Billing) plan(key string) *config.Plan {
	for i := range b.config.Plans {
		if b.config.Plans[i].Key == key {
			return &b.config.Plans[i]
		}
	}
	return nil
}

func (b *Billing) planForPrice(priceID string) *config.Plan {
	for i := range b.config.Plans {
		if b.config.Plans[i].PriceID == priceID {
			return &b.config.Plans[i]
		}
	}
	return nil
}

// Plans are the configured plans as Stripe describes them, fetched once per process. While Stripe fails, each
// plan has only its key and a name made from it, and the next call asks again.
func (b *Billing) Plans(ctx context.Context) []PlanView {
	b.plansMu.Lock()
	defer b.plansMu.Unlock()
	if b.plans != nil {
		return b.plans
	}
	views := make([]PlanView, len(b.config.Plans))
	errs := make([]error, len(b.config.Plans))
	var wg sync.WaitGroup
	for i, plan := range b.config.Plans {
		wg.Add(1)
		go func() {
			defer wg.Done()
			price, err := b.stripe.Price(ctx, plan.PriceID)
			if err != nil {
				errs[i] = err
				return
			}
			productID, currency := price.Product.ID, price.Currency
			view := PlanView{Key: plan.Key, ProductID: &productID, Name: price.Product.Name, Amount: price.UnitAmount,
				Currency: &currency}
			if price.Recurring != nil {
				switch price.Recurring.Interval {
				case "month", "year":
					interval := price.Recurring.Interval
					view.Interval = &interval
				}
			}
			views[i] = view
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			slog.Warn("fetching the plan prices from Stripe failed", "error", err)
			fallback := make([]PlanView, len(b.config.Plans))
			for i, plan := range b.config.Plans {
				fallback[i] = PlanView{Key: plan.Key, Name: capitalize(plan.Key)}
			}
			return fallback
		}
	}
	b.plans = views
	return views
}

// capitalize upper-cases the first character (fallback_plan's name).
func capitalize(key string) string {
	first, size := utf8.DecodeRuneInString(key)
	if size == 0 {
		return ""
	}
	return string(unicode.ToUpper(first)) + key[size:]
}
