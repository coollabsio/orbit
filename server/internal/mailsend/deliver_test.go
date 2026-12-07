package mailsend

// Delivery of released messages (spec §5.3 steps 5–7, §5.4): retries,
// local delivery, the suppression list, limits and pauses, envelopes, and live status. The fixture is in
// deliver_fixture_test.go.

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/workspaces"
)

var retrySteps = len(mailstore.RetryStepsMs)

func TestDeliverAllDeliveredMarksDone(t *testing.T) {
	eachDeliverBackend(t, "done", func(t *testing.T, f *deliverFixture) {
		outboundID, t0 := f.send([]string{"a@out.test"}, []string{"b@out.test"}, nil)
		f.run(outboundID, t0)

		recipients := f.recipients(outboundID)
		if len(recipients) != 2 {
			t.Fatalf("%d recipients", len(recipients))
		}
		for _, r := range recipients {
			if r.status != "delivered" || r.attempts != 1 || r.nextAttemptAt != nil ||
				strOr(r.providerMessageID) != "pm-"+r.address {
				t.Fatalf("%+v", r)
			}
		}
		status, hold, summary := f.outbound(outboundID)
		if status != "done" || hold != "" {
			t.Fatalf("outbound %s %s", status, hold)
		}
		var items []map[string]any
		if err := json.Unmarshal([]byte(summary), &items); err != nil {
			t.Fatal(err)
		}
		var listed []string
		for _, item := range items {
			listed = append(listed, fmt.Sprintf("%v %v %v", item["address"], item["kind"], item["status"]))
		}
		sort.Strings(listed)
		if want := []string{"a@out.test to delivered", "b@out.test cc delivered"}; !slices.Equal(listed, want) {
			t.Fatalf("summary %v", listed)
		}
		if runs := f.runs(outboundID); len(runs) != 0 {
			t.Fatalf("nothing left to run: %v", runs)
		}
		if lastSent := f.number("SELECT last_sent_at FROM mail_send_routes WHERE id = $1", f.route); lastSent != t0 {
			t.Fatalf("last_sent_at %d, want %d", lastSent, t0)
		}

		// A later run (an old job) sends nothing again.
		f.run(outboundID, t0+1000)
		if calls := len(f.fake.recorded()); calls != 2 {
			t.Fatalf("%d calls", calls)
		}
	})
}

func TestDeliverDeferredRetriesOnSchedule(t *testing.T) {
	eachDeliverBackend(t, "defer", func(t *testing.T, f *deliverFixture) {
		f.fake.answer("a@out.test", deferredOutcome("451 4.7.1 Try again later"))
		outboundID, t0 := f.send([]string{"a@out.test"}, nil, nil)

		f.run(outboundID, t0)
		r := f.recipients(outboundID)[0]
		if r.status != "deferred" || r.attempts != 1 || r.nextAttemptAt == nil ||
			*r.nextAttemptAt != t0+mailstore.RetryStepsMs[0] || strOr(r.lastResponse) != "451 4.7.1 Try again later" {
			t.Fatalf("%+v next %v response %s", r, r.nextAttemptAt, strOr(r.lastResponse))
		}
		if runs := f.runs(outboundID); !slices.Equal(runs, []int64{t0 + 60_000}) {
			t.Fatalf("runs %v", runs)
		}
		if status, _, _ := f.outbound(outboundID); status != "released" {
			t.Fatal(status)
		}

		// Not due yet: nothing is sent.
		f.clearRuns()
		f.run(outboundID, t0+30_000)
		if calls := len(f.fake.recorded()); calls != 1 {
			t.Fatalf("%d calls", calls)
		}
		if runs := f.runs(outboundID); !slices.Equal(runs, []int64{t0 + 60_000}) {
			t.Fatalf("runs %v", runs)
		}

		f.clearRuns()
		t1 := t0 + 60_000
		f.run(outboundID, t1)
		r = f.recipients(outboundID)[0]
		if r.attempts != 2 || r.nextAttemptAt == nil || *r.nextAttemptAt != t1+5*60_000 {
			t.Fatalf("%+v", r)
		}
		if runs := f.runs(outboundID); !slices.Equal(runs, []int64{t1 + 300_000}) {
			t.Fatalf("runs %v", runs)
		}
		if calls := len(f.fake.recorded()); calls != 2 {
			t.Fatalf("%d calls", calls)
		}

		// A route error is deferred too, never a bounce, and the route shows it.
		f.fake.answer("a@out.test", RouteError("Route error: Postmark refused the route's credentials"))
		f.clearRuns()
		t2 := t1 + 300_000
		f.run(outboundID, t2)
		r = f.recipients(outboundID)[0]
		if r.status != "deferred" || r.nextAttemptAt == nil || *r.nextAttemptAt != t2+15*60_000 {
			t.Fatalf("%+v", r)
		}
		if lastError := f.text("SELECT last_error FROM mail_send_routes WHERE id = $1", f.route); lastError !=
			"Route error: Postmark refused the route's credentials" {
			t.Fatalf("last_error %q", lastError)
		}
	})
}

func TestDeliverGivesUpAfterLastStepAndMovesThreadToInbox(t *testing.T) {
	eachDeliverBackend(t, "giveup", func(t *testing.T, f *deliverFixture) {
		f.fake.answer("a@out.test", deferredOutcome("451 4.3.0 Busy"))
		outboundID, t0 := f.send([]string{"a@out.test"}, nil, nil)
		f.run(outboundID, t0)
		thread := f.threadOf(outboundID)
		if folder, read := f.threadState(thread); folder != "archive" || !read {
			t.Fatalf("thread %s read %v", folder, read)
		}

		// The last step was waited for.
		t1 := t0 + 1000
		f.exec(fmt.Sprintf("UPDATE mail_outbound_recipients SET attempts = %d, next_attempt_at = %d "+
			"WHERE outbound_id = $1", retrySteps, t1), outboundID)
		f.clearRuns()
		f.run(outboundID, t1)
		r := f.recipients(outboundID)[0]
		if r.status != "bounced" || r.attempts != 13 || !strings.HasPrefix(strOr(r.lastResponse), "Gave up after 5 days") {
			t.Fatalf("%+v %s", r, strOr(r.lastResponse))
		}
		if status, _, _ := f.outbound(outboundID); status != "done" {
			t.Fatal(status)
		}
		if runs := f.runs(outboundID); len(runs) != 0 {
			t.Fatalf("runs %v", runs)
		}
		if folder, read := f.threadState(thread); folder != "inbox" || read {
			t.Fatalf("thread %s read %v", folder, read)
		}
		if kind := f.bounceKind(outboundID, "a@out.test"); kind != "gave_up" {
			t.Fatal(kind)
		}

		// Giving up on route errors is the route's fault, not the recipient's.
		f.fake.answer("r@out.test", RouteError("Route error: Mailgun refused the route's credentials"))
		outboundID, t2 := f.send([]string{"r@out.test"}, nil, nil)
		f.run(outboundID, t2)
		f.exec(fmt.Sprintf("UPDATE mail_outbound_recipients SET attempts = %d, next_attempt_at = %d "+
			"WHERE outbound_id = $1", retrySteps, t2), outboundID)
		f.run(outboundID, t2+1)
		if status := f.statusOf(outboundID, "r@out.test"); status != "bounced" {
			t.Fatal(status)
		}
		if kind := f.bounceKind(outboundID, "r@out.test"); kind != "route" {
			t.Fatal(kind)
		}
	})
}

func TestDeliverSmtpBounceMovesThreadToInbox(t *testing.T) {
	eachDeliverBackend(t, "bounce", func(t *testing.T, f *deliverFixture) {
		f.fake.answer("gone@out.test", Bounce("permanent error (550): 5.1.1 No such user"))
		outboundID, t0 := f.send([]string{"gone@out.test", "a@out.test"}, nil, nil)
		f.run(outboundID, t0)
		if status := f.statusOf(outboundID, "gone@out.test"); status != "bounced" {
			t.Fatal(status)
		}
		if kind := f.bounceKind(outboundID, "gone@out.test"); kind != "hard" {
			t.Fatal(kind)
		}
		if kind := f.bounceKind(outboundID, "a@out.test"); kind != "" {
			t.Fatal(kind)
		}
		if status := f.statusOf(outboundID, "a@out.test"); status != "delivered" {
			t.Fatal(status)
		}
		statuses, err := f.mail.OutboundRecipients(f.ctx, outboundID, at(t0))
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, s := range statuses {
			if s.Address == "gone@out.test" {
				found = true
				if s.BounceKind == nil || *s.BounceKind != mailstore.BounceKindHard {
					t.Fatalf("%+v", s)
				}
			}
		}
		if !found {
			t.Fatal("gone@out.test not listed")
		}
		status, _, summary := f.outbound(outboundID)
		if status != "done" || !strings.Contains(summary, "5.1.1 No such user") {
			t.Fatalf("%s %s", status, summary)
		}
		if folder, read := f.threadState(f.threadOf(outboundID)); folder != "inbox" || read {
			t.Fatalf("thread %s read %v", folder, read)
		}
	})
}

func TestDeliverDelayedFlagAfter4h(t *testing.T) {
	eachDeliverBackend(t, "delayed", func(t *testing.T, f *deliverFixture) {
		f.fake.answer("a@out.test", deferredOutcome("421 4.4.2 Timeout"))
		outboundID, t0 := f.send([]string{"a@out.test"}, nil, nil)
		f.run(outboundID, t0)
		statusAt := func(now int64) mailstore.RecipientStatus {
			statuses, err := f.mail.OutboundRecipients(f.ctx, outboundID, at(now))
			if err != nil {
				t.Fatal(err)
			}
			return statuses[0]
		}
		if soon := statusAt(t0 + hourMs); soon.Status != "deferred" || soon.Delayed {
			t.Fatalf("%+v", soon)
		}
		// Exactly 4 h is not yet delayed; one millisecond more is.
		if edge := statusAt(t0 + 4*hourMs); edge.Delayed {
			t.Fatalf("%+v", edge)
		}
		late := statusAt(t0 + 4*hourMs + 1)
		if !late.Delayed || late.Attempts != 1 || late.NextAttemptAt == nil || *late.NextAttemptAt != at(t0+60_000) {
			t.Fatalf("%+v", late)
		}
	})
}

func TestDeliverStaleSendingRequeuedAfterLease(t *testing.T) {
	eachDeliverBackend(t, "stale", func(t *testing.T, f *deliverFixture) {
		outboundID, t0 := f.send([]string{"a@out.test"}, nil, nil)
		f.release(outboundID, t0)
		// A worker claimed it and stopped before the result.
		f.exec(fmt.Sprintf("UPDATE mail_outbound_recipients SET status = 'sending', attempts = 1, "+
			"attempt_id = '%s', updated_at = %d WHERE outbound_id = $1", id.New(), t0), outboundID)

		// Inside the lease: not sent, the next run is when the lease ends.
		next := f.deliverDue(f.state(), outboundID, t0+1000)
		if next == nil || *next != at(t0+mailstore.SendingLeaseMs) {
			t.Fatalf("next %v", next)
		}
		if calls := f.fake.recorded(); len(calls) != 0 {
			t.Fatalf("%d calls", len(calls))
		}
		if n, err := f.mail.RequeueStaleSending(f.ctx, mailstore.SendingLeaseMs,
			at(t0+mailstore.SendingLeaseMs-1)); err != nil || n != 0 {
			t.Fatalf("requeue inside the lease: %d %v", n, err)
		}

		t1 := t0 + mailstore.SendingLeaseMs
		if n, err := f.mail.RequeueStaleSending(f.ctx, mailstore.SendingLeaseMs, at(t1)); err != nil || n != 1 {
			t.Fatalf("requeue after the lease: %d %v", n, err)
		}
		if status := f.statusOf(outboundID, "a@out.test"); status != "deferred" {
			t.Fatal(status)
		}
		if next := f.deliverDue(f.state(), outboundID, t1); next != nil {
			t.Fatalf("next %v, want done", *next)
		}
		if status := f.statusOf(outboundID, "a@out.test"); status != "delivered" {
			t.Fatal(status)
		}
		if attempts := f.recipients(outboundID)[0].attempts; attempts != 2 {
			t.Fatalf("sent again: at least once: %d attempts", attempts)
		}
	})
}

func TestDeliverLocalRecipientGoesToIntake(t *testing.T) {
	eachDeliverBackend(t, "local", func(t *testing.T, f *deliverFixture) {
		second, _ := f.secondWorkspace("ok")
		outboundID, t0 := f.send([]string{"carl@two.test", "x@out.test"}, []string{"nobody@two.test"}, nil)
		f.run(outboundID, t0)

		if got := f.fake.recipientSet(); !slices.Equal(got, []string{"x@out.test"}) {
			t.Fatalf("only the outside recipient goes by the route: %v", got)
		}
		if status := f.statusOf(outboundID, "carl@two.test"); status != "delivered" {
			t.Fatal(status)
		}
		if status := f.statusOf(outboundID, "x@out.test"); status != "delivered" {
			t.Fatal(status)
		}
		unknown := f.recipient(outboundID, "nobody@two.test")
		if unknown.status != "bounced" || !strings.Contains(strOr(unknown.lastResponse), "5.1.1") {
			t.Fatalf("%+v %s", unknown, strOr(unknown.lastResponse))
		}
		if kind := f.bounceKind(outboundID, "nobody@two.test"); kind != "hard" {
			t.Fatal(kind)
		}

		var receiptID, source, auth, sha, mailFrom string
		if err := f.database.Pool().QueryRowContext(f.ctx, "SELECT id, source, auth, raw_sha256, mail_from "+
			"FROM mail_receipts WHERE workspace_id = $1", second).Scan(&receiptID, &source, &auth, &sha,
			&mailFrom); err != nil {
			t.Fatal(err)
		}
		if source != "local" || auth != `{"local":true}` || mailFrom != "team@one.test" {
			t.Fatalf("receipt %s %s %s", source, auth, mailFrom)
		}
		sentSha := f.text("SELECT r.raw_sha256 FROM mail_outbound o JOIN mail_messages m ON m.id = o.message_id "+
			"JOIN mail_receipts r ON r.id = m.receipt_id WHERE o.id = $1", outboundID)
		if sha != sentSha {
			t.Fatal("not the same bytes as the sent copy")
		}

		// Ingested, the message shows DKIM as passed.
		ingested, err := f.mail.Ingest(f.ctx, id.MustParse(receiptID), timestamp.Now())
		if err != nil || ingested.Kind != mailstore.IngestOutcomeIngested {
			t.Fatalf("not ingested: %+v %v", ingested, err)
		}
		thread := f.text("SELECT thread_id FROM mail_thread_messages WHERE message_id = $1", ingested.MessageID)
		detail, err := f.mail.GetThread(f.ctx, second, f.user, id.MustParse(thread))
		if err != nil {
			t.Fatal(err)
		}
		if dkim := detail.Messages[0].Auth.Dkim; dkim != mailstore.MailAuthResultPass {
			t.Fatalf("dkim %s", dkim)
		}
	})
}

func TestDeliverLocalCopyToOwnMailboxDedupes(t *testing.T) {
	eachDeliverBackend(t, "dedupe", func(t *testing.T, f *deliverFixture) {
		outboundID, t0 := f.send([]string{"team@one.test"}, nil, nil)
		f.run(outboundID, t0)
		if calls := f.fake.recorded(); len(calls) != 0 {
			t.Fatalf("%d calls", len(calls))
		}
		if status := f.statusOf(outboundID, "team@one.test"); status != "delivered" {
			t.Fatal(status)
		}
		receipt := f.text("SELECT id FROM mail_receipts WHERE source = 'local'")
		if _, err := f.mail.Ingest(f.ctx, id.MustParse(receipt), timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if copies := f.number("SELECT CAST(COUNT(*) AS BIGINT) FROM mail_thread_messages WHERE mailbox_id = $1",
			f.mailbox); copies != 1 {
			t.Fatalf("the sent copy only: %d", copies)
		}
	})
}

func TestDeliverVerifiedDomainWithMxElsewhereGoesByRoute(t *testing.T) {
	eachDeliverBackend(t, "mxelse", func(t *testing.T, f *deliverFixture) {
		second, _ := f.secondWorkspace("mx.elsewhere.test")
		outboundID, t0 := f.send([]string{"carl@two.test"}, nil, nil)
		f.run(outboundID, t0)
		if got := f.fake.recipientSet(); !slices.Equal(got, []string{"carl@two.test"}) {
			t.Fatalf("%v", got)
		}
		if status := f.statusOf(outboundID, "carl@two.test"); status != "delivered" {
			t.Fatal(status)
		}
		if receipts := f.number("SELECT CAST(COUNT(*) AS BIGINT) FROM mail_receipts WHERE workspace_id = $1",
			second); receipts != 0 {
			t.Fatalf("%d receipts", receipts)
		}
	})
}

func TestDeliverSuppressedRecipientSkipped(t *testing.T) {
	eachDeliverBackend(t, "suppr", func(t *testing.T, f *deliverFixture) {
		f.exec("INSERT INTO mail_suppressions (workspace_id, address, reason, created_at) "+
			"VALUES ($1, 'gone@out.test', 'hard_bounce', 0)", f.workspace)
		outboundID, t0 := f.send([]string{"Gone@out.test", "a@out.test"}, nil, nil)
		f.run(outboundID, t0)
		if got := f.fake.recipientSet(); !slices.Equal(got, []string{"a@out.test"}) {
			t.Fatalf("%v", got)
		}
		var gone *recipientRecord
		for _, r := range f.recipients(outboundID) {
			if strings.EqualFold(r.address, "gone@out.test") {
				gone = &r
			}
		}
		if gone == nil || gone.status != "suppressed" || gone.attempts != 0 {
			t.Fatalf("never tried: %+v", gone)
		}
		if status, _, _ := f.outbound(outboundID); status != "done" {
			t.Fatal(status)
		}

		// Once the entry is removed, a new message to the address goes.
		f.exec("DELETE FROM mail_suppressions")
		outboundID, t1 := f.send([]string{"gone@out.test"}, nil, nil)
		f.run(outboundID, t1)
		if status := f.statusOf(outboundID, "gone@out.test"); status != "delivered" {
			t.Fatal(status)
		}
	})
}

func TestDeliverLimitHoldThenRelease(t *testing.T) {
	eachDeliverBackend(t, "limit", func(t *testing.T, f *deliverFixture) {
		f.exec("INSERT INTO mail_send_policies (workspace_id, tier, custom_limits, created_at, updated_at) "+
			"VALUES ($1, 'custom', $2, 0, 0)", f.workspace, `{"per_user_hour":2,"per_user_day":1000,`+
			`"per_ws_hour":1000,"per_ws_day":1000,"max_recipients":50}`)
		f.exec("UPDATE mail_member_settings SET undo_send_seconds = 10")
		// Both pass Send (neither is due yet), and both are due at the same time.
		now := timestamp.Now()
		first, due := f.sendAt([]string{"a1@out.test", "a2@out.test"}, nil, nil, now)
		second, dueToo := f.sendAt([]string{"b1@out.test"}, nil, nil, now)
		if due != dueToo {
			t.Fatalf("%d != %d", due, dueToo)
		}
		releasedAt := func(outboundID id.ID) []int64 {
			var out []int64
			for _, r := range f.recipients(outboundID) {
				out = append(out, f.number("SELECT released_at FROM mail_outbound_recipients WHERE id = $1", r.id))
			}
			return out
		}

		// The first finds the second's recipient in the window: over the hour limit, it waits, and its recipients
		// keep their room from now.
		f.run(first, due)
		if status, hold, _ := f.outbound(first); status != "released" || hold != "limit" {
			t.Fatalf("%s %s", status, hold)
		}
		if calls := f.fake.recorded(); len(calls) != 0 {
			t.Fatalf("%d calls", len(calls))
		}
		room := due + hourMs
		if runs := f.runs(first); !slices.Equal(runs, []int64{room}) {
			t.Fatalf("runs %v, want %d", runs, room)
		}
		if got := releasedAt(first); !slices.Equal(got, []int64{due, due}) {
			t.Fatalf("released_at %v", got)
		}

		// The second comes after the hold: it waits behind the first instead of taking its room.
		f.run(second, due)
		if status := f.statusOf(second, "b1@out.test"); status != "queued" {
			t.Fatal(status)
		}
		if _, hold, _ := f.outbound(second); hold != "limit" {
			t.Fatal(hold)
		}
		if runs := f.runs(second); !slices.Equal(runs, []int64{room}) {
			t.Fatalf("runs %v", runs)
		}

		// At its time the first goes, and counts from then.
		f.run(first, room)
		for _, address := range []string{"a1@out.test", "a2@out.test"} {
			if status := f.statusOf(first, address); status != "delivered" {
				t.Fatal(address, status)
			}
		}
		if status, hold, _ := f.outbound(first); status != "done" || hold != "" {
			t.Fatalf("%s %s", status, hold)
		}
		if got := releasedAt(first); !slices.Equal(got, []int64{room, room}) {
			t.Fatalf("released_at %v", got)
		}

		// The second still waits for the first's hour, then goes.
		f.clearRuns()
		f.run(second, room)
		if status := f.statusOf(second, "b1@out.test"); status != "queued" {
			t.Fatal(status)
		}
		if runs := f.runs(second); !slices.Equal(runs, []int64{room + hourMs}) {
			t.Fatalf("runs %v", runs)
		}
		f.run(second, room+hourMs)
		if status := f.statusOf(second, "b1@out.test"); status != "delivered" {
			t.Fatal(status)
		}
		var order []string
		for _, call := range f.fake.recorded() {
			order = append(order, call.recipients...)
		}
		if len(order) != 3 || order[2] != "b1@out.test" {
			t.Fatalf("order %v", order)
		}
	})
}

func TestDeliverPausedHolds(t *testing.T) {
	eachDeliverBackend(t, "paused", func(t *testing.T, f *deliverFixture) {
		outboundID, t0 := f.send([]string{"a@out.test"}, nil, nil)
		f.exec("INSERT INTO mail_send_policies (workspace_id, tier, paused_at, pause_reason, created_at, updated_at) "+
			"VALUES ($1, 'standard', 1, 'bounces', 0, 0)", f.workspace)
		f.run(outboundID, t0)
		if status, hold, _ := f.outbound(outboundID); status != "released" || hold != "paused" {
			t.Fatalf("%s %s", status, hold)
		}
		if status := f.statusOf(outboundID, "a@out.test"); status != "queued" {
			t.Fatal(status)
		}
		if calls := f.fake.recorded(); len(calls) != 0 {
			t.Fatalf("%d calls", len(calls))
		}
		if runs := f.runs(outboundID); len(runs) != 0 {
			t.Fatalf("no run until the resume: %v", runs)
		}
		// The sweep leaves it to the resume too.
		if n, err := f.mail.SweepDeliveries(f.ctx, at(t0+1)); err != nil || n != 0 {
			t.Fatalf("sweep %d %v", n, err)
		}

		f.exec("UPDATE mail_send_policies SET paused_at = NULL")
		f.run(outboundID, t0+1000)
		if status := f.statusOf(outboundID, "a@out.test"); status != "delivered" {
			t.Fatal(status)
		}
		if status, hold, _ := f.outbound(outboundID); status != "done" || hold != "" {
			t.Fatalf("%s %s", status, hold)
		}
	})
}

func TestDeliverBccOnlyInEnvelope(t *testing.T) {
	eachDeliverBackend(t, "bcc", func(t *testing.T, f *deliverFixture) {
		outboundID, t0 := f.send([]string{"a@out.test"}, nil, []string{"hidden@out.test"})
		f.run(outboundID, t0)
		if got := f.fake.recipientSet(); !slices.Equal(got, []string{"a@out.test", "hidden@out.test"}) {
			t.Fatalf("%v", got)
		}
		key := f.mail.BounceKey()
		for _, call := range f.fake.recorded() {
			if strings.Contains(call.raw, "hidden@out.test") || strings.Contains(strings.ToLower(call.raw), "\nbcc:") {
				t.Fatal(call.raw)
			}
			// Direct: one envelope for each recipient, with its own bounce address.
			if len(call.recipients) != 1 {
				t.Fatalf("%v", call.recipients)
			}
			local, domain, ok := strings.Cut(call.mailFrom, "@")
			if !ok || domain != "one.test" || call.fromDomain != "one.test" {
				t.Fatalf("%s %s", call.mailFrom, call.fromDomain)
			}
			recipient, ok := mail.ParseBounceLocalPart(local, key)
			if !ok {
				t.Fatalf("not a bounce token: %s", local)
			}
			recipientID := id.ID(recipient)
			if call.correlation != recipientID.String() {
				t.Fatalf("correlation %s, want %s", call.correlation, recipientID)
			}
			if address := f.text("SELECT address FROM mail_outbound_recipients WHERE id = $1", recipientID); address !=
				call.recipients[0] {
				t.Fatalf("%s != %s", address, call.recipients[0])
			}
		}
		if status := f.statusOf(outboundID, "hidden@out.test"); status != "delivered" {
			t.Fatal(status)
		}
	})
}

func TestDeliverEnvelopeByRouteKind(t *testing.T) {
	eachDeliverBackend(t, "envelope", func(t *testing.T, f *deliverFixture) {
		// An instance relay: the context that may reach private addresses, one call for all.
		f.exec("UPDATE mail_send_routes SET kind = 'postmark' WHERE id = $1", f.route)
		outboundID, t0 := f.send([]string{"a@out.test"}, []string{"b@out.test"}, nil)
		f.run(outboundID, t0)
		if calls := f.fake.recorded(); len(calls) != 0 {
			t.Fatalf("%d calls", len(calls))
		}
		calls := f.instanceFake.recorded()
		if len(calls) != 1 || calls[0].mailFrom != "team@one.test" || calls[0].correlation != outboundID.String() ||
			len(calls[0].recipients) != 2 || !strings.HasPrefix(calls[0].raw, "X-PM-KeepID: true\r\n") {
			t.Fatalf("%+v", calls)
		}

		// A workspace's route: public addresses only.
		f.exec("UPDATE mail_send_routes SET workspace_id = $1, kind = 'resend' WHERE id = $2", f.workspace, f.route)
		outboundID, t1 := f.send([]string{"a@out.test"}, []string{"b@out.test"}, nil)
		f.run(outboundID, t1)
		if n := len(f.instanceFake.recorded()); n != 1 {
			t.Fatalf("%d instance calls", n)
		}
		// Resend: one for each recipient, keyed by outbound and recipient.
		calls = f.fake.recorded()
		if len(calls) != 2 {
			t.Fatalf("%d calls", len(calls))
		}
		for _, call := range calls {
			outbound, recipient, _ := strings.Cut(call.correlation, ":")
			if call.mailFrom != "team@one.test" || outbound != outboundID.String() ||
				!strings.HasPrefix(call.raw, "Resend-Idempotency-Key: "+outbound+":"+recipient+"\r\n") {
				t.Fatalf("%+v", call)
			}
		}
		if status, _, _ := f.outbound(outboundID); status != "done" {
			t.Fatal(status)
		}
	})
}

func TestDeliverLiveEventOnStatusChange(t *testing.T) {
	eachDeliverBackend(t, "live", func(t *testing.T, f *deliverFixture) {
		outboundID, t0 := f.send([]string{"a@out.test"}, nil, nil)
		f.release(outboundID, t0)
		thread := f.threadOf(outboundID)
		before := len(f.mailEvents())
		f.deliverDue(f.state(), outboundID, t0)
		events := f.mailEvents()[before:]
		if len(events) == 0 {
			t.Fatal("no event")
		}
		wantRecipients := map[string]any{"to": "users", "users": []any{f.user.String()}}
		for _, e := range events {
			if e.event["type"] != "thread.updated" || e.event["thread_id"] != thread ||
				e.event["mailbox_id"] != f.mailbox.String() || !reflect.DeepEqual(e.recipients, wantRecipients) {
				t.Fatalf("%+v", e)
			}
		}
	})
}

func TestDeliverSweepRequeuesStrandedDelivery(t *testing.T) {
	eachDeliverBackend(t, "sweep", func(t *testing.T, f *deliverFixture) {
		outboundID, t0 := f.send([]string{"a@out.test"}, nil, nil)
		// Released, then the job was lost before delivery.
		f.release(outboundID, t0)
		if n, err := f.mail.SweepDeliveries(f.ctx, at(t0+1)); err != nil || n != 1 {
			t.Fatalf("sweep %d %v", n, err)
		}
		if runs := f.runs(outboundID); !slices.Equal(runs, []int64{t0 + 1}) {
			t.Fatalf("runs %v", runs)
		}
		// A queued run is enough.
		if n, err := f.mail.SweepDeliveries(f.ctx, at(t0+2)); err != nil || n != 0 {
			t.Fatalf("second sweep %d %v", n, err)
		}
		// The held-release sweep is unchanged by it.
		if n, err := f.mail.SweepReleases(f.ctx, at(t0+2)); err != nil || n != 0 {
			t.Fatalf("release sweep %d %v", n, err)
		}
	})
}

func TestDeliverSlowSendTimesOutAndLateResultIsIgnored(t *testing.T) {
	eachDeliverBackend(t, "slow", func(t *testing.T, f *deliverFixture) {
		f.fake.setDelay(5 * time.Second)
		outboundID, t0 := f.send([]string{"slow@out.test"}, nil, nil)
		f.release(outboundID, t0)
		next := f.deliverDue(f.stateWith(100*time.Millisecond), outboundID, t0)
		if next == nil || *next != at(t0+mailstore.RetryStepsMs[0]) {
			t.Fatalf("next %v", next)
		}
		r := f.recipients(outboundID)[0]
		if r.status != "deferred" || strOr(r.lastResponse) != "Timed out" {
			t.Fatalf("%+v %s", r, strOr(r.lastResponse))
		}

		// An attempt handed on after its lease: the old attempt's late result changes nothing.
		f.fake.setDelay(0)
		t1 := t0 + mailstore.RetryStepsMs[0]
		old := id.New()
		claimed, err := f.mail.ClaimRecipients(f.ctx, outboundID, old, at(t1))
		if err != nil || claimed.Kind != mailstore.ClaimClaimed || len(claimed.Recipients) != 1 {
			t.Fatalf("%+v %v", claimed, err)
		}
		recipientID := claimed.Recipients[0].ID
		if _, err := f.mail.RequeueStaleSending(f.ctx, mailstore.SendingLeaseMs,
			at(t1+mailstore.SendingLeaseMs)); err != nil {
			t.Fatal(err)
		}
		newAttempt := id.New()
		t2 := t1 + mailstore.SendingLeaseMs
		claimed, err = f.mail.ClaimRecipients(f.ctx, outboundID, newAttempt, at(t2))
		if err != nil || claimed.Kind != mailstore.ClaimClaimed || len(claimed.Recipients) != 1 {
			t.Fatalf("not claimed: %+v %v", claimed, err)
		}
		late, err := f.mail.RecordOutcomes(f.ctx, outboundID, old, []mailstore.RecipientAttempt{{
			RecipientID: recipientID, Result: Attempt(Bounce("550 5.1.1 late"))}}, at(t2+1))
		if err != nil || late.Done {
			t.Fatalf("%+v %v", late, err)
		}
		if status := f.statusOf(outboundID, "slow@out.test"); status != "sending" {
			t.Fatalf("still the new attempt's: %s", status)
		}
		if kind := f.bounceKind(outboundID, "slow@out.test"); kind != "" {
			t.Fatal(kind)
		}
		if _, err := f.mail.RecordOutcomes(f.ctx, outboundID, newAttempt, []mailstore.RecipientAttempt{{
			RecipientID: recipientID, Result: Attempt(Accept(nil))}}, at(t2+2)); err != nil {
			t.Fatal(err)
		}
		if status := f.statusOf(outboundID, "slow@out.test"); status != "delivered" {
			t.Fatal(status)
		}
	})
}

func TestDeliverSuspendedDomainIsLocalInGraceAndRefusedAfter(t *testing.T) {
	eachDeliverBackend(t, "suspend", func(t *testing.T, f *deliverFixture) {
		second, _ := f.secondWorkspace("ok")
		now := timestamp.Now().Int64()
		f.exec(fmt.Sprintf("UPDATE mail_domains SET status = 'suspended', suspended_at = %d WHERE name = 'two.test'",
			now))
		outboundID, t0 := f.send([]string{"carl@two.test"}, nil, nil)
		f.run(outboundID, t0)
		if calls := f.fake.recorded(); len(calls) != 0 {
			t.Fatalf("%d calls", len(calls))
		}
		if status := f.statusOf(outboundID, "carl@two.test"); status != "delivered" {
			t.Fatal(status)
		}
		if receipts := f.number("SELECT CAST(COUNT(*) AS BIGINT) FROM mail_receipts WHERE workspace_id = $1",
			second); receipts != 1 {
			t.Fatalf("%d receipts", receipts)
		}

		// Past the grace period intake refuses it: recorded as that refusal, not sent by the route.
		f.exec(fmt.Sprintf("UPDATE mail_domains SET suspended_at = %d WHERE name = 'two.test'",
			now-mailstore.SuspendedGraceMs-1))
		outboundID, t1 := f.send([]string{"carl@two.test"}, nil, nil)
		f.run(outboundID, t1)
		if calls := f.fake.recorded(); len(calls) != 0 {
			t.Fatalf("%d calls", len(calls))
		}
		r := f.recipients(outboundID)[0]
		if r.status != "bounced" || !strings.Contains(strOr(r.lastResponse), "5.7.1") {
			t.Fatalf("%+v %s", r, strOr(r.lastResponse))
		}
		if kind := f.bounceKind(outboundID, "carl@two.test"); kind != "rejected" {
			t.Fatalf("the domain's state, not a bad address: %s", kind)
		}
	})
}

func TestDeliverUnreadableMessageBouncesAsUnreadable(t *testing.T) {
	eachDeliverBackend(t, "unread", func(t *testing.T, f *deliverFixture) {
		outboundID, t0 := f.send([]string{"a@out.test"}, nil, nil)
		f.release(outboundID, t0)
		// Its data key is gone.
		f.exec("UPDATE mail_receipts SET key_version = 99 WHERE source = 'sent'")
		f.run(outboundID, t0)
		if calls := f.fake.recorded(); len(calls) != 0 {
			t.Fatalf("%d calls", len(calls))
		}
		r := f.recipients(outboundID)[0]
		if r.status != "bounced" || !strings.HasPrefix(strOr(r.lastResponse), "The message could not be read") {
			t.Fatalf("%+v %s", r, strOr(r.lastResponse))
		}
		if kind := f.bounceKind(outboundID, "a@out.test"); kind != "unreadable" {
			t.Fatal(kind)
		}
		if status, _, _ := f.outbound(outboundID); status != "done" {
			t.Fatal(status)
		}
	})
}

func TestDeliverOrbitRefusalsAreRejectedNotHard(t *testing.T) {
	eachDeliverBackend(t, "refusal", func(t *testing.T, f *deliverFixture) {
		// Too large for the route (its limit went down after Send).
		outboundID, t0 := f.send([]string{"a@out.test"}, nil, nil)
		f.exec(`UPDATE mail_send_routes SET settings = '{"max_message_bytes": 100}' WHERE id = $1`, f.route)
		f.run(outboundID, t0)
		if calls := f.fake.recorded(); len(calls) != 0 {
			t.Fatalf("%d calls", len(calls))
		}
		r := f.recipients(outboundID)[0]
		if r.status != "bounced" || !strings.HasPrefix(strOr(r.lastResponse), "5.3.4") {
			t.Fatalf("%+v %s", r, strOr(r.lastResponse))
		}
		if kind := f.bounceKind(outboundID, "a@out.test"); kind != "rejected" {
			t.Fatal(kind)
		}
		_, _, summary := f.outbound(outboundID)
		var items []map[string]any
		if err := json.Unmarshal([]byte(summary), &items); err != nil || items[0]["bounce_kind"] != "rejected" {
			t.Fatalf("summary %s %v", summary, err)
		}
		f.exec("UPDATE mail_send_routes SET settings = '{}'")

		// A suspended mailbox on this instance refuses it; an unknown user there is a bad address.
		f.secondWorkspace("ok")
		f.exec("UPDATE mailboxes SET status = 'suspended' WHERE name = 'Carl'")
		outboundID, t1 := f.send([]string{"carl@two.test"}, []string{"nobody@two.test"}, nil)
		f.run(outboundID, t1)
		if calls := f.fake.recorded(); len(calls) != 0 {
			t.Fatalf("%d calls", len(calls))
		}
		if status := f.statusOf(outboundID, "carl@two.test"); status != "bounced" {
			t.Fatal(status)
		}
		if kind := f.bounceKind(outboundID, "carl@two.test"); kind != "rejected" {
			t.Fatal(kind)
		}
		if kind := f.bounceKind(outboundID, "nobody@two.test"); kind != "hard" {
			t.Fatal(kind)
		}
		statuses, err := f.mail.OutboundRecipients(f.ctx, outboundID, at(t1))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(statuses, func(s mailstore.RecipientStatus) bool {
			return s.BounceKind != nil && *s.BounceKind == mailstore.BounceKindRejected
		}) {
			t.Fatalf("%+v", statuses)
		}
	})
}

func TestDeliverOneDeadlineBoundsTheWholeRun(t *testing.T) {
	eachDeliverBackend(t, "deadline", func(t *testing.T, f *deliverFixture) {
		f.fake.setDelay(2 * time.Second)
		var to []string
		for n := range 12 {
			to = append(to, fmt.Sprintf("r%d@out.test", n))
		}
		outboundID, t0 := f.send(to, nil, nil)
		f.release(outboundID, t0)
		started := time.Now()
		next := f.deliverDue(f.stateWith(500*time.Millisecond), outboundID, t0)
		took := time.Since(started)
		// Eight calls start, are cut off at the deadline, and the other four never start: with a timeout for each
		// call this would take two rounds (1 s).
		if took >= 950*time.Millisecond {
			t.Fatalf("took %v", took)
		}
		if calls := f.fake.recorded(); len(calls) != 8 {
			t.Fatalf("%d calls", len(calls))
		}
		if next == nil || *next != at(t0+mailstore.RetryStepsMs[0]) {
			t.Fatalf("next %v", next)
		}
		recipients := f.recipients(outboundID)
		if len(recipients) != 12 {
			t.Fatalf("%d recipients", len(recipients))
		}
		for _, r := range recipients {
			if r.status != "deferred" || strOr(r.lastResponse) != "Timed out" {
				t.Fatalf("%+v %s", r, strOr(r.lastResponse))
			}
		}
	})
}

func TestDeliverRemoteTextNeverPicksTheKind(t *testing.T) {
	eachDeliverBackend(t, "remote", func(t *testing.T, f *deliverFixture) {
		// A remote 5xx that reads like Orbit's own refusals is still a refusal of the address.
		f.fake.answer("a@out.test", Bounce(mailstore.LocalDomainUnavailable))
		f.fake.answer("b@out.test", Bounce(mailstore.RouteTooLarge+" (100 bytes)"))
		// A remote deferral that reads like a route error is a temporary failure.
		f.fake.answer("c@out.test", deferredOutcome("Route error: not really"))
		outboundID, t0 := f.send([]string{"a@out.test", "b@out.test", "c@out.test"}, nil, nil)
		f.run(outboundID, t0)
		for _, address := range []string{"a@out.test", "b@out.test"} {
			if kind := f.bounceKind(outboundID, address); kind != "hard" {
				t.Fatal(address, kind)
			}
		}
		if status := f.statusOf(outboundID, "c@out.test"); status != "deferred" {
			t.Fatal(status)
		}
		t1 := t0 + 1000
		f.exec(fmt.Sprintf("UPDATE mail_outbound_recipients SET attempts = %d, next_attempt_at = %d "+
			"WHERE outbound_id = $1 AND address = 'c@out.test'", retrySteps, t1), outboundID)
		f.run(outboundID, t1)
		if status := f.statusOf(outboundID, "c@out.test"); status != "bounced" {
			t.Fatal(status)
		}
		if kind := f.bounceKind(outboundID, "c@out.test"); kind != "gave_up" {
			t.Fatal(kind)
		}
	})
}

func TestDeliverMailOfARemovedMemberKeepsDelivering(t *testing.T) {
	eachDeliverBackend(t, "removed", func(t *testing.T, f *deliverFixture) {
		bea := f.bea()
		f.fake.answer("a@out.test", deferredOutcome("451 4.3.0 Busy"))
		f.fake.answer("c@out.test", Bounce("550 5.1.1 No such user"))
		t0 := timestamp.Now().Int64()
		outboundID, _ := f.sendAs(bea, []string{"a@out.test", "b@out.test", "c@out.test"}, nil, nil, at(t0))
		f.run(outboundID, t0)
		for address, want := range map[string]string{"a@out.test": "deferred", "b@out.test": "delivered",
			"c@out.test": "bounced"} {
			if status := f.statusOf(outboundID, address); status != want {
				t.Fatal(address, status)
			}
		}

		if err := workspaces.NewStore(f.database, false).RemoveMember(f.ctx, f.workspace, bea, f.user, 0, "request",
			at(t0)); err != nil {
			t.Fatal(err)
		}
		// The message and its recipients stay, without their author.
		if n := f.number("SELECT CAST(COUNT(*) AS BIGINT) FROM (SELECT membership_id FROM mail_outbound "+
			"WHERE id = $1 UNION ALL SELECT membership_id FROM mail_outbound_recipients WHERE outbound_id = $1) a "+
			"WHERE membership_id IS NULL", outboundID); n != 4 {
			t.Fatalf("%d rows without author, want 4", n)
		}
		if status, _, _ := f.outbound(outboundID); status != "released" {
			t.Fatal(status)
		}
		// The mailbox's other member still sees each recipient's status.
		detail, err := f.mail.GetThread(f.ctx, f.workspace, f.user, id.MustParse(f.threadOf(outboundID)))
		if err != nil {
			t.Fatal(err)
		}
		var statuses []string
		for _, message := range detail.Messages {
			if message.Delivery != nil {
				for _, r := range message.Delivery.Recipients {
					statuses = append(statuses, r.Address+" "+r.Status)
				}
				break
			}
		}
		sort.Strings(statuses)
		if want := []string{"a@out.test deferred", "b@out.test delivered", "c@out.test bounced"}; !slices.Equal(
			statuses, want) {
			t.Fatalf("statuses %v", statuses)
		}

		// The deferred recipient is still delivered (only the workspace's limits apply).
		f.fake.answer("a@out.test", Accept(nil))
		t1 := t0 + mailstore.RetryStepsMs[0]
		f.clearRuns()
		f.run(outboundID, t1)
		if status := f.statusOf(outboundID, "a@out.test"); status != "delivered" {
			t.Fatal(status)
		}
		// A member of the mailbox may still retry the bounced one.
		f.fake.answer("c@out.test", Accept(nil))
		c := f.recipient(outboundID, "c@out.test").id
		if _, err := f.mail.RetryRecipient(f.ctx, f.workspace, f.membership, outboundID, id.MustParse(c), "request",
			at(t1+1)); err != nil {
			t.Fatal(err)
		}
		f.run(outboundID, t1+2)
		if status := f.statusOf(outboundID, "c@out.test"); status != "delivered" {
			t.Fatal(status)
		}
		if status, _, _ := f.outbound(outboundID); status != "done" {
			t.Fatal(status)
		}
	})
}
