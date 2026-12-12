package push

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

type inboxRow struct {
	id, recipient, kind, actorID   string
	avatarUpdatedAt                *int64
	actor                          string
	taskTitle, pageTitle           *string
	githubRepository               *string
	githubPullNumber               *int64
	githubActorLogin, githubReview *string
	driveItemID, driveID           *string
	driveItemName, driveItemKind   *string
	driveName                      *string
	visible                        int64
}

// PushInbox notifies the recipients of the inbox notifications that were not pushed yet; it returns how many
// there were. Chat mentions are marked only: ChatMessage did them.
func (s *Service) PushInbox(ctx context.Context) (int, error) {
	pool := s.database.Pool()
	// A task notification whose recipient no longer sees the project, or a Drive notice whose recipient lost the
	// item or the shared drive, is claimed and dropped.
	rows, err := pool.QueryContext(ctx, "SELECT notifications.id, notifications.recipient_user_id, notifications.kind, "+
		"notifications.actor_user_id, user_avatars.updated_at AS avatar_updated_at, "+
		"users.display_name AS actor, tasks.title AS task_title, pages.title AS page_title, "+
		"notifications.github_repository, notifications.github_pull_number, notifications.github_actor_login, "+
		"notifications.github_review_state, notifications.drive_item_id, notifications.drive_id, "+
		"drive_items.name AS drive_item_name, drive_items.kind AS drive_item_kind, drives.name AS drive_name, "+
		"CASE WHEN (notifications.task_id IS NULL OR "+
		access.UserSeesProjectSQL("tasks.project_id", "notifications.recipient_user_id")+") "+
		"AND (notifications.drive_item_id IS NULL OR "+
		access.UserSeesDriveItemSQL("notifications.drive_item_id", "notifications.recipient_user_id")+") "+
		"AND (notifications.drive_id IS NULL OR "+
		access.UserInDriveSQL("notifications.drive_id", "notifications.recipient_user_id")+") "+
		"THEN 1 ELSE 0 END AS visible "+
		"FROM notifications JOIN users ON users.id = notifications.actor_user_id "+
		"LEFT JOIN user_avatars ON user_avatars.user_id = users.id "+
		"LEFT JOIN tasks ON tasks.id = notifications.task_id "+
		"LEFT JOIN pages ON pages.id = notifications.page_id "+
		"LEFT JOIN drive_items ON drive_items.id = notifications.drive_item_id "+
		"LEFT JOIN drives ON drives.id = notifications.drive_id "+
		"WHERE notifications.pushed_at IS NULL ORDER BY notifications.id LIMIT 100")
	if err != nil {
		return 0, err
	}
	var batch []inboxRow
	for rows.Next() {
		var r inboxRow
		if err := rows.Scan(&r.id, &r.recipient, &r.kind, &r.actorID, &r.avatarUpdatedAt, &r.actor, &r.taskTitle,
			&r.pageTitle, &r.githubRepository, &r.githubPullNumber, &r.githubActorLogin, &r.githubReview,
			&r.driveItemID, &r.driveID, &r.driveItemName, &r.driveItemKind, &r.driveName, &r.visible); err != nil {
			rows.Close()
			return 0, err
		}
		batch = append(batch, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, r := range batch {
		// Claimed first: a notification is pushed at most once, also when the push fails or another server's
		// inbox pass selected it too.
		result, err := pool.ExecContext(ctx, "UPDATE notifications SET pushed_at = $1 WHERE id = $2 AND pushed_at IS NULL",
			timestamp.Now(), r.id)
		if err != nil {
			return 0, err
		}
		claimed, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		if claimed == 0 || r.visible == 0 {
			continue
		}
		kind, notice, ok := inboxNotice(r)
		if !ok {
			continue
		}
		userID, err := id.Parse(r.recipient)
		if err != nil {
			continue
		}
		if err := s.Notify(ctx, userID, kind, notice); err != nil {
			return 0, err
		}
	}
	return len(batch), nil
}

// inboxNotice is what an inbox notification shows; ok is false for a kind that is not pushed (chat mentions).
func inboxNotice(r inboxRow) (Kind, Notice, bool) {
	subject := func(title *string) string {
		if title == nil || *title == "" {
			return "Untitled"
		}
		return *title
	}
	text := func(value *string) string {
		if value == nil {
			return ""
		}
		return *value
	}
	var kind Kind
	var title, body string
	switch r.kind {
	case "task_assigned":
		kind, title, body = TaskAssigned, r.actor+" assigned you a task", subject(r.taskTitle)
	case "comment_mentioned":
		kind, title, body = Mentions, r.actor+" mentioned you in a comment", subject(r.taskTitle)
	case "description_mentioned":
		kind, title, body = Mentions, r.actor+" mentioned you in a task", subject(r.taskTitle)
	case "page_comment_mentioned":
		kind, title, body = Mentions, r.actor+" mentioned you in a comment", subject(r.pageTitle)
	case "page_mentioned":
		kind, title, body = Mentions, r.actor+" mentioned you in a page", subject(r.pageTitle)
	case "github_review_requested", "github_review", "github_merged":
		who := text(r.githubActorLogin)
		switch {
		case r.kind == "github_review_requested":
			title = who + " asked for your review"
		case r.kind == "github_merged":
			title = who + " merged your pull request"
		case r.githubReview != nil && *r.githubReview == "approved":
			title = who + " approved your pull request"
		case r.githubReview != nil && *r.githubReview == "changes_requested":
			title = who + " requested changes"
		default:
			title = who + " commented on your pull request"
		}
		var number int64
		if r.githubPullNumber != nil {
			number = *r.githubPullNumber
		}
		kind, body = Github, fmt.Sprintf("%s#%d", text(r.githubRepository), number)
	case "drive_shared":
		if r.driveItemName != nil {
			kind, title, body = Drive, r.actor+" shared \u201c"+*r.driveItemName+"\u201d with you", "Shared in Drive"
		} else {
			kind, title, body = Drive, r.actor+" added you to a shared drive", subject(r.driveName)
		}
	default:
		return "", Notice{}, false
	}
	url := "/activity"
	switch {
	case r.githubRepository != nil && r.githubPullNumber != nil:
		url = fmt.Sprintf("/tasks/pulls/%s/%d", *r.githubRepository, *r.githubPullNumber)
	case r.driveItemID != nil && r.driveItemKind != nil && *r.driveItemKind == "folder":
		url = "/drive/folder/" + *r.driveItemID
	case r.driveItemID != nil:
		url = "/drive/file/" + *r.driveItemID
	case r.driveID != nil:
		url = "/drive/" + *r.driveID
	}
	notice := Notice{Title: title, Body: body, URL: url, Tag: "inbox:" + r.id, Sound: kind.sound()}
	// A GitHub notice whose actor has no Orbit account stores the recipient as the actor: no picture then.
	if r.actorID != r.recipient {
		if actorID, err := id.Parse(r.actorID); err == nil {
			notice.Icon = avatarURL(actorID, r.avatarUpdatedAt)
		}
	}
	return kind, notice, true
}

// RunInboxService pushes new inbox notifications until ctx ends. Every server runs it: the claim in PushInbox
// makes each notification go once. An error is logged and the next round tries again, so a busy database never
// stops the server.
func (s *Service) RunInboxService(ctx context.Context) error {
	for {
		count, err := s.PushInbox(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			slog.Warn("inbox push", "error", err.Error())
		} else if count == inboxBatch {
			// A full batch: there can be more.
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(inboxInterval):
		}
	}
}
