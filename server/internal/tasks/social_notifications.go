package tasks

// Owner: SOCIAL. The notification inbox (list, mark one read, mark all read).

import (
	"context"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// notificationColumns are the columns scanNotification reads, with the current status of a task notification's
// task.
const notificationColumns = "id, workspace_id, recipient_user_id, actor_user_id, kind, task_id, comment_id, " +
	"page_id, page_thread_id, page_comment_id, page_block_id, chat_conversation_id, chat_message_id, import_source, " +
	"import_id, import_status, github_repository, github_pull_number, github_actor_login, github_review_state, " +
	"chat_report_id, drive_item_id, drive_id, " +
	"(SELECT di.name FROM drive_items di WHERE di.id = notifications.drive_item_id) AS drive_item_name, " +
	"(SELECT di.kind FROM drive_items di WHERE di.id = notifications.drive_item_id) AS drive_item_kind, " +
	"(SELECT d.name FROM drives d WHERE d.id = notifications.drive_id) AS drive_name, " +
	"read_at, created_at, " +
	"(SELECT s.name FROM tasks t JOIN task_statuses s ON s.id = t.status_id WHERE t.id = notifications.task_id) AS task_status_name, " +
	"(SELECT s.color FROM tasks t JOIN task_statuses s ON s.id = t.status_id WHERE t.id = notifications.task_id) AS task_status_color, " +
	"(SELECT s.category FROM tasks t JOIN task_statuses s ON s.id = t.status_id WHERE t.id = notifications.task_id) AS task_status_category"

// reachableDMSQL is the SQL condition that a DM conversation `c` stays readable while no guest in it lost every
// shared non-DM conversation with the other member.
const reachableDMSQL = "(c.kind <> 'dm' OR NOT EXISTS (SELECT 1 FROM chat_members dm_guest " +
	"JOIN memberships dm_role ON dm_role.workspace_id = c.workspace_id " +
	"AND dm_role.user_id = dm_guest.user_id AND dm_role.role = 'guest' " +
	"JOIN chat_members dm_other ON dm_other.conversation_id = dm_guest.conversation_id " +
	"AND dm_other.user_id <> dm_guest.user_id " +
	"WHERE dm_guest.conversation_id = c.id AND NOT EXISTS (SELECT 1 FROM chat_members dm_own " +
	"JOIN chat_members dm_theirs ON dm_theirs.conversation_id = dm_own.conversation_id " +
	"JOIN chat_conversations dm_shared ON dm_shared.id = dm_own.conversation_id " +
	"WHERE dm_own.workspace_id = c.workspace_id AND dm_own.user_id = dm_guest.user_id " +
	"AND dm_theirs.user_id = dm_other.user_id AND dm_shared.kind <> 'dm' " +
	"AND dm_shared.archived_at IS NULL)))"

// driveNoticeVisibleSQL is the SQL condition that the recipient of a notifications row still sees the Drive item or
// the shared drive of a drive_shared notice (true for every other notice).
var driveNoticeVisibleSQL = "(drive_item_id IS NULL OR " +
	access.UserSeesDriveItemSQL("notifications.drive_item_id", "notifications.recipient_user_id") +
	") AND (drive_id IS NULL OR " +
	access.UserInDriveSQL("notifications.drive_id", "notifications.recipient_user_id") + ")"

// Notifications is a page of the caller's notifications, newest first; unreadOnly leaves out read ones.
func (s *Store) Notifications(ctx context.Context, workspaceID, actorID id.ID, unreadOnly bool, cursorText *string,
	limit int) (Page[NotificationRecord], error) {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return Page[NotificationRecord]{}, err
	}
	scope := access.ScopeOf(actor)
	fingerprint := fmt.Sprintf("notifications:%s:%t", actorID, unreadOnly)
	createdAt, lastID, after, err := cursorI64Pair(cursorText, fingerprint)
	if err != nil {
		return Page[NotificationRecord]{}, err
	}
	query := db.NewSqlBuilder("SELECT " + notificationColumns + " FROM notifications WHERE workspace_id = ")
	query.PushBind(workspaceID).Push(" AND recipient_user_id = ").PushBind(actorID).
		// Page-comment mentions stay hidden while the page is trashed or out of the recipient's reach (moved into
		// someone else's private space).
		Push(" AND (page_id IS NULL OR EXISTS (SELECT 1 FROM pages WHERE pages.id = notifications.page_id " +
			"AND pages.deleted_at IS NULL " +
			"AND (pages.teamspace_id IS NOT NULL OR pages.owner_id = notifications.recipient_user_id)))").
		// Chat mentions stay hidden once the recipient cannot read the conversation (it left a private channel).
		Push(" AND (chat_conversation_id IS NULL OR EXISTS (SELECT 1 FROM chat_conversations c " +
			"WHERE c.id = notifications.chat_conversation_id AND (c.kind = 'public' " +
			"OR EXISTS (SELECT 1 FROM chat_members WHERE chat_members.conversation_id = c.id " +
			"AND chat_members.user_id = notifications.recipient_user_id)) AND ").
		Push(reachableDMSQL).Push("))").
		// Task notifications stay hidden once the recipient no longer sees the project.
		Push(" AND (task_id IS NULL OR ").Push(scope.Task("notifications.task_id")).Push(")").
		// A Drive notice stays hidden once the recipient lost the item or the shared drive.
		Push(" AND ").Push(driveNoticeVisibleSQL)
	if unreadOnly {
		query.Push(" AND read_at IS NULL")
	}
	if after {
		query.Push(" AND (created_at < ").PushBind(createdAt).
			Push(" OR (created_at = ").PushBind(createdAt).
			Push(" AND id < ").PushBind(lastID).Push("))")
	}
	limit = socialLimit(limit)
	query.Push(" ORDER BY created_at DESC, id DESC LIMIT ").PushBind(int64(limit + 1))
	rows, err := s.db.Pool().QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return Page[NotificationRecord]{}, err
	}
	defer rows.Close()
	items := []NotificationRecord{}
	for rows.Next() {
		notification, err := scanNotification(rows.Scan)
		if err != nil {
			return Page[NotificationRecord]{}, err
		}
		items = append(items, notification)
	}
	if err := rows.Err(); err != nil {
		return Page[NotificationRecord]{}, err
	}
	return finishPage(items, limit, fingerprint, func(n NotificationRecord) []string {
		return []string{socialMillisText(n.CreatedAt), n.ID.String()}
	})
}

// MarkNotificationRead marks one of the caller's notifications read (a read one keeps its read_at).
func (s *Store) MarkNotificationRead(ctx context.Context, workspaceID, actorID, notificationID id.ID,
	now timestamp.Millis) (NotificationRecord, error) {
	if _, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return NotificationRecord{}, err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return NotificationRecord{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE notifications SET read_at = COALESCE(read_at, $1) "+
		"WHERE id = $2 AND workspace_id = $3 AND recipient_user_id = $4",
		now, notificationID, workspaceID, actorID); err != nil {
		return NotificationRecord{}, err
	}
	// A Drive notice the recipient can no longer see is hidden as in the list, so the current name of an item or
	// drive they lost does not leak.
	notification, err := scanNotification(tx.QueryRowContext(ctx, "SELECT "+notificationColumns+" FROM notifications "+
		"WHERE id = $1 AND workspace_id = $2 AND recipient_user_id = $3 AND "+driveNoticeVisibleSQL,
		notificationID, workspaceID, actorID).Scan)
	if err != nil {
		return NotificationRecord{}, noRows(err)
	}
	return notification, tx.Commit()
}

// MarkNotificationsRead marks all of the caller's unread notifications read; it returns how many changed.
func (s *Store) MarkNotificationsRead(ctx context.Context, workspaceID, actorID id.ID, now timestamp.Millis) (uint64, error) {
	if _, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return 0, err
	}
	result, err := s.db.Pool().ExecContext(ctx, "UPDATE notifications SET read_at = $1 WHERE workspace_id = $2 "+
		"AND recipient_user_id = $3 AND read_at IS NULL", now, workspaceID, actorID)
	if err != nil {
		return 0, err
	}
	changed, err := result.RowsAffected()
	return uint64(changed), err
}

// scanNotification reads a row of notificationColumns (notification_from_row).
func scanNotification(scan func(dest ...any) error) (NotificationRecord, error) {
	var (
		n                                                   NotificationRecord
		idText, workspaceText, recipientText, actorText     string
		task, comment, page, thread, pageComment, chat, msg *string
		importID, report, driveItem, drive                  *string
		readAt                                              *int64
		createdAt                                           int64
	)
	if err := scan(&idText, &workspaceText, &recipientText, &actorText, &n.Kind, &task, &comment, &page, &thread,
		&pageComment, &n.PageBlockID, &chat, &msg, &n.ImportSource, &importID, &n.ImportStatus, &n.GithubRepository,
		&n.GithubPullNumber, &n.GithubActorLogin, &n.GithubReviewState, &report, &driveItem, &drive,
		&n.DriveItemName, &n.DriveItemKind, &n.DriveName, &readAt, &createdAt,
		&n.TaskStatusName, &n.TaskStatusColor, &n.TaskStatusCategory); err != nil {
		return NotificationRecord{}, err
	}
	var err error
	for _, field := range []struct {
		text string
		dst  *id.ID
	}{{idText, &n.ID}, {workspaceText, &n.WorkspaceID}, {recipientText, &n.RecipientUserID}, {actorText, &n.ActorUserID}} {
		if *field.dst, err = parseStoredID(field.text); err != nil {
			return NotificationRecord{}, err
		}
	}
	for _, field := range []struct {
		text *string
		dst  **id.ID
	}{{task, &n.TaskID}, {comment, &n.CommentID}, {page, &n.PageID}, {thread, &n.PageThreadID},
		{pageComment, &n.PageCommentID}, {chat, &n.ChatConversationID}, {msg, &n.ChatMessageID},
		{importID, &n.ImportID}, {report, &n.ChatReportID}, {driveItem, &n.DriveItemID}, {drive, &n.DriveID}} {
		if *field.dst, err = socialOptionalID(field.text); err != nil {
			return NotificationRecord{}, err
		}
	}
	n.ReadAt = millis(readAt)
	n.CreatedAt = timestamp.Millis(createdAt)
	return n, nil
}
