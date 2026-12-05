package mailstore

// Store behavior of outbound.go and release.go: the
// hold and its undo, the refusals, the lists, the recipient states and retry steps, and the release sweep.

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

type sendFixture struct {
	t         *testing.T
	database  *db.Database
	store     *Store
	workspace id.ID
	domain    id.ID
	// ann is a member of the shared mailbox team; bob is a member of no mailbox.
	ann, bob    id.ID
	team, sales id.ID
	teamAddress id.ID
}

func (f *sendFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *sendFixture) membership(userID id.ID) id.ID {
	f.t.Helper()
	var raw string
	if err := f.database.Pool().QueryRowContext(context.Background(),
		"SELECT id FROM memberships WHERE workspace_id = $1 AND user_id = $2", f.workspace, userID).Scan(&raw); err != nil {
		f.t.Fatal(err)
	}
	return id.MustParse(raw)
}

// newSendFixture makes a verified domain one.test that can send (MX ok, an active DKIM key, an
// instance SMTP route), a shared mailbox team (team@one.test) with Ann, a shared mailbox sales without her.
func newSendFixture(t *testing.T, database *db.Database) *sendFixture {
	now := timestamp.Now()
	owner := testdb.User(t, database, "owner@example.com")
	f := &sendFixture{t: t, database: database, store: NewStore(database, nil, [32]byte{32}),
		workspace: testdb.Workspace(t, database, owner, "Orbit"), domain: id.New(), team: id.New(), sales: id.New(),
		teamAddress: id.New()}
	annUser, bobUser := testdb.User(t, database, "ann@example.com"), testdb.User(t, database, "bob@example.com")
	testdb.Member(t, database, f.workspace, annUser, "member")
	testdb.Member(t, database, f.workspace, bobUser, "member")
	f.ann, f.bob = f.membership(annUser), f.membership(bobUser)
	route := id.New()
	f.exec("INSERT INTO mail_send_routes (id, workspace_id, kind, name, secrets, settings, created_at, updated_at) "+
		"VALUES ($1, NULL, 'smtp', 'Relay', $2, '{}', $3, $3)", route, []byte("sealed"), now)
	f.exec("INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, send_route_id, dns_report, "+
		"created_at, updated_at) VALUES ($1, $2, 'one.test', 'verified', 'token', $3, $4, $5, $5)",
		f.domain, f.workspace, route, `{"verify":{"status":"ok"},"mx":{"status":"ok"},"dkim":{"status":"ok"},`+
			`"spf":{"status":"ok"},"dmarc":{"status":"ok"}}`, now)
	f.exec("INSERT INTO mail_dkim_keys (id, domain_id, selector, public_key, private_sealed, status, created_at, "+
		"updated_at) VALUES ($1, $2, 'orbit1', 'key', $3, 'active', $4, $4)", id.New(), f.domain, []byte("sealed"), now)
	for _, mailbox := range []struct {
		id      id.ID
		name    string
		address id.ID
		members []id.ID
	}{{f.team, "team", f.teamAddress, []id.ID{f.ann}}, {f.sales, "sales", id.New(), nil}} {
		f.exec("INSERT INTO mailboxes (id, workspace_id, kind, name, status, created_at, updated_at) "+
			"VALUES ($1, $2, 'shared', $3, 'active', $4, $4)", mailbox.id, f.workspace, mailbox.name, now)
		f.exec("INSERT INTO mail_addresses (id, domain_id, mailbox_id, local_part, kind, created_at) "+
			"VALUES ($1, $2, $3, $4, 'primary', $5)", mailbox.address, f.domain, mailbox.id, mailbox.name, now)
		for _, member := range mailbox.members {
			f.exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, $3)",
				mailbox.id, member, now)
		}
	}
	return f
}

// draft is a new draft of the member from the team address.
func (f *sendFixture) draft(membership id.ID, to string) id.ID {
	f.t.Helper()
	draftID, now := id.New(), timestamp.Now()
	f.exec("INSERT INTO mail_drafts (id, workspace_id, membership_id, mailbox_id, from_address_id, mode, to_addrs, "+
		"subject, body_html, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 'new', $6, 'Hello', '<p>Hi</p>', $7, $7)",
		draftID, f.workspace, membership, f.team, f.teamAddress, to, now)
	return draftID
}

func (f *sendFixture) text(query string, args ...any) string {
	f.t.Helper()
	var value sql.NullString
	if err := f.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		f.t.Fatal(err)
	}
	return value.String
}

func (f *sendFixture) number(query string, args ...any) int64 {
	f.t.Helper()
	var value sql.NullInt64
	if err := f.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		f.t.Fatal(err)
	}
	return value.Int64
}

func (f *sendFixture) sendJobs() int64 {
	return f.number("SELECT CAST(COUNT(*) AS BIGINT) FROM jobs WHERE kind = 'mail.send'")
}

func TestSendHoldUndoAndRelease(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx := newSendFixture(t, database), context.Background()
		draft, now := f.draft(f.ann, `["x@out.test"]`), timestamp.Now()
		sent, err := f.store.SendDraft(ctx, f.ann, draft, nil, now)
		if err != nil {
			t.Fatal(err)
		}
		if sent.Status != "held" || sent.Scheduled || sent.ReleaseAt != now+10_000 {
			t.Fatalf("sent %+v: want held for the default undo time of 10 s", sent)
		}
		if payload := f.text("SELECT payload_json FROM jobs WHERE kind = 'mail.send' AND available_at = $1",
			sent.ReleaseAt); payload != `{"outbound_id":"`+sent.ID.String()+`"}` {
			t.Fatalf("job payload %s", payload)
		}
		again, err := f.store.SendDraft(ctx, f.ann, draft, nil, now)
		if err != nil || again.ID != sent.ID || f.sendJobs() != 1 {
			t.Fatalf("second send %+v %v, %d jobs: want the same row and no second job", again, err, f.sendJobs())
		}

		if _, err := f.store.CancelOutbound(ctx, f.bob, sent.ID, now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("another member's undo: %v", err)
		}
		back, err := f.store.CancelOutbound(ctx, f.ann, sent.ID, now)
		if err != nil || back.ID != draft {
			t.Fatalf("undo %v: want the draft back", err)
		}
		if status := f.text("SELECT status FROM mail_outbound WHERE id = $1", sent.ID); status != "cancelled" {
			t.Fatalf("status %s", status)
		}
		// Sent again after the edit: the same row is held again.
		again, err = f.store.SendDraft(ctx, f.ann, draft, nil, now)
		if err != nil || again.ID != sent.ID || again.Status != "held" || f.sendJobs() != 2 {
			t.Fatalf("send after undo %+v %v, %d jobs", again, err, f.sendJobs())
		}

		if claimed, err := f.store.ClaimRelease(ctx, sent.ID, again.ReleaseAt-1); err != nil || claimed {
			t.Fatalf("claim before the release time: %v %v", claimed, err)
		}
		if claimed, err := f.store.ClaimRelease(ctx, sent.ID, again.ReleaseAt); err != nil || !claimed {
			t.Fatalf("claim at the release time: %v %v", claimed, err)
		}
		if _, err := f.store.CancelOutbound(ctx, f.ann, sent.ID, now); !errors.Is(err, Conflict("already_sent")) {
			t.Fatalf("undo after the release: %v", err)
		}
	})
}

func TestSendRefusals(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now()
		past := now - 1
		cases := []struct {
			name   string
			member id.ID
			to     string
			at     *timestamp.Millis
			setup  string
			want   error
		}{
			{"no recipients", f.ann, `[]`, nil, "", Unprocessable("no_recipients")},
			{"invalid address", f.ann, `["not an address"]`, nil, "", Unprocessable("invalid_address")},
			{"scheduled in the past", f.ann, `["x@out.test"]`, &past, "", Invalid("scheduled_at")},
			// Bob is in no mailbox: he cannot send as team@.
			{"send as denied", f.bob, `["x@out.test"]`, nil, "", Forbidden("send_as_denied")},
			{"paused", f.ann, `["x@out.test"]`, nil, "INSERT INTO mail_send_policies (workspace_id, tier, paused_at, " +
				"created_at, updated_at) VALUES ($1, 'unlimited', 1, 1, 1)", Conflict("sending_paused")},
		}
		for _, c := range cases {
			draft := f.draft(c.member, c.to)
			if c.setup != "" {
				f.exec(c.setup, f.workspace)
			}
			if _, err := f.store.SendDraft(ctx, c.member, draft, c.at, now); !errors.Is(err, c.want) {
				t.Errorf("%s: %v, want %v", c.name, err, c.want)
			}
		}
		// Another member's draft is not found.
		if _, err := f.store.SendDraft(ctx, f.bob, f.draft(f.ann, `["x@out.test"]`), nil, now); !errors.Is(err,
			ErrNotFound) {
			t.Errorf("another member's draft: %v", err)
		}
		if f.sendJobs() != 0 {
			t.Errorf("%d jobs after refusals", f.sendJobs())
		}
	})
}

func TestScheduledAndOutboxLists(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now()
		when := now + 3_600_000
		scheduled, err := f.store.SendDraft(ctx, f.ann, f.draft(f.ann, `["x@out.test"]`), &when, now)
		if err != nil || !scheduled.Scheduled || scheduled.ReleaseAt != when {
			t.Fatalf("scheduled %+v %v", scheduled, err)
		}
		held, err := f.store.SendDraft(ctx, f.ann, f.draft(f.ann, `["y@out.test"]`), nil, now)
		if err != nil {
			t.Fatal(err)
		}
		list, err := f.store.ListOutbound(ctx, f.ann, OutboundViewScheduled, nil)
		if err != nil || len(list) != 1 || list[0].Outbound.ID != scheduled.ID || list[0].Subject != "Hello" ||
			len(list[0].To) != 1 || list[0].To[0] != "x@out.test" || list[0].MailboxID != f.team {
			t.Fatalf("scheduled list %+v %v", list, err)
		}
		outbox, err := f.store.ListOutbound(ctx, f.ann, OutboundViewOutbox, &f.team)
		if err != nil || len(outbox) != 1 || outbox[0].Outbound.ID != held.ID {
			t.Fatalf("outbox %+v %v", outbox, err)
		}
		if other, err := f.store.ListOutbound(ctx, f.ann, OutboundViewOutbox, &f.sales); err != nil || len(other) != 0 {
			t.Fatalf("outbox of another mailbox %+v %v", other, err)
		}
		if bobs, err := f.store.ListOutbound(ctx, f.bob, OutboundViewOutbox, nil); err != nil || bobs == nil ||
			len(bobs) != 0 {
			t.Fatalf("another member's outbox %+v %v", bobs, err)
		}
	})
}

// released inserts a released message of Ann's with one queued recipient; returns both ids.
func (f *sendFixture) released(address string) (id.ID, id.ID) {
	outboundID, recipientID, now := id.New(), id.New(), timestamp.Now()
	f.exec("INSERT INTO mail_outbound (id, workspace_id, membership_id, mailbox_id, status, release_at, created_at, "+
		"updated_at) VALUES ($1, $2, $3, $4, 'released', $5, $5, $5)", outboundID, f.workspace, f.ann, f.team, now)
	f.exec("INSERT INTO mail_outbound_recipients (id, outbound_id, workspace_id, membership_id, address, kind, "+
		"status, released_at, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 'to', 'queued', $6, $6, $6)",
		recipientID, outboundID, f.workspace, f.ann, address, now)
	return outboundID, recipientID
}

func TestRecipientStatesAndRetrySteps(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now()
		outboundID, recipientID := f.released("x@out.test")
		attempt := id.New()
		claim, err := f.store.ClaimRecipients(ctx, outboundID, attempt, now)
		if err != nil || claim.Kind != ClaimClaimed || len(claim.Recipients) != 1 || !claim.Changed ||
			claim.Recipients[0].Attempts != 1 {
			t.Fatalf("claim %+v %v", claim, err)
		}
		deferred := AttemptResult{Kind: AttemptDeferred, Response: "451 4.3.0 try\x00later", Cause: DeferCauseTemporary}
		recorded, err := f.store.RecordOutcomes(ctx, outboundID, attempt,
			[]RecipientAttempt{{RecipientID: recipientID, Result: deferred}}, now)
		if err != nil || recorded.Done || recorded.NextAt == nil || *recorded.NextAt != now+timestamp.Millis(RetryStepsMs[0]) {
			t.Fatalf("first deferral %+v %v: want the first retry step", recorded, err)
		}
		if response := f.text("SELECT last_response FROM mail_outbound_recipients WHERE id = $1",
			recipientID); response != "451 4.3.0 try later" {
			t.Fatalf("response %q: want control characters replaced", response)
		}
		// A late result of the same attempt changes nothing.
		late, err := f.store.RecordOutcomes(ctx, outboundID, attempt,
			[]RecipientAttempt{{RecipientID: recipientID, Result: AttemptResult{Kind: AttemptDelivered}}}, now)
		if err != nil || late.Done {
			t.Fatalf("late result %+v %v", late, err)
		}
		// The last step: a deferral after it gives up as gave_up (route for a route error).
		f.exec("UPDATE mail_outbound_recipients SET attempts = $1, next_attempt_at = $2 WHERE id = $3",
			len(RetryStepsMs), now, recipientID)
		attempt = id.New()
		if claim, err := f.store.ClaimRecipients(ctx, outboundID, attempt, now); err != nil || len(claim.Recipients) != 1 {
			t.Fatalf("claim of the due recipient %+v %v", claim, err)
		}
		deferred.Cause = DeferCauseRoute
		recorded, err = f.store.RecordOutcomes(ctx, outboundID, attempt,
			[]RecipientAttempt{{RecipientID: recipientID, Result: deferred}}, now)
		if err != nil || !recorded.Done || !recorded.Bounced || recorded.NextAt != nil {
			t.Fatalf("give up %+v %v", recorded, err)
		}
		statuses, err := f.store.OutboundRecipients(ctx, outboundID, now)
		if err != nil || len(statuses) != 1 || statuses[0].Status != "bounced" || statuses[0].BounceKind == nil ||
			*statuses[0].BounceKind != BounceKindRoute || !statuses[0].Retryable ||
			*statuses[0].LastResponse != GaveUp+": 451 4.3.0 try later" {
			t.Fatalf("statuses %+v %v", statuses, err)
		}
		if summary := f.text("SELECT delivery_summary FROM mail_outbound WHERE id = $1 AND status = 'done'",
			outboundID); summary != `[{"address":"x@out.test","bounce_kind":"route","id":"`+recipientID.String()+
			`","kind":"to","response":"Gave up after 5 days: 451 4.3.0 try later","status":"bounced"}]` {
			t.Fatalf("summary %s", summary)
		}
		// Purged rows: the summary answers, never retryable.
		f.exec("DELETE FROM mail_outbound_recipients WHERE outbound_id = $1", outboundID)
		statuses, err = f.store.OutboundRecipients(ctx, outboundID, now)
		if err != nil || len(statuses) != 1 || statuses[0].ID != recipientID || statuses[0].Retryable {
			t.Fatalf("summarized %+v %v", statuses, err)
		}
	})
}

func TestHardBounceSuppressesAndClaimSkipsSuppressed(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now()
		outboundID, recipientID := f.released("Gone@Out.test")
		attempt := id.New()
		if _, err := f.store.ClaimRecipients(ctx, outboundID, attempt, now); err != nil {
			t.Fatal(err)
		}
		hard := AttemptResult{Kind: AttemptBounced, Response: "550 5.1.1 no such user", BounceKind: BounceKindHard}
		if _, err := f.store.RecordOutcomes(ctx, outboundID, attempt,
			[]RecipientAttempt{{RecipientID: recipientID, Result: hard}}, now); err != nil {
			t.Fatal(err)
		}
		if n := f.number("SELECT CAST(COUNT(*) AS BIGINT) FROM mail_suppressions WHERE address = 'gone@out.test' " +
			"AND reason = 'hard_bounce'"); n != 1 {
			t.Fatalf("%d suppressions: want the hard bounce on the list", n)
		}
		// A new message to the suppressed address is suppressed at the claim, and done.
		second, secondRecipient := f.released("gone@out.test")
		claim, err := f.store.ClaimRecipients(ctx, second, id.New(), now)
		if err != nil || claim.Kind != ClaimClaimed || len(claim.Recipients) != 0 || !claim.Changed {
			t.Fatalf("claim %+v %v", claim, err)
		}
		if status := f.text("SELECT status FROM mail_outbound_recipients WHERE id = $1",
			secondRecipient); status != "suppressed" {
			t.Fatalf("status %s", status)
		}
		if status := f.text("SELECT status FROM mail_outbound WHERE id = $1", second); status != "done" {
			t.Fatalf("message %s", status)
		}
		// A paused workspace holds a message through a shared route.
		third, _ := f.released("z@out.test")
		f.exec("INSERT INTO mail_send_policies (workspace_id, tier, paused_at, created_at, updated_at) "+
			"VALUES ($1, 'unlimited', 1, 1, 1) ON CONFLICT (workspace_id) DO UPDATE SET paused_at = 1", f.workspace)
		if claim, err := f.store.ClaimRecipients(ctx, third, id.New(), now); err != nil || claim.Kind != ClaimPaused {
			t.Fatalf("paused claim %+v %v", claim, err)
		}
		if reason := f.text("SELECT hold_reason FROM mail_outbound WHERE id = $1", third); reason != "paused" {
			t.Fatalf("hold reason %s", reason)
		}
	})
}

func TestReleaseSweep(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now()
		sent, err := f.store.SendDraft(ctx, f.ann, f.draft(f.ann, `["x@out.test"]`), nil, now)
		if err != nil {
			t.Fatal(err)
		}
		due := sent.ReleaseAt
		// Its job is still queued: left alone.
		if queued, err := f.store.SweepReleases(ctx, due); err != nil || queued != 0 {
			t.Fatalf("sweep with a queued job: %d %v", queued, err)
		}
		// The job store lost the job: queued again.
		f.exec("DELETE FROM jobs WHERE kind = 'mail.send'")
		if queued, err := f.store.SweepReleases(ctx, due); err != nil || queued != 1 {
			t.Fatalf("sweep of a stranded row: %d %v", queued, err)
		}
		// release_failed: swept for a day after the first failure, then held as release_error.
		f.exec("DELETE FROM jobs WHERE kind = 'mail.send'")
		if err := f.store.HoldRelease(ctx, sent.ID, "release_failed", due); err != nil {
			t.Fatal(err)
		}
		if err := f.store.HoldRelease(ctx, sent.ID, "release_failed", due+1000); err != nil {
			t.Fatal(err)
		}
		if failedAt := f.number("SELECT release_failed_at FROM mail_outbound WHERE id = $1", sent.ID); failedAt != int64(due) {
			t.Fatalf("release_failed_at %d: want the first failure", failedAt)
		}
		if queued, err := f.store.SweepReleases(ctx, due+1000); err != nil || queued != 1 {
			t.Fatalf("sweep of release_failed: %d %v", queued, err)
		}
		f.exec("DELETE FROM jobs WHERE kind = 'mail.send'")
		later := due + timestamp.Millis(ReleaseFailedGiveUpMs)
		if queued, err := f.store.SweepReleases(ctx, later); err != nil || queued != 0 {
			t.Fatalf("sweep after a day: %d %v", queued, err)
		}
		if reason := f.text("SELECT hold_reason FROM mail_outbound WHERE id = $1", sent.ID); reason != "release_error" {
			t.Fatalf("hold reason %s", reason)
		}
		// Another reason clears release_failed_at; a cancelled row is not held.
		if err := f.store.HoldRelease(ctx, sent.ID, "build_failed", later); err != nil {
			t.Fatal(err)
		}
		if f.number("SELECT CAST(COUNT(*) AS BIGINT) FROM mail_outbound WHERE id = $1 "+
			"AND release_failed_at IS NULL AND hold_reason = 'build_failed'", sent.ID) != 1 {
			t.Fatal("build_failed did not replace release_failed")
		}
	})
}

func TestReleaseCancelsMessageOfRemovedMember(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now()
		sent, err := f.store.SendDraft(ctx, f.ann, f.draft(f.ann, `["x@out.test"]`), nil, now)
		if err != nil {
			t.Fatal(err)
		}
		f.exec("UPDATE mail_outbound SET membership_id = NULL WHERE id = $1", sent.ID)
		released, err := f.store.Release(ctx, sent.ID, nil, sent.ReleaseAt)
		if err != nil || released != nil {
			t.Fatalf("release %+v %v: want nothing released", released, err)
		}
		if row := f.text("SELECT status || ' ' || hold_reason FROM mail_outbound WHERE id = $1",
			sent.ID); row != "cancelled draft_missing" {
			t.Fatalf("row %s", row)
		}
	})
}

func TestReleaseHoldsWithoutActiveKey(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now()
		sent, err := f.store.SendDraft(ctx, f.ann, f.draft(f.ann, `["x@out.test"]`), nil, now)
		if err != nil {
			t.Fatal(err)
		}
		f.exec("UPDATE mail_dkim_keys SET status = 'retired'")
		if _, err := f.store.Release(ctx, sent.ID, nil, sent.ReleaseAt); !errors.Is(err, Unprocessable("dkim_inactive")) {
			t.Fatalf("release without a key: %v", err)
		}
		if status := f.text("SELECT status FROM mail_outbound WHERE id = $1", sent.ID); status != "held" {
			t.Fatalf("status %s: want held", status)
		}
	})
}
