package mailstore

// Store-level tests of mail in unified search (⌘K): the search_mail row IndexThread writes, the ranked and
// relevant searches, and threads by id. The fixture is rtSetup's.

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
	"github.com/coollabsio/orbit/server/internal/searchindex"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// unifiedRows is the row_ids of threads whose search_mail row matches word in the fixture's workspace.
func (f *rtFixture) unifiedRows(word string) []int64 { return f.unifiedRowsIn(f.workspace, word) }

// unifiedRowsIn is the row_ids of threads whose search_mail row matches word in workspace.
func (f *rtFixture) unifiedRowsIn(workspace id.ID, word string) []int64 {
	f.t.Helper()
	query := searchtext.Parse(word, nil)
	rows := []int64{}
	var sql string
	var expression string
	if f.database.Backend() == db.Postgres {
		expression, _ = searchtext.TSQuery(query, searchtext.ModeAll)
		sql = "SELECT rowid FROM search_mail WHERE workspace_id = $1 " +
			"AND search_vector @@ to_tsquery('orbit_search', $2) ORDER BY rowid"
	} else {
		expression, _ = searchtext.FTS5(query, searchtext.ModeAll, searchindex.Mail.Columns)
		expression = searchtext.FTS5InWorkspace(workspace.String(), expression)
		sql = "SELECT rowid FROM search_mail WHERE $1 <> '' AND search_mail MATCH $2 ORDER BY rowid"
	}
	result, err := f.database.Pool().QueryContext(f.ctx, sql, workspace.String(), expression)
	if err != nil {
		f.t.Fatal(err)
	}
	defer result.Close()
	for result.Next() {
		var row int64
		if err := result.Scan(&row); err != nil {
			f.t.Fatal(err)
		}
		rows = append(rows, row)
	}
	return rows
}

func (f *rtFixture) rowOf(thread id.ID) int64 {
	f.t.Helper()
	return f.count("SELECT row_id FROM mail_threads WHERE id = $1", thread)
}

func (f *rtFixture) ranked(user id.ID, q string, filters *searchindex.Filters, mode searchtext.Mode,
	corrected bool, limit int) []string {
	f.t.Helper()
	found, err := f.store.SearchThreadsRanked(f.ctx, f.workspace, user, searchtext.Parse(q, nil), filters, mode,
		corrected, limit)
	if err != nil {
		f.t.Fatalf("ranked %q: %v", q, err)
	}
	out := []string{}
	for _, item := range found.Items {
		out = append(out, item.Item.ID.String())
	}
	return out
}

func TestUnifiedSearchIndexThreadWritesSearchMailAndDeleteRemovesIt(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rtSetup(t, database)
		thread := f.shared(rtMail("Quentin Zed <quentin@sender.test>", "i1", "Harvest plan", "Bring the tractor."))
		row := f.rowOf(thread)
		for _, word := range []string{"harvest", "quentin", "sender", "tractor", "tractors"} {
			if got := f.unifiedRows(word); !slices.Equal(got, []int64{row}) {
				t.Fatalf("%q: %v", word, got)
			}
		}
		// A reply re-indexes the thread: one row, with the new text.
		f.shared([]byte("From: Quentin Zed <quentin@sender.test>\r\nTo: team@one.test\r\nSubject: Re: Harvest plan\r\n" +
			"Message-ID: <i2@sender.test>\r\nIn-Reply-To: <i1@sender.test>\r\nReferences: <i1@sender.test>\r\n\r\n" +
			"Also the combine.\r\n"))
		if got := f.unifiedRows("combine"); !slices.Equal(got, []int64{row}) {
			t.Fatalf("reply: %v", got)
		}
		if got := f.unifiedRows("harvest"); !slices.Equal(got, []int64{row}) {
			t.Fatalf("one row per thread: %v", got)
		}
		// Another workspace's search never sees it (SQLite: the ws token; Postgres: workspace_id).
		other := testdb.Workspace(t, database, f.owner, "Other")
		if got := f.unifiedRowsIn(other, "harvest"); len(got) != 0 {
			t.Fatalf("other workspace: %v", got)
		}
		f.exec("DELETE FROM mail_thread_labels WHERE thread_id = $1", thread)
		f.exec("DELETE FROM mail_thread_user_state WHERE thread_id = $1", thread)
		f.exec("DELETE FROM mail_thread_messages WHERE thread_id = $1", thread)
		f.exec("DELETE FROM mail_threads WHERE id = $1", thread)
		if got := f.unifiedRows("harvest"); len(got) != 0 {
			t.Fatalf("deleted thread keeps its row: %v", got)
		}
	})
}

func TestUnifiedSearchRankedPutsSubjectFirstAndAppliesFiltersAndAccess(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rtSetup(t, database)
		subject := f.shared(rtMail("Ann Sender <ann@sender.test>", "r1", "Quarterly budget", "See inside."))
		body := f.shared(rtMail("Bob <bob@else.test>", "r2", "Lunch", "The budget is tight."))
		hidden := f.rtDeliver(f.privateAddress, rtMail("Ann Sender <ann@sender.test>", "r3", "Budget again",
			"Hidden."), mail.DmarcVerdictPass)
		// The subject match is first though the body match is newer.
		if got := f.ranked(f.ann, "budget", nil, searchtext.ModeAll, false, 10); !slices.Equal(got,
			[]string{subject.String(), body.String()}) {
			t.Fatalf("ann: %v", got)
		}
		if got := f.ranked(f.owner, "budget", nil, searchtext.ModeAll, false, 10); len(got) != 3 ||
			!slices.Contains(got, hidden.String()) {
			t.Fatalf("owner: %v", got)
		}
		// Word forms match in the unified index.
		if got := f.ranked(f.ann, "budgets", nil, searchtext.ModeAll, false, 10); len(got) != 2 {
			t.Fatalf("word forms: %v", got)
		}
		// Any word, in ModeAny.
		if got := f.ranked(f.ann, "quarterly lunch", nil, searchtext.ModeAny, false, 10); len(got) != 2 {
			t.Fatalf("any: %v", got)
		}
		if got := f.ranked(f.ann, "quarterly lunch", nil, searchtext.ModeAll, false, 10); len(got) != 0 {
			t.Fatalf("all: %v", got)
		}
		from := "bob@else"
		filters := &searchindex.Filters{Mail: searchindex.MailFilter{From: &from}}
		if got := f.ranked(f.ann, "budget", filters, searchtext.ModeAll, false, 10); !slices.Equal(got,
			[]string{body.String()}) {
			t.Fatalf("from: %v", got)
		}
		trash := "trash"
		filters = &searchindex.Filters{Mail: searchindex.MailFilter{Folder: &trash}}
		if got := f.ranked(f.ann, "budget", filters, searchtext.ModeAll, false, 10); len(got) != 0 {
			t.Fatalf("in:trash: %v", got)
		}
		bad := "nowhere"
		filters = &searchindex.Filters{Mail: searchindex.MailFilter{Folder: &bad}}
		if got := f.ranked(f.ann, "budget", filters, searchtext.ModeAll, false, 10); len(got) != 0 {
			t.Fatalf("unknown folder: %v", got)
		}
		// Corrected words match as given, not the typed text they replace.
		typo := searchtext.Parse("budgte", nil)
		corrected := typo.WithTerms([]searchtext.Term{{Parts: []string{"budget"}}})
		found, err := f.store.SearchThreadsRanked(f.ctx, f.workspace, f.ann, corrected, nil, searchtext.ModeAll,
			true, 10)
		if err != nil || len(found.Items) != 2 {
			t.Fatalf("corrected: %+v %v", found, err)
		}
		// The limit keeps the best; the total counts the matches read.
		found, err = f.store.SearchThreadsRanked(f.ctx, f.workspace, f.ann, searchtext.Parse("budget", nil), nil,
			searchtext.ModeAll, false, 1)
		if err != nil || len(found.Items) != 1 || found.Items[0].Item.ID != subject || found.Total != 2 ||
			found.Capped {
			t.Fatalf("limit: %+v %v", found, err)
		}
		// Bob reads no mailbox; an outsider of the workspace is not found.
		if got := f.ranked(f.bob, "budget", nil, searchtext.ModeAll, false, 10); len(got) != 0 {
			t.Fatalf("bob: %v", got)
		}
		if _, err := f.store.SearchThreadsRanked(f.ctx, f.workspace, id.New(), searchtext.Parse("budget", nil), nil,
			searchtext.ModeAll, false, 10); !errors.Is(err, ErrNotFound) {
			t.Fatalf("outsider: %v", err)
		}
		// Before the index is filled, only the strict mode searches (in mail_search, without word forms).
		f.exec("UPDATE search_fill SET done = 0 WHERE source = 'mail'")
		if got := f.ranked(f.ann, "budget", nil, searchtext.ModeAny, false, 10); len(got) != 0 {
			t.Fatalf("not filled, any: %v", got)
		}
		if got := f.ranked(f.ann, "budget", nil, searchtext.ModeAll, true, 10); len(got) != 0 {
			t.Fatalf("not filled, corrected: %v", got)
		}
		if got := f.ranked(f.ann, "budget", nil, searchtext.ModeAll, false, 10); len(got) != 2 {
			t.Fatalf("not filled, strict: %v", got)
		}
		if got := f.search(f.ann, "budget"); len(got) != 2 {
			t.Fatalf("not filled, search box: %v", got)
		}
	})
}

func TestUnifiedSearchRankedReadsCandidatesBeyondTheDisplayLimit(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rtSetup(t, database)
		// the oldest thread holds the word in its subject; sixteen newer ones only in their text
		subject := f.shared(rtMail("Ann <ann@sender.test>", "c0", "Budget", "See inside."))
		for i := range 16 {
			f.shared(rtMail("Bob <bob@else.test>", fmt.Sprintf("c%d", i+1), fmt.Sprintf("Note %d", i+1),
				"The budget is tight."))
		}
		found, err := f.store.SearchThreadsRanked(f.ctx, f.workspace, f.ann, searchtext.Parse("budget", nil), nil,
			searchtext.ModeAll, false, 5)
		if err != nil || len(found.Items) != 5 || found.Items[0].Item.ID != subject || found.Total != 17 {
			t.Fatalf("subject match first: %+v %v", found, err)
		}
	})
}

func TestUnifiedSearchRelevantPutsSubjectMatchesFirstWithoutCursor(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rtSetup(t, database)
		subject := f.shared(rtMail("Ann <ann@sender.test>", "v1", "Invoice 7", "Attached."))
		body := f.shared(rtMail("Bob <bob@else.test>", "v2", "Hello", "About the invoice."))
		if got := f.search(f.ann, "invoice"); !slices.Equal(got, []string{body.String(), subject.String()}) {
			t.Fatalf("newest first: %v", got)
		}
		limit := 1
		page, err := f.store.SearchThreadsRelevant(f.ctx, f.workspace, f.ann, ParseQuery("invoice"), &limit)
		if err != nil || page.Cursor != nil || !slices.Equal(rtIDs(page), []string{subject.String()}) {
			t.Fatalf("relevant: %v %+v", err, page)
		}
		page, err = f.store.SearchThreadsRelevant(f.ctx, f.workspace, f.ann, ParseQuery("invoice"), nil)
		if err != nil || !slices.Equal(rtIDs(page), []string{subject.String(), body.String()}) {
			t.Fatalf("relevant: %v %+v", err, page)
		}
		bad := 0
		if _, err := f.store.SearchThreadsRelevant(f.ctx, f.workspace, f.ann, ParseQuery("invoice"),
			&bad); err == nil {
			t.Fatal("limit 0 is refused")
		}
		page, err = f.store.SearchThreadsRelevant(f.ctx, f.workspace, f.ann, ParseQuery(""), nil)
		if err != nil || page.Items == nil || len(page.Items) != 0 {
			t.Fatalf("empty: %v %+v", err, page)
		}
	})
}

func TestUnifiedSearchThreadsByIDsKeepsWhatTheCallerReads(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rtSetup(t, database)
		older := f.shared(rtMail("Ann <ann@sender.test>", "b1", "First", "One."))
		newer := f.shared(rtMail("Ann <ann@sender.test>", "b2", "Second", "Two."))
		hidden := f.rtDeliver(f.privateAddress, rtMail("Ann <ann@sender.test>", "b3", "Private", "Three."),
			mail.DmarcVerdictPass)
		f.change(f.ann, older, ThreadChange{Folder: rtFolder(MailFolderTrash)})
		threads, err := f.store.ThreadsByIDs(f.ctx, f.workspace, f.ann, []id.ID{older, hidden, newer, id.New()})
		if err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, thread := range threads {
			got = append(got, thread.ID.String())
		}
		if !slices.Equal(got, []string{newer.String(), older.String()}) {
			t.Fatalf("ann: %v", got)
		}
		if threads, err := f.store.ThreadsByIDs(f.ctx, f.workspace, f.ann, nil); err != nil || threads == nil ||
			len(threads) != 0 {
			t.Fatalf("no ids: %v %v", threads, err)
		}
		if _, err := f.store.ThreadsByIDs(f.ctx, f.workspace, id.New(), []id.ID{newer}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("outsider: %v", err)
		}
	})
}

func TestUnifiedSearchRankedCountsEveryMatchWithinCap(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rtSetup(t, database)
		for _, key := range []string{"m1", "m2", "m3", "m4"} {
			f.shared(rtMail("Ann Sender <ann@sender.test>", key, "Budget "+key, "See inside."))
		}
		// a small limit still counts every match within CAP, not the rows it ranks
		found, err := f.store.SearchThreadsRanked(f.ctx, f.workspace, f.ann, searchtext.Parse("budget", nil), nil,
			searchtext.ModeAll, false, 1)
		if err != nil || len(found.Items) != 1 || found.Total != 4 || found.Capped {
			t.Fatalf("partial: %+v %v", found, err)
		}
	})
}
