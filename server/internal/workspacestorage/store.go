// Package workspacestorage is the storage page of a workspace's settings: how many bytes of files the workspace
// stores and its largest files, and the S3 bucket a workspace
// connects for its own files. It also has the storage routes.
package workspacestorage

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/objectstorage"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

var (
	// ErrNotFound: no member of the live workspace (WorkspaceError::NotFound).
	ErrNotFound = errors.New("workspace resource was not found")
	// ErrForbidden: the member's role does not permit the action (WorkspaceError::Forbidden).
	ErrForbidden = errors.New("workspace action is not permitted")
	// ErrConflict is WorkspaceError::Conflict.
	ErrConflict = errors.New("workspace operation conflicts with current state")
)

// MaxLargestFiles is how many files one page of Storage.LargestFiles lists at most.
const MaxLargestFiles = 500

// Storage is how many bytes of files a workspace stores, and its quota (WorkspaceStorage).
type Storage struct {
	// Each stored file once, however often it is attached.
	UsedBytes uint64 `json:"used_bytes"`
	// nil is unlimited.
	QuotaBytes *uint64 `json:"quota_bytes"`
	// One page of the files that use the most storage, largest first. Empty unless the caller may update the
	// workspace.
	LargestFiles []StorageFile `json:"largest_files"`
	// How many files the workspace stores; 0 unless the caller may update the workspace.
	FileCount uint64 `json:"file_count"`
}

// StorageFile is one stored file (blob) of a workspace.
type StorageFile struct {
	ID       id.ID  `json:"id"`
	ByteSize uint64 `json:"byte_size"`
	// nil when the file is only used in private places, or no longer used.
	Name *string `json:"name"`
	// Where the file is attached; empty when nothing uses it any more.
	Uses []StorageFileUse `json:"uses"`
}

type StorageFileUse struct {
	Kind StorageFileUseKind `json:"kind"`
	// The task title, page title or channel name; nil for emoji, stickers and private places.
	Title *string `json:"title"`
}

type StorageFileUseKind string

const (
	UseTask    StorageFileUseKind = "task"
	UsePage    StorageFileUseKind = "page"
	UseChannel StorageFileUseKind = "channel"
	UseEmoji   StorageFileUseKind = "emoji"
	UseSticker StorageFileUseKind = "sticker"
	// A personal page, a private channel, a direct message or an unsent chat upload. Its names stay hidden.
	UsePrivate StorageFileUseKind = "private"
	// A Drive file. Its name stays hidden, and the file is deleted in Drive (an admin cannot delete it here).
	UseDrive StorageFileUseKind = "drive"
)

// largestFileUses is every use of the largest blobs of workspace $1, largest blob first. Names in private places
// are NULL.
const largestFileUses = "SELECT b.id AS blob_id, b.byte_size, u.kind, u.file_name, u.title " +
	"FROM attachment_blobs b LEFT JOIN ( " +
	"SELECT r.blob_id, 'task' AS kind, r.display_name AS file_name, t.title AS title " +
	"FROM attachment_references r JOIN tasks t ON t.id = r.task_id WHERE r.workspace_id = $1 " +
	"UNION ALL SELECT f.blob_id, CASE WHEN p.owner_id IS NULL THEN 'page' ELSE 'private' END, " +
	"CASE WHEN p.owner_id IS NULL THEN f.file_name END, CASE WHEN p.owner_id IS NULL THEN p.title END " +
	"FROM page_files f JOIN pages p ON p.id = f.page_id WHERE f.workspace_id = $1 " +
	"UNION ALL SELECT f.blob_id, CASE WHEN c.kind = 'public' THEN 'channel' ELSE 'private' END, " +
	"CASE WHEN c.kind = 'public' THEN f.file_name END, CASE WHEN c.kind = 'public' THEN c.name END " +
	"FROM chat_message_files f LEFT JOIN chat_conversations c ON c.id = f.conversation_id " +
	"WHERE f.workspace_id = $1 " +
	"UNION ALL SELECT blob_id, 'emoji', name, NULL FROM custom_emoji WHERE workspace_id = $1 AND blob_id IS NOT NULL " +
	"UNION ALL SELECT blob_id, 'sticker', name, NULL FROM custom_stickers WHERE workspace_id = $1 AND blob_id IS NOT NULL " +
	"UNION ALL SELECT blob_id, 'drive', NULL, NULL FROM drive_items WHERE workspace_id = $1 AND blob_id IS NOT NULL " +
	") u ON u.blob_id = b.id " +
	"WHERE b.id IN (SELECT id FROM attachment_blobs WHERE workspace_id = $1 AND deleted_at IS NULL " +
	"ORDER BY byte_size DESC, id LIMIT $2 OFFSET $3) " +
	"ORDER BY b.byte_size DESC, b.id, u.kind, u.title, u.file_name"

// Store reads and changes a workspace's storage.
type Store struct {
	db      *db.Database
	uploads *files.UploadService
}

func NewStore(database *db.Database, uploads *files.UploadService) *Store {
	return &Store{db: database, uploads: uploads}
}

// member is the caller's role in the live workspace, guests included (WorkspaceRepository::get).
func (s *Store) member(ctx context.Context, workspaceID, actorID id.ID) (*policy.Actor, error) {
	actor, err := access.ChatActor(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	if actor == nil {
		return nil, ErrNotFound
	}
	return actor, nil
}

// Storage lists fileLimit of the largest files (at most MaxLargestFiles), after skipping fileOffset.
func (s *Store) Storage(ctx context.Context, workspaceID, actorID id.ID, fileLimit, fileOffset uint32) (Storage, error) {
	actor, err := s.member(ctx, workspaceID, actorID)
	if err != nil {
		return Storage{}, err
	}
	if actor.IsGuest() {
		return Storage{}, ErrNotFound
	}
	var used, quota, count int64
	if err := s.db.Pool().QueryRowContext(ctx, "SELECT ("+files.WorkspaceStorageUsed+") AS used, "+
		"workspace_storage_quota_bytes AS quota, "+
		"(SELECT COUNT(*) FROM attachment_blobs WHERE workspace_id = $1 AND deleted_at IS NULL) AS files "+
		"FROM instance_settings WHERE id = 1", workspaceID).Scan(&used, &quota, &count); err != nil {
		return Storage{}, err
	}
	storage := Storage{UsedBytes: unsigned(used), LargestFiles: []StorageFile{}}
	if quota > 0 {
		limit := uint64(quota)
		storage.QuotaBytes = &limit
	}
	if actor.Can(policy.WorkspaceUpdate) {
		if storage.LargestFiles, err = s.largestFiles(ctx, workspaceID, min(fileLimit, MaxLargestFiles), fileOffset); err != nil {
			return Storage{}, err
		}
		storage.FileCount = unsigned(count)
	}
	return storage, nil
}

func (s *Store) largestFiles(ctx context.Context, workspaceID id.ID, limit, offset uint32) ([]StorageFile, error) {
	rows, err := s.db.Pool().QueryContext(ctx, largestFileUses, workspaceID, int64(limit), int64(offset))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type blob struct {
		id   string
		file StorageFile
	}
	var blobs []blob
	for rows.Next() {
		var blobID string
		var byteSize int64
		var kind, fileName, title *string
		if err := rows.Scan(&blobID, &byteSize, &kind, &fileName, &title); err != nil {
			return nil, err
		}
		if len(blobs) == 0 || blobs[len(blobs)-1].id != blobID {
			parsed, err := id.Parse(blobID)
			if err != nil {
				return nil, ErrConflict
			}
			blobs = append(blobs, blob{id: blobID, file: StorageFile{ID: parsed, ByteSize: unsigned(byteSize),
				Uses: []StorageFileUse{}}})
		}
		if kind == nil {
			continue
		}
		file := &blobs[len(blobs)-1].file
		use := StorageFileUse{Kind: UsePrivate, Title: title}
		switch StorageFileUseKind(*kind) {
		case UseTask, UsePage, UseChannel, UseEmoji, UseSticker, UseDrive:
			use.Kind = StorageFileUseKind(*kind)
		}
		if file.Name == nil {
			file.Name = fileName
		}
		if !slices.ContainsFunc(file.Uses, func(seen StorageFileUse) bool {
			return seen.Kind == use.Kind && equalText(seen.Title, use.Title)
		}) {
			file.Uses = append(file.Uses, use)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	list := make([]StorageFile, len(blobs))
	for i, blob := range blobs {
		list[i] = blob.file
	}
	return list, nil
}

// DeleteFile deletes a stored file of the workspace for an admin (files.UploadService.DeleteBlob): the tasks,
// pages and chat messages that use it keep their reference and show "Deleted file".
func (s *Store) DeleteFile(ctx context.Context, workspaceID, actorID, fileID id.ID, requestID string) error {
	actor, err := s.member(ctx, workspaceID, actorID)
	if err != nil {
		return err
	}
	if !actor.Can(policy.WorkspaceUpdate) {
		return ErrForbidden
	}
	deleted, err := s.uploads.DeleteBlob(ctx, workspaceID, fileID)
	if err != nil {
		var databaseError *files.DatabaseError
		if errors.As(err, &databaseError) {
			return err
		}
		return ErrConflict
	}
	if !deleted {
		return ErrNotFound
	}
	now, err := databaseNow(ctx, s.db)
	if err != nil {
		return err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "storage_file.deleted",
		Outcome: audit.Success, ResourceType: "storage_file", ResourceID: &fileID, RequestID: requestID,
		Metadata: map[string]any{}, Now: now}); err != nil {
		return err
	}
	return tx.Commit()
}

// Bucket is the bucket a workspace connected.
type Bucket = objectstorage.WorkspaceStorage

// requireManager is the member who may manage the workspace's storage.
func requireManager(ctx context.Context, q db.Querier, workspaceID, userID id.ID) error {
	actor, err := access.Actor(ctx, q, workspaceID, userID)
	if err != nil {
		return err
	}
	if actor == nil {
		return ErrNotFound
	}
	if !actor.Can(policy.StorageManage) {
		return ErrForbidden
	}
	return nil
}

// Bucket is the workspace's bucket, for a member who may manage it; nil without one.
func (s *Store) Bucket(ctx context.Context, workspaceID, userID id.ID) (*Bucket, error) {
	if err := requireManager(ctx, s.db.Pool(), workspaceID, userID); err != nil {
		return nil, err
	}
	var saved Bucket
	var pathStyle, active int64
	s3 := &saved.S3
	err := s.db.Pool().QueryRowContext(ctx, "SELECT workspace_id, endpoint, region, bucket, prefix, access_key_id, "+
		"secret_access_key, path_style, active FROM workspace_storage WHERE workspace_id = $1", workspaceID).
		Scan(&saved.WorkspaceID, &s3.Endpoint, &s3.Region, &s3.Bucket, &s3.Prefix, &s3.AccessKeyID,
			&s3.SecretAccessKey, &pathStyle, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s3.PathStyle, saved.Active = pathStyle == 1, active == 1
	return &saved, nil
}

// SaveBucket saves the bucket and makes it the workspace's storage. The caller has checked that Orbit can write
// to it. s3.SecretAccessKey is encrypted under the app key.
func (s *Store) SaveBucket(ctx context.Context, workspaceID, userID id.ID, s3 *objectstorage.S3Settings,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := requireManager(ctx, tx, workspaceID, userID); err != nil {
		return err
	}
	pathStyle := int64(0)
	if s3.PathStyle {
		pathStyle = 1
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_storage (workspace_id, endpoint, region, bucket, prefix, access_key_id, "+
		"secret_access_key, path_style, active, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 1, $9) "+
		"ON CONFLICT (workspace_id) DO UPDATE SET endpoint = excluded.endpoint, region = excluded.region, "+
		"bucket = excluded.bucket, prefix = excluded.prefix, access_key_id = excluded.access_key_id, "+
		"secret_access_key = excluded.secret_access_key, path_style = excluded.path_style, active = 1, "+
		"updated_at = excluded.updated_at",
		workspaceID, s3.Endpoint, s3.Region, s3.Bucket, s3.Prefix, s3.AccessKeyID, s3.SecretAccessKey, pathStyle,
		now); err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &userID, Action: "workspace.storage_updated",
		Outcome: audit.Success, ResourceType: "workspace", ResourceID: &workspaceID, RequestID: requestID,
		Metadata: map[string]any{"endpoint": s3.Endpoint, "bucket": s3.Bucket, "prefix": s3.Prefix}, Now: now}); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveBucket stops using the bucket: new files go to the installation's storage and the files in the bucket
// move back (the mover then drops it). Nothing to do without a bucket.
func (s *Store) RemoveBucket(ctx context.Context, workspaceID, userID id.ID, requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := requireManager(ctx, tx, workspaceID, userID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "UPDATE workspace_storage SET active = 0, updated_at = $1 "+
		"WHERE workspace_id = $2 AND active = 1", now, workspaceID)
	if err != nil {
		return err
	}
	if removed, err := result.RowsAffected(); err != nil {
		return err
	} else if removed > 0 {
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &userID, Action: "workspace.storage_removed",
			Outcome: audit.Success, ResourceType: "workspace", ResourceID: &workspaceID, RequestID: requestID,
			Metadata: map[string]any{}, Now: now}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func unsigned(value int64) uint64 {
	if value < 0 {
		return 0
	}
	return uint64(value)
}

func equalText(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// databaseNow is the database clock (Database::database_now).
func databaseNow(ctx context.Context, database *db.Database) (timestamp.Millis, error) {
	query := "SELECT CAST(strftime('%s', 'now') AS INTEGER) * 1000 + CAST(substr(strftime('%f', 'now'), 4, 3) AS INTEGER)"
	if database.Backend() == db.Postgres {
		query = "SELECT (EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT"
	}
	var millis int64
	err := database.Pool().QueryRowContext(ctx, query).Scan(&millis)
	return timestamp.Millis(millis), err
}
