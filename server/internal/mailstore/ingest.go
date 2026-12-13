package mailstore

// Ingest (spec §4.4, §6, §9): a receipt becomes a parsed message in each recipient mailbox, failed
// receipts are retried, and old trash is purged (spec §6.4).
//
// The raw message is read and parsed before the transaction; the message, its attachments, the threads, the
// search rows and the receipt's `ingested` mark are written in one WorkspaceTransaction of the receipt's
// workspace (every mailbox it delivers to is in that workspace). A re-run is safe: the message is unique for its
// receipt and each mailbox gets the same bytes once (mail_thread_messages (mailbox_id, raw_sha256)), so a retry
// after any failure adds nothing twice. Live events go out after the commit.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// PurgeJob is the daily job that deletes old trash and the messages and receipts nothing uses any more.
const PurgeJob = "mail.purge"

// TrashRetentionMs is how long a thread stays in Trash (spec §6.4: 30 days).
const TrashRetentionMs int64 = 30 * 24 * 60 * 60 * 1000

// MailTopic is the live socket topic of mail events.
const MailTopic = "mail"

const (
	// How long a cancelled message to send, and a revoked file link, are kept (spec §6).
	sendCancelledRetentionMs int64 = 24 * 60 * 60 * 1000
	// How long a vacation reply is remembered (one reply to a sender in 7 days).
	vacationReplyRetentionMs int64 = 7 * 24 * 60 * 60 * 1000
	// How long the recipient rows of a sent message are kept; then delivery_summary is all there is.
	recipientRetentionMs int64 = 90 * 24 * 60 * 60 * 1000
	// Rows removed by one statement, so one run does not hold the writer for long.
	purgeBatch int64 = 1000
	// Sent messages whose recipients one transaction purges.
	summaryBatch int64 = 100
	// The plain-text body kept for a message that did not parse (the raw message stays).
	fallbackBodyBytes = 1024 * 1024
	// Kept of an ingest error on the receipt.
	ingestErrorChars = 1000
)

// MailPurgeKind is mail.purge: one at a time on the cluster.
func MailPurgeKind() jobs.JobKind {
	return jobs.NewJobKind(PurgeJob).WithConcurrencyLimit(1)
}

// IngestOutcomeKind is the variant of IngestOutcome.
type IngestOutcomeKind string

const (
	// The receipt is gone (its workspace was deleted or it was purged).
	IngestOutcomeMissing IngestOutcomeKind = "missing"
	// An earlier run ingested it.
	IngestOutcomeAlreadyIngested IngestOutcomeKind = "already_ingested"
	// Ingested: MessageID and Deliveries are set.
	IngestOutcomeIngested IngestOutcomeKind = "ingested"
)

// IngestOutcome is what an ingest did. For IngestOutcomeIngested, Deliveries holds the mailboxes that got the
// message now: empty when every mailbox already had these bytes, or no recipient address is left.
type IngestOutcome struct {
	Kind       IngestOutcomeKind
	MessageID  id.ID
	Deliveries []Delivery
}

type Delivery struct {
	MailboxID id.ID
	ThreadID  id.ID
	NewThread bool
}

// PurgeResult is what a purge deleted.
type PurgeResult struct {
	Threads  uint64
	Messages uint64
	Receipts uint64
	// Outbound is the cancelled messages to send.
	Outbound uint64
	// FileLinks is the expired or revoked file links.
	FileLinks       uint64
	VacationReplies uint64
	// Recipients is the recipient rows of old sent messages (their delivery_summary stays).
	Recipients uint64
}

type ingestReceipt struct {
	workspaceID id.ID
	storageKey  string
	keyVersion  int64
	rawSHA256   string
	size        int64
	auth        string
	status      string
	receivedAt  timestamp.Millis
}

// content is the parsed message, or the raw text with a warning when it did not parse.
type content struct {
	parsed  *mail.ParsedMessage
	warning *string
}

func contentOf(raw []byte) *content {
	parsed, err := mail.Parse(raw, mail.DefaultParseLimits())
	if err == nil {
		return &content{parsed: parsed}
	}
	warning := "parse_failed"
	var parseError mail.ParseError
	if errors.As(err, &parseError) && parseError.Limit != "" {
		warning = "limit"
	}
	return &content{parsed: plainText(raw), warning: &warning}
}

func (c *content) hasAttachments() bool {
	for _, attachment := range c.parsed.Attachments {
		if !attachment.Inline {
			return true
		}
	}
	return false
}

// threadIDs is In-Reply-To and References, without duplicates.
func (c *content) threadIDs() []string {
	ids := []string{}
	for _, list := range [][]string{c.parsed.InReplyTo, c.parsed.References} {
		for _, threadID := range list {
			threadID = clean(threadID)
			if threadID != "" && !containsString(ids, threadID) {
				ids = append(ids, threadID)
			}
		}
	}
	return ids
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// plainText is the raw message as the text body (capped), with no headers parsed.
func plainText(raw []byte) *mail.ParsedMessage {
	bodyText := strings.ReplaceAll(mail.LossyUTF8(raw[:min(len(raw), fallbackBodyBytes)]), "\x00", "")
	truncate(&bodyText, fallbackBodyBytes)
	return &mail.ParsedMessage{
		InReplyTo:  []string{},
		References: []string{},
		ReplyTo:    []mail.Mailbox{},
		To:         []mail.Mailbox{},
		Cc:         []mail.Mailbox{},
		Snippet:    mail.Snippet(bodyText),
		BodyText:   bodyText,
	}
}

// clean drops NUL: Postgres text cannot hold it; mail text can.
func clean(text string) string {
	if strings.Contains(text, "\x00") {
		return strings.ReplaceAll(text, "\x00", "")
	}
	return text
}

func cleanOpt(text *string) *string {
	if text == nil {
		return nil
	}
	cleaned := clean(*text)
	return &cleaned
}

// peopleJSON is a JSON list of {"name", "address"} (keys sorted).
func peopleJSON(list []mail.Mailbox) string {
	type person struct {
		Address string  `json:"address"`
		Name    *string `json:"name"`
	}
	people := make([]person, 0, len(list))
	for _, mailbox := range list {
		people = append(people, person{Address: clean(mailbox.Address), Name: cleanOpt(mailbox.Name)})
	}
	encoded, err := jsonx.Marshal(people)
	if err != nil {
		// Strings and nulls always encode.
		panic(err)
	}
	return string(encoded)
}

// readRaw is the raw message of receipt receiptID, opened with its workspace data key; ErrNotFound when the
// receipt is gone.
func (s *Store) readRaw(ctx context.Context, receiptID id.ID) ([]byte, error) {
	receipt, err := loadReceipt(ctx, s.database.Pool(), receiptID)
	if err != nil {
		return nil, err
	}
	if receipt == nil {
		return nil, ErrNotFound
	}
	key, err := s.keys.Get(ctx, receipt.workspaceID, receipt.keyVersion)
	if err != nil {
		return nil, err
	}
	sealed, err := s.uploads.ReadBlob(ctx, receipt.storageKey)
	if err != nil {
		return nil, err
	}
	return OpenBlob(&key, ReceiptAAD(receiptID), sealed)
}

// blobReadError is the upload error of the raw message read in Ingest: RunIngestJob retries it with its own text.
type blobReadError struct{ err error }

func (e *blobReadError) Error() string { return e.err.Error() }
func (e *blobReadError) Unwrap() error { return e.err }

// Ingest parses receipt receiptID and delivers it to each recipient mailbox (spec §4.4). Safe to run again at any
// point; see the file comment.
func (s *Store) Ingest(ctx context.Context, receiptID id.ID, now timestamp.Millis) (IngestOutcome, error) {
	receipt, err := loadReceipt(ctx, s.database.Pool(), receiptID)
	if err != nil {
		return IngestOutcome{}, err
	}
	if receipt == nil {
		return IngestOutcome{Kind: IngestOutcomeMissing}, nil
	}
	if receipt.status == "ingested" {
		return IngestOutcome{Kind: IngestOutcomeAlreadyIngested}, nil
	}
	key, err := s.keys.Get(ctx, receipt.workspaceID, receipt.keyVersion)
	if err != nil {
		return IngestOutcome{}, err
	}
	sealed, err := s.uploads.ReadBlob(ctx, receipt.storageKey)
	if err != nil {
		return IngestOutcome{}, &blobReadError{err}
	}
	raw, err := OpenBlob(&key, ReceiptAAD(receiptID), sealed)
	if err != nil {
		return IngestOutcome{}, err
	}
	parsed := contentOf(raw)
	var auth mail.AuthOutcome
	reason := ""
	if json.Unmarshal([]byte(receipt.auth), &auth) == nil {
		reason = spamReason(auth)
	}

	workspaceID := receipt.workspaceID
	tx, err := s.database.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return IngestOutcome{}, err
	}
	defer tx.Rollback()
	// Another server may have finished it meanwhile.
	var status string
	err = tx.QueryRowContext(ctx, "SELECT status FROM mail_receipts WHERE id = $1", receiptID.String()).
		Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return IngestOutcome{Kind: IngestOutcomeMissing}, nil
	}
	if err != nil {
		return IngestOutcome{}, err
	}
	if status == "ingested" {
		return IngestOutcome{Kind: IngestOutcomeAlreadyIngested}, nil
	}
	messageID, err := insertMessage(ctx, tx, &stored{receiptID: receiptID, workspaceID: workspaceID,
		rawSHA256: receipt.rawSHA256, size: receipt.size, receivedAt: receipt.receivedAt}, parsed, now)
	if err != nil {
		return IngestOutcome{}, err
	}
	domains, err := verifiedDomainNames(ctx, tx, workspaceID)
	if err != nil {
		return IngestOutcome{}, err
	}
	var sender *string
	if parsed.parsed.From != nil {
		address := clean(parsed.parsed.From.Address)
		sender = &address
	}
	message := incoming{
		messageID:         messageID,
		rawSHA256:         receipt.rawSHA256,
		threadIDs:         parsed.threadIDs(),
		subject:           clean(parsed.parsed.Subject),
		normalizedSubject: clean(parsed.parsed.NormalizedSubject),
		sender:            sender,
		senderInside:      sender != nil && isInside(*sender, domains),
		receivedAt:        receipt.receivedAt,
		snippet:           clean(parsed.parsed.Snippet),
		hasAttachments:    parsed.hasAttachments(),
		spamReason:        reason,
	}

	deliveries := []Delivery{}
	var events []live.NewEvent
	mailboxes, err := recipientMailboxes(ctx, tx, receiptID, workspaceID)
	if err != nil {
		return IngestOutcome{}, err
	}
	for _, mailboxID := range mailboxes {
		filed, err := threadsFile(ctx, tx, s.database.Backend(), workspaceID, mailboxID, &message, domains, now)
		if err != nil {
			return IngestOutcome{}, err
		}
		if filed == nil {
			continue
		}
		if len(filed.users) > 0 {
			events = append(events, live.NewEvent{
				Recipients: live.Users(filed.users...),
				Topic:      MailTopic,
				Event: map[string]any{
					"type":       "thread.updated",
					"mailbox_id": mailboxID.String(),
					"thread_id":  filed.threadID.String(),
				},
			})
		}
		deliveries = append(deliveries, Delivery{MailboxID: mailboxID, ThreadID: filed.threadID,
			NewThread: filed.newThread})
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE mail_receipts SET status = 'ingested', attempts = attempts + 1, error = NULL, "+
			"updated_at = $1 WHERE id = $2",
		int64(now), receiptID.String()); err != nil {
		return IngestOutcome{}, err
	}
	if err := tx.Commit(); err != nil {
		return IngestOutcome{}, err
	}

	if len(events) > 0 {
		if _, err := live.Of(s.database).Publish(ctx, workspaceID, events); err != nil {
			// The mail is stored; the clients see it on their next refresh.
			slog.Warn("mail events for the live socket", "error", err)
		}
	}
	// Vacation replies, after the commit and each in its own transaction: a failure to queue one never fails the
	// ingest (the message is filed and the receipt is done).
	for _, delivery := range deliveries {
		if _, err := s.MaybeVacationReply(ctx, delivery.MailboxID, delivery.ThreadID, messageID, now); err != nil {
			slog.Warn("mail vacation reply", "error", err)
		}
	}
	return IngestOutcome{Kind: IngestOutcomeIngested, MessageID: messageID, Deliveries: deliveries}, nil
}

func verifiedDomainNames(ctx context.Context, tx *sql.Tx, workspaceID id.ID) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT name FROM mail_domains WHERE workspace_id = $1 AND status IN ('verified', 'suspended')",
		workspaceID.String())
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

// RecordIngestFailure records a failed ingest attempt; the last one (finalAttempt) marks the receipt `failed`,
// shown with Retry. The raw message stays.
func (s *Store) RecordIngestFailure(ctx context.Context, receiptID id.ID, message string, finalAttempt bool,
	now timestamp.Millis) error {
	message = clean(message)
	if utf8.RuneCountInString(message) > ingestErrorChars {
		runes := []rune(message)
		message = string(runes[:ingestErrorChars])
	}
	var final int64
	if finalAttempt {
		final = 1
	}
	_, err := s.database.Pool().ExecContext(ctx,
		"UPDATE mail_receipts SET attempts = attempts + 1, error = $1, "+
			"status = CASE WHEN $2 = 1 THEN 'failed' ELSE status END, updated_at = $3 "+
			"WHERE id = $4 AND status <> 'ingested'",
		message, final, int64(now), receiptID.String())
	return err
}

// RetryReceipt is Retry of a failed or stuck receipt (owners and admins): back to `pending` with a new ingest job.
// Any other receipt is Conflict("receipt_not_failed").
func (s *Store) RetryReceipt(ctx context.Context, workspaceID, actorID, receiptID id.ID) error {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return err
	}
	var status string
	var stuck db.Flag
	err = tx.QueryRowContext(ctx,
		"SELECT r.status, "+stuckSQL+" AS stuck "+
			"FROM mail_receipts r WHERE r.workspace_id = $1 AND r.id = $3",
		workspaceID.String(), int64(now)-StuckReceiptMs, receiptID.String()).Scan(&status, &stuck)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status != "failed" && !bool(stuck) {
		return Conflict("receipt_not_failed")
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE mail_receipts SET status = 'pending', attempts = 0, error = NULL, "+
			"updated_at = $1 WHERE id = $2",
		int64(now), receiptID.String()); err != nil {
		return err
	}
	payload, err := jsonx.Marshal(map[string]string{"receipt_id": receiptID.String()})
	if err != nil {
		return err
	}
	job := jobs.NewJob(MailIngestKind(), payload, now).WithWorkspace(workspaceID.String())
	if _, err := jobs.EnqueueIn(ctx, tx, job); err != nil {
		return err
	}
	return tx.Commit()
}

// Purge is mail.purge (spec §6.4): deletes threads trashed more than TrashRetentionMs ago, then the messages no
// thread holds, then the ingested receipts without a message. The blob reconcile removes their blobs.
func (s *Store) Purge(ctx context.Context, now timestamp.Millis) (PurgeResult, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return PurgeResult{}, err
	}
	defer tx.Rollback()
	var result PurgeResult
	if result.Threads, err = execCount(ctx, tx,
		"DELETE FROM mail_threads WHERE trashed_at IS NOT NULL AND trashed_at <= $1",
		int64(now)-TrashRetentionMs); err != nil {
		return PurgeResult{}, err
	}
	if result.Messages, err = execCount(ctx, tx,
		"DELETE FROM mail_messages WHERE NOT EXISTS "+
			"(SELECT 1 FROM mail_thread_messages tm WHERE tm.message_id = mail_messages.id)"); err != nil {
		return PurgeResult{}, err
	}
	if result.Receipts, err = execCount(ctx, tx,
		"DELETE FROM mail_receipts WHERE status = 'ingested' AND NOT EXISTS "+
			"(SELECT 1 FROM mail_messages m WHERE m.receipt_id = mail_receipts.id)"); err != nil {
		return PurgeResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return PurgeResult{}, err
	}
	if err := s.purgeSend(ctx, now, &result); err != nil {
		return PurgeResult{}, err
	}
	return result, nil
}

func execCount(ctx context.Context, tx *sql.Tx, query string, args ...any) (uint64, error) {
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	affected, err := result.RowsAffected()
	return uint64(affected), err
}

// purgeBatches runs batch in its own ImmediateTransaction until it deletes fewer than purgeBatch rows.
func (s *Store) purgeBatches(ctx context.Context, total *uint64,
	batch func(tx *sql.Tx) (uint64, error)) error {
	for {
		tx, err := s.database.ImmediateTransaction(ctx)
		if err != nil {
			return err
		}
		deleted, err := batch(tx)
		if err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		*total += deleted
		if deleted < uint64(purgeBatch) {
			return nil
		}
	}
}

// purgeSend deletes send data nothing needs any more, in batches of one transaction each. Held, released and
// sending messages, and recipients a sweep may still send to, stay.
func (s *Store) purgeSend(ctx context.Context, now timestamp.Millis, result *PurgeResult) error {
	at := int64(now)
	// Cancelled messages (their recipients and links go with them).
	cancelled := "SELECT id FROM mail_outbound WHERE status = 'cancelled' " +
		"AND updated_at <= $1 ORDER BY id LIMIT $2"
	if err := s.purgeBatches(ctx, &result.Outbound, func(tx *sql.Tx) (uint64, error) {
		for _, table := range []string{"mail_outbound_recipients", "mail_file_links"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE outbound_id IN ("+cancelled+")",
				at-sendCancelledRetentionMs, purgeBatch); err != nil {
				return 0, err
			}
		}
		return execCount(ctx, tx, "DELETE FROM mail_outbound WHERE id IN ("+cancelled+")",
			at-sendCancelledRetentionMs, purgeBatch)
	}); err != nil {
		return err
	}
	// Expired links, and revoked ones after a day: the blob reference goes away.
	if err := s.purgeBatches(ctx, &result.FileLinks, func(tx *sql.Tx) (uint64, error) {
		return execCount(ctx, tx,
			"DELETE FROM mail_file_links WHERE id IN (SELECT id FROM mail_file_links "+
				"WHERE expires_at <= $1 OR (revoked_at IS NOT NULL AND revoked_at <= $2) "+
				"ORDER BY id LIMIT $3)",
			at, at-sendCancelledRetentionMs, purgeBatch)
	}); err != nil {
		return err
	}
	if err := s.purgeBatches(ctx, &result.VacationReplies, func(tx *sql.Tx) (uint64, error) {
		return execCount(ctx, tx,
			"DELETE FROM mail_vacation_replies WHERE (mailbox_id, sender) IN "+
				"(SELECT mailbox_id, sender FROM mail_vacation_replies WHERE replied_at <= $1 "+
				"ORDER BY mailbox_id, sender LIMIT $2)",
			at-vacationReplyRetentionMs, purgeBatch)
	}); err != nil {
		return err
	}
	// Recipients of a finished message, all in a final status and sent over 90 days ago: the summary is written
	// (when `done` did not) and the rows go.
	for {
		count, err := s.purgeRecipientBatch(ctx, at, result)
		if err != nil {
			return err
		}
		if count < summaryBatch {
			return nil
		}
	}
}

// purgeRecipientBatch is one transaction of purgeSend's recipient step; it returns how many messages it took.
func (s *Store) purgeRecipientBatch(ctx context.Context, at int64, result *PurgeResult) (int64, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx,
		"SELECT o.id FROM mail_outbound o WHERE o.status = 'done' "+
			"AND EXISTS (SELECT 1 FROM mail_outbound_recipients r WHERE r.outbound_id = o.id) "+
			"AND NOT EXISTS (SELECT 1 FROM mail_outbound_recipients r WHERE r.outbound_id = o.id "+
			"AND (r.status NOT IN ('delivered', 'bounced', 'suppressed', 'cancelled') "+
			"OR COALESCE(r.released_at, r.updated_at) > $1)) ORDER BY o.id LIMIT $2",
		at-recipientRetentionMs, summaryBatch)
	if err != nil {
		return 0, err
	}
	ids := []string{}
	for rows.Next() {
		var outboundID string
		if err := rows.Scan(&outboundID); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, outboundID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, outbound := range ids {
		outboundID, err := parseID(outbound)
		if err != nil {
			return 0, err
		}
		var summary *string
		if err := tx.QueryRowContext(ctx, "SELECT delivery_summary FROM mail_outbound WHERE id = $1", outbound).
			Scan(&summary); err != nil {
			return 0, err
		}
		if summary == nil {
			written, err := deliverySummary(ctx, tx, outboundID)
			if err != nil {
				return 0, err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound SET delivery_summary = $1 WHERE id = $2",
				written, outbound); err != nil {
				return 0, err
			}
		}
		deleted, err := execCount(ctx, tx, "DELETE FROM mail_outbound_recipients WHERE outbound_id = $1", outbound)
		if err != nil {
			return 0, err
		}
		result.Recipients += deleted
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(ids)), nil
}

// RunIngestJob is the mail.ingest handler: attempt of maxAttempts (from the job's claim). Database and blob store
// errors are retried; the last attempt, and any other error at once, marks the receipt `failed`.
func RunIngestJob(ctx context.Context, store *Store, payload json.RawMessage, attempt, maxAttempts uint32) error {
	var fields map[string]json.RawMessage
	var text string
	var receiptID id.ID
	parsed := json.Unmarshal(payload, &fields) == nil && json.Unmarshal(fields["receipt_id"], &text) == nil
	if parsed {
		var err error
		receiptID, err = id.Parse(text)
		parsed = err == nil
	}
	if !parsed {
		return jobs.Permanent("mail.ingest needs a receipt_id")
	}
	_, err := store.Ingest(ctx, receiptID, timestamp.Now())
	if err == nil {
		return nil
	}
	var mailError *Error
	retryable := !errors.As(err, &mailError)
	var blobError *blobReadError
	switch {
	case errors.As(err, &blobError):
		text = "the raw message blob could not be read: " + blobError.err.Error()
	case retryable:
		// the database error text.
		text = "mail repository is unavailable"
	default:
		text = err.Error()
	}
	finalAttempt := !retryable || attempt >= maxAttempts
	if record := store.RecordIngestFailure(ctx, receiptID, text, finalAttempt, timestamp.Now()); record != nil {
		slog.Warn("recording a mail ingest failure", "error", record, "receipt_id", receiptID.String())
	}
	slog.Warn("mail ingest failed", "error", text, "receipt_id", receiptID.String(), "attempt", attempt)
	if retryable {
		return jobs.Retryable(text)
	}
	return jobs.Permanent(text)
}

func loadReceipt(ctx context.Context, pool *sql.DB, receiptID id.ID) (*ingestReceipt, error) {
	var receipt ingestReceipt
	var workspaceID string
	var receivedAt int64
	err := pool.QueryRowContext(ctx,
		"SELECT r.workspace_id, b.storage_key, r.key_version, r.raw_sha256, r.size, r.auth, "+
			"r.status, r.received_at FROM mail_receipts r "+
			"JOIN attachment_blobs b ON b.id = r.blob_id WHERE r.id = $1",
		receiptID.String()).Scan(&workspaceID, &receipt.storageKey, &receipt.keyVersion, &receipt.rawSHA256,
		&receipt.size, &receipt.auth, &receipt.status, &receivedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if receipt.workspaceID, err = parseID(workspaceID); err != nil {
		return nil, err
	}
	receipt.receivedAt = timestamp.Millis(receivedAt)
	return &receipt, nil
}

// stored is the receipt a message is read from.
type stored struct {
	receiptID   id.ID
	workspaceID id.ID
	rawSHA256   string
	size        int64
	receivedAt  timestamp.Millis
}

// insertMessage inserts the receipt's message (once: a re-run reads the existing one) and, the first time, its
// attachments. Returns the message id.
func insertMessage(ctx context.Context, tx *sql.Tx, receipt *stored, c *content, now timestamp.Millis) (id.ID, error) {
	parsed := c.parsed
	messageID := id.New()
	var inReplyTo *string
	if len(parsed.InReplyTo) > 0 {
		inReplyTo = cleanOpt(&parsed.InReplyTo[0])
	}
	references := make([]string, 0, len(parsed.References))
	for _, reference := range parsed.References {
		references = append(references, clean(reference))
	}
	referenceIDs, err := jsonx.Marshal(references)
	if err != nil {
		return id.ID{}, err
	}
	var fromName, fromAddr, sender *string
	if parsed.From != nil {
		fromName = cleanOpt(parsed.From.Name)
		fromAddr = cleanOpt(&parsed.From.Address)
	}
	if parsed.Sender != nil {
		sender = cleanOpt(&parsed.Sender.Address)
	}
	var sentAt *int64
	if parsed.SentAt != nil {
		// checked_mul(1000): an overflow is no date.
		if seconds := *parsed.SentAt; seconds <= math.MaxInt64/1000 && seconds >= math.MinInt64/1000 {
			millis := seconds * 1000
			sentAt = &millis
		}
	}
	var htmlPart *int64
	if parsed.HTMLPart != nil {
		part := int64(*parsed.HTMLPart)
		htmlPart = &part
	}
	var hasAttachments int64
	if c.hasAttachments() {
		hasAttachments = 1
	}
	result, err := tx.ExecContext(ctx,
		"INSERT INTO mail_messages (id, workspace_id, receipt_id, raw_sha256, message_id_header, "+
			"in_reply_to, reference_ids, from_name, from_addr, sender, reply_to, to_addrs, cc_addrs, "+
			"subject, sent_at, received_at, snippet, body_text, has_attachments, size, html_part, warning, "+
			"created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, "+
			"$17, $18, $19, $20, $21, $22, $23) ON CONFLICT (receipt_id) DO NOTHING",
		messageID.String(), receipt.workspaceID.String(), receipt.receiptID.String(), receipt.rawSHA256,
		cleanOpt(parsed.MessageID), inReplyTo, string(referenceIDs), fromName, fromAddr, sender,
		peopleJSON(parsed.ReplyTo), peopleJSON(parsed.To), peopleJSON(parsed.Cc), clean(parsed.Subject),
		sentAt, int64(receipt.receivedAt), clean(parsed.Snippet), clean(parsed.BodyText), hasAttachments,
		receipt.size, htmlPart, c.warning, int64(now))
	if err != nil {
		return id.ID{}, err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return id.ID{}, err
	}
	if inserted == 0 {
		var existing string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM mail_messages WHERE receipt_id = $1",
			receipt.receiptID.String()).Scan(&existing); err != nil {
			return id.ID{}, err
		}
		return parseID(existing)
	}
	for _, attachment := range parsed.Attachments {
		if err := insertAttachment(ctx, tx, messageID, &attachment); err != nil {
			return id.ID{}, err
		}
	}
	return messageID, nil
}

func insertAttachment(ctx context.Context, tx *sql.Tx, messageID id.ID, attachment *mail.AttachmentInfo) error {
	sniffed := "application/octet-stream"
	if attachment.SniffedType != nil {
		sniffed = *attachment.SniffedType
	}
	size := int64(math.MaxInt64)
	if attachment.Size <= math.MaxInt64 {
		size = int64(attachment.Size)
	}
	disposition := "attachment"
	if attachment.Inline {
		disposition = "inline"
	}
	_, err := tx.ExecContext(ctx,
		"INSERT INTO mail_attachments (id, message_id, filename, declared_type, sniffed_type, size, "+
			"part_id, content_id, disposition) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) "+
			"ON CONFLICT (message_id, part_id) DO NOTHING",
		id.New().String(), messageID.String(), cleanOpt(attachment.Filename), clean(attachment.DeclaredType),
		sniffed, size, int64(attachment.PartID), cleanOpt(attachment.ContentID), disposition)
	return err
}

// recipientMailboxes is the mailboxes of the receipt's recipients that still exist in its workspace, each once
// (two addresses of one mailbox in RCPT TO deliver once). A removed address is skipped.
func recipientMailboxes(ctx context.Context, tx *sql.Tx, receiptID, workspaceID id.ID) ([]id.ID, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT DISTINCT a.mailbox_id FROM mail_receipt_recipients r "+
			"JOIN mail_addresses a ON a.id = r.address_id "+
			"JOIN mailboxes mb ON mb.id = a.mailbox_id "+
			"WHERE r.receipt_id = $1 AND mb.workspace_id = $2 ORDER BY a.mailbox_id",
		receiptID.String(), workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []id.ID{}
	for rows.Next() {
		var mailboxID string
		if err := rows.Scan(&mailboxID); err != nil {
			return nil, err
		}
		parsed, err := parseID(mailboxID)
		if err != nil {
			return nil, err
		}
		ids = append(ids, parsed)
	}
	return ids, rows.Err()
}
