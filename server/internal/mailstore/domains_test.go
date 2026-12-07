package mailstore

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// s1Fixture is two workspaces with mail on: first (owner, admin, member, guest) and second (other, an owner who is
// an outsider of first).
type s1Fixture struct {
	t                                   *testing.T
	ctx                                 context.Context
	database                            *db.Database
	store                               *Store
	first, second                       id.ID
	owner, admin, member, guest, other  id.ID // users
	ownerMs, adminMs, memberMs, guestMs id.ID // memberships in first
}

func newS1Fixture(t *testing.T, database *db.Database) *s1Fixture {
	t.Helper()
	f := &s1Fixture{t: t, ctx: context.Background(), database: database, store: NewStore(database, nil, [32]byte{7})}
	f.owner = testdb.User(t, database, "owner@example.com")
	f.admin = testdb.User(t, database, "admin@example.com")
	f.member = testdb.User(t, database, "member@example.com")
	f.guest = testdb.User(t, database, "guest@example.com")
	f.other = testdb.User(t, database, "other@example.com")
	f.first = testdb.Workspace(t, database, f.owner, "First")
	f.second = testdb.Workspace(t, database, f.other, "Second")
	testdb.Member(t, database, f.first, f.admin, "admin")
	testdb.Member(t, database, f.first, f.member, "member")
	testdb.Member(t, database, f.first, f.guest, "guest")
	f.ownerMs, f.adminMs = f.membership(f.first, f.owner), f.membership(f.first, f.admin)
	f.memberMs, f.guestMs = f.membership(f.first, f.member), f.membership(f.first, f.guest)
	f.exec("UPDATE instance_settings SET mail_enabled = 1 WHERE id = 1")
	return f
}

func (f *s1Fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.database.Pool().ExecContext(f.ctx, query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *s1Fixture) scalar(dst any, query string, args ...any) {
	f.t.Helper()
	if err := f.database.Pool().QueryRowContext(f.ctx, query, args...).Scan(dst); err != nil {
		f.t.Fatal(err)
	}
}

func (f *s1Fixture) membership(workspace, user id.ID) id.ID {
	f.t.Helper()
	var membership id.ID
	f.scalar(&membership, "SELECT id FROM memberships WHERE workspace_id = $1 AND user_id = $2", workspace, user)
	return membership
}

func (f *s1Fixture) domain(workspace id.ID, name string) *Domain {
	f.t.Helper()
	owner := f.owner
	if workspace == f.second {
		owner = f.other
	}
	domain, err := f.store.CreateDomain(f.ctx, workspace, owner, name, "test")
	if err != nil {
		f.t.Fatalf("create %s: %v", name, err)
	}
	return domain
}

// verified makes a domain verified with a good MX, an active key and a send route.
func (f *s1Fixture) verified(domain *Domain) {
	f.t.Helper()
	now := timestamp.Now()
	report := UnknownDnsReport()
	report.Verify, report.Mx = RecordOk, RecordOk
	if _, err := f.store.RecordDnsReport(f.ctx, domain.ID, report, now); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.store.ActivateDkim(f.ctx, domain.ID, domain.Dkim.Selector, now); err != nil {
		f.t.Fatal(err)
	}
}

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error %v, want %v", err, want)
	}
}

func TestS1CreateDomainNormalizesAndSealsTheFirstKey(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		domain := f.domain(f.first, "  Bücher.Example.COM. ")
		if domain.Name != "xn--bcher-kva.example.com" || domain.Status != DomainStatusPending {
			t.Fatalf("domain %q %q", domain.Name, domain.Status)
		}
		if len(domain.VerifyToken) != 52 || strings.Trim(domain.VerifyToken, "abcdefghijklmnopqrstuvwxyz234567") != "" {
			t.Fatalf("token %q", domain.VerifyToken)
		}
		if domain.Dkim == nil || domain.Dkim.Status != "pending" || !strings.HasPrefix(domain.Dkim.Selector, "o20") {
			t.Fatalf("dkim %+v", domain.Dkim)
		}
		var sealed []byte
		f.scalar(&sealed, "SELECT private_sealed FROM mail_dkim_keys WHERE domain_id = $1", domain.ID)
		key := [32]byte{7}
		if _, err := secretbox.Open(&key, []byte(dkimAAD(domain.ID, domain.Dkim.Selector)), sealed); err != nil {
			t.Fatalf("the key does not open with its AAD: %v", err)
		}
		if _, err := secretbox.Open(&key, []byte(dkimAAD(id.New(), domain.Dkim.Selector)), sealed); err == nil {
			t.Fatal("the key opens with another domain's AAD")
		}
		// Not active yet: nothing signs.
		if signing, err := f.store.ActiveSigningKey(f.ctx, domain.ID); err != nil || signing != nil {
			t.Fatalf("signing key %v %v", signing, err)
		}
		f.verified(domain)
		signing, err := f.store.ActiveSigningKey(f.ctx, domain.ID)
		if err != nil || signing == nil || signing.Domain != domain.Name || len(signing.Pkcs8Der) == 0 {
			t.Fatalf("signing key %v %v", signing, err)
		}
		for _, bad := range []string{"localhost", "", "a..b", "exa mple.com"} {
			_, err := f.store.CreateDomain(f.ctx, f.first, f.owner, bad, "test")
			wantErr(t, err, Invalid("name"))
		}
		var audits int64
		f.scalar(&audits, "SELECT COUNT(*) FROM audit_events WHERE action = 'mail.domain_created'")
		if audits != 1 {
			t.Fatalf("%d audit rows", audits)
		}
	})
}

func TestS1ClaimsConflictWithParentsAndSubdomainsOfOtherWorkspaces(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		f.domain(f.first, "example.com")
		for _, name := range []string{"example.com", "EXAMPLE.com", "mail.example.com", "a.b.example.com"} {
			_, err := f.store.CreateDomain(f.ctx, f.second, f.other, name, "test")
			wantErr(t, err, Conflict("domain_claimed"))
		}
		_, err := f.store.CreateDomain(f.ctx, f.first, f.owner, "example.com", "test")
		wantErr(t, err, Conflict("domain_exists"))
		f.domain(f.first, "mail.example.com")
		f.domain(f.second, "notexample.com")
		f.domain(f.second, "deep.other.test")
		_, err = f.store.CreateDomain(f.ctx, f.first, f.owner, "other.test", "test")
		wantErr(t, err, Conflict("domain_claimed"))
		domains, err := f.store.ListDomains(f.ctx, f.first, f.owner)
		if err != nil || len(domains) != 2 || domains[0].Name != "example.com" || domains[1].Name != "mail.example.com" {
			t.Fatalf("list %v %v", domains, err)
		}
	})
}

func TestS1OnlyOwnersAndAdminsManageDomains(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		domain := f.domain(f.first, "example.com")
		if _, err := f.store.GetDomain(f.ctx, f.first, f.admin, domain.ID); err != nil {
			t.Fatal(err)
		}
		_, err := f.store.ListDomains(f.ctx, f.first, f.member)
		wantErr(t, err, Forbidden("mail_forbidden"))
		// A guest is not a member here.
		_, err = f.store.CreateDomain(f.ctx, f.first, f.guest, "guest.test", "test")
		wantErr(t, err, ErrNotFound)
		_, err = f.store.GetDomain(f.ctx, f.first, f.other, domain.ID)
		wantErr(t, err, ErrNotFound)
		// Another workspace's domain is not found, even for its own owner through the first workspace.
		_, err = f.store.GetDomain(f.ctx, f.second, f.other, domain.ID)
		wantErr(t, err, ErrNotFound)
		f.exec("UPDATE instance_settings SET mail_enabled = 0 WHERE id = 1")
		_, err = f.store.CreateDomain(f.ctx, f.first, f.owner, "off.test", "test")
		wantErr(t, err, Forbidden("mail_disabled"))
	})
}

func TestS1DnsReportStateMachine(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		domain := f.domain(f.first, "example.com")
		report := func(verify, mx RecordStatus) DnsReport {
			r := UnknownDnsReport()
			r.Verify, r.Mx = verify, mx
			return r
		}
		get := func() *Domain {
			found, err := f.store.GetDomain(f.ctx, f.first, f.owner, domain.ID)
			if err != nil {
				t.Fatal(err)
			}
			return found
		}
		record := func(r DnsReport, at int64) DomainStatus {
			status, err := f.store.RecordDnsReport(f.ctx, domain.ID, r, timestamp.Millis(at))
			if err != nil || status == nil {
				t.Fatalf("record %v %v", status, err)
			}
			return *status
		}
		// A timeout changes neither the status nor checked_at.
		if record(report(RecordUnknown, RecordUnknown), 1000) != DomainStatusPending || get().CheckedAt != nil {
			t.Fatal("a timeout changed the domain")
		}
		if record(report(RecordMissing, RecordOk), 2000) != DomainStatusPending {
			t.Fatal("missing record verified")
		}
		if record(report(RecordOk, RecordOk), 3000) != DomainStatusVerified {
			t.Fatal("not verified")
		}
		found := get()
		if *found.VerifiedAt != 3000 || *found.LastVerifiedAt != 3000 || *found.CheckedAt != 3000 {
			t.Fatalf("dates %v %v %v", *found.VerifiedAt, *found.LastVerifiedAt, *found.CheckedAt)
		}
		// A timed-out MX keeps the last result.
		record(report(RecordOk, RecordUnknown), 4000)
		if get().Report.Mx != RecordOk {
			t.Fatal("an unknown MX replaced the last result")
		}
		if record(report(RecordWrong("x"), RecordOk), 5000) != DomainStatusSuspended {
			t.Fatal("not suspended")
		}
		found = get()
		if *found.SuspendedAt != 5000 || int64(*found.GraceEndsAt()) != 5000+SuspendedGraceMs || *found.VerifiedAt != 3000 {
			t.Fatal("suspension dates")
		}
		// Disabled keeps its status; enabling restores the one the dates say.
		if _, err := f.store.SetDomainEnabled(f.ctx, f.first, f.owner, domain.ID, false, "test"); err != nil {
			t.Fatal(err)
		}
		if record(report(RecordOk, RecordOk), 6000) != DomainStatusDisabled {
			t.Fatal("a check enabled a disabled domain")
		}
		enabled, err := f.store.SetDomainEnabled(f.ctx, f.first, f.owner, domain.ID, true, "test")
		if err != nil || enabled.Status != DomainStatusSuspended {
			t.Fatalf("enabled %v %v", enabled, err)
		}
		if record(report(RecordOk, RecordOk), 7000) != DomainStatusVerified || get().SuspendedAt != nil {
			t.Fatal("not verified again")
		}
		var firsts int64
		f.scalar(&firsts, "SELECT COUNT(*) FROM audit_events WHERE action = 'mail.domain_updated' "+
			"AND actor_id IS NULL")
		if firsts != 3 {
			t.Fatalf("%d status audits", firsts)
		}
		gone, err := f.store.RecordDnsReport(f.ctx, id.New(), report(RecordOk, RecordOk), 8000)
		if err != nil || gone != nil {
			t.Fatalf("a removed domain: %v %v", gone, err)
		}
	})
}

func TestS1ScheduleChecksPendingOftenAndOthersDaily(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		const minute, hour = int64(60_000), int64(3_600_000)
		now := timestamp.Now().Int64()
		pending, old := f.domain(f.first, "pending.test"), f.domain(f.first, "old.test")
		disabled := f.domain(f.first, "disabled.test")
		f.exec("UPDATE mail_domains SET created_at = $1 WHERE id = $2", now-PendingWindowMs-hour, old.ID)
		if _, err := f.store.SetDomainEnabled(f.ctx, f.first, f.owner, disabled.ID, false, "test"); err != nil {
			t.Fatal(err)
		}
		due := func(at int64) []id.ID {
			ids, err := f.store.DomainsDue(f.ctx, timestamp.Millis(at))
			if err != nil {
				t.Fatal(err)
			}
			return ids
		}
		if len(due(now)) != 2 {
			t.Fatalf("due %v", due(now))
		}
		for _, domain := range []*Domain{pending, old} {
			if _, err := f.store.RecordDnsReport(f.ctx, domain.ID, UnknownDnsReport(), timestamp.Millis(now)); err != nil {
				t.Fatal(err)
			}
			missing := UnknownDnsReport()
			missing.Verify = RecordMissing
			if _, err := f.store.RecordDnsReport(f.ctx, domain.ID, missing, timestamp.Millis(now)); err != nil {
				t.Fatal(err)
			}
		}
		if got := due(now + 5*minute); len(got) != 0 {
			t.Fatalf("due after 5 minutes %v", got)
		}
		if got := due(now + PendingCheckMs); len(got) != 1 || got[0] != pending.ID {
			t.Fatalf("due after 10 minutes %v", got)
		}
		if got := due(now + 24*hour); len(got) != 2 {
			t.Fatalf("due after a day %v", got)
		}
	})
}

func TestS1CheckNowQueuesOneJobAtATime(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		domain := f.domain(f.first, "example.com")
		for want, call := range []bool{true, false, false} {
			queued, err := f.store.RequestDnsCheck(f.ctx, f.first, f.owner, domain.ID)
			if err != nil || queued != (want == 0) {
				t.Fatalf("call %d: %v %v (%v)", want, queued, err, call)
			}
		}
		var jobs int64
		f.scalar(&jobs, "SELECT COUNT(*) FROM jobs WHERE kind = 'mail.dns_check' AND workspace_id = $1", f.first)
		if jobs != 1 {
			t.Fatalf("%d jobs", jobs)
		}
		_, err := f.store.RequestDnsCheck(f.ctx, f.first, f.member, domain.ID)
		wantErr(t, err, Forbidden("mail_forbidden"))
	})
}

func TestS1CatchAllDeleteAndMove(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		domain := f.domain(f.first, "example.com")
		mailbox, err := f.store.CreateMailbox(f.ctx, f.first, f.owner, NewMailbox{Kind: MailboxKindShared,
			Name: "Team", DomainID: domain.ID, LocalPart: "team"}, "test")
		if err != nil {
			t.Fatal(err)
		}
		set, err := f.store.SetCatchAll(f.ctx, f.first, f.owner, domain.ID, &mailbox.ID, "test")
		if err != nil || *set.CatchAllMailboxID != mailbox.ID || set.AddressCount != 1 {
			t.Fatalf("catch-all %v %v", set, err)
		}
		other := id.New()
		_, err = f.store.SetCatchAll(f.ctx, f.first, f.owner, domain.ID, &other, "test")
		wantErr(t, err, Invalid("mailbox_id"))
		wantErr(t, f.store.DeleteDomain(f.ctx, f.first, f.owner, domain.ID, "test"), Conflict("domain_has_mailboxes"))
		_, err = f.store.MoveDomain(f.ctx, "EXAMPLE.com", f.second, f.owner, "test")
		wantErr(t, err, Conflict("domain_has_mailboxes"))
		_, err = f.store.MoveDomain(f.ctx, "nope.test", f.second, f.owner, "test")
		wantErr(t, err, ErrNotFound)
		_, err = f.store.MoveDomain(f.ctx, "example.com", id.New(), f.owner, "test")
		wantErr(t, err, Invalid("workspace_id"))
		if err := f.store.DeleteMailbox(f.ctx, f.first, f.owner, mailbox.ID, "test"); err != nil {
			t.Fatal(err)
		}
		moved, err := f.store.MoveDomain(f.ctx, "example.com", f.second, f.owner, "test")
		if err != nil || moved.WorkspaceID != f.second || moved.CatchAllMailboxID != nil {
			t.Fatalf("moved %v %v", moved, err)
		}
		var audits int64
		f.scalar(&audits, "SELECT COUNT(*) FROM audit_events WHERE action = 'mail.domain_updated' "+
			"AND metadata_json LIKE '%to_workspace_id%'")
		if audits != 2 {
			t.Fatalf("%d move audits", audits)
		}
		wantErr(t, f.store.DeleteDomain(f.ctx, f.second, f.other, moved.ID, "test"), nil)
		_, err = f.store.GetDomain(f.ctx, f.second, f.other, moved.ID)
		wantErr(t, err, ErrNotFound)
	})
}

func TestS1DkimRotationAndReadiness(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		domain := f.domain(f.first, "example.com")
		readiness := func(mailbox *id.ID) NotReadyReason {
			ready, err := f.store.SendReadiness(f.ctx, domain.ID, mailbox)
			if err != nil {
				t.Fatal(err)
			}
			return ready.Reason
		}
		if readiness(nil) != NotReadyDomainUnverified {
			t.Fatal("pending is ready")
		}
		report := UnknownDnsReport()
		report.Verify = RecordOk
		if _, err := f.store.RecordDnsReport(f.ctx, domain.ID, report, timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if readiness(nil) != NotReadyInboundNotLive {
			t.Fatal("no MX is ready")
		}
		report.Mx = RecordOk
		if _, err := f.store.RecordDnsReport(f.ctx, domain.ID, report, timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if readiness(nil) != NotReadyDkimInactive {
			t.Fatal("no key is ready")
		}
		// The first key waits for its record, so a rotation is refused.
		_, err := f.store.RotateDkim(f.ctx, f.first, f.owner, domain.ID, "test", timestamp.Now())
		wantErr(t, err, Conflict("rotation_pending"))
		if ok, err := f.store.ActivateDkim(f.ctx, domain.ID, domain.Dkim.Selector, timestamp.Now()); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if readiness(nil) != NotReadyNoRoute {
			t.Fatal("no route is ready")
		}
		route := id.New()
		f.exec("INSERT INTO mail_send_routes (id, workspace_id, name, kind, secrets, settings, created_at, updated_at) "+
			"VALUES ($1, NULL, 'Relay', 'smtp', $2, '{\"spf\":\"include:relay.test\"}', 1, 1)", route, []byte{0})
		f.exec("UPDATE instance_settings SET mail_send_route_id = $1 WHERE id = 1", route)
		if readiness(nil) != "" {
			t.Fatal("not ready")
		}
		found, _ := f.store.GetDomain(f.ctx, f.first, f.owner, domain.ID)
		if found.SendRoute == nil || found.SendRoute.Kind != SendRouteKindSmtp || *found.SendRoute.Spf != "include:relay.test" ||
			found.OwnSendRouteID != nil {
			t.Fatalf("send route %+v", found.SendRoute)
		}
		mailbox, err := f.store.CreateMailbox(f.ctx, f.first, f.owner, NewMailbox{Kind: MailboxKindShared,
			Name: "Team", DomainID: domain.ID, LocalPart: "team"}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.SetMailboxStatus(f.ctx, f.first, f.owner, mailbox.ID, MailboxStatusSuspended,
			"test"); err != nil {
			t.Fatal(err)
		}
		if readiness(&mailbox.ID) != NotReadyMailboxSuspended {
			t.Fatal("a suspended mailbox is ready")
		}
		missing := id.New()
		_, err = f.store.SendReadiness(f.ctx, domain.ID, &missing)
		wantErr(t, err, ErrNotFound)

		// Rotation: a new pending key with the next selector; one at a time; activation retires the old key.
		now := timestamp.Now()
		rotated, err := f.store.RotateDkim(f.ctx, f.first, f.owner, domain.ID, "test", now)
		if err != nil || rotated.Status != "pending" || rotated.Selector == domain.Dkim.Selector {
			t.Fatalf("rotated %v %v", rotated, err)
		}
		found, _ = f.store.GetDomain(f.ctx, f.first, f.owner, domain.ID)
		if !found.DkimRotating || found.Dkim.Selector != rotated.Selector {
			t.Fatalf("rotating %v %v", found.DkimRotating, found.Dkim)
		}
		_, err = f.store.RotateDkim(f.ctx, f.first, f.owner, domain.ID, "test", now)
		wantErr(t, err, Conflict("rotation_pending"))
		if ok, err := f.store.ActivateDkim(f.ctx, domain.ID, rotated.Selector, now); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if retired, err := f.store.RetireDkimKeys(f.ctx, domain.ID, now); err != nil || retired != 0 {
			t.Fatal(retired, err)
		}
		if retired, err := f.store.RetireDkimKeys(f.ctx, domain.ID, now+timestamp.Millis(RetiringKeyMs)+1); err != nil || retired != 1 {
			t.Fatal(retired, err)
		}
		var sealedLen int64
		f.scalar(&sealedLen, "SELECT COUNT(*) FROM mail_dkim_keys WHERE domain_id = $1 AND status = 'retired'",
			domain.ID)
		if sealedLen != 1 {
			t.Fatal("no retired key")
		}
		signing, err := f.store.ActiveSigningKey(f.ctx, domain.ID)
		if err != nil || signing.Selector != rotated.Selector {
			t.Fatalf("signing %v %v", signing, err)
		}
		// Another workspace's domain.
		_, err = f.store.RotateDkim(f.ctx, f.second, f.other, domain.ID, "test", now)
		wantErr(t, err, ErrNotFound)
	})
}

func TestS1PureHelpers(t *testing.T) {
	if got := parents("a.b.example.com"); strings.Join(got, ",") != "b.example.com,example.com,com" {
		t.Fatal(got)
	}
	if len(parents("localhost")) != 0 {
		t.Fatal("localhost has parents")
	}
	for at, year := range map[int64]int32{0: 1970, 1_792_713_600_000: 2026, 1_709_208_000_000: 2024,
		1_767_225_599_000: 2025} {
		if utcYear(timestamp.Millis(at)) != year {
			t.Fatal(at, utcYear(timestamp.Millis(at)))
		}
	}
	if newToken() == newToken() {
		t.Fatal("tokens repeat")
	}
	if !strings.Contains(string(mustJSON(t, SendReadiness{Reason: NotReadyNoRoute})), `"reason":"no_route"`) ||
		string(mustJSON(t, SendReady)) != `{"status":"ready"}` {
		t.Fatal("readiness JSON")
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
