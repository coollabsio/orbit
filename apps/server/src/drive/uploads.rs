//! Resumable uploads into a drive: tus 1.0 (core, creation, termination, expiration) under
//! `/api/v1/workspaces/{workspace_id}/drive/uploads`.
//!
//! A client creates an upload (drive, folder, name, size), then sends the bytes in PATCH chunks. A chunk goes to
//! a temp file first, and only a complete chunk is written on: appended to a staging file in the blob store's
//! temporary directory, or sent as a part of an S3 multipart upload when new files go to S3. The state (offset,
//! part ETags) lives in `drive_uploads`, so with S3 any server can continue an upload. A PATCH leases the upload
//! while it writes, so two requests (on any servers) never write the same offset. When the offset reaches the
//! length, the last PATCH joins the S3 parts into the staging object, creates the `drive_items` row
//! (`processing`, no blob yet) and queues `drive.finalize`, which moves the bytes into the blob store.
//!
//! No transaction holds a network call or a file write: each one only takes or moves the lease and the offset.

use std::collections::HashMap;
use std::path::{Path, PathBuf};

use axum::body::Body;
use axum::extract::{Extension, Path as UrlPath, Request, State};
use axum::http::{HeaderMap, HeaderValue, Method, StatusCode, header};
use axum::middleware::{self, Next};
use axum::response::{IntoResponse, Response};
use axum::routing::post;
use base64::Engine;
use futures_util::StreamExt;
use orbit_domain::Actor;
use orbit_platform::{
    Database, Id, Job, JobKind, JobStore, ObjectStorage, RequestId, Row, S3Bucket, TimestampMillis,
    UploadService, WORKSPACE_STORAGE_USED, WorkspaceBucket,
};
use serde::{Deserialize, Serialize};
use serde_json::json;
use tokio::io::{AsyncSeekExt, AsyncWriteExt};

use super::access;
use super::drives::DriveError;
use super::items::{
    MAX_DEPTH, chain_stats, item_name, name_key, publish_changed, record, target_role, unique_name,
};
use super::routes::{Caller, DriveState, drive_problem, identify};
use crate::task_routes::{ApiError, request_id_value};

/// The only protocol version.
pub(crate) const TUS_VERSION: &str = "1.0.0";
const TUS_EXTENSIONS: &str = "creation,termination,expiration";
/// The job that moves a finished upload into the blob store.
pub const FINALIZE_JOB: &str = "drive.finalize";
/// The hourly job that removes uploads nobody finished.
pub const EXPIRE_JOB: &str = "drive.uploads.expire";
/// An upload nobody finished is removed this long after its last chunk (or its creation).
const EXPIRY_MILLIS: i64 = 24 * 60 * 60 * 1000;
/// And at the latest this long after it was created, however slowly its chunks come in.
const MAX_AGE_MILLIS: i64 = 7 * 24 * 60 * 60 * 1000;
/// How long a PATCH holds the upload while it writes a chunk. A server that dies keeps it this long.
const LEASE_MILLIS: i64 = 5 * 60 * 1000;
/// How long a HEAD (or an empty PATCH) waits for a completion before it answers 423; well below the request
/// timeout.
const HEAL_WAIT: std::time::Duration = std::time::Duration::from_secs(20);
/// S3's smallest part (all but the last).
pub(crate) const S3_MIN_PART: u64 = 5 * 1024 * 1024;
/// S3's largest part number.
const S3_MAX_PARTS: usize = 10_000;
/// Rows that one expiry transaction deletes.
const EXPIRE_BATCH: i64 = 200;
pub(super) const UPLOAD_COLUMNS: &str = "id, workspace_id, user_id, drive_id, parent_id, name, \
     declared_media_type, size, upload_offset, storage, staging_key, s3_upload_id, parts, item_id, created_at, \
     expires_at";
/// A header that names the drive item of a finished upload.
const ITEM_HEADER: &str = "orbit-item-id";

/// The job kind of [`FINALIZE_JOB`].
#[must_use]
pub fn finalize_kind() -> JobKind {
    JobKind::new(FINALIZE_JOB).with_concurrency_limit(2)
}

/// Where the bytes of an upload are staged until they are finalized.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum Storage {
    /// A file in the blob store's temporary directory (one server).
    Local,
    /// A multipart upload in the installation's bucket.
    S3,
    /// A multipart upload in the workspace's own bucket.
    WorkspaceS3,
}

impl Storage {
    fn as_str(self) -> &'static str {
        match self {
            Self::Local => "local",
            Self::S3 => "s3",
            Self::WorkspaceS3 => "workspace_s3",
        }
    }

    fn parse(value: &str) -> Result<Self, sqlx::Error> {
        match value {
            "local" => Ok(Self::Local),
            "s3" => Ok(Self::S3),
            "workspace_s3" => Ok(Self::WorkspaceS3),
            other => Err(sqlx::Error::Protocol(format!(
                "unknown drive upload storage {other}"
            ))),
        }
    }
}

/// An uploaded S3 part.
#[derive(Clone, Debug, Deserialize, Serialize)]
struct Part {
    n: u32,
    etag: String,
}

#[derive(Clone, Debug)]
pub(super) struct UploadRow {
    pub(super) id: Id,
    pub(super) workspace_id: Id,
    /// The uploader.
    pub(super) user_id: Id,
    pub(super) drive_id: Id,
    parent_id: Option<Id>,
    pub(super) name: String,
    pub(super) declared_media_type: Option<String>,
    pub(super) size: u64,
    upload_offset: u64,
    pub(super) storage: Storage,
    pub(super) staging_key: String,
    s3_upload_id: Option<String>,
    parts: Vec<Part>,
    pub(super) item_id: Option<Id>,
    created_at: i64,
    expires_at: i64,
}

pub(super) fn upload_from_row(row: &sqlx::any::AnyRow) -> Result<UploadRow, sqlx::Error> {
    let id = |value: String| super::items::parse_id(value);
    let count =
        |value: i64| u64::try_from(value).map_err(|error| sqlx::Error::Decode(Box::new(error)));
    let parts: String = row.get("parts");
    Ok(UploadRow {
        id: id(row.get("id"))?,
        workspace_id: id(row.get("workspace_id"))?,
        user_id: id(row.get("user_id"))?,
        drive_id: id(row.get("drive_id"))?,
        parent_id: row
            .get::<Option<String>, _>("parent_id")
            .map(id)
            .transpose()?,
        name: row.get("name"),
        declared_media_type: row.get("declared_media_type"),
        size: count(row.get("size"))?,
        upload_offset: count(row.get("upload_offset"))?,
        storage: Storage::parse(&row.get::<String, _>("storage"))?,
        staging_key: row.get("staging_key"),
        s3_upload_id: row.get("s3_upload_id"),
        parts: serde_json::from_str(&parts)
            .map_err(|error| sqlx::Error::Decode(Box::new(error)))?,
        item_id: row
            .get::<Option<String>, _>("item_id")
            .map(id)
            .transpose()?,
        created_at: row.get("created_at"),
        expires_at: row.get("expires_at"),
    })
}

/// A completion that ran into a passing error (a busy lease, the database, or a storage call whose outcome is
/// unknown, such as an S3 join that timed out) answers 423 Locked: the bytes are all in, so the client asks
/// again (HEAD, then an empty PATCH) and the next completion tries once more.
fn retry_completion(error: TusError, upload_id: Id) -> TusError {
    match error {
        TusError::Drive(DriveError::Conflict("upload_busy")) => TusError::Locked,
        TusError::Drive(DriveError::Unavailable(error)) => {
            tracing::warn!(%error, %upload_id, "completing a drive upload failed; the client retries");
            TusError::Locked
        }
        TusError::Storage(error) => {
            tracing::warn!(%error, %upload_id, "completing a drive upload failed; the client retries");
            TusError::Locked
        }
        other => other,
    }
}

/// An upload row as a completion re-reads it: `item_id`, `lease_until`, `expires_at`, `parent_id`.
type UploadState = (Option<String>, Option<i64>, i64, Option<String>);

/// Why a tus request failed.
#[derive(Debug)]
pub(crate) enum TusError {
    Drive(DriveError),
    /// 400 with this problem code.
    BadRequest(&'static str),
    /// 413: the bytes go past the declared length.
    TooLong,
    /// 415: a PATCH without `application/offset+octet-stream`.
    UnsupportedType,
    /// 500: the disk or the bucket failed.
    Storage(String),
    /// 423: the upload is being completed, or its completion hit a passing error; the client retries.
    Locked,
}

impl From<DriveError> for TusError {
    fn from(error: DriveError) -> Self {
        Self::Drive(error)
    }
}

impl From<sqlx::Error> for TusError {
    fn from(error: sqlx::Error) -> Self {
        Self::Drive(DriveError::Unavailable(error))
    }
}

fn storage_error(error: impl std::fmt::Display) -> TusError {
    TusError::Storage(error.to_string())
}

/// A new upload, as the client described it.
pub(crate) struct NewUpload {
    pub(crate) drive_id: Id,
    pub(crate) parent_id: Option<Id>,
    pub(crate) name: String,
    pub(crate) media_type: Option<String>,
    pub(crate) size: u64,
}

pub(crate) struct Created {
    pub(crate) id: Id,
    pub(crate) expires_at: i64,
    /// Set for an empty file, which is complete at once.
    pub(crate) item: Option<Id>,
}

/// Where an upload stands after a PATCH.
pub(crate) struct Written {
    pub(crate) offset: u64,
    /// The drive item, once the upload is complete.
    pub(crate) item: Option<Id>,
    pub(crate) expires_at: i64,
}

/// A temp file that is deleted when dropped, also when a request is dropped while its body still streams.
struct TempFile(PathBuf);

impl TempFile {
    fn path(&self) -> &Path {
        &self.0
    }
}

impl Drop for TempFile {
    fn drop(&mut self) {
        if let Err(error) = std::fs::remove_file(&self.0)
            && error.kind() != std::io::ErrorKind::NotFound
        {
            tracing::warn!(%error, path = %self.0.display(), "could not delete the temp file of a drive upload chunk");
        }
    }
}

/// The `drive_uploads` repository: create, write, complete, end and expire uploads.
#[derive(Clone)]
pub struct DriveUploads {
    pub(super) database: Database,
    pub(super) uploads: UploadService,
    storage: ObjectStorage,
}

impl DriveUploads {
    #[must_use]
    pub fn new(database: Database, uploads: UploadService, storage: ObjectStorage) -> Self {
        Self {
            database,
            uploads,
            storage,
        }
    }

    /// Where a new upload of the workspace is staged: the tier that new blobs go to first.
    fn target_storage(&self, workspace_id: Id) -> (Storage, Option<S3Bucket>) {
        let state = self.storage.current();
        if let Some(WorkspaceBucket {
            bucket,
            active: true,
        }) = state.workspace_buckets.get(&workspace_id.to_string())
        {
            return (Storage::WorkspaceS3, Some(bucket.clone()));
        }
        match state.bucket {
            Some(bucket) if state.attachments => (Storage::S3, Some(bucket)),
            _ => (Storage::Local, None),
        }
    }

    /// The bucket of an S3 upload, while it is still configured.
    pub(super) fn bucket(&self, storage: Storage, workspace_id: Id) -> Option<S3Bucket> {
        let state = self.storage.current();
        match storage {
            Storage::Local => None,
            Storage::S3 => state.bucket,
            Storage::WorkspaceS3 => state
                .workspace_buckets
                .get(&workspace_id.to_string())
                .map(|own| own.bucket.clone()),
        }
    }

    pub(crate) async fn max_file_bytes(&self) -> Result<u64, DriveError> {
        let max: i64 =
            sqlx::query_scalar("SELECT drive_max_file_bytes FROM instance_settings WHERE id = 1")
                .fetch_one(self.database.pool())
                .await?;
        Ok(u64::try_from(max).unwrap_or(0))
    }

    /// Creates an upload: the caller needs `Editor` on the folder (or drive root), the size must be within the
    /// Drive limit and the storage quota. An empty file is complete at once.
    pub(crate) async fn create(
        &self,
        workspace_id: Id,
        actor: &Actor,
        new: NewUpload,
        request_id: &str,
    ) -> Result<Created, TusError> {
        let name = item_name(&new.name)?;
        if new.size > self.max_file_bytes().await? {
            return Err(DriveError::TooLarge.into());
        }
        {
            let mut connection = self.database.pool().acquire().await?;
            target_role(
                &mut connection,
                workspace_id,
                actor,
                new.drive_id,
                new.parent_id,
            )
            .await?;
            if let Some(parent) = new.parent_id
                && chain_stats(&mut connection, parent, parent).await?.1 + 1 > MAX_DEPTH
            {
                return Err(DriveError::Unprocessable("too_deep").into());
            }
        }
        if !self
            .uploads
            .quota_allows(workspace_id, new.size)
            .await
            .map_err(storage_error)?
        {
            return Err(DriveError::QuotaExceeded.into());
        }
        let size = i64::try_from(new.size).map_err(|_| DriveError::TooLarge)?;

        let id = Id::new_v7();
        let (storage, bucket) = self.target_storage(workspace_id);
        let staging_key = match storage {
            Storage::Local => format!("upload-drive-{id}"),
            Storage::S3 | Storage::WorkspaceS3 => format!("drive-uploads/{workspace_id}/{id}"),
        };
        // Stage first: no network or disk work inside the transaction.
        let s3_upload_id = match &bucket {
            Some(bucket) if new.size > 0 => Some(
                bucket
                    .create_multipart(&staging_key)
                    .await
                    .map_err(storage_error)?,
            ),
            // S3 cannot join zero parts: an empty file is a plain empty object.
            Some(bucket) => {
                bucket
                    .put_bytes(&staging_key, Vec::new())
                    .await
                    .map_err(storage_error)?;
                None
            }
            None => {
                let path = self.uploads.temporary_path_for(id).map_err(storage_error)?;
                tokio::fs::OpenOptions::new()
                    .write(true)
                    .create_new(true)
                    .open(&path)
                    .await
                    .map_err(storage_error)?;
                None
            }
        };
        let now = TimestampMillis::now().as_millis();
        let expires_at = now.saturating_add(EXPIRY_MILLIS);
        let inserted = async {
            let mut tx = self.database.workspace_transaction(workspace_id).await?;
            // The bytes that open uploads will stage count toward the quota too, though no blob holds them yet.
            let (quota, used, open): (i64, i64, i64) =
                sqlx::query_as(sqlx::AssertSqlSafe(format!(
                    "SELECT workspace_storage_quota_bytes, ({WORKSPACE_STORAGE_USED}), \
                     (SELECT CAST(COALESCE(SUM(size), 0) AS BIGINT) FROM drive_uploads \
                     WHERE workspace_id = $1 AND item_id IS NULL AND expires_at > $2) \
                     FROM instance_settings WHERE id = 1"
                )))
                .bind(workspace_id.to_string())
                .bind(now)
                .fetch_one(&mut *tx)
                .await?;
            if quota > 0 && used.saturating_add(open).saturating_add(size) > quota {
                return Err(DriveError::QuotaExceeded);
            }
            sqlx::query(
                "INSERT INTO drive_uploads (id, workspace_id, user_id, drive_id, parent_id, name, \
                 declared_media_type, size, upload_offset, storage, staging_key, s3_upload_id, parts, \
                 created_at, expires_at) \
                 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 0, $9, $10, $11, '[]', $12, $13)",
            )
            .bind(id.to_string())
            .bind(workspace_id.to_string())
            .bind(actor.user_id.to_string())
            .bind(new.drive_id.to_string())
            .bind(new.parent_id.map(|parent| parent.to_string()))
            .bind(&name)
            .bind(new.media_type.as_deref())
            .bind(size)
            .bind(storage.as_str())
            .bind(&staging_key)
            .bind(s3_upload_id.as_deref())
            .bind(now)
            .bind(expires_at)
            .execute(&mut *tx)
            .await?;
            tx.commit().await?;
            Ok::<_, DriveError>(())
        }
        .await;
        if let Err(error) = inserted {
            let staged = StagedBytes {
                id,
                workspace_id,
                storage,
                staging_key,
                s3_upload_id,
            };
            if let Err(cleanup) = self.discard(&staged).await {
                tracing::warn!(error = ?cleanup, upload_id = %id, "could not remove the staging of a failed drive upload");
            }
            return Err(error.into());
        }
        let item = if new.size == 0 {
            Some(
                self.complete_detached(workspace_id, actor, id, request_id)
                    .await?,
            )
        } else {
            None
        };
        Ok(Created {
            id,
            expires_at,
            item,
        })
    }

    /// The caller's upload: `NotFound` for someone else's, an unknown or an expired unfinished one.
    async fn find(
        &self,
        workspace_id: Id,
        actor: &Actor,
        upload_id: Id,
    ) -> Result<UploadRow, DriveError> {
        let row = sqlx::query(sqlx::AssertSqlSafe(format!(
            "SELECT {UPLOAD_COLUMNS} FROM drive_uploads WHERE id = $1 AND workspace_id = $2 AND user_id = $3"
        )))
        .bind(upload_id.to_string())
        .bind(workspace_id.to_string())
        .bind(actor.user_id.to_string())
        .fetch_optional(self.database.pool())
        .await?;
        let upload = row
            .as_ref()
            .map(upload_from_row)
            .transpose()?
            .ok_or(DriveError::NotFound)?;
        if upload.item_id.is_none() && upload.expires_at <= TimestampMillis::now().as_millis() {
            return Err(DriveError::NotFound);
        }
        Ok(upload)
    }

    /// The state of an upload for HEAD: offset, length, expiry and the item once it is complete. An upload whose
    /// bytes are all in but that has no item (its completion failed) is completed here, so a client that resumes
    /// with HEAD gets its file; a completion that still cannot be done answers its error.
    pub(crate) async fn status(
        &self,
        workspace_id: Id,
        actor: &Actor,
        upload_id: Id,
        request_id: &str,
    ) -> Result<(u64, u64, i64, Option<Id>), TusError> {
        let mut upload = self.find(workspace_id, actor, upload_id).await?;
        if upload.item_id.is_none() && upload.upload_offset == upload.size {
            upload.item_id = Some(
                self.heal(workspace_id, actor, upload_id, request_id)
                    .await?,
            );
        }
        Ok((
            upload.upload_offset,
            upload.size,
            upload.expires_at,
            upload.item_id,
        ))
    }

    /// Writes one PATCH body at `offset`. The body goes to a temp file; only a complete body (all of
    /// `Content-Length`) moves the offset. `declared` is the `Content-Length`.
    #[allow(clippy::too_many_arguments)]
    pub(crate) async fn write(
        &self,
        workspace_id: Id,
        actor: &Actor,
        upload_id: Id,
        offset: u64,
        declared: Option<u64>,
        body: Body,
        request_id: &str,
    ) -> Result<Written, TusError> {
        let upload = self.find(workspace_id, actor, upload_id).await?;
        if let Some(item) = upload.item_id {
            // Done already: a repeat of the last request learns the item again.
            return if offset == upload.size && declared.unwrap_or(0) == 0 {
                Ok(Written {
                    offset: upload.size,
                    item: Some(item),
                    expires_at: upload.expires_at,
                })
            } else {
                Err(DriveError::Conflict("upload_offset_mismatch").into())
            };
        }
        if offset != upload.upload_offset {
            return Err(DriveError::Conflict("upload_offset_mismatch").into());
        }
        let room = upload.size - offset;
        if declared.is_some_and(|declared| declared > room) {
            return Err(TusError::TooLong);
        }
        if room == 0 {
            // Every byte is in, but the completion failed: an empty PATCH tries it again.
            let item = self
                .heal(workspace_id, actor, upload_id, request_id)
                .await?;
            return Ok(Written {
                offset: upload.size,
                item: Some(item),
                expires_at: upload.expires_at,
            });
        }
        let s3 = upload.storage != Storage::Local;
        let too_small = |length: u64| s3 && length < S3_MIN_PART && offset + length < upload.size;
        if declared.is_some_and(too_small) {
            return Err(TusError::BadRequest("part_too_small"));
        }
        // Dropping the request while the body streams deletes the temp file (`TempFile`).
        let (temporary, received) = self.receive(body, declared, room).await?;
        if received == 0 {
            return Ok(Written {
                offset,
                item: None,
                expires_at: upload.expires_at,
            });
        }
        if too_small(received) {
            return Err(TusError::BadRequest("part_too_small"));
        }
        // The body is in. The rest runs on its own task: a client that hangs up now must not stop it with the
        // lease taken or the chunk half written.
        let this = self.clone();
        let actor = actor.clone();
        let request_id = request_id.to_owned();
        tokio::spawn(async move {
            let (offset, expires_at, lease) = this
                .write_chunk(&upload, &actor, temporary.path(), received)
                .await?;
            drop(temporary);
            let item = match lease {
                Some(lease) => {
                    let completed = this
                        .complete(workspace_id, &actor, upload_id, Some(lease), &request_id)
                        .await;
                    if completed.is_err() {
                        // `complete` releases it too, except when it fails before it starts.
                        this.release(&upload, lease).await;
                    }
                    // The chunk is stored: a completion that may still succeed answers 423, not 500.
                    Some(completed.map_err(|error| retry_completion(error, upload_id))?)
                }
                None => None,
            };
            Ok(Written {
                offset,
                item,
                expires_at,
            })
        })
        .await
        .map_err(storage_error)?
    }

    /// Streams a PATCH body into a new temp file and returns it with its length. A body that breaks off, or
    /// ends before `declared`, is refused; its file goes with the returned guard, or at once on an error.
    async fn receive(
        &self,
        body: Body,
        declared: Option<u64>,
        room: u64,
    ) -> Result<(TempFile, u64), TusError> {
        let temporary = TempFile(self.uploads.create_temporary().map_err(storage_error)?);
        let mut file = tokio::fs::OpenOptions::new()
            .write(true)
            .open(temporary.path())
            .await
            .map_err(storage_error)?;
        let mut stream = body.into_data_stream();
        let mut received = 0_u64;
        while let Some(chunk) = stream.next().await {
            let chunk = chunk.map_err(|_| TusError::BadRequest("upload_body_incomplete"))?;
            received = received.saturating_add(chunk.len() as u64);
            if received > room {
                return Err(TusError::TooLong);
            }
            file.write_all(&chunk).await.map_err(storage_error)?;
        }
        file.flush().await.map_err(storage_error)?;
        if declared.is_some_and(|declared| declared != received) {
            return Err(TusError::BadRequest("upload_body_incomplete"));
        }
        Ok((temporary, received))
    }

    /// Leases the upload at its offset, writes the chunk (outside any transaction) and moves the offset; each
    /// chunk moves the expiry to a day from now, at most [`MAX_AGE_MILLIS`] after the creation. Returns the new offset and expiry, and the lease when the
    /// upload is now complete (the completion keeps it).
    async fn write_chunk(
        &self,
        upload: &UploadRow,
        actor: &Actor,
        temporary: &Path,
        received: u64,
    ) -> Result<(u64, i64, Option<i64>), TusError> {
        let expected = i64::try_from(upload.upload_offset).map_err(|_| DriveError::TooLarge)?;
        let now = TimestampMillis::now().as_millis();
        let lease = now.saturating_add(LEASE_MILLIS);
        let mut tx = self
            .database
            .workspace_transaction(upload.workspace_id)
            .await?;
        // The caller must still be allowed to add files there (404 without access, 403 with a lower role). A
        // folder in the trash still takes the bytes: the completion waits until it is restored.
        let role = match upload.parent_id {
            Some(parent) => {
                access::role_on_item(&mut tx, upload.workspace_id, actor, parent).await?
            }
            None => {
                access::role_on_drive(&mut tx, upload.workspace_id, actor, upload.drive_id).await?
            }
        };
        match role {
            None => return Err(DriveError::NotFound.into()),
            Some(role) if !role.can_edit() => return Err(DriveError::Forbidden.into()),
            Some(_) => {}
        }
        let leased = sqlx::query(
            "UPDATE drive_uploads SET lease_until = $1 WHERE id = $2 AND upload_offset = $3 \
             AND item_id IS NULL AND expires_at > $4 AND (lease_until IS NULL OR lease_until < $4)",
        )
        .bind(lease)
        .bind(upload.id.to_string())
        .bind(expected)
        .bind(now)
        .execute(&mut *tx)
        .await?
        .rows_affected();
        tx.commit().await?;
        if leased == 0 {
            let current: Option<i64> =
                sqlx::query_scalar("SELECT upload_offset FROM drive_uploads WHERE id = $1")
                    .bind(upload.id.to_string())
                    .fetch_optional(self.database.pool())
                    .await?;
            return Err(match current {
                None => DriveError::NotFound,
                Some(current) if current != expected => {
                    DriveError::Conflict("upload_offset_mismatch")
                }
                Some(_) => DriveError::Conflict("upload_busy"),
            }
            .into());
        }

        let parts = match self.store_chunk(upload, temporary).await {
            Ok(parts) => parts,
            Err(error) => {
                self.release(upload, lease).await;
                return Err(error);
            }
        };
        let offset = upload.upload_offset + received;
        let complete = offset == upload.size;
        let new_offset = i64::try_from(offset).map_err(|_| DriveError::TooLarge)?;
        let committed_at = TimestampMillis::now().as_millis();
        let expires_at = committed_at
            .saturating_add(EXPIRY_MILLIS)
            .min(upload.created_at.saturating_add(MAX_AGE_MILLIS));
        let parts = serde_json::to_string(&parts).map_err(storage_error)?;
        let moved = async {
            let mut tx = self
                .database
                .workspace_transaction(upload.workspace_id)
                .await?;
            // Only the holder of this lease moves the offset: a request whose lease ran out lost the chunk. An
            // upload that expired meanwhile stays expired (the expiry job may have removed its staging).
            let moved = sqlx::query(
                "UPDATE drive_uploads SET upload_offset = $1, parts = $2, expires_at = $3, lease_until = $4 \
                 WHERE id = $5 AND upload_offset = $6 AND lease_until = $7 AND expires_at > $8",
            )
            .bind(new_offset)
            .bind(parts)
            .bind(expires_at)
            .bind(complete.then_some(lease))
            .bind(upload.id.to_string())
            .bind(expected)
            .bind(lease)
            .bind(committed_at)
            .execute(&mut *tx)
            .await?
            .rows_affected();
            tx.commit().await?;
            Ok::<_, sqlx::Error>(moved)
        }
        .await;
        match moved {
            Ok(0) => Err(DriveError::Conflict("upload_offset_mismatch").into()),
            Ok(_) => Ok((offset, expires_at, complete.then_some(lease))),
            Err(error) => {
                self.release(upload, lease).await;
                Err(error.into())
            }
        }
    }

    /// Takes the lease of an unfinished upload, for its completion or its termination. 409 `upload_busy` while
    /// another request holds it, 409 `upload_complete` once it has its item.
    async fn take_lease(&self, upload: &UploadRow) -> Result<i64, TusError> {
        let now = TimestampMillis::now().as_millis();
        let lease = now.saturating_add(LEASE_MILLIS);
        let mut tx = self
            .database
            .workspace_transaction(upload.workspace_id)
            .await?;
        let leased = sqlx::query(
            "UPDATE drive_uploads SET lease_until = $1 WHERE id = $2 AND item_id IS NULL AND expires_at > $3 \
             AND (lease_until IS NULL OR lease_until < $3)",
        )
        .bind(lease)
        .bind(upload.id.to_string())
        .bind(now)
        .execute(&mut *tx)
        .await?
        .rows_affected();
        tx.commit().await?;
        if leased > 0 {
            return Ok(lease);
        }
        let current: Option<(Option<String>, i64)> =
            sqlx::query_as("SELECT item_id, expires_at FROM drive_uploads WHERE id = $1")
                .bind(upload.id.to_string())
                .fetch_optional(self.database.pool())
                .await?;
        Err(match current {
            None => DriveError::NotFound,
            Some((Some(_), _)) => DriveError::Conflict("upload_complete"),
            Some((None, expires_at)) if expires_at <= now => DriveError::NotFound,
            Some(_) => DriveError::Conflict("upload_busy"),
        }
        .into())
    }

    /// Ends a lease after a failed step, so the client can retry at once. A failure is logged: the lease runs
    /// out by itself.
    async fn release(&self, upload: &UploadRow, lease: i64) {
        let released = async {
            let mut tx = self
                .database
                .workspace_transaction(upload.workspace_id)
                .await?;
            sqlx::query(
                "UPDATE drive_uploads SET lease_until = NULL WHERE id = $1 AND lease_until = $2",
            )
            .bind(upload.id.to_string())
            .bind(lease)
            .execute(&mut *tx)
            .await?;
            tx.commit().await
        }
        .await;
        if let Err(error) = released {
            tracing::warn!(%error, upload_id = %upload.id, "could not release the lease of a drive upload");
        }
    }

    /// Writes the chunk at the upload's offset and returns the S3 parts with it.
    async fn store_chunk(
        &self,
        upload: &UploadRow,
        temporary: &Path,
    ) -> Result<Vec<Part>, TusError> {
        let mut parts = upload.parts.clone();
        match upload.storage {
            Storage::Local => {
                let staging = self
                    .uploads
                    .temporary_path_for(upload.id)
                    .map_err(storage_error)?;
                let mut file = tokio::fs::OpenOptions::new()
                    .write(true)
                    .open(&staging)
                    .await
                    .map_err(storage_error)?;
                // Bytes past the offset are from a write whose offset never moved: drop them.
                file.set_len(upload.upload_offset)
                    .await
                    .map_err(storage_error)?;
                file.seek(std::io::SeekFrom::Start(upload.upload_offset))
                    .await
                    .map_err(storage_error)?;
                let mut chunk = tokio::fs::File::open(temporary)
                    .await
                    .map_err(storage_error)?;
                tokio::io::copy(&mut chunk, &mut file)
                    .await
                    .map_err(storage_error)?;
                file.sync_data().await.map_err(storage_error)?;
            }
            Storage::S3 | Storage::WorkspaceS3 => {
                if parts.len() >= S3_MAX_PARTS {
                    return Err(TusError::BadRequest("too_many_parts"));
                }
                let number = u32::try_from(parts.len() + 1).map_err(storage_error)?;
                let (Some(bucket), Some(s3_upload_id)) = (
                    self.bucket(upload.storage, upload.workspace_id),
                    upload.s3_upload_id.as_deref(),
                ) else {
                    return Err(TusError::Storage(
                        "the bucket of the upload is no longer configured".to_owned(),
                    ));
                };
                let etag = bucket
                    .upload_part(&upload.staging_key, s3_upload_id, number, temporary)
                    .await
                    .map_err(storage_error)?;
                parts.push(Part { n: number, etag });
            }
        }
        Ok(parts)
    }

    /// Finishes an upload whose bytes are all in, under its lease (`lease`, or a new one): joins the S3 parts,
    /// then creates the `processing` drive item, links it and queues `drive.finalize`, in one transaction. The
    /// caller still needs `Editor` on the folder, which must be live; otherwise the lease goes and the upload
    /// stays (a HEAD or an empty PATCH tries again) until it expires. A repeat returns the item of the first run.
    async fn complete(
        &self,
        workspace_id: Id,
        actor: &Actor,
        upload_id: Id,
        lease: Option<i64>,
        request_id: &str,
    ) -> Result<Id, TusError> {
        let upload = self.find(workspace_id, actor, upload_id).await?;
        if let Some(item) = upload.item_id {
            return Ok(item);
        }
        if upload.upload_offset != upload.size {
            return Err(DriveError::Conflict("upload_offset_mismatch").into());
        }
        let lease = match lease {
            Some(lease) => lease,
            None => match self.take_lease(&upload).await {
                Ok(lease) => lease,
                Err(TusError::Drive(DriveError::Conflict("upload_complete"))) => {
                    // A parallel completion won.
                    let upload = self.find(workspace_id, actor, upload_id).await?;
                    return upload.item_id.ok_or(DriveError::NotFound.into());
                }
                Err(error) => return Err(error),
            },
        };
        let completed = self
            .complete_leased(&upload, actor, lease, request_id)
            .await;
        if completed.is_err() {
            self.release(&upload, lease).await;
        }
        completed
    }

    /// [`Self::complete`] on its own task, so a client that hangs up cannot stop it with the lease taken.
    async fn complete_detached(
        &self,
        workspace_id: Id,
        actor: &Actor,
        upload_id: Id,
        request_id: &str,
    ) -> Result<Id, TusError> {
        let this = self.clone();
        let actor = actor.clone();
        let request_id = request_id.to_owned();
        tokio::spawn(async move {
            this.complete(workspace_id, &actor, upload_id, None, &request_id)
                .await
        })
        .await
        .map_err(storage_error)?
    }

    /// Completes an upload whose bytes are all in, for a client that resumes (HEAD, or an empty PATCH at the
    /// full length). tus-js-client starts a new upload on any answer but 2xx and 423, so only a final answer
    /// (404, 403, 422) may go out: a completion that is running elsewhere, takes longer than [`HEAL_WAIT`] or
    /// hits a passing error answers 423 Locked, and the client asks again. A completion that outlives the wait
    /// keeps running on its task.
    async fn heal(
        &self,
        workspace_id: Id,
        actor: &Actor,
        upload_id: Id,
        request_id: &str,
    ) -> Result<Id, TusError> {
        let this = self.clone();
        let actor = actor.clone();
        let request_id = request_id.to_owned();
        let task = tokio::spawn(async move {
            this.complete(workspace_id, &actor, upload_id, None, &request_id)
                .await
        });
        let completed = match tokio::time::timeout(HEAL_WAIT, task).await {
            Err(_) => return Err(TusError::Locked),
            Ok(joined) => joined
                .map_err(storage_error)
                .and_then(|completed| completed),
        };
        completed.map_err(|error| retry_completion(error, upload_id))
    }

    async fn complete_leased(
        &self,
        upload: &UploadRow,
        actor: &Actor,
        lease: i64,
        request_id: &str,
    ) -> Result<Id, TusError> {
        let workspace_id = upload.workspace_id;
        let upload_id = upload.id;
        if let Some(s3_upload_id) = &upload.s3_upload_id {
            let bucket = self
                .bucket(upload.storage, workspace_id)
                .ok_or_else(|| storage_error("the bucket of the upload is no longer configured"))?;
            let parts: Vec<(u32, String)> = upload
                .parts
                .iter()
                .map(|part| (part.n, part.etag.clone()))
                .collect();
            if let Err(error) = bucket
                .complete_multipart(&upload.staging_key, s3_upload_id, &parts, upload.size)
                .await
            {
                // A join that ran before (its transaction failed after) left the object in place. Otherwise
                // the outcome is unknown (a join that timed out may still finish in S3): 423, and the client
                // asks again.
                let joined = bucket
                    .last_modified(&upload.staging_key)
                    .await
                    .ok()
                    .flatten()
                    .is_some();
                if !joined {
                    return Err(storage_error(error));
                }
            }
        }

        let now = TimestampMillis::now();
        let item_id = Id::new_v7();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        // Still ours, unfinished and not expired: the lease could have run out during the S3 join.
        let current: Option<UploadState> = sqlx::query_as(
            "SELECT item_id, lease_until, expires_at, parent_id FROM drive_uploads WHERE id = $1",
        )
        .bind(upload_id.to_string())
        .fetch_optional(&mut *tx)
        .await?;
        let parent_now = match current {
            None => return Err(DriveError::NotFound.into()),
            Some((Some(item), _, _, _)) => return Ok(super::items::parse_id(item)?),
            Some((None, held, _, _)) if held != Some(lease) => {
                return Err(DriveError::Conflict("upload_busy").into());
            }
            Some((None, _, expires_at, _)) if expires_at <= now.as_millis() => {
                return Err(DriveError::NotFound.into());
            }
            Some((None, _, _, parent)) => parent,
        };
        // The folder was deleted meanwhile (the row's parent became NULL): 404, never a file at the root.
        if upload.parent_id.is_some() && parent_now.is_none() {
            return Err(DriveError::NotFound.into());
        }
        // The file goes to the folder's drive now: the folder may have moved to another drive meanwhile, and
        // the role is checked there.
        let drive_id = match upload.parent_id {
            Some(parent) => {
                let drive: Option<String> = sqlx::query_scalar(
                    "SELECT drive_id FROM drive_items WHERE id = $1 AND workspace_id = $2",
                )
                .bind(parent.to_string())
                .bind(workspace_id.to_string())
                .fetch_optional(&mut *tx)
                .await?;
                super::items::parse_id(drive.ok_or(DriveError::NotFound)?)?
            }
            None => upload.drive_id,
        };
        target_role(&mut tx, workspace_id, actor, drive_id, upload.parent_id).await?;
        if let Some(parent) = upload.parent_id
            && chain_stats(&mut tx, parent, parent).await?.1 + 1 > MAX_DEPTH
        {
            return Err(DriveError::Unprocessable("too_deep").into());
        }
        let name = unique_name(&mut tx, drive_id, upload.parent_id, &upload.name).await?;
        let size = i64::try_from(upload.size).map_err(|_| DriveError::TooLarge)?;
        sqlx::query(
            "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, media_type, \
             byte_size, status, created_by, updated_by, created_at, updated_at, version) \
             VALUES ($1, $2, $3, $4, 'file', $5, $6, $7, $8, 'processing', $9, $9, $10, $10, 0)",
        )
        .bind(item_id.to_string())
        .bind(workspace_id.to_string())
        .bind(drive_id.to_string())
        .bind(upload.parent_id.map(|parent| parent.to_string()))
        .bind(&name)
        .bind(name_key(&name))
        .bind(upload.declared_media_type.as_deref())
        .bind(size)
        .bind(actor.user_id.to_string())
        .bind(now.as_millis())
        .execute(&mut *tx)
        .await?;
        // The S3 parts are joined now: no multipart upload is left to abort.
        sqlx::query(
            "UPDATE drive_uploads SET item_id = $1, drive_id = $2, s3_upload_id = NULL, lease_until = NULL \
             WHERE id = $3",
        )
        .bind(item_id.to_string())
        .bind(drive_id.to_string())
        .bind(upload_id.to_string())
        .execute(&mut *tx)
        .await?;
        let job = Job::new(
            finalize_kind(),
            json!({ "upload_id": upload_id.to_string() }),
            now,
        )
        .with_workspace(workspace_id.to_string());
        JobStore::enqueue_in(&mut tx, &job)
            .await
            .map_err(|error| sqlx::Error::Protocol(error.to_string()))?;
        record(
            &mut tx,
            workspace_id,
            actor,
            "drive.file_uploaded",
            item_id,
            request_id,
            json!({
                "drive_id": drive_id,
                "parent_id": upload.parent_id,
                "byte_size": size,
            }),
            now,
        )
        .await?;
        let recipients = access::audience(&mut tx, workspace_id, item_id).await?;
        tx.commit().await?;
        publish_changed(&self.database, workspace_id, recipients, drive_id, item_id).await;
        Ok(item_id)
    }

    /// Ends an unfinished upload (tus termination) under its lease: its staging goes, then its row. 409
    /// `upload_busy` while a PATCH or a completion holds it. Runs on its own task, so a client that hangs up
    /// cannot leave the lease taken.
    pub(crate) async fn terminate(
        &self,
        workspace_id: Id,
        actor: &Actor,
        upload_id: Id,
    ) -> Result<(), TusError> {
        let upload = self.find(workspace_id, actor, upload_id).await?;
        if upload.item_id.is_some() {
            return Err(DriveError::Conflict("upload_complete").into());
        }
        let this = self.clone();
        tokio::spawn(async move {
            let lease = this.take_lease(&upload).await?;
            if let Err(error) = this.discard(&StagedBytes::of(&upload)).await {
                this.release(&upload, lease).await;
                return Err(error);
            }
            let mut tx = this.database.workspace_transaction(workspace_id).await?;
            let deleted = sqlx::query(
                "DELETE FROM drive_uploads WHERE id = $1 AND item_id IS NULL AND lease_until = $2",
            )
            .bind(upload_id.to_string())
            .bind(lease)
            .execute(&mut *tx)
            .await?
            .rows_affected();
            tx.commit().await?;
            if deleted == 0 {
                // The lease ran out during the staging delete and another request took the upload.
                return Err(DriveError::Conflict("upload_busy").into());
            }
            Ok(())
        })
        .await
        .map_err(storage_error)?
    }

    /// Removes the staged bytes: the local staging file, or the S3 multipart upload and staging object.
    pub(super) async fn discard(&self, staged: &StagedBytes) -> Result<(), TusError> {
        match staged.storage {
            Storage::Local => {
                let path = self
                    .uploads
                    .temporary_path_for(staged.id)
                    .map_err(storage_error)?;
                self.uploads
                    .delete_temporary(&path)
                    .await
                    .map_err(storage_error)
            }
            Storage::S3 | Storage::WorkspaceS3 => {
                let Some(bucket) = self.bucket(staged.storage, staged.workspace_id) else {
                    // Nothing can reach the bucket any more; its lifecycle rules have to clean up.
                    tracing::warn!(upload_id = %staged.id, "the bucket of a drive upload is gone; leaving its parts");
                    return Ok(());
                };
                if let Some(s3_upload_id) = &staged.s3_upload_id {
                    bucket
                        .abort_multipart(&staged.staging_key, s3_upload_id)
                        .await
                        .map_err(storage_error)?;
                }
                bucket
                    .delete(&staged.staging_key)
                    .await
                    .map_err(storage_error)
            }
        }
    }

    /// Removes the uploads that expired unfinished (`expires_at` passed, no item), in batches: the staging
    /// first, then the rows. Also removes the expired rows of finished uploads whose item is no longer
    /// `processing`, which the finalize job left when its cleanup failed. Safe to run again: a row whose staging
    /// could not be removed stays for the next run. Returns how many uploads went.
    pub async fn expire(&self, now: TimestampMillis) -> Result<u64, sqlx::Error> {
        let now = now.as_millis();
        Ok(self.expire_pass(now, Pass::Unfinished).await?
            + self.expire_pass(now, Pass::Finished).await?
            + self
                .expire_pass(now.saturating_sub(STALE_MILLIS), Pass::Stale)
                .await?)
    }

    /// One pass of [`Self::expire`]: the rows with `expires_at <= now` of the kind `pass`.
    async fn expire_pass(&self, now: i64, pass: Pass) -> Result<u64, sqlx::Error> {
        let which = match pass {
            Pass::Unfinished => "item_id IS NULL AND (lease_until IS NULL OR lease_until < $1)",
            Pass::Finished => {
                "item_id IS NOT NULL AND EXISTS (SELECT 1 FROM drive_items i \
                 WHERE i.id = drive_uploads.item_id AND i.status <> 'processing')"
            }
            Pass::Stale => {
                "item_id IS NOT NULL AND EXISTS (SELECT 1 FROM drive_items i \
                 WHERE i.id = drive_uploads.item_id AND i.status = 'processing')"
            }
        };
        let finished = pass != Pass::Unfinished;
        let mut removed = 0;
        let mut after = String::new();
        loop {
            let rows = sqlx::query(sqlx::AssertSqlSafe(format!(
                "SELECT {UPLOAD_COLUMNS} FROM drive_uploads WHERE expires_at <= $1 AND {which} \
                 AND id > $2 ORDER BY id LIMIT $3"
            )))
            .bind(now)
            .bind(&after)
            .bind(EXPIRE_BATCH)
            .fetch_all(self.database.pool())
            .await?;
            let Some(last) = rows.last() else {
                break;
            };
            after = last.get("id");
            let full = rows.len() as i64 == EXPIRE_BATCH;
            let mut gone = Vec::new();
            for row in &rows {
                let upload = upload_from_row(row)?;
                if pass == Pass::Stale
                    && let Err(error) = super::finalize::fail_stale(self, &upload).await
                {
                    tracing::warn!(%error, upload_id = %upload.id, "could not fail a stuck drive upload; retrying on the next run");
                    continue;
                }
                match self.discard(&StagedBytes::of(&upload)).await {
                    Ok(()) => gone.push(upload.id),
                    Err(error) => {
                        tracing::warn!(?error, upload_id = %upload.id, "could not remove an expired drive upload; retrying on the next run");
                    }
                }
            }
            if !gone.is_empty() {
                // The rows can belong to several workspaces.
                let mut tx = self.database.immediate_transaction().await?;
                let mut sql = orbit_platform::SqlBuilder::new("DELETE FROM drive_uploads WHERE ");
                if finished {
                    sql.push("item_id IS NOT NULL");
                } else {
                    // A row that is leased or no longer expired stays (defence in depth: an expired row cannot be
                    // leased, and a late offset commit cannot revive it).
                    sql.push("item_id IS NULL AND expires_at <= ");
                    sql.push_bind(now);
                    sql.push(" AND (lease_until IS NULL OR lease_until < ");
                    sql.push_bind(now);
                    sql.push(")");
                }
                sql.push(" AND id IN (");
                {
                    let mut list = sql.separated(", ");
                    for id in &gone {
                        list.push_bind(id.to_string());
                    }
                }
                sql.push(")");
                removed += sql.build().execute(&mut *tx).await?.rows_affected();
                tx.commit().await?;
            }
            if !full {
                break;
            }
        }
        Ok(removed)
    }
}

/// The rows that one pass of [`DriveUploads::expire`] removes.
#[derive(Clone, Copy, Eq, PartialEq)]
enum Pass {
    /// Uploads nobody finished.
    Unfinished,
    /// Finished uploads whose item is ready or failed, left by a finalize whose cleanup failed.
    Finished,
    /// Finished uploads whose item is still `processing` a day after the upload expired: no finalize can still
    /// run (its retries end well before), so the item fails.
    Stale,
}

/// How long after its expiry a finished upload whose item is still `processing` counts as stuck.
const STALE_MILLIS: i64 = 24 * 60 * 60 * 1000;

/// What [`DriveUploads::discard`] needs of an upload.
pub(super) struct StagedBytes {
    id: Id,
    workspace_id: Id,
    storage: Storage,
    staging_key: String,
    s3_upload_id: Option<String>,
}

impl StagedBytes {
    pub(super) fn of(upload: &UploadRow) -> Self {
        Self {
            id: upload.id,
            workspace_id: upload.workspace_id,
            storage: upload.storage,
            staging_key: upload.staging_key.clone(),
            s3_upload_id: upload.s3_upload_id.clone(),
        }
    }
}

// HTTP

/// The tus routes. Every response carries `Tus-Resumable`; a request (other than OPTIONS) for another protocol
/// version gets 412.
pub(crate) fn router() -> axum::Router<DriveState> {
    axum::Router::new()
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/uploads",
            post(create_upload).options(upload_options),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/uploads/{upload_id}",
            axum::routing::head(head_upload)
                .patch(patch_upload)
                .delete(delete_upload),
        )
        .layer(middleware::from_fn(tus_protocol))
}

/// The same routes for the public API: an API token with `drive:write`.
pub(crate) fn public_router() -> axum::Router<DriveState> {
    axum::Router::new()
        .route(
            "/api/public/v1/workspaces/{workspace_id}/drive/uploads",
            post(create_upload).options(upload_options),
        )
        .route(
            "/api/public/v1/workspaces/{workspace_id}/drive/uploads/{upload_id}",
            axum::routing::head(head_upload)
                .patch(patch_upload)
                .delete(delete_upload),
        )
        .layer(middleware::from_fn(tus_protocol))
}

async fn tus_protocol(request: Request, next: Next) -> Response {
    let version_ok = request.method() == Method::OPTIONS
        || request
            .headers()
            .get("tus-resumable")
            .is_some_and(|version| version.as_bytes() == TUS_VERSION.as_bytes());
    let mut response = if version_ok {
        next.run(request).await
    } else {
        let mut response = StatusCode::PRECONDITION_FAILED.into_response();
        response
            .headers_mut()
            .insert("tus-version", HeaderValue::from_static(TUS_VERSION));
        response
    };
    response
        .headers_mut()
        .insert("tus-resumable", HeaderValue::from_static(TUS_VERSION));
    response
}

/// Who is calling, as a member of the workspace: the session, or on the public API a token with `drive:write`
/// (every tus request writes, even a HEAD). Guests and outsiders get 404: Drive does not exist for them.
async fn authenticate(
    state: &DriveState,
    headers: &Caller,
    workspace: &str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<(Id, Actor, DriveUploads), Response> {
    let identity = identify(state, headers, workspace, instance, request_id, true)
        .await
        .map_err(IntoResponse::into_response)?;
    let not_found =
        || drive_problem(DriveError::NotFound, instance.to_owned(), request_id).into_response();
    let workspace_id: Id = workspace.parse().map_err(|_| not_found())?;
    let actor = match state.drives.actor(workspace_id, identity.user_id).await {
        Ok(actor) => actor,
        Err(DriveError::Forbidden | DriveError::NotFound) => return Err(not_found()),
        Err(error) => {
            return Err(drive_problem(error, instance.to_owned(), request_id).into_response());
        }
    };
    let uploads = state.uploads.clone().ok_or_else(not_found)?;
    Ok((workspace_id, actor, uploads))
}

fn tus_problem(
    error: TusError,
    instance: String,
    request_id: Option<&Extension<RequestId>>,
) -> Response {
    match error {
        // Over the storage quota: 413 `storage_quota_exceeded`, as attachments and Save to Drive answer.
        TusError::Drive(error) => drive_problem(error, instance, request_id),
        TusError::BadRequest(code) => ApiError::new(
            StatusCode::BAD_REQUEST,
            code,
            "Upload request not accepted",
            "The upload request is not valid for this upload.",
            instance,
            request_id,
        ),
        TusError::TooLong => ApiError::new(
            StatusCode::PAYLOAD_TOO_LARGE,
            "upload_length_exceeded",
            "Upload too long",
            "The bytes go past the length declared for this upload.",
            instance,
            request_id,
        ),
        TusError::UnsupportedType => ApiError::new(
            StatusCode::UNSUPPORTED_MEDIA_TYPE,
            "unsupported_media_type",
            "Unsupported media type",
            "Upload chunks use the content type application/offset+octet-stream.",
            instance,
            request_id,
        ),
        TusError::Locked => ApiError::new(
            StatusCode::LOCKED,
            "upload_locked",
            "Upload is being completed",
            "The upload is being completed. Try again shortly.",
            instance,
            request_id,
        ),
        TusError::Storage(error) => ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "internal_error",
            "Internal server error",
            "An unexpected error occurred. Use the request ID when contacting support.",
            instance,
            request_id,
        )
        .cause(error),
    }
    .into_response()
}

/// A header that holds a whole number of bytes.
fn number_header(headers: &HeaderMap, name: &str) -> Result<Option<u64>, TusError> {
    let Some(value) = headers.get(name) else {
        return Ok(None);
    };
    let value = value
        .to_str()
        .map_err(|_| TusError::BadRequest("invalid_header"))?;
    if value.is_empty() || !value.bytes().all(|byte| byte.is_ascii_digit()) {
        return Err(TusError::BadRequest("invalid_header"));
    }
    value
        .parse()
        .map(Some)
        .map_err(|_| TusError::BadRequest("invalid_header"))
}

/// `Upload-Metadata`: `key base64,key2 base64`. A key without a value is empty.
fn parse_metadata(value: &str) -> Result<HashMap<String, String>, TusError> {
    let mut pairs = HashMap::new();
    for pair in value.split(',') {
        let pair = pair.trim();
        if pair.is_empty() {
            continue;
        }
        let (key, encoded) = pair.split_once(' ').unwrap_or((pair, ""));
        let decoded = base64::engine::general_purpose::STANDARD
            .decode(encoded.trim())
            .ok()
            .and_then(|bytes| String::from_utf8(bytes).ok())
            .ok_or(TusError::BadRequest("invalid_upload_metadata"))?;
        pairs.insert(key.to_owned(), decoded);
    }
    Ok(pairs)
}

pub(super) fn http_date(millis: i64) -> String {
    chrono::DateTime::from_timestamp_millis(millis)
        .unwrap_or_default()
        .format("%a, %d %b %Y %H:%M:%S GMT")
        .to_string()
}

fn set_header(response: &mut Response, name: &'static str, value: String) {
    if let Ok(value) = HeaderValue::from_str(&value) {
        response.headers_mut().insert(name, value);
    }
}

async fn upload_options(State(state): State<DriveState>) -> Response {
    let mut response = StatusCode::NO_CONTENT.into_response();
    response
        .headers_mut()
        .insert("tus-version", HeaderValue::from_static(TUS_VERSION));
    response
        .headers_mut()
        .insert("tus-extension", HeaderValue::from_static(TUS_EXTENSIONS));
    if let Some(uploads) = &state.uploads {
        match uploads.max_file_bytes().await {
            Ok(max) => set_header(&mut response, "tus-max-size", max.to_string()),
            Err(error) => tracing::warn!(%error, "could not read the Drive file size limit"),
        }
    }
    response
}

async fn create_upload(
    State(state): State<DriveState>,
    UrlPath(workspace): UrlPath<String>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Response {
    let instance = headers.path().to_owned();
    let (workspace_id, actor, uploads) =
        match authenticate(&state, &headers, &workspace, &instance, request_id.as_ref()).await {
            Ok(scope) => scope,
            Err(response) => return response,
        };
    let created = async {
        if headers.contains_key("upload-defer-length") {
            return Err(TusError::BadRequest("upload_defer_length_unsupported"));
        }
        let size = number_header(&headers, "upload-length")?
            .ok_or(TusError::BadRequest("upload_length_required"))?;
        let metadata = headers
            .get("upload-metadata")
            .map(|value| {
                value
                    .to_str()
                    .map_err(|_| TusError::BadRequest("invalid_upload_metadata"))
                    .and_then(parse_metadata)
            })
            .transpose()?
            .unwrap_or_default();
        let id = |key: &str| -> Result<Option<Id>, TusError> {
            metadata
                .get(key)
                .filter(|value| !value.is_empty())
                .map(|value| value.parse().map_err(|_| DriveError::NotFound.into()))
                .transpose()
        };
        let drive_id = id("drive_id")?.ok_or(DriveError::Validation("drive_id"))?;
        let parent_id = id("parent_id")?;
        let name = metadata
            .get("name")
            .cloned()
            .ok_or(DriveError::Validation("name"))?;
        let media_type = match metadata.get("type").map(|value| value.trim()) {
            None | Some("") => None,
            Some(value) if value.len() <= 255 => Some(super::download::normalize_media_type(value)),
            Some(_) => return Err(DriveError::Validation("type").into()),
        };
        uploads
            .create(
                workspace_id,
                &actor,
                NewUpload {
                    drive_id,
                    parent_id,
                    name,
                    media_type,
                    size,
                },
                request_id_value(request_id.as_ref()),
            )
            .await
    }
    .await;
    match created {
        Ok(created) => {
            let mut response = StatusCode::CREATED.into_response();
            set_header(
                &mut response,
                "location",
                format!("{instance}/{}", created.id),
            );
            set_header(
                &mut response,
                "upload-expires",
                http_date(created.expires_at),
            );
            if let Some(item) = created.item {
                set_header(&mut response, "upload-offset", "0".to_owned());
                set_header(&mut response, ITEM_HEADER, item.to_string());
            }
            response
        }
        Err(error) => tus_problem(error, instance, request_id.as_ref()),
    }
}

async fn head_upload(
    State(state): State<DriveState>,
    UrlPath((workspace, upload)): UrlPath<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Response {
    let instance = headers.path().to_owned();
    let (workspace_id, actor, uploads) =
        match authenticate(&state, &headers, &workspace, &instance, request_id.as_ref()).await {
            Ok(scope) => scope,
            Err(response) => return response,
        };
    let status = match upload.parse() {
        Ok(upload_id) => {
            uploads
                .status(
                    workspace_id,
                    &actor,
                    upload_id,
                    request_id_value(request_id.as_ref()),
                )
                .await
        }
        Err(_) => Err(DriveError::NotFound.into()),
    };
    match status {
        Ok((offset, length, expires_at, item)) => {
            let mut response = StatusCode::OK.into_response();
            set_header(&mut response, "upload-offset", offset.to_string());
            set_header(&mut response, "upload-length", length.to_string());
            set_header(&mut response, "upload-expires", http_date(expires_at));
            response
                .headers_mut()
                .insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
            if let Some(item) = item {
                set_header(&mut response, ITEM_HEADER, item.to_string());
            }
            response
        }
        Err(error) => tus_problem(error, instance, request_id.as_ref()),
    }
}

async fn patch_upload(
    State(state): State<DriveState>,
    UrlPath((workspace, upload)): UrlPath<(String, String)>,
    request_id: Option<Extension<RequestId>>,
    request: Request,
) -> Response {
    let (parts, body) = request.into_parts();
    let headers = Caller::from_parts(&parts);
    let instance = headers.path().to_owned();
    let (workspace_id, actor, uploads) =
        match authenticate(&state, &headers, &workspace, &instance, request_id.as_ref()).await {
            Ok(scope) => scope,
            Err(response) => return response,
        };
    let written = async {
        let upload_id: Id = upload.parse().map_err(|_| DriveError::NotFound)?;
        let offset_type = headers
            .get(header::CONTENT_TYPE)
            .and_then(|value| value.to_str().ok())
            .is_some_and(|value| {
                value
                    .trim()
                    .to_ascii_lowercase()
                    .starts_with("application/offset+octet-stream")
            });
        if !offset_type {
            return Err(TusError::UnsupportedType);
        }
        let offset = number_header(&headers, "upload-offset")?
            .ok_or(TusError::BadRequest("upload_offset_required"))?;
        let declared = number_header(&headers, header::CONTENT_LENGTH.as_str())?;
        uploads
            .write(
                workspace_id,
                &actor,
                upload_id,
                offset,
                declared,
                body,
                request_id_value(request_id.as_ref()),
            )
            .await
    }
    .await;
    match written {
        Ok(written) => {
            let mut response = StatusCode::NO_CONTENT.into_response();
            set_header(&mut response, "upload-offset", written.offset.to_string());
            set_header(
                &mut response,
                "upload-expires",
                http_date(written.expires_at),
            );
            if let Some(item) = written.item {
                set_header(&mut response, ITEM_HEADER, item.to_string());
            }
            response
        }
        Err(error) => tus_problem(error, instance, request_id.as_ref()),
    }
}

async fn delete_upload(
    State(state): State<DriveState>,
    UrlPath((workspace, upload)): UrlPath<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Response {
    let instance = headers.path().to_owned();
    let (workspace_id, actor, uploads) =
        match authenticate(&state, &headers, &workspace, &instance, request_id.as_ref()).await {
            Ok(scope) => scope,
            Err(response) => return response,
        };
    let ended = match upload.parse() {
        Ok(upload_id) => uploads.terminate(workspace_id, &actor, upload_id).await,
        Err(_) => Err(DriveError::NotFound.into()),
    };
    match ended {
        Ok(()) => StatusCode::NO_CONTENT.into_response(),
        Err(error) => tus_problem(error, instance, request_id.as_ref()),
    }
}
