package chat

// safety.go: reports of chat messages and blocks between users (App Store
// guideline 1.2).
//
// A report keeps a copy of the message body, so the chat managers who get it can read it after an edit or a
// delete, and also when they cannot read the conversation (a DM). A block is the blocker's own list: clients
// hide the blocked person's messages from it, and the blocked person cannot open or write a DM with the
// blocker.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const (
	// ReportNoteMaxChars is the characters in the note of a report.
	ReportNoteMaxChars = 500
	// reportListLimit: reports in the managers' list, newest first.
	reportListLimit = 200
	blockedDetail   = "You cannot send direct messages to this person."
)

// ReportReason is the reason of a report (snake_case in JSON).
type ReportReason string

const (
	ReasonSpam          ReportReason = "spam"
	ReasonHarassment    ReportReason = "harassment"
	ReasonInappropriate ReportReason = "inappropriate"
	ReasonOther         ReportReason = "other"
)

func validReason(value string) bool {
	switch ReportReason(value) {
	case ReasonSpam, ReasonHarassment, ReasonInappropriate, ReasonOther:
		return true
	}
	return false
}

// UnmarshalJSON accepts the JSON names only.
func (r *ReportReason) UnmarshalJSON(data []byte) error {
	var text string
	if err := jsonx.Decode(data, &text); err != nil {
		return err
	}
	if !validReason(text) {
		return fmt.Errorf("unknown variant `%s`, expected one of `spam`, `harassment`, `inappropriate`, `other`",
			text)
	}
	*r = ReportReason(text)
	return nil
}

type ChatReportRecord struct {
	ID             id.ID `json:"id"`
	WorkspaceID    id.ID `json:"workspace_id"`
	ConversationID id.ID `json:"conversation_id"`
	// Null once the message is gone for good.
	MessageID    *id.ID       `json:"message_id"`
	ReporterID   id.ID        `json:"reporter_id"`
	ReporterName string       `json:"reporter_name"`
	AuthorID     id.ID        `json:"author_id"`
	AuthorName   string       `json:"author_name"`
	Reason       ReportReason `json:"reason"`
	Note         string       `json:"note"`
	// The message body when it was reported.
	Body string `json:"body"`
	// The message was deleted after the report.
	MessageDeleted bool             `json:"message_deleted"`
	CreatedAt      timestamp.Millis `json:"created_at"`
}

type BlockedUserRecord struct {
	UserID      id.ID            `json:"user_id"`
	DisplayName string           `json:"display_name"`
	AvatarURL   *string          `json:"avatar_url"`
	CreatedAt   timestamp.Millis `json:"created_at"`
}

// ReportMail is who an email about a new report goes to: the installation admins.
type ReportMail struct {
	Emails        []string
	WorkspaceName string
}

const reportSelect = "SELECT r.id, r.workspace_id, r.conversation_id, r.message_id, " +
	"r.reporter_id, reporter.display_name AS reporter_name, r.author_id, " +
	"author.display_name AS author_name, r.reason, r.note, r.body, r.created_at, " +
	"CASE WHEN m.id IS NULL OR m.deleted_at IS NOT NULL THEN 1 ELSE 0 END AS message_deleted " +
	"FROM chat_message_reports r " +
	"JOIN users reporter ON reporter.id = r.reporter_id " +
	"JOIN users author ON author.id = r.author_id " +
	"LEFT JOIN chat_messages m ON m.id = r.message_id"

func scanReport(row interface{ Scan(...any) error }) (ChatReportRecord, error) {
	var (
		r              ChatReportRecord
		reason         string
		createdAt      int64
		messageDeleted int64
	)
	if err := row.Scan(&r.ID, &r.WorkspaceID, &r.ConversationID, &r.MessageID, &r.ReporterID, &r.ReporterName,
		&r.AuthorID, &r.AuthorName, &reason, &r.Note, &r.Body, &createdAt, &messageDeleted); err != nil {
		return r, err
	}
	if !validReason(reason) {
		return r, corrupt("report reason")
	}
	r.Reason = ReportReason(reason)
	r.MessageDeleted = messageDeleted == 1
	r.CreatedAt = timestamp.FromMillis(createdAt)
	return r, nil
}

func loadReport(ctx context.Context, q db.Querier, reportID id.ID) (ChatReportRecord, error) {
	return scanReport(q.QueryRowContext(ctx, reportSelect+" WHERE r.id = $1", reportID))
}

// ReportMessage reports a message that the caller can read and did not send. The members who can manage chat
// get an inbox notification. Reporting a message again returns the first report; created tells whether this
// call made the report.
func (s *Store) ReportMessage(ctx context.Context, workspaceID, actorID, messageID id.ID, reason ReportReason,
	note string) (*Written[reportResult], error) {
	note = strings.TrimFunc(note, unicode.IsSpace)
	if utf8.RuneCountInString(note) > ReportNoteMaxChars {
		return nil, invalid("note")
	}
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	_, message, err := s.loadMessageAccess(ctx, tx, workspaceID, actorID, messageID)
	if err != nil {
		return nil, err
	}
	if message.Deleted || message.Kind != KindMessage {
		return nil, ErrNotFound
	}
	if message.senderID() == actorID {
		return nil, forbidden("You cannot report your own message.")
	}
	var existing id.ID
	err = tx.QueryRowContext(ctx,
		"SELECT id FROM chat_message_reports WHERE message_id = $1 AND reporter_id = $2",
		messageID, actorID).Scan(&existing)
	if err == nil {
		record, err := loadReport(ctx, tx, existing)
		if err != nil {
			return nil, err
		}
		return writtenOnly(&events{}, reportResult{record, false}), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	reportID := id.New()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO chat_message_reports (id, workspace_id, conversation_id, message_id, "+
			"reporter_id, author_id, reason, note, body, created_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
		reportID, workspaceID, message.ConversationID, messageID, actorID, message.AuthorID, string(reason), note,
		message.Body, now); err != nil {
		return nil, err
	}
	e := &events{}
	managers, err := chatManagers(ctx, tx, workspaceID)
	if err != nil {
		return nil, err
	}
	for _, recipient := range managers {
		if recipient == actorID {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, "+
				"kind, chat_report_id, dedupe_key, created_at) "+
				"VALUES ($1, $2, $3, $4, 'chat_reported', $5, $6, $7) ON CONFLICT DO NOTHING",
			id.New(), workspaceID, recipient, actorID, reportID,
			workspaceID.String()+":"+recipient.String()+":chat_reported:"+reportID.String(), now); err != nil {
			return nil, err
		}
		e.inbox = append(e.inbox, recipient)
	}
	record, err := loadReport(ctx, tx, reportID)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, reportResult{record, true})
}

// reportResult is a report and whether the call made it.
type reportResult struct {
	Report  ChatReportRecord
	Created bool
}

// ListReports is the workspace's reports, newest first, for the members who can manage chat.
func (s *Store) ListReports(ctx context.Context, workspaceID, actorID id.ID) ([]ChatReportRecord, error) {
	if err := requireChatManager(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return nil, err
	}
	rows, err := s.db.Pool().QueryContext(ctx,
		reportSelect+" WHERE r.workspace_id = $1 ORDER BY r.created_at DESC, r.id DESC LIMIT $2",
		workspaceID, int64(reportListLimit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reports := []ChatReportRecord{}
	for rows.Next() {
		report, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		reports = append(reports, report)
	}
	return reports, rows.Err()
}

// DeleteReportedMessage: a chat manager deletes a reported message, also in a conversation that they cannot
// read. A message that is gone already changes nothing.
func (s *Store) DeleteReportedMessage(ctx context.Context, workspaceID, actorID, reportID id.ID) (*Written[struct{}], error) {
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := requireChatManager(ctx, tx, workspaceID, actorID); err != nil {
		return nil, err
	}
	var messageID *id.ID
	err = tx.QueryRowContext(ctx,
		"SELECT message_id FROM chat_message_reports WHERE id = $1 AND workspace_id = $2",
		reportID, workspaceID).Scan(&messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var message *MessageRecord
	if messageID != nil {
		if message, err = s.loadMessage(ctx, tx, *messageID); err != nil {
			return nil, err
		}
	}
	if message == nil || message.Deleted {
		return writtenOnly(&events{}, struct{}{}), nil
	}
	e, err := s.removeMessage(ctx, tx, workspaceID, actorID, message, now)
	if err != nil {
		return nil, err
	}
	return finish(ctx, tx, e, struct{}{})
}

// ReportMail is the installation admins to email about a new report, when the workspace exists.
func (s *Store) ReportMail(ctx context.Context, workspaceID id.ID) (*ReportMail, error) {
	rows, err := s.db.Pool().QueryContext(ctx,
		"SELECT email FROM users WHERE installation_admin = 1 AND suspended_at IS NULL ORDER BY email")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	mail := &ReportMail{}
	for rows.Next() {
		var email string
		if err := rows.Scan(&email); err != nil {
			return nil, err
		}
		mail.Emails = append(mail.Emails, email)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	err = s.db.Pool().QueryRowContext(ctx, "SELECT name FROM workspaces WHERE id = $1", workspaceID).
		Scan(&mail.WorkspaceName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return mail, err
}

// ListBlocks is the people the user blocked, newest first.
func (s *Store) ListBlocks(ctx context.Context, userID id.ID) ([]BlockedUserRecord, error) {
	rows, err := s.db.Pool().QueryContext(ctx,
		"SELECT b.blocked_id, u.display_name, a.updated_at AS avatar_updated_at, b.created_at "+
			"FROM user_blocks b JOIN users u ON u.id = b.blocked_id "+
			"LEFT JOIN user_avatars a ON a.user_id = b.blocked_id "+
			"WHERE b.blocker_id = $1 ORDER BY b.created_at DESC, b.blocked_id", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	blocks := []BlockedUserRecord{}
	for rows.Next() {
		var (
			block           BlockedUserRecord
			avatarUpdatedAt *int64
			createdAt       int64
		)
		if err := rows.Scan(&block.UserID, &block.DisplayName, &avatarUpdatedAt, &createdAt); err != nil {
			return nil, err
		}
		block.AvatarURL = identity.AvatarURL(block.UserID, avatarUpdatedAt)
		block.CreatedAt = timestamp.FromMillis(createdAt)
		blocks = append(blocks, block)
	}
	return blocks, rows.Err()
}

// BlockUser blocks a user who shares a workspace with the caller. Other users do not exist for the caller.
// Blocking again changes nothing.
func (s *Store) BlockUser(ctx context.Context, userID, targetID id.ID) error {
	if userID == targetID {
		return invalid("user_id")
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var shared db.Flag
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM memberships own "+
			"JOIN memberships theirs ON theirs.workspace_id = own.workspace_id "+
			"JOIN workspaces w ON w.id = own.workspace_id AND w.deleted_at IS NULL "+
			"WHERE own.user_id = $1 AND theirs.user_id = $2)", userID, targetID).Scan(&shared); err != nil {
		return err
	}
	if !shared {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO user_blocks (blocker_id, blocked_id, created_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING",
		userID, targetID, timestamp.Now()); err != nil {
		return err
	}
	return tx.Commit()
}

// UnblockUser removes a block. Removing one that does not exist changes nothing.
func (s *Store) UnblockUser(ctx context.Context, userID, targetID id.ID) error {
	_, err := s.db.Pool().ExecContext(ctx, "DELETE FROM user_blocks WHERE blocker_id = $1 AND blocked_id = $2",
		userID, targetID)
	return err
}

// requireNotBlockedBy refuses a DM with someone among userIDs who blocked actorID.
func requireNotBlockedBy(ctx context.Context, s *Store, q db.Querier, actorID id.ID, userIDs []id.ID) error {
	var blocked db.Flag
	if err := q.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM user_blocks WHERE blocked_id = $1 AND blocker_id "+s.inIDs(2)+")",
		actorID, idList(userIDs)).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return forbidden(blockedDetail)
	}
	return nil
}

// requireDmNotBlocked refuses a message in a DM where another member blocked actorID.
func requireDmNotBlocked(ctx context.Context, q db.Querier, conversationID, actorID id.ID) error {
	var blocked db.Flag
	if err := q.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM chat_members m "+
			"JOIN user_blocks b ON b.blocker_id = m.user_id "+
			"WHERE m.conversation_id = $1 AND b.blocked_id = $2)", conversationID, actorID).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return forbidden(blockedDetail)
	}
	return nil
}

func requireChatManager(ctx context.Context, q db.Querier, workspaceID, actorID id.ID) error {
	actor, err := loadActor(ctx, q, workspaceID, actorID)
	if err != nil {
		return err
	}
	return requireChatManage(actor, "Only workspace owners and admins can see reports.")
}

// chatManagers is the members who can act on a report: those whose role (or custom role) can manage chat.
func chatManagers(ctx context.Context, q db.Querier, workspaceID id.ID) ([]id.ID, error) {
	rows, err := q.QueryContext(ctx,
		"SELECT m.user_id, m.role, r.permissions FROM memberships m "+
			"JOIN users u ON u.id = m.user_id AND u.suspended_at IS NULL "+
			"LEFT JOIN workspace_roles r ON r.id = m.custom_role_id "+
			"WHERE m.workspace_id = $1 ORDER BY m.user_id", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var managers []id.ID
	for rows.Next() {
		var (
			userID      id.ID
			role        string
			permissions *string
		)
		if err := rows.Scan(&userID, &role, &permissions); err != nil {
			return nil, err
		}
		parsed, ok := policy.ParseWorkspaceRole(role)
		if !ok {
			continue
		}
		actor := policy.NewActor(userID, parsed).WithCustomRole(access.ParsePermissions(permissions),
			policy.ProjectGrants{})
		if actor.Can(policy.ChatManage) {
			managers = append(managers, userID)
		}
	}
	return managers, rows.Err()
}
