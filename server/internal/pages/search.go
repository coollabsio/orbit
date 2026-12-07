package pages

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// searchLegacy is the search of `page_search` (FTS5 on SQLite, tsvector on Postgres; migrations 0027 and 0090),
// until the unified index is filled (see search_ranked.go): every word must match (the last one as a prefix);
// case and diacritics are ignored. Ranked by BM25 with title matches weighted 10x and property values 2x body
// matches.
func (s *Store) searchLegacy(ctx context.Context, workspaceID, actorID id.ID, query string) (Search, error) {
	if _, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return Search{}, err
	}
	postgres := s.db.Backend() == db.Postgres
	expression, ok := FTSQuery(query)
	if postgres {
		expression, ok = PGTSQuery(query)
	}
	if !ok {
		return Search{Items: []SearchResult{}}, nil
	}
	var sqlText string
	if postgres {
		sqlText = "SELECT pages.id AS id, pages.parent_id AS parent_id, pages.teamspace_id AS teamspace_id, " +
			"pages.title AS title, pages.icon AS icon, " +
			"ts_headline('orbit_search', page_search.title, q.query, " +
			"'HighlightAll=true, StartSel=' || chr(2) || ', StopSel=' || chr(3)) AS marked_title, " +
			"ts_headline('orbit_search', page_search.body, q.query, " +
			// pgx lets Postgres infer text from the concatenation, hence the casts.
			"'MaxWords=' || CAST($1 AS BIGINT) || ', MinWords=' || greatest(CAST($1 AS BIGINT) / 2, 1) " +
			"|| ', ShortWord=0, StartSel=' || chr(2) || ', StopSel=' || chr(3)) AS marked_snippet, " +
			"page_search.body AS body, " +
			"ts_headline('orbit_search', coalesce(page_search.props, ''), q.query, " +
			"'HighlightAll=true, StartSel=' || chr(2) || ', StopSel=' || chr(3)) AS marked_props, " +
			"parent.title AS database_title " +
			"FROM page_search " +
			"CROSS JOIN LATERAL (SELECT to_tsquery('orbit_search', $2) AS query) AS q " +
			"JOIN page_search_rows ON page_search_rows.id = page_search.rowid " +
			"JOIN pages ON pages.id = page_search_rows.page_id " +
			"LEFT JOIN pages AS parent ON parent.id = pages.parent_id AND parent.kind = 'database' " +
			"WHERE page_search.search_vector @@ q.query " +
			"AND pages.workspace_id = $3 AND pages.deleted_at IS NULL AND " + Visible(4) + " AND " + NotTemplate + " " +
			"ORDER BY ts_rank('{0, 0.2, 0.1, 1}', page_search.search_vector, q.query) DESC, " +
			"pages.updated_at DESC, pages.id DESC LIMIT $5"
	} else {
		sqlText = "SELECT pages.id AS id, pages.parent_id AS parent_id, pages.teamspace_id AS teamspace_id, " +
			"pages.title AS title, pages.icon AS icon, " +
			"highlight(page_search, 0, char(2), char(3)) AS marked_title, " +
			"snippet(page_search, 1, char(2), char(3), '…', $1) AS marked_snippet, " +
			"'' AS body, " +
			"highlight(page_search, 2, char(2), char(3)) AS marked_props, " +
			"parent.title AS database_title " +
			"FROM page_search " +
			"JOIN page_search_rows ON page_search_rows.id = page_search.rowid " +
			"JOIN pages ON pages.id = page_search_rows.page_id " +
			"LEFT JOIN pages AS parent ON parent.id = pages.parent_id AND parent.kind = 'database' " +
			"WHERE page_search MATCH $2 AND pages.workspace_id = $3 AND pages.deleted_at IS NULL " +
			"AND " + Visible(4) + " AND " + NotTemplate + " " +
			"ORDER BY bm25(page_search, 10.0, 1.0, 2.0), pages.updated_at DESC, pages.id DESC LIMIT $5"
	}
	rows, err := s.db.Pool().QueryContext(ctx, sqlText, int64(snippetTokens), expression, workspaceID, actorID,
		int64(searchLimit))
	if err != nil {
		return Search{}, err
	}
	type hit struct {
		id                               id.ID
		parentID, teamspaceID            *id.ID
		title                            string
		icon, databaseTitle              *string
		markedTitle, markedSnippet, body string
		markedProps                      *string
	}
	var hits []hit
	for rows.Next() {
		var h hit
		if err := rows.Scan(&h.id, &h.parentID, &h.teamspaceID, &h.title, &h.icon, &h.markedTitle, &h.markedSnippet,
			&h.body, &h.markedProps, &h.databaseTitle); err != nil {
			rows.Close()
			return Search{}, err
		}
		hits = append(hits, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Search{}, err
	}
	// A row found by a value and not by its body shows that value, named by its property.
	var propertyHits []id.ID
	for _, h := range hits {
		props := ""
		if h.markedProps != nil {
			props = *h.markedProps
		}
		if !strings.ContainsRune(h.markedSnippet, markOpen) && strings.ContainsRune(props, markOpen) {
			propertyHits = append(propertyHits, h.id)
		}
	}
	propertyLines, err := databases.RowSearchLines(ctx, s.db, propertyHits)
	if err != nil {
		return Search{}, ErrCorrupt
	}
	items := make([]SearchResult, 0, len(hits))
	for _, h := range hits {
		markedTitle, titleHighlights := SplitMarks(h.markedTitle)
		markedSnippet := h.markedSnippet
		if postgres {
			markedSnippet = withEllipses(markedSnippet, h.body)
		}
		snippet, snippetHighlights := SplitMarks(markedSnippet)
		if lines, ok := propertyLines[h.id]; ok {
			props := ""
			if h.markedProps != nil {
				props = *h.markedProps
			}
			if value, ranges, ok := propertySnippet(props, lines); ok {
				snippet, snippetHighlights = value, ranges
			}
		}
		// The index copy drops the marker characters; its ranges only fit an equal title.
		if markedTitle != h.title {
			titleHighlights = []TextRange{}
		}
		items = append(items, SearchResult{ID: h.id, ParentID: h.parentID, TeamspaceID: h.teamspaceID,
			Private: h.teamspaceID == nil, Title: h.title, Icon: h.icon, Snippet: snippet,
			SnippetHighlights: snippetHighlights, TitleHighlights: titleHighlights, DatabaseTitle: h.databaseTitle})
	}
	return Search{Items: items}, nil
}

// FTSQuery builds an FTS5 query from user input without exposing FTS syntax: every whitespace-separated word
// becomes a quoted string, words without a letter or digit are dropped, the last word matches as a prefix, and
// all words must match. false when nothing is searchable (fts_query).
func FTSQuery(input string) (string, bool) {
	var terms []string
	for _, term := range strings.FieldsFunc(input, unicode.IsSpace) {
		// `"` separates tokens anyway; inside the quoted string it would end it.
		term = strings.ReplaceAll(term, `"`, " ")
		if !strings.ContainsFunc(term, isAlphanumeric) {
			continue
		}
		terms = append(terms, term)
		if len(terms) == searchMaxTerms {
			break
		}
	}
	if len(terms) == 0 {
		return "", false
	}
	quoted := make([]string, len(terms))
	for i, term := range terms {
		quoted[i] = `"` + term + `"`
		if i == len(terms)-1 {
			quoted[i] += "*"
		}
	}
	return strings.Join(quoted, " "), true
}

// PGTSQuery is the Postgres counterpart of FTSQuery: a to_tsquery('orbit_search', …) string. Every
// whitespace-separated term is split into alphanumeric runs like the unicode61 tokenizer; the runs of one term
// form a phrase, terms are ANDed, and the last run is a prefix (pg_tsquery).
func PGTSQuery(input string) (string, bool) {
	var terms [][]string
	for _, term := range strings.FieldsFunc(input, unicode.IsSpace) {
		var parts []string
		for _, part := range strings.FieldsFunc(term, func(r rune) bool { return !isAlphanumeric(r) }) {
			parts = append(parts, rustLower(part))
		}
		if len(parts) == 0 {
			continue
		}
		terms = append(terms, parts)
		if len(terms) == searchMaxTerms {
			break
		}
	}
	if len(terms) == 0 {
		return "", false
	}
	phrases := make([]string, len(terms))
	for i, parts := range terms {
		phrases[i] = strings.Join(parts, " <-> ")
		if i == len(terms)-1 {
			phrases[i] += ":*"
		}
	}
	return strings.Join(phrases, " & "), true
}

// isAlphanumeric reports Unicode Alphabetic or Numeric (Nd, Nl, No).
func isAlphanumeric(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.Is(unicode.Other_Alphabetic, r) ||
		unicode.Is(unicode.Nl, r)
}

// rustLower is strings.ToLower (final sigma aside, which tsquery folds anyway).
func rustLower(s string) string { return strings.ToLower(s) }

// withEllipses adds … where a Postgres ts_headline excerpt cuts body, like FTS5 snippet().
func withEllipses(marked, body string) string {
	plain := strings.Map(func(r rune) rune {
		if r == markOpen || r == markClose {
			return -1
		}
		return r
	}, marked)
	if plain == "" {
		return marked
	}
	start, end := "…", "…"
	if strings.HasPrefix(body, plain) {
		start = ""
	}
	if strings.HasSuffix(body, plain) {
		end = ""
	}
	return start + marked + end
}

// propertySnippet is the first property value with a match in a row's marked props index text, as
// "Name: value" with the matched words' ranges.
func propertySnippet(markedProps string, lines []databases.SearchLine) (string, []TextRange, bool) {
	marked := ""
	found := false
	for _, line := range rustLines(markedProps) {
		if strings.ContainsRune(line, markOpen) {
			marked, found = line, true
			break
		}
	}
	if !found {
		return "", nil, false
	}
	value, ranges := SplitMarks(marked)
	for _, line := range lines {
		if line.Text != value {
			continue
		}
		prefix := line.Name + ": "
		shift := uint32(len(utf16.Encode([]rune(prefix))))
		shifted := make([]TextRange, len(ranges))
		for i, r := range ranges {
			shifted[i] = TextRange{Start: r.Start + shift, End: r.End + shift}
		}
		return prefix + value, shifted, true
	}
	return "", nil, false
}

// rustLines splits at \n, a trailing \r of a line dropped, no empty last line.
func rustLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// SplitMarks removes the highlight markers from FTS output and returns the plain text with the marked spans as
// UTF-16 ranges (split_marks).
func SplitMarks(marked string) (string, []TextRange) {
	var text strings.Builder
	ranges := []TextRange{}
	offset := uint32(0)
	var open *uint32
	for _, c := range marked {
		switch c {
		case markOpen:
			start := offset
			open = &start
		case markClose:
			if open != nil && offset > *open {
				ranges = append(ranges, TextRange{Start: *open, End: offset})
			}
			open = nil
		default:
			text.WriteRune(c)
			if c >= 0x10000 {
				offset += 2
			} else {
				offset++
			}
		}
	}
	return text.String(), ranges
}
