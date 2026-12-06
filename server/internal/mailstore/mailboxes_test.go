package mailstore

import (
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

const s1Day = int64(24 * 60 * 60 * 1000)

// verifiedDomain is a domain with the given status, with its DNS checks set.
func (f *s1Fixture) verifiedDomain(workspace id.ID, name string) id.ID {
	domain := f.domain(workspace, name)
	f.exec("UPDATE mail_domains SET status = 'verified', suspended_at = NULL WHERE id = $1", domain.ID)
	return domain.ID
}

func (f *s1Fixture) shared(workspace, domain id.ID, local string, members ...id.ID) *Mailbox {
	f.t.Helper()
	actor := f.owner
	if workspace == f.second {
		actor = f.other
	}
	mailbox, err := f.store.CreateMailbox(f.ctx, workspace, actor, NewMailbox{Kind: MailboxKindShared,
		Name: "Box " + local, DomainID: domain, LocalPart: local, MemberIDs: members}, "test")
	if err != nil {
		f.t.Fatalf("shared %s: %v", local, err)
	}
	return mailbox
}

func (f *s1Fixture) personal(domain id.ID, local string, membership id.ID) *Mailbox {
	f.t.Helper()
	mailbox, err := f.store.CreateMailbox(f.ctx, f.first, f.owner, NewMailbox{Kind: MailboxKindPersonal,
		Name: "Box " + local, DomainID: domain, LocalPart: local, OwnerMembershipID: &membership}, "test")
	if err != nil {
		f.t.Fatalf("personal %s: %v", local, err)
	}
	return mailbox
}

func (f *s1Fixture) lookup(rcpt string, at int64) RecipientLookup {
	f.t.Helper()
	found, err := LookupRecipient(f.ctx, f.database.Pool(), rcpt, timestamp.Millis(at))
	if err != nil {
		f.t.Fatal(err)
	}
	return found
}

func (f *s1Fixture) count(query string, args ...any) int64 {
	f.t.Helper()
	var n int64
	f.scalar(&n, query, args...)
	return n
}

func wantInvalid(t *testing.T, err error) {
	t.Helper()
	var mailErr *Error
	if !errors.As(err, &mailErr) || mailErr.Kind != KindInvalid {
		t.Fatalf("error %v, want invalid input", err)
	}
}

func TestS1AddressesAreUniquePerDomainAndPrimaryStays(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		domain, other := f.verifiedDomain(f.first, "example.com"), f.verifiedDomain(f.first, "other.test")
		support := f.shared(f.first, domain, "Support")
		if support.Kind != MailboxKindShared || support.Status != MailboxStatusActive ||
			support.Addresses[0].Address() != "support@example.com" || support.Addresses[0].Kind != AddressKindPrimary {
			t.Fatalf("support %+v", support)
		}
		create := func(local string, domainID id.ID) error {
			_, err := f.store.CreateMailbox(f.ctx, f.first, f.owner, NewMailbox{Kind: MailboxKindShared,
				Name: "Again", DomainID: domainID, LocalPart: local}, "test")
			return err
		}
		wantErr(t, create("support", domain), Conflict("address_taken"))
		for _, bad := range []string{"ann+news", "a b", "", "@x", ".ann", "ann%x"} {
			wantInvalid(t, create(bad, domain))
		}
		wantErr(t, create("bounce", domain), Unprocessable("reserved_address"))
		foreign := f.verifiedDomain(f.second, "foreign.test")
		wantInvalid(t, create("x", foreign))

		sales := f.shared(f.first, domain, "sales")
		_, err := f.store.AddAlias(f.ctx, f.first, f.owner, sales.ID, domain, "SUPPORT", nil, "test")
		wantErr(t, err, Conflict("address_taken"))
		updated, err := f.store.AddAlias(f.ctx, f.first, f.owner, sales.ID, other, "Support", nil, "test")
		if err != nil || len(updated.Addresses) != 2 {
			t.Fatalf("alias %v %v", updated, err)
		}
		var alias MailAddress
		for _, address := range updated.Addresses {
			if address.Kind == AddressKindAlias {
				alias = address
			}
		}
		if alias.Address() != "support@other.test" {
			t.Fatal(alias.Address())
		}
		_, err = f.store.RemoveAddress(f.ctx, f.first, f.owner, support.ID, support.Addresses[0].ID, "test")
		wantErr(t, err, Conflict("address_primary"))
		after, err := f.store.RemoveAddress(f.ctx, f.first, f.owner, sales.ID, alias.ID, "test")
		if err != nil || len(after.Addresses) != 1 {
			t.Fatalf("removed %v %v", after, err)
		}
		_, err = f.store.RemoveAddress(f.ctx, f.first, f.owner, sales.ID, support.Addresses[0].ID, "test")
		wantErr(t, err, ErrNotFound)
		renamed, err := f.store.UpdateMailbox(f.ctx, f.first, f.owner, support.ID, "Customer support", "test")
		if err != nil || renamed.Name != "Customer support" {
			t.Fatalf("renamed %v %v", renamed, err)
		}
		if n := f.count("SELECT COUNT(*) FROM audit_events WHERE workspace_id = $1 AND action IN "+
			"('mail.mailbox_created', 'mail.address_added', 'mail.address_removed', 'mail.mailbox_updated')",
			f.first); n != 5 {
			t.Fatalf("%d audit rows", n)
		}
	})
}

func TestS1RecipientsAreLookedUpInTheSpecOrder(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		domain := f.verifiedDomain(f.first, "example.com")
		ann := f.personal(domain, "ann", f.memberMs)
		now := timestamp.Now().Int64()
		accepted := func(rcpt string, at int64) RecipientLookup {
			t.Helper()
			found := f.lookup(rcpt, at)
			if found.Kind != RecipientAccept {
				t.Fatalf("%s: %+v", rcpt, found)
			}
			return found
		}
		for _, rcpt := range []string{"ann@example.com", "ann+news@example.com", "ANN@Example.COM."} {
			found := accepted(rcpt, now)
			if found.AddressID != ann.Addresses[0].ID || found.MailboxID != ann.ID || found.WorkspaceID != f.first {
				t.Fatalf("%s: %+v", rcpt, found)
			}
		}
		kind := func(rcpt string, at int64, want RecipientLookupKind) {
			t.Helper()
			if got := f.lookup(rcpt, at); got.Kind != want {
				t.Fatalf("%q: %+v, want kind %d", rcpt, got, want)
			}
		}
		kind("bob@example.com", now, RecipientUnknownUser)
		kind("ann@elsewhere.test", now, RecipientNotLocal)
		for _, bad := range []string{"", "ann", "a@b@example.com", "@relay:ann@example.com", `"a"@example.com`} {
			kind(bad, now, RecipientInvalid)
		}
		kind("postmaster@example.com", now, RecipientUnknownUser)

		catch := f.shared(f.first, domain, "inbox")
		if _, err := f.store.SetCatchAll(f.ctx, f.first, f.owner, domain, &catch.ID, "test"); err != nil {
			t.Fatal(err)
		}
		if found := accepted("bob+x@example.com", now); found.MailboxID != catch.ID ||
			found.AddressID != catch.Addresses[0].ID {
			t.Fatalf("catch-all %+v", found)
		}
		if accepted("ann@example.com", now).MailboxID != ann.ID {
			t.Fatal("the catch-all took an exact address")
		}
		testID := id.New()
		f.exec("INSERT INTO mail_health_tests (id, domain_id, address_local, expires_at, created_at) "+
			"VALUES ($1, $2, 'check-abc', $3, $4)", testID, domain, now+3_600_000, now)
		f.exec("INSERT INTO mail_health_tests (id, domain_id, address_local, expires_at, created_at) "+
			"VALUES ($1, $2, 'check-old', $3, $4)", id.New(), domain, now-1, now)
		if found := f.lookup("Check-ABC@example.com", now); found.Kind != RecipientHealthTest || found.TestID != testID {
			t.Fatalf("health test %+v", found)
		}
		if accepted("check-old@example.com", now).MailboxID != catch.ID {
			t.Fatal("an expired test address")
		}
		if _, err := f.store.SetMailboxStatus(f.ctx, f.first, f.owner, catch.ID, MailboxStatusSuspended,
			"test"); err != nil {
			t.Fatal(err)
		}
		kind("bob@example.com", now, RecipientMailboxSuspended)
		kind("check-abc@example.com", now, RecipientHealthTest)

		f.exec("UPDATE mail_domains SET status = 'pending', suspended_at = NULL WHERE id = $1", domain)
		kind("ann@example.com", now, RecipientNotLocal)
		suspendedAt := now - s1Day
		f.exec("UPDATE mail_domains SET status = 'suspended', suspended_at = $1 WHERE id = $2", suspendedAt, domain)
		accepted("ann@example.com", now)
		kind("ann@example.com", suspendedAt+SuspendedGraceMs+1, RecipientDomainUnavailable)
		kind("check-abc@example.com", suspendedAt+SuspendedGraceMs+1, RecipientDomainUnavailable)
		f.exec("UPDATE mail_domains SET status = 'disabled', suspended_at = NULL WHERE id = $1", domain)
		kind("ann@example.com", now, RecipientDomainUnavailable)
	})
}

func TestS1BulkPersonalMailboxesFoldNamesAndMarkConflicts(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		// The second workspace: Owner (other), José, Ann Lee, Ann Lewis.
		ws := f.second
		domain := f.verifiedDomain(ws, "example.com")
		named := func(name, role string) id.ID {
			user := testdb.User(t, database, name+"@people.test")
			f.exec("UPDATE users SET display_name = $1 WHERE id = $2", name, user)
			testdb.Member(t, database, ws, user, role)
			return f.membership(ws, user)
		}
		f.exec("UPDATE users SET display_name = 'Owner' WHERE id = $1", f.other)
		jose, ann, ann2 := named("José Núñez", "member"), named("Ann Lee", "member"), named("Ann Lewis", "admin")
		named("Gus Guest", "guest")
		owner := f.membership(ws, f.other)
		f.shared(ws, domain, "owner")

		preview := func(pattern NamePattern) map[id.ID]Proposal {
			proposals, err := f.store.PreviewBulkPersonal(f.ctx, ws, f.other, domain, pattern)
			if err != nil {
				t.Fatal(err)
			}
			byMember := map[id.ID]Proposal{}
			for _, proposal := range proposals {
				byMember[proposal.MembershipID] = proposal
			}
			return byMember
		}
		want := func(got Proposal, local string, conflict bool) {
			t.Helper()
			if got.LocalPart != local || got.Conflict != conflict {
				t.Fatalf("proposal %+v, want %s %v", got, local, conflict)
			}
		}
		dotted := preview(NamePatternFirstDotLast)
		if len(dotted) != 4 {
			t.Fatalf("%d proposals", len(dotted))
		}
		want(dotted[jose], "jose.nunez", false)
		want(dotted[ann], "ann.lee", false)
		want(dotted[ann2], "ann.lewis", false)
		want(dotted[owner], "owner", true)
		first := preview(NamePatternFirst)
		want(first[jose], "jose", false)
		if first[ann].LocalPart != "ann" || first[ann2].LocalPart != "ann" || first[ann].Conflict == first[ann2].Conflict {
			t.Fatalf("anns %+v %+v", first[ann], first[ann2])
		}
		want(preview(NamePatternFlast)[jose], "jnunez", false)

		laterAnn := ann
		if !first[ann].Conflict {
			laterAnn = ann2
		}
		result, err := f.store.BulkPersonal(f.ctx, ws, f.other, domain, NamePatternFirst, []MailboxOverride{
			{MembershipID: laterAnn, LocalPart: "Ann.L"}, {MembershipID: owner, LocalPart: "sales"},
			{MembershipID: jose, LocalPart: "bad local"},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		addresses := []string{}
		for _, mailbox := range result.Created {
			if mailbox.Kind != MailboxKindPersonal || len(mailbox.MemberIDs) != 1 || *mailbox.OwnerMembershipID == jose {
				t.Fatalf("created %+v", mailbox)
			}
			addresses = append(addresses, mailbox.Addresses[0].Address())
		}
		sort.Strings(addresses)
		if len(addresses) != 3 || addresses[0] != "ann.l@example.com" || addresses[1] != "ann@example.com" ||
			addresses[2] != "sales@example.com" {
			t.Fatal(addresses)
		}
		if len(result.Conflicts) != 1 || result.Conflicts[0].MembershipID != jose || !result.Conflicts[0].Conflict {
			t.Fatalf("conflicts %+v", result.Conflicts)
		}
		again := preview(NamePatternFirstDotLast)
		if len(again) != 1 {
			t.Fatalf("again %+v", again)
		}
		want(again[jose], "jose.nunez", false)
		_, err = f.store.PreviewBulkPersonal(f.ctx, f.first, f.member, f.verifiedDomain(f.first, "first.test"),
			NamePatternFirst)
		wantErr(t, err, Forbidden("mail_forbidden"))
	})
}

func TestS1ARemovedOwnerLeavesASuspendedMailboxForTheAdmins(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		domain := f.verifiedDomain(f.first, "example.com")
		box := f.personal(domain, "ann", f.memberMs)
		mine, err := f.store.ListMailboxes(f.ctx, f.first, f.member)
		if err != nil || len(mine) != 1 {
			t.Fatalf("mine %v %v", mine, err)
		}
		now := timestamp.Now()
		tx, err := database.ImmediateTransaction(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := SuspendOwnedMailboxes(f.ctx, tx, f.first, f.memberMs, f.admin, "test", now); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(f.ctx, "DELETE FROM memberships WHERE id = $1", f.memberMs); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if f.lookup("ann@example.com", now.Int64()).Kind != RecipientMailboxSuspended {
			t.Fatal("the mailbox still receives")
		}
		if n := f.count("SELECT COUNT(*) FROM mailbox_members WHERE mailbox_id = $1", box.ID); n != 0 {
			t.Fatalf("%d members", n)
		}
		managed, err := f.store.GetMailbox(f.ctx, f.first, f.admin, box.ID)
		if err != nil || managed.Status != MailboxStatusSuspended || managed.OwnerMembershipID != nil ||
			len(managed.MemberIDs) != 0 {
			t.Fatalf("managed %+v %v", managed, err)
		}
		_, err = f.store.SetMailboxStatus(f.ctx, f.first, f.admin, box.ID, MailboxStatusActive, "test")
		wantErr(t, err, Conflict("mailbox_owner_left"))
		_, err = f.store.AddMember(f.ctx, f.first, f.admin, box.ID, f.adminMs, "test")
		wantErr(t, err, Conflict("mailbox_personal"))
		if n := f.count("SELECT COUNT(*) FROM audit_events WHERE action = 'mail.mailbox_suspended' "+
			"AND resource_id = $1", box.ID); n != 1 {
			t.Fatalf("%d audits", n)
		}
		if err := f.store.DeleteMailbox(f.ctx, f.first, f.admin, box.ID, "test"); err != nil {
			t.Fatal(err)
		}
		if f.lookup("ann@example.com", now.Int64()).Kind != RecipientUnknownUser {
			t.Fatal("a deleted mailbox receives")
		}
	})
}

func TestS1PersonalAndSharedMailboxMemberRules(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		domain := f.domain(f.first, "example.com").ID // pending still takes mailboxes
		stranger := f.membership(f.second, f.other)
		create := func(newMailbox NewMailbox) error {
			newMailbox.DomainID = domain
			if newMailbox.Name == "" {
				newMailbox.Name = "Box"
			}
			_, err := f.store.CreateMailbox(f.ctx, f.first, f.owner, newMailbox, "test")
			return err
		}
		for _, bad := range []NewMailbox{
			{Kind: MailboxKindPersonal, LocalPart: "p1"},
			{Kind: MailboxKindPersonal, LocalPart: "p1", OwnerMembershipID: &stranger},
			{Kind: MailboxKindPersonal, LocalPart: "p1", OwnerMembershipID: &f.memberMs, MemberIDs: []id.ID{f.adminMs}},
			{Kind: MailboxKindShared, LocalPart: "s1", OwnerMembershipID: &f.memberMs},
			{Kind: MailboxKindShared, LocalPart: "s1", MemberIDs: []id.ID{stranger}},
			{Kind: MailboxKindShared, LocalPart: "s1", Name: "  "},
		} {
			wantInvalid(t, create(bad))
		}
		personal := f.personal(domain, "ann", f.memberMs)
		if len(personal.MemberIDs) != 1 || personal.MemberIDs[0] != f.memberMs || *personal.OwnerMembershipID != f.memberMs {
			t.Fatalf("personal %+v", personal)
		}
		wantErr(t, create(NewMailbox{Kind: MailboxKindPersonal, LocalPart: "ann2", OwnerMembershipID: &f.memberMs}),
			Conflict("member_has_mailbox"))
		_, err := f.store.AddMember(f.ctx, f.first, f.owner, personal.ID, f.adminMs, "test")
		wantErr(t, err, Conflict("mailbox_personal"))
		_, err = f.store.RemoveMember(f.ctx, f.first, f.owner, personal.ID, f.memberMs, "test")
		wantErr(t, err, Conflict("mailbox_personal"))

		shared := f.shared(f.first, domain, "team", f.memberMs, f.memberMs)
		if len(shared.MemberIDs) != 1 {
			t.Fatalf("members %v", shared.MemberIDs)
		}
		// The admin manages mail, so it sees the mailbox; the guest is no member at all.
		_, err = f.store.GetMailbox(f.ctx, f.first, f.guest, shared.ID)
		wantErr(t, err, ErrNotFound)
		otherMember := testdb.User(t, database, "bob@example.com")
		testdb.Member(t, database, f.first, otherMember, "member")
		bobMs := f.membership(f.first, otherMember)
		_, err = f.store.GetMailbox(f.ctx, f.first, otherMember, shared.ID)
		wantErr(t, err, ErrNotFound)
		added, err := f.store.AddMember(f.ctx, f.first, f.owner, shared.ID, bobMs, "test")
		if err != nil || len(added.MemberIDs) != 2 {
			t.Fatalf("added %v %v", added, err)
		}
		if listed, _ := f.store.ListMailboxes(f.ctx, f.first, otherMember); len(listed) != 1 {
			t.Fatalf("bob lists %d", len(listed))
		}
		_, err = f.store.AddMember(f.ctx, f.first, f.owner, shared.ID, stranger, "test")
		wantInvalid(t, err)
		removed, err := f.store.RemoveMember(f.ctx, f.first, f.owner, shared.ID, bobMs, "test")
		if err != nil || len(removed.MemberIDs) != 1 || removed.MemberIDs[0] != f.memberMs {
			t.Fatalf("removed %v %v", removed, err)
		}
		if listed, _ := f.store.ListMailboxes(f.ctx, f.first, otherMember); len(listed) != 0 {
			t.Fatal("bob still lists it")
		}
		if all, _ := f.store.ListMailboxes(f.ctx, f.first, f.owner); len(all) != 2 {
			t.Fatalf("owner lists %d", len(all))
		}
		_, err = f.store.GetMailbox(f.ctx, f.second, f.other, shared.ID)
		wantErr(t, err, ErrNotFound)
		_, err = f.store.CreateMailbox(f.ctx, f.first, f.member, NewMailbox{Kind: MailboxKindShared, Name: "X",
			DomainID: domain, LocalPart: "x"}, "test")
		wantErr(t, err, Forbidden("mail_forbidden"))

		if _, err := f.store.SetCatchAll(f.ctx, f.first, f.owner, domain, &shared.ID, "test"); err != nil {
			t.Fatal(err)
		}
		if err := f.store.DeleteMailbox(f.ctx, f.first, f.owner, shared.ID, "test"); err != nil {
			t.Fatal(err)
		}
		view, _ := f.store.GetDomain(f.ctx, f.first, f.owner, domain)
		if view.CatchAllMailboxID != nil {
			t.Fatal("catch-all kept")
		}
		f.shared(f.first, domain, "team")
	})
}

func TestS1LabelsHaveUniqueNamesPerWorkspace(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		label, err := f.store.CreateLabel(f.ctx, f.first, f.owner, "  Urgent ", "#FFAA00", "test")
		if err != nil || label.Name != "Urgent" || label.Color != "#ffaa00" {
			t.Fatalf("label %+v %v", label, err)
		}
		_, err = f.store.CreateLabel(f.ctx, f.first, f.admin, "URGENT", "#000000", "test")
		wantErr(t, err, Conflict("label_exists"))
		if _, err := f.store.CreateLabel(f.ctx, f.second, f.other, "Urgent", "#000000", "test"); err != nil {
			t.Fatal(err)
		}
		_, err = f.store.CreateLabel(f.ctx, f.first, f.owner, "Bad", "red", "test")
		wantErr(t, err, Invalid("color"))
		_, err = f.store.CreateLabel(f.ctx, f.first, f.member, "Mine", "#000000", "test")
		wantErr(t, err, Forbidden("mail_forbidden"))
		later, _ := f.store.CreateLabel(f.ctx, f.first, f.owner, "Later", "#000000", "test")
		name := "urgent"
		_, err = f.store.UpdateLabel(f.ctx, f.first, f.owner, later.ID, &name, nil, "test")
		wantErr(t, err, Conflict("label_exists"))
		// A label keeps its own name in another case.
		renamed, err := f.store.UpdateLabel(f.ctx, f.first, f.owner, label.ID, &name, nil, "test")
		if err != nil || renamed.Name != "urgent" || renamed.Color != "#ffaa00" {
			t.Fatalf("renamed %+v %v", renamed, err)
		}
		listed, err := f.store.ListLabels(f.ctx, f.first, f.member)
		if err != nil || len(listed) != 2 || listed[0].Name != "Later" {
			t.Fatalf("listed %+v %v", listed, err)
		}
		_, err = f.store.ListLabels(f.ctx, f.first, f.other)
		wantErr(t, err, ErrNotFound)
		wantErr(t, f.store.DeleteLabel(f.ctx, f.first, f.member, label.ID, "test"), Forbidden("mail_forbidden"))
		wantErr(t, f.store.DeleteLabel(f.ctx, f.second, f.other, label.ID, "test"), ErrNotFound)
		if err := f.store.DeleteLabel(f.ctx, f.first, f.owner, label.ID, "test"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestS1Contacts(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		domain := f.verifiedDomain(f.first, "one.test")
		f.exec("UPDATE users SET display_name = 'Ann' WHERE id = $1", f.member)
		f.personal(domain, "ann", f.memberMs)
		now := timestamp.Now().Int64()
		contact := func(membership id.ID, address string, name *string, count, last int64) {
			f.exec("INSERT INTO mail_contacts (workspace_id, membership_id, address, name, send_count, "+
				"last_sent_at, hidden, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, 0, 1, 1)",
				f.first, membership, address, name, count, last)
		}
		search := func(membership id.ID, q string) []string {
			hits, err := f.store.SearchContacts(f.ctx, f.first, membership, q, ContactLimit, timestamp.Millis(now))
			if err != nil {
				t.Fatal(err)
			}
			out := []string{}
			for _, hit := range hits {
				out = append(out, hit.Address+" "+string(hit.Kind))
			}
			return out
		}
		annabel, week := "Annabel", "Ann Week"
		contact(f.ownerMs, "annabel@out.test", &annabel, 1, now)
		contact(f.memberMs, "ann.old@out.test", nil, 10, now-120*s1Day)
		contact(f.memberMs, "ann.once@out.test", nil, 1, now)
		contact(f.memberMs, "ann.week@out.test", &week, 6, now-7*s1Day)
		got := search(f.memberMs, "ann")
		want := []string{"ann@one.test member", "ann.week@out.test contact", "ann.once@out.test contact",
			"ann.old@out.test contact"}
		if len(got) != len(want) {
			t.Fatalf("hits %v", got)
		}
		for index := range want {
			if got[index] != want[index] {
				t.Fatalf("hits %v", got)
			}
		}
		for index := int64(0); index < 12; index++ {
			contact(f.memberMs, "zed"+string(rune('a'+index))+"@out.test", nil, 1+index, now)
		}
		if zed := search(f.memberMs, "zed"); len(zed) != 8 || zed[0] != "zedl@out.test contact" {
			t.Fatalf("zed %v", zed)
		}
		if err := f.store.HideContact(f.ctx, f.first, f.memberMs, "Ann.Once@out.test", timestamp.Millis(now)); err != nil {
			t.Fatal(err)
		}
		if got := search(f.memberMs, "ann.once"); len(got) != 0 {
			t.Fatalf("hidden %v", got)
		}
		wantInvalid(t, f.store.HideContact(f.ctx, f.first, f.memberMs, "not an address", timestamp.Millis(now)))
		if got := search(f.ownerMs, "ann.week"); len(got) != 0 {
			t.Fatalf("another member's contacts %v", got)
		}
	})
}

func TestS1VacationRules(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		domain := f.verifiedDomain(f.first, "example.com")
		personal := f.personal(domain, "ann", f.memberMs)
		team := f.shared(f.first, domain, "team", f.memberMs)
		sales := f.shared(f.first, domain, "sales")
		now := timestamp.Now()
		away := VacationChange{Enabled: true, BodyHTML: "<p>Away</p><script>x</script>"}
		put := func(user, mailbox id.ID, change VacationChange) (*Vacation, error) {
			return f.store.PutVacation(f.ctx, f.first, user, mailbox, change, now)
		}
		empty, err := f.store.Vacation(f.ctx, f.first, f.member, team.ID)
		if err != nil || empty.Enabled || empty.MailboxID != team.ID {
			t.Fatalf("empty %+v %v", empty, err)
		}
		_, err = put(f.member, team.ID, away)
		wantErr(t, err, Forbidden("mail_forbidden"))
		set, err := put(f.owner, team.ID, away)
		if err != nil || !set.Enabled || set.BodyHTML != "<p>Away</p>" {
			t.Fatalf("set %+v %v", set, err)
		}
		other := testdb.User(t, database, "bob@example.com")
		testdb.Member(t, database, f.first, other, "member")
		_, err = put(other, sales.ID, away)
		wantErr(t, err, ErrNotFound)
		_, err = put(other, personal.ID, away)
		wantErr(t, err, ErrNotFound)
		_, err = put(f.owner, personal.ID, away)
		wantErr(t, err, ErrNotFound)
		_, err = put(f.member, personal.ID, VacationChange{Enabled: true, BodyHTML: "  "})
		wantErr(t, err, Invalid("body_html"))

		f.exec("UPDATE users SET timezone = 'Europe/Budapest' WHERE id = $1", f.member)
		starts, ends := "2026-12-24", "2026-12-23T23:59"
		_, err = put(f.member, personal.ID, VacationChange{Enabled: true, BodyHTML: "x", StartsAt: &starts, EndsAt: &ends})
		wantErr(t, err, Invalid("ends_at"))
		ends = "2027-01-02T00:00:00Z"
		dated, err := put(f.member, personal.ID, VacationChange{Enabled: true, BodyHTML: "x", Subject: " Away ",
			StartsAt: &starts, EndsAt: &ends, ContactsOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		// Midnight in Budapest is 23:00 UTC the day before.
		if *dated.StartsAt != 1_798_066_800_000 || *dated.EndsAt != 1_798_848_000_000 || dated.Subject != "Away" ||
			!dated.ContactsOnly || dated.Timezone != "Europe/Budapest" {
			t.Fatalf("dated %+v %d %d", dated, *dated.StartsAt, *dated.EndsAt)
		}
		read, err := f.store.Vacation(f.ctx, f.first, f.member, personal.ID)
		if err != nil || *read.StartsAt != *dated.StartsAt || read.Subject != "Away" {
			t.Fatalf("read %+v %v", read, err)
		}
	})
}

func TestS1LocalPartFor(t *testing.T) {
	for _, row := range []struct {
		name    string
		pattern NamePattern
		want    string
	}{
		{"José Núñez", NamePatternFirstDotLast, "jose.nunez"},
		{"José Núñez", NamePatternFirst, "jose"},
		{"José Núñez", NamePatternFlast, "jnunez"},
		{"  Ann  Marie   O'Brien ", NamePatternFirstDotLast, "ann.obrien"},
		{"Jürgen Groß", NamePatternFirstDotLast, "jurgen.gross"},
		{"Søren", NamePatternFirstDotLast, "soren"},
		{"..Dr.. Who.", NamePatternFirstDotLast, "dr.who"},
		{"王 小明", NamePatternFirstDotLast, ""},
		{"", NamePatternFirst, ""},
		{"Ｆｕｌｌ", NamePatternFirst, "full"},
	} {
		if got := LocalPartFor(row.name, row.pattern); got != row.want {
			t.Errorf("%q %s: %q, want %q", row.name, row.pattern, got, row.want)
		}
	}
	if len(LocalPartFor(strings.Repeat("a", 100), NamePatternFirst)) > 64 {
		t.Error("over 64")
	}
}
