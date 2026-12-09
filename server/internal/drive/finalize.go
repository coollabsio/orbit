package drive

// The drive.finalize job: moves the bytes of a finished upload into the blob store and makes its item ready, or
// failed when the bytes are gone or do not fit in the storage quota.
//
// Drive keeps the exact bytes: nothing is shrunk. Hashing, the copy into the blob store (an S3 copy on the bucket's
// server for S3 staging) and the staging delete all run outside the write transaction, which only records the blob
// reference on the item.
//
// Each step can run again. The upload row stays until its staging is gone, so a run after a crash (or after a
// cleanup that failed) finds the item no longer processing and only cleans up. An item in the trash still gets its
// file, so a restore finds it. An item that was deleted unlinks the upload (item_id becomes NULL); the job then
// leaves the row to the expiry job, which removes it with its staging.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// failure is why an upload's item failed; the client shows the file as failed and the user uploads it again.
type failure string

const (
	// The staged bytes are gone (reconcile removed an old staging file, or the staging object went).
	failStagingMissing failure = "staging_missing"
	// The bucket of an S3 upload is no longer configured.
	failBucketGone failure = "bucket_gone"
	// The staged bytes are not as long as the upload.
	failSizeMismatch failure = "size_mismatch"
	// The file does not fit in the workspace's storage quota.
	failQuotaExceeded failure = "storage_quota_exceeded"
	// The job ran out of attempts.
	failGaveUp failure = "finalize_failed"
)

// finished is how a run ended: ready (recipients see the item change), failed, or done (the item was no longer
// processing: another run finished it).
type finished struct {
	ready      bool
	recipients []id.ID
	failed     failure
}

var finishedDone = finished{}

// FinalizeHandler is the job handler: it finalizes the upload of the payload. On its last attempt a run that fails
// marks the item failed, so it does not stay processing.
func (u *Uploads) FinalizeHandler(ctx context.Context, job jobs.JobContext) error {
	var payload struct {
		UploadID string `json:"upload_id"`
	}
	_ = json.Unmarshal(job.Job.Payload, &payload)
	uploadID, err := id.Parse(payload.UploadID)
	if err != nil {
		return jobs.Permanent("drive.finalize without an upload_id")
	}
	err = u.FinalizeUpload(ctx, uploadID)
	switch {
	case err == nil:
		return nil
	case job.Claim.Attempt >= job.Job.MaxAttempts:
		slog.Error("finalizing a drive upload failed for good", "error", err.Error(), "upload_id", uploadID.String())
		if err := u.giveUp(ctx, uploadID); err != nil {
			slog.Warn("could not mark a drive upload as failed", "error", err.Error(), "upload_id",
				uploadID.String())
		}
		return jobs.Permanent(err.Error())
	default:
		return jobs.Retryable(err.Error())
	}
}

// FinalizeUpload moves the bytes of the finished upload uploadID into the blob store and makes its item ready.
// Returns an error only for a passing failure (database, disk, bucket), which the job retries.
func (u *Uploads) FinalizeUpload(ctx context.Context, uploadID id.ID) error {
	upload, err := u.load(ctx, uploadID)
	if err != nil || upload == nil {
		// nil: finished and cleaned up before.
		return err
	}
	if upload.itemID == nil {
		// The item was deleted (or the upload is not finished): the expiry job removes the upload.
		return nil
	}
	itemID := *upload.itemID
	var status string
	err = u.db.Pool().QueryRowContext(ctx, "SELECT status FROM drive_items WHERE id = $1", itemID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if status != "processing" {
		// A run before committed: only the cleanup is left.
		u.cleanUp(ctx, upload)
		return nil
	}
	var result finished
	if upload.storage == storageLocal {
		result, err = u.storeLocal(ctx, upload, itemID)
	} else {
		result, err = u.storeS3(ctx, upload, itemID)
	}
	if err != nil {
		return err
	}
	switch {
	case result.ready:
		u.store.PublishItemChanged(ctx, upload.workspaceID, result.recipients, upload.driveID, itemID)
	case result.failed != "":
		slog.Info("a drive upload failed", "upload_id", uploadID.String(), "reason", string(result.failed))
		if err := u.markFailed(ctx, upload, itemID, result.failed); err != nil {
			return err
		}
	}
	u.cleanUp(ctx, upload)
	return nil
}

func (u *Uploads) load(ctx context.Context, uploadID id.ID) (*uploadRow, error) {
	upload, err := scanUpload(u.db.Pool().QueryRowContext(ctx, "SELECT "+uploadColumns+" FROM drive_uploads "+
		"WHERE id = $1", uploadID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return upload, err
}

func failedWith(reason failure) finished { return finished{failed: reason} }

func isQuotaError(err error) bool {
	var quota *files.StorageQuotaExceededError
	return errors.As(err, &quota)
}

// storeLocal finalizes a staging file in the store's temporary directory: staged as it is (a hard link, no copy of
// the bytes to hash), installed into the blob store, referenced by the item.
func (u *Uploads) storeLocal(ctx context.Context, upload *uploadRow, itemID id.ID) (finished, error) {
	path, err := u.files.TemporaryPathFor(upload.id)
	if err != nil {
		return finished{}, storageFailure(err)
	}
	// Reconcile deletes temporary files a day after their last change: this run restarts the day.
	touched := time.Now()
	if err := os.Chtimes(path, touched, touched); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return failedWith(failStagingMissing), nil
		}
		return finished{}, storageFailure(err)
	}
	staged, err := u.files.StageExistingFile(ctx, upload.workspaceID, upload.userID, upload.name, path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return failedWith(failStagingMissing), nil
		}
		return finished{}, storageFailure(err)
	}
	if staged.SizeBytes != upload.size {
		u.discardStaged(ctx, staged)
		return failedWith(failSizeMismatch), nil
	}
	finalization, err := u.files.BeginFinalization(ctx)
	if err != nil {
		u.discardStaged(ctx, staged)
		return finished{}, storageFailure(err)
	}
	// Close releases a lock: once only.
	release := sync.OnceFunc(finalization.Close)
	defer release()
	prepared, err := finalization.Prepare(ctx, staged)
	if err != nil {
		// Discard takes the operation lock that the finalization holds.
		release()
		u.discardStaged(ctx, staged)
		if isQuotaError(err) {
			return failedWith(failQuotaExceeded), nil
		}
		return finished{}, storageFailure(err)
	}
	mediaType := MediaType(staged.DetectedMediaType, upload.declaredMediaType)
	now, err := databaseNow(ctx, u.db)
	if err != nil {
		return finished{}, err
	}
	tx, err := u.db.ImmediateTransaction(ctx)
	if err != nil {
		return finished{}, err
	}
	defer tx.Rollback()
	blob, err := finalization.FinalizeBlobInTransaction(ctx, tx, prepared, now)
	if err != nil {
		return finished{}, storageFailure(err)
	}
	result, err := u.markReady(ctx, tx, upload, itemID, blob.ID, mediaType)
	if err != nil {
		return finished{}, err
	}
	if !result.ready {
		// Nothing references a blob this run added: it stops counting toward the quota now.
		finalization.AbandonUpload(ctx, prepared)
	}
	return result, nil
}

// discardStaged gives up a staged upload: its hard link goes, the staging file stays for the cleanup.
func (u *Uploads) discardStaged(ctx context.Context, staged *files.StagedUpload) {
	if err := u.files.Discard(ctx, staged); err != nil {
		slog.Warn("could not discard a staged drive upload", "error", err.Error(),
			"pending_upload_id", staged.ID.String())
	}
}

// storeS3 finalizes a staging object in a bucket: hashed by streaming it, then copied to the blob's key on the
// bucket's server (unless the bucket has these bytes already), referenced by the item.
func (u *Uploads) storeS3(ctx context.Context, upload *uploadRow, itemID id.ID) (finished, error) {
	bucket := u.bucket(upload.storage, upload.workspaceID)
	if bucket == nil {
		return failedWith(failBucketGone), nil
	}
	object, found, err := u.files.AdoptS3Object(ctx, upload.workspaceID, bucket, upload.stagingKey)
	if err != nil {
		return finished{}, storageFailure(err)
	}
	if !found {
		return failedWith(failStagingMissing), nil
	}
	if object.SizeBytes != upload.size {
		return failedWith(failSizeMismatch), nil
	}
	// The blob operation lock of this server is held for the claim and the final transaction, not for the S3 copy,
	// which can take minutes for a large file while every other upload of this server would wait.
	prepared, err := u.files.PrepareAdoptedUnlocked(ctx, object)
	if err != nil {
		if isQuotaError(err) {
			return failedWith(failQuotaExceeded), nil
		}
		return finished{}, storageFailure(err)
	}
	finalization, err := u.files.BeginFinalization(ctx)
	if err != nil {
		return finished{}, storageFailure(err)
	}
	defer finalization.Close()
	mediaType := MediaType(object.DetectedMediaType, upload.declaredMediaType)
	tx, err := u.db.ImmediateTransaction(ctx)
	if err != nil {
		return finished{}, err
	}
	defer tx.Rollback()
	blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
	if err != nil {
		return finished{}, storageFailure(err)
	}
	result, err := u.markReady(ctx, tx, upload, itemID, blob.ID, mediaType)
	if err != nil {
		return finished{}, err
	}
	if !result.ready {
		// Nothing references a blob this run added: it stops counting toward the quota now.
		finalization.Abandon(ctx, prepared)
	}
	return result, nil
}

// markReady points the processing item at its blob and commits. An item that is no longer processing is left as it
// is (the transaction rolls back, and the caller abandons the blob it prepared).
func (u *Uploads) markReady(ctx context.Context, tx *sql.Tx, upload *uploadRow, itemID, blobID id.ID,
	mediaType string) (finished, error) {
	result, err := tx.ExecContext(ctx, "UPDATE drive_items SET blob_id = $1, media_type = $2, byte_size = $3, "+
		"status = 'ready', version = version + 1 WHERE id = $4 AND status = 'processing'",
		blobID, mediaType, int64(upload.size), itemID)
	if err != nil {
		return finished{}, err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return finished{}, err
	}
	if updated == 0 {
		return finishedDone, tx.Rollback()
	}
	recipients, err := Audience(ctx, tx, upload.workspaceID, itemID)
	if err != nil {
		return finished{}, err
	}
	if err := tx.Commit(); err != nil {
		return finished{}, err
	}
	return finished{ready: true, recipients: recipients}, nil
}

// markFailed marks the processing item failed, records it for the uploader and tells the users who see it.
func (u *Uploads) markFailed(ctx context.Context, upload *uploadRow, itemID id.ID, reason failure) error {
	now := timestamp.Now()
	tx, err := u.db.WorkspaceTransaction(ctx, upload.workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE drive_items SET status = 'failed', version = version + 1 "+
		"WHERE id = $1 AND status = 'processing'", itemID)
	if err != nil {
		return err
	}
	updated, err := result.RowsAffected()
	if err != nil || updated == 0 {
		return err
	}
	userID := upload.userID
	if err := audit.Record(ctx, tx, upload.workspaceID, audit.Entry{ActorID: &userID,
		Action: "drive.file_upload_failed", Outcome: audit.Failure, ResourceType: "drive_item", ResourceID: &itemID,
		RequestID: FinalizeJob, Metadata: map[string]any{"drive_id": upload.driveID, "reason": string(reason)},
		Now: now}); err != nil {
		return err
	}
	recipients, err := Audience(ctx, tx, upload.workspaceID, itemID)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	u.store.PublishItemChanged(ctx, upload.workspaceID, recipients, upload.driveID, itemID)
	return nil
}

// failStale marks the processing item of a finished upload whose finalize can no longer be running failed (with its
// event). For the expiry job, which then removes the staging and the row: a job whose last attempt died with its
// lease never reaches giveUp.
func (u *Uploads) failStale(ctx context.Context, upload *uploadRow) error {
	if upload.itemID == nil {
		return nil
	}
	return u.markFailed(ctx, upload, *upload.itemID, failGaveUp)
}

// giveUp marks the item of an upload whose job ran out of attempts failed and cleans up.
func (u *Uploads) giveUp(ctx context.Context, uploadID id.ID) error {
	upload, err := u.load(ctx, uploadID)
	if err != nil || upload == nil || upload.itemID == nil {
		return err
	}
	if err := u.markFailed(ctx, upload, *upload.itemID, failGaveUp); err != nil {
		return err
	}
	u.cleanUp(ctx, upload)
	return nil
}

// cleanUp removes the staging of a finished upload, then its row. Best effort: a failure is logged, the row stays,
// and the expiry job tries again once the upload expired.
func (u *Uploads) cleanUp(ctx context.Context, upload *uploadRow) {
	if err := u.discard(ctx, stagedOf(upload)); err != nil {
		slog.Warn("could not remove the staging of a finished drive upload", "error", err.Error(),
			"upload_id", upload.id.String())
		return
	}
	err := func() error {
		tx, err := u.db.WorkspaceTransaction(ctx, upload.workspaceID.String())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "DELETE FROM drive_uploads WHERE id = $1 AND item_id IS NOT NULL",
			upload.id); err != nil {
			return err
		}
		return tx.Commit()
	}()
	if err != nil {
		slog.Warn("could not remove a finished drive upload", "error", err.Error(), "upload_id", upload.id.String())
	}
}

// databaseNow is the database clock, which every server of the database shares.
func databaseNow(ctx context.Context, database *db.Database) (timestamp.Millis, error) {
	query := "SELECT CAST(strftime('%s', 'now') AS INTEGER) * 1000 " +
		"+ CAST(substr(strftime('%f', 'now'), 4, 3) AS INTEGER)"
	if database.Backend() == db.Postgres {
		query = "SELECT (EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT"
	}
	var millis int64
	if err := database.Pool().QueryRowContext(ctx, query).Scan(&millis); err != nil {
		return 0, err
	}
	return timestamp.Millis(millis), nil
}
