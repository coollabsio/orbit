package attachments

// Drive: "Save to Drive" checks a task or comment attachment as its download does.

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// AuthorizeDownload is the check of a task or comment attachment download, for a file Drive saves
// (authorize_download): the attachment attachmentID of workspaceID, or ErrNotFound when it is not there or the
// caller may not read its task. The task and comment come from the attachment itself, as the download route's path
// names them. Other errors are database errors.
func (s *Store) AuthorizeDownload(ctx context.Context, caller Caller, workspaceID, attachmentID id.ID) (files.AuthorizedAttachment, error) {
	var taskText string
	var commentText sql.NullString
	err := s.db.Pool().QueryRowContext(ctx, "SELECT task_id, comment_id FROM attachment_references "+
		"WHERE id = $1 AND workspace_id = $2", attachmentID, workspaceID).Scan(&taskText, &commentText)
	if errors.Is(err, sql.ErrNoRows) {
		return files.AuthorizedAttachment{}, ErrNotFound
	}
	if err != nil {
		return files.AuthorizedAttachment{}, err
	}
	taskID, err := id.Parse(taskText)
	if err != nil {
		return files.AuthorizedAttachment{}, ErrInvalidRecord
	}
	var commentID *id.ID
	if commentText.Valid {
		parsed, err := id.Parse(commentText.String)
		if err != nil {
			return files.AuthorizedAttachment{}, ErrInvalidRecord
		}
		commentID = &parsed
	}
	return s.authorizedAttachment(ctx, caller, workspaceID, taskID, commentID, attachmentID)
}
