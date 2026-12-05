package mailstore

// Store behavior of events.go: matching an event to a recipient of the
// route, its effects (bounce, complaint, deferral, delivery), retries and the give-up of provider deferrals.

import (
	"context"
	"testing"

	"github.com/coollabsio/orbit/server/internal/mail/events"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// routed is a released message to address through a new instance route of kind mailgun, with its recipient
// delivered and named by the provider's ID "<pid>".
func (f *sendFixture) routed(address, providerID string) (route, outboundID, recipientID id.ID) {
	f.t.Helper()
	route = id.New()
	f.exec("INSERT INTO mail_send_routes (id, workspace_id, kind, name, secrets, settings, created_at, updated_at) "+
		"VALUES ($1, NULL, 'mailgun', 'Mailgun', $2, '{}', 1, 1)", route, []byte{0})
	outboundID, recipientID = f.released(address)
	f.exec("UPDATE mail_outbound SET route_id = $1 WHERE id = $2", route, outboundID)
	f.exec("UPDATE mail_outbound_recipients SET status = 'delivered', provider_message_id = $1, updated_at = 1 "+
		"WHERE id = $2", "<"+providerID+">", recipientID)
	return route, outboundID, recipientID
}

func (f *sendFixture) apply(route id.ID, event events.ParsedEvent) EventOutcome {
	f.t.Helper()
	outcome, err := f.store.ApplyProviderEvent(context.Background(), route, &event, timestamp.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	return outcome
}

func (f *sendFixture) recipientState(recipientID id.ID) (string, string, string) {
	return f.text("SELECT status FROM mail_outbound_recipients WHERE id = $1", recipientID),
		f.text("SELECT bounce_kind FROM mail_outbound_recipients WHERE id = $1", recipientID),
		f.text("SELECT last_response FROM mail_outbound_recipients WHERE id = $1", recipientID)
}

func TestProviderBounceAndComplaint(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newSendFixture(t, database)
		route, _, gone := f.routed("Gone@out.test", "p1@one.test")
		pid := "p1@one.test"
		hard := func(address, diagnostic string) events.ParsedEvent {
			return events.ParsedEvent{ProviderMessageID: &pid, Recipient: address,
				Event: events.ProviderEvent{Kind: events.Bounced, Hard: true, Diagnostic: &diagnostic}}
		}
		// Another route, or another address of the provider message, is ignored.
		if got := f.apply(id.New(), hard("gone@out.test", "550 5.1.1 unknown")); got != EventIgnored {
			t.Fatalf("other route: %v", got)
		}
		if got := f.apply(route, hard("other@out.test", "550 5.1.1 unknown")); got != EventIgnored {
			t.Fatalf("other address: %v", got)
		}
		if got := f.apply(route, hard("gone@OUT.test", "550 5.1.1 unknown")); got != EventApplied {
			t.Fatalf("hard bounce: %v", got)
		}
		if status, kind, response := f.recipientState(gone); status != "bounced" || kind != "hard" ||
			response != "550 5.1.1 unknown" {
			t.Fatalf("state %s %s %s", status, kind, response)
		}
		if n := f.number("SELECT CAST(COUNT(*) AS BIGINT) FROM mail_suppressions WHERE address = 'gone@out.test' "+
			"AND reason = 'hard_bounce' AND recipient_id = $1", gone); n != 1 {
			t.Fatal("not suppressed")
		}
		// The same event again changes nothing.
		if got := f.apply(route, hard("gone@out.test", "550 5.1.1 unknown")); got != EventIgnored {
			t.Fatalf("again: %v", got)
		}
		// A policy refusal bounces hard but does not suppress; a codeless permanent failure does.
		route2, _, policy := f.routed("policy@out.test", "p2@one.test")
		pid = "p2@one.test"
		f.apply(route2, hard("policy@out.test", "550 5.7.1 spam"))
		if status, kind, _ := f.recipientState(policy); status != "bounced" || kind != "hard" {
			t.Fatalf("policy %s %s", status, kind)
		}
		route3, _, codeless := f.routed("codeless@out.test", "p3@one.test")
		pid = "p3@one.test"
		f.apply(route3, events.ParsedEvent{ProviderMessageID: &pid, Recipient: "codeless@out.test",
			Event: events.ProviderEvent{Kind: events.Bounced, Hard: true}})
		if _, _, response := f.recipientState(codeless); response != hardDefault {
			t.Fatalf("default response %q", response)
		}
		if n := f.number("SELECT CAST(COUNT(*) AS BIGINT) FROM mail_suppressions"); n != 2 {
			t.Fatalf("%d suppressions: want gone and codeless", n)
		}
		// A bounce of a recipient being sent is busy.
		route4, _, busy := f.routed("busy@out.test", "p4@one.test")
		f.exec("UPDATE mail_outbound_recipients SET status = 'sending' WHERE id = $1", busy)
		correlation := busy.String()
		if got := f.apply(route4, events.ParsedEvent{Correlation: &correlation, Recipient: "busy@out.test",
			Event: events.ProviderEvent{Kind: events.Bounced}}); got != EventBusy {
			t.Fatalf("sending: %v", got)
		}
		// A complaint suppresses and marks the recipient, which stays delivered.
		route5, outbound5, complained := f.routed("spam@out.test", "p5@one.test")
		correlation = outbound5.String() + ":" + complained.String()
		if got := f.apply(route5, events.ParsedEvent{Correlation: &correlation, Recipient: "spam@out.test",
			Event: events.ProviderEvent{Kind: events.Complained}}); got != EventApplied {
			t.Fatalf("complaint: %v", got)
		}
		if status, _, _ := f.recipientState(complained); status != "delivered" {
			t.Fatalf("complained %s", status)
		}
		if detail := f.text("SELECT detail FROM mail_suppressions WHERE address = 'spam@out.test' AND " +
			"reason = 'complaint'"); detail != complaintDetail {
			t.Fatalf("complaint detail %q", detail)
		}
		if f.number("SELECT complained_at FROM mail_outbound_recipients WHERE id = $1", complained) == 0 {
			t.Fatal("complained_at not set")
		}
	})
}

func TestProviderDeferralDeliveryAndRetry(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx := newSendFixture(t, database), context.Background()
		route, outboundID, slow := f.routed("slow@out.test", "s1@one.test")
		// the message's ID as the correlation: one call for all its recipients
		messageID := outboundID.String()
		at := int64(10)
		deferred := func(at *int64) events.ParsedEvent {
			return events.ParsedEvent{Correlation: &messageID, Recipient: "slow@out.test", AtMs: at,
				Event: events.ProviderEvent{Kind: events.Deferred}}
		}
		// Without a time, or not newer than the last change, a deferral is ignored.
		if got := f.apply(route, deferred(nil)); got != EventIgnored {
			t.Fatalf("no time: %v", got)
		}
		one := int64(1)
		if got := f.apply(route, deferred(&one)); got != EventIgnored {
			t.Fatalf("old: %v", got)
		}
		if got := f.apply(route, deferred(&at)); got != EventApplied {
			t.Fatalf("deferral: %v", got)
		}
		if status, _, response := f.recipientState(slow); status != "deferred" || response != deferredDefault {
			t.Fatalf("deferred %s %q", status, response)
		}
		if next := f.text("SELECT next_attempt_at FROM mail_outbound_recipients WHERE id = $1", slow); next != "" {
			t.Fatalf("next attempt %s: the provider retries", next)
		}
		// Five days after it went, a provider deferral gives up.
		f.exec("UPDATE mail_outbound_recipients SET released_at = 1 WHERE id = $1", slow)
		if n, err := f.store.GiveUpProviderDeferred(ctx, timestamp.Millis(ProviderDeferGiveUpMs)); err != nil || n != 0 {
			t.Fatalf("too early: %d %v", n, err)
		}
		if n, err := f.store.GiveUpProviderDeferred(ctx, timestamp.Millis(ProviderDeferGiveUpMs+1)); err != nil || n != 1 {
			t.Fatalf("give up: %d %v", n, err)
		}
		if status, kind, response := f.recipientState(slow); status != "bounced" || kind != "gave_up" ||
			response != GaveUp+": "+deferredDefault {
			t.Fatalf("gave up %s %s %q", status, kind, response)
		}
		// Delivery wins over Orbit's own deferral, whatever its time.
		route2, _, late := f.routed("late@out.test", "l1@one.test")
		f.exec("UPDATE mail_outbound_recipients SET status = 'deferred', next_attempt_at = 99, updated_at = 50 "+
			"WHERE id = $1", late)
		pid := "l1@one.test"
		early := int64(2)
		if got := f.apply(route2, events.ParsedEvent{ProviderMessageID: &pid, Recipient: "late@out.test", AtMs: &early,
			Event: events.ProviderEvent{Kind: events.Delivered}}); got != EventApplied {
			t.Fatalf("delivered: %v", got)
		}
		if status, _, _ := f.recipientState(late); status != "delivered" {
			t.Fatalf("late %s", status)
		}
		// After a retry, an event from before it (or without a time) is ignored.
		f.exec("UPDATE mail_outbound_recipients SET status = 'deferred', retried_at = 100 WHERE id = $1", late)
		if got := f.apply(route2, events.ParsedEvent{ProviderMessageID: &pid, Recipient: "late@out.test", AtMs: &early,
			Event: events.ProviderEvent{Kind: events.Delivered}}); got != EventIgnored {
			t.Fatalf("before the retry: %v", got)
		}
		if got := f.apply(route2, events.ParsedEvent{ProviderMessageID: &pid, Recipient: "late@out.test",
			Event: events.ProviderEvent{Kind: events.Delivered}}); got != EventIgnored {
			t.Fatalf("without a time after a retry: %v", got)
		}
		after := int64(101)
		if got := f.apply(route2, events.ParsedEvent{ProviderMessageID: &pid, Recipient: "late@out.test", AtMs: &after,
			Event: events.ProviderEvent{Kind: events.Delivered}}); got != EventApplied {
			t.Fatalf("after the retry: %v", got)
		}
	})
}
