//! `POST /drive/save`: puts a file Orbit already holds (a task or comment attachment, a page file, a chat file, a
//! file sent as a mail link, or one part of a mail message) into a drive.
//!
//! The source is authorized by the check its own download route uses, never by a rule of Drive: a caller who may
//! not open the source gets 404. The target follows item create: the editor role on the drive or folder, a live
//! folder, `MAX_DEPTH`, and a name that is made unique among the siblings.
//!
//! A file that is a blob already (everything but a mail part) becomes a drive item that shares the blob: no bytes
//! move and the storage quota does not change. A mail part is cut out of the decrypted raw message before the
//! write transaction, stored as a new blob (the quota applies) and referenced by the item in one transaction.

use std::sync::Arc;

use orbit_domain::Actor;
use orbit_platform::{
    AuthorizedAttachment, Database, Id, Row, TimestampMillis, UploadError, UploadService,
};
use serde::Deserialize;
use serde_json::json;
use sqlx::{Any, Transaction};
use utoipa::ToSchema;

use super::access::{self, DriveRole};
use super::download::normalize_media_type;
use super::drives::DriveError;
use super::items::{
    MAX_DEPTH, chain_stats, item_name, item_row, name_key, publish_changed, record, target_role,
    unique_name,
};
use super::model::DriveItemRecord;
use super::uploads::DriveUploads;
use crate::repositories::attachments::{AttachmentRepository, AttachmentRepositoryError};
use crate::repositories::chat::{ChatError, ChatRepository};
use crate::repositories::identity::AuthenticatedSession;
use crate::repositories::instance_settings::InstanceSettingsRepository;
use crate::repositories::mail::{MailError, MailRepository};
use crate::repositories::page_files::{PageFileError, PageFileRepository};

const NAME_LIMIT: usize = 255;

/// Where the file comes from.
#[derive(Clone, Copy, Debug, Deserialize, ToSchema)]
#[serde(rename_all = "snake_case")]
#[schema(as = DriveSourceKind)]
pub(crate) enum SourceKind {
    /// An attachment of a task or a task comment; `id` is the attachment id.
    TaskAttachment,
    /// A file of a page; `id` is the file id.
    PageFile,
    /// A file of a chat message (or one the caller uploaded and has not sent); `id` is the file id.
    ChatFile,
    /// A file the caller sent as a link in a mail message; `id` is the file link id.
    MailFile,
    /// A part of a mail message the caller reads; `id` is the message id and `part_id` the attachment id.
    MailPart,
}

impl SourceKind {
    /// The name the API uses.
    const fn as_str(self) -> &'static str {
        match self {
            Self::TaskAttachment => "task_attachment",
            Self::PageFile => "page_file",
            Self::ChatFile => "chat_file",
            Self::MailFile => "mail_file",
            Self::MailPart => "mail_part",
        }
    }
}

#[derive(Clone, Debug, Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
#[schema(as = DriveSaveSource)]
pub(crate) struct SaveSource {
    pub(crate) kind: SourceKind,
    #[schema(value_type = String)]
    pub(crate) id: Id,
    /// For `mail_part` only: the id of the attachment inside the message `id`.
    #[schema(value_type = Option<String>)]
    pub(crate) part_id: Option<Id>,
}

/// The repositories whose download checks Drive reuses.
#[derive(Clone)]
pub(crate) struct SaveSources {
    database: Database,
    uploads: DriveUploads,
    attachments: AttachmentRepository,
    pages: PageFileRepository,
    chat: ChatRepository,
    mail: Option<Arc<MailRepository>>,
}

impl SaveSources {
    pub(crate) fn new(database: Database, service: UploadService, uploads: DriveUploads) -> Self {
        Self {
            attachments: AttachmentRepository::new(database.clone(), service.clone()),
            pages: PageFileRepository::new(database.clone(), service.clone()),
            chat: ChatRepository::new(database.clone(), service),
            database,
            uploads,
            mail: None,
        }
    }

    pub(crate) fn with_mail(mut self, mail: Arc<MailRepository>) -> Self {
        self.mail = Some(mail);
        self
    }
}

/// What the source gives: a blob to share, or bytes to store.
enum Content {
    Blob { blob_id: Id, byte_size: i64 },
    Bytes(Vec<u8>),
}

struct Resolved {
    name: String,
    media_type: String,
    content: Content,
}

/// What the item is made of, once its bytes are in the blob store.
struct NewFile<'a> {
    drive_id: Id,
    parent_id: Option<Id>,
    name: &'a str,
    blob_id: Id,
    media_type: &'a str,
    byte_size: i64,
    source: SourceKind,
}

impl SaveSources {
    #[allow(clippy::too_many_arguments)]
    pub(crate) async fn save(
        &self,
        workspace_id: Id,
        session: &AuthenticatedSession,
        actor: &Actor,
        source: &SaveSource,
        drive_id: Id,
        parent_id: Option<Id>,
        request_id: &str,
    ) -> Result<DriveItemRecord, DriveError> {
        // The target first: a viewer, or a drive the caller cannot see, learns nothing about the source and costs
        // no work on it.
        {
            let mut conn = self.database.pool().acquire().await?;
            target_role(&mut conn, workspace_id, actor, drive_id, parent_id).await?;
        }
        let resolved = self.resolve(workspace_id, session, source).await?;
        let name = file_name(&resolved.name)?;
        let media_type = normalize_media_type(&resolved.media_type);
        match resolved.content {
            Content::Blob { blob_id, byte_size } => {
                let mut tx = self.database.workspace_transaction(workspace_id).await?;
                // The blob can be gone since the source was read.
                let alive: Option<String> = sqlx::query_scalar(
                    "SELECT id FROM attachment_blobs WHERE id = $1 AND workspace_id = $2 AND deleted_at IS NULL",
                )
                .bind(blob_id.to_string())
                .bind(workspace_id.to_string())
                .fetch_optional(&mut *tx)
                .await?;
                if alive.is_none() {
                    return Err(DriveError::NotFound);
                }
                let file = NewFile {
                    drive_id,
                    parent_id,
                    name: &name,
                    blob_id,
                    media_type: &media_type,
                    byte_size,
                    source: source.kind,
                };
                let (item, recipients, role) =
                    insert_file(&mut tx, workspace_id, actor, &file, request_id).await?;
                tx.commit().await?;
                publish_changed(&self.database, workspace_id, recipients, drive_id, item.id).await;
                Ok(with_role(item, role))
            }
            Content::Bytes(bytes) => {
                self.save_bytes(
                    workspace_id,
                    actor,
                    source.kind,
                    drive_id,
                    parent_id,
                    &name,
                    &media_type,
                    &bytes,
                    request_id,
                )
                .await
            }
        }
    }

    /// Stores `bytes` as a new blob (within the storage quota, outside the write transaction) and references it
    /// from a new item. A blob that no item took is given up again.
    #[allow(clippy::too_many_arguments)]
    async fn save_bytes(
        &self,
        workspace_id: Id,
        actor: &Actor,
        kind: SourceKind,
        drive_id: Id,
        parent_id: Option<Id>,
        name: &str,
        media_type: &str,
        bytes: &[u8],
        request_id: &str,
    ) -> Result<DriveItemRecord, DriveError> {
        let byte_size = i64::try_from(bytes.len()).map_err(|_| DriveError::TooLarge)?;
        if u64::try_from(bytes.len()).map_err(|_| DriveError::TooLarge)?
            > self.uploads.max_file_bytes().await?
        {
            return Err(DriveError::TooLarge);
        }
        let service = &self.uploads.uploads;
        let finalization = service.begin_finalization().await;
        let prepared = match finalization.prepare_bytes(workspace_id, bytes).await {
            Ok(prepared) => prepared,
            Err(UploadError::StorageQuotaExceeded { .. }) => return Err(DriveError::QuotaExceeded),
            Err(error) => return Err(storage_error(&error)),
        };
        let saved = async {
            let mut tx = self.database.immediate_transaction().await?;
            let blob = finalization
                .finalize_bytes_in_transaction(&mut tx, &prepared)
                .await
                .map_err(|error| storage_error(&error))?;
            let file = NewFile {
                drive_id,
                parent_id,
                name,
                blob_id: blob.id,
                media_type,
                byte_size,
                source: kind,
            };
            let (item, recipients, role) =
                insert_file(&mut tx, workspace_id, actor, &file, request_id).await?;
            tx.commit().await?;
            Ok::<_, DriveError>((item, recipients, role))
        }
        .await;
        match saved {
            Ok((item, recipients, role)) => {
                publish_changed(&self.database, workspace_id, recipients, drive_id, item.id).await;
                Ok(with_role(item, role))
            }
            Err(error) => {
                // Nothing references the blob this run added: it stops counting toward the quota now.
                finalization.abandon(&prepared).await;
                Err(error)
            }
        }
    }

    /// Authorizes the source with the check of its download, then reads what Drive needs from it.
    async fn resolve(
        &self,
        workspace_id: Id,
        session: &AuthenticatedSession,
        source: &SaveSource,
    ) -> Result<Resolved, DriveError> {
        let user_id = session.user.id;
        let authorized = match source.kind {
            SourceKind::TaskAttachment => self
                .attachments
                .authorize_download(session, workspace_id, source.id)
                .await
                .map_err(attachment_error)?,
            SourceKind::PageFile => self
                .pages
                .authorize_download(workspace_id, source.id, user_id)
                .await
                .map_err(page_error)?,
            SourceKind::ChatFile => self
                .chat
                .authorize_file(workspace_id, user_id, source.id)
                .await
                .map_err(chat_error)?,
            SourceKind::MailFile => {
                let mail = self.mail()?;
                self.mail_enabled().await?;
                let authorized = mail
                    .authorize_link_file(workspace_id, user_id, source.id)
                    .await
                    .map_err(mail_error)?;
                // A link has no stored type: it comes from the bytes, else from the name.
                let media_type = self.sniff(&authorized).await;
                return self
                    .blob_of(
                        workspace_id,
                        AuthorizedAttachment {
                            media_type,
                            ..authorized
                        },
                    )
                    .await;
            }
            SourceKind::MailPart => return self.mail_part(workspace_id, user_id, source).await,
        };
        self.blob_of(workspace_id, authorized).await
    }

    /// The type of a file whose source keeps none: sniffed from its first bytes, else guessed from the extension.
    /// A blob that cannot be read gives `application/octet-stream`; the save then fails or not as the blob does.
    async fn sniff(&self, authorized: &AuthorizedAttachment) -> String {
        use tokio::io::AsyncReadExt;
        let head = async {
            let reader = self
                .uploads
                .uploads
                .open_blob_range(&authorized.storage_key, 0, 511)
                .await
                .ok()?;
            let mut head = Vec::with_capacity(512);
            reader.take(512).read_to_end(&mut head).await.ok()?;
            Some(head)
        }
        .await;
        let sniffed = head.map_or("application/octet-stream", |head| {
            orbit_platform::detect_media_type(&head)
        });
        if sniffed != "application/octet-stream" {
            return sniffed.to_owned();
        }
        let extension = authorized
            .display_name
            .rsplit_once('.')
            .map(|(_, extension)| extension.to_ascii_lowercase());
        match extension.as_deref() {
            Some("txt" | "log") => "text/plain",
            Some("csv") => "text/csv",
            Some("json") => "application/json",
            Some("md") => "text/markdown",
            Some("zip") => "application/zip",
            _ => "application/octet-stream",
        }
        .to_owned()
    }

    /// The blob that holds the bytes an authorized download would serve.
    async fn blob_of(
        &self,
        workspace_id: Id,
        authorized: AuthorizedAttachment,
    ) -> Result<Resolved, DriveError> {
        if authorized.deleted {
            return Err(DriveError::NotFound);
        }
        let row = sqlx::query(
            "SELECT id, byte_size FROM attachment_blobs WHERE storage_key = $1 AND workspace_id = $2 \
             AND deleted_at IS NULL",
        )
        .bind(&authorized.storage_key)
        .bind(workspace_id.to_string())
        .fetch_optional(self.database.pool())
        .await?
        .ok_or(DriveError::NotFound)?;
        let blob_id: String = row.try_get("id")?;
        Ok(Resolved {
            name: authorized.display_name,
            media_type: authorized.media_type,
            content: Content::Blob {
                blob_id: blob_id
                    .parse()
                    .map_err(|error| sqlx::Error::Decode(Box::new(error)))?,
                byte_size: row.try_get("byte_size")?,
            },
        })
    }

    /// A part of a message: the decrypted raw message is read and cut here, before any write transaction.
    async fn mail_part(
        &self,
        workspace_id: Id,
        user_id: Id,
        source: &SaveSource,
    ) -> Result<Resolved, DriveError> {
        let mail = self.mail()?;
        self.mail_enabled().await?;
        let attachment_id = source.part_id.ok_or(DriveError::Validation("part_id"))?;
        let content = mail
            .attachment_content(workspace_id, user_id, attachment_id, Some(source.id))
            .await
            .map_err(mail_error)?;
        Ok(Resolved {
            name: content
                .part
                .filename
                .clone()
                .unwrap_or_else(|| "attachment".to_owned()),
            media_type: content.part.sniffed_type.clone(),
            content: Content::Bytes(content.bytes),
        })
    }

    fn mail(&self) -> Result<&Arc<MailRepository>, DriveError> {
        self.mail.as_ref().ok_or(DriveError::NotFound)
    }

    /// Mail answers nothing while the instance has it turned off, as its routes do.
    async fn mail_enabled(&self) -> Result<(), DriveError> {
        let enabled = InstanceSettingsRepository::new(self.database.clone())
            .mail_enabled()
            .await?;
        if enabled {
            Ok(())
        } else {
            Err(DriveError::NotFound)
        }
    }
}

/// Inserts the `ready` file item in `tx`: the target check again, the depth, a free name, the row, its audit
/// record and the people who see it.
async fn insert_file(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    actor: &Actor,
    file: &NewFile<'_>,
    request_id: &str,
) -> Result<(DriveItemRecord, Vec<Id>, DriveRole), DriveError> {
    let role = target_role(tx, workspace_id, actor, file.drive_id, file.parent_id).await?;
    if let Some(parent) = file.parent_id
        && chain_stats(tx, parent, parent).await?.1 + 1 > MAX_DEPTH
    {
        return Err(DriveError::Unprocessable("too_deep"));
    }
    let name = unique_name(tx, file.drive_id, file.parent_id, file.name).await?;
    let id = Id::new_v7();
    let now = TimestampMillis::now();
    sqlx::query(
        "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, blob_id, \
         media_type, byte_size, status, created_by, updated_by, created_at, updated_at, version) \
         VALUES ($1, $2, $3, $4, 'file', $5, $6, $7, $8, $9, 'ready', $10, $10, $11, $11, 0)",
    )
    .bind(id.to_string())
    .bind(workspace_id.to_string())
    .bind(file.drive_id.to_string())
    .bind(file.parent_id.map(|parent| parent.to_string()))
    .bind(&name)
    .bind(name_key(&name))
    .bind(file.blob_id.to_string())
    .bind(file.media_type)
    .bind(file.byte_size)
    .bind(actor.user_id.to_string())
    .bind(now.as_millis())
    .execute(&mut **tx)
    .await?;
    record(
        tx,
        workspace_id,
        actor,
        "drive.file_saved",
        id,
        request_id,
        json!({
            "drive_id": file.drive_id,
            "parent_id": file.parent_id,
            "byte_size": file.byte_size,
            "source": file.source.as_str(),
        }),
        now,
    )
    .await?;
    let recipients = access::audience(tx, workspace_id, id).await?;
    let item = item_row(tx, workspace_id, id)
        .await?
        .ok_or(DriveError::NotFound)?;
    Ok((item, recipients, role))
}

fn with_role(mut item: DriveItemRecord, role: DriveRole) -> DriveItemRecord {
    item.role = Some(role);
    item
}

/// The name of the new item: the source's file name, trimmed, without `/` or control characters.
fn file_name(name: &str) -> Result<String, DriveError> {
    let cleaned: String = name
        .chars()
        .map(|c| if c == '/' || c.is_control() { '_' } else { c })
        .take(NAME_LIMIT)
        .collect();
    // A name that is nothing (empty, blank, `.` or `..`) is "attachment", as a mail part without one.
    item_name(&cleaned).or_else(|_| item_name("attachment"))
}

fn storage_error(error: &UploadError) -> DriveError {
    DriveError::Unavailable(sqlx::Error::Protocol(error.to_string()))
}

fn unavailable(error: impl std::fmt::Display) -> DriveError {
    DriveError::Unavailable(sqlx::Error::Protocol(error.to_string()))
}

fn attachment_error(error: AttachmentRepositoryError) -> DriveError {
    match error {
        AttachmentRepositoryError::Database(error) => DriveError::Unavailable(error),
        AttachmentRepositoryError::Upload(error) => storage_error(&error),
        _ => DriveError::NotFound,
    }
}

fn page_error(error: PageFileError) -> DriveError {
    match error {
        PageFileError::Database(error) => DriveError::Unavailable(error),
        PageFileError::Upload(error) => storage_error(&error),
        // `Locked` refuses an upload to a page, never a read.
        PageFileError::NotFound | PageFileError::Locked => DriveError::NotFound,
    }
}

fn chat_error(error: ChatError) -> DriveError {
    match error {
        ChatError::Unavailable(error) => DriveError::Unavailable(error),
        ChatError::NotFound => DriveError::NotFound,
        other => unavailable(other),
    }
}

fn mail_error(error: MailError) -> DriveError {
    match error {
        MailError::NotFound => DriveError::NotFound,
        MailError::Unavailable(error) => DriveError::Unavailable(error),
        other => unavailable(other),
    }
}
