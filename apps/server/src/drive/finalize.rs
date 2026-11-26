//! The `drive.finalize` job: moves the bytes of a finished upload into the blob store and makes its item
//! `ready`, or `failed` when the bytes are gone or do not fit in the storage quota.
//!
//! Drive keeps the exact bytes: nothing is shrunk. Hashing, the copy into the blob store (an S3 copy on the
//! bucket's server for S3 staging) and the staging delete all run outside the write transaction, which only
//! records the blob reference on the item.
//!
//! Each step can run again. The upload row stays until its staging is gone, so a run after a crash (or after a
//! cleanup that failed) finds the item no longer `processing` and only cleans up. An item in the trash still
//! gets its file, so a restore finds it. An item that was deleted unlinks the upload (`item_id` becomes NULL);
//! the job then leaves the row to the expiry job, which removes it with its staging.

use std::time::SystemTime;

use orbit_platform::{
    BlobStoreError, Id, JobContext, JobError, StagedUpload, TimestampMillis, UploadError,
    UploadService,
};
use serde_json::json;
use sqlx::{Any, Transaction};

use super::access;
use super::items::publish_changed;
use super::uploads::{
    DriveUploads, FINALIZE_JOB, StagedBytes, Storage, UPLOAD_COLUMNS, UploadRow, upload_from_row,
};
use crate::audit::{self, AuditOutcome};

/// A finalize that could not finish this time; the job runs again.
#[derive(Debug, thiserror::Error)]
pub enum FinalizeError {
    #[error("database: {0}")]
    Database(#[from] sqlx::Error),
    #[error("storage: {0}")]
    Storage(String),
}

fn storage(error: impl std::fmt::Display) -> FinalizeError {
    FinalizeError::Storage(error.to_string())
}

/// Why an upload's item failed; the client shows the file as failed and the user uploads it again.
#[derive(Clone, Copy, Debug)]
enum Failure {
    /// The staged bytes are gone (reconcile removed an old staging file, or the staging object went).
    StagingMissing,
    /// The bucket of an S3 upload is no longer configured.
    BucketGone,
    /// The staged bytes are not as long as the upload.
    SizeMismatch,
    /// The file does not fit in the workspace's storage quota.
    QuotaExceeded,
    /// The job ran out of attempts.
    GaveUp,
}

impl Failure {
    fn as_str(self) -> &'static str {
        match self {
            Self::StagingMissing => "staging_missing",
            Self::BucketGone => "bucket_gone",
            Self::SizeMismatch => "size_mismatch",
            Self::QuotaExceeded => "storage_quota_exceeded",
            Self::GaveUp => "finalize_failed",
        }
    }
}

/// How a run ended.
enum Finished {
    /// The item holds its blob now; these users see it change.
    Ready(Vec<Id>),
    Failed(Failure),
    /// The item was no longer `processing`: another run finished it.
    Done,
}

/// The job handler: finalizes the upload of the payload. On its last attempt a run that fails marks the item
/// `failed`, so it does not stay `processing`.
pub async fn run_job(uploads: &DriveUploads, context: &JobContext) -> Result<(), JobError> {
    let upload_id: Id = context
        .job
        .payload
        .get("upload_id")
        .and_then(serde_json::Value::as_str)
        .and_then(|value| value.parse().ok())
        .ok_or_else(|| JobError::Permanent("drive.finalize without an upload_id".to_owned()))?;
    match finalize_upload(uploads, upload_id).await {
        Ok(()) => Ok(()),
        Err(error) if context.claim.attempt >= context.job.max_attempts => {
            tracing::error!(%error, %upload_id, "finalizing a drive upload failed for good");
            if let Err(error) = give_up(uploads, upload_id).await {
                tracing::warn!(%error, %upload_id, "could not mark a drive upload as failed");
            }
            Err(JobError::Permanent(error.to_string()))
        }
        Err(error) => Err(JobError::Retryable(error.to_string())),
    }
}

/// Moves the bytes of the finished upload `upload_id` into the blob store and makes its item `ready`.
/// Returns an error only for a passing failure (database, disk, bucket), which the job retries.
pub async fn finalize_upload(uploads: &DriveUploads, upload_id: Id) -> Result<(), FinalizeError> {
    let Some(upload) = load(uploads, upload_id).await? else {
        // Finished and cleaned up before.
        return Ok(());
    };
    let Some(item_id) = upload.item_id else {
        // The item was deleted (or the upload is not finished): the expiry job removes the upload.
        return Ok(());
    };
    let status: Option<String> = sqlx::query_scalar("SELECT status FROM drive_items WHERE id = $1")
        .bind(item_id.to_string())
        .fetch_optional(uploads.database.pool())
        .await?;
    match status.as_deref() {
        None => return Ok(()),
        Some("processing") => {}
        // A run before committed: only the cleanup is left.
        Some(_) => {
            clean_up(uploads, &upload).await;
            return Ok(());
        }
    }
    let finished = match upload.storage {
        Storage::Local => store_local(uploads, &upload, item_id).await?,
        Storage::S3 | Storage::WorkspaceS3 => store_s3(uploads, &upload, item_id).await?,
    };
    match finished {
        Finished::Ready(recipients) => {
            publish_changed(
                &uploads.database,
                upload.workspace_id,
                recipients,
                upload.drive_id,
                item_id,
            )
            .await;
        }
        Finished::Failed(failure) => {
            tracing::info!(%upload_id, reason = failure.as_str(), "a drive upload failed");
            mark_failed(uploads, &upload, item_id, failure).await?;
        }
        Finished::Done => {}
    }
    clean_up(uploads, &upload).await;
    Ok(())
}

async fn load(uploads: &DriveUploads, upload_id: Id) -> Result<Option<UploadRow>, sqlx::Error> {
    let row = sqlx::query(sqlx::AssertSqlSafe(format!(
        "SELECT {UPLOAD_COLUMNS} FROM drive_uploads WHERE id = $1"
    )))
    .bind(upload_id.to_string())
    .fetch_optional(uploads.database.pool())
    .await?;
    row.as_ref().map(upload_from_row).transpose()
}

/// The stored type: the sniffed one, else the type the client declared, else `application/octet-stream`.
pub(crate) fn media_type(sniffed: &str, declared: Option<&str>) -> String {
    match (sniffed, declared) {
        ("application/octet-stream", Some(declared)) => declared.to_owned(),
        (sniffed, _) => sniffed.to_owned(),
    }
}

fn is_missing(error: &UploadError) -> bool {
    matches!(
        error,
        UploadError::BlobStore(BlobStoreError::Io { source, .. })
            if source.kind() == std::io::ErrorKind::NotFound
    )
}

/// A staging file in the store's temporary directory: staged as it is (a hard link, no copy of the bytes to
/// hash), installed into the blob store, referenced by the item.
async fn store_local(
    uploads: &DriveUploads,
    upload: &UploadRow,
    item_id: Id,
) -> Result<Finished, FinalizeError> {
    let service = &uploads.uploads;
    let path = service.temporary_path_for(upload.id).map_err(storage)?;
    // Reconcile deletes temporary files a day after their last change: this run restarts the day.
    let touched = tokio::task::spawn_blocking({
        let path = path.clone();
        move || {
            std::fs::OpenOptions::new()
                .write(true)
                .open(&path)
                .and_then(|file| file.set_modified(SystemTime::now()))
        }
    })
    .await
    .map_err(storage)?;
    match touched {
        Ok(()) => {}
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
            return Ok(Finished::Failed(Failure::StagingMissing));
        }
        Err(error) => return Err(storage(error)),
    }
    let staged = match service
        .stage_existing_file(upload.workspace_id, upload.user_id, &upload.name, &path)
        .await
    {
        Ok(staged) => staged,
        Err(error) if is_missing(&error) => return Ok(Finished::Failed(Failure::StagingMissing)),
        Err(error) => return Err(storage(error)),
    };
    if staged.size_bytes != upload.size {
        discard(service, &staged).await;
        return Ok(Finished::Failed(Failure::SizeMismatch));
    }
    let finalization = service.begin_finalization().await;
    let prepared = match finalization.prepare(&staged).await {
        Ok(prepared) => prepared,
        Err(error) => {
            // `discard` takes the operation lock that the finalization holds.
            drop(finalization);
            discard(service, &staged).await;
            return match error {
                UploadError::StorageQuotaExceeded { .. } => {
                    Ok(Finished::Failed(Failure::QuotaExceeded))
                }
                error => Err(storage(error)),
            };
        }
    };
    let media_type = media_type(
        &staged.detected_media_type,
        upload.declared_media_type.as_deref(),
    );
    let now = uploads.database.database_now().await?;
    let mut tx = uploads.database.immediate_transaction().await?;
    let blob = finalization
        .finalize_blob_in_transaction(&mut tx, &prepared, now)
        .await
        .map_err(storage)?;
    let finished = mark_ready(tx, upload, item_id, blob.id, &media_type).await?;
    if matches!(finished, Finished::Done) {
        // Nothing references a blob this run added: it stops counting toward the quota now.
        finalization.abandon_upload(&prepared).await;
    }
    Ok(finished)
}

/// Gives up a staged upload: its hard link goes, the staging file stays for the cleanup.
async fn discard(service: &UploadService, staged: &StagedUpload) {
    if let Err(error) = service.discard(staged).await {
        tracing::warn!(%error, pending_upload_id = %staged.id, "could not discard a staged drive upload");
    }
}

/// A staging object in a bucket: hashed by streaming it, then copied to the blob's key on the bucket's server
/// (unless the bucket has these bytes already), referenced by the item.
async fn store_s3(
    uploads: &DriveUploads,
    upload: &UploadRow,
    item_id: Id,
) -> Result<Finished, FinalizeError> {
    let service = &uploads.uploads;
    let Some(bucket) = uploads.bucket(upload.storage, upload.workspace_id) else {
        return Ok(Finished::Failed(Failure::BucketGone));
    };
    let Some(object) = service
        .adopt_s3_object(upload.workspace_id, &bucket, &upload.staging_key)
        .await
        .map_err(storage)?
    else {
        return Ok(Finished::Failed(Failure::StagingMissing));
    };
    if object.size_bytes != upload.size {
        return Ok(Finished::Failed(Failure::SizeMismatch));
    }
    // The blob operation lock of this server is held for the claim and the final transaction, not for the S3
    // copy, which can take minutes for a large file while every other upload of this server would wait.
    let prepared = match service.prepare_adopted_unlocked(&object).await {
        Ok(prepared) => prepared,
        Err(UploadError::StorageQuotaExceeded { .. }) => {
            return Ok(Finished::Failed(Failure::QuotaExceeded));
        }
        Err(error) => return Err(storage(error)),
    };
    let finalization = service.begin_finalization().await;
    let media_type = media_type(
        &object.detected_media_type,
        upload.declared_media_type.as_deref(),
    );
    let mut tx = uploads.database.immediate_transaction().await?;
    let blob = finalization
        .finalize_bytes_in_transaction(&mut tx, &prepared)
        .await
        .map_err(storage)?;
    let finished = mark_ready(tx, upload, item_id, blob.id, &media_type).await?;
    if matches!(finished, Finished::Done) {
        // Nothing references a blob this run added: it stops counting toward the quota now.
        finalization.abandon(&prepared).await;
    }
    Ok(finished)
}

/// Points the `processing` item at its blob and commits. An item that is no longer `processing` is left as it
/// is (the transaction rolls back, and the caller abandons the blob it prepared).
async fn mark_ready(
    mut tx: Transaction<'_, Any>,
    upload: &UploadRow,
    item_id: Id,
    blob_id: Id,
    media_type: &str,
) -> Result<Finished, FinalizeError> {
    let size = i64::try_from(upload.size).map_err(storage)?;
    let updated = sqlx::query(
        "UPDATE drive_items SET blob_id = $1, media_type = $2, byte_size = $3, status = 'ready', \
         version = version + 1 WHERE id = $4 AND status = 'processing'",
    )
    .bind(blob_id.to_string())
    .bind(media_type)
    .bind(size)
    .bind(item_id.to_string())
    .execute(&mut *tx)
    .await?
    .rows_affected();
    if updated == 0 {
        return Ok(Finished::Done);
    }
    let recipients = access::audience(&mut tx, upload.workspace_id, item_id).await?;
    tx.commit().await?;
    Ok(Finished::Ready(recipients))
}

/// Marks the `processing` item `failed`, records it for the uploader and tells the users who see it.
async fn mark_failed(
    uploads: &DriveUploads,
    upload: &UploadRow,
    item_id: Id,
    failure: Failure,
) -> Result<(), FinalizeError> {
    let now = TimestampMillis::now();
    let mut tx = uploads
        .database
        .workspace_transaction(upload.workspace_id)
        .await?;
    let updated = sqlx::query(
        "UPDATE drive_items SET status = 'failed', version = version + 1 \
         WHERE id = $1 AND status = 'processing'",
    )
    .bind(item_id.to_string())
    .execute(&mut *tx)
    .await?
    .rows_affected();
    if updated == 0 {
        return Ok(());
    }
    audit::record(
        &mut tx,
        upload.workspace_id,
        Some(upload.user_id),
        "drive.file_upload_failed",
        AuditOutcome::Failure,
        "drive_item",
        Some(item_id),
        FINALIZE_JOB,
        json!({ "drive_id": upload.drive_id, "reason": failure.as_str() }),
        now,
    )
    .await?;
    let recipients = access::audience(&mut tx, upload.workspace_id, item_id).await?;
    tx.commit().await?;
    publish_changed(
        &uploads.database,
        upload.workspace_id,
        recipients,
        upload.drive_id,
        item_id,
    )
    .await;
    Ok(())
}

/// Marks the `processing` item of a finished upload whose finalize can no longer be running `failed` (with its
/// event). For the expiry job, which then removes the staging and the row: a job whose last attempt died with
/// its lease never reaches [`give_up`].
pub(super) async fn fail_stale(
    uploads: &DriveUploads,
    upload: &UploadRow,
) -> Result<(), FinalizeError> {
    match upload.item_id {
        Some(item_id) => mark_failed(uploads, upload, item_id, Failure::GaveUp).await,
        None => Ok(()),
    }
}

/// Marks the item of an upload whose job ran out of attempts `failed` and cleans up.
async fn give_up(uploads: &DriveUploads, upload_id: Id) -> Result<(), FinalizeError> {
    let Some(upload) = load(uploads, upload_id).await? else {
        return Ok(());
    };
    if let Some(item_id) = upload.item_id {
        mark_failed(uploads, &upload, item_id, Failure::GaveUp).await?;
        clean_up(uploads, &upload).await;
    }
    Ok(())
}

/// Removes the staging of a finished upload, then its row. Best effort: a failure is logged, the row stays,
/// and the expiry job tries again once the upload expired.
async fn clean_up(uploads: &DriveUploads, upload: &UploadRow) {
    if let Err(error) = uploads.discard(&StagedBytes::of(upload)).await {
        tracing::warn!(?error, upload_id = %upload.id, "could not remove the staging of a finished drive upload");
        return;
    }
    let deleted = async {
        let mut tx = uploads
            .database
            .workspace_transaction(upload.workspace_id)
            .await?;
        sqlx::query("DELETE FROM drive_uploads WHERE id = $1 AND item_id IS NOT NULL")
            .bind(upload.id.to_string())
            .execute(&mut *tx)
            .await?;
        tx.commit().await
    }
    .await;
    if let Err(error) = deleted {
        tracing::warn!(%error, upload_id = %upload.id, "could not remove a finished drive upload");
    }
}
