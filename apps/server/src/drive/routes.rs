//! The Drive API under `/api/v1/workspaces/{workspace_id}/drive`: drives and their members.

use std::sync::Arc;

use axum::extract::{Extension, Path, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, put};
use axum::{Json, Router};
use orbit_domain::Actor;
use orbit_platform::{Id, RequestId};
use serde::{Deserialize, Serialize};
use utoipa::ToSchema;

use super::drives::{CreateDrive, DriveError, DriveRepository, MemberRole, UpdateDrive};
use super::model::{DriveMemberRecord, DriveRecord};
use crate::attachment_routes::storage_quota_exceeded;
use crate::auth_routes::CookieMode;
use crate::repositories::identity::IdentityRepository;
use crate::task_routes::{
    ApiError, ApiJson, ApiQuery, MutationQuery, authenticate_session, deserialize_patch,
    deserialize_source_patch, request_id_value, validation,
};

#[derive(Clone)]
pub struct DriveState {
    identity: Arc<IdentityRepository>,
    drives: Arc<DriveRepository>,
    cookie_mode: CookieMode,
}

impl DriveState {
    #[must_use]
    pub fn new(identity: Arc<IdentityRepository>, cookie_mode: CookieMode) -> Self {
        Self {
            drives: Arc::new(DriveRepository::new(identity.database().clone())),
            identity,
            cookie_mode,
        }
    }
}

pub fn drive_router(state: DriveState) -> Router {
    Router::new()
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/drives",
            get(list_drives).post(create_drive),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/drives/personal",
            get(personal_drive),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}",
            axum::routing::patch(update_drive).delete(trash_drive),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/members",
            get(list_members),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/members/{user_id}",
            put(set_member).delete(remove_member),
        )
        .with_state(state)
}

#[derive(Serialize, ToSchema)]
struct DriveList {
    items: Vec<DriveRecord>,
}

#[derive(Serialize, ToSchema)]
struct DriveMemberList {
    items: Vec<DriveMemberRecord>,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct CreateDriveBody {
    /// 1 to 100 characters after trimming.
    name: String,
    icon: Option<String>,
    /// Link the drive to this project (needs the manager role, which the creator has).
    #[schema(value_type = Option<String>)]
    project_id: Option<Id>,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct UpdateDriveBody {
    expected_version: u64,
    /// 1 to 100 characters after trimming.
    name: Option<String>,
    /// Absent: unchanged. `null`: cleared.
    #[serde(default, deserialize_with = "deserialize_source_patch")]
    icon: Option<Option<String>>,
    /// Absent: unchanged. `null`: unlinked. A project links to at most one drive.
    #[serde(default, deserialize_with = "deserialize_patch")]
    #[schema(value_type = Option<String>)]
    project_id: Option<Option<Id>>,
}

#[derive(Clone, Copy, Deserialize, ToSchema)]
#[serde(rename_all = "snake_case")]
enum MemberRoleBody {
    Manager,
    Editor,
    Commenter,
    Viewer,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct SetMemberBody {
    role: MemberRoleBody,
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/drive/drives", params(("workspace_id" = String, Path)), responses((status = 200, body = DriveList)))]
async fn list_drives(
    State(state): State<DriveState>,
    Path(workspace): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<DriveList>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/drives");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    state
        .drives
        .list_for(workspace_id, &actor)
        .await
        .map(|items| Json(DriveList { items }))
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/drive/drives/personal", params(("workspace_id" = String, Path)), responses((status = 200, body = DriveRecord)))]
async fn personal_drive(
    State(state): State<DriveState>,
    Path(workspace): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<DriveRecord>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/drives/personal");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    state
        .drives
        .personal(workspace_id, &actor)
        .await
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/drive/drives", params(("workspace_id" = String, Path)), request_body = CreateDriveBody, responses((status = 201, body = DriveRecord)))]
async fn create_drive(
    State(state): State<DriveState>,
    Path(workspace): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<CreateDriveBody>,
) -> Result<Response, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/drives");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    state
        .drives
        .create_shared(
            workspace_id,
            &actor,
            CreateDrive {
                name: body.name,
                icon: body.icon,
                project_id: body.project_id,
            },
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(|drive| (StatusCode::CREATED, Json(drive)).into_response())
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(patch, path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}", params(("workspace_id" = String, Path), ("drive_id" = String, Path)), request_body = UpdateDriveBody, responses((status = 200, body = DriveRecord)))]
async fn update_drive(
    State(state): State<DriveState>,
    Path((workspace, drive)): Path<(String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<UpdateDriveBody>,
) -> Result<Json<DriveRecord>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/drives/{drive}");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let drive_id = parse_id(&drive, &instance, request_id.as_ref())?;
    state
        .drives
        .update(
            workspace_id,
            &actor,
            drive_id,
            UpdateDrive {
                expected_version: body.expected_version,
                name: body.name,
                icon: body.icon,
                project_id: body.project_id,
            },
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}", params(MutationQuery, ("workspace_id" = String, Path), ("drive_id" = String, Path)), responses((status = 204)))]
async fn trash_drive(
    State(state): State<DriveState>,
    Path((workspace, drive)): Path<(String, String)>,
    ApiQuery(query): ApiQuery<MutationQuery>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/drives/{drive}");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let drive_id = parse_id(&drive, &instance, request_id.as_ref())?;
    state
        .drives
        .trash_drive(
            workspace_id,
            &actor,
            drive_id,
            query.expected_version,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(|()| StatusCode::NO_CONTENT)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/members", params(("workspace_id" = String, Path), ("drive_id" = String, Path)), responses((status = 200, body = DriveMemberList)))]
async fn list_members(
    State(state): State<DriveState>,
    Path((workspace, drive)): Path<(String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<DriveMemberList>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/drives/{drive}/members");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let drive_id = parse_id(&drive, &instance, request_id.as_ref())?;
    state
        .drives
        .members(workspace_id, &actor, drive_id)
        .await
        .map(|items| Json(DriveMemberList { items }))
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(put, path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/members/{user_id}", params(("workspace_id" = String, Path), ("drive_id" = String, Path), ("user_id" = String, Path)), request_body = SetMemberBody, responses((status = 200, body = DriveMemberRecord)))]
async fn set_member(
    State(state): State<DriveState>,
    Path((workspace, drive, user)): Path<(String, String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<SetMemberBody>,
) -> Result<Json<DriveMemberRecord>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/drives/{drive}/members/{user}");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let drive_id = parse_id(&drive, &instance, request_id.as_ref())?;
    // An id that is not a user cannot be a member: a validation error, not a missing route.
    let user_id: Id = user
        .parse()
        .map_err(|_| validation("user_id", &instance, request_id.as_ref()))?;
    let role = match body.role {
        MemberRoleBody::Manager => MemberRole::Manager,
        MemberRoleBody::Editor => MemberRole::Editor,
        MemberRoleBody::Commenter => MemberRole::Commenter,
        MemberRoleBody::Viewer => MemberRole::Viewer,
    };
    state
        .drives
        .set_member(
            workspace_id,
            &actor,
            drive_id,
            user_id,
            Some(role),
            request_id_value(request_id.as_ref()),
        )
        .await
        .and_then(|member| member.ok_or(DriveError::NotFound))
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/members/{user_id}", params(("workspace_id" = String, Path), ("drive_id" = String, Path), ("user_id" = String, Path)), responses((status = 204)))]
async fn remove_member(
    State(state): State<DriveState>,
    Path((workspace, drive, user)): Path<(String, String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/drives/{drive}/members/{user}");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let drive_id = parse_id(&drive, &instance, request_id.as_ref())?;
    let user_id = parse_id(&user, &instance, request_id.as_ref())?;
    state
        .drives
        .set_member(
            workspace_id,
            &actor,
            drive_id,
            user_id,
            None,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(|_| StatusCode::NO_CONTENT)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

/// The workspace id of the path and the non-guest member who sends the request.
async fn scope(
    state: &DriveState,
    headers: &HeaderMap,
    workspace: &str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<(Id, Actor), ApiError> {
    let session = authenticate_session(
        &state.identity,
        state.cookie_mode,
        headers,
        instance,
        request_id,
    )
    .await?;
    let workspace_id = parse_id(workspace, instance, request_id)?;
    let actor = state
        .drives
        .actor(workspace_id, session.user.id)
        .await
        .map_err(|error| drive_problem(error, instance.to_owned(), request_id))?;
    Ok((workspace_id, actor))
}

fn parse_id(
    value: &str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<Id, ApiError> {
    value
        .parse()
        .map_err(|_| drive_problem(DriveError::NotFound, instance.to_owned(), request_id))
}

/// The problem response of a Drive error: 404, 403, 409, 422, 413 (too large, or over the storage quota) and
/// 500.
pub(crate) fn drive_problem(
    error: DriveError,
    instance: String,
    request_id: Option<&Extension<RequestId>>,
) -> ApiError {
    match error {
        DriveError::NotFound => ApiError::new(
            StatusCode::NOT_FOUND,
            "drive_not_found",
            "Drive item not found",
            "The requested drive or item was not found.",
            instance,
            request_id,
        ),
        DriveError::Forbidden => ApiError::new(
            StatusCode::FORBIDDEN,
            "drive_forbidden",
            "Drive action forbidden",
            "Your role on this drive does not allow this.",
            instance,
            request_id,
        ),
        DriveError::Conflict(code) => ApiError::new(
            StatusCode::CONFLICT,
            code,
            "Drive conflict",
            "The change conflicts with another drive or item.",
            instance,
            request_id,
        ),
        DriveError::VersionConflict { current } => {
            ApiError::version_conflict(*current, instance, request_id)
        }
        DriveError::Validation(field) => validation(field, &instance, request_id),
        DriveError::QuotaExceeded => storage_quota_exceeded(&instance, request_id),
        DriveError::TooLarge => ApiError::new(
            StatusCode::PAYLOAD_TOO_LARGE,
            "drive_file_too_large",
            "File too large",
            "The file is larger than the upload limit of this Orbit.",
            instance,
            request_id,
        ),
        DriveError::Unavailable(error) => ApiError::new(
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
