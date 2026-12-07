package mailstore

// Bounces and the suppression list (spec §5.7).
//
//   - Bounce addresses. direct and smtp send each recipient with the envelope sender bounce+{token}@{from domain};
//     the token holds the outbound recipient's ID and a MAC (BounceKey). An address is valid only when the MAC
//     checks, the recipient exists and it went less than BounceTokenTTLMs ago (BounceRecipient). A message to it is
//     a delivery status notification (RFC 3464): it is read (ProcessDsn) and dropped, never filed.
//   - Suppression. One rule, Suppresses, decides whether a bounce puts the address on the workspace's list: only a
//     BounceKindHard bounce whose status says the address is bad (5.1.x or 5.2.1, or with no enhanced status the
//     reply 550, 551 or 553). A remote policy, content or size refusal (5.7.x, 5.3.x, 5.6.x) bounces the recipient
//     but does not suppress the address. It applies to bounces at send time, to DSNs and to provider events.
//   - A suppressed address is skipped when sending (status `suppressed`). Managers list, add and remove entries; a
//     retry of a recipient removes its entry.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// BounceTokenTTLMs is how long after it went a recipient's bounce address stays valid.
const BounceTokenTTLMs int64 = 7 * 24 * 3_600_000

// SuppressionPageSize is SUPPRESSION_PAGE: the entries in one page of the suppression list.
const SuppressionPageSize int64 = 50

const bouncePrefix = "bounce+"

// IsBounceLocal is whether a local part is a bounce address (bounce+…, any case).
func IsBounceLocal(local string) bool {
	return len(local) >= len(bouncePrefix) && asciiEqualFold(local[:len(bouncePrefix)], bouncePrefix)
}

// SuppressionReason is why an address is on the suppression list.
type SuppressionReason string

const (
	SuppressionReasonHardBounce SuppressionReason = "hard_bounce"
	SuppressionReasonComplaint  SuppressionReason = "complaint"
	SuppressionReasonManual     SuppressionReason = "manual"
)

func (r SuppressionReason) AsStr() string { return string(r) }

// ParseSuppressionReason parses a SuppressionReason name.
func ParseSuppressionReason(value string) (SuppressionReason, bool) {
	switch SuppressionReason(value) {
	case SuppressionReasonHardBounce, SuppressionReasonComplaint, SuppressionReasonManual:
		return SuppressionReason(value), true
	}
	return "", false
}

// Suppression is one entry of the suppression list.
type Suppression struct {
	// Address is lower case.
	Address string
	Reason  SuppressionReason
	// Detail is the bounce's response or the complaint.
	Detail *string
	// RecipientID is the sent recipient that bounced.
	RecipientID *id.ID
	CreatedAt   timestamp.Millis
}

// SuppressionPage is a page of the suppression list, newest first.
type SuppressionPage struct {
	Items []Suppression
	// Cursor is passed for the next page; nil on the last one.
	Cursor *string
}

const suppressionColumns = "address, reason, detail, recipient_id, created_at"

func scanSuppression(row interface{ Scan(...any) error }) (Suppression, error) {
	var entry Suppression
	var reason string
	var detail, recipient sql.NullString
	var createdAt int64
	if err := row.Scan(&entry.Address, &reason, &detail, &recipient, &createdAt); err != nil {
		return Suppression{}, err
	}
	parsed, ok := ParseSuppressionReason(reason)
	if !ok {
		return Suppression{}, ErrNotFound
	}
	entry.Reason = parsed
	if detail.Valid {
		text := detail.String
		entry.Detail = &text
	}
	if recipient.Valid {
		if recipientID, err := id.Parse(recipient.String); err == nil {
			entry.RecipientID = &recipientID
		}
	}
	entry.CreatedAt = timestamp.Millis(createdAt)
	return entry, nil
}

// BounceCodes is the reply code (550) and the enhanced status (5.1.1) in a response such as
// `permanent error (550): 5.1.1 No such user` or a DSN's `smtp; 550 5.1.1 …`: the first token of each shape.
func BounceCodes(response string) (*uint16, *string) {
	var reply *uint16
	var enhanced *string
	for _, token := range strings.Fields(response) {
		token = strings.TrimFunc(token, func(c rune) bool { return !isASCIIAlnum(c) })
		if reply == nil && len(token) == 3 && (token[0] == '4' || token[0] == '5') && allDigits(token) {
			if value, err := strconv.ParseUint(token, 10, 16); err == nil {
				code := uint16(value)
				reply = &code
			}
		}
		if enhanced == nil && isEnhanced(token) {
			code := token
			enhanced = &code
		}
	}
	return reply, enhanced
}

func isASCIIAlnum(c rune) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func allDigits(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

// isEnhanced is class.subject.detail (RFC 3463): class 2, 4 or 5, then 1–3 digits twice.
func isEnhanced(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	digits := func(part string) bool { return len(part) >= 1 && len(part) <= 3 && allDigits(part) }
	return (parts[0] == "2" || parts[0] == "4" || parts[0] == "5") && digits(parts[1]) && digits(parts[2])
}

// Suppresses is the suppression rule (the only one): a BounceKindHard bounce whose enhanced status is 5.1.x (a bad
// address or domain) or 5.2.1 (a disabled mailbox) or, with no enhanced status, whose reply is 550, 551 or 553.
// Every other bounce (a policy, content or size refusal, Orbit's own refusal, a give-up) leaves the address off
// the list.
func Suppresses(kind BounceKind, enhanced *string, reply *uint16) bool {
	if kind != BounceKindHard {
		return false
	}
	if enhanced != nil {
		return strings.HasPrefix(*enhanced, "5.1.") || *enhanced == "5.2.1"
	}
	return reply != nil && (*reply == 550 || *reply == 551 || *reply == 553)
}

// SuppressesResponse is Suppresses with the codes read from a response (BounceCodes).
func SuppressesResponse(kind BounceKind, response string) bool {
	reply, enhanced := BounceCodes(response)
	return Suppresses(kind, enhanced, reply)
}

// AddSuppression puts address (stored lower case) on the workspace's suppression list in the caller's
// transaction. An address on it already keeps its first entry. Returns whether it was added.
func AddSuppression(ctx context.Context, tx *sql.Tx, workspaceID id.ID, address string, reason SuppressionReason,
	detail *string, recipientID *id.ID, now timestamp.Millis) (bool, error) {
	var detailText, recipientText *string
	if detail != nil {
		text := plainLine(*detail)
		detailText = &text
	}
	if recipientID != nil {
		text := recipientID.String()
		recipientText = &text
	}
	result, err := tx.ExecContext(ctx, "INSERT INTO mail_suppressions (workspace_id, address, reason, detail, "+
		"recipient_id, created_at) VALUES ($1, $2, $3, $4, $5, $6) "+
		"ON CONFLICT (workspace_id, address) DO NOTHING",
		workspaceID.String(), mail.ToLowercase(address), reason.AsStr(), detailText, recipientText, now.Int64())
	if err != nil {
		return false, err
	}
	added, err := result.RowsAffected()
	return added == 1, err
}

// AddManualSuppression puts address on the list by hand (owners and admins), with an optional note. Returns the
// entry. Unprocessable("suppression_invalid_address") for an address that is not valid;
// Conflict("suppression_exists") when it is on the list already.
func (s *Store) AddManualSuppression(ctx context.Context, workspaceID, actorID id.ID, address string, note *string,
	requestID string, now timestamp.Millis) (Suppression, error) {
	normalized, err := mail.NormalizeAddress(strings.TrimSpace(address))
	if err != nil {
		return Suppression{}, Unprocessable("suppression_invalid_address")
	}
	address = mail.ToLowercase(normalized.String())
	var trimmed *string
	if note != nil {
		if text := strings.TrimSpace(*note); text != "" {
			trimmed = &text
		}
	}
	tx, err := s.database.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Suppression{}, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return Suppression{}, err
	}
	added, err := AddSuppression(ctx, tx, workspaceID, address, SuppressionReasonManual, trimmed, nil, now)
	if err != nil {
		return Suppression{}, err
	}
	if !added {
		return Suppression{}, Conflict("suppression_exists")
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "mail.suppression_added",
		Outcome: audit.Success, ResourceType: "mail_suppression", RequestID: requestID,
		Metadata: map[string]any{"address": address}, Now: now}); err != nil {
		return Suppression{}, err
	}
	if err := tx.Commit(); err != nil {
		return Suppression{}, err
	}
	entry := Suppression{Address: address, Reason: SuppressionReasonManual, CreatedAt: now}
	if trimmed != nil {
		text := plainLine(*trimmed)
		entry.Detail = &text
	}
	return entry, nil
}

// RemoveSuppression removes address from the list (owners and admins). ErrNotFound when it is not on it.
func (s *Store) RemoveSuppression(ctx context.Context, workspaceID, actorID id.ID, address, requestID string,
	now timestamp.Millis) error {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return err
	}
	address = mail.ToLowercase(strings.TrimSpace(address))
	result, err := tx.ExecContext(ctx, "DELETE FROM mail_suppressions WHERE workspace_id = $1 AND address = $2",
		workspaceID.String(), address)
	if err != nil {
		return err
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if removed == 0 {
		return ErrNotFound
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "mail.suppression_removed",
		Outcome: audit.Success, ResourceType: "mail_suppression", RequestID: requestID,
		Metadata: map[string]any{"address": address}, Now: now}); err != nil {
		return err
	}
	return tx.Commit()
}

// ListSuppressions is the workspace's list (owners and admins), newest first, SuppressionPageSize at a time: the
// addresses that contain query (any case), after cursor.
func (s *Store) ListSuppressions(ctx context.Context, workspaceID, actorID id.ID, query, cursor *string) (SuppressionPage, error) {
	var after *struct {
		at      int64
		address string
	}
	if cursor != nil {
		at, address, ok := strings.Cut(*cursor, ":")
		if !ok {
			return SuppressionPage{}, Invalid("cursor")
		}
		parsed, err := strconv.ParseInt(at, 10, 64)
		if err != nil {
			return SuppressionPage{}, Invalid("cursor")
		}
		after = &struct {
			at      int64
			address string
		}{parsed, address}
	}
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return SuppressionPage{}, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return SuppressionPage{}, err
	}
	sql := db.NewSqlBuilder("SELECT " + suppressionColumns + " FROM mail_suppressions WHERE workspace_id = ")
	sql.PushBind(workspaceID.String())
	if query != nil {
		if text := strings.TrimSpace(*query); text != "" {
			escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(mail.ToLowercase(text))
			sql.Push(" AND address LIKE ")
			sql.PushBind("%" + escaped + "%")
			sql.Push(" ESCAPE '\\'")
		}
	}
	if after != nil {
		sql.Push(" AND (created_at < ")
		sql.PushBind(after.at)
		sql.Push(" OR (created_at = ")
		sql.PushBind(after.at)
		sql.Push(" AND address > ")
		sql.PushBind(after.address)
		sql.Push("))")
	}
	sql.Push(" ORDER BY created_at DESC, address LIMIT ")
	sql.PushBind(SuppressionPageSize + 1)
	rows, err := tx.QueryContext(ctx, sql.SQL(), sql.Args()...)
	if err != nil {
		return SuppressionPage{}, err
	}
	defer rows.Close()
	items := []Suppression{}
	for rows.Next() {
		entry, err := scanSuppression(rows)
		if err != nil {
			return SuppressionPage{}, err
		}
		items = append(items, entry)
	}
	if err := rows.Err(); err != nil {
		return SuppressionPage{}, err
	}
	more := int64(len(items)) > SuppressionPageSize
	if more {
		items = items[:SuppressionPageSize]
	}
	page := SuppressionPage{Items: items}
	if more && len(items) > 0 {
		last := items[len(items)-1]
		next := fmt.Sprintf("%d:%s", last.CreatedAt.Int64(), last.Address)
		page.Cursor = &next
	}
	return page, nil
}

// Suppression is the entry of address (any case), when it is on the workspace's list.
func (s *Store) Suppression(ctx context.Context, workspaceID id.ID, address string) (*Suppression, error) {
	entry, err := scanSuppression(s.database.Pool().QueryRowContext(ctx, "SELECT "+suppressionColumns+
		" FROM mail_suppressions WHERE workspace_id = $1 AND address = $2",
		workspaceID.String(), mail.ToLowercase(strings.TrimSpace(address))))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &entry, nil
}

// DraftSuppressions is the entries of the workspace's suppression list that are among the member's own draft's
// recipients (To, Cc and Bcc), and nothing else of the list. ErrNotFound for a draft that is not the member's. An
// address that is not valid is skipped: sending refuses it.
func (s *Store) DraftSuppressions(ctx context.Context, membershipID, workspaceID, draftID id.ID) ([]Suppression, error) {
	draft, err := s.GetDraft(ctx, membershipID, draftID)
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	found := []Suppression{}
	for _, list := range [][]string{draft.To, draft.Cc, draft.Bcc} {
		for _, raw := range list {
			normalized, err := mail.NormalizeAddress(strings.TrimSpace(raw))
			if err != nil {
				continue
			}
			address := normalized.String()
			if _, ok := seen[address]; ok {
				continue
			}
			seen[address] = struct{}{}
			entry, err := s.Suppression(ctx, workspaceID, address)
			if err != nil {
				return nil, err
			}
			if entry != nil {
				found = append(found, *entry)
			}
		}
	}
	return found, nil
}

// IsSuppressed is whether address is on the workspace's list.
func (s *Store) IsSuppressed(ctx context.Context, workspaceID id.ID, address string) (bool, error) {
	entry, err := s.Suppression(ctx, workspaceID, address)
	return entry != nil, err
}

// BounceRecipient is the outbound recipient of a bounce address's local part (bounce+{token}): nil when the
// token's MAC does not check, the recipient is gone, or it went (released_at) BounceTokenTTLMs or longer ago.
func (s *Store) BounceRecipient(ctx context.Context, localPart string, now timestamp.Millis) (*id.ID, error) {
	bytes, ok := mail.ParseBounceLocalPart(localPart, s.BounceKey())
	if !ok {
		return nil, nil
	}
	// only a UUIDv7.
	recipientID, err := id.Parse(id.ID(bytes).String())
	if err != nil {
		return nil, nil
	}
	var released sql.NullInt64
	err = s.database.Pool().QueryRowContext(ctx, "SELECT released_at FROM mail_outbound_recipients WHERE id = $1",
		recipientID.String()).Scan(&released)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !released.Valid || now.Int64()-released.Int64 >= BounceTokenTTLMs {
		return nil, nil
	}
	return &recipientID, nil
}

// ProcessDsn applies a delivery status notification that came to the bounce address of recipientID (spec §5.7).
// Only the report of the recipient's own address counts (any case): its Final-Recipient, else its
// Original-Recipient (an alias at the receiving side expanded it); a DSN cannot bounce another address. `failed`
// → `bounced` (`hard` with a 5.x.x status, else `gave_up`: the remote side gave up). Only a recipient that is
// `delivered` (the next hop accepted it) or `deferred` changes, and only if it was never retried (retried_at is
// NULL): the token names the recipient, not the attempt, so after Retry a DSN may be about the send before it and
// is ignored. Then the suppression rule (Suppresses), the thread to the Inbox unread, and thread.updated. `delayed`
// and `delivered` reports change nothing. A failure report for a recipient that is still `sending` is an error
// (the intake answers with a temporary failure and the reporter retries). Returns whether the recipient changed.
func (s *Store) ProcessDsn(ctx context.Context, recipientID id.ID, dsn []mail.DsnRecipient, now timestamp.Millis) (bool, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var outboundRaw, workspaceRaw, address, status string
	var retried sql.NullInt64
	err = tx.QueryRowContext(ctx, "SELECT outbound_id, workspace_id, address, status, retried_at "+
		"FROM mail_outbound_recipients WHERE id = $1", recipientID.String()).
		Scan(&outboundRaw, &workspaceRaw, &address, &status, &retried)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var report *mail.DsnRecipient
	for i := range dsn {
		if dsn[i].Action == mail.DsnFailed && asciiEqualFold(dsn[i].Address, address) {
			report = &dsn[i]
			break
		}
	}
	if report == nil {
		for i := range dsn {
			if dsn[i].Action == mail.DsnFailed && dsn[i].Original != nil && asciiEqualFold(*dsn[i].Original, address) {
				report = &dsn[i]
				break
			}
		}
	}
	if report == nil {
		return false, nil
	}
	if retried.Valid {
		return false, nil
	}
	if status == "sending" {
		// The DSN came before the attempt recorded its result (it may still wait for QUIT): refuse it for now (a
		// 4xx), so the reporting server sends it again later.
		return false, Conflict("the recipient is still being sent")
	}
	if status != "delivered" && status != "deferred" {
		return false, nil
	}
	outboundID, err := parseID(outboundRaw)
	if err != nil {
		return false, err
	}
	workspaceID, err := parseID(workspaceRaw)
	if err != nil {
		return false, err
	}
	// `smtp; 550 5.1.1 …`: the text after the diagnostic type.
	var diagnostic *string
	if report.Diagnostic != nil {
		text := *report.Diagnostic
		if _, rest, ok := strings.Cut(text, ";"); ok {
			text = rest
		}
		if text = strings.TrimSpace(text); text != "" {
			diagnostic = &text
		}
	}
	var reply *uint16
	var diagnosticStatus *string
	if diagnostic != nil {
		reply, diagnosticStatus = BounceCodes(*diagnostic)
	}
	statusCode := strings.TrimSpace(report.Status)
	enhanced := diagnosticStatus
	if isEnhanced(statusCode) {
		enhanced = &statusCode
	}
	var hard bool
	if enhanced != nil {
		hard = mail.IsHard(*enhanced)
	} else {
		hard = reply != nil && *reply >= 500
	}
	kind := BounceKindGaveUp
	if hard {
		kind = BounceKindHard
	}
	var response string
	if diagnostic != nil {
		response = plainLine(*diagnostic)
	} else {
		response = plainLine(statusCode + " The receiving server could not deliver the message")
	}
	result, err := tx.ExecContext(ctx, "UPDATE mail_outbound_recipients SET status = 'bounced', bounce_kind = $1, "+
		"last_response = $2, next_attempt_at = NULL, updated_at = $3 "+
		"WHERE id = $4 AND status IN ('delivered', 'deferred') AND retried_at IS NULL",
		kind.AsStr(), response, now.Int64(), recipientID.String())
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed == 0 {
		return false, nil
	}
	if Suppresses(kind, enhanced, reply) {
		if _, err := AddSuppression(ctx, tx, workspaceID, address, SuppressionReasonHardBounce, &response,
			&recipientID, now); err != nil {
			return false, err
		}
	}
	if hard {
		automatic, err := isAutomatic(ctx, tx, outboundID)
		if err != nil {
			return false, err
		}
		if !automatic {
			if _, err := s.CheckPause(ctx, tx, workspaceID, now); err != nil {
				return false, err
			}
		}
	}
	if err := bouncedThreadToInbox(ctx, tx, outboundID, now); err != nil {
		return false, err
	}
	if err := updateSummary(ctx, tx, outboundID, now); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.AnnounceOutbounds(ctx, []id.ID{outboundID})
	return true, nil
}

// RetryRecipient is Retry of a recipient that was not delivered (`bounced` or `suppressed`), by the message's
// author or a member of its mailbox (ErrNotFound for anyone else): its address leaves the suppression list, and it
// is queued again as never tried (limits apply again) with a mail.send run now. A message that was `done` is
// released again. retried_at is set, so a late DSN of an earlier send is ignored (ProcessDsn).
func (s *Store) RetryRecipient(ctx context.Context, workspaceID, membershipID, outboundID, recipientID id.ID,
	requestID string, now timestamp.Millis) (RecipientStatus, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return RecipientStatus{}, err
	}
	defer tx.Rollback()
	var outboundStatus, address, status string
	err = tx.QueryRowContext(ctx, "SELECT o.status AS outbound_status, r.address, r.status FROM mail_outbound o "+
		"JOIN mail_outbound_recipients r ON r.outbound_id = o.id "+
		"WHERE o.id = $1 AND r.id = $2 AND o.workspace_id = $3 "+
		"AND (o.membership_id = $4 OR EXISTS (SELECT 1 FROM mailbox_members mm "+
		"WHERE mm.mailbox_id = o.mailbox_id AND mm.membership_id = $4))",
		outboundID.String(), recipientID.String(), workspaceID.String(), membershipID.String()).
		Scan(&outboundStatus, &address, &status)
	if errors.Is(err, sql.ErrNoRows) {
		// the recipient row was purged after 90 days: only the summary is left
		var summarized sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT delivery_summary FROM mail_outbound WHERE id = $1 "+
			"AND workspace_id = $2 AND (membership_id = $3 OR EXISTS (SELECT 1 FROM mailbox_members mm "+
			"WHERE mm.mailbox_id = mail_outbound.mailbox_id AND mm.membership_id = $3))",
			outboundID.String(), workspaceID.String(), membershipID.String()).Scan(&summarized)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return RecipientStatus{}, err
		}
		if summarized.Valid {
			return RecipientStatus{}, Conflict("recipient_expired")
		}
		return RecipientStatus{}, ErrNotFound
	}
	if err != nil {
		return RecipientStatus{}, err
	}
	if (outboundStatus != "released" && outboundStatus != "done") || (status != "bounced" && status != "suppressed") {
		return RecipientStatus{}, Conflict("recipient_not_failed")
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM mail_suppressions WHERE workspace_id = $1 AND address = $2",
		workspaceID.String(), mail.ToLowercase(address))
	if err != nil {
		return RecipientStatus{}, err
	}
	unsuppressed, err := result.RowsAffected()
	if err != nil {
		return RecipientStatus{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound_recipients SET status = 'queued', attempts = 0, "+
		"attempt_id = NULL, next_attempt_at = NULL, last_response = NULL, bounce_kind = NULL, "+
		"released_at = NULL, retried_at = $1, updated_at = $1 WHERE id = $2",
		now.Int64(), recipientID.String()); err != nil {
		return RecipientStatus{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound SET status = 'released', hold_reason = NULL, "+
		"updated_at = $1 WHERE id = $2 AND status = 'done'", now.Int64(), outboundID.String()); err != nil {
		return RecipientStatus{}, err
	}
	if err := enqueue(ctx, tx, sendJob(outboundID, workspaceID, now)); err != nil {
		return RecipientStatus{}, err
	}
	var actorRaw string
	var actor *id.ID
	err = tx.QueryRowContext(ctx, "SELECT user_id FROM memberships WHERE id = $1", membershipID.String()).
		Scan(&actorRaw)
	switch {
	case err == nil:
		if parsed, err := id.Parse(actorRaw); err == nil {
			actor = &parsed
		}
	case !errors.Is(err, sql.ErrNoRows):
		return RecipientStatus{}, err
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: actor, Action: "mail.recipient_retried",
		Outcome: audit.Success, ResourceType: "mail_outbound", ResourceID: &outboundID, RequestID: requestID,
		Metadata: map[string]any{"recipient_id": recipientID.String(), "address": address,
			"suppression_removed": unsuppressed > 0}, Now: now}); err != nil {
		return RecipientStatus{}, err
	}
	if err := tx.Commit(); err != nil {
		return RecipientStatus{}, err
	}
	s.AnnounceOutbounds(ctx, []id.ID{outboundID})
	list, err := s.OutboundRecipients(ctx, outboundID, now)
	if err != nil {
		return RecipientStatus{}, err
	}
	for _, recipient := range list {
		if recipient.ID == recipientID {
			return recipient, nil
		}
	}
	return RecipientStatus{}, ErrNotFound
}
