package tokenapi

// The token user's inbox, limited to what the credential may see: tasks of approved
// projects, docs with docs:read, chat with chat:read, GitHub events of repositories linked to approved projects.

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

const (
	maxRounds  = 10
	maxMarkAll = 5_000
	markBatch  = 200
	// ServiceAccountInbox is SERVICE_ACCOUNT_INBOX.
	ServiceAccountInbox = "A service-account token has no inbox: notifications belong to a person. Use a personal API token."
)

// NotificationView is a notification as the token API shows it (schema PublicNotification).
type NotificationView struct {
	ID                 id.ID             `json:"id"`
	Kind               string            `json:"kind"`
	ActorUserID        id.ID             `json:"actor_user_id"`
	TaskID             *id.ID            `json:"task_id"`
	CommentID          *id.ID            `json:"comment_id"`
	PageID             *id.ID            `json:"page_id"`
	PageThreadID       *id.ID            `json:"page_thread_id"`
	PageCommentID      *id.ID            `json:"page_comment_id"`
	ChatConversationID *id.ID            `json:"chat_conversation_id"`
	ChatMessageID      *id.ID            `json:"chat_message_id"`
	ImportSource       *string           `json:"import_source"`
	ImportStatus       *string           `json:"import_status"`
	GithubRepository   *string           `json:"github_repository"`
	GithubPullNumber   *int64            `json:"github_pull_number"`
	GithubActorLogin   *string           `json:"github_actor_login"`
	GithubReviewState  *string           `json:"github_review_state"`
	ReadAt             *timestamp.Millis `json:"read_at"`
	CreatedAt          timestamp.Millis  `json:"created_at"`
}

func newNotificationView(n tasks.NotificationRecord) NotificationView {
	return NotificationView{ID: n.ID, Kind: n.Kind, ActorUserID: n.ActorUserID, TaskID: n.TaskID, CommentID: n.CommentID,
		PageID: n.PageID, PageThreadID: n.PageThreadID, PageCommentID: n.PageCommentID,
		ChatConversationID: n.ChatConversationID, ChatMessageID: n.ChatMessageID, ImportSource: n.ImportSource,
		ImportStatus: n.ImportStatus, GithubRepository: n.GithubRepository, GithubPullNumber: n.GithubPullNumber,
		GithubActorLogin: n.GithubActorLogin, GithubReviewState: n.GithubReviewState, ReadAt: n.ReadAt,
		CreatedAt: n.CreatedAt}
}

type target struct {
	kind             string
	taskID           *id.ID
	githubRepository *string
}

func (a *Authorized) Notifications(ctx context.Context, unreadOnly bool, cursor *string, limit *int) (tasks.Page[NotificationView], error) {
	var none tasks.Page[NotificationView]
	if err := a.need(apitokens.TasksRead); err != nil {
		return none, err
	}
	if err := a.inbox(); err != nil {
		return none, err
	}
	n, err := pageLimit(cursor, limit)
	if err != nil {
		return none, err
	}
	for range maxRounds {
		page, err := a.inboxPage(ctx, unreadOnly, cursor, n)
		if err != nil {
			return none, err
		}
		items, err := a.visibleNotifications(ctx, page.Items)
		if err != nil {
			return none, err
		}
		cursor = page.NextCursor
		if len(items) > 0 || cursor == nil {
			views := make([]NotificationView, 0, len(items))
			for _, item := range items {
				views = append(views, newNotificationView(item))
			}
			return tasks.Page[NotificationView]{Items: views, NextCursor: cursor}, nil
		}
	}
	return tasks.Page[NotificationView]{Items: []NotificationView{}, NextCursor: cursor}, nil
}

func (a *Authorized) MarkNotificationRead(ctx context.Context, notificationID id.ID) (NotificationView, error) {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return NotificationView{}, err
	}
	if err := a.inbox(); err != nil {
		return NotificationView{}, err
	}
	p := a.principal
	var kind string
	var taskID, repository sql.NullString
	err := a.api.db.Pool().QueryRowContext(ctx, "SELECT kind, task_id, github_repository FROM notifications "+
		"WHERE id = $1 AND workspace_id = $2 AND recipient_user_id = $3", notificationID.String(),
		p.WorkspaceID.String(), p.ActorID.String()).Scan(&kind, &taskID, &repository)
	if errors.Is(err, sql.ErrNoRows) {
		return NotificationView{}, ErrNotAvailable
	}
	if err != nil {
		return NotificationView{}, err
	}
	t := target{kind: kind}
	if taskID.Valid {
		parsed, err := id.Parse(taskID.String)
		if err != nil {
			return NotificationView{}, errors.New("invalid notification task_id")
		}
		t.taskID = &parsed
	}
	if repository.Valid {
		t.githubRepository = &repository.String
	}
	visible, err := a.visibleTargets(ctx, []target{t})
	if err != nil {
		return NotificationView{}, err
	}
	if !visible[0] {
		return NotificationView{}, ErrNotAvailable
	}
	record, err := a.api.tasks.MarkNotificationRead(ctx, p.WorkspaceID, p.ActorID, notificationID, timestamp.Now())
	if err != nil {
		return NotificationView{}, taskErr(err)
	}
	return newNotificationView(record), nil
}

// MarkNotificationsRead marks up to 5,000 visible unread notifications read, 200 per statement, each committed on
// its own: no write transaction stays open.
func (a *Authorized) MarkNotificationsRead(ctx context.Context) (uint64, error) {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return 0, err
	}
	if err := a.inbox(); err != nil {
		return 0, err
	}
	var ids []id.ID
	var cursor *string
	for {
		page, err := a.inboxPage(ctx, true, cursor, 100)
		if err != nil {
			return 0, err
		}
		visible, err := a.visibleNotifications(ctx, page.Items)
		if err != nil {
			return 0, err
		}
		for _, item := range visible {
			ids = append(ids, item.ID)
		}
		cursor = page.NextCursor
		if cursor == nil || len(ids) >= maxMarkAll {
			break
		}
	}
	if len(ids) > maxMarkAll {
		ids = ids[:maxMarkAll]
	}
	p := a.principal
	now := timestamp.Now().Int64()
	var updated uint64
	for start := 0; start < len(ids); start += markBatch {
		batch := ids[start:min(start+markBatch, len(ids))]
		query := db.NewSqlBuilder("UPDATE notifications SET read_at = ")
		query.PushBind(now).Push(" WHERE workspace_id = ").PushBind(p.WorkspaceID.String()).
			Push(" AND recipient_user_id = ").PushBind(p.ActorID.String()).Push(" AND read_at IS NULL AND id IN (")
		list := query.Separated(", ")
		for _, notificationID := range batch {
			list.PushBind(notificationID.String())
		}
		query.Push(")")
		result, err := a.api.db.Pool().ExecContext(ctx, query.SQL(), query.Args()...)
		if err != nil {
			return updated, err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return updated, err
		}
		updated += uint64(affected)
	}
	return updated, nil
}

func (a *Authorized) inbox() error {
	if a.principal.ServiceAccount != nil {
		return &ForbiddenError{Message: ServiceAccountInbox}
	}
	return nil
}

func (a *Authorized) inboxPage(ctx context.Context, unreadOnly bool, cursor *string, limit int) (tasks.Page[tasks.NotificationRecord], error) {
	p := a.principal
	page, err := a.api.tasks.Notifications(ctx, p.WorkspaceID, p.ActorID, unreadOnly, cursor, limit)
	return page, taskErr(err)
}

func (a *Authorized) visibleNotifications(ctx context.Context, items []tasks.NotificationRecord) ([]tasks.NotificationRecord, error) {
	targets := make([]target, 0, len(items))
	for _, item := range items {
		targets = append(targets, target{kind: item.Kind, taskID: item.TaskID, githubRepository: item.GithubRepository})
	}
	visible, err := a.visibleTargets(ctx, targets)
	if err != nil {
		return nil, err
	}
	out := []tasks.NotificationRecord{}
	for i, item := range items {
		if visible[i] {
			out = append(out, item)
		}
	}
	return out, nil
}

func (a *Authorized) visibleTargets(ctx context.Context, targets []target) ([]bool, error) {
	p := a.principal
	pool := a.api.db.Pool()
	taskIDs := map[id.ID]bool{}
	for _, t := range targets {
		if t.taskID != nil {
			taskIDs[*t.taskID] = true
		}
	}
	taskProjects := map[id.ID]id.ID{}
	if len(taskIDs) > 0 {
		query := db.NewSqlBuilder("SELECT id, project_id FROM tasks WHERE workspace_id = ")
		query.PushBind(p.WorkspaceID.String()).Push(" AND id IN (")
		list := query.Separated(", ")
		for taskID := range taskIDs {
			list.PushBind(taskID.String())
		}
		query.Push(")")
		rows, err := pool.QueryContext(ctx, query.SQL(), query.Args()...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var rawID, rawProject string
			if err := rows.Scan(&rawID, &rawProject); err != nil {
				rows.Close()
				return nil, err
			}
			taskID, err1 := id.Parse(rawID)
			project, err2 := id.Parse(rawProject)
			if err1 == nil && err2 == nil {
				taskProjects[taskID] = project
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	repositories := map[string]bool{}
	anyRepository := false
	for _, t := range targets {
		anyRepository = anyRepository || t.githubRepository != nil
	}
	if anyRepository && len(p.ProjectIDs) > 0 {
		query := db.NewSqlBuilder("SELECT lower(repository) AS repository FROM github_project_connections WHERE workspace_id = ")
		query.PushBind(p.WorkspaceID.String()).Push(" AND project_id IN (")
		list := query.Separated(", ")
		for _, projectID := range p.ProjectIDs {
			list.PushBind(projectID.String())
		}
		query.Push(")")
		rows, err := pool.QueryContext(ctx, query.SQL(), query.Args()...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var repository string
			if err := rows.Scan(&repository); err != nil {
				rows.Close()
				return nil, err
			}
			repositories[repository] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	docs := p.Allows(apitokens.DocsRead)
	chatRead := p.Allows(apitokens.ChatRead)
	out := make([]bool, 0, len(targets))
	for _, t := range targets {
		visible := false
		switch t.kind {
		case "task_assigned", "comment_mentioned", "description_mentioned":
			if t.taskID != nil {
				project, ok := taskProjects[*t.taskID]
				visible = ok && a.approved(project)
			}
		case "page_comment_mentioned", "page_mentioned":
			visible = docs
		case "chat_mentioned", "chat_reported":
			visible = chatRead
		case "import_finished":
			visible = true
		case "github_review_requested", "github_review", "github_merged":
			visible = t.githubRepository != nil && repositories[strings.ToLower(*t.githubRepository)]
		}
		out = append(out, visible)
	}
	return out, nil
}
