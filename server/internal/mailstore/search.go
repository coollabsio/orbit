package mailstore

// Thread lists and search (spec §8.3): the search operators, and the one query behind the thread
// list, a thread, and search. The caller's mailbox_members row is a join of that query, so a thread of a mailbox
// the caller does not read never reaches LIMIT (spec §10). Pages are ordered newest first by (last_message_at,
// id) and continue after a cursor of the same pair, so mail arriving meanwhile neither repeats nor skips a
// thread.

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/searchindex"
)

// Senders shown for each thread of a list.
const listSenders = 5

// MailQuery is a search box query (spec §8.3): words plus from:, to:, subject:, label:, in:, is:unread,
// is:starred, has:attachment, before: and after: (YYYY-MM-DD, UTC).
type MailQuery struct {
	// The words left once the operators are taken out, separated by one space.
	Text string
	// Part of a sender's name or address.
	From *string
	// Part of a To or Cc name or address.
	To *string
	// Part of the subject.
	Subject *string
	// A label name (any case).
	Label *string
	// Without in:, Spam and Trash are left out.
	Folder        *MailFolder
	Unread        bool
	Starred       bool
	HasAttachment bool
	// Threads whose newest message arrived before this time (ms, the start of the day).
	Before *int64
	// … on or after this time (ms, the start of the day).
	After *int64
}

func (q *MailQuery) hasFilter() bool {
	return q.From != nil || q.To != nil || q.Subject != nil || q.Label != nil || q.Folder != nil || q.Unread ||
		q.Starred || q.HasAttachment || q.Before != nil || q.After != nil
}

// tokens splits q into words, keeping op:"two words" (and "two words") together.
func tokens(q string) []string {
	var out []string
	var current strings.Builder
	quoted := false
	for _, character := range q {
		switch {
		case character == '"':
			quoted = !quoted
			current.WriteRune(character)
		case unicode.IsSpace(character) && !quoted:
			if current.Len() > 0 {
				out = append(out, current.String())
				current.Reset()
			}
		default:
			current.WriteRune(character)
		}
	}
	if current.Len() > 0 {
		out = append(out, current.String())
	}
	return out
}

// asciiLower lower-cases ASCII letters only.
func asciiLower(value string) string {
	out := []byte(value)
	for i, b := range out {
		if 'A' <= b && b <= 'Z' {
			out[i] = b + 'a' - 'A'
		}
	}
	return string(out)
}

// dayStart is day_start: the start of a YYYY-MM-DD day (UTC) in milliseconds. Like chrono's %Y-%m-%d, the year
// takes any number of digits with an optional sign, the month and day one or two.
func dayStart(value string) *int64 {
	number := func(s string, maxDigits int, signed bool) (int, string, bool) {
		negative := false
		if signed && s != "" && (s[0] == '+' || s[0] == '-') {
			negative = s[0] == '-'
			s = s[1:]
		}
		n := 0
		for n < len(s) && n < maxDigits && '0' <= s[n] && s[n] <= '9' {
			n++
		}
		if n == 0 {
			return 0, s, false
		}
		v, err := strconv.Atoi(s[:n])
		if err != nil {
			return 0, s, false
		}
		if negative {
			v = -v
		}
		return v, s[n:], true
	}
	year, rest, ok := number(value, 9, true)
	if !ok || !strings.HasPrefix(rest, "-") {
		return nil
	}
	month, rest, ok := number(rest[1:], 2, false)
	if !ok || !strings.HasPrefix(rest, "-") {
		return nil
	}
	day, rest, ok := number(rest[1:], 2, false)
	if !ok || rest != "" {
		return nil
	}
	date := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if date.Year() != year || int(date.Month()) != month || date.Day() != day {
		return nil
	}
	at := date.UnixMilli()
	return &at
}

// apply applies one operator:value; false when the operator or the value is unknown.
func apply(query *MailQuery, operator, value string) bool {
	switch asciiLower(operator) {
	case "from":
		query.From = &value
	case "to":
		query.To = &value
	case "subject":
		query.Subject = &value
	case "label":
		query.Label = &value
	case "in":
		folder, ok := ParseMailFolder(asciiLower(value))
		if !ok {
			return false
		}
		query.Folder = &folder
	case "is":
		switch asciiLower(value) {
		case "unread":
			query.Unread = true
		case "starred":
			query.Starred = true
		default:
			return false
		}
	case "has":
		if !asciiEqualFold(value, "attachment") {
			return false
		}
		query.HasAttachment = true
	case "before":
		at := dayStart(value)
		if at == nil {
			return false
		}
		query.Before = at
	case "after":
		at := dayStart(value)
		if at == nil {
			return false
		}
		query.After = at
	default:
		return false
	}
	return true
}

// ParseQuery is parse_query: parses a search box query. An unknown operator or a value that does not fit stays a
// word.
func ParseQuery(q string) MailQuery {
	var query MailQuery
	words := []string{}
	for _, token := range tokens(q) {
		operator, raw, found := strings.Cut(token, ":")
		if !found {
			words = append(words, token)
			continue
		}
		value := strings.TrimSpace(strings.Trim(raw, "\""))
		if value == "" || !apply(&query, operator, value) {
			words = append(words, token)
		}
	}
	query.Text = strings.Join(words, " ")
	return query
}

type foldersKind int

const (
	// Every folder (one thread, or threads named by id).
	foldersAny foldersKind = iota
	foldersOne
	// Inbox and Archive: everything but Spam and Trash.
	foldersKept
	// Sent (spec §5.10): threads with a message sent from the mailbox, except Trash, by the time of the last one
	// sent.
	foldersSent
)

// folders is Folders: which folders a selection reads; folder is set for foldersOne.
type folders struct {
	kind   foldersKind
	folder MailFolder
}

// orderColumn is the column the list is ordered by (and its cursor holds).
func (f folders) orderColumn() string {
	if f.kind == foldersSent {
		return "t.last_sent_at"
	}
	return "t.last_message_at"
}

// selection is Selection: the threads one query reads, always among the mailboxes the caller is a member of.
type selection struct {
	mailboxID *id.ID
	// nil: no restriction; empty: no thread.
	threadIDs []id.ID
	hasIDs    bool
	folders   folders
	labelID   *id.ID
	query     MailQuery
	// The full-text expression for the backend (from query.Text).
	expression *string
	// expression is for the unified index search_mail (with the workspace inside the index on SQLite) rather
	// than mail_search.
	unified bool
}

// unifiedSearch is the unified index, words and mode a search matches in.
type unifiedSearch struct {
	workspaceID id.ID
	// The parsed words, as the caller matches them (typo corrections and the prefix of the last word kept).
	words searchtext.Query
	mode  searchtext.Mode
}

func newSelection(f folders) selection { return selection{folders: f} }

// searchSelection is the selection of a search box query; nil when it names nothing to search
// for. With unified, its words match in search_mail (word forms too) in its mode; else query.Text matches
// in the older mail_search.
func searchSelection(query MailQuery, postgres bool, unified *unifiedSearch) *selection {
	var expression *string
	switch {
	case unified != nil:
		if postgres {
			if value, ok := searchtext.TSQuery(unified.words, unified.mode); ok {
				expression = &value
			}
		} else if value, ok := searchtext.FTS5(unified.words, unified.mode, searchindex.Mail.Columns); ok {
			value = searchtext.FTS5InWorkspace(unified.workspaceID.String(), value)
			expression = &value
		}
	case postgres:
		expression = pgTsquery(query.Text)
	default:
		expression = ftsQuery(query.Text)
	}
	if expression == nil && !query.hasFilter() {
		return nil
	}
	f := folders{kind: foldersKept}
	if query.Folder != nil {
		f = folders{kind: foldersOne, folder: *query.Folder}
	}
	sel := newSelection(f)
	sel.expression = expression
	sel.unified = unified != nil
	sel.query = query
	return &sel
}

// ThreadCursor is where a page starts: after the thread with this time and id.
type ThreadCursor struct {
	LastMessageAt int64
	ID            id.ID
}

// ParseThreadCursor parses <last_message_at>_<id>, as Encode writes it.
func ParseThreadCursor(value string) (ThreadCursor, error) {
	at, rest, found := strings.Cut(value, "_")
	if !found {
		return ThreadCursor{}, Invalid("cursor")
	}
	lastMessageAt, err := strconv.ParseInt(at, 10, 64)
	if err != nil {
		return ThreadCursor{}, Invalid("cursor")
	}
	cursorID, err := id.Parse(rest)
	if err != nil {
		return ThreadCursor{}, Invalid("cursor")
	}
	return ThreadCursor{LastMessageAt: lastMessageAt, ID: cursorID}, nil
}

func (c ThreadCursor) Encode() string {
	return strconv.FormatInt(c.LastMessageAt, 10) + "_" + c.ID.String()
}

// containsPattern is contains_pattern: value as a LIKE pattern matching it anywhere, lower case, with %, _ and \
// taken literally (ESCAPE '\').
func containsPattern(value string) string {
	var pattern strings.Builder
	pattern.WriteByte('%')
	for _, character := range strings.ToLower(value) {
		if character == '%' || character == '_' || character == '\\' {
			pattern.WriteByte('\\')
		}
		pattern.WriteRune(character)
	}
	pattern.WriteByte('%')
	return pattern.String()
}

// selectThreads is select_threads: the threads of sel that membershipID reads, newest first: at most limit, after
// cursor. Returns the threads and whether more follow.
func selectThreads(ctx context.Context, tx *sql.Tx, postgres bool, workspaceID, membershipID id.ID, sel *selection,
	cursor *ThreadCursor, limit int) ([]MailThreadSummary, bool, error) {
	query := db.NewSqlBuilder("SELECT t.id, t.mailbox_id, t.subject, t.snippet, t.last_message_at, t.last_sent_at, " +
		"t.message_count, t.has_attachments, t.folder, " +
		"(s.last_read_at IS NULL OR s.last_read_at < t.last_message_at) AS unread, " +
		"COALESCE(s.starred, 0) AS starred " +
		"FROM mail_threads t " +
		"JOIN mailbox_members mm ON mm.mailbox_id = t.mailbox_id AND mm.membership_id = ")
	query.PushBind(membershipID.String()).
		Push(" LEFT JOIN mail_thread_user_state s ON s.thread_id = t.id AND s.membership_id = ").
		PushBind(membershipID.String()).
		Push(" WHERE t.workspace_id = ").
		PushBind(workspaceID.String())
	if sel.mailboxID != nil {
		query.Push(" AND t.mailbox_id = ").PushBind(sel.mailboxID.String())
	}
	if sel.hasIDs {
		if len(sel.threadIDs) == 0 {
			return []MailThreadSummary{}, false, nil
		}
		query.Push(" AND t.id IN (")
		list := query.Separated(", ")
		for _, threadID := range sel.threadIDs {
			list.PushBind(threadID.String())
		}
		query.Push(")")
	}
	switch sel.folders.kind {
	case foldersOne:
		query.Push(" AND t.folder = ").PushBind(sel.folders.folder.AsStr())
		if sel.folders.folder == MailFolderArchive {
			// A thread the mailbox only sent to is in Sent, not in Archive.
			query.Push(" AND t.last_incoming_at IS NOT NULL")
		}
	case foldersKept:
		query.Push(" AND t.folder IN ('inbox', 'archive')")
	case foldersSent:
		query.Push(" AND t.last_sent_at IS NOT NULL AND t.folder <> 'trash'")
	}
	if sel.labelID != nil {
		query.Push(" AND EXISTS (SELECT 1 FROM mail_thread_labels tl WHERE tl.thread_id = t.id " +
			"AND tl.label_id = ").PushBind(sel.labelID.String()).Push(")")
	}
	q := &sel.query
	if q.Starred {
		query.Push(" AND s.starred = 1")
	}
	if q.Unread {
		query.Push(" AND (s.last_read_at IS NULL OR s.last_read_at < t.last_message_at)")
	}
	if q.HasAttachment {
		query.Push(" AND t.has_attachments = 1")
	}
	if q.From != nil {
		pattern := containsPattern(*q.From)
		query.Push(" AND EXISTS (SELECT 1 FROM mail_thread_messages tm " +
			"JOIN mail_messages m ON m.id = tm.message_id WHERE tm.thread_id = t.id " +
			"AND (lower(m.from_addr) LIKE ").
			PushBind(pattern).
			Push(" ESCAPE '\\' OR lower(m.from_name) LIKE ").
			PushBind(pattern).
			Push(" ESCAPE '\\'))")
	}
	if q.To != nil {
		pattern := containsPattern(*q.To)
		query.Push(" AND EXISTS (SELECT 1 FROM mail_thread_messages tm " +
			"JOIN mail_messages m ON m.id = tm.message_id WHERE tm.thread_id = t.id " +
			"AND (lower(m.to_addrs) LIKE ").
			PushBind(pattern).
			Push(" ESCAPE '\\' OR lower(m.cc_addrs) LIKE ").
			PushBind(pattern).
			Push(" ESCAPE '\\'))")
	}
	if q.Subject != nil {
		query.Push(" AND lower(t.subject) LIKE ").PushBind(containsPattern(*q.Subject)).Push(" ESCAPE '\\'")
	}
	if q.Label != nil {
		query.Push(" AND EXISTS (SELECT 1 FROM mail_thread_labels tl JOIN mail_labels l " +
			"ON l.id = tl.label_id WHERE tl.thread_id = t.id AND lower(l.name) = ").
			PushBind(strings.ToLower(*q.Label)).
			Push(")")
	}
	if q.Before != nil {
		query.Push(" AND t.last_message_at < ").PushBind(*q.Before)
	}
	if q.After != nil {
		query.Push(" AND t.last_message_at >= ").PushBind(*q.After)
	}
	if sel.expression != nil && sel.unified {
		if postgres {
			query.Push(" AND EXISTS (SELECT 1 FROM search_mail ms WHERE ms.rowid = t.row_id " +
				"AND ms.workspace_id = t.workspace_id " +
				"AND ms.search_vector @@ to_tsquery('orbit_search', ").
				PushBind(*sel.expression).
				Push("))")
		} else {
			query.Push(" AND t.row_id IN (SELECT rowid FROM search_mail WHERE search_mail MATCH ").
				PushBind(*sel.expression).
				Push(")")
		}
	} else if sel.expression != nil {
		if postgres {
			query.Push(" AND EXISTS (SELECT 1 FROM mail_search ms WHERE ms.rowid = t.row_id " +
				"AND ms.search_vector @@ to_tsquery('orbit_search', ").
				PushBind(*sel.expression).
				Push("))")
		} else {
			query.Push(" AND t.row_id IN (SELECT rowid FROM mail_search WHERE mail_search MATCH ").
				PushBind(*sel.expression).
				Push(")")
		}
	}
	order := sel.folders.orderColumn()
	if cursor != nil {
		query.Push(" AND (" + order + " < ").
			PushBind(cursor.LastMessageAt).
			Push(" OR (" + order + " = ").
			PushBind(cursor.LastMessageAt).
			Push(" AND t.id < ").
			PushBind(cursor.ID.String()).
			Push("))")
	}
	query.Push(" ORDER BY " + order + " DESC, t.id DESC LIMIT ").PushBind(int64(limit + 1))
	rows, err := tx.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, false, err
	}
	threads := []MailThreadSummary{}
	more := false
	for rows.Next() {
		if len(threads) == limit {
			more = true
			break
		}
		var threadID, mailboxID, folder string
		var lastMessageAt, messageCount int64
		var lastSentAt sql.NullInt64
		var hasAttachments, unread, starred db.Flag
		var thread MailThreadSummary
		if err := rows.Scan(&threadID, &mailboxID, &thread.Subject, &thread.Snippet, &lastMessageAt, &lastSentAt,
			&messageCount, &hasAttachments, &folder, &unread, &starred); err != nil {
			rows.Close()
			return nil, false, err
		}
		if thread.ID, err = parseID(threadID); err != nil {
			rows.Close()
			return nil, false, err
		}
		if thread.MailboxID, err = parseID(mailboxID); err != nil {
			rows.Close()
			return nil, false, err
		}
		parsedFolder, ok := ParseMailFolder(folder)
		if !ok {
			rows.Close()
			return nil, false, Invalid("folder")
		}
		thread.From = []MailPerson{}
		thread.LastMessageAt = timestamp.Millis(lastMessageAt)
		thread.LastSentAt = millisPtr(lastSentAt)
		thread.MessageCount = messageCount
		thread.Unread = bool(unread)
		thread.Starred = bool(starred)
		thread.Labels = []id.ID{}
		thread.HasAttachments = bool(hasAttachments)
		thread.Folder = parsedFolder
		thread.SentTo = []string{}
		threads = append(threads, thread)
	}
	if err := rows.Close(); err != nil {
		return nil, false, err
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if err := hydrate(ctx, tx, threads, sel.folders.kind == foldersSent); err != nil {
		return nil, false, err
	}
	return threads, more, nil
}

// hydrate adds the senders and labels to threads.
func hydrate(ctx context.Context, tx *sql.Tx, threads []MailThreadSummary, sent bool) error {
	if len(threads) == 0 {
		return nil
	}
	inThreads := func(head, tail string) *db.SqlBuilder {
		query := db.NewSqlBuilder(head)
		list := query.Separated(", ")
		for _, thread := range threads {
			list.PushBind(thread.ID.String())
		}
		query.Push(tail)
		return query
	}

	from := map[string][]MailPerson{}
	senders := inThreads("SELECT tm.thread_id, m.from_name, m.from_addr FROM mail_thread_messages tm "+
		"JOIN mail_messages m ON m.id = tm.message_id WHERE tm.thread_id IN (", ") ORDER BY m.received_at, m.id")
	if err := eachRow(ctx, tx, senders, func(rows *sql.Rows) error {
		var threadID string
		var name, address sql.NullString
		if err := rows.Scan(&threadID, &name, &address); err != nil {
			return err
		}
		if !address.Valid {
			return nil
		}
		people := from[threadID]
		if len(people) >= listSenders {
			return nil
		}
		for _, person := range people {
			if person.Address == address.String {
				return nil
			}
		}
		person := MailPerson{Address: address.String}
		if name.Valid {
			person.Name = &name.String
		}
		from[threadID] = append(people, person)
		return nil
	}); err != nil {
		return err
	}

	byThread := map[string][]id.ID{}
	labels := inThreads("SELECT tl.thread_id, tl.label_id FROM mail_thread_labels tl "+
		"JOIN mail_labels l ON l.id = tl.label_id WHERE tl.thread_id IN (", ") ORDER BY lower(l.name), l.id")
	if err := eachRow(ctx, tx, labels, func(rows *sql.Rows) error {
		var threadID, labelID string
		if err := rows.Scan(&threadID, &labelID); err != nil {
			return err
		}
		parsed, err := parseID(labelID)
		if err != nil {
			return err
		}
		byThread[threadID] = append(byThread[threadID], parsed)
		return nil
	}); err != nil {
		return err
	}

	// Sent rows show whom the newest message sent from the mailbox went to.
	sentTo := map[string][]string{}
	if sent {
		recipients := inThreads("SELECT tm.thread_id, m.to_addrs, m.cc_addrs FROM mail_thread_messages tm "+
			"JOIN mail_messages m ON m.id = tm.message_id "+
			"WHERE tm.outgoing = 1 AND tm.thread_id IN (", ") ORDER BY m.received_at, m.id")
		if err := eachRow(ctx, tx, recipients, func(rows *sql.Rows) error {
			var threadID, to, cc string
			if err := rows.Scan(&threadID, &to, &cc); err != nil {
				return err
			}
			addresses := []string{}
			for _, list := range []string{to, cc} {
				for _, person := range people(list) {
					seen := false
					for _, address := range addresses {
						if address == person.Address {
							seen = true
							break
						}
					}
					if !seen {
						addresses = append(addresses, person.Address)
					}
				}
			}
			// later rows are newer: the last message wins
			sentTo[threadID] = addresses
			return nil
		}); err != nil {
			return err
		}
	}
	for i := range threads {
		thread := &threads[i]
		key := thread.ID.String()
		if addresses, ok := sentTo[key]; ok {
			if len(addresses) > listSenders {
				thread.SentToMore = int64(len(addresses) - listSenders)
				addresses = addresses[:listSenders]
			}
			thread.SentTo = addresses
		}
		if people, ok := from[key]; ok {
			thread.From = people
		}
		if ids, ok := byThread[key]; ok {
			thread.Labels = ids
		}
	}
	return nil
}

// eachRow runs query and calls scan for each row.
func eachRow(ctx context.Context, tx *sql.Tx, query *db.SqlBuilder, scan func(*sql.Rows) error) error {
	rows, err := tx.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// people is [{"name", "address"}] as people; an entry without a string address is left out.
func people(list string) []MailPerson {
	var entries []json.RawMessage
	if err := json.Unmarshal([]byte(list), &entries); err != nil {
		return []MailPerson{}
	}
	out := []MailPerson{}
	for _, raw := range entries {
		var entry map[string]any
		_ = json.Unmarshal(raw, &entry)
		address, ok := entry["address"].(string)
		if !ok {
			continue
		}
		person := MailPerson{Address: address}
		if name, ok := entry["name"].(string); ok {
			person.Name = &name
		}
		out = append(out, person)
	}
	return out
}

// searchMaxTerms is the most terms of a search query.
const searchMaxTerms = 16

// isAlphanumeric is true for a letter or a number (Unicode Alphabetic or Numeric).
func isAlphanumeric(c rune) bool {
	return unicode.IsLetter(c) || unicode.IsNumber(c) || unicode.Is(unicode.Other_Alphabetic, c)
}

// ftsQuery builds an FTS5 query from user input without exposing FTS syntax: every whitespace-separated word becomes a
// quoted string, words without a letter or digit are dropped, the last word matches as a prefix, and all words
// must match. nil when nothing is searchable.
func ftsQuery(input string) *string {
	var terms []string
	for _, term := range strings.FieldsFunc(input, unicode.IsSpace) {
		// " separates tokens anyway; inside the quoted string it would end it.
		term = strings.ReplaceAll(term, "\"", " ")
		if strings.IndexFunc(term, isAlphanumeric) < 0 {
			continue
		}
		terms = append(terms, term)
		if len(terms) == searchMaxTerms {
			break
		}
	}
	if len(terms) == 0 {
		return nil
	}
	parts := make([]string, len(terms))
	for i, term := range terms {
		parts[i] = "\"" + term + "\""
		if i == len(terms)-1 {
			parts[i] += "*"
		}
	}
	out := strings.Join(parts, " ")
	return &out
}

// pgTsquery is the Postgres counterpart of
// ftsQuery: a to_tsquery('orbit_search', …) string. Every whitespace-separated term is split into alphanumeric
// runs like the unicode61 tokenizer; the runs of one term form a phrase, terms are ANDed, and the last run is a
// prefix. nil when nothing is searchable.
func pgTsquery(input string) *string {
	var terms []string
	for _, term := range strings.FieldsFunc(input, unicode.IsSpace) {
		runs := strings.FieldsFunc(term, func(c rune) bool { return !isAlphanumeric(c) })
		if len(runs) == 0 {
			continue
		}
		for i, run := range runs {
			runs[i] = strings.ToLower(run)
		}
		terms = append(terms, strings.Join(runs, " <-> "))
		if len(terms) == searchMaxTerms {
			break
		}
	}
	if len(terms) == 0 {
		return nil
	}
	terms[len(terms)-1] += ":*"
	out := strings.Join(terms, " & ")
	return &out
}
