package chat

// search.go: message search (FTS5, migration 0037) over the conversations the
// caller can read. Every word must match (the last one as a prefix); case and diacritics are ignored. Newest
// message first, paged by message id.

import (
	"context"
	"strconv"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

const searchPageSize = 20

type SearchInput struct {
	Query string
	// Only this conversation.
	ConversationID *id.ID
	// Only messages of this member.
	AuthorID *id.ID
	// Only messages with a file.
	HasFile bool
	// The cursor of the page before: messages older than it.
	Cursor *id.ID
}

type SearchHitRecord struct {
	Message        MessageRecord `json:"message"`
	ConversationID id.ID         `json:"conversation_id"`
	// [start, end) offsets in message.body to highlight, in UTF-16 code units.
	Ranges [][2]uint32 `json:"ranges"`
}

type SearchPage struct {
	Items []SearchHitRecord `json:"items"`
	// Null when there is nothing older.
	Cursor *id.ID `json:"cursor"`
}

// SearchMessages: without words to search for, a filter is needed: the result is then the newest messages that
// pass it.
func (s *Store) SearchMessages(ctx context.Context, workspaceID, actorID id.ID, input SearchInput) (SearchPage, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return SearchPage{}, err
	}
	defer tx.Rollback()
	if input.ConversationID != nil {
		// Also answers ErrNotFound for a conversation the caller cannot read.
		if _, err := loadAccess(ctx, tx, workspaceID, actorID, *input.ConversationID); err != nil {
			return SearchPage{}, err
		}
	} else if _, err := loadActor(ctx, tx, workspaceID, actorID); err != nil {
		return SearchPage{}, err
	}
	postgres := s.postgres()
	var (
		expression string
		searchable bool
	)
	if postgres {
		expression, searchable = pgTSQuery(input.Query)
	} else {
		expression, searchable = ftsQuery(input.Query)
	}
	filtered := input.ConversationID != nil || input.AuthorID != nil || input.HasFile
	if !searchable && !filtered {
		return SearchPage{Items: []SearchHitRecord{}}, nil
	}

	// Placeholders follow the bind order: workspace, actor, [expression], [conversation], [author], [cursor],
	// limit.
	next := 3
	param := func() string {
		next++
		return "$" + strconv.Itoa(next-1)
	}
	var sql strings.Builder
	expressionParam := ""
	if searchable {
		expressionParam = param()
	}
	switch {
	case searchable && postgres:
		sql.WriteString("SELECT m.id, ts_headline('orbit_search', chat_search.body, to_tsquery('orbit_search', " +
			expressionParam + "), 'HighlightAll=true, StartSel=' || chr(2) || ', StopSel=' || chr(3)) AS marked " +
			"FROM chat_search JOIN chat_messages m ON m.row_id = chat_search.rowid")
	case searchable:
		sql.WriteString("SELECT m.id, highlight(chat_search, 0, char(2), char(3)) AS marked " +
			"FROM chat_search JOIN chat_messages m ON m.row_id = chat_search.rowid")
	default:
		sql.WriteString("SELECT m.id, m.body AS marked FROM chat_messages m")
	}
	sql.WriteString(" JOIN chat_conversations c ON c.id = m.conversation_id " +
		"WHERE c.workspace_id = $1 AND m.kind = 'message' AND m.deleted_at IS NULL " +
		"AND (" + publicFor("$2") + " OR EXISTS (SELECT 1 FROM chat_members " +
		"WHERE chat_members.conversation_id = c.id AND chat_members.user_id = $2)) AND " + reachableDm)
	if searchable {
		if postgres {
			sql.WriteString(" AND chat_search.search_vector @@ to_tsquery('orbit_search', " + expressionParam + ")")
		} else {
			sql.WriteString(" AND chat_search MATCH " + expressionParam)
		}
	}
	if input.ConversationID != nil {
		sql.WriteString(" AND m.conversation_id = " + param())
	}
	if input.AuthorID != nil {
		// A member's integrations are not the member.
		sql.WriteString(" AND m.author_id = " + param() + " AND m.webhook_id IS NULL")
	}
	if input.HasFile {
		sql.WriteString(" AND EXISTS (SELECT 1 FROM chat_message_files WHERE message_id = m.id)")
	}
	if input.Cursor != nil {
		sql.WriteString(" AND m.id < " + param())
	}
	// row_id grows with the message id, and the index gives its matches in that order.
	limit := param()
	if searchable {
		sql.WriteString(" ORDER BY chat_search.rowid DESC LIMIT " + limit)
	} else {
		sql.WriteString(" ORDER BY m.id DESC LIMIT " + limit)
	}
	args := []any{workspaceID, actorID}
	if searchable {
		args = append(args, expression)
	}
	for _, value := range []*id.ID{input.ConversationID, input.AuthorID, input.Cursor} {
		if value != nil {
			args = append(args, *value)
		}
	}
	args = append(args, int64(searchPageSize+1))
	rows, err := tx.QueryContext(ctx, sql.String(), args...)
	if err != nil {
		return SearchPage{}, err
	}
	type hit struct {
		id     id.ID
		ranges [][2]uint32
	}
	var hits []hit
	for rows.Next() {
		var (
			h      hit
			marked string
		)
		if err := rows.Scan(&h.id, &marked); err != nil {
			rows.Close()
			return SearchPage{}, err
		}
		h.ranges = [][2]uint32{}
		if searchable {
			h.ranges = splitMarks(marked)
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return SearchPage{}, err
	}
	rows.Close()
	more := len(hits) > searchPageSize
	hits = hits[:min(len(hits), searchPageSize)]

	ids := make([]id.ID, len(hits))
	for i, h := range hits {
		ids[i] = h.id
	}
	messages, err := s.queryMessages(ctx, tx, messageSelect+" WHERE m.id "+s.inIDs(1), idList(ids))
	if err != nil {
		return SearchPage{}, err
	}
	items := []SearchHitRecord{}
	for _, h := range hits {
		message := findMessage(messages, h.id)
		if message == nil {
			continue
		}
		items = append(items, SearchHitRecord{Message: *message, ConversationID: message.ConversationID, Ranges: h.ranges})
	}
	page := SearchPage{Items: items}
	if more && len(items) > 0 {
		page.Cursor = &items[len(items)-1].Message.ID
	}
	return page, nil
}

// The search query helpers are copies of the ones in
// internal/pages/search.go: chat does not import the pages package.

const (
	searchMaxTerms = 16
	markOpen       = '\x02'
	markClose      = '\x03'
)

func ftsQuery(input string) (string, bool) {
	var terms []string
	for _, term := range strings.FieldsFunc(input, unicode.IsSpace) {
		// " separates tokens anyway; inside the quoted string it would end it.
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

func pgTSQuery(input string) (string, bool) {
	var terms [][]string
	for _, term := range strings.FieldsFunc(input, unicode.IsSpace) {
		var parts []string
		for _, part := range strings.FieldsFunc(term, func(r rune) bool { return !isAlphanumeric(r) }) {
			parts = append(parts, strings.ToLower(part))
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

// isAlphanumeric reports whether r is Unicode Alphabetic or Numeric.
func isAlphanumeric(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.Is(unicode.Other_Alphabetic, r)
}

// splitMarks is the highlighted spans of FTS output as UTF-16 ranges of the text without the markers.
func splitMarks(marked string) [][2]uint32 {
	ranges := [][2]uint32{}
	offset := uint32(0)
	var open *uint32
	for _, c := range marked {
		switch c {
		case markOpen:
			start := offset
			open = &start
		case markClose:
			if open != nil && offset > *open {
				ranges = append(ranges, [2]uint32{*open, offset})
			}
			open = nil
		default:
			if c >= 0x10000 {
				offset += 2
			} else {
				offset++
			}
		}
	}
	return ranges
}
