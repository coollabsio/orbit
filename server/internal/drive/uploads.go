package drive

// Resumable uploads into a drive: tus 1.0 (core, creation, termination, expiration) under
// /api/v1/workspaces/{workspace_id}/drive/uploads (and the same on the public API).
//
// A client creates an upload (drive, folder, name, size), then sends the bytes in PATCH chunks. A chunk goes to a
// temp file first, and only a complete chunk is written on: appended to a staging file in the blob store's
// temporary directory, or sent as a part of an S3 multipart upload when new files go to S3. The state (offset, part
// ETags) lives in drive_uploads, so with S3 any server can continue an upload. A PATCH leases the upload while it
// writes, so two requests (on any servers) never write the same offset. When the offset reaches the length, the
// last PATCH joins the S3 parts into the staging object, creates the drive_items row (processing, no blob yet) and
// queues drive.finalize, which moves the bytes into the blob store.
//
// No transaction holds a network call or a file write: each one only takes or moves the lease and the offset.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/coollabsio/orbit/server/internal/httpx"
	instancesettings "github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const (
	// TusVersion is the only protocol version.
	TusVersion    = "1.0.0"
	tusExtensions = "creation,termination,expiration"
	// FinalizeJob moves a finished upload into the blob store.
	FinalizeJob = "drive.finalize"
	// ExpireJob is the hourly job that removes uploads nobody finished.
	ExpireJob = "drive.uploads.expire"
	// An upload nobody finished is removed this long after its last chunk (or its creation)…
	uploadExpiryMillis int64 = 24 * 60 * 60 * 1000
	// …and at the latest this long after it was created, however slowly its chunks come in.
	uploadMaxAgeMillis int64 = 7 * 24 * 60 * 60 * 1000
	// How long a PATCH holds the upload while it writes a chunk. A server that dies keeps it this long.
	leaseMillis int64 = 5 * 60 * 1000
	// S3's smallest part (all but the last).
	s3MinPart uint64 = 5 * 1024 * 1024
	// S3's largest part number.
	s3MaxParts = 10_000
	// Rows that one expiry transaction deletes.
	expireBatch = 200
	// How long after its expiry a finished upload whose item is still processing counts as stuck.
	staleMillis   int64 = 24 * 60 * 60 * 1000
	uploadColumns       = "id, workspace_id, user_id, drive_id, parent_id, name, declared_media_type, size, " +
		"upload_offset, storage, staging_key, s3_upload_id, parts, item_id, created_at, expires_at"
	// itemHeader names the drive item of a finished upload.
	itemHeader = "Orbit-Item-Id"
)

// healWait is how long a HEAD (or an empty PATCH) waits for a completion before it answers 423; well below the
// request timeout.
var healWait = 20 * time.Second

// FinalizeKind is the job kind of FinalizeJob.
func FinalizeKind() jobs.JobKind { return jobs.NewJobKind(FinalizeJob).WithConcurrencyLimit(2) }

// Where the bytes of an upload are staged until they are finalized: a file in the blob store's temporary directory
// (one server), a multipart upload in the installation's bucket, or one in the workspace's own bucket.
const (
	storageLocal       = "local"
	storageS3          = "s3"
	storageWorkspaceS3 = "workspace_s3"
)

// uploadPart is an uploaded S3 part.
type uploadPart struct {
	N    uint32 `json:"n"`
	ETag string `json:"etag"`
}

type uploadRow struct {
	id          id.ID
	workspaceID id.ID
	// The uploader.
	userID            id.ID
	driveID           id.ID
	parentID          *id.ID
	name              string
	declaredMediaType *string
	size              uint64
	offset            uint64
	storage           string
	stagingKey        string
	s3UploadID        *string
	parts             []uploadPart
	itemID            *id.ID
	createdAt         int64
	expiresAt         int64
}

type rowScanner interface{ Scan(dest ...any) error }

func scanUpload(row rowScanner) (*uploadRow, error) {
	var u uploadRow
	var size, offset int64
	var parts string
	if err := row.Scan(&u.id, &u.workspaceID, &u.userID, &u.driveID, &u.parentID, &u.name, &u.declaredMediaType,
		&size, &offset, &u.storage, &u.stagingKey, &u.s3UploadID, &parts, &u.itemID, &u.createdAt,
		&u.expiresAt); err != nil {
		return nil, err
	}
	if size < 0 || offset < 0 {
		return nil, errors.New("a drive upload has a negative size or offset")
	}
	switch u.storage {
	case storageLocal, storageS3, storageWorkspaceS3:
	default:
		return nil, fmt.Errorf("unknown drive upload storage %s", u.storage)
	}
	u.size, u.offset = uint64(size), uint64(offset)
	if err := json.Unmarshal([]byte(parts), &u.parts); err != nil {
		return nil, err
	}
	return &u, nil
}

// StorageError is a failure of the disk or the bucket (500); a completion that hits one answers 423.
type StorageError struct{ Err error }

func (e *StorageError) Error() string { return "storage: " + e.Err.Error() }
func (e *StorageError) Unwrap() error { return e.Err }

func storageFailure(err error) error {
	if err == nil {
		return nil
	}
	return &StorageError{Err: err}
}

func tusBadRequest(code string) *httpx.Error {
	return httpx.NewError(http.StatusBadRequest, code, "Upload request not accepted",
		"The upload request is not valid for this upload.")
}

func tusTooLong() *httpx.Error {
	return httpx.NewError(http.StatusRequestEntityTooLarge, "upload_length_exceeded", "Upload too long",
		"The bytes go past the length declared for this upload.")
}

func tusUnsupportedType() *httpx.Error {
	return httpx.NewError(http.StatusUnsupportedMediaType, "unsupported_media_type", "Unsupported media type",
		"Upload chunks use the content type application/offset+octet-stream.")
}

// tusLocked: the upload is being completed, or its completion hit a passing error; the client retries.
func tusLocked() *httpx.Error {
	return httpx.NewError(http.StatusLocked, "upload_locked", "Upload is being completed",
		"The upload is being completed. Try again shortly.")
}

func isConflict(err error, code string) bool {
	var c *ConflictError
	return errors.As(err, &c) && c.Code == code
}

// final: an error that a retry of the completion cannot fix (404, 403, 409 other than busy, 413, 422, a problem).
func final(err error) bool {
	var conflictError *ConflictError
	var unprocessableError *UnprocessableError
	var validationError *ValidationError
	var routeError *httpx.Error
	return errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden) || errors.Is(err, ErrQuotaExceeded) ||
		errors.Is(err, ErrTooLarge) || errors.As(err, &unprocessableError) || errors.As(err, &validationError) ||
		errors.As(err, &routeError) || (errors.As(err, &conflictError) && conflictError.Code != "upload_busy")
}

// retryCompletion: a completion that ran into a passing error (a busy lease, the database, or a storage call whose
// outcome is unknown, such as an S3 join that timed out) answers 423 Locked: the bytes are all in, so the client
// asks again (HEAD, then an empty PATCH) and the next completion tries once more.
func retryCompletion(err error, uploadID id.ID) error {
	if err == nil || final(err) {
		return err
	}
	if !isConflict(err, "upload_busy") {
		slog.Warn("completing a drive upload failed; the client retries", "error", err.Error(),
			"upload_id", uploadID.String())
	}
	return tusLocked()
}

// NewUpload is a new upload, as the client described it.
type NewUpload struct {
	DriveID   id.ID
	ParentID  *id.ID
	Name      string
	MediaType *string
	Size      uint64
}

// CreatedUpload is a created upload; Item is set for an empty file, which is complete at once.
type CreatedUpload struct {
	ID        id.ID
	ExpiresAt int64
	Item      *id.ID
}

// WrittenUpload is where an upload stands after a PATCH; Item is the drive item once the upload is complete.
type WrittenUpload struct {
	Offset    uint64
	Item      *id.ID
	ExpiresAt int64
}

// UploadStatus is the state of an upload for HEAD.
type UploadStatus struct {
	Offset, Length uint64
	ExpiresAt      int64
	Item           *id.ID
}

// Uploads is the drive_uploads repository: create, write, complete, end and expire uploads.
type Uploads struct {
	db      *db.Database
	store   *Store
	files   *files.UploadService
	storage *files.ObjectStorage
}

// NewUploads is the upload service of store, staging into the blob store of uploads (its temporary directory) or
// into the bucket that new files of the workspace go to.
func NewUploads(store *Store, uploads *files.UploadService, storage *files.ObjectStorage) *Uploads {
	return &Uploads{db: store.db, store: store, files: uploads, storage: storage}
}

// targetStorage is where a new upload of the workspace is staged: the tier that new blobs go to first.
func (u *Uploads) targetStorage(workspaceID id.ID) (string, *files.S3Bucket) {
	state := u.storage.Current()
	if own, ok := state.WorkspaceBuckets[workspaceID.String()]; ok && own.Active && own.Bucket != nil {
		return storageWorkspaceS3, own.Bucket
	}
	if state.Bucket != nil && state.Attachments {
		return storageS3, state.Bucket
	}
	return storageLocal, nil
}

// bucket is the bucket of an S3 upload while it is still configured.
func (u *Uploads) bucket(storage string, workspaceID id.ID) *files.S3Bucket {
	state := u.storage.Current()
	switch storage {
	case storageS3:
		return state.Bucket
	case storageWorkspaceS3:
		if own, ok := state.WorkspaceBuckets[workspaceID.String()]; ok {
			return own.Bucket
		}
	}
	return nil
}

// MaxFileBytes is the Drive file size limit.
func (u *Uploads) MaxFileBytes(ctx context.Context) (uint64, error) {
	return instancesettings.DriveMaxFileBytes(ctx, u.db.Pool())
}

// Create creates an upload: the caller needs Editor on the folder (or drive root), the size must be within the
// Drive limit and the storage quota. An empty file is complete at once.
func (u *Uploads) Create(ctx context.Context, workspaceID id.ID, actor *policy.Actor, upload NewUpload,
	requestID string) (CreatedUpload, error) {
	name, err := ItemName(upload.Name)
	if err != nil {
		return CreatedUpload{}, err
	}
	limit, err := u.MaxFileBytes(ctx)
	if err != nil {
		return CreatedUpload{}, err
	}
	if upload.Size > limit {
		return CreatedUpload{}, ErrTooLarge
	}
	if _, err := TargetRole(ctx, u.db.Pool(), workspaceID, actor, upload.DriveID, upload.ParentID); err != nil {
		return CreatedUpload{}, err
	}
	if upload.ParentID != nil {
		_, depth, err := chainStats(ctx, u.db.Pool(), *upload.ParentID, *upload.ParentID)
		if err != nil {
			return CreatedUpload{}, err
		}
		if depth+1 > MaxDepth {
			return CreatedUpload{}, unprocessable("too_deep")
		}
	}
	allowed, err := u.files.QuotaAllows(ctx, workspaceID, upload.Size)
	if err != nil {
		return CreatedUpload{}, storageFailure(err)
	}
	if !allowed {
		return CreatedUpload{}, ErrQuotaExceeded
	}
	if upload.Size > uint64(1<<63-1) {
		return CreatedUpload{}, ErrTooLarge
	}
	size := int64(upload.Size)

	uploadID := id.New()
	storage, bucket := u.targetStorage(workspaceID)
	stagingKey := "upload-drive-" + uploadID.String()
	if bucket != nil {
		stagingKey = "drive-uploads/" + workspaceID.String() + "/" + uploadID.String()
	}
	// Stage first: no network or disk work inside the transaction.
	var s3UploadID *string
	switch {
	case bucket != nil && upload.Size > 0:
		multipart, err := bucket.CreateMultipart(ctx, stagingKey)
		if err != nil {
			return CreatedUpload{}, storageFailure(err)
		}
		s3UploadID = &multipart
	case bucket != nil:
		// S3 cannot join zero parts: an empty file is a plain empty object.
		if err := bucket.PutBytes(ctx, stagingKey, nil); err != nil {
			return CreatedUpload{}, storageFailure(err)
		}
	default:
		path, err := u.files.TemporaryPathFor(uploadID)
		if err != nil {
			return CreatedUpload{}, storageFailure(err)
		}
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
		if err != nil {
			return CreatedUpload{}, storageFailure(err)
		}
		if err := file.Close(); err != nil {
			return CreatedUpload{}, storageFailure(err)
		}
	}
	now := timestamp.Now().Int64()
	expiresAt := now + uploadExpiryMillis
	if err := u.insert(ctx, workspaceID, actor, uploadID, upload, name, size, storage, stagingKey, s3UploadID, now,
		expiresAt); err != nil {
		staged := stagedBytes{id: uploadID, workspaceID: workspaceID, storage: storage, stagingKey: stagingKey,
			s3UploadID: s3UploadID}
		if cleanup := u.discard(context.WithoutCancel(ctx), staged); cleanup != nil {
			slog.Warn("could not remove the staging of a failed drive upload", "error", cleanup.Error(),
				"upload_id", uploadID.String())
		}
		return CreatedUpload{}, err
	}
	created := CreatedUpload{ID: uploadID, ExpiresAt: expiresAt}
	if upload.Size == 0 {
		// A client that hangs up cannot stop the completion with the lease taken.
		item, err := u.complete(context.WithoutCancel(ctx), workspaceID, actor, uploadID, nil, requestID)
		if err != nil {
			return CreatedUpload{}, err
		}
		created.Item = &item
	}
	return created, nil
}

func (u *Uploads) insert(ctx context.Context, workspaceID id.ID, actor *policy.Actor, uploadID id.ID,
	upload NewUpload, name string, size int64, storage, stagingKey string, s3UploadID *string,
	now, expiresAt int64) error {
	tx, err := u.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The bytes that open uploads will stage count toward the quota too, though no blob holds them yet.
	var quota, used, open int64
	if err := tx.QueryRowContext(ctx, "SELECT workspace_storage_quota_bytes, ("+files.WorkspaceStorageUsed+"), "+
		"(SELECT CAST(COALESCE(SUM(size), 0) AS BIGINT) FROM drive_uploads "+
		"WHERE workspace_id = $1 AND item_id IS NULL AND expires_at > $2) "+
		"FROM instance_settings WHERE id = 1", workspaceID.String(), now).Scan(&quota, &used, &open); err != nil {
		return err
	}
	if quota > 0 && saturatingAdd(saturatingAdd(used, open), size) > quota {
		return ErrQuotaExceeded
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO drive_uploads (id, workspace_id, user_id, drive_id, parent_id, "+
		"name, declared_media_type, size, upload_offset, storage, staging_key, s3_upload_id, parts, created_at, "+
		"expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 0, $9, $10, $11, '[]', $12, $13)",
		uploadID, workspaceID, actor.UserID, upload.DriveID, upload.ParentID, name, upload.MediaType, size, storage,
		stagingKey, s3UploadID, now, expiresAt); err != nil {
		return err
	}
	return tx.Commit()
}

func saturatingAdd(a, b int64) int64 {
	if b > 0 && a > (1<<63-1)-b {
		return 1<<63 - 1
	}
	return a + b
}

// find is the caller's upload: ErrNotFound for someone else's, an unknown or an expired unfinished one.
func (u *Uploads) find(ctx context.Context, workspaceID id.ID, actor *policy.Actor, uploadID id.ID) (*uploadRow,
	error) {
	upload, err := scanUpload(u.db.Pool().QueryRowContext(ctx, "SELECT "+uploadColumns+" FROM drive_uploads "+
		"WHERE id = $1 AND workspace_id = $2 AND user_id = $3", uploadID, workspaceID, actor.UserID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if upload.itemID == nil && upload.expiresAt <= timestamp.Now().Int64() {
		return nil, ErrNotFound
	}
	return upload, nil
}

// Status is the state of an upload for HEAD: offset, length, expiry and the item once it is complete. An upload
// whose bytes are all in but that has no item (its completion failed) is completed here, so a client that resumes
// with HEAD gets its file; a completion that still cannot be done answers its error.
func (u *Uploads) Status(ctx context.Context, workspaceID id.ID, actor *policy.Actor, uploadID id.ID,
	requestID string) (UploadStatus, error) {
	upload, err := u.find(ctx, workspaceID, actor, uploadID)
	if err != nil {
		return UploadStatus{}, err
	}
	if upload.itemID == nil && upload.offset == upload.size {
		item, err := u.heal(ctx, workspaceID, actor, uploadID, requestID)
		if err != nil {
			return UploadStatus{}, err
		}
		upload.itemID = &item
	}
	return UploadStatus{Offset: upload.offset, Length: upload.size, ExpiresAt: upload.expiresAt,
		Item: upload.itemID}, nil
}

// Write writes one PATCH body at offset. The body goes to a temp file; only a complete body (all of declared, the
// Content-Length) moves the offset.
func (u *Uploads) Write(ctx context.Context, workspaceID id.ID, actor *policy.Actor, uploadID id.ID, offset uint64,
	declared *uint64, body io.Reader, requestID string) (WrittenUpload, error) {
	upload, err := u.find(ctx, workspaceID, actor, uploadID)
	if err != nil {
		return WrittenUpload{}, err
	}
	if upload.itemID != nil {
		// Done already: a repeat of the last request learns the item again.
		if offset == upload.size && (declared == nil || *declared == 0) {
			return WrittenUpload{Offset: upload.size, Item: upload.itemID, ExpiresAt: upload.expiresAt}, nil
		}
		return WrittenUpload{}, conflict("upload_offset_mismatch")
	}
	if offset != upload.offset {
		return WrittenUpload{}, conflict("upload_offset_mismatch")
	}
	room := upload.size - offset
	if declared != nil && *declared > room {
		return WrittenUpload{}, tusTooLong()
	}
	if room == 0 {
		// Every byte is in, but the completion failed: an empty PATCH tries it again.
		item, err := u.heal(ctx, workspaceID, actor, uploadID, requestID)
		if err != nil {
			return WrittenUpload{}, err
		}
		return WrittenUpload{Offset: upload.size, Item: &item, ExpiresAt: upload.expiresAt}, nil
	}
	s3 := upload.storage != storageLocal
	tooSmall := func(length uint64) bool { return s3 && length < s3MinPart && offset+length < upload.size }
	if declared != nil && tooSmall(*declared) {
		return WrittenUpload{}, tusBadRequest("part_too_small")
	}
	temporary, received, err := u.receive(body, declared, room)
	if temporary != "" {
		defer u.removeTemporary(temporary)
	}
	if err != nil {
		return WrittenUpload{}, err
	}
	if received == 0 {
		return WrittenUpload{Offset: offset, ExpiresAt: upload.expiresAt}, nil
	}
	if tooSmall(received) {
		return WrittenUpload{}, tusBadRequest("part_too_small")
	}
	// The body is in. A client that hangs up now must not stop the rest with the lease taken or the chunk half
	// written.
	ctx = context.WithoutCancel(ctx)
	newOffset, expiresAt, lease, err := u.writeChunk(ctx, upload, actor, temporary, received)
	if err != nil {
		return WrittenUpload{}, err
	}
	written := WrittenUpload{Offset: newOffset, ExpiresAt: expiresAt}
	if lease != nil {
		item, err := u.complete(ctx, workspaceID, actor, uploadID, lease, requestID)
		if err != nil {
			// complete releases it too, except when it fails before it starts.
			u.release(ctx, upload, *lease)
			// The chunk is stored: a completion that may still succeed answers 423, not 500.
			return WrittenUpload{}, retryCompletion(err, uploadID)
		}
		written.Item = &item
	}
	return written, nil
}

func (u *Uploads) removeTemporary(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("could not delete the temp file of a drive upload chunk", "error", err.Error(), "path", path)
	}
}

// receive streams a PATCH body into a new temp file and returns its path (also on an error, for the caller to
// delete) with its length. A body that breaks off, or ends before declared, is refused.
func (u *Uploads) receive(body io.Reader, declared *uint64, room uint64) (string, uint64, error) {
	path, err := u.files.CreateTemporary()
	if err != nil {
		return "", 0, storageFailure(err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return path, 0, storageFailure(err)
	}
	defer file.Close()
	var received uint64
	buffer := make([]byte, 64*1024)
	for {
		count, readErr := body.Read(buffer)
		if count > 0 {
			received += uint64(count)
			if received > room {
				return path, received, tusTooLong()
			}
			if _, err := file.Write(buffer[:count]); err != nil {
				return path, received, storageFailure(err)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return path, received, tusBadRequest("upload_body_incomplete")
		}
	}
	if err := file.Close(); err != nil {
		return path, received, storageFailure(err)
	}
	if declared != nil && *declared != received {
		return path, received, tusBadRequest("upload_body_incomplete")
	}
	return path, received, nil
}

// writeChunk leases the upload at its offset, writes the chunk (outside any transaction) and moves the offset;
// each chunk moves the expiry to a day from now, at most uploadMaxAgeMillis after the creation. Returns the new
// offset and expiry, and the lease when the upload is now complete (the completion keeps it).
func (u *Uploads) writeChunk(ctx context.Context, upload *uploadRow, actor *policy.Actor, temporary string,
	received uint64) (uint64, int64, *int64, error) {
	expected := int64(upload.offset)
	now := timestamp.Now().Int64()
	lease := now + leaseMillis
	leased, err := u.leaseAtOffset(ctx, upload, actor, expected, lease, now)
	if err != nil {
		return 0, 0, nil, err
	}
	if !leased {
		var current int64
		err := u.db.Pool().QueryRowContext(ctx, "SELECT upload_offset FROM drive_uploads WHERE id = $1",
			upload.id).Scan(&current)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return 0, 0, nil, ErrNotFound
		case err != nil:
			return 0, 0, nil, err
		case current != expected:
			return 0, 0, nil, conflict("upload_offset_mismatch")
		}
		return 0, 0, nil, conflict("upload_busy")
	}

	parts, err := u.storeChunk(ctx, upload, temporary)
	if err != nil {
		u.release(ctx, upload, lease)
		return 0, 0, nil, err
	}
	offset := upload.offset + received
	complete := offset == upload.size
	committedAt := timestamp.Now().Int64()
	expiresAt := min(committedAt+uploadExpiryMillis, upload.createdAt+uploadMaxAgeMillis)
	encoded, err := json.Marshal(parts)
	if err != nil {
		u.release(ctx, upload, lease)
		return 0, 0, nil, err
	}
	var held *int64
	if complete {
		held = &lease
	}
	moved, err := u.moveOffset(ctx, upload, int64(offset), string(encoded), expiresAt, held, expected, lease,
		committedAt)
	if err != nil {
		u.release(ctx, upload, lease)
		return 0, 0, nil, err
	}
	if !moved {
		return 0, 0, nil, conflict("upload_offset_mismatch")
	}
	return offset, expiresAt, held, nil
}

// leaseAtOffset checks that the caller may still add files there (404 without access, 403 with a lower role) and
// leases the upload at offset expected. A folder in the trash still takes the bytes: the completion waits until it
// is restored.
func (u *Uploads) leaseAtOffset(ctx context.Context, upload *uploadRow, actor *policy.Actor, expected, lease,
	now int64) (bool, error) {
	tx, err := u.db.WorkspaceTransaction(ctx, upload.workspaceID.String())
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var role Role
	if upload.parentID != nil {
		role, err = RoleOnItem(ctx, tx, upload.workspaceID, actor, *upload.parentID)
	} else {
		role, err = RoleOnDrive(ctx, tx, upload.workspaceID, actor, upload.driveID)
	}
	if err != nil {
		return false, err
	}
	if role == RoleNone {
		return false, ErrNotFound
	}
	if !role.CanEdit() {
		return false, ErrForbidden
	}
	result, err := tx.ExecContext(ctx, "UPDATE drive_uploads SET lease_until = $1 WHERE id = $2 "+
		"AND upload_offset = $3 AND item_id IS NULL AND expires_at > $4 "+
		"AND (lease_until IS NULL OR lease_until < $4)", lease, upload.id, expected, now)
	if err != nil {
		return false, err
	}
	leased, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return leased > 0, tx.Commit()
}

// moveOffset moves the offset under the lease. Only the holder of this lease moves it: a request whose lease ran
// out lost the chunk. An upload that expired meanwhile stays expired (the expiry job may have removed its staging).
func (u *Uploads) moveOffset(ctx context.Context, upload *uploadRow, offset int64, parts string, expiresAt int64,
	held *int64, expected, lease, now int64) (bool, error) {
	tx, err := u.db.WorkspaceTransaction(ctx, upload.workspaceID.String())
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE drive_uploads SET upload_offset = $1, parts = $2, expires_at = $3, "+
		"lease_until = $4 WHERE id = $5 AND upload_offset = $6 AND lease_until = $7 AND expires_at > $8",
		offset, parts, expiresAt, held, upload.id, expected, lease, now)
	if err != nil {
		return false, err
	}
	moved, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return moved > 0, tx.Commit()
}

// takeLease takes the lease of an unfinished upload, for its completion or its termination. 409 upload_busy while
// another request holds it, 409 upload_complete once it has its item.
func (u *Uploads) takeLease(ctx context.Context, upload *uploadRow) (int64, error) {
	now := timestamp.Now().Int64()
	lease := now + leaseMillis
	leased, err := func() (bool, error) {
		tx, err := u.db.WorkspaceTransaction(ctx, upload.workspaceID.String())
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		result, err := tx.ExecContext(ctx, "UPDATE drive_uploads SET lease_until = $1 WHERE id = $2 "+
			"AND item_id IS NULL AND expires_at > $3 AND (lease_until IS NULL OR lease_until < $3)",
			lease, upload.id, now)
		if err != nil {
			return false, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		return count > 0, tx.Commit()
	}()
	if err != nil {
		return 0, err
	}
	if leased {
		return lease, nil
	}
	var item *id.ID
	var expiresAt int64
	err = u.db.Pool().QueryRowContext(ctx, "SELECT item_id, expires_at FROM drive_uploads WHERE id = $1",
		upload.id).Scan(&item, &expiresAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, ErrNotFound
	case err != nil:
		return 0, err
	case item != nil:
		return 0, conflict("upload_complete")
	case expiresAt <= now:
		return 0, ErrNotFound
	}
	return 0, conflict("upload_busy")
}

// release ends a lease after a failed step, so the client can retry at once. A failure is logged: the lease runs
// out by itself.
func (u *Uploads) release(ctx context.Context, upload *uploadRow, lease int64) {
	err := func() error {
		tx, err := u.db.WorkspaceTransaction(ctx, upload.workspaceID.String())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "UPDATE drive_uploads SET lease_until = NULL WHERE id = $1 "+
			"AND lease_until = $2", upload.id, lease); err != nil {
			return err
		}
		return tx.Commit()
	}()
	if err != nil {
		slog.Warn("could not release the lease of a drive upload", "error", err.Error(),
			"upload_id", upload.id.String())
	}
}

// storeChunk writes the chunk at the upload's offset and returns the S3 parts with it.
func (u *Uploads) storeChunk(ctx context.Context, upload *uploadRow, temporary string) ([]uploadPart, error) {
	parts := append([]uploadPart{}, upload.parts...)
	if upload.storage == storageLocal {
		staging, err := u.files.TemporaryPathFor(upload.id)
		if err != nil {
			return nil, storageFailure(err)
		}
		return parts, storageFailure(appendChunk(staging, temporary, upload.offset))
	}
	if len(parts) >= s3MaxParts {
		return nil, tusBadRequest("too_many_parts")
	}
	number := uint32(len(parts) + 1)
	bucket := u.bucket(upload.storage, upload.workspaceID)
	if bucket == nil || upload.s3UploadID == nil {
		return nil, storageFailure(errors.New("the bucket of the upload is no longer configured"))
	}
	etag, err := bucket.UploadPart(ctx, upload.stagingKey, *upload.s3UploadID, number, temporary)
	if err != nil {
		return nil, storageFailure(err)
	}
	return append(parts, uploadPart{N: number, ETag: etag}), nil
}

// appendChunk writes the file temporary at offset of the staging file. Bytes past the offset are from a write
// whose offset never moved: they go.
func appendChunk(staging, temporary string, offset uint64) error {
	file, err := os.OpenFile(staging, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := file.Truncate(int64(offset)); err != nil {
		return err
	}
	if _, err := file.Seek(int64(offset), io.SeekStart); err != nil {
		return err
	}
	chunk, err := os.Open(temporary)
	if err != nil {
		return err
	}
	defer chunk.Close()
	if _, err := io.Copy(file, chunk); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	return file.Close()
}

// complete finishes an upload whose bytes are all in, under its lease (lease, or a new one): joins the S3 parts,
// then creates the processing drive item, links it and queues drive.finalize, in one transaction. The caller still
// needs Editor on the folder, which must be live; otherwise the lease goes and the upload stays (a HEAD or an empty
// PATCH tries again) until it expires. A repeat returns the item of the first run.
func (u *Uploads) complete(ctx context.Context, workspaceID id.ID, actor *policy.Actor, uploadID id.ID, lease *int64,
	requestID string) (id.ID, error) {
	upload, err := u.find(ctx, workspaceID, actor, uploadID)
	if err != nil {
		return id.ID{}, err
	}
	if upload.itemID != nil {
		return *upload.itemID, nil
	}
	if upload.offset != upload.size {
		return id.ID{}, conflict("upload_offset_mismatch")
	}
	var held int64
	if lease != nil {
		held = *lease
	} else {
		held, err = u.takeLease(ctx, upload)
		if isConflict(err, "upload_complete") {
			// A parallel completion won.
			upload, err := u.find(ctx, workspaceID, actor, uploadID)
			if err != nil {
				return id.ID{}, err
			}
			if upload.itemID == nil {
				return id.ID{}, ErrNotFound
			}
			return *upload.itemID, nil
		}
		if err != nil {
			return id.ID{}, err
		}
	}
	item, err := u.completeLeased(ctx, upload, actor, held, requestID)
	if err != nil {
		u.release(ctx, upload, held)
	}
	return item, err
}

// heal completes an upload whose bytes are all in, for a client that resumes (HEAD, or an empty PATCH at the full
// length). tus-js-client starts a new upload on any answer but 2xx and 423, so only a final answer (404, 403, 422)
// may go out: a completion that is running elsewhere, takes longer than healWait or hits a passing error answers
// 423 Locked, and the client asks again. A completion that outlives the wait keeps running.
func (u *Uploads) heal(ctx context.Context, workspaceID id.ID, actor *policy.Actor, uploadID id.ID,
	requestID string) (id.ID, error) {
	type result struct {
		item id.ID
		err  error
	}
	done := make(chan result, 1)
	detached := context.WithoutCancel(ctx)
	go func() {
		item, err := u.complete(detached, workspaceID, actor, uploadID, nil, requestID)
		done <- result{item, err}
	}()
	timer := time.NewTimer(healWait)
	defer timer.Stop()
	select {
	case completed := <-done:
		return completed.item, retryCompletion(completed.err, uploadID)
	case <-timer.C:
		return id.ID{}, tusLocked()
	}
}

func (u *Uploads) completeLeased(ctx context.Context, upload *uploadRow, actor *policy.Actor, lease int64,
	requestID string) (id.ID, error) {
	workspaceID := upload.workspaceID
	if upload.s3UploadID != nil {
		bucket := u.bucket(upload.storage, workspaceID)
		if bucket == nil {
			return id.ID{}, storageFailure(errors.New("the bucket of the upload is no longer configured"))
		}
		parts := make([]files.CompletedPart, len(upload.parts))
		for i, part := range upload.parts {
			parts[i] = files.CompletedPart{Number: part.N, ETag: part.ETag}
		}
		if err := bucket.CompleteMultipart(ctx, upload.stagingKey, *upload.s3UploadID, parts,
			upload.size); err != nil {
			// A join that ran before (its transaction failed after) left the object in place. Otherwise the outcome
			// is unknown (a join that timed out may still finish in S3): 423, and the client asks again.
			if _, joined, headErr := bucket.LastModified(ctx, upload.stagingKey); headErr != nil || !joined {
				return id.ID{}, storageFailure(err)
			}
		}
	}

	now := timestamp.Now()
	itemID := id.New()
	tx, err := u.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return id.ID{}, err
	}
	defer tx.Rollback()
	// Still ours, unfinished and not expired: the lease could have run out during the S3 join.
	var currentItem, parentNow *id.ID
	var held *int64
	var expiresAt int64
	err = tx.QueryRowContext(ctx, "SELECT item_id, lease_until, expires_at, parent_id FROM drive_uploads "+
		"WHERE id = $1", upload.id).Scan(&currentItem, &held, &expiresAt, &parentNow)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return id.ID{}, ErrNotFound
	case err != nil:
		return id.ID{}, err
	case currentItem != nil:
		return *currentItem, nil
	case held == nil || *held != lease:
		return id.ID{}, conflict("upload_busy")
	case expiresAt <= now.Int64():
		return id.ID{}, ErrNotFound
	}
	// The folder was deleted meanwhile (the row's parent became NULL): 404, never a file at the root.
	if upload.parentID != nil && parentNow == nil {
		return id.ID{}, ErrNotFound
	}
	// The file goes to the folder's drive now: the folder may have moved to another drive meanwhile, and the role
	// is checked there.
	driveID := upload.driveID
	if upload.parentID != nil {
		err := tx.QueryRowContext(ctx, "SELECT drive_id FROM drive_items WHERE id = $1 AND workspace_id = $2",
			*upload.parentID, workspaceID).Scan(&driveID)
		if errors.Is(err, sql.ErrNoRows) {
			return id.ID{}, ErrNotFound
		}
		if err != nil {
			return id.ID{}, err
		}
	}
	if _, err := TargetRole(ctx, tx, workspaceID, actor, driveID, upload.parentID); err != nil {
		return id.ID{}, err
	}
	if upload.parentID != nil {
		_, depth, err := chainStats(ctx, tx, *upload.parentID, *upload.parentID)
		if err != nil {
			return id.ID{}, err
		}
		if depth+1 > MaxDepth {
			return id.ID{}, unprocessable("too_deep")
		}
	}
	name, err := UniqueName(ctx, tx, driveID, upload.parentID, upload.name, true)
	if err != nil {
		return id.ID{}, err
	}
	size := int64(upload.size)
	if _, err := tx.ExecContext(ctx, "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, "+
		"name_key, media_type, byte_size, status, created_by, updated_by, created_at, updated_at, version) "+
		"VALUES ($1, $2, $3, $4, 'file', $5, $6, $7, $8, 'processing', $9, $9, $10, $10, 0)",
		itemID, workspaceID, driveID, upload.parentID, name, NameKey(name), upload.declaredMediaType, size,
		actor.UserID, now); err != nil {
		return id.ID{}, err
	}
	// The S3 parts are joined now: no multipart upload is left to abort.
	if _, err := tx.ExecContext(ctx, "UPDATE drive_uploads SET item_id = $1, drive_id = $2, s3_upload_id = NULL, "+
		"lease_until = NULL WHERE id = $3", itemID, driveID, upload.id); err != nil {
		return id.ID{}, err
	}
	payload, err := json.Marshal(map[string]string{"upload_id": upload.id.String()})
	if err != nil {
		return id.ID{}, err
	}
	if _, err := jobs.EnqueueIn(ctx, tx, jobs.NewJob(FinalizeKind(), payload, now).
		WithWorkspace(workspaceID.String())); err != nil {
		return id.ID{}, err
	}
	if err := RecordItem(ctx, tx, workspaceID, actor, "drive.file_uploaded", itemID, requestID,
		map[string]any{"drive_id": driveID, "parent_id": upload.parentID, "byte_size": size}, now); err != nil {
		return id.ID{}, err
	}
	recipients, err := Audience(ctx, tx, workspaceID, itemID)
	if err != nil {
		return id.ID{}, err
	}
	if err := tx.Commit(); err != nil {
		return id.ID{}, err
	}
	u.store.PublishItemChanged(ctx, workspaceID, recipients, driveID, itemID)
	return itemID, nil
}

// Terminate ends an unfinished upload (tus termination) under its lease: its staging goes, then its row. 409
// upload_busy while a PATCH or a completion holds it. A client that hangs up cannot leave the lease taken.
func (u *Uploads) Terminate(ctx context.Context, workspaceID id.ID, actor *policy.Actor, uploadID id.ID) error {
	upload, err := u.find(ctx, workspaceID, actor, uploadID)
	if err != nil {
		return err
	}
	if upload.itemID != nil {
		return conflict("upload_complete")
	}
	ctx = context.WithoutCancel(ctx)
	lease, err := u.takeLease(ctx, upload)
	if err != nil {
		return err
	}
	if err := u.discard(ctx, stagedOf(upload)); err != nil {
		u.release(ctx, upload, lease)
		return err
	}
	tx, err := u.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "DELETE FROM drive_uploads WHERE id = $1 AND item_id IS NULL "+
		"AND lease_until = $2", uploadID, lease)
	if err != nil {
		return err
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if deleted == 0 {
		// The lease ran out during the staging delete and another request took the upload.
		return conflict("upload_busy")
	}
	return nil
}

// stagedBytes is what discard needs of an upload.
type stagedBytes struct {
	id          id.ID
	workspaceID id.ID
	storage     string
	stagingKey  string
	s3UploadID  *string
}

func stagedOf(upload *uploadRow) stagedBytes {
	return stagedBytes{id: upload.id, workspaceID: upload.workspaceID, storage: upload.storage,
		stagingKey: upload.stagingKey, s3UploadID: upload.s3UploadID}
}

// discard removes the staged bytes: the local staging file, or the S3 multipart upload and staging object.
func (u *Uploads) discard(ctx context.Context, staged stagedBytes) error {
	if staged.storage == storageLocal {
		path, err := u.files.TemporaryPathFor(staged.id)
		if err != nil {
			return storageFailure(err)
		}
		return storageFailure(u.files.DeleteTemporary(ctx, path))
	}
	bucket := u.bucket(staged.storage, staged.workspaceID)
	if bucket == nil {
		// Nothing can reach the bucket any more; its lifecycle rules have to clean up.
		slog.Warn("the bucket of a drive upload is gone; leaving its parts", "upload_id", staged.id.String())
		return nil
	}
	if staged.s3UploadID != nil {
		if err := bucket.AbortMultipart(ctx, staged.stagingKey, *staged.s3UploadID); err != nil {
			return storageFailure(err)
		}
	}
	return storageFailure(bucket.Delete(ctx, staged.stagingKey))
}

// expirePass is the rows that one pass of Expire removes.
type expirePass int

const (
	// Uploads nobody finished.
	passUnfinished expirePass = iota
	// Finished uploads whose item is ready or failed, left by a finalize whose cleanup failed.
	passFinished
	// Finished uploads whose item is still processing a day after the upload expired: no finalize can still run
	// (its retries end well before), so the item fails.
	passStale
)

// Expire removes the uploads that expired unfinished (expires_at passed, no item), in batches: the staging first,
// then the rows. Also removes the expired rows of finished uploads whose item is no longer processing, which the
// finalize job left when its cleanup failed, and fails the items of finished uploads stuck in processing. Safe to
// run again: a row whose staging could not be removed stays for the next run. Returns how many uploads went.
func (u *Uploads) Expire(ctx context.Context, now timestamp.Millis) (int64, error) {
	var removed int64
	for _, pass := range []struct {
		pass expirePass
		now  int64
	}{{passUnfinished, now.Int64()}, {passFinished, now.Int64()}, {passStale, now.Int64() - staleMillis}} {
		count, err := u.expirePass(ctx, pass.now, pass.pass)
		if err != nil {
			return removed, err
		}
		removed += count
	}
	return removed, nil
}

// expirePass is one pass of Expire: the rows with expires_at <= now of the kind pass.
func (u *Uploads) expirePass(ctx context.Context, now int64, pass expirePass) (int64, error) {
	which := map[expirePass]string{
		passUnfinished: "item_id IS NULL AND (lease_until IS NULL OR lease_until < $1)",
		passFinished: "item_id IS NOT NULL AND EXISTS (SELECT 1 FROM drive_items i " +
			"WHERE i.id = drive_uploads.item_id AND i.status <> 'processing')",
		passStale: "item_id IS NOT NULL AND EXISTS (SELECT 1 FROM drive_items i " +
			"WHERE i.id = drive_uploads.item_id AND i.status = 'processing')",
	}[pass]
	var removed int64
	after := ""
	for {
		uploads, err := u.expiredBatch(ctx, now, which, after)
		if err != nil {
			return removed, err
		}
		if len(uploads) == 0 {
			break
		}
		after = uploads[len(uploads)-1].id.String()
		var gone []id.ID
		for _, upload := range uploads {
			if pass == passStale {
				if err := u.failStale(ctx, upload); err != nil {
					slog.Warn("could not fail a stuck drive upload; retrying on the next run", "error", err.Error(),
						"upload_id", upload.id.String())
					continue
				}
			}
			if err := u.discard(ctx, stagedOf(upload)); err != nil {
				slog.Warn("could not remove an expired drive upload; retrying on the next run", "error", err.Error(),
					"upload_id", upload.id.String())
				continue
			}
			gone = append(gone, upload.id)
		}
		if len(gone) > 0 {
			count, err := u.deleteExpired(ctx, now, pass != passUnfinished, gone)
			if err != nil {
				return removed, err
			}
			removed += count
		}
		if len(uploads) < expireBatch {
			break
		}
	}
	return removed, nil
}

func (u *Uploads) expiredBatch(ctx context.Context, now int64, which, after string) ([]*uploadRow, error) {
	rows, err := u.db.Pool().QueryContext(ctx, "SELECT "+uploadColumns+" FROM drive_uploads WHERE expires_at <= $1 "+
		"AND "+which+" AND id > $2 ORDER BY id LIMIT $3", now, after, expireBatch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var uploads []*uploadRow
	for rows.Next() {
		upload, err := scanUpload(rows)
		if err != nil {
			return nil, err
		}
		uploads = append(uploads, upload)
	}
	return uploads, rows.Err()
}

// deleteExpired deletes the rows gone. The rows can belong to several workspaces: the global write lock.
func (u *Uploads) deleteExpired(ctx context.Context, now int64, finished bool, gone []id.ID) (int64, error) {
	tx, err := u.db.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	query := db.NewSqlBuilder("DELETE FROM drive_uploads WHERE ")
	if finished {
		query.Push("item_id IS NOT NULL")
	} else {
		// A row that is leased or no longer expired stays (defence in depth: an expired row cannot be leased, and
		// a late offset commit cannot revive it).
		query.Push("item_id IS NULL AND expires_at <= ").PushBind(now).
			Push(" AND (lease_until IS NULL OR lease_until < ").PushBind(now).Push(")")
	}
	query.Push(" AND id IN (")
	list := query.Separated(", ")
	for _, uploadID := range gone {
		list.PushBind(uploadID)
	}
	query.Push(")")
	result, err := tx.ExecContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return 0, err
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return deleted, tx.Commit()
}
