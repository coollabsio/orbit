package mailstore

// Send, undo and scheduled send (spec §5.3), and the store side of delivery (§5.3 steps 5–7, §5.4).
// Sending a draft makes one mail_outbound row that is `held` until release_at (the member's undo time, or the
// scheduled time) and enqueues the mail.send job for that time. The draft stays, so Undo can open it again. The
// release (the job) and the undo both change the row with one UPDATE … WHERE status = 'held', so exactly one of
// them wins a race.
//
// Enums with data: AttemptResult is a struct with a Kind (AttemptDelivered, AttemptBounced, AttemptDeferred) and
// the fields of that variant; Claim is a struct with a Kind (ClaimNotReleased, ClaimPaused, ClaimLimited,
// ClaimClaimed) and the fields of that variant. record_outcomes' &[(Id, AttemptResult)] is []RecipientAttempt.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// SendJob is the job that releases and delivers an outbound message.
const SendJob = "mail.send"

const (
	// The default undo time of a member, in seconds.
	defaultUndoSeconds int64 = 10
	// A scheduled send is at most this far ahead (one year).
	scheduleMaxMs int64 = 366 * 24 * 60 * 60 * 1000
	// What the body and the headers of a message cost besides its files, as slack.
	headerBytes int64 = 4096
)

// MailSendKind is mail.send: eight at a time on the cluster, two of them for one workspace. The payload holds
// IDs only.
func MailSendKind() jobs.JobKind {
	return jobs.NewJobKind(SendJob).WithConcurrencyLimit(8).WithWorkspaceLimit(2)
}

// Outbound is a message waiting to go, going or gone.
type Outbound struct {
	ID id.ID
	// `held`, `cancelled`, `released` or `done`.
	Status    string
	ReleaseAt timestamp.Millis
	Scheduled bool
	// Why a held message waits beyond its time (`rate_limit`, `paused`).
	HoldReason *string
}

// OutboundItem is a row of the Scheduled and Outbox lists.
type OutboundItem struct {
	Outbound  Outbound
	MailboxID id.ID
	DraftID   *id.ID
	Subject   string
	To        []string
}

// OutboundView is which messages a list shows.
type OutboundView string

const (
	// Held for a scheduled time.
	OutboundViewScheduled OutboundView = "scheduled"
	// Held for the undo time or a limit, and released but not yet finished.
	OutboundViewOutbox OutboundView = "outbox"
)

const outboundColumns = "id, status, release_at, scheduled, hold_reason"

// outboundScan reads the outboundColumns (in that order) of a row.
func outboundScan(row interface{ Scan(...any) error }) (Outbound, error) {
	var (
		o         Outbound
		rawID     string
		scheduled int64
	)
	if err := row.Scan(&rawID, &o.Status, &o.ReleaseAt, &scheduled, &o.HoldReason); err != nil {
		return Outbound{}, err
	}
	parsed, err := parseID(rawID)
	if err != nil {
		return Outbound{}, err
	}
	o.ID = parsed
	o.Scheduled = scheduled != 0
	return o, nil
}

// sendPayload is the payload JSON of a mail.send job, as {"outbound_id": …}.
func sendPayload(outboundID id.ID) string {
	return `{"outbound_id":"` + outboundID.String() + `"}`
}

func sendJob(outboundID, workspaceID id.ID, releaseAt timestamp.Millis) jobs.Job {
	return jobs.NewJob(MailSendKind(), json.RawMessage(sendPayload(outboundID)), releaseAt).
		WithWorkspace(workspaceID.String())
}

func enqueue(ctx context.Context, tx *sql.Tx, job jobs.Job) error {
	_, err := jobs.EnqueueIn(ctx, tx, job)
	return err
}

// recipients is the distinct normalized recipients of a draft; a bad address is invalid_address.
func recipients(draft *Draft) (map[string]struct{}, error) {
	all := map[string]struct{}{}
	for _, list := range [][]string{draft.To, draft.Cc, draft.Bcc} {
		for _, address := range list {
			normalized, err := mail.NormalizeAddress(strings.TrimSpace(address))
			if err != nil {
				return nil, Unprocessable("invalid_address")
			}
			all[normalized.String()] = struct{}{}
		}
	}
	if len(all) == 0 {
		return nil, Unprocessable("no_recipients")
	}
	return all, nil
}

// routeSettingsSQL: the id, kind and settings of the route a domain sends through (its own, else the instance
// default), without the route's secrets.
const routeSettingsSQL = "SELECT r.id, r.kind, r.settings FROM mail_domains d " +
	"JOIN mail_send_routes r ON r.id = COALESCE(d.send_route_id, " +
	"(SELECT s.mail_send_route_id FROM instance_settings s WHERE s.id = 1)) " +
	"WHERE d.id = $1"

// routeMaxBytes is the largest encoded message a route takes: its own setting, else the default of its kind.
func routeMaxBytes(kind, settings string) (int64, error) {
	parsed, ok := ParseSendRouteKind(kind)
	if !ok {
		return 0, ErrNotFound
	}
	var decoded RouteSettings
	if err := json.Unmarshal([]byte(settings), &decoded); err != nil {
		decoded = RouteSettings{}
	}
	if decoded.MaxMessageBytes == 0 {
		return parsed.DefaultMaxBytes(), nil
	}
	return decoded.MaxMessageBytes, nil
}

// encodedSize is the size of the message as it is sent: the text and base64 for each file that is not a link.
func encodedSize(draft *Draft) int64 {
	var files int64
	for _, file := range draft.Files {
		if !file.AsLink {
			files += (max(file.Size, 0) + 2) / 3 * 4
		}
	}
	// The body goes as HTML and as a text alternative, each as base64 (4/3).
	body := int64(len(draft.BodyHTML) + len(mail.HTMLToText(draft.BodyHTML)))
	return headerBytes + int64(len(draft.Subject)) + (body+2)/3*4 + files
}

// DomainMaxMessageBytes is the largest message the route of a domain takes; nil without a route.
func (s *Store) DomainMaxMessageBytes(ctx context.Context, domainID id.ID) (*int64, error) {
	var routeID, kind, settings string
	err := s.database.Pool().QueryRowContext(ctx, routeSettingsSQL, domainID.String()).
		Scan(&routeID, &kind, &settings)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	bytes, err := routeMaxBytes(kind, settings)
	if err != nil {
		return nil, err
	}
	return &bytes, nil
}

// SendDraft sends the member's draft (spec §5.3): checks, then holds it for the undo time (or until
// scheduledAt) and queues the job. A second call for the same draft returns the same row; the row of an undone
// send is held again. ErrNotFound for a draft that is not the member's.
func (s *Store) SendDraft(ctx context.Context, membershipID, draftID id.ID, scheduledAt *timestamp.Millis,
	now timestamp.Millis) (Outbound, error) {
	return s.SendDraftBetween(ctx, membershipID, draftID, scheduledAt, now, nil)
}

// SendDraftBetween is SendDraft, calling between (when not nil) after the checks and before the hold. For tests
// of a change that lands in between (file changes do not bump the draft's version).
func (s *Store) SendDraftBetween(ctx context.Context, membershipID, draftID id.ID, scheduledAt *timestamp.Millis,
	now timestamp.Millis, between func()) (Outbound, error) {
	if scheduledAt != nil && (*scheduledAt <= now || scheduledAt.Int64() > now.Int64()+scheduleMaxMs) {
		return Outbound{}, Invalid("scheduled_at")
	}
	read, err := s.database.Transaction(ctx)
	if err != nil {
		return Outbound{}, err
	}
	defer read.Rollback()
	draft, err := loadDraft(ctx, read, membershipID, draftID)
	if err != nil {
		return Outbound{}, err
	}
	var workspace string
	if err := read.QueryRowContext(ctx, "SELECT workspace_id FROM mail_drafts WHERE id = $1", draftID.String()).
		Scan(&workspace); err != nil {
		return Outbound{}, err
	}
	workspaceID, err := parseID(workspace)
	if err != nil {
		return Outbound{}, err
	}
	found, err := outboundScan(read.QueryRowContext(ctx, "SELECT "+outboundColumns+
		" FROM mail_outbound WHERE draft_id = $1 AND status <> 'cancelled'", draftID.String()))
	if err == nil {
		return found, read.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Outbound{}, err
	}
	// Send-as is checked again now: the member may have left the mailbox since the draft.
	if err := checkSendable(ctx, read, workspaceID, membershipID, draft.FromAddressID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return Outbound{}, Forbidden("send_as_denied")
		}
		return Outbound{}, err
	}
	var addressMailbox, domain string
	if err := read.QueryRowContext(ctx, "SELECT mailbox_id, domain_id FROM mail_addresses WHERE id = $1",
		draft.FromAddressID.String()).Scan(&addressMailbox, &domain); err != nil {
		return Outbound{}, err
	}
	mailboxID, err := parseID(addressMailbox)
	if err != nil {
		return Outbound{}, err
	}
	domainID, err := parseID(domain)
	if err != nil {
		return Outbound{}, err
	}
	if draft.ThreadID != nil {
		// D13: a reply goes from an address of the thread's mailbox.
		var threadMailbox string
		err := read.QueryRowContext(ctx, "SELECT mailbox_id FROM mail_threads WHERE id = $1",
			draft.ThreadID.String()).Scan(&threadMailbox)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Outbound{}, err
		}
		if err != nil || threadMailbox != addressMailbox {
			return Outbound{}, Forbidden("send_as_denied")
		}
	}
	var (
		routeFound               bool
		routeRaw, kind, settings string
		routeID                  *id.ID
	)
	err = read.QueryRowContext(ctx, routeSettingsSQL, domainID.String()).Scan(&routeRaw, &kind, &settings)
	switch {
	case err == nil:
		routeFound = true
		parsed, err := parseID(routeRaw)
		if err != nil {
			return Outbound{}, err
		}
		routeID = &parsed
	case !errors.Is(err, sql.ErrNoRows):
		return Outbound{}, err
	}
	limited, err := routeLimited(ctx, read, routeID)
	if err != nil {
		return Outbound{}, err
	}
	isPaused := false
	if limited {
		if isPaused, err = paused(ctx, read, workspaceID); err != nil {
			return Outbound{}, err
		}
	}
	if err := read.Commit(); err != nil {
		return Outbound{}, err
	}

	readiness, err := s.SendReadiness(ctx, domainID, &mailboxID)
	if err != nil {
		return Outbound{}, err
	}
	if !readiness.IsReady() {
		return Outbound{}, NotReady(readiness.Reason)
	}
	if isPaused {
		return Outbound{}, Conflict("sending_paused")
	}
	all, err := recipients(&draft)
	if err != nil {
		return Outbound{}, err
	}
	var maxBytes int64
	if routeFound {
		if maxBytes, err = routeMaxBytes(kind, settings); err != nil {
			return Outbound{}, err
		}
	}
	if size := encodedSize(&draft); maxBytes > 0 && size > maxBytes {
		return Outbound{}, MessageTooLarge(maxBytes, size)
	}

	if between != nil {
		between()
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return Outbound{}, err
	}
	defer tx.Rollback()
	if limited {
		limits, err := loadLimits(ctx, tx, workspaceID, s.cloud)
		if err != nil {
			return Outbound{}, err
		}
		if limits != nil && int64(len(all)) > limits.MaxRecipients {
			return Outbound{}, Unprocessable("too_many_recipients")
		}
	}
	// The draft must be the one that was checked. File changes do not bump the version, so the size is checked
	// again on the files as they are now.
	current, err := loadDraft(ctx, tx, membershipID, draftID)
	if err != nil {
		return Outbound{}, err
	}
	if current.Version != draft.Version {
		return Outbound{}, Conflict("draft_conflict")
	}
	if size := encodedSize(&current); maxBytes > 0 && size > maxBytes {
		return Outbound{}, MessageTooLarge(maxBytes, size)
	}
	existing, err := outboundScan(tx.QueryRowContext(ctx, "SELECT "+outboundColumns+
		" FROM mail_outbound WHERE draft_id = $1", draftID.String()))
	hasExisting := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Outbound{}, err
	}
	if hasExisting && existing.Status != "cancelled" {
		return existing, nil
	}
	var undo sql.NullInt64
	err = tx.QueryRowContext(ctx, "SELECT undo_send_seconds FROM mail_member_settings WHERE membership_id = $1",
		membershipID.String()).Scan(&undo)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Outbound{}, err
	}
	undoSeconds := defaultUndoSeconds
	if undo.Valid {
		undoSeconds = undo.Int64
	}
	heldUntil := now.Int64() + undoSeconds*1000
	releaseAt := heldUntil
	if scheduledAt != nil {
		releaseAt = max(scheduledAt.Int64(), heldUntil)
	}
	// A message over a window is not refused: it waits in the Outbox for room.
	var holdReason *string
	if limited {
		room, err := s.WindowAllows(ctx, tx, workspaceID, &membershipID, int64(len(all)), now, nil)
		if err != nil {
			return Outbound{}, err
		}
		if room != nil && room.Int64() > releaseAt {
			releaseAt = room.Int64()
			reason := "rate_limit"
			holdReason = &reason
		}
	}
	release := timestamp.Millis(releaseAt)
	outboundID := id.New()
	if hasExisting {
		outboundID = existing.ID
	}
	scheduled := int64(0)
	if scheduledAt != nil {
		scheduled = 1
	}
	if hasExisting {
		_, err = tx.ExecContext(ctx, "UPDATE mail_outbound SET status = 'held', release_at = $1, scheduled = $2, "+
			"hold_reason = $3, route_id = $4, mailbox_id = $5, release_failed_at = NULL, "+
			"updated_at = $6 WHERE id = $7 AND status = 'cancelled'",
			releaseAt, scheduled, holdReason, routeID, mailboxID.String(), now.Int64(), outboundID.String())
	} else {
		_, err = tx.ExecContext(ctx, "INSERT INTO mail_outbound (id, workspace_id, membership_id, mailbox_id, "+
			"draft_id, route_id, status, release_at, scheduled, hold_reason, created_at, updated_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, 'held', $7, $8, $9, $10, $10)",
			outboundID.String(), workspaceID.String(), membershipID.String(), mailboxID.String(), draftID.String(),
			routeID, releaseAt, scheduled, holdReason, now.Int64())
	}
	if err != nil {
		return Outbound{}, err
	}
	if err := enqueue(ctx, tx, sendJob(outboundID, workspaceID, release)); err != nil {
		return Outbound{}, err
	}
	if err := tx.Commit(); err != nil {
		return Outbound{}, err
	}
	return Outbound{ID: outboundID, Status: "held", ReleaseAt: release, Scheduled: scheduledAt != nil,
		HoldReason: holdReason}, nil
}

// CancelOutbound is Undo or cancel (spec §5.3): the held message becomes `cancelled` and its draft is returned
// for the composer. Conflict("already_sent") for a message that is no longer held. The change is one conditional
// UPDATE, so it races safely with ClaimRelease.
func (s *Store) CancelOutbound(ctx context.Context, membershipID, outboundID id.ID, now timestamp.Millis) (Draft, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return Draft{}, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE mail_outbound SET status = 'cancelled', hold_reason = NULL, "+
		"updated_at = $1 WHERE id = $2 AND membership_id = $3 AND status = 'held'",
		now.Int64(), outboundID.String(), membershipID.String())
	if err != nil {
		return Draft{}, err
	}
	if affected, err := result.RowsAffected(); err != nil {
		return Draft{}, err
	} else if affected != 1 {
		var exists string
		err := tx.QueryRowContext(ctx, "SELECT id FROM mail_outbound WHERE id = $1 AND membership_id = $2",
			outboundID.String(), membershipID.String()).Scan(&exists)
		switch {
		case err == nil:
			return Draft{}, Conflict("already_sent")
		case errors.Is(err, sql.ErrNoRows):
			return Draft{}, ErrNotFound
		default:
			return Draft{}, err
		}
	}
	var draft *string
	if err := tx.QueryRowContext(ctx, "SELECT draft_id FROM mail_outbound WHERE id = $1", outboundID.String()).
		Scan(&draft); err != nil {
		return Draft{}, err
	}
	if draft == nil {
		return Draft{}, ErrNotFound
	}
	draftID, err := parseID(*draft)
	if err != nil {
		return Draft{}, err
	}
	found, err := loadDraft(ctx, tx, membershipID, draftID)
	if err != nil {
		return Draft{}, err
	}
	return found, tx.Commit()
}

// ClaimRelease is the release side of the race with CancelOutbound: held -> released when the message is due.
// True for the one caller that got it. Release claims with the same condition inside its own transaction, so a
// failed build leaves the row held.
func (s *Store) ClaimRelease(ctx context.Context, outboundID id.ID, now timestamp.Millis) (bool, error) {
	result, err := s.database.Pool().ExecContext(ctx, "UPDATE mail_outbound SET status = 'released', "+
		"hold_reason = NULL, updated_at = $1 WHERE id = $2 AND status = 'held' AND release_at <= $1",
		now.Int64(), outboundID.String())
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

// ListOutbound is the member's Scheduled or Outbox list, the next to go first.
func (s *Store) ListOutbound(ctx context.Context, membershipID id.ID, view OutboundView,
	mailboxID *id.ID) ([]OutboundItem, error) {
	condition := "o.status = 'held' AND o.scheduled = 1"
	if view == OutboundViewOutbox {
		condition = "((o.status = 'held' AND o.scheduled = 0) OR o.status = 'released')"
	}
	// A held message reads its draft; a released one (its draft is deleted) the sent message.
	query := db.NewSqlBuilder("SELECT o.id, o.mailbox_id, o.status, o.release_at, o.scheduled, o.hold_reason, " +
		"o.draft_id, d.subject, d.to_addrs, m.subject AS sent_subject, m.to_addrs AS sent_to " +
		"FROM mail_outbound o " +
		"LEFT JOIN mail_drafts d ON d.id = o.draft_id " +
		"LEFT JOIN mail_messages m ON m.id = o.message_id " +
		"WHERE " + condition + " AND o.membership_id = ")
	query.PushBind(membershipID.String())
	if mailboxID != nil {
		query.Push(" AND o.mailbox_id = ").PushBind(mailboxID.String())
	}
	query.Push(" ORDER BY o.release_at, o.id")
	rows, err := s.database.Pool().QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []OutboundItem{}
	for rows.Next() {
		var (
			item                                      OutboundItem
			rawID, mailbox                            string
			scheduled                                 int64
			draftID, subject, to, sentSubject, sentTo *string
		)
		if err := rows.Scan(&rawID, &mailbox, &item.Outbound.Status, &item.Outbound.ReleaseAt, &scheduled,
			&item.Outbound.HoldReason, &draftID, &subject, &to, &sentSubject, &sentTo); err != nil {
			return nil, err
		}
		if item.Outbound.ID, err = parseID(rawID); err != nil {
			return nil, err
		}
		item.Outbound.Scheduled = scheduled != 0
		if item.MailboxID, err = parseID(mailbox); err != nil {
			return nil, err
		}
		if draftID != nil {
			parsed, err := parseID(*draftID)
			if err != nil {
				return nil, err
			}
			item.DraftID = &parsed
		}
		item.To = []string{}
		switch {
		case to != nil:
			var list []string
			if json.Unmarshal([]byte(*to), &list) == nil && list != nil {
				item.To = list
			}
		case sentTo != nil:
			for _, person := range people(*sentTo) {
				item.To = append(item.To, person.Address)
			}
		}
		switch {
		case subject != nil:
			item.Subject = *subject
		case sentSubject != nil:
			item.Subject = *sentSubject
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// ---- Delivery (spec §5.3 steps 5–7, §5.4) ----

// RetryStepsMs are the waits after each deferred attempt: 1 m, 5 m, 15 m, 30 m, 1 h, 2 h, 4 h, 8 h, 12 h, 24 h,
// 24 h, 24 h (RFC 5321 §4.5.4.1). A recipient deferred again after the last one has bounced (GaveUp).
var RetryStepsMs = [12]int64{
	60_000,
	5 * 60_000,
	15 * 60_000,
	30 * 60_000,
	3_600_000,
	2 * 3_600_000,
	4 * 3_600_000,
	8 * 3_600_000,
	12 * 3_600_000,
	24 * 3_600_000,
	24 * 3_600_000,
	24 * 3_600_000,
}

const (
	// DelayedAfterMs: a deferred recipient whose first attempt (released_at) is older than this shows Delayed.
	DelayedAfterMs int64 = 4 * 3_600_000
	// SendTimeoutMs is the deadline of all the adapter and intake calls of one delivery run, from its claim; the
	// recipients of calls not finished by then are deferred with "Timed out".
	SendTimeoutMs int64 = 20 * 60_000
	// SendingLeaseMs: a recipient that stays `sending` longer than this was left by a worker that stopped between
	// the claim and the result: it is deferred and sent again (at least once, spec §5.4). Longer than the run
	// deadline SendTimeoutMs, so an attempt that is still running is never handed to another; the late result of
	// an attempt that was handed on is ignored (RecordOutcomes).
	SendingLeaseMs int64 = 30 * 60_000
	// GaveUp is the response of a recipient that was still deferred after the last retry step.
	GaveUp = "Gave up after 5 days"
	// Unreadable is the response of a recipient when the sent message could not be read (then `: <error>`).
	Unreadable = "The message could not be read"
	// RouteTooLarge is Orbit's own refusal of a message larger than the route allows (the adapter pre-check).
	RouteTooLarge = "5.3.4 The message is larger than the route allows"
	// LocalTooLarge: this instance's intake refused a local message as too large.
	LocalTooLarge = "552 5.3.4 The message is larger than this server accepts"
	// LocalDomainUnavailable: the local receiving domain is disabled, or suspended past its grace period.
	LocalDomainUnavailable = "550 5.7.1 The domain does not accept mail"
	// LocalMailboxSuspended: the local receiving mailbox is suspended.
	LocalMailboxSuspended = "550 5.2.1 The mailbox is not active"
)

// DeferCause is why a recipient was deferred; at the give-up it picks the BounceKind.
type DeferCause string

const (
	// A 4xx, a network error or a timeout of the next hop: BounceKindGaveUp.
	DeferCauseTemporary DeferCause = "temporary"
	// The route is at fault (an adapter's route error): BounceKindRoute.
	DeferCauseRoute DeferCause = "route"
	// The sent message could not be read: BounceKindUnreadable.
	DeferCauseUnreadable DeferCause = "unreadable"
)

// AttemptKind is the variant of AttemptResult.
type AttemptKind int

const (
	AttemptDelivered AttemptKind = iota
	AttemptBounced
	AttemptDeferred
)

// AttemptResult is the result of one attempt for one recipient, as recorded. The kinds are data set by the code
// that decided them (the adapter's flags, intake, delivery), never read from a response's text, so a remote
// server cannot pass as Orbit or as the route.
type AttemptResult struct {
	Kind AttemptKind
	// Delivered.
	ProviderMessageID *string
	// Bounced, Deferred.
	Response string
	// Bounced.
	BounceKind BounceKind
	// Deferred.
	Cause DeferCause
}

// RecipientAttempt is one entry of RecordOutcomes: the result of the attempt for a recipient.
type RecipientAttempt struct {
	RecipientID id.ID
	Result      AttemptResult
}

// BounceKind is why a bounced recipient bounced (mail_outbound_recipients.bounce_kind). Only BounceKindHard (and
// complaints) count toward the bounce rate and the suppression list: every other kind is not a bad address.
type BounceKind string

const (
	// A 5xx refusal of the address (SMTP, a provider's API, or an unknown user at this instance's intake).
	BounceKindHard BounceKind = "hard"
	// Orbit refused the message itself, not the address: larger than the route or this server allows, or the
	// local receiving domain or mailbox is unavailable.
	BounceKindRejected BounceKind = "rejected"
	// Still deferred after the last retry step.
	BounceKindGaveUp BounceKind = "gave_up"
	// Gave up, and the last attempt failed on the route (`Route error: …`).
	BounceKindRoute BounceKind = "route"
	// The sent message could not be read.
	BounceKindUnreadable BounceKind = "unreadable"
)

func (k BounceKind) AsStr() string { return string(k) }

// ParseBounceKind parses a BounceKind name.
func ParseBounceKind(value string) (BounceKind, bool) {
	switch kind := BounceKind(value); kind {
	case BounceKindHard, BounceKindRejected, BounceKindGaveUp, BounceKindRoute, BounceKindUnreadable:
		return kind, true
	}
	return "", false
}

// RecipientRow is a recipient claimed for one attempt.
type RecipientRow struct {
	ID id.ID
	// Normalized (local@domain, the domain in lower-case A-labels).
	Address string
	// `to`, `cc` or `bcc`.
	Kind string
	// With this attempt.
	Attempts int64
}

// OutboundDelivery is a released message, as delivery needs it.
type OutboundDelivery struct {
	OutboundID  id.ID
	WorkspaceID id.ID
	MailboxID   id.ID
	// The sent message's receipt: its sealed raw bytes are what goes out.
	ReceiptID id.ID
	// The From address.
	FromAddress string
	// The domain of the From address.
	FromDomain string
	// That domain's row in the workspace (its send route); nil when it was removed.
	DomainID *id.ID
}

// ClaimKind is the variant of Claim.
type ClaimKind int

const (
	// The message is not released (held, cancelled, done) or is gone.
	ClaimNotReleased ClaimKind = iota
	// The workspace's sending is paused: the message waits with hold_reason = 'paused' and no run until the pause
	// is lifted.
	ClaimPaused
	// Over a send limit: the message waits with hold_reason = 'limit' until Claim.Until.
	ClaimLimited
	// Claim.Recipients are `sending` with the attempt's ID. Changed: a status changed (claimed or suppressed).
	ClaimClaimed
)

// Claim is what ClaimRecipients did.
type Claim struct {
	Kind ClaimKind
	// Limited.
	Until timestamp.Millis
	// Claimed.
	Recipients []RecipientRow
	Changed    bool
}

// Recorded is what RecordOutcomes did.
type Recorded struct {
	// Every recipient is final: the message is `done`.
	Done bool
	// When a recipient is due again (a deferred one, or one another attempt is sending).
	NextAt *timestamp.Millis
	// A recipient bounced now: the thread went back to the Inbox, unread.
	Bounced bool
}

// RecipientStatus is the delivery status of one recipient (the Outbox and the message's status line).
type RecipientStatus struct {
	ID      id.ID
	Address string
	Kind    string
	// `queued`, `sending`, `delivered`, `deferred`, `bounced`, `suppressed` or `cancelled`.
	Status            string
	Attempts          int64
	NextAttemptAt     *timestamp.Millis
	LastResponse      *string
	ProviderMessageID *string
	// Deferred, and the first attempt is more than DelayedAfterMs ago.
	Delayed bool
	// Why it bounced, for a `bounced` recipient.
	BounceKind *BounceKind
	// Retry works: the recipient bounced or was suppressed and its row still exists. False for a recipient read
	// from delivery_summary (its row was purged).
	Retryable bool
}

// ThreadAudience is the readers of an outbound message's thread, for thread.updated.
type ThreadAudience struct {
	WorkspaceID id.ID
	MailboxID   id.ID
	ThreadID    id.ID
	Users       []id.ID
}

// outboundOpen: recipients Orbit still has to send: queued, sending, or deferred to a next attempt. A recipient
// that a provider's event deferred has no next attempt (the provider retries, Orbit does not: events), so it does
// not keep the message open.
const outboundOpen = "(status IN ('queued', 'sending') " +
	"OR (status = 'deferred' AND next_attempt_at IS NOT NULL))"

// nextDue is when a recipient of the message is due again: a queued one now, a deferred one at its next attempt,
// one that another attempt is sending when its lease ends.
func nextDue(ctx context.Context, tx *sql.Tx, outboundID id.ID, now timestamp.Millis) (*timestamp.Millis, error) {
	var next sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT MIN(CASE WHEN status = 'deferred' THEN next_attempt_at "+
		"WHEN status = 'queued' THEN $1 ELSE updated_at + $2 END) "+
		"FROM mail_outbound_recipients WHERE outbound_id = $3 "+
		"AND status IN ('queued', 'sending', 'deferred')",
		now.Int64(), SendingLeaseMs, outboundID.String()).Scan(&next); err != nil {
		return nil, err
	}
	return millisPtr(next), nil
}

// legacyRecipientID is the ID of the index-th recipient of a summary that has no IDs: the message's ID with the
// position folded into its low bytes.
func legacyRecipientID(outboundID id.ID, index int) id.ID {
	bytes := outboundID.Bytes()
	position := uint32(index)
	for i := range 4 {
		bytes[12+i] ^= byte(position >> (24 - 8*i))
	}
	return id.ID(bytes)
}

// Kept of a recipient's last response in delivery_summary.
const summaryResponseBytes = 500

// summaryEntry is one entry of delivery_summary, with its keys sorted.
type summaryEntry struct {
	Address    string  `json:"address"`
	BounceKind *string `json:"bounce_kind"`
	ID         string  `json:"id"`
	Kind       string  `json:"kind"`
	Response   *string `json:"response"`
	Status     string  `json:"status"`
}

// deliverySummary is the delivery_summary of the message: [{address, kind, status, response, bounce_kind}].
func deliverySummary(ctx context.Context, tx *sql.Tx, outboundID id.ID) (string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id, address, kind, status, last_response, bounce_kind "+
		"FROM mail_outbound_recipients WHERE outbound_id = $1 ORDER BY created_at, id", outboundID.String())
	if err != nil {
		return "", err
	}
	defer rows.Close()
	summary := []summaryEntry{}
	for rows.Next() {
		var entry summaryEntry
		if err := rows.Scan(&entry.ID, &entry.Address, &entry.Kind, &entry.Status, &entry.Response,
			&entry.BounceKind); err != nil {
			return "", err
		}
		if entry.Response != nil {
			response := *entry.Response
			truncate(&response, summaryResponseBytes)
			entry.Response = &response
		}
		summary = append(summary, entry)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	encoded, err := jsonx.Marshal(summary)
	return string(encoded), err
}

// finishIfDone marks the message `done` with the summary of its recipients once none is open.
func finishIfDone(ctx context.Context, tx *sql.Tx, outboundID id.ID, now timestamp.Millis) (bool, error) {
	var open int64
	if err := tx.QueryRowContext(ctx, "SELECT CAST(COUNT(*) AS BIGINT) FROM mail_outbound_recipients "+
		"WHERE outbound_id = $1 AND "+outboundOpen, outboundID.String()).Scan(&open); err != nil {
		return false, err
	}
	if open > 0 {
		return false, nil
	}
	summary, err := deliverySummary(ctx, tx, outboundID)
	if err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, "UPDATE mail_outbound SET status = 'done', hold_reason = NULL, "+
		"delivery_summary = $1, updated_at = $2 WHERE id = $3 AND status = 'released'",
		summary, now.Int64(), outboundID.String())
	if err != nil {
		return false, err
	}
	done, err := result.RowsAffected()
	return done == 1, err
}

// updateSummary: a message that is `done` already gets its summary written again (a later bounce changed a
// recipient); one still going is marked `done` when nothing is open.
func updateSummary(ctx context.Context, tx *sql.Tx, outboundID id.ID, now timestamp.Millis) error {
	finished, err := finishIfDone(ctx, tx, outboundID, now)
	if err != nil || finished {
		return err
	}
	summary, err := deliverySummary(ctx, tx, outboundID)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE mail_outbound SET delivery_summary = $1, updated_at = $2 "+
		"WHERE id = $3 AND status = 'done'", summary, now.Int64(), outboundID.String())
	return err
}

// isAutomatic is whether the message is a vacation reply (`automatic`): its bounces and complaints do not count
// toward the pause and do not move its thread.
func isAutomatic(ctx context.Context, tx *sql.Tx, outboundID id.ID) (bool, error) {
	var automatic int64
	err := tx.QueryRowContext(ctx, "SELECT automatic FROM mail_outbound WHERE id = $1", outboundID.String()).
		Scan(&automatic)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return automatic != 0, err
}

// bouncedThreadToInbox: a recipient of the message bounced: its thread goes back to the Inbox (from the
// archive), unread for every reader (spec §5.7). Not for a vacation reply: the bounce of an automatic answer is
// no news for the mailbox.
func bouncedThreadToInbox(ctx context.Context, tx *sql.Tx, outboundID id.ID, now timestamp.Millis) error {
	rows, err := tx.QueryContext(ctx, "SELECT tm.thread_id FROM mail_outbound o "+
		"JOIN mail_thread_messages tm ON tm.message_id = o.message_id "+
		"AND tm.mailbox_id = o.mailbox_id WHERE o.id = $1 AND o.automatic = 0", outboundID.String())
	if err != nil {
		return err
	}
	threads, err := scanStrings(rows)
	if err != nil {
		return err
	}
	for _, threadID := range threads {
		if _, err := tx.ExecContext(ctx, "UPDATE mail_threads SET folder = 'inbox', updated_at = $1 "+
			"WHERE id = $2 AND folder = 'archive'", now.Int64(), threadID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE mail_thread_user_state SET last_read_at = NULL "+
			"WHERE thread_id = $1", threadID); err != nil {
			return err
		}
	}
	return nil
}

// scanStrings reads one text column of every row and closes rows.
func scanStrings(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	values := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// plainLine is text without control characters, at most 500 characters, trimmed.
func plainLine(text string) string {
	var out strings.Builder
	count := 0
	for _, c := range text {
		if count == 500 {
			break
		}
		if unicode.IsControl(c) {
			c = ' '
		}
		out.WriteRune(c)
		count++
	}
	return strings.TrimSpace(out.String())
}

// ReadSentRaw is the signed bytes of a sent message (its receipt's sealed raw), as delivery sends them.
func (s *Store) ReadSentRaw(ctx context.Context, receiptID id.ID) ([]byte, error) {
	return s.readRaw(ctx, receiptID)
}

// OutboundDelivery is the released message outboundID with what delivery needs; nil when it is not released. A
// released message whose sent copy is gone (deleted from the thread and purged) cannot be sent: its open
// recipients are cancelled.
func (s *Store) OutboundDelivery(ctx context.Context, outboundID id.ID, now timestamp.Millis) (*OutboundDelivery, error) {
	var (
		workspace, mailbox string
		receipt, from      *string
	)
	err := s.database.Pool().QueryRowContext(ctx, "SELECT o.workspace_id, o.mailbox_id, m.receipt_id, r.mail_from "+
		"FROM mail_outbound o "+
		"LEFT JOIN mail_messages m ON m.id = o.message_id "+
		"LEFT JOIN mail_receipts r ON r.id = m.receipt_id "+
		"WHERE o.id = $1 AND o.status = 'released'", outboundID.String()).Scan(&workspace, &mailbox, &receipt, &from)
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
	if receipt == nil || from == nil {
		return nil, s.cancelOpenRecipients(ctx, outboundID, "The sent message was deleted.", now)
	}
	fromDomain := ""
	if at := strings.LastIndexByte(*from, '@'); at >= 0 {
		fromDomain = (*from)[at+1:]
	}
	var domain *string
	err = s.database.Pool().QueryRowContext(ctx, "SELECT id FROM mail_domains WHERE name = $1 AND workspace_id = $2",
		fromDomain, workspaceID.String()).Scan(&domain)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	receiptID, err := parseID(*receipt)
	if err != nil {
		return nil, err
	}
	delivery := &OutboundDelivery{OutboundID: outboundID, WorkspaceID: workspaceID, MailboxID: mailboxID,
		ReceiptID: receiptID, FromAddress: *from, FromDomain: fromDomain}
	if domain != nil {
		domainID, err := parseID(*domain)
		if err != nil {
			return nil, err
		}
		delivery.DomainID = &domainID
	}
	return delivery, nil
}

func (s *Store) cancelOpenRecipients(ctx context.Context, outboundID id.ID, reason string, now timestamp.Millis) error {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound_recipients SET status = 'cancelled', last_response = $1, "+
		"next_attempt_at = NULL, updated_at = $2 WHERE outbound_id = $3 "+
		"AND (status = 'queued' OR (status = 'deferred' AND next_attempt_at IS NOT NULL))",
		reason, now.Int64(), outboundID.String()); err != nil {
		return err
	}
	if _, err := finishIfDone(ctx, tx, outboundID, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.AnnounceOutbounds(ctx, []id.ID{outboundID})
	return nil
}

// AnnounceOutbounds sends thread.updated to the readers of each message's thread (the delivery status changed);
// the change is stored either way.
func (s *Store) AnnounceOutbounds(ctx context.Context, outboundIDs []id.ID) {
	for _, outboundID := range outboundIDs {
		audience, err := s.OutboundAudience(ctx, outboundID)
		if err != nil {
			slog.Warn("mail delivery audience", "error", err, "outbound_id", outboundID.String())
			continue
		}
		if audience == nil || len(audience.Users) == 0 {
			continue
		}
		events := []live.NewEvent{{
			Recipients: live.Users(audience.Users...),
			Topic:      MailTopic,
			Event: map[string]any{
				"type":       "thread.updated",
				"mailbox_id": audience.MailboxID.String(),
				"thread_id":  audience.ThreadID.String(),
			},
		}}
		if _, err := live.Of(s.database).Publish(ctx, audience.WorkspaceID, events); err != nil {
			slog.Warn("mail events for the live socket", "error", err)
		}
	}
}

// ClaimRecipients is one attempt's claim (spec §5.4), in one writer transaction: a paused workspace holds the
// message (`paused`); recipients on the workspace's suppression list become `suppressed`; recipients never tried
// yet are checked against the send limits (without the message's own rows) and hold it (`limit`) when over:
// their released_at is set to now, so they keep their room against messages that come later (first come, first
// served), and set again when they go; a recipient that a provider's event deferred (no next_attempt_at) is left
// to the provider: never suppressed, claimed or cancelled here; then every queued recipient and every deferred
// one that is due becomes `sending` with attemptID, and is returned. The caller sends to them after this commit.
func (s *Store) ClaimRecipients(ctx context.Context, outboundID, attemptID id.ID, now timestamp.Millis) (Claim, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return Claim{}, err
	}
	defer tx.Rollback()
	var (
		workspace                    string
		membership, hold, routeIDRaw *string
	)
	err = tx.QueryRowContext(ctx, "SELECT workspace_id, membership_id, hold_reason, route_id FROM mail_outbound "+
		"WHERE id = $1 AND status = 'released'", outboundID.String()).Scan(&workspace, &membership, &hold, &routeIDRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return Claim{Kind: ClaimNotReleased}, nil
	}
	if err != nil {
		return Claim{}, err
	}
	workspaceID, err := parseID(workspace)
	if err != nil {
		return Claim{}, err
	}
	// NULL once the author left the workspace: only the workspace's limits apply.
	membershipID, err := optionalID(membership)
	if err != nil {
		return Claim{}, err
	}
	routeID, err := optionalID(routeIDRaw)
	if err != nil {
		return Claim{}, err
	}
	limited, err := routeLimited(ctx, tx, routeID)
	if err != nil {
		return Claim{}, err
	}
	if limited {
		isPaused, err := paused(ctx, tx, workspaceID)
		if err != nil {
			return Claim{}, err
		}
		if isPaused {
			if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound SET hold_reason = 'paused', updated_at = $1 "+
				"WHERE id = $2", now.Int64(), outboundID.String()); err != nil {
				return Claim{}, err
			}
			return Claim{Kind: ClaimPaused}, tx.Commit()
		}
	}
	result, err := tx.ExecContext(ctx, "UPDATE mail_outbound_recipients SET status = 'suppressed', "+
		"last_response = 'The address is on the suppression list.', next_attempt_at = NULL, "+
		"updated_at = $1 WHERE outbound_id = $2 "+
		"AND (status = 'queued' OR (status = 'deferred' AND next_attempt_at IS NOT NULL)) "+
		"AND EXISTS (SELECT 1 FROM mail_suppressions s "+
		"WHERE s.workspace_id = mail_outbound_recipients.workspace_id "+
		"AND s.address = lower(mail_outbound_recipients.address))", now.Int64(), outboundID.String())
	if err != nil {
		return Claim{}, err
	}
	suppressed, err := result.RowsAffected()
	if err != nil {
		return Claim{}, err
	}
	var fresh int64
	if err := tx.QueryRowContext(ctx, "SELECT CAST(COUNT(*) AS BIGINT) FROM mail_outbound_recipients "+
		"WHERE outbound_id = $1 AND status = 'queued' AND attempts = 0", outboundID.String()).Scan(&fresh); err != nil {
		return Claim{}, err
	}
	if fresh > 0 && limited {
		room, err := s.WindowAllows(ctx, tx, workspaceID, membershipID, fresh, now, &outboundID)
		if err != nil {
			return Claim{}, err
		}
		if room != nil {
			if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound_recipients SET released_at = $1, updated_at = $1 "+
				"WHERE outbound_id = $2 AND status = 'queued' AND attempts = 0",
				now.Int64(), outboundID.String()); err != nil {
				return Claim{}, err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound SET hold_reason = 'limit', updated_at = $1 "+
				"WHERE id = $2", now.Int64(), outboundID.String()); err != nil {
				return Claim{}, err
			}
			return Claim{Kind: ClaimLimited, Until: *room}, tx.Commit()
		}
	}
	// They count against the limits from the time they go.
	if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound_recipients SET released_at = $1 "+
		"WHERE outbound_id = $2 AND status = 'queued' AND attempts = 0", now.Int64(), outboundID.String()); err != nil {
		return Claim{}, err
	}
	if hold != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound SET hold_reason = NULL, updated_at = $1 WHERE id = $2",
			now.Int64(), outboundID.String()); err != nil {
			return Claim{}, err
		}
	}
	result, err = tx.ExecContext(ctx, "UPDATE mail_outbound_recipients SET status = 'sending', attempt_id = $1, "+
		"attempts = attempts + 1, next_attempt_at = NULL, updated_at = $2 "+
		"WHERE outbound_id = $3 AND (status = 'queued' "+
		"OR (status = 'deferred' AND next_attempt_at IS NOT NULL "+
		"AND next_attempt_at <= $2))", attemptID.String(), now.Int64(), outboundID.String())
	if err != nil {
		return Claim{}, err
	}
	claimed, err := result.RowsAffected()
	if err != nil {
		return Claim{}, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT id, address, kind, attempts FROM mail_outbound_recipients "+
		"WHERE outbound_id = $1 AND attempt_id = $2 AND status = 'sending' "+
		"ORDER BY created_at, id", outboundID.String(), attemptID.String())
	if err != nil {
		return Claim{}, err
	}
	recipientRows, err := scanRecipientRows(rows)
	if err != nil {
		return Claim{}, err
	}
	if suppressed > 0 {
		if _, err := finishIfDone(ctx, tx, outboundID, now); err != nil {
			return Claim{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Claim{}, err
	}
	return Claim{Kind: ClaimClaimed, Recipients: recipientRows, Changed: suppressed > 0 || claimed > 0}, nil
}

func scanRecipientRows(rows *sql.Rows) ([]RecipientRow, error) {
	defer rows.Close()
	list := []RecipientRow{}
	for rows.Next() {
		var (
			row   RecipientRow
			rawID string
		)
		if err := rows.Scan(&rawID, &row.Address, &row.Kind, &row.Attempts); err != nil {
			return nil, err
		}
		parsed, err := parseID(rawID)
		if err != nil {
			return nil, err
		}
		row.ID = parsed
		list = append(list, row)
	}
	return list, rows.Err()
}

// optionalID parses a nullable id column.
func optionalID(value *string) (*id.ID, error) {
	if value == nil {
		return nil, nil
	}
	parsed, err := parseID(*value)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// RecordOutcomes records the results of attempt attemptID, in one writer transaction. Only recipients still
// `sending` with that attempt change (one that a lease end handed to another attempt is left to it, and a late
// result of this attempt changes nothing). Delivered -> `delivered`; bounced -> `bounced` with its BounceKind;
// deferred -> `deferred` until the next step of RetryStepsMs, or `bounced` with GaveUp after the last one, its
// kind from the last attempt's DeferCause (route -> BounceKindRoute, unreadable -> BounceKindUnreadable, else
// BounceKindGaveUp). No kind is read from a response's text. A hard bounce of a bad address (SuppressesResponse,
// which reads only its status codes) puts the address on the workspace's suppression list. A bounce moves the
// thread back to the Inbox (from the archive), unread for its readers. The message is `done` with its summary
// once every recipient is final.
func (s *Store) RecordOutcomes(ctx context.Context, outboundID, attemptID id.ID, outcomes []RecipientAttempt,
	now timestamp.Millis) (Recorded, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return Recorded{}, err
	}
	defer tx.Rollback()
	bounced := false
	var hardBounced *id.ID
	for _, outcome := range outcomes {
		var (
			attempts           int64
			workspace, address string
		)
		err := tx.QueryRowContext(ctx, "SELECT attempts, workspace_id, address FROM mail_outbound_recipients "+
			"WHERE id = $1 AND outbound_id = $2 AND attempt_id = $3 AND status = 'sending'",
			outcome.RecipientID.String(), outboundID.String(), attemptID.String()).Scan(&attempts, &workspace, &address)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return Recorded{}, err
		}
		var (
			status     string
			response   *string
			next       *int64
			providerID *string
			kind       *BounceKind
		)
		text := func(value string) *string { return &value }
		bounce := func(value BounceKind) *BounceKind { return &value }
		switch result := outcome.Result; result.Kind {
		case AttemptDelivered:
			status, providerID = "delivered", result.ProviderMessageID
		case AttemptBounced:
			status, response, kind = "bounced", text(plainLine(result.Response)), bounce(result.BounceKind)
		case AttemptDeferred:
			step := attempts - 1
			if step >= 0 && step < int64(len(RetryStepsMs)) {
				at := now.Int64() + RetryStepsMs[step]
				status, response, next = "deferred", text(plainLine(result.Response)), &at
			} else {
				gaveUp := BounceKindGaveUp
				switch result.Cause {
				case DeferCauseRoute:
					gaveUp = BounceKindRoute
				case DeferCauseUnreadable:
					gaveUp = BounceKindUnreadable
				}
				status, response, kind = "bounced", text(plainLine(GaveUp+": "+result.Response)), &gaveUp
			}
		}
		bounced = bounced || status == "bounced"
		if kind != nil && *kind == BounceKindHard {
			workspaceID, err := parseID(workspace)
			if err != nil {
				return Recorded{}, err
			}
			hardBounced = &workspaceID
		}
		var kindText *string
		if kind != nil {
			kindText = text(kind.AsStr())
		}
		if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound_recipients SET status = $1, last_response = $2, "+
			"next_attempt_at = $3, provider_message_id = COALESCE($4, provider_message_id), "+
			"bounce_kind = $5, updated_at = $6 WHERE id = $7",
			status, response, next, providerID, kindText, now.Int64(), outcome.RecipientID.String()); err != nil {
			return Recorded{}, err
		}
		if kind != nil && response != nil && SuppressesResponse(*kind, *response) {
			workspaceID, err := parseID(workspace)
			if err != nil {
				return Recorded{}, err
			}
			recipientID := outcome.RecipientID
			if _, err := AddSuppression(ctx, tx, workspaceID, address, SuppressionReasonHardBounce, response,
				&recipientID, now); err != nil {
				return Recorded{}, err
			}
		}
	}
	if bounced {
		if err := bouncedThreadToInbox(ctx, tx, outboundID, now); err != nil {
			return Recorded{}, err
		}
	}
	if hardBounced != nil {
		automatic, err := isAutomatic(ctx, tx, outboundID)
		if err != nil {
			return Recorded{}, err
		}
		if !automatic {
			if _, err := s.CheckPause(ctx, tx, *hardBounced, now); err != nil {
				return Recorded{}, err
			}
		}
	}
	done, err := finishIfDone(ctx, tx, outboundID, now)
	if err != nil {
		return Recorded{}, err
	}
	nextAt, err := nextDue(ctx, tx, outboundID, now)
	if err != nil {
		return Recorded{}, err
	}
	if err := tx.Commit(); err != nil {
		return Recorded{}, err
	}
	return Recorded{Done: done, NextAt: nextAt, Bounced: bounced}, nil
}

// RecordAttemptRoute records the route an attempt went through on its recipients and on the message, so a
// provider's events about them match the route that sent them, also after the domain's route changed (events).
func (s *Store) RecordAttemptRoute(ctx context.Context, outboundID id.ID, recipientIDs []id.ID, routeID id.ID) error {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound SET route_id = $1 WHERE id = $2 "+
		"AND route_id IS DISTINCT FROM $1", routeID.String(), outboundID.String()); err != nil {
		return err
	}
	for _, recipientID := range recipientIDs {
		if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound_recipients SET route_id = $1 WHERE id = $2 "+
			"AND outbound_id = $3", routeID.String(), recipientID.String(), outboundID.String()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// NextDelivery is when a recipient of the released message is due again; nil when none is open.
func (s *Store) NextDelivery(ctx context.Context, outboundID id.ID, now timestamp.Millis) (*timestamp.Millis, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	next, err := nextDue(ctx, tx, outboundID, now)
	if err != nil {
		return nil, err
	}
	return next, tx.Commit()
}

// RequeueStaleSending: recipients left `sending` for longer than leaseMs (a worker stopped between the claim and
// the result) become `deferred` and due now: sent again, at least once (spec §5.4). Their threads' readers get
// thread.updated. Returns how many changed.
func (s *Store) RequeueStaleSending(ctx context.Context, leaseMs int64, now timestamp.Millis) (uint64, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT DISTINCT outbound_id FROM mail_outbound_recipients "+
		"WHERE status = 'sending' AND updated_at <= $1", now.Int64()-leaseMs)
	if err != nil {
		return 0, err
	}
	outbounds, err := scanStrings(rows)
	if err != nil {
		return 0, err
	}
	if len(outbounds) == 0 {
		return 0, nil
	}
	result, err := tx.ExecContext(ctx, "UPDATE mail_outbound_recipients SET status = 'deferred', "+
		"next_attempt_at = $1, last_response = 'The attempt was interrupted.', updated_at = $1 "+
		"WHERE status = 'sending' AND updated_at <= $2", now.Int64(), now.Int64()-leaseMs)
	if err != nil {
		return 0, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	ids := make([]id.ID, 0, len(outbounds))
	for _, raw := range outbounds {
		parsed, err := parseID(raw)
		if err != nil {
			return 0, err
		}
		ids = append(ids, parsed)
	}
	s.AnnounceOutbounds(ctx, ids)
	return uint64(changed), nil
}

// QueueSendRun queues the next mail.send run of the message at `at`, unless one is queued by then.
func (s *Store) QueueSendRun(ctx context.Context, outboundID id.ID, at timestamp.Millis) error {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var workspace string
	err = tx.QueryRowContext(ctx, "SELECT workspace_id FROM mail_outbound WHERE id = $1", outboundID.String()).
		Scan(&workspace)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var queued int64
	err = tx.QueryRowContext(ctx, "SELECT 1 FROM jobs WHERE kind = 'mail.send' AND state = 'queued' "+
		"AND payload_json = $1 AND available_at <= $2 LIMIT 1", sendPayload(outboundID), at.Int64()).Scan(&queued)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		workspaceID, err := parseID(workspace)
		if err != nil {
			return err
		}
		if err := enqueue(ctx, tx, sendJob(outboundID, workspaceID, at)); err != nil {
			return err
		}
	case err != nil:
		return err
	}
	return tx.Commit()
}

const recipientStatusColumns = "id, address, kind, status, attempts, next_attempt_at, last_response, " +
	"provider_message_id, released_at, bounce_kind"

// OutboundRecipients is the delivery status of each recipient of the message at now.
func (s *Store) OutboundRecipients(ctx context.Context, outboundID id.ID, now timestamp.Millis) ([]RecipientStatus, error) {
	rows, err := s.database.Pool().QueryContext(ctx, "SELECT "+recipientStatusColumns+
		" FROM mail_outbound_recipients WHERE outbound_id = $1 ORDER BY created_at, id", outboundID.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []RecipientStatus{}
	for rows.Next() {
		status, err := recipientStatus(rows, now, nil)
		if err != nil {
			return nil, err
		}
		list = append(list, status)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(list) == 0 {
		// purged after 90 days: the summary written then is all that is left
		return s.summarizedRecipients(ctx, outboundID)
	}
	return list, nil
}

// summarizedRecipients is the recipients of a message whose recipient rows were purged, from delivery_summary.
func (s *Store) summarizedRecipients(ctx context.Context, outboundID id.ID) ([]RecipientStatus, error) {
	var summary *string
	err := s.database.Pool().QueryRowContext(ctx, "SELECT delivery_summary FROM mail_outbound WHERE id = $1",
		outboundID.String()).Scan(&summary)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return summaryRecipients(outboundID, summary), nil
}

// OutboundAudience is the thread of the message's sent copy and its mailbox's readers; nil when it is gone.
func (s *Store) OutboundAudience(ctx context.Context, outboundID id.ID) (*ThreadAudience, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var workspace, mailbox, thread string
	err = tx.QueryRowContext(ctx, "SELECT o.workspace_id, o.mailbox_id, tm.thread_id FROM mail_outbound o "+
		"JOIN mail_thread_messages tm ON tm.message_id = o.message_id "+
		"AND tm.mailbox_id = o.mailbox_id WHERE o.id = $1", outboundID.String()).Scan(&workspace, &mailbox, &thread)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	mailboxID, err := parseID(mailbox)
	if err != nil {
		return nil, err
	}
	users, err := mailboxUsers(ctx, tx, mailboxID)
	if err != nil {
		return nil, err
	}
	workspaceID, err := parseID(workspace)
	if err != nil {
		return nil, err
	}
	threadID, err := parseID(thread)
	if err != nil {
		return nil, err
	}
	audience := &ThreadAudience{WorkspaceID: workspaceID, MailboxID: mailboxID, ThreadID: threadID, Users: users}
	return audience, tx.Commit()
}

// IsLocalDomain is whether mail to domain stays on this instance (spec D11): a domain of this instance,
// `verified` or `suspended`, whose last DNS check found its MX record right (the stored MX status is OK).
// Intake's recipient lookup then decides the rest: a suspended domain still takes mail during its grace period
// and refuses it after (a 5xx, recorded as such). A domain whose MX check is not OK goes out by the route.
func (s *Store) IsLocalDomain(ctx context.Context, domain string) (bool, error) {
	var raw string
	err := s.database.Pool().QueryRowContext(ctx, "SELECT id FROM mail_domains WHERE name = $1 "+
		"AND status IN ('verified', 'suspended')", domain).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	domainID, err := parseID(raw)
	if err != nil {
		return false, err
	}
	found, err := s.DomainForCheck(ctx, domainID)
	if err != nil {
		return false, err
	}
	return found != nil && found.Report != nil && found.Report.Mx.Status == RecordStatusOk, nil
}

// recipientStatus reads the recipientStatusColumns of a row; with outbound, the second column is the
// outbound_id, read into it.
func recipientStatus(row interface{ Scan(...any) error }, now timestamp.Millis, outbound *string) (RecipientStatus, error) {
	var (
		status     RecipientStatus
		rawID      string
		next       sql.NullInt64
		released   sql.NullInt64
		bounceKind *string
	)
	dest := []any{&rawID, &status.Address, &status.Kind, &status.Status, &status.Attempts, &next,
		&status.LastResponse, &status.ProviderMessageID, &released, &bounceKind}
	if outbound != nil {
		dest = append([]any{&rawID, outbound}, dest[1:]...)
	}
	if err := row.Scan(dest...); err != nil {
		return RecipientStatus{}, err
	}
	parsed, err := parseID(rawID)
	if err != nil {
		return RecipientStatus{}, err
	}
	status.ID = parsed
	status.Delayed = status.Status == "deferred" && released.Valid && now.Int64()-released.Int64 > DelayedAfterMs
	status.Retryable = status.Status == "bounced" || status.Status == "suppressed"
	status.NextAttemptAt = millisPtr(next)
	if bounceKind != nil {
		if kind, ok := ParseBounceKind(*bounceKind); ok {
			status.BounceKind = &kind
		}
	}
	return status, nil
}

// summaryRecipients is the recipients written into delivery_summary when the recipient rows were purged.
func summaryRecipients(outboundID id.ID, summary *string) []RecipientStatus {
	list := []RecipientStatus{}
	if summary == nil {
		return list
	}
	var entries []map[string]any
	if json.Unmarshal([]byte(*summary), &entries) != nil {
		return list
	}
	text := func(entry map[string]any, key string) *string {
		if value, ok := entry[key].(string); ok {
			return &value
		}
		return nil
	}
	or := func(value *string, fallback string) string {
		if value == nil {
			return fallback
		}
		return *value
	}
	for index, entry := range entries {
		// A summary written before it held IDs has none: a stable ID from the message's ID and the position, so
		// two reads answer the same. It is never retryable.
		recipientID := legacyRecipientID(outboundID, index)
		if raw := text(entry, "id"); raw != nil {
			if parsed, err := id.Parse(*raw); err == nil {
				recipientID = parsed
			}
		}
		status := RecipientStatus{
			ID:           recipientID,
			Address:      or(text(entry, "address"), ""),
			Kind:         or(text(entry, "kind"), "to"),
			Status:       or(text(entry, "status"), "delivered"),
			LastResponse: text(entry, "response"),
		}
		if raw := text(entry, "bounce_kind"); raw != nil {
			if kind, ok := ParseBounceKind(*raw); ok {
				status.BounceKind = &kind
			}
		}
		list = append(list, status)
	}
	return list
}

// MailOutboundRecipient is the delivery status of each recipient of one sent message (JSON).
type MailOutboundRecipient struct {
	ID      id.ID  `json:"id"`
	Address string `json:"address"`
	// `to`, `cc` or `bcc`.
	Kind string `json:"kind"`
	// `queued`, `sending`, `delivered`, `deferred`, `bounced`, `suppressed` or `cancelled`.
	Status        string            `json:"status"`
	Attempts      int64             `json:"attempts"`
	NextAttemptAt *timestamp.Millis `json:"next_attempt_at"`
	LastResponse  *string           `json:"last_response"`
	// Deferred for more than 4 hours.
	Delayed bool `json:"delayed"`
	// Why a bounced recipient bounced: `hard`, `rejected`, `gave_up`, `route` or `unreadable`.
	BounceKind *string `json:"bounce_kind"`
	// Retry is possible. False once the recipient row is purged (after 90 days).
	Retryable bool `json:"retryable"`
}

// NewMailOutboundRecipient is From<RecipientStatus> for MailOutboundRecipient.
func NewMailOutboundRecipient(status RecipientStatus) MailOutboundRecipient {
	recipient := MailOutboundRecipient{ID: status.ID, Address: status.Address, Kind: status.Kind,
		Status: status.Status, Attempts: status.Attempts, NextAttemptAt: status.NextAttemptAt,
		LastResponse: status.LastResponse, Delayed: status.Delayed, Retryable: status.Retryable}
	if status.BounceKind != nil {
		kind := status.BounceKind.AsStr()
		recipient.BounceKind = &kind
	}
	return recipient
}

// MailDelivery is how an outgoing message of a thread went, per recipient (JSON).
type MailDelivery struct {
	OutboundID id.ID                   `json:"outbound_id"`
	Recipients []MailOutboundRecipient `json:"recipients"`
}

// threadDeliveries is the delivery of every outgoing message of a thread, by message ID: two queries for the
// whole thread (the recipient rows, and the summaries of the messages whose rows were purged).
func threadDeliveries(ctx context.Context, tx *sql.Tx, threadID id.ID, now timestamp.Millis) (map[string]MailDelivery, error) {
	deliveries := map[string]*MailDelivery{}
	byOutbound := map[string]string{}
	type summarized struct {
		outbound string
		summary  *string
	}
	var summaries []summarized
	rows, err := tx.QueryContext(ctx, "SELECT DISTINCT o.id, o.message_id, o.delivery_summary FROM mail_outbound o "+
		"JOIN mail_thread_messages tm ON tm.message_id = o.message_id "+
		"WHERE tm.thread_id = $1 AND tm.outgoing = 1", threadID.String())
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			outbound, message string
			summary           *string
		)
		if err := rows.Scan(&outbound, &message, &summary); err != nil {
			rows.Close()
			return nil, err
		}
		outboundID, err := parseID(outbound)
		if err != nil {
			rows.Close()
			return nil, err
		}
		byOutbound[outbound] = message
		deliveries[message] = &MailDelivery{OutboundID: outboundID, Recipients: []MailOutboundRecipient{}}
		summaries = append(summaries, summarized{outbound: outbound, summary: summary})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(deliveries) == 0 {
		return map[string]MailDelivery{}, nil
	}
	withRows := map[string]bool{}
	rows, err = tx.QueryContext(ctx, "SELECT r.id, r.outbound_id, r.address, r.kind, r.status, r.attempts, "+
		"r.next_attempt_at, r.last_response, r.provider_message_id, r.released_at, r.bounce_kind "+
		"FROM mail_outbound_recipients r JOIN mail_outbound o ON o.id = r.outbound_id "+
		"JOIN mail_thread_messages tm ON tm.message_id = o.message_id "+
		"WHERE tm.thread_id = $1 AND tm.outgoing = 1 ORDER BY r.created_at, r.id", threadID.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var outbound string
		status, err := recipientStatus(rows, now, &outbound)
		if err != nil {
			return nil, err
		}
		message, known := byOutbound[outbound]
		if !known {
			continue
		}
		delivery := deliveries[message]
		delivery.Recipients = append(delivery.Recipients, NewMailOutboundRecipient(status))
		withRows[outbound] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, entry := range summaries {
		if withRows[entry.outbound] {
			continue
		}
		message, known := byOutbound[entry.outbound]
		if !known {
			continue
		}
		delivery := deliveries[message]
		delivery.Recipients = []MailOutboundRecipient{}
		for _, status := range summaryRecipients(delivery.OutboundID, entry.summary) {
			delivery.Recipients = append(delivery.Recipients, NewMailOutboundRecipient(status))
		}
	}
	byMessage := make(map[string]MailDelivery, len(deliveries))
	for message, delivery := range deliveries {
		byMessage[message] = *delivery
	}
	return byMessage, nil
}
