package mailstore

// Reading mail (spec §6–§8): the thread list, a thread with its messages, the caller's changes to
// threads (folder, read, star, labels) and the unread counts. A member reads only the mailboxes they are a member
// of; a guest reads none.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/searchindex"
)

// ThreadPageDefault is the threads in a page when the caller names no limit.
const ThreadPageDefault = 50

// ThreadPageMax is the largest page, and the most threads one bulk change takes.
const ThreadPageMax = 100

// MailFolder is a folder of a mailbox (snake_case in JSON and in mail_threads.folder).
type MailFolder string

const (
	MailFolderInbox   MailFolder = "inbox"
	MailFolderArchive MailFolder = "archive"
	MailFolderSpam    MailFolder = "spam"
	// Purged 30 days after it was trashed.
	MailFolderTrash MailFolder = "trash"
)

func (f MailFolder) AsStr() string { return string(f) }

// ParseMailFolder parses a MailFolder name.
func ParseMailFolder(value string) (MailFolder, bool) {
	switch MailFolder(value) {
	case MailFolderInbox, MailFolderArchive, MailFolderSpam, MailFolderTrash:
		return MailFolder(value), true
	}
	return "", false
}

// UnmarshalJSON accepts only the four folder names.
func (f *MailFolder) UnmarshalJSON(data []byte) error {
	return unmarshalVariant(data, (*string)(f), "inbox", "archive", "spam", "trash")
}

// MailPerson is a name and an address from a mail header.
type MailPerson struct {
	Name *string `json:"name"`
	// Lower case.
	Address string `json:"address"`
}

// MailThreadSummary is a row of the thread list, as the caller sees it (unread and starred are the caller's own).
type MailThreadSummary struct {
	ID        id.ID  `json:"id"`
	MailboxID id.ID  `json:"mailbox_id"`
	Subject   string `json:"subject"`
	Snippet   string `json:"snippet"`
	// The distinct senders, first sender first (at most 5).
	From          []MailPerson     `json:"from"`
	LastMessageAt timestamp.Millis `json:"last_message_at"`
	// The last message sent from the mailbox; null when it sent none (Sent is ordered by it).
	LastSentAt   *timestamp.Millis `json:"last_sent_at"`
	MessageCount int64             `json:"message_count"`
	// A message arrived after the caller last read the thread.
	Unread  bool `json:"unread"`
	Starred bool `json:"starred"`
	// Label ids, by label name.
	Labels []id.ID `json:"labels"`
	// A message has an attachment that is not an inline image.
	HasAttachments bool       `json:"has_attachments"`
	Folder         MailFolder `json:"folder"`
	// Sent view: the To and Cc addresses of the newest message sent (at most 5).
	SentTo []string `json:"sent_to"`
	// Sent view: how many more recipients SentTo leaves out.
	SentToMore int64 `json:"sent_to_more"`
}

type MailThreadPage struct {
	Items []MailThreadSummary `json:"items"`
	// Pass as cursor for the next page; null on the last one.
	Cursor *string `json:"cursor"`
}

// MailAuthResult is an SPF, DKIM or DMARC result (lowercase in JSON).
type MailAuthResult string

const (
	MailAuthResultPass      MailAuthResult = "pass"
	MailAuthResultFail      MailAuthResult = "fail"
	MailAuthResultSoftfail  MailAuthResult = "softfail"
	MailAuthResultNeutral   MailAuthResult = "neutral"
	MailAuthResultNone      MailAuthResult = "none"
	MailAuthResultTemperror MailAuthResult = "temperror"
	MailAuthResultPermerror MailAuthResult = "permerror"
)

func authResultOfDmarc(verdict mail.DmarcVerdict) MailAuthResult {
	switch verdict.Result {
	case mail.DmarcPass:
		return MailAuthResultPass
	case mail.DmarcFail:
		return MailAuthResultFail
	case mail.DmarcTempError:
		return MailAuthResultTemperror
	}
	return MailAuthResultNone
}

// MailAuthSummary is what the checks found when the message arrived.
type MailAuthSummary struct {
	Spf  MailAuthResult `json:"spf"`
	Dkim MailAuthResult `json:"dkim"`
	// pass, fail, none or temperror.
	Dmarc MailAuthResult `json:"dmarc"`
	// The From domain that DMARC proved (only when it passed).
	AlignedDomain *string `json:"aligned_domain"`
}

// MailAuthSummaryFromOutcome makes a MailAuthSummary: the summary of a check result (the health card's
// test message). A Verdict has the same lowercase names as MailAuthResult.
func MailAuthSummaryFromOutcome(outcome mail.AuthOutcome) MailAuthSummary {
	return MailAuthSummary{Spf: MailAuthResult(outcome.Spf), Dkim: MailAuthResult(outcome.Dkim),
		Dmarc: authResultOfDmarc(outcome.Dmarc), AlignedDomain: outcome.AlignedDomain}
}

// authOutcomeOf reads a receipt's auth JSON as AuthOutcome: spf, dkim, dmarc and temp_error are
// required, the verdicts must be known, the domains are null or text.
func authOutcomeOf(auth string) (mail.AuthOutcome, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(auth), &fields); err != nil || fields == nil {
		return mail.AuthOutcome{}, false
	}
	var outcome mail.AuthOutcome
	verdict := func(key string, into *mail.Verdict) bool {
		raw, ok := fields[key]
		if !ok || json.Unmarshal(raw, into) != nil {
			return false
		}
		switch *into {
		case mail.VerdictPass, mail.VerdictFail, mail.VerdictSoftFail, mail.VerdictNeutral, mail.VerdictNone,
			mail.VerdictTempError, mail.VerdictPermError:
			return true
		}
		return false
	}
	optional := func(key string, into **string) bool {
		raw, ok := fields[key]
		return !ok || json.Unmarshal(raw, into) == nil
	}
	dmarc, ok := fields["dmarc"]
	temp, tempOK := fields["temp_error"]
	if !verdict("spf", &outcome.Spf) || !verdict("dkim", &outcome.Dkim) || !ok ||
		json.Unmarshal(dmarc, &outcome.Dmarc) != nil || !tempOK || json.Unmarshal(temp, &outcome.TempError) != nil ||
		string(temp) == "null" || !optional("aligned_domain", &outcome.AlignedDomain) ||
		!optional("spf_domain", &outcome.SpfDomain) || !optional("dkim_domain", &outcome.DkimDomain) ||
		!optional("from_domain", &outcome.FromDomain) {
		return mail.AuthOutcome{}, false
	}
	return outcome, true
}

// mailAuthSummaryOf makes a MailAuthSummary from a receipt.
func mailAuthSummaryOf(auth string) MailAuthSummary {
	if outcome, ok := authOutcomeOf(auth); ok {
		return MailAuthSummaryFromOutcome(outcome)
	}
	// Local delivery ({"local":true}): signed by a domain of this instance, not checked.
	var value map[string]any
	if json.Unmarshal([]byte(auth), &value) == nil && value["local"] == true {
		return MailAuthSummary{Spf: MailAuthResultNone, Dkim: MailAuthResultPass, Dmarc: MailAuthResultNone}
	}
	return MailAuthSummary{Spf: MailAuthResultNone, Dkim: MailAuthResultNone, Dmarc: MailAuthResultNone}
}

type MailAttachmentView struct {
	ID       id.ID   `json:"id"`
	Filename *string `json:"filename"`
	// The type detected from the bytes (served).
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	// An inline part (an image in the HTML body).
	Inline bool `json:"inline"`
	// Without <>.
	ContentID *string `json:"content_id"`
}

// MailMessageView is a message of a thread.
type MailMessageView struct {
	ID   id.ID       `json:"id"`
	From *MailPerson `json:"from"`
	// The Sender address, when it differs from From.
	Sender  *string      `json:"sender"`
	ReplyTo []MailPerson `json:"reply_to"`
	To      []MailPerson `json:"to"`
	Cc      []MailPerson `json:"cc"`
	Subject string       `json:"subject"`
	// The Date header, when it parsed.
	SentAt     *timestamp.Millis `json:"sent_at"`
	ReceivedAt timestamp.Millis  `json:"received_at"`
	BodyText   string            `json:"body_text"`
	// The message has an HTML body (shown in the sandboxed frame from view-url).
	HasHTML     bool                 `json:"has_html"`
	Attachments []MailAttachmentView `json:"attachments"`
	Auth        MailAuthSummary      `json:"auth"`
	// The sender's domain is not a domain of the workspace.
	FromExternal bool `json:"from_external"`
	// Came from outside the workspace into a thread that started inside it.
	External bool `json:"external"`
	// Remote images load at once: the caller chose it for this sender and DMARC passed.
	LoadImagesDefault bool `json:"load_images_default"`
	// The display name of the member whose name the sender uses with an address that is not theirs.
	LookalikeMember *string `json:"lookalike_member"`
	// Why the message shows as plain text only (parse_failed, limit).
	Warning *string `json:"warning"`
	// The files this message sends as links: only for the member who sent it.
	FileLinks []MailFileLinkView `json:"file_links"`
	// How an outgoing message went, per recipient; null for received mail.
	Delivery *MailDelivery `json:"delivery"`
}

type MailThreadDetail struct {
	Thread MailThreadSummary `json:"thread"`
	// Oldest first.
	Messages []MailMessageView `json:"messages"`
}

// MailboxUnread is the unread threads of a mailbox in each folder, for the caller.
type MailboxUnread struct {
	MailboxID id.ID `json:"mailbox_id"`
	Inbox     int64 `json:"inbox"`
	Archive   int64 `json:"archive"`
	Spam      int64 `json:"spam"`
	Trash     int64 `json:"trash"`
}

type MailCounts struct {
	// The mailboxes the caller reads, by name.
	Mailboxes []MailboxUnread `json:"mailboxes"`
}

// MailboxWithUnread is one entry of MailOverview.Mailboxes (a Mailbox and its unread count).
type MailboxWithUnread struct {
	Mailbox Mailbox
	Unread  int64
}

// MailOverview is what the mail app needs at start: the caller's mailboxes, the labels and whether the caller
// manages mail.
type MailOverview struct {
	// Each with its unread inbox threads.
	Mailboxes []MailboxWithUnread
	Labels    []Label
	CanManage bool
}

// ThreadListInput is what the caller asks for in a thread list.
type ThreadListInput struct {
	// One mailbox; all the caller reads when nil.
	MailboxID *id.ID
	// Without a folder: the inbox, or with LabelID or Starred every folder but Spam and Trash.
	Folder  *MailFolder
	LabelID *id.ID
	Starred bool
	// Only the threads the caller has not read (the folder's Unread switch).
	Unread bool
	// Sent (spec §5.10): threads with mail sent from the mailbox, by the last one sent, in every folder but
	// Trash. Not with Folder.
	Sent   bool
	Cursor *string
	Limit  *int
}

// ThreadChange is a change to threads; nil and empty lists keep the value.
type ThreadChange struct {
	// Moving to Trash keeps the folder to restore; moving out of it clears the trash time.
	Folder *MailFolder
	// Back from Trash to the folder it came from (the inbox when unknown).
	Restore      bool
	Read         *bool
	Starred      *bool
	AddLabels    []id.ID
	RemoveLabels []id.ID
}

// mailReader is Reader: the caller as a member of the workspace.
type mailReader struct {
	membershipID id.ID
	actor        policy.Actor
}

// reader is the caller as a member of the workspace; ErrNotFound for an outsider, a guest or a trashed
// workspace.
func reader(ctx context.Context, tx *sql.Tx, workspaceID, userID id.ID) (*mailReader, error) {
	var membershipID, role string
	var permissions sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT ms.id, ms.role, wr.permissions FROM memberships ms "+
		"JOIN workspaces w ON w.id = ms.workspace_id "+
		"LEFT JOIN workspace_roles wr ON wr.id = ms.custom_role_id "+
		"WHERE ms.workspace_id = $1 AND ms.user_id = $2 AND w.deleted_at IS NULL",
		workspaceID.String(), userID.String()).Scan(&membershipID, &role, &permissions)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	parsed, err := parseID(membershipID)
	if err != nil {
		return nil, err
	}
	workspaceRole, ok := policy.ParseWorkspaceRole(role)
	if !ok {
		return nil, ErrNotFound
	}
	var stored *string
	if permissions.Valid {
		stored = &permissions.String
	}
	// Mail has no project: only the workspace-wide permissions count.
	actor := policy.NewActor(userID, workspaceRole).
		WithCustomRole(access.ParsePermissions(stored), policy.NewProjectGrants(nil))
	// A guest sees only chat.
	if actor.IsGuest() {
		return nil, ErrNotFound
	}
	return &mailReader{membershipID: parsed, actor: actor}, nil
}

// checkMailbox is ErrNotFound unless the membership reads the mailbox of the workspace.
func checkMailbox(ctx context.Context, tx *sql.Tx, workspaceID, membershipID, mailboxID id.ID) error {
	var found string
	err := tx.QueryRowContext(ctx, "SELECT mb.id FROM mailboxes mb JOIN mailbox_members mm ON mm.mailbox_id = mb.id "+
		"WHERE mb.id = $1 AND mb.workspace_id = $2 AND mm.membership_id = $3",
		mailboxID.String(), workspaceID.String(), membershipID.String()).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func pageLimit(limit *int) (int, error) {
	if limit == nil {
		return ThreadPageDefault, nil
	}
	if *limit >= 1 && *limit <= ThreadPageMax {
		return *limit, nil
	}
	return 0, Invalid("limit")
}

// page is a page of threads; the cursor holds the time the list is ordered by (last_sent_at for Sent).
func page(threads []MailThreadSummary, more, sent bool) MailThreadPage {
	result := MailThreadPage{Items: threads}
	if more && len(threads) > 0 {
		last := threads[len(threads)-1]
		at := last.LastMessageAt
		if sent && last.LastSentAt != nil {
			at = *last.LastSentAt
		}
		cursor := ThreadCursor{LastMessageAt: int64(at), ID: last.ID}.Encode()
		result.Cursor = &cursor
	}
	return result
}

type workspaceMember struct {
	membershipID id.ID
	displayName  string
	email        string
}

// lookalike is the member a display name imitates: name equals a member's display name (trimmed, any case) and
// address is none of that member's addresses (login email, addresses of the mailboxes they read).
func lookalike(ctx context.Context, tx *sql.Tx, members []workspaceMember, name, address string) (*string, error) {
	wanted := strings.ToLower(strings.TrimSpace(name))
	if wanted == "" {
		return nil, nil
	}
	var imitated *string
	for _, member := range members {
		if strings.ToLower(strings.TrimSpace(member.displayName)) != wanted {
			continue
		}
		if asciiEqualFold(member.email, address) {
			return nil, nil
		}
		rows, err := tx.QueryContext(ctx, "SELECT a.local_part, d.name FROM mailbox_members mm "+
			"JOIN mail_addresses a ON a.mailbox_id = mm.mailbox_id "+
			"JOIN mail_domains d ON d.id = a.domain_id WHERE mm.membership_id = $1", member.membershipID.String())
		if err != nil {
			return nil, err
		}
		own := false
		for rows.Next() {
			var local, domain string
			if err := rows.Scan(&local, &domain); err != nil {
				rows.Close()
				return nil, err
			}
			if asciiEqualFold(local+"@"+domain, address) {
				own = true
			}
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if own {
			return nil, nil
		}
		if imitated == nil {
			trimmed := strings.TrimSpace(member.displayName)
			imitated = &trimmed
		}
	}
	return imitated, nil
}

func (s *Store) postgres() bool { return s.database.Backend() == db.Postgres }

// ListThreads is list_threads: the thread list (spec §7): one mailbox the caller reads, or all of them.
func (s *Store) ListThreads(ctx context.Context, workspaceID, userID id.ID, input ThreadListInput) (MailThreadPage, error) {
	limit, err := pageLimit(input.Limit)
	if err != nil {
		return MailThreadPage{}, err
	}
	var cursor *ThreadCursor
	if input.Cursor != nil {
		parsed, err := ParseThreadCursor(*input.Cursor)
		if err != nil {
			return MailThreadPage{}, err
		}
		cursor = &parsed
	}
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return MailThreadPage{}, err
	}
	defer tx.Rollback()
	r, err := reader(ctx, tx, workspaceID, userID)
	if err != nil {
		return MailThreadPage{}, err
	}
	if input.MailboxID != nil {
		if err := checkMailbox(ctx, tx, workspaceID, r.membershipID, *input.MailboxID); err != nil {
			return MailThreadPage{}, err
		}
	}
	var f folders
	switch {
	case input.Folder != nil && input.Sent:
		return MailThreadPage{}, Invalid("sent")
	case input.Folder != nil:
		f = folders{kind: foldersOne, folder: *input.Folder}
	case input.Sent:
		f = folders{kind: foldersSent}
	case input.LabelID != nil || input.Starred:
		f = folders{kind: foldersKept}
	default:
		f = folders{kind: foldersOne, folder: MailFolderInbox}
	}
	sel := newSelection(f)
	sel.mailboxID = input.MailboxID
	sel.labelID = input.LabelID
	sel.query.Starred = input.Starred
	sel.query.Unread = input.Unread
	threads, more, err := selectThreads(ctx, tx, s.postgres(), workspaceID, r.membershipID, &sel, cursor, limit)
	if err != nil {
		return MailThreadPage{}, err
	}
	if err := tx.Commit(); err != nil {
		return MailThreadPage{}, err
	}
	return page(threads, more, input.Sent), nil
}

// SearchThreads is search_threads: search (spec §8.3) over the mailboxes the caller reads; an empty page when q
// names nothing to look for.
func (s *Store) SearchThreads(ctx context.Context, workspaceID, userID id.ID, query MailQuery, cursor *string,
	limit *int) (MailThreadPage, error) {
	size, err := pageLimit(limit)
	if err != nil {
		return MailThreadPage{}, err
	}
	var after *ThreadCursor
	if cursor != nil {
		parsed, err := ParseThreadCursor(*cursor)
		if err != nil {
			return MailThreadPage{}, err
		}
		after = &parsed
	}
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return MailThreadPage{}, err
	}
	defer tx.Rollback()
	r, err := reader(ctx, tx, workspaceID, userID)
	if err != nil {
		return MailThreadPage{}, err
	}
	filled, err := searchindex.Filled(ctx, tx, searchindex.Mail.Source)
	if err != nil {
		return MailThreadPage{}, err
	}
	var unified *unifiedSearch
	if filled {
		unified = &unifiedSearch{workspaceID: workspaceID, words: searchtext.Parse(query.Text, nil),
			mode: searchtext.ModeAll}
	}
	sel := searchSelection(query, s.postgres(), unified)
	if sel == nil {
		return page([]MailThreadSummary{}, false, false), nil
	}
	threads, more, err := selectThreads(ctx, tx, s.postgres(), workspaceID, r.membershipID, sel, after, size)
	if err != nil {
		return MailThreadPage{}, err
	}
	if err := tx.Commit(); err != nil {
		return MailThreadPage{}, err
	}
	return page(threads, more, false), nil
}

// threadTexts are the texts of thread its tier score reads besides the subject: the snippet, then each sender
// as "name address".
func threadTexts(thread *MailThreadSummary) []string {
	texts := make([]string, 0, 1+len(thread.From))
	texts = append(texts, thread.Snippet)
	for _, person := range thread.From {
		name := ""
		if person.Name != nil {
			name = *person.Name
		}
		texts = append(texts, name+" "+person.Address)
	}
	return texts
}

// SearchThreadsRelevant is search_threads_relevant: SearchThreads, the most relevant first (subject before
// people before text, then newer): one page of the newest matches, without a cursor.
func (s *Store) SearchThreadsRelevant(ctx context.Context, workspaceID, userID id.ID, query MailQuery,
	limit *int) (MailThreadPage, error) {
	size, err := pageLimit(limit)
	if err != nil {
		return MailThreadPage{}, err
	}
	words := searchtext.Parse(query.Text, nil)
	read := min(size*3, ThreadPageMax)
	result, err := s.SearchThreads(ctx, workspaceID, userID, query, nil, &read)
	if err != nil {
		return MailThreadPage{}, err
	}
	type scored struct {
		score  searchtext.Score
		thread MailThreadSummary
	}
	ranked := make([]scored, len(result.Items))
	for position, thread := range result.Items {
		ranked[position] = scored{score: searchtext.Rank(words, thread.Subject, threadTexts(&thread), false),
			thread: thread}
	}
	// stable: the newer first within a score
	slices.SortStableFunc(ranked, func(a, b scored) int { return a.score.Compare(b.score) })
	items := make([]MailThreadSummary, 0, min(size, len(ranked)))
	for _, entry := range ranked[:min(size, len(ranked))] {
		items = append(items, entry.thread)
	}
	result.Items = items
	result.Cursor = nil
	return result, nil
}

// mailQueryOf is ⌘K's mail filters as mail's own operators, with text as the words; false for a folder that
// is not one.
func mailQueryOf(text string, filter *searchindex.MailFilter) (MailQuery, bool) {
	query := MailQuery{Text: text, From: filter.From, To: filter.To, Subject: filter.Subject, Label: filter.Label,
		Unread: filter.Unread, Starred: filter.Starred, HasAttachment: filter.HasAttachment, Before: filter.Before,
		After: filter.After}
	if filter.Folder != nil {
		folder, ok := ParseMailFolder(*filter.Folder)
		if !ok {
			return MailQuery{}, false
		}
		query.Folder = &folder
	}
	return query, true
}

// SearchThreadsRanked is search_threads_ranked: threads of the mailboxes the caller reads whose subject, people
// or text match words in mode (Spam and Trash left out), scored in tiers (subject as the title), newer first
// within a tier: for ⌘K. Nothing before the unified index is filled, except the strict mode.
func (s *Store) SearchThreadsRanked(ctx context.Context, workspaceID, userID id.ID, words searchtext.Query,
	filters *searchindex.Filters, mode searchtext.Mode, corrected bool,
	limit int) (searchindex.Found[MailThreadSummary], error) {
	none := searchindex.Found[MailThreadSummary]{Items: []searchindex.Ranked[MailThreadSummary]{}}
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return none, err
	}
	defer tx.Rollback()
	r, err := reader(ctx, tx, workspaceID, userID)
	if err != nil {
		return none, err
	}
	filled, err := searchindex.Filled(ctx, tx, searchindex.Mail.Source)
	if err != nil {
		return none, err
	}
	if !filled && (mode != searchtext.ModeAll || corrected) {
		return none, nil
	}
	// ⌘K's filters, as mail's own operators
	var filter searchindex.MailFilter
	if filters != nil {
		filter = filters.Mail
	}
	query, ok := mailQueryOf(words.Text, &filter)
	if !ok {
		return none, nil
	}
	var unified *unifiedSearch
	if filled {
		unified = &unifiedSearch{workspaceID: workspaceID, words: words, mode: mode}
	}
	sel := searchSelection(query, s.postgres(), unified)
	if sel == nil {
		return none, nil
	}
	// the newest CAP matches are the candidates, as for the other kinds: an older subject match must not lose
	// its place to newer text matches before the ranking
	threads, _, err := selectThreads(ctx, tx, s.postgres(), workspaceID, r.membershipID, sel, nil, searchindex.CAP)
	if err != nil {
		return none, err
	}
	if err := tx.Commit(); err != nil {
		return none, err
	}
	items := make([]searchindex.Ranked[MailThreadSummary], len(threads))
	for position, thread := range threads {
		items[position] = searchindex.Ranked[MailThreadSummary]{
			Item:      thread,
			Score:     searchtext.Rank(words, thread.Subject, threadTexts(&thread), corrected),
			Rank:      float64(position),
			UpdatedAt: int64(thread.LastMessageAt),
		}
	}
	// CAP rows read: Finish marks a full read as Capped
	return searchindex.Finish(items, len(threads), limit), nil
}

// ThreadsByIDs is threads_by_ids: the threads of ids the caller reads now (recent items), newest first.
func (s *Store) ThreadsByIDs(ctx context.Context, workspaceID, userID id.ID, ids []id.ID) ([]MailThreadSummary, error) {
	if len(ids) == 0 {
		return []MailThreadSummary{}, nil
	}
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r, err := reader(ctx, tx, workspaceID, userID)
	if err != nil {
		return nil, err
	}
	sel := newSelection(folders{kind: foldersAny})
	sel.threadIDs, sel.hasIDs = slices.Clone(ids), true
	threads, _, err := selectThreads(ctx, tx, s.postgres(), workspaceID, r.membershipID, &sel, nil, len(ids))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return threads, nil
}

type threadMessageRow struct {
	id                 string
	fromName, fromAddr sql.NullString
	sender             sql.NullString
	replyTo, to, cc    string
	subject            string
	sentAt             sql.NullInt64
	receivedAt         int64
	bodyText           string
	htmlPart           sql.NullInt64
	warning            sql.NullString
	external           db.Flag
	auth               string
}

func nullString(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	return &value.String
}

// GetThread is get_thread: a thread with its messages, oldest first.
func (s *Store) GetThread(ctx context.Context, workspaceID, userID, threadID id.ID) (MailThreadDetail, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return MailThreadDetail{}, err
	}
	defer tx.Rollback()
	r, err := reader(ctx, tx, workspaceID, userID)
	if err != nil {
		return MailThreadDetail{}, err
	}
	sel := newSelection(folders{kind: foldersAny})
	sel.threadIDs, sel.hasIDs = []id.ID{threadID}, true
	threads, _, err := selectThreads(ctx, tx, s.postgres(), workspaceID, r.membershipID, &sel, nil, 1)
	if err != nil {
		return MailThreadDetail{}, err
	}
	if len(threads) == 0 {
		return MailThreadDetail{}, ErrNotFound
	}
	thread := threads[len(threads)-1]

	rows, err := tx.QueryContext(ctx, "SELECT m.id, m.from_name, m.from_addr, m.sender, m.reply_to, m.to_addrs, "+
		"m.cc_addrs, m.subject, m.sent_at, m.received_at, m.body_text, m.html_part, m.warning, "+
		"tm.external, r.auth FROM mail_thread_messages tm "+
		"JOIN mail_messages m ON m.id = tm.message_id "+
		"JOIN mail_receipts r ON r.id = m.receipt_id "+
		"WHERE tm.thread_id = $1 ORDER BY m.received_at, m.id", threadID.String())
	if err != nil {
		return MailThreadDetail{}, err
	}
	var messageRows []threadMessageRow
	for rows.Next() {
		var row threadMessageRow
		if err := rows.Scan(&row.id, &row.fromName, &row.fromAddr, &row.sender, &row.replyTo, &row.to, &row.cc,
			&row.subject, &row.sentAt, &row.receivedAt, &row.bodyText, &row.htmlPart, &row.warning, &row.external,
			&row.auth); err != nil {
			rows.Close()
			return MailThreadDetail{}, err
		}
		messageRows = append(messageRows, row)
	}
	if err := rows.Close(); err != nil {
		return MailThreadDetail{}, err
	}
	if err := rows.Err(); err != nil {
		return MailThreadDetail{}, err
	}

	attachments := map[string][]MailAttachmentView{}
	rows, err = tx.QueryContext(ctx, "SELECT a.id, a.message_id, a.filename, a.sniffed_type, a.size, a.content_id, "+
		"a.disposition FROM mail_attachments a "+
		"JOIN mail_thread_messages tm ON tm.message_id = a.message_id "+
		"WHERE tm.thread_id = $1 ORDER BY a.part_id", threadID.String())
	if err != nil {
		return MailThreadDetail{}, err
	}
	for rows.Next() {
		var attachmentID, messageID, disposition string
		var filename, contentID sql.NullString
		var view MailAttachmentView
		if err := rows.Scan(&attachmentID, &messageID, &filename, &view.ContentType, &view.Size, &contentID,
			&disposition); err != nil {
			rows.Close()
			return MailThreadDetail{}, err
		}
		if view.ID, err = parseID(attachmentID); err != nil {
			rows.Close()
			return MailThreadDetail{}, err
		}
		view.Filename = nullString(filename)
		view.ContentID = nullString(contentID)
		view.Inline = disposition == "inline"
		attachments[messageID] = append(attachments[messageID], view)
	}
	if err := rows.Close(); err != nil {
		return MailThreadDetail{}, err
	}
	if err := rows.Err(); err != nil {
		return MailThreadDetail{}, err
	}

	var domains []string
	rows, err = tx.QueryContext(ctx, "SELECT name FROM mail_domains WHERE workspace_id = $1 "+
		"AND status IN ('verified', 'suspended')", workspaceID.String())
	if err != nil {
		return MailThreadDetail{}, err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return MailThreadDetail{}, err
		}
		domains = append(domains, name)
	}
	if err := rows.Close(); err != nil {
		return MailThreadDetail{}, err
	}
	if err := rows.Err(); err != nil {
		return MailThreadDetail{}, err
	}

	senderSet := map[string]struct{}{}
	for _, row := range messageRows {
		if row.fromAddr.Valid {
			senderSet[row.fromAddr.String] = struct{}{}
		}
	}
	loadImages := map[string]bool{}
	if len(senderSet) > 0 {
		senders := make([]string, 0, len(senderSet))
		for sender := range senderSet {
			senders = append(senders, sender)
		}
		sort.Strings(senders)
		prefs := db.NewSqlBuilder("SELECT address FROM mail_sender_prefs WHERE load_images = 1 AND membership_id = ")
		prefs.PushBind(r.membershipID.String()).Push(" AND address IN (")
		list := prefs.Separated(", ")
		for _, sender := range senders {
			list.PushBind(sender)
		}
		prefs.Push(")")
		if err := eachRow(ctx, tx, prefs, func(rows *sql.Rows) error {
			var address string
			if err := rows.Scan(&address); err != nil {
				return err
			}
			loadImages[address] = true
			return nil
		}); err != nil {
			return MailThreadDetail{}, err
		}
	}

	var members []workspaceMember
	rows, err = tx.QueryContext(ctx, "SELECT ms.id, u.display_name, u.email FROM memberships ms "+
		"JOIN users u ON u.id = ms.user_id WHERE ms.workspace_id = $1 ORDER BY ms.created_at, ms.id",
		workspaceID.String())
	if err != nil {
		return MailThreadDetail{}, err
	}
	for rows.Next() {
		var membershipID string
		var member workspaceMember
		if err := rows.Scan(&membershipID, &member.displayName, &member.email); err != nil {
			rows.Close()
			return MailThreadDetail{}, err
		}
		if member.membershipID, err = parseID(membershipID); err != nil {
			rows.Close()
			return MailThreadDetail{}, err
		}
		members = append(members, member)
	}
	if err := rows.Close(); err != nil {
		return MailThreadDetail{}, err
	}
	if err := rows.Err(); err != nil {
		return MailThreadDetail{}, err
	}

	fileLinks := map[string][]MailFileLinkView{}
	links, err := senderLinks(ctx, tx, r.membershipID, threadID)
	if err != nil {
		return MailThreadDetail{}, err
	}
	for _, link := range links {
		fileLinks[link.messageID] = append(fileLinks[link.messageID], link.view)
	}
	now, err := s.databaseNow(ctx)
	if err != nil {
		return MailThreadDetail{}, err
	}
	deliveries, err := threadDeliveries(ctx, tx, threadID, now)
	if err != nil {
		return MailThreadDetail{}, err
	}
	messages := make([]MailMessageView, 0, len(messageRows))
	for _, row := range messageRows {
		auth := mailAuthSummaryOf(row.auth)
		var lookalikeMember *string
		if row.fromName.Valid && row.fromAddr.Valid {
			if lookalikeMember, err = lookalike(ctx, tx, members, row.fromName.String, row.fromAddr.String); err != nil {
				return MailThreadDetail{}, err
			}
		}
		message := MailMessageView{
			FromExternal:      !(row.fromAddr.Valid && isInside(row.fromAddr.String, domains)),
			LoadImagesDefault: auth.Dmarc == MailAuthResultPass && row.fromAddr.Valid && loadImages[row.fromAddr.String],
			ReplyTo:           people(row.replyTo),
			To:                people(row.to),
			Cc:                people(row.cc),
			Subject:           row.subject,
			SentAt:            millisPtr(row.sentAt),
			ReceivedAt:        timestamp.Millis(row.receivedAt),
			BodyText:          row.bodyText,
			HasHTML:           row.htmlPart.Valid,
			Attachments:       attachments[row.id],
			Auth:              auth,
			External:          bool(row.external),
			LookalikeMember:   lookalikeMember,
			Warning:           nullString(row.warning),
			FileLinks:         fileLinks[row.id],
		}
		if row.sender.Valid && !(row.fromAddr.Valid && row.sender.String == row.fromAddr.String) {
			message.Sender = &row.sender.String
		}
		if row.fromAddr.Valid {
			message.From = &MailPerson{Name: nullString(row.fromName), Address: row.fromAddr.String}
		}
		if message.Attachments == nil {
			message.Attachments = []MailAttachmentView{}
		}
		if message.FileLinks == nil {
			message.FileLinks = []MailFileLinkView{}
		}
		if delivery, ok := deliveries[row.id]; ok {
			message.Delivery = &delivery
		}
		if message.ID, err = parseID(row.id); err != nil {
			return MailThreadDetail{}, err
		}
		messages = append(messages, message)
	}
	if err := tx.Commit(); err != nil {
		return MailThreadDetail{}, err
	}
	return MailThreadDetail{Thread: thread, Messages: messages}, nil
}

// UpdateThread is update_thread: changes one thread the caller reads; ErrNotFound for any other.
func (s *Store) UpdateThread(ctx context.Context, workspaceID, userID, threadID id.ID, change *ThreadChange) (MailThreadSummary, error) {
	threads, err := s.UpdateThreads(ctx, workspaceID, userID, []id.ID{threadID}, change)
	if err != nil {
		return MailThreadSummary{}, err
	}
	if len(threads) == 0 {
		return MailThreadSummary{}, ErrNotFound
	}
	return threads[len(threads)-1], nil
}

// UpdateThreads is update_threads: changes up to ThreadPageMax threads at once; threads the caller does not read
// are left alone. Returns the changed threads, newest first.
func (s *Store) UpdateThreads(ctx context.Context, workspaceID, userID id.ID, threadIDs []id.ID,
	change *ThreadChange) ([]MailThreadSummary, error) {
	if len(threadIDs) == 0 || len(threadIDs) > ThreadPageMax {
		return nil, Invalid("ids")
	}
	if change.Restore && change.Folder != nil {
		return nil, Invalid("restore")
	}
	now, err := s.databaseNow(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.database.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r, err := reader(ctx, tx, workspaceID, userID)
	if err != nil {
		return nil, err
	}
	if len(change.AddLabels) > 0 {
		wanted := sortedIDs(change.AddLabels)
		query := db.NewSqlBuilder("SELECT id FROM mail_labels WHERE workspace_id = ")
		query.PushBind(workspaceID.String()).Push(" AND id IN (")
		list := query.Separated(", ")
		for _, labelID := range wanted {
			list.PushBind(labelID.String())
		}
		query.Push(")")
		found := 0
		if err := eachRow(ctx, tx, query, func(*sql.Rows) error { found++; return nil }); err != nil {
			return nil, err
		}
		if found != len(wanted) {
			return nil, Invalid("add_labels")
		}
	}

	changed := []id.ID{}
	mailboxes := map[string]struct{}{}
	for _, threadID := range sortedIDs(threadIDs) {
		var mailboxID, folder string
		var lastMessageAt int64
		err := tx.QueryRowContext(ctx, "SELECT t.mailbox_id, t.folder, t.last_message_at FROM mail_threads t "+
			"JOIN mailbox_members mm ON mm.mailbox_id = t.mailbox_id AND mm.membership_id = $1 "+
			"WHERE t.id = $2 AND t.workspace_id = $3",
			r.membershipID.String(), threadID.String(), workspaceID.String()).Scan(&mailboxID, &folder, &lastMessageAt)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		key := threadID.String()
		if err := moveThread(ctx, tx, key, folder, change, now); err != nil {
			return nil, err
		}
		if change.Read != nil {
			var lastRead *int64
			if *change.Read {
				lastRead = &lastMessageAt
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO mail_thread_user_state (thread_id, membership_id, "+
				"last_read_at, starred) VALUES ($1, $2, $3, 0) ON CONFLICT (thread_id, membership_id) "+
				"DO UPDATE SET last_read_at = excluded.last_read_at",
				key, r.membershipID.String(), lastRead); err != nil {
				return nil, err
			}
		}
		if change.Starred != nil {
			if _, err := tx.ExecContext(ctx, "INSERT INTO mail_thread_user_state (thread_id, membership_id, "+
				"last_read_at, starred) VALUES ($1, $2, NULL, $3) ON CONFLICT (thread_id, membership_id) "+
				"DO UPDATE SET starred = excluded.starred",
				key, r.membershipID.String(), boolInt(*change.Starred)); err != nil {
				return nil, err
			}
		}
		for _, labelID := range change.AddLabels {
			if _, err := tx.ExecContext(ctx, "INSERT INTO mail_thread_labels (thread_id, label_id) VALUES ($1, $2) "+
				"ON CONFLICT (thread_id, label_id) DO NOTHING", key, labelID.String()); err != nil {
				return nil, err
			}
		}
		for _, labelID := range change.RemoveLabels {
			if _, err := tx.ExecContext(ctx, "DELETE FROM mail_thread_labels WHERE thread_id = $1 AND label_id = $2",
				key, labelID.String()); err != nil {
				return nil, err
			}
		}
		mailboxes[mailboxID] = struct{}{}
		changed = append(changed, threadID)
	}

	sel := newSelection(folders{kind: foldersAny})
	sel.threadIDs, sel.hasIDs = changed, true
	threads, _, err := selectThreads(ctx, tx, s.postgres(), workspaceID, r.membershipID, &sel, nil, ThreadPageMax)
	if err != nil {
		return nil, err
	}
	users := map[id.ID][]id.ID{}
	for mailbox := range mailboxes {
		mailboxID, err := parseID(mailbox)
		if err != nil {
			return nil, err
		}
		if users[mailboxID], err = mailboxUsers(ctx, tx, mailboxID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	var events []live.NewEvent
	for _, thread := range threads {
		recipients, ok := users[thread.MailboxID]
		if !ok || len(recipients) == 0 {
			continue
		}
		events = append(events, live.NewEvent{
			Recipients: live.Users(recipients...),
			Topic:      MailTopic,
			Event: map[string]any{
				"type":       "thread.updated",
				"mailbox_id": thread.MailboxID.String(),
				"thread_id":  thread.ID.String(),
			},
		})
	}
	if len(events) > 0 {
		if _, err := live.Of(s.database).Publish(ctx, workspaceID, events); err != nil {
			// The change is stored; the clients see it on their next refresh.
			slog.Warn("mail events for the live socket", "error", err)
		}
	}
	return threads, nil
}

// sortedIDs is the ids without duplicates, in order.
func sortedIDs(ids []id.ID) []id.ID {
	seen := map[id.ID]struct{}{}
	out := make([]id.ID, 0, len(ids))
	for _, value := range ids {
		if _, ok := seen[value]; !ok {
			seen[value] = struct{}{}
			out = append(out, value)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// Counts is counts: unread threads in each folder of each mailbox the caller reads.
func (s *Store) Counts(ctx context.Context, workspaceID, userID id.ID) (MailCounts, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return MailCounts{}, err
	}
	defer tx.Rollback()
	r, err := reader(ctx, tx, workspaceID, userID)
	if err != nil {
		return MailCounts{}, err
	}
	mailboxes, err := unreadCounts(ctx, tx, workspaceID, r.membershipID)
	if err != nil {
		return MailCounts{}, err
	}
	if err := tx.Commit(); err != nil {
		return MailCounts{}, err
	}
	return MailCounts{Mailboxes: mailboxes}, nil
}

// Overview is overview: the caller's mailboxes with their unread inbox threads, the labels, and whether the
// caller manages mail.
func (s *Store) Overview(ctx context.Context, workspaceID, userID id.ID) (MailOverview, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return MailOverview{}, err
	}
	defer tx.Rollback()
	r, err := reader(ctx, tx, workspaceID, userID)
	if err != nil {
		return MailOverview{}, err
	}
	counts, err := unreadCounts(ctx, tx, workspaceID, r.membershipID)
	if err != nil {
		return MailOverview{}, err
	}
	loaded, err := loadMailboxes(ctx, tx, workspaceID, ScopeMemberOf(userID))
	if err != nil {
		return MailOverview{}, err
	}
	mailboxes := make([]MailboxWithUnread, 0, len(loaded))
	for _, mailbox := range loaded {
		var unread int64
		for _, count := range counts {
			if count.MailboxID == mailbox.ID {
				unread = count.Inbox
				break
			}
		}
		mailboxes = append(mailboxes, MailboxWithUnread{Mailbox: mailbox, Unread: unread})
	}
	labels, err := loadLabels(ctx, tx, workspaceID)
	if err != nil {
		return MailOverview{}, err
	}
	if err := tx.Commit(); err != nil {
		return MailOverview{}, err
	}
	return MailOverview{Mailboxes: mailboxes, Labels: labels, CanManage: r.actor.Can(policy.MailManage)}, nil
}

// moveThread is move_thread: applies the folder part of change to a thread now in folder.
func moveThread(ctx context.Context, tx *sql.Tx, threadID, folder string, change *ThreadChange,
	now timestamp.Millis) error {
	if change.Folder == nil {
		if change.Restore && folder == "trash" {
			_, err := tx.ExecContext(ctx, "UPDATE mail_threads SET folder = COALESCE(restore_folder, 'inbox'), "+
				"trashed_at = NULL, restore_folder = NULL, updated_at = $1 WHERE id = $2", int64(now), threadID)
			return err
		}
		return nil
	}
	target := *change.Folder
	if target.AsStr() == folder {
		return nil
	}
	var err error
	switch target {
	// Trash keeps the folder it came from (and a spam reason) for Restore.
	case MailFolderTrash:
		_, err = tx.ExecContext(ctx, "UPDATE mail_threads SET folder = 'trash', trashed_at = $1, "+
			"restore_folder = folder, updated_at = $2 WHERE id = $3", int64(now), int64(now), threadID)
	case MailFolderSpam:
		_, err = tx.ExecContext(ctx, "UPDATE mail_threads SET folder = $1, trashed_at = NULL, restore_folder = NULL, "+
			"updated_at = $2 WHERE id = $3", target.AsStr(), int64(now), threadID)
	default:
		_, err = tx.ExecContext(ctx, "UPDATE mail_threads SET folder = $1, trashed_at = NULL, restore_folder = NULL, "+
			"spam_reason = NULL, updated_at = $2 WHERE id = $3", target.AsStr(), int64(now), threadID)
	}
	return err
}

func unreadCounts(ctx context.Context, tx *sql.Tx, workspaceID, membershipID id.ID) ([]MailboxUnread, error) {
	var mailboxes []string
	rows, err := tx.QueryContext(ctx, "SELECT mb.id FROM mailboxes mb JOIN mailbox_members mm ON mm.mailbox_id = mb.id "+
		"WHERE mb.workspace_id = $1 AND mm.membership_id = $2 ORDER BY lower(mb.name), mb.id",
		workspaceID.String(), membershipID.String())
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var mailboxID string
		if err := rows.Scan(&mailboxID); err != nil {
			rows.Close()
			return nil, err
		}
		mailboxes = append(mailboxes, mailboxID)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	type key struct{ mailbox, folder string }
	counts := map[key]int64{}
	rows, err = tx.QueryContext(ctx, "SELECT t.mailbox_id, t.folder, CAST(COUNT(*) AS BIGINT) AS unread FROM mail_threads t "+
		"JOIN mailbox_members mm ON mm.mailbox_id = t.mailbox_id AND mm.membership_id = $1 "+
		"LEFT JOIN mail_thread_user_state s ON s.thread_id = t.id AND s.membership_id = $2 "+
		"WHERE t.workspace_id = $3 AND (s.last_read_at IS NULL OR s.last_read_at < t.last_message_at) "+
		"AND NOT (t.folder = 'archive' AND t.last_incoming_at IS NULL) "+
		"GROUP BY t.mailbox_id, t.folder",
		membershipID.String(), membershipID.String(), workspaceID.String())
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k key
		var unread int64
		if err := rows.Scan(&k.mailbox, &k.folder, &unread); err != nil {
			rows.Close()
			return nil, err
		}
		counts[k] = unread
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]MailboxUnread, 0, len(mailboxes))
	for _, mailbox := range mailboxes {
		mailboxID, err := parseID(mailbox)
		if err != nil {
			return nil, err
		}
		out = append(out, MailboxUnread{
			MailboxID: mailboxID,
			Inbox:     counts[key{mailbox, "inbox"}],
			Archive:   counts[key{mailbox, "archive"}],
			Spam:      counts[key{mailbox, "spam"}],
			Trash:     counts[key{mailbox, "trash"}],
		})
	}
	return out, nil
}
