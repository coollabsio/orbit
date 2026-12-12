package pages

// Docs search on the unified index `search_pages` (migration 20261202205014): titles, body text and row values of
// live pages the caller can see, and the comments on them. The newest `CAP` matches are ranked by BM25 / `ts_rank`
// (title 10x, values 2x body), then scored in tiers with their text; highlights and snippets come from the engine.

import (
	"context"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
	"github.com/coollabsio/orbit/server/internal/searchindex"
)

const (
	// searchBodyChars is the body text a result reads for its snippet and tier: one window of the body.
	searchBodyChars = 100_000
	// searchBodyOverlap is the text two windows share, so a word at a window's edge is whole in one of them.
	searchBodyOverlap = 200
	// searchBodyWindows is the most windows a result reads to find its match in a long body.
	searchBodyWindows = 20
	// searchRescore is the rows the index ranks for each kept result: the tiers may reorder them.
	searchRescore = 3
)

// PageCommentHit is a comment on a page that matched.
type PageCommentHit struct {
	CommentID id.ID   `json:"comment_id"`
	ThreadID  id.ID   `json:"thread_id"`
	PageID    id.ID   `json:"page_id"`
	PageTitle string  `json:"page_title"`
	PageIcon  *string `json:"page_icon"`
	AuthorID  id.ID   `json:"author_id"`
	// Snippet is the comment text around the match.
	Snippet           string      `json:"snippet"`
	SnippetHighlights []TextRange `json:"snippet_highlights"`
	CreatedAt         int64       `json:"created_at"`
}

// pushVisible appends: the page is live, the caller sees it, and it is not a row template.
func pushVisible(sql *db.SqlBuilder, workspaceID, actorID id.ID) {
	sql.Push(" AND pages.workspace_id = ").PushBind(workspaceID).
		Push(" AND pages.deleted_at IS NULL AND (pages.teamspace_id IS NOT NULL OR pages.owner_id = ").
		PushBind(actorID).Push(") AND " + NotTemplate)
}

// Search is full-text search over the titles, body text and row values of live pages the caller can see: every
// word must match (word forms too, the last word as a prefix); case and diacritics are ignored. Best match first.
func (s *Store) Search(ctx context.Context, workspaceID, actorID id.ID, query string) (Search, error) {
	parsed := searchtext.Parse(query, nil)
	filled, err := searchindex.Filled(ctx, s.db.Pool(), searchindex.Pages.Source)
	if err != nil {
		return Search{}, err
	}
	if !filled {
		return s.searchLegacy(ctx, workspaceID, actorID, query)
	}
	found, err := s.SearchPagesRanked(ctx, workspaceID, actorID, parsed, &searchindex.Filters{},
		searchtext.ModeAll, false, searchLimit)
	if err != nil {
		return Search{}, err
	}
	items := make([]SearchResult, 0, len(found.Items))
	for _, ranked := range found.Items {
		items = append(items, ranked.Item)
	}
	return Search{Items: items}, nil
}

// SearchPagesRanked is the pages matching query in mode, best first, at most limit. corrected scores them as
// results of a typo-corrected query. Before the index is filled: the older search (every word), and nothing for
// the looser modes. access.ErrNotFound when the caller is not a member.
func (s *Store) SearchPagesRanked(ctx context.Context, workspaceID, actorID id.ID, query searchtext.Query,
	filters *searchindex.Filters, mode searchtext.Mode, corrected bool, limit int) (searchindex.Found[SearchResult], error) {
	if filters == nil {
		filters = &searchindex.Filters{}
	}
	pool := s.db.Pool()
	if _, err := access.Require(ctx, pool, workspaceID, actorID); err != nil {
		return searchindex.Found[SearchResult]{}, err
	}
	filled, err := searchindex.Filled(ctx, pool, searchindex.Pages.Source)
	if err != nil {
		return searchindex.Found[SearchResult]{}, err
	}
	if !filled {
		// the older search applies no filter
		if mode != searchtext.ModeAll || corrected || !filters.IsEmpty() {
			return searchindex.Found[SearchResult]{}, nil
		}
		legacy, err := s.searchLegacy(ctx, workspaceID, actorID, query.Text)
		if err != nil {
			return searchindex.Found[SearchResult]{}, err
		}
		items := make([]searchindex.Ranked[SearchResult], 0, len(legacy.Items))
		for position, item := range legacy.Items {
			items = append(items, searchindex.Ranked[SearchResult]{
				Item:  item,
				Score: searchtext.Rank(query, item.Title, []string{item.Snippet}, false),
				Rank:  float64(position),
			})
		}
		return searchindex.Finish(items, len(items), limit), nil
	}
	backend := s.db.Backend()
	expression, ok := searchindex.Pages.Expression(backend, query, mode)
	if !ok {
		return searchindex.Found[SearchResult]{}, nil
	}
	candidates, err := searchindex.Pages.Candidates(ctx, pool, backend, workspaceID, expression)
	if err != nil {
		return searchindex.Found[SearchResult]{}, err
	}
	type rankedRow struct {
		rank      float64
		updatedAt int64
	}
	var (
		order []id.ID
		ranks map[id.ID]rankedRow
		total int64
	)
	for {
		sql := db.NewSqlBuilder("SELECT c.id AS id, c.rank AS rank, c.updated_at AS updated_at, " +
			"COUNT(*) OVER () AS total " +
			"FROM (SELECT pages.id AS id, pages.updated_at AS updated_at, ")
		searchindex.Pages.PushRank(sql, backend, expression)
		sql.Push(" AS rank FROM search_pages " +
			"JOIN page_search_rows ON page_search_rows.id = search_pages.rowid " +
			"JOIN pages ON pages.id = page_search_rows.page_id WHERE ")
		searchindex.Pages.PushMatch(sql, backend, workspaceID, expression, candidates)
		pushVisible(sql, workspaceID, actorID)
		filters.Push(sql, searchindex.Columns{Author: "pages.creator_id", Created: "pages.updated_at"})
		sql.Push(" ORDER BY search_pages.rowid DESC LIMIT " + strconv.Itoa(searchindex.CAP) +
			") c ORDER BY c.rank, c.updated_at DESC LIMIT ").PushBind(int64(limit * searchRescore))
		rows, err := pool.QueryContext(ctx, sql.SQL(), sql.Args()...)
		if err != nil {
			return searchindex.Found[SearchResult]{}, err
		}
		order, ranks, total = nil, map[id.ID]rankedRow{}, 0
		for rows.Next() {
			var (
				pageID id.ID
				row    rankedRow
			)
			if err := rows.Scan(&pageID, &row.rank, &row.updatedAt, &total); err != nil {
				rows.Close()
				return searchindex.Found[SearchResult]{}, err
			}
			order = append(order, pageID)
			ranks[pageID] = row
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return searchindex.Found[SearchResult]{}, err
		}
		if candidates.CutShort(int(total)) {
			candidates = searchindex.Candidates{Kind: searchindex.AllMatches}
			continue
		}
		break
	}
	if len(order) == 0 {
		return searchindex.Found[SearchResult]{}, nil
	}

	details := db.NewSqlBuilder("SELECT pages.id AS id, pages.parent_id AS parent_id, " +
		"pages.teamspace_id AS teamspace_id, pages.title AS title, pages.icon AS icon, " +
		"substr(pages.content_text, 1, " + strconv.Itoa(searchBodyChars) + ") AS body, " +
		"coalesce(pages.property_text, '') AS props, parent.title AS database_title FROM pages " +
		"LEFT JOIN pages AS parent ON parent.id = pages.parent_id AND parent.kind = 'database' " +
		"WHERE pages.id IN (")
	list := details.Separated(", ")
	for _, pageID := range order {
		list.PushBind(pageID)
	}
	details.Push(")")
	// checked again: the page may have moved to a private space since the ranked read
	pushVisible(details, workspaceID, actorID)
	rows, err := pool.QueryContext(ctx, details.SQL(), details.Args()...)
	if err != nil {
		return searchindex.Found[SearchResult]{}, err
	}
	type detail struct {
		id                    id.ID
		parentID, teamspaceID *id.ID
		title                 string
		icon, databaseTitle   *string
		body, props           string
	}
	var hits []detail
	for rows.Next() {
		var d detail
		if err := rows.Scan(&d.id, &d.parentID, &d.teamspaceID, &d.title, &d.icon, &d.body, &d.props,
			&d.databaseTitle); err != nil {
			rows.Close()
			return searchindex.Found[SearchResult]{}, err
		}
		hits = append(hits, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return searchindex.Found[SearchResult]{}, err
	}

	// A long body can hold its only match after the first window: read on to the window that has it.
	shifted := map[id.ID]bool{}
	for index := range hits {
		d := &hits[index]
		if utf8.RuneCountInString(d.body) < searchBodyChars || len(searchtext.Highlight(d.body, query)) > 0 {
			continue
		}
		window, found, err := s.matchWindow(ctx, d.id, query)
		if err != nil {
			return searchindex.Found[SearchResult]{}, err
		}
		if found {
			d.body = window
			shifted[d.id] = true
		}
	}

	// A row found by a value and not by its body shows that value, named by its property.
	var propertyHits []id.ID
	for _, d := range hits {
		if len(searchtext.Highlight(d.body, query)) == 0 && len(searchtext.Highlight(d.props, query)) > 0 {
			propertyHits = append(propertyHits, d.id)
		}
	}
	propertyLines, err := databases.RowSearchLines(ctx, s.db, workspaceID, actorID, propertyHits)
	if err != nil {
		return searchindex.Found[SearchResult]{}, ErrCorrupt
	}

	items := make([]searchindex.Ranked[SearchResult], 0, len(hits))
	for _, d := range hits {
		rank := ranks[d.id]
		snippetText, snippetRanges := searchtext.Snippet(d.body, query, snippetTokens)
		if shifted[d.id] && !strings.HasPrefix(snippetText, "…") {
			// the window starts inside the body: the snippet does too
			snippetText = "…" + snippetText
			for i := range snippetRanges {
				snippetRanges[i] = searchtext.Range{snippetRanges[i][0] + 1, snippetRanges[i][1] + 1}
			}
		}
		for _, line := range propertyLines[d.id] {
			ranges := searchtext.Highlight(line.Text, query)
			if len(ranges) == 0 {
				continue
			}
			prefix := line.Name + ": "
			shift := uint32(len(utf16.Encode([]rune(prefix))))
			snippetRanges = make([]searchtext.Range, len(ranges))
			for i, r := range ranges {
				snippetRanges[i] = searchtext.Range{r[0] + shift, r[1] + shift}
			}
			snippetText = prefix + line.Text
			break
		}
		items = append(items, searchindex.Ranked[SearchResult]{
			Score:     searchtext.Rank(query, d.title, []string{d.body, d.props}, corrected),
			Rank:      rank.rank,
			UpdatedAt: rank.updatedAt,
			Item: SearchResult{
				ID:                d.id,
				ParentID:          d.parentID,
				TeamspaceID:       d.teamspaceID,
				Private:           d.teamspaceID == nil,
				Title:             d.title,
				TitleHighlights:   searchindex.TextRanges(searchtext.Highlight(d.title, query)),
				Icon:              d.icon,
				Snippet:           snippetText,
				SnippetHighlights: searchindex.TextRanges(snippetRanges),
				DatabaseTitle:     d.databaseTitle,
			},
		})
	}
	return searchindex.Finish(items, int(total), limit), nil
}

// matchWindow reads the body of pageID after its first window, one window at a time, until a window holds a match
// of query (at most searchBodyWindows windows). found is false when none does.
func (s *Store) matchWindow(ctx context.Context, pageID id.ID, query searchtext.Query) (string, bool, error) {
	for window := 1; window < searchBodyWindows; window++ {
		start := window*(searchBodyChars-searchBodyOverlap) + 1
		var text string
		if err := s.db.Pool().QueryRowContext(ctx, "SELECT substr(content_text, $1, $2) FROM pages WHERE id = $3",
			int64(start), int64(searchBodyChars), pageID).Scan(&text); err != nil {
			return "", false, err
		}
		if len(searchtext.Highlight(text, query)) > 0 {
			return text, true, nil
		}
		if utf8.RuneCountInString(text) < searchBodyChars {
			break
		}
	}
	return "", false, nil
}

// SearchPageComments is the comments on live pages the caller can see that match query, best first.
// access.ErrNotFound when the caller is not a member.
func (s *Store) SearchPageComments(ctx context.Context, workspaceID, actorID id.ID, query searchtext.Query,
	filters *searchindex.Filters, mode searchtext.Mode, corrected bool, limit int) (searchindex.Found[PageCommentHit], error) {
	if filters == nil {
		filters = &searchindex.Filters{}
	}
	pool := s.db.Pool()
	if _, err := access.Require(ctx, pool, workspaceID, actorID); err != nil {
		return searchindex.Found[PageCommentHit]{}, err
	}
	filled, err := searchindex.Filled(ctx, pool, searchindex.PageComments.Source)
	if err != nil || !filled {
		return searchindex.Found[PageCommentHit]{}, err
	}
	backend := s.db.Backend()
	expression, ok := searchindex.PageComments.Expression(backend, query, mode)
	if !ok {
		return searchindex.Found[PageCommentHit]{}, nil
	}
	candidates, err := searchindex.PageComments.Candidates(ctx, pool, backend, workspaceID, expression)
	if err != nil {
		return searchindex.Found[PageCommentHit]{}, err
	}
	type commentRow struct {
		commentID, threadID, authorID, pageID id.ID
		body, pageTitle                       string
		pageIcon                              *string
		createdAt                             int64
		rank                                  float64
	}
	var (
		found []commentRow
		total int64
	)
	for {
		sql := db.NewSqlBuilder("SELECT c.comment_id, c.thread_id, c.author_id, c.body, c.created_at, c.page_id, " +
			"c.page_title, c.page_icon, c.rank, COUNT(*) OVER () AS total " +
			"FROM (SELECT page_comments.id AS comment_id, " +
			"page_comments.thread_id AS thread_id, page_comments.author_id AS author_id, " +
			"page_comments.body_text AS body, page_comments.created_at AS created_at, " +
			"pages.id AS page_id, pages.title AS page_title, pages.icon AS page_icon, ")
		searchindex.PageComments.PushRank(sql, backend, expression)
		sql.Push(" AS rank FROM search_page_comments " +
			"JOIN search_rows ON search_rows.id = search_page_comments.rowid AND search_rows.kind = 'page_comment' " +
			"JOIN page_comments ON page_comments.id = search_rows.item_id " +
			"JOIN pages ON pages.id = page_comments.page_id WHERE ")
		searchindex.PageComments.PushMatch(sql, backend, workspaceID, expression, candidates)
		sql.Push(" AND page_comments.deleted_at IS NULL")
		pushVisible(sql, workspaceID, actorID)
		filters.Push(sql, searchindex.Columns{Author: "page_comments.author_id", Created: "page_comments.created_at"})
		sql.Push(" ORDER BY search_page_comments.rowid DESC LIMIT " + strconv.Itoa(searchindex.CAP) +
			") c ORDER BY c.rank, c.created_at DESC LIMIT ").PushBind(int64(limit * searchRescore))
		rows, err := pool.QueryContext(ctx, sql.SQL(), sql.Args()...)
		if err != nil {
			return searchindex.Found[PageCommentHit]{}, err
		}
		found, total = nil, 0
		for rows.Next() {
			var r commentRow
			if err := rows.Scan(&r.commentID, &r.threadID, &r.authorID, &r.body, &r.createdAt, &r.pageID,
				&r.pageTitle, &r.pageIcon, &r.rank, &total); err != nil {
				rows.Close()
				return searchindex.Found[PageCommentHit]{}, err
			}
			found = append(found, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return searchindex.Found[PageCommentHit]{}, err
		}
		if candidates.CutShort(int(total)) {
			candidates = searchindex.Candidates{Kind: searchindex.AllMatches}
			continue
		}
		break
	}
	items := make([]searchindex.Ranked[PageCommentHit], 0, len(found))
	for _, r := range found {
		snippetText, ranges := searchtext.Snippet(r.body, query, snippetTokens)
		items = append(items, searchindex.Ranked[PageCommentHit]{
			Score:     searchtext.Rank(query, "", []string{r.body}, corrected),
			Rank:      r.rank,
			UpdatedAt: r.createdAt,
			Item: PageCommentHit{
				CommentID:         r.commentID,
				ThreadID:          r.threadID,
				PageID:            r.pageID,
				PageTitle:         r.pageTitle,
				PageIcon:          r.pageIcon,
				AuthorID:          r.authorID,
				Snippet:           snippetText,
				SnippetHighlights: searchindex.TextRanges(ranges),
				CreatedAt:         r.createdAt,
			},
		})
	}
	return searchindex.Finish(items, int(total), limit), nil
}
