package mailstore

// Store behavior of limits.go: the default tier, the windows, custom
// limits, the pause and its resume, the promotion, own routes, and who may read a policy.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

const minuteMs int64 = 60_000

// sent inserts a released message of membership (through no route: shared) with count recipients released at at,
// the first hard of them bounced hard. Returns the message and the recipient ids.
func (f *sendFixture) sent(membership id.ID, count, hard int, at int64) (id.ID, []id.ID) {
	f.t.Helper()
	outboundID := id.New()
	f.exec("INSERT INTO mail_outbound (id, workspace_id, membership_id, mailbox_id, status, release_at, created_at, "+
		"updated_at) VALUES ($1, $2, $3, $4, 'done', $5, $5, $5)", outboundID, f.workspace, membership, f.team, at)
	ids := make([]id.ID, 0, count)
	for i := 0; i < count; i++ {
		recipientID := id.New()
		status, kind := "delivered", any(nil)
		if i < hard {
			status, kind = "bounced", "hard"
		}
		f.exec("INSERT INTO mail_outbound_recipients (id, outbound_id, workspace_id, membership_id, address, kind, "+
			"status, bounce_kind, released_at, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 'to', $6, $7, "+
			"$8, $8, $8)", recipientID, outboundID, f.workspace, membership, "r"+recipientID.String()+"@out.test",
			status, kind, at)
		ids = append(ids, recipientID)
	}
	return outboundID, ids
}

func (f *sendFixture) policy(tier string) {
	f.exec("INSERT INTO mail_send_policies (workspace_id, tier, created_at, updated_at) VALUES ($1, $2, 1, 1) "+
		"ON CONFLICT (workspace_id) DO UPDATE SET tier = $2", f.workspace, tier)
}

func (f *sendFixture) allows(membership *id.ID, count int64, now int64) *int64 {
	f.t.Helper()
	tx, err := f.database.ImmediateTransaction(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	at, err := f.store.WindowAllows(context.Background(), tx, f.workspace, membership, count, timestamp.Millis(now), nil)
	if err != nil {
		f.t.Fatal(err)
	}
	if at == nil {
		return nil
	}
	value := at.Int64()
	return &value
}

func (f *sendFixture) checkPause(now int64) bool {
	f.t.Helper()
	tx, err := f.database.ImmediateTransaction(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	paused, err := f.store.CheckPause(context.Background(), tx, f.workspace, timestamp.Millis(now))
	if err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
	return paused
}

func equalAt(got *int64, want *int64) bool {
	return (got == nil) == (want == nil) && (got == nil || *got == *want)
}

func TestDefaultTierAndWindows(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now().Int64()
		if limits, err := f.store.LimitsFor(ctx, f.workspace); err != nil || limits != nil {
			t.Fatalf("self-hosted limits %+v %v: want unlimited", limits, err)
		}
		f.store.WithCloud(true)
		if limits, err := f.store.LimitsFor(ctx, f.workspace); err != nil || limits == nil || *limits != LimitsNew {
			t.Fatalf("cloud limits %+v %v: want the new tier", limits, err)
		}
		view, err := f.store.SendPolicy(ctx, f.workspace, timestamp.Millis(now))
		if err != nil || view.Tier != SendTierNew {
			t.Fatalf("cloud view %+v %v", view, err)
		}
		// 30 recipients of Ann in the hour: she waits until the oldest leaves the hour; Bob does not.
		at := now - 10*minuteMs
		f.sent(f.ann, 30, 0, at)
		if got, want := f.allows(&f.ann, 1, now), at+hourMs; !equalAt(got, &want) {
			t.Fatalf("ann allowed at %v: want %d", got, want)
		}
		if got := f.allows(&f.bob, 1, now); got != nil {
			t.Fatalf("bob allowed at %d: want now", *got)
		}
		// The workspace's day (200): a third member waits for the oldest to leave the day.
		day := now - 5*hourMs
		f.sent(f.bob, 100, 0, day)
		f.sent(f.bob, 70, 0, day)
		if got, want := f.allows(nil, 1, now), day+dayMs; !equalAt(got, &want) {
			t.Fatalf("workspace allowed at %v: want %d", got, want)
		}
		if got := f.allows(nil, 1, day+dayMs+1); got != nil {
			t.Fatalf("after the day: %d", *got)
		}
		// A due held message counts from its draft, without its duplicates.
		f.exec("DELETE FROM mail_outbound_recipients")
		draftID := f.draft(f.ann, `["a@x.test","A@X.test","b@x.test"]`)
		f.exec("INSERT INTO mail_outbound (id, workspace_id, membership_id, mailbox_id, draft_id, status, release_at, "+
			"created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 'held', $6, $6, $6)", id.New(), f.workspace, f.ann,
			f.team, draftID, now-minuteMs)
		// 27 released + 2 distinct held + 1 fits in 30 (3 if the duplicate counted would not).
		f.sent(f.ann, 27, 0, now-2*minuteMs)
		if got := f.allows(&f.ann, 1, now); got != nil {
			t.Fatalf("27 + 2 held + 1: allowed at %d, want now", *got)
		}
		// One more released: the held draft's recipients take the last room.
		f.sent(f.ann, 1, 0, now-2*minuteMs)
		if got := f.allows(&f.ann, 1, now); got == nil {
			t.Fatal("28 + 2 held + 1 is over 30: want a later time")
		}
	})
}

func TestNextOK(t *testing.T) {
	list := []windowEntry{{100, 1}, {200, 2}, {300, 1}}
	if got := nextOK(list, 2000, 1000, 4, 1); got != nil {
		t.Fatalf("4 of 4 with nothing inside the window: %d", *got)
	}
	if got := nextOK(list, 500, 1000, 4, 1); got == nil || *got != 1100 {
		t.Fatalf("over by one: %v, want the first entry out", got)
	}
	if got := nextOK(list, 500, 1000, 4, 2); got == nil || *got != 1200 {
		t.Fatalf("over by two: %v, want the second entry out", got)
	}
	if got := nextOK(list, 500, 1000, 1, 10); got == nil || *got != 1300 {
		t.Fatalf("bigger than the limit: %v, want an empty window", got)
	}
}

func TestCustomLimitsAndTiers(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now()
		root := testdb.User(t, database, "root@example.com")
		if _, err := f.store.SetSendPolicy(ctx, f.workspace, root, SendTierCustom, nil, "r", now); !errors.Is(err,
			Invalid("custom_limits")) {
			t.Fatalf("custom without limits: %v", err)
		}
		zero := Limits{PerUserHour: 0, PerUserDay: 5, PerWsHour: 10, PerWsDay: 50, MaxRecipients: 3}
		if _, err := f.store.SetSendPolicy(ctx, f.workspace, root, SendTierCustom, &zero, "r", now); !errors.Is(err,
			Invalid("custom_limits")) {
			t.Fatalf("custom with a zero: %v", err)
		}
		custom := Limits{PerUserHour: 2, PerUserDay: 5, PerWsHour: 10, PerWsDay: 50, MaxRecipients: 3}
		view, err := f.store.SetSendPolicy(ctx, f.workspace, root, SendTierCustom, &custom, "r", now)
		if err != nil || view.Tier != SendTierCustom || view.Limits == nil || *view.Limits != custom {
			t.Fatalf("custom view %+v %v", view, err)
		}
		if stored := f.text("SELECT custom_limits FROM mail_send_policies WHERE workspace_id = $1", f.workspace); stored !=
			`{"per_user_hour":2,"per_user_day":5,"per_ws_hour":10,"per_ws_day":50,"max_recipients":3}` {
			t.Fatalf("stored %s", stored)
		}
		if metadata := f.text("SELECT metadata_json FROM audit_events WHERE action = " +
			"'instance.mail_send_policy_updated'"); metadata != `{"custom_limits":{"max_recipients":3,"per_user_day":5,`+
			`"per_user_hour":2,"per_ws_day":50,"per_ws_hour":10},"tier":"custom"}` {
			t.Fatalf("audit %s", metadata)
		}
		// Malformed custom numbers fail closed to the new tier.
		f.exec("UPDATE mail_send_policies SET custom_limits = '{\"per_user_hour\":1}' WHERE workspace_id = $1", f.workspace)
		if limits, err := f.store.LimitsFor(ctx, f.workspace); err != nil || *limits != LimitsNew {
			t.Fatalf("malformed custom %+v %v", limits, err)
		}
		// Unlimited drops the numbers.
		if view, err := f.store.SetSendPolicy(ctx, f.workspace, root, SendTierUnlimited, &custom, "r", now); err != nil ||
			view.Limits != nil {
			t.Fatalf("unlimited %+v %v", view, err)
		}
		if _, err := f.store.SetSendPolicy(ctx, id.New(), root, SendTierNew, nil, "r", now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown workspace: %v", err)
		}
		// The tier defaults.
		tiers, err := f.store.SendTiers(ctx)
		if err != nil || tiers.New != LimitsNew || tiers.Standard != LimitsStandard {
			t.Fatalf("defaults %+v %v", tiers, err)
		}
		bad := TierLimits{New: LimitsNew, Standard: Limits{PerUserHour: 10_000_001, PerUserDay: 1, PerWsHour: 1,
			PerWsDay: 1, MaxRecipients: 1}}
		if _, err := f.store.SetSendTiers(ctx, root, bad, "r"); !errors.Is(err, Invalid("tiers")) {
			t.Fatalf("over the maximum: %v", err)
		}
		changed := TierLimits{New: Limits{PerUserHour: 1, PerUserDay: 2, PerWsHour: 3, PerWsDay: 4, MaxRecipients: 5},
			Standard: LimitsStandard}
		if _, err := f.store.SetSendTiers(ctx, root, changed, "r"); err != nil {
			t.Fatal(err)
		}
		f.policy("new")
		if limits, err := f.store.LimitsFor(ctx, f.workspace); err != nil || *limits != changed.New {
			t.Fatalf("new tier after the change %+v %v", limits, err)
		}
		if n := f.number("SELECT CAST(COUNT(*) AS BIGINT) FROM audit_events WHERE workspace_id IS NULL AND " +
			"action = 'instance.mail_send_tiers_updated'"); n != 1 {
			t.Fatalf("%d tier audits", n)
		}
	})
}

func TestPauseAndResume(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now().Int64()
		f.policy("standard")
		// 5 of 100 is exactly 5 %: not over; a sixth is.
		_, ids := f.sent(f.ann, 100, 5, now-hourMs)
		if f.checkPause(now) {
			t.Fatal("5 % paused")
		}
		f.exec("UPDATE mail_outbound_recipients SET status = 'bounced', bounce_kind = 'hard' WHERE id = $1", ids[99])
		if !f.checkPause(now) {
			t.Fatal("6 % did not pause")
		}
		reason := f.text("SELECT pause_reason FROM mail_send_policies WHERE workspace_id = $1", f.workspace)
		if reason != "Hard bounces: 6 of 100 recipients in 7 days (6.0 %, the limit is 5 %)." {
			t.Fatalf("reason %q", reason)
		}
		if f.checkPause(now) {
			t.Fatal("a paused workspace paused again")
		}
		paused, err := f.store.SendPolicy(ctx, f.workspace, timestamp.Millis(now))
		if err != nil || paused.PausedAt == nil || paused.PauseReason == nil || paused.Recipients7d != 100 ||
			paused.HardBounceRate7d != 6 {
			t.Fatalf("paused view %+v %v", paused, err)
		}
		// The resume: only recipients released after it count.
		root := testdb.User(t, database, "root@example.com")
		resumed, err := f.store.ResumeSending(ctx, f.workspace, root, "r", timestamp.Millis(now))
		if err != nil || resumed.PausedAt != nil || resumed.PauseReason != nil {
			t.Fatalf("resumed %+v %v", resumed, err)
		}
		f.sent(f.ann, 1, 1, now+1000)
		if f.checkPause(now + 2000) {
			t.Fatal("bounces before the resume paused again")
		}
		if view, _ := f.store.SendPolicy(ctx, f.workspace, timestamp.Millis(now+2000)); view.Recipients7d != 1 {
			t.Fatalf("recipients after the resume %d", view.Recipients7d)
		}
		f.sent(f.ann, 100, 6, now+1500)
		if !f.checkPause(now + 2000) {
			t.Fatal("new bounces did not pause")
		}
		if first := f.number("SELECT first_paused_at FROM mail_send_policies WHERE workspace_id = $1",
			f.workspace); first != now {
			t.Fatalf("first_paused_at %d: want the first pause", first)
		}
		if _, err := f.store.ResumeSending(ctx, id.New(), root, "r", timestamp.Millis(now)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("resume without a policy: %v", err)
		}
	})
}

func TestComplaintsPauseAndSmallOrOldCountsDoNot(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, now := newSendFixture(t, database), timestamp.Now().Int64()
		// Under 100 recipients nothing pauses; recipients older than 7 days do not count.
		_, ids := f.sent(f.ann, 99, 50, now-hourMs)
		f.sent(f.ann, 100, 0, now-8*dayMs)
		if f.checkPause(now) {
			t.Fatal("99 recipients paused")
		}
		if n := f.number("SELECT CAST(COUNT(*) AS BIGINT) FROM mail_send_policies"); n != 0 {
			t.Fatal("a check without a pause made a policy row")
		}
		f.exec("UPDATE mail_outbound_recipients SET status = 'delivered', bounce_kind = NULL")
		_, more := f.sent(f.ann, 101, 0, now-hourMs)
		ids = append(ids, more...)
		// 200 recipients: no complaint does not pause, one (0.5 %) is over 0.3 %.
		if f.checkPause(now) {
			t.Fatal("no complaint paused")
		}
		f.exec("UPDATE mail_outbound_recipients SET complained_at = $1 WHERE id = $2", now-minuteMs, ids[0])
		if !f.checkPause(now) {
			t.Fatal("1 complaint of 200 did not pause")
		}
		reason := f.text("SELECT pause_reason FROM mail_send_policies WHERE workspace_id = $1", f.workspace)
		if reason != "Complaints: 1 of 200 recipients in 7 days (0.50 %, the limit is 0.3 %)." {
			t.Fatalf("reason %q", reason)
		}
		if tier := f.text("SELECT tier FROM mail_send_policies WHERE workspace_id = $1", f.workspace); tier != "unlimited" {
			t.Fatalf("tier %s: want the default tier on the new row", tier)
		}
	})
}

func TestPromotionAfterFourteenCleanDays(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now().Int64()
		f.policy("new")
		f.exec("UPDATE mail_send_policies SET first_release_at = $1 WHERE workspace_id = $2", now-13*dayMs, f.workspace)
		if n, err := f.store.RunSendPolicy(ctx, timestamp.Millis(now)); err != nil || n != 0 {
			t.Fatalf("13 days: %d %v", n, err)
		}
		f.exec("UPDATE mail_send_policies SET first_release_at = $1, first_paused_at = 1 WHERE workspace_id = $2",
			now-15*dayMs, f.workspace)
		if n, err := f.store.RunSendPolicy(ctx, timestamp.Millis(now)); err != nil || n != 0 {
			t.Fatalf("once paused: %d %v", n, err)
		}
		f.exec("UPDATE mail_send_policies SET first_paused_at = NULL WHERE workspace_id = $1", f.workspace)
		f.sent(f.ann, 100, 2, now-hourMs) // 2 % is not under 2 %
		if n, err := f.store.RunSendPolicy(ctx, timestamp.Millis(now)); err != nil || n != 0 {
			t.Fatalf("2 %% hard bounces: %d %v", n, err)
		}
		f.exec("UPDATE mail_outbound_recipients SET bounce_kind = NULL, status = 'delivered'")
		if n, err := f.store.RunSendPolicy(ctx, timestamp.Millis(now)); err != nil || n != 1 {
			t.Fatalf("clean: %d %v", n, err)
		}
		if tier := f.text("SELECT tier FROM mail_send_policies WHERE workspace_id = $1", f.workspace); tier != "standard" {
			t.Fatalf("tier %s", tier)
		}
	})
}

func TestOwnRoutesAreNotLimitedOrCounted(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now().Int64()
		own, direct := id.New(), id.New()
		f.exec("INSERT INTO mail_send_routes (id, workspace_id, kind, name, secrets, settings, created_at, updated_at) "+
			"VALUES ($1, $2, 'smtp', 'Own', $3, '{}', 1, 1)", own, f.workspace, []byte{0})
		f.exec("INSERT INTO mail_send_routes (id, workspace_id, kind, name, secrets, settings, created_at, updated_at) "+
			"VALUES ($1, $2, 'direct', 'Direct', $3, '{}', 1, 1)", direct, f.workspace, []byte{0})
		for _, c := range []struct {
			route *id.ID
			want  bool
		}{{nil, true}, {&own, false}, {&direct, true}, {id.Ptr(id.New()), true}} {
			if got, err := routeLimited(ctx, database.Pool(), c.route); err != nil || got != c.want {
				t.Fatalf("route %v limited %v %v: want %v", c.route, got, err, c.want)
			}
		}
		f.policy("standard")
		outboundID, _ := f.sent(f.ann, 100, 50, now-hourMs)
		f.exec("UPDATE mail_outbound SET route_id = $1 WHERE id = $2", own, outboundID)
		if f.checkPause(now) {
			t.Fatal("bounces through an own route paused")
		}
		view, err := f.store.SendPolicy(ctx, f.workspace, timestamp.Millis(now))
		if err != nil || view.UseHour != 0 || view.SharedDomains != 1 {
			t.Fatalf("view %+v %v: want no use and the instance-routed domain", view, err)
		}
		f.exec("UPDATE mail_domains SET send_route_id = $1 WHERE id = $2", own, f.domain)
		if view, _ := f.store.SendPolicy(ctx, f.workspace, timestamp.Millis(now)); view.SharedDomains != 0 {
			t.Fatalf("shared domains %d with an own route", view.SharedDomains)
		}
	})
}

func TestWorkspaceSendPolicyNeedsAManager(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx, now := newSendFixture(t, database), context.Background(), timestamp.Now()
		annUser := id.MustParse(f.text("SELECT user_id FROM memberships WHERE id = $1", f.ann))
		if _, err := f.store.WorkspaceSendPolicy(ctx, f.workspace, annUser, now); !errors.Is(err,
			Forbidden("mail_forbidden")) {
			t.Fatalf("member: %v", err)
		}
		outsider := testdb.User(t, database, "outsider@example.com")
		if _, err := f.store.WorkspaceSendPolicy(ctx, f.workspace, outsider, now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("outsider: %v", err)
		}
		owner := id.MustParse(f.text("SELECT user_id FROM memberships WHERE workspace_id = $1 AND role = 'owner'",
			f.workspace))
		view, err := f.store.WorkspaceSendPolicy(ctx, f.workspace, owner, now)
		if err != nil || view.WorkspaceName != "Orbit" || view.Tier != SendTierUnlimited {
			t.Fatalf("owner %+v %v", view, err)
		}
		list, err := f.store.ListSendPolicies(ctx, now)
		if err != nil || len(list) != 1 || !strings.EqualFold(list[0].WorkspaceName, "orbit") {
			t.Fatalf("list %+v %v", list, err)
		}
	})
}
