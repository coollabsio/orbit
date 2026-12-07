package mailstore

// Store behavior of suppressions.go: the suppression rule, the bounce
// addresses, DSNs, the list of managers, and Retry of a recipient.

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func TestSuppressionRule(t *testing.T) {
	for _, response := range []string{"permanent error (550): 5.1.1 No such user", "550 5.2.1 Mailbox disabled",
		"5.1.10 out.test accepts no mail (null MX)", "permanent error (553): mailbox name invalid",
		"551 user not local"} {
		if !SuppressesResponse(BounceKindHard, response) {
			t.Errorf("%q: want suppressed", response)
		}
	}
	for _, response := range []string{"550 5.7.1 Rejected by policy", "552 5.3.4 Message too big",
		"554 5.6.0 Bad content", "554 Transaction failed", "550 5.2.2 Mailbox full"} {
		if SuppressesResponse(BounceKindHard, response) {
			t.Errorf("%q: want not suppressed", response)
		}
	}
	for _, kind := range []BounceKind{BounceKindRejected, BounceKindGaveUp, BounceKindRoute, BounceKindUnreadable} {
		if SuppressesResponse(kind, "550 5.1.1 No such user") {
			t.Errorf("%s suppressed", kind)
		}
	}
	code, reply := "5.0.0", uint16(550)
	if Suppresses(BounceKindHard, &code, &reply) || !Suppresses(BounceKindHard, nil, &reply) {
		t.Error("the enhanced status decides before the reply")
	}
	gotReply, gotEnhanced := BounceCodes("permanent error (550): 5.1.1 <a@b.test>: unknown")
	if gotReply == nil || *gotReply != 550 || gotEnhanced == nil || *gotEnhanced != "5.1.1" {
		t.Errorf("codes %v %v", gotReply, gotEnhanced)
	}
	if !IsBounceLocal("Bounce+abc") || IsBounceLocal("bounce") || IsBounceLocal("bouncex") {
		t.Error("bounce local parts")
	}
}

func TestManualSuppressionsListAndRemove(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now()
		owner := id.MustParse(f.text("SELECT user_id FROM memberships WHERE workspace_id = $1 AND role = 'owner'",
			f.workspace))
		annUser := id.MustParse(f.text("SELECT user_id FROM memberships WHERE id = $1", f.ann))
		note := "  asked us  "
		entry, err := f.store.AddManualSuppression(ctx, f.workspace, owner, " Someone@Example.COM ", &note, "r", now)
		if err != nil || entry.Address != "someone@example.com" || entry.Reason != SuppressionReasonManual ||
			entry.Detail == nil || *entry.Detail != "asked us" {
			t.Fatalf("entry %+v %v", entry, err)
		}
		if _, err := f.store.AddManualSuppression(ctx, f.workspace, owner, "someone@example.com", nil, "r",
			now); !errors.Is(err, Conflict("suppression_exists")) {
			t.Fatalf("again: %v", err)
		}
		if _, err := f.store.AddManualSuppression(ctx, f.workspace, owner, "not an address", nil, "r",
			now); !errors.Is(err, Unprocessable("suppression_invalid_address")) {
			t.Fatalf("invalid: %v", err)
		}
		if _, err := f.store.AddManualSuppression(ctx, f.workspace, annUser, "x@example.com", nil, "r",
			now); !errors.Is(err, Forbidden("mail_forbidden")) {
			t.Fatalf("member add: %v", err)
		}
		if _, err := f.store.ListSuppressions(ctx, f.workspace, annUser, nil, nil); !errors.Is(err,
			Forbidden("mail_forbidden")) {
			t.Fatalf("member list: %v", err)
		}
		// 60 more at one time: two pages, ordered by address after the time.
		for i := 0; i < 60; i++ {
			f.exec("INSERT INTO mail_suppressions (workspace_id, address, reason, created_at) VALUES ($1, $2, "+
				"'hard_bounce', 5)", f.workspace, fmt.Sprintf("a%02d_x@out.test", i))
		}
		first, err := f.store.ListSuppressions(ctx, f.workspace, owner, nil, nil)
		if err != nil || len(first.Items) != 50 || first.Items[0].Address != "someone@example.com" ||
			first.Cursor == nil || *first.Cursor != "5:a48_x@out.test" {
			t.Fatalf("first page %d %v %v", len(first.Items), first.Cursor, err)
		}
		second, err := f.store.ListSuppressions(ctx, f.workspace, owner, nil, first.Cursor)
		if err != nil || len(second.Items) != 11 || second.Cursor != nil || second.Items[0].Address != "a49_x@out.test" {
			t.Fatalf("second page %d %v %v", len(second.Items), second.Cursor, err)
		}
		// The query is a substring of any case; % and _ are literal.
		query := "A1"
		found, err := f.store.ListSuppressions(ctx, f.workspace, owner, &query, nil)
		if err != nil || len(found.Items) != 10 {
			t.Fatalf("query %d %v", len(found.Items), err)
		}
		for _, literal := range []string{"a_0", "a%0"} {
			if found, err := f.store.ListSuppressions(ctx, f.workspace, owner, &literal, nil); err != nil ||
				len(found.Items) != 0 {
				t.Fatalf("literal %q: %d %v", literal, len(found.Items), err)
			}
		}
		bad := "nope"
		if _, err := f.store.ListSuppressions(ctx, f.workspace, owner, nil, &bad); !errors.Is(err, Invalid("cursor")) {
			t.Fatalf("bad cursor: %v", err)
		}
		if err := f.store.RemoveSuppression(ctx, f.workspace, owner, " SOMEONE@example.com ", "r", now); err != nil {
			t.Fatal(err)
		}
		if err := f.store.RemoveSuppression(ctx, f.workspace, owner, "someone@example.com", "r",
			now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("removed twice: %v", err)
		}
		if n := f.number("SELECT CAST(COUNT(*) AS BIGINT) FROM audit_events WHERE action IN "+
			"('mail.suppression_added', 'mail.suppression_removed') AND workspace_id = $1", f.workspace); n != 2 {
			t.Fatalf("%d audits", n)
		}
		// The draft check names only the draft's own suppressed recipients.
		draftID := f.draft(f.ann, `["A00_X@out.test","a00_x@out.test","free@out.test","bad"]`)
		list, err := f.store.DraftSuppressions(ctx, f.ann, f.workspace, draftID)
		if err != nil || len(list) != 1 || list[0].Address != "a00_x@out.test" {
			t.Fatalf("draft suppressions %+v %v", list, err)
		}
		if _, err := f.store.DraftSuppressions(ctx, f.bob, f.workspace, draftID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("another member's draft: %v", err)
		}
	})
}

func TestBounceRecipientTokens(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now()
		_, recipientID := f.released("x@out.test")
		local := mail.BounceLocalPart(recipientID.Bytes(), f.store.BounceKey())
		if got, err := f.store.BounceRecipient(ctx, local, now); err != nil || got == nil || *got != recipientID {
			t.Fatalf("valid token %v %v", got, err)
		}
		forged := mail.BounceLocalPart(recipientID.Bytes(), [32]byte{1})
		if got, err := f.store.BounceRecipient(ctx, forged, now); err != nil || got != nil {
			t.Fatalf("forged token %v %v", got, err)
		}
		if got, _ := f.store.BounceRecipient(ctx, local, now+timestamp.Millis(BounceTokenTTLMs)); got != nil {
			t.Fatal("a token of a recipient that went 7 days ago is valid")
		}
		unknown := mail.BounceLocalPart(id.New().Bytes(), f.store.BounceKey())
		if got, _ := f.store.BounceRecipient(ctx, unknown, now); got != nil {
			t.Fatal("a token of no recipient is valid")
		}
	})
}

func failedReport(address, status, diagnostic string) []mail.DsnRecipient {
	report := mail.DsnRecipient{Address: address, Action: mail.DsnFailed, Status: status}
	if diagnostic != "" {
		report.Diagnostic = &diagnostic
	}
	return []mail.DsnRecipient{report}
}

func TestProcessDsn(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now()
		outboundID, recipientID := f.released("Gone@Out.test")
		setStatus := func(status string) {
			f.exec("UPDATE mail_outbound_recipients SET status = $1 WHERE id = $2", status, recipientID)
		}
		// Another address, or a delayed report, changes nothing.
		setStatus("delivered")
		if changed, err := f.store.ProcessDsn(ctx, recipientID, failedReport("other@out.test", "5.1.1", ""),
			now); err != nil || changed {
			t.Fatalf("other address %v %v", changed, err)
		}
		delayed := []mail.DsnRecipient{{Address: "gone@out.test", Action: mail.DsnDelayed, Status: "4.4.1"}}
		if changed, err := f.store.ProcessDsn(ctx, recipientID, delayed, now); err != nil || changed {
			t.Fatalf("delayed %v %v", changed, err)
		}
		// Still sending: refused for later.
		setStatus("sending")
		if _, err := f.store.ProcessDsn(ctx, recipientID, failedReport("gone@out.test", "5.1.1", ""),
			now); !errors.Is(err, Conflict("the recipient is still being sent")) {
			t.Fatalf("sending: %v", err)
		}
		// A temporary failure status gives up without suppressing.
		setStatus("delivered")
		if changed, err := f.store.ProcessDsn(ctx, recipientID, failedReport("GONE@out.test", "4.4.7",
			"smtp; 451 4.4.7 expired"), now); err != nil || !changed {
			t.Fatalf("give up %v %v", changed, err)
		}
		if kind := f.text("SELECT bounce_kind FROM mail_outbound_recipients WHERE id = $1", recipientID); kind != "gave_up" {
			t.Fatalf("kind %s", kind)
		}
		if n := f.number("SELECT CAST(COUNT(*) AS BIGINT) FROM mail_suppressions"); n != 0 {
			t.Fatal("a give-up suppressed")
		}
		// A hard failure through the alias (Original-Recipient) bounces and suppresses.
		setStatus("deferred")
		original := "gone@out.test"
		alias := []mail.DsnRecipient{{Address: "real@elsewhere.test", Original: &original, Action: mail.DsnFailed,
			Status: "5.1.1", Diagnostic: ptr("smtp; 550 5.1.1 No such user")}}
		if changed, err := f.store.ProcessDsn(ctx, recipientID, alias, now); err != nil || !changed {
			t.Fatalf("hard %v %v", changed, err)
		}
		if response := f.text("SELECT last_response FROM mail_outbound_recipients WHERE id = $1 AND "+
			"bounce_kind = 'hard'", recipientID); response != "550 5.1.1 No such user" {
			t.Fatalf("response %q", response)
		}
		if detail := f.text("SELECT detail FROM mail_suppressions WHERE address = 'gone@out.test' AND "+
			"reason = 'hard_bounce' AND recipient_id = $1", recipientID); detail != "550 5.1.1 No such user" {
			t.Fatalf("suppression detail %q", detail)
		}
		if status := f.text("SELECT status FROM mail_outbound WHERE id = $1", outboundID); status != "done" {
			t.Fatalf("message %s: nothing is open after the bounce", status)
		}
		// A retried recipient ignores a late DSN.
		setStatus("delivered")
		f.exec("UPDATE mail_outbound_recipients SET retried_at = 1 WHERE id = $1", recipientID)
		if changed, err := f.store.ProcessDsn(ctx, recipientID, failedReport("gone@out.test", "5.1.1", ""),
			now); err != nil || changed {
			t.Fatalf("after a retry %v %v", changed, err)
		}
	})
}

func ptr(value string) *string { return &value }

func TestRetryRecipient(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now()
		outboundID, recipientID := f.released("Gone@out.test")
		if _, err := f.store.RetryRecipient(ctx, f.workspace, f.ann, outboundID, recipientID, "r",
			now); !errors.Is(err, Conflict("recipient_not_failed")) {
			t.Fatalf("queued: %v", err)
		}
		f.exec("UPDATE mail_outbound_recipients SET status = 'bounced', bounce_kind = 'hard', attempts = 3 WHERE id = $1",
			recipientID)
		f.exec("UPDATE mail_outbound SET status = 'done' WHERE id = $1", outboundID)
		f.exec("INSERT INTO mail_suppressions (workspace_id, address, reason, created_at) VALUES ($1, "+
			"'gone@out.test', 'hard_bounce', 1)", f.workspace)
		// Bob is neither the author nor a member of the mailbox.
		if _, err := f.store.RetryRecipient(ctx, f.workspace, f.bob, outboundID, recipientID, "r",
			now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("bob: %v", err)
		}
		jobs := f.sendJobs()
		status, err := f.store.RetryRecipient(ctx, f.workspace, f.ann, outboundID, recipientID, "r", now)
		if err != nil || status.Status != "queued" || status.Attempts != 0 || status.BounceKind != nil {
			t.Fatalf("retried %+v %v", status, err)
		}
		if n := f.number("SELECT CAST(COUNT(*) AS BIGINT) FROM mail_suppressions"); n != 0 {
			t.Fatal("the suppression stays")
		}
		if message := f.text("SELECT status FROM mail_outbound WHERE id = $1", outboundID); message != "released" {
			t.Fatalf("message %s", message)
		}
		if f.sendJobs() != jobs+1 {
			t.Fatal("no mail.send job")
		}
		if retried := f.number("SELECT retried_at FROM mail_outbound_recipients WHERE id = $1",
			recipientID); retried != now.Int64() {
			t.Fatalf("retried_at %d", retried)
		}
		if metadata := f.text("SELECT metadata_json FROM audit_events WHERE action = 'mail.recipient_retried'"); metadata !=
			`{"address":"Gone@out.test","recipient_id":"`+recipientID.String()+`","suppression_removed":true}` {
			t.Fatalf("audit %s", metadata)
		}
		// A purged recipient with a summary is expired; a message of another workspace is not found.
		f.exec("UPDATE mail_outbound SET delivery_summary = '[]' WHERE id = $1", outboundID)
		f.exec("DELETE FROM mail_outbound_recipients WHERE id = $1", recipientID)
		if _, err := f.store.RetryRecipient(ctx, f.workspace, f.ann, outboundID, recipientID, "r",
			now); !errors.Is(err, Conflict("recipient_expired")) {
			t.Fatalf("purged: %v", err)
		}
		if _, err := f.store.RetryRecipient(ctx, id.New(), f.ann, outboundID, recipientID, "r",
			now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("other workspace: %v", err)
		}
	})
}
