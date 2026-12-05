package mailstore

// Drafts (spec §7, D13): a member's unsent messages, private to the author. A reply or forward draft belongs to
// a thread, and a member has one draft per thread (UNIQUE (thread_id, membership_id)); a new message has no
// thread and any number of drafts.
//
// A draft carries a version: a change must name the version it was made from, and a stale one is
// Conflict("draft_conflict"). The recipients are stored as plain addresses and are checked loosely here (the
// editor saves while the member types); the send checks them strictly.
//
// The files of a forward point at the attachments of the received message (source_attachment_id); their blob_id
// is the blob of the raw message, and the bytes of the part are read from it when the message is built. No bytes
// are copied here.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	draftsBodyMaxBytes    = 2_000_000
	draftsSubjectMaxChars = 998
	draftsRecipientsMax   = 100
	draftsAddressMaxChars = 320
	draftsFilesMax        = 50
)

// DraftMode is how a draft answers its thread (snake_case in JSON and in mail_drafts.mode).
type DraftMode string

const (
	DraftModeNew             DraftMode = "new"
	DraftModeReply           DraftMode = "reply"
	DraftModeReplyAll        DraftMode = "reply_all"
	DraftModeForward         DraftMode = "forward"
	DraftModeForwardAttached DraftMode = "forward_attached"
)

func (m DraftMode) AsStr() string { return string(m) }

func parseDraftMode(value string) (DraftMode, error) {
	switch mode := DraftMode(value); mode {
	case DraftModeNew, DraftModeReply, DraftModeReplyAll, DraftModeForward, DraftModeForwardAttached:
		return mode, nil
	}
	return "", Invalid("mode")
}

// UnmarshalJSON refuses a mode that is not known (a 400 in a request body).
func (m *DraftMode) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	mode, err := parseDraftMode(text)
	if err != nil {
		return errors.New("unknown draft mode")
	}
	*m = mode
	return nil
}

type DraftFile struct {
	ID          id.ID
	Filename    string
	ContentType string
	Size        int64
	ContentID   *string
	// AsLink: sent as a download link instead of an attachment.
	AsLink bool
	// SourceAttachmentID is the received attachment a forward copied this file from.
	SourceAttachmentID *id.ID
}

type Draft struct {
	ID              id.ID
	MailboxID       id.ID
	FromAddressID   id.ID
	ThreadID        *id.ID
	ParentMessageID *id.ID
	Mode            DraftMode
	To              []string
	Cc              []string
	Bcc             []string
	Subject         string
	BodyHTML        string
	Version         int64
	Files           []DraftFile
	CreatedAt       timestamp.Millis
	UpdatedAt       timestamp.Millis
}

// NewDraft is a new draft. A reply or forward names its ThreadID (and optionally the message answered; the
// newest of the thread when nil); a new message names its FromAddressID. Fields that are nil start from the
// defaults of the mode.
type NewDraft struct {
	Mode            DraftMode
	ThreadID        *id.ID
	ParentMessageID *id.ID
	FromAddressID   *id.ID
	To              *[]string
	Cc              *[]string
	Bcc             *[]string
	Subject         *string
	BodyHTML        *string
}

// DraftChange is a change to a draft; nil keeps the value. Version is the one the change was made from.
type DraftChange struct {
	Version       int64
	FromAddressID *id.ID
	Mode          *DraftMode
	To            *[]string
	Cc            *[]string
	Bcc           *[]string
	Subject       *string
	BodyHTML      *string
}

func listJSON(list []string) string {
	if list == nil {
		list = []string{}
	}
	encoded, err := jsonx.Marshal(list)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

func listOf(text string) []string {
	var list []string
	if err := json.Unmarshal([]byte(text), &list); err != nil || list == nil {
		return []string{}
	}
	return list
}

func draftsHasControl(text string) bool { return strings.IndexFunc(text, unicode.IsControl) >= 0 }

// draftsLower lower-cases ASCII letters only.
func draftsLower(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, text)
}

func cleanList(list []string, field string) ([]string, error) {
	if len(list) > draftsRecipientsMax {
		return nil, Invalid(field)
	}
	cleaned := make([]string, 0, len(list))
	for _, entry := range list {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if utf8.RuneCountInString(entry) > draftsAddressMaxChars || draftsHasControl(entry) {
			return nil, Invalid(field)
		}
		cleaned = append(cleaned, entry)
	}
	return cleaned, nil
}

func cleanSubject(subject string) (string, error) {
	subject = strings.TrimSpace(subject)
	if utf8.RuneCountInString(subject) > draftsSubjectMaxChars || draftsHasControl(subject) {
		return "", Invalid("subject")
	}
	return subject, nil
}

func draftsCleanBody(body string) (string, error) {
	if len(body) > draftsBodyMaxBytes {
		return "", Invalid("body_html")
	}
	return mail.CleanOutgoingHTML(body), nil
}

// cleanOptionalList is clean_list over an Option.
func cleanOptionalList(list *[]string, field string) (*[]string, error) {
	if list == nil {
		return nil, nil
	}
	cleaned, err := cleanList(*list, field)
	if err != nil {
		return nil, err
	}
	return &cleaned, nil
}

// cleanDraftText checks the optional subject and body of a new draft or a change.
func cleanDraftText(subject, body *string) (*string, *string, error) {
	var cleanedSubject, cleanedBody *string
	if subject != nil {
		cleaned, err := cleanSubject(*subject)
		if err != nil {
			return nil, nil, err
		}
		cleanedSubject = &cleaned
	}
	if body != nil {
		cleaned, err := draftsCleanBody(*body)
		if err != nil {
			return nil, nil, err
		}
		cleanedBody = &cleaned
	}
	return cleanedSubject, cleanedBody, nil
}

// draftRecipients are the cleaned to, cc and bcc of a new draft or a change.
type draftRecipients struct{ to, cc, bcc *[]string }

func cleanRecipients(to, cc, bcc *[]string) (draftRecipients, error) {
	var r draftRecipients
	var err error
	if r.to, err = cleanOptionalList(to, "to"); err != nil {
		return r, err
	}
	if r.cc, err = cleanOptionalList(cc, "cc"); err != nil {
		return r, err
	}
	if r.bcc, err = cleanOptionalList(bcc, "bcc"); err != nil {
		return r, err
	}
	return r, nil
}

func draftsOrList(list *[]string, fallback []string) []string {
	if list != nil {
		return *list
	}
	return fallback
}

func draftsOrString(value *string, fallback string) string {
	if value != nil {
		return *value
	}
	return fallback
}

// prefixed is `Re: x` / `Fwd: x`, without doubling a prefix the subject has already.
func prefixed(subject string, mode DraftMode) string {
	subject = strings.TrimSpace(subject)
	lower := draftsLower(subject)
	var has bool
	var prefix string
	switch mode {
	case DraftModeReply, DraftModeReplyAll:
		has, prefix = strings.HasPrefix(lower, "re:"), "Re: "
	case DraftModeForward, DraftModeForwardAttached:
		has, prefix = strings.HasPrefix(lower, "fwd:") || strings.HasPrefix(lower, "fw:"), "Fwd: "
	default:
		return subject
	}
	if has {
		return subject
	}
	return prefix + subject
}

// baseKey is the address with its +tag and case removed, to compare it with the addresses of a mailbox.
func baseKey(address string) string {
	lower := draftsLower(strings.TrimSpace(address))
	if at := strings.LastIndexByte(lower, '@'); at >= 0 {
		return mail.BaseLocal(lower[:at]) + "@" + lower[at+1:]
	}
	return lower
}

// distinctAddresses removes the addresses already in seen and the repeats (case-insensitive), keeping the order.
func distinctAddresses(list []string, seen map[string]bool) []string {
	kept := []string{}
	for _, address := range list {
		key := draftsLower(strings.TrimSpace(address))
		if seen[key] {
			continue
		}
		seen[key] = true
		kept = append(kept, address)
	}
	return kept
}

type draftsParent struct {
	id      id.ID
	from    *string
	replyTo []string
	to      []string
	cc      []string
	subject string
}

type draftDefaults struct {
	to, cc  []string
	subject string
}

// defaultsFor is the recipients and the subject a mode starts with. own are the base keys of the mailbox's
// addresses; they never appear as recipients.
func defaultsFor(mode DraftMode, parent *draftsParent, own map[string]bool) draftDefaults {
	fromSelf := parent.from != nil && own[baseKey(*parent.from)]
	var target []string
	switch {
	case fromSelf:
		target = append([]string{}, parent.to...)
	case len(parent.replyTo) == 0:
		if parent.from != nil {
			target = []string{*parent.from}
		}
	default:
		target = append([]string{}, parent.replyTo...)
	}
	var to, cc []string
	switch mode {
	case DraftModeReply:
		to = target
	case DraftModeReplyAll:
		to = target
		if !fromSelf {
			to = append(to, parent.to...)
		}
		cc = append([]string{}, parent.cc...)
	}
	strip := func(list []string) []string {
		kept := []string{}
		for _, address := range list {
			if !own[baseKey(address)] {
				kept = append(kept, address)
			}
		}
		return kept
	}
	seen := map[string]bool{}
	return draftDefaults{
		to:      distinctAddresses(strip(to), seen),
		cc:      distinctAddresses(strip(cc), seen),
		subject: prefixed(parent.subject, mode),
	}
}

func draftsEqualLists(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type draftsRow interface{ Scan(dest ...any) error }

func draftsFile(row draftsRow, extra ...any) (DraftFile, error) {
	var file DraftFile
	var asLink int64
	dest := append([]any{&file.ID, &file.Filename, &file.ContentType, &file.Size, &file.ContentID, &asLink,
		&file.SourceAttachmentID}, extra...)
	if err := row.Scan(dest...); err != nil {
		return DraftFile{}, err
	}
	file.AsLink = asLink != 0
	return file, nil
}

func scanDraft(row draftsRow) (Draft, error) {
	var d Draft
	var mode, to, cc, bcc string
	if err := row.Scan(&d.ID, &d.MailboxID, &d.FromAddressID, &d.ThreadID, &d.ParentMessageID, &mode, &to, &cc,
		&bcc, &d.Subject, &d.BodyHTML, &d.Version, &d.CreatedAt, &d.UpdatedAt); err != nil {
		return Draft{}, err
	}
	parsed, err := parseDraftMode(mode)
	if err != nil {
		return Draft{}, err
	}
	d.Mode, d.To, d.Cc, d.Bcc = parsed, listOf(to), listOf(cc), listOf(bcc)
	d.Files = []DraftFile{}
	return d, nil
}

const draftColumns = "id, mailbox_id, from_address_id, thread_id, parent_message_id, mode, " +
	"to_addrs, cc_addrs, bcc_addrs, subject, body_html, version, created_at, updated_at"
const fileColumns = "id, filename, content_type, size, content_id, as_link, source_attachment_id"

// loadDraft is the author's draft with its files; ErrNotFound for another member's.
func loadDraft(ctx context.Context, tx *sql.Tx, membershipID, draftID id.ID) (Draft, error) {
	draft, err := scanDraft(tx.QueryRowContext(ctx,
		"SELECT "+draftColumns+" FROM mail_drafts WHERE id = $1 AND membership_id = $2", draftID, membershipID))
	if errors.Is(err, sql.ErrNoRows) {
		return Draft{}, ErrNotFound
	}
	if err != nil {
		return Draft{}, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+fileColumns+" FROM mail_draft_files WHERE draft_id = $1 "+
		"ORDER BY created_at, id", draftID)
	if err != nil {
		return Draft{}, err
	}
	defer rows.Close()
	for rows.Next() {
		file, err := draftsFile(rows)
		if err != nil {
			return Draft{}, err
		}
		draft.Files = append(draft.Files, file)
	}
	return draft, rows.Err()
}

// ownKeys is the base keys of every address of the mailbox (its aliases too).
func ownKeys(ctx context.Context, tx *sql.Tx, mailboxID id.ID) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT a.local_part, d.name AS domain FROM mail_addresses a "+
		"JOIN mail_domains d ON d.id = a.domain_id WHERE a.mailbox_id = $1", mailboxID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	own := map[string]bool{}
	for rows.Next() {
		var local, domain string
		if err := rows.Scan(&local, &domain); err != nil {
			return nil, err
		}
		own[baseKey(local+"@"+domain)] = true
	}
	return own, rows.Err()
}

// draftsLoadParent is a message of the thread: the one named, else the newest. ErrNotFound when the thread has
// none.
func draftsLoadParent(ctx context.Context, tx *sql.Tx, threadID id.ID, messageID *id.ID) (*draftsParent, error) {
	query := db.NewSqlBuilder("SELECT m.id, m.from_addr, m.reply_to, m.to_addrs, m.cc_addrs, m.subject " +
		"FROM mail_thread_messages tm JOIN mail_messages m ON m.id = tm.message_id " +
		"WHERE tm.thread_id = ")
	query.PushBind(threadID.String())
	if messageID != nil {
		query.Push(" AND m.id = ")
		query.PushBind(messageID.String())
	}
	query.Push(" ORDER BY m.received_at DESC, m.id DESC LIMIT 1")
	var parent draftsParent
	var replyTo, to, cc string
	err := tx.QueryRowContext(ctx, query.SQL(), query.Args()...).Scan(&parent.id, &parent.from, &replyTo, &to, &cc,
		&parent.subject)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	parent.replyTo, parent.to, parent.cc = draftsAddressesOf(replyTo), draftsAddressesOf(to), draftsAddressesOf(cc)
	return &parent, nil
}

func draftsAddressesOf(list string) []string {
	addresses := []string{}
	for _, person := range people(list) {
		addresses = append(addresses, person.Address)
	}
	return addresses
}

// syncForwardFiles makes the forwarded files of a draft match its mode: a forward holds the attachments of the
// message answered, any other mode none.
func syncForwardFiles(ctx context.Context, tx *sql.Tx, workspaceID, draftID id.ID, parentID *id.ID, mode DraftMode,
	now timestamp.Millis) error {
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM mail_draft_files WHERE draft_id = $1 AND source_attachment_id IS NOT NULL", draftID); err != nil {
		return err
	}
	if parentID == nil || mode != DraftModeForward {
		return nil
	}
	var blob string
	err := tx.QueryRowContext(ctx, "SELECT r.blob_id FROM mail_messages m JOIN mail_receipts r ON r.id = m.receipt_id "+
		"WHERE m.id = $1", *parentID).Scan(&blob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	type attachment struct {
		id, sniffedType string
		filename        *string
		size            int64
		contentID       *string
	}
	rows, err := tx.QueryContext(ctx, "SELECT id, filename, sniffed_type, size, content_id FROM mail_attachments "+
		"WHERE message_id = $1 AND disposition = 'attachment' ORDER BY part_id", *parentID)
	if err != nil {
		return err
	}
	var attachments []attachment
	for rows.Next() {
		var a attachment
		if err := rows.Scan(&a.id, &a.filename, &a.sniffedType, &a.size, &a.contentID); err != nil {
			rows.Close()
			return err
		}
		attachments = append(attachments, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range attachments {
		name := "attachment"
		if a.filename != nil {
			if trimmed := strings.TrimSpace(*a.filename); trimmed != "" {
				name = trimmed
			}
		}
		name = draftsTakeChars(name, 255)
		if _, err := tx.ExecContext(ctx, "INSERT INTO mail_draft_files "+
			"(id, draft_id, workspace_id, blob_id, filename, content_type, size, content_id, "+
			"as_link, source_attachment_id, created_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 0, $9, $10)",
			id.New(), draftID, workspaceID, blob, name, a.sniffedType, a.size, a.contentID, a.id, now); err != nil {
			return err
		}
	}
	return nil
}

// draftsTakeChars is the first n characters of text (chars().take(n)).
func draftsTakeChars(text string, n int) string {
	count := 0
	for index := range text {
		if count == n {
			return text[:index]
		}
		count++
	}
	return text
}

func addressMailbox(ctx context.Context, tx *sql.Tx, addressID id.ID) (id.ID, error) {
	var mailboxID id.ID
	err := tx.QueryRowContext(ctx, "SELECT mailbox_id FROM mail_addresses WHERE id = $1", addressID).Scan(&mailboxID)
	if errors.Is(err, sql.ErrNoRows) {
		return id.ID{}, ErrNotFound
	}
	return mailboxID, err
}

// draftsOptionalID is one id column of a row that may be missing.
func draftsOptionalID(ctx context.Context, q db.Querier, query string, args ...any) (*id.ID, error) {
	var found id.ID
	err := q.QueryRowContext(ctx, query, args...).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &found, nil
}

// CreateDraft is a new draft of the member. For a reply or a forward (ThreadID) the member must read the thread's
// mailbox; the recipients, the subject and (for a forward) the files start from the message answered, and the
// From is the address that received it (ReplyFrom) or the mailbox's primary address. A member has one draft per
// thread: when there is one already, it is returned, and a different Mode changes its mode (see UpdateDraft); the
// other fields of new are then ignored. The flag is true when a draft was made. When another request made the
// thread's draft first, the result is Conflict("draft_conflict").
func (s *Store) CreateDraft(ctx context.Context, membershipID, workspaceID id.ID, new NewDraft) (Draft, bool, error) {
	lists, err := cleanRecipients(new.To, new.Cc, new.Bcc)
	if err != nil {
		return Draft{}, false, err
	}
	subject, body, err := cleanDraftText(new.Subject, new.BodyHTML)
	if err != nil {
		return Draft{}, false, err
	}
	if new.ThreadID == nil {
		created, err := s.createNewDraft(ctx, membershipID, workspaceID, &new, lists, subject, body)
		return created, err == nil, err
	}
	threadID := *new.ThreadID
	if new.Mode == DraftModeNew {
		return Draft{}, false, Invalid("mode")
	}
	mailboxID, err := s.ThreadMailbox(ctx, workspaceID, membershipID, threadID)
	if err != nil {
		return Draft{}, false, err
	}
	parent, existing, err := s.threadDraftOrParent(ctx, membershipID, threadID, new.ParentMessageID)
	if err != nil {
		return Draft{}, false, err
	}
	if existing != nil {
		current, err := s.GetDraft(ctx, membershipID, *existing)
		if err != nil {
			return Draft{}, false, err
		}
		if current.Mode == new.Mode {
			return current, false, nil
		}
		mode := new.Mode
		changed, err := s.UpdateDraft(ctx, membershipID, *existing, DraftChange{Version: current.Version, Mode: &mode})
		return changed, false, err
	}
	var fromAddress id.ID
	switch {
	case new.FromAddressID != nil:
		fromAddress = *new.FromAddressID
	default:
		replyFrom, err := s.ReplyFrom(ctx, membershipID, parent.id, mailboxID)
		if err != nil {
			return Draft{}, false, err
		}
		if replyFrom != nil {
			fromAddress = *replyFrom
		} else if fromAddress, err = s.primaryAddress(ctx, mailboxID); err != nil {
			return Draft{}, false, err
		}
	}
	now, err := s.databaseNow(ctx)
	if err != nil {
		return Draft{}, false, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return Draft{}, false, err
	}
	defer tx.Rollback()
	if err := checkSendable(ctx, tx, workspaceID, membershipID, fromAddress); err != nil {
		return Draft{}, false, err
	}
	addressBox, err := addressMailbox(ctx, tx, fromAddress)
	if err != nil {
		return Draft{}, false, err
	}
	if addressBox != mailboxID {
		return Draft{}, false, Invalid("from_address_id")
	}
	taken, err := draftsOptionalID(ctx, tx, "SELECT id FROM mail_drafts WHERE thread_id = $1 AND membership_id = $2",
		threadID, membershipID)
	if err != nil {
		return Draft{}, false, err
	}
	if taken != nil {
		// Another request made the draft in between; the caller can ask again.
		return Draft{}, false, Conflict("draft_conflict")
	}
	own, err := ownKeys(ctx, tx, mailboxID)
	if err != nil {
		return Draft{}, false, err
	}
	defaults := defaultsFor(new.Mode, parent, own)
	draftID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_drafts "+
		"(id, workspace_id, membership_id, mailbox_id, from_address_id, thread_id, "+
		"parent_message_id, mode, to_addrs, cc_addrs, bcc_addrs, subject, body_html, "+
		"version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, 1, $14, $14)",
		draftID, workspaceID, membershipID, mailboxID, fromAddress, threadID, parent.id, new.Mode.AsStr(),
		listJSON(draftsOrList(lists.to, defaults.to)), listJSON(draftsOrList(lists.cc, defaults.cc)),
		listJSON(draftsOrList(lists.bcc, nil)), draftsOrString(subject, defaults.subject), draftsOrString(body, ""),
		now); err != nil {
		return Draft{}, false, err
	}
	if err := syncForwardFiles(ctx, tx, workspaceID, draftID, &parent.id, new.Mode, now); err != nil {
		return Draft{}, false, err
	}
	created, err := loadDraft(ctx, tx, membershipID, draftID)
	if err != nil {
		return Draft{}, false, err
	}
	return created, true, tx.Commit()
}

// threadDraftOrParent is the read part of CreateDraft for a thread: the member's draft of the thread when there
// is one (DraftSending while it is held for sending), else the message answered.
func (s *Store) threadDraftOrParent(ctx context.Context, membershipID, threadID id.ID, parentMessageID *id.ID) (
	*draftsParent, *id.ID, error) {
	read, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer read.Rollback()
	existing, err := draftsOptionalID(ctx, read, "SELECT id FROM mail_drafts WHERE thread_id = $1 AND membership_id = $2",
		threadID, membershipID)
	if err != nil {
		return nil, nil, err
	}
	if existing != nil {
		sending, err := draftsOptionalID(ctx, read, "SELECT id FROM mail_outbound WHERE draft_id = $1 AND status = 'held'",
			*existing)
		if err != nil {
			return nil, nil, err
		}
		if sending != nil {
			return nil, nil, DraftSending(*sending)
		}
		return nil, existing, read.Commit()
	}
	parent, err := draftsLoadParent(ctx, read, threadID, parentMessageID)
	if err != nil {
		return nil, nil, err
	}
	return parent, nil, read.Commit()
}

// ThreadDraft is the member's draft of a thread, if any.
func (s *Store) ThreadDraft(ctx context.Context, membershipID, threadID id.ID) (*Draft, error) {
	found, err := draftsOptionalID(ctx, s.database.Pool(),
		"SELECT id FROM mail_drafts WHERE thread_id = $1 AND membership_id = $2", threadID, membershipID)
	if err != nil || found == nil {
		return nil, err
	}
	draft, err := s.GetDraft(ctx, membershipID, *found)
	if err != nil {
		return nil, err
	}
	return &draft, nil
}

func (s *Store) createNewDraft(ctx context.Context, membershipID, workspaceID id.ID, new *NewDraft,
	lists draftRecipients, subject, body *string) (Draft, error) {
	if new.Mode != DraftModeNew || new.ParentMessageID != nil {
		return Draft{}, Invalid("mode")
	}
	if new.FromAddressID == nil {
		return Draft{}, Invalid("from_address_id")
	}
	fromAddress := *new.FromAddressID
	now, err := s.databaseNow(ctx)
	if err != nil {
		return Draft{}, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return Draft{}, err
	}
	defer tx.Rollback()
	if err := checkSendable(ctx, tx, workspaceID, membershipID, fromAddress); err != nil {
		return Draft{}, err
	}
	mailboxID, err := addressMailbox(ctx, tx, fromAddress)
	if err != nil {
		return Draft{}, err
	}
	draftID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_drafts "+
		"(id, workspace_id, membership_id, mailbox_id, from_address_id, mode, to_addrs, "+
		"cc_addrs, bcc_addrs, subject, body_html, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, 'new', $6, $7, $8, $9, $10, 1, $11, $11)",
		draftID, workspaceID, membershipID, mailboxID, fromAddress, listJSON(draftsOrList(lists.to, nil)),
		listJSON(draftsOrList(lists.cc, nil)), listJSON(draftsOrList(lists.bcc, nil)), draftsOrString(subject, ""),
		draftsOrString(body, ""), now); err != nil {
		return Draft{}, err
	}
	created, err := loadDraft(ctx, tx, membershipID, draftID)
	if err != nil {
		return Draft{}, err
	}
	return created, tx.Commit()
}

func (s *Store) primaryAddress(ctx context.Context, mailboxID id.ID) (id.ID, error) {
	found, err := draftsOptionalID(ctx, s.database.Pool(), "SELECT id FROM mail_addresses WHERE mailbox_id = $1 "+
		"ORDER BY CASE kind WHEN 'primary' THEN 0 ELSE 1 END, local_part LIMIT 1", mailboxID)
	if err != nil {
		return id.ID{}, err
	}
	if found == nil {
		return id.ID{}, ErrNotFound
	}
	return *found, nil
}

// GetDraft is the member's draft; ErrNotFound for another member's.
func (s *Store) GetDraft(ctx context.Context, membershipID, draftID id.ID) (Draft, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return Draft{}, err
	}
	defer tx.Rollback()
	found, err := loadDraft(ctx, tx, membershipID, draftID)
	if err != nil {
		return Draft{}, err
	}
	return found, tx.Commit()
}

// ListDrafts is the member's drafts, the most recently changed first; with mailbox, only that mailbox's.
func (s *Store) ListDrafts(ctx context.Context, membershipID id.ID, mailbox *id.ID) ([]Draft, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	query := db.NewSqlBuilder("SELECT " + draftColumns + " FROM mail_drafts WHERE NOT EXISTS (SELECT 1 FROM mail_outbound o " +
		"WHERE o.draft_id = mail_drafts.id AND o.status = 'held') AND membership_id = ")
	query.PushBind(membershipID.String())
	if mailbox != nil {
		query.Push(" AND mailbox_id = ")
		query.PushBind(mailbox.String())
	}
	query.Push(" ORDER BY updated_at DESC, id DESC")
	rows, err := tx.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, err
	}
	drafts := []Draft{}
	for rows.Next() {
		draft, err := scanDraft(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		drafts = append(drafts, draft)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	fileRows, err := tx.QueryContext(ctx, "SELECT f.id, f.filename, f.content_type, f.size, f.content_id, "+
		"f.as_link, f.source_attachment_id, f.draft_id FROM mail_draft_files f "+
		"JOIN mail_drafts d ON d.id = f.draft_id WHERE d.membership_id = $1 "+
		"ORDER BY f.created_at, f.id", membershipID)
	if err != nil {
		return nil, err
	}
	files := map[id.ID][]DraftFile{}
	for fileRows.Next() {
		var draftID id.ID
		file, err := draftsFile(fileRows, &draftID)
		if err != nil {
			fileRows.Close()
			return nil, err
		}
		files[draftID] = append(files[draftID], file)
	}
	fileRows.Close()
	if err := fileRows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for i := range drafts {
		if list, ok := files[drafts[i].ID]; ok {
			drafts[i].Files = list
		}
	}
	return drafts, nil
}

// UpdateDraft changes a draft of the member. Conflict("draft_conflict") when change.Version is not the current
// one. A new From must pass the same send-as check as on create (and, for a thread draft, be an address of the
// thread's mailbox, D13).
//
// A different Mode (between reply, reply all and the forwards of a thread draft) gives the recipients (together)
// and the subject (on its own) of the new mode only while the member has not edited them (they still equal what
// the old mode made); the forwarded files follow the mode.
func (s *Store) UpdateDraft(ctx context.Context, membershipID, draftID id.ID, change DraftChange) (Draft, error) {
	lists, err := cleanRecipients(change.To, change.Cc, change.Bcc)
	if err != nil {
		return Draft{}, err
	}
	subject, body, err := cleanDraftText(change.Subject, change.BodyHTML)
	if err != nil {
		return Draft{}, err
	}
	now, err := s.databaseNow(ctx)
	if err != nil {
		return Draft{}, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return Draft{}, err
	}
	defer tx.Rollback()
	current, err := loadDraft(ctx, tx, membershipID, draftID)
	if err != nil {
		return Draft{}, err
	}
	if err := ensureEditable(ctx, tx, membershipID, draftID); err != nil {
		return Draft{}, err
	}
	if current.Version != change.Version {
		return Draft{}, Conflict("draft_conflict")
	}
	var workspaceID id.ID
	if err := tx.QueryRowContext(ctx, "SELECT workspace_id FROM mail_drafts WHERE id = $1", draftID).
		Scan(&workspaceID); err != nil {
		return Draft{}, err
	}
	mailboxID, fromAddress := current.MailboxID, current.FromAddressID
	if change.FromAddressID != nil && *change.FromAddressID != current.FromAddressID {
		address := *change.FromAddressID
		if err := checkSendable(ctx, tx, workspaceID, membershipID, address); err != nil {
			return Draft{}, err
		}
		addressBox, err := addressMailbox(ctx, tx, address)
		if err != nil {
			return Draft{}, err
		}
		if current.ThreadID != nil && addressBox != current.MailboxID {
			return Draft{}, Invalid("from_address_id")
		}
		mailboxID, fromAddress = addressBox, address
	}
	mode := current.Mode
	newTo, newCc, newSubject := current.To, current.Cc, current.Subject
	syncFiles := false
	if change.Mode != nil && *change.Mode != current.Mode {
		requested := *change.Mode
		if current.ThreadID == nil || requested == DraftModeNew {
			return Draft{}, Invalid("mode")
		}
		if current.ParentMessageID != nil {
			parent, err := draftsLoadParent(ctx, tx, *current.ThreadID, current.ParentMessageID)
			if err != nil {
				return Draft{}, err
			}
			own, err := ownKeys(ctx, tx, current.MailboxID)
			if err != nil {
				return Draft{}, err
			}
			old := defaultsFor(current.Mode, parent, own)
			fresh := defaultsFor(requested, parent, own)
			// The recipients move together; the subject on its own.
			if draftsEqualLists(current.To, old.to) && draftsEqualLists(current.Cc, old.cc) {
				newTo, newCc = fresh.to, fresh.cc
			}
			if current.Subject == old.subject {
				newSubject = fresh.subject
			}
		}
		mode = requested
		// A draft whose parent is gone keeps its files: nothing to copy them from.
		syncFiles = current.ParentMessageID != nil
	}
	result, err := tx.ExecContext(ctx, "UPDATE mail_drafts SET mailbox_id = $1, from_address_id = $2, mode = $3, "+
		"to_addrs = $4, cc_addrs = $5, bcc_addrs = $6, subject = $7, body_html = $8, "+
		"version = version + 1, updated_at = $9 "+
		"WHERE id = $10 AND membership_id = $11 AND version = $12",
		mailboxID, fromAddress, mode.AsStr(), listJSON(draftsOrList(lists.to, newTo)), listJSON(draftsOrList(lists.cc, newCc)),
		listJSON(draftsOrList(lists.bcc, current.Bcc)), draftsOrString(subject, newSubject), draftsOrString(body, current.BodyHTML),
		now, draftID, membershipID, change.Version)
	if err != nil {
		return Draft{}, err
	}
	if affected, err := result.RowsAffected(); err != nil {
		return Draft{}, err
	} else if affected != 1 {
		return Draft{}, Conflict("draft_conflict")
	}
	if syncFiles {
		if err := syncForwardFiles(ctx, tx, workspaceID, draftID, current.ParentMessageID, mode, now); err != nil {
			return Draft{}, err
		}
	}
	updated, err := loadDraft(ctx, tx, membershipID, draftID)
	if err != nil {
		return Draft{}, err
	}
	return updated, tx.Commit()
}

func (s *Store) DeleteDraft(ctx context.Context, membershipID, draftID id.ID) error {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := loadDraft(ctx, tx, membershipID, draftID); err != nil {
		return err
	}
	if err := ensureEditable(ctx, tx, membershipID, draftID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM mail_drafts WHERE id = $1 AND membership_id = $2",
		draftID, membershipID)
	if err != nil {
		return err
	}
	if affected, err := result.RowsAffected(); err != nil {
		return err
	} else if affected == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// AuthorizeDraftFile is ErrNotFound unless the draft is the member's; for a route that reads an upload next.
func (s *Store) AuthorizeDraftFile(ctx context.Context, membershipID, draftID id.ID) error {
	_, err := s.GetDraft(ctx, membershipID, draftID)
	return err
}

// AddDraftFile attaches a staged upload to the member's draft. The caller discards the upload when this fails.
// The upload's size limit (ORBIT_UPLOAD_MAX_FILE_BYTES) was checked while staging.
func (s *Store) AddDraftFile(ctx context.Context, membershipID, workspaceID, draftID id.ID, upload *files.StagedUpload,
	contentID *string) (DraftFile, error) {
	// Checked again in the transaction; here it keeps a refused request from storing its bytes.
	if err := s.AuthorizeDraftFile(ctx, membershipID, draftID); err != nil {
		return DraftFile{}, err
	}
	finalization, err := s.uploads.BeginFinalization(ctx)
	if err != nil {
		return DraftFile{}, uploadError(err)
	}
	defer finalization.Close()
	prepared, err := finalization.Prepare(ctx, upload)
	if err != nil {
		return DraftFile{}, uploadError(err)
	}
	now, err := s.databaseNow(ctx)
	if err != nil {
		return DraftFile{}, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return DraftFile{}, err
	}
	defer tx.Rollback()
	found, err := draftsOptionalID(ctx, tx,
		"SELECT id FROM mail_drafts WHERE id = $1 AND membership_id = $2 AND workspace_id = $3",
		draftID, membershipID, workspaceID)
	if err != nil {
		return DraftFile{}, err
	}
	if found == nil {
		return DraftFile{}, ErrNotFound
	}
	if err := ensureEditable(ctx, tx, membershipID, draftID); err != nil {
		return DraftFile{}, err
	}
	var count int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM mail_draft_files WHERE draft_id = $1", draftID).
		Scan(&count); err != nil {
		return DraftFile{}, err
	}
	if count >= draftsFilesMax {
		return DraftFile{}, Unprocessable("draft_files_limit")
	}
	blob, err := finalization.FinalizeBlobInTransaction(ctx, tx, prepared, now)
	if err != nil {
		return DraftFile{}, uploadError(err)
	}
	fileID := id.New()
	if upload.SizeBytes > 1<<63-1 {
		return DraftFile{}, Invalid("file")
	}
	size := int64(upload.SizeBytes)
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_draft_files "+
		"(id, draft_id, workspace_id, blob_id, filename, content_type, size, content_id, "+
		"as_link, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 0, $9)",
		fileID, draftID, workspaceID, blob.ID, upload.DisplayName, upload.DetectedMediaType, size, contentID,
		now); err != nil {
		return DraftFile{}, err
	}
	if err := touch(ctx, tx, draftID, now); err != nil {
		return DraftFile{}, err
	}
	if err := tx.Commit(); err != nil {
		return DraftFile{}, err
	}
	return DraftFile{ID: fileID, Filename: upload.DisplayName, ContentType: upload.DetectedMediaType, Size: size,
		ContentID: contentID}, nil
}

// OpenDraftFile is the stored bytes of an uploaded file of the member's draft, for the editor preview.
// ErrNotFound for another member's draft, a file that is not on it and a forwarded file: that one points at the
// received message's sealed raw blob, which is never served as it is. The caller closes the reader.
func (s *Store) OpenDraftFile(ctx context.Context, membershipID, draftID, fileID id.ID) (DraftFile, io.ReadCloser,
	error) {
	var storageKey string
	file, err := draftsFile(s.database.Pool().QueryRowContext(ctx,
		"SELECT f.id, f.filename, f.content_type, f.size, f.content_id, f.as_link, "+
			"f.source_attachment_id, b.storage_key "+
			"FROM mail_draft_files f "+
			"JOIN mail_drafts d ON d.id = f.draft_id "+
			"JOIN attachment_blobs b ON b.id = f.blob_id "+
			"WHERE f.id = $1 AND f.draft_id = $2 AND d.membership_id = $3 "+
			"AND f.source_attachment_id IS NULL AND b.deleted_at IS NULL",
		fileID, draftID, membershipID), &storageKey)
	if errors.Is(err, sql.ErrNoRows) {
		return DraftFile{}, nil, ErrNotFound
	}
	if err != nil {
		return DraftFile{}, nil, err
	}
	reader, err := s.uploads.OpenBlob(ctx, storageKey)
	if err != nil {
		if blobMissing(err) {
			return DraftFile{}, nil, ErrNotFound
		}
		return DraftFile{}, nil, err
	}
	return file, reader, nil
}

func (s *Store) RemoveDraftFile(ctx context.Context, membershipID, draftID, fileID id.ID) error {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := ensureEditable(ctx, tx, membershipID, draftID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM mail_draft_files WHERE id = $1 AND draft_id = $2 "+
		"AND draft_id IN (SELECT id FROM mail_drafts WHERE id = $2 AND membership_id = $3)",
		fileID, draftID, membershipID)
	if err != nil {
		return err
	}
	if affected, err := result.RowsAffected(); err != nil {
		return err
	} else if affected == 0 {
		return ErrNotFound
	}
	if err := touch(ctx, tx, draftID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SetFileAsLink sends a file as a download link instead of an attachment, or back.
func (s *Store) SetFileAsLink(ctx context.Context, membershipID, draftID, fileID id.ID, asLink bool) (DraftFile,
	error) {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return DraftFile{}, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return DraftFile{}, err
	}
	defer tx.Rollback()
	if err := ensureEditable(ctx, tx, membershipID, draftID); err != nil {
		return DraftFile{}, err
	}
	if asLink {
		// A forwarded file is a part of a received message, not an Orbit upload: it has no file of its own to
		// link to (it stays an attachment).
		var source, contentID *string
		err := tx.QueryRowContext(ctx, "SELECT source_attachment_id, content_id FROM mail_draft_files "+
			"WHERE id = $1 AND draft_id = $2", fileID, draftID).Scan(&source, &contentID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return DraftFile{}, err
		case source != nil:
			return DraftFile{}, Unprocessable("link_forwarded")
		// An inline image is part of the body: it must travel with the message.
		case contentID != nil && strings.TrimSpace(*contentID) != "":
			return DraftFile{}, Unprocessable("link_inline")
		}
	}
	var flag int64
	if asLink {
		flag = 1
	}
	result, err := tx.ExecContext(ctx, "UPDATE mail_draft_files SET as_link = $1 WHERE id = $2 AND draft_id = $3 "+
		"AND draft_id IN (SELECT id FROM mail_drafts WHERE id = $3 AND membership_id = $4)",
		flag, fileID, draftID, membershipID)
	if err != nil {
		return DraftFile{}, err
	}
	if affected, err := result.RowsAffected(); err != nil {
		return DraftFile{}, err
	} else if affected == 0 {
		return DraftFile{}, ErrNotFound
	}
	if err := touch(ctx, tx, draftID, now); err != nil {
		return DraftFile{}, err
	}
	file, err := draftsFile(tx.QueryRowContext(ctx, "SELECT "+fileColumns+" FROM mail_draft_files WHERE id = $1",
		fileID))
	if err != nil {
		return DraftFile{}, err
	}
	return file, tx.Commit()
}

// ensureEditable is Conflict("draft_sending") while the draft is held for sending: it must be cancelled (undone)
// first, so a held message cannot skip the checks of the send.
func ensureEditable(ctx context.Context, tx *sql.Tx, membershipID, draftID id.ID) error {
	// Ownership first: another member's draft is ErrNotFound, held or not.
	owned, err := draftsOptionalID(ctx, tx, "SELECT id FROM mail_drafts WHERE id = $1 AND membership_id = $2",
		draftID, membershipID)
	if err != nil {
		return err
	}
	if owned == nil {
		return ErrNotFound
	}
	held, err := draftsOptionalID(ctx, tx, "SELECT id FROM mail_outbound WHERE draft_id = $1 AND status = 'held'", draftID)
	if err != nil {
		return err
	}
	if held != nil {
		return Conflict("draft_sending")
	}
	return nil
}

// touch: a change of the files moves the draft up the list without a new version (the editor's text is
// unchanged, so a file change must not make its next save a conflict).
func touch(ctx context.Context, tx *sql.Tx, draftID id.ID, now timestamp.Millis) error {
	_, err := tx.ExecContext(ctx, "UPDATE mail_drafts SET updated_at = $1 WHERE id = $2", now, draftID)
	return err
}
