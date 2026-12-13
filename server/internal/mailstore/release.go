package mailstore

// A held message whose time has come is built from its draft, DKIM-signed, sealed and filed like
// received mail, and gets one recipient row for each address to deliver to (spec §5.2, §5.3 step 4, §5.10).
// Delivery comes after (the mail.send job).
//
// The reads, the MIME build and the signature happen before the writer transaction. The transaction then claims
// the row with the same conditional UPDATE as ClaimRelease (held -> released when due), also requiring the row's
// release_at and updated_at as they were read, so an Undo, an edit and a new Send in between make the claim fail
// and the newer job releases the newer draft. The sealed blob, the receipt (source = 'sent'), the message, the
// thread, the recipient rows, the sender's read state and the deletion of the draft are written in that
// transaction: a failure leaves the row held and nothing else.
//
// HTML policy: the draft's HTML is sanitized again here with mail.CleanOutgoingHTML. The quoted original of a
// reply and the original of an inline forward are sanitized by package mail (QuoteReply, CleanHTML).
//
// Failures: without an active DKIM key at release the message is not sent unsigned: the row stays held with
// hold_reason = 'dkim_inactive' (the Outbox shows it; Undo brings the draft back). Other lasting problems hold it
// the same way (send_as_denied, build_failed, file_missing — a file's blob is gone —, storage_quota); a database
// or blob store error holds it with release_failed while the job retries. A draft that is gone (its address or
// thread was deleted) cancels the row. Files sent as links (as_link) are left out of the message and get a link
// each (links.go): the tokens are made before the build, so that the signed message has the URLs, and the rows
// are written in the release transaction. A forwarded file cannot be a link (link_forwarded; the draft refuses it
// too), and without an origin for the URLs the message is held (link_origin_missing).
//
// Readiness: the release checks the domain and the mailbox again (SendReadiness): a message that was ready at
// Send but is not now (a scheduled message after a suspension) is held with the reason (domain_unverified,
// inbound_not_live, dkim_inactive, no_route, mailbox_suspended). A message whose author left the workspace
// (membership_id NULL) is cancelled as draft_missing: its draft went with the member.
//
// Sweep: mail.send_sweep (SendSweepJob, every SendSweepMs) queues mail.send again for held, due rows that are
// stranded: never released (no reason, or rate_limit: the job store lost the job), release_failed (the job gave
// up after its retries) for ReleaseFailedGiveUpMs after the first failure (then held as release_error),
// dkim_inactive once the domain has an active key again, and the other readiness reasons once the domain and the
// mailbox are ready again. A row whose mail.send job is still queued or running is left alone. It also queues
// mail.send again for released rows whose delivery was stranded (SweepDeliveries).

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"strings"
	"time"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// SendSweepJob is the recurring job that queues stranded releases again (see the file comment).
	SendSweepJob = "mail.send_sweep"
	// SendSweepMs is how often SendSweepJob runs.
	SendSweepMs int64 = 5 * 60 * 1000
	// Rows queued again by one sweep.
	sweepBatch int64 = 500
	// At most this many pages of held rows are read for the readiness check in one sweep.
	readinessSweepPages = 20
	// ReleaseFailedGiveUpMs: a release that keeps failing with release_failed this long after its first failure
	// is held as release_error and no longer swept.
	ReleaseFailedGiveUpMs int64 = 24 * 3_600_000
	// The outbound row o has no mail.send job that is queued or running.
	noSendJob = "NOT EXISTS (SELECT 1 FROM jobs j WHERE j.kind = 'mail.send' " +
		"AND j.state IN ('queued', 'running') " +
		"AND j.payload_json = '{\"outbound_id\":\"' || o.id || '\"}')"
	// The longest name of a forwarded message's .eml file, in characters.
	emlNameChars = 100
)

// MailSendSweepKind is mail.send_sweep: one at a time on the cluster.
func MailSendSweepKind() jobs.JobKind {
	return jobs.NewJobKind(SendSweepJob).WithConcurrencyLimit(1)
}

// blobMissing is a blob that is gone from the store (not a passing store error).
func blobMissing(err error) bool {
	var ioError *files.IOError
	if errors.As(err, &ioError) {
		return errors.Is(ioError.Err, fs.ErrNotExist)
	}
	var s3Error *files.S3Error
	if errors.As(err, &s3Error) && s3Error.Kind == files.S3ErrorStatus {
		return s3Error.Status == 404 || s3Error.Code == "NoSuchKey"
	}
	return false
}

// fileError: a file's bytes that are gone hold the message at once (file_missing); other store errors are
// retried.
func fileError(err error) error {
	if blobMissing(err) {
		return Unprocessable("file_missing")
	}
	return err
}

// Released is a message the release filed and queued.
type Released struct {
	OutboundID  id.ID
	WorkspaceID id.ID
	MailboxID   id.ID
	ThreadID    id.ID
	MessageID   id.ID
	NewThread   bool
	// The users who read the mailbox, for thread.updated.
	Users []id.ID
}

// releaseSender is the From of the message.
type releaseSender struct {
	address  string
	name     string
	domainID id.ID
	domain   string
}

// releaseParent is the message a reply or forward answers.
type releaseParent struct {
	messageIDHeader *string
	inReplyTo       *string
	references      []string
	fromName        *string
	fromAddr        *string
	to              []string
	subject         string
	// Unix seconds.
	date      int64
	bodyText  string
	htmlPart  *uint32
	receiptID id.ID
}

// senderLabel is `Name <address>`, the address, or the name.
func (p *releaseParent) senderLabel() string {
	switch {
	case p.fromName != nil && p.fromAddr != nil && strings.TrimSpace(*p.fromName) != "":
		return strings.TrimSpace(*p.fromName) + " <" + *p.fromAddr + ">"
	case p.fromAddr != nil:
		return *p.fromAddr
	case p.fromName != nil:
		return *p.fromName
	}
	return ""
}

// releaseFileRow is a draft file as stored: where its bytes are.
type releaseFileRow struct {
	filename    string
	contentType string
	contentID   *string
	asLink      bool
	size        int64
	blobID      string
	storageKey  string
	// For a forwarded attachment: its part in the raw message of receiptID.
	partID    *int64
	receiptID *string
	forwarded bool
}

type recipientRow struct {
	address string
	kind    string
}

// recipientRows is the distinct recipients with their kind, to before cc before bcc.
func recipientRows(draft *Draft) ([]recipientRow, error) {
	seen := map[string]bool{}
	rows := []recipientRow{}
	for _, list := range []struct {
		addresses []string
		kind      string
	}{{draft.To, "to"}, {draft.Cc, "cc"}, {draft.Bcc, "bcc"}} {
		for _, address := range list.addresses {
			normalized, err := mail.NormalizeAddress(strings.TrimSpace(address))
			if err != nil {
				return nil, Unprocessable("invalid_address")
			}
			if text := normalized.String(); !seen[text] {
				seen[text] = true
				rows = append(rows, recipientRow{address: text, kind: list.kind})
			}
		}
	}
	if len(rows) == 0 {
		return nil, Unprocessable("no_recipients")
	}
	return rows, nil
}

// headerList is header addresses (no display names: the draft stores bare addresses).
func headerList(list []string) ([]mail.ComposedAddress, error) {
	seen := map[string]bool{}
	out := []mail.ComposedAddress{}
	for _, address := range list {
		normalized, err := mail.NormalizeAddress(strings.TrimSpace(address))
		if err != nil {
			return nil, Unprocessable("invalid_address")
		}
		if text := normalized.String(); !seen[text] {
			seen[text] = true
			out = append(out, mail.ComposedAddress{Address: text})
		}
	}
	return out, nil
}

// plain is text without control characters (a header value or a file name).
func plain(text string) string {
	return strings.TrimSpace(strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return ' '
		}
		return c
	}, text))
}

func escapeHTML(text string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(text)
}

// linkBlock is the block of the links of the files sent as links: name, size, expiry day and URL. Every value is
// escaped; the URL is shown as text too, so the text alternative has it.
func linkBlock(links []plannedLink) string {
	if len(links) == 0 {
		return ""
	}
	var html strings.Builder
	html.WriteString("<p><strong>Files sent as links</strong></p>")
	for _, link := range links {
		expires := time.UnixMilli(link.expiresAt.Int64()).UTC().Format("2006-01-02")
		url := escapeHTML(link.url)
		html.WriteString("<p>" + escapeHTML(link.filename) + " (" + humanSize(link.size) + "), link works until " +
			expires + " (UTC)<br><a href=\"" + url + "\">" + url + "</a></p>")
	}
	return html.String()
}

// bracketed is the message-id as stored, with angle brackets.
func bracketed(messageID string) string {
	messageID = strings.TrimRight(strings.TrimLeft(strings.TrimSpace(messageID), "<"), ">")
	return "<" + messageID + ">"
}

// autoDraft is the draft a vacation reply is sent as (never stored).
func autoDraft(auto *autoReply, mailboxID id.ID, now timestamp.Millis) (Draft, error) {
	fromAddressID, err := parseID(auto.FromAddressID)
	if err != nil {
		return Draft{}, err
	}
	threadID, err := parseID(auto.ThreadID)
	if err != nil {
		return Draft{}, err
	}
	parentID, err := parseID(auto.ParentMessageID)
	if err != nil {
		return Draft{}, err
	}
	return Draft{ID: id.New(), MailboxID: mailboxID, FromAddressID: fromAddressID, ThreadID: &threadID,
		ParentMessageID: &parentID, Mode: DraftModeReply, To: []string{auto.To}, Cc: []string{}, Bcc: []string{},
		Subject: auto.Subject, BodyHTML: auto.BodyHTML, Version: 0, Files: []DraftFile{}, CreatedAt: now,
		UpdatedAt: now}, nil
}

// knownNames is the display names the recipients are known by in mail the mailbox received (the newest name of
// each address), in one query.
func knownNames(ctx context.Context, q db.Querier, mailboxID id.ID, addresses []string) (map[string]string, error) {
	names := map[string]string{}
	if len(addresses) == 0 {
		return names, nil
	}
	query := db.NewSqlBuilder("SELECT lower(m.from_addr) AS address, m.from_name FROM mail_thread_messages tm " +
		"JOIN mail_messages m ON m.id = tm.message_id WHERE tm.mailbox_id = ")
	query.PushBind(mailboxID.String()).Push(" AND tm.outgoing = 0 AND m.from_name IS NOT NULL AND m.from_name <> '' " +
		"AND lower(m.from_addr) IN (")
	list := query.Separated(", ")
	for _, address := range addresses {
		list.PushBind(address)
	}
	query.Push(") ORDER BY m.received_at ASC")
	rows, err := q.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Oldest first, so the newest name replaces the older ones.
	for rows.Next() {
		var address, name string
		if err := rows.Scan(&address, &name); err != nil {
			return nil, err
		}
		names[address] = name
	}
	return names, rows.Err()
}

func releaseLoadSender(ctx context.Context, tx *sql.Tx, addressID, membershipID id.ID) (releaseSender, error) {
	var local, domainID, domain, name string
	err := tx.QueryRowContext(ctx, "SELECT a.local_part, d.id AS domain_id, d.name AS domain, "+
		"COALESCE(a.sender_name, mb.name) AS sender_name "+
		"FROM mail_addresses a JOIN mail_domains d ON d.id = a.domain_id "+
		"JOIN mailboxes mb ON mb.id = a.mailbox_id JOIN memberships ms ON ms.id = $2 "+
		"WHERE a.id = $1", addressID.String(), membershipID.String()).Scan(&local, &domainID, &domain, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return releaseSender{}, Unprocessable("send_as_denied")
	}
	if err != nil {
		return releaseSender{}, err
	}
	parsed, err := parseID(domainID)
	if err != nil {
		return releaseSender{}, err
	}
	// The address's own sender name, else the mailbox name.
	return releaseSender{address: local + "@" + domain, name: plain(name), domainID: parsed, domain: domain}, nil
}

func releaseLoadParent(ctx context.Context, tx *sql.Tx, messageID id.ID) (*releaseParent, error) {
	var (
		parent                     releaseParent
		references, to, receiptRaw string
		sentAt                     sql.NullInt64
		receivedAt                 int64
		htmlPart                   sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, "SELECT message_id_header, in_reply_to, reference_ids, from_name, from_addr, "+
		"to_addrs, subject, sent_at, received_at, body_text, html_part, receipt_id FROM mail_messages WHERE id = $1",
		messageID.String()).Scan(&parent.messageIDHeader, &parent.inReplyTo, &references, &parent.fromName,
		&parent.fromAddr, &to, &parent.subject, &sentAt, &receivedAt, &parent.bodyText, &htmlPart, &receiptRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if json.Unmarshal([]byte(references), &parent.references) != nil {
		parent.references = nil
	}
	for _, person := range people(to) {
		parent.to = append(parent.to, person.Address)
	}
	date := receivedAt
	if sentAt.Valid {
		date = sentAt.Int64
	}
	parent.date = floorDiv(date, 1000)
	if htmlPart.Valid && htmlPart.Int64 >= 0 && htmlPart.Int64 <= math.MaxUint32 {
		part := uint32(htmlPart.Int64)
		parent.htmlPart = &part
	}
	if parent.receiptID, err = parseID(receiptRaw); err != nil {
		return nil, err
	}
	return &parent, nil
}

// floorDiv is i64::div_euclid for a positive divisor.
func floorDiv(value, divisor int64) int64 {
	quotient := value / divisor
	if value%divisor < 0 {
		quotient--
	}
	return quotient
}

func releaseLoadFiles(ctx context.Context, tx *sql.Tx, draftID id.ID) ([]releaseFileRow, error) {
	rows, err := tx.QueryContext(ctx, "SELECT f.filename, f.content_type, f.content_id, f.as_link, f.size, f.blob_id, "+
		"f.source_attachment_id, b.storage_key, a.part_id, m.receipt_id "+
		"FROM mail_draft_files f JOIN attachment_blobs b ON b.id = f.blob_id "+
		"LEFT JOIN mail_attachments a ON a.id = f.source_attachment_id "+
		"LEFT JOIN mail_messages m ON m.id = a.message_id "+
		"WHERE f.draft_id = $1 ORDER BY f.created_at, f.id", draftID.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []releaseFileRow{}
	for rows.Next() {
		var (
			file   releaseFileRow
			asLink int64
			source *string
		)
		if err := rows.Scan(&file.filename, &file.contentType, &file.contentID, &asLink, &file.size, &file.blobID,
			&source, &file.storageKey, &file.partID, &file.receiptID); err != nil {
			return nil, err
		}
		file.asLink = asLink != 0
		file.forwarded = source != nil
		list = append(list, file)
	}
	return list, rows.Err()
}

// Release releases outbound message outboundID when it is held and due at now: builds, signs, seals and files it
// (see the file comment) and returns what was filed. Nil when there is nothing to release (cancelled, already
// released, not due, or changed meanwhile). A lasting problem is an Unprocessable code that the job holds the row
// with (HoldRelease); the row is then unchanged. hostname is the HELO recorded on the receipt (`orbit` without
// one).
func (s *Store) Release(ctx context.Context, outboundID id.ID, hostname *string, now timestamp.Millis) (*Released, error) {
	return s.ReleaseBetween(ctx, outboundID, hostname, now, nil)
}

// ReleaseBetween is Release, calling between (when not nil) after the build and before the claim. For tests of a
// change that lands in between (an Undo and a new Send).
func (s *Store) ReleaseBetween(ctx context.Context, outboundID id.ID, hostname *string, now timestamp.Millis,
	between func()) (*Released, error) {
	read, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer read.Rollback()
	var (
		workspace, mailbox                  string
		membership, draftRaw, autoReplyJSON *string
		readRelease, readAt                 int64
	)
	err = read.QueryRowContext(ctx, "SELECT workspace_id, membership_id, mailbox_id, draft_id, release_at, "+
		"updated_at, auto_reply FROM mail_outbound WHERE id = $1 AND status = 'held' AND release_at <= $2",
		outboundID.String(), now.Int64()).Scan(&workspace, &membership, &mailbox, &draftRaw, &readRelease, &readAt,
		&autoReplyJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	workspaceID, err := parseID(workspace)
	if err != nil {
		return nil, err
	}
	mailboxID, err := parseID(mailbox)
	if err != nil {
		return nil, err
	}
	// The author left the workspace: their drafts went with them, and a vacation reply has nobody to go as.
	// Nothing to build: cancelled as draft_missing.
	membershipID, err := optionalID(membership)
	if err != nil {
		return nil, err
	}
	if membershipID == nil {
		if err := read.Commit(); err != nil {
			return nil, err
		}
		return nil, s.cancelRelease(ctx, outboundID, readAt, now)
	}
	// A vacation reply has no draft: it is built from its auto_reply (vacation.go), as a reply to the message it
	// answers, without a quote.
	var auto *autoReply
	if autoReplyJSON != nil {
		var decoded autoReply
		if err := json.Unmarshal([]byte(*autoReplyJSON), &decoded); err != nil {
			slog.Warn("mail vacation reply with bad auto_reply", "outbound_id", outboundID.String(), "error", err)
		} else {
			auto = &decoded
		}
	}
	draftID, err := optionalID(draftRaw)
	if err != nil {
		return nil, err
	}
	var draft *Draft
	switch {
	case draftID != nil:
		loaded, err := loadDraft(ctx, read, *membershipID, *draftID)
		switch {
		case err == nil:
			draft = &loaded
		case !errors.Is(err, ErrNotFound):
			return nil, err
		}
	case auto != nil:
		built, err := autoDraft(auto, mailboxID, now)
		if err != nil {
			return nil, err
		}
		draft = &built
	}
	isAuto := auto != nil
	if draft == nil {
		if err := read.Commit(); err != nil {
			return nil, err
		}
		return nil, s.cancelRelease(ctx, outboundID, readAt, now)
	}
	if err := checkSendable(ctx, read, workspaceID, *membershipID, draft.FromAddressID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, Unprocessable("send_as_denied")
		}
		return nil, err
	}
	sender, err := releaseLoadSender(ctx, read, draft.FromAddressID, *membershipID)
	if err != nil {
		return nil, err
	}
	var parent *releaseParent
	if draft.ParentMessageID != nil {
		if parent, err = releaseLoadParent(ctx, read, *draft.ParentMessageID); err != nil {
			return nil, err
		}
	}
	fileRows, err := releaseLoadFiles(ctx, read, draft.ID)
	if err != nil {
		return nil, err
	}
	var linkDays sql.NullInt64
	err = read.QueryRowContext(ctx, "SELECT link_days FROM mail_send_policies WHERE workspace_id = $1",
		workspaceID.String()).Scan(&linkDays)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	rawRefs := map[string]bool{}
	for _, file := range fileRows {
		if file.forwarded {
			continue
		}
		// A forwarded file whose attachment is gone still points at a sealed raw message.
		var sealed int64
		err := read.QueryRowContext(ctx, "SELECT 1 FROM mail_receipts WHERE blob_id = $1 LIMIT 1", file.blobID).
			Scan(&sealed)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		rawRefs[file.blobID] = err == nil
	}
	if err := read.Commit(); err != nil {
		return nil, err
	}

	// Ready at Send is not ready now: a scheduled message after the domain or the mailbox was suspended waits
	// with the reason (the sweep sends it once it is ready again).
	readiness, err := s.SendReadiness(ctx, sender.domainID, &mailboxID)
	if err != nil {
		return nil, err
	}
	if !readiness.IsReady() {
		return nil, Unprocessable(readiness.Reason.AsStr())
	}
	key, err := s.ActiveSigningKey(ctx, sender.domainID)
	if err != nil {
		return nil, err
	}
	if key == nil {
		return nil, Unprocessable("dkim_inactive")
	}
	days := int64(30)
	if linkDays.Valid {
		days = linkDays.Int64
	}
	planned := []plannedLink{}
	for _, file := range fileRows {
		if !file.asLink {
			continue
		}
		switch {
		case file.forwarded:
			return nil, Unprocessable("link_forwarded")
		case file.contentID != nil && strings.TrimSpace(*file.contentID) != "":
			return nil, Unprocessable("link_inline")
		case rawRefs[file.blobID]:
			return nil, Unprocessable("file_missing")
		case s.linkOrigin == "":
			return nil, Unprocessable("link_origin_missing")
		}
		planned = append(planned, newPlannedLink(s.linkOrigin, file.blobID, plain(file.filename), file.size,
			linkExpiry(now, days)))
	}
	raws := map[id.ID][]byte{}
	composedFiles := []mail.ComposedFile{}
	for _, file := range fileRows {
		if file.asLink {
			continue
		}
		var bytes []byte
		if file.forwarded {
			if file.receiptID == nil || file.partID == nil {
				return nil, Unprocessable("file_missing")
			}
			receiptID, err := parseID(*file.receiptID)
			if err != nil {
				return nil, err
			}
			if _, ok := raws[receiptID]; !ok {
				raw, err := s.readRaw(ctx, receiptID)
				if err != nil {
					return nil, fileError(err)
				}
				raws[receiptID] = raw
			}
			if *file.partID < 0 || *file.partID > math.MaxUint32 {
				return nil, Unprocessable("file_missing")
			}
			part, ok := mail.PartBytes(raws[receiptID], uint32(*file.partID))
			if !ok {
				return nil, Unprocessable("file_missing")
			}
			bytes = part
		} else {
			if rawRefs[file.blobID] {
				return nil, Unprocessable("file_missing")
			}
			if bytes, err = s.uploads.ReadBlob(ctx, file.storageKey); err != nil {
				return nil, fileError(err)
			}
		}
		composed := mail.ComposedFile{Filename: plain(file.filename), ContentType: plain(file.contentType),
			Bytes: bytes, Kind: mail.ComposedAttachment}
		// A forwarded attachment stays an attachment, whatever Content-ID it had.
		if file.contentID != nil && !file.forwarded && strings.TrimSpace(*file.contentID) != "" {
			composed.Kind = mail.ComposedInline
			composed.ContentID = strings.TrimSpace(*file.contentID)
		}
		composedFiles = append(composedFiles, composed)
	}

	html := mail.CleanOutgoingHTML(draft.BodyHTML) + linkBlock(planned)
	var inReplyTo *string
	references := []string{}
	if parent != nil {
		parentHTML := func() (string, error) {
			if parent.htmlPart == nil {
				return "", nil
			}
			raw, err := s.readRaw(ctx, parent.receiptID)
			if err != nil {
				return "", fileError(err)
			}
			part, ok := mail.PartBytes(raw, *parent.htmlPart)
			if !ok {
				return "", nil
			}
			return strings.ToValidUTF8(string(part), "�"), nil
		}
		switch draft.Mode {
		case DraftModeReply, DraftModeReplyAll:
			if parent.messageIDHeader != nil && *parent.messageIDHeader != "" {
				messageID := bracketed(*parent.messageIDHeader)
				// A parent without References: its In-Reply-To (RFC 5322 §3.6.4).
				refs := []string{}
				if len(parent.references) == 0 {
					if parent.inReplyTo != nil {
						refs = append(refs, bracketed(*parent.inReplyTo))
					}
				} else {
					for _, ref := range parent.references {
						refs = append(refs, bracketed(ref))
					}
				}
				references = mail.TrimReferences(refs, messageID)
				inReplyTo = &messageID
			}
			if !isAuto {
				original, err := parentHTML()
				if err != nil {
					return nil, err
				}
				who := ""
				switch {
				case parent.fromName != nil && strings.TrimSpace(*parent.fromName) != "":
					who = *parent.fromName
				case parent.fromAddr != nil:
					who = *parent.fromAddr
				}
				html += mail.QuoteReply(original, parent.bodyText, who, parent.date)
			}
		case DraftModeForward:
			original, err := parentHTML()
			if err != nil {
				return nil, err
			}
			html += mail.ForwardBlock(parent.senderLabel(), parent.date, parent.subject, strings.Join(parent.to, ", "))
			if strings.TrimSpace(original) != "" {
				html += mail.CleanHTML(original)
			} else {
				html += strings.ReplaceAll(escapeHTML(parent.bodyText), "\n", "<br>")
			}
		case DraftModeForwardAttached:
			raw, ok := raws[parent.receiptID]
			if !ok {
				if raw, err = s.readRaw(ctx, parent.receiptID); err != nil {
					return nil, fileError(err)
				}
			}
			name := []rune(plain(parent.subject))
			if len(name) > emlNameChars {
				name = name[:emlNameChars]
			}
			filename := string(name)
			if filename == "" {
				filename = "message"
			}
			composedFiles = append(composedFiles, mail.ComposedFile{Filename: filename + ".eml",
				ContentType: "message/rfc822", Bytes: raw, Kind: mail.ComposedMessage})
		}
	}

	deliverTo, err := recipientRows(draft)
	if err != nil {
		return nil, err
	}
	// Names for the contacts, read before the write transaction.
	names := map[string]string{}
	if !isAuto {
		addresses := make([]string, 0, len(deliverTo))
		for _, recipient := range deliverTo {
			addresses = append(addresses, recipient.address)
		}
		if names, err = knownNames(ctx, s.database.Pool(), mailboxID, addresses); err != nil {
			return nil, err
		}
	}
	// Only Bcc: BuildMessage writes `To: undisclosed-recipients:;`.
	to, err := headerList(draft.To)
	if err != nil {
		return nil, err
	}
	cc, err := headerList(draft.Cc)
	if err != nil {
		return nil, err
	}
	composed := &mail.Composed{MessageID: mail.NewMessageID(sender.domain), Date: floorDiv(now.Int64(), 1000),
		From: mail.ComposedAddress{Name: sender.name, Address: sender.address}, To: to, Cc: cc,
		Subject: plain(draft.Subject), InReplyTo: inReplyTo, References: references, Text: mail.HTMLToText(html),
		HTML: html, Files: composedFiles}
	if isAuto {
		composed.ExtraHeaders = [][2]string{{"Auto-Submitted", "auto-replied"}}
	}
	unsigned, err := mail.BuildMessage(composed)
	if err != nil {
		return nil, Unprocessable("build_failed")
	}
	signed, err := mail.SignMessage(unsigned, *key)
	if err != nil {
		return nil, Unprocessable("build_failed")
	}
	sum := sha256.Sum256(signed)
	rawSHA256 := hex.EncodeToString(sum[:])
	size := int64(len(signed))
	message := contentOf(signed)
	// The stored text, snippet and search row never hold a link's token: only the sealed raw message has the URL
	// (the database keeps the token's hash only).
	for _, link := range planned {
		message.parsed.BodyText = strings.ReplaceAll(message.parsed.BodyText, link.url, "[link]")
	}
	// Derived from the masked text: a URL cut by the snippet limit would no longer match.
	message.parsed.Snippet = mail.Snippet(message.parsed.BodyText)

	if between != nil {
		between()
	}
	finalization, err := s.uploads.BeginFinalization(ctx)
	if err != nil {
		return nil, err
	}
	defer finalization.Close()
	// The sealed message goes to the blob store before the write transaction.
	receiptID := id.New()
	keyTx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	keyVersion, dataKey, err := s.keys.Current(ctx, keyTx, workspaceID)
	if err != nil {
		keyTx.Rollback()
		return nil, err
	}
	if err := keyTx.Commit(); err != nil {
		return nil, err
	}
	sealed, err := SealBlob(&dataKey, ReceiptAAD(receiptID), signed)
	if err != nil {
		return nil, err
	}
	prepared, err := finalization.PrepareBytes(ctx, workspaceID, sealed)
	if err != nil {
		return nil, uploadError(err)
	}
	input := releaseInput{outboundID: outboundID, workspaceID: workspaceID, mailboxID: mailboxID,
		membershipID: *membershipID, readRelease: readRelease, readAt: readAt, receiptID: receiptID,
		keyVersion: keyVersion, rawSHA256: rawSHA256, size: size, sender: sender, hostname: hostname,
		draft: draft, isAuto: isAuto, content: message, recipients: deliverTo, names: names, planned: planned}
	released, err := s.releaseWrite(ctx, finalization, prepared, &input, now)
	if released == nil || err != nil {
		// Lost the claim or failed: the sealed bytes must not count toward the workspace's storage.
		finalization.Abandon(ctx, prepared)
	}
	return released, err
}

// releaseInput is what the release transaction writes.
type releaseInput struct {
	outboundID, workspaceID, mailboxID, membershipID id.ID
	readRelease, readAt                              int64
	receiptID                                        id.ID
	keyVersion                                       int64
	rawSHA256                                        string
	size                                             int64
	sender                                           releaseSender
	hostname                                         *string
	draft                                            *Draft
	isAuto                                           bool
	content                                          *content
	recipients                                       []recipientRow
	names                                            map[string]string
	planned                                          []plannedLink
}

// releaseWrite is the release transaction: the claim, then the receipt, the message, the thread, the recipient
// rows, the contacts, the links and the deletion of the draft. Nil when the claim lost.
func (s *Store) releaseWrite(ctx context.Context, finalization *files.UploadFinalization, prepared *files.PreparedBlob,
	w *releaseInput, now timestamp.Millis) (*Released, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE mail_outbound SET status = 'released', hold_reason = NULL, "+
		"updated_at = $1 WHERE id = $2 AND status = 'held' AND release_at = $3 AND updated_at = $4",
		now.Int64(), w.outboundID.String(), w.readRelease, w.readAt)
	if err != nil {
		return nil, err
	}
	if claimed, err := result.RowsAffected(); err != nil || claimed != 1 {
		return nil, err
	}
	blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
	if err != nil {
		return nil, uploadError(err)
	}
	helo := "orbit"
	if w.hostname != nil {
		helo = *w.hostname
	}
	if err := InsertReceipt(ctx, tx, &NewReceipt{ID: w.receiptID, WorkspaceID: w.workspaceID, Source: "sent",
		BlobID: blob.ID, KeyVersion: w.keyVersion, RawSha256: w.rawSHA256, Size: w.size,
		MailFrom: &w.sender.address, PeerIP: "", Helo: helo, TLS: nil, Auth: "{}"}, now); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE mail_receipts SET status = 'ingested' WHERE id = $1",
		w.receiptID.String()); err != nil {
		return nil, err
	}
	messageID, err := insertMessage(ctx, tx, &stored{receiptID: w.receiptID, workspaceID: w.workspaceID,
		rawSHA256: w.rawSHA256, size: w.size, receivedAt: now}, w.content, now)
	if err != nil {
		return nil, err
	}

	// The sender's read state before the message: a thread read up to its last message (or answered after it)
	// stays read.
	var (
		before        bool
		lastMessageAt int64
		lastReadAt    sql.NullInt64
	)
	if w.draft.ThreadID != nil {
		err := tx.QueryRowContext(ctx, "SELECT t.last_message_at, s.last_read_at FROM mail_threads t "+
			"LEFT JOIN mail_thread_user_state s ON s.thread_id = t.id AND s.membership_id = $1 "+
			"WHERE t.id = $2 AND t.mailbox_id = $3", w.membershipID.String(), w.draft.ThreadID.String(),
			w.mailboxID.String()).Scan(&lastMessageAt, &lastReadAt)
		switch {
		case err == nil:
			before = true
		case !errors.Is(err, sql.ErrNoRows):
			return nil, err
		}
	}
	parsed := w.content.parsed
	subject, normalizedSubject, snippet := clean(parsed.Subject), clean(parsed.NormalizedSubject), clean(parsed.Snippet)
	filed, err := fileOutgoing(ctx, tx, s.database.Backend(), w.workspaceID, w.mailboxID, w.draft.ThreadID, &incoming{
		messageID: messageID, rawSHA256: w.rawSHA256, threadIDs: []string{}, subject: subject,
		normalizedSubject: normalizedSubject, sender: &w.sender.address, senderInside: true, receivedAt: now,
		snippet: snippet, hasAttachments: w.content.hasAttachments()}, now)
	if err != nil {
		return nil, err
	}
	if filed == nil {
		return nil, Conflict("already_filed")
	}
	// An automatic reply is not the member's own act: the thread stays as unread as it was.
	read := !w.isAuto && (!before || (lastReadAt.Valid && lastReadAt.Int64 >= lastMessageAt) ||
		w.draft.UpdatedAt.Int64() >= lastMessageAt)
	if read {
		if _, err := tx.ExecContext(ctx, "INSERT INTO mail_thread_user_state (thread_id, membership_id, "+
			"last_read_at, starred) SELECT id, $1, last_message_at, 0 FROM mail_threads WHERE id = $2 "+
			"ON CONFLICT (thread_id, membership_id) DO UPDATE SET last_read_at = excluded.last_read_at",
			w.membershipID.String(), filed.threadID.String()); err != nil {
			return nil, err
		}
	}
	for _, recipient := range w.recipients {
		if _, err := tx.ExecContext(ctx, "INSERT INTO mail_outbound_recipients (id, outbound_id, workspace_id, "+
			"membership_id, address, kind, status, released_at, created_at, updated_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, 'queued', $7, $7, $7)", id.New().String(), w.outboundID.String(),
			w.workspaceID.String(), w.membershipID.String(), recipient.address, recipient.kind,
			now.Int64()); err != nil {
			return nil, err
		}
	}
	if !w.isAuto {
		named := make([]contactRecipient, 0, len(w.recipients))
		for _, recipient := range w.recipients {
			contact := contactRecipient{address: recipient.address}
			if name, ok := w.names[recipient.address]; ok {
				contact.name = &name
			}
			named = append(named, contact)
		}
		if err := upsertContacts(ctx, tx, w.workspaceID, w.membershipID, named, now); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound SET message_id = $1, draft_id = NULL, auto_reply = NULL "+
		"WHERE id = $2", messageID.String(), w.outboundID.String()); err != nil {
		return nil, err
	}
	// The first release makes the workspace's policy row (spec §5.8) and starts its 14 days.
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_send_policies (workspace_id, tier, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $3) ON CONFLICT (workspace_id) DO NOTHING",
		w.workspaceID.String(), defaultTier(s.cloud), now.Int64()); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE mail_send_policies SET first_release_at = $1, updated_at = $2 "+
		"WHERE workspace_id = $3 AND first_release_at IS NULL", now.Int64(), now.Int64(),
		w.workspaceID.String()); err != nil {
		return nil, err
	}
	if _, err := createLinksFor(ctx, tx, w.workspaceID, w.outboundID, w.planned, now); err != nil {
		return nil, err
	}
	if !w.isAuto {
		if _, err := tx.ExecContext(ctx, "DELETE FROM mail_drafts WHERE id = $1", w.draft.ID.String()); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Released{OutboundID: w.outboundID, WorkspaceID: w.workspaceID, MailboxID: w.mailboxID,
		ThreadID: filed.threadID, MessageID: messageID, NewThread: filed.newThread, Users: filed.users}, nil
}

// SweepReleases is mail.send_sweep: it queues mail.send again for held, due rows without a queued or running job
// (see the file comment): rows stranded before their first release (no reason, or rate_limit: the job store lost
// the job), release_failed for a day after its first failure (then the row is held as release_error, which the
// sweep leaves alone), dkim_inactive once the domain has an active key again, and the readiness reasons of
// NotReadyReason once the domain and the mailbox are ready again. Returns how many were queued.
func (s *Store) SweepReleases(ctx context.Context, now timestamp.Millis) (uint64, error) {
	return s.SweepReleasesWithBatch(ctx, now, sweepBatch)
}

type sweepRow struct{ id, workspaceID string }

// SweepReleasesWithBatch is SweepReleases with batch rows a page (tests use small pages).
func (s *Store) SweepReleasesWithBatch(ctx context.Context, now timestamp.Millis, batch int64) (uint64, error) {
	// Ready again: checked before the writer transaction (the check reads the pool). The rows are read a page at a
	// time, oldest first, until a batch is ready: many rows of a domain or mailbox that is still not ready must not
	// hide the ready rows behind them.
	readyAgain := []sweepRow{}
	checked := map[[2]string]bool{}
	afterAt, afterID := int64(math.MinInt64), ""
	for range readinessSweepPages {
		rows, err := s.database.Pool().QueryContext(ctx, "SELECT o.id, o.workspace_id, o.mailbox_id, o.release_at, "+
			"d.from_address_id, o.auto_reply FROM mail_outbound o LEFT JOIN mail_drafts d ON d.id = o.draft_id "+
			"WHERE o.status = 'held' AND o.release_at <= $1 "+
			"AND o.hold_reason IN ('domain_unverified', 'inbound_not_live', 'no_route', "+
			"'mailbox_suspended') AND "+noSendJob+" "+
			"AND (o.release_at > $3 OR (o.release_at = $3 AND o.id > $4)) "+
			"ORDER BY o.release_at, o.id LIMIT $2", now.Int64(), batch, afterAt, afterID)
		if err != nil {
			return 0, err
		}
		waiting, err := scanWaiting(rows)
		if err != nil {
			return 0, err
		}
		fullPage := int64(len(waiting)) >= batch
		if len(waiting) > 0 {
			last := waiting[len(waiting)-1]
			afterAt, afterID = last.releaseAt, last.id
		}
		for _, row := range waiting {
			ready, err := s.readyAgain(ctx, &row, checked)
			if err != nil {
				return 0, err
			}
			if ready {
				readyAgain = append(readyAgain, sweepRow{id: row.id, workspaceID: row.workspaceID})
			}
		}
		if !fullPage || int64(len(readyAgain)) >= batch {
			break
		}
	}
	if int64(len(readyAgain)) > batch {
		readyAgain = readyAgain[:batch]
	}

	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// release_failed for a day: the problem is not passing, it stops being retried.
	if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound SET hold_reason = 'release_error', updated_at = $1 "+
		"WHERE status = 'held' AND hold_reason = 'release_failed' "+
		"AND release_failed_at IS NOT NULL AND release_failed_at <= $2",
		now.Int64(), now.Int64()-ReleaseFailedGiveUpMs); err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT o.id, o.workspace_id FROM mail_outbound o WHERE o.status = 'held' "+
		"AND o.release_at <= $1 "+
		"AND (o.hold_reason IS NULL OR o.hold_reason IN ('rate_limit', 'release_failed') "+
		"OR (o.hold_reason = 'dkim_inactive' "+
		"AND EXISTS (SELECT 1 FROM mail_drafts d "+
		"JOIN mail_addresses a ON a.id = d.from_address_id "+
		"JOIN mail_dkim_keys k ON k.domain_id = a.domain_id AND k.status = 'active' "+
		"WHERE d.id = o.draft_id))) "+
		"AND "+noSendJob+" ORDER BY o.release_at, o.id LIMIT $2", now.Int64(), batch)
	if err != nil {
		return 0, err
	}
	due, err := scanSweepRows(rows)
	if err != nil {
		return 0, err
	}
	due = append(due, readyAgain...)
	if err := enqueueSweepRows(ctx, tx, due, now); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return uint64(len(due)), nil
}

func scanSweepRows(rows *sql.Rows) ([]sweepRow, error) {
	defer rows.Close()
	list := []sweepRow{}
	for rows.Next() {
		var row sweepRow
		if err := rows.Scan(&row.id, &row.workspaceID); err != nil {
			return nil, err
		}
		list = append(list, row)
	}
	return list, rows.Err()
}

func enqueueSweepRows(ctx context.Context, tx *sql.Tx, rows []sweepRow, now timestamp.Millis) error {
	for _, row := range rows {
		outboundID, err := parseID(row.id)
		if err != nil {
			return err
		}
		workspaceID, err := parseID(row.workspaceID)
		if err != nil {
			return err
		}
		if err := enqueue(ctx, tx, sendJob(outboundID, workspaceID, now)); err != nil {
			return err
		}
	}
	return nil
}

// waitingRow is a held row of the readiness sweep.
type waitingRow struct {
	id, workspaceID, mailboxID string
	releaseAt                  int64
	fromAddressID, autoReply   *string
}

func scanWaiting(rows *sql.Rows) ([]waitingRow, error) {
	defer rows.Close()
	list := []waitingRow{}
	for rows.Next() {
		var row waitingRow
		if err := rows.Scan(&row.id, &row.workspaceID, &row.mailboxID, &row.releaseAt, &row.fromAddressID,
			&row.autoReply); err != nil {
			return nil, err
		}
		list = append(list, row)
	}
	return list, rows.Err()
}

// readyAgain is whether a message held for readiness may be released now. checked remembers each (address,
// mailbox) pair of this sweep. A message with no draft and no reply to build, or whose address or domain is
// gone, counts as ready: its release decides what becomes of it.
func (s *Store) readyAgain(ctx context.Context, row *waitingRow, checked map[[2]string]bool) (bool, error) {
	addressID := row.fromAddressID
	if addressID == nil && row.autoReply != nil {
		var auto autoReply
		if json.Unmarshal([]byte(*row.autoReply), &auto) == nil {
			addressID = &auto.FromAddressID
		}
	}
	if addressID == nil {
		return true, nil
	}
	key := [2]string{*addressID, row.mailboxID}
	if ready, ok := checked[key]; ok {
		return ready, nil
	}
	var domain string
	err := s.database.Pool().QueryRowContext(ctx, "SELECT domain_id FROM mail_addresses WHERE id = $1", *addressID).
		Scan(&domain)
	ready := true
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return false, err
	default:
		domainID, err := parseID(domain)
		if err != nil {
			return false, err
		}
		mailboxID, err := parseID(row.mailboxID)
		if err != nil {
			return false, err
		}
		readiness, err := s.SendReadiness(ctx, domainID, &mailboxID)
		switch {
		case errors.Is(err, ErrNotFound):
		case err != nil:
			return false, err
		default:
			ready = readiness.IsReady()
		}
	}
	checked[key] = ready
	return ready, nil
}

// SweepDeliveries is mail.send_sweep, delivery side: recipients left `sending` past SendingLeaseMs are deferred
// (RequeueStaleSending), recipients a provider deferred 5 days ago give up (GiveUpProviderDeferred), then
// mail.send is queued again for released messages with a due recipient (queued, or deferred and due) and no
// queued or running job (the job store gave up on a crash). The messages of a paused workspace
// (mail_send_policies.paused_at) through a shared route wait for the resume. Returns how many were queued.
func (s *Store) SweepDeliveries(ctx context.Context, now timestamp.Millis) (uint64, error) {
	if _, err := s.RequeueStaleSending(ctx, SendingLeaseMs, now); err != nil {
		return 0, err
	}
	if _, err := s.GiveUpProviderDeferred(ctx, now); err != nil {
		return 0, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT o.id, o.workspace_id FROM mail_outbound o WHERE o.status = 'released' "+
		"AND NOT ("+sharedRoute("o.route_id")+" AND EXISTS (SELECT 1 FROM mail_send_policies p "+
		"WHERE p.workspace_id = o.workspace_id AND p.paused_at IS NOT NULL)) "+
		"AND EXISTS (SELECT 1 FROM mail_outbound_recipients r WHERE r.outbound_id = o.id "+
		"AND (r.status = 'queued' OR (r.status = 'deferred' AND r.next_attempt_at <= $1))) "+
		"AND "+noSendJob+" "+
		"ORDER BY o.release_at, o.id LIMIT $2", now.Int64(), sweepBatch)
	if err != nil {
		return 0, err
	}
	due, err := scanSweepRows(rows)
	if err != nil {
		return 0, err
	}
	if err := enqueueSweepRows(ctx, tx, due, now); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return uint64(len(due)), nil
}

// HoldRelease keeps a held message waiting with reason (shown in the Outbox) after a release failed, and tells
// its author with outbound.updated (a new message has no thread yet). Undo still brings its draft back. The first
// release_failed is remembered (release_failed_at): the sweep gives up a day after it.
func (s *Store) HoldRelease(ctx context.Context, outboundID id.ID, reason string, now timestamp.Millis) error {
	result, err := s.database.Pool().ExecContext(ctx, "UPDATE mail_outbound SET hold_reason = $1, updated_at = $2, "+
		"release_failed_at = CASE WHEN $1 = 'release_failed' "+
		"THEN COALESCE(release_failed_at, $2) ELSE NULL END "+
		"WHERE id = $3 AND status = 'held'", reason, now.Int64(), outboundID.String())
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return err
	} else if changed > 0 {
		s.announceToAuthor(ctx, outboundID)
	}
	return nil
}

// announceToAuthor sends outbound.updated to the author of a message (their Outbox and Scheduled views); none
// when the author left. A failure is logged: the hold is stored either way.
func (s *Store) announceToAuthor(ctx context.Context, outboundID id.ID) {
	var workspace, mailbox, user string
	err := s.database.Pool().QueryRowContext(ctx, "SELECT o.workspace_id, o.mailbox_id, m.user_id FROM mail_outbound o "+
		"JOIN memberships m ON m.id = o.membership_id WHERE o.id = $1", outboundID.String()).
		Scan(&workspace, &mailbox, &user)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil {
		slog.Warn("mail outbound author", "error", err, "outbound_id", outboundID.String())
		return
	}
	workspaceID, err1 := parseID(workspace)
	mailboxID, err2 := parseID(mailbox)
	userID, err3 := parseID(user)
	if err1 != nil || err2 != nil || err3 != nil {
		return
	}
	events := []live.NewEvent{{
		Recipients: live.Users(userID),
		Topic:      MailTopic,
		Event: map[string]any{
			"type":        "outbound.updated",
			"mailbox_id":  mailboxID.String(),
			"outbound_id": outboundID.String(),
		},
	}}
	if _, err := live.Of(s.database).Publish(ctx, workspaceID, events); err != nil {
		slog.Warn("mail events for the live socket", "error", err)
	}
}

// cancelRelease: a held message whose draft is gone cannot be built: it is cancelled.
func (s *Store) cancelRelease(ctx context.Context, outboundID id.ID, readAt int64, now timestamp.Millis) error {
	_, err := s.database.Pool().ExecContext(ctx, "UPDATE mail_outbound SET status = 'cancelled', "+
		"hold_reason = 'draft_missing', updated_at = $1 WHERE id = $2 AND status = 'held' AND updated_at = $3",
		now.Int64(), outboundID.String(), readAt)
	return err
}
