package chat

// files.go: the files of chat messages. The bytes go through the shared upload
// service (size limits, content sniffing, per-workspace dedup, quarantine); a chat_message_files row is a
// message's reference to a blob. A file is uploaded first, and then it is its uploader's alone; the send of the
// message attaches it. From then on it is readable by everyone who can read the conversation.

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// maxMessageFiles is the files of one message (MAX_MESSAGE_FILES).
const maxMessageFiles = 10

const (
	filesListLimit = 100
	maxDimension   = 100_000
)

const fileColumns = "id, workspace_id, message_id, file_name, mime_type, size_bytes, width, height, " +
	"EXISTS (SELECT 1 FROM attachment_blobs b WHERE b.id = chat_message_files.blob_id AND b.deleted_at IS NOT NULL) " +
	"AS deleted"

func chatFileURL(workspaceID, fileID id.ID) string {
	return "/api/v1/workspaces/" + workspaceID.String() + "/chat/files/" + fileID.String()
}

// loadFiles puts the files of each message into its record: one query for the whole list.
func loadFiles(ctx context.Context, s *Store, q db.Querier, messages []MessageRecord) error {
	ids := make([]id.ID, len(messages))
	for i, message := range messages {
		ids[i] = message.ID
	}
	rows, err := q.QueryContext(ctx, "SELECT "+fileColumns+" FROM chat_message_files WHERE message_id "+
		s.inIDs(1)+" ORDER BY created_at, id", idList(ids))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			file                   ChatFileRecord
			workspaceID, messageID id.ID
			deleted                db.Flag
		)
		if err := rows.Scan(&file.ID, &workspaceID, &messageID, &file.FileName, &file.MimeType, &file.SizeBytes,
			&file.Width, &file.Height, &deleted); err != nil {
			return err
		}
		file.URL = chatFileURL(workspaceID, file.ID)
		file.Deleted = bool(deleted)
		for i := range messages {
			if messages[i].ID == messageID {
				messages[i].Attachments = append(messages[i].Attachments, file)
				break
			}
		}
	}
	return rows.Err()
}

// attachFiles attaches uploaded files to a new message. Each must be the author's own upload in the
// conversation's workspace that no message has yet.
func attachFiles(ctx context.Context, s *Store, q db.Querier, message *MessageRecord, fileIDs []id.ID) error {
	if len(fileIDs) == 0 {
		return nil
	}
	result, err := q.ExecContext(ctx,
		"UPDATE chat_message_files SET message_id = $1, conversation_id = $2 "+
			"WHERE id "+s.inIDs(3)+" AND uploaded_by = $4 AND message_id IS NULL "+
			"AND workspace_id = (SELECT workspace_id FROM chat_conversations WHERE id = $5)",
		message.ID, message.ConversationID, idList(fileIDs), message.AuthorID, message.ConversationID)
	if err != nil {
		return err
	}
	attached, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if attached != int64(len(fileIDs)) {
		return invalid("file_ids")
	}
	return loadMessageFiles(ctx, s, q, message)
}

// copyFiles gives a forward the files of the message it copies: new rows that point at the same blobs, in the
// same order, so they are read with the access of the forward's own conversation and stay when the original
// goes. The forwarder is their uploader.
func copyFiles(ctx context.Context, s *Store, q db.Querier, source *MessageRecord, message *MessageRecord) error {
	if len(source.Attachments) == 0 {
		return nil
	}
	// New ids ascend, so `ORDER BY created_at, id` keeps the order of the original.
	for _, file := range source.Attachments {
		if _, err := q.ExecContext(ctx,
			"INSERT INTO chat_message_files (id, workspace_id, message_id, conversation_id, blob_id, "+
				"file_name, mime_type, size_bytes, width, height, uploaded_by, created_at) "+
				"SELECT $1, workspace_id, $2, $3, blob_id, file_name, mime_type, size_bytes, width, height, "+
				"$4, $5 FROM chat_message_files WHERE id = $6 AND message_id = $7",
			id.New(), message.ID, message.ConversationID, message.AuthorID, message.CreatedAt, file.ID,
			source.ID); err != nil {
			return err
		}
	}
	return loadMessageFiles(ctx, s, q, message)
}

func loadMessageFiles(ctx context.Context, s *Store, q db.Querier, message *MessageRecord) error {
	one := []MessageRecord{*message}
	if err := loadFiles(ctx, s, q, one); err != nil {
		return err
	}
	*message = one[0]
	return nil
}

// AuthorizeUpload succeeds for a member of the live workspace. Run before reading an upload body.
func (s *Store) AuthorizeUpload(ctx context.Context, workspaceID, actorID id.ID) error {
	_, err := loadActor(ctx, s.db.Pool(), workspaceID, actorID)
	return err
}

// dimension is a measure of the uploader in range, or nil.
func dimension(value *uint32) *int64 {
	if value == nil || *value < 1 || *value > maxDimension {
		return nil
	}
	v := int64(*value)
	return &v
}

// FinalizeFile turns a staged upload into a chat file that waits for its message. width and height are the
// uploader's measure of an image. The caller discards the staged upload when this fails.
func (s *Store) FinalizeFile(ctx context.Context, workspaceID, actorID id.ID, upload *files.StagedUpload, width,
	height *uint32) (ChatFileRecord, error) {
	if upload.WorkspaceID != workspaceID || upload.OwnerID != actorID {
		return ChatFileRecord{}, ErrNotFound
	}
	finalization, err := s.uploads.BeginFinalization(ctx)
	if err != nil {
		return ChatFileRecord{}, err
	}
	defer finalization.Close()
	// Checked again in the transaction; here it keeps a refused request from storing its bytes.
	if _, err := loadActor(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return ChatFileRecord{}, err
	}
	prepared, err := finalization.Prepare(ctx, upload)
	if err != nil {
		return ChatFileRecord{}, err
	}
	now, err := databaseNow(ctx, s.db)
	if err != nil {
		return ChatFileRecord{}, err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return ChatFileRecord{}, err
	}
	defer tx.Rollback()
	if _, err := loadActor(ctx, tx, workspaceID, actorID); err != nil {
		return ChatFileRecord{}, err
	}
	blob, err := finalization.FinalizeBlobInTransaction(ctx, tx, prepared, now)
	if err != nil {
		return ChatFileRecord{}, err
	}
	fileID := id.New()
	size := int64(upload.SizeBytes)
	w, h := dimension(width), dimension(height)
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO chat_message_files (id, workspace_id, blob_id, file_name, mime_type, size_bytes, "+
			"width, height, uploaded_by, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
		fileID, workspaceID, blob.ID, upload.DisplayName, upload.DetectedMediaType, size, w, h, actorID,
		now); err != nil {
		return ChatFileRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return ChatFileRecord{}, err
	}
	return ChatFileRecord{
		ID:        fileID,
		URL:       chatFileURL(workspaceID, fileID),
		FileName:  upload.DisplayName,
		MimeType:  upload.DetectedMediaType,
		SizeBytes: size,
		Width:     w,
		Height:    h,
	}, nil
}

// DownloadFile opens a chat file for actorID: its uploader while it waits for its message, then everyone who
// can read the conversation.
func (s *Store) DownloadFile(ctx context.Context, workspaceID, actorID, fileID id.ID) (*files.BlobDownload, error) {
	return s.uploads.Download(ctx, func(ctx context.Context) (files.AuthorizedAttachment, error) {
		return s.authorizedFile(ctx, workspaceID, actorID, fileID)
	})
}

// AuthorizeFile is the check of a chat file download, for a file Drive saves: ErrNotFound unless actorID may
// open it.
func (s *Store) AuthorizeFile(ctx context.Context, workspaceID, actorID, fileID id.ID) (files.AuthorizedAttachment, error) {
	return s.authorizedFile(ctx, workspaceID, actorID, fileID)
}

// authorizedFile is a chat file as actorID may open it, or ErrNotFound.
func (s *Store) authorizedFile(ctx context.Context, workspaceID, actorID, fileID id.ID) (files.AuthorizedAttachment, error) {
	var (
		found     files.AuthorizedAttachment
		deletedAt *int64
	)
	err := s.db.Pool().QueryRowContext(ctx,
		"SELECT b.storage_key, b.deleted_at, f.mime_type, f.file_name FROM chat_message_files f "+
			"JOIN attachment_blobs b ON b.id = f.blob_id AND b.workspace_id = f.workspace_id "+
			"JOIN workspaces w ON w.id = f.workspace_id AND w.deleted_at IS NULL "+
			"JOIN memberships me ON me.workspace_id = f.workspace_id AND me.user_id = $1 "+
			"LEFT JOIN chat_conversations c ON c.id = f.conversation_id "+
			"WHERE f.id = $2 AND f.workspace_id = $3 AND ( "+
			"(f.message_id IS NULL AND f.uploaded_by = me.user_id) "+
			"OR (c.kind = 'public' AND me.role <> 'guest') "+
			"OR (EXISTS (SELECT 1 FROM chat_members cm "+
			"WHERE cm.conversation_id = c.id AND cm.user_id = me.user_id) "+
			"AND "+reachableDm+"))",
		actorID, fileID, workspaceID).Scan(&found.StorageKey, &deletedAt, &found.MediaType, &found.DisplayName)
	if errors.Is(err, sql.ErrNoRows) {
		return found, ErrNotFound
	}
	found.Deleted = deletedAt != nil
	return found, err
}

// ListFiles is the messages of a conversation that have files, newest first.
func (s *Store) ListFiles(ctx context.Context, workspaceID, actorID, conversationID id.ID) ([]MessageRecord, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := loadAccess(ctx, tx, workspaceID, actorID, conversationID); err != nil {
		return nil, err
	}
	return s.queryMessages(ctx, tx, messageSelect+" WHERE m.id IN (SELECT DISTINCT message_id FROM chat_message_files "+
		"WHERE conversation_id = $1 ORDER BY message_id DESC LIMIT $2) ORDER BY m.id DESC",
		conversationID, int64(filesListLimit))
}

// databaseNow is the database clock, so all servers agree.
func databaseNow(ctx context.Context, database *db.Database) (timestamp.Millis, error) {
	query := "SELECT CAST(strftime('%s', 'now') AS INTEGER) * 1000 + " +
		"CAST(substr(strftime('%f', 'now'), 4, 3) AS INTEGER)"
	if database.Backend() == db.Postgres {
		query = "SELECT (EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT"
	}
	var millis int64
	err := database.Pool().QueryRowContext(ctx, query).Scan(&millis)
	return timestamp.Millis(millis), err
}
