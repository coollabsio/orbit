// Package attachments is the files of tasks and comments and
// the icon images of projects. The bytes go through
// files.UploadService; this package checks who may add, list, read and delete them.
package attachments

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

const dayMillis int64 = 24 * 60 * 60 * 1000

var (
	// ErrNotFound: the task, comment or attachment is not there, or the caller may not see it.
	ErrNotFound = errors.New("attachment target is unavailable")
	// ErrForbidden: the comment belongs to another member.
	ErrForbidden     = errors.New("the comment belongs to another member")
	ErrInvalidCursor = errors.New("attachment cursor is invalid")
	ErrInvalidRecord = errors.New("attachment repository contains an invalid record")
)

// Record is an attachment as the API shows it (AttachmentRecord, CreatedAttachment).
type Record struct {
	ID          id.ID            `json:"id"`
	WorkspaceID id.ID            `json:"workspace_id"`
	TaskID      id.ID            `json:"task_id"`
	CommentID   *id.ID           `json:"comment_id"`
	OwnerID     id.ID            `json:"owner_id"`
	DisplayName string           `json:"display_name"`
	MediaType   string           `json:"media_type"`
	ByteSize    uint64           `json:"byte_size"`
	CreatedAt   timestamp.Millis `json:"created_at"`
	// An admin deleted the stored file: show "Deleted file"; its download is a "Deleted file" image (410).
	Deleted bool `json:"deleted"`
}

// Page is one page of a task's or comment's attachments (AttachmentPage).
type Page struct {
	Items      []Record `json:"items"`
	NextCursor *string  `json:"next_cursor"`
}

type cursor struct {
	Version   uint8  `json:"version"`
	Scope     string `json:"scope"`
	CreatedAt int64  `json:"created_at"`
	ID        string `json:"id"`
}

// Caller is who reads or changes attachments: a signed-in session (which must stay live), or a member acting
// through an API token that the token layer already checked (AttachmentCaller).
type Caller struct {
	trashImport *id.ID
	session     *session.Session
	member      id.ID
}

func SessionCaller(s *session.Session) Caller { return Caller{session: s} }

func MemberCaller(userID id.ID) Caller { return Caller{member: userID} }

func (c Caller) userID() id.ID {
	if c.session != nil {
		return c.session.User.ID
	}
	return c.member
}

// Store is AttachmentRepository.
type Store struct {
	trashImport *id.ID
	db          *db.Database
	uploads     *files.UploadService
}

func NewStore(database *db.Database, uploads *files.UploadService) *Store {
	return &Store{db: database, uploads: uploads}
}

// Uploads is the upload service the store finalizes with.
func (s *Store) Uploads() *files.UploadService { return s.uploads }

// AuthorizeTask is ErrNotFound unless the caller may attach to the task.
func (s *Store) AuthorizeTask(ctx context.Context, caller Caller, workspaceID, taskID id.ID) error {
	now, err := databaseNow(ctx, s.db.Backend(), s.db.Pool())
	if err != nil {
		return err
	}
	allowed, err := taskAccess(ctx, s.db.Pool(), caller, workspaceID, taskID, now)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrNotFound
	}
	return nil
}

// RequireComment is AuthorizeTask, and the comment is on the task.
func (s *Store) RequireComment(ctx context.Context, caller Caller, workspaceID, taskID, commentID id.ID) error {
	if err := s.AuthorizeTask(ctx, caller, workspaceID, taskID); err != nil {
		return err
	}
	return commentExists(ctx, s.db.Pool(), workspaceID, taskID, commentID)
}

// RequireCommentEditor is RequireComment for a caller who is about to change the comment's attachments. It runs
// before the upload body is read; Finalize checks again in its transaction.
func (s *Store) RequireCommentEditor(ctx context.Context, caller Caller, workspaceID, taskID, commentID id.ID) error {
	if err := s.AuthorizeTask(ctx, caller, workspaceID, taskID); err != nil {
		return err
	}
	return requireCommentEditor(ctx, s.db.Pool(), caller, workspaceID, taskID, commentID)
}

const attachmentColumns = "SELECT id, workspace_id, task_id, comment_id, owner_id, display_name, media_type, " +
	"byte_size, created_at, EXISTS (SELECT 1 FROM attachment_blobs b " +
	"WHERE b.id = attachment_references.blob_id AND b.deleted_at IS NOT NULL) AS deleted " +
	"FROM attachment_references WHERE workspace_id = $1 AND task_id = $2 " +
	"AND comment_id IS NOT DISTINCT FROM $3 AND inline = 0 "

// List is one page of the attachments of the task (commentID nil) or of a comment, oldest first; inline files are
// left out.
func (s *Store) List(ctx context.Context, caller Caller, workspaceID, taskID id.ID, commentID *id.ID, encoded *string,
	limit uint64) (Page, error) {
	scope := attachmentScope(workspaceID, taskID, commentID)
	var after *cursor
	if encoded != nil {
		decoded, err := decodeCursor(*encoded, scope)
		if err != nil {
			return Page{}, err
		}
		after = &decoded
	}
	limit = min(max(limit, 1), 100)
	now, err := databaseNow(ctx, s.db.Backend(), s.db.Pool())
	if err != nil {
		return Page{}, err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Page{}, err
	}
	defer tx.Rollback()
	allowed, err := taskAccess(ctx, tx, caller, workspaceID, taskID, now)
	if err != nil {
		return Page{}, err
	}
	if !allowed {
		return Page{}, ErrNotFound
	}
	if commentID != nil {
		if err := commentExists(ctx, tx, workspaceID, taskID, *commentID); err != nil {
			return Page{}, err
		}
	}
	fetch := int64(limit + 1)
	var rows *sql.Rows
	if after != nil {
		rows, err = tx.QueryContext(ctx, attachmentColumns+
			"AND (created_at > $4 OR (created_at = $5 AND id > $6)) ORDER BY created_at, id LIMIT $7",
			workspaceID, taskID, commentID, after.CreatedAt, after.CreatedAt, after.ID, fetch)
	} else {
		rows, err = tx.QueryContext(ctx, attachmentColumns+"ORDER BY created_at, id LIMIT $4",
			workspaceID, taskID, commentID, fetch)
	}
	if err != nil {
		return Page{}, err
	}
	items := []Record{}
	for rows.Next() {
		var record Record
		var byteSize int64
		var deleted db.Flag
		if err := rows.Scan(&record.ID, &record.WorkspaceID, &record.TaskID, &record.CommentID, &record.OwnerID,
			&record.DisplayName, &record.MediaType, &byteSize, &record.CreatedAt, &deleted); err != nil {
			rows.Close()
			return Page{}, err
		}
		if byteSize < 0 {
			rows.Close()
			return Page{}, ErrInvalidRecord
		}
		record.ByteSize, record.Deleted = uint64(byteSize), bool(deleted)
		items = append(items, record)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Page{}, err
	}
	if err := tx.Commit(); err != nil {
		return Page{}, err
	}
	page := Page{Items: items}
	if uint64(len(items)) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		next := encodeCursor(cursor{Version: 1, Scope: scope, CreatedAt: last.CreatedAt.Int64(), ID: last.ID.String()})
		page.NextCursor = &next
	}
	return page, nil
}

// Delete removes an attachment of the task (commentID nil) or of a comment. A blob that nothing references any
// more is quarantined for a day before reconcile deletes it.
func (s *Store) Delete(ctx context.Context, caller Caller, workspaceID, taskID id.ID, commentID *id.ID,
	attachmentID id.ID, requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	allowed, err := taskAccess(ctx, tx, caller, workspaceID, taskID, now)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrNotFound
	}
	if commentID != nil {
		if err := requireCommentEditor(ctx, tx, caller, workspaceID, taskID, *commentID); err != nil {
			return err
		}
	}
	var blobID string
	err = tx.QueryRowContext(ctx, "SELECT blob_id FROM attachment_references WHERE id = $1 AND workspace_id = $2 "+
		"AND task_id = $3 AND comment_id IS NOT DISTINCT FROM $4", attachmentID, workspaceID, taskID, commentID).
		Scan(&blobID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM attachment_references WHERE id = $1", attachmentID); err != nil {
		return err
	}
	greatest := "MAX"
	if s.db.Backend() == db.Postgres {
		greatest = "GREATEST"
	}
	if _, err := tx.ExecContext(ctx, "UPDATE attachment_blobs SET quarantine_until = "+greatest+"(quarantine_until, $1) "+
		"WHERE id = $2 AND NOT EXISTS (SELECT 1 FROM attachment_references WHERE blob_id = $3) "+
		"AND NOT EXISTS (SELECT 1 FROM page_files WHERE blob_id = $4) "+
		"AND NOT EXISTS (SELECT 1 FROM chat_message_files WHERE blob_id = $5) "+
		"AND NOT EXISTS (SELECT 1 FROM mail_receipts WHERE blob_id = $6) "+
		"AND NOT EXISTS (SELECT 1 FROM mail_file_links WHERE blob_id = $7) "+
		"AND NOT EXISTS (SELECT 1 FROM mail_draft_files WHERE blob_id = $8)",
		now.Int64()+dayMillis, blobID, blobID, blobID, blobID, blobID, blobID, blobID); err != nil {
		return err
	}
	userID := caller.userID()
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &userID, Action: "attachment.deleted",
		Outcome: audit.Success, ResourceType: "attachment", ResourceID: &attachmentID, RequestID: requestID,
		Metadata: map[string]any{"task_id": taskID, "comment_id": commentID}, Now: now}); err != nil {
		return err
	}
	return tx.Commit()
}

// Download is the attachment's bytes (or the "Deleted file" image) after the caller's access is checked.
func (s *Store) Download(ctx context.Context, caller Caller, workspaceID, taskID id.ID, commentID *id.ID,
	attachmentID id.ID) (*files.BlobDownload, error) {
	return s.uploads.Download(ctx, func(ctx context.Context) (files.AuthorizedAttachment, error) {
		attachment, err := s.authorizedAttachment(ctx, caller, workspaceID, taskID, commentID, attachmentID)
		switch {
		case err == nil:
			return attachment, nil
		case errors.Is(err, ErrNotFound), errors.Is(err, ErrForbidden), errors.Is(err, ErrInvalidCursor),
			errors.Is(err, ErrInvalidRecord):
			return attachment, files.ErrUnauthorized
		}
		return attachment, &files.DatabaseError{Err: err}
	})
}

func (s *Store) authorizedAttachment(ctx context.Context, caller Caller, workspaceID, taskID id.ID,
	commentID *id.ID, attachmentID id.ID) (files.AuthorizedAttachment, error) {
	var attachment files.AuthorizedAttachment
	if err := s.AuthorizeTask(ctx, caller, workspaceID, taskID); err != nil {
		return attachment, err
	}
	var deletedAt sql.NullInt64
	err := s.db.Pool().QueryRowContext(ctx, "SELECT attachment_blobs.storage_key, attachment_blobs.deleted_at, "+
		"attachment_references.media_type, attachment_references.display_name FROM attachment_references "+
		"JOIN attachment_blobs ON attachment_blobs.id = attachment_references.blob_id "+
		"AND attachment_blobs.workspace_id = attachment_references.workspace_id "+
		"WHERE attachment_references.id = $1 AND attachment_references.workspace_id = $2 "+
		"AND attachment_references.task_id = $3 AND attachment_references.comment_id IS NOT DISTINCT FROM $4",
		attachmentID, workspaceID, taskID, commentID).
		Scan(&attachment.StorageKey, &deletedAt, &attachment.MediaType, &attachment.DisplayName)
	if errors.Is(err, sql.ErrNoRows) {
		return attachment, ErrNotFound
	}
	attachment.Deleted = deletedAt.Valid
	return attachment, err
}

// Finalize makes a staged upload an attachment of the task or comment; inline files belong to the text
// (description or comment) and are left out of the attachment lists.
func (s *Store) Finalize(ctx context.Context, caller Caller, workspaceID, taskID id.ID, commentID *id.ID, inline bool,
	upload *files.StagedUpload) (Record, error) {
	record, _, err := s.finalize(ctx, caller, workspaceID, taskID, commentID, false, inline, "", upload)
	return record, err
}

// FinalizeAttachmentComment makes a staged upload the attachment of a new comment without text.
func (s *Store) FinalizeAttachmentComment(ctx context.Context, caller Caller, workspaceID, taskID id.ID,
	requestID string, upload *files.StagedUpload) (Record, *CommentRecord, error) {
	return s.finalize(ctx, caller, workspaceID, taskID, nil, true, false, requestID, upload)
}

func (s *Store) finalize(ctx context.Context, caller Caller, workspaceID, taskID id.ID, commentID *id.ID,
	createComment, inline bool, requestID string, upload *files.StagedUpload) (Record, *CommentRecord, error) {
	if upload.WorkspaceID != workspaceID || upload.OwnerID != caller.userID() {
		return Record{}, nil, ErrNotFound
	}
	finalization, err := s.uploads.BeginFinalization(ctx)
	if err != nil {
		return Record{}, nil, err
	}
	defer finalization.Close()
	// Checked again in the transaction; here it keeps a refused request from storing its bytes.
	checkedAt, err := databaseNow(ctx, s.db.Backend(), s.db.Pool())
	if err != nil {
		return Record{}, nil, err
	}
	allowed, err := taskAccess(ctx, s.db.Pool(), caller, workspaceID, taskID, checkedAt)
	if err != nil {
		return Record{}, nil, err
	}
	if !allowed {
		return Record{}, nil, ErrNotFound
	}
	prepared, err := finalization.Prepare(ctx, upload)
	if err != nil {
		return Record{}, nil, err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Record{}, nil, err
	}
	defer tx.Rollback()
	now, err := databaseNow(ctx, s.db.Backend(), tx)
	if err != nil {
		return Record{}, nil, err
	}
	if allowed, err = taskAccess(ctx, tx, caller, workspaceID, taskID, now); err != nil {
		return Record{}, nil, err
	}
	if !allowed {
		return Record{}, nil, ErrNotFound
	}
	if commentID != nil {
		if err := requireCommentEditor(ctx, tx, caller, workspaceID, taskID, *commentID); err != nil {
			return Record{}, nil, err
		}
	}
	userID := caller.userID()
	var comment *CommentRecord
	if createComment {
		commentID := id.New()
		if _, err := tx.ExecContext(ctx, "INSERT INTO task_comments (id, workspace_id, task_id, author_id, parent_id, body, "+
			"version, created_at, updated_at) VALUES ($1, $2, $3, $4, NULL, '', 0, $5, $6)",
			commentID, workspaceID, taskID, userID, now, now); err != nil {
			return Record{}, nil, err
		}
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &userID, Action: "comment.created",
			Outcome: audit.Success, ResourceType: "comment", ResourceID: &commentID, RequestID: requestID,
			Metadata: map[string]any{}, Now: now}); err != nil {
			return Record{}, nil, err
		}
		comment = &CommentRecord{ID: commentID, WorkspaceID: workspaceID, TaskID: taskID, AuthorID: userID,
			Body: "", CanEdit: true, CanDelete: true, Version: 0, CreatedAt: now, UpdatedAt: now}
	}
	target := commentID
	if comment != nil {
		target = &comment.ID
	}
	reference := files.NewAttachmentReferenceFor(taskID, target)
	reference.Inline = inline
	finalized, err := finalization.FinalizeInTransaction(ctx, tx, prepared, reference, now)
	if err != nil {
		return Record{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return Record{}, nil, err
	}
	return Record{ID: finalized.ReferenceID, WorkspaceID: workspaceID, TaskID: taskID, CommentID: target,
		OwnerID: userID, DisplayName: upload.DisplayName, MediaType: upload.DetectedMediaType,
		ByteSize: upload.SizeBytes, CreatedAt: finalized.CreatedAt}, comment, nil
}

// CommentRecord is the comment that an attachment-only comment creates, in the shape of the tasks package's
// comment (external_id is never serialized).
type CommentRecord struct {
	ID                       id.ID            `json:"id"`
	WorkspaceID              id.ID            `json:"workspace_id"`
	TaskID                   id.ID            `json:"task_id"`
	AuthorID                 id.ID            `json:"author_id"`
	AuthorServiceAccountID   *id.ID           `json:"author_service_account_id"`
	AuthorServiceAccountName *string          `json:"author_service_account_name"`
	ParentID                 *id.ID           `json:"parent_id"`
	Body                     string           `json:"body"`
	BodyJSON                 []any            `json:"body_json"`
	CanEdit                  bool             `json:"can_edit"`
	CanDelete                bool             `json:"can_delete"`
	Version                  uint64           `json:"version"`
	CreatedAt                timestamp.Millis `json:"created_at"`
	UpdatedAt                timestamp.Millis `json:"updated_at"`
}

// taskAccess: the caller is a non-guest member of the live workspace who sees the live task's live project; a
// session must still be live and its user not suspended.
func taskAccess(ctx context.Context, q db.Querier, caller Caller, workspaceID, taskID id.ID,
	now timestamp.Millis) (bool, error) {
	if caller.session == nil && caller.trashImport != nil {
		_, err := access.RequireTrashImport(ctx, q, workspaceID, taskID, caller.member, *caller.trashImport)
		return err == nil, err
	}
	if caller.session == nil {
		return memberMayAttach(ctx, q, workspaceID, taskID, caller.member)
	}
	var count int64
	err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions JOIN users ON users.id = sessions.user_id "+
		"JOIN memberships ON memberships.user_id = users.id AND memberships.workspace_id = $1 "+
		"AND memberships.role <> 'guest' "+
		"JOIN tasks ON tasks.workspace_id = memberships.workspace_id AND tasks.id = $2 "+
		"JOIN projects ON projects.id = tasks.project_id "+
		"JOIN workspaces ON workspaces.id = tasks.workspace_id "+
		"WHERE sessions.id = $3 AND sessions.user_id = $4 AND sessions.revoked_at IS NULL "+
		"AND sessions.idle_expires_at > $5 AND sessions.absolute_expires_at > $6 "+
		"AND users.suspended_at IS NULL AND tasks.deleted_at IS NULL "+
		"AND projects.deleted_at IS NULL AND workspaces.deleted_at IS NULL AND "+
		access.UserSeesProjectSQL("tasks.project_id", "users.id"),
		workspaceID, taskID, caller.session.ID, caller.session.User.ID, now, now).Scan(&count)
	return count == 1, err
}

// memberMayAttach: actorID is an active non-guest member who sees the task's live project.
func memberMayAttach(ctx context.Context, q db.Querier, workspaceID, taskID, actorID id.ID) (bool, error) {
	var allowed db.Flag
	err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM memberships JOIN users ON users.id = memberships.user_id "+
		"JOIN tasks ON tasks.workspace_id = memberships.workspace_id AND tasks.id = $1 "+
		"JOIN projects ON projects.id = tasks.project_id "+
		"JOIN workspaces ON workspaces.id = tasks.workspace_id "+
		"WHERE memberships.workspace_id = $2 AND memberships.user_id = $3 "+
		"AND memberships.role <> 'guest' "+
		"AND users.suspended_at IS NULL AND tasks.deleted_at IS NULL "+
		"AND projects.deleted_at IS NULL AND workspaces.deleted_at IS NULL AND "+
		access.UserSeesProjectSQL("tasks.project_id", "users.id")+")",
		taskID, workspaceID, actorID).Scan(&allowed)
	return bool(allowed), err
}

func commentExists(ctx context.Context, q db.Querier, workspaceID, taskID, commentID id.ID) error {
	var count int64
	if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_comments WHERE id = $1 AND workspace_id = $2 AND task_id = $3",
		commentID, workspaceID, taskID).Scan(&count); err != nil {
		return err
	}
	if count != 1 {
		return ErrNotFound
	}
	return nil
}

// requireCommentEditor: a comment's attachments are part of the comment, so adding or removing one follows the
// comment's edit rule. Reading them stays open to every member.
func requireCommentEditor(ctx context.Context, q db.Querier, caller Caller, workspaceID, taskID, commentID id.ID) error {
	actor, err := access.Actor(ctx, q, workspaceID, caller.userID())
	if err != nil {
		return err
	}
	if actor == nil {
		return ErrNotFound
	}
	var authorID string
	var serviceAccount *string
	err = q.QueryRowContext(ctx, "SELECT author_id, author_service_account_id FROM task_comments "+
		"WHERE id = $1 AND workspace_id = $2 AND task_id = $3", commentID, workspaceID, taskID).
		Scan(&authorID, &serviceAccount)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	author, err := id.Parse(authorID)
	if err != nil {
		return ErrInvalidRecord
	}
	var personal *id.ID
	if serviceAccount == nil {
		personal = &author
	}
	if !actor.CanEditComment(personal) {
		return ErrForbidden
	}
	return nil
}

func attachmentScope(workspaceID, taskID id.ID, commentID *id.ID) string {
	target := "task"
	if commentID != nil {
		target = commentID.String()
	}
	return workspaceID.String() + ":" + taskID.String() + ":" + target
}

// decodeCursor reads the hex JSON cursor of the scope. Every field is required, none may be
// null, and no other field may be there.
func decodeCursor(encoded, scope string) (cursor, error) {
	if len(encoded)%2 != 0 || len(encoded) > 8192 {
		return cursor{}, ErrInvalidCursor
	}
	raw, err := hex.DecodeString(encoded)
	if err != nil {
		return cursor{}, ErrInvalidCursor
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) != 4 {
		return cursor{}, ErrInvalidCursor
	}
	for _, name := range []string{"version", "scope", "created_at", "id"} {
		if value, ok := fields[name]; !ok || string(value) == "null" {
			return cursor{}, ErrInvalidCursor
		}
	}
	var decoded cursor
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return cursor{}, ErrInvalidCursor
	}
	if decoded.Version != 1 || decoded.Scope != scope {
		return cursor{}, ErrInvalidCursor
	}
	if _, err := id.Parse(decoded.ID); err != nil {
		return cursor{}, ErrInvalidCursor
	}
	return decoded, nil
}

func encodeCursor(c cursor) string {
	encoded, err := jsonx.Marshal(c)
	if err != nil {
		panic(fmt.Sprintf("attachment cursor: %v", err))
	}
	return hex.EncodeToString(encoded)
}

// databaseNow is the database clock (Database::database_now), so all servers agree.
func databaseNow(ctx context.Context, backend db.Backend, q db.Querier) (timestamp.Millis, error) {
	query := "SELECT CAST(strftime('%s', 'now') AS INTEGER) * 1000 + CAST(substr(strftime('%f', 'now'), 4, 3) AS INTEGER)"
	if backend == db.Postgres {
		query = "SELECT (EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT"
	}
	var millis int64
	err := q.QueryRowContext(ctx, query).Scan(&millis)
	return timestamp.Millis(millis), err
}
