package billing

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"slices"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/session"
)

// Billing routes: the workspace's plan, Stripe Checkout and Billing Portal redirects (owner
// only), and the Stripe webhook. Mounted only in Orbit Cloud, so they answer 404 elsewhere.

const webhookPath = "/api/v1/billing/stripe/webhook"

// syncedEvents are the Stripe events that can change a workspace's subscription.
var syncedEvents = []string{
	"checkout.session.completed",
	"customer.subscription.created",
	"customer.subscription.updated",
	"customer.subscription.deleted",
}

type routes struct {
	billing *Billing
	auth    *session.Authenticator
}

// Register adds the billing routes (billing::router).
func Register(r *httpx.Router, auth *session.Authenticator, billing *Billing) {
	h := &routes{billing: billing, auth: auth}
	r.Handle("GET /api/v1/workspaces/{workspace_id}/billing", h.getBilling)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/billing/checkout", h.checkout)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/billing/portal", h.portal)
	r.Handle("GET /api/v1/billing/trial", h.accountTrial)
	r.Handle("POST "+webhookPath, h.stripeWebhook)
}

// BillingView is the workspace's subscription and what the caller may do about it.
type BillingView struct {
	// Plan is the subscribed plan's key, when its Stripe price is one of the configured plans.
	Plan   *string             `json:"plan"`
	Status *SubscriptionStatus `json:"status"`
	Access WorkspaceAccess     `json:"access"`
	// Exempt: the root user's first workspace, full access without a subscription.
	Exempt bool `json:"exempt"`
	// CancelAtPeriodEnd: the subscription ends at current_period_end instead of renewing.
	CancelAtPeriodEnd bool              `json:"cancel_at_period_end"`
	CurrentPeriodEnd  *timestamp.Millis `json:"current_period_end"`
	// Plans a workspace can subscribe to, in order.
	Plans []PlanView `json:"plans"`
	// HasCustomer: the workspace has a Stripe customer, so the Billing Portal can open.
	HasCustomer bool `json:"has_customer"`
	// CanManage: the caller may start a checkout and open the Billing Portal (the owner).
	CanManage bool `json:"can_manage"`
	// TrialDays is how long a new workspace's trial lasts; 0 when new workspaces have none.
	TrialDays uint32 `json:"trial_days"`
	// Trial is set only while access is trial.
	Trial *TrialView `json:"trial"`
}

// PlanView is a plan as Stripe describes its price. When Stripe cannot be reached, only key and a name made from
// it are set.
type PlanView struct {
	Key       string  `json:"key"`
	ProductID *string `json:"product_id"`
	Name      string  `json:"name"`
	// Amount is in the currency's minor units (cents).
	Amount *int64 `json:"amount"`
	// Currency is ISO 4217, lowercase (usd).
	Currency *string `json:"currency"`
	// Interval is month or year.
	Interval *string `json:"interval"`
}

// TrialView is a trial workspace's end and usage of its limits.
type TrialView struct {
	EndsAt  timestamp.Millis `json:"ends_at"`
	Tasks   Usage            `json:"tasks"`
	Pages   Usage            `json:"pages"`
	Members Usage            `json:"members"`
}

type Usage struct {
	Used  int64 `json:"used"`
	Limit int64 `json:"limit"`
}

type checkoutBody struct {
	// One of BillingView.plans.
	Plan string `json:"plan"`
}

// redirect is a Stripe page to send the browser to.
type redirect struct {
	URL string `json:"url"`
}

// AccountTrial is the caller's trial, which every workspace the caller creates shares.
type AccountTrial struct {
	// Days is how long a trial lasts; 0 when new workspaces have none.
	Days uint32 `json:"days"`
	// EndsAt is when the trial ends (or ended); null when the caller has had no trial.
	EndsAt *timestamp.Millis `json:"ends_at"`
}

// authenticated is authenticate_session with the handler's instance.
func (h *routes) authenticated(c *httpx.Ctx, instance string) (*session.Session, error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return nil, httpx.AsError(err).WithInstance(instance)
	}
	return s, nil
}

func internal(instance string, cause error) *httpx.Error {
	return httpx.NewError(http.StatusInternalServerError, "internal_error", "Internal error",
		"The request could not be completed.").WithInstance(instance).WithCause(cause)
}

func stripeFailed(instance string, err error) *httpx.Error {
	slog.Warn("Stripe request failed", "error", err)
	return httpx.NewError(http.StatusBadGateway, "stripe_unavailable", "Billing unavailable",
		"Stripe could not be reached. Try again in a moment.").WithInstance(instance)
}

func subscriptionActive(instance string) *httpx.Error {
	return httpx.NewError(http.StatusConflict, "subscription_active", "Subscription active",
		"The workspace already has a subscription. Change it in the billing portal.").WithInstance(instance)
}

func (h *routes) accountTrial(c *httpx.Ctx) error {
	const instance = "/api/v1/billing/trial"
	s, err := h.authenticated(c, instance)
	if err != nil {
		return err
	}
	started, err := accountTrialStart(c.Context(), h.billing.db.Pool(), s.User.ID)
	if err != nil {
		return internal(instance, err)
	}
	trial := h.billing.config.Trial
	view := AccountTrial{Days: trial.Days}
	if started != nil {
		ends := timestamp.FromMillis(saturatingAdd(*started, TrialMillis(trial)))
		view.EndsAt = &ends
	}
	return c.OK(view)
}

// member is the workspace, the acting member and the session of a member of the workspace.
func (h *routes) member(c *httpx.Ctx, instance string) (id.ID, *policy.Actor, *session.Session, error) {
	s, err := h.authenticated(c, instance)
	if err != nil {
		return id.ID{}, nil, nil, err
	}
	notFound := httpx.NewError(http.StatusNotFound, "billing_workspace_not_found", "Workspace not found",
		"The workspace does not exist or you are not a member.").WithInstance(instance)
	workspaceID, err := id.Parse(c.Path("workspace_id"))
	if err != nil {
		return id.ID{}, nil, nil, notFound
	}
	actor, err := access.Actor(c.Context(), h.billing.db.Pool(), workspaceID, s.User.ID)
	if err != nil {
		return id.ID{}, nil, nil, internal(instance, err)
	}
	if actor == nil {
		return id.ID{}, nil, nil, notFound
	}
	return workspaceID, actor, s, nil
}

// manager is the workspace, the actor and the caller's email, for a caller who may manage billing.
func (h *routes) manager(c *httpx.Ctx, instance string) (id.ID, id.ID, string, error) {
	workspaceID, actor, s, err := h.member(c, instance)
	if err != nil {
		return id.ID{}, id.ID{}, "", err
	}
	if !actor.Can(policy.BillingManage) {
		return id.ID{}, id.ID{}, "", httpx.NewError(http.StatusForbidden, "billing_owner_required", "Owner required",
			"Only the workspace owner manages billing.").WithInstance(instance)
	}
	return workspaceID, actor.UserID, s.User.Email, nil
}

func workspaceInstance(c *httpx.Ctx, suffix string) string {
	return "/api/v1/workspaces/" + c.Path("workspace_id") + "/billing" + suffix
}

func (h *routes) getBilling(c *httpx.Ctx) error {
	instance := workspaceInstance(c, "")
	workspaceID, actor, _, err := h.member(c, instance)
	if err != nil {
		return err
	}
	ctx, database := c.Context(), h.billing.db
	s, err := subscription(ctx, database.Pool(), workspaceID)
	if err != nil {
		return internal(instance, err)
	}
	now := timestamp.Now()
	trialConfig := h.billing.config.Trial
	workspaceAccess := s.Access(now, trialConfig)
	var trial *TrialView
	if workspaceAccess == Trial {
		usage := func(limit hooks.TrialLimit) (Usage, error) {
			used, err := trialUsage(ctx, database.Pool(), workspaceID, limit, now)
			if err != nil {
				return Usage{}, internal(instance, err)
			}
			return Usage{Used: used, Limit: limitOf(limit, trialConfig)}, nil
		}
		trial = &TrialView{EndsAt: timestamp.FromMillis(s.TrialEndsAt(trialConfig))}
		if trial.Tasks, err = usage(hooks.TrialLimitTasks); err != nil {
			return err
		}
		if trial.Pages, err = usage(hooks.TrialLimitPages); err != nil {
			return err
		}
		if trial.Members, err = usage(hooks.TrialLimitMembers); err != nil {
			return err
		}
	}
	var periodEnd *timestamp.Millis
	if s.CurrentPeriodEnd != nil {
		end := timestamp.FromMillis(*s.CurrentPeriodEnd)
		periodEnd = &end
	}
	return c.OK(BillingView{Plan: s.Plan, Status: s.Status, Access: workspaceAccess, Exempt: s.Exempt,
		CancelAtPeriodEnd: s.CancelAtPeriodEnd, CurrentPeriodEnd: periodEnd, Plans: h.billing.Plans(ctx),
		HasCustomer: s.StripeCustomerID != nil, CanManage: actor.Can(policy.BillingManage),
		TrialDays: trialConfig.Days, Trial: trial})
}

// checkout starts a Stripe Checkout for the plan and returns its URL. Refused while the workspace already has full
// access (a subscription, or the exempt workspace), or while Stripe reports a live subscription of the workspace's
// customer: plan changes and cancellations go through the Billing Portal. Open Checkout Sessions of the customer
// expire first.
func (h *routes) checkout(c *httpx.Ctx) error {
	var body checkoutBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	instance := workspaceInstance(c, "/checkout")
	workspaceID, actorID, email, err := h.manager(c, instance)
	if err != nil {
		return err
	}
	plan := h.billing.plan(body.Plan)
	if plan == nil {
		return httpx.NewError(http.StatusUnprocessableEntity, "unknown_plan", "Unknown plan", "The plan is not offered.").
			WithInstance(instance)
	}
	ctx, database, stripe := c.Context(), h.billing.db, h.billing.stripe
	s, err := subscription(ctx, database.Pool(), workspaceID)
	if err != nil {
		return internal(instance, err)
	}
	if s.Access(timestamp.Now(), h.billing.config.Trial) == Full {
		return subscriptionActive(instance)
	}
	var customerID string
	if s.StripeCustomerID != nil {
		customerID = *s.StripeCustomerID
	} else {
		var name string
		if err := database.Pool().QueryRowContext(ctx, "SELECT name FROM workspaces WHERE id = $1", workspaceID).
			Scan(&name); err != nil {
			return internal(instance, err)
		}
		created, err := stripe.CreateCustomer(ctx, workspaceID, name, email)
		if err != nil {
			return stripeFailed(instance, err)
		}
		if customerID, err = saveCustomer(ctx, database, workspaceID, created, timestamp.Now()); err != nil {
			return internal(instance, err)
		}
	}
	// Also for a customer created just now: a concurrent checkout may have saved its customer first and opened a
	// session for it.
	if err := h.refuseDuplicateCheckout(c, workspaceID, customerID, instance); err != nil {
		return err
	}
	origin := h.billing.publicOrigin
	url, err := stripe.createCheckoutSession(ctx, checkoutRequest{customerID: customerID, priceID: plan.PriceID,
		workspaceID: workspaceID, successURL: origin + "/settings/billing?checkout=success",
		cancelURL: origin + "/settings/billing?checkout=cancel"})
	if err != nil {
		return stripeFailed(instance, err)
	}
	h.audit(c, workspaceID, actorID, "billing.checkout_started", map[string]any{"plan": plan.Key})
	return c.OK(redirect{URL: url})
}

// audit records a billing action in the workspace's audit log. Stripe already acted, so a failure is logged
// instead of failing the request.
func (h *routes) audit(c *httpx.Ctx, workspaceID, actorID id.ID, action string, metadata map[string]any) {
	if err := recordAudit(c.Context(), h.billing.db, workspaceID, actorID, action, c.RequestID(), metadata,
		timestamp.Now()); err != nil {
		slog.Warn("billing audit event could not be recorded", "error", err, "action", action)
	}
}

// refuseDuplicateCheckout asks Stripe, not the stored state, so a subscription whose webhook has not arrived yet
// also counts: a live one refuses the checkout (and queues the sync Orbit missed), and open Checkout Sessions
// expire, so a second tab cannot subscribe the workspace twice.
func (h *routes) refuseDuplicateCheckout(c *httpx.Ctx, workspaceID id.ID, customerID, instance string) error {
	ctx, stripe := c.Context(), h.billing.stripe
	subscriptions, err := stripe.customerSubscriptions(ctx, customerID)
	if err != nil {
		return stripeFailed(instance, err)
	}
	for _, live := range subscriptions {
		if GrantsAccess(ParseStatus(live.Status)) {
			if err := h.billing.enqueueSync(ctx, live.ID, &workspaceID); err != nil {
				slog.Warn("queueing the Stripe sync failed", "error", err)
			}
			return subscriptionActive(instance)
		}
	}
	if err := stripe.expireOpenCheckoutSessions(ctx, customerID); err != nil {
		return stripeFailed(instance, err)
	}
	return nil
}

// portal opens the Stripe Billing Portal (payment method, invoices, plan changes, cancellation).
func (h *routes) portal(c *httpx.Ctx) error {
	instance := workspaceInstance(c, "/portal")
	workspaceID, actorID, _, err := h.manager(c, instance)
	if err != nil {
		return err
	}
	ctx := c.Context()
	s, err := subscription(ctx, h.billing.db.Pool(), workspaceID)
	if err != nil {
		return internal(instance, err)
	}
	if s.StripeCustomerID == nil {
		return httpx.NewError(http.StatusConflict, "billing_customer_missing", "No billing account",
			"The workspace has not subscribed yet. Choose a plan first.").WithInstance(instance)
	}
	url, err := h.billing.stripe.createPortalSession(ctx, *s.StripeCustomerID, h.billing.publicOrigin+"/settings/billing")
	if err != nil {
		return stripeFailed(instance, err)
	}
	h.audit(c, workspaceID, actorID, "billing.portal_opened", map[string]any{})
	return c.OK(redirect{URL: url})
}

// stripeWebhook takes Stripe's snapshot events. It verifies Stripe-Signature, records the event id once and
// queues billing.stripe_sync for events that can change a subscription; others are ignored.
func (h *routes) stripeWebhook(c *httpx.Ctx) error {
	badRequest := func(code, title, detail string) error {
		return httpx.NewError(http.StatusBadRequest, code, title, detail).WithInstance(webhookPath)
	}
	invalidEvent := func() error {
		return badRequest("invalid_stripe_event", "Invalid Stripe event", "The webhook payload is not a Stripe event.")
	}
	body, err := io.ReadAll(c.R.Body)
	if err != nil {
		return err
	}
	signature, _ := headerStr(c.R.Header, "stripe-signature")
	if VerifySignature(string(h.billing.config.WebhookSecret), signature, body, timestamp.Now().Int64()/1000) != nil {
		return badRequest("invalid_stripe_signature", "Invalid Stripe signature",
			"The webhook signature is missing, invalid or too old.")
	}
	var event any
	if json.Unmarshal(body, &event) != nil {
		return invalidEvent()
	}
	eventID, idOK := field(event, "id").(string)
	kind, kindOK := field(event, "type").(string)
	if !idOK || !kindOK {
		return invalidEvent()
	}
	if !slices.Contains(syncedEvents, kind) {
		return c.Status(http.StatusOK)
	}
	object := field(field(event, "data"), "object")
	var subscriptionID, workspace any
	if kind == "checkout.session.completed" {
		subscriptionID, workspace = field(object, "subscription"), field(object, "client_reference_id")
	} else {
		subscriptionID, workspace = field(object, "id"), field(field(object, "metadata"), "workspace_id")
	}
	// A checkout in payment mode has no subscription: nothing to sync.
	subscription, ok := subscriptionID.(string)
	if !ok {
		return c.Status(http.StatusOK)
	}
	var workspaceID *id.ID
	if text, ok := workspace.(string); ok {
		if parsed, err := id.Parse(text); err == nil {
			workspaceID = &parsed
		}
	}
	ctx, database := c.Context(), h.billing.db
	isNew, err := recordEvent(ctx, database, eventID, timestamp.Now())
	if err != nil {
		return internal(webhookPath, err)
	}
	if isNew {
		if err := h.billing.enqueueSync(ctx, subscription, workspaceID); err != nil {
			slog.Warn("queueing the Stripe sync failed", "error", err, "event_id", eventID)
			// Stripe redelivers after an error; let that delivery queue the job.
			_ = forgetEvent(ctx, database, eventID)
			return internal(webhookPath, err)
		}
	}
	return c.Status(http.StatusOK)
}

// field is the member name of an object, nil otherwise.
func field(value any, name string) any {
	if object, ok := value.(map[string]any); ok {
		return object[name]
	}
	return nil
}

// headerStr is the first value of name when it is visible ASCII (HeaderValue::to_str); "" otherwise.
func headerStr(header http.Header, name string) (string, bool) {
	values := header.Values(name)
	if len(values) == 0 {
		return "", false
	}
	for _, b := range []byte(values[0]) {
		if (b < 0x20 || b > 0x7e) && b != '\t' {
			return "", false
		}
	}
	return values[0], true
}
