use std::net::{IpAddr, Ipv4Addr};
use std::sync::Arc;

use axum::body::Body;
use axum::extract::{Extension, FromRequest, FromRequestParts, Path, Query, Request, State};
use axum::http::header::{
    CACHE_CONTROL, CONTENT_DISPOSITION, CONTENT_LENGTH, CONTENT_TYPE, RETRY_AFTER,
};
use axum::http::request::Parts;
use axum::http::{HeaderMap, HeaderValue, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, patch, post, put};
use axum::{Json, Router};
use orbit_domain::{Permission, WorkspaceRole};
use orbit_platform::{
    BackupError, BackupKind, BackupService, BackupSnapshot, ClientIp, Id, JobLimits, ObjectStorage,
    PasswordError, PasswordExecutor, PasswordService, RateLimitConfig, RequestId, ThrottleDecision,
    TieredBlobStore, TimestampMillis, UploadService,
};
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use tokio_stream::wrappers::ReceiverStream;
use utoipa::{IntoParams, ToSchema};

use crate::auth_routes::throttle::SharedThrottler;
use crate::auth_routes::{CookieMode, issued_session_cookie, request_session};
use crate::email_quota::{self, Quota};
use crate::image_compression::{CompressionStatus, ImageCompressor};
use crate::mail::{self, Mailer};
use crate::object_storage::Owner;
use crate::repositories::api_tokens::{
    ApiTokenError, ApiTokenRecord, ApiTokenRepository, ApiTokenScope, IssuedApiToken, TokenProjects,
};
use crate::repositories::chat::{MESSAGE_MAX_CHARS_CEILING, MESSAGE_MAX_CHARS_FLOOR};
use crate::repositories::environment_settings::EnvironmentSettings;
use crate::repositories::identity::{
    AdminAccountError, AdminUser, AuthenticatedSession, IdentityRepository,
};
use crate::repositories::instance_settings::{
    BackupSchedule, InstanceLimits, InstanceSettingsError, InstanceSettingsRepository,
    PasswordChange, S3Settings, SmtpSecurity, SmtpSettings, StorageSettingsError,
    adjustable_job_kinds, can_confirm_sign_up,
};
use crate::repositories::sign_in_providers::{OidcSettings, SaveSignInProviderError};
use crate::repositories::workspace_roles::{MemberProjectGrant, ProjectGrant, WorkspaceRoleRecord};
use crate::repositories::workspace_storage::{WorkspaceStorageError, WorkspaceStorageRepository};
use crate::repositories::workspaces::{InvitationDelivery, WorkspaceError, WorkspaceRepository};
use crate::sign_in_providers::Provider;

#[derive(Clone)]
pub struct WorkspaceState {
    identity: Arc<IdentityRepository>,
    workspaces: Arc<WorkspaceRepository>,
    api_tokens: Arc<ApiTokenRepository>,
    public_origin: String,
    cookie_mode: CookieMode,
    passwords: PasswordExecutor,
    registration_throttler: Arc<SharedThrottler>,
    backups: Option<BackupService>,
    /// Sends invitation emails and keeps the app key for the SMTP password; `None` sends nothing.
    mailer: Option<Mailer>,
    /// The daily caps of invitation emails.
    rate_limits: RateLimitConfig,
    /// The running attachment and backup storage, changed by Admin → Storage.
    object_storage: Option<(ObjectStorage, TieredBlobStore)>,
    /// Makes large stored images smaller (Admin → Storage).
    image_compressor: Option<ImageCompressor>,
    /// Deletes stored files for workspace admins; `None` refuses to.
    uploads: Option<UploadService>,
    /// Asks the CDN for the latest Orbit release; `None` when the check is off.
    update_check: Option<Arc<crate::update_check::UpdateCheck>>,
}

/// Open registration is throttled like sign-in, on every server of the database.
fn registration_throttler(identity: &IdentityRepository) -> Arc<SharedThrottler> {
    Arc::new(SharedThrottler::new(
        "registration",
        identity.database().clone(),
    ))
}

impl WorkspaceState {
    #[must_use]
    pub fn new(
        identity: Arc<IdentityRepository>,
        public_origin: String,
        cookie_mode: CookieMode,
    ) -> Self {
        let registration_throttler = registration_throttler(&identity);
        Self {
            api_tokens: Arc::new(ApiTokenRepository::new(identity.database().clone())),
            workspaces: Arc::new(WorkspaceRepository::new(identity.database().clone())),
            identity,
            public_origin: public_origin.trim_end_matches('/').to_owned(),
            cookie_mode,
            passwords: PasswordExecutor::new(PasswordService::default(), 2)
                .expect("password executor concurrency is non-zero"),
            registration_throttler,
            backups: None,
            mailer: None,
            rate_limits: RateLimitConfig::default(),
            object_storage: None,
            image_compressor: None,
            uploads: None,
            update_check: None,
        }
    }

    #[must_use]
    pub fn with_repository(
        identity: Arc<IdentityRepository>,
        workspaces: Arc<WorkspaceRepository>,
        public_origin: String,
        cookie_mode: CookieMode,
        backups: BackupService,
    ) -> Self {
        let registration_throttler = registration_throttler(&identity);
        Self {
            api_tokens: Arc::new(ApiTokenRepository::new(identity.database().clone())),
            identity,
            workspaces,
            public_origin: public_origin.trim_end_matches('/').to_owned(),
            cookie_mode,
            passwords: PasswordExecutor::new(PasswordService::default(), 2)
                .expect("password executor concurrency is non-zero"),
            registration_throttler,
            backups: Some(backups),
            mailer: None,
            rate_limits: RateLimitConfig::default(),
            object_storage: None,
            image_compressor: None,
            uploads: None,
            update_check: None,
        }
    }

    #[must_use]
    pub fn with_mailer(mut self, mailer: Mailer) -> Self {
        self.mailer = Some(mailer);
        self
    }

    #[must_use]
    pub fn with_rate_limits(mut self, rate_limits: RateLimitConfig) -> Self {
        self.rate_limits = rate_limits;
        self
    }

    #[must_use]
    pub fn with_object_storage(mut self, storage: ObjectStorage, store: TieredBlobStore) -> Self {
        self.object_storage = Some((storage, store));
        self
    }

    #[must_use]
    pub fn with_uploads(mut self, uploads: UploadService) -> Self {
        self.uploads = Some(uploads);
        self
    }

    #[must_use]
    pub fn with_update_check(mut self, check: Option<crate::update_check::UpdateCheck>) -> Self {
        self.update_check = check.map(Arc::new);
        self
    }

    #[must_use]
    pub fn with_image_compressor(mut self, compressor: ImageCompressor) -> Self {
        self.image_compressor = Some(compressor);
        self
    }

    /// The mailer when a mail server is saved.
    async fn enabled_mailer(&self) -> Option<&Mailer> {
        match &self.mailer {
            Some(mailer) if mailer.enabled().await.unwrap_or(false) => Some(mailer),
            _ => None,
        }
    }
}

pub fn workspace_router(state: WorkspaceState) -> Router {
    Router::new()
        .route(
            "/api/v1/workspaces",
            get(list_workspaces).post(create_workspace),
        )
        .route("/api/v1/workspaces/trash", get(list_trash))
        .route(
            "/api/v1/workspaces/invitations/preview",
            post(preview_invitation),
        )
        .route(
            "/api/v1/workspaces/invitations/accept",
            post(accept_invitation),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}",
            get(get_workspace)
                .patch(rename_workspace)
                .delete(delete_workspace),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/task-properties",
            put(set_task_properties),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/storage",
            get(get_workspace_storage),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/storage/files/{file_id}",
            delete(delete_storage_file),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/storage/bucket",
            get(get_workspace_bucket)
                .put(save_workspace_bucket)
                .delete(remove_workspace_bucket),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/restore",
            post(restore_workspace),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/members",
            get(list_members),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/profiles/{user_id}",
            get(get_member_profile),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/profiles/{user_id}/note",
            put(put_member_note),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/members/{membership_id}",
            patch(change_member_role).delete(remove_member),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/members/{membership_id}/custom-role",
            put(set_member_custom_role),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/roles",
            get(list_roles).post(create_role),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/project-grants",
            get(list_project_grants).put(set_project_grant),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/project-grants/{project_id}/{user_id}",
            delete(revoke_project_grant),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/roles/{role_id}",
            patch(update_role).delete(delete_role),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/transfer-ownership",
            post(transfer_ownership),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/invitations",
            get(list_invitations).post(create_invitation),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/invitations/{invitation_id}",
            delete(revoke_invitation),
        )
        .route("/api/v1/workspaces/{workspace_id}/audit", get(list_audit))
        .route(
            "/api/v1/workspaces/{workspace_id}/api-tokens",
            get(list_api_tokens).post(create_api_token),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/api-tokens/{token_id}",
            delete(revoke_api_token),
        )
        .route("/api/v1/admin/settings", get(get_instance_settings))
        .route("/api/v1/admin/settings/registration", put(set_registration))
        .route(
            "/api/v1/admin/settings/oidc-provision",
            put(set_oidc_provision),
        )
        .route(
            "/api/v1/admin/settings/custom-pages",
            put(set_custom_page_policy),
        )
        .route(
            "/api/v1/admin/settings/smtp",
            put(save_smtp).delete(remove_smtp),
        )
        .route("/api/v1/admin/settings/smtp/test", post(send_test_email))
        .route("/api/v1/admin/settings/s3", put(save_s3).delete(remove_s3))
        .route(
            "/api/v1/admin/settings/sign-in-providers/{provider}",
            put(save_sign_in_provider).delete(remove_sign_in_provider),
        )
        .route("/api/v1/admin/settings/storage", put(save_storage_options))
        .route("/api/v1/admin/settings/limits", put(save_limits))
        .route(
            "/api/v1/admin/jobs/limits",
            get(get_job_limits).put(save_job_limits),
        )
        .route(
            "/api/v1/admin/attachments/compress",
            post(start_image_compression),
        )
        .route("/api/v1/admin/users", get(list_admin_users))
        .route("/api/v1/admin/users/summary", get(get_admin_user_summary))
        .route("/api/v1/admin/update", get(get_update_status))
        .route("/api/v1/admin/alerts", get(list_admin_alerts))
        .route(
            "/api/v1/admin/alerts/{kind}/dismiss",
            post(dismiss_admin_alert),
        )
        .route(
            "/api/v1/admin/users/{user_id}/suspension",
            post(set_account_suspension),
        )
        .route(
            "/api/v1/admin/users/{user_id}/recovery-link",
            post(create_recovery_link),
        )
        .route(
            "/api/v1/admin/users/{user_id}/two-factor/reset",
            post(reset_two_factor),
        )
        .route(
            "/api/v1/admin/users/{user_id}/email",
            put(change_user_email),
        )
        .route(
            "/api/v1/admin/users/{user_id}/admin",
            put(set_instance_admin),
        )
        .route("/api/v1/admin/audit", get(list_global_audit))
        .route("/api/v1/admin/audit/export", get(export_global_audit))
        .route(
            "/api/v1/admin/backups",
            get(list_backups).post(create_backup),
        )
        .route(
            "/api/v1/admin/backups/{backup_id}/download",
            get(download_backup),
        )
        .route("/api/v1/admin/backups/{backup_id}", delete(delete_backup))
        .with_state(state)
}

struct ApiJson<T>(T);

struct ApiQuery<T>(T);

impl<S, T> FromRequestParts<S> for ApiQuery<T>
where
    S: Send + Sync,
    T: DeserializeOwned,
{
    type Rejection = ApiError;

    async fn from_request_parts(parts: &mut Parts, state: &S) -> Result<Self, Self::Rejection> {
        let instance = parts.uri.path().to_owned();
        let request_id = parts.extensions.get::<RequestId>().cloned().map(Extension);
        Query::<T>::from_request_parts(parts, state)
            .await
            .map(|Query(value)| Self(value))
            .map_err(|_| {
                ApiError::new(
                    StatusCode::BAD_REQUEST,
                    "invalid_request",
                    "Invalid request",
                    "The request query is not valid for this endpoint.",
                    instance,
                    request_id.as_ref(),
                )
            })
    }
}

impl<S, T> FromRequest<S> for ApiJson<T>
where
    S: Send + Sync,
    T: DeserializeOwned,
{
    type Rejection = ApiError;

    async fn from_request(request: Request, state: &S) -> Result<Self, Self::Rejection> {
        let instance = request.uri().path().to_owned();
        let request_id = request
            .extensions()
            .get::<RequestId>()
            .cloned()
            .map(Extension);
        Json::<T>::from_request(request, state)
            .await
            .map(|Json(value)| Self(value))
            .map_err(|_| {
                ApiError::new(
                    StatusCode::BAD_REQUEST,
                    "invalid_request",
                    "Invalid request",
                    "The request body is not valid for this endpoint.",
                    instance,
                    request_id.as_ref(),
                )
            })
    }
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct CreateWorkspaceBody {
    name: String,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct RenameWorkspaceBody {
    name: String,
    expected_version: u64,
}

#[utoipa::path(post, path = "/api/v1/workspaces", request_body = CreateWorkspaceBody, responses((status = 201, body = crate::repositories::workspaces::WorkspaceRecord)))]
async fn create_workspace(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<CreateWorkspaceBody>,
) -> Result<Response, ApiError> {
    let session = authenticate(&state, &headers, "/api/v1/workspaces", request_id.as_ref()).await?;
    let name = nonempty_name(body.name, "/api/v1/workspaces", request_id.as_ref())?;
    let workspace = state
        .workspaces
        .create(
            session.user.id,
            name,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_problem(error, "/api/v1/workspaces", request_id.as_ref()))?;
    Ok((StatusCode::CREATED, Json(workspace)).into_response())
}

#[utoipa::path(get, path = "/api/v1/workspaces", responses((status = 200, body = Vec<crate::repositories::workspaces::WorkspaceRecord>)))]
async fn list_workspaces(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<Vec<crate::repositories::workspaces::WorkspaceRecord>>, ApiError> {
    let session = authenticate(&state, &headers, "/api/v1/workspaces", request_id.as_ref()).await?;
    let workspaces = state
        .workspaces
        .list_for_user(session.user.id)
        .await
        .map_err(|error| workspace_problem(error, "/api/v1/workspaces", request_id.as_ref()))?;
    Ok(Json(workspaces))
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}", params(("workspace_id" = String, Path)), responses((status = 200, body = crate::repositories::workspaces::WorkspaceRecord)))]
async fn get_workspace(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<crate::repositories::workspaces::WorkspaceRecord>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .get(workspace_id, session.user.id)
        .await
        .map(Json)
        .map_err(|error| workspace_problem(error, instance, request_id.as_ref()))
}

#[derive(Deserialize, IntoParams)]
#[into_params(parameter_in = Query)]
#[serde(deny_unknown_fields)]
struct StorageQuery {
    /// How many of the largest files to list for an admin: 1 to 500 (default 10).
    files: Option<u32>,
    /// How many of the largest files to skip first, for the next pages (default 0).
    offset: Option<u32>,
}

/// How many bytes of files the workspace stores, and its quota. Any member may read it.
#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/storage", params(StorageQuery, ("workspace_id" = String, Path)), responses((status = 200, body = crate::repositories::workspaces::WorkspaceStorage)))]
async fn get_workspace_storage(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    ApiQuery(query): ApiQuery<StorageQuery>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<crate::repositories::workspaces::WorkspaceStorage>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/storage");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .storage(
            workspace_id,
            session.user.id,
            query.files.unwrap_or(10).max(1),
            query.offset.unwrap_or(0),
        )
        .await
        .map(Json)
        .map_err(|error| workspace_problem(error, instance, request_id.as_ref()))
}

/// Deletes a stored file (one of the storage's largest files) for an admin. Tasks, pages and chat messages keep
/// their link to it, which then says "Deleted file".
#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/storage/files/{file_id}", params(("workspace_id" = String, Path), ("file_id" = String, Path)), responses((status = 204)))]
async fn delete_storage_file(
    State(state): State<WorkspaceState>,
    Path((workspace_id, file_id)): Path<(String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/storage/files/{file_id}");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let file_id = parse_id(&file_id, &instance, request_id.as_ref())?;
    let Some(uploads) = &state.uploads else {
        return Err(workspace_problem(
            WorkspaceError::NotFound,
            instance,
            request_id.as_ref(),
        ));
    };
    state
        .workspaces
        .delete_storage_file(
            uploads,
            workspace_id,
            session.user.id,
            file_id,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(|()| StatusCode::NO_CONTENT)
        .map_err(|error| workspace_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(patch, path = "/api/v1/workspaces/{workspace_id}", params(("workspace_id" = String, Path)), request_body = RenameWorkspaceBody, responses((status = 200, body = crate::repositories::workspaces::WorkspaceRecord)))]
async fn rename_workspace(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<RenameWorkspaceBody>,
) -> Result<Json<crate::repositories::workspaces::WorkspaceRecord>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let name = nonempty_name(body.name, &instance, request_id.as_ref())?;
    state
        .workspaces
        .rename(
            workspace_id,
            session.user.id,
            name,
            body.expected_version,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map(Json)
        .map_err(|error| workspace_problem(error, instance, request_id.as_ref()))
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct TaskPropertiesBody {
    /// Every built-in task property the workspace hides; the others show.
    hidden: Vec<crate::repositories::workspaces::OptionalTaskProperty>,
}

/// Shows or hides the built-in task properties (milestone, cycle, estimate) in the workspace's
/// task UI. Owners and admins may. Hiding keeps every task's value.
#[utoipa::path(put, path = "/api/v1/workspaces/{workspace_id}/task-properties", params(("workspace_id" = String, Path)), request_body = TaskPropertiesBody, responses((status = 200, body = crate::repositories::workspaces::WorkspaceRecord)))]
async fn set_task_properties(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<TaskPropertiesBody>,
) -> Result<Json<crate::repositories::workspaces::WorkspaceRecord>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/task-properties");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .set_hidden_task_properties(
            workspace_id,
            session.user.id,
            body.hidden,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map(Json)
        .map_err(|error| workspace_problem(error, instance, request_id.as_ref()))
}

#[derive(Deserialize, IntoParams, ToSchema)]
#[into_params(parameter_in = Query)]
#[serde(deny_unknown_fields)]
struct PageQuery {
    cursor: Option<String>,
    #[serde(default = "default_limit")]
    #[param(required = false)]
    limit: usize,
}

#[derive(Deserialize, IntoParams, ToSchema)]
#[into_params(parameter_in = Query)]
#[serde(deny_unknown_fields)]
struct MutationQuery {
    expected_version: u64,
}

#[derive(Serialize, ToSchema)]
struct Page<T> {
    items: Vec<T>,
    #[schema(value_type = Option<String>)]
    next_cursor: Option<Id>,
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/members", params(PageQuery, ("workspace_id" = String, Path)), responses((status = 200, body = Page<crate::repositories::workspaces::MemberRecord>)))]
async fn list_members(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    ApiQuery(page): ApiQuery<PageQuery>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<Page<crate::repositories::workspaces::MemberRecord>>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/members");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let cursor = optional_id(page.cursor, &instance, request_id.as_ref())?;
    let (items, next_cursor) = state
        .workspaces
        .members(workspace_id, session.user.id, cursor, page.limit)
        .await
        .map_err(|error| workspace_problem(error, &instance, request_id.as_ref()))?;
    Ok(Json(Page { items, next_cursor }))
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/profiles/{user_id}", params(("workspace_id" = String, Path), ("user_id" = String, Path)), responses((status = 200, body = crate::repositories::workspaces::MemberProfile)))]
async fn get_member_profile(
    State(state): State<WorkspaceState>,
    Path((workspace_id, user_id)): Path<(String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<crate::repositories::workspaces::MemberProfile>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/profiles/{user_id}");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let user_id = parse_id(&user_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .profile(workspace_id, session.user.id, user_id)
        .await
        .map(Json)
        .map_err(|error| workspace_problem(error, &instance, request_id.as_ref()))
}

const MAX_NOTE_CHARS: usize = 1000;

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct MemberNoteBody {
    /// The note; an empty text removes it.
    body: String,
}

#[utoipa::path(put, path = "/api/v1/workspaces/{workspace_id}/profiles/{user_id}/note", params(("workspace_id" = String, Path), ("user_id" = String, Path)), request_body = MemberNoteBody, responses((status = 204)))]
async fn put_member_note(
    State(state): State<WorkspaceState>,
    Path((workspace_id, user_id)): Path<(String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<MemberNoteBody>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/profiles/{user_id}/note");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let user_id = parse_id(&user_id, &instance, request_id.as_ref())?;
    let note = body.body.trim();
    if note.chars().count() > MAX_NOTE_CHARS {
        return Err(ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_note",
            "Invalid note",
            "A note may have 1000 characters.",
            instance,
            request_id.as_ref(),
        ));
    }
    state
        .workspaces
        .set_note(
            workspace_id,
            session.user.id,
            user_id,
            note,
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_problem(error, &instance, request_id.as_ref()))?;
    Ok(StatusCode::NO_CONTENT)
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct CreateApiTokenBody {
    name: String,
    #[serde(default)]
    service_account: bool,
    expires_in_days: Option<u16>,
    #[serde(default)]
    project_ids: Vec<String>,
    project_id: Option<String>,
    /// Cover every live project of the workspace, including projects created later, instead of
    /// `project_ids`.
    #[serde(default)]
    all_projects: bool,
    scopes: Vec<ApiTokenScope>,
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/api-tokens", params(("workspace_id" = String, Path)), responses((status = 200, body = Vec<ApiTokenRecord>)))]
async fn list_api_tokens(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<Vec<ApiTokenRecord>>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/api-tokens");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    state
        .api_tokens
        .list(workspace_id, session.user.id)
        .await
        .map(Json)
        .map_err(|error| api_token_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/api-tokens", params(("workspace_id" = String, Path)), request_body = CreateApiTokenBody, responses((status = 201, body = IssuedApiToken)))]
async fn create_api_token(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<CreateApiTokenBody>,
) -> Result<Response, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/api-tokens");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let name = body.name.trim();
    let mut requested_project_ids = body.project_ids;
    if let Some(project_id) = body.project_id {
        requested_project_ids.push(project_id);
    }
    let mut project_ids = Vec::new();
    for id in requested_project_ids {
        let id = parse_id(&id, &instance, request_id.as_ref())?;
        if !project_ids.contains(&id) {
            project_ids.push(id);
        }
    }
    // Projects only limit task access, so a token without a task scope stores none.
    let task_scope = ApiTokenScope::grants_tasks(&body.scopes);
    if !task_scope || body.all_projects {
        project_ids.clear();
    }
    if name.is_empty()
        || name.chars().count() > 100
        || (task_scope && !body.all_projects && project_ids.is_empty())
        || !ApiTokenScope::valid_combination(&body.scopes, body.service_account)
    {
        return Err(ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_api_token",
            "Invalid API token",
            "Token names must contain 1 to 100 characters, at least one scope is required, a task scope needs at least one project or all projects, an export scope must be the only scope of a personal token, and a service account gets task scopes only.",
            instance,
            request_id.as_ref(),
        ));
    }
    let now = TimestampMillis::now();
    let expires_at = match body.expires_in_days {
        None => None,
        Some(days @ (7 | 30 | 90 | 365)) => Some(TimestampMillis::from_millis(
            now.as_millis() + i64::from(days) * 24 * 60 * 60 * 1_000,
        )),
        Some(_) => {
            return Err(ApiError::new(
                StatusCode::UNPROCESSABLE_ENTITY,
                "invalid_api_token",
                "Invalid API token",
                "Token expiration must be 7, 30, 90, or 365 days, or omitted for no expiration.",
                instance,
                request_id.as_ref(),
            ));
        }
    };
    let issued = state
        .api_tokens
        .create(
            workspace_id,
            session.user.id,
            name.to_owned(),
            if body.all_projects {
                TokenProjects::All
            } else {
                TokenProjects::Only(project_ids)
            },
            &body.scopes,
            body.service_account,
            expires_at,
            request_id_value(request_id.as_ref()),
            now,
        )
        .await
        .map_err(|error| api_token_problem(error, &instance, request_id.as_ref()))?;
    let mut response = (StatusCode::CREATED, Json(issued)).into_response();
    response
        .headers_mut()
        .insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    Ok(response)
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/api-tokens/{token_id}", params(("workspace_id" = String, Path), ("token_id" = String, Path)), responses((status = 204)))]
async fn revoke_api_token(
    State(state): State<WorkspaceState>,
    Path((workspace_id, token_id)): Path<(String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/api-tokens/{token_id}");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let token_id = parse_id(&token_id, &instance, request_id.as_ref())?;
    state
        .api_tokens
        .revoke(
            workspace_id,
            token_id,
            session.user.id,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| api_token_problem(error, instance, request_id.as_ref()))?;
    Ok(StatusCode::NO_CONTENT)
}

#[derive(Clone, Copy, Deserialize, ToSchema)]
#[serde(rename_all = "lowercase")]
enum RoleBody {
    Owner,
    Admin,
    Member,
    Guest,
}

impl From<RoleBody> for WorkspaceRole {
    fn from(value: RoleBody) -> Self {
        match value {
            RoleBody::Owner => Self::Owner,
            RoleBody::Admin => Self::Admin,
            RoleBody::Member => Self::Member,
            RoleBody::Guest => Self::Guest,
        }
    }
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct RoleChangeBody {
    role: RoleBody,
    expected_version: u64,
}

#[utoipa::path(patch, path = "/api/v1/workspaces/{workspace_id}/members/{membership_id}", params(("workspace_id" = String, Path), ("membership_id" = String, Path)), request_body = RoleChangeBody, responses((status = 204)))]
async fn change_member_role(
    State(state): State<WorkspaceState>,
    Path((workspace_id, membership_id)): Path<(String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<RoleChangeBody>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/members/{membership_id}");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let membership_id = parse_id(&membership_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .change_role(
            workspace_id,
            membership_id,
            session.user.id,
            body.role.into(),
            body.expected_version,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_problem(error, instance, request_id.as_ref()))?;
    Ok(StatusCode::NO_CONTENT)
}

#[derive(Serialize, ToSchema)]
struct RolesResponse {
    items: Vec<WorkspaceRoleRecord>,
    /// The permissions a custom role may carry, in display order.
    grantable_permissions: Vec<Permission>,
    /// The grantable permissions that a role may also hold for single projects.
    project_permissions: Vec<Permission>,
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/roles", params(("workspace_id" = String, Path)), responses((status = 200, body = RolesResponse)))]
async fn list_roles(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<RolesResponse>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/roles");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let items = state
        .workspaces
        .list_roles(workspace_id, session.user.id)
        .await
        .map_err(|error| workspace_problem(error, &instance, request_id.as_ref()))?;
    Ok(Json(RolesResponse {
        items,
        grantable_permissions: Permission::grantable(),
        project_permissions: Permission::grantable()
            .into_iter()
            .filter(|permission| permission.is_project_scoped())
            .collect(),
    }))
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct RoleCreateBody {
    /// 1–40 characters after trimming; not Owner, Admin, Member or Guest.
    name: String,
    /// What a member with this role may do beyond an ordinary member. Only grantable permissions.
    permissions: Vec<Permission>,
    /// What the role also grants in single projects.
    #[serde(default)]
    #[schema(required = false)]
    project_grants: Vec<ProjectGrant>,
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/roles", params(("workspace_id" = String, Path)), request_body = RoleCreateBody, responses((status = 201, body = WorkspaceRoleRecord)))]
async fn create_role(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<RoleCreateBody>,
) -> Result<(StatusCode, Json<WorkspaceRoleRecord>), ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/roles");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let role = state
        .workspaces
        .create_role(
            workspace_id,
            session.user.id,
            &body.name,
            &body.permissions,
            &body.project_grants,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_problem(error, &instance, request_id.as_ref()))?;
    Ok((StatusCode::CREATED, Json(role)))
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct RoleUpdateBody {
    expected_version: u64,
    name: Option<String>,
    permissions: Option<Vec<Permission>>,
    /// Replaces the role's project grants; absent: unchanged.
    project_grants: Option<Vec<ProjectGrant>>,
}

#[utoipa::path(patch, path = "/api/v1/workspaces/{workspace_id}/roles/{role_id}", params(("workspace_id" = String, Path), ("role_id" = String, Path)), request_body = RoleUpdateBody, responses((status = 200, body = WorkspaceRoleRecord)))]
async fn update_role(
    State(state): State<WorkspaceState>,
    Path((workspace_id, role_id)): Path<(String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<RoleUpdateBody>,
) -> Result<Json<WorkspaceRoleRecord>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/roles/{role_id}");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let role_id = parse_id(&role_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .update_role(
            workspace_id,
            session.user.id,
            role_id,
            body.name.as_deref(),
            body.permissions.as_deref(),
            body.project_grants.as_deref(),
            body.expected_version,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map(Json)
        .map_err(|error| workspace_problem(error, &instance, request_id.as_ref()))
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/roles/{role_id}", params(("workspace_id" = String, Path), ("role_id" = String, Path)), responses((status = 204)))]
async fn delete_role(
    State(state): State<WorkspaceState>,
    Path((workspace_id, role_id)): Path<(String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/roles/{role_id}");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let role_id = parse_id(&role_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .delete_role(
            workspace_id,
            session.user.id,
            role_id,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_problem(error, &instance, request_id.as_ref()))?;
    Ok(StatusCode::NO_CONTENT)
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/project-grants", params(("workspace_id" = String, Path)), responses((status = 200, body = Vec<MemberProjectGrant>)))]
async fn list_project_grants(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<Vec<MemberProjectGrant>>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/project-grants");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .list_project_grants(workspace_id, session.user.id)
        .await
        .map(Json)
        .map_err(|error| workspace_problem(error, &instance, request_id.as_ref()))
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct ProjectGrantBody {
    project_id: String,
    user_id: String,
    /// Replaces what the member holds directly in the project. Only project-scoped permissions.
    permissions: Vec<Permission>,
}

#[utoipa::path(put, path = "/api/v1/workspaces/{workspace_id}/project-grants", params(("workspace_id" = String, Path)), request_body = ProjectGrantBody, responses((status = 204)))]
async fn set_project_grant(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<ProjectGrantBody>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/project-grants");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let project_id = parse_id(&body.project_id, &instance, request_id.as_ref())?;
    let user_id = parse_id(&body.user_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .set_project_grant(
            workspace_id,
            session.user.id,
            project_id,
            user_id,
            &body.permissions,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_problem(error, &instance, request_id.as_ref()))?;
    Ok(StatusCode::NO_CONTENT)
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/project-grants/{project_id}/{user_id}", params(("workspace_id" = String, Path), ("project_id" = String, Path), ("user_id" = String, Path)), responses((status = 204)))]
async fn revoke_project_grant(
    State(state): State<WorkspaceState>,
    Path((workspace_id, project_id, user_id)): Path<(String, String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance =
        format!("/api/v1/workspaces/{workspace_id}/project-grants/{project_id}/{user_id}");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let project_id = parse_id(&project_id, &instance, request_id.as_ref())?;
    let user_id = parse_id(&user_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .revoke_project_grant(
            workspace_id,
            session.user.id,
            project_id,
            user_id,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_problem(error, &instance, request_id.as_ref()))?;
    Ok(StatusCode::NO_CONTENT)
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct CustomRoleBody {
    /// The custom role to give, or `null` to take the member's custom role away.
    role_id: Option<String>,
    expected_version: u64,
}

#[utoipa::path(put, path = "/api/v1/workspaces/{workspace_id}/members/{membership_id}/custom-role", params(("workspace_id" = String, Path), ("membership_id" = String, Path)), request_body = CustomRoleBody, responses((status = 204)))]
async fn set_member_custom_role(
    State(state): State<WorkspaceState>,
    Path((workspace_id, membership_id)): Path<(String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<CustomRoleBody>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/members/{membership_id}/custom-role");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let membership_id = parse_id(&membership_id, &instance, request_id.as_ref())?;
    let role_id = optional_id(body.role_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .set_member_custom_role(
            workspace_id,
            session.user.id,
            membership_id,
            role_id,
            body.expected_version,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_problem(error, &instance, request_id.as_ref()))?;
    Ok(StatusCode::NO_CONTENT)
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/members/{membership_id}", params(MutationQuery, ("workspace_id" = String, Path), ("membership_id" = String, Path)), responses((status = 204)))]
async fn remove_member(
    State(state): State<WorkspaceState>,
    Path((workspace_id, membership_id)): Path<(String, String)>,
    ApiQuery(mutation): ApiQuery<MutationQuery>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/members/{membership_id}");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let membership_id = parse_id(&membership_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .remove_member(
            workspace_id,
            membership_id,
            session.user.id,
            mutation.expected_version,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_problem(error, instance, request_id.as_ref()))?;
    Ok(StatusCode::NO_CONTENT)
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct TransferBody {
    membership_id: String,
    expected_version: u64,
    membership_version: u64,
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/transfer-ownership", params(("workspace_id" = String, Path)), request_body = TransferBody, responses((status = 204)))]
async fn transfer_ownership(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<TransferBody>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/transfer-ownership");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let membership_id = parse_id(&body.membership_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .transfer_ownership(
            workspace_id,
            membership_id,
            session.user.id,
            body.expected_version,
            body.membership_version,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_problem(error, instance, request_id.as_ref()))?;
    Ok(StatusCode::NO_CONTENT)
}

#[derive(Clone, Copy, Deserialize, ToSchema)]
#[serde(rename_all = "lowercase")]
enum DeliveryBody {
    Manual,
    #[serde(alias = "email")]
    Smtp,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct InvitationBody {
    email: String,
    role: RoleBody,
    delivery: DeliveryBody,
    /// The private channels a guest joins; required (one or more) for `guest`, refused for
    /// other roles.
    #[serde(default)]
    conversation_ids: Vec<String>,
}

#[derive(Serialize, ToSchema)]
struct InvitationResponse {
    invitation: crate::repositories::workspaces::InvitationRecord,
    #[serde(skip_serializing_if = "Option::is_none")]
    url: Option<String>,
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/invitations", params(("workspace_id" = String, Path)), request_body = InvitationBody, responses((status = 201, body = InvitationResponse), (status = 429, description = "invitation_email_limit: the workspace or the inviter sent the most invitation emails allowed in 24 hours", body = ProblemBody, content_type = "application/problem+json")))]
async fn create_invitation(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<InvitationBody>,
) -> Result<Response, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/invitations");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    if body.email.trim().is_empty() || !body.email.contains('@') {
        return Err(ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_email",
            "Invalid email",
            "A valid invitation email address is required.",
            instance,
            request_id.as_ref(),
        ));
    }
    let conversation_ids = body
        .conversation_ids
        .iter()
        .map(|id| id.parse())
        .collect::<Result<Vec<Id>, _>>()
        .map_err(|_| {
            workspace_problem(
                WorkspaceError::GuestChannels,
                &instance,
                request_id.as_ref(),
            )
        })?;
    let delivery = match body.delivery {
        DeliveryBody::Manual => InvitationDelivery::Manual,
        DeliveryBody::Smtp => InvitationDelivery::Smtp,
    };
    let mailer = match delivery {
        InvitationDelivery::Manual => None,
        InvitationDelivery::Smtp => Some(
            state
                .enabled_mailer()
                .await
                .ok_or_else(|| email_not_configured(&instance, request_id.as_ref()))?,
        ),
    };
    let issued = state
        .workspaces
        .invite(
            workspace_id,
            session.user.id,
            body.email.trim().to_owned(),
            body.role.into(),
            &conversation_ids,
            delivery,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_problem(error, &instance, request_id.as_ref()))?;
    let link = format!(
        "{}/accept-invitation?token={}",
        state.public_origin, issued.token
    );
    if let Some(mailer) = mailer {
        let now = TimestampMillis::now();
        let sent = async {
            // Counted after the invitation was made, so a member who may not invite cannot use
            // up the workspace's emails.
            let quotas = [
                Quota {
                    scope: "invitation_workspace",
                    subject: workspace_id.to_string(),
                    per_day: state.rate_limits.invitation_emails_per_workspace_per_day,
                    cooldown: std::time::Duration::ZERO,
                },
                Quota {
                    scope: "invitation_inviter",
                    subject: session.user.id.to_string(),
                    per_day: state.rate_limits.invitation_emails_per_inviter_per_day,
                    cooldown: std::time::Duration::ZERO,
                },
            ];
            let decision = email_quota::take(state.identity.database(), &quotas, now)
                .await
                .map_err(|error| internal(&instance, request_id.as_ref()).cause(error))?;
            if let ThrottleDecision::RetryAfter(delay) = decision {
                return Err(invitation_email_limited(
                    delay,
                    &instance,
                    request_id.as_ref(),
                ));
            }
            let (workspace_name, channels) = state
                .workspaces
                .preview_invitation(&issued.token, now)
                .await
                .map(|preview| (preview.workspace_name, preview.channels))
                .unwrap_or_else(|_| ("Orbit".to_owned(), Vec::new()));
            mailer
                .send(mail::templates::invitation(
                    &issued.invitation.email,
                    &workspace_name,
                    &channels,
                    &link,
                ))
                .await
                .map_err(|error| email_failed(&error, &instance, request_id.as_ref()))
        }
        .await;
        if let Err(problem) = sent {
            // Nobody can use an invitation whose link never arrived: take it back, so the admin can retry.
            let _ = state
                .workspaces
                .revoke_invitation(
                    workspace_id,
                    issued.invitation.id,
                    session.user.id,
                    request_id_value(request_id.as_ref()),
                    now,
                )
                .await;
            return Err(problem);
        }
    }
    let url = (delivery == InvitationDelivery::Manual).then_some(link);
    Ok((
        StatusCode::CREATED,
        Json(InvitationResponse {
            invitation: issued.invitation,
            url,
        }),
    )
        .into_response())
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/invitations", params(PageQuery, ("workspace_id" = String, Path)), responses((status = 200, body = Page<crate::repositories::workspaces::InvitationRecord>)))]
async fn list_invitations(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    ApiQuery(page): ApiQuery<PageQuery>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<Page<crate::repositories::workspaces::InvitationRecord>>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/invitations");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let cursor = optional_id(page.cursor, &instance, request_id.as_ref())?;
    let (items, next_cursor) = state
        .workspaces
        .invitations(
            workspace_id,
            session.user.id,
            cursor,
            page.limit,
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_problem(error, &instance, request_id.as_ref()))?;
    Ok(Json(Page { items, next_cursor }))
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/invitations/{invitation_id}", params(("workspace_id" = String, Path), ("invitation_id" = String, Path)), responses((status = 204)))]
async fn revoke_invitation(
    State(state): State<WorkspaceState>,
    Path((workspace_id, invitation_id)): Path<(String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/invitations/{invitation_id}");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let invitation_id = parse_id(&invitation_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .revoke_invitation(
            workspace_id,
            invitation_id,
            session.user.id,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_problem(error, instance, request_id.as_ref()))?;
    Ok(StatusCode::NO_CONTENT)
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct PreviewInvitationBody {
    token: String,
}

#[utoipa::path(post, path = "/api/v1/workspaces/invitations/preview", request_body = PreviewInvitationBody, responses((status = 200, body = crate::repositories::workspaces::InvitationPreview)))]
async fn preview_invitation(
    State(state): State<WorkspaceState>,
    request_id: Option<Extension<RequestId>>,
    body: Result<ApiJson<PreviewInvitationBody>, ApiError>,
) -> Response {
    let result = match body {
        Ok(ApiJson(body)) => state
            .workspaces
            .preview_invitation(&body.token, TimestampMillis::now())
            .await
            .map(Json)
            .map_err(|error| {
                workspace_problem(
                    error,
                    "/api/v1/workspaces/invitations/preview",
                    request_id.as_ref(),
                )
            }),
        Err(error) => Err(error),
    };
    let mut response = result.into_response();
    response
        .headers_mut()
        .insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    response
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct AcceptBody {
    token: String,
    #[serde(default)]
    email: Option<String>,
    #[serde(default)]
    display_name: Option<String>,
    #[serde(default)]
    password: Option<String>,
}

#[utoipa::path(post, path = "/api/v1/workspaces/invitations/accept", request_body = AcceptBody, responses((status = 200, body = crate::repositories::workspaces::AcceptanceRecord), (status = 201, body = crate::repositories::workspaces::AcceptanceRecord)))]
async fn accept_invitation(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    client_ip: Option<Extension<ClientIp>>,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<AcceptBody>,
) -> Result<Response, ApiError> {
    let instance = "/api/v1/workspaces/invitations/accept";
    if state.cookie_mode.session_credential(&headers).is_some() {
        let session = authenticate(&state, &headers, instance, request_id.as_ref()).await?;
        let accepted = state
            .workspaces
            .accept_invitation(
                &body.token,
                session.user.id,
                &session.user.email,
                request_id_value(request_id.as_ref()),
                TimestampMillis::now(),
            )
            .await
            .map_err(|error| workspace_problem(error, instance, request_id.as_ref()))?;
        crate::import_people::map_joined_member(
            state.identity.database(),
            accepted.membership_id,
            request_id_value(request_id.as_ref()),
        )
        .await;
        return Ok(Json(accepted).into_response());
    }
    let email = body
        .email
        .ok_or_else(|| registration_field_problem("email", instance, request_id.as_ref()))?;
    let display_name = body
        .display_name
        .ok_or_else(|| registration_field_problem("display_name", instance, request_id.as_ref()))?;
    let password = body
        .password
        .ok_or_else(|| registration_field_problem("password", instance, request_id.as_ref()))?;
    if email.trim().is_empty() || !email.contains('@') || display_name.trim().is_empty() {
        return Err(registration_field_problem(
            "registration",
            instance,
            request_id.as_ref(),
        ));
    }
    let ip = client_ip
        .map(|Extension(value)| value.0)
        .unwrap_or(IpAddr::V4(Ipv4Addr::UNSPECIFIED));
    let reservation = state
        .registration_throttler
        .reserve(&email, ip, TimestampMillis::now())
        .await
        .map_err(|decision| match decision {
            ThrottleDecision::RetryAfter(delay) => {
                invitation_throttled_problem(delay, instance, request_id.as_ref())
            }
            ThrottleDecision::Allowed => unreachable!("allowed admission returns a reservation"),
        })?;
    if let Err(error) = state
        .workspaces
        .validate_invited_registration(
            &body.token,
            &email,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
    {
        state
            .registration_throttler
            .finish_failure(reservation, TimestampMillis::now())
            .await;
        return Err(workspace_problem(error, instance, request_id.as_ref()));
    }
    let password_hash = match state.passwords.hash(password).await {
        Ok(hash) => hash,
        Err(error) => {
            state
                .registration_throttler
                .finish_failure(reservation, TimestampMillis::now())
                .await;
            return Err(password_problem(error, instance, request_id.as_ref()));
        }
    };
    let registered = match state
        .workspaces
        .register_invited_account(
            &body.token,
            email.trim().to_owned(),
            display_name.trim().to_owned(),
            password_hash,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
    {
        Ok(registered) => registered,
        Err(error) => {
            state
                .registration_throttler
                .finish_failure(reservation, TimestampMillis::now())
                .await;
            return Err(workspace_problem(error, instance, request_id.as_ref()));
        }
    };
    state
        .registration_throttler
        .finish_success(reservation)
        .await;
    crate::import_people::map_joined_member(
        state.identity.database(),
        registered.acceptance.membership_id,
        request_id_value(request_id.as_ref()),
    )
    .await;
    let cookie = issued_session_cookie(
        state.cookie_mode,
        &registered.session.token,
        registered.session.absolute_expires_at,
    );
    let mut response = (StatusCode::CREATED, Json(registered.acceptance)).into_response();
    response.headers_mut().insert(
        axum::http::header::SET_COOKIE,
        HeaderValue::from_str(&cookie).map_err(|error| {
            ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "internal_error",
                "Internal server error",
                "An unexpected error occurred. Use the request ID when contacting support.",
                instance,
                request_id.as_ref(),
            )
            .cause(error)
        })?,
    );
    Ok(response)
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}", params(MutationQuery, ("workspace_id" = String, Path)), responses((status = 204)))]
async fn delete_workspace(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    ApiQuery(mutation): ApiQuery<MutationQuery>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    set_deleted(
        state,
        workspace_id,
        headers,
        request_id,
        true,
        mutation.expected_version,
    )
    .await
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct RestoreBody {
    expected_version: u64,
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/restore", params(("workspace_id" = String, Path)), request_body = RestoreBody, responses((status = 204)))]
async fn restore_workspace(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<RestoreBody>,
) -> Result<StatusCode, ApiError> {
    set_deleted(
        state,
        workspace_id,
        headers,
        request_id,
        false,
        body.expected_version,
    )
    .await
}

async fn set_deleted(
    state: WorkspaceState,
    workspace_id: String,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    deleted: bool,
    expected_version: u64,
) -> Result<StatusCode, ApiError> {
    let instance = if deleted {
        format!("/api/v1/workspaces/{workspace_id}")
    } else {
        format!("/api/v1/workspaces/{workspace_id}/restore")
    };
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    state
        .workspaces
        .set_deleted(
            workspace_id,
            session.user.id,
            deleted,
            expected_version,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_problem(error, instance, request_id.as_ref()))?;
    Ok(StatusCode::NO_CONTENT)
}

#[utoipa::path(get, path = "/api/v1/workspaces/trash", responses((status = 200, body = Vec<crate::repositories::workspaces::WorkspaceRecord>)))]
async fn list_trash(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<Vec<crate::repositories::workspaces::WorkspaceRecord>>, ApiError> {
    let instance = "/api/v1/workspaces/trash";
    let session = authenticate(&state, &headers, instance, request_id.as_ref()).await?;
    state
        .workspaces
        .list_trash(session.user.id)
        .await
        .map(Json)
        .map_err(|error| workspace_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/audit", params(PageQuery, ("workspace_id" = String, Path)), responses((status = 200, body = Page<crate::audit::AuditEvent>)))]
async fn list_audit(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    ApiQuery(page): ApiQuery<PageQuery>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<Page<crate::audit::AuditEvent>>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/audit");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    let cursor = optional_id(page.cursor, &instance, request_id.as_ref())?;
    let (items, next_cursor) = state
        .workspaces
        .audit(workspace_id, session.user.id, cursor, page.limit)
        .await
        .map_err(|error| workspace_problem(error, &instance, request_id.as_ref()))?;
    Ok(Json(Page { items, next_cursor }))
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct SuspensionBody {
    suspended: bool,
}

#[utoipa::path(post, path = "/api/v1/admin/users/{user_id}/suspension", params(("user_id" = String, Path)), request_body = SuspensionBody, responses((status = 204)))]
async fn set_account_suspension(
    State(state): State<WorkspaceState>,
    Path(user_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<SuspensionBody>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/admin/users/{user_id}/suspension");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let user_id = parse_id(&user_id, &instance, request_id.as_ref())?;
    state
        .identity
        .set_suspended(
            session.user.id,
            user_id,
            body.suspended,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| admin_account_problem(error, &instance, request_id.as_ref()))?;
    Ok(StatusCode::NO_CONTENT)
}

#[derive(Deserialize, IntoParams, ToSchema)]
#[into_params(parameter_in = Query)]
#[serde(deny_unknown_fields)]
struct AdminUserQuery {
    /// Part of the display name or email, ignoring case.
    q: Option<String>,
    cursor: Option<String>,
    #[serde(default = "default_limit")]
    #[param(required = false)]
    limit: usize,
}

/// Accounts on this instance in cursor pages, for the Admin area.
#[utoipa::path(get, path = "/api/v1/admin/users", params(AdminUserQuery), responses((status = 200, body = Page<AdminUser>)))]
async fn list_admin_users(
    State(state): State<WorkspaceState>,
    ApiQuery(query): ApiQuery<AdminUserQuery>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<Page<AdminUser>>, ApiError> {
    let instance = "/api/v1/admin/users";
    let session = authenticate(&state, &headers, instance, request_id.as_ref()).await?;
    require_installation_admin(&state, session.user.id, instance, request_id.as_ref()).await?;
    let cursor = optional_id(query.cursor, instance, request_id.as_ref())?;
    let (items, next_cursor) = state
        .identity
        .list_users_for_admin(query.q.as_deref(), cursor, query.limit)
        .await
        .map_err(|error| {
            ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "internal_error",
                "Internal server error",
                "An unexpected error occurred. Use the request ID when contacting support.",
                instance,
                request_id.as_ref(),
            )
            .cause(error)
        })?;
    Ok(Json(Page { items, next_cursor }))
}

/// How many accounts and trials this instance has, for the Admin area.
#[derive(Serialize, ToSchema)]
struct AdminUserSummary {
    /// Accounts, deleted accounts excluded.
    users: i64,
    /// Accounts active in the last day, week and month.
    active: crate::repositories::identity::ActiveUserCounts,
    /// Workspaces by trial state; `null` on a self-hosted server, which has no trials.
    trials: Option<crate::repositories::billing::TrialCounts>,
}

/// The number of accounts and of ongoing and expired trials.
#[utoipa::path(get, path = "/api/v1/admin/users/summary", responses((status = 200, body = AdminUserSummary)))]
async fn get_admin_user_summary(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<AdminUserSummary>, ApiError> {
    let instance = "/api/v1/admin/users/summary";
    let session = authenticate(&state, &headers, instance, request_id.as_ref()).await?;
    require_installation_admin(&state, session.user.id, instance, request_id.as_ref()).await?;
    let internal = || {
        ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "internal_error",
            "Internal server error",
            "An unexpected error occurred. Use the request ID when contacting support.",
            instance,
            request_id.as_ref(),
        )
    };
    let users = state
        .identity
        .count_users()
        .await
        .map_err(|error| internal().cause(error))?;
    let active = state
        .identity
        .active_user_counts()
        .await
        .map_err(|error| internal().cause(error))?;
    let trials = crate::repositories::billing::trial_counts(state.identity.database())
        .await
        .map_err(|error| internal().cause(error))?;
    Ok(Json(AdminUserSummary {
        users,
        active,
        trials,
    }))
}

/// Whether a newer Orbit release is out, for installation admins.
#[derive(Serialize, ToSchema)]
struct UpdateStatus {
    /// The version this server runs.
    current_version: &'static str,
    /// The newer release; `null` when the server runs the latest one, the check is off
    /// (`ORBIT_UPDATE_CHECK=false`, Orbit Cloud) or the CDN did not answer.
    latest_version: Option<String>,
    /// The GitHub release page of `latest_version`.
    release_url: Option<String>,
}

/// Whether a newer Orbit release is out. The server asks the coolLabs CDN at most once a day (once an hour after a failure).
#[utoipa::path(get, path = "/api/v1/admin/update", responses((status = 200, body = UpdateStatus)))]
async fn get_update_status(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<UpdateStatus>, ApiError> {
    let instance = "/api/v1/admin/update";
    let session = authenticate(&state, &headers, instance, request_id.as_ref()).await?;
    require_installation_admin(&state, session.user.id, instance, request_id.as_ref()).await?;
    let latest_version = match &state.update_check {
        Some(check) => check.newer_version().await,
        None => None,
    };
    Ok(Json(UpdateStatus {
        current_version: env!("CARGO_PKG_VERSION"),
        release_url: latest_version
            .as_ref()
            .map(|version| format!("https://github.com/coollabsio/orbit/releases/tag/v{version}")),
        latest_version,
    }))
}

fn admin_alerts(state: &WorkspaceState) -> crate::admin_alerts::AdminAlerts {
    crate::admin_alerts::AdminAlerts::new(state.identity.database().clone(), state.mailer.clone())
}

/// The open alerts of this server (a failed certificate renewal or backup, …), newest first. Installation
/// admins only.
#[utoipa::path(get, path = "/api/v1/admin/alerts", responses((status = 200, body = Vec<crate::admin_alerts::AdminAlert>)))]
async fn list_admin_alerts(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<Vec<crate::admin_alerts::AdminAlert>>, ApiError> {
    let instance = "/api/v1/admin/alerts";
    let session = authenticate(&state, &headers, instance, request_id.as_ref()).await?;
    require_installation_admin(&state, session.user.id, instance, request_id.as_ref()).await?;
    admin_alerts(&state)
        .open()
        .await
        .map(Json)
        .map_err(|error| internal(instance, request_id.as_ref()).cause(error))
}

/// Ends an open alert, for example after the admin deleted a DNS record by hand. A problem that is still
/// there opens it again. Installation admins only.
#[utoipa::path(post, path = "/api/v1/admin/alerts/{kind}/dismiss", params(("kind" = crate::admin_alerts::AlertKind, Path)), responses((status = 204), (status = 404, description = "alert_not_found")))]
async fn dismiss_admin_alert(
    State(state): State<WorkspaceState>,
    Path(kind): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = "/api/v1/admin/alerts/dismiss";
    let session = authenticate(&state, &headers, instance, request_id.as_ref()).await?;
    require_installation_admin(&state, session.user.id, instance, request_id.as_ref()).await?;
    let not_found = || {
        ApiError::new(
            StatusCode::NOT_FOUND,
            "alert_not_found",
            "Alert not found",
            "No open alert of this kind.",
            instance,
            request_id.as_ref(),
        )
    };
    let kind = crate::admin_alerts::AlertKind::parse(&kind).ok_or_else(not_found)?;
    if admin_alerts(&state)
        .try_resolve(kind)
        .await
        .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?
    {
        Ok(StatusCode::NO_CONTENT)
    } else {
        Err(not_found())
    }
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct InstanceAdminBody {
    admin: bool,
}

/// Makes an account an instance admin, or takes that back. Root only.
#[utoipa::path(put, path = "/api/v1/admin/users/{user_id}/admin", params(("user_id" = String, Path)), request_body = InstanceAdminBody, responses((status = 204)))]
async fn set_instance_admin(
    State(state): State<WorkspaceState>,
    Path(user_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<InstanceAdminBody>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/admin/users/{user_id}/admin");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let user_id = parse_id(&user_id, &instance, request_id.as_ref())?;
    state
        .identity
        .set_instance_admin(
            session.user.id,
            user_id,
            body.admin,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| admin_account_problem(error, &instance, request_id.as_ref()))?;
    Ok(StatusCode::NO_CONTENT)
}

/// Who hears about an admin action on someone else's account.
enum AccountNotice<'a> {
    /// Orbit Cloud: the person is always emailed, so the action needs a mail server.
    Cloud(&'a Mailer),
    /// Self-hosted: the person is emailed only when a mail server is saved.
    SelfHosted(Option<&'a Mailer>),
}

async fn account_notice<'a>(
    state: &'a WorkspaceState,
    actor_id: Id,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<AccountNotice<'a>, ApiError> {
    let mailer = state.enabled_mailer().await;
    if !crate::repositories::billing::enabled(state.identity.database()) {
        return Ok(AccountNotice::SelfHosted(mailer));
    }
    if let Some(mailer) = mailer {
        return Ok(AccountNotice::Cloud(mailer));
    }
    require_installation_admin(state, actor_id, instance, request_id).await?;
    Err(ApiError::new(
        StatusCode::CONFLICT,
        "smtp_required",
        "Mail server required",
        "Orbit Cloud emails the person about this change. Save a mail server in Admin → Settings first.",
        instance,
        request_id,
    ))
}

/// Self-hosted returns the link (201); Orbit Cloud emails it to the account instead and returns where (202).
#[derive(Serialize, ToSchema)]
struct RecoveryLink {
    #[serde(skip_serializing_if = "Option::is_none")]
    url: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    sent_to: Option<String>,
    #[schema(value_type = String, format = DateTime)]
    expires_at: TimestampMillis,
}

/// A one-time password recovery link for another account. It lasts 30 minutes, the same as `orbit recovery-link`.
/// On Orbit Cloud the admin never sees it: it is emailed to the account (409 `smtp_required` without a mail server).
#[utoipa::path(post, path = "/api/v1/admin/users/{user_id}/recovery-link", params(("user_id" = String, Path)), responses((status = 201, body = RecoveryLink), (status = 202, body = RecoveryLink), (status = 409, description = "smtp_required", body = ProblemBody, content_type = "application/problem+json")))]
async fn create_recovery_link(
    State(state): State<WorkspaceState>,
    Path(user_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<(StatusCode, Json<RecoveryLink>), ApiError> {
    const LIFETIME_MILLIS: i64 = 30 * 60 * 1_000;
    let instance = format!("/api/v1/admin/users/{user_id}/recovery-link");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let user_id = parse_id(&user_id, &instance, request_id.as_ref())?;
    let notice = account_notice(&state, session.user.id, &instance, request_id.as_ref()).await?;
    let token = orbit_platform::generate_opaque_token();
    let expires_at =
        TimestampMillis::from_millis(TimestampMillis::now().as_millis() + LIFETIME_MILLIS);
    let email = state
        .identity
        .issue_recovery_token_as_admin(
            session.user.id,
            user_id,
            &token,
            expires_at,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map_err(|error| admin_account_problem(error, &instance, request_id.as_ref()))?;
    let url = format!("{}/recovery?token={token}", state.public_origin);
    Ok(match notice {
        AccountNotice::Cloud(mailer) => {
            mailer.send_later(mail::templates::admin_recovery(&email, &url));
            (
                StatusCode::ACCEPTED,
                Json(RecoveryLink {
                    url: None,
                    sent_to: Some(email),
                    expires_at,
                }),
            )
        }
        AccountNotice::SelfHosted(_) => (
            StatusCode::CREATED,
            Json(RecoveryLink {
                url: Some(url),
                sent_to: None,
                expires_at,
            }),
        ),
    })
}

/// Turns another account's two-factor sign-in off, for a user who lost the authenticator app and the recovery codes.
/// Orbit Cloud emails the person a notice (409 `smtp_required` without a mail server).
#[utoipa::path(post, path = "/api/v1/admin/users/{user_id}/two-factor/reset", params(("user_id" = String, Path)), responses((status = 204), (status = 409, description = "smtp_required", body = ProblemBody, content_type = "application/problem+json")))]
async fn reset_two_factor(
    State(state): State<WorkspaceState>,
    Path(user_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/admin/users/{user_id}/two-factor/reset");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let user_id = parse_id(&user_id, &instance, request_id.as_ref())?;
    let notice = account_notice(&state, session.user.id, &instance, request_id.as_ref()).await?;
    let email = state
        .identity
        .reset_two_factor_as_admin(
            session.user.id,
            user_id,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map_err(|error| admin_account_problem(error, &instance, request_id.as_ref()))?;
    if let AccountNotice::Cloud(mailer) = notice {
        mailer.send_later(mail::templates::two_factor_reset(&email));
    }
    Ok(StatusCode::NO_CONTENT)
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct AdminEmailBody {
    /// The new address.
    email: String,
}

/// Changes an account's email at once, verified, with no confirmation email: for instances without a mail server.
/// The account is signed out everywhere (an admin who changes their own email keeps this session). With a mail
/// server, the old address gets a notice. Orbit Cloud needs one (409 `smtp_required`) and also tells the new address.
#[utoipa::path(put, path = "/api/v1/admin/users/{user_id}/email", params(("user_id" = String, Path)), request_body = AdminEmailBody, responses((status = 204), (status = 409, description = "smtp_required", body = ProblemBody, content_type = "application/problem+json")))]
async fn change_user_email(
    State(state): State<WorkspaceState>,
    Path(user_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<AdminEmailBody>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/admin/users/{user_id}/email");
    let rid = request_id.as_ref();
    let session = authenticate(&state, &headers, &instance, rid).await?;
    let user_id = parse_id(&user_id, &instance, rid)?;
    let notice = account_notice(&state, session.user.id, &instance, rid).await?;
    let email = body.email.trim();
    if !mail::valid_address(email) {
        return Err(ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_email",
            "Invalid email",
            "Enter a valid email address.",
            &instance,
            rid,
        ));
    }
    let changed = state
        .identity
        .change_email_as_admin(
            session.user.id,
            user_id,
            email,
            (session.user.id == user_id).then_some(session.id),
            request_id_value(rid),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| admin_account_problem(error, &instance, rid))?;
    let old_address_notice = mail::templates::email_changed(&changed.old_email, &changed.new_email);
    match notice {
        AccountNotice::Cloud(mailer) => {
            mailer.send_later(old_address_notice);
            mailer.send_later(mail::templates::email_set_by_admin(&changed.new_email));
        }
        AccountNotice::SelfHosted(Some(mailer)) => mailer.send_later(old_address_notice),
        AccountNotice::SelfHosted(None) => {}
    }
    Ok(StatusCode::NO_CONTENT)
}

fn email_not_configured(instance: &str, request_id: Option<&Extension<RequestId>>) -> ApiError {
    ApiError::new(
        StatusCode::CONFLICT,
        "email_not_configured",
        "Email not configured",
        "Save a mail server in Admin → Settings first.",
        instance,
        request_id,
    )
}

fn email_failed(
    error: &mail::MailError,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    tracing::warn!(%error, "email could not be sent");
    // The SMTP server's own text stays in the log.
    let cause = match error {
        mail::MailError::Smtp(_) => "the SMTP connection or delivery failed".to_owned(),
        mail::MailError::Address(_) => "an email address is invalid".to_owned(),
        error => error.to_string(),
    };
    ApiError::new(
        StatusCode::BAD_GATEWAY,
        "email_failed",
        "Email failed",
        format!("The email could not be sent: {cause}"),
        instance,
        request_id,
    )
}

fn internal(instance: &str, request_id: Option<&Extension<RequestId>>) -> ApiError {
    ApiError::new(
        StatusCode::INTERNAL_SERVER_ERROR,
        "internal_error",
        "Internal server error",
        "An unexpected error occurred. Use the request ID when contacting support.",
        instance,
        request_id,
    )
}

#[derive(Serialize, ToSchema)]
struct SmtpView {
    host: String,
    port: u16,
    security: SmtpSecurity,
    username: Option<String>,
    /// A password is saved. The password itself is never returned.
    password_set: bool,
    from_address: String,
    from_name: Option<String>,
}

/// The saved bucket. The secret key is never returned.
#[derive(Serialize, ToSchema)]
struct S3View {
    endpoint: String,
    region: String,
    bucket: String,
    /// Key prefix in the bucket; empty for the bucket root.
    prefix: String,
    access_key_id: String,
    path_style: bool,
}

#[derive(Serialize, ToSchema)]
struct StorageView {
    /// `null` until a bucket is saved.
    s3: Option<S3View>,
    /// New attachment files go to the bucket; existing ones move there in the background.
    attachments_in_s3: bool,
    /// New backups are uploaded to the bucket instead of kept on this server.
    backups_in_s3: bool,
    backup_schedule: BackupSchedule,
    /// Days a deleted or replaced attachment file stays in S3, so restoring an older backup still finds it.
    s3_keep_deleted_days: u32,
    /// Orbit has not counted the files to move since the switch changed yet; `files_to_move` is 0 until it has.
    checking: bool,
    /// Attachment files still waiting to move between this server's disk and the bucket.
    files_to_move: u64,
    /// Why moving files stopped last time. Orbit retries every ten minutes.
    move_error: Option<String>,
    /// The last run of "Compress images"; `null` when this server cannot compress.
    image_compression: Option<CompressionStatus>,
}

#[derive(Serialize, ToSchema)]
struct InstanceSettingsView {
    registration_open: bool,
    /// A first OpenID Connect sign-in creates an account, also when registration is closed. No effect without an
    /// OpenID Connect provider.
    oidc_provision: bool,
    /// Registration can open: a mail server or (not on Orbit Cloud) a sign-in provider confirms new emails.
    registration_ready: bool,
    /// `null` until a mail server is saved.
    smtp: Option<SmtpView>,
    storage: StorageView,
    limits: LimitsView,
    mail: InstanceMailView,
    /// The OAuth clients of the sign-in providers that are on: Google and GitHub saved here or set by the
    /// environment, and OpenID Connect from `ORBIT_OIDC_*`. A provider that is not listed is off.
    sign_in_providers: Vec<SignInProviderView>,
    /// Which URLs workspace admins may use for custom pages: `ORBIT_FRAME_ORIGINS`, or else the saved policy.
    custom_pages: crate::frame_origins::CustomPagePolicy,
    /// The settings that `ORBIT_*` environment variables set. They replace the saved values, and changing them
    /// here gives 409 `set_by_environment`.
    environment: EnvironmentView,
}

/// `true` for each setting that an environment variable sets.
#[derive(Serialize, ToSchema)]
struct EnvironmentView {
    /// `ORBIT_OPEN_REGISTRATION`.
    registration_open: bool,
    /// `ORBIT_OIDC_PROVISION`.
    oidc_provision: bool,
    /// `ORBIT_FRAME_ORIGINS`.
    frame_origins: bool,
    /// `ORBIT_SMTP_*`.
    smtp: bool,
    /// `ORBIT_S3_*`: the bucket.
    s3: bool,
    /// `ORBIT_S3_ATTACHMENTS`.
    attachments_in_s3: bool,
    /// `ORBIT_S3_BACKUPS`.
    backups_in_s3: bool,
    /// `ORBIT_AUTOMATIC_BACKUPS`.
    backup_schedule: bool,
    /// `ORBIT_S3_KEEP_DELETED_DAYS`.
    s3_keep_deleted_days: bool,
    /// `ORBIT_IMAGE_PROXY_FETCHES`.
    image_proxy_fetches: bool,
    /// `ORBIT_GOOGLE_*`, `ORBIT_GITHUB_*`, `ORBIT_OIDC_*`.
    sign_in_providers: Vec<Provider>,
}

impl From<&EnvironmentSettings> for EnvironmentView {
    fn from(environment: &EnvironmentSettings) -> Self {
        Self {
            registration_open: environment.registration_open.is_some(),
            oidc_provision: environment.oidc_provision.is_some(),
            frame_origins: environment.frame_policy.is_some(),
            smtp: environment.smtp.is_some(),
            s3: environment.s3.is_some(),
            attachments_in_s3: environment.attachments_in_s3.is_some(),
            backups_in_s3: environment.backups_in_s3.is_some(),
            backup_schedule: environment.backup_schedule.is_some(),
            s3_keep_deleted_days: environment.s3_keep_deleted_days.is_some(),
            image_proxy_fetches: environment.image_proxy_fetches.is_some(),
            sign_in_providers: environment
                .sign_in_providers
                .iter()
                .map(|saved| saved.provider)
                .collect(),
        }
    }
}

/// 409 `set_by_environment`: `variables` set the setting, so only the server's environment can change it.
fn set_by_environment(
    variables: &str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    ApiError::new(
        StatusCode::CONFLICT,
        "set_by_environment",
        "Set by the environment",
        format!(
            "{variables} sets this on the server. Change the environment variable and restart Orbit."
        ),
        instance,
        request_id,
    )
}

/// Mail on this installation; the health card is `GET /api/v1/admin/mail`.
#[derive(Serialize, ToSchema)]
struct InstanceMailView {
    /// Mail is on for this installation (`PUT /api/v1/admin/mail`). Off: the mail app is hidden and
    /// the workspace mail API refuses with `mail_disabled`.
    mail_enabled: bool,
}

#[derive(Serialize, ToSchema)]
struct SignInProviderView {
    provider: Provider,
    client_id: String,
    /// The OpenID Connect issuer; `null` for Google and GitHub.
    issuer: Option<String>,
    /// The name on the OpenID Connect sign-in button ("Continue with {display_name}"); `null` for Google and GitHub.
    display_name: Option<String>,
    /// A client secret is saved. The secret itself is never returned.
    secret_set: bool,
    /// The redirect URI to register at the provider.
    callback_url: String,
}

/// Limits for a shared installation. `null` is unlimited.
#[derive(Serialize, ToSchema)]
struct LimitsView {
    /// Workspaces (not in the trash) one account may own. Instance admins are not limited.
    max_owned_workspaces: Option<u32>,
    /// Bytes of files one workspace may store: attachments, page and chat files, emoji and stickers. A file is
    /// counted once per workspace, however often it is attached.
    workspace_storage_quota_bytes: Option<u64>,
    /// Outside images (mail, messages, pages, link cards) that one server loads at once through Orbit; more wait.
    /// One user has at most 6 of them.
    image_proxy_fetches: u32,
    /// The most characters a new or edited chat message can have. Existing messages keep their text.
    chat_message_max_chars: u32,
}

impl From<InstanceLimits> for LimitsView {
    fn from(limits: InstanceLimits) -> Self {
        Self {
            max_owned_workspaces: limits.max_owned_workspaces,
            workspace_storage_quota_bytes: limits.workspace_storage_quota_bytes,
            image_proxy_fetches: limits.image_proxy_fetches,
            chat_message_max_chars: limits.chat_message_max_chars,
        }
    }
}

/// New limits for a shared installation. `null` or 0 is unlimited.
#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct LimitsBody {
    /// Workspaces (not in the trash) one account may own. Instance admins are not limited.
    max_owned_workspaces: Option<u32>,
    /// Bytes of files one workspace may store.
    workspace_storage_quota_bytes: Option<u64>,
    /// The most characters a new or edited chat message can have: 100–40000. Omitted: unchanged.
    /// A lower limit does not change existing messages; it applies when one is edited.
    #[serde(default)]
    #[schema(required = false)]
    chat_message_max_chars: Option<u32>,
    /// Outside images (1–256) that one server loads at once. Omitted: unchanged.
    #[serde(default)]
    #[schema(required = false)]
    image_proxy_fetches: Option<u32>,
}

async fn settings_view(
    state: &WorkspaceState,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<Json<InstanceSettingsView>, ApiError> {
    let repository = InstanceSettingsRepository::new(state.identity.database().clone());
    let settings = repository
        .get()
        .await
        .map_err(|error| internal(instance, request_id).cause(error))?;
    let storage = repository
        .storage()
        .await
        .map_err(|error| internal(instance, request_id).cause(error))?;
    let limits = repository
        .limits()
        .await
        .map_err(|error| internal(instance, request_id).cause(error))?;
    let mail_enabled = repository
        .mail_enabled()
        .await
        .map_err(|error| internal(instance, request_id).cause(error))?;
    let sign_in_providers = repository
        .sign_in_providers()
        .await
        .map_err(|error| internal(instance, request_id).cause(error))?;
    let registration_ready = can_confirm_sign_up(
        state.identity.database(),
        settings.smtp.is_some(),
        !sign_in_providers.is_empty(),
    );
    let sign_in_providers = sign_in_providers
        .into_iter()
        .map(|saved| SignInProviderView {
            provider: saved.provider,
            issuer: saved
                .oidc
                .as_ref()
                .map(|oidc| oidc.issuer.as_str().trim_end_matches('/').to_owned()),
            display_name: saved.oidc.as_ref().map(|oidc| oidc.display_name.clone()),
            client_id: saved.client_id,
            secret_set: !saved.client_secret.is_empty(),
            callback_url: saved.provider.callback_url(&state.public_origin),
        })
        .collect();
    let moving = state
        .object_storage
        .as_ref()
        .map(|(_, store)| store.status());
    let checking = matches!(moving, Some(None));
    let moving = moving.flatten().unwrap_or_default();
    Ok(Json(InstanceSettingsView {
        sign_in_providers,
        environment: EnvironmentView::from(&*EnvironmentSettings::of(state.identity.database())),
        storage: StorageView {
            s3: storage.s3.map(|s3| S3View {
                endpoint: s3.endpoint,
                region: s3.region,
                bucket: s3.bucket,
                prefix: s3.prefix,
                access_key_id: s3.access_key_id,
                path_style: s3.path_style,
            }),
            attachments_in_s3: storage.attachments_in_s3,
            backups_in_s3: storage.backups_in_s3,
            backup_schedule: storage.backup_schedule,
            s3_keep_deleted_days: storage.s3_keep_deleted_days,
            checking,
            files_to_move: u64::try_from(moving.remaining).unwrap_or(u64::MAX),
            move_error: moving.error,
            image_compression: state.image_compressor.as_ref().map(ImageCompressor::status),
        },
        limits: limits.into(),
        mail: InstanceMailView { mail_enabled },
        registration_open: settings.registration_open,
        oidc_provision: settings.oidc_provision,
        custom_pages: match &EnvironmentSettings::of(state.identity.database()).frame_policy {
            Some(policy) => crate::frame_origins::view(policy),
            None => crate::frame_origins::saved(state.identity.database())
                .await
                .map_err(|error| internal(instance, request_id).cause(error))?,
        },
        registration_ready,
        smtp: settings.smtp.map(|smtp| SmtpView {
            host: smtp.host,
            port: smtp.port,
            security: smtp.security,
            username: smtp.username,
            password_set: smtp.password.is_some(),
            from_address: smtp.from_address,
            from_name: smtp.from_name,
        }),
    }))
}

/// Root only.
async fn require_root(
    state: &WorkspaceState,
    headers: &HeaderMap,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<AuthenticatedSession, ApiError> {
    let session = authenticate(state, headers, instance, request_id).await?;
    require_installation_admin(state, session.user.id, instance, request_id).await?;
    Ok(session)
}

#[utoipa::path(get, path = "/api/v1/admin/settings", responses((status = 200, body = InstanceSettingsView)))]
async fn get_instance_settings(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<InstanceSettingsView>, ApiError> {
    let instance = "/api/v1/admin/settings";
    require_root(&state, &headers, instance, request_id.as_ref()).await?;
    settings_view(&state, instance, request_id.as_ref()).await
}

/// The most jobs of one kind that a limit allows.
const MAX_JOB_LIMIT: u32 = 100;

/// How many jobs of one kind may run at once. `null` is no limit.
#[derive(Serialize, ToSchema)]
struct JobLimitView {
    kind: String,
    /// On all servers together.
    concurrency: Option<u32>,
    /// For one workspace while another workspace has a job of the kind waiting.
    workspace_concurrency: Option<u32>,
    default_concurrency: Option<u32>,
    default_workspace_concurrency: Option<u32>,
}

#[derive(Serialize, ToSchema)]
struct JobLimitsView {
    kinds: Vec<JobLimitView>,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct JobLimitBody {
    kind: String,
    /// 1 to 100, or `null` for no limit.
    concurrency: Option<u32>,
    /// 1 to 100, or `null` for no limit.
    workspace_concurrency: Option<u32>,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct JobLimitsBody {
    /// Kinds left out keep their limits.
    kinds: Vec<JobLimitBody>,
}

async fn job_limits_view(
    state: &WorkspaceState,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<Json<JobLimitsView>, ApiError> {
    let kinds = InstanceSettingsRepository::new(state.identity.database().clone())
        .job_limits()
        .await
        .map_err(|error| internal(instance, request_id).cause(error))?;
    Ok(Json(JobLimitsView {
        kinds: kinds
            .into_iter()
            .map(|kind| JobLimitView {
                kind: kind.kind,
                concurrency: kind.limits.concurrency,
                workspace_concurrency: kind.limits.workspace_concurrency,
                default_concurrency: kind.defaults.concurrency,
                default_workspace_concurrency: kind.defaults.workspace_concurrency,
            })
            .collect(),
    }))
}

/// Background job limits of the kinds that customers start (Notion imports).
#[utoipa::path(get, path = "/api/v1/admin/jobs/limits", responses((status = 200, body = JobLimitsView)))]
async fn get_job_limits(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<JobLimitsView>, ApiError> {
    let instance = "/api/v1/admin/jobs/limits";
    require_root(&state, &headers, instance, request_id.as_ref()).await?;
    job_limits_view(&state, instance, request_id.as_ref()).await
}

/// Saves job limits. Every server uses them from its next job claim, without a restart.
#[utoipa::path(put, path = "/api/v1/admin/jobs/limits", request_body = JobLimitsBody, responses((status = 200, body = JobLimitsView)))]
async fn save_job_limits(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<JobLimitsBody>,
) -> Result<Json<JobLimitsView>, ApiError> {
    let instance = "/api/v1/admin/jobs/limits";
    let session = require_root(&state, &headers, instance, request_id.as_ref()).await?;
    let invalid = |detail: String| {
        ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_job_limits",
            "Invalid job limits",
            detail,
            instance,
            request_id.as_ref(),
        )
    };
    let mut limits = Vec::with_capacity(body.kinds.len());
    for item in body.kinds {
        let kind = adjustable_job_kinds()
            .into_iter()
            .find(|kind| kind.name() == item.kind)
            .ok_or_else(|| {
                invalid(format!(
                    "{}: this job kind has no adjustable limits.",
                    item.kind
                ))
            })?;
        for value in [item.concurrency, item.workspace_concurrency]
            .into_iter()
            .flatten()
        {
            if !(1..=MAX_JOB_LIMIT).contains(&value) {
                return Err(invalid(format!(
                    "{}: enter a limit from 1 to {MAX_JOB_LIMIT}, or no limit.",
                    item.kind
                )));
            }
        }
        limits.push((
            kind,
            JobLimits {
                concurrency: item.concurrency,
                workspace_concurrency: item.workspace_concurrency,
            },
        ));
    }
    InstanceSettingsRepository::new(state.identity.database().clone())
        .save_job_limits(
            session.user.id,
            &limits,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?;
    job_limits_view(&state, instance, request_id.as_ref()).await
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct RegistrationBody {
    open: bool,
}

/// Opens or closes registration. Opening needs a saved mail server (409 `email_not_configured`).
#[utoipa::path(put, path = "/api/v1/admin/settings/registration", request_body = RegistrationBody, responses((status = 200, body = InstanceSettingsView)))]
async fn set_registration(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<RegistrationBody>,
) -> Result<Json<InstanceSettingsView>, ApiError> {
    let instance = "/api/v1/admin/settings/registration";
    let session = require_root(&state, &headers, instance, request_id.as_ref()).await?;
    if EnvironmentSettings::of(state.identity.database())
        .registration_open
        .is_some()
    {
        return Err(set_by_environment(
            "ORBIT_OPEN_REGISTRATION",
            instance,
            request_id.as_ref(),
        ));
    }
    InstanceSettingsRepository::new(state.identity.database().clone())
        .set_registration_open(
            session.user.id,
            body.open,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| match error {
            InstanceSettingsError::EmailNotConfigured => {
                email_not_configured(instance, request_id.as_ref())
            }
            InstanceSettingsError::Unavailable(error) => {
                internal(instance, request_id.as_ref()).cause(error)
            }
            error @ (InstanceSettingsError::SmtpRequired
            | InstanceSettingsError::OidcNotConfigured) => {
                internal(instance, request_id.as_ref()).cause(error)
            }
        })?;
    settings_view(&state, instance, request_id.as_ref()).await
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct OidcProvisionBody {
    on: bool,
}

/// Turns on or off that a first OpenID Connect sign-in creates an account, also when registration is closed. Turning
/// it on needs an OpenID Connect provider, saved here or set with `ORBIT_OIDC_*` (409 `oidc_not_configured`).
#[utoipa::path(put, path = "/api/v1/admin/settings/oidc-provision", request_body = OidcProvisionBody, responses((status = 200, body = InstanceSettingsView)))]
async fn set_oidc_provision(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<OidcProvisionBody>,
) -> Result<Json<InstanceSettingsView>, ApiError> {
    let instance = "/api/v1/admin/settings/oidc-provision";
    let session = require_root(&state, &headers, instance, request_id.as_ref()).await?;
    if EnvironmentSettings::of(state.identity.database())
        .oidc_provision
        .is_some()
    {
        return Err(set_by_environment(
            "ORBIT_OIDC_PROVISION",
            instance,
            request_id.as_ref(),
        ));
    }
    InstanceSettingsRepository::new(state.identity.database().clone())
        .set_oidc_provision(
            session.user.id,
            body.on,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| match error {
            InstanceSettingsError::OidcNotConfigured => ApiError::new(
                StatusCode::CONFLICT,
                "oidc_not_configured",
                "OpenID Connect is not set up",
                "Set the ORBIT_OIDC_* environment variables first.",
                instance,
                request_id.as_ref(),
            ),
            InstanceSettingsError::Unavailable(error) => {
                internal(instance, request_id.as_ref()).cause(error)
            }
            error @ (InstanceSettingsError::EmailNotConfigured
            | InstanceSettingsError::SmtpRequired) => {
                internal(instance, request_id.as_ref()).cause(error)
            }
        })?;
    settings_view(&state, instance, request_id.as_ref()).await
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct CustomPagePolicyBody {
    mode: crate::frame_origins::CustomPageMode,
    /// https origins without a path, such as `https://grafana.example.com`, for the `listed` mode. Kept in the other
    /// modes. Not Orbit's own origin.
    #[serde(default)]
    origins: Vec<String>,
}

/// Saves which URLs workspace admins may use for custom pages. Every server uses it at once. A page that the new
/// policy does not allow stays, but the app does not frame it. 422 `invalid_frame_origin` names an entry that is not
/// an https origin.
#[utoipa::path(put, path = "/api/v1/admin/settings/custom-pages", request_body = CustomPagePolicyBody, responses((status = 200, body = InstanceSettingsView)))]
async fn set_custom_page_policy(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<CustomPagePolicyBody>,
) -> Result<Json<InstanceSettingsView>, ApiError> {
    let instance = "/api/v1/admin/settings/custom-pages";
    let session = require_root(&state, &headers, instance, request_id.as_ref()).await?;
    let database = state.identity.database();
    if EnvironmentSettings::of(database).frame_policy.is_some() {
        return Err(set_by_environment(
            "ORBIT_FRAME_ORIGINS",
            instance,
            request_id.as_ref(),
        ));
    }
    let origins = orbit_platform::frame_origin_list(
        body.origins.iter().map(String::as_str),
        &state.public_origin,
    )
    .map_err(|entry| {
        ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_frame_origin",
            "Invalid origin",
            format!(
                "{entry:?} is not allowed. Use https origins without a path, such as https://grafana.example.com, and not Orbit's own address."
            ),
            instance,
            request_id.as_ref(),
        )
    })?;
    InstanceSettingsRepository::new(database.clone())
        .set_custom_page_policy(
            session.user.id,
            &crate::frame_origins::CustomPagePolicy {
                mode: body.mode,
                origins,
            },
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?;
    settings_view(&state, instance, request_id.as_ref()).await
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct SmtpBody {
    host: String,
    port: u16,
    security: SmtpSecurity,
    username: Option<String>,
    /// Absent: keep the saved password. Empty: remove it. Otherwise: the new password.
    password: Option<String>,
    from_address: String,
    from_name: Option<String>,
}

#[utoipa::path(put, path = "/api/v1/admin/settings/smtp", request_body = SmtpBody, responses((status = 200, body = InstanceSettingsView)))]
async fn save_smtp(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<SmtpBody>,
) -> Result<Json<InstanceSettingsView>, ApiError> {
    let instance = "/api/v1/admin/settings/smtp";
    let session = require_root(&state, &headers, instance, request_id.as_ref()).await?;
    if EnvironmentSettings::of(state.identity.database())
        .smtp
        .is_some()
    {
        return Err(set_by_environment(
            "ORBIT_SMTP_*",
            instance,
            request_id.as_ref(),
        ));
    }
    let invalid = |field: &str, detail: &str| {
        ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_smtp_settings",
            "Invalid mail settings",
            format!("{field}: {detail}"),
            instance,
            request_id.as_ref(),
        )
    };
    let host = body.host.trim().to_owned();
    if host.is_empty() || host.len() > 253 || host.contains(char::is_whitespace) {
        return Err(invalid("host", "enter the mail server's host name."));
    }
    if body.port == 0 {
        return Err(invalid("port", "enter a port from 1 to 65535."));
    }
    let from_address = body.from_address.trim().to_owned();
    if !mail::valid_address(&from_address) {
        return Err(invalid("from_address", "enter one email address."));
    }
    let optional = |value: Option<String>| {
        value
            .map(|value| value.trim().to_owned())
            .filter(|value| !value.is_empty())
    };
    let username = optional(body.username);
    let from_name = optional(body.from_name);
    if from_name
        .as_ref()
        .is_some_and(|name| name.chars().count() > 120)
    {
        return Err(invalid("from_name", "use at most 120 characters."));
    }
    let password = match body.password {
        None => PasswordChange::Keep,
        Some(password) if password.is_empty() => PasswordChange::Clear,
        Some(password) => {
            let key = state
                .mailer
                .as_ref()
                .and_then(Mailer::app_key)
                .ok_or_else(|| {
                    ApiError::new(
                        StatusCode::SERVICE_UNAVAILABLE,
                        "app_key_missing",
                        "App key missing",
                        "The server has no app key to encrypt the password with.",
                        instance,
                        request_id.as_ref(),
                    )
                })?;
            PasswordChange::Set(crate::secret_box::encrypt_secret(key, &password).map_err(
                |()| internal(instance, request_id.as_ref()).cause("could not encrypt the secret"),
            )?)
        }
    };
    InstanceSettingsRepository::new(state.identity.database().clone())
        .save_smtp(
            session.user.id,
            SmtpSettings {
                host,
                port: body.port,
                security: body.security,
                username,
                password: None,
                from_address,
                from_name,
            },
            password,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?;
    settings_view(&state, instance, request_id.as_ref()).await
}

/// Removes the mail server. Registration closes with it. Orbit Cloud refuses (409 `smtp_required`).
#[utoipa::path(delete, path = "/api/v1/admin/settings/smtp", responses((status = 200, body = InstanceSettingsView), (status = 409, description = "smtp_required", body = ProblemBody, content_type = "application/problem+json")))]
async fn remove_smtp(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<InstanceSettingsView>, ApiError> {
    let instance = "/api/v1/admin/settings/smtp";
    let session = require_root(&state, &headers, instance, request_id.as_ref()).await?;
    if EnvironmentSettings::of(state.identity.database())
        .smtp
        .is_some()
    {
        return Err(set_by_environment(
            "ORBIT_SMTP_*",
            instance,
            request_id.as_ref(),
        ));
    }
    InstanceSettingsRepository::new(state.identity.database().clone())
        .clear_smtp(
            session.user.id,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| match error {
            InstanceSettingsError::SmtpRequired => ApiError::new(
                StatusCode::CONFLICT,
                "smtp_required",
                "Mail server required",
                "Orbit Cloud needs a mail server. Save a different one instead.",
                instance,
                request_id.as_ref(),
            ),
            InstanceSettingsError::Unavailable(error) => {
                internal(instance, request_id.as_ref()).cause(error)
            }
            error @ (InstanceSettingsError::EmailNotConfigured
            | InstanceSettingsError::OidcNotConfigured) => {
                internal(instance, request_id.as_ref()).cause(error)
            }
        })?;
    settings_view(&state, instance, request_id.as_ref()).await
}

/// Sends a test email to the root user's own address with the saved settings and waits for the mail server.
#[utoipa::path(post, path = "/api/v1/admin/settings/smtp/test", responses((status = 204)))]
async fn send_test_email(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = "/api/v1/admin/settings/smtp/test";
    let session = require_root(&state, &headers, instance, request_id.as_ref()).await?;
    let mailer = state
        .enabled_mailer()
        .await
        .ok_or_else(|| email_not_configured(instance, request_id.as_ref()))?;
    mailer
        .send(mail::templates::test(&session.user.email))
        .await
        .map_err(|error| email_failed(&error, instance, request_id.as_ref()))?;
    Ok(StatusCode::NO_CONTENT)
}

fn storage_unreachable(
    error: orbit_platform::S3Error,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    tracing::warn!(%error, "bucket check failed");
    ApiError::new(
        StatusCode::BAD_GATEWAY,
        "storage_unreachable",
        "Storage unreachable",
        format!("Orbit could not use the bucket: {}", error.summary()),
        instance,
        request_id,
    )
}

fn storage_in_use(
    detail: &'static str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    ApiError::new(
        StatusCode::CONFLICT,
        "storage_in_use",
        "Storage in use",
        detail,
        instance,
        request_id,
    )
}

fn app_key_missing(instance: &str, request_id: Option<&Extension<RequestId>>) -> ApiError {
    ApiError::new(
        StatusCode::SERVICE_UNAVAILABLE,
        "app_key_missing",
        "App key missing",
        "The server has no app key to encrypt the secret with.",
        instance,
        request_id,
    )
}

/// Makes the running server use the saved storage settings.
async fn reload_storage(
    state: &WorkspaceState,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<(), ApiError> {
    let Some((storage, _)) = &state.object_storage else {
        return Ok(());
    };
    let database = state.identity.database();
    let settings = crate::object_storage::load_saved(database)
        .await
        .map_err(|error| internal(instance, request_id).cause(error))?;
    crate::object_storage::apply_and_keep(
        database,
        storage,
        &settings,
        state.mailer.as_ref().and_then(Mailer::app_key),
    )
    .map_err(|error| internal(instance, request_id).cause(error))?;
    // The other servers of the database use them too.
    crate::cluster::Cluster::of(database).send(crate::cluster::Message::StorageChanged);
    Ok(())
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct SignInProviderBody {
    /// The OAuth client ID from Google Cloud, the GitHub OAuth App or the OpenID Connect provider.
    client_id: String,
    /// Absent or empty: keep the saved secret. Required the first time.
    client_secret: Option<String>,
    /// OpenID Connect only, and required there: the `issuer` of the provider's
    /// `{issuer}/.well-known/openid-configuration`, an http(s) URL without query or fragment.
    issuer: Option<String>,
    /// OpenID Connect only: the name on the sign-in button, at most 50 characters. Absent or empty: "SSO".
    display_name: Option<String>,
}

fn invalid_sign_in_provider(
    detail: &'static str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    ApiError::new(
        StatusCode::UNPROCESSABLE_ENTITY,
        "invalid_sign_in_provider",
        "Invalid sign-in provider",
        detail,
        instance,
        request_id,
    )
}

fn sign_in_provider_not_found(
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    ApiError::new(
        StatusCode::NOT_FOUND,
        "provider_not_found",
        "Unknown provider",
        "Orbit can sign in with google, github or oidc.",
        instance,
        request_id,
    )
}

/// 409 `set_by_environment` for a provider the environment sets.
fn only_saved_here(
    database: &orbit_platform::Database,
    provider: Provider,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<(), ApiError> {
    let variables = match provider {
        Provider::Google => "ORBIT_GOOGLE_CLIENT_ID",
        Provider::Github => "ORBIT_GITHUB_CLIENT_ID",
        Provider::Oidc => "ORBIT_OIDC_ISSUER",
    };
    if EnvironmentSettings::of(database)
        .sign_in_provider(provider)
        .is_some()
    {
        return Err(set_by_environment(variables, instance, request_id));
    }
    Ok(())
}

/// Saves the OAuth client of a sign-in provider; the sign-in pages offer it from then on. The secret is encrypted
/// under the app key.
#[utoipa::path(put, path = "/api/v1/admin/settings/sign-in-providers/{provider}", params(("provider" = Provider, Path)), request_body = SignInProviderBody, responses((status = 200, body = InstanceSettingsView)))]
async fn save_sign_in_provider(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    Path(provider): Path<String>,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<SignInProviderBody>,
) -> Result<Json<InstanceSettingsView>, ApiError> {
    let instance = "/api/v1/admin/settings/sign-in-providers/{provider}";
    let rid = request_id.as_ref();
    let session = require_root(&state, &headers, instance, rid).await?;
    let provider =
        Provider::parse(&provider).ok_or_else(|| sign_in_provider_not_found(instance, rid))?;
    only_saved_here(state.identity.database(), provider, instance, rid)?;
    let client_id = body.client_id.trim();
    if client_id.is_empty() || client_id.len() > 256 {
        return Err(invalid_sign_in_provider(
            "client_id: enter the client ID (at most 256 characters).",
            instance,
            rid,
        ));
    }
    let oidc = match provider {
        Provider::Oidc => {
            let issuer = body
                .issuer
                .as_deref()
                .and_then(orbit_platform::oidc_issuer)
                .and_then(|issuer| url::Url::parse(&issuer).ok())
                .ok_or_else(|| {
                    invalid_sign_in_provider(
                        "issuer: enter the issuer URL (http or https, without query or fragment, at most 255 characters).",
                        instance,
                        rid,
                    )
                })?;
            let display_name = orbit_platform::oidc_display_name(body.display_name.as_deref())
                .ok_or_else(|| {
                    invalid_sign_in_provider("display_name: at most 50 characters.", instance, rid)
                })?;
            Some(OidcSettings {
                issuer,
                display_name,
            })
        }
        Provider::Google | Provider::Github => {
            if body.issuer.is_some() || body.display_name.is_some() {
                return Err(invalid_sign_in_provider(
                    "issuer and display_name are for OpenID Connect only.",
                    instance,
                    rid,
                ));
            }
            None
        }
    };
    let key = state
        .mailer
        .as_ref()
        .and_then(Mailer::app_key)
        .ok_or_else(|| app_key_missing(instance, rid))?;
    let secret = body
        .client_secret
        .map(|secret| secret.trim().to_owned())
        .filter(|secret| !secret.is_empty());
    if secret.as_ref().is_some_and(|secret| secret.len() > 512) {
        return Err(invalid_sign_in_provider(
            "client_secret: at most 512 characters.",
            instance,
            rid,
        ));
    }
    let encrypted = secret
        .map(|secret| crate::secret_box::encrypt_secret(key, &secret))
        .transpose()
        .map_err(|()| internal(instance, rid).cause("could not encrypt the secret"))?;
    InstanceSettingsRepository::new(state.identity.database().clone())
        .save_sign_in_provider(
            session.user.id,
            provider,
            client_id,
            encrypted,
            oidc.as_ref(),
            request_id_value(rid),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| match error {
            SaveSignInProviderError::SecretRequired => {
                invalid_sign_in_provider("client_secret: enter the client secret.", instance, rid)
            }
            SaveSignInProviderError::Database(error) => internal(instance, rid).cause(error),
        })?;
    settings_view(&state, instance, rid).await
}

/// Stops offering a sign-in provider. Accounts keep their connections, so saving it again restores them.
#[utoipa::path(delete, path = "/api/v1/admin/settings/sign-in-providers/{provider}", params(("provider" = Provider, Path)), responses((status = 200, body = InstanceSettingsView)))]
async fn remove_sign_in_provider(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    Path(provider): Path<String>,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<InstanceSettingsView>, ApiError> {
    let instance = "/api/v1/admin/settings/sign-in-providers/{provider}";
    let rid = request_id.as_ref();
    let session = require_root(&state, &headers, instance, rid).await?;
    let provider =
        Provider::parse(&provider).ok_or_else(|| sign_in_provider_not_found(instance, rid))?;
    only_saved_here(state.identity.database(), provider, instance, rid)?;
    InstanceSettingsRepository::new(state.identity.database().clone())
        .remove_sign_in_provider(
            session.user.id,
            provider,
            request_id_value(rid),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| internal(instance, rid).cause(error))?;
    settings_view(&state, instance, rid).await
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct S3Body {
    /// `https://s3.eu-central-1.amazonaws.com`, `https://<account>.r2.cloudflarestorage.com`, `http://minio:9000`.
    endpoint: String,
    /// Empty: `us-east-1`.
    region: Option<String>,
    bucket: String,
    /// Key prefix in the bucket, for example `orbit`. Empty: the bucket root.
    prefix: Option<String>,
    access_key_id: String,
    /// Absent or empty: keep the saved secret key.
    secret_access_key: Option<String>,
    /// `endpoint/bucket/key` URLs (MinIO and most self-hosted servers) instead of `bucket.endpoint/key`.
    #[serde(default)]
    path_style: bool,
}

fn invalid_storage(
    field: &str,
    detail: &str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    ApiError::new(
        StatusCode::UNPROCESSABLE_ENTITY,
        "invalid_storage_settings",
        "Invalid storage settings",
        format!("{field}: {detail}"),
        instance,
        request_id,
    )
}

/// The checked fields of an [`S3Body`], without the secret key.
struct S3Location {
    endpoint: String,
    region: String,
    bucket: String,
    prefix: String,
    access_key_id: String,
    path_style: bool,
}

impl S3Location {
    /// `secret_access_key` is encrypted under the app key.
    fn with_secret(self, secret_access_key: Vec<u8>) -> S3Settings {
        S3Settings {
            endpoint: self.endpoint,
            region: self.region,
            bucket: self.bucket,
            prefix: self.prefix,
            access_key_id: self.access_key_id,
            secret_access_key,
            path_style: self.path_style,
        }
    }
}

fn validated_s3(
    body: &S3Body,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<S3Location, ApiError> {
    let invalid = |field: &str, detail: &str| invalid_storage(field, detail, instance, request_id);
    let endpoint = body.endpoint.trim().trim_end_matches('/').to_owned();
    if !(endpoint.starts_with("https://") || endpoint.starts_with("http://"))
        || endpoint.len() > 2048
    {
        return Err(invalid(
            "endpoint",
            "enter the http(s) URL of the S3 server.",
        ));
    }
    let bucket = body.bucket.trim().to_owned();
    if bucket.len() < 3 || bucket.len() > 63 {
        return Err(invalid(
            "bucket",
            "enter a bucket name of 3 to 63 characters.",
        ));
    }
    let region = body
        .region
        .as_deref()
        .map(|region| region.trim().to_owned())
        .filter(|region| !region.is_empty())
        .unwrap_or_else(|| "us-east-1".to_owned());
    if region.len() > 64 {
        return Err(invalid("region", "use at most 64 characters."));
    }
    let prefix = body
        .prefix
        .as_deref()
        .unwrap_or_default()
        .trim()
        .trim_matches('/')
        .to_owned();
    if prefix.len() > 512
        || !prefix
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_' | '.' | '/'))
        || prefix.split('/').any(|part| part == "." || part == "..")
    {
        return Err(invalid(
            "prefix",
            "use letters, digits, '-', '_', '.' and '/' (at most 512).",
        ));
    }
    let access_key_id = body.access_key_id.trim().to_owned();
    if access_key_id.is_empty() || access_key_id.len() > 256 {
        return Err(invalid("access_key_id", "enter the access key."));
    }
    Ok(S3Location {
        endpoint,
        region,
        bucket,
        prefix,
        access_key_id,
        path_style: body.path_style,
    })
}

/// Saves the bucket after writing, reading and deleting a test object in it (502 `storage_unreachable` when that
/// fails). Moving to another bucket or prefix needs the attachment files back on this server first.
#[utoipa::path(put, path = "/api/v1/admin/settings/s3", request_body = S3Body, responses((status = 200, body = InstanceSettingsView)))]
async fn save_s3(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<S3Body>,
) -> Result<Json<InstanceSettingsView>, ApiError> {
    let instance = "/api/v1/admin/settings/s3";
    let session = require_root(&state, &headers, instance, request_id.as_ref()).await?;
    if EnvironmentSettings::of(state.identity.database())
        .s3
        .is_some()
    {
        return Err(set_by_environment(
            "ORBIT_S3_*",
            instance,
            request_id.as_ref(),
        ));
    }
    let invalid =
        |field: &str, detail: &str| invalid_storage(field, detail, instance, request_id.as_ref());
    let location = validated_s3(&body, instance, request_id.as_ref())?;
    let key = state
        .mailer
        .as_ref()
        .and_then(Mailer::app_key)
        .ok_or_else(|| app_key_missing(instance, request_id.as_ref()))?;
    let repository = InstanceSettingsRepository::new(state.identity.database().clone());
    let saved = repository
        .storage()
        .await
        .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?;
    let secret = match body.secret_access_key.filter(|secret| !secret.is_empty()) {
        Some(secret) => secret,
        None => saved
            .s3
            .as_ref()
            .and_then(|s3| crate::secret_box::decrypt_secret(key, &s3.secret_access_key).ok())
            .ok_or_else(|| invalid("secret_access_key", "enter the secret key."))?,
    };
    let s3 = location.with_secret(crate::secret_box::encrypt_secret(key, &secret).map_err(
        |()| internal(instance, request_id.as_ref()).cause("could not encrypt the secret"),
    )?);
    let workspaces = WorkspaceStorageRepository::new(state.identity.database().clone())
        .all()
        .await
        .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?;
    if let Some(workspace) = workspaces
        .iter()
        .find(|workspace| crate::object_storage::overlap(&workspace.s3, &s3))
    {
        return Err(invalid(
            "prefix",
            &format!(
                "workspace {} keeps its files in this bucket under this prefix, or a prefix inside or around \
                 it; use another bucket or prefix.",
                workspace.workspace_id
            ),
        ));
    }
    if let Some(old) = &saved.s3 {
        let moved =
            (&old.endpoint, &old.bucket, &old.prefix) != (&s3.endpoint, &s3.bucket, &s3.prefix);
        if moved {
            let in_use = saved.attachments_in_s3
                || crate::object_storage::saved_bucket(old, Some(key), Owner::Installation)
                    .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?
                    .any("blobs/")
                    .await
                    .map_err(|error| storage_unreachable(error, instance, request_id.as_ref()))?;
            if in_use {
                return Err(storage_in_use(
                    "Attachment files are in the saved bucket. Turn off S3 for attachments and wait until \
                     no files are left to move before you change the endpoint, bucket or prefix.",
                    instance,
                    request_id.as_ref(),
                ));
            }
        }
    }
    crate::object_storage::bucket(&s3, secret, Owner::Installation)
        .map_err(|error| invalid("endpoint", &error))?
        .probe()
        .await
        .map_err(|error| storage_unreachable(error, instance, request_id.as_ref()))?;
    repository
        .save_s3(
            session.user.id,
            &s3,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?;
    reload_storage(&state, instance, request_id.as_ref()).await?;
    settings_view(&state, instance, request_id.as_ref()).await
}

/// Removes the bucket. Refused (409 `storage_in_use`) while attachments use it or files in it still wait to move
/// back to this server. Backups already in the bucket stay there.
#[utoipa::path(delete, path = "/api/v1/admin/settings/s3", responses((status = 200, body = InstanceSettingsView)))]
async fn remove_s3(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<InstanceSettingsView>, ApiError> {
    let instance = "/api/v1/admin/settings/s3";
    let session = require_root(&state, &headers, instance, request_id.as_ref()).await?;
    if EnvironmentSettings::of(state.identity.database())
        .s3
        .is_some()
    {
        return Err(set_by_environment(
            "ORBIT_S3_*",
            instance,
            request_id.as_ref(),
        ));
    }
    let repository = InstanceSettingsRepository::new(state.identity.database().clone());
    let saved = repository
        .storage()
        .await
        .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?;
    if let Some(s3) = &saved.s3 {
        if saved.attachments_in_s3 {
            return Err(storage_in_use(
                "Attachments use the bucket. Turn off S3 for attachments first.",
                instance,
                request_id.as_ref(),
            ));
        }
        let app_key = state.mailer.as_ref().and_then(Mailer::app_key);
        let files_left = crate::object_storage::saved_bucket(s3, app_key, Owner::Installation)
            .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?
            .any("blobs/")
            .await
            .map_err(|error| storage_unreachable(error, instance, request_id.as_ref()))?;
        if files_left {
            return Err(storage_in_use(
                "Attachment files are still moving back to this server. Try again when none are left.",
                instance,
                request_id.as_ref(),
            ));
        }
    }
    repository
        .clear_s3(
            session.user.id,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?;
    reload_storage(&state, instance, request_id.as_ref()).await?;
    settings_view(&state, instance, request_id.as_ref()).await
}

/// The S3 bucket that a workspace connected for its own files.
#[derive(Serialize, ToSchema)]
struct WorkspaceBucketView {
    /// `null` while the workspace uses the installation's storage.
    s3: Option<S3View>,
    /// The bucket was removed: its files move back to the installation's storage, then it disappears.
    removing: bool,
    /// Orbit has not counted the files to move since the bucket was saved or removed yet; `files_to_move` is 0
    /// until it has.
    checking: bool,
    /// The workspace's files still waiting to move into the bucket (or back out of it): existing files on this
    /// server and in the installation's bucket move in the background.
    files_to_move: u64,
    /// Why moving files stopped last time. Orbit retries every ten minutes.
    move_error: Option<String>,
}

fn workspace_storage_problem(
    error: WorkspaceStorageError,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    match error {
        WorkspaceStorageError::NotFound => {
            workspace_problem(WorkspaceError::NotFound, instance, request_id)
        }
        WorkspaceStorageError::Forbidden => {
            workspace_problem(WorkspaceError::Forbidden, instance, request_id)
        }
        WorkspaceStorageError::Database(error) => internal(instance, request_id).cause(error),
    }
}

async fn workspace_bucket_view(
    state: &WorkspaceState,
    workspace_id: Id,
    user_id: Id,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<Json<WorkspaceBucketView>, ApiError> {
    let saved = WorkspaceStorageRepository::new(state.identity.database().clone())
        .get(workspace_id, user_id)
        .await
        .map_err(|error| workspace_storage_problem(error, instance, request_id))?;
    let moving = state
        .object_storage
        .as_ref()
        .and_then(|(_, store)| store.workspace_status(&workspace_id.to_string()));
    let checking = saved.is_some() && moving.is_none();
    let moving = moving.unwrap_or_default();
    Ok(Json(WorkspaceBucketView {
        checking,
        removing: saved.as_ref().is_some_and(|saved| !saved.active),
        s3: saved.map(|saved| S3View {
            endpoint: saved.s3.endpoint,
            region: saved.s3.region,
            bucket: saved.s3.bucket,
            prefix: saved.s3.prefix,
            access_key_id: saved.s3.access_key_id,
            path_style: saved.s3.path_style,
        }),
        files_to_move: u64::try_from(moving.remaining).unwrap_or(u64::MAX),
        move_error: moving.error,
    }))
}

/// The workspace's own bucket. Owners and admins only.
#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/storage/bucket", params(("workspace_id" = String, Path)), responses((status = 200, body = WorkspaceBucketView)))]
async fn get_workspace_bucket(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<WorkspaceBucketView>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/storage/bucket");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, &instance, request_id.as_ref())?;
    workspace_bucket_view(
        &state,
        workspace_id,
        session.user.id,
        &instance,
        request_id.as_ref(),
    )
    .await
}

/// Connects the workspace's own S3 bucket, after writing, reading and deleting a test object in it (502
/// `storage_unreachable` when that fails). New files of the workspace go there and its other files move there in
/// the background. The endpoint must be `https` on the public internet. Moving to another bucket or prefix needs
/// the files back out of the old one first (409 `storage_in_use`).
#[utoipa::path(put, path = "/api/v1/workspaces/{workspace_id}/storage/bucket", params(("workspace_id" = String, Path)), request_body = S3Body, responses((status = 200, body = WorkspaceBucketView)))]
async fn save_workspace_bucket(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<S3Body>,
) -> Result<Json<WorkspaceBucketView>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/storage/bucket");
    let instance = instance.as_str();
    let session = authenticate(&state, &headers, instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, instance, request_id.as_ref())?;
    let invalid =
        |field: &str, detail: &str| invalid_storage(field, detail, instance, request_id.as_ref());
    let location = validated_s3(&body, instance, request_id.as_ref())?;
    let database = state.identity.database();
    let repository = WorkspaceStorageRepository::new(database.clone());
    let saved = repository
        .get(workspace_id, session.user.id)
        .await
        .map_err(|error| workspace_storage_problem(error, instance, request_id.as_ref()))?;
    let key = state
        .mailer
        .as_ref()
        .and_then(Mailer::app_key)
        .ok_or_else(|| app_key_missing(instance, request_id.as_ref()))?;
    let secret = match body.secret_access_key.filter(|secret| !secret.is_empty()) {
        Some(secret) => secret,
        None => saved
            .as_ref()
            .and_then(|saved| {
                crate::secret_box::decrypt_secret(key, &saved.s3.secret_access_key).ok()
            })
            .ok_or_else(|| invalid("secret_access_key", "enter the secret key."))?,
    };
    let s3 = location.with_secret(crate::secret_box::encrypt_secret(key, &secret).map_err(
        |()| internal(instance, request_id.as_ref()).cause("could not encrypt the secret"),
    )?);
    let location_of = |s3: &S3Settings| (s3.endpoint.clone(), s3.bucket.clone(), s3.prefix.clone());
    let installation = InstanceSettingsRepository::new(database.clone())
        .storage()
        .await
        .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?;
    if installation
        .s3
        .as_ref()
        .is_some_and(|own| crate::object_storage::overlap(own, &s3))
    {
        return Err(invalid(
            "prefix",
            "the installation keeps its files in this bucket under this prefix, or a prefix inside or around it; \
             use another bucket or prefix.",
        ));
    }
    if let Some(old) = saved.filter(|old| location_of(&old.s3) != location_of(&s3)) {
        let files_left = crate::object_storage::saved_bucket(&old.s3, Some(key), Owner::Workspace)
            .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?
            .any(&format!("blobs/{workspace_id}/"))
            .await
            .map_err(|error| storage_unreachable(error, instance, request_id.as_ref()))?;
        if files_left {
            return Err(storage_in_use(
                "Files are in the saved bucket. Remove it and wait until no files are left to move before you \
                 change the endpoint, bucket or prefix.",
                instance,
                request_id.as_ref(),
            ));
        }
    }
    crate::object_storage::bucket(&s3, secret, Owner::Workspace)
        .map_err(|error| invalid("endpoint", &error))?
        .probe()
        .await
        .map_err(|error| storage_unreachable(error, instance, request_id.as_ref()))?;
    repository
        .save(
            workspace_id,
            session.user.id,
            &s3,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_storage_problem(error, instance, request_id.as_ref()))?;
    reload_storage(&state, instance, request_id.as_ref()).await?;
    workspace_bucket_view(
        &state,
        workspace_id,
        session.user.id,
        instance,
        request_id.as_ref(),
    )
    .await
}

/// Stops using the workspace's own bucket: new files go to the installation's storage, and the files in the
/// bucket move back and are deleted from it. The bucket disappears from the settings when none are left.
#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/storage/bucket", params(("workspace_id" = String, Path)), responses((status = 200, body = WorkspaceBucketView)))]
async fn remove_workspace_bucket(
    State(state): State<WorkspaceState>,
    Path(workspace_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<WorkspaceBucketView>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace_id}/storage/bucket");
    let instance = instance.as_str();
    let session = authenticate(&state, &headers, instance, request_id.as_ref()).await?;
    let workspace_id = parse_id(&workspace_id, instance, request_id.as_ref())?;
    WorkspaceStorageRepository::new(state.identity.database().clone())
        .remove(
            workspace_id,
            session.user.id,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| workspace_storage_problem(error, instance, request_id.as_ref()))?;
    reload_storage(&state, instance, request_id.as_ref()).await?;
    workspace_bucket_view(
        &state,
        workspace_id,
        session.user.id,
        instance,
        request_id.as_ref(),
    )
    .await
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct StorageOptionsBody {
    /// New attachment files go to the bucket and existing ones move there. Off: they move back to this server.
    attachments_in_s3: bool,
    /// New backups are uploaded to the bucket.
    backups_in_s3: bool,
    backup_schedule: BackupSchedule,
    /// Days (1–365) a deleted or replaced attachment file stays in S3 before Orbit deletes it. Omitted: unchanged.
    #[serde(default)]
    s3_keep_deleted_days: Option<u32>,
}

/// Saves the limits of a shared installation; `null` or 0 is unlimited. A lower limit refuses new workspaces,
/// uploads and chat messages only: nothing that exists is removed or cut.
#[utoipa::path(put, path = "/api/v1/admin/settings/limits", request_body = LimitsBody, responses((status = 200, body = InstanceSettingsView), (status = 422, description = "invalid_limits", body = ProblemBody, content_type = "application/problem+json")))]
async fn save_limits(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<LimitsBody>,
) -> Result<Json<InstanceSettingsView>, ApiError> {
    let instance = "/api/v1/admin/settings/limits";
    let session = require_root(&state, &headers, instance, request_id.as_ref()).await?;
    let repository = InstanceSettingsRepository::new(state.identity.database().clone());
    if let (Some(set), Some(wanted)) = (
        EnvironmentSettings::of(state.identity.database()).image_proxy_fetches,
        body.image_proxy_fetches,
    ) && set != wanted
    {
        return Err(set_by_environment(
            "ORBIT_IMAGE_PROXY_FETCHES",
            instance,
            request_id.as_ref(),
        ));
    }
    if body
        .image_proxy_fetches
        .is_some_and(|fetches| !(1..=crate::mail_image_proxy::MAX_FETCHES_LIMIT).contains(&fetches))
    {
        return Err(ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_image_proxy_fetches",
            "Invalid number of image fetches",
            "Load 1 to 256 outside images at once.",
            instance,
            request_id.as_ref(),
        ));
    }
    let max_owned_workspaces = body.max_owned_workspaces.filter(|limit| *limit > 0);
    let workspace_storage_quota_bytes = body
        .workspace_storage_quota_bytes
        .filter(|limit| *limit > 0);
    const _: () = assert!(
        MESSAGE_MAX_CHARS_FLOOR == 100 && MESSAGE_MAX_CHARS_CEILING == 40_000,
        "the detail names the range"
    );
    let chat_range = MESSAGE_MAX_CHARS_FLOOR..=MESSAGE_MAX_CHARS_CEILING;
    if max_owned_workspaces.is_some_and(|limit| limit > 1_000_000)
        || workspace_storage_quota_bytes.is_some_and(|limit| i64::try_from(limit).is_err())
        || body.chat_message_max_chars.is_some_and(|limit| {
            !chat_range.contains(&usize::try_from(limit).unwrap_or(usize::MAX))
        })
    {
        return Err(ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_limits",
            "Invalid limits",
            "Use at most 1000000 workspaces, a storage quota that fits in 63 bits and a chat message limit of \
             100–40000 characters.",
            instance,
            request_id.as_ref(),
        ));
    }
    let saved = repository
        .limits()
        .await
        .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?;
    repository
        .save_limits(
            session.user.id,
            InstanceLimits {
                max_owned_workspaces,
                workspace_storage_quota_bytes,
                image_proxy_fetches: body
                    .image_proxy_fetches
                    .unwrap_or(saved.image_proxy_fetches),
                chat_message_max_chars: body
                    .chat_message_max_chars
                    .unwrap_or(saved.chat_message_max_chars),
            },
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?;
    settings_view(&state, instance, request_id.as_ref()).await
}

/// Where attachments and backups are stored, and how often Orbit backs up by itself. Using S3 needs a saved
/// bucket (409 `storage_not_configured`). Attachments stay in S3 while other servers use the database: each
/// server has its own disk (409 `storage_shared`).
#[utoipa::path(put, path = "/api/v1/admin/settings/storage", request_body = StorageOptionsBody, responses((status = 200, body = InstanceSettingsView)))]
async fn save_storage_options(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<StorageOptionsBody>,
) -> Result<Json<InstanceSettingsView>, ApiError> {
    let instance = "/api/v1/admin/settings/storage";
    let session = require_root(&state, &headers, instance, request_id.as_ref()).await?;
    let database = state.identity.database();
    let environment = EnvironmentSettings::of(database);
    let changed = |set: Option<bool>, wanted: bool| set.is_some_and(|set| set != wanted);
    if changed(environment.attachments_in_s3, body.attachments_in_s3) {
        return Err(set_by_environment(
            "ORBIT_S3_ATTACHMENTS",
            instance,
            request_id.as_ref(),
        ));
    }
    if changed(environment.backups_in_s3, body.backups_in_s3) {
        return Err(set_by_environment(
            "ORBIT_S3_BACKUPS",
            instance,
            request_id.as_ref(),
        ));
    }
    if environment
        .backup_schedule
        .is_some_and(|schedule| schedule != body.backup_schedule)
    {
        return Err(set_by_environment(
            "ORBIT_AUTOMATIC_BACKUPS",
            instance,
            request_id.as_ref(),
        ));
    }
    if let (Some(set), Some(wanted)) = (environment.s3_keep_deleted_days, body.s3_keep_deleted_days)
        && set != wanted
    {
        return Err(set_by_environment(
            "ORBIT_S3_KEEP_DELETED_DAYS",
            instance,
            request_id.as_ref(),
        ));
    }
    if body
        .s3_keep_deleted_days
        .is_some_and(|days| !(1..=365).contains(&days))
    {
        return Err(ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_keep_deleted_days",
            "Invalid number of days",
            "Keep deleted files for 1 to 365 days.",
            instance,
            request_id.as_ref(),
        ));
    }
    if !body.attachments_in_s3 && crate::cluster::Cluster::of(database).others() > 0 {
        let current = InstanceSettingsRepository::new(database.clone())
            .storage()
            .await
            .map_err(|error| internal(instance, request_id.as_ref()).cause(error))?;
        if current.attachments_in_s3 {
            return Err(ApiError::new(
                StatusCode::CONFLICT,
                "storage_shared",
                "Other servers use this database",
                "Attachments stay in S3 while other servers use this database: each server has its own disk.",
                instance,
                request_id.as_ref(),
            ));
        }
    }
    InstanceSettingsRepository::new(database.clone())
        .save_storage_options(
            session.user.id,
            body.attachments_in_s3,
            body.backups_in_s3,
            body.backup_schedule,
            body.s3_keep_deleted_days,
            request_id_value(request_id.as_ref()),
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| match error {
            StorageSettingsError::NotConfigured => ApiError::new(
                StatusCode::CONFLICT,
                "storage_not_configured",
                "Storage not configured",
                "Save a bucket first.",
                instance,
                request_id.as_ref(),
            ),
            StorageSettingsError::Unavailable(error) => {
                internal(instance, request_id.as_ref()).cause(error)
            }
        })?;
    reload_storage(&state, instance, request_id.as_ref()).await?;
    settings_view(&state, instance, request_id.as_ref()).await
}

/// Starts making large stored images smaller (at most 2560 px, WebP), on this server's disk and in S3. Runs in
/// the background; the settings show its progress in `storage.image_compression`. Starting it again while it runs
/// does nothing.
#[utoipa::path(post, path = "/api/v1/admin/attachments/compress", responses((status = 200, body = InstanceSettingsView)))]
async fn start_image_compression(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<InstanceSettingsView>, ApiError> {
    let instance = "/api/v1/admin/attachments/compress";
    require_root(&state, &headers, instance, request_id.as_ref()).await?;
    let Some(compressor) = &state.image_compressor else {
        return Err(
            internal(instance, request_id.as_ref()).cause("image compressor not configured")
        );
    };
    compressor.start();
    settings_view(&state, instance, request_id.as_ref()).await
}

#[derive(Serialize, ToSchema)]
struct BackupCreated {
    id: String,
}

#[derive(Serialize, ToSchema)]
#[serde(rename_all = "snake_case")]
enum BackupSummaryKind {
    Snapshot,
    PreMigration,
}

#[derive(Serialize, ToSchema)]
#[serde(rename_all = "snake_case")]
enum BackupLocation {
    /// This server's backup directory.
    Local,
    /// The S3 bucket from Admin → Storage.
    S3,
}

#[derive(Serialize, ToSchema)]
struct BackupSummary {
    id: String,
    kind: BackupSummaryKind,
    location: BackupLocation,
    /// Unix milliseconds.
    created_at: i64,
    /// Total size of the database and attachment files in the snapshot.
    byte_size: u64,
    file_count: usize,
    schema_version: i64,
    application_version: String,
}

impl From<BackupSnapshot> for BackupSummary {
    fn from(snapshot: BackupSnapshot) -> Self {
        let manifest = snapshot.manifest;
        Self {
            id: snapshot.id,
            kind: match manifest.kind {
                BackupKind::Snapshot => BackupSummaryKind::Snapshot,
                BackupKind::PreMigration => BackupSummaryKind::PreMigration,
            },
            location: if snapshot.in_object_storage {
                BackupLocation::S3
            } else {
                BackupLocation::Local
            },
            created_at: manifest.created_at,
            byte_size: manifest.files.iter().map(|file| file.byte_size).sum(),
            file_count: manifest.files.len(),
            schema_version: manifest.schema_version,
            application_version: manifest.application_version,
        }
    }
}

#[derive(Serialize, ToSchema)]
struct BackupList {
    items: Vec<BackupSummary>,
}

/// A backup snapshot as a ZIP archive: `{id}/manifest.json`, `{id}/database.sqlite` and `{id}/attachments/…`.
#[derive(ToSchema)]
#[schema(value_type = String, format = Binary)]
#[allow(dead_code)]
struct BackupArchive(Vec<u8>);

fn backup_service<'a>(
    state: &'a WorkspaceState,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<&'a BackupService, ApiError> {
    state.backups.as_ref().ok_or_else(|| {
        ApiError::new(
            StatusCode::SERVICE_UNAVAILABLE,
            "backup_unavailable",
            "Backup unavailable",
            "The backup service is not available.",
            instance,
            request_id,
        )
    })
}

#[utoipa::path(post, path = "/api/v1/admin/backups", responses((status = 201, body = BackupCreated)))]
async fn create_backup(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<(StatusCode, Json<BackupCreated>), ApiError> {
    let instance = "/api/v1/admin/backups";
    let session = authenticate(&state, &headers, instance, request_id.as_ref()).await?;
    require_installation_admin(&state, session.user.id, instance, request_id.as_ref()).await?;
    let backups = backup_service(&state, instance, request_id.as_ref())?;
    let snapshot = backups
        .create(state.identity.database())
        .await
        .map_err(|error| {
            tracing::error!(%error, "backup failed");
            let cause = error.to_string();
            // A short cause; the full error is in the log above.
            let (code, detail) = match error {
                orbit_platform::BackupError::ObjectStorage(error) => (
                    "backup_upload_failed",
                    format!(
                        "The backup was saved on this server, but the upload to S3 failed: {}",
                        error.summary()
                    ),
                ),
                _ => (
                    "backup_failed",
                    "Orbit could not create a verified backup. The server log has the cause."
                        .to_owned(),
                ),
            };
            ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                code,
                "Backup failed",
                detail,
                instance,
                request_id.as_ref(),
            )
            .cause(cause)
        })?;
    Ok((StatusCode::CREATED, Json(BackupCreated { id: snapshot.id })))
}

/// Snapshots and pre-migration backups, newest first.
#[utoipa::path(get, path = "/api/v1/admin/backups", responses((status = 200, body = BackupList)))]
async fn list_backups(
    State(state): State<WorkspaceState>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<BackupList>, ApiError> {
    let instance = "/api/v1/admin/backups";
    let session = authenticate(&state, &headers, instance, request_id.as_ref()).await?;
    require_installation_admin(&state, session.user.id, instance, request_id.as_ref()).await?;
    let backups = backup_service(&state, instance, request_id.as_ref())?;
    let fail = |error: BackupError| {
        ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "backup_list_failed",
            "Backup list failed",
            "Orbit could not read the stored backups.",
            instance,
            request_id.as_ref(),
        )
        .cause(error)
    };
    let mut items = backups.list().await.map_err(fail)?;
    items.extend(backups.list_pre_migration().await.map_err(fail)?);
    items.sort_by(|left, right| {
        right
            .manifest
            .created_at
            .cmp(&left.manifest.created_at)
            .then_with(|| right.id.cmp(&left.id))
    });
    Ok(Json(BackupList {
        items: items.into_iter().map(BackupSummary::from).collect(),
    }))
}

/// Verifies the snapshot's checksums, then streams it as a ZIP archive.
#[utoipa::path(get, path = "/api/v1/admin/backups/{backup_id}/download", params(("backup_id" = String, Path)), responses((status = 200, body = BackupArchive, content_type = "application/zip")))]
async fn download_backup(
    State(state): State<WorkspaceState>,
    Path(backup_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Response, ApiError> {
    let instance = format!("/api/v1/admin/backups/{backup_id}/download");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    require_installation_admin(&state, session.user.id, &instance, request_id.as_ref()).await?;
    let backups = backup_service(&state, &instance, request_id.as_ref())?;
    let failed = |error: &dyn std::fmt::Display| {
        ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "backup_download_failed",
            "Backup download failed",
            "Orbit could not verify or package this backup.",
            &instance,
            request_id.as_ref(),
        )
        .cause(error)
    };
    let snapshot = backups
        .verify(&backup_id)
        .await
        .map_err(|error| match error {
            BackupError::NotFound { .. } => ApiError::new(
                StatusCode::NOT_FOUND,
                "backup_not_found",
                "Backup not found",
                "The backup does not exist.",
                &instance,
                request_id.as_ref(),
            ),
            error => failed(&error),
        })?;
    let name = format!("orbit-backup-{}.zip", snapshot.id);
    let file = tokio::task::spawn_blocking(move || write_backup_archive(&snapshot))
        .await
        .map_err(|error| failed(&error))?
        .map_err(|error| failed(&error))?;
    let length = file.metadata().map(|metadata| metadata.len()).ok();
    let mut response = Response::new(Body::from_stream(tokio_util::io::ReaderStream::new(
        tokio::fs::File::from_std(file),
    )));
    let headers = response.headers_mut();
    headers.insert(CONTENT_TYPE, HeaderValue::from_static("application/zip"));
    if let Ok(value) = HeaderValue::from_str(&format!("attachment; filename=\"{name}\"")) {
        headers.insert(CONTENT_DISPOSITION, value);
    }
    if let Some(length) = length {
        headers.insert(CONTENT_LENGTH, HeaderValue::from(length));
    }
    headers.insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    Ok(response)
}

/// Deletes a snapshot or pre-migration backup, from this server or the S3 bucket.
#[utoipa::path(delete, path = "/api/v1/admin/backups/{backup_id}", params(("backup_id" = String, Path)), responses((status = 204)))]
async fn delete_backup(
    State(state): State<WorkspaceState>,
    Path(backup_id): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/admin/backups/{backup_id}");
    let session = authenticate(&state, &headers, &instance, request_id.as_ref()).await?;
    require_installation_admin(&state, session.user.id, &instance, request_id.as_ref()).await?;
    let backups = backup_service(&state, &instance, request_id.as_ref())?;
    backups
        .delete(&backup_id)
        .await
        .map_err(|error| match error {
            BackupError::NotFound { .. } => ApiError::new(
                StatusCode::NOT_FOUND,
                "backup_not_found",
                "Backup not found",
                "The backup does not exist.",
                &instance,
                request_id.as_ref(),
            ),
            error => ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "backup_delete_failed",
                "Backup delete failed",
                "Orbit could not delete this backup.",
                &instance,
                request_id.as_ref(),
            )
            .cause(error),
        })?;
    Ok(StatusCode::NO_CONTENT)
}

/// Writes the snapshot to an anonymous temporary file, rewound for reading. Entries sit under a `{id}/` folder, so
/// extracting the archive into the backup `snapshots` directory makes it restorable with `orbit backup restore`.
fn write_backup_archive(snapshot: &BackupSnapshot) -> std::io::Result<std::fs::File> {
    use std::io::{Seek, SeekFrom};
    use zip::write::SimpleFileOptions;
    use zip::{CompressionMethod, ZipWriter};

    let mut zip = ZipWriter::new(tempfile::tempfile()?);
    let manifest = std::iter::once(("manifest.json", u64::MAX));
    let files = snapshot
        .manifest
        .files
        .iter()
        .map(|file| (file.path.as_str(), file.byte_size));
    for (path, byte_size) in manifest.chain(files) {
        // Attachments are mostly compressed media already; the database and manifest compress well.
        let method = if path.starts_with("attachments/") {
            CompressionMethod::Stored
        } else {
            CompressionMethod::Deflated
        };
        let options = SimpleFileOptions::default()
            .compression_method(method)
            .large_file(byte_size >= u64::from(u32::MAX))
            .unix_permissions(0o600);
        zip.start_file(format!("{}/{path}", snapshot.id), options)
            .map_err(std::io::Error::other)?;
        let mut source = std::fs::File::open(snapshot.path.join(path))?;
        std::io::copy(&mut source, &mut zip)?;
    }
    let mut file = zip.finish().map_err(std::io::Error::other)?;
    file.seek(SeekFrom::Start(0))?;
    Ok(file)
}

#[derive(Deserialize, IntoParams, ToSchema)]
#[into_params(parameter_in = Query)]
#[serde(deny_unknown_fields)]
struct AdminAuditQuery {
    workspace_id: Option<String>,
    action: Option<String>,
    cursor: Option<String>,
    #[serde(default = "default_limit")]
    #[param(required = false)]
    limit: usize,
}

#[utoipa::path(get, path = "/api/v1/admin/audit", params(AdminAuditQuery), responses((status = 200, body = Page<crate::audit::AuditEvent>)))]
async fn list_global_audit(
    State(state): State<WorkspaceState>,
    ApiQuery(query): ApiQuery<AdminAuditQuery>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<Page<crate::audit::AuditEvent>>, ApiError> {
    let instance = "/api/v1/admin/audit";
    let session = authenticate(&state, &headers, instance, request_id.as_ref()).await?;
    require_installation_admin(&state, session.user.id, instance, request_id.as_ref()).await?;
    let workspace_id = optional_id(query.workspace_id, instance, request_id.as_ref())?;
    let cursor = optional_id(query.cursor, instance, request_id.as_ref())?;
    let (items, next_cursor) = state
        .workspaces
        .global_audit(workspace_id, query.action.as_deref(), cursor, query.limit)
        .await
        .map_err(|error| workspace_problem(error, instance, request_id.as_ref()))?;
    Ok(Json(Page { items, next_cursor }))
}

#[utoipa::path(get, path = "/api/v1/admin/audit/export", params(AdminAuditQuery), responses((status = 200, body = String, content_type = "text/csv")))]
async fn export_global_audit(
    State(state): State<WorkspaceState>,
    ApiQuery(query): ApiQuery<AdminAuditQuery>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Response, ApiError> {
    let instance = "/api/v1/admin/audit/export";
    let session = authenticate(&state, &headers, instance, request_id.as_ref()).await?;
    require_installation_admin(&state, session.user.id, instance, request_id.as_ref()).await?;
    let workspace_id = optional_id(query.workspace_id, instance, request_id.as_ref())?;
    let cursor = optional_id(query.cursor, instance, request_id.as_ref())?;
    let (first_page, next_cursor) = state
        .workspaces
        .global_audit(workspace_id, query.action.as_deref(), cursor, query.limit)
        .await
        .map_err(|error| workspace_problem(error, instance, request_id.as_ref()))?;
    let repository = Arc::clone(&state.workspaces);
    let action = query.action;
    let page_size = query.limit;
    let (sender, receiver) = tokio::sync::mpsc::channel::<Result<String, std::io::Error>>(1);
    tokio::spawn(async move {
        if sender
            .send(Ok(audit_csv_page(first_page, true)))
            .await
            .is_err()
        {
            return;
        }
        let mut cursor = next_cursor;
        while let Some(current) = cursor {
            let result = repository
                .global_audit(workspace_id, action.as_deref(), Some(current), page_size)
                .await;
            let (page, next) = match result {
                Ok(page) => page,
                Err(_) => {
                    let _ = sender
                        .send(Err(std::io::Error::other("audit export failed")))
                        .await;
                    return;
                }
            };
            if sender.send(Ok(audit_csv_page(page, false))).await.is_err() {
                return;
            }
            cursor = next;
        }
    });
    let mut response = Body::from_stream(ReceiverStream::new(receiver)).into_response();
    response.headers_mut().insert(
        CONTENT_TYPE,
        HeaderValue::from_static("text/csv; charset=utf-8"),
    );
    Ok(response)
}

fn audit_csv_page(events: Vec<crate::audit::AuditEvent>, include_header: bool) -> String {
    let mut csv = if include_header {
        "id,workspace_id,actor_id,action,outcome,resource_type,resource_id,request_id,occurred_at\n"
            .to_owned()
    } else {
        String::new()
    };
    for event in events {
        let fields = [
            event.id.to_string(),
            event
                .workspace_id
                .map(|id| id.to_string())
                .unwrap_or_default(),
            event.actor_id.map(|id| id.to_string()).unwrap_or_default(),
            event.action,
            event.outcome,
            event.resource_type,
            event
                .resource_id
                .map(|id| id.to_string())
                .unwrap_or_default(),
            event.request_id,
            event.occurred_at.to_string(),
        ];
        csv.push_str(
            &fields
                .into_iter()
                .map(|field| csv_field(&field))
                .collect::<Vec<_>>()
                .join(","),
        );
        csv.push('\n');
    }
    csv
}

async fn require_installation_admin(
    state: &WorkspaceState,
    user_id: Id,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<(), ApiError> {
    if state
        .identity
        .is_installation_admin(user_id)
        .await
        .map_err(|error| {
            ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "internal_error",
                "Internal server error",
                "An unexpected error occurred. Use the request ID when contacting support.",
                instance,
                request_id,
            )
            .cause(error)
        })?
    {
        Ok(())
    } else {
        Err(ApiError::new(
            StatusCode::FORBIDDEN,
            "installation_admin_required",
            "Installation administrator required",
            "Only an installation administrator may do this.",
            instance,
            request_id,
        ))
    }
}

fn csv_field(value: &str) -> String {
    let value = if matches!(value.chars().next(), Some('=' | '+' | '-' | '@')) {
        format!("'{value}")
    } else {
        value.to_owned()
    };
    format!("\"{}\"", value.replace('"', "\"\""))
}

async fn authenticate(
    state: &WorkspaceState,
    headers: &HeaderMap,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<AuthenticatedSession, ApiError> {
    request_session(&state.identity, state.cookie_mode, headers)
        .await
        .ok_or_else(|| {
            ApiError::new(
                StatusCode::UNAUTHORIZED,
                "authentication_required",
                "Authentication required",
                "A valid session is required.",
                instance,
                request_id,
            )
        })
}

fn parse_id(
    value: &str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<Id, ApiError> {
    value.parse().map_err(|_| {
        ApiError::new(
            StatusCode::NOT_FOUND,
            "workspace_resource_not_found",
            "Workspace resource not found",
            "The requested workspace resource was not found.",
            instance,
            request_id,
        )
    })
}

fn optional_id(
    value: Option<String>,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<Option<Id>, ApiError> {
    value
        .map(|value| {
            value.parse().map_err(|_| {
                ApiError::new(
                    StatusCode::BAD_REQUEST,
                    "invalid_request",
                    "Invalid request",
                    "The request query is not valid for this endpoint.",
                    instance,
                    request_id,
                )
            })
        })
        .transpose()
}

fn nonempty_name(
    name: String,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<String, ApiError> {
    let name = name.trim();
    if name.is_empty() || name.chars().count() > 200 {
        return Err(ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_workspace_name",
            "Invalid workspace name",
            "Workspace names must contain between 1 and 200 characters.",
            instance,
            request_id,
        ));
    }
    Ok(name.to_owned())
}

fn api_token_problem(
    error: ApiTokenError,
    instance: impl Into<String>,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    let instance = instance.into();
    match error {
        ApiTokenError::NotFound => ApiError::new(
            StatusCode::NOT_FOUND,
            "workspace_resource_not_found",
            "Workspace resource not found",
            "The requested workspace resource was not found.",
            instance,
            request_id,
        ),
        ApiTokenError::Forbidden => ApiError::new(
            StatusCode::FORBIDDEN,
            "workspace_action_forbidden",
            "Workspace action forbidden",
            "Only workspace owners and administrators may manage API tokens. Other members may create a personal token whose only scope is `workspace:export:personal`.",
            instance,
            request_id,
        ),
        ApiTokenError::Unavailable(error) => ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "internal_error",
            "Internal server error",
            "An unexpected error occurred. Use the request ID when contacting support.",
            instance,
            request_id,
        )
        .cause(error),
        error @ ApiTokenError::InvalidIdentifier => ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "internal_error",
            "Internal server error",
            "An unexpected error occurred. Use the request ID when contacting support.",
            instance,
            request_id,
        )
        .cause(error),
    }
}

fn workspace_problem(
    error: WorkspaceError,
    instance: impl Into<String>,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    let instance = instance.into();
    match error {
        WorkspaceError::NotFound => ApiError::new(
            StatusCode::NOT_FOUND,
            "workspace_resource_not_found",
            "Workspace resource not found",
            "The requested workspace resource was not found.",
            instance,
            request_id,
        ),
        WorkspaceError::Forbidden => ApiError::new(
            StatusCode::FORBIDDEN,
            "workspace_action_forbidden",
            "Workspace action forbidden",
            "Your workspace role does not permit this action.",
            instance,
            request_id,
        ),
        WorkspaceError::TransferRequired => ApiError::new(
            StatusCode::CONFLICT,
            "ownership_transfer_required",
            "Ownership transfer required",
            "Transfer workspace ownership before altering or removing the owner.",
            instance,
            request_id,
        ),
        WorkspaceError::TransferUnavailable => ApiError::new(
            StatusCode::CONFLICT,
            "transfer_unavailable",
            "Transfer unavailable",
            "Ownership transfer is not available on Orbit Cloud yet.",
            instance,
            request_id,
        ),
        WorkspaceError::InvalidInvitation => ApiError::new(
            StatusCode::NOT_FOUND,
            "invitation_not_found",
            "Invitation not found",
            "The invitation is invalid, expired, or no longer pending.",
            instance,
            request_id,
        ),
        WorkspaceError::EmailMismatch => ApiError::new(
            StatusCode::FORBIDDEN,
            "invitation_email_mismatch",
            "Invitation email mismatch",
            "Sign in with the account matching the invitation email.",
            instance,
            request_id,
        ),
        WorkspaceError::RegistrationRequiresSignIn => ApiError::new(
            StatusCode::UNAUTHORIZED,
            "authentication_required",
            "Authentication required",
            "The invited account already exists. Sign in to accept this invitation.",
            instance,
            request_id,
        ),
        WorkspaceError::GuestChannels => ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_guest_channels",
            "Invalid guest channels",
            "A guest needs one or more open private channels that you manage; other roles take none.",
            instance,
            request_id,
        ),
        WorkspaceError::Conflict => ApiError::new(
            StatusCode::CONFLICT,
            "workspace_conflict",
            "Workspace conflict",
            "The workspace operation conflicts with its current state.",
            instance,
            request_id,
        ),
        WorkspaceError::InvalidRole(detail) => ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_role",
            "Invalid role",
            detail,
            instance,
            request_id,
        ),
        WorkspaceError::RoleNameTaken => ApiError::new(
            StatusCode::CONFLICT,
            "role_name_taken",
            "Role name taken",
            "A role with that name exists in this workspace.",
            instance,
            request_id,
        ),
        WorkspaceError::VersionConflict { current_version } => {
            ApiError::conflict(current_version, instance.clone(), instance, request_id)
        }
        WorkspaceError::OwnedWorkspaceLimit { limit } => ApiError::new(
            StatusCode::CONFLICT,
            "workspace_limit_reached",
            "Workspace limit reached",
            format!(
                "An account can own at most {limit} {}, and this account already owns that many. Delete a \
                 workspace you own, or ask the administrator of this Orbit for a higher limit.",
                if limit == 1 {
                    "workspace"
                } else {
                    "workspaces"
                }
            ),
            instance,
            request_id,
        ),
        WorkspaceError::TrialLimit(reached) => ApiError::new(
            StatusCode::PAYMENT_REQUIRED,
            "trial_limit_reached",
            "Trial limit reached",
            reached.detail(),
            instance,
            request_id,
        ),
        WorkspaceError::Unavailable(error) => ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "internal_error",
            "Internal server error",
            "An unexpected error occurred. Use the request ID when contacting support.",
            instance,
            request_id,
        )
        .cause(error),
        WorkspaceError::Storage(error) => ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "internal_error",
            "Internal server error",
            "An unexpected error occurred. Use the request ID when contacting support.",
            instance,
            request_id,
        )
        .cause(error),
    }
}

fn registration_field_problem(
    _field: &str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    ApiError::new(
        StatusCode::UNPROCESSABLE_ENTITY,
        "invalid_registration",
        "Invalid registration",
        "Email, display name, and a valid password are required.",
        instance,
        request_id,
    )
}

fn invitation_email_limited(
    retry_after: std::time::Duration,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    let mut error = ApiError::new(
        StatusCode::TOO_MANY_REQUESTS,
        "invitation_email_limit",
        "Invitation email limit reached",
        "This workspace or you sent the most invitation emails allowed in 24 hours. Try again later, or copy an invitation link instead.",
        instance,
        request_id,
    );
    error.retry_after = Some(retry_after);
    error
}

fn invitation_throttled_problem(
    retry_after: std::time::Duration,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    let mut error = ApiError::new(
        StatusCode::TOO_MANY_REQUESTS,
        "invitation_registration_throttled",
        "Too many attempts",
        "Too many invitation registration attempts were made. Try again later.",
        instance,
        request_id,
    );
    error.retry_after = Some(retry_after);
    error
}

fn password_problem(
    error: PasswordError,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    let detail = match error {
        PasswordError::InvalidLength => "Password must contain between 12 and 128 characters.",
        PasswordError::CommonPassword => "Choose a password that is not commonly used.",
        error @ (PasswordError::InvalidHash | PasswordError::HashingFailed) => {
            return ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "internal_error",
                "Internal server error",
                "An unexpected error occurred. Use the request ID when contacting support.",
                instance,
                request_id,
            )
            .cause(error);
        }
    };
    ApiError::new(
        StatusCode::UNPROCESSABLE_ENTITY,
        "invalid_password",
        "Invalid password",
        detail,
        instance,
        request_id,
    )
}

fn admin_account_problem(
    error: AdminAccountError,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    match error {
        AdminAccountError::Forbidden => ApiError::new(
            StatusCode::FORBIDDEN,
            "installation_admin_required",
            "Installation administrator required",
            "Only an instance admin may manage accounts.",
            instance,
            request_id,
        ),
        AdminAccountError::NotFound => ApiError::new(
            StatusCode::NOT_FOUND,
            "user_not_found",
            "User not found",
            "The requested global user was not found.",
            instance,
            request_id,
        ),
        AdminAccountError::RootAccount => ApiError::new(
            StatusCode::CONFLICT,
            "root_account",
            "Root account",
            "Nobody can suspend or reset the root account, and only the root user can change other admins.",
            instance,
            request_id,
        ),
        AdminAccountError::RootRequired => ApiError::new(
            StatusCode::FORBIDDEN,
            "root_required",
            "Root user required",
            "Only the root user can choose instance admins.",
            instance,
            request_id,
        ),
        AdminAccountError::OwnAccount => ApiError::new(
            StatusCode::CONFLICT,
            "own_account",
            "Own account",
            "Change your own password in your profile instead.",
            instance,
            request_id,
        ),
        AdminAccountError::Suspended => ApiError::new(
            StatusCode::CONFLICT,
            "account_suspended",
            "Account suspended",
            "Reinstate the account before you create a recovery link.",
            instance,
            request_id,
        ),
        AdminAccountError::Deleted => ApiError::new(
            StatusCode::CONFLICT,
            "account_deleted",
            "Account deleted",
            "The person deleted this account. It cannot be changed or reinstated.",
            instance,
            request_id,
        ),
        AdminAccountError::SameEmail => ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "same_email",
            "Same email",
            "This is already the account's email.",
            instance,
            request_id,
        ),
        AdminAccountError::EmailTaken => ApiError::new(
            StatusCode::CONFLICT,
            "email_taken",
            "Email taken",
            "Another account has this email.",
            instance,
            request_id,
        ),
        AdminAccountError::Unavailable(error) => ApiError::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "internal_error",
            "Internal server error",
            "An unexpected error occurred. Use the request ID when contacting support.",
            instance,
            request_id,
        )
        .cause(error),
    }
}

fn request_id_value(request_id: Option<&Extension<RequestId>>) -> &str {
    request_id.map_or("unknown", |Extension(value)| value.as_str())
}

const fn default_limit() -> usize {
    50
}

#[derive(Debug, Serialize, ToSchema)]
#[schema(as = WorkspaceProblem)]
pub(crate) struct ProblemBody {
    #[serde(rename = "type")]
    type_uri: String,
    title: &'static str,
    status: u16,
    code: &'static str,
    #[schema(value_type = String)]
    detail: std::borrow::Cow<'static, str>,
    instance: String,
    request_id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    conflict: Option<ConflictBody>,
}

#[derive(Debug, Serialize, ToSchema)]
#[schema(as = WorkspaceConflict)]
pub(crate) struct ConflictBody {
    current_version: u64,
    refresh: String,
}

struct ApiError {
    status: StatusCode,
    body: Box<ProblemBody>,
    retry_after: Option<std::time::Duration>,
    cause: Option<String>,
}

impl ApiError {
    /// Records why this 500 happened. The HTTP layer logs it with the request ID; the client does not see it.
    pub(crate) fn cause(mut self, error: impl std::fmt::Display) -> Self {
        self.cause = Some(error.to_string());
        self
    }

    fn new(
        status: StatusCode,
        code: &'static str,
        title: &'static str,
        detail: impl Into<std::borrow::Cow<'static, str>>,
        instance: impl Into<String>,
        request_id: Option<&Extension<RequestId>>,
    ) -> Self {
        Self {
            status,
            body: Box::new(ProblemBody {
                type_uri: format!("https://docs.orbit.dev/problems/{code}"),
                title,
                status: status.as_u16(),
                code,
                detail: detail.into(),
                instance: instance.into(),
                request_id: request_id
                    .map(|Extension(value)| value.as_str().to_owned())
                    .unwrap_or_else(|| "unknown".to_owned()),
                conflict: None,
            }),
            retry_after: None,
            cause: None,
        }
    }

    fn conflict(
        current_version: u64,
        refresh: String,
        instance: String,
        request_id: Option<&Extension<RequestId>>,
    ) -> Self {
        Self {
            status: StatusCode::CONFLICT,
            body: Box::new(ProblemBody {
                type_uri: "https://docs.orbit.dev/problems/conflict".to_owned(),
                title: "Conflict",
                status: StatusCode::CONFLICT.as_u16(),
                code: "conflict",
                detail: "The resource changed after it was read. Refresh and retry.".into(),
                instance,
                request_id: request_id
                    .map(|Extension(value)| value.as_str().to_owned())
                    .unwrap_or_else(|| "unknown".to_owned()),
                conflict: Some(ConflictBody {
                    current_version,
                    refresh,
                }),
            }),
            retry_after: None,
            cause: None,
        }
    }
}

impl IntoResponse for ApiError {
    fn into_response(self) -> Response {
        let mut response = (self.status, Json(*self.body)).into_response();
        response.headers_mut().insert(
            CONTENT_TYPE,
            HeaderValue::from_static("application/problem+json"),
        );
        if let Some(retry_after) = self.retry_after {
            response.headers_mut().insert(
                RETRY_AFTER,
                HeaderValue::from_str(&retry_after.as_secs().max(1).to_string()).unwrap(),
            );
        }
        if let Some(cause) = self.cause {
            response
                .extensions_mut()
                .insert(orbit_platform::ErrorCause(cause));
        }
        response
    }
}
