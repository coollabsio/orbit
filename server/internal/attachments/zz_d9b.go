package attachments

// D9b: the two functions that the task importers call.

import (
	"bytes"
	"context"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// TaskFile is a task's own file with its content hash, so an importer that retries a task finds the files it
// already attached.
type TaskFile struct {
	ID       id.ID
	SHA256   string
	ByteSize int64
}

// ForTrashImport restricts CreateFromBytes to task items in a running full import.
func (s *Store) ForTrashImport(importID id.ID) *Store {
	copy := *s
	copy.trashImport = &importID
	return &copy
}

// CreateFromBytes is create_from_bytes: attaches bytes the server already holds (a file an importer downloaded)
// to a task as actorID. It goes through the same staging as an HTTP upload (size limit, file-name validation,
// content sniffing, blob dedup); the actor must be an active non-guest member and the task and its project live.
func (s *Store) CreateFromBytes(ctx context.Context, workspaceID, taskID, actorID id.ID, fileName string,
	data []byte) (Record, error) {
	upload, err := s.uploads.Stage(ctx, workspaceID, actorID, fileName, bytes.NewReader(data))
	if err != nil {
		return Record{}, err
	}
	caller := MemberCaller(actorID)
	caller.trashImport = s.trashImport
	record, _, err := s.finalize(ctx, caller, workspaceID, taskID, nil, false, false, "", upload)
	if err != nil {
		_ = s.uploads.Discard(ctx, upload)
	}
	return record, err
}

// TaskFiles is task_files: the task's own attachments (not comment or inline files) with their content hash.
func (s *Store) TaskFiles(ctx context.Context, workspaceID, taskID id.ID) ([]TaskFile, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT attachment_references.id, attachment_blobs.sha256, "+
		"attachment_blobs.byte_size FROM attachment_references "+
		"JOIN attachment_blobs ON attachment_blobs.id = attachment_references.blob_id "+
		"WHERE attachment_references.workspace_id = $1 AND attachment_references.task_id = $2 "+
		"AND attachment_references.comment_id IS NULL AND attachment_references.inline = 0", workspaceID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []TaskFile
	for rows.Next() {
		var (
			raw  string
			file TaskFile
		)
		if err := rows.Scan(&raw, &file.SHA256, &file.ByteSize); err != nil {
			return nil, err
		}
		if file.ID, err = id.Parse(raw); err != nil {
			continue
		}
		files = append(files, file)
	}
	return files, rows.Err()
}
