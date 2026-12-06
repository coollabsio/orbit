package mailstore

// Store-level tests of threads (the HTTP versions are in package mailroutes) and of search. The fixture is a shared mailbox (box@ and team@one.test) read by the
// owner; rtSetup adds Ann (reads it), Bob (reads nothing) and a private mailbox only the owner reads.

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

type rtFixture struct {
	*itFixture
	ann, bob       id.ID
	annMembership  id.ID
	private        id.ID
	privateAddress id.ID
}

func rtSetup(t *testing.T, database *db.Database) *rtFixture {
	t.Helper()
	f := &rtFixture{itFixture: itSetup(t, database)}
	f.ann = f.member("ann@example.com", "member")
	f.annMembership = f.membership(f.ann)
	f.bob = f.member("bob@example.com", "member")
	now := timestamp.Now()
	f.exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, $3)",
		f.mailbox, f.annMembership, now)
	f.private, f.privateAddress = id.New(), id.New()
	f.exec("INSERT INTO mailboxes (id, workspace_id, kind, name, owner_membership_id, status, created_at, "+
		"updated_at) VALUES ($1, $2, 'shared', 'Private', NULL, 'active', $3, $4)", f.private, f.workspace, now, now)
	f.exec("INSERT INTO mail_addresses (id, domain_id, mailbox_id, local_part, kind, created_at) "+
		"VALUES ($1, $2, $3, 'priv', 'primary', $4)", f.privateAddress, f.domain, f.private, now)
	f.exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, $3)",
		f.private, f.ownerMembership, now)
	return f
}

// rtDeliver delivers raw to the mailbox of address and returns its thread.
func (f *rtFixture) rtDeliver(address id.ID, raw []byte, dmarc mail.DmarcVerdict) id.ID {
	f.t.Helper()
	rcpt := "box@one.test"
	if address == f.privateAddress {
		rcpt = "priv@one.test"
	}
	outcome := f.ingest(f.receiveIn(f.workspace, raw, map[id.ID]string{address: rcpt}, itAuth(dmarc)))
	if len(outcome.Deliveries) != 1 {
		f.t.Fatalf("deliveries: %+v", outcome)
	}
	return outcome.Deliveries[0].ThreadID
}

func (f *rtFixture) shared(raw []byte) id.ID {
	return f.rtDeliver(f.primary, raw, mail.DmarcVerdictPass)
}

func rtMail(from, messageID, subject, body string) []byte {
	return []byte(fmt.Sprintf("From: %s\r\nTo: Team <team@one.test>\r\nSubject: %s\r\n"+
		"Message-ID: <%s@sender.test>\r\nDate: Thu, 22 Oct 2026 10:00:00 +0000\r\n\r\n%s\r\n",
		from, subject, messageID, body))
}

func rtWithAttachment(from, messageID, subject, body string) []byte {
	return []byte(fmt.Sprintf("From: %s\r\nTo: team@one.test\r\nSubject: %s\r\nMessage-ID: <%s@sender.test>\r\n"+
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"b\"\r\n\r\n"+
		"--b\r\nContent-Type: text/plain\r\n\r\n%s\r\n"+
		"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"doc.pdf\"\r\n"+
		"Content-Transfer-Encoding: base64\r\n\r\nJVBERi0xLjQK\r\n--b--\r\n", from, subject, messageID, body))
}

func rtIDs(page MailThreadPage) []string {
	out := []string{}
	for _, thread := range page.Items {
		out = append(out, thread.ID.String())
	}
	return out
}

func (f *rtFixture) list(user id.ID, input ThreadListInput) []string {
	f.t.Helper()
	page, err := f.store.ListThreads(f.ctx, f.workspace, user, input)
	if err != nil {
		f.t.Fatalf("list: %v", err)
	}
	return rtIDs(page)
}

func (f *rtFixture) search(user id.ID, q string) []string {
	f.t.Helper()
	page, err := f.store.SearchThreads(f.ctx, f.workspace, user, ParseQuery(q), nil, nil)
	if err != nil {
		f.t.Fatalf("search %q: %v", q, err)
	}
	return rtIDs(page)
}

func (f *rtFixture) change(user id.ID, thread id.ID, change ThreadChange) MailThreadSummary {
	f.t.Helper()
	summary, err := f.store.UpdateThread(f.ctx, f.workspace, user, thread, &change)
	if err != nil {
		f.t.Fatalf("update: %v", err)
	}
	return summary
}

func rtFolder(folder MailFolder) *MailFolder { return &folder }
func rtBool(value bool) *bool                { return &value }

func TestReadingSearchOperatorsParse(t *testing.T) {
	query := ParseQuery("from:ann to:\"Team Box\" subject:invoice label:Work in:archive is:unread is:starred " +
		"has:attachment after:2026-10-01 before:2026-10-31 paid  October")
	if query.Text != "paid October" || *query.From != "ann" || *query.To != "Team Box" || *query.Subject != "invoice" ||
		*query.Label != "Work" || *query.Folder != MailFolderArchive || !query.Unread || !query.Starred ||
		!query.HasAttachment || *query.After != 1_790_812_800_000 || *query.Before != 1_793_404_800_000 {
		t.Fatalf("query: %+v", query)
	}
	// Unknown operators and bad values stay words; operators are case-insensitive.
	query = ParseQuery("FROM:Bob is:weird before:yesterday in:nowhere hello")
	if *query.From != "Bob" || query.Text != "is:weird before:yesterday in:nowhere hello" || query.Before != nil ||
		query.Folder != nil || query.Unread {
		t.Fatalf("query: %+v", query)
	}
	if ParseQuery("   ").Text != "" {
		t.Fatal("blank query")
	}
	// Search pattern tests.
	if got := containsPattern("A_b%c\\"); got != "%a\\_b\\%c\\\\%" {
		t.Fatalf("pattern: %s", got)
	}
	query = ParseQuery("subject:\"big news\" \"exact words\"")
	if *query.Subject != "big news" || query.Text != "\"exact words\"" {
		t.Fatalf("quoted: %+v", query)
	}
	if text := ParseQuery("from: x").Text; text != "from: x" {
		t.Fatalf("empty value: %q", text)
	}
	cursor := ThreadCursor{LastMessageAt: 42, ID: id.New()}
	if parsed, err := ParseThreadCursor(cursor.Encode()); err != nil || parsed != cursor {
		t.Fatalf("cursor: %v %v", parsed, err)
	}
	for _, bad := range []string{"42", "x_y"} {
		if _, err := ParseThreadCursor(bad); !errors.Is(err, Invalid("cursor")) {
			t.Fatalf("cursor %q: %v", bad, err)
		}
	}
	// The full-text expressions of both backends.
	if got := *ftsQuery(`invoice NEAR("x" OR`); got != `"invoice" "NEAR( x " "OR"*` {
		t.Fatalf("fts: %s", got)
	}
	if got := *pgTsquery("Invoice 42 e-mail"); got != "invoice & 42 & e <-> mail:*" {
		t.Fatalf("tsquery: %s", got)
	}
	if ftsQuery(" -- ") != nil || pgTsquery(" -- ") != nil {
		t.Fatal("nothing to search")
	}
}

func TestReadingTheUnifiedListHasOnlyTheCallersMailboxes(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rtSetup(t, database)
		team := f.shared(rtMail("Carl <carl@sender.test>", "t1", "Team news", "Hello team."))
		hidden := f.rtDeliver(f.privateAddress, rtMail("Carl <carl@sender.test>", "t2", "Private", "Hi."),
			mail.DmarcVerdictPass)
		if got := f.list(f.ann, ThreadListInput{}); !slices.Equal(got, []string{team.String()}) {
			t.Fatalf("ann: %v", got)
		}
		if got := f.list(f.owner, ThreadListInput{}); len(got) != 2 || !slices.Contains(got, hidden.String()) {
			t.Fatalf("owner: %v", got)
		}
		if got := f.list(f.bob, ThreadListInput{}); len(got) != 0 {
			t.Fatalf("bob: %v", got)
		}
		if got := f.list(f.owner, ThreadListInput{MailboxID: &f.private}); !slices.Equal(got, []string{hidden.String()}) {
			t.Fatalf("one mailbox: %v", got)
		}
		// A mailbox the caller does not read, a thread of it, an outsider and a guest are all not found.
		if _, err := f.store.ListThreads(f.ctx, f.workspace, f.ann, ThreadListInput{MailboxID: &f.private}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("private mailbox: %v", err)
		}
		if _, err := f.store.GetThread(f.ctx, f.workspace, f.ann, hidden); !errors.Is(err, ErrNotFound) {
			t.Fatalf("private thread: %v", err)
		}
		stranger := testdb.User(t, database, "stranger@example.com")
		guest := f.member("guest@example.com", "guest")
		for _, user := range []id.ID{stranger, guest} {
			if _, err := f.store.ListThreads(f.ctx, f.workspace, user, ThreadListInput{}); !errors.Is(err, ErrNotFound) {
				t.Fatalf("outsider: %v", err)
			}
			if _, err := f.store.Counts(f.ctx, f.workspace, user); !errors.Is(err, ErrNotFound) {
				t.Fatalf("outsider counts: %v", err)
			}
		}
		// Sent with a folder, and bad limits, are refused.
		if _, err := f.store.ListThreads(f.ctx, f.workspace, f.ann, ThreadListInput{Folder: rtFolder(MailFolderInbox),
			Sent: true}); !errors.Is(err, Invalid("sent")) {
			t.Fatalf("sent with folder: %v", err)
		}
		for _, limit := range []int{0, ThreadPageMax + 1} {
			if _, err := f.store.ListThreads(f.ctx, f.workspace, f.ann, ThreadListInput{Limit: &limit}); !errors.Is(err, Invalid("limit")) {
				t.Fatalf("limit %d: %v", limit, err)
			}
		}
	})
}

func TestReadingSearchMatchesOperatorsAndNeverOtherMailboxes(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rtSetup(t, database)
		wanted := f.shared(rtWithAttachment("Ann Sender <ann@sender.test>", "s1", "Invoice 42", "Please pay."))
		f.shared(rtWithAttachment("Bob <bob@else.test>", "s2", "Invoice 43", "Please pay."))
		f.shared(rtMail("Ann Sender <ann@sender.test>", "s3", "Invoice 44", "Please pay."))
		f.shared(rtWithAttachment("Ann Sender <ann@sender.test>", "s4", "Lunch", "Pizza?"))
		hidden := f.rtDeliver(f.privateAddress, rtWithAttachment("Ann Sender <ann@sender.test>", "s5", "Invoice 45",
			"Pay."), mail.DmarcVerdictPass)
		one := []string{wanted.String()}
		if got := f.search(f.ann, "from:ann has:attachment invoice"); !slices.Equal(got, one) {
			t.Fatalf("ann: %v", got)
		}
		if got := f.search(f.owner, "from:ann has:attachment invoice"); len(got) != 2 || !slices.Contains(got, hidden.String()) {
			t.Fatalf("owner: %v", got)
		}
		if got := f.search(f.bob, "invoice"); len(got) != 0 {
			t.Fatalf("bob: %v", got)
		}
		for q, want := range map[string]int{
			// Words alone, prefix on the last one, subject and body.
			"invo": 3, "pizza": 1, "subject:lunch": 1, "from:bob@else.test": 1, "to:team@one": 4,
			// FTS syntax is plain text; nothing to search for.
			"invoice NEAR(\"x\" OR": 0, "": 0,
		} {
			if got := f.search(f.ann, q); len(got) != want {
				t.Fatalf("search %q: %v", q, got)
			}
		}
		label := id.New()
		now := timestamp.Now()
		f.exec("INSERT INTO mail_labels (id, workspace_id, name, color, created_at, updated_at) "+
			"VALUES ($1, $2, 'Work', '#336699', $3, $4)", label, f.workspace, now, now)
		f.change(f.ann, wanted, ThreadChange{AddLabels: []id.ID{label}, Starred: rtBool(true), Read: rtBool(true)})
		if got := f.search(f.ann, "label:work"); !slices.Equal(got, one) {
			t.Fatalf("label: %v", got)
		}
		if got := f.search(f.ann, "is:starred"); !slices.Equal(got, one) {
			t.Fatalf("starred: %v", got)
		}
		if got := f.search(f.ann, "is:unread invoice"); slices.Contains(got, wanted.String()) {
			t.Fatalf("unread: %v", got)
		}
		if got := f.search(f.owner, "is:starred"); len(got) != 0 {
			t.Fatalf("stars are each member's own: %v", got)
		}
		f.change(f.ann, wanted, ThreadChange{Folder: rtFolder(MailFolderArchive)})
		if got := f.search(f.ann, "in:archive"); !slices.Equal(got, one) {
			t.Fatalf("in:archive: %v", got)
		}
		if got := f.search(f.ann, "invoice 42"); !slices.Equal(got, one) {
			t.Fatalf("archived mail is found: %v", got)
		}
		f.change(f.ann, wanted, ThreadChange{Folder: rtFolder(MailFolderTrash)})
		if got := f.search(f.ann, "invoice 42"); len(got) != 0 {
			t.Fatalf("trash is left out without in:trash: %v", got)
		}
		if got := f.search(f.ann, "in:trash invoice"); !slices.Equal(got, one) {
			t.Fatalf("in:trash: %v", got)
		}
		if got := f.search(f.ann, "after:2000-01-01 invoice"); len(got) != 2 {
			t.Fatalf("after: %v", got)
		}
		if got := f.search(f.ann, "before:2000-01-01 invoice"); len(got) != 0 {
			t.Fatalf("before: %v", got)
		}
	})
}

func TestReadingTrashAndRestore(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rtSetup(t, database)
		thread := f.shared(rtMail("Carl <carl@sender.test>", "r1", "Old news", "Archive me."))
		state := func() (*int64, *string) {
			var trashedAt *int64
			var restore *string
			f.scan("SELECT trashed_at, restore_folder FROM mail_threads WHERE id = $1", []any{thread}, &trashedAt,
				&restore)
			return trashedAt, restore
		}
		if got := f.change(f.ann, thread, ThreadChange{Folder: rtFolder(MailFolderArchive)}); got.Folder != MailFolderArchive {
			t.Fatalf("archive: %s", got.Folder)
		}
		if got := f.change(f.ann, thread, ThreadChange{Folder: rtFolder(MailFolderTrash)}); got.Folder != MailFolderTrash {
			t.Fatalf("trash: %s", got.Folder)
		}
		if trashedAt, restore := state(); trashedAt == nil || restore == nil || *restore != "archive" {
			t.Fatalf("trashed: %v %v", trashedAt, restore)
		}
		if got := f.list(f.ann, ThreadListInput{Folder: rtFolder(MailFolderArchive)}); len(got) != 0 {
			t.Fatalf("archive list: %v", got)
		}
		if got := f.list(f.ann, ThreadListInput{Folder: rtFolder(MailFolderTrash)}); !slices.Equal(got, []string{thread.String()}) {
			t.Fatalf("trash list: %v", got)
		}
		// Trash twice keeps the folder to restore.
		f.change(f.ann, thread, ThreadChange{Folder: rtFolder(MailFolderTrash)})
		if got := f.change(f.ann, thread, ThreadChange{Restore: true}); got.Folder != MailFolderArchive {
			t.Fatalf("restored: %s", got.Folder)
		}
		if trashedAt, restore := state(); trashedAt != nil || restore != nil {
			t.Fatalf("restored state: %v %v", trashedAt, restore)
		}
		// Moving out of the trash by folder clears it too; restore without a folder is the inbox.
		f.change(f.ann, thread, ThreadChange{Folder: rtFolder(MailFolderTrash)})
		if got := f.change(f.ann, thread, ThreadChange{Folder: rtFolder(MailFolderInbox)}); got.Folder != MailFolderInbox {
			t.Fatalf("moved: %s", got.Folder)
		}
		f.exec("UPDATE mail_threads SET folder = 'trash', trashed_at = 1, restore_folder = NULL WHERE id = $1", thread)
		if got := f.change(f.ann, thread, ThreadChange{Restore: true}); got.Folder != MailFolderInbox {
			t.Fatalf("restore to inbox: %s", got.Folder)
		}
		if _, err := f.store.UpdateThread(f.ctx, f.workspace, f.ann, thread, &ThreadChange{Folder: rtFolder(MailFolderInbox),
			Restore: true}); !errors.Is(err, Invalid("restore")) {
			t.Fatalf("restore with folder: %v", err)
		}
		// Moving to the inbox clears a spam reason; to spam keeps the folder's reason out of it.
		f.exec("UPDATE mail_threads SET folder = 'spam', spam_reason = 'dmarc_fail' WHERE id = $1", thread)
		f.change(f.ann, thread, ThreadChange{Folder: rtFolder(MailFolderInbox)})
		var reason *string
		f.scan("SELECT spam_reason FROM mail_threads WHERE id = $1", []any{thread}, &reason)
		if reason != nil {
			t.Fatalf("spam reason: %v", *reason)
		}
	})
}

func TestReadingBulkStarReadAndLabelsWithLiveEvents(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rtSetup(t, database)
		first := f.shared(rtMail("Carl <carl@sender.test>", "b1", "One", "First."))
		second := f.shared(rtMail("Carl <carl@sender.test>", "b2", "Two", "Second."))
		hidden := f.rtDeliver(f.privateAddress, rtMail("Carl <carl@sender.test>", "b3", "Three", "Third."),
			mail.DmarcVerdictPass)
		before := len(f.liveEvents())
		updated, err := f.store.UpdateThreads(f.ctx, f.workspace, f.ann, []id.ID{first, second, hidden},
			&ThreadChange{Starred: rtBool(true)})
		if err != nil {
			t.Fatal(err)
		}
		expected := []string{first.String(), second.String()}
		slices.Sort(expected)
		got := rtIDs(MailThreadPage{Items: updated})
		slices.Sort(got)
		if !slices.Equal(got, expected) {
			t.Fatalf("a thread Ann cannot read is left alone: %v", got)
		}
		starred := f.list(f.ann, ThreadListInput{Starred: true})
		slices.Sort(starred)
		if !slices.Equal(starred, expected) {
			t.Fatalf("starred: %v", starred)
		}
		if got := f.list(f.owner, ThreadListInput{Starred: true}); len(got) != 0 {
			t.Fatalf("owner starred: %v", got)
		}
		if n := f.count("SELECT COUNT(*) FROM mail_thread_user_state WHERE thread_id = $1", hidden); n != 0 {
			t.Fatalf("hidden state: %d", n)
		}
		// Live events for the two threads, to the mailbox members (owner and Ann) only.
		events := f.liveEvents()[before:]
		if len(events) != 2 {
			t.Fatalf("events: %+v", events)
		}
		users := []id.ID{f.owner, f.ann}
		slices.SortFunc(users, func(a, b id.ID) int {
			if a.String() < b.String() {
				return -1
			}
			return 1
		})
		for _, event := range events {
			if event.event["type"] != "thread.updated" || event.event["mailbox_id"] != f.mailbox.String() {
				t.Fatalf("event: %v", event.event)
			}
			recipients := fmt.Sprint(event.recipients)
			if want := fmt.Sprint(map[string]any{"to": "users", "users": []any{users[0].String(), users[1].String()}}); recipients != want {
				t.Fatalf("recipients: %s, want %s", recipients, want)
			}
		}
		// Counts and the mailbox list follow the read state.
		unread := func(user id.ID) MailboxUnread {
			t.Helper()
			counts, err := f.store.Counts(f.ctx, f.workspace, user)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range counts.Mailboxes {
				if entry.MailboxID == f.mailbox {
					return entry
				}
			}
			t.Fatalf("no counts: %+v", counts)
			return MailboxUnread{}
		}
		if got := unread(f.ann); got.Inbox != 2 || got.Archive != 0 {
			t.Fatalf("counts: %+v", got)
		}
		if _, err := f.store.UpdateThreads(f.ctx, f.workspace, f.ann, []id.ID{first},
			&ThreadChange{Read: rtBool(true), Folder: rtFolder(MailFolderArchive)}); err != nil {
			t.Fatal(err)
		}
		if got := unread(f.ann); got.Inbox != 1 || got.Archive != 0 {
			t.Fatalf("the archived thread was read: %+v", got)
		}
		if got := unread(f.owner); got.Archive != 1 {
			t.Fatalf("read state is each member's own: %+v", got)
		}
		overview, err := f.store.Overview(f.ctx, f.workspace, f.ann)
		if err != nil {
			t.Fatal(err)
		}
		if overview.CanManage || len(overview.Mailboxes) != 1 || overview.Mailboxes[0].Mailbox.ID != f.mailbox ||
			overview.Mailboxes[0].Unread != 1 {
			t.Fatalf("overview: %+v", overview)
		}
		if owner, err := f.store.Overview(f.ctx, f.workspace, f.owner); err != nil || !owner.CanManage || len(owner.Mailboxes) != 2 {
			t.Fatalf("owner overview: %+v %v", owner, err)
		}
		if got := f.change(f.ann, first, ThreadChange{Read: rtBool(false)}); !got.Unread {
			t.Fatal("unread again")
		}
		// Labels: added and removed; a label of another workspace is refused.
		label, now := id.New(), timestamp.Now()
		f.exec("INSERT INTO mail_labels (id, workspace_id, name, color, created_at, updated_at) "+
			"VALUES ($1, $2, 'Todo', '#aa0000', $3, $4)", label, f.workspace, now, now)
		labelled, err := f.store.UpdateThreads(f.ctx, f.workspace, f.ann, []id.ID{first, second},
			&ThreadChange{AddLabels: []id.ID{label}})
		if err != nil {
			t.Fatal(err)
		}
		for _, thread := range labelled {
			if !slices.Equal(thread.Labels, []id.ID{label}) {
				t.Fatalf("labels: %v", thread.Labels)
			}
		}
		if got := f.list(f.ann, ThreadListInput{LabelID: &label}); len(got) != 2 {
			t.Fatalf("a label lists every folder but spam and trash: %v", got)
		}
		if got := f.change(f.ann, first, ThreadChange{RemoveLabels: []id.ID{label}}); len(got.Labels) != 0 {
			t.Fatalf("cleared: %v", got.Labels)
		}
		other := testdb.Workspace(t, database, f.owner, "Second")
		elsewhere := id.New()
		f.exec("INSERT INTO mail_labels (id, workspace_id, name, color, created_at, updated_at) "+
			"VALUES ($1, $2, 'Elsewhere', '#00aa00', $3, $4)", elsewhere, other, now, now)
		if _, err := f.store.UpdateThread(f.ctx, f.workspace, f.ann, first,
			&ThreadChange{AddLabels: []id.ID{elsewhere}}); !errors.Is(err, Invalid("add_labels")) {
			t.Fatalf("foreign label: %v", err)
		}
		if _, err := f.store.UpdateThreads(f.ctx, f.workspace, f.ann, nil, &ThreadChange{}); !errors.Is(err, Invalid("ids")) {
			t.Fatalf("no ids: %v", err)
		}
		if _, err := f.store.UpdateThread(f.ctx, f.workspace, f.ann, hidden, &ThreadChange{}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("hidden: %v", err)
		}
	})
}

func TestReadingTheUnreadSwitchListsOnlyUnreadThreads(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rtSetup(t, database)
		read := f.shared(rtMail("Carl <carl@sender.test>", "u1", "Read", "First."))
		unread := f.shared(rtMail("Carl <carl@sender.test>", "u2", "Unread", "Second."))
		f.change(f.ann, read, ThreadChange{Read: rtBool(true)})
		if got := f.list(f.ann, ThreadListInput{Unread: true}); !slices.Equal(got, []string{unread.String()}) {
			t.Fatalf("ann: %v", got)
		}
		if got := f.list(f.owner, ThreadListInput{Unread: true}); len(got) != 2 {
			t.Fatalf("the read state is the caller's: %v", got)
		}
		if got := f.list(f.ann, ThreadListInput{}); len(got) != 2 {
			t.Fatalf("all: %v", got)
		}
	})
}

func TestReadingLookalikeAndImagesByDefault(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rtSetup(t, database)
		f.exec("UPDATE users SET display_name = 'Ann Lee' WHERE id = $1", f.ann)
		f.exec("UPDATE mail_addresses SET local_part = 'ann' WHERE id = $1", f.alias)
		message := func(user, thread id.ID) MailMessageView {
			t.Helper()
			detail, err := f.store.GetThread(f.ctx, f.workspace, user, thread)
			if err != nil {
				t.Fatal(err)
			}
			return detail.Messages[0]
		}
		forged := message(f.owner, f.shared(rtMail("\" ann lee \" <ann.lee@evil.test>", "l1", "Urgent", "Wire money.")))
		if forged.LookalikeMember == nil || *forged.LookalikeMember != "Ann Lee" || !forged.FromExternal {
			t.Fatalf("forged: %+v", forged)
		}
		// Ann reads the shared mailbox, so its addresses are hers.
		real := message(f.owner, f.shared(rtMail("Ann Lee <ann@one.test>", "l2", "Lunch", "Pizza?")))
		if real.LookalikeMember != nil || real.FromExternal || real.HasHTML {
			t.Fatalf("real: %+v", real)
		}
		stranger := message(f.owner, f.shared([]byte("From: Dora <dora@else.test>\r\nTo: team@one.test\r\n"+
			"Subject: Hi\r\nMessage-ID: <l3@sender.test>\r\nMIME-Version: 1.0\r\n"+
			"Content-Type: multipart/alternative; boundary=\"a\"\r\n\r\n"+
			"--a\r\nContent-Type: text/plain\r\n\r\nHello.\r\n"+
			"--a\r\nContent-Type: text/html\r\n\r\n<p>Hello.</p>\r\n--a--\r\n")))
		if stranger.LookalikeMember != nil || !stranger.HasHTML {
			t.Fatalf("stranger: %+v", stranger)
		}

		passed := f.shared(rtMail("Shop <news@shop.test>", "i1", "Sale", "Buy."))
		failed := f.rtDeliver(f.primary, rtMail("Shop <news@shop.test>", "i2", "Sale again", "Buy now."),
			mail.DmarcVerdictFail(mail.DmarcPolicyReject))
		f.exec("INSERT INTO mail_sender_prefs (membership_id, address, load_images, updated_at) "+
			"VALUES ($1, 'news@shop.test', 1, 0)", f.annMembership)
		if !message(f.ann, passed).LoadImagesDefault {
			t.Fatal("ann chose to load the images")
		}
		if message(f.owner, passed).LoadImagesDefault {
			t.Fatal("the choice is Ann's")
		}
		if got := message(f.ann, failed); got.LoadImagesDefault || got.Auth.Dmarc != MailAuthResultFail {
			t.Fatalf("failed: %+v", got)
		}
		if got := f.list(f.ann, ThreadListInput{Folder: rtFolder(MailFolderSpam)}); len(got) != 1 {
			t.Fatalf("the DMARC failure went to spam: %v", got)
		}
	})
}

func TestReadingAuthSummaryReadsTheStoredOutcome(t *testing.T) {
	pass := MailAuthSummary{Spf: MailAuthResultPass, Dkim: MailAuthResultPass, Dmarc: MailAuthResultPass}
	if got := mailAuthSummaryOf(itAuth(mail.DmarcVerdictPass)); got.Spf != pass.Spf || got.Dmarc != pass.Dmarc ||
		got.AlignedDomain == nil {
		t.Fatalf("pass: %+v", got)
	}
	none := MailAuthSummary{Spf: MailAuthResultNone, Dkim: MailAuthResultNone, Dmarc: MailAuthResultNone}
	for auth, want := range map[string]MailAuthSummary{
		`{"local":true}`: {Spf: MailAuthResultNone, Dkim: MailAuthResultPass, Dmarc: MailAuthResultNone},
		// Every field without a default is needed, and the verdicts must be known.
		`{"spf":"pass","dkim":"pass","dmarc":{"result":"pass"}}`:                     none,
		`{"spf":"great","dkim":"pass","dmarc":{"result":"pass"},"temp_error":false}`: none,
		`not json`: none,
	} {
		if got := mailAuthSummaryOf(auth); got != want {
			t.Fatalf("%s: %+v", auth, got)
		}
	}
}

func TestReadingCursorPagingIsStableUnderNewMail(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rtSetup(t, database)
		var delivered []string
		for n := range 5 {
			delivered = append(delivered, f.shared(rtMail("Carl <carl@sender.test>", fmt.Sprintf("p%d", n),
				fmt.Sprintf("Page %d", n), "Body.")).String())
			// Distinct arrival times.
			time.Sleep(3 * time.Millisecond)
		}
		limit := 2
		first, err := f.store.ListThreads(f.ctx, f.workspace, f.ann, ThreadListInput{Limit: &limit})
		if err != nil {
			t.Fatal(err)
		}
		seen := rtIDs(first)
		if !slices.Equal(seen, []string{delivered[4], delivered[3]}) || first.Cursor == nil {
			t.Fatalf("first: %v", seen)
		}
		cursor := *first.Cursor
		// New mail arrives at the top meanwhile; the next pages neither repeat nor skip.
		f.shared(rtMail("Carl <carl@sender.test>", "p-new", "Newest", "Body."))
		for {
			// The cursor survives a round trip through a query string.
			decoded, _ := url.QueryUnescape(url.QueryEscape(cursor))
			page, err := f.store.ListThreads(f.ctx, f.workspace, f.ann, ThreadListInput{Limit: &limit, Cursor: &decoded})
			if err != nil {
				t.Fatal(err)
			}
			seen = append(seen, rtIDs(page)...)
			if page.Cursor == nil {
				break
			}
			cursor = *page.Cursor
		}
		slices.Reverse(delivered)
		if !slices.Equal(seen, delivered) {
			t.Fatalf("seen %v, want %v", seen, delivered)
		}
		garbage := "garbage"
		if _, err := f.store.ListThreads(f.ctx, f.workspace, f.ann, ThreadListInput{Cursor: &garbage}); !errors.Is(err, Invalid("cursor")) {
			t.Fatalf("garbage: %v", err)
		}
	})
}
