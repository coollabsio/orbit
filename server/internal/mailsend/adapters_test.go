package mailsend

// Adapter tests (spec §5.5): the shared helpers, and the size and address checks
// every route gets. The SMTP adapters are in smtp_adapter_test.go, direct delivery in direct_test.go, the HTTP
// adapters and the provider headers in http_test.go.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const testRaw = "From: Alice <alice@example.com>\r\nTo: Bob <bob@x.test>\r\nSubject: Hi\r\n\r\nHello\r\n.leading dot\r\n"

func ptr[T any](value T) *T { return &value }

func testRoute(kind mailstore.SendRouteKind, settings mailstore.RouteSettings) *mailstore.SendRoute {
	return &mailstore.SendRoute{
		ID:        id.New(),
		Kind:      kind,
		Name:      "Test",
		Settings:  settings,
		CreatedAt: timestamp.Now(),
	}
}

func testContext(dns maildns.FakeDns, allowPrivate bool) *DeliveryContext {
	return NewDeliveryContext(maildns.FixedHostname("out.orbit.test"), DnsMx{DNS: dns}, allowPrivate)
}

var noSecrets = &mailstore.RouteSecrets{Kind: "none"}

type outcomes map[string]RecipientOutcome

func (o outcomes) String() string {
	var parts []string
	for address, outcome := range o {
		parts = append(parts, fmt.Sprintf("%s: %+v", address, outcome))
	}
	return strings.Join(parts, "; ")
}

func deliver(t *testing.T, route *mailstore.SendRoute, secrets *mailstore.RouteSecrets, ctx *DeliveryContext,
	mailFrom string, to []string) outcomes {
	t.Helper()
	return deliverFrom(t, route, secrets, ctx, mailFrom, "example.com", to)
}

func deliverFrom(t *testing.T, route *mailstore.SendRoute, secrets *mailstore.RouteSecrets, ctx *DeliveryContext,
	mailFrom, fromDomain string, to []string) outcomes {
	t.Helper()
	adapter := AdapterFor(route, secrets, ctx)
	outgoing := &Outgoing{
		Raw:         []byte(testRaw),
		MailFrom:    mailFrom,
		FromDomain:  fromDomain,
		Recipients:  to,
		Correlation: "corr-1",
	}
	done := make(chan []Result, 1)
	go func() { done <- adapter.Deliver(context.Background(), outgoing) }()
	var results []Result
	select {
	case results = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("delivery did not finish")
	}
	if len(results) != len(to) {
		t.Fatalf("one outcome for each recipient: got %d for %d: %+v", len(results), len(to), results)
	}
	out := outcomes{}
	for _, result := range results {
		out[result.Address] = result.Outcome
	}
	return out
}

func isAccepted(o RecipientOutcome) bool { return o.Kind == Accepted }

func deferredWith(o RecipientOutcome, text string) bool {
	return o.Kind == Deferred && strings.Contains(o.Response, text)
}

func bouncedWith(o RecipientOutcome, text string) bool {
	return o.Kind == Bounced && strings.Contains(o.Response, text)
}

func TestMessageOverRouteLimitBounces(t *testing.T) {
	route := smtpRoute("127.0.0.1", 1, mailstore.SmtpSecurityNone)
	route.Settings.MaxMessageBytes = 10
	got := deliver(t, route, noSecrets, testContext(maildns.NewFakeDns(), true), "bounce+t1@example.com",
		[]string{"bob@x.test"})
	if !bouncedWith(got["bob@x.test"], "5.3.4") {
		t.Fatal(got)
	}
	// Orbit's own refusal of the message, not of the address.
	if !got["bob@x.test"].Rejected {
		t.Fatal(got)
	}
}
