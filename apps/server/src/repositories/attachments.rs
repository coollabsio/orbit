use orbit_domain::Actor;
use orbit_platform::{
    AuthorizedAttachment, Backend, BlobDownload, Database, Flag, Id, NewAttachmentReference, Row,
    StagedUpload, TimestampMillis, UploadError, UploadService,
};
use serde::{Deserialize, Serialize};
use thiserror::Error;

use crate::audit::{self, AuditOutcome};

use super::identity::AuthenticatedSession;
use super::membership;
use super::project_access::user_sees_project_sql;
use super::tasks::CommentRecord;

const DAY_MILLIS: i64 = 24 * 60 * 60 * 1_000;

#[derive(Clone)]
pub struct AttachmentRepository {
    database: Database,
    uploads: UploadService,
}

#[derive(Clone, Debug)]
pub struct CreatedAttachment {
    pub id: Id,
    pub workspace_id: Id,
    pub task_id: Id,
    pub comment_id: Option<Id>,
    pub owner_id: Id,
    pub display_name: String,
    pub media_type: String,
    pub byte_size: u64,
    pub created_at: TimestampMillis,
    /// An admin deleted the stored file; the attachment stays to say so.
    pub deleted: bool,
}

/// A file attached to a task, as [`AttachmentRepository::task_files`] lists it.
#[derive(Clone, Debug)]
pub struct TaskFile {
    pub id: Id,
    pub sha256: String,
    pub byte_size: i64,
}

#[derive(Clone, Debug)]
pub struct AttachmentList {
    pub items: Vec<CreatedAttachment>,
    pub next_cursor: Option<String>,
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct AttachmentCursor {
    version: u8,
    scope: String,
    created_at: i64,
    id: String,
}

#[derive(Debug, Error)]
pub enum AttachmentRepositoryError {
    #[error("attachment target is unavailable")]
    NotFound,
    #[error("the comment belongs to another member")]
    Forbidden,
    #[error("attachment cursor is invalid")]
    InvalidCursor,
    #[error("attachment repository contains an invalid record")]
    InvalidRecord,
    #[error("attachment repository is unavailable")]
    Database(#[from] sqlx::Error),
    #[error(transparent)]
    Upload(#[from] UploadError),
}

/// Who reads or changes attachments: a signed-in session (which must stay live), or a member
/// acting through an API token that the token layer already checked.
#[derive(Clone, Copy)]
pub enum AttachmentCaller<'a> {
    Session(&'a AuthenticatedSession),
    Member(Id),
}

impl AttachmentCaller<'_> {
    fn user_id(self) -> Id {
        match self {
            Self::Session(session) => session.user.id,
            Self::Member(id) => id,
        }
    }
}

impl<'a> From<&'a AuthenticatedSession> for AttachmentCaller<'a> {
    fn from(session: &'a AuthenticatedSession) -> Self {
        Self::Session(session)
    }
}

impl AttachmentRepository {
    #[must_use]
    pub fn new(database: Database, uploads: UploadService) -> Self {
        Self { database, uploads }
    }

    pub async fn authorize_task(
        &self,
        caller: impl Into<AttachmentCaller<'_>>,
        workspace_id: Id,
        task_id: Id,
    ) -> Result<(), AttachmentRepositoryError> {
        let now = self.database.database_now().await?;
        let access = task_access(
            self.database.pool(),
            caller.into(),
            workspace_id,
            task_id,
            now.as_millis(),
        )
        .await?;
        if access {
            Ok(())
        } else {
            Err(AttachmentRepositoryError::NotFound)
        }
    }

    pub async fn require_comment(
        &self,
        caller: impl Into<AttachmentCaller<'_>>,
        workspace_id: Id,
        task_id: Id,
        comment_id: Id,
    ) -> Result<(), AttachmentRepositoryError> {
        self.authorize_task(caller, workspace_id, task_id).await?;
        let exists: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM task_comments WHERE id = $1 AND workspace_id = $2 AND task_id = $3",
        )
        .bind(comment_id.to_string())
        .bind(workspace_id.to_string())
        .bind(task_id.to_string())
        .fetch_one(self.database.pool())
        .await?;
        if exists == 1 {
            Ok(())
        } else {
            Err(AttachmentRepositoryError::NotFound)
        }
    }

    /// As `require_comment`, for a caller who is about to change the comment's attachments.
    /// Runs before the upload body is read; `finalize` checks again in its transaction.
    pub async fn require_comment_editor(
        &self,
        caller: impl Into<AttachmentCaller<'_>>,
        workspace_id: Id,
        task_id: Id,
        comment_id: Id,
    ) -> Result<(), AttachmentRepositoryError> {
        let caller: AttachmentCaller<'_> = caller.into();
        self.authorize_task(caller, workspace_id, task_id).await?;
        let mut connection = self.database.pool().acquire().await?;
        require_comment_editor(&mut connection, caller, workspace_id, task_id, comment_id).await
    }

    pub async fn list(
        &self,
        caller: impl Into<AttachmentCaller<'_>>,
        workspace_id: Id,
        task_id: Id,
        comment_id: Option<Id>,
        cursor: Option<&str>,
        limit: usize,
    ) -> Result<AttachmentList, AttachmentRepositoryError> {
        let scope = attachment_scope(workspace_id, task_id, comment_id);
        let after = cursor
            .map(|encoded| decode_cursor(encoded, &scope))
            .transpose()?;
        let limit = limit.clamp(1, 100);
        let fetch_limit =
            i64::try_from(limit + 1).map_err(|_| AttachmentRepositoryError::InvalidRecord)?;
        let comment = comment_id.map(|id| id.to_string());
        let now = self.database.database_now().await?;
        let mut transaction = self.database.immediate_transaction().await?;
        if !task_access(
            &mut *transaction,
            caller.into(),
            workspace_id,
            task_id,
            now.as_millis(),
        )
        .await?
        {
            return Err(AttachmentRepositoryError::NotFound);
        }
        if let Some(comment_id) = comment_id {
            let exists: i64 = sqlx::query_scalar(
                "SELECT COUNT(*) FROM task_comments WHERE id = $1 AND workspace_id = $2 AND task_id = $3",
            )
            .bind(comment_id.to_string())
            .bind(workspace_id.to_string())
            .bind(task_id.to_string())
            .fetch_one(&mut *transaction)
            .await?;
            if exists != 1 {
                return Err(AttachmentRepositoryError::NotFound);
            }
        }
        let rows = if let Some((created_at, id)) = after {
            sqlx::query(
                "SELECT id, workspace_id, task_id, comment_id, owner_id, display_name, media_type, \
                 byte_size, created_at, EXISTS (SELECT 1 FROM attachment_blobs b \
                 WHERE b.id = attachment_references.blob_id AND b.deleted_at IS NOT NULL) AS deleted \
                 FROM attachment_references WHERE workspace_id = $1 AND task_id = $2 \
                 AND comment_id IS NOT DISTINCT FROM $3 AND inline = 0 AND (created_at > $4 OR (created_at = $5 AND id > $6)) \
                 ORDER BY created_at, id LIMIT $7",
            )
            .bind(workspace_id.to_string())
            .bind(task_id.to_string())
            .bind(&comment)
            .bind(created_at)
            .bind(created_at)
            .bind(id)
            .bind(fetch_limit)
            .fetch_all(&mut *transaction)
            .await?
        } else {
            sqlx::query(
                "SELECT id, workspace_id, task_id, comment_id, owner_id, display_name, media_type, \
                 byte_size, created_at, EXISTS (SELECT 1 FROM attachment_blobs b \
                 WHERE b.id = attachment_references.blob_id AND b.deleted_at IS NOT NULL) AS deleted \
                 FROM attachment_references WHERE workspace_id = $1 AND task_id = $2 \
                 AND comment_id IS NOT DISTINCT FROM $3 AND inline = 0 ORDER BY created_at, id LIMIT $4",
            )
            .bind(workspace_id.to_string())
            .bind(task_id.to_string())
            .bind(&comment)
            .bind(fetch_limit)
            .fetch_all(&mut *transaction)
            .await?
        };
        transaction.commit().await?;
        let mut items = rows
            .into_iter()
            .map(attachment_from_row)
            .collect::<Result<Vec<_>, _>>()?;
        let has_more = items.len() > limit;
        items.truncate(limit);
        let next_cursor = if has_more {
            items
                .last()
                .map(|record| {
                    encode_cursor(&AttachmentCursor {
                        version: 1,
                        scope,
                        created_at: record.created_at.as_millis(),
                        id: record.id.to_string(),
                    })
                })
                .transpose()?
        } else {
            None
        };
        Ok(AttachmentList { items, next_cursor })
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn delete(
        &self,
        caller: impl Into<AttachmentCaller<'_>>,
        workspace_id: Id,
        task_id: Id,
        comment_id: Option<Id>,
        attachment_id: Id,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<(), AttachmentRepositoryError> {
        let caller: AttachmentCaller<'_> = caller.into();
        let mut transaction = self.database.immediate_transaction().await?;
        if !task_access(
            &mut *transaction,
            caller,
            workspace_id,
            task_id,
            now.as_millis(),
        )
        .await?
        {
            return Err(AttachmentRepositoryError::NotFound);
        }
        if let Some(comment_id) = comment_id {
            require_comment_editor(&mut transaction, caller, workspace_id, task_id, comment_id)
                .await?;
        }
        let row = sqlx::query(
            "SELECT blob_id FROM attachment_references WHERE id = $1 AND workspace_id = $2 \
             AND task_id = $3 AND comment_id IS NOT DISTINCT FROM $4",
        )
        .bind(attachment_id.to_string())
        .bind(workspace_id.to_string())
        .bind(task_id.to_string())
        .bind(comment_id.map(|id| id.to_string()))
        .fetch_optional(&mut *transaction)
        .await?
        .ok_or(AttachmentRepositoryError::NotFound)?;
        let blob_id: String = row.try_get("blob_id")?;
        sqlx::query("DELETE FROM attachment_references WHERE id = $1")
            .bind(attachment_id.to_string())
            .execute(&mut *transaction)
            .await?;
        let quarantine = match self.database.backend() {
            Backend::Sqlite => {
                "UPDATE attachment_blobs SET quarantine_until = MAX(quarantine_until, $1) \
                 WHERE id = $2 AND NOT EXISTS (SELECT 1 FROM attachment_references WHERE blob_id = $3) \
                 AND NOT EXISTS (SELECT 1 FROM page_files WHERE blob_id = $4) \
                 AND NOT EXISTS (SELECT 1 FROM chat_message_files WHERE blob_id = $5) \
                 AND NOT EXISTS (SELECT 1 FROM mail_receipts WHERE blob_id = $6) \
                 AND NOT EXISTS (SELECT 1 FROM mail_file_links WHERE blob_id = $7) \
                 AND NOT EXISTS (SELECT 1 FROM mail_draft_files WHERE blob_id = $8) \
                 AND NOT EXISTS (SELECT 1 FROM drive_items WHERE blob_id = $9)"
            }
            Backend::Postgres => {
                "UPDATE attachment_blobs SET quarantine_until = GREATEST(quarantine_until, $1) \
                 WHERE id = $2 AND NOT EXISTS (SELECT 1 FROM attachment_references WHERE blob_id = $3) \
                 AND NOT EXISTS (SELECT 1 FROM page_files WHERE blob_id = $4) \
                 AND NOT EXISTS (SELECT 1 FROM chat_message_files WHERE blob_id = $5) \
                 AND NOT EXISTS (SELECT 1 FROM mail_receipts WHERE blob_id = $6) \
                 AND NOT EXISTS (SELECT 1 FROM mail_file_links WHERE blob_id = $7) \
                 AND NOT EXISTS (SELECT 1 FROM mail_draft_files WHERE blob_id = $8) \
                 AND NOT EXISTS (SELECT 1 FROM drive_items WHERE blob_id = $9)"
            }
        };
        sqlx::query(quarantine)
            .bind(now.as_millis().saturating_add(DAY_MILLIS))
            .bind(&blob_id)
            .bind(&blob_id)
            .bind(&blob_id)
            .bind(&blob_id)
            .bind(&blob_id)
            .bind(&blob_id)
            .bind(&blob_id)
            .bind(&blob_id)
            .execute(&mut *transaction)
            .await?;
        audit::record(
            &mut transaction,
            workspace_id,
            Some(caller.user_id()),
            "attachment.deleted",
            AuditOutcome::Success,
            "attachment",
            Some(attachment_id),
            request_id,
            serde_json::json!({"task_id": task_id, "comment_id": comment_id}),
            now,
        )
        .await?;
        transaction.commit().await?;
        Ok(())
    }

    pub async fn download(
        &self,
        caller: impl Into<AttachmentCaller<'_>>,
        workspace_id: Id,
        task_id: Id,
        comment_id: Option<Id>,
        attachment_id: Id,
    ) -> Result<BlobDownload, AttachmentRepositoryError> {
        let caller: AttachmentCaller<'_> = caller.into();
        self.uploads
            .download(move || async move {
                self.authorized_attachment(caller, workspace_id, task_id, comment_id, attachment_id)
                    .await
                    .map_err(|error| match error {
                        AttachmentRepositoryError::NotFound => UploadError::Unauthorized,
                        AttachmentRepositoryError::Database(error) => UploadError::Database(error),
                        AttachmentRepositoryError::Upload(error) => error,
                        AttachmentRepositoryError::Forbidden
                        | AttachmentRepositoryError::InvalidCursor
                        | AttachmentRepositoryError::InvalidRecord => UploadError::Unauthorized,
                    })
            })
            .await
            .map_err(AttachmentRepositoryError::Upload)
    }

    /// The check of a task or comment attachment download, for a file Drive saves: the attachment of
    /// `attachment_id`, or `NotFound` when the caller may not read its task. The task and comment come from the
    /// attachment itself, as the download route's path names them.
    pub async fn authorize_download(
        &self,
        session: &AuthenticatedSession,
        workspace_id: Id,
        attachment_id: Id,
    ) -> Result<AuthorizedAttachment, AttachmentRepositoryError> {
        let row = sqlx::query(
            "SELECT task_id, comment_id FROM attachment_references WHERE id = $1 AND workspace_id = $2",
        )
        .bind(attachment_id.to_string())
        .bind(workspace_id.to_string())
        .fetch_optional(self.database.pool())
        .await?
        .ok_or(AttachmentRepositoryError::NotFound)?;
        let task_id = row
            .try_get::<String, _>("task_id")?
            .parse()
            .map_err(|_| AttachmentRepositoryError::InvalidRecord)?;
        let comment_id = row
            .try_get::<Option<String>, _>("comment_id")?
            .map(|value| value.parse())
            .transpose()
            .map_err(|_| AttachmentRepositoryError::InvalidRecord)?;
        self.authorized_attachment(
            AttachmentCaller::Session(session),
            workspace_id,
            task_id,
            comment_id,
            attachment_id,
        )
        .await
    }

    async fn authorized_attachment(
        &self,
        caller: AttachmentCaller<'_>,
        workspace_id: Id,
        task_id: Id,
        comment_id: Option<Id>,
        attachment_id: Id,
    ) -> Result<AuthorizedAttachment, AttachmentRepositoryError> {
        self.authorize_task(caller, workspace_id, task_id).await?;
        let row = sqlx::query(
            "SELECT attachment_blobs.storage_key, attachment_blobs.deleted_at, attachment_references.media_type, \
             attachment_references.display_name FROM attachment_references JOIN attachment_blobs \
             ON attachment_blobs.id = attachment_references.blob_id \
             AND attachment_blobs.workspace_id = attachment_references.workspace_id \
             WHERE attachment_references.id = $1 AND attachment_references.workspace_id = $2 \
             AND attachment_references.task_id = $3 AND attachment_references.comment_id IS NOT DISTINCT FROM $4",
        )
        .bind(attachment_id.to_string())
        .bind(workspace_id.to_string())
        .bind(task_id.to_string())
        .bind(comment_id.map(|id| id.to_string()))
        .fetch_optional(self.database.pool())
        .await?
        .ok_or(AttachmentRepositoryError::NotFound)?;
        Ok(AuthorizedAttachment {
            storage_key: row.try_get("storage_key")?,
            media_type: row.try_get("media_type")?,
            display_name: row.try_get("display_name")?,
            deleted: row.try_get::<Option<i64>, _>("deleted_at")?.is_some(),
        })
    }

    /// Finalizes an upload as an attachment of the task or comment; `inline` files belong to
    /// the text (description or comment) and are left out of the attachment lists.
    pub async fn finalize(
        &self,
        caller: impl Into<AttachmentCaller<'_>>,
        workspace_id: Id,
        task_id: Id,
        comment_id: Option<Id>,
        inline: bool,
        upload: &StagedUpload,
    ) -> Result<CreatedAttachment, AttachmentRepositoryError> {
        let (attachment, _) = self
            .finalize_inner(
                caller.into(),
                workspace_id,
                task_id,
                comment_id,
                false,
                inline,
                "",
                upload,
            )
            .await?;
        Ok(attachment)
    }

    pub async fn finalize_attachment_comment(
        &self,
        caller: impl Into<AttachmentCaller<'_>>,
        workspace_id: Id,
        task_id: Id,
        request_id: &str,
        upload: &StagedUpload,
    ) -> Result<(CreatedAttachment, CommentRecord), AttachmentRepositoryError> {
        let (attachment, comment) = self
            .finalize_inner(
                caller.into(),
                workspace_id,
                task_id,
                None,
                true,
                false,
                request_id,
                upload,
            )
            .await?;
        Ok((attachment, comment.expect("comment creation requested")))
    }

    /// Attaches bytes the server already holds (a file an importer downloaded) to a task as
    /// `actor_id`. Goes through the same staging as an HTTP upload (size limit, file-name
    /// validation, content sniffing, blob dedup); the actor must be an active non-guest member and the
    /// task and its project live.
    pub async fn create_from_bytes(
        &self,
        workspace_id: Id,
        task_id: Id,
        actor_id: Id,
        file_name: &str,
        bytes: &[u8],
    ) -> Result<CreatedAttachment, AttachmentRepositoryError> {
        let upload = self
            .uploads
            .stage(workspace_id, actor_id, file_name, bytes)
            .await?;
        let result = self
            .finalize_for_member(workspace_id, task_id, actor_id, &upload)
            .await;
        if result.is_err() {
            let _ = self.uploads.discard(&upload).await;
        }
        result
    }

    async fn finalize_for_member(
        &self,
        workspace_id: Id,
        task_id: Id,
        actor_id: Id,
        upload: &StagedUpload,
    ) -> Result<CreatedAttachment, AttachmentRepositoryError> {
        let finalization = self.uploads.begin_finalization().await;
        // Checked again in the transaction; here it keeps a refused request from storing its bytes.
        if !member_may_attach(self.database.pool(), workspace_id, task_id, actor_id).await? {
            return Err(AttachmentRepositoryError::NotFound);
        }
        let prepared = finalization.prepare(upload).await?;
        let now = self.database.database_now().await?;
        let mut transaction = self.database.immediate_transaction().await?;
        if !member_may_attach(&mut *transaction, workspace_id, task_id, actor_id).await? {
            return Err(AttachmentRepositoryError::NotFound);
        }
        let finalized = finalization
            .finalize_in_transaction(
                &mut transaction,
                &prepared,
                NewAttachmentReference::new(task_id, None),
                now,
            )
            .await?;
        transaction.commit().await?;
        Ok(CreatedAttachment {
            id: finalized.reference_id,
            workspace_id,
            task_id,
            comment_id: None,
            owner_id: actor_id,
            display_name: upload.display_name.clone(),
            media_type: upload.detected_media_type.clone(),
            byte_size: upload.size_bytes,
            created_at: finalized.created_at,
            deleted: false,
        })
    }

    /// The task's own attachments (not comment or inline files) with their content hash, so an
    /// importer that retries a task can find the files it already attached.
    pub async fn task_files(
        &self,
        workspace_id: Id,
        task_id: Id,
    ) -> Result<Vec<TaskFile>, AttachmentRepositoryError> {
        let rows: Vec<(String, String, i64)> = sqlx::query_as(
            "SELECT attachment_references.id, attachment_blobs.sha256, attachment_blobs.byte_size \
             FROM attachment_references \
             JOIN attachment_blobs ON attachment_blobs.id = attachment_references.blob_id \
             WHERE attachment_references.workspace_id = $1 AND attachment_references.task_id = $2 \
             AND attachment_references.comment_id IS NULL AND attachment_references.inline = 0",
        )
        .bind(workspace_id.to_string())
        .bind(task_id.to_string())
        .fetch_all(self.database.pool())
        .await?;
        Ok(rows
            .into_iter()
            .filter_map(|(id, sha256, byte_size)| {
                Some(TaskFile {
                    id: id.parse().ok()?,
                    sha256,
                    byte_size,
                })
            })
            .collect())
    }

    #[allow(clippy::too_many_arguments)]
    async fn finalize_inner(
        &self,
        caller: AttachmentCaller<'_>,
        workspace_id: Id,
        task_id: Id,
        comment_id: Option<Id>,
        create_comment: bool,
        inline: bool,
        request_id: &str,
        upload: &StagedUpload,
    ) -> Result<(CreatedAttachment, Option<CommentRecord>), AttachmentRepositoryError> {
        if upload.workspace_id != workspace_id || upload.owner_id != caller.user_id() {
            return Err(AttachmentRepositoryError::NotFound);
        }
        let finalization = self.uploads.begin_finalization().await;
        // Checked again in the transaction; here it keeps a refused request from storing its bytes.
        let checked_at = self.database.database_now().await?.as_millis();
        let access = task_access(
            self.database.pool(),
            caller,
            workspace_id,
            task_id,
            checked_at,
        )
        .await?;
        if !access {
            return Err(AttachmentRepositoryError::NotFound);
        }
        let prepared = finalization.prepare(upload).await?;
        let mut transaction = self.database.immediate_transaction().await?;
        let now_query = match self.database.backend() {
            Backend::Sqlite => {
                "SELECT CAST(strftime('%s', 'now') AS INTEGER) * 1000 \
                 + CAST(substr(strftime('%f', 'now'), 4, 3) AS INTEGER)"
            }
            Backend::Postgres => "SELECT (EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT",
        };
        let now_millis: i64 = sqlx::query_scalar(now_query)
            .fetch_one(&mut *transaction)
            .await?;
        let now = TimestampMillis::from_millis(now_millis);
        let access =
            task_access(&mut *transaction, caller, workspace_id, task_id, now_millis).await?;
        if !access {
            return Err(AttachmentRepositoryError::NotFound);
        }
        if let Some(comment_id) = comment_id {
            require_comment_editor(&mut transaction, caller, workspace_id, task_id, comment_id)
                .await?;
        }

        let comment = if create_comment {
            let id = Id::new_v7();
            sqlx::query(
                "INSERT INTO task_comments (id, workspace_id, task_id, author_id, parent_id, body, \
                 version, created_at, updated_at) VALUES ($1, $2, $3, $4, NULL, '', 0, $5, $6)",
            )
            .bind(id.to_string())
            .bind(workspace_id.to_string())
            .bind(task_id.to_string())
            .bind(caller.user_id().to_string())
            .bind(now_millis)
            .bind(now_millis)
            .execute(&mut *transaction)
            .await?;
            audit::record(
                &mut transaction,
                workspace_id,
                Some(caller.user_id()),
                "comment.created",
                AuditOutcome::Success,
                "comment",
                Some(id),
                request_id,
                serde_json::json!({}),
                now,
            )
            .await?;
            Some(CommentRecord {
                id,
                workspace_id,
                task_id,
                author_id: caller.user_id(),
                author_service_account_id: None,
                author_service_account_name: None,
                parent_id: None,
                external_id: None,
                body: String::new(),
                body_json: None,
                can_edit: true,
                can_delete: true,
                version: 0,
                created_at: now,
                updated_at: now,
            })
        } else {
            None
        };
        let target_comment_id = comment.as_ref().map(|comment| comment.id).or(comment_id);
        let reference = NewAttachmentReference {
            inline,
            ..NewAttachmentReference::new(task_id, target_comment_id)
        };
        let finalized = finalization
            .finalize_in_transaction(&mut transaction, &prepared, reference, now)
            .await?;
        transaction.commit().await?;

        Ok((
            CreatedAttachment {
                id: finalized.reference_id,
                workspace_id,
                task_id,
                comment_id: target_comment_id,
                owner_id: caller.user_id(),
                display_name: upload.display_name.clone(),
                media_type: upload.detected_media_type.clone(),
                byte_size: upload.size_bytes,
                created_at: finalized.created_at,
                deleted: false,
            },
            comment,
        ))
    }
}

/// `actor_id` is an active non-guest member who sees the task's live project.
async fn member_may_attach<'e, E>(
    executor: E,
    workspace_id: Id,
    task_id: Id,
    actor_id: Id,
) -> Result<bool, sqlx::Error>
where
    E: sqlx::Executor<'e, Database = sqlx::Any>,
{
    let Flag(allowed) = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "SELECT EXISTS (SELECT 1 FROM memberships JOIN users ON users.id = memberships.user_id \
         JOIN tasks ON tasks.workspace_id = memberships.workspace_id AND tasks.id = $1 \
         JOIN projects ON projects.id = tasks.project_id \
         JOIN workspaces ON workspaces.id = tasks.workspace_id \
         WHERE memberships.workspace_id = $2 AND memberships.user_id = $3 \
         AND memberships.role <> 'guest' \
         AND users.suspended_at IS NULL AND tasks.deleted_at IS NULL \
         AND projects.deleted_at IS NULL AND workspaces.deleted_at IS NULL AND {})",
        user_sees_project_sql("tasks.project_id", "users.id")
    )))
    .bind(task_id.to_string())
    .bind(workspace_id.to_string())
    .bind(actor_id.to_string())
    .fetch_one(executor)
    .await?;
    Ok(allowed)
}

async fn task_access<'e, E>(
    executor: E,
    caller: AttachmentCaller<'_>,
    workspace_id: Id,
    task_id: Id,
    now_millis: i64,
) -> Result<bool, sqlx::Error>
where
    E: sqlx::Executor<'e, Database = sqlx::Any>,
{
    let session = match caller {
        AttachmentCaller::Session(session) => session,
        AttachmentCaller::Member(actor_id) => {
            return member_may_attach(executor, workspace_id, task_id, actor_id).await;
        }
    };
    let count: i64 = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "SELECT COUNT(*) FROM sessions JOIN users ON users.id = sessions.user_id \
         JOIN memberships ON memberships.user_id = users.id AND memberships.workspace_id = $1 \
         AND memberships.role <> 'guest' \
         JOIN tasks ON tasks.workspace_id = memberships.workspace_id AND tasks.id = $2 \
         JOIN projects ON projects.id = tasks.project_id \
         JOIN workspaces ON workspaces.id = tasks.workspace_id \
         WHERE sessions.id = $3 AND sessions.user_id = $4 AND sessions.revoked_at IS NULL \
         AND sessions.idle_expires_at > $5 AND sessions.absolute_expires_at > $6 \
         AND users.suspended_at IS NULL AND tasks.deleted_at IS NULL \
         AND projects.deleted_at IS NULL AND workspaces.deleted_at IS NULL AND {}",
        user_sees_project_sql("tasks.project_id", "users.id")
    )))
    .bind(workspace_id.to_string())
    .bind(task_id.to_string())
    .bind(session.id.to_string())
    .bind(session.user.id.to_string())
    .bind(now_millis)
    .bind(now_millis)
    .fetch_one(executor)
    .await?;
    Ok(count == 1)
}

/// A comment's attachments are part of the comment, so adding or removing one follows the
/// comment's edit rule. Reading them stays open to every member.
async fn require_comment_editor(
    connection: &mut sqlx::AnyConnection,
    caller: AttachmentCaller<'_>,
    workspace_id: Id,
    task_id: Id,
    comment_id: Id,
) -> Result<(), AttachmentRepositoryError> {
    let actor: Actor = membership::actor(&mut *connection, workspace_id, caller.user_id())
        .await?
        .ok_or(AttachmentRepositoryError::NotFound)?;
    let (author_id, service_account) = sqlx::query_as::<_, (String, Option<String>)>(
        "SELECT author_id, author_service_account_id FROM task_comments WHERE id = $1 AND workspace_id = $2 AND task_id = $3",
    )
    .bind(comment_id.to_string())
    .bind(workspace_id.to_string())
    .bind(task_id.to_string())
    .fetch_optional(&mut *connection)
    .await?
    .ok_or(AttachmentRepositoryError::NotFound)?;
    let author_id: Id = author_id
        .parse()
        .map_err(|_| AttachmentRepositoryError::InvalidRecord)?;
    if actor.can_edit_comment(service_account.is_none().then_some(author_id)) {
        Ok(())
    } else {
        Err(AttachmentRepositoryError::Forbidden)
    }
}

fn attachment_scope(workspace_id: Id, task_id: Id, comment_id: Option<Id>) -> String {
    format!(
        "{workspace_id}:{task_id}:{}",
        comment_id.map_or_else(|| "task".to_owned(), |id| id.to_string())
    )
}

fn decode_cursor(
    encoded: &str,
    expected_scope: &str,
) -> Result<(i64, String), AttachmentRepositoryError> {
    if !encoded.len().is_multiple_of(2) || encoded.len() > 8_192 {
        return Err(AttachmentRepositoryError::InvalidCursor);
    }
    let bytes = (0..encoded.len())
        .step_by(2)
        .map(|index| u8::from_str_radix(&encoded[index..index + 2], 16).ok())
        .collect::<Option<Vec<_>>>()
        .ok_or(AttachmentRepositoryError::InvalidCursor)?;
    let cursor: AttachmentCursor =
        serde_json::from_slice(&bytes).map_err(|_| AttachmentRepositoryError::InvalidCursor)?;
    if cursor.version != 1 || cursor.scope != expected_scope || cursor.id.parse::<Id>().is_err() {
        return Err(AttachmentRepositoryError::InvalidCursor);
    }
    Ok((cursor.created_at, cursor.id))
}

fn encode_cursor(cursor: &AttachmentCursor) -> Result<String, AttachmentRepositoryError> {
    let bytes = serde_json::to_vec(cursor).map_err(|_| AttachmentRepositoryError::InvalidRecord)?;
    Ok(bytes
        .into_iter()
        .map(|byte| format!("{byte:02x}"))
        .collect())
}

fn attachment_from_row(
    row: sqlx::any::AnyRow,
) -> Result<CreatedAttachment, AttachmentRepositoryError> {
    Ok(CreatedAttachment {
        id: parse_db_id(row.try_get("id")?)?,
        workspace_id: parse_db_id(row.try_get("workspace_id")?)?,
        task_id: parse_db_id(row.try_get("task_id")?)?,
        comment_id: row
            .try_get::<Option<String>, _>("comment_id")?
            .map(parse_db_id)
            .transpose()?,
        owner_id: parse_db_id(row.try_get("owner_id")?)?,
        display_name: row.try_get("display_name")?,
        media_type: row.try_get("media_type")?,
        byte_size: u64::try_from(row.try_get::<i64, _>("byte_size")?)
            .map_err(|_| AttachmentRepositoryError::InvalidRecord)?,
        created_at: TimestampMillis::from_millis(row.try_get("created_at")?),
        deleted: row.try_get::<Flag, _>("deleted")?.0,
    })
}

fn parse_db_id(value: String) -> Result<Id, AttachmentRepositoryError> {
    value
        .parse()
        .map_err(|_| AttachmentRepositoryError::InvalidRecord)
}
