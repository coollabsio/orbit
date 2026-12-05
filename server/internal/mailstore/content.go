package mailstore

// Mail content for the reading pane (spec §6.5, §7 Content): the raw message and its parts for the
// HTML view, attachment downloads and the "Always load images from this sender" choice.
//
// The same read rule as threads: the caller's membership must be a member of a mailbox that holds the message;
// anyone else gets ErrNotFound. The raw message is opened from its sealed blob on each call (no HTML or part is
// stored in clear).

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// MessageContent is a message as the view document needs it.
type MessageContent struct {
	// Raw is the raw message, decrypted.
	Raw []byte
	// HTMLPart is the parser's part id of the HTML body, when there is one.
	HTMLPart *uint32
	BodyText string
	Subject  string
	Parts    []MessagePart
}

// MessagePart is an attachment or inline part of a message.
type MessagePart struct {
	ID       id.ID
	PartID   uint32
	Filename *string
	// SniffedType is the type detected from the bytes (application/octet-stream when it is none of the allowed
	// image types).
	SniffedType string
	// ContentID is without angle brackets.
	ContentID *string
	Inline    bool
}

// PartContent is the decoded bytes of one part.
type PartContent struct {
	Part  MessagePart
	Bytes []byte
}

// The shortest and longest sender address kept as a preference (as the column check).
const (
	addressBytesMin = 3
	addressBytesMax = 320
)

// CheckMessageReader is ErrNotFound unless userID reads a mailbox of the workspace that holds messageID.
func (s *Store) CheckMessageReader(ctx context.Context, workspaceID, userID, messageID id.ID) error {
	_, err := s.readableMessage(ctx, workspaceID, userID, messageID)
	return err
}

// MessageContent is the message with its raw bytes and parts, for a reader of it.
func (s *Store) MessageContent(ctx context.Context, workspaceID, userID, messageID id.ID) (MessageContent, error) {
	row, err := s.readableMessage(ctx, workspaceID, userID, messageID)
	if err != nil {
		return MessageContent{}, err
	}
	parts, err := s.messageParts(ctx, messageID, nil)
	if err != nil {
		return MessageContent{}, err
	}
	raw, err := s.readRaw(ctx, row.receiptID)
	if err != nil {
		return MessageContent{}, err
	}
	return MessageContent{Raw: raw, HTMLPart: row.htmlPart, BodyText: row.bodyText, Subject: row.subject,
		Parts: parts}, nil
}

// MessageRaw is the raw message (.eml) and its subject, for a reader of it.
func (s *Store) MessageRaw(ctx context.Context, workspaceID, userID, messageID id.ID) ([]byte, string, error) {
	row, err := s.readableMessage(ctx, workspaceID, userID, messageID)
	if err != nil {
		return nil, "", err
	}
	raw, err := s.readRaw(ctx, row.receiptID)
	if err != nil {
		return nil, "", err
	}
	return raw, row.subject, nil
}

// AttachmentContent is the decoded bytes of attachment attachmentID, for a reader of its message. With
// messageID, the attachment must belong to that message.
func (s *Store) AttachmentContent(ctx context.Context, workspaceID, userID, attachmentID id.ID,
	messageID *id.ID) (PartContent, error) {
	var owner string
	err := s.database.Pool().QueryRowContext(ctx, "SELECT message_id FROM mail_attachments WHERE id = $1",
		attachmentID.String()).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return PartContent{}, ErrNotFound
	}
	if err != nil {
		return PartContent{}, err
	}
	ownerID, err := parseID(owner)
	if err != nil {
		return PartContent{}, err
	}
	if messageID != nil && *messageID != ownerID {
		return PartContent{}, ErrNotFound
	}
	row, err := s.readableMessage(ctx, workspaceID, userID, ownerID)
	if err != nil {
		return PartContent{}, err
	}
	parts, err := s.messageParts(ctx, ownerID, &attachmentID)
	if err != nil {
		return PartContent{}, err
	}
	if len(parts) == 0 {
		return PartContent{}, ErrNotFound
	}
	part := parts[len(parts)-1]
	raw, err := s.readRaw(ctx, row.receiptID)
	if err != nil {
		return PartContent{}, err
	}
	bytes, ok := mail.PartBytes(raw, part.PartID)
	if !ok {
		return PartContent{}, ErrNotFound
	}
	return PartContent{Part: part, Bytes: bytes}, nil
}

// SetSenderPref records whether the caller always loads remote images of mail from address (the reading pane
// offers it only when DMARC passed; MailMessageView's load_images_default also needs DMARC to pass). Returns the
// stored address (trimmed, lower case).
func (s *Store) SetSenderPref(ctx context.Context, workspaceID, userID id.ID, address string, loadImages bool,
	now timestamp.Millis) (string, error) {
	address = mail.ToLowercase(strings.TrimSpace(address))
	local, domain, found := strings.Cut(address, "@")
	valid := len(address) >= addressBytesMin && len(address) <= addressBytesMax &&
		found && local != "" && domain != "" &&
		!strings.ContainsFunc(address, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) })
	if !valid {
		return "", Invalid("address")
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	mailReader, err := reader(ctx, tx, workspaceID, userID)
	if err != nil {
		return "", err
	}
	var flag int64
	if loadImages {
		flag = 1
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO mail_sender_prefs (membership_id, address, load_images, updated_at) "+
			"VALUES ($1, $2, $3, $4) ON CONFLICT (membership_id, address) "+
			"DO UPDATE SET load_images = excluded.load_images, updated_at = excluded.updated_at",
		mailReader.membershipID.String(), address, flag, int64(now)); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return address, nil
}

type messageRow struct {
	receiptID id.ID
	htmlPart  *uint32
	bodyText  string
	subject   string
}

func (s *Store) readableMessage(ctx context.Context, workspaceID, userID, messageID id.ID) (messageRow, error) {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return messageRow{}, err
	}
	defer tx.Rollback()
	mailReader, err := reader(ctx, tx, workspaceID, userID)
	if err != nil {
		return messageRow{}, err
	}
	var receiptID string
	var htmlPart sql.NullInt64
	var message messageRow
	err = tx.QueryRowContext(ctx,
		"SELECT m.receipt_id, m.html_part, m.body_text, m.subject FROM mail_messages m "+
			"WHERE m.id = $1 AND m.workspace_id = $2 AND EXISTS ("+
			"SELECT 1 FROM mail_thread_messages tm "+
			"JOIN mailbox_members mm ON mm.mailbox_id = tm.mailbox_id "+
			"WHERE tm.message_id = m.id AND mm.membership_id = $3)",
		messageID.String(), workspaceID.String(), mailReader.membershipID.String()).
		Scan(&receiptID, &htmlPart, &message.bodyText, &message.subject)
	if errors.Is(err, sql.ErrNoRows) {
		return messageRow{}, ErrNotFound
	}
	if err != nil {
		return messageRow{}, err
	}
	if message.receiptID, err = parseID(receiptID); err != nil {
		return messageRow{}, err
	}
	if htmlPart.Valid && htmlPart.Int64 >= 0 && htmlPart.Int64 <= math.MaxUint32 {
		part := uint32(htmlPart.Int64)
		message.htmlPart = &part
	}
	if err := tx.Commit(); err != nil {
		return messageRow{}, err
	}
	return message, nil
}

func (s *Store) messageParts(ctx context.Context, messageID id.ID, attachmentID *id.ID) ([]MessagePart, error) {
	only := ""
	if attachmentID != nil {
		only = attachmentID.String()
	}
	rows, err := s.database.Pool().QueryContext(ctx,
		"SELECT id, part_id, filename, sniffed_type, content_id, disposition "+
			"FROM mail_attachments WHERE message_id = $1 AND ($2 = '' OR id = $3) ORDER BY part_id",
		messageID.String(), only, only)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	parts := []MessagePart{}
	for rows.Next() {
		var partID, partNumber, disposition = "", int64(0), ""
		var part MessagePart
		if err := rows.Scan(&partID, &partNumber, &part.Filename, &part.SniffedType, &part.ContentID,
			&disposition); err != nil {
			return nil, err
		}
		if part.ID, err = parseID(partID); err != nil {
			return nil, err
		}
		if partNumber < 0 || partNumber > math.MaxUint32 {
			return nil, ErrNotFound
		}
		part.PartID = uint32(partNumber)
		part.Inline = disposition == "inline"
		parts = append(parts, part)
	}
	return parts, rows.Err()
}
