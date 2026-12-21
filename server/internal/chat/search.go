package chat

// search.go: message search over the conversations the caller can read: on the unified index search_chat
// (migration 20261202205014) once it is filled, on chat_search (migration 0037) until then. Every word must
// match (word forms too, the last word as a prefix); case and diacritics are ignored. Newest message first,
// paged by message id, or the most relevant (one page).

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
	"github.com/coollabsio/orbit/server/internal/searchindex"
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
	// Most relevant first (one page, no cursor) instead of newest first.
	Relevant bool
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
	filled, err := searchindex.Filled(ctx, s.db.Pool(), searchindex.Chat.Source)
	if err != nil {
		return SearchPage{}, err
	}
	if filled {
		query := searchtext.Parse(input.Query, nil)
		return s.searchMessagesIn(ctx, workspaceID, actorID, query, input, searchtext.ModeAll, false,
			searchPageSize)
	}
	return s.searchMessagesLegacy(ctx, workspaceID, actorID, input)
}

// SearchMessagesRanked is the messages matching query in mode, most relevant first, at most limit (⌘K). A nil
// filters is no filter.
func (s *Store) SearchMessagesRanked(ctx context.Context, workspaceID, userID id.ID, query searchtext.Query,
	filters *searchindex.Filters, mode searchtext.Mode, corrected bool, limit int,
) (searchindex.Found[SearchHitRecord], error) {
	if filters == nil {
		filters = &searchindex.Filters{}
	}
	filled, err := searchindex.Filled(ctx, s.db.Pool(), searchindex.Chat.Source)
	if err != nil {
		return searchindex.Found[SearchHitRecord]{}, err
	}
	if !filled {
		// the older search applies no ⌘K filter
		if mode != searchtext.ModeAll || corrected || !filters.IsEmpty() {
			return searchindex.Found[SearchHitRecord]{Items: []searchindex.Ranked[SearchHitRecord]{}}, nil
		}
		page, err := s.searchMessagesLegacy(ctx, workspaceID, userID, SearchInput{Query: query.Text})
		if err != nil {
			return searchindex.Found[SearchHitRecord]{}, err
		}
		hits := page.Items[:min(len(page.Items), limit)]
		items := make([]searchindex.Ranked[SearchHitRecord], 0, len(hits))
		for position, hit := range hits {
			items = append(items, searchindex.Ranked[SearchHitRecord]{
				Item:      hit,
				Score:     searchtext.Rank(query, "", []string{hit.Message.Body}, false),
				Rank:      float64(position),
				UpdatedAt: int64(hit.Message.CreatedAt),
			})
		}
		return searchindex.Finish(items, len(items), limit), nil
	}
	hits, total, err := s.matchingMessages(ctx, workspaceID, userID, query, SearchInput{Relevant: true}, filters,
		mode, limit)
	if err != nil {
		return searchindex.Found[SearchHitRecord]{}, err
	}
	items := make([]searchindex.Ranked[SearchHitRecord], 0, len(hits))
	for _, hit := range hits {
		items = append(items, searchindex.Ranked[SearchHitRecord]{
			Item:      hit.record,
			Score:     searchtext.Rank(query, "", []string{hit.record.Message.Body}, corrected),
			Rank:      hit.rank,
			UpdatedAt: int64(hit.record.Message.CreatedAt),
		})
	}
	return searchindex.Finish(items, total, limit), nil
}

func (s *Store) searchMessagesIn(ctx context.Context, workspaceID, actorID id.ID, query searchtext.Query,
	input SearchInput, mode searchtext.Mode, corrected bool, limit int,
) (SearchPage, error) {
	// relevance needs words to weigh: a filter alone pages newest first
	if _, searchable := searchindex.Chat.Expression(s.db.Backend(), query, mode); !searchable {
		input.Relevant = false
	}
	hits, _, err := s.matchingMessages(ctx, workspaceID, actorID, query, input, &searchindex.Filters{}, mode,
		limit+1)
	if err != nil {
		return SearchPage{}, err
	}
	if input.Relevant {
		// every candidate is scored before the page is cut: a better match may sit past the index's first ones
		ranked := make([]searchindex.Ranked[SearchHitRecord], 0, len(hits))
		for _, hit := range hits {
			ranked = append(ranked, searchindex.Ranked[SearchHitRecord]{
				Item:      hit.record,
				Score:     searchtext.Rank(query, "", []string{hit.record.Message.Body}, corrected),
				Rank:      hit.rank,
				UpdatedAt: int64(hit.record.Message.CreatedAt),
			})
		}
		slices.SortStableFunc(ranked, searchindex.Compare[SearchHitRecord])
		items := make([]SearchHitRecord, 0, min(len(ranked), limit))
		for _, r := range ranked[:min(len(ranked), limit)] {
			items = append(items, r.Item)
		}
		return SearchPage{Items: items}, nil
	}
	more := len(hits) > limit
	hits = hits[:min(len(hits), limit)]
	items := make([]SearchHitRecord, 0, len(hits))
	for _, hit := range hits {
		items = append(items, hit.record)
	}
	page := SearchPage{Items: items}
	if more && len(items) > 0 {
		page.Cursor = &items[len(items)-1].Message.ID
	}
	return page, nil
}

// rankedHit is a message of matchingMessages with its index rank (lower is better).
type rankedHit struct {
	record SearchHitRecord
	rank   float64
}

// matchingMessages is the messages of the unified index that match, with their rank: newest first after the
// cursor, or (Relevant) the best of the newest CAP matches. Without words, a filter is needed and the newest
// messages that pass it come. It also returns how many matched (within CAP).
func (s *Store) matchingMessages(ctx context.Context, workspaceID, actorID id.ID, query searchtext.Query,
	input SearchInput, filters *searchindex.Filters, mode searchtext.Mode, limit int,
) ([]rankedHit, int, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	if input.ConversationID != nil {
		// Also answers ErrNotFound for a conversation the caller cannot read.
		if _, err := loadAccess(ctx, tx, workspaceID, actorID, *input.ConversationID); err != nil {
			return nil, 0, err
		}
	} else if _, err := loadActor(ctx, tx, workspaceID, actorID); err != nil {
		return nil, 0, err
	}
	backend := s.db.Backend()
	expression, searchable := searchindex.Chat.Expression(backend, query, mode)
	filtered := input.ConversationID != nil || input.AuthorID != nil || input.HasFile || !filters.IsEmpty()
	if !searchable && !filtered {
		return []rankedHit{}, 0, nil
	}
	actor := "'" + actorID.String() + "'"
	// ⌘K reads the newest matches from the index first; a page of the chat search needs few
	candidates := searchindex.Candidates{Kind: searchindex.AllMatches}
	if searchable && input.Relevant {
		if candidates, err = searchindex.Chat.Candidates(ctx, tx, backend, workspaceID, expression); err != nil {
			return nil, 0, err
		}
	}
	var (
		ids   []matchRow
		total int
	)
	for {
		sql := db.NewSqlBuilder("SELECT m.id AS id, ")
		if searchable {
			searchindex.Chat.PushRank(sql, backend, expression)
		} else {
			sql.Push("CAST(0 AS DOUBLE PRECISION)")
		}
		sql.Push(" AS rank, m.row_id AS row_id FROM ")
		if searchable {
			sql.Push("search_chat JOIN chat_messages m ON m.row_id = search_chat.rowid")
		} else {
			sql.Push("chat_messages m")
		}
		sql.Push(" JOIN chat_conversations c ON c.id = m.conversation_id WHERE c.workspace_id = ").
			PushBind(workspaceID).
			Push(" AND m.kind = 'message' AND m.deleted_at IS NULL AND (" + publicFor(actor) +
				" OR EXISTS (SELECT 1 FROM chat_members WHERE chat_members.conversation_id = c.id " +
				"AND chat_members.user_id = " + actor + ")) AND " + reachableDm)
		if searchable {
			sql.Push(" AND ")
			searchindex.Chat.PushMatch(sql, backend, workspaceID, expression, candidates)
		}
		if input.ConversationID != nil {
			sql.Push(" AND m.conversation_id = ").PushBind(*input.ConversationID)
		}
		if input.AuthorID != nil {
			// A member's integrations, and Orbit's answers to them, are not the member.
			sql.Push(" AND m.author_id = ").PushBind(*input.AuthorID).Push(" AND m.webhook_id IS NULL AND m.bot_kind IS NULL")
		}
		if input.HasFile {
			sql.Push(" AND EXISTS (SELECT 1 FROM chat_message_files WHERE message_id = m.id)")
		}
		filters.Push(sql, searchindex.Columns{
			Author:       "m.author_id",
			Conversation: "m.conversation_id",
			Created:      "m.created_at",
			Message:      "m.id",
		})
		if filters.Authors != nil {
			sql.Push(" AND m.webhook_id IS NULL AND m.bot_kind IS NULL")
		}
		if input.Cursor != nil && !input.Relevant {
			sql.Push(" AND m.id < ").PushBind(*input.Cursor)
		}
		// row_id grows with the message id, and the index gives its matches in that order.
		order := "m.row_id"
		if searchable {
			order = "search_chat.rowid"
		}
		relevant := input.Relevant && searchable
		if relevant {
			sql.Push(" ORDER BY " + order + " DESC LIMIT " + strconv.Itoa(searchindex.CAP))
		} else {
			sql.Push(" ORDER BY " + order + " DESC LIMIT ").PushBind(int64(limit))
		}
		ids, err = scanMatchRows(ctx, tx, sql)
		if err != nil {
			return nil, 0, err
		}
		total = len(ids)
		if relevant {
			slices.SortStableFunc(ids, func(a, b matchRow) int {
				if c := cmp.Compare(a.rank, b.rank); c != 0 {
					return c
				}
				return cmp.Compare(b.rowID, a.rowID)
			})
			ids = ids[:min(len(ids), limit*3)]
		}
		if candidates.CutShort(total) {
			candidates = searchindex.Candidates{Kind: searchindex.AllMatches}
			continue
		}
		break
	}
	if len(ids) == 0 {
		return []rankedHit{}, total, nil
	}
	list := make([]id.ID, len(ids))
	for i, r := range ids {
		list[i] = r.id
	}
	messages, err := s.queryMessages(ctx, tx, messageSelect+" WHERE m.id "+s.inIDs(1), idList(list))
	if err != nil {
		return nil, 0, err
	}
	hits := make([]rankedHit, 0, len(ids))
	for _, r := range ids {
		message := findMessage(messages, r.id)
		if message == nil {
			continue
		}
		ranges := [][2]uint32{}
		if !query.IsEmpty() {
			for _, found := range searchtext.Highlight(message.Body, query) {
				ranges = append(ranges, [2]uint32(found))
			}
		}
		hits = append(hits, rankedHit{
			record: SearchHitRecord{Message: *message, ConversationID: message.ConversationID, Ranges: ranges},
			rank:   r.rank,
		})
	}
	return hits, total, nil
}

// matchRow is one match of matchingMessages' query.
type matchRow struct {
	id    id.ID
	rank  float64
	rowID int64
}

func scanMatchRows(ctx context.Context, q db.Querier, sql *db.SqlBuilder) ([]matchRow, error) {
	rows, err := q.QueryContext(ctx, sql.SQL(), sql.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []matchRow{}
	for rows.Next() {
		var r matchRow
		if err := rows.Scan(&r.id, &r.rank, &r.rowID); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, rows.Err()
}

// ConversationHit is a channel or direct message whose name, topic or (for a DM) member names matched.
type ConversationHit struct {
	ID id.ID `json:"id"`
	// public, private or dm (not kind: ⌘K results use that name for the kind of result).
	ConversationKind string `json:"conversation_kind"`
	// Empty for a DM.
	Name  string `json:"name"`
	Topic string `json:"topic"`
	// A DM's other members.
	MemberIDs []id.ID `json:"member_ids"`
	// Names of member_ids, in order.
	MemberNames   []string `json:"member_names"`
	LastMessageAt *int64   `json:"last_message_at"`
}

// SearchConversations is the conversations the caller may open (public channels, and channels and DMs they are
// in), not archived, by name, topic or a DM's member names.
func (s *Store) SearchConversations(ctx context.Context, workspaceID, userID id.ID, query searchtext.Query,
	mode searchtext.Mode, corrected bool, limit int,
) (searchindex.Found[ConversationHit], error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return searchindex.Found[ConversationHit]{}, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, userID); err != nil {
		return searchindex.Found[ConversationHit]{}, err
	}
	actor := "'" + userID.String() + "'"
	sql := db.NewSqlBuilder(conversationSelect + " WHERE c.workspace_id = ")
	sql.PushBind(workspaceID).Push(" AND c.archived_at IS NULL AND (" + publicFor(actor) +
		" OR EXISTS (SELECT 1 FROM chat_members WHERE chat_members.conversation_id = c.id " +
		"AND chat_members.user_id = " + actor + ")) AND " + reachableDm + " AND (")
	searchindex.PushWordsLike(sql, []string{"c.name", "c.topic"}, query, mode)
	sql.Push(" OR (c.kind = 'dm' AND EXISTS (SELECT 1 FROM chat_members dm_member " +
		"JOIN users dm_user ON dm_user.id = dm_member.user_id " +
		"WHERE dm_member.conversation_id = c.id AND dm_member.user_id <> " + actor + " AND ")
	searchindex.PushWordsLike(sql, []string{"dm_user.display_name"}, query, mode)
	sql.Push("))) ORDER BY c.last_message_at IS NULL, c.last_message_at DESC LIMIT ").PushBind(int64(limit * 3))
	rows, err := scanConversationRows(ctx, tx, sql)
	if err != nil {
		return searchindex.Found[ConversationHit]{}, err
	}
	items := make([]searchindex.Ranked[ConversationHit], 0, len(rows))
	for _, row := range rows {
		hit, updatedAt, err := conversationHit(ctx, tx, userID, row)
		if err != nil {
			return searchindex.Found[ConversationHit]{}, err
		}
		title := hit.Name
		if hit.ConversationKind == "dm" {
			title = strings.Join(hit.MemberNames, " ")
		}
		items = append(items, searchindex.Ranked[ConversationHit]{
			Item:      hit,
			Score:     searchtext.Rank(query, title, []string{hit.Topic}, corrected),
			UpdatedAt: updatedAt,
		})
	}
	return searchindex.Finish(items, len(items), limit), nil
}

// ConversationsByIDs is the conversations of ids the caller may open now, not archived (recent items).
func (s *Store) ConversationsByIDs(ctx context.Context, workspaceID, userID id.ID, ids []id.ID) ([]ConversationHit, error) {
	if len(ids) == 0 {
		return []ConversationHit{}, nil
	}
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, userID); err != nil {
		return nil, err
	}
	actor := "'" + userID.String() + "'"
	sql := db.NewSqlBuilder(conversationSelect + " WHERE c.workspace_id = ")
	sql.PushBind(workspaceID).Push(" AND c.archived_at IS NULL AND (" + publicFor(actor) +
		" OR EXISTS (SELECT 1 FROM chat_members WHERE chat_members.conversation_id = c.id " +
		"AND chat_members.user_id = " + actor + ")) AND " + reachableDm + " AND c.id IN (")
	list := sql.Separated(", ")
	for _, value := range ids {
		list.PushBind(value.String())
	}
	sql.Push(")")
	rows, err := scanConversationRows(ctx, tx, sql)
	if err != nil {
		return nil, err
	}
	items := make([]ConversationHit, 0, len(rows))
	for _, row := range rows {
		hit, _, err := conversationHit(ctx, tx, userID, row)
		if err != nil {
			return nil, err
		}
		items = append(items, hit)
	}
	return items, nil
}

// ChannelsNamed is the channels the caller may open (not DMs, not archived) whose name starts with prefix (lower
// case), by name, at most limit: names for ⌘K's `in #channel` suggestion.
func (s *Store) ChannelsNamed(ctx context.Context, workspaceID, userID id.ID, prefix string, limit int) ([]string, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, userID); err != nil {
		return nil, err
	}
	actor := "'" + userID.String() + "'"
	sql := db.NewSqlBuilder("SELECT c.name AS name FROM chat_conversations c WHERE c.workspace_id = ")
	sql.PushBind(workspaceID).
		Push(" AND c.kind <> 'dm' AND c.archived_at IS NULL AND (" + publicFor(actor) +
			" OR EXISTS (SELECT 1 FROM chat_members WHERE chat_members.conversation_id = c.id " +
			"AND chat_members.user_id = " + actor + ")) AND lower(c.name) LIKE ").
		PushBind(searchindex.EscapeLike(prefix) + "%").
		Push(` ESCAPE '\' ORDER BY c.name LIMIT `).
		PushBind(int64(limit))
	rows, err := tx.QueryContext(ctx, sql.SQL(), sql.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// ChannelIDsNamed is the channels the caller may open (not DMs) named name (lower case), else those whose name
// starts with it (at most 20): the channels of ⌘K's `in:#name` filter. A channel the caller cannot open never
// hides the ones they can.
func (s *Store) ChannelIDsNamed(ctx context.Context, workspaceID, userID id.ID, name string) ([]id.ID, error) {
	actor := "'" + userID.String() + "'"
	for _, prefix := range []bool{false, true} {
		sql := db.NewSqlBuilder("SELECT c.id AS id FROM chat_conversations c WHERE c.workspace_id = ")
		sql.PushBind(workspaceID).
			Push(" AND c.kind <> 'dm' AND (" + publicFor(actor) +
				" OR EXISTS (SELECT 1 FROM chat_members WHERE chat_members.conversation_id = c.id " +
				"AND chat_members.user_id = " + actor + ")) AND lower(c.name) ")
		if prefix {
			sql.Push("LIKE ").PushBind(searchindex.EscapeLike(name) + "%").Push(` ESCAPE '\'`)
		} else {
			sql.Push("= ").PushBind(name)
		}
		sql.Push(" ORDER BY c.name, c.id LIMIT 20")
		ids, err := scanIDs(ctx, s.db.Pool(), sql.SQL(), sql.Args()...)
		if err != nil || len(ids) > 0 {
			return ids, err
		}
	}
	return []id.ID{}, nil
}

const conversationSelect = "SELECT c.id AS id, c.kind AS kind, c.name AS name, c.topic AS topic, " +
	"c.last_message_at AS last_message_at, c.updated_at AS updated_at FROM chat_conversations c"

// conversationRow is a row of conversationSelect.
type conversationRow struct {
	id            id.ID
	kind          string
	name          string
	topic         string
	lastMessageAt *int64
	updatedAt     int64
}

// scanConversationRows reads every row first: the hits then query the members of each DM in the same
// transaction.
func scanConversationRows(ctx context.Context, q db.Querier, sql *db.SqlBuilder) ([]conversationRow, error) {
	rows, err := q.QueryContext(ctx, sql.SQL(), sql.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []conversationRow{}
	for rows.Next() {
		var r conversationRow
		if err := rows.Scan(&r.id, &r.kind, &r.name, &r.topic, &r.lastMessageAt, &r.updatedAt); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, rows.Err()
}

// conversationHit is a conversation row of conversationSelect as a hit (a DM with its other members), and when
// it last changed.
func conversationHit(ctx context.Context, q db.Querier, actorID id.ID, row conversationRow) (ConversationHit, int64, error) {
	hit := ConversationHit{
		ID:               row.id,
		ConversationKind: row.kind,
		Name:             row.name,
		Topic:            row.topic,
		MemberIDs:        []id.ID{},
		MemberNames:      []string{},
		LastMessageAt:    row.lastMessageAt,
	}
	if row.kind == "dm" {
		members, err := q.QueryContext(ctx,
			"SELECT users.id AS id, users.display_name AS name FROM chat_members "+
				"JOIN users ON users.id = chat_members.user_id "+
				"WHERE chat_members.conversation_id = $1 AND chat_members.user_id <> $2 "+
				"ORDER BY users.display_name, users.id", row.id, actorID)
		if err != nil {
			return ConversationHit{}, 0, err
		}
		defer members.Close()
		for members.Next() {
			var (
				memberID id.ID
				name     string
			)
			if err := members.Scan(&memberID, &name); err != nil {
				return ConversationHit{}, 0, err
			}
			hit.MemberIDs = append(hit.MemberIDs, memberID)
			hit.MemberNames = append(hit.MemberNames, name)
		}
		if err := members.Err(); err != nil {
			return ConversationHit{}, 0, err
		}
	}
	updatedAt := row.updatedAt
	if row.lastMessageAt != nil {
		updatedAt = *row.lastMessageAt
	}
	return hit, updatedAt, nil
}

// searchMessagesLegacy is the search of chat_search (migration 0037), until the unified index is filled.
// Without words to search for, a filter is needed: the result is then the newest messages that pass it. Relevant
// ranks the newest CAP matches and gives the best page, without a cursor, as the unified index does.
func (s *Store) searchMessagesLegacy(ctx context.Context, workspaceID, actorID id.ID, input SearchInput) (SearchPage, error) {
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
	relevant := input.Relevant && searchable
	cursor := input.Cursor
	fetch := searchPageSize + 1
	if relevant {
		cursor = nil
		fetch = searchindex.CAP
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
			expressionParam + "), 'HighlightAll=true, StartSel=' || chr(2) || ', StopSel=' || chr(3)) AS marked, " +
			"CAST(-ts_rank(chat_search.search_vector, to_tsquery('orbit_search', " + expressionParam +
			")) AS DOUBLE PRECISION) AS rank " +
			"FROM chat_search JOIN chat_messages m ON m.row_id = chat_search.rowid")
	case searchable:
		sql.WriteString("SELECT m.id, highlight(chat_search, 0, char(2), char(3)) AS marked, " +
			"bm25(chat_search) AS rank FROM chat_search JOIN chat_messages m ON m.row_id = chat_search.rowid")
	default:
		sql.WriteString("SELECT m.id, m.body AS marked, CAST(0 AS DOUBLE PRECISION) AS rank FROM chat_messages m")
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
		// A member's integrations, and Orbit's answers to them, are not the member.
		sql.WriteString(" AND m.author_id = " + param() + " AND m.webhook_id IS NULL AND m.bot_kind IS NULL")
	}
	if input.HasFile {
		sql.WriteString(" AND EXISTS (SELECT 1 FROM chat_message_files WHERE message_id = m.id)")
	}
	if cursor != nil {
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
	for _, value := range []*id.ID{input.ConversationID, input.AuthorID, cursor} {
		if value != nil {
			args = append(args, *value)
		}
	}
	args = append(args, int64(fetch))
	rows, err := tx.QueryContext(ctx, sql.String(), args...)
	if err != nil {
		return SearchPage{}, err
	}
	type hit struct {
		id     id.ID
		ranges [][2]uint32
		// The index rank (BM25 / -ts_rank): lower is better.
		rank float64
	}
	var hits []hit
	for rows.Next() {
		var (
			h      hit
			marked string
		)
		if err := rows.Scan(&h.id, &marked, &h.rank); err != nil {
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
	more := !relevant && len(hits) > searchPageSize
	if !relevant {
		hits = hits[:min(len(hits), searchPageSize)]
	}

	ids := make([]id.ID, len(hits))
	for i, h := range hits {
		ids[i] = h.id
	}
	messages, err := s.queryMessages(ctx, tx, messageSelect+" WHERE m.id "+s.inIDs(1), idList(ids))
	if err != nil {
		return SearchPage{}, err
	}
	query := searchtext.Parse(input.Query, nil)
	items := []SearchHitRecord{}
	ranked := []searchindex.Ranked[SearchHitRecord]{}
	for _, h := range hits {
		message := findMessage(messages, h.id)
		if message == nil {
			continue
		}
		item := SearchHitRecord{Message: *message, ConversationID: message.ConversationID, Ranges: h.ranges}
		items = append(items, item)
		if relevant {
			ranked = append(ranked, searchindex.Ranked[SearchHitRecord]{
				Item:      item,
				Score:     searchtext.Rank(query, "", []string{message.Body}, false),
				Rank:      h.rank,
				UpdatedAt: int64(message.CreatedAt),
			})
		}
	}
	if relevant {
		found := searchindex.Finish(ranked, len(ranked), searchPageSize)
		items = make([]SearchHitRecord, 0, len(found.Items))
		for _, r := range found.Items {
			items = append(items, r.Item)
		}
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
