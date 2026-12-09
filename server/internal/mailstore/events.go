package mailstore

// Provider events (spec §5.7), what a send route's provider reports after it took a message.
//
//   - Matching. An event names a recipient by the provider's message ID, else by the correlation value Orbit put on
//     the message (the outbound recipient's ID, {outbound}:{recipient}, or the outbound's ID with the address), else
//     by the sent message's Message-ID header with the address. The recipient must have gone through the route in
//     the event's URL (the route of its last attempt, mail_outbound_recipients.route_id, else the message's
//     mail_outbound.route_id), so a route's secret only reaches the messages of that route. Anything else is
//     ignored.
//   - Retry. A recipient retried after the event happened (or with no time on the event) ignores it.
//   - Effects. A bounce of a `delivered` or `deferred` recipient makes it `bounced`: `hard` when the provider calls
//     it permanent, then the address is suppressed by the one rule (Suppresses) on the diagnostic's codes, or always
//     when the diagnostic has no code; `gave_up` otherwise (never suppressed). The thread goes back to the Inbox,
//     unread. A bounce of a recipient still `sending` asks the provider to send the event again (EventBusy). A
//     complaint suppresses the address (reason `complaint`) and leaves the recipient as it is. A temporary failure
//     makes a `delivered` recipient `deferred` with no next attempt: the provider retries, Orbit does not. A
//     delivery makes a recipient that is not final (`queued`, `sending`, `deferred`) `delivered`, whatever its time.
//     A deferral counts only when it is newer than the row's last change (updated_at); one without a time is
//     ignored. A provider-deferred row with no last word ProviderDeferGiveUpMs after it went bounces as given up
//     (GiveUpProviderDeferred, in mail.send_sweep). Final statuses (`bounced`, `suppressed`, `cancelled`) never
//     change.
//
// RejectReason is here too: the routes and the intake use it.

import (
	"context"
	"database/sql"
	"strings"

	"github.com/coollabsio/orbit/server/internal/mail/events"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// RejectReason is why mail a provider accepted could not be delivered (snake_case).
type RejectReason string

const (
	// No mailbox has the address.
	RejectReasonUnknownAddress RejectReason = "unknown_address"
	// The domain receives through another route.
	RejectReasonWrongRoute RejectReason = "wrong_route"
	// The domain is suspended, disabled or not verified.
	RejectReasonDomainUnavailable RejectReason = "domain_unavailable"
	RejectReasonMailboxSuspended  RejectReason = "mailbox_suspended"
)

func (r RejectReason) AsStr() string { return string(r) }

const (
	hardDefault     = "The provider reported a permanent failure."
	softDefault     = "The provider gave up delivering the message."
	deferredDefault = "The provider is still trying to deliver the message."
	complaintDetail = "The recipient marked the message as spam."
)

// EventOutcome is what became of one event.
type EventOutcome int

const (
	// EventApplied: a recipient changed, or its address was suppressed.
	EventApplied EventOutcome = iota
	// EventIgnored: no recipient of the route matches, the event is older than a retry, or it changes nothing.
	EventIgnored
	// EventBusy: a bounce of a recipient still being sent; the provider should send it again later.
	EventBusy
)

const eventRecipientColumns = "r.id, r.outbound_id, r.workspace_id, r.address, r.status, r.retried_at, r.updated_at"

// ProviderDeferGiveUpMs is how long a recipient that a provider deferred may wait for the provider's last word,
// from when it went (released_at): then it bounces as given up, like Orbit's own retries.
const ProviderDeferGiveUpMs int64 = 5 * 24 * 3_600_000

type eventRecipient struct {
	id          id.ID
	outboundID  id.ID
	workspaceID id.ID
	address     string
	status      string
	retriedAt   sql.NullInt64
	updatedAt   int64
}

// eventsPick is the first row whose address is the event's (any ASCII case).
func eventsPick(rows *sql.Rows, address string) (*eventRecipient, error) {
	defer rows.Close()
	for rows.Next() {
		var found eventRecipient
		var idRaw, outboundRaw, workspaceRaw string
		if err := rows.Scan(&idRaw, &outboundRaw, &workspaceRaw, &found.address, &found.status, &found.retriedAt,
			&found.updatedAt); err != nil {
			return nil, err
		}
		var err error
		if found.id, err = parseID(idRaw); err != nil {
			return nil, err
		}
		if found.outboundID, err = parseID(outboundRaw); err != nil {
			return nil, err
		}
		if found.workspaceID, err = parseID(workspaceRaw); err != nil {
			return nil, err
		}
		if asciiEqualFold(found.address, address) {
			return &found, nil
		}
	}
	return nil, rows.Err()
}

// matchRecipient is the recipient of the route that the event is about (see the file comment).
func matchRecipient(ctx context.Context, tx *sql.Tx, routeID id.ID, event *events.ParsedEvent) (*eventRecipient, error) {
	route := routeID.String()
	address := strings.TrimSpace(event.Recipient)
	if event.ProviderMessageID != nil {
		messageID := *event.ProviderMessageID
		// stored as the provider answered: Mailgun's has <>, its events do not
		rows, err := tx.QueryContext(ctx, "SELECT "+eventRecipientColumns+" FROM mail_outbound_recipients r "+
			"JOIN mail_outbound o ON o.id = r.outbound_id "+
			"WHERE r.provider_message_id IN ($1, $2) AND COALESCE(r.route_id, o.route_id) = $3",
			messageID, "<"+messageID+">", route)
		if err != nil {
			return nil, err
		}
		found, err := eventsPick(rows, address)
		if err != nil || found != nil {
			return found, err
		}
	}
	if event.Correlation != nil {
		correlation := *event.Correlation
		var rows *sql.Rows
		var err error
		if outbound, recipient, ok := strings.Cut(correlation, ":"); ok {
			outboundID, err1 := id.Parse(strings.TrimSpace(outbound))
			recipientID, err2 := id.Parse(strings.TrimSpace(recipient))
			if err1 != nil || err2 != nil {
				return nil, nil
			}
			rows, err = tx.QueryContext(ctx, "SELECT "+eventRecipientColumns+" FROM mail_outbound_recipients r "+
				"JOIN mail_outbound o ON o.id = r.outbound_id "+
				"WHERE r.id = $1 AND r.outbound_id = $2 AND COALESCE(r.route_id, o.route_id) = $3",
				recipientID.String(), outboundID.String(), route)
		} else {
			correlationID, parseErr := id.Parse(strings.TrimSpace(correlation))
			if parseErr != nil {
				return nil, nil
			}
			// a recipient's ID (one envelope each), or the message's (one call for all)
			rows, err = tx.QueryContext(ctx, "SELECT "+eventRecipientColumns+" FROM mail_outbound_recipients r "+
				"JOIN mail_outbound o ON o.id = r.outbound_id "+
				"WHERE (r.id = $1 OR r.outbound_id = $1) AND COALESCE(r.route_id, o.route_id) = $2",
				correlationID.String(), route)
		}
		if err != nil {
			return nil, err
		}
		found, err := eventsPick(rows, address)
		if err != nil || found != nil {
			return found, err
		}
	}
	if event.MessageID != nil {
		rows, err := tx.QueryContext(ctx, "SELECT "+eventRecipientColumns+" FROM mail_messages m "+
			"JOIN mail_outbound o ON o.message_id = m.id "+
			"JOIN mail_outbound_recipients r ON r.outbound_id = o.id "+
			"WHERE m.message_id_header = $1 AND COALESCE(r.route_id, o.route_id) = $2", *event.MessageID, route)
		if err != nil {
			return nil, err
		}
		found, err := eventsPick(rows, address)
		if err != nil || found != nil {
			return found, err
		}
	}
	return nil, nil
}

// execChanged runs an update and reports whether it changed a row.
func execChanged(ctx context.Context, tx *sql.Tx, query string, args ...any) (bool, error) {
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// ApplyProviderEvent applies one verified event of route routeID (see the file comment), in one writer
// transaction; the thread's readers get thread.updated when a recipient changed.
func (s *Store) ApplyProviderEvent(ctx context.Context, routeID id.ID, event *events.ParsedEvent,
	now timestamp.Millis) (EventOutcome, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	recipient, err := matchRecipient(ctx, tx, routeID, event)
	if err != nil {
		return 0, err
	}
	if recipient == nil {
		return EventIgnored, nil
	}
	// after a retry, the same IDs name the new send too: only a later event is about it
	if recipient.retriedAt.Valid && (event.AtMs == nil || *event.AtMs < recipient.retriedAt.Int64) {
		return EventIgnored, nil
	}
	// retried_at is checked again in each update, against a retry in between
	at := now.Int64()
	if event.AtMs != nil {
		at = *event.AtMs
	}
	changedStatus := false
	var outcome EventOutcome
	switch event.Event.Kind {
	case events.Bounced:
		if recipient.status == "sending" {
			return EventBusy, nil
		}
		hard := event.Event.Hard
		kind, fallback := BounceKindGaveUp, softDefault
		if hard {
			kind, fallback = BounceKindHard, hardDefault
		}
		diagnostic := event.Event.Diagnostic
		response := fallback
		if diagnostic != nil {
			response = *diagnostic
		}
		response = plainLine(response)
		changed, err := execChanged(ctx, tx, "UPDATE mail_outbound_recipients SET status = 'bounced', "+
			"bounce_kind = $1, last_response = $2, next_attempt_at = NULL, updated_at = $3 "+
			"WHERE id = $4 AND status IN ('delivered', 'deferred') "+
			"AND (retried_at IS NULL OR retried_at <= $5)",
			kind.AsStr(), response, now.Int64(), recipient.id.String(), at)
		if err != nil {
			return 0, err
		}
		if !changed {
			outcome = EventIgnored
			break
		}
		var reply *uint16
		var enhanced *string
		if diagnostic != nil {
			reply, enhanced = BounceCodes(*diagnostic)
		}
		// a provider's permanent failure without a code is its own verdict
		codeless := reply == nil && enhanced == nil
		if hard && (codeless || Suppresses(kind, enhanced, reply)) {
			recipientID := recipient.id
			if _, err := AddSuppression(ctx, tx, recipient.workspaceID, recipient.address,
				SuppressionReasonHardBounce, &response, &recipientID, now); err != nil {
				return 0, err
			}
		}
		if hard {
			automatic, err := isAutomatic(ctx, tx, recipient.outboundID)
			if err != nil {
				return 0, err
			}
			if !automatic {
				if _, err := s.CheckPause(ctx, tx, recipient.workspaceID, now); err != nil {
					return 0, err
				}
			}
		}
		if err := bouncedThreadToInbox(ctx, tx, recipient.outboundID, now); err != nil {
			return 0, err
		}
		changedStatus = true
		outcome = EventApplied
	case events.Complained:
		detail := complaintDetail
		recipientID := recipient.id
		if _, err := AddSuppression(ctx, tx, recipient.workspaceID, recipient.address, SuppressionReasonComplaint,
			&detail, &recipientID, now); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound_recipients SET complained_at = $1 "+
			"WHERE id = $2 AND complained_at IS NULL", now.Int64(), recipient.id.String()); err != nil {
			return 0, err
		}
		automatic, err := isAutomatic(ctx, tx, recipient.outboundID)
		if err != nil {
			return 0, err
		}
		if !automatic {
			if _, err := s.CheckPause(ctx, tx, recipient.workspaceID, now); err != nil {
				return 0, err
			}
		}
		outcome = EventApplied
	case events.Deferred:
		// a deferral only counts when it is newer than the row's last change, so a late or redelivered one cannot
		// undo a later change
		if event.AtMs == nil || *event.AtMs <= recipient.updatedAt {
			outcome = EventIgnored
			break
		}
		response := deferredDefault
		if event.Event.Diagnostic != nil {
			response = *event.Event.Diagnostic
		}
		changedStatus, err = execChanged(ctx, tx, "UPDATE mail_outbound_recipients SET status = 'deferred', "+
			"next_attempt_at = NULL, last_response = $1, updated_at = $2 "+
			"WHERE id = $3 AND status = 'delivered' AND updated_at < $4 "+
			"AND (retried_at IS NULL OR retried_at <= $4)",
			plainLine(response), now.Int64(), recipient.id.String(), at)
		if err != nil {
			return 0, err
		}
		outcome = EventIgnored
		if changedStatus {
			outcome = EventApplied
		}
	case events.Delivered:
		// delivery wins over any deferral, whatever its time: a row Orbit deferred or is sending is not sent
		// again; the late result of an attempt in flight changes nothing (RecordOutcomes needs `sending`)
		changedStatus, err = execChanged(ctx, tx, "UPDATE mail_outbound_recipients SET status = 'delivered', "+
			"next_attempt_at = NULL, attempt_id = NULL, last_response = NULL, updated_at = $1 "+
			"WHERE id = $2 AND status IN ('queued', 'sending', 'deferred') "+
			"AND (retried_at IS NULL OR retried_at <= $3)", now.Int64(), recipient.id.String(), at)
		if err != nil {
			return 0, err
		}
		outcome = EventIgnored
		if changedStatus {
			outcome = EventApplied
		}
	}
	if changedStatus {
		if err := updateSummary(ctx, tx, recipient.outboundID, now); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if changedStatus {
		s.AnnounceOutbounds(ctx, []id.ID{recipient.outboundID})
	}
	return outcome, nil
}

// GiveUpProviderDeferred: recipients a provider deferred (`deferred`, no next attempt) that went more than
// ProviderDeferGiveUpMs ago and heard nothing final since become `bounced` with GaveUp (kind `gave_up`, never
// suppressed), the thread back to the Inbox. Returns how many changed.
func (s *Store) GiveUpProviderDeferred(ctx context.Context, now timestamp.Millis) (uint64, error) {
	cutoff := now.Int64() - ProviderDeferGiveUpMs
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT id, outbound_id, last_response FROM mail_outbound_recipients "+
		"WHERE status = 'deferred' AND next_attempt_at IS NULL "+
		"AND released_at IS NOT NULL AND released_at <= $1 "+
		"ORDER BY released_at, id LIMIT 500", cutoff)
	if err != nil {
		return 0, err
	}
	type deferredRow struct {
		id, outboundID string
		last           sql.NullString
	}
	var found []deferredRow
	for rows.Next() {
		var row deferredRow
		if err := rows.Scan(&row.id, &row.outboundID, &row.last); err != nil {
			rows.Close()
			return 0, err
		}
		found = append(found, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	outbounds := []id.ID{}
	for _, row := range found {
		outboundID, err := parseID(row.outboundID)
		if err != nil {
			return 0, err
		}
		response := GaveUp
		if row.last.Valid {
			response = GaveUp + ": " + row.last.String
		}
		if _, err := tx.ExecContext(ctx, "UPDATE mail_outbound_recipients SET status = 'bounced', bounce_kind = $1, "+
			"last_response = $2, updated_at = $3 WHERE id = $4 AND status = 'deferred' AND next_attempt_at IS NULL",
			BounceKindGaveUp.AsStr(), plainLine(response), now.Int64(), row.id); err != nil {
			return 0, err
		}
		known := false
		for _, seen := range outbounds {
			if seen == outboundID {
				known = true
				break
			}
		}
		if !known {
			outbounds = append(outbounds, outboundID)
		}
	}
	for _, outboundID := range outbounds {
		if err := bouncedThreadToInbox(ctx, tx, outboundID, now); err != nil {
			return 0, err
		}
		if err := updateSummary(ctx, tx, outboundID, now); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.AnnounceOutbounds(ctx, outbounds)
	return uint64(len(found)), nil
}
