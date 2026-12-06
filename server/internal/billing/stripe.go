package billing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// APIVersion: every request names its API version, so the account's default version cannot change the shapes
// below. Since 2025-03-31 the billing period lives on subscription items.
const APIVersion = "2026-09-30.endive"

// signatureToleranceSeconds is how old a webhook signature may be (Stripe's libraries use the same tolerance).
const signatureToleranceSeconds = 5 * 60

// StripeError is a failed Stripe call (StripeError). Status is 0 unless Stripe answered (StripeError::Api).
type StripeError struct {
	Status  int
	Message string
	kind    stripeErrorKind
}

type stripeErrorKind int

const (
	unreachable stripeErrorKind = iota
	apiError
	decodeError
)

func (e *StripeError) Error() string {
	switch e.kind {
	case apiError:
		return fmt.Sprintf("Stripe answered %d: %s", e.Status, e.Message)
	case decodeError:
		return "Stripe sent an unexpected answer: " + e.Message
	}
	return "Stripe could not be reached: " + e.Message
}

// apiStatus is the status of a StripeError::Api, or 0.
func apiStatus(err error) int {
	var stripeErr *StripeError
	if errors.As(err, &stripeErr) && stripeErr.kind == apiError {
		return stripeErr.Status
	}
	return 0
}

// StripeClient makes the few Stripe REST calls billing needs (form-encoded requests, JSON answers).
type StripeClient struct {
	http      *http.Client
	apiBase   string
	secretKey string
}

func NewStripeClient(cfg config.BillingConfig) *StripeClient {
	return &StripeClient{http: &http.Client{Timeout: 20 * time.Second}, apiBase: strings.TrimRight(cfg.APIBase, "/"),
		secretKey: string(cfg.SecretKey)}
}

// Subscription is a subscription as GET /v1/subscriptions/{id} returns it, reduced to what Orbit stores.
type Subscription struct {
	ID                string            `json:"id"`
	Customer          string            `json:"customer"`
	Status            string            `json:"status"`
	CancelAtPeriodEnd bool              `json:"cancel_at_period_end"`
	CancelAt          *int64            `json:"cancel_at"`
	Metadata          map[string]string `json:"metadata"`
	Items             struct {
		Data []struct {
			Price struct {
				ID string `json:"id"`
			} `json:"price"`
			CurrentPeriodEnd *int64 `json:"current_period_end"`
		} `json:"data"`
	} `json:"items"`
}

// PeriodEnd is when the subscription renews or, when it is set to cancel, ends; unix seconds.
func (s *Subscription) PeriodEnd() *int64 {
	if s.CancelAt != nil {
		return s.CancelAt
	}
	var end *int64
	for _, item := range s.Items.Data {
		if item.CurrentPeriodEnd != nil && (end == nil || *item.CurrentPeriodEnd < *end) {
			end = item.CurrentPeriodEnd
		}
	}
	return end
}

func (s *Subscription) Cancels() bool { return s.CancelAtPeriodEnd || s.CancelAt != nil }

// PriceDetails is a price as GET /v1/prices/{id}?expand[]=product returns it, reduced to what plans show.
type PriceDetails struct {
	UnitAmount *int64 `json:"unit_amount"`
	Currency   string `json:"currency"`
	Recurring  *struct {
		Interval string `json:"interval"`
	} `json:"recurring"`
	Product struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"product"`
}

type withID struct {
	ID string `json:"id"`
}

type withURL struct {
	URL string `json:"url"`
}

// checkoutRequest is what a Checkout Session needs.
type checkoutRequest struct {
	customerID, priceID   string
	workspaceID           id.ID
	successURL, cancelURL string
}

// form is an ordered form or query, as reqwest's .form and .query write it.
type form [][2]string

func (f form) encode() string {
	parts := make([]string, len(f))
	for i, pair := range f {
		parts[i] = url.QueryEscape(pair[0]) + "=" + url.QueryEscape(pair[1])
	}
	return strings.Join(parts, "&")
}

// CreateCustomer is the customer of a workspace. The idempotency key makes a retried or concurrent first checkout
// get the same customer back (Stripe keeps keys for 24 hours).
func (s *StripeClient) CreateCustomer(ctx context.Context, workspaceID id.ID, name, email string) (string, error) {
	workspace := workspaceID.String()
	var created withID
	err := s.post(ctx, "/v1/customers", form{{"name", name}, {"email", email}, {"metadata[workspace_id]", workspace}},
		"orbit-workspace-"+workspace+"-customer", &created)
	return created.ID, err
}

// createCheckoutSession is a hosted Checkout Session for one subscription of quantity 1; it returns its URL.
func (s *StripeClient) createCheckoutSession(ctx context.Context, request checkoutRequest) (string, error) {
	workspace := request.workspaceID.String()
	var session withURL
	err := s.post(ctx, "/v1/checkout/sessions", form{
		{"mode", "subscription"},
		{"customer", request.customerID},
		{"line_items[0][price]", request.priceID},
		{"line_items[0][quantity]", "1"},
		{"client_reference_id", workspace},
		{"subscription_data[metadata][workspace_id]", workspace},
		// Stripe Tax: Checkout asks for the billing address (and a VAT id) and saves them on the customer, which
		// has no address before the first checkout.
		{"automatic_tax[enabled]", "true"},
		{"customer_update[address]", "auto"},
		{"customer_update[name]", "auto"},
		{"tax_id_collection[enabled]", "true"},
		{"success_url", request.successURL},
		{"cancel_url", request.cancelURL},
	}, "", &session)
	return session.URL, err
}

// UpdateCustomerEmail sets the customer's email (receipts go there).
func (s *StripeClient) UpdateCustomerEmail(ctx context.Context, customerID, email string) error {
	var updated withID
	return s.post(ctx, "/v1/customers/"+url.PathEscape(customerID), form{{"email", email}}, "", &updated)
}

// createPortalSession is a Billing Portal session for the customer; it returns its URL.
func (s *StripeClient) createPortalSession(ctx context.Context, customerID, returnURL string) (string, error) {
	var session withURL
	err := s.post(ctx, "/v1/billing_portal/sessions", form{{"customer", customerID}, {"return_url", returnURL}}, "",
		&session)
	return session.URL, err
}

func (s *StripeClient) Subscription(ctx context.Context, subscriptionID string) (*Subscription, error) {
	var subscription Subscription
	if err := s.send(ctx, http.MethodGet, "/v1/subscriptions", []string{subscriptionID}, nil, &subscription); err != nil {
		return nil, err
	}
	return &subscription, nil
}

// CancelSubscription cancels the subscription now: no proration credit and no final invoice.
func (s *StripeClient) CancelSubscription(ctx context.Context, subscriptionID string) error {
	var subscription Subscription
	return s.send(ctx, http.MethodDelete, "/v1/subscriptions", []string{subscriptionID}, nil, &subscription)
}

// customerSubscriptions are the customer's subscriptions that are not canceled (up to 100).
func (s *StripeClient) customerSubscriptions(ctx context.Context, customerID string) ([]Subscription, error) {
	var list struct {
		Data []Subscription `json:"data"`
	}
	err := s.send(ctx, http.MethodGet, "/v1/subscriptions", nil, form{{"customer", customerID}, {"limit", "100"}}, &list)
	return list.Data, err
}

// expireOpenCheckoutSessions expires every open Checkout Session of the customer, so only the next one can
// subscribe. A session that completed or expired meanwhile (Stripe answers 400) is skipped.
func (s *StripeClient) expireOpenCheckoutSessions(ctx context.Context, customerID string) error {
	var open struct {
		Data []withID `json:"data"`
	}
	if err := s.send(ctx, http.MethodGet, "/v1/checkout/sessions", nil,
		form{{"customer", customerID}, {"status", "open"}, {"limit", "100"}}, &open); err != nil {
		return err
	}
	for _, session := range open.Data {
		var expired withID
		err := s.send(ctx, http.MethodPost, "/v1/checkout/sessions", []string{session.ID, "expire"}, nil, &expired)
		if err != nil && apiStatus(err) != http.StatusBadRequest {
			return err
		}
	}
	return nil
}

func (s *StripeClient) Price(ctx context.Context, priceID string) (*PriceDetails, error) {
	var price PriceDetails
	if err := s.send(ctx, http.MethodGet, "/v1/prices", []string{priceID}, form{{"expand[]", "product"}},
		&price); err != nil {
		return nil, err
	}
	return &price, nil
}

// send is `{method} {collection}/{segments…}?{query}`, each segment escaped as one path segment.
func (s *StripeClient) send(ctx context.Context, method, collection string, segments []string, query form,
	out any) error {
	target := s.apiBase + collection
	for _, segment := range segments {
		target += "/" + url.PathEscape(segment)
	}
	if len(query) > 0 {
		target += "?" + query.encode()
	}
	request, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return &StripeError{kind: decodeError, Message: err.Error()}
	}
	return s.do(request, out)
}

func (s *StripeClient) post(ctx context.Context, path string, body form, idempotencyKey string, out any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.apiBase+path, strings.NewReader(body.encode()))
	if err != nil {
		return &StripeError{kind: decodeError, Message: err.Error()}
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if idempotencyKey != "" {
		request.Header.Set("Idempotency-Key", idempotencyKey)
	}
	return s.do(request, out)
}

func (s *StripeClient) do(request *http.Request, out any) error {
	request.Header.Set("Authorization", "Bearer "+s.secretKey)
	request.Header.Set("Stripe-Version", APIVersion)
	response, err := s.http.Do(request)
	if err != nil {
		// reqwest's text for a failed request, without its URL and cause.
		return &StripeError{kind: unreachable, Message: "error sending request"}
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return &StripeError{kind: unreachable, Message: "request or response body error"}
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		message := "no error message"
		var problem struct {
			Error struct {
				Message *string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &problem) == nil && problem.Error.Message != nil {
			message = *problem.Error.Message
		}
		return &StripeError{kind: apiError, Status: response.StatusCode, Message: message}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return &StripeError{kind: decodeError, Message: err.Error()}
	}
	return nil
}

var (
	errSignatureMalformed = errors.New("malformed signature")
	errSignatureStale     = errors.New("stale signature")
	errSignatureMismatch  = errors.New("signature mismatch")
)

// VerifySignature checks a Stripe-Signature header (`t=<unix seconds>,v1=<hex>[,v1=…]`): one v1 must be the
// HMAC-SHA256 of "{t}.{body}" under the endpoint secret, and t at most five minutes from now. Other schemes (v0
// test signatures) are ignored.
func VerifySignature(secret, header string, body []byte, nowSeconds int64) error {
	var timestamp *int64
	var signatures [][]byte
	for _, element := range strings.Split(header, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(element), "=")
		if !ok {
			continue
		}
		switch key {
		case "t":
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return errSignatureMalformed
			}
			timestamp = &parsed
		case "v1":
			if decoded, err := hex.DecodeString(value); err == nil {
				signatures = append(signatures, decoded)
			}
		}
	}
	if timestamp == nil || len(signatures) == 0 {
		return errSignatureMalformed
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(*timestamp, 10) + "."))
	mac.Write(body)
	expected := mac.Sum(nil)
	matches := false
	for _, signature := range signatures {
		if hmac.Equal(signature, expected) {
			matches = true
		}
	}
	if !matches {
		return errSignatureMismatch
	}
	diff := nowSeconds - *timestamp
	if diff < 0 {
		diff = -diff
	}
	if diff > signatureToleranceSeconds {
		return errSignatureStale
	}
	return nil
}

// Sign is a valid Stripe-Signature header for body, for tests and local tools.
func Sign(secret string, body []byte, timestamp int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10) + "."))
	mac.Write(body)
	return fmt.Sprintf("t=%d,v1=%s", timestamp, hex.EncodeToString(mac.Sum(nil)))
}
