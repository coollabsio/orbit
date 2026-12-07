package mailstore

// The threads of a mailbox (spec §6.3, §5.10): which thread a new message joins, how it is filed, the
// thread's counts and its search row. Everything runs in the transaction of the ingest (received mail,
// threadsFile) or of the release (sent mail, fileOutgoing).
//
// last_incoming_at and last_sent_at keep the newest received and sent message of a thread: Sent lists threads by
// last_sent_at, and Archive leaves out threads with nothing received.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// SearchBodyBytes is the bytes of the bodies of a thread kept in its search row (256 KB).
const SearchBodyBytes = 256 * 1024

// Candidate threads looked at for one message.
const candidateThreads int64 = 20

// Messages read for a thread's participants and search row.
const threadMessagesRead int64 = 1000

// incoming is Incoming: what the threading needs of a new message.
type incoming struct {
	messageID id.ID
	rawSHA256 string
	// In-Reply-To and References, without duplicates.
	threadIDs         []string
	subject           string
	normalizedSubject string
	// The From address (lower case).
	sender *string
	// The From domain is one of the workspace's domains.
	senderInside   bool
	receivedAt     timestamp.Millis
	snippet        string
	hasAttachments bool
	// spamReason sends a received message to Spam: "dmarc_fail", "spf_fail", or "" for the inbox.
	spamReason string
}

// spamReason is the reason a received message goes to Spam, or "": DMARC failed, or SPF failed and no DMARC
// policy applies (no From domain record). A DMARC pass (aligned DKIM) wins over an SPF fail, as forwarding breaks SPF.
func spamReason(auth mail.AuthOutcome) string {
	switch {
	case auth.Dmarc.Result == mail.DmarcFail:
		return "dmarc_fail"
	case auth.Dmarc.Result == mail.DmarcNone && auth.Spf == mail.VerdictFail:
		return "spf_fail"
	}
	return ""
}

// filed is Filed: a message filed into a mailbox, its thread and the users to tell.
type filed struct {
	threadID  id.ID
	newThread bool
	users     []id.ID
}

func boolInt(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

// delivered is whether the mailbox already has these bytes.
func delivered(ctx context.Context, tx *sql.Tx, mailboxID id.ID, rawSHA256 string) (bool, error) {
	var one int64
	err := tx.QueryRowContext(ctx, "SELECT 1 FROM mail_thread_messages WHERE mailbox_id = $1 AND raw_sha256 = $2",
		mailboxID.String(), rawSHA256).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// threadsFile files the message into mailboxID, once: nil when the mailbox already has these bytes
// (the dedupe key (mailbox_id, raw_sha256)), so a re-run changes nothing.
func threadsFile(ctx context.Context, tx *sql.Tx, backend db.Backend, workspaceID, mailboxID id.ID,
	message *incoming, domains []string, now timestamp.Millis) (*filed, error) {
	if done, err := delivered(ctx, tx, mailboxID, message.rawSHA256); err != nil || done {
		return nil, err
	}

	found, err := findThread(ctx, tx, workspaceID, mailboxID, message)
	if err != nil {
		return nil, err
	}
	var threadID id.ID
	newThread, external := false, false
	if found != nil {
		threadID = *found
		first, err := firstMessage(ctx, tx, threadID)
		if err != nil {
			return nil, err
		}
		if first != nil && first.from != nil {
			switch {
			// A thread the mailbox started by sending: a message from outside the workspace's domains is
			// external unless its sender is someone the mailbox wrote to (To or Cc of one of its sent
			// messages). Being in the thread through a received message is not enough, so an outsider who
			// joined once is marked every time.
			case first.outgoing && isInside(*first.from, domains):
				if !message.senderInside {
					if message.sender == nil {
						external = true
					} else {
						wrote, err := writtenTo(ctx, tx, threadID, *message.sender)
						if err != nil {
							return nil, err
						}
						external = !wrote
					}
				}
			case !first.outgoing:
				external = isInside(*first.from, domains) && !message.senderInside
			}
		}
	} else {
		if threadID, err = createThread(ctx, tx, workspaceID, mailboxID, message, false, now); err != nil {
			return nil, err
		}
		newThread = true
	}

	result, err := tx.ExecContext(ctx, "INSERT INTO mail_thread_messages (thread_id, message_id, mailbox_id, "+
		"raw_sha256, external, created_at) VALUES ($1, $2, $3, $4, $5, $6) "+
		"ON CONFLICT (mailbox_id, raw_sha256) DO NOTHING",
		threadID.String(), message.messageID.String(), mailboxID.String(), message.rawSHA256, boolInt(external),
		int64(now))
	if err != nil {
		return nil, err
	}
	if inserted, err := result.RowsAffected(); err != nil {
		return nil, err
	} else if inserted == 0 {
		// Checked above inside this serialized transaction; kept as a guard.
		return nil, nil
	}
	if !newThread {
		if err := addToThread(ctx, tx, threadID, message, now); err != nil {
			return nil, err
		}
	}
	if err := IndexThread(ctx, tx, backend, threadID); err != nil {
		return nil, err
	}
	users, err := mailboxUsers(ctx, tx, mailboxID)
	if err != nil {
		return nil, err
	}
	return &filed{threadID: threadID, newThread: newThread, users: users}, nil
}

// findThread is find_thread: the thread of the mailbox that message replies to (spec §6.3): a thread with a
// message whose Message-ID is in In-Reply-To or References, kept only when the normalized subject matches or the
// sender is a participant (From, To or Cc of its messages). The thread with the newest matching message wins. A
// message bound for Spam (DMARC or SPF failed) joins only a spam thread, so a forged reply cannot land in a thread of
// the inbox.
func findThread(ctx context.Context, tx *sql.Tx, workspaceID, mailboxID id.ID, message *incoming) (*id.ID, error) {
	if len(message.threadIDs) == 0 {
		return nil, nil
	}
	query := db.NewSqlBuilder("SELECT t.id, t.normalized_subject, MAX(m.received_at) AS matched_at " +
		"FROM mail_messages m " +
		"JOIN mail_thread_messages tm ON tm.message_id = m.id " +
		"JOIN mail_threads t ON t.id = tm.thread_id " +
		"WHERE m.workspace_id = ")
	query.PushBind(workspaceID.String()).
		Push(" AND tm.mailbox_id = ").
		PushBind(mailboxID.String()).
		Push(" AND m.message_id_header IN (")
	ids := query.Separated(", ")
	for _, threadID := range message.threadIDs {
		ids.PushBind(threadID)
	}
	query.Push(")")
	if message.spamReason != "" {
		query.Push(" AND t.folder = 'spam'")
	}
	query.Push(" GROUP BY t.id, t.normalized_subject ORDER BY matched_at DESC, t.id DESC LIMIT ").
		PushBind(candidateThreads)
	rows, err := tx.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		id      string
		subject string
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		var matchedAt sql.NullInt64
		if err := rows.Scan(&c.id, &c.subject, &matchedAt); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, c := range candidates {
		threadID, err := parseID(c.id)
		if err != nil {
			return nil, err
		}
		if c.subject == message.normalizedSubject {
			return &threadID, nil
		}
		if message.sender != nil {
			participant, err := isParticipant(ctx, tx, threadID, *message.sender)
			if err != nil {
				return nil, err
			}
			if participant {
				return &threadID, nil
			}
		}
	}
	return nil, nil
}

// isParticipant is whether address is in From, To or Cc of a message of the thread.
func isParticipant(ctx context.Context, tx *sql.Tx, threadID id.ID, address string) (bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT m.from_addr, m.to_addrs, m.cc_addrs FROM mail_thread_messages tm "+
		"JOIN mail_messages m ON m.id = tm.message_id WHERE tm.thread_id = $1 LIMIT $2",
		threadID.String(), threadMessagesRead)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var from sql.NullString
		var to, cc string
		if err := rows.Scan(&from, &to, &cc); err != nil {
			return false, err
		}
		if from.Valid && from.String == address {
			return true, nil
		}
		for _, list := range []string{to, cc} {
			for _, found := range addresses(list) {
				if found == address {
					return true, nil
				}
			}
		}
	}
	return false, rows.Err()
}

// writtenTo is whether address is in To or Cc of a message the mailbox sent in the thread.
func writtenTo(ctx context.Context, tx *sql.Tx, threadID id.ID, address string) (bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT m.to_addrs, m.cc_addrs FROM mail_thread_messages tm "+
		"JOIN mail_messages m ON m.id = tm.message_id "+
		"WHERE tm.thread_id = $1 AND tm.outgoing = 1 LIMIT $2", threadID.String(), threadMessagesRead)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var to, cc string
		if err := rows.Scan(&to, &cc); err != nil {
			return false, err
		}
		for _, list := range []string{to, cc} {
			for _, found := range addresses(list) {
				if asciiEqualFold(found, address) {
					return true, nil
				}
			}
		}
	}
	return false, rows.Err()
}

// asciiEqualFold compares two strings, ignoring the case of ASCII letters.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

type firstOfThread struct {
	from     *string
	outgoing bool
}

// firstMessage is the From address of the thread's first message, and whether the mailbox sent it.
func firstMessage(ctx context.Context, tx *sql.Tx, threadID id.ID) (*firstOfThread, error) {
	var from sql.NullString
	var outgoing int64
	err := tx.QueryRowContext(ctx, "SELECT m.from_addr, tm.outgoing FROM mail_thread_messages tm "+
		"JOIN mail_messages m ON m.id = tm.message_id "+
		"WHERE tm.thread_id = $1 ORDER BY m.received_at, m.id LIMIT 1", threadID.String()).Scan(&from, &outgoing)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	first := &firstOfThread{outgoing: outgoing != 0}
	if from.Valid {
		first.from = &from.String
	}
	return first, nil
}

// createThread is create_thread: a new thread holding message. A received message goes to the inbox (to Spam
// when DMARC or SPF failed); a sent one to the archive, so it is not in the inbox until someone answers.
func createThread(ctx context.Context, tx *sql.Tx, workspaceID, mailboxID id.ID, message *incoming, outgoing bool,
	now timestamp.Millis) (id.ID, error) {
	threadID := id.New()
	folder := "inbox"
	var spamReason *string
	switch {
	case outgoing:
		folder = "archive"
	case message.spamReason != "":
		folder = "spam"
		spamReason = &message.spamReason
	}
	at := int64(message.receivedAt)
	var lastSentAt, lastIncomingAt *int64
	if outgoing {
		lastSentAt = &at
	} else {
		lastIncomingAt = &at
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO mail_threads (id, workspace_id, mailbox_id, subject, "+
		"normalized_subject, folder, spam_reason, last_message_at, message_count, has_attachments, snippet, "+
		"last_sent_at, last_incoming_at, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 1, $9, $10, $11, $12, $13, $14)",
		threadID.String(), workspaceID.String(), mailboxID.String(), message.subject, message.normalizedSubject,
		folder, spamReason, at, boolInt(message.hasAttachments), message.snippet, lastSentAt, lastIncomingAt,
		int64(now), int64(now))
	return threadID, err
}

// addToThread is add_to_thread: counts, snippet and time of a thread that got the received message. A new
// message brings an archived thread back to the inbox; a thread in Spam or Trash stays there.
func addToThread(ctx context.Context, tx *sql.Tx, threadID id.ID, message *incoming, now timestamp.Millis) error {
	at := int64(message.receivedAt)
	// Every right-hand side reads the row as it was before this update.
	_, err := tx.ExecContext(ctx, "UPDATE mail_threads SET message_count = message_count + 1, "+
		"snippet = CASE WHEN $1 >= last_message_at THEN $2 ELSE snippet END, "+
		"last_message_at = CASE WHEN $3 > last_message_at THEN $4 ELSE last_message_at END, "+
		"has_attachments = CASE WHEN $5 = 1 THEN 1 ELSE has_attachments END, "+
		"folder = CASE WHEN folder = 'archive' THEN 'inbox' ELSE folder END, "+
		"last_incoming_at = CASE WHEN last_incoming_at IS NULL OR $6 > last_incoming_at "+
		"THEN $7 ELSE last_incoming_at END, "+
		"updated_at = $8 WHERE id = $9",
		at, message.snippet, at, at, boolInt(message.hasAttachments), at, at, int64(now), threadID.String())
	return err
}

// fileOutgoing is file_outgoing: files a message the mailbox sent (spec §5.10): a reply joins threadID (when the
// thread is still the mailbox's) and leaves the thread in its folder; a new message starts a thread in the
// archive. The message is marked outgoing; the thread's last_sent_at moves. nil when the mailbox already has
// these bytes.
func fileOutgoing(ctx context.Context, tx *sql.Tx, backend db.Backend, workspaceID, mailboxID id.ID,
	threadID *id.ID, message *incoming, now timestamp.Millis) (*filed, error) {
	if done, err := delivered(ctx, tx, mailboxID, message.rawSHA256); err != nil || done {
		return nil, err
	}
	var existing *id.ID
	if threadID != nil {
		var found string
		err := tx.QueryRowContext(ctx, "SELECT id FROM mail_threads WHERE id = $1 AND mailbox_id = $2",
			threadID.String(), mailboxID.String()).Scan(&found)
		switch {
		case err == nil:
			parsed, err := parseID(found)
			if err != nil {
				return nil, err
			}
			existing = &parsed
		case !errors.Is(err, sql.ErrNoRows):
			return nil, err
		}
	}
	var thread id.ID
	newThread := false
	if existing != nil {
		thread = *existing
	} else {
		var err error
		if thread, err = createThread(ctx, tx, workspaceID, mailboxID, message, true, now); err != nil {
			return nil, err
		}
		newThread = true
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_thread_messages (thread_id, message_id, mailbox_id, "+
		"raw_sha256, external, outgoing, created_at) VALUES ($1, $2, $3, $4, 0, 1, $5)",
		thread.String(), message.messageID.String(), mailboxID.String(), message.rawSHA256, int64(now)); err != nil {
		return nil, err
	}
	if !newThread {
		at := int64(message.receivedAt)
		if _, err := tx.ExecContext(ctx, "UPDATE mail_threads SET message_count = message_count + 1, "+
			"snippet = CASE WHEN $1 >= last_message_at THEN $2 ELSE snippet END, "+
			"last_message_at = CASE WHEN $3 > last_message_at THEN $4 ELSE last_message_at END, "+
			"has_attachments = CASE WHEN $5 = 1 THEN 1 ELSE has_attachments END, "+
			"last_sent_at = CASE WHEN last_sent_at IS NULL OR $6 > last_sent_at "+
			"THEN $7 ELSE last_sent_at END, "+
			"updated_at = $8 WHERE id = $9",
			at, message.snippet, at, at, boolInt(message.hasAttachments), at, at, int64(now),
			thread.String()); err != nil {
			return nil, err
		}
	}
	if err := IndexThread(ctx, tx, backend, thread); err != nil {
		return nil, err
	}
	users, err := mailboxUsers(ctx, tx, mailboxID)
	if err != nil {
		return nil, err
	}
	return &filed{threadID: thread, newThread: newThread, users: users}, nil
}

// IndexThread is index_thread: replaces the thread's search row: its subject, the names and addresses of the
// people, and the first SearchBodyBytes of the bodies, oldest message first. The same statements work on the
// SQLite FTS5 table and its Postgres twin. `search_mail` (unified search) gets the same text with the workspace
// (the token `w` + id on SQLite). backend is the database's (a transaction does not tell it).
func IndexThread(ctx context.Context, tx *sql.Tx, backend db.Backend, threadID id.ID) error {
	var rowID int64
	var subject, workspaceID string
	if err := tx.QueryRowContext(ctx, "SELECT row_id, subject, workspace_id FROM mail_threads WHERE id = $1",
		threadID.String()).Scan(&rowID, &subject, &workspaceID); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT m.from_name, m.from_addr, m.to_addrs, m.cc_addrs, "+
		"substr(m.body_text, 1, CAST($1 AS INTEGER)) AS body FROM mail_thread_messages tm "+
		"JOIN mail_messages m ON m.id = tm.message_id WHERE tm.thread_id = $2 "+
		"ORDER BY m.received_at, m.id LIMIT $3", int64(SearchBodyBytes), threadID.String(), threadMessagesRead)
	if err != nil {
		return err
	}
	people := map[string]struct{}{}
	var body strings.Builder
	for rows.Next() {
		var name, address sql.NullString
		var to, cc, text string
		if err := rows.Scan(&name, &address, &to, &cc, &text); err != nil {
			rows.Close()
			return err
		}
		if name.Valid {
			people[name.String] = struct{}{}
		}
		if address.Valid {
			people[address.String] = struct{}{}
		}
		for _, list := range []string{to, cc} {
			for _, person := range peopleOf(list) {
				for _, value := range person {
					if value != nil {
						people[*value] = struct{}{}
					}
				}
			}
		}
		if body.Len() < SearchBodyBytes {
			if body.Len() > 0 {
				body.WriteByte('\n')
			}
			body.WriteString(text)
			if body.Len() > SearchBodyBytes {
				cut := body.String()
				truncate(&cut, SearchBodyBytes)
				body.Reset()
				body.WriteString(cut)
			}
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	sorted := make([]string, 0, len(people))
	for person := range people {
		sorted = append(sorted, person)
	}
	sort.Strings(sorted)
	if _, err := tx.ExecContext(ctx, "DELETE FROM mail_search WHERE rowid = $1", rowID); err != nil {
		return err
	}
	peopleText, bodyText := strings.Join(sorted, " "), body.String()
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_search (rowid, subject, people, body) VALUES ($1, $2, $3, $4)",
		rowID, subject, peopleText, bodyText); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM search_mail WHERE rowid = $1", rowID); err != nil {
		return err
	}
	workspace, column := workspaceID, "workspace_id"
	if backend != db.Postgres {
		workspace, column = searchtext.WorkspaceToken(workspaceID), "ws"
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO search_mail (rowid, "+column+", subject, people, body) "+
		"VALUES ($1, $2, $3, $4, $5)", rowID, workspace, subject, peopleText, bodyText)
	return err
}

// mailboxUsers is mailbox_users: the users who read the mailbox (its members' users).
func mailboxUsers(ctx context.Context, tx *sql.Tx, mailboxID id.ID) ([]id.ID, error) {
	rows, err := tx.QueryContext(ctx, "SELECT ms.user_id FROM mailbox_members mm JOIN memberships ms "+
		"ON ms.id = mm.membership_id WHERE mm.mailbox_id = $1 ORDER BY ms.user_id", mailboxID.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	users := []id.ID{}
	for rows.Next() {
		var user string
		if err := rows.Scan(&user); err != nil {
			return nil, err
		}
		parsed, err := parseID(user)
		if err != nil {
			return nil, err
		}
		users = append(users, parsed)
	}
	return users, rows.Err()
}

// isInside is is_inside: whether the domain of address is one of domains.
func isInside(address string, domains []string) bool {
	at := strings.LastIndexByte(address, '@')
	if at < 0 {
		return false
	}
	domain := address[at+1:]
	for _, name := range domains {
		if asciiEqualFold(name, domain) {
			return true
		}
	}
	return false
}

// addresses is the addresses of a JSON list of {"name", "address"}.
func addresses(list string) []string {
	var out []string
	for _, person := range peopleOf(list) {
		if person[1] != nil {
			out = append(out, *person[1])
		}
	}
	return out
}

// peopleOf is people_of: [name, address] of each entry of a JSON list of {"name", "address"}.
func peopleOf(list string) [][2]*string {
	var entries []json.RawMessage
	if err := json.Unmarshal([]byte(list), &entries); err != nil {
		return nil
	}
	out := make([][2]*string, 0, len(entries))
	for _, raw := range entries {
		var entry map[string]any
		_ = json.Unmarshal(raw, &entry)
		text := func(key string) *string {
			if value, ok := entry[key].(string); ok {
				return &value
			}
			return nil
		}
		out = append(out, [2]*string{text("name"), text("address")})
	}
	return out
}

// truncate cuts text to at most bytes bytes, at a character boundary.
func truncate(text *string, bytes int) {
	if len(*text) > bytes {
		end := bytes
		for end > 0 && !utf8.RuneStart((*text)[end]) {
			end--
		}
		*text = (*text)[:end]
	}
}
