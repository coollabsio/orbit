package mailstore

// Contacts and address autocomplete (spec §5.12).
//
// mail_contacts holds, for each member, the addresses they sent mail to: a release adds or updates a row for each
// recipient (upsertContacts). The picker (SearchContacts) returns at most ContactLimit hits: workspace members
// first, then the member's contacts by a score of send count and recency, then addresses seen as senders of mail
// received in the member's OWN mailboxes (a mailbox the member reads, never another member's). A removed contact
// (hidden) is left out of all three, until the member writes to it again.

import (
	"cmp"
	"context"
	"database/sql"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// ContactLimit is the most hits one search returns.
	ContactLimit = 8
	// A contact's score halves each 30 days since the last mail to it.
	halfLifeMs float64 = 30.0 * 24.0 * 3600.0 * 1000.0
	// Rows read from each source before they are ranked.
	sourceRows     int64 = 100
	queryMaxChars        = 100
	contactNameMax       = 200
)

// ContactKind is where a hit comes from (snake_case).
type ContactKind string

const (
	// A member of the workspace.
	ContactKindMember ContactKind = "member"
	// An address the member wrote to.
	ContactKindContact ContactKind = "contact"
	// An address that sent mail to one of the member's mailboxes.
	ContactKindSeen ContactKind = "seen"
)

// ContactHit is one hit of the address picker.
type ContactHit struct {
	Address string
	Name    *string
	Kind    ContactKind
}

// contactRecipient is one (address, name) recipient of upsertContacts.
type contactRecipient struct {
	address string
	name    *string
}

// contactsEscape is text as lower case LIKE text (\ escapes %, _ and itself).
func contactsEscape(text string) string {
	var out strings.Builder
	for _, character := range strings.ToLower(text) {
		if character == '%' || character == '_' || character == '\\' {
			out.WriteByte('\\')
		}
		out.WriteRune(character)
	}
	return out.String()
}

// upsertContacts is upsert_contacts: adds or updates the contacts of membershipID for the recipients of a sent
// message: a new row (name when known), or one more send and the time; a known name is kept when the new one is
// unknown. Writing to a removed contact brings it back. Bad addresses are skipped.
func upsertContacts(ctx context.Context, tx *sql.Tx, workspaceID, membershipID id.ID, recipients []contactRecipient,
	now timestamp.Millis) error {
	seen := map[string]bool{}
	for _, recipient := range recipients {
		parsed, err := mail.NormalizeAddress(strings.TrimSpace(recipient.address))
		if err != nil {
			continue
		}
		address := parsed.String()
		if seen[address] {
			continue
		}
		seen[address] = true
		var name *string
		if recipient.name != nil {
			joined := strings.Join(strings.Fields(*recipient.name), " ")
			if joined != "" && utf8.RuneCountInString(joined) <= contactNameMax {
				name = &joined
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO mail_contacts (workspace_id, membership_id, address, name, "+
			"send_count, last_sent_at, hidden, created_at, updated_at) "+
			"VALUES ($1, $2, $3, $4, 1, $5, 0, $5, $5) "+
			"ON CONFLICT (membership_id, address) DO UPDATE SET "+
			"send_count = mail_contacts.send_count + 1, last_sent_at = excluded.last_sent_at, "+
			"name = COALESCE(excluded.name, mail_contacts.name), hidden = 0, "+
			"updated_at = excluded.updated_at", workspaceID, membershipID, address, name, now); err != nil {
			return err
		}
	}
	return nil
}

// contactsStrings reads one text column of every row.
func contactsStrings(rows *sql.Rows, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}

// SearchContacts is the address picker (see the file comment): q matches a name or an address, any case; an empty
// q lists the members. At most limit (8) hits, no address twice.
func (s *Store) SearchContacts(ctx context.Context, workspaceID, membershipID id.ID, q string, limit int,
	now timestamp.Millis) ([]ContactHit, error) {
	limit = min(max(limit, 1), ContactLimit)
	q = strings.TrimSpace(q)
	if runes := []rune(q); len(runes) > queryMaxChars {
		q = string(runes[:queryMaxChars])
	}
	like := "%" + contactsEscape(q) + "%"
	prefix := contactsEscape(q) + "%"
	pool := s.database.Pool()
	hits := []ContactHit{}
	taken := map[string]bool{}
	hiddenList, err := contactsStrings(pool.QueryContext(ctx,
		"SELECT address FROM mail_contacts WHERE membership_id = $1 AND hidden = 1", membershipID))
	if err != nil {
		return nil, err
	}
	hidden := map[string]bool{}
	for _, address := range hiddenList {
		hidden[address] = true
	}

	// Members: the address of their personal mailbox, else their sign-in address.
	rows, err := pool.QueryContext(ctx, "SELECT u.display_name, u.email, "+
		"(SELECT lower(a.local_part || '@' || d.name) FROM mailboxes mb "+
		"JOIN mail_addresses a ON a.mailbox_id = mb.id AND a.kind = 'primary' "+
		"JOIN mail_domains d ON d.id = a.domain_id "+
		"WHERE mb.owner_membership_id = ms.id AND mb.kind = 'personal' LIMIT 1) AS mailbox_address "+
		"FROM memberships ms JOIN users u ON u.id = ms.user_id "+
		"WHERE ms.workspace_id = $1 AND ms.role <> 'guest' "+
		"AND (lower(u.display_name) LIKE $2 ESCAPE '\\' OR lower(u.email) LIKE $2 ESCAPE '\\') "+
		"ORDER BY (lower(u.display_name) LIKE $3 ESCAPE '\\') DESC, lower(u.display_name), u.id "+
		"LIMIT $4", workspaceID, like, prefix, sourceRows)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name, email string
		var mailboxAddress sql.NullString
		if err := rows.Scan(&name, &email, &mailboxAddress); err != nil {
			rows.Close()
			return nil, err
		}
		address := strings.ToLower(email)
		if mailboxAddress.Valid {
			address = mailboxAddress.String
		}
		if hidden[address] || taken[address] {
			continue
		}
		taken[address] = true
		hit := ContactHit{Address: address, Kind: ContactKindMember}
		if name != "" {
			hit.Name = &name
		}
		hits = append(hits, hit)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Past the limit the members are cut after their own ranking.
	if len(hits) > limit {
		hits = hits[:limit]
	}

	if len(hits) < limit {
		rows, err := pool.QueryContext(ctx, "SELECT address, name, send_count, last_sent_at FROM mail_contacts "+
			"WHERE membership_id = $1 AND hidden = 0 AND send_count > 0 "+
			"AND (lower(address) LIKE $2 ESCAPE '\\' OR lower(COALESCE(name, '')) LIKE $2 ESCAPE '\\') "+
			"ORDER BY last_sent_at DESC, address LIMIT $3", membershipID, like, sourceRows)
		if err != nil {
			return nil, err
		}
		type scoredContact struct {
			score   float64
			last    int64
			address string
			name    *string
		}
		var scored []scoredContact
		for rows.Next() {
			var address string
			var name sql.NullString
			var count int64
			var last sql.NullInt64
			if err := rows.Scan(&address, &name, &count, &last); err != nil {
				rows.Close()
				return nil, err
			}
			age := float64(max(now.Int64()-last.Int64, 0))
			contact := scoredContact{score: float64(count) * math.Pow(0.5, age/halfLifeMs), last: last.Int64,
				address: address}
			if name.Valid {
				contact.name = &name.String
			}
			scored = append(scored, contact)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		slices.SortStableFunc(scored, func(a, b scoredContact) int {
			// total_cmp, descending.
			if c := cmp.Compare(b.score, a.score); c != 0 {
				return c
			}
			if c := cmp.Compare(b.last, a.last); c != 0 {
				return c
			}
			return strings.Compare(a.address, b.address)
		})
		for _, contact := range scored {
			if len(hits) >= limit {
				break
			}
			if !taken[contact.address] {
				taken[contact.address] = true
				hits = append(hits, ContactHit{Address: contact.address, Name: contact.name, Kind: ContactKindContact})
			}
		}
	}

	if len(hits) < limit && q != "" {
		// Senders of received mail in the mailboxes the member reads.
		rows, err := pool.QueryContext(ctx, "SELECT lower(m.from_addr) AS address, MAX(m.from_name) AS name, "+
			"MAX(m.received_at) AS last_at "+
			"FROM mail_thread_messages tm "+
			"JOIN mailbox_members mm ON mm.mailbox_id = tm.mailbox_id AND mm.membership_id = $1 "+
			"JOIN mail_messages m ON m.id = tm.message_id "+
			"JOIN mail_threads t ON t.id = tm.thread_id AND t.folder NOT IN ('spam', 'trash') "+
			"WHERE tm.outgoing = 0 AND m.workspace_id = $2 AND m.from_addr IS NOT NULL "+
			"AND (lower(m.from_addr) LIKE $3 ESCAPE '\\' OR lower(COALESCE(m.from_name, '')) LIKE $3 ESCAPE '\\') "+
			"GROUP BY lower(m.from_addr) ORDER BY last_at DESC, address LIMIT $4",
			membershipID, workspaceID, like, sourceRows)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			if len(hits) >= limit {
				break
			}
			var address string
			var name sql.NullString
			var lastAt sql.NullInt64
			if err := rows.Scan(&address, &name, &lastAt); err != nil {
				return nil, err
			}
			if hidden[address] || taken[address] {
				continue
			}
			taken[address] = true
			hit := ContactHit{Address: address, Kind: ContactKindSeen}
			if name.Valid && strings.TrimSpace(name.String) != "" {
				hit.Name = &name.String
			}
			hits = append(hits, hit)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return hits, nil
}

// HideContact removes a contact from the member's list (and from their suggestions). A row for an address that
// was never a contact is made, so a seen address stays hidden too.
func (s *Store) HideContact(ctx context.Context, workspaceID, membershipID id.ID, address string,
	now timestamp.Millis) error {
	parsed, err := mail.NormalizeAddress(strings.TrimSpace(address))
	if err != nil {
		return Invalid("address")
	}
	_, err = s.database.Pool().ExecContext(ctx, "INSERT INTO mail_contacts (workspace_id, membership_id, address, "+
		"name, send_count, last_sent_at, hidden, created_at, updated_at) VALUES ($1, $2, $3, NULL, 0, NULL, 1, $4, $4) "+
		"ON CONFLICT (membership_id, address) DO UPDATE SET hidden = 1, updated_at = excluded.updated_at",
		workspaceID, membershipID, parsed.String(), now)
	return err
}
