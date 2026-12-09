package mailstore

// Vacation replies (spec §5.11).
//
// Settings. One row for each mailbox (mail_vacations): a personal mailbox is set by its owner, a shared one by
// members with mail.manage (other members of a shared mailbox may read it). starts_at and ends_at are
// milliseconds. The window is inclusive at the start and exclusive at the end. The API takes an RFC 3339 instant
// (2026-11-20T00:00:00+02:00), a local date (2026-11-20) or a date and time without an offset (2026-11-20T09:00),
// read in the time zone of the mailbox owner (a personal mailbox) or of the member who saves (a shared one); UTC
// when none is set.
//
// Reply. After ingest files a message into a thread in the inbox, MaybeVacationReply decides with
// mail.VacationAllowed (RFC 3834) and, when allowed, queues a normal outbound without a draft (draft_id NULL, no
// undo delay) whose auto_reply JSON holds what the release builds it from, marked automatic. Only an
// authenticated envelope sender gets one: no backscatter to forged senders. The check of the 7-day rule and the
// record in mail_vacation_replies are one writer transaction, so two messages of one sender get one reply.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // jiff's tzdb-bundle-always: the zones do not depend on the host.
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const (
	// ReplyIntervalMs: one reply to a sender in this time.
	ReplyIntervalMs int64 = 7 * 24 * 60 * 60 * 1000
	subjectMaxChars       = 200
	bodyMaxBytes          = 20_000
)

// Vacation is a mailbox's vacation settings as stored.
type Vacation struct {
	MailboxID id.ID
	Enabled   bool
	// Inclusive.
	StartsAt *timestamp.Millis
	// Exclusive.
	EndsAt *timestamp.Millis
	// Empty: the reply is "Re: " and the subject of the message.
	Subject  string
	BodyHTML string
	// Only reply to people the member (or, for a shared mailbox, any member) wrote to.
	ContactsOnly bool
	// The zone that dates without an offset are read in.
	Timezone string
}

// VacationChange is new settings. StartsAt and EndsAt are text (see the file comment).
type VacationChange struct {
	Enabled      bool
	StartsAt     *string
	EndsAt       *string
	Subject      string
	BodyHTML     string
	ContactsOnly bool
}

// autoReply is AutoReply (pub(super)): what a vacation outbound is built from at release (mail_outbound.auto_reply).
type autoReply struct {
	ParentMessageID string `json:"parent_message_id"`
	ThreadID        string `json:"thread_id"`
	FromAddressID   string `json:"from_address_id"`
	To              string `json:"to"`
	Subject         string `json:"subject"`
	BodyHTML        string `json:"body_html"`
}

// momentPattern is the ISO 8601 text jiff reads: a date, an optional time (seconds and fraction optional), an
// optional offset and an optional bracketed annotation.
var momentPattern = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})(?:[Tt ](\d{2})(?::(\d{2})(?::(\d{2})(?:[.,](\d{1,9}))?)?)?)?` +
	`([Zz]|[+-]\d{2}(?::?\d{2}(?::?\d{2})?)?)?(?:\[[^\]]*\])?$`)

// vacationMoment is moment: an instant with an offset, else a date and time (or a date at midnight) in zone.
func vacationMoment(text string, zone *time.Location, field string) (int64, error) {
	text = strings.TrimSpace(text)
	parts := momentPattern.FindStringSubmatch(text)
	if parts == nil {
		return 0, Invalid(field)
	}
	number := func(value string) int {
		parsed, _ := strconv.Atoi(value)
		return parsed
	}
	year, month, day := number(parts[1]), number(parts[2]), number(parts[3])
	hasTime := parts[4] != ""
	hour, minute, second := number(parts[4]), number(parts[5]), number(parts[6])
	nanos := 0
	if parts[7] != "" {
		nanos = number((parts[7] + "000000000")[:9])
	}
	if month < 1 || month > 12 || day < 1 || day > daysIn(year, month) || hour > 23 || minute > 59 || second > 59 {
		return 0, Invalid(field)
	}
	if offset := parts[8]; offset != "" {
		// An instant needs a time.
		if !hasTime {
			return 0, Invalid(field)
		}
		seconds := 0
		if offset != "Z" && offset != "z" {
			digits := strings.ReplaceAll(offset[1:], ":", "")
			seconds = number(digits[0:2]) * 3600
			if len(digits) >= 4 {
				seconds += number(digits[2:4]) * 60
			}
			if len(digits) >= 6 {
				seconds += number(digits[4:6])
			}
			if number(digits[0:2]) > 25 || (len(digits) >= 4 && number(digits[2:4]) > 59) {
				return 0, Invalid(field)
			}
			if offset[0] == '-' {
				seconds = -seconds
			}
		}
		at := time.Date(year, time.Month(month), day, hour, minute, second, nanos, time.FixedZone("", seconds))
		return at.UnixMilli(), nil
	}
	return time.Date(year, time.Month(month), day, hour, minute, second, nanos, zone).UnixMilli(), nil
}

func daysIn(year, month int) int {
	return time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// headerPairs is the header fields of a raw message, unfolded, as (name, value).
func headerPairs(raw []byte) [][2]string {
	end := bytes.Index(raw, []byte("\r\n\r\n"))
	if end < 0 {
		end = bytes.Index(raw, []byte("\n\n"))
	}
	if end < 0 {
		end = len(raw)
	}
	block := strings.ToValidUTF8(string(raw[:end]), "�")
	var fields []string
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			if len(fields) > 0 {
				fields[len(fields)-1] += " " + strings.TrimSpace(line)
			}
		} else {
			fields = append(fields, line)
		}
	}
	out := [][2]string{}
	for _, field := range fields {
		name, value, ok := strings.Cut(field, ":")
		if ok {
			out = append(out, [2]string{strings.TrimSpace(name), strings.TrimSpace(value)})
		}
	}
	return out
}

type vacationAccess struct {
	membershipID id.ID
	personal     bool
	owner        *id.ID
	mayWrite     bool
}

// vacationAccessOf is access: what the caller may do with the vacation of mailboxID (NotFound for a mailbox they
// cannot see).
func vacationAccessOf(ctx context.Context, tx *sql.Tx, workspaceID, userID, mailboxID id.ID) (*vacationAccess, error) {
	actor, err := access.Actor(ctx, tx, workspaceID, userID)
	if err != nil {
		return nil, err
	}
	if actor == nil {
		return nil, ErrNotFound
	}
	var membershipText string
	if err := tx.QueryRowContext(ctx, "SELECT id FROM memberships WHERE workspace_id = $1 AND user_id = $2",
		workspaceID, userID).Scan(&membershipText); err != nil {
		return nil, err
	}
	membershipID, err := parseID(membershipText)
	if err != nil {
		return nil, err
	}
	var kind string
	var ownerText sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT kind, owner_membership_id FROM mailboxes WHERE id = $1 AND workspace_id = $2",
		mailboxID, workspaceID).Scan(&kind, &ownerText)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	owner, err := mailboxesOptionalID(ownerText)
	if err != nil {
		return nil, err
	}
	if kind == "personal" {
		if owner == nil || *owner != membershipID {
			return nil, ErrNotFound
		}
		return &vacationAccess{membershipID: membershipID, personal: true, owner: owner, mayWrite: true}, nil
	}
	isManager := actor.Can(policy.MailManage)
	member, err := mailboxesExists(ctx, tx, "SELECT 1 FROM mailbox_members WHERE mailbox_id = $1 AND membership_id = $2",
		mailboxID, membershipID)
	if err != nil {
		return nil, err
	}
	if !isManager && !member {
		return nil, ErrNotFound
	}
	return &vacationAccess{membershipID: membershipID, personal: false, owner: owner, mayWrite: isManager}, nil
}

// loadZone loads a zone of the bundled tzdb ("" and Local are none).
func loadZone(name string) (*time.Location, bool) {
	if name == "" || name == "Local" {
		return nil, false
	}
	zone, err := time.LoadLocation(name)
	return zone, err == nil
}

func zoneName(ctx context.Context, tx *sql.Tx, a *vacationAccess) (string, error) {
	membershipID := a.membershipID
	if a.personal && a.owner != nil {
		membershipID = *a.owner
	}
	var zone sql.NullString
	err := tx.QueryRowContext(ctx, "SELECT u.timezone FROM memberships ms JOIN users u ON u.id = ms.user_id "+
		"WHERE ms.id = $1", membershipID).Scan(&zone)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if zone.Valid {
		if _, ok := loadZone(zone.String); ok {
			return zone.String, nil
		}
	}
	return "UTC", nil
}

const vacationColumns = "enabled, starts_at, ends_at, subject, body_html, contacts_only"

// Vacation is the vacation settings of a mailbox the caller may see (off, empty when never set).
func (s *Store) Vacation(ctx context.Context, workspaceID, userID, mailboxID id.ID) (*Vacation, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := vacationAccessOf(ctx, tx, workspaceID, userID, mailboxID)
	if err != nil {
		return nil, err
	}
	timezone, err := zoneName(ctx, tx, a)
	if err != nil {
		return nil, err
	}
	var enabled, contactsOnly int64
	var startsAt, endsAt sql.NullInt64
	var subject, bodyHTML string
	err = tx.QueryRowContext(ctx, "SELECT "+vacationColumns+" FROM mail_vacations WHERE mailbox_id = $1", mailboxID).
		Scan(&enabled, &startsAt, &endsAt, &subject, &bodyHTML, &contactsOnly)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if !found {
		return &Vacation{MailboxID: mailboxID, Timezone: timezone}, nil
	}
	return &Vacation{MailboxID: mailboxID, Enabled: enabled != 0, StartsAt: millisPtr(startsAt),
		EndsAt: millisPtr(endsAt), Subject: subject, BodyHTML: bodyHTML, ContactsOnly: contactsOnly != 0,
		Timezone: timezone}, nil
}

// PutVacation saves the vacation settings: the owner of a personal mailbox, or a member with mail.manage for a
// shared one (Forbidden("mail_forbidden") for another member of it).
func (s *Store) PutVacation(ctx context.Context, workspaceID, userID, mailboxID id.ID, change VacationChange,
	now timestamp.Millis) (*Vacation, error) {
	subject := strings.TrimSpace(change.Subject)
	if utf8.RuneCountInString(subject) > subjectMaxChars || strings.IndexFunc(subject, unicode.IsControl) >= 0 {
		return nil, Invalid("subject")
	}
	if len(change.BodyHTML) > bodyMaxBytes {
		return nil, Invalid("body_html")
	}
	bodyHTML := mail.CleanHTML(change.BodyHTML)
	if change.Enabled && strings.TrimSpace(mail.HTMLToText(bodyHTML)) == "" {
		return nil, Invalid("body_html")
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := vacationAccessOf(ctx, tx, workspaceID, userID, mailboxID)
	if err != nil {
		return nil, err
	}
	if !a.mayWrite {
		return nil, Forbidden("mail_forbidden")
	}
	timezone, err := zoneName(ctx, tx, a)
	if err != nil {
		return nil, err
	}
	zone, ok := loadZone(timezone)
	if !ok {
		zone = time.UTC
	}
	bound := func(text *string, field string) (*int64, error) {
		if text == nil || strings.TrimSpace(*text) == "" {
			return nil, nil
		}
		at, err := vacationMoment(*text, zone, field)
		if err != nil {
			return nil, err
		}
		return &at, nil
	}
	startsAt, err := bound(change.StartsAt, "starts_at")
	if err != nil {
		return nil, err
	}
	endsAt, err := bound(change.EndsAt, "ends_at")
	if err != nil {
		return nil, err
	}
	if startsAt != nil && endsAt != nil && *endsAt <= *startsAt {
		return nil, Invalid("ends_at")
	}
	flag := func(value bool) int64 {
		if value {
			return 1
		}
		return 0
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_vacations (mailbox_id, enabled, starts_at, ends_at, subject, "+
		"body_html, contacts_only, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8) "+
		"ON CONFLICT (mailbox_id) DO UPDATE SET enabled = excluded.enabled, "+
		"starts_at = excluded.starts_at, ends_at = excluded.ends_at, subject = excluded.subject, "+
		"body_html = excluded.body_html, contacts_only = excluded.contacts_only, "+
		"updated_at = excluded.updated_at", mailboxID, flag(change.Enabled), startsAt, endsAt, subject, bodyHTML,
		flag(change.ContactsOnly), now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	millis := func(value *int64) *timestamp.Millis {
		if value == nil {
			return nil
		}
		at := timestamp.Millis(*value)
		return &at
	}
	return &Vacation{MailboxID: mailboxID, Enabled: change.Enabled, StartsAt: millis(startsAt), EndsAt: millis(endsAt),
		Subject: subject, BodyHTML: bodyHTML, ContactsOnly: change.ContactsOnly, Timezone: timezone}, nil
}

type ownAddress struct{ id, kind, domainID, address string }

// MaybeVacationReply queues the vacation reply for messageID, filed into threadID of mailboxID, when the rules
// allow it (see the file comment); true when a reply was queued. It runs after the filing transaction, in its own:
// a failure here must not undo the ingest, so the caller logs it.
func (s *Store) MaybeVacationReply(ctx context.Context, mailboxID, threadID, messageID id.ID,
	now timestamp.Millis) (bool, error) {
	pool := s.database.Pool()
	nowMs := now.Int64()
	// The cheap checks first: a mailbox without a vacation costs one query.
	var (
		startsAt, endsAt                    sql.NullInt64
		configuredSubject, bodyHTML, wsText string
		kind                                string
		ownerText                           sql.NullString
		contactsOnlyFlag                    int64
	)
	err := pool.QueryRowContext(ctx, "SELECT v.starts_at, v.ends_at, v.subject, v.body_html, v.contacts_only, "+
		"mb.workspace_id, mb.kind, mb.owner_membership_id "+
		"FROM mail_vacations v JOIN mailboxes mb ON mb.id = v.mailbox_id "+
		"WHERE v.mailbox_id = $1 AND v.enabled = 1 AND mb.status = 'active'", mailboxID).
		Scan(&startsAt, &endsAt, &configuredSubject, &bodyHTML, &contactsOnlyFlag, &wsText, &kind, &ownerText)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	workspaceID, err := parseID(wsText)
	if err != nil {
		return false, err
	}
	personal := kind == "personal"
	owner, err := mailboxesOptionalID(ownerText)
	if err != nil {
		return false, err
	}
	contactsOnly := contactsOnlyFlag != 0

	var inInbox string
	err = pool.QueryRowContext(ctx, "SELECT id FROM mail_threads WHERE id = $1 AND mailbox_id = $2 AND folder = 'inbox'",
		threadID, mailboxID).Scan(&inInbox)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var (
		receiptText, originalSubject, toAddrs, ccAddrs, authJSON string
		mailFrom                                                 sql.NullString
		receivedAt                                               int64
	)
	err = pool.QueryRowContext(ctx, "SELECT m.receipt_id, m.subject, m.to_addrs, m.cc_addrs, r.mail_from, r.auth, "+
		"r.received_at FROM mail_messages m JOIN mail_receipts r ON r.id = m.receipt_id WHERE m.id = $1", messageID).
		Scan(&receiptText, &originalSubject, &toAddrs, &ccAddrs, &mailFrom, &authJSON, &receivedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// The window is the day the mail arrived, not the day the ingest ran.
	if (startsAt.Valid && receivedAt < startsAt.Int64) || (endsAt.Valid && receivedAt >= endsAt.Int64) {
		return false, nil
	}
	if !mailFrom.Valid {
		return false, nil
	}
	sender, err := mail.NormalizeAddress(strings.TrimSpace(mailFrom.String))
	if err != nil {
		return false, nil
	}
	// Only an authenticated envelope sender gets a reply, or a message of this instance ({"local":true}). An auth
	// that does not parse means no reply.
	var authValue map[string]any
	local := json.Unmarshal([]byte(authJSON), &authValue) == nil && authValue["local"] == true
	dmarcFailed, senderAuthenticated := false, true
	if !local {
		var auth mail.AuthOutcome
		if err := json.Unmarshal([]byte(authJSON), &auth); err != nil {
			return false, nil
		}
		dmarcFailed = auth.Dmarc.Result == mail.DmarcFail
		senderAuthenticated = mail.EnvelopeAuthenticated(auth, sender.Domain)
	}
	senderText := sender.String()
	rows, err := pool.QueryContext(ctx, "SELECT a.id, a.kind, d.id AS domain_id, a.local_part || '@' || d.name AS address "+
		"FROM mail_addresses a JOIN mail_domains d ON d.id = a.domain_id "+
		"WHERE a.mailbox_id = $1 ORDER BY a.kind, a.local_part", mailboxID)
	if err != nil {
		return false, err
	}
	var own []ownAddress
	for rows.Next() {
		var address ownAddress
		if err := rows.Scan(&address.id, &address.kind, &address.domainID, &address.address); err != nil {
			rows.Close()
			return false, err
		}
		address.address = strings.ToLower(address.address)
		own = append(own, address)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	// The addresses of To and Cc that are the mailbox's, a +tag kept, in header order.
	mailboxAddresses := []string{}
	for _, address := range own {
		mailboxAddresses = append(mailboxAddresses, address.address)
	}
	receivedAs := -1
	for _, list := range []string{toAddrs, ccAddrs} {
		for _, person := range people(list) {
			address, err := mail.NormalizeAddress(strings.TrimSpace(person.Address))
			if err != nil {
				continue
			}
			base := mail.BaseLocal(address.Local) + "@" + address.Domain
			for index := range own {
				if own[index].address == base {
					mailboxAddresses = append(mailboxAddresses, address.String())
					if receivedAs < 0 {
						receivedAs = index
					}
					break
				}
			}
		}
	}
	chosen := receivedAs
	if chosen < 0 {
		for index := range own {
			if own[index].kind == "primary" {
				chosen = index
				break
			}
		}
	}
	if chosen < 0 {
		return false, ErrNotFound
	}
	fromAddressID := own[chosen].id
	fromDomainID, err := parseID(own[chosen].domainID)
	if err != nil {
		return false, err
	}

	var one int64
	err = pool.QueryRowContext(ctx, "SELECT 1 FROM mail_addresses a JOIN mail_domains d ON d.id = a.domain_id "+
		"WHERE d.workspace_id = $1 AND d.name = $2 AND a.local_part = $3",
		workspaceID, sender.Domain, mail.BaseLocal(sender.Local)).Scan(&one)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	senderIsWorkspaceMailbox := err == nil

	var membershipID id.ID
	switch {
	case personal && owner != nil:
		membershipID = *owner
	case personal:
		return false, nil
	default:
		var first string
		err := pool.QueryRowContext(ctx, "SELECT membership_id FROM mailbox_members WHERE mailbox_id = $1 "+
			"ORDER BY membership_id LIMIT 1", mailboxID).Scan(&first)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if membershipID, err = parseID(first); err != nil {
			return false, err
		}
	}
	if contactsOnly {
		err := pool.QueryRowContext(ctx, "SELECT 1 FROM mail_contacts c JOIN mailbox_members mm "+
			"ON mm.membership_id = c.membership_id WHERE mm.mailbox_id = $1 AND c.address = $2 AND c.hidden = 0 "+
			"AND c.send_count > 0 LIMIT 1", mailboxID, senderText).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	// The headers need the raw message: the last, the dearest read.
	receiptID, err := parseID(receiptText)
	if err != nil {
		return false, err
	}
	raw, err := s.readRaw(ctx, receiptID)
	if err != nil {
		return false, err
	}
	headers := headerPairs(raw)
	raw = nil
	// Not ready to send, or the workspace is paused: no reply (nothing to hold it for).
	readiness, err := s.SendReadiness(ctx, fromDomainID, &mailboxID)
	if err != nil {
		return false, err
	}
	if !readiness.IsReady() {
		return false, nil
	}
	var routeText sql.NullString
	err = pool.QueryRowContext(ctx, "SELECT r.id FROM mail_domains d JOIN mail_send_routes r ON r.id = "+
		"COALESCE(d.send_route_id, (SELECT s.mail_send_route_id FROM instance_settings s WHERE s.id = 1)) "+
		"WHERE d.id = $1", fromDomainID).Scan(&routeText)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	subject := configuredSubject
	if strings.TrimSpace(configuredSubject) == "" {
		trimmed := strings.TrimSpace(originalSubject)
		if len(trimmed) >= 3 && strings.EqualFold(trimmed[:3], "re:") {
			subject = trimmed
		} else {
			subject = strings.TrimRightFunc("Re: "+trimmed, unicode.IsSpace)
		}
	}
	auto, err := jsonx.Marshal(autoReply{ParentMessageID: messageID.String(), ThreadID: threadID.String(),
		FromAddressID: fromAddressID, To: senderText, Subject: subject, BodyHTML: bodyHTML})
	if err != nil {
		return false, Invalid("auto_reply")
	}

	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	route, err := mailboxesOptionalID(routeText)
	if err != nil {
		return false, err
	}
	limited, err := routeLimited(ctx, tx, route)
	if err != nil {
		return false, err
	}
	if limited {
		isPaused, err := paused(ctx, tx, workspaceID)
		if err != nil {
			return false, err
		}
		if isPaused {
			return false, nil
		}
	}
	var last sql.NullInt64
	err = tx.QueryRowContext(ctx, "SELECT replied_at FROM mail_vacation_replies WHERE mailbox_id = $1 AND sender = $2",
		mailboxID, senderText).Scan(&last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	from := mailFrom.String
	input := mail.VacationInput{MailFrom: &from, Headers: headers, MailboxAddresses: mailboxAddresses,
		SenderIsWorkspaceMailbox: senderIsWorkspaceMailbox, InInbox: true, DmarcFailed: dmarcFailed,
		SenderAuthenticated: senderAuthenticated, RepliedWithin7Days: last.Valid && last.Int64 > nowMs-ReplyIntervalMs}
	if !mail.VacationAllowed(input) {
		return false, nil
	}
	// Over a window of the limits: no reply, rather than one held for room.
	if limited {
		room, err := s.WindowAllows(ctx, tx, workspaceID, &membershipID, 1, now, nil)
		if err != nil {
			return false, err
		}
		if room != nil {
			return false, nil
		}
	}
	// The same statement checks the 7 days again: only a new or an old row is replaced.
	result, err := tx.ExecContext(ctx, "INSERT INTO mail_vacation_replies (mailbox_id, sender, replied_at) "+
		"VALUES ($1, $2, $3) ON CONFLICT (mailbox_id, sender) DO UPDATE SET replied_at = excluded.replied_at "+
		"WHERE mail_vacation_replies.replied_at <= $4", mailboxID, senderText, nowMs, nowMs-ReplyIntervalMs)
	if err != nil {
		return false, err
	}
	if claimed, err := result.RowsAffected(); err != nil || claimed != 1 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM mail_vacation_replies WHERE mailbox_id = $1 AND replied_at <= $2",
		mailboxID, nowMs-ReplyIntervalMs); err != nil {
		return false, err
	}
	outboundID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_outbound (id, workspace_id, membership_id, mailbox_id, "+
		"draft_id, route_id, status, release_at, scheduled, hold_reason, auto_reply, automatic, created_at, "+
		"updated_at) VALUES ($1, $2, $3, $4, NULL, $5, 'held', $6, 0, NULL, $7, 1, $6, $6)",
		outboundID, workspaceID, membershipID, mailboxID, route, nowMs, string(auto)); err != nil {
		return false, err
	}
	if err := enqueue(ctx, tx, sendJob(outboundID, workspaceID, now)); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
