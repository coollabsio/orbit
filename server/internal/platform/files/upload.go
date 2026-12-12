package files

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	hourMillis       int64 = 60 * 60 * 1000
	quarantineMillis       = 24 * hourMillis
)

// shrinking lets uploads shrink at most two images at a time: each decoded image can take hundreds of MB.
var shrinking = make(chan struct{}, 2)

// BlobReferenceCount counts the references to one blob (bind its id twice): task/comment attachments, docs page
// files, chat files, profile pictures, project icons, custom emoji, stickers, received mail, the files of outgoing
// mail and Drive files. The second parameter is used for all of the newer tables.
const BlobReferenceCount = "SELECT (SELECT COUNT(*) FROM attachment_references WHERE blob_id = $1) " +
	"+ (SELECT COUNT(*) FROM page_files WHERE blob_id = $2) " +
	"+ (SELECT COUNT(*) FROM chat_message_files WHERE blob_id = $2) " +
	"+ (SELECT COUNT(*) FROM user_avatars WHERE blob_id = $2) " +
	"+ (SELECT COUNT(*) FROM project_icons WHERE blob_id = $2) " +
	"+ (SELECT COUNT(*) FROM custom_emoji WHERE blob_id = $2) " +
	"+ (SELECT COUNT(*) FROM custom_stickers WHERE blob_id = $2) " +
	"+ (SELECT COUNT(*) FROM mail_receipts WHERE blob_id = $2) " +
	"+ (SELECT COUNT(*) FROM mail_file_links WHERE blob_id = $2) " +
	"+ (SELECT COUNT(*) FROM mail_draft_files WHERE blob_id = $2) " +
	"+ (SELECT COUNT(*) FROM drive_items WHERE blob_id = $2)"

// blobReferenceTables is every table that references blobs by `blob_id`.
var blobReferenceTables = [...]string{
	"attachment_references", "page_files", "chat_message_files", "user_avatars", "project_icons",
	"custom_emoji", "custom_stickers", "mail_receipts", "mail_file_links", "mail_draft_files", "drive_items",
}

// InlineImageTypes are raster image types that are served inline. Video, audio and plain text are inline too
// (servesInline). SVG, HTML and PDF stay attachments: a same-origin viewer could run their content.
var InlineImageTypes = [...]string{"image/jpeg", "image/png", "image/gif", "image/webp", "image/avif"}

// WorkspaceStorageUsed is the bytes of files a workspace stores: each blob once, however many references it has.
// A blob stops counting when reconcile deletes it, a day after its last reference went, or at once when an admin
// deletes it (DeleteBlob).
const WorkspaceStorageUsed = "SELECT CAST(COALESCE(SUM(byte_size), 0) AS BIGINT) FROM attachment_blobs WHERE workspace_id = $1 AND deleted_at IS NULL"

// deletedFileSVG is served (with status 410) in place of a blob an admin deleted, so an image of it, or a link to
// it, says so.
const deletedFileSVG = `<svg xmlns="http://www.w3.org/2000/svg" width="320" height="80" viewBox="0 0 320 80">` +
	`<rect x="0.5" y="0.5" width="319" height="79" rx="8" fill="#8881" stroke="#8886"/>` +
	`<text x="160" y="46" text-anchor="middle" font-family="system-ui,sans-serif" font-size="15" fill="#888">` +
	"Deleted file</text></svg>"

type UploadLimits struct {
	maxFileBytes    uint64
	maxRequestBytes uint64
}

var (
	ErrUploadLimitsZero          = errors.New("upload limits must be greater than zero")
	ErrUploadFileExceedsRequest  = errors.New("the per-file limit must not exceed the per-request limit")
	ErrUploadLimitsPlatformBound = errors.New("upload limits exceed platform-safe integer bounds")
)

func NewUploadLimits(maxFileBytes, maxRequestBytes uint64) (UploadLimits, error) {
	if maxFileBytes == 0 || maxRequestBytes == 0 {
		return UploadLimits{}, ErrUploadLimitsZero
	}
	if maxFileBytes > maxRequestBytes {
		return UploadLimits{}, ErrUploadFileExceedsRequest
	}
	if maxRequestBytes > math.MaxInt64 {
		return UploadLimits{}, ErrUploadLimitsPlatformBound
	}
	return UploadLimits{maxFileBytes, maxRequestBytes}, nil
}

func DefaultUploadLimits() UploadLimits {
	return UploadLimits{25 * 1024 * 1024, 100 * 1024 * 1024}
}

func (l UploadLimits) MaxFileBytes() uint64    { return l.maxFileBytes }
func (l UploadLimits) MaxRequestBytes() uint64 { return l.maxRequestBytes }

// StagedUpload is a file in the staging directory with its pending_uploads row.
type StagedUpload struct {
	ID                id.ID
	WorkspaceID       id.ID
	OwnerID           id.ID
	SHA256            string
	SizeBytes         uint64
	DetectedMediaType string
	DisplayName       string
	temporaryPath     string
}

type NewAttachmentReference struct {
	ID        id.ID
	TaskID    id.ID
	CommentID *id.ID
	// Inline: a file placed in a task description or comment text, not listed with the attachments.
	Inline bool
}

func NewAttachmentReferenceFor(taskID id.ID, commentID *id.ID) NewAttachmentReference {
	return NewAttachmentReference{ID: id.New(), TaskID: taskID, CommentID: commentID}
}

type FinalizedAttachment struct {
	Blob        FinalizedBlob
	ReferenceID id.ID
	CreatedAt   timestamp.Millis
}

// UploadFinalization holds the operation lock while a server-owned transaction authorizes and finalizes. Call
// Close when done.
type UploadFinalization struct {
	service *UploadService
	release func()
}

// PreparedUpload is a staged upload whose bytes are in the blob store and whose `attachment_blobs` row is
// committed with a fresh quarantine, so reconcile on any server keeps both. Only UploadFinalization.Prepare makes
// one, in its own short transactions: the store (S3) is never called inside the caller's write transaction.
type PreparedUpload struct {
	upload  StagedUpload
	claimed claimedBlob
}

// PreparedBlob is PreparedUpload for bytes without a pending upload. Only PrepareBytes and PrepareUnmeteredBytes
// make one.
type PreparedBlob struct {
	claimed claimedBlob
}

// AdoptedObject is an object staged in a bucket (a finished resumable upload), hashed for adoption as a blob of
// WorkspaceID. Only UploadService.AdoptS3Object makes one; PrepareAdopted copies it into the blob store.
type AdoptedObject struct {
	WorkspaceID id.ID
	SHA256      string
	SizeBytes   uint64
	// DetectedMediaType is sniffed from the first bytes, as for an upload.
	DetectedMediaType string
	bucket            *S3Bucket
	key               string
}

// claimedBlob is a committed `attachment_blobs` row from claimBlob.
type claimedBlob struct {
	blob FinalizedBlob
	// created: the claim added the row; otherwise the workspace already had a row for these bytes.
	created bool
}

// claim is what claimBlob checks before it records the blob row.
type claim int

const (
	// claimPendingUpload is a staged pending upload, within the workspace's storage quota.
	claimPendingUpload claim = iota
	claimMeteredBytes
	claimUnmeteredBytes
)

type FinalizedBlob struct {
	ID              id.ID
	WorkspaceID     id.ID
	SHA256          string
	SizeBytes       uint64
	StorageKey      string
	QuarantineUntil int64
}

type ContentDisposition int

const (
	DispositionInline ContentDisposition = iota
	DispositionAttachment
)

type DownloadMetadata struct {
	ContentType         string
	Disposition         ContentDisposition
	ContentDisposition  string
	XContentTypeOptions string
}

type AuthorizedAttachment struct {
	StorageKey  string
	MediaType   string
	DisplayName string
	// Deleted: an admin deleted the blob (`attachment_blobs.deleted_at`); there are no bytes to serve.
	Deleted bool
}

type BlobDownload struct {
	Reader   io.ReadCloser
	Metadata DownloadMetadata
	// Deleted: the blob was deleted, Reader is a "Deleted file" image, to send with status 410.
	Deleted bool
}

type ReconcileResult struct {
	ExpiredUploads        uint64
	DeletedBlobs          uint64
	DeletedUntrackedFiles uint64
}

// FileTooLargeError is UploadError::FileTooLarge.
type FileTooLargeError struct{ Limit uint64 }

func (e *FileTooLargeError) Error() string {
	return fmt.Sprintf("file exceeds the configured %d-byte limit", e.Limit)
}

// RequestTooLargeError is UploadError::RequestTooLarge.
type RequestTooLargeError struct{ Limit uint64 }

func (e *RequestTooLargeError) Error() string {
	return fmt.Sprintf("request exceeds the configured %d-byte limit", e.Limit)
}

// StorageQuotaExceededError is UploadError::StorageQuotaExceeded.
type StorageQuotaExceededError struct{ Limit uint64 }

func (e *StorageQuotaExceededError) Error() string {
	return fmt.Sprintf("the file would take the workspace over its %d-byte storage quota", e.Limit)
}

// DatabaseError is UploadError::Database.
type DatabaseError struct{ Err error }

func (e *DatabaseError) Error() string {
	return fmt.Sprintf("attachment database operation failed: %v", e.Err)
}
func (e *DatabaseError) Unwrap() error { return e.Err }

var (
	ErrInvalidDisplayName = errors.New("attachment display name is empty, too long, or contains control characters")
	ErrInvalidState       = errors.New("staged upload is not in a finalizable state")
	ErrUnauthorized       = errors.New("attachment access was denied")
	ErrSizeOverflow       = errors.New("attachment size exceeds platform integer bounds")
)

func dbError(err error) error {
	if err == nil {
		return nil
	}
	return &DatabaseError{Err: err}
}

func sizeI64(size uint64) (int64, error) {
	if size > math.MaxInt64 {
		return 0, ErrSizeOverflow
	}
	return int64(size), nil
}

// UploadService stages, finalizes, serves and reconciles attachment blobs.
type UploadService struct {
	database  *db.Database
	store     BlobStore
	mutations *AttachmentMutationCoordinator
	limits    UploadLimits
}

func NewUploadService(database *db.Database, store BlobStore, mutations *AttachmentMutationCoordinator, limits UploadLimits) *UploadService {
	return &UploadService{database: database, store: store, mutations: mutations, limits: limits}
}

func (s *UploadService) Limits() UploadLimits { return s.limits }

// databaseNow is the database clock, so all servers agree on quarantines.
func databaseNow(ctx context.Context, database *db.Database) (timestamp.Millis, error) {
	query := "SELECT CAST(strftime('%s', 'now') AS INTEGER) * 1000 + CAST(substr(strftime('%f', 'now'), 4, 3) AS INTEGER)"
	if database.Backend() == db.Postgres {
		query = "SELECT (EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT"
	}
	var millis int64
	if err := database.Pool().QueryRowContext(ctx, query).Scan(&millis); err != nil {
		return 0, err
	}
	return timestamp.Millis(millis), nil
}

// Prepare records the blob of a staged upload (within the workspace's storage quota) and writes its bytes to the
// store. Call it before the write transaction that references the blob: it opens its own short transaction, and
// the store can be slow. When no reference follows, reconcile removes the blob after the quarantine.
func (f *UploadFinalization) Prepare(ctx context.Context, upload *StagedUpload) (*PreparedUpload, error) {
	claimed, err := f.service.claimBlob(ctx, upload, claimPendingUpload)
	if err != nil {
		return nil, err
	}
	if _, err := f.service.store.Install(ctx, upload); err != nil {
		f.service.unclaim(ctx, claimed)
		return nil, err
	}
	return &PreparedUpload{upload: *upload, claimed: claimed}, nil
}

// PrepareBytes is Prepare for bytes the server already checked (an emoji, a sticker, a received mail), as a blob
// of workspaceID within its storage quota, without a pending upload.
func (f *UploadFinalization) PrepareBytes(ctx context.Context, workspaceID id.ID, data []byte) (*PreparedBlob, error) {
	_, claimed, err := f.service.installClaimedBytes(ctx, workspaceID, data, claimMeteredBytes)
	if err != nil {
		return nil, err
	}
	return &PreparedBlob{claimed: claimed}, nil
}

// PrepareUnmeteredBytes is PrepareBytes without the storage quota: for a profile picture (grouped under the user
// id, not a workspace) and for images that already were in the database before they move to the store.
func (f *UploadFinalization) PrepareUnmeteredBytes(ctx context.Context, scopeID id.ID, data []byte) (*PreparedBlob, error) {
	_, claimed, err := f.service.installClaimedBytes(ctx, scopeID, data, claimUnmeteredBytes)
	if err != nil {
		return nil, err
	}
	return &PreparedBlob{claimed: claimed}, nil
}

// PrepareAdopted is PrepareBytes for an object staged in a bucket: it records the blob (within the workspace's
// storage quota), then copies the object to the blob's key on the bucket's server, unless the bucket already has it
// (checked with a HEAD). The staging object stays; the caller deletes it once the reference is committed. Files
// never pass through this server, and nothing is shrunk. Finalize the result with FinalizeBytesInTransaction.
func (f *UploadFinalization) PrepareAdopted(ctx context.Context, object *AdoptedObject) (*PreparedBlob, error) {
	claimed, err := f.service.claimBlob(ctx, adoptedUpload(object), claimMeteredBytes)
	if err != nil {
		return nil, err
	}
	if err := copyAdopted(ctx, object, claimed); err != nil {
		f.service.unclaim(ctx, claimed)
		return nil, err
	}
	return &PreparedBlob{claimed: claimed}, nil
}

// AbandonUpload is Abandon for a prepared upload whose reference was not committed.
func (f *UploadFinalization) AbandonUpload(ctx context.Context, prepared *PreparedUpload) {
	f.service.unclaim(ctx, prepared.claimed)
}

// adoptedUpload is the blob claim of an adopted object: its hash and size, with no pending upload behind it.
func adoptedUpload(object *AdoptedObject) *StagedUpload {
	return &StagedUpload{ID: id.New(), WorkspaceID: object.WorkspaceID, OwnerID: id.New(), SHA256: object.SHA256,
		SizeBytes: object.SizeBytes, DetectedMediaType: object.DetectedMediaType}
}

// copyAdopted copies an adopted object to the key of its claimed blob on the bucket's server, unless the bucket
// already has it (checked with a HEAD).
func copyAdopted(ctx context.Context, object *AdoptedObject, claimed claimedBlob) error {
	storageKey := claimed.blob.StorageKey
	// Not a self-copy as in an install (Touch): S3 refuses copy sources over 5 GiB, and the request has a short
	// timeout. The claim refreshed the row's quarantine, so reconcile keeps the object, and the row tracks it, so
	// the untracked-object sweep does not delete it.
	_, found, err := object.bucket.LastModified(ctx, storageKey)
	if err != nil || found {
		return err
	}
	return object.bucket.Copy(ctx, object.key, storageKey, object.SizeBytes)
}

// Abandon gives up a prepared blob that gets no reference, so its bytes stop counting toward the workspace's
// storage now and not only after the quarantine. Does nothing when the workspace had the blob before, or something
// references it. Best effort: reconcile removes what stays.
func (f *UploadFinalization) Abandon(ctx context.Context, prepared *PreparedBlob) {
	f.service.unclaim(ctx, prepared.claimed)
}

// Close releases the operation lock.
func (f *UploadFinalization) Close() { f.release() }

// FinalizeInTransaction is FinalizeBlobInTransaction plus the task attachment reference.
func (f *UploadFinalization) FinalizeInTransaction(ctx context.Context, tx *sql.Tx, prepared *PreparedUpload, attachment NewAttachmentReference, now timestamp.Millis) (FinalizedAttachment, error) {
	blob, err := f.FinalizeBlobInTransaction(ctx, tx, prepared, now)
	if err != nil {
		return FinalizedAttachment{}, err
	}
	upload := &prepared.upload
	size, err := sizeI64(upload.SizeBytes)
	if err != nil {
		return FinalizedAttachment{}, err
	}
	var commentID *string
	if attachment.CommentID != nil {
		text := attachment.CommentID.String()
		commentID = &text
	}
	inline := int64(0)
	if attachment.Inline {
		inline = 1
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO attachment_references ("+
		"id, workspace_id, task_id, comment_id, owner_id, blob_id, display_name, media_type,"+
		"byte_size, created_at, inline"+
		") VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)",
		attachment.ID.String(), upload.WorkspaceID.String(), attachment.TaskID.String(), commentID,
		upload.OwnerID.String(), blob.ID.String(), upload.DisplayName, upload.DetectedMediaType, size,
		int64(now), inline)
	if err != nil {
		return FinalizedAttachment{}, dbError(err)
	}
	return FinalizedAttachment{Blob: blob, ReferenceID: attachment.ID, CreatedAt: now}, nil
}

// FinalizeBlobInTransaction completes the pending upload of a prepared blob, without creating a reference. The
// caller must insert its own reference row (e.g. a page file) in the same transaction, or the blob becomes
// reclaimable after quarantine. Fails with ErrInvalidState when the upload is no longer staged, or the blob was
// deleted or replaced since Prepare.
func (f *UploadFinalization) FinalizeBlobInTransaction(ctx context.Context, tx *sql.Tx, prepared *PreparedUpload, now timestamp.Millis) (FinalizedBlob, error) {
	upload := &prepared.upload
	if err := requireStaged(ctx, tx, upload, now); err != nil {
		return FinalizedBlob{}, err
	}
	if err := requireClaimed(ctx, tx, &prepared.claimed.blob); err != nil {
		return FinalizedBlob{}, err
	}
	size, err := sizeI64(upload.SizeBytes)
	if err != nil {
		return FinalizedBlob{}, err
	}
	result, err := tx.ExecContext(ctx, "UPDATE pending_uploads SET state = 'complete', completed_at = $1 "+
		"WHERE id = $2 AND workspace_id = $3 AND user_id = $4 AND state = 'staged' "+
		"AND sha256 = $5 AND byte_size = $6",
		int64(now), upload.ID.String(), upload.WorkspaceID.String(), upload.OwnerID.String(), upload.SHA256, size)
	if err != nil {
		return FinalizedBlob{}, dbError(err)
	}
	if updated, err := result.RowsAffected(); err != nil {
		return FinalizedBlob{}, dbError(err)
	} else if updated != 1 {
		return FinalizedBlob{}, ErrInvalidState
	}
	return prepared.claimed.blob, nil
}

// FinalizeBytesInTransaction is the blob of PrepareBytes or PrepareUnmeteredBytes, checked inside the caller's
// write transaction. As with FinalizeBlobInTransaction, the caller inserts its reference in the same transaction.
func (f *UploadFinalization) FinalizeBytesInTransaction(ctx context.Context, tx *sql.Tx, prepared *PreparedBlob) (FinalizedBlob, error) {
	if err := requireClaimed(ctx, tx, &prepared.claimed.blob); err != nil {
		return FinalizedBlob{}, err
	}
	return prepared.claimed.blob, nil
}

func requireStaged(ctx context.Context, tx *sql.Tx, upload *StagedUpload, now timestamp.Millis) error {
	size, err := sizeI64(upload.SizeBytes)
	if err != nil {
		return err
	}
	var valid int64
	err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM pending_uploads "+
		"WHERE id = $1 AND workspace_id = $2 AND user_id = $3 AND temporary_path = $4 "+
		"AND original_name = $5 AND media_type = $6 AND byte_size = $7 AND sha256 = $8 "+
		"AND state = 'staged' AND expires_at > $9",
		upload.ID.String(), upload.WorkspaceID.String(), upload.OwnerID.String(), upload.temporaryPath,
		upload.DisplayName, upload.DetectedMediaType, size, upload.SHA256, int64(now)).Scan(&valid)
	if err != nil {
		return dbError(err)
	}
	if valid != 1 {
		return ErrInvalidState
	}
	return nil
}

// requireClaimed: the prepared blob's row still holds the prepared bytes. Reconcile did not reclaim it, an admin
// did not delete it and ReplaceBlob did not change it (each of those changes the row's hash or removes the row).
func requireClaimed(ctx context.Context, tx *sql.Tx, blob *FinalizedBlob) error {
	size, err := sizeI64(blob.SizeBytes)
	if err != nil {
		return err
	}
	var claimed int64
	err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM attachment_blobs "+
		"WHERE id = $1 AND workspace_id = $2 AND sha256 = $3 AND byte_size = $4",
		blob.ID.String(), blob.WorkspaceID.String(), blob.SHA256, size).Scan(&claimed)
	if err != nil {
		return dbError(err)
	}
	if claimed != 1 {
		return ErrInvalidState
	}
	return nil
}

// ensureStorageQuota refuses a new blob that would take the workspace over
// `instance_settings.workspace_storage_quota_bytes` (0 is unlimited). Bytes the workspace already stores cost
// nothing, as blobs are deduplicated per workspace. Runs in the serialized write transaction that records the
// blob, before the bytes go to the store, so concurrent uploads on any server cannot pass the quota together.
func ensureStorageQuota(ctx context.Context, tx *sql.Tx, workspaceID id.ID, sha string, size int64) error {
	var quota, stored, used int64
	err := tx.QueryRowContext(ctx, "SELECT workspace_storage_quota_bytes AS quota, "+
		"(SELECT COUNT(*) FROM attachment_blobs WHERE workspace_id = $1 AND sha256 = $2 AND byte_size = $3) AS stored, "+
		"("+WorkspaceStorageUsed+") AS used "+
		"FROM instance_settings WHERE id = 1",
		workspaceID.String(), sha, size).Scan(&quota, &stored, &used)
	if err != nil {
		return dbError(err)
	}
	total := used + size
	if size > 0 && total < used {
		total = math.MaxInt64
	}
	if quota > 0 && stored == 0 && total > quota {
		return &StorageQuotaExceededError{Limit: uint64(quota)}
	}
	return nil
}

// recordBlob adds the `attachment_blobs` row of a blob that is about to be installed, or finds the row of the
// same bytes. Either way the row's quarantine then ends no sooner than a day from now, so reconcile on any server
// neither deletes the row nor releases its object while the bytes are written and the reference is committed.
func recordBlob(ctx context.Context, tx *sql.Tx, upload *StagedUpload, now timestamp.Millis) (claimedBlob, error) {
	size, err := sizeI64(upload.SizeBytes)
	if err != nil {
		return claimedBlob{}, err
	}
	quarantineUntil := saturatingAdd(int64(now), quarantineMillis)
	newID := id.New()
	_, err = tx.ExecContext(ctx, "INSERT INTO attachment_blobs ("+
		"id, workspace_id, sha256, byte_size, storage_key, created_at, quarantine_until"+
		") VALUES ($1, $2, $3, $4, $5, $6, $7) "+
		"ON CONFLICT (workspace_id, sha256, byte_size) DO UPDATE SET quarantine_until = CASE "+
		"WHEN attachment_blobs.quarantine_until > excluded.quarantine_until "+
		"THEN attachment_blobs.quarantine_until ELSE excluded.quarantine_until END",
		newID.String(), upload.WorkspaceID.String(), upload.SHA256, size, blobStorageKey(upload), int64(now),
		quarantineUntil)
	if err != nil {
		return claimedBlob{}, dbError(err)
	}
	var idText, storageKey string
	var quarantine int64
	err = tx.QueryRowContext(ctx, "SELECT id, storage_key, quarantine_until FROM attachment_blobs "+
		"WHERE workspace_id = $1 AND sha256 = $2 AND byte_size = $3",
		upload.WorkspaceID.String(), upload.SHA256, size).Scan(&idText, &storageKey, &quarantine)
	if err != nil {
		return claimedBlob{}, dbError(err)
	}
	blobID, err := id.Parse(idText)
	if err != nil {
		return claimedBlob{}, ErrInvalidState
	}
	return claimedBlob{
		blob: FinalizedBlob{ID: blobID, WorkspaceID: upload.WorkspaceID, SHA256: upload.SHA256,
			SizeBytes: upload.SizeBytes, StorageKey: storageKey, QuarantineUntil: quarantine},
		created: blobID == newID,
	}, nil
}

func saturatingAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func saturatingSub(a, b int64) int64 {
	if b > 0 && a < math.MinInt64+b {
		return math.MinInt64
	}
	return a - b
}

// Stage stages one file of its own (StageInRequest with nothing received before).
func (s *UploadService) Stage(ctx context.Context, workspaceID, ownerID id.ID, displayName string, reader io.Reader) (*StagedUpload, error) {
	return s.StageInRequest(ctx, workspaceID, ownerID, displayName, 0, reader)
}

// StageOriginal is Stage that keeps the exact bytes, without ShrinkImage: for a restore, which must give back the
// files of the backup.
func (s *UploadService) StageOriginal(ctx context.Context, workspaceID, ownerID id.ID, displayName string, reader io.Reader) (*StagedUpload, error) {
	return s.stageWith(ctx, workspaceID, ownerID, displayName, 0, reader, false)
}

// StageInRequest stages one file of a request. A large JPEG, PNG or WebP is stored as a smaller WebP
// (ShrinkImage), as the web client does, so a client that did not shrink it does not store the full size.
func (s *UploadService) StageInRequest(ctx context.Context, workspaceID, ownerID id.ID, displayName string, requestBytesReceived uint64, reader io.Reader) (*StagedUpload, error) {
	return s.stageWith(ctx, workspaceID, ownerID, displayName, requestBytesReceived, reader, true)
}

func (s *UploadService) stageWith(ctx context.Context, workspaceID, ownerID id.ID, displayName string, requestBytesReceived uint64, reader io.Reader, shrink bool) (*StagedUpload, error) {
	displayName, err := safeDisplayName(displayName)
	if err != nil {
		return nil, err
	}
	if requestBytesReceived >= s.limits.maxRequestBytes {
		return nil, &RequestTooLargeError{Limit: s.limits.maxRequestBytes}
	}
	release, err := s.mutations.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	temporaryPath, err := s.store.CreateTemporary()
	if err != nil {
		return nil, err
	}
	staged, err := s.stageInto(ctx, temporaryPath, workspaceID, ownerID, displayName, requestBytesReceived, reader, shrink)
	if err != nil {
		// Best effort: reconcile removes what stays.
		s.store.DeleteTemporary(context.WithoutCancel(ctx), temporaryPath)
		return nil, err
	}
	return staged, nil
}

func (s *UploadService) stageInto(ctx context.Context, temporaryPath string, workspaceID, ownerID id.ID, displayName string, requestBytesReceived uint64, reader io.Reader, shrink bool) (*StagedUpload, error) {
	output, err := os.OpenFile(temporaryPath, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return nil, ioError(temporaryPath, err)
	}
	defer output.Close()
	digest := sha256.New()
	var sizeBytes uint64
	sniffed := make([]byte, 0, sniffBytes)
	buffer := make([]byte, 64*1024)
	for {
		count, readErr := reader.Read(buffer)
		if count > 0 {
			sizeBytes += uint64(count)
			if sizeBytes > s.limits.maxFileBytes {
				return nil, &FileTooLargeError{Limit: s.limits.maxFileBytes}
			}
			if requestBytesReceived+sizeBytes > s.limits.maxRequestBytes || requestBytesReceived+sizeBytes < sizeBytes {
				return nil, &RequestTooLargeError{Limit: s.limits.maxRequestBytes}
			}
			sniffed = append(sniffed, buffer[:min(count, sniffBytes-len(sniffed))]...)
			digest.Write(buffer[:count])
			if _, err := output.Write(buffer[:count]); err != nil {
				return nil, ioError(temporaryPath, err)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, ioError(temporaryPath, readErr)
		}
	}
	if err := output.Close(); err != nil {
		return nil, ioError(temporaryPath, err)
	}

	sha := hex.EncodeToString(digest.Sum(nil))
	detectedMediaType := detectMediaType(sniffed)
	if shrink {
		smaller, err := shrinkStaged(temporaryPath, detectedMediaType, sizeBytes)
		if err != nil {
			return nil, err
		}
		if smaller != nil {
			if err := os.WriteFile(temporaryPath, smaller, 0o666); err != nil {
				return nil, ioError(temporaryPath, err)
			}
			sum := sha256.Sum256(smaller)
			sha = hex.EncodeToString(sum[:])
			sizeBytes = uint64(len(smaller))
			detectedMediaType = detectMediaType(smaller)
			displayName = withExtension(displayName, "webp")
		}
	}

	uploadID := id.New()
	now, err := databaseNow(ctx, s.database)
	if err != nil {
		return nil, dbError(err)
	}
	size, err := sizeI64(sizeBytes)
	if err != nil {
		return nil, err
	}
	_, err = s.database.Pool().ExecContext(ctx, "INSERT INTO pending_uploads ("+
		"id, workspace_id, user_id, temporary_path, original_name, media_type,"+
		"byte_size, sha256, state, created_at, expires_at"+
		") VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'staged', $9, $10)",
		uploadID.String(), workspaceID.String(), ownerID.String(), temporaryPath, displayName, detectedMediaType,
		size, sha, int64(now), saturatingAdd(int64(now), quarantineMillis))
	if err != nil {
		return nil, dbError(err)
	}
	return &StagedUpload{ID: uploadID, WorkspaceID: workspaceID, OwnerID: ownerID, SHA256: sha, SizeBytes: sizeBytes,
		DetectedMediaType: detectedMediaType, DisplayName: displayName, temporaryPath: temporaryPath}, nil
}

// StageExistingFile stages a file of the store's temporary directory as it is (a finished resumable upload): no
// image shrink and no limit of UploadLimits (the caller has its own). The file is neither copied nor changed: a hard
// link to it is staged, which finalizing consumes, so the file itself stays until the caller deletes it, and a
// failed finalize can be run again. A missing file fails with an *IOError that errors.Is fs.ErrNotExist. The
// store must have a temporary directory (ErrInvalidState otherwise).
func (s *UploadService) StageExistingFile(ctx context.Context, workspaceID, ownerID id.ID, displayName, path string) (*StagedUpload, error) {
	displayName, err := safeDisplayName(displayName)
	if err != nil {
		return nil, err
	}
	release, err := s.mutations.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	directory, ok := s.store.TemporaryDirectory()
	if !ok {
		return nil, ErrInvalidState
	}
	temporaryPath := filepath.Join(directory, "upload-"+id.New().String())
	if err := os.Link(path, temporaryPath); err != nil {
		return nil, ioError(path, err)
	}
	staged, err := s.stageLinked(ctx, temporaryPath, workspaceID, ownerID, displayName)
	if err != nil {
		// Best effort: reconcile removes what stays.
		s.store.DeleteTemporary(context.WithoutCancel(ctx), temporaryPath)
		return nil, err
	}
	return staged, nil
}

func (s *UploadService) stageLinked(ctx context.Context, temporaryPath string, workspaceID, ownerID id.ID, displayName string) (*StagedUpload, error) {
	input, err := os.Open(temporaryPath)
	if err != nil {
		return nil, ioError(temporaryPath, err)
	}
	sha, sizeBytes, sniffed, err := digestReader(input)
	input.Close()
	if err != nil {
		return nil, ioError(temporaryPath, err)
	}
	detectedMediaType := detectMediaType(sniffed)
	size, err := sizeI64(sizeBytes)
	if err != nil {
		return nil, err
	}
	now, err := databaseNow(ctx, s.database)
	if err != nil {
		return nil, dbError(err)
	}
	uploadID := id.New()
	_, err = s.database.Pool().ExecContext(ctx, "INSERT INTO pending_uploads ("+
		"id, workspace_id, user_id, temporary_path, original_name, media_type,"+
		"byte_size, sha256, state, created_at, expires_at"+
		") VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'staged', $9, $10)",
		uploadID.String(), workspaceID.String(), ownerID.String(), temporaryPath, displayName, detectedMediaType,
		size, sha, int64(now), saturatingAdd(int64(now), quarantineMillis))
	if err != nil {
		return nil, dbError(err)
	}
	return &StagedUpload{ID: uploadID, WorkspaceID: workspaceID, OwnerID: ownerID, SHA256: sha, SizeBytes: sizeBytes,
		DetectedMediaType: detectedMediaType, DisplayName: displayName, temporaryPath: temporaryPath}, nil
}

// AdoptS3Object hashes the object key of bucket (streaming it; nothing is kept) for adoption as a blob of
// workspaceID with PrepareAdopted or PrepareAdoptedUnlocked. False when the object does not exist.
func (s *UploadService) AdoptS3Object(ctx context.Context, workspaceID id.ID, bucket *S3Bucket, key string) (*AdoptedObject, bool, error) {
	reader, found, err := bucket.Get(ctx, key)
	if err != nil || !found {
		return nil, false, err
	}
	defer reader.Close()
	sha, sizeBytes, sniffed, err := digestReader(reader)
	if err != nil {
		return nil, false, ioError(key, err)
	}
	return &AdoptedObject{WorkspaceID: workspaceID, SHA256: sha, SizeBytes: sizeBytes,
		DetectedMediaType: detectMediaType(sniffed), bucket: bucket, key: key}, true, nil
}

// PrepareAdoptedUnlocked is UploadFinalization.PrepareAdopted that holds this process's blob operation lock only
// for the claim, not for the copy: an S3 server-side copy of a large file takes minutes, and every other upload of
// this server waits for that lock. The copy needs no lock. The claim committed the blob row with a fresh
// quarantine, so reconcile (on this server or another, which never held this lock) keeps the row and its object,
// and the untracked-object sweep leaves the tracked key alone. A row that was still reclaimed or changed meanwhile
// fails FinalizeBytesInTransaction, which checks it. Finalize the result under a new BeginFinalization.
func (s *UploadService) PrepareAdoptedUnlocked(ctx context.Context, object *AdoptedObject) (*PreparedBlob, error) {
	claimed, err := func() (claimedBlob, error) {
		release, err := s.mutations.BeginOperation(ctx)
		if err != nil {
			return claimedBlob{}, err
		}
		defer release()
		return s.claimBlob(ctx, adoptedUpload(object), claimMeteredBytes)
	}()
	if err != nil {
		return nil, err
	}
	if err := copyAdopted(ctx, object, claimed); err != nil {
		if release, lockErr := s.mutations.BeginOperation(context.WithoutCancel(ctx)); lockErr == nil {
			s.unclaim(context.WithoutCancel(ctx), claimed)
			release()
		}
		return nil, err
	}
	return &PreparedBlob{claimed: claimed}, nil
}

// TemporaryPathFor is the staging file of the resumable upload uploadID: a fixed name in the store's temporary
// directory (created if missing), so every request of the upload finds it. The file is not created. Reconcile
// deletes a temporary file a day after its last change, so the upload must append to it (or expire) within a day.
func (s *UploadService) TemporaryPathFor(uploadID id.ID) (string, error) {
	directory, ok := s.store.TemporaryDirectory()
	if !ok {
		return "", ErrInvalidState
	}
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return "", ioError(directory, err)
	}
	return filepath.Join(directory, "upload-drive-"+uploadID.String()), nil
}

// CreateTemporary is a new empty file in the store's temporary directory, for bytes on their way in.
func (s *UploadService) CreateTemporary() (string, error) { return s.store.CreateTemporary() }

// DeleteTemporary deletes a file of the store's temporary directory; a missing file is not an error.
func (s *UploadService) DeleteTemporary(ctx context.Context, path string) error {
	return s.store.DeleteTemporary(ctx, path)
}

// QuotaAllows reports whether extraBytes more still fit in the workspace's storage quota (0 is unlimited). An early
// check for a large upload; the write transaction that records the blob checks again.
func (s *UploadService) QuotaAllows(ctx context.Context, workspaceID id.ID, extraBytes uint64) (bool, error) {
	extra, err := sizeI64(extraBytes)
	if err != nil {
		return false, err
	}
	var quota, used int64
	if err := s.database.Pool().QueryRowContext(ctx, "SELECT workspace_storage_quota_bytes AS quota, ("+
		WorkspaceStorageUsed+") AS used FROM instance_settings WHERE id = 1", workspaceID.String()).
		Scan(&quota, &used); err != nil {
		return false, dbError(err)
	}
	return quota <= 0 || saturatingAdd(used, extra) <= quota, nil
}

// OpenBlobRange is a reader of the bytes start..=endInclusive of a blob (fewer when the blob ends earlier).
func (s *UploadService) OpenBlobRange(ctx context.Context, storageKey string, start, endInclusive uint64) (io.ReadCloser, error) {
	return s.store.OpenRange(ctx, storageKey, start, endInclusive)
}

// digestReader is the SHA-256 (hex), the length and the first sniffBytes of everything reader gives.
func digestReader(reader io.Reader) (string, uint64, []byte, error) {
	digest := sha256.New()
	var sizeBytes uint64
	sniffed := make([]byte, 0, sniffBytes)
	buffer := make([]byte, 64*1024)
	for {
		count, err := reader.Read(buffer)
		if count > 0 {
			sizeBytes += uint64(count)
			sniffed = append(sniffed, buffer[:min(count, sniffBytes-len(sniffed))]...)
			digest.Write(buffer[:count])
		}
		if err == io.EOF {
			return hex.EncodeToString(digest.Sum(nil)), sizeBytes, sniffed, nil
		}
		if err != nil {
			return "", 0, nil, err
		}
	}
}

// BeginFinalization holds upload/reconciliation coordination while a server-owned transaction performs domain
// authorization and attachment finalization. Close it when done.
func (s *UploadService) BeginFinalization(ctx context.Context) (*UploadFinalization, error) {
	release, err := s.mutations.BeginOperation(ctx)
	if err != nil {
		return nil, err
	}
	return &UploadFinalization{service: s, release: release}, nil
}

// Finalize prepares the upload and records it as a task attachment.
func (s *UploadService) Finalize(ctx context.Context, upload *StagedUpload, attachment NewAttachmentReference) (FinalizedBlob, error) {
	finalization, err := s.BeginFinalization(ctx)
	if err != nil {
		return FinalizedBlob{}, err
	}
	defer finalization.Close()
	prepared, err := finalization.Prepare(ctx, upload)
	if err != nil {
		return FinalizedBlob{}, err
	}
	now, err := databaseNow(ctx, s.database)
	if err != nil {
		return FinalizedBlob{}, dbError(err)
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return FinalizedBlob{}, dbError(err)
	}
	defer tx.Rollback()
	finalized, err := finalization.FinalizeInTransaction(ctx, tx, prepared, attachment, now)
	if err != nil {
		return FinalizedBlob{}, err
	}
	if err := tx.Commit(); err != nil {
		return FinalizedBlob{}, dbError(err)
	}
	return finalized.Blob, nil
}

// Discard abandons a staged upload that will not be finalized, removing its temporary bytes now.
func (s *UploadService) Discard(ctx context.Context, upload *StagedUpload) error {
	release, err := s.mutations.BeginOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := s.store.DeleteTemporary(ctx, upload.temporaryPath); err != nil {
		return err
	}
	_, err = s.database.Pool().ExecContext(ctx, "UPDATE pending_uploads SET state = 'failed' WHERE id = $1 AND workspace_id = $2 "+
		"AND user_id = $3 AND state = 'staged'",
		upload.ID.String(), upload.WorkspaceID.String(), upload.OwnerID.String())
	return dbError(err)
}

// DeleteBlob deletes a blob of workspaceID for an admin, keeping its references: tasks, pages and chat messages
// that use it then get the "Deleted file" image, and it stops counting toward the workspace's storage at once. Its
// row gets a `deleted:<id>` hash and key, so the same bytes can be uploaded again as a new blob, and reconcile
// removes the stored object as untracked. Returns false when there is no such live blob, or a profile picture,
// project icon, custom emoji or sticker uses it (those are deleted where they are managed), or a Drive file does
// (Drive stores exact bytes; the file is deleted in Drive).
func (s *UploadService) DeleteBlob(ctx context.Context, workspaceID, blobID id.ID) (bool, error) {
	release, err := s.mutations.BeginOperation(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	now, err := databaseNow(ctx, s.database)
	if err != nil {
		return false, dbError(err)
	}
	tombstone := "deleted:" + blobID.String()
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return false, dbError(err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE attachment_blobs SET deleted_at = $1, sha256 = $2, storage_key = $2 "+
		"WHERE id = $3 AND workspace_id = $4 AND deleted_at IS NULL "+
		"AND NOT EXISTS (SELECT 1 FROM user_avatars WHERE blob_id = $3) "+
		"AND NOT EXISTS (SELECT 1 FROM project_icons WHERE blob_id = $3) "+
		"AND NOT EXISTS (SELECT 1 FROM custom_emoji WHERE blob_id = $3) "+
		"AND NOT EXISTS (SELECT 1 FROM custom_stickers WHERE blob_id = $3) "+
		"AND NOT EXISTS (SELECT 1 FROM drive_items WHERE blob_id = $3)",
		int64(now), tombstone, blobID.String(), workspaceID.String())
	if err != nil {
		return false, dbError(err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return false, dbError(err)
	}
	if err := tx.Commit(); err != nil {
		return false, dbError(err)
	}
	return deleted == 1, nil
}

// OpenBlob is a reader of a blob's stored bytes (stream them; do not buffer a big file).
func (s *UploadService) OpenBlob(ctx context.Context, storageKey string) (io.ReadCloser, error) {
	return s.store.Open(ctx, storageKey)
}

// ReadBlob is the stored bytes of a blob, from the local disk or S3.
func (s *UploadService) ReadBlob(ctx context.Context, storageKey string) ([]byte, error) {
	reader, err := s.store.Open(ctx, storageKey)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, ioError(storageKey, err)
	}
	return data, nil
}

// ReplaceBlob replaces a blob's bytes with a re-encoded version (for example a smaller image). The blob keeps its
// id, so every task, page and chat reference stays; their media type, size and file extension follow the new
// bytes. Returns false and changes nothing when the blob changed since expectedKey was read, or the workspace
// already stores these exact bytes. The old file is released like an unreferenced blob.
func (s *UploadService) ReplaceBlob(ctx context.Context, blobID, expectedKey string, data []byte, extension string) (bool, error) {
	release, err := s.mutations.BeginOperation(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	pool := s.database.Pool()
	var workspaceText string
	err = pool.QueryRowContext(ctx, "SELECT workspace_id FROM attachment_blobs WHERE id = $1 AND storage_key = $2",
		blobID, expectedKey).Scan(&workspaceText)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, dbError(err)
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	size := int64(len(data))
	var duplicate int64
	if err := pool.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM attachment_blobs WHERE workspace_id = $1 AND sha256 = $2 AND byte_size = $3",
		workspaceText, sha, size).Scan(&duplicate); err != nil {
		return false, dbError(err)
	}
	if duplicate > 0 {
		return false, nil
	}
	workspaceID, err := id.Parse(workspaceText)
	if err != nil {
		return false, ErrInvalidState
	}
	// The new bytes get a blob row of their own while they are written, so reconcile on another server does not
	// delete their object as untracked. The transaction below hands the object over to blobID.
	staged, claimed, err := s.installClaimedBytes(ctx, workspaceID, data, claimUnmeteredBytes)
	if err != nil {
		return false, err
	}
	storageKey := blobStorageKey(staged)
	mediaType := staged.DetectedMediaType
	claimedID := claimed.blob.ID.String()

	// An early return rolls back: the claimed row then stays, and reconcile removes it after its quarantine.
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return false, dbError(err)
	}
	defer tx.Rollback()
	var claimedReferences int64
	if err := tx.QueryRowContext(ctx, BlobReferenceCount, claimedID, claimedID).Scan(&claimedReferences); err != nil {
		return false, dbError(err)
	}
	if claimedReferences > 0 {
		// An upload of the same bytes took the claimed row meanwhile.
		return false, nil
	}
	// Drive stores exact bytes: a Drive file that took this blob meanwhile keeps it as it is.
	var driveReferences int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM drive_items WHERE blob_id = $1", blobID).
		Scan(&driveReferences); err != nil {
		return false, dbError(err)
	}
	if driveReferences > 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM attachment_blobs WHERE id = $1", claimedID); err != nil {
		return false, dbError(err)
	}
	result, err := tx.ExecContext(ctx, "UPDATE attachment_blobs SET sha256 = $1, byte_size = $2, storage_key = $3 "+
		"WHERE id = $4 AND storage_key = $5", sha, size, storageKey, blobID, expectedKey)
	if err != nil {
		return false, dbError(err)
	}
	if updated, err := result.RowsAffected(); err != nil {
		return false, dbError(err)
	} else if updated != 1 {
		return false, nil
	}
	for _, table := range [][4]string{
		{"attachment_references", "display_name", "media_type", "byte_size"},
		{"page_files", "file_name", "mime_type", "size_bytes"},
		{"chat_message_files", "file_name", "mime_type", "size_bytes"},
	} {
		name, media, sizeColumn := table[1], table[2], table[3]
		rows, err := tx.QueryContext(ctx, "SELECT id, "+name+" AS name FROM "+table[0]+" WHERE blob_id = $1", blobID)
		if err != nil {
			return false, dbError(err)
		}
		var references [][2]string
		for rows.Next() {
			var referenceID, oldName string
			if err := rows.Scan(&referenceID, &oldName); err != nil {
				rows.Close()
				return false, dbError(err)
			}
			references = append(references, [2]string{referenceID, oldName})
		}
		if err := rows.Close(); err != nil {
			return false, dbError(err)
		}
		if err := rows.Err(); err != nil {
			return false, dbError(err)
		}
		for _, reference := range references {
			if _, err := tx.ExecContext(ctx, "UPDATE "+table[0]+" SET "+name+" = $1, "+media+" = $2, "+sizeColumn+" = $3 WHERE id = $4",
				withExtension(reference[1], extension), mediaType, size, reference[0]); err != nil {
				return false, dbError(err)
			}
		}
	}
	for _, table := range []string{"user_avatars", "project_icons", "custom_emoji", "custom_stickers"} {
		if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET mime_type = $1 WHERE blob_id = $2", mediaType, blobID); err != nil {
			return false, dbError(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, dbError(err)
	}
	if err := s.store.Release(ctx, expectedKey); err != nil {
		return false, err
	}
	return true, nil
}

// installClaimedBytes records data as a blob of scopeID and writes it to the store: the row first, in its own
// short transaction (claimBlob), then the store with no database lock held.
func (s *UploadService) installClaimedBytes(ctx context.Context, scopeID id.ID, data []byte, kind claim) (*StagedUpload, claimedBlob, error) {
	temporaryPath, err := s.store.CreateTemporary()
	if err != nil {
		return nil, claimedBlob{}, err
	}
	installed := false
	defer func() {
		if !installed {
			s.store.DeleteTemporary(context.WithoutCancel(ctx), temporaryPath)
		}
	}()
	if err := os.WriteFile(temporaryPath, data, 0o666); err != nil {
		return nil, claimedBlob{}, ioError(temporaryPath, err)
	}
	sum := sha256.Sum256(data)
	staged := &StagedUpload{
		ID: id.New(), WorkspaceID: scopeID, OwnerID: id.New(), SHA256: hex.EncodeToString(sum[:]),
		SizeBytes: uint64(len(data)), DetectedMediaType: detectMediaType(data), temporaryPath: temporaryPath,
	}
	claimed, err := s.claimBlob(ctx, staged, kind)
	if err != nil {
		return nil, claimedBlob{}, err
	}
	if _, err := s.store.Install(ctx, staged); err != nil {
		s.unclaim(ctx, claimed)
		return nil, claimedBlob{}, err
	}
	installed = true
	return staged, claimed, nil
}

// unclaim removes the row of a claim that added it, unless something references the blob, so bytes that never
// got a reference stop counting toward the workspace's storage at once. Safe against an upload of the same bytes
// that found the row meanwhile, on any server: its write transaction either committed a reference before this
// one, and the row stays, or finds the row gone (requireClaimed) and fails without a reference. Best effort: on an
// error the row stays, and reconcile removes it after its quarantine.
func (s *UploadService) unclaim(ctx context.Context, claimed claimedBlob) {
	if !claimed.created {
		return
	}
	blobID := claimed.blob.ID.String()
	err := func() error {
		tx, err := s.database.ImmediateTransaction(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var references int64
		if err := tx.QueryRowContext(ctx, BlobReferenceCount, blobID, blobID).Scan(&references); err != nil {
			return err
		}
		if references == 0 {
			if _, err := tx.ExecContext(ctx, "DELETE FROM attachment_blobs WHERE id = $1", blobID); err != nil {
				return err
			}
		}
		return tx.Commit()
	}()
	if err != nil {
		slog.Debug("an unused blob row stays until reconcile removes it", "error", err, "blob_id", blobID)
	}
}

// claimBlob commits the blob row of upload before its bytes go to the store, in a short write transaction that
// calls no store. The upload's object is tracked from then on, and the row's quarantine is fresh, so reconcile on
// any server leaves both alone while the bytes are written with no database lock held. A failure after this leaves
// a row without references, which reconcile removes after the quarantine.
func (s *UploadService) claimBlob(ctx context.Context, upload *StagedUpload, kind claim) (claimedBlob, error) {
	size, err := sizeI64(upload.SizeBytes)
	if err != nil {
		return claimedBlob{}, err
	}
	now, err := databaseNow(ctx, s.database)
	if err != nil {
		return claimedBlob{}, dbError(err)
	}
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return claimedBlob{}, dbError(err)
	}
	defer tx.Rollback()
	if kind == claimPendingUpload {
		if err := requireStaged(ctx, tx, upload, now); err != nil {
			return claimedBlob{}, err
		}
	}
	if kind != claimUnmeteredBytes {
		if err := ensureStorageQuota(ctx, tx, upload.WorkspaceID, upload.SHA256, size); err != nil {
			return claimedBlob{}, err
		}
	}
	claimed, err := recordBlob(ctx, tx, upload, now)
	if err != nil {
		return claimedBlob{}, err
	}
	if err := tx.Commit(); err != nil {
		return claimedBlob{}, dbError(err)
	}
	return claimed, nil
}

// Reconcile expires old staged uploads, deletes unreferenced blobs after their quarantine, and removes stored
// objects and temporary files that no row tracks.
func (s *UploadService) Reconcile(ctx context.Context, nowMillis int64) (ReconcileResult, error) {
	release, err := s.mutations.BeginOperation(ctx)
	if err != nil {
		return ReconcileResult{}, err
	}
	defer release()
	var result ReconcileResult
	pool := s.database.Pool()

	// Fail closed: without every reference table, no blob can be proven unreferenced.
	for _, table := range blobReferenceTables {
		rows, err := pool.QueryContext(ctx, "SELECT blob_id FROM "+table+" WHERE 1 = 0")
		if err != nil {
			return result, dbError(err)
		}
		rows.Close()
	}

	type expiredUpload struct{ id, path string }
	var expired []expiredUpload
	if err := queryRows(ctx, pool, func(rows *sql.Rows) error {
		var upload expiredUpload
		if err := rows.Scan(&upload.id, &upload.path); err != nil {
			return err
		}
		expired = append(expired, upload)
		return nil
	}, "SELECT id, temporary_path FROM pending_uploads WHERE state IN ('receiving', 'staged') AND expires_at <= $1",
		nowMillis); err != nil {
		return result, dbError(err)
	}
	for _, upload := range expired {
		if err := s.store.DeleteTemporary(ctx, upload.path); err != nil {
			return result, err
		}
		updated, err := pool.ExecContext(ctx, "UPDATE pending_uploads SET state = 'failed' "+
			"WHERE id = $1 AND state IN ('receiving', 'staged')", upload.id)
		if err != nil {
			return result, dbError(err)
		}
		count, err := updated.RowsAffected()
		if err != nil {
			return result, dbError(err)
		}
		result.ExpiredUploads += uint64(count)
	}

	quarantineCutoff := saturatingSub(nowMillis, quarantineMillis)
	objects, err := s.store.Blobs(ctx)
	if err != nil {
		return result, err
	}
	inventory := make(map[string]BlobObject, len(objects))
	for _, object := range objects {
		inventory[object.StorageKey] = object
	}
	type quarantinedBlob struct {
		id, storageKey string
		deleted        bool
	}
	var quarantined []quarantinedBlob
	if err := queryRows(ctx, pool, func(rows *sql.Rows) error {
		var blob quarantinedBlob
		var deletedAt sql.NullInt64
		if err := rows.Scan(&blob.id, &blob.storageKey, &deletedAt); err != nil {
			return err
		}
		blob.deleted = deletedAt.Valid
		quarantined = append(quarantined, blob)
		return nil
	}, "SELECT id, storage_key, deleted_at FROM attachment_blobs WHERE quarantine_until <= $1", nowMillis); err != nil {
		return result, dbError(err)
	}
	for _, blob := range quarantined {
		delete(inventory, blob.storageKey)
		// The checks before the write transaction only save work and keep the store out of it: the transaction
		// decides again.
		var references int64
		if err := pool.QueryRowContext(ctx, BlobReferenceCount, blob.id, blob.id).Scan(&references); err != nil {
			return result, dbError(err)
		}
		if references > 0 {
			continue
		}
		// A deleted blob has no object: it went when the blob was deleted (reconcile removed it as untracked).
		if !blob.deleted {
			modified, found, err := s.store.BlobModifiedAt(ctx, blob.storageKey)
			if err != nil {
				return result, err
			}
			if found && modified > quarantineCutoff {
				continue
			}
		}
		removed, err := s.removeQuarantined(ctx, blob.id, blob.storageKey, nowMillis)
		if err != nil {
			return result, err
		}
		if removed == 0 {
			continue
		}
		result.DeletedBlobs += uint64(removed)
		if !blob.deleted {
			// Only after the row is gone, and outside the transaction. An upload of the same bytes on another
			// server may already have a new row for this key: in S3 a release only refreshes the object, and
			// without S3 there is one server, where the operation lock keeps uploads out of a reconcile.
			// A release that fails leaves an untracked file, which a later reconcile deletes.
			if err := s.store.Release(ctx, blob.storageKey); err != nil {
				slog.Warn("a file that nothing uses could not be released", "storage_key", blob.storageKey,
					"error", err)
			}
		}
	}

	untracked := make([]BlobObject, 0, len(inventory))
	for _, object := range inventory {
		untracked = append(untracked, object)
	}
	const tracked = "SELECT COUNT(*) FROM attachment_blobs WHERE storage_key = $1"
	for _, object := range untracked {
		untrackedCutoff := saturatingSub(nowMillis, max(quarantineMillis, object.KeepUntrackedMillis))
		if object.ModifiedAtMillis > untrackedCutoff {
			continue
		}
		var count int64
		if err := pool.QueryRowContext(ctx, tracked, object.StorageKey).Scan(&count); err != nil {
			return result, dbError(err)
		}
		if count > 0 {
			continue
		}
		modified, found, err := s.store.BlobModifiedAt(ctx, object.StorageKey)
		if err != nil {
			return result, err
		}
		if found && modified > untrackedCutoff {
			continue
		}
		deleted, err := s.deleteUntracked(ctx, object.StorageKey)
		if err != nil {
			return result, err
		}
		if deleted {
			result.DeletedUntrackedFiles++
		}
	}
	temporary, err := s.store.TemporaryFiles(ctx)
	if err != nil {
		return result, err
	}
	for _, object := range temporary {
		if object.ModifiedAtMillis <= quarantineCutoff {
			if err := s.store.DeleteTemporary(ctx, object.Path); err != nil {
				return result, err
			}
		}
	}
	return result, nil
}

func (s *UploadService) removeQuarantined(ctx context.Context, blobID, storageKey string, nowMillis int64) (int64, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return 0, dbError(err)
	}
	defer tx.Rollback()
	var references int64
	if err := tx.QueryRowContext(ctx, BlobReferenceCount, blobID, blobID).Scan(&references); err != nil {
		return 0, dbError(err)
	}
	var removed int64
	if references == 0 {
		// An upload that claimed the row meanwhile moved its quarantine, so the row stays.
		result, err := tx.ExecContext(ctx, "DELETE FROM attachment_blobs "+
			"WHERE id = $1 AND quarantine_until <= $2 AND storage_key = $3", blobID, nowMillis, storageKey)
		if err != nil {
			return 0, dbError(err)
		}
		if removed, err = result.RowsAffected(); err != nil {
			return 0, dbError(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, dbError(err)
	}
	return removed, nil
}

func (s *UploadService) deleteUntracked(ctx context.Context, storageKey string) (bool, error) {
	tx, err := s.database.ImmediateTransaction(ctx)
	if err != nil {
		return false, dbError(err)
	}
	defer tx.Rollback()
	var count int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM attachment_blobs WHERE storage_key = $1", storageKey).Scan(&count); err != nil {
		return false, dbError(err)
	}
	deleted := false
	if count == 0 {
		// The one store call inside a write transaction. An upload commits its blob row (a serialized write)
		// before it writes or refreshes the object. With the write lock held from the check above to the end of
		// the delete, no upload on any server can adopt this object in between; a delete after the lock is
		// released could remove an object that an upload just adopted.
		if err := s.store.Delete(ctx, storageKey); err != nil {
			return false, err
		}
		deleted = true
	}
	if err := tx.Commit(); err != nil {
		return false, dbError(err)
	}
	return deleted, nil
}

func queryRows(ctx context.Context, pool *sql.DB, scan func(*sql.Rows) error, query string, args ...any) error {
	rows, err := pool.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// DownloadMetadataFor is the response headers of a blob. Sniffing keeps unknown bytes as
// `application/octet-stream`, and `nosniff` then stops a `<video>` or `<audio>` from playing, so the stored name's
// extension picks a player type. PDF stays `application/pdf` and an attachment: the editor shows it from a blob,
// not this URL.
func DownloadMetadataFor(mediaType, displayName string) DownloadMetadata {
	contentType := presentedMediaType(mediaType, displayName)
	disposition, kind := DispositionAttachment, "attachment"
	if servesInline(contentType) {
		disposition, kind = DispositionInline, "inline"
	}
	return DownloadMetadata{
		ContentType:         contentType,
		Disposition:         disposition,
		ContentDisposition:  kind + "; filename=\"" + headerFilename(displayName) + "\"",
		XContentTypeOptions: "nosniff",
	}
}

// Download authorizes, then opens the blob (or the "Deleted file" image).
func (s *UploadService) Download(ctx context.Context, authorize func(context.Context) (AuthorizedAttachment, error)) (*BlobDownload, error) {
	attachment, err := authorize(ctx)
	if err != nil {
		return nil, err
	}
	if attachment.Deleted {
		return &BlobDownload{
			Reader: io.NopCloser(bytes.NewReader([]byte(deletedFileSVG))),
			Metadata: DownloadMetadata{
				ContentType:         "image/svg+xml",
				Disposition:         DispositionInline,
				ContentDisposition:  "inline; filename=\"deleted-file.svg\"",
				XContentTypeOptions: "nosniff",
			},
			Deleted: true,
		}, nil
	}
	metadata := DownloadMetadataFor(attachment.MediaType, attachment.DisplayName)
	reader, err := s.store.Open(ctx, attachment.StorageKey)
	if err != nil {
		return nil, err
	}
	return &BlobDownload{Reader: reader, Metadata: metadata}, nil
}

func safeDisplayName(value string) (string, error) {
	if strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return "", ErrInvalidDisplayName
	}
	name := value
	if index := strings.LastIndexAny(name, "/\\"); index >= 0 {
		name = name[index+1:]
	}
	name = strings.TrimFunc(name, unicode.IsSpace)
	if name == "" || len(name) > 255 {
		return "", ErrInvalidDisplayName
	}
	return name, nil
}

// shrinkStaged is the staged file as a smaller WebP, when it is a large JPEG, PNG or WebP that ShrinkImage can
// make smaller; nil otherwise.
func shrinkStaged(path, mediaType string, sizeBytes uint64) ([]byte, error) {
	if sizeBytes < ShrinkMinBytes || !slices.Contains([]string{"image/jpeg", "image/png", "image/webp"}, mediaType) {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, ioError(path, err)
	}
	shrinking <- struct{}{}
	defer func() { <-shrinking }()
	smaller, _ := ShrinkImage(data)
	return smaller, nil
}

// withExtension: `photo.png` -> `photo.webp`. Keeps the name when the result would be longer than a display name
// may be.
func withExtension(name, extension string) string {
	stem := name
	if index := strings.LastIndexByte(name, '.'); index > 0 {
		stem = name[:index]
	}
	renamed := stem + "." + extension
	if len(renamed) > 255 {
		return name
	}
	return renamed
}

func headerFilename(value string) string {
	var filename strings.Builder
	count := 0
	for _, character := range value {
		if count == 255 {
			break
		}
		count++
		switch {
		case character == '"' || character == '\\' || unicode.IsControl(character) || character > unicode.MaxASCII:
			filename.WriteByte('_')
		default:
			filename.WriteRune(character)
		}
	}
	return filename.String()
}

// presentedMediaType: `octet-stream` plus a known extension becomes a player type. Any other stored type is kept
// (a sniffed `text/html` must not become `text/plain` because the name says `.txt`).
func presentedMediaType(mediaType, displayName string) string {
	if mediaType != "application/octet-stream" {
		return mediaType
	}
	extension, ok := fileExtension(displayName)
	if !ok {
		return mediaType
	}
	switch extension {
	case "mp4", "m4v":
		return "video/mp4"
	case "webm":
		return "video/webm"
	case "mov":
		return "video/quicktime"
	case "ogv":
		return "video/ogg"
	case "mp3":
		return "audio/mpeg"
	case "wav":
		return "audio/wav"
	case "ogg", "oga":
		return "audio/ogg"
	case "m4a", "aac":
		return "audio/mp4"
	case "flac":
		return "audio/flac"
	case "opus":
		return "audio/opus"
	case "txt", "md", "markdown", "csv", "json", "log", "yaml", "yml", "tsv", "xml":
		return "text/plain; charset=utf-8"
	}
	return mediaType
}

func fileExtension(name string) (string, bool) {
	index := strings.LastIndexByte(name, '.')
	if index < 0 {
		return "", false
	}
	extension := name[index+1:]
	if extension == "" || len(extension) > 8 || !isASCIIAlphanumeric(extension) {
		return "", false
	}
	return asciiLower(extension), true
}

// servesInline: images, video, audio and plain text can be shown in the page. HTML, SVG and PDF cannot.
func servesInline(mediaType string) bool {
	return slices.Contains(InlineImageTypes[:], mediaType) || strings.HasPrefix(mediaType, "video/") ||
		strings.HasPrefix(mediaType, "audio/") || strings.HasPrefix(mediaType, "text/plain")
}
