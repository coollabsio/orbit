use std::error::Error as StdError;
use std::io;
use std::sync::Arc;
use std::time::Duration;

use axum::body::Body;
use axum::extract::{
    DefaultBodyLimit, Extension, FromRequest, FromRequestParts, Multipart, Path, Query, Request,
    State,
};
use axum::http::header::{CONTENT_DISPOSITION, CONTENT_TYPE};
use axum::http::request::Parts;
use axum::http::{HeaderMap, HeaderValue, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post};
use axum::{Json, Router};
use futures_util::TryStreamExt;
use orbit_platform::{BlobStoreError, Id, RequestId, TimestampMillis, UploadError, UploadService};
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use tokio_util::io::{ReaderStream, StreamReader};
use tokio_util::sync::CancellationToken;
use utoipa::{IntoParams, ToSchema};

use crate::auth_routes::{CookieMode, request_session};
use crate::repositories::attachments::{
    AttachmentList, AttachmentRepository, AttachmentRepositoryError, CreatedAttachment,
};
use crate::repositories::identity::AuthenticatedSession;
use crate::repositories::identity::IdentityRepository;
use crate::repositories::tasks::CommentRecord;
use crate::task_routes::ApiError;

const RECONCILE_INTERVAL: Duration = Duration::from_secs(60 * 60);

#[derive(Clone)]
pub struct AttachmentState {
    identity: Arc<IdentityRepository>,
    pub(crate) uploads: UploadService,
    attachments: Arc<AttachmentRepository>,
    cookie_mode: CookieMode,
}

impl AttachmentState {
    #[must_use]
    pub fn new(
        identity: Arc<IdentityRepository>,
        uploads: UploadService,
        cookie_mode: CookieMode,
    ) -> Self {
        let attachments = Arc::new(AttachmentRepository::new(
            identity.database().clone(),
            uploads.clone(),
        ));
        Self {
            identity,
            uploads,
            attachments,
            cookie_mode,
        }
    }

    /// Reconciles stale pending uploads and orphaned files once at startup and then hourly.
    pub async fn run_reconciliation_service(
        &self,
        shutdown: CancellationToken,
    ) -> Result<(), UploadError> {
        let mut interval = tokio::time::interval(RECONCILE_INTERVAL);
        loop {
            tokio::select! {
                () = shutdown.cancelled() => return Ok(()),
                _ = interval.tick() => {
                    match self.uploads.reconcile(TimestampMillis::now().as_millis()).await {
                        Ok(_) => {}
                        Err(UploadError::Database(error))
                            if orbit_platform::is_transient_lock_error(&error) =>
                        {
                            tracing::warn!(
                                %error,
                                "attachment reconciliation: the database is busy; retrying on the next round"
                            );
                        }
                        // Wrong or rotated S3 credentials, or an unreachable bucket, must not stop the
                        // server: the admin fixes them in Admin → Storage while Orbit keeps serving.
                        Err(UploadError::BlobStore(BlobStoreError::ObjectStorage(error))) => {
                            tracing::warn!(
                                %error,
                                "attachment reconciliation could not reach object storage; retrying on the next round"
                            );
                        }
                        Err(error) => return Err(error),
                    }
                }
            }
        }
    }

    pub async fn reconcile_at(&self, now_millis: i64) -> Result<(), UploadError> {
        self.uploads.reconcile(now_millis).await.map(|_| ())
    }
}

pub fn attachment_router(state: AttachmentState) -> Router {
    let request_limit =
        usize::try_from(state.uploads.limits().max_request_bytes()).unwrap_or(usize::MAX);
    Router::new()
        .route(
            "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/attachments",
            get(list_task_attachments).post(upload_task_attachments),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/attachments/{attachment_id}",
            axum::routing::delete(delete_task_attachment),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/attachments/{attachment_id}/download",
            get(download_task_attachment),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/comments/{comment_id}/attachments",
            get(list_comment_attachments).post(upload_comment_attachments),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/comments/{comment_id}/attachments/{attachment_id}",
            axum::routing::delete(delete_comment_attachment),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/comments/{comment_id}/attachments/{attachment_id}/download",
            get(download_comment_attachment),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/comments/attachments",
            post(create_attachment_comment),
        )
        // Multipart remains streaming; this bounds boundaries, headers, and ignored fields too.
        .layer(DefaultBodyLimit::max(request_limit))
        .with_state(state)
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct AttachmentRecord {
    #[schema(value_type = String)]
    pub id: Id,
    #[schema(value_type = String)]
    pub workspace_id: Id,
    #[schema(value_type = String)]
    pub task_id: Id,
    #[schema(value_type = Option<String>)]
    pub comment_id: Option<Id>,
    #[schema(value_type = String)]
    pub owner_id: Id,
    pub display_name: String,
    pub media_type: String,
    pub byte_size: u64,
    #[schema(value_type = String, format = DateTime)]
    pub created_at: TimestampMillis,
    /// An admin deleted the stored file: show "Deleted file"; its download is a "Deleted file" image (410).
    pub deleted: bool,
}

impl From<CreatedAttachment> for AttachmentRecord {
    fn from(value: CreatedAttachment) -> Self {
        Self {
            id: value.id,
            workspace_id: value.workspace_id,
            task_id: value.task_id,
            comment_id: value.comment_id,
            owner_id: value.owner_id,
            display_name: value.display_name,
            media_type: value.media_type,
            byte_size: value.byte_size,
            created_at: value.created_at,
            deleted: value.deleted,
        }
    }
}

#[derive(Serialize, ToSchema)]
struct AttachmentPage {
    items: Vec<AttachmentRecord>,
    next_cursor: Option<String>,
}

impl From<AttachmentList> for AttachmentPage {
    fn from(value: AttachmentList) -> Self {
        Self {
            items: value
                .items
                .into_iter()
                .map(AttachmentRecord::from)
                .collect(),
            next_cursor: value.next_cursor,
        }
    }
}

#[derive(Default, Deserialize, IntoParams)]
#[into_params(parameter_in = Query)]
struct PageQuery {
    cursor: Option<String>,
    limit: Option<usize>,
}

struct AttachmentQuery<T>(T);

impl<S, T> FromRequestParts<S> for AttachmentQuery<T>
where
    S: Send + Sync,
    T: DeserializeOwned,
{
    type Rejection = AttachmentApiError;

    async fn from_request_parts(parts: &mut Parts, state: &S) -> Result<Self, Self::Rejection> {
        let instance = parts.uri.path().to_owned();
        let request_id = parts.extensions.get::<RequestId>().cloned().map(Extension);
        Query::<T>::from_request_parts(parts, state)
            .await
            .map(|Query(value)| Self(value))
            .map_err(|_| AttachmentApiError::invalid_request(&instance, request_id.as_ref()))
    }
}

#[derive(Serialize, ToSchema)]
struct AttachmentComment {
    comment: CommentRecord,
    attachments: Vec<AttachmentRecord>,
}

#[derive(ToSchema)]
#[allow(dead_code)]
struct AttachmentUploadBody {
    #[schema(value_type = String, format = Binary)]
    file: Vec<u8>,
}

#[derive(ToSchema)]
#[schema(value_type = String, format = Binary)]
#[allow(dead_code)]
struct AttachmentDownload(Vec<u8>);

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/attachments", params(PageQuery, ("workspace_id" = String, Path), ("task_id" = String, Path)), responses((status = 200, body = AttachmentPage)))]
async fn list_task_attachments(
    State(state): State<AttachmentState>,
    Path((workspace, task)): Path<(String, String)>,
    AttachmentQuery(page): AttachmentQuery<PageQuery>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<AttachmentPage>, AttachmentApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/tasks/{task}/attachments");
    let (workspace_id, task_id, session) = authorize_task(
        &state,
        &headers,
        &workspace,
        &task,
        &instance,
        request_id.as_ref(),
    )
    .await?;
    Ok(Json(
        state
            .attachments
            .list(
                &session,
                workspace_id,
                task_id,
                None,
                page.cursor.as_deref(),
                page.limit.unwrap_or(50),
            )
            .await
            .map_err(|error| AttachmentApiError::repository(error, &instance, request_id.as_ref()))?
            .into(),
    ))
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/comments/{comment_id}/attachments", params(PageQuery, ("workspace_id" = String, Path), ("task_id" = String, Path), ("comment_id" = String, Path)), responses((status = 200, body = AttachmentPage)))]
async fn list_comment_attachments(
    State(state): State<AttachmentState>,
    Path((workspace, task, comment)): Path<(String, String, String)>,
    AttachmentQuery(page): AttachmentQuery<PageQuery>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<AttachmentPage>, AttachmentApiError> {
    let instance =
        format!("/api/v1/workspaces/{workspace}/tasks/{task}/comments/{comment}/attachments");
    let (workspace_id, task_id, session) = authorize_task(
        &state,
        &headers,
        &workspace,
        &task,
        &instance,
        request_id.as_ref(),
    )
    .await?;
    let comment_id = parse_id(&comment, &instance, request_id.as_ref())?;
    require_comment(
        &state,
        &session,
        workspace_id,
        task_id,
        comment_id,
        &instance,
        request_id.as_ref(),
    )
    .await?;
    Ok(Json(
        state
            .attachments
            .list(
                &session,
                workspace_id,
                task_id,
                Some(comment_id),
                page.cursor.as_deref(),
                page.limit.unwrap_or(50),
            )
            .await
            .map_err(|error| AttachmentApiError::repository(error, &instance, request_id.as_ref()))?
            .into(),
    ))
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/attachments", params(("workspace_id" = String, Path), ("task_id" = String, Path), ("inline" = Option<String>, Query, description = "`1`: a file placed in the description or a comment's text; attachment lists leave it out")), request_body(content = AttachmentUploadBody, content_type = "multipart/form-data"), responses((status = 201, body = AttachmentRecord)))]
async fn upload_task_attachments(
    State(state): State<AttachmentState>,
    Path((workspace, task)): Path<(String, String)>,
    request: Request,
) -> Result<Response, AttachmentApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/tasks/{task}/attachments");
    let request_id = request
        .extensions()
        .get::<RequestId>()
        .cloned()
        .map(Extension);
    let (workspace_id, task_id, session) = authorize_task(
        &state,
        request.headers(),
        &workspace,
        &task,
        &instance,
        request_id.as_ref(),
    )
    .await?;
    // `?inline=1`: a file pasted into the description or a comment's text (not listed).
    let inline = request
        .uri()
        .query()
        .is_some_and(|query| query.split('&').any(|pair| pair == "inline=1"));
    let records = upload_fields(
        &state,
        request,
        workspace_id,
        task_id,
        None,
        inline,
        &session,
        &instance,
        request_id.as_ref(),
    )
    .await?;
    Ok((StatusCode::CREATED, Json(records[0].clone())).into_response())
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/comments/{comment_id}/attachments", params(("workspace_id" = String, Path), ("task_id" = String, Path), ("comment_id" = String, Path)), request_body(content = AttachmentUploadBody, content_type = "multipart/form-data"), responses((status = 201, body = AttachmentRecord)))]
async fn upload_comment_attachments(
    State(state): State<AttachmentState>,
    Path((workspace, task, comment)): Path<(String, String, String)>,
    request: Request,
) -> Result<Response, AttachmentApiError> {
    let instance =
        format!("/api/v1/workspaces/{workspace}/tasks/{task}/comments/{comment}/attachments");
    let request_id = request
        .extensions()
        .get::<RequestId>()
        .cloned()
        .map(Extension);
    let (workspace_id, task_id, session) = authorize_task(
        &state,
        request.headers(),
        &workspace,
        &task,
        &instance,
        request_id.as_ref(),
    )
    .await?;
    let comment_id = parse_id(&comment, &instance, request_id.as_ref())?;
    state
        .attachments
        .require_comment_editor(&session, workspace_id, task_id, comment_id)
        .await
        .map_err(|error| AttachmentApiError::repository(error, &instance, request_id.as_ref()))?;
    let records = upload_fields(
        &state,
        request,
        workspace_id,
        task_id,
        Some(comment_id),
        false,
        &session,
        &instance,
        request_id.as_ref(),
    )
    .await?;
    Ok((StatusCode::CREATED, Json(records[0].clone())).into_response())
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/comments/attachments", params(("workspace_id" = String, Path), ("task_id" = String, Path)), request_body(content = AttachmentUploadBody, content_type = "multipart/form-data"), responses((status = 201, body = AttachmentComment)))]
async fn create_attachment_comment(
    State(state): State<AttachmentState>,
    Path((workspace, task)): Path<(String, String)>,
    request: Request,
) -> Result<Response, AttachmentApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/tasks/{task}/comments/attachments");
    let request_id = request
        .extensions()
        .get::<RequestId>()
        .cloned()
        .map(Extension);
    let (workspace_id, task_id, session) = authorize_task(
        &state,
        request.headers(),
        &workspace,
        &task,
        &instance,
        request_id.as_ref(),
    )
    .await?;
    let mut staged = stage_request(
        &state,
        request,
        workspace_id,
        session.user.id,
        &instance,
        request_id.as_ref(),
    )
    .await?;
    let upload = staged.upload().clone();
    let (attachment, comment) = match state
        .attachments
        .finalize_attachment_comment(
            &session,
            workspace_id,
            task_id,
            request_id_value(request_id.as_ref()),
            &upload,
        )
        .await
    {
        Ok(result) => result,
        Err(error) => {
            staged.discard().await;
            return Err(AttachmentApiError::repository(
                error,
                &instance,
                request_id.as_ref(),
            ));
        }
    };
    staged.complete();
    Ok((
        StatusCode::CREATED,
        Json(AttachmentComment {
            comment,
            attachments: vec![attachment.into()],
        }),
    )
        .into_response())
}

#[allow(clippy::too_many_arguments)]
async fn upload_fields(
    state: &AttachmentState,
    request: Request,
    workspace_id: Id,
    task_id: Id,
    comment_id: Option<Id>,
    inline: bool,
    session: &AuthenticatedSession,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<Vec<AttachmentRecord>, AttachmentApiError> {
    let mut staged_uploads = stage_request(
        state,
        request,
        workspace_id,
        session.user.id,
        instance,
        request_id,
    )
    .await?;
    let staged = staged_uploads.upload().clone();
    let attachment = match state
        .attachments
        .finalize(session, workspace_id, task_id, comment_id, inline, &staged)
        .await
    {
        Ok(attachment) => attachment,
        Err(error) => {
            staged_uploads.discard().await;
            return Err(AttachmentApiError::repository(error, instance, request_id));
        }
    };
    staged_uploads.complete();
    Ok(vec![attachment.into()])
}

async fn stage_request(
    state: &AttachmentState,
    request: Request,
    workspace_id: Id,
    actor_id: Id,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<StagedRequest, AttachmentApiError> {
    stage_single_file(&state.uploads, request, workspace_id, actor_id)
        .await
        .map_err(|failure| match failure {
            StageFailure::TooLarge => AttachmentApiError::request_too_large(instance, request_id),
            StageFailure::InvalidMultipart => {
                AttachmentApiError::invalid_multipart(instance, request_id)
            }
            StageFailure::Upload(error) => AttachmentApiError::upload(error, instance, request_id),
        })
}

/// Why a multipart upload request could not be staged.
pub(crate) enum StageFailure {
    /// The request or its file exceeded the transport limit.
    TooLarge,
    /// Not multipart, no `file` field, more than one file, or a malformed body.
    InvalidMultipart,
    Upload(UploadError),
}

/// Streams the single `file` field of a multipart request into a staged upload. Authorize the
/// caller before calling this: it consumes the body. Other named fields are ignored.
pub(crate) async fn stage_single_file(
    uploads: &UploadService,
    request: Request,
    workspace_id: Id,
    actor_id: Id,
) -> Result<StagedRequest, StageFailure> {
    let mut multipart = Multipart::from_request(request, &())
        .await
        .map_err(|error| {
            let length_limited = has_length_limit(&error);
            if length_limited || error.into_response().status() == StatusCode::PAYLOAD_TOO_LARGE {
                StageFailure::TooLarge
            } else {
                StageFailure::InvalidMultipart
            }
        })?;
    let mut received = 0_u64;
    let mut staged_uploads = StagedRequest::new(uploads.clone());
    loop {
        let field = match multipart.next_field().await {
            Ok(Some(field)) => field,
            Ok(None) => break,
            Err(error) => {
                staged_uploads.discard().await;
                return Err(if multipart_too_large(&error) {
                    StageFailure::TooLarge
                } else {
                    StageFailure::InvalidMultipart
                });
            }
        };
        if field.name() != Some("file") {
            if field.file_name().is_some() {
                staged_uploads.discard().await;
                return Err(StageFailure::InvalidMultipart);
            }
            continue;
        }
        if !staged_uploads.is_empty() {
            staged_uploads.discard().await;
            return Err(StageFailure::InvalidMultipart);
        }
        let name = field.file_name().unwrap_or("attachment").to_owned();
        let reader = StreamReader::new(field.map_err(|error| {
            if multipart_too_large(&error) {
                io::Error::new(io::ErrorKind::FileTooLarge, error.to_string())
            } else {
                io::Error::new(io::ErrorKind::InvalidData, error.to_string())
            }
        }));
        let staged = match uploads
            .stage_in_request(workspace_id, actor_id, &name, received, reader)
            .await
        {
            Ok(staged) => staged,
            Err(error) => {
                staged_uploads.discard().await;
                return Err(StageFailure::Upload(error));
            }
        };
        received = received.saturating_add(staged.size_bytes);
        staged_uploads.push(staged);
    }
    if staged_uploads.is_empty() {
        return Err(StageFailure::InvalidMultipart);
    }
    Ok(staged_uploads)
}

pub(crate) fn multipart_too_large(error: &axum::extract::multipart::MultipartError) -> bool {
    error.status() == StatusCode::PAYLOAD_TOO_LARGE || has_length_limit(error)
}

pub(crate) fn has_length_limit(error: &(dyn StdError + 'static)) -> bool {
    let mut source = Some(error);
    while let Some(error) = source {
        if error.is::<http_body_util::LengthLimitError>() {
            return true;
        }
        source = error.source();
    }
    false
}

pub(crate) struct StagedRequest {
    uploads: Vec<orbit_platform::StagedUpload>,
    service: UploadService,
}

impl StagedRequest {
    fn new(service: UploadService) -> Self {
        Self {
            uploads: Vec::new(),
            service,
        }
    }

    fn is_empty(&self) -> bool {
        self.uploads.is_empty()
    }

    fn push(&mut self, upload: orbit_platform::StagedUpload) {
        self.uploads.push(upload);
    }

    pub(crate) fn upload(&self) -> &orbit_platform::StagedUpload {
        &self.uploads[0]
    }

    pub(crate) fn complete(&mut self) {
        self.uploads.clear();
    }

    pub(crate) async fn discard(&mut self) {
        // Keep ownership in the guard across every await so cancellation falls through to Drop.
        for upload in self.uploads.clone() {
            let _ = self.service.discard(&upload).await;
        }
        self.uploads.clear();
    }
}

impl Drop for StagedRequest {
    fn drop(&mut self) {
        let uploads = std::mem::take(&mut self.uploads);
        if uploads.is_empty() {
            return;
        }
        let service = self.service.clone();
        if let Ok(runtime) = tokio::runtime::Handle::try_current() {
            runtime.spawn(async move {
                for upload in uploads {
                    let _ = service.discard(&upload).await;
                }
            });
        }
    }
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/attachments/{attachment_id}", params(("workspace_id" = String, Path), ("task_id" = String, Path), ("attachment_id" = String, Path)), responses((status = 204)))]
async fn delete_task_attachment(
    State(state): State<AttachmentState>,
    Path((workspace, task, attachment)): Path<(String, String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, AttachmentApiError> {
    delete_attachment(
        &state,
        &headers,
        &workspace,
        &task,
        None,
        &attachment,
        request_id.as_ref(),
    )
    .await
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/comments/{comment_id}/attachments/{attachment_id}", params(("workspace_id" = String, Path), ("task_id" = String, Path), ("comment_id" = String, Path), ("attachment_id" = String, Path)), responses((status = 204)))]
async fn delete_comment_attachment(
    State(state): State<AttachmentState>,
    Path((workspace, task, comment, attachment)): Path<(String, String, String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, AttachmentApiError> {
    delete_attachment(
        &state,
        &headers,
        &workspace,
        &task,
        Some(&comment),
        &attachment,
        request_id.as_ref(),
    )
    .await
}

#[allow(clippy::too_many_arguments)]
async fn delete_attachment(
    state: &AttachmentState,
    headers: &HeaderMap,
    workspace: &str,
    task: &str,
    comment: Option<&str>,
    attachment: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<StatusCode, AttachmentApiError> {
    let instance = if let Some(comment) = comment {
        format!(
            "/api/v1/workspaces/{workspace}/tasks/{task}/comments/{comment}/attachments/{attachment}"
        )
    } else {
        format!("/api/v1/workspaces/{workspace}/tasks/{task}/attachments/{attachment}")
    };
    let (workspace_id, task_id, session) =
        authorize_task(state, headers, workspace, task, &instance, request_id).await?;
    let attachment_id = parse_id(attachment, &instance, request_id)?;
    let comment_id = comment
        .map(|value| parse_id(value, &instance, request_id))
        .transpose()?;
    state
        .attachments
        .delete(
            &session,
            workspace_id,
            task_id,
            comment_id,
            attachment_id,
            request_id_value(request_id),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| AttachmentApiError::repository(error, &instance, request_id))?;
    Ok(StatusCode::NO_CONTENT)
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/attachments/{attachment_id}/download", params(("workspace_id" = String, Path), ("task_id" = String, Path), ("attachment_id" = String, Path)), responses((status = 200, body = AttachmentDownload, content_type = "application/octet-stream")))]
async fn download_task_attachment(
    State(state): State<AttachmentState>,
    Path((workspace, task, attachment)): Path<(String, String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Response, AttachmentApiError> {
    download_attachment(
        &state,
        &headers,
        &workspace,
        &task,
        None,
        &attachment,
        request_id.as_ref(),
    )
    .await
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/comments/{comment_id}/attachments/{attachment_id}/download", params(("workspace_id" = String, Path), ("task_id" = String, Path), ("comment_id" = String, Path), ("attachment_id" = String, Path)), responses((status = 200, body = AttachmentDownload, content_type = "application/octet-stream")))]
async fn download_comment_attachment(
    State(state): State<AttachmentState>,
    Path((workspace, task, comment, attachment)): Path<(String, String, String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Response, AttachmentApiError> {
    download_attachment(
        &state,
        &headers,
        &workspace,
        &task,
        Some(&comment),
        &attachment,
        request_id.as_ref(),
    )
    .await
}

#[allow(clippy::too_many_arguments)]
async fn download_attachment(
    state: &AttachmentState,
    headers: &HeaderMap,
    workspace: &str,
    task: &str,
    comment: Option<&str>,
    attachment: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<Response, AttachmentApiError> {
    let instance = if let Some(comment) = comment {
        format!(
            "/api/v1/workspaces/{workspace}/tasks/{task}/comments/{comment}/attachments/{attachment}/download"
        )
    } else {
        format!("/api/v1/workspaces/{workspace}/tasks/{task}/attachments/{attachment}/download")
    };
    let (workspace_id, task_id, session) =
        authorize_task(state, headers, workspace, task, &instance, request_id).await?;
    let attachment_id = parse_id(attachment, &instance, request_id)?;
    let comment_id = comment
        .map(|value| parse_id(value, &instance, request_id))
        .transpose()?;
    let download = state
        .attachments
        .download(&session, workspace_id, task_id, comment_id, attachment_id)
        .await
        .map_err(|error| AttachmentApiError::repository(error, &instance, request_id))?;
    download_response(download).ok_or_else(|| {
        AttachmentApiError::internal(&instance, request_id).cause("invalid stored file headers")
    })
}

/// The safety headers of a served blob: type, disposition and `nosniff`. `None` when the stored metadata cannot
/// form header values. Drive reuses it and then replaces the disposition.
pub(crate) fn content_headers(metadata: &orbit_platform::DownloadMetadata) -> Option<HeaderMap> {
    let mut headers = HeaderMap::new();
    headers.insert(
        CONTENT_TYPE,
        HeaderValue::from_str(&metadata.content_type).ok()?,
    );
    headers.insert(
        CONTENT_DISPOSITION,
        HeaderValue::from_str(&metadata.content_disposition).ok()?,
    );
    headers.insert(
        "x-content-type-options",
        HeaderValue::from_static(metadata.x_content_type_options),
    );
    Some(headers)
}

/// Streams a blob with the download safety headers (type, disposition, nosniff); `None` when
/// the stored metadata cannot form header values.
pub(crate) fn download_response(download: orbit_platform::BlobDownload) -> Option<Response> {
    let headers = content_headers(&download.metadata)?;
    let mut response = Response::new(Body::from_stream(ReaderStream::new(download.reader)));
    if download.deleted {
        *response.status_mut() = StatusCode::GONE;
    }
    response.headers_mut().extend(headers);
    Some(response)
}

async fn authorize_task(
    state: &AttachmentState,
    headers: &HeaderMap,
    workspace: &str,
    task: &str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<(Id, Id, AuthenticatedSession), AttachmentApiError> {
    // This function intentionally runs before Multipart is constructed or polled.
    let session = request_session(&state.identity, state.cookie_mode, headers)
        .await
        .ok_or_else(|| AttachmentApiError::unauthorized(instance, request_id))?;
    let workspace_id = parse_id(workspace, instance, request_id)?;
    let task_id = parse_id(task, instance, request_id)?;
    state
        .attachments
        .authorize_task(&session, workspace_id, task_id)
        .await
        .map_err(|error| AttachmentApiError::repository(error, instance, request_id))?;
    Ok((workspace_id, task_id, session))
}

async fn require_comment(
    state: &AttachmentState,
    session: &AuthenticatedSession,
    workspace_id: Id,
    task_id: Id,
    comment_id: Id,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<(), AttachmentApiError> {
    state
        .attachments
        .require_comment(session, workspace_id, task_id, comment_id)
        .await
        .map_err(|error| AttachmentApiError::repository(error, instance, request_id))
}

fn parse_id(
    value: &str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<Id, AttachmentApiError> {
    value
        .parse()
        .map_err(|_| AttachmentApiError::not_found(instance, request_id))
}

fn request_id_value(request_id: Option<&Extension<RequestId>>) -> &str {
    request_id.map_or("unknown", |Extension(value)| value.as_str())
}

#[derive(Serialize, ToSchema)]
#[schema(as = AttachmentProblem)]
pub(crate) struct AttachmentProblem {
    #[serde(rename = "type")]
    type_uri: String,
    title: &'static str,
    status: u16,
    code: &'static str,
    detail: &'static str,
    instance: String,
    request_id: String,
}

struct AttachmentApiError {
    status: StatusCode,
    body: Box<AttachmentProblem>,
    cause: Option<String>,
}

impl AttachmentApiError {
    /// Records why this 500 happened. The HTTP layer logs it with the request ID; the client does not see it.
    fn cause(mut self, error: impl std::fmt::Display) -> Self {
        self.cause = Some(error.to_string());
        self
    }

    fn new(
        status: StatusCode,
        code: &'static str,
        title: &'static str,
        detail: &'static str,
        instance: &str,
        request_id: Option<&Extension<RequestId>>,
    ) -> Self {
        Self {
            status,
            body: Box::new(AttachmentProblem {
                type_uri: format!("https://docs.orbit.dev/problems/{code}"),
                title,
                status: status.as_u16(),
                code,
                detail,
                instance: instance.to_owned(),
                request_id: request_id_value(request_id).to_owned(),
            }),
            cause: None,
        }
    }

    fn unauthorized(instance: &str, request_id: Option<&Extension<RequestId>>) -> Self {
        Self::new(
            StatusCode::UNAUTHORIZED,
            "authentication_required",
            "Authentication required",
            "A valid session is required.",
            instance,
            request_id,
        )
    }

    fn not_found(instance: &str, request_id: Option<&Extension<RequestId>>) -> Self {
        Self::new(
            StatusCode::NOT_FOUND,
            "attachment_not_found",
            "Attachment not found",
            "The requested attachment was not found.",
            instance,
            request_id,
        )
    }

    fn invalid_multipart(instance: &str, request_id: Option<&Extension<RequestId>>) -> Self {
        Self::new(
            StatusCode::BAD_REQUEST,
            "invalid_multipart",
            "Invalid multipart upload",
            "The request must contain at least one valid file field.",
            instance,
            request_id,
        )
    }

    fn invalid_request(instance: &str, request_id: Option<&Extension<RequestId>>) -> Self {
        Self::new(
            StatusCode::BAD_REQUEST,
            "invalid_request",
            "Invalid request",
            "The query parameters are not valid for this endpoint.",
            instance,
            request_id,
        )
    }

    fn request_too_large(instance: &str, request_id: Option<&Extension<RequestId>>) -> Self {
        Self::new(
            StatusCode::PAYLOAD_TOO_LARGE,
            "upload_too_large",
            "Upload too large",
            "The upload exceeds the configured request size limit.",
            instance,
            request_id,
        )
    }

    fn invalid_cursor(instance: &str, request_id: Option<&Extension<RequestId>>) -> Self {
        Self::new(
            StatusCode::BAD_REQUEST,
            "invalid_cursor",
            "Invalid cursor",
            "The pagination cursor is invalid for this collection.",
            instance,
            request_id,
        )
    }

    fn internal(instance: &str, request_id: Option<&Extension<RequestId>>) -> Self {
        Self::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "internal_error",
            "Internal server error",
            "An unexpected error occurred. Use the request ID when contacting support.",
            instance,
            request_id,
        )
    }

    fn upload(
        error: UploadError,
        instance: &str,
        request_id: Option<&Extension<RequestId>>,
    ) -> Self {
        match error {
            UploadError::FileTooLarge { .. } | UploadError::RequestTooLarge { .. } => Self::new(
                StatusCode::PAYLOAD_TOO_LARGE,
                "upload_too_large",
                "Upload too large",
                "The upload exceeds the configured size limit.",
                instance,
                request_id,
            ),
            UploadError::StorageQuotaExceeded { .. } => Self::new(
                StatusCode::PAYLOAD_TOO_LARGE,
                "storage_quota_exceeded",
                "Storage quota exceeded",
                STORAGE_QUOTA_DETAIL,
                instance,
                request_id,
            ),
            UploadError::InvalidDisplayName => Self::new(
                StatusCode::UNPROCESSABLE_ENTITY,
                "validation_failed",
                "Validation failed",
                "The attachment filename is invalid.",
                instance,
                request_id,
            ),
            UploadError::BlobStore(BlobStoreError::Io { source, .. })
                if source.kind() == io::ErrorKind::FileTooLarge =>
            {
                Self::request_too_large(instance, request_id)
            }
            UploadError::BlobStore(BlobStoreError::Io { source, .. })
                if source.kind() == io::ErrorKind::InvalidData =>
            {
                Self::invalid_multipart(instance, request_id)
            }
            UploadError::Unauthorized => Self::not_found(instance, request_id),
            error => Self::internal(instance, request_id).cause(error),
        }
    }

    fn repository(
        error: AttachmentRepositoryError,
        instance: &str,
        request_id: Option<&Extension<RequestId>>,
    ) -> Self {
        match error {
            AttachmentRepositoryError::NotFound => Self::not_found(instance, request_id),
            AttachmentRepositoryError::Forbidden => Self::new(
                StatusCode::FORBIDDEN,
                "task_action_forbidden",
                "Action forbidden",
                "You do not have permission to change this resource.",
                instance,
                request_id,
            ),
            AttachmentRepositoryError::InvalidCursor => Self::invalid_cursor(instance, request_id),
            AttachmentRepositoryError::Upload(error) => Self::upload(error, instance, request_id),
            AttachmentRepositoryError::Database(error) => {
                Self::internal(instance, request_id).cause(error)
            }
            error @ AttachmentRepositoryError::InvalidRecord => {
                Self::internal(instance, request_id).cause(error)
            }
        }
    }
}

impl IntoResponse for AttachmentApiError {
    fn into_response(self) -> Response {
        let mut response = (self.status, Json(self.body)).into_response();
        response.headers_mut().insert(
            CONTENT_TYPE,
            HeaderValue::from_static("application/problem+json"),
        );
        if let Some(cause) = self.cause {
            response
                .extensions_mut()
                .insert(orbit_platform::ErrorCause(cause));
        }
        response
    }
}

const STORAGE_QUOTA_DETAIL: &str = "This file does not fit in the workspace's storage quota. Delete files you no \
     longer need (files in the trash count until the trash is emptied), or ask the administrator of this Orbit for a \
     higher quota.";

/// 413 `storage_quota_exceeded`: the file would take the workspace over its storage quota. Settings show how much
/// the workspace uses.
pub(crate) fn storage_quota_exceeded(
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    ApiError::new(
        StatusCode::PAYLOAD_TOO_LARGE,
        "storage_quota_exceeded",
        "Storage quota exceeded",
        STORAGE_QUOTA_DETAIL,
        instance,
        request_id,
    )
}
