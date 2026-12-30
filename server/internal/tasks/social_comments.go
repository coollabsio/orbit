package tasks

// Owner: SOCIAL. Task comments.

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// CommentContent is what a comment says (CommentContent): BlockNote blocks, whose mentions decide who is
// notified, or markdown with the members the client mentions. Build it with BlocksContent or MarkdownContent.
type CommentContent struct {
	markdown  bool
	blocks    []any
	body      string
	mentioned []id.ID
}

// BlocksContent is a comment with a blocks body.
func BlocksContent(blocks []any) CommentContent { return CommentContent{blocks: blocks} }

// MarkdownContent is a comment with a markdown body.
func MarkdownContent(body string, mentioned []id.ID) CommentContent {
	return CommentContent{markdown: true, body: body, mentioned: mentioned}
}

// ImportedComment is what an imported comment keeps from the source tool; nil takes Orbit's value.
type ImportedComment struct {
	TrashImport *id.ID
	// An active member who is not a guest.
	AuthorID  *id.ID
	CreatedAt *timestamp.Millis
	// CreatedAt when unset.
	UpdatedAt *timestamp.Millis
	// The source tool's ID, unique in the workspace (ErrConflict otherwise).
	ExternalID *string
}

const commentColumns = "SELECT task_comments.id, task_comments.workspace_id, task_id, author_id, author_service_account_id, " +
	"service_accounts.name AS author_service_account_name, parent_id, task_comments.external_id, body, body_json, " +
	"task_comments.version, task_comments.created_at, task_comments.updated_at, " +
	"(SELECT tasks.project_id FROM tasks WHERE tasks.id = task_comments.task_id) AS project_id FROM task_comments " +
	"LEFT JOIN service_accounts ON service_accounts.id = task_comments.author_service_account_id "

// Comment is one comment of a task the caller sees.
func (s *Store) Comment(ctx context.Context, workspaceID, taskID, commentID, actorID id.ID) (CommentRecord, error) {
	tx, err := s.db.Pool().BeginTx(ctx, nil)
	if err != nil {
		return CommentRecord{}, err
	}
	defer tx.Rollback()
	actor, err := access.RequireTask(ctx, tx, workspaceID, taskID, actorID)
	if err != nil {
		return CommentRecord{}, err
	}
	return commentInTx(ctx, tx, workspaceID, taskID, commentID, actor)
}

// Comments is a page of a task's comments, oldest first.
func (s *Store) Comments(ctx context.Context, workspaceID, taskID, actorID id.ID, cursorText *string, limit int) (Page[CommentRecord], error) {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return Page[CommentRecord]{}, err
	}
	if err := s.requireVisibleTask(ctx, workspaceID, taskID, actorID); err != nil {
		return Page[CommentRecord]{}, err
	}
	fingerprint := "comments:" + taskID.String()
	createdAt, lastID, after, err := cursorI64Pair(cursorText, fingerprint)
	if err != nil {
		return Page[CommentRecord]{}, err
	}
	query := db.NewSqlBuilder(commentColumns + "WHERE task_comments.workspace_id = ")
	query.PushBind(workspaceID).Push(" AND task_id = ").PushBind(taskID)
	if after {
		query.Push(" AND (task_comments.created_at > ").PushBind(createdAt).
			Push(" OR (task_comments.created_at = ").PushBind(createdAt).
			Push(" AND task_comments.id > ").PushBind(lastID).Push("))")
	}
	limit = socialLimit(limit)
	query.Push(" ORDER BY task_comments.created_at, task_comments.id LIMIT ").PushBind(int64(limit + 1))
	rows, err := s.db.Pool().QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return Page[CommentRecord]{}, err
	}
	defer rows.Close()
	items := []CommentRecord{}
	for rows.Next() {
		comment, err := scanComment(rows.Scan, actor)
		if err != nil {
			return Page[CommentRecord]{}, err
		}
		items = append(items, comment)
	}
	if err := rows.Err(); err != nil {
		return Page[CommentRecord]{}, err
	}
	return finishPage(items, limit, fingerprint, func(c CommentRecord) []string {
		return []string{socialMillisText(c.CreatedAt), c.ID.String()}
	})
}

// requireVisibleTask is the check of get_task that the comment and time entry lists run: the live task exists and
// the caller sees its project (ErrNotFound otherwise). Like get_task, it flushes co-edits of the description first.
func (s *Store) requireVisibleTask(ctx context.Context, workspaceID, taskID, actorID id.ID) error {
	s.flushTaskDoc(ctx, taskID)
	_, err := access.RequireTask(ctx, s.db.Pool(), workspaceID, taskID, actorID)
	return err
}

// CreateComment writes a comment as the caller.
func (s *Store) CreateComment(ctx context.Context, workspaceID, taskID, actorID id.ID, parentID *id.ID,
	content CommentContent, requestID string, now timestamp.Millis) (CommentRecord, error) {
	return s.ImportComment(ctx, workspaceID, taskID, actorID, parentID, content, ImportedComment{}, requestID, now)
}

// ImportComment writes a comment copied from another tool: source keeps its author, dates and ID. Notifies nobody
// when the store is WithImport.
func (s *Store) ImportComment(ctx context.Context, workspaceID, taskID, actorID id.ID, parentID *id.ID,
	content CommentContent, source ImportedComment, requestID string, now timestamp.Millis) (CommentRecord, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return CommentRecord{}, err
	}
	defer tx.Rollback()
	record, err := s.insertCommentInTx(ctx, tx, workspaceID, taskID, actorID, parentID, content, source, requestID, now)
	if err != nil {
		return CommentRecord{}, err
	}
	return record, tx.Commit()
}

// insertCommentInTx is ImportComment inside the caller's write transaction (insert_comment_in_tx).
func (s *Store) insertCommentInTx(ctx context.Context, tx *sql.Tx, workspaceID, taskID, actorID id.ID, parentID *id.ID,
	content CommentContent, source ImportedComment, requestID string, now timestamp.Millis) (CommentRecord, error) {
	commentID := id.New()
	var actor *policy.Actor
	var err error
	if s.importing && source.TrashImport != nil {
		actor, err = access.RequireTrashImport(ctx, tx, workspaceID, taskID, actorID, *source.TrashImport)
	} else {
		actor, err = access.RequireTask(ctx, tx, workspaceID, taskID, actorID)
	}
	if err != nil {
		return CommentRecord{}, err
	}
	var projectText string
	if err := tx.QueryRowContext(ctx, "SELECT project_id FROM tasks WHERE id = $1 AND workspace_id = $2",
		taskID, workspaceID).Scan(&projectText); err != nil {
		return CommentRecord{}, err
	}
	if granted, ok := s.grantedProjects(); ok && !socialContainsID(granted, projectText) {
		return CommentRecord{}, ErrNotFound
	}
	if parentID != nil {
		var count int64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_comments WHERE id = $1 AND workspace_id = $2 AND task_id = $3",
			*parentID, workspaceID, taskID).Scan(&count); err != nil {
			return CommentRecord{}, err
		}
		if count != 1 {
			return CommentRecord{}, ErrNotFound
		}
	}
	taskProjectID, err := parseStoredID(projectText)
	if err != nil {
		return CommentRecord{}, err
	}
	body, blocks, err := commentContent(ctx, tx, workspaceID, taskID, content)
	if err != nil {
		return CommentRecord{}, err
	}
	mentioned := content.mentioned
	if !content.markdown {
		if mentioned, err = mentionable(ctx, tx, workspaceID, mentionedUsers(blocks), actorID); err != nil {
			return CommentRecord{}, err
		}
	}
	if source.AuthorID != nil {
		if err := validateMember(ctx, tx, workspaceID, *source.AuthorID, "author_id"); err != nil {
			return CommentRecord{}, err
		}
	}
	// A member named as the author replaces the token's service account.
	authorID := actorID
	serviceAccount := s.serviceAccount()
	if source.AuthorID != nil {
		authorID = *source.AuthorID
		serviceAccount = nil
	}
	createdAt := now
	if source.CreatedAt != nil {
		createdAt = *source.CreatedAt
	}
	updatedAt := createdAt
	if source.UpdatedAt != nil {
		updatedAt = *source.UpdatedAt
	}
	var accountID *id.ID
	var accountName *string
	if serviceAccount != nil {
		accountID, accountName = &serviceAccount.ID, &serviceAccount.Name
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO task_comments (id, workspace_id, task_id, author_id, parent_id, body, "+
		"body_json, version, created_at, updated_at, author_service_account_id, external_id) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, 0, $8, $9, $10, $11)",
		commentID, workspaceID, taskID, authorID, parentID, body, string(doc.Marshal(blocks)), createdAt, updatedAt,
		accountID, source.ExternalID)
	// Another request wrote the same external_id first.
	if db.IsUniqueViolation(err) {
		return CommentRecord{}, ErrConflict
	}
	if err != nil {
		return CommentRecord{}, err
	}
	if s.notifies() {
		if err := notifyUsers(ctx, tx, workspaceID, actorID, NotificationRequest{Kind: "comment_mentioned",
			TaskID: taskID, CommentID: &commentID, Recipients: mentioned}, now); err != nil {
			return CommentRecord{}, err
		}
	}
	if !s.importing {
		actor, _ := s.attribution(actorID, nil)
		if err = hooks.CaptureAgentEvent(ctx, tx, hooks.AgentEvent{Kind: "agent.comment", WorkspaceID: workspaceID, ActorID: actor, ResourceID: commentID, TaskID: taskID, Mentioned: mentioned, Now: now}); err != nil {
			return CommentRecord{}, err
		}
	}
	if err := s.recordWrite(ctx, tx, workspaceID, actorID, "comment.created", "comment", commentID, requestID, nil, now); err != nil {
		return CommentRecord{}, err
	}
	var memberAuthor *id.ID
	if serviceAccount == nil {
		memberAuthor = &authorID
	}
	return CommentRecord{
		ID: commentID, WorkspaceID: workspaceID, TaskID: taskID, AuthorID: authorID,
		AuthorServiceAccountID: accountID, AuthorServiceAccountName: accountName, ParentID: parentID,
		ExternalID: source.ExternalID, Body: body, BodyJSON: blocks,
		CanEdit: actor.CanEditComment(memberAuthor), CanDelete: actor.CanDeleteComment(taskProjectID, memberAuthor),
		Version: 0, CreatedAt: createdAt, UpdatedAt: updatedAt,
	}, nil
}

// UpdateComment changes a comment's content; only the members the edit adds are notified.
func (s *Store) UpdateComment(ctx context.Context, workspaceID, taskID, commentID, actorID id.ID, content CommentContent,
	expectedVersion uint64, requestID string, now timestamp.Millis) (CommentRecord, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return CommentRecord{}, err
	}
	defer tx.Rollback()
	actor, err := access.RequireTask(ctx, tx, workspaceID, taskID, actorID)
	if err != nil {
		return CommentRecord{}, err
	}
	current, err := commentInTx(ctx, tx, workspaceID, taskID, commentID, actor)
	if err != nil {
		return CommentRecord{}, err
	}
	if !current.CanEdit {
		return CommentRecord{}, ErrForbidden
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return CommentRecord{}, err
	}
	body, blocks, err := commentContent(ctx, tx, workspaceID, taskID, content)
	if err != nil {
		return CommentRecord{}, err
	}
	before := current.BodyJSON
	if before == nil {
		if before, err = importedDescription(ctx, tx, workspaceID, current.Body); err != nil {
			return CommentRecord{}, err
		}
	}
	known := map[id.ID]bool{}
	for _, userID := range mentionedUsers(before) {
		known[userID] = true
	}
	var added []id.ID
	for _, userID := range mentionedUsers(blocks) {
		if !known[userID] {
			added = append(added, userID)
		}
	}
	if added, err = mentionable(ctx, tx, workspaceID, added, actorID); err != nil {
		return CommentRecord{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE task_comments SET body = $1, body_json = $2, version = version + 1, "+
		"updated_at = $3 WHERE id = $4 AND workspace_id = $5 AND task_id = $6 AND version = $7",
		body, string(doc.Marshal(blocks)), now, commentID, workspaceID, taskID, int64(expectedVersion)); err != nil {
		return CommentRecord{}, err
	}
	if s.notifies() {
		if err := notifyUsers(ctx, tx, workspaceID, actorID, NotificationRequest{Kind: "comment_mentioned",
			TaskID: taskID, CommentID: &commentID, Recipients: added}, now); err != nil {
			return CommentRecord{}, err
		}
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "comment.updated", "comment", commentID, requestID, now); err != nil {
		return CommentRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return CommentRecord{}, err
	}
	current.Body, current.BodyJSON, current.Version, current.UpdatedAt = body, blocks, current.Version+1, now
	return current, nil
}

// DeleteComment removes a comment for good (its author, or a manager of the project).
func (s *Store) DeleteComment(ctx context.Context, workspaceID, taskID, commentID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	actor, err := access.RequireTask(ctx, tx, workspaceID, taskID, actorID)
	if err != nil {
		return err
	}
	current, err := commentInTx(ctx, tx, workspaceID, taskID, commentID, actor)
	if err != nil {
		return err
	}
	if !current.CanDelete {
		return ErrForbidden
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM task_comments WHERE id = $1 AND workspace_id = $2 AND task_id = $3 AND version = $4",
		commentID, workspaceID, taskID, int64(expectedVersion)); err != nil {
		return err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "comment.deleted", "comment", commentID, requestID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// commentContent is a comment's markdown and blocks: blocks are sanitized and trimmed (an empty comment is
// Invalid body_json) and rendered as markdown; markdown is kept as written (trimmed) and converted to blocks.
func commentContent(ctx context.Context, q db.Querier, workspaceID, taskID id.ID, content CommentContent) (string, []any, error) {
	policy := taskPolicy(workspaceID, taskID)
	if !content.markdown {
		blocks := doc.TrimCommentBlocks(doc.SanitizeBlocksFor(content.blocks, policy))
		if !hasContent(blocks) {
			return "", nil, Invalid("body_json")
		}
		return descriptionMarkdown(blocks), blocks, nil
	}
	body := strings.TrimSpace(content.body)
	blocks, err := importedDescription(ctx, q, workspaceID, body)
	if err != nil {
		return "", nil, err
	}
	return body, doc.TrimCommentBlocks(doc.SanitizeBlocksFor(blocks, policy)), nil
}

// hasContent: blocks say something (text other than whitespace, a mention, or an image or file with a url).
func hasContent(value any) bool {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			if hasContent(item) {
				return true
			}
		}
	case map[string]any:
		kind, _ := v["type"].(string)
		switch kind {
		case "text":
			text, ok := v["text"].(string)
			return ok && strings.TrimSpace(text) != ""
		case "mention":
			return true
		case "image", "file":
			props, _ := v["props"].(map[string]any)
			if url, ok := props["url"].(string); ok && url != "" {
				return true
			}
		}
		for _, key := range []string{"content", "children", "rows", "cells"} {
			if child, ok := v[key]; ok && hasContent(child) {
				return true
			}
		}
	}
	return false
}

func commentInTx(ctx context.Context, tx *sql.Tx, workspaceID, taskID, commentID id.ID, actor *policy.Actor) (CommentRecord, error) {
	comment, err := scanComment(tx.QueryRowContext(ctx, commentColumns+
		"WHERE task_comments.id = $1 AND task_comments.workspace_id = $2 AND task_id = $3",
		commentID, workspaceID, taskID).Scan, actor)
	return comment, noRows(err)
}

// scanComment reads a row of commentColumns (comment_from_row).
func scanComment(scan func(dest ...any) error, actor *policy.Actor) (CommentRecord, error) {
	var (
		c                                                    CommentRecord
		idText, workspaceText, taskText, authorText, project string
		accountText, parentText, bodyJSON                    *string
		version, createdAt, updatedAt                        int64
	)
	if err := scan(&idText, &workspaceText, &taskText, &authorText, &accountText, &c.AuthorServiceAccountName,
		&parentText, &c.ExternalID, &c.Body, &bodyJSON, &version, &createdAt, &updatedAt, &project); err != nil {
		return CommentRecord{}, err
	}
	var err error
	if c.AuthorID, err = parseStoredID(authorText); err != nil {
		return CommentRecord{}, err
	}
	if c.AuthorServiceAccountID, err = socialOptionalID(accountText); err != nil {
		return CommentRecord{}, err
	}
	var memberAuthor *id.ID
	if c.AuthorServiceAccountID == nil {
		memberAuthor = &c.AuthorID
	}
	for _, field := range []struct {
		text string
		dst  *id.ID
	}{{idText, &c.ID}, {workspaceText, &c.WorkspaceID}, {taskText, &c.TaskID}} {
		if *field.dst, err = parseStoredID(field.text); err != nil {
			return CommentRecord{}, err
		}
	}
	projectID, err := parseStoredID(project)
	if err != nil {
		return CommentRecord{}, err
	}
	c.CanEdit = actor.CanEditComment(memberAuthor)
	c.CanDelete = actor.CanDeleteComment(projectID, memberAuthor)
	if c.ParentID, err = socialOptionalID(parentText); err != nil {
		return CommentRecord{}, err
	}
	if bodyJSON != nil {
		if blocks, err := doc.ParseBlocks([]byte(*bodyJSON)); err == nil {
			c.BodyJSON = blocks
		}
	}
	if c.Version, err = parseVersion(version); err != nil {
		return CommentRecord{}, err
	}
	c.CreatedAt, c.UpdatedAt = timestamp.Millis(createdAt), timestamp.Millis(updatedAt)
	return c, nil
}

// socialOptionalID is parse_id of a nullable stored id.
func socialOptionalID(value *string) (*id.ID, error) {
	if value == nil {
		return nil, nil
	}
	parsed, err := parseStoredID(*value)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// socialContainsID: the stored id text is one of ids (compared as strings).
func socialContainsID(ids []id.ID, text string) bool {
	for _, value := range ids {
		if value.String() == text {
			return true
		}
	}
	return false
}

// socialLimit is limit.clamp(1, 100).
func socialLimit(limit int) int { return min(max(limit, 1), 100) }

// millisText is a cursor's int64 sort value of a time.
func socialMillisText(value timestamp.Millis) string { return strconv.FormatInt(value.Int64(), 10) }
