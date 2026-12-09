package mailstore

// Sending identities of a member (spec §7, D13): the addresses the member can send as, their signatures,
// personal snippets and the member's mail settings. Everything is scoped by the caller's membership: an id of
// another member's row is ErrNotFound.

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// UndoSendSeconds are the undo-send delays in seconds; the default is 10.
var UndoSendSeconds = [5]int64{0, 5, 10, 20, 30}

const (
	signaturesDefaultUndoSeconds = 10
	signatureMaxBytes            = 20_000
	snippetMaxBytes              = 100_000
	snippetNameMaxChars          = 80
)

// FromAddress is an address a member can send as.
type FromAddress struct {
	AddressID id.ID
	MailboxID id.ID
	Address   string
	// DisplayName is the sender name on the mail: the address's own, else the mailbox name.
	DisplayName   string
	SignatureHTML *string
	Ready         SendReadiness
	// MaxMessageBytes is the largest message the route of the address's domain takes; nil without a route.
	MaxMessageBytes *int64
}

type Snippet struct {
	ID        id.ID
	Name      string
	BodyHTML  string
	CreatedAt timestamp.Millis
	UpdatedAt timestamp.Millis
}

const snippetColumns = "id, name, body_html, created_at, updated_at"

func signaturesSnippet(row draftsRow) (Snippet, error) {
	var snippet Snippet
	err := row.Scan(&snippet.ID, &snippet.Name, &snippet.BodyHTML, &snippet.CreatedAt, &snippet.UpdatedAt)
	return snippet, err
}

func cleanSnippetName(name string) (string, error) {
	name = strings.TrimSpace(name)
	count := utf8.RuneCountInString(name)
	if count == 0 || count > snippetNameMaxChars || draftsHasControl(name) {
		return "", Invalid("name")
	}
	return name, nil
}

func signaturesCleanBody(body string, max int, field string) (string, error) {
	if len(body) > max {
		return "", Invalid(field)
	}
	return mail.CleanHTML(body), nil
}

// checkSendable is ErrNotFound unless the membership can send as the address (a member of its mailbox; for a
// personal mailbox, its owner).
func checkSendable(ctx context.Context, tx *sql.Tx, workspaceID, membershipID, addressID id.ID) error {
	found, err := draftsOptionalID(ctx, tx, "SELECT a.id FROM mail_addresses a "+
		"JOIN mailboxes mb ON mb.id = a.mailbox_id "+
		"JOIN mailbox_members mm ON mm.mailbox_id = mb.id "+
		"WHERE a.id = $1 AND mb.workspace_id = $2 AND mm.membership_id = $3 "+
		"AND (mb.kind = 'shared' OR mb.owner_membership_id = $3)",
		addressID, workspaceID, membershipID)
	if err != nil {
		return err
	}
	if found == nil {
		return ErrNotFound
	}
	return nil
}

// MailMembership is the membership of a user in the workspace (ErrNotFound for an outsider or a guest).
func (s *Store) MailMembership(ctx context.Context, workspaceID, userID id.ID) (id.ID, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return id.ID{}, err
	}
	defer tx.Rollback()
	found, err := reader(ctx, tx, workspaceID, userID)
	if err != nil {
		return id.ID{}, err
	}
	return found.membershipID, tx.Commit()
}

// ThreadMailbox is the mailbox of a thread the membership reads (ErrNotFound for any other).
func (s *Store) ThreadMailbox(ctx context.Context, workspaceID, membershipID, threadID id.ID) (id.ID, error) {
	found, err := draftsOptionalID(ctx, s.database.Pool(), "SELECT t.mailbox_id FROM mail_threads t "+
		"JOIN mailbox_members mm ON mm.mailbox_id = t.mailbox_id "+
		"WHERE t.id = $1 AND t.workspace_id = $2 AND mm.membership_id = $3",
		threadID, workspaceID, membershipID)
	if err != nil {
		return id.ID{}, err
	}
	if found == nil {
		return id.ID{}, ErrNotFound
	}
	return *found, nil
}

// FromAddresses is the addresses the member can send as, by mailbox name, the primary address first. With
// threadMailbox (a reply or a forward, D13) only the addresses of that mailbox.
func (s *Store) FromAddresses(ctx context.Context, membershipID, workspaceID id.ID, threadMailbox *id.ID) (
	[]FromAddress, error) {
	query := db.NewSqlBuilder("SELECT a.id, a.mailbox_id, a.local_part, a.domain_id, d.name AS domain, " +
		"COALESCE(a.sender_name, mb.name) AS sender_name " +
		"FROM mailbox_members mm " +
		"JOIN mailboxes mb ON mb.id = mm.mailbox_id " +
		"JOIN mail_addresses a ON a.mailbox_id = mb.id " +
		"JOIN mail_domains d ON d.id = a.domain_id " +
		"WHERE mm.membership_id = ")
	query.PushBind(membershipID.String())
	query.Push(" AND mb.workspace_id = ")
	query.PushBind(workspaceID.String())
	query.Push(" AND (mb.kind = 'shared' OR mb.owner_membership_id = ")
	query.PushBind(membershipID.String())
	query.Push(")")
	if threadMailbox != nil {
		query.Push(" AND mb.id = ")
		query.PushBind(threadMailbox.String())
	}
	query.Push(" ORDER BY lower(mb.name), mb.id, CASE a.kind WHEN 'primary' THEN 0 ELSE 1 END, a.local_part")
	type addressRow struct {
		addressID, mailboxID, domainID id.ID
		local, domain, senderName      string
	}
	var found []addressRow
	rows, err := s.database.Pool().QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var row addressRow
		if err := rows.Scan(&row.addressID, &row.mailboxID, &row.local, &row.domainID, &row.domain,
			&row.senderName); err != nil {
			rows.Close()
			return nil, err
		}
		found = append(found, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	signatures := map[id.ID]string{}
	rows, err = s.database.Pool().QueryContext(ctx, "SELECT address_id, body_html FROM mail_signatures "+
		"WHERE membership_id = $1 AND workspace_id = $2", membershipID, workspaceID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var addressID id.ID
		var body string
		if err := rows.Scan(&addressID, &body); err != nil {
			rows.Close()
			return nil, err
		}
		signatures[addressID] = body
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	type readinessKey struct{ domain, mailbox id.ID }
	readiness := map[readinessKey]SendReadiness{}
	limits := map[id.ID]*int64{}
	addresses := make([]FromAddress, 0, len(found))
	for _, row := range found {
		key := readinessKey{row.domainID, row.mailboxID}
		ready, ok := readiness[key]
		if !ok {
			mailboxID := row.mailboxID
			if ready, err = s.SendReadiness(ctx, row.domainID, &mailboxID); err != nil {
				return nil, err
			}
			readiness[key] = ready
		}
		maxMessageBytes, ok := limits[row.domainID]
		if !ok {
			if maxMessageBytes, err = s.DomainMaxMessageBytes(ctx, row.domainID); err != nil {
				return nil, err
			}
			limits[row.domainID] = maxMessageBytes
		}
		var signature *string
		if html, ok := signatures[row.addressID]; ok && html != "" {
			signature = &html
		}
		addresses = append(addresses, FromAddress{AddressID: row.addressID, MailboxID: row.mailboxID,
			Address: row.local + "@" + row.domain, DisplayName: row.senderName, SignatureHTML: signature,
			Ready: ready, MaxMessageBytes: maxMessageBytes})
	}
	return addresses, nil
}

// ReplyFrom is the address a reply defaults to (U6): the address of the mailbox that received the parent, an
// alias as well, without a +tag. nil when the parent was not received there (the caller uses the primary
// address). ErrNotFound unless the member reads the mailbox.
func (s *Store) ReplyFrom(ctx context.Context, membershipID, parentMessageID, mailboxID id.ID) (*id.ID, error) {
	pool := s.database.Pool()
	member, err := draftsOptionalID(ctx, pool,
		"SELECT membership_id FROM mailbox_members WHERE mailbox_id = $1 AND membership_id = $2",
		mailboxID, membershipID)
	if err != nil {
		return nil, err
	}
	if member == nil {
		return nil, ErrNotFound
	}
	type ownAddress struct {
		id      id.ID
		address string
	}
	var own []ownAddress
	rows, err := pool.QueryContext(ctx, "SELECT a.id, a.local_part, d.name AS domain FROM mail_addresses a "+
		"JOIN mail_domains d ON d.id = a.domain_id WHERE a.mailbox_id = $1", mailboxID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var address ownAddress
		var local, domain string
		if err := rows.Scan(&address.id, &local, &domain); err != nil {
			rows.Close()
			return nil, err
		}
		address.address = local + "@" + domain
		own = append(own, address)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	type receivedRow struct {
		rcpt      string
		addressID *id.ID
	}
	var received []receivedRow
	rows, err = pool.QueryContext(ctx, "SELECT rr.rcpt, rr.address_id FROM mail_receipt_recipients rr "+
		"JOIN mail_messages m ON m.receipt_id = rr.receipt_id "+
		"JOIN mail_thread_messages tm ON tm.message_id = m.id AND tm.mailbox_id = $2 "+
		"WHERE m.id = $1 ORDER BY rr.rcpt", parentMessageID, mailboxID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var row receivedRow
		if err := rows.Scan(&row.rcpt, &row.addressID); err != nil {
			rows.Close()
			return nil, err
		}
		received = append(received, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The address the sender wrote (its base) first; the stored address of a catch-all next.
	for _, row := range received {
		rcpt := draftsLower(row.rcpt)
		at := strings.LastIndexByte(rcpt, '@')
		if at < 0 {
			continue
		}
		base := mail.BaseLocal(rcpt[:at]) + "@" + rcpt[at+1:]
		for _, address := range own {
			if address.address == base {
				return &address.id, nil
			}
		}
	}
	for _, row := range received {
		if row.addressID == nil {
			continue
		}
		for _, address := range own {
			if address.id == *row.addressID {
				return row.addressID, nil
			}
		}
	}
	return nil, nil
}

// Signature is the member's signature for an address they can send as.
func (s *Store) Signature(ctx context.Context, membershipID, workspaceID, addressID id.ID) (*string, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := checkSendable(ctx, tx, workspaceID, membershipID, addressID); err != nil {
		return nil, err
	}
	var body string
	err = tx.QueryRowContext(ctx, "SELECT body_html FROM mail_signatures WHERE membership_id = $1 AND address_id = $2",
		membershipID, addressID).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	return &body, tx.Commit()
}

// PutSignature sets the signature of an address the member can send as; the HTML is sanitized. Returns what is
// stored.
func (s *Store) PutSignature(ctx context.Context, membershipID, workspaceID, addressID id.ID, bodyHTML string) (
	string, error) {
	body, err := signaturesCleanBody(bodyHTML, signatureMaxBytes, "body_html")
	if err != nil {
		return "", err
	}
	now, err := s.databaseNow(ctx)
	if err != nil {
		return "", err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := checkSendable(ctx, tx, workspaceID, membershipID, addressID); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_signatures "+
		"(id, workspace_id, membership_id, address_id, body_html, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $6) "+
		"ON CONFLICT (membership_id, address_id) "+
		"DO UPDATE SET body_html = excluded.body_html, updated_at = excluded.updated_at",
		id.New(), workspaceID, membershipID, addressID, body, now); err != nil {
		return "", err
	}
	return body, tx.Commit()
}

func (s *Store) DeleteSignature(ctx context.Context, membershipID, workspaceID, addressID id.ID) error {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkSendable(ctx, tx, workspaceID, membershipID, addressID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM mail_signatures WHERE membership_id = $1 AND address_id = $2",
		membershipID, addressID); err != nil {
		return err
	}
	return tx.Commit()
}

// MemberSettings is the undo-send delay in seconds (10 until the member sets one).
func (s *Store) MemberSettings(ctx context.Context, membershipID id.ID) (int64, error) {
	var seconds int64
	err := s.database.Pool().QueryRowContext(ctx,
		"SELECT undo_send_seconds FROM mail_member_settings WHERE membership_id = $1", membershipID).Scan(&seconds)
	if errors.Is(err, sql.ErrNoRows) {
		return signaturesDefaultUndoSeconds, nil
	}
	return seconds, err
}

// PutMemberSettings sets the undo-send delay: 0, 5, 10, 20 or 30 seconds.
func (s *Store) PutMemberSettings(ctx context.Context, membershipID id.ID, undoSendSeconds int64) (int64, error) {
	if !slices.Contains(UndoSendSeconds[:], undoSendSeconds) {
		return 0, Invalid("undo_send_seconds")
	}
	now, err := s.databaseNow(ctx)
	if err != nil {
		return 0, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_member_settings (membership_id, undo_send_seconds, updated_at) "+
		"VALUES ($1, $2, $3) ON CONFLICT (membership_id) "+
		"DO UPDATE SET undo_send_seconds = excluded.undo_send_seconds, "+
		"updated_at = excluded.updated_at", membershipID, undoSendSeconds, now); err != nil {
		return 0, err
	}
	return undoSendSeconds, tx.Commit()
}

// ListSnippets is the member's snippets by name.
func (s *Store) ListSnippets(ctx context.Context, membershipID id.ID) ([]Snippet, error) {
	rows, err := s.database.Pool().QueryContext(ctx, "SELECT "+snippetColumns+" FROM mail_snippets "+
		"WHERE membership_id = $1 ORDER BY lower(name), id", membershipID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	snippets := []Snippet{}
	for rows.Next() {
		snippet, err := signaturesSnippet(rows)
		if err != nil {
			return nil, err
		}
		snippets = append(snippets, snippet)
	}
	return snippets, rows.Err()
}

func (s *Store) CreateSnippet(ctx context.Context, membershipID, workspaceID id.ID, name, bodyHTML string) (Snippet,
	error) {
	name, err := cleanSnippetName(name)
	if err != nil {
		return Snippet{}, err
	}
	body, err := signaturesCleanBody(bodyHTML, snippetMaxBytes, "body_html")
	if err != nil {
		return Snippet{}, err
	}
	now, err := s.databaseNow(ctx)
	if err != nil {
		return Snippet{}, err
	}
	snippetID := id.New()
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return Snippet{}, err
	}
	defer tx.Rollback()
	member, err := draftsOptionalID(ctx, tx, "SELECT id FROM memberships WHERE id = $1 AND workspace_id = $2",
		membershipID, workspaceID)
	if err != nil {
		return Snippet{}, err
	}
	if member == nil {
		return Snippet{}, ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_snippets "+
		"(id, workspace_id, membership_id, name, body_html, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $6)", snippetID, workspaceID, membershipID, name, body, now); err != nil {
		return Snippet{}, err
	}
	snippet, err := signaturesSnippet(tx.QueryRowContext(ctx,
		"SELECT "+snippetColumns+" FROM mail_snippets WHERE id = $1", snippetID))
	if errors.Is(err, sql.ErrNoRows) {
		return Snippet{}, ErrNotFound
	}
	if err != nil {
		return Snippet{}, err
	}
	return snippet, tx.Commit()
}

// UpdateSnippet changes a snippet of the member; nil keeps the value. ErrNotFound for another member's.
func (s *Store) UpdateSnippet(ctx context.Context, membershipID, snippetID id.ID, name, bodyHTML *string) (Snippet,
	error) {
	var cleanedName, cleanedBody *string
	if name != nil {
		cleaned, err := cleanSnippetName(*name)
		if err != nil {
			return Snippet{}, err
		}
		cleanedName = &cleaned
	}
	if bodyHTML != nil {
		cleaned, err := signaturesCleanBody(*bodyHTML, snippetMaxBytes, "body_html")
		if err != nil {
			return Snippet{}, err
		}
		cleanedBody = &cleaned
	}
	now, err := s.databaseNow(ctx)
	if err != nil {
		return Snippet{}, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return Snippet{}, err
	}
	defer tx.Rollback()
	found, err := signaturesSnippet(tx.QueryRowContext(ctx, "SELECT "+snippetColumns+" FROM mail_snippets "+
		"WHERE id = $1 AND membership_id = $2", snippetID, membershipID))
	if errors.Is(err, sql.ErrNoRows) {
		return Snippet{}, ErrNotFound
	}
	if err != nil {
		return Snippet{}, err
	}
	newName, newBody := draftsOrString(cleanedName, found.Name), draftsOrString(cleanedBody, found.BodyHTML)
	if _, err := tx.ExecContext(ctx, "UPDATE mail_snippets SET name = $1, body_html = $2, updated_at = $3 "+
		"WHERE id = $4 AND membership_id = $5", newName, newBody, now, snippetID, membershipID); err != nil {
		return Snippet{}, err
	}
	if err := tx.Commit(); err != nil {
		return Snippet{}, err
	}
	return Snippet{ID: snippetID, Name: newName, BodyHTML: newBody, CreatedAt: found.CreatedAt, UpdatedAt: now}, nil
}

func (s *Store) DeleteSnippet(ctx context.Context, membershipID, snippetID id.ID) error {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "DELETE FROM mail_snippets WHERE id = $1 AND membership_id = $2",
		snippetID, membershipID)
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
