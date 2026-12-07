package mailstore

// Mailboxes (spec §5): their addresses and members, the bulk personal mailboxes (§8.2) and the
// recipient lookup at RCPT TO (§6.2).
//
// A personal mailbox belongs to one member, who is also its only member. A shared mailbox has any members of the
// workspace. Members read a mailbox; owners and admins manage all of them. When the owner of a personal mailbox
// leaves the workspace, the mailbox is suspended in the same transaction (SuspendOwnedMailboxes); its membership
// row then goes, so nobody reads it, and only the admins see it in the management view, to delete it.
//
// postmaster@<domain> (RFC 5321 §4.5.1) is routed like any other address: it reaches the mailbox that has it as an
// address (an admin adds a postmaster alias) or the catch-all.
//
// Enums with data: RecipientLookup is a struct {Kind, ids} (the ids of its variant are set); Scope (for loadMailboxes) is ScopeAll, ScopeOne(id) or ScopeMemberOf(userID).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const (
	// Longest mailbox name.
	mailboxNameMaxChars = 120
	// Longest local part (RFC 5321 §4.5.3.1.1).
	localMaxLen = 64
	// RESERVED_LOCAL_PART: the local part of the bounce addresses (bounce+{token}@domain, spec §5.7). No mailbox
	// can have it, since every bounce+… address is read as a bounce, never as a +tag.
	ReservedLocalPart = "bounce"
)

// MailboxKind is personal (one member's mailbox; that member is its only member) or shared (a team mailbox).
type MailboxKind string

const (
	MailboxKindPersonal MailboxKind = "personal"
	MailboxKindShared   MailboxKind = "shared"
)

func (k MailboxKind) AsStr() string { return string(k) }

func parseMailboxKind(value string) (MailboxKind, error) {
	switch kind := MailboxKind(value); kind {
	case MailboxKindPersonal, MailboxKindShared:
		return kind, nil
	}
	return "", Invalid("kind")
}

// UnmarshalJSON accepts only the variants.
func (k *MailboxKind) UnmarshalJSON(data []byte) error {
	return unmarshalVariant(data, (*string)(k), string(MailboxKindPersonal), string(MailboxKindShared))
}

// MailboxStatus is active, or suspended: mail to it is refused (550 5.2.1); its members still read what it has.
type MailboxStatus string

const (
	MailboxStatusActive    MailboxStatus = "active"
	MailboxStatusSuspended MailboxStatus = "suspended"
)

func (s MailboxStatus) AsStr() string { return string(s) }

func parseMailboxStatus(value string) (MailboxStatus, error) {
	switch status := MailboxStatus(value); status {
	case MailboxStatusActive, MailboxStatusSuspended:
		return status, nil
	}
	return "", Invalid("status")
}

func (s *MailboxStatus) UnmarshalJSON(data []byte) error {
	return unmarshalVariant(data, (*string)(s), string(MailboxStatusActive), string(MailboxStatusSuspended))
}

// AddressKind is primary (the mailbox's own address; one for each mailbox, never removed) or alias.
type AddressKind string

const (
	AddressKindPrimary AddressKind = "primary"
	AddressKindAlias   AddressKind = "alias"
)

func parseAddressKind(value string) (AddressKind, error) {
	switch kind := AddressKind(value); kind {
	case AddressKindPrimary, AddressKindAlias:
		return kind, nil
	}
	return "", Invalid("kind")
}

// unmarshalVariant decodes a plain enum: a JSON string that is one of variants.
func unmarshalVariant(data []byte, dst *string, variants ...string) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	if !slices.Contains(variants, value) {
		return fmt.Errorf("unknown variant `%s`", value)
	}
	*dst = value
	return nil
}

// MailAddress is one address of a mailbox.
type MailAddress struct {
	ID       id.ID
	DomainID id.ID
	// Lower case, without a +tag.
	LocalPart string
	// The normalized domain name.
	Domain string
	Kind   AddressKind
	// The name recipients see on mail from this address; nil: the mailbox name.
	SenderName *string
}

// Address is local@domain.
func (a *MailAddress) Address() string { return a.LocalPart + "@" + a.Domain }

// Mailbox is a mailbox with its addresses and members.
type Mailbox struct {
	ID          id.ID
	WorkspaceID id.ID
	Kind        MailboxKind
	Name        string
	// Personal mailboxes: the owner's membership, nil once the owner left the workspace.
	OwnerMembershipID *id.ID
	Status            MailboxStatus
	// The primary address first, then the aliases by address.
	Addresses []MailAddress
	// Memberships that read the mailbox.
	MemberIDs []id.ID
	CreatedAt timestamp.Millis
	UpdatedAt timestamp.Millis
}

// NewMailbox is a new mailbox with its primary address local_part@<domain_id>.
type NewMailbox struct {
	Kind      MailboxKind
	Name      string
	DomainID  id.ID
	LocalPart string
	// Required for a personal mailbox, refused for a shared one.
	OwnerMembershipID *id.ID
	// Shared mailboxes: its members. Personal: empty or only the owner.
	MemberIDs []id.ID
}

// NamePattern is how Create a mailbox for each member names the addresses.
type NamePattern string

const (
	// jose@
	NamePatternFirst NamePattern = "first"
	// jose.nunez@
	NamePatternFirstDotLast NamePattern = "first_dot_last"
	// jnunez@
	NamePatternFlast NamePattern = "flast"
)

func (p *NamePattern) UnmarshalJSON(data []byte) error {
	return unmarshalVariant(data, (*string)(p), string(NamePatternFirst), string(NamePatternFirstDotLast),
		string(NamePatternFlast))
}

// Proposal is a proposed personal mailbox for a member without one (MailboxProposal in the API).
type Proposal struct {
	MembershipID id.ID `json:"membership_id"`
	// The member's display name, also the mailbox name.
	Name string `json:"name"`
	// Empty when the name gives nothing usable.
	LocalPart string `json:"local_part"`
	// The address is taken, used by an earlier proposal, or not valid: edit it first.
	Conflict bool `json:"conflict"`
}

// BulkResult is what BulkPersonal created, and the proposals it did not (nothing was written for them).
type BulkResult struct {
	Created   []Mailbox
	Conflicts []Proposal
}

// RecipientLookupKind is the variant of RecipientLookup.
type RecipientLookupKind int

const (
	// Deliver to the mailbox of AddressID (for a catch-all: the catch-all mailbox's primary address).
	RecipientAccept RecipientLookupKind = iota
	// An active test address of the Admin health card (TestID); it never reaches a mailbox.
	RecipientHealthTest
	// A bounce address (bounce+{token}@domain, spec §5.7) of a sent recipient (RecipientID).
	RecipientBounce
	// A bounce address whose token is forged, or whose recipient is gone or was sent more than 7 days ago.
	RecipientBadBounce
	// 550 5.1.1
	RecipientUnknownUser
	// Not a domain of this server, or one whose claim is not verified yet: 554 5.7.1.
	RecipientNotLocal
	// Disabled, or suspended past the grace period: 550 5.7.1.
	RecipientDomainUnavailable
	// 550 5.2.1
	RecipientMailboxSuspended
	// Not a plain local@domain (source routes, %/! paths, quotes): 501 5.1.3.
	RecipientInvalid
)

// RecipientLookup is what RCPT TO does with a recipient (spec §6.2, §9).
type RecipientLookup struct {
	Kind RecipientLookupKind
	// Accept.
	AddressID, MailboxID, WorkspaceID id.ID
	// HealthTest.
	TestID id.ID
	// Bounce.
	RecipientID id.ID
}

// LookupRecipient looks up a recipient as sent in RCPT TO (between <>), in one indexed query: the domain must be
// verified (or suspended within its grace period); an active test address comes first; then the exact local
// part, the local part without +tag, the catch-all; the mailbox must be active. Nothing is cached.
func LookupRecipient(ctx context.Context, q db.Querier, rcpt string, now timestamp.Millis) (RecipientLookup, error) {
	address, err := mail.NormalizeAddress(rcpt)
	if err != nil {
		return RecipientLookup{Kind: RecipientInvalid}, nil
	}
	base := mail.BaseLocal(address.Local)
	var (
		workspaceText, domainStatus                          string
		suspendedAt                                          sql.NullInt64
		testID, addressID, mailboxID, kind, owner, mbxStatus sql.NullString
	)
	err = q.QueryRowContext(ctx, "SELECT d.workspace_id, d.status AS domain_status, d.suspended_at, "+
		"(SELECT t.id FROM mail_health_tests t WHERE t.domain_id = d.id "+
		"AND t.address_local = $2 AND t.expires_at > $4) AS test_id, "+
		"a.id AS address_id, m.id AS mailbox_id, m.kind, m.owner_membership_id, "+
		"m.status AS mailbox_status "+
		"FROM mail_domains d "+
		"LEFT JOIN mail_addresses a ON a.id = COALESCE( "+
		"(SELECT e.id FROM mail_addresses e WHERE e.domain_id = d.id AND e.local_part = $2), "+
		"(SELECT b.id FROM mail_addresses b WHERE b.domain_id = d.id AND b.local_part = $3), "+
		"(SELECT c.id FROM mail_addresses c WHERE c.mailbox_id = d.catch_all_mailbox_id "+
		"AND c.kind = 'primary')) "+
		"LEFT JOIN mailboxes m ON m.id = a.mailbox_id AND m.workspace_id = d.workspace_id "+
		"WHERE d.name = $1", address.Domain, address.Local, base, now).
		Scan(&workspaceText, &domainStatus, &suspendedAt, &testID, &addressID, &mailboxID, &kind, &owner, &mbxStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return RecipientLookup{Kind: RecipientNotLocal}, nil
	}
	if err != nil {
		return RecipientLookup{}, err
	}
	switch domainStatus {
	case "verified":
	case "suspended":
		if !suspendedAt.Valid || now.Int64() >= suspendedAt.Int64+SuspendedGraceMs {
			return RecipientLookup{Kind: RecipientDomainUnavailable}, nil
		}
	case "pending":
		return RecipientLookup{Kind: RecipientNotLocal}, nil
	default:
		return RecipientLookup{Kind: RecipientDomainUnavailable}, nil
	}
	// Ids are written by the server; one that does not parse names nothing.
	parse := func(value sql.NullString) (id.ID, bool) {
		if !value.Valid {
			return id.ID{}, false
		}
		parsed, err := id.Parse(value.String)
		return parsed, err == nil
	}
	if test, ok := parse(testID); ok {
		return RecipientLookup{Kind: RecipientHealthTest, TestID: test}, nil
	}
	addressParsed, okAddress := parse(addressID)
	mailboxParsed, okMailbox := parse(mailboxID)
	workspaceParsed, okWorkspace := parse(sql.NullString{String: workspaceText, Valid: true})
	if !okAddress || !okMailbox || !okWorkspace {
		return RecipientLookup{Kind: RecipientUnknownUser}, nil
	}
	if mbxStatus.String != "active" || (kind.String == "personal" && !owner.Valid) {
		return RecipientLookup{Kind: RecipientMailboxSuspended}, nil
	}
	return RecipientLookup{Kind: RecipientAccept, AddressID: addressParsed, MailboxID: mailboxParsed,
		WorkspaceID: workspaceParsed}, nil
}

// SuspendOwnedMailboxes suspends the personal mailboxes of membershipID before the membership is removed, in the
// caller's transaction. The membership's removal then sets their owner to NULL and takes the mailbox_members rows
// along.
func SuspendOwnedMailboxes(ctx context.Context, tx *sql.Tx, workspaceID, membershipID, actorID id.ID,
	requestID string, now timestamp.Millis) error {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM mailboxes WHERE workspace_id = $1 AND owner_membership_id = $2",
		workspaceID, membershipID)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var mailboxID string
		if err := rows.Scan(&mailboxID); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, mailboxID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, mailboxID := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE mailboxes SET status = 'suspended', updated_at = $1 WHERE id = $2",
			now, mailboxID); err != nil {
			return err
		}
		var resource *id.ID
		if parsed, err := id.Parse(mailboxID); err == nil {
			resource = &parsed
		}
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "mail.mailbox_suspended",
			Outcome: audit.Success, ResourceType: "mailbox", ResourceID: resource, RequestID: requestID,
			Metadata: map[string]any{"reason": "owner_left", "membership_id": membershipID.String()},
			Now:      now}); err != nil {
			return err
		}
	}
	return nil
}

// spelledOut is how fold_word spells letters without a decomposition.
var spelledOut = map[rune]string{'ß': "ss", 'æ': "ae", 'Æ': "ae", 'œ': "oe", 'Œ': "oe", 'ø': "o", 'Ø': "o",
	'đ': "d", 'Đ': "d", 'ð': "d", 'Ð': "d", 'ł': "l", 'Ł': "l", 'þ': "th", 'Þ': "th", 'ı': "i"}

// foldWord keeps ASCII letters, digits, . and - from a name: José Núñez → jose nunez before the pattern joins the
// words. Accents go through NFKD; a few letters without a decomposition are spelled out; anything else is dropped.
func foldWord(word string) string {
	var folded strings.Builder
	for _, character := range norm.NFKD.String(word) {
		if spelled, ok := spelledOut[character]; ok {
			folded.WriteString(spelled)
			continue
		}
		lower := character
		if 'A' <= lower && lower <= 'Z' {
			lower += 'a' - 'A'
		}
		if ('a' <= lower && lower <= 'z') || ('0' <= lower && lower <= '9') || lower == '.' || lower == '-' {
			folded.WriteRune(lower)
		}
	}
	return folded.String()
}

func mailboxesIsASCIIAlnum(character rune) bool {
	return ('a' <= character && character <= 'z') || ('A' <= character && character <= 'Z') ||
		('0' <= character && character <= '9')
}

// LocalPartFor is the local part pattern makes from a display name; empty when nothing usable is left. Lower
// case [a-z0-9.-], dots collapsed and trimmed, at most 64 bytes.
func LocalPartFor(name string, pattern NamePattern) string {
	var words []string
	for _, word := range strings.FieldsFunc(name, func(character rune) bool {
		return unicode.IsSpace(character) || character == '_'
	}) {
		folded := foldWord(word)
		if strings.IndexFunc(folded, mailboxesIsASCIIAlnum) >= 0 {
			words = append(words, folded)
		}
	}
	var joined string
	switch {
	case len(words) > 1:
		first, last := words[0], words[len(words)-1]
		switch pattern {
		case NamePatternFirst:
			joined = first
		case NamePatternFirstDotLast:
			joined = first + "." + last
		case NamePatternFlast:
			initial := ""
			if index := strings.IndexFunc(first, mailboxesIsASCIIAlnum); index >= 0 {
				initial = first[index : index+1]
			}
			joined = initial + last
		}
	case len(words) == 1:
		joined = words[0]
	}
	var local strings.Builder
	for _, character := range joined {
		if character == '.' && (local.Len() == 0 || strings.HasSuffix(local.String(), ".")) {
			continue
		}
		local.WriteRune(character)
	}
	result := local.String()
	if len(result) > localMaxLen {
		result = result[:localMaxLen]
	}
	return strings.Trim(result, ".-")
}

// cleanMailboxName is clean_name: trimmed, 1 to 120 characters, no control characters.
func cleanMailboxName(name string) (string, error) {
	name = strings.TrimSpace(name)
	count := utf8.RuneCountInString(name)
	if count == 0 || count > mailboxNameMaxChars || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", Invalid("name")
	}
	return name, nil
}

// cleanSenderName is an address's sender name: nil for a missing or blank one (the mailbox name is used).
func cleanSenderName(name *string) (*string, error) {
	if name == nil || strings.TrimSpace(*name) == "" {
		return nil, nil
	}
	clean, err := cleanMailboxName(*name)
	if err != nil {
		return nil, Invalid("sender_name")
	}
	return &clean, nil
}

// cleanLocal is a local part an address can have on domain: lower case, a plain dot-atom, no + (that starts a
// tag), not ReservedLocalPart (Unprocessable("reserved_address")).
func cleanLocal(local, domain string) (string, error) {
	local = strings.TrimSpace(local)
	if strings.Contains(local, "+") {
		return "", Invalid("local_part")
	}
	address, err := mail.NormalizeAddress(local + "@" + domain)
	if err != nil {
		return "", Invalid("local_part")
	}
	if strings.EqualFold(address.Local, ReservedLocalPart) {
		return "", Unprocessable("reserved_address")
	}
	return address.Local, nil
}

// viewer is any member of the workspace; NotFound for outsiders.
func viewer(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID) (*policy.Actor, error) {
	actor, err := access.Actor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	if actor == nil {
		return nil, ErrNotFound
	}
	return actor, nil
}

// mailboxDomainName is domain_name: the name of a domain of the workspace (Invalid("domain_id") for any other).
func mailboxDomainName(ctx context.Context, tx *sql.Tx, workspaceID, domainID id.ID) (string, error) {
	var name string
	err := tx.QueryRowContext(ctx, "SELECT name FROM mail_domains WHERE id = $1 AND workspace_id = $2",
		domainID, workspaceID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", Invalid("domain_id")
	}
	return name, err
}

// exists runs a query that returns a row or none.
func mailboxesExists(ctx context.Context, tx *sql.Tx, query string, args ...any) (bool, error) {
	var found any
	err := tx.QueryRowContext(ctx, query, args...).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func addressTaken(ctx context.Context, tx *sql.Tx, domainID id.ID, local string) (bool, error) {
	return mailboxesExists(ctx, tx, "SELECT id FROM mail_addresses WHERE domain_id = $1 AND local_part = $2", domainID, local)
}

func isWorkspaceMembership(ctx context.Context, tx *sql.Tx, workspaceID, membershipID id.ID) (bool, error) {
	// A guest sees only chat, so a mailbox cannot have one.
	return mailboxesExists(ctx, tx, "SELECT id FROM memberships WHERE id = $1 AND workspace_id = $2 AND role <> 'guest'",
		membershipID, workspaceID)
}

func hasPersonalMailbox(ctx context.Context, tx *sql.Tx, membershipID id.ID) (bool, error) {
	return mailboxesExists(ctx, tx, "SELECT id FROM mailboxes WHERE owner_membership_id = $1", membershipID)
}

type scopeKind int

const (
	scopeAll scopeKind = iota
	scopeOne
	scopeMemberOf
)

// Scope is which mailboxes loadMailboxes reads.
type Scope struct {
	kind scopeKind
	id   id.ID
}

// ScopeAll is every mailbox of the workspace.
var ScopeAll = Scope{kind: scopeAll}

// ScopeOne is one mailbox.
func ScopeOne(mailboxID id.ID) Scope { return Scope{kind: scopeOne, id: mailboxID} }

// ScopeMemberOf is the mailboxes the user is a member of.
func ScopeMemberOf(userID id.ID) Scope { return Scope{kind: scopeMemberOf, id: userID} }

// filter is the condition on m (the mailbox), with $2 when it needs a value.
func (s Scope) filter() (string, []any) {
	switch s.kind {
	case scopeOne:
		return " AND m.id = $2", []any{s.id.String()}
	case scopeMemberOf:
		return " AND EXISTS (SELECT 1 FROM mailbox_members mm JOIN memberships ms " +
			"ON ms.id = mm.membership_id WHERE mm.mailbox_id = m.id AND ms.user_id = $2)", []any{s.id.String()}
	}
	return "", nil
}

// loadMailboxes is load_mailboxes: the mailboxes of scope with their addresses and members.
func loadMailboxes(ctx context.Context, tx *sql.Tx, workspaceID id.ID, scope Scope) ([]Mailbox, error) {
	filter, value := scope.filter()
	args := append([]any{workspaceID.String()}, value...)

	addresses := map[string][]MailAddress{}
	rows, err := tx.QueryContext(ctx, "SELECT a.id, a.mailbox_id, a.domain_id, a.local_part, a.kind, a.sender_name, "+
		"d.name AS domain FROM mail_addresses a JOIN mailboxes m ON m.id = a.mailbox_id "+
		"JOIN mail_domains d ON d.id = a.domain_id WHERE m.workspace_id = $1"+filter+
		" ORDER BY a.kind DESC, d.name, a.local_part", args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var addressID, mailboxID, domainID, kind string
		var address MailAddress
		var sender sql.NullString
		if err := rows.Scan(&addressID, &mailboxID, &domainID, &address.LocalPart, &kind, &sender,
			&address.Domain); err != nil {
			rows.Close()
			return nil, err
		}
		if address.ID, err = parseID(addressID); err == nil {
			if address.DomainID, err = parseID(domainID); err == nil {
				address.Kind, err = parseAddressKind(kind)
			}
		}
		if err != nil {
			rows.Close()
			return nil, err
		}
		if sender.Valid {
			address.SenderName = &sender.String
		}
		addresses[mailboxID] = append(addresses[mailboxID], address)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	members := map[string][]id.ID{}
	rows, err = tx.QueryContext(ctx, "SELECT mm.mailbox_id, mm.membership_id FROM mailbox_members mm "+
		"JOIN mailboxes m ON m.id = mm.mailbox_id WHERE m.workspace_id = $1"+filter+
		" ORDER BY mm.created_at, mm.membership_id", args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var mailboxID, membershipID string
		if err := rows.Scan(&mailboxID, &membershipID); err != nil {
			rows.Close()
			return nil, err
		}
		parsed, err := parseID(membershipID)
		if err != nil {
			rows.Close()
			return nil, err
		}
		members[mailboxID] = append(members[mailboxID], parsed)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = tx.QueryContext(ctx, "SELECT m.id, m.workspace_id, m.kind, m.name, m.owner_membership_id, m.status, "+
		"m.created_at, m.updated_at FROM mailboxes m WHERE m.workspace_id = $1"+filter+
		" ORDER BY lower(m.name), m.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	mailboxes := []Mailbox{}
	for rows.Next() {
		var mailboxID, workspaceText, kind, status string
		var owner sql.NullString
		var mailbox Mailbox
		var createdAt, updatedAt int64
		if err := rows.Scan(&mailboxID, &workspaceText, &kind, &mailbox.Name, &owner, &status, &createdAt,
			&updatedAt); err != nil {
			return nil, err
		}
		if mailbox.ID, err = parseID(mailboxID); err != nil {
			return nil, err
		}
		if mailbox.WorkspaceID, err = parseID(workspaceText); err != nil {
			return nil, err
		}
		if mailbox.Kind, err = parseMailboxKind(kind); err != nil {
			return nil, err
		}
		if mailbox.OwnerMembershipID, err = mailboxesOptionalID(owner); err != nil {
			return nil, err
		}
		if mailbox.Status, err = parseMailboxStatus(status); err != nil {
			return nil, err
		}
		mailbox.Addresses = addresses[mailboxID]
		if mailbox.Addresses == nil {
			mailbox.Addresses = []MailAddress{}
		}
		mailbox.MemberIDs = members[mailboxID]
		if mailbox.MemberIDs == nil {
			mailbox.MemberIDs = []id.ID{}
		}
		mailbox.CreatedAt = timestamp.Millis(createdAt)
		mailbox.UpdatedAt = timestamp.Millis(updatedAt)
		mailboxes = append(mailboxes, mailbox)
	}
	return mailboxes, rows.Err()
}

// optionalID parses a nullable id column; one that does not parse names nothing (NotFound).
func mailboxesOptionalID(value sql.NullString) (*id.ID, error) {
	if !value.Valid {
		return nil, nil
	}
	parsed, err := parseID(value.String)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func mailboxesLoadOne(ctx context.Context, tx *sql.Tx, workspaceID, mailboxID id.ID) (*Mailbox, error) {
	found, err := loadMailboxes(ctx, tx, workspaceID, ScopeOne(mailboxID))
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, ErrNotFound
	}
	return &found[len(found)-1], nil
}

func insertMailbox(ctx context.Context, tx *sql.Tx, workspaceID id.ID, kind MailboxKind, name string, owner *id.ID,
	members []id.ID, domainID id.ID, local string, now timestamp.Millis) (id.ID, error) {
	mailboxID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO mailboxes (id, workspace_id, kind, name, owner_membership_id, "+
		"status, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 'active', $6, $6)",
		mailboxID, workspaceID, string(kind), name, owner, now); err != nil {
		return id.ID{}, err
	}
	for _, member := range members {
		if _, err := tx.ExecContext(ctx, "INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) "+
			"VALUES ($1, $2, $3)", mailboxID, member, now); err != nil {
			return id.ID{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mail_addresses (id, domain_id, mailbox_id, local_part, kind, "+
		"created_at) VALUES ($1, $2, $3, $4, 'primary', $5)", id.New(), domainID, mailboxID, local, now); err != nil {
		return id.ID{}, err
	}
	return mailboxID, nil
}

type memberWithoutMailbox struct {
	membershipID       id.ID
	displayName, email string
}

// membersWithoutMailbox: members (not guests) of the workspace without a personal mailbox, oldest first.
func membersWithoutMailbox(ctx context.Context, tx *sql.Tx, workspaceID id.ID) ([]memberWithoutMailbox, error) {
	rows, err := tx.QueryContext(ctx, "SELECT ms.id, u.display_name, u.email FROM memberships ms "+
		"JOIN users u ON u.id = ms.user_id WHERE ms.workspace_id = $1 AND ms.role <> 'guest' "+
		"AND NOT EXISTS (SELECT 1 FROM mailboxes m WHERE m.owner_membership_id = ms.id) "+
		"ORDER BY ms.created_at, ms.id", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []memberWithoutMailbox
	for rows.Next() {
		var membershipID string
		var member memberWithoutMailbox
		if err := rows.Scan(&membershipID, &member.displayName, &member.email); err != nil {
			return nil, err
		}
		if member.membershipID, err = parseID(membershipID); err != nil {
			return nil, err
		}
		out = append(out, member)
	}
	return out, rows.Err()
}

// proposals is the proposals for the members without a personal mailbox. overrides replace the local part a
// member gets from pattern.
func proposals(ctx context.Context, tx *sql.Tx, workspaceID, domainID id.ID, domain string, pattern NamePattern,
	overrides map[id.ID]string) ([]Proposal, error) {
	members, err := membersWithoutMailbox(ctx, tx, workspaceID)
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	out := []Proposal{}
	for _, member := range members {
		name, err := cleanMailboxName(member.displayName)
		if err != nil {
			if name, err = cleanMailboxName(member.email); err != nil {
				name = "Mailbox"
			}
		}
		var wanted string
		if local, ok := overrides[member.membershipID]; ok {
			// to_ascii_lowercase leaves non-ASCII letters as they are.
			wanted = mailboxesASCIILower(strings.TrimSpace(local))
		} else {
			wanted = LocalPartFor(member.displayName, pattern)
			if wanted == "" {
				// A name without Latin letters: the address of the account instead.
				emailLocal, _, _ := strings.Cut(member.email, "@")
				wanted = LocalPartFor(mail.BaseLocal(emailLocal), pattern)
			}
		}
		localPart, valid := wanted, false
		if clean, err := cleanLocal(wanted, domain); err == nil {
			localPart, valid = clean, true
		}
		conflict := !valid || used[localPart]
		if !conflict {
			taken, err := addressTaken(ctx, tx, domainID, localPart)
			if err != nil {
				return nil, err
			}
			conflict = taken
		}
		if valid {
			used[localPart] = true
		}
		out = append(out, Proposal{MembershipID: member.membershipID, Name: name, LocalPart: localPart,
			Conflict: conflict})
	}
	return out, nil
}

// asciiLower lower-cases ASCII letters only.
func mailboxesASCIILower(value string) string {
	bytes := []byte(value)
	for index, b := range bytes {
		if 'A' <= b && b <= 'Z' {
			bytes[index] = b + 'a' - 'A'
		}
	}
	return string(bytes)
}

// LookupRecipient is lookup_recipient on the pool, and the bounce addresses: on a domain that takes mail here, a
// local part bounce+… is a bounce address (RecipientBounce when its token is valid, else RecipientBadBounce),
// never a mailbox's +tag.
func (s *Store) LookupRecipient(ctx context.Context, rcpt string, now timestamp.Millis) (RecipientLookup, error) {
	lookup, err := LookupRecipient(ctx, s.database.Pool(), rcpt, now)
	if err != nil {
		return lookup, err
	}
	switch lookup.Kind {
	case RecipientNotLocal, RecipientDomainUnavailable, RecipientInvalid:
		return lookup, nil
	}
	address, err := mail.NormalizeAddress(rcpt)
	if err != nil {
		return lookup, nil
	}
	if !IsBounceLocal(address.Local) {
		return lookup, nil
	}
	recipientID, err := s.BounceRecipient(ctx, address.Local, now)
	if err != nil {
		return RecipientLookup{}, err
	}
	if recipientID == nil {
		return RecipientLookup{Kind: RecipientBadBounce}, nil
	}
	return RecipientLookup{Kind: RecipientBounce, RecipientID: *recipientID}, nil
}

// ListMailboxes: owners and admins get every mailbox of the workspace (the management view), other members the
// mailboxes they are members of.
func (s *Store) ListMailboxes(ctx context.Context, workspaceID, actorID id.ID) ([]Mailbox, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	actor, err := viewer(ctx, tx, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	scope := ScopeMemberOf(actorID)
	if actor.Can(policy.MailManage) {
		scope = ScopeAll
	}
	mailboxes, err := loadMailboxes(ctx, tx, workspaceID, scope)
	if err != nil {
		return nil, err
	}
	return mailboxes, tx.Commit()
}

// GetMailbox is a mailbox for its members and for owners and admins; NotFound for anyone else.
func (s *Store) GetMailbox(ctx context.Context, workspaceID, actorID, mailboxID id.ID) (*Mailbox, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	actor, err := viewer(ctx, tx, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	scope := ScopeMemberOf(actorID)
	if actor.Can(policy.MailManage) {
		scope = ScopeOne(mailboxID)
	}
	mailboxes, err := loadMailboxes(ctx, tx, workspaceID, scope)
	if err != nil {
		return nil, err
	}
	for index := range mailboxes {
		if mailboxes[index].ID == mailboxID {
			return &mailboxes[index], tx.Commit()
		}
	}
	return nil, ErrNotFound
}

func (s *Store) CreateMailbox(ctx context.Context, workspaceID, actorID id.ID, newMailbox NewMailbox,
	requestID string) (*Mailbox, error) {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	name, err := cleanMailboxName(newMailbox.Name)
	if err != nil {
		return nil, err
	}
	domain, err := mailboxDomainName(ctx, tx, workspaceID, newMailbox.DomainID)
	if err != nil {
		return nil, err
	}
	local, err := cleanLocal(newMailbox.LocalPart, domain)
	if err != nil {
		return nil, err
	}
	members := []id.ID{}
	for _, member := range newMailbox.MemberIDs {
		if !slices.Contains(members, member) {
			members = append(members, member)
		}
	}
	var owner *id.ID
	switch newMailbox.Kind {
	case MailboxKindPersonal:
		if newMailbox.OwnerMembershipID == nil {
			return nil, Invalid("owner_membership_id")
		}
		ownerID := *newMailbox.OwnerMembershipID
		for _, member := range members {
			if member != ownerID {
				return nil, Invalid("member_ids")
			}
		}
		members = []id.ID{ownerID}
		owner = &ownerID
	case MailboxKindShared:
		if newMailbox.OwnerMembershipID != nil {
			return nil, Invalid("owner_membership_id")
		}
	}
	for _, member := range members {
		ok, err := isWorkspaceMembership(ctx, tx, workspaceID, member)
		if err != nil {
			return nil, err
		}
		if !ok {
			if owner != nil {
				return nil, Invalid("owner_membership_id")
			}
			return nil, Invalid("member_ids")
		}
	}
	if owner != nil {
		has, err := hasPersonalMailbox(ctx, tx, *owner)
		if err != nil {
			return nil, err
		}
		if has {
			return nil, Conflict("member_has_mailbox")
		}
	}
	taken, err := addressTaken(ctx, tx, newMailbox.DomainID, local)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, Conflict("address_taken")
	}
	mailboxID, err := insertMailbox(ctx, tx, workspaceID, newMailbox.Kind, name, owner, members,
		newMailbox.DomainID, local, now)
	if err != nil {
		return nil, err
	}
	if err := recordMailAudit(ctx, tx, workspaceID, actorID, "mail.mailbox_created", "mailbox", mailboxID, requestID,
		map[string]any{"kind": string(newMailbox.Kind), "address": local + "@" + domain}, now); err != nil {
		return nil, err
	}
	created, err := mailboxesLoadOne(ctx, tx, workspaceID, mailboxID)
	if err != nil {
		return nil, err
	}
	return created, tx.Commit()
}

// writeMailbox runs change in a write transaction after the manager check and the load of the mailbox, then
// returns the mailbox as it is after the change.
func (s *Store) writeMailbox(ctx context.Context, workspaceID, actorID, mailboxID id.ID,
	change func(tx *sql.Tx, found *Mailbox, now timestamp.Millis) error) (*Mailbox, error) {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	found, err := mailboxesLoadOne(ctx, tx, workspaceID, mailboxID)
	if err != nil {
		return nil, err
	}
	if err := change(tx, found, now); err != nil {
		return nil, err
	}
	updated, err := mailboxesLoadOne(ctx, tx, workspaceID, mailboxID)
	if err != nil {
		return nil, err
	}
	return updated, tx.Commit()
}

// UpdateMailbox renames a mailbox.
func (s *Store) UpdateMailbox(ctx context.Context, workspaceID, actorID, mailboxID id.ID, name,
	requestID string) (*Mailbox, error) {
	return s.writeMailbox(ctx, workspaceID, actorID, mailboxID, func(tx *sql.Tx, found *Mailbox,
		now timestamp.Millis) error {
		name, err := cleanMailboxName(name)
		if err != nil {
			return err
		}
		if name == found.Name {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE mailboxes SET name = $1, updated_at = $2 WHERE id = $3",
			name, now, mailboxID); err != nil {
			return err
		}
		return recordMailAudit(ctx, tx, workspaceID, actorID, "mail.mailbox_updated", "mailbox", mailboxID,
			requestID, map[string]any{"name": name}, now)
	})
}

func mailboxesFindAddress(found *Mailbox, addressID id.ID) (*MailAddress, error) {
	for index := range found.Addresses {
		if found.Addresses[index].ID == addressID {
			return &found.Addresses[index], nil
		}
	}
	return nil, ErrNotFound
}

func mailboxesSameText(a, b *string) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

// SetAddressSenderName sets the sender name of one address; nil (or a blank name) goes back to the mailbox name.
func (s *Store) SetAddressSenderName(ctx context.Context, workspaceID, actorID, mailboxID, addressID id.ID,
	senderName *string, requestID string) (*Mailbox, error) {
	senderName, err := cleanSenderName(senderName)
	if err != nil {
		return nil, err
	}
	return s.writeMailbox(ctx, workspaceID, actorID, mailboxID, func(tx *sql.Tx, found *Mailbox,
		now timestamp.Millis) error {
		address, err := mailboxesFindAddress(found, addressID)
		if err != nil {
			return err
		}
		if mailboxesSameText(address.SenderName, senderName) {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE mail_addresses SET sender_name = $1 WHERE id = $2",
			senderName, addressID); err != nil {
			return err
		}
		return recordMailAudit(ctx, tx, workspaceID, actorID, "mail.address_updated", "mail_address", addressID,
			requestID, map[string]any{"mailbox_id": mailboxID.String(), "address": address.Address(),
				"sender_name": senderName}, now)
	})
}

// DeleteMailbox deletes a mailbox with its addresses, members and threads; a catch-all on it is cleared. Parsed
// messages and receipts no thread uses any more go with the mail.purge job.
func (s *Store) DeleteMailbox(ctx context.Context, workspaceID, actorID, mailboxID id.ID, requestID string) error {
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
	found, err := mailboxesLoadOne(ctx, tx, workspaceID, mailboxID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM mailboxes WHERE id = $1", mailboxID); err != nil {
		return err
	}
	addresses := []string{}
	for index := range found.Addresses {
		addresses = append(addresses, found.Addresses[index].Address())
	}
	if err := recordMailAudit(ctx, tx, workspaceID, actorID, "mail.mailbox_deleted", "mailbox", mailboxID, requestID,
		map[string]any{"name": found.Name, "addresses": addresses}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SetMailboxStatus suspends a mailbox (mail to it is refused) or resumes it. A personal mailbox whose owner left
// stays suspended (Conflict("mailbox_owner_left")).
func (s *Store) SetMailboxStatus(ctx context.Context, workspaceID, actorID, mailboxID id.ID, status MailboxStatus,
	requestID string) (*Mailbox, error) {
	return s.writeMailbox(ctx, workspaceID, actorID, mailboxID, func(tx *sql.Tx, found *Mailbox,
		now timestamp.Millis) error {
		if status == MailboxStatusActive && found.Kind == MailboxKindPersonal && found.OwnerMembershipID == nil {
			return Conflict("mailbox_owner_left")
		}
		if status == found.Status {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE mailboxes SET status = $1, updated_at = $2 WHERE id = $3",
			string(status), now, mailboxID); err != nil {
			return err
		}
		action := "mail.mailbox_suspended"
		if status == MailboxStatusActive {
			action = "mail.mailbox_resumed"
		}
		return recordMailAudit(ctx, tx, workspaceID, actorID, action, "mailbox", mailboxID, requestID,
			map[string]any{}, now)
	})
}

// AddMember adds a member to a shared mailbox (Conflict("mailbox_personal") for a personal one).
func (s *Store) AddMember(ctx context.Context, workspaceID, actorID, mailboxID, membershipID id.ID,
	requestID string) (*Mailbox, error) {
	return s.writeMailbox(ctx, workspaceID, actorID, mailboxID, func(tx *sql.Tx, found *Mailbox,
		now timestamp.Millis) error {
		if found.Kind == MailboxKindPersonal {
			return Conflict("mailbox_personal")
		}
		ok, err := isWorkspaceMembership(ctx, tx, workspaceID, membershipID)
		if err != nil {
			return err
		}
		if !ok {
			return Invalid("membership_id")
		}
		if slices.Contains(found.MemberIDs, membershipID) {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) "+
			"VALUES ($1, $2, $3) ON CONFLICT DO NOTHING", mailboxID, membershipID, now); err != nil {
			return err
		}
		return recordMailAudit(ctx, tx, workspaceID, actorID, "mail.mailbox_member_added", "mailbox", mailboxID,
			requestID, map[string]any{"membership_id": membershipID.String()}, now)
	})
}

// RemoveMember removes a member from a shared mailbox (Conflict("mailbox_personal") for a personal one).
// Removing someone who is not a member changes nothing.
func (s *Store) RemoveMember(ctx context.Context, workspaceID, actorID, mailboxID, membershipID id.ID,
	requestID string) (*Mailbox, error) {
	return s.writeMailbox(ctx, workspaceID, actorID, mailboxID, func(tx *sql.Tx, found *Mailbox,
		now timestamp.Millis) error {
		if found.Kind == MailboxKindPersonal {
			return Conflict("mailbox_personal")
		}
		if !slices.Contains(found.MemberIDs, membershipID) {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM mailbox_members WHERE mailbox_id = $1 AND membership_id = $2",
			mailboxID, membershipID); err != nil {
			return err
		}
		return recordMailAudit(ctx, tx, workspaceID, actorID, "mail.mailbox_member_removed", "mailbox", mailboxID,
			requestID, map[string]any{"membership_id": membershipID.String()}, now)
	})
}

// AddAlias adds the alias local_part@<domain_id> (any domain of the workspace).
func (s *Store) AddAlias(ctx context.Context, workspaceID, actorID, mailboxID, domainID id.ID, localPart string,
	senderName *string, requestID string) (*Mailbox, error) {
	senderName, err := cleanSenderName(senderName)
	if err != nil {
		return nil, err
	}
	return s.writeMailbox(ctx, workspaceID, actorID, mailboxID, func(tx *sql.Tx, _ *Mailbox,
		now timestamp.Millis) error {
		domain, err := mailboxDomainName(ctx, tx, workspaceID, domainID)
		if err != nil {
			return err
		}
		local, err := cleanLocal(localPart, domain)
		if err != nil {
			return err
		}
		taken, err := addressTaken(ctx, tx, domainID, local)
		if err != nil {
			return err
		}
		if taken {
			return Conflict("address_taken")
		}
		addressID := id.New()
		if _, err := tx.ExecContext(ctx, "INSERT INTO mail_addresses (id, domain_id, mailbox_id, local_part, kind, "+
			"sender_name, created_at) VALUES ($1, $2, $3, $4, 'alias', $5, $6)",
			addressID, domainID, mailboxID, local, senderName, now); err != nil {
			return err
		}
		return recordMailAudit(ctx, tx, workspaceID, actorID, "mail.address_added", "mail_address", addressID,
			requestID, map[string]any{"mailbox_id": mailboxID.String(), "address": local + "@" + domain,
				"sender_name": senderName}, now)
	})
}

// RemoveAddress removes an alias of the mailbox (Conflict("address_primary") for its primary address).
func (s *Store) RemoveAddress(ctx context.Context, workspaceID, actorID, mailboxID, addressID id.ID,
	requestID string) (*Mailbox, error) {
	return s.writeMailbox(ctx, workspaceID, actorID, mailboxID, func(tx *sql.Tx, found *Mailbox,
		now timestamp.Millis) error {
		address, err := mailboxesFindAddress(found, addressID)
		if err != nil {
			return err
		}
		if address.Kind == AddressKindPrimary {
			return Conflict("address_primary")
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM mail_addresses WHERE id = $1", addressID); err != nil {
			return err
		}
		return recordMailAudit(ctx, tx, workspaceID, actorID, "mail.address_removed", "mail_address", addressID,
			requestID, map[string]any{"mailbox_id": mailboxID.String(), "address": address.Address()}, now)
	})
}

// PreviewBulkPersonal is Create a mailbox for each member: the addresses pattern gives the members without a
// personal mailbox on domainID. Nothing is written.
func (s *Store) PreviewBulkPersonal(ctx context.Context, workspaceID, actorID, domainID id.ID,
	pattern NamePattern) ([]Proposal, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	domain, err := mailboxDomainName(ctx, tx, workspaceID, domainID)
	if err != nil {
		return nil, err
	}
	found, err := proposals(ctx, tx, workspaceID, domainID, domain, pattern, map[id.ID]string{})
	if err != nil {
		return nil, err
	}
	return found, tx.Commit()
}

// MailboxOverride is one (membership, local part) edit of BulkPersonal.
type MailboxOverride struct {
	MembershipID id.ID
	LocalPart    string
}

// BulkPersonal creates the personal mailboxes of PreviewBulkPersonal, with the admin's edits in overrides.
// Proposals that still conflict are returned and not created; the others are, in one transaction.
func (s *Store) BulkPersonal(ctx context.Context, workspaceID, actorID, domainID id.ID, pattern NamePattern,
	overrides []MailboxOverride, requestID string) (*BulkResult, error) {
	now, err := s.databaseNow(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := manager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	domain, err := mailboxDomainName(ctx, tx, workspaceID, domainID)
	if err != nil {
		return nil, err
	}
	edits := map[id.ID]string{}
	for _, override := range overrides {
		edits[override.MembershipID] = override.LocalPart
	}
	found, err := proposals(ctx, tx, workspaceID, domainID, domain, pattern, edits)
	if err != nil {
		return nil, err
	}
	var createdIDs []id.ID
	conflicts := []Proposal{}
	for _, proposal := range found {
		if proposal.Conflict {
			conflicts = append(conflicts, proposal)
			continue
		}
		membershipID := proposal.MembershipID
		mailboxID, err := insertMailbox(ctx, tx, workspaceID, MailboxKindPersonal, proposal.Name, &membershipID,
			[]id.ID{membershipID}, domainID, proposal.LocalPart, now)
		if err != nil {
			return nil, err
		}
		if err := recordMailAudit(ctx, tx, workspaceID, actorID, "mail.mailbox_created", "mailbox", mailboxID,
			requestID, map[string]any{"kind": "personal", "address": proposal.LocalPart + "@" + domain, "bulk": true},
			now); err != nil {
			return nil, err
		}
		createdIDs = append(createdIDs, mailboxID)
	}
	all, err := loadMailboxes(ctx, tx, workspaceID, ScopeAll)
	if err != nil {
		return nil, err
	}
	created := []Mailbox{}
	for _, mailbox := range all {
		if slices.Contains(createdIDs, mailbox.ID) {
			created = append(created, mailbox)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &BulkResult{Created: created, Conflicts: conflicts}, nil
}
