package pages_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
	"github.com/coollabsio/orbit/server/internal/searchindex"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// Store-level tests of docs search on the unified index (search_ranked.go).

func titles[T any](found searchindex.Found[T], title func(T) string) []string {
	out := []string{}
	for _, ranked := range found.Items {
		out = append(out, title(ranked.Item))
	}
	return out
}

func pageTitle(hit pages.SearchResult) string { return hit.Title }

// comment adds a thread with one comment by author on page.
func (f *fixture) comment(t *testing.T, page object, author id.ID, text string, createdAt int64) id.ID {
	t.Helper()
	threadID, commentID := id.New(), id.New()
	pageID := page["id"].(string)
	f.age("INSERT INTO page_threads (id, workspace_id, page_id, created_by, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $5)", threadID, f.workspaceID, pageID, author, createdAt)
	f.age("INSERT INTO page_comments (id, workspace_id, page_id, thread_id, author_id, body_text, created_at, "+
		"updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $7)", commentID, f.workspaceID, pageID, threadID, author,
		text, createdAt)
	return commentID
}

func TestSearchPagesRankedRanksTitlesFirstAndHidesWhatTheCallerCannotSee(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		ctx := context.Background()
		store := pages.NewStore(f.database)
		body := f.owner.must(201, "POST", f.base, `{"title":"Notes"}`)
		f.owner.must(200, "PATCH", f.page(body), `{"expected_version":0,"content":`+paragraph("the launch plan is ready")+`}`)
		titled := f.owner.must(201, "POST", f.base, `{"title":"Launch über alles"}`)
		f.owner.must(201, "POST", f.base, `{"title":"Launch secret","private":true}`)
		trashed := f.owner.must(201, "POST", f.base, `{"title":"Launch trashed"}`)
		f.owner.must(204, "DELETE", f.page(trashed)+"?expected_version=0", "")

		query := searchtext.Parse("laun", nil)
		found, err := store.SearchPagesRanked(ctx, f.workspaceID, f.memberID, query, nil, searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if got := titles(found, pageTitle); len(got) != 2 || got[0] != "Launch über alles" || got[1] != "Notes" {
			t.Fatalf("member: %v", got)
		}
		if found.Total != 2 || found.Capped {
			t.Fatalf("total: %+v", found)
		}
		first := found.Items[0].Item
		if first.ID.String() != titled["id"] || len(first.TitleHighlights) != 1 || first.TitleHighlights[0].End != 6 ||
			first.Private || first.TeamspaceID == nil {
			t.Fatalf("title hit: %+v", first)
		}
		second := found.Items[1].Item
		if second.Snippet != "the launch plan is ready" || len(second.SnippetHighlights) != 1 ||
			second.SnippetHighlights[0] != (pages.TextRange{Start: 4, End: 10}) || len(second.TitleHighlights) != 0 {
			t.Fatalf("body hit: %+v", second)
		}
		if found.Items[0].Score.Compare(found.Items[1].Score) > 0 {
			t.Fatalf("scores: %+v", found.Items)
		}

		// The owner sees the private page; diacritics fold; the limit keeps the best.
		found, err = store.SearchPagesRanked(ctx, f.workspaceID, f.ownerID, query, nil, searchtext.ModeAll, false, 10)
		if err != nil || len(found.Items) != 3 {
			t.Fatalf("owner: %v %v", titles(found, pageTitle), err)
		}
		found, err = store.SearchPagesRanked(ctx, f.workspaceID, f.memberID, searchtext.Parse("uber", nil), nil,
			searchtext.ModeAll, false, 10)
		if err != nil || len(found.Items) != 1 || found.Items[0].Item.TitleHighlights[0] != (pages.TextRange{Start: 7, End: 11}) {
			t.Fatalf("diacritics: %+v %v", found, err)
		}
		found, err = store.SearchPagesRanked(ctx, f.workspaceID, f.memberID, query, nil, searchtext.ModeAll, false, 1)
		if err != nil || len(found.Items) != 1 || found.Total != 2 {
			t.Fatalf("limit: %+v %v", found, err)
		}

		// Every word (ModeAll) or any word (ModeAny).
		both := searchtext.Parse("launch ready", nil)
		found, err = store.SearchPagesRanked(ctx, f.workspaceID, f.memberID, both, nil, searchtext.ModeAll, false, 10)
		if got := titles(found, pageTitle); err != nil || len(got) != 1 || got[0] != "Notes" {
			t.Fatalf("all: %v %v", got, err)
		}
		found, err = store.SearchPagesRanked(ctx, f.workspaceID, f.memberID, both, nil, searchtext.ModeAny, false, 10)
		if err != nil || len(found.Items) != 2 || found.Items[0].Item.Title != "Notes" {
			t.Fatalf("any: %v %v", titles(found, pageTitle), err)
		}

		// from: is the creator.
		filters := &searchindex.Filters{Authors: []id.ID{f.memberID}}
		found, err = store.SearchPagesRanked(ctx, f.workspaceID, f.ownerID, query, filters, searchtext.ModeAll, false, 10)
		if err != nil || len(found.Items) != 0 {
			t.Fatalf("from member: %v %v", titles(found, pageTitle), err)
		}
		filters = &searchindex.Filters{Authors: []id.ID{f.ownerID}}
		found, err = store.SearchPagesRanked(ctx, f.workspaceID, f.memberID, query, filters, searchtext.ModeAll, false, 10)
		if err != nil || len(found.Items) != 2 {
			t.Fatalf("from owner: %v %v", titles(found, pageTitle), err)
		}

		// A query without words finds nothing; a stranger is not a member.
		found, err = store.SearchPagesRanked(ctx, f.workspaceID, f.memberID, searchtext.Parse(`" *`, nil), nil,
			searchtext.ModeAll, false, 10)
		if err != nil || len(found.Items) != 0 {
			t.Fatalf("blank: %+v %v", found, err)
		}
		stranger := testdb.User(t, f.database, "stranger@example.com")
		if _, err := store.SearchPagesRanked(ctx, f.workspaceID, stranger, query, nil, searchtext.ModeAll, false,
			10); !errors.Is(err, access.ErrNotFound) {
			t.Fatalf("stranger: %v", err)
		}
	})
}

func TestPageSearchUsesTheOlderIndexUntilTheUnifiedOneIsFilled(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		ctx := context.Background()
		store := pages.NewStore(f.database)
		f.owner.must(201, "POST", f.base, `{"title":"Roadmap draft"}`)
		f.age("UPDATE search_fill SET done = 0 WHERE source = 'pages'")
		query := searchtext.Parse("roadm", nil)
		found, err := store.SearchPagesRanked(ctx, f.workspaceID, f.memberID, query, nil, searchtext.ModeAll, false, 10)
		if got := titles(found, pageTitle); err != nil || len(got) != 1 || got[0] != "Roadmap draft" {
			t.Fatalf("legacy: %v %v", got, err)
		}
		// The older search applies no filter and has no looser mode.
		for name, call := range map[string]func() (searchindex.Found[pages.SearchResult], error){
			"any": func() (searchindex.Found[pages.SearchResult], error) {
				return store.SearchPagesRanked(ctx, f.workspaceID, f.memberID, query, nil, searchtext.ModeAny, false, 10)
			},
			"corrected": func() (searchindex.Found[pages.SearchResult], error) {
				return store.SearchPagesRanked(ctx, f.workspaceID, f.memberID, query, nil, searchtext.ModeAll, true, 10)
			},
			"filtered": func() (searchindex.Found[pages.SearchResult], error) {
				return store.SearchPagesRanked(ctx, f.workspaceID, f.memberID, query,
					&searchindex.Filters{Authors: []id.ID{f.ownerID}}, searchtext.ModeAll, false, 10)
			},
		} {
			if found, err := call(); err != nil || len(found.Items) != 0 {
				t.Fatalf("%s: %+v %v", name, found, err)
			}
		}
		result, err := store.Search(ctx, f.workspaceID, f.memberID, "roadm")
		if err != nil || len(result.Items) != 1 {
			t.Fatalf("public legacy: %+v %v", result, err)
		}
		f.age("UPDATE search_fill SET done = 1 WHERE source = 'pages'")
		result, err = store.Search(ctx, f.workspaceID, f.memberID, "roadm")
		if err != nil || len(result.Items) != 1 || result.Items[0].Title != "Roadmap draft" {
			t.Fatalf("public unified: %+v %v", result, err)
		}
		result, err = store.Search(ctx, f.workspaceID, f.memberID, "nothing")
		if err != nil || result.Items == nil || len(result.Items) != 0 {
			t.Fatalf("public none: %+v %v", result, err)
		}
	})
}

func TestSearchPageCommentsFindsLiveCommentsOnVisiblePages(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		ctx := context.Background()
		store := pages.NewStore(f.database)
		shared := f.owner.must(201, "POST", f.base, `{"title":"Spec"}`)
		private := f.owner.must(201, "POST", f.base, `{"title":"Diary","private":true}`)
		older := f.comment(t, shared, f.memberID, "we should ship the migration first", 1_000)
		newer := f.comment(t, shared, f.ownerID, "the migration is done", 2_000)
		f.comment(t, private, f.ownerID, "migration notes", 3_000)
		deleted := f.comment(t, shared, f.ownerID, "migration rollback", 4_000)
		f.age("UPDATE page_comments SET deleted_at = 5000 WHERE id = $1", deleted)

		query := searchtext.Parse("migration", nil)
		found, err := store.SearchPageComments(ctx, f.workspaceID, f.memberID, query, nil, searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(found.Items) != 2 || found.Total != 2 {
			t.Fatalf("member: %+v", found)
		}
		got := map[id.ID]pages.PageCommentHit{}
		for _, ranked := range found.Items {
			got[ranked.Item.CommentID] = ranked.Item
		}
		hit, ok := got[older]
		if !ok || hit.PageID.String() != shared["id"] || hit.PageTitle != "Spec" || hit.PageIcon != nil ||
			hit.AuthorID != f.memberID || hit.CreatedAt != 1_000 || hit.Snippet != "we should ship the migration first" ||
			len(hit.SnippetHighlights) != 1 || hit.SnippetHighlights[0] != (pages.TextRange{Start: 19, End: 28}) {
			t.Fatalf("older: %+v", hit)
		}
		if _, ok := got[newer]; !ok {
			t.Fatalf("newer: %+v", found)
		}

		// The owner sees the private page's comment; from: is the comment's author; after: its creation.
		found, err = store.SearchPageComments(ctx, f.workspaceID, f.ownerID, query, nil, searchtext.ModeAll, false, 10)
		if err != nil || len(found.Items) != 3 {
			t.Fatalf("owner: %+v %v", found, err)
		}
		found, err = store.SearchPageComments(ctx, f.workspaceID, f.ownerID, query,
			&searchindex.Filters{Authors: []id.ID{f.memberID}}, searchtext.ModeAll, false, 10)
		if err != nil || len(found.Items) != 1 || found.Items[0].Item.CommentID != older {
			t.Fatalf("from: %+v %v", found, err)
		}
		after := int64(1_500)
		found, err = store.SearchPageComments(ctx, f.workspaceID, f.memberID, query,
			&searchindex.Filters{After: &after}, searchtext.ModeAll, false, 10)
		if err != nil || len(found.Items) != 1 || found.Items[0].Item.CommentID != newer {
			t.Fatalf("after: %+v %v", found, err)
		}

		// A trashed page hides its comments; before the index is filled there are none.
		f.owner.must(204, "DELETE", f.page(shared)+"?expected_version=0", "")
		found, err = store.SearchPageComments(ctx, f.workspaceID, f.memberID, query, nil, searchtext.ModeAll, false, 10)
		if err != nil || len(found.Items) != 0 {
			t.Fatalf("trashed: %+v %v", found, err)
		}
		f.age("UPDATE search_fill SET done = 0 WHERE source = 'page_comments'")
		found, err = store.SearchPageComments(ctx, f.workspaceID, f.ownerID, query, nil, searchtext.ModeAll, false, 10)
		if err != nil || len(found.Items) != 0 {
			t.Fatalf("not filled: %+v %v", found, err)
		}
		stranger := testdb.User(t, f.database, "stranger@example.com")
		if _, err := store.SearchPageComments(ctx, f.workspaceID, stranger, query, nil, searchtext.ModeAll, false,
			10); !errors.Is(err, access.ErrNotFound) {
			t.Fatalf("stranger: %v", err)
		}
	})
}

func TestSearchPagesRankedShowsAMatchAfterTheFirstWindowOfALongBody(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		page := f.owner.must(201, "POST", f.base, `{"title":"Long notes"}`)
		// 150,000 characters before the only match: past the first window of the body
		text := strings.Repeat("filler ", 150_000/7) + "the zeppelin lands"
		f.owner.must(200, "PATCH", f.page(page), `{"expected_version":0,"content":`+paragraph(text)+`}`)

		found, err := pages.NewStore(f.database).SearchPagesRanked(context.Background(), f.workspaceID, f.memberID,
			searchtext.Parse("zeppelin", nil), nil, searchtext.ModeAll, false, 10)
		if err != nil || len(found.Items) != 1 {
			t.Fatalf("found: %+v %v", found, err)
		}
		hit := found.Items[0].Item
		if len(hit.SnippetHighlights) != 1 || !strings.HasPrefix(hit.Snippet, "…") {
			t.Fatalf("snippet: %q %+v", hit.Snippet, hit.SnippetHighlights)
		}
		marked := utf16.Encode([]rune(hit.Snippet))[hit.SnippetHighlights[0].Start:hit.SnippetHighlights[0].End]
		if got := string(utf16.Decode(marked)); got != "zeppelin" {
			t.Fatalf("highlight: %q in %q", got, hit.Snippet)
		}
	})
}
