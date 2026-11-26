//! The Drive API under `/api/v1/workspaces/{workspace_id}/drive`: drives, their members and their items.

use std::sync::Arc;

use axum::extract::{Extension, FromRequestParts, OriginalUri, Path, State};
use axum::http::request::Parts;
use axum::http::{HeaderMap, Method, StatusCode, header};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, put};
use axum::{Json, Router};
use orbit_domain::{Actor, WorkspaceRole};
use orbit_platform::{Id, ObjectStorage, RequestId, TimestampMillis, UploadService};
use serde::{Deserialize, Serialize};
use utoipa::ToSchema;

use super::drives::{CreateDrive, DriveError, DriveRepository, MemberRole, UpdateDrive};
use super::items::{HitPage, ItemPage, ItemRepository, ItemView, ListQuery, SearchQuery, SortKey};
use super::model::{DriveItemRecord, DriveMemberRecord, DriveRecord, DriveShareRecord};
use super::save::{SaveSource, SaveSources};
use super::shares::{AccessList, ShareRepository, ShareRole};
use super::trash::TrashRepository;
use super::uploads::DriveUploads;
use crate::attachment_routes::storage_quota_exceeded;
use crate::auth_routes::CookieMode;
use crate::billing::WorkspaceAccess;
use crate::billing::guard::READ_ONLY_DETAIL;
use crate::repositories::api_tokens::{ApiTokenError, ApiTokenRepository, ApiTokenScope};
use crate::repositories::billing::write_access;
use crate::repositories::identity::{AuthenticatedSession, IdentityRepository};
use crate::repositories::mail::MailRepository;
use crate::task_routes::{
    ApiError, ApiJson, ApiQuery, MutationQuery, authenticate_session, deserialize_patch,
    deserialize_source_patch, request_id_value, validation,
};

#[derive(Clone)]
pub struct DriveState {
    pub(super) identity: Arc<IdentityRepository>,
    pub(super) drives: Arc<DriveRepository>,
    pub(super) items: Arc<ItemRepository>,
    trash: Arc<TrashRepository>,
    pub(super) admin: Arc<super::admin::AdminRepository>,
    shares: Arc<ShareRepository>,
    save: Option<SaveSources>,
    pub(super) cookie_mode: CookieMode,
    /// Resumable uploads; without them the upload routes answer 404.
    pub(super) uploads: Option<DriveUploads>,
    /// API tokens for the public routes; without them those routes answer 401.
    pub(super) tokens: Option<Arc<ApiTokenRepository>>,
}

impl DriveState {
    #[must_use]
    pub fn new(identity: Arc<IdentityRepository>, cookie_mode: CookieMode) -> Self {
        Self {
            drives: Arc::new(DriveRepository::new(identity.database().clone())),
            items: Arc::new(ItemRepository::new(identity.database().clone())),
            trash: Arc::new(TrashRepository::new(identity.database().clone())),
            admin: Arc::new(super::admin::AdminRepository::new(
                identity.database().clone(),
            )),
            shares: Arc::new(ShareRepository::new(identity.database().clone())),
            save: None,
            identity,
            cookie_mode,
            uploads: None,
            tokens: None,
        }
    }

    /// Turns on resumable uploads: chunks are staged in the blob store of `uploads`, or in S3 when `storage`
    /// sends new files there.
    #[must_use]
    pub fn with_uploads(mut self, uploads: UploadService, storage: ObjectStorage) -> Self {
        let drive_uploads =
            DriveUploads::new(self.identity.database().clone(), uploads.clone(), storage);
        self.save = Some(SaveSources::new(
            self.identity.database().clone(),
            uploads,
            drive_uploads.clone(),
        ));
        self.uploads = Some(drive_uploads);
        self
    }

    /// Lets API tokens with `drive:read` or `drive:write` use the public Drive routes.
    #[must_use]
    pub fn with_tokens(mut self, tokens: Arc<ApiTokenRepository>) -> Self {
        self.tokens = Some(tokens);
        self
    }

    /// Lets "Save to Drive" take files of mail messages. Call it after [`Self::with_uploads`].
    #[must_use]
    pub fn with_mail(mut self, mail: Arc<MailRepository>) -> Self {
        self.save = self.save.take().map(|save| save.with_mail(mail));
        self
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
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/items",
            get(list_items),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/admin/drives/{drive_id}",
            axum::routing::patch(admin_update_drive),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/admin/drives/{drive_id}/members/{user_id}",
            put(admin_set_member).delete(admin_remove_member),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/folders",
            axum::routing::post(create_folder),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/save",
            axum::routing::post(save_to_drive),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/items/move",
            axum::routing::post(move_items),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}",
            get(get_item).patch(rename_item).delete(delete_item_forever),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/copy",
            axum::routing::post(copy_item),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/star",
            put(star_item).delete(unstar_item),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/view",
            axum::routing::post(view_item),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/items/trash",
            axum::routing::post(trash_items),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/restore",
            axum::routing::post(restore_item),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/trash",
            get(list_trash).delete(empty_trash),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/access",
            get(item_access),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/shares/{user_id}",
            put(set_share).delete(remove_share),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/shared-with-me",
            get(shared_with_me),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/search",
            get(search_items),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/recent",
            get(recent_items),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/starred",
            get(starred_items),
        )
        .merge(super::admin::router())
        .merge(super::uploads::router())
        .merge(super::download::router())
        .merge(public_router())
        .with_state(state)
}

const PUBLIC: &str = "/api/public/v1/workspaces/{workspace_id}/drive";

/// The Drive routes of the public API (API tokens with `drive:read` or `drive:write`): the same handlers as the
/// session routes, which tell the two apart by path. Reads need `drive:read`; every other method, and every tus
/// request, needs `drive:write`. Not here (session only): drive settings and members, shares, the admin routes,
/// stars, views, deleting forever, emptying the trash and saving to Drive.
fn public_router() -> Router<DriveState> {
    use axum::routing::post;
    Router::new()
        .route(&format!("{PUBLIC}/drives"), get(list_drives))
        .route(&format!("{PUBLIC}/drives/personal"), get(personal_drive))
        .route(
            &format!("{PUBLIC}/drives/{{drive_id}}/items"),
            get(list_items),
        )
        .route(
            &format!("{PUBLIC}/drives/{{drive_id}}/trash"),
            get(list_trash),
        )
        .route(&format!("{PUBLIC}/folders"), post(create_folder))
        .route(&format!("{PUBLIC}/items/move"), post(move_items))
        .route(&format!("{PUBLIC}/items/trash"), post(trash_items))
        .route(
            &format!("{PUBLIC}/items/{{item_id}}"),
            get(get_item).patch(rename_item),
        )
        .route(&format!("{PUBLIC}/items/{{item_id}}/copy"), post(copy_item))
        .route(
            &format!("{PUBLIC}/items/{{item_id}}/restore"),
            post(restore_item),
        )
        .route(&format!("{PUBLIC}/search"), get(search_items))
        .route(&format!("{PUBLIC}/recent"), get(recent_items))
        .route(&format!("{PUBLIC}/starred"), get(starred_items))
        .merge(super::download::public_router())
        .merge(super::uploads::public_router())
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
    headers: Caller,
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
    headers: Caller,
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
    headers: Caller,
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
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<UpdateDriveBody>,
) -> Result<Json<DriveRecord>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/drives/{drive}");
    update_drive_as(
        &state,
        &workspace,
        &drive,
        &headers,
        request_id.as_ref(),
        body,
        instance,
        false,
    )
    .await
}

#[utoipa::path(patch, path = "/api/v1/workspaces/{workspace_id}/drive/admin/drives/{drive_id}", params(("workspace_id" = String, Path), ("drive_id" = String, Path)), request_body = UpdateDriveBody, responses((status = 200, body = DriveRecord)))]
async fn admin_update_drive(
    State(state): State<DriveState>,
    Path((workspace, drive)): Path<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<UpdateDriveBody>,
) -> Result<Json<DriveRecord>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/admin/drives/{drive}");
    update_drive_as(
        &state,
        &workspace,
        &drive,
        &headers,
        request_id.as_ref(),
        body,
        instance,
        true,
    )
    .await
}

/// `admin`: a workspace owner or admin changes any shared drive, without a role on it.
#[allow(clippy::too_many_arguments)]
async fn update_drive_as(
    state: &DriveState,
    workspace: &str,
    drive: &str,
    headers: &Caller,
    request_id: Option<&Extension<RequestId>>,
    body: UpdateDriveBody,
    instance: String,
    admin: bool,
) -> Result<Json<DriveRecord>, ApiError> {
    let (workspace_id, actor) = if admin {
        admin_scope(state, headers, workspace, &instance, request_id).await?
    } else {
        scope(state, headers, workspace, &instance, request_id).await?
    };
    let drive_id = parse_id(drive, &instance, request_id)?;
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
            request_id_value(request_id),
            admin,
        )
        .await
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id))
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}", params(MutationQuery, ("workspace_id" = String, Path), ("drive_id" = String, Path)), responses((status = 204)))]
async fn trash_drive(
    State(state): State<DriveState>,
    Path((workspace, drive)): Path<(String, String)>,
    ApiQuery(query): ApiQuery<MutationQuery>,
    headers: Caller,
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
    headers: Caller,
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
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<SetMemberBody>,
) -> Result<Json<DriveMemberRecord>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/drives/{drive}/members/{user}");
    set_member_as(
        &state,
        &workspace,
        &drive,
        &user,
        &headers,
        request_id.as_ref(),
        body,
        instance,
        false,
    )
    .await
}

#[utoipa::path(put, path = "/api/v1/workspaces/{workspace_id}/drive/admin/drives/{drive_id}/members/{user_id}", params(("workspace_id" = String, Path), ("drive_id" = String, Path), ("user_id" = String, Path)), request_body = SetMemberBody, responses((status = 200, body = DriveMemberRecord)))]
async fn admin_set_member(
    State(state): State<DriveState>,
    Path((workspace, drive, user)): Path<(String, String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<SetMemberBody>,
) -> Result<Json<DriveMemberRecord>, ApiError> {
    let instance =
        format!("/api/v1/workspaces/{workspace}/drive/admin/drives/{drive}/members/{user}");
    set_member_as(
        &state,
        &workspace,
        &drive,
        &user,
        &headers,
        request_id.as_ref(),
        body,
        instance,
        true,
    )
    .await
}

#[allow(clippy::too_many_arguments)]
async fn set_member_as(
    state: &DriveState,
    workspace: &str,
    drive: &str,
    user: &str,
    headers: &Caller,
    request_id: Option<&Extension<RequestId>>,
    body: SetMemberBody,
    instance: String,
    admin: bool,
) -> Result<Json<DriveMemberRecord>, ApiError> {
    let (workspace_id, actor) = if admin {
        admin_scope(state, headers, workspace, &instance, request_id).await?
    } else {
        scope(state, headers, workspace, &instance, request_id).await?
    };
    let drive_id = parse_id(drive, &instance, request_id)?;
    // An id that is not a user cannot be a member: a validation error, not a missing route.
    let user_id: Id = user
        .parse()
        .map_err(|_| validation("user_id", &instance, request_id))?;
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
            request_id_value(request_id),
            admin,
        )
        .await
        .and_then(|member| member.ok_or(DriveError::NotFound))
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id))
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/members/{user_id}", params(("workspace_id" = String, Path), ("drive_id" = String, Path), ("user_id" = String, Path)), responses((status = 204)))]
async fn remove_member(
    State(state): State<DriveState>,
    Path((workspace, drive, user)): Path<(String, String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/drives/{drive}/members/{user}");
    remove_member_as(
        &state,
        &workspace,
        &drive,
        &user,
        &headers,
        request_id.as_ref(),
        instance,
        false,
    )
    .await
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/drive/admin/drives/{drive_id}/members/{user_id}", params(("workspace_id" = String, Path), ("drive_id" = String, Path), ("user_id" = String, Path)), responses((status = 204)))]
async fn admin_remove_member(
    State(state): State<DriveState>,
    Path((workspace, drive, user)): Path<(String, String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance =
        format!("/api/v1/workspaces/{workspace}/drive/admin/drives/{drive}/members/{user}");
    remove_member_as(
        &state,
        &workspace,
        &drive,
        &user,
        &headers,
        request_id.as_ref(),
        instance,
        true,
    )
    .await
}

#[allow(clippy::too_many_arguments)]
async fn remove_member_as(
    state: &DriveState,
    workspace: &str,
    drive: &str,
    user: &str,
    headers: &Caller,
    request_id: Option<&Extension<RequestId>>,
    instance: String,
    admin: bool,
) -> Result<StatusCode, ApiError> {
    let (workspace_id, actor) = if admin {
        admin_scope(state, headers, workspace, &instance, request_id).await?
    } else {
        scope(state, headers, workspace, &instance, request_id).await?
    };
    let drive_id = parse_id(drive, &instance, request_id)?;
    let user_id = parse_id(user, &instance, request_id)?;
    state
        .drives
        .set_member(
            workspace_id,
            &actor,
            drive_id,
            user_id,
            None,
            request_id_value(request_id),
            admin,
        )
        .await
        .map(|_| StatusCode::NO_CONTENT)
        .map_err(|error| drive_problem(error, instance, request_id))
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ItemsQuery {
    parent_id: Option<Id>,
    cursor: Option<String>,
    sort: Option<SortKey>,
    desc: Option<bool>,
    limit: Option<usize>,
}

#[derive(Serialize, ToSchema)]
struct ItemList {
    items: Vec<DriveItemRecord>,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct CreateFolderBody {
    #[schema(value_type = String)]
    drive_id: Id,
    /// `null`: the drive root.
    #[schema(value_type = Option<String>)]
    parent_id: Option<Id>,
    /// 1 to 255 characters, no `/`. A name that is taken gets a ` (1)` suffix.
    name: String,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct RenameBody {
    expected_version: u64,
    /// 1 to 255 characters, no `/`. A name that a sibling holds is a 409 `name_taken`.
    name: String,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct MoveBody {
    /// 1 to 200 items.
    #[schema(value_type = Vec<String>)]
    item_ids: Vec<Id>,
    #[schema(value_type = String)]
    drive_id: Id,
    /// `null`: the drive root.
    #[schema(value_type = Option<String>)]
    parent_id: Option<Id>,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct CopyBody {
    #[schema(value_type = String)]
    drive_id: Id,
    /// `null`: the drive root.
    #[schema(value_type = Option<String>)]
    parent_id: Option<Id>,
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/items", params(("workspace_id" = String, Path), ("drive_id" = String, Path)), responses((status = 200, body = ItemPage)))]
async fn list_items(
    State(state): State<DriveState>,
    Path((workspace, drive)): Path<(String, String)>,
    ApiQuery(query): ApiQuery<ItemsQuery>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<ItemPage>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/drives/{drive}/items");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let drive_id = parse_id(&drive, &instance, request_id.as_ref())?;
    let defaults = ListQuery::default();
    state
        .items
        .children(
            workspace_id,
            &actor,
            drive_id,
            query.parent_id,
            ListQuery {
                cursor: query.cursor,
                limit: query.limit.unwrap_or(defaults.limit),
                sort: query.sort.unwrap_or(defaults.sort),
                desc: query.desc.unwrap_or(false),
            },
        )
        .await
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}", params(("workspace_id" = String, Path), ("item_id" = String, Path)), responses((status = 200, body = ItemView)))]
async fn get_item(
    State(state): State<DriveState>,
    Path((workspace, item)): Path<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<ItemView>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/items/{item}");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let item_id = parse_id(&item, &instance, request_id.as_ref())?;
    state
        .items
        .get(workspace_id, &actor, item_id)
        .await
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/drive/folders", params(("workspace_id" = String, Path)), request_body = CreateFolderBody, responses((status = 201, body = DriveItemRecord)))]
async fn create_folder(
    State(state): State<DriveState>,
    Path(workspace): Path<String>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<CreateFolderBody>,
) -> Result<Response, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/folders");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    state
        .items
        .create_folder(
            workspace_id,
            &actor,
            body.drive_id,
            body.parent_id,
            body.name,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(|item| (StatusCode::CREATED, Json(item)).into_response())
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct SaveBody {
    source: SaveSource,
    #[schema(value_type = String)]
    drive_id: Id,
    /// `null`: the drive root.
    #[schema(value_type = Option<String>)]
    parent_id: Option<Id>,
}

/// Saves a file Orbit holds (a task attachment, page file, chat file, mail file link or mail part) into a drive.
/// The caller needs the editor role on the target and the right to open the source. Blob-backed sources share the
/// blob; a mail part is stored as a new blob and counts toward the storage quota.
#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/drive/save", params(("workspace_id" = String, Path)), request_body = SaveBody, responses((status = 201, body = DriveItemRecord)))]
async fn save_to_drive(
    State(state): State<DriveState>,
    Path(workspace): Path<String>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<SaveBody>,
) -> Result<Response, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/save");
    let (workspace_id, actor, session) =
        scope_session(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let Some(save) = &state.save else {
        return Err(drive_problem(
            DriveError::NotFound,
            instance,
            request_id.as_ref(),
        ));
    };
    save.save(
        workspace_id,
        &session,
        &actor,
        &body.source,
        body.drive_id,
        body.parent_id,
        request_id_value(request_id.as_ref()),
    )
    .await
    .map(|item| (StatusCode::CREATED, Json(item)).into_response())
    .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(patch, path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}", params(("workspace_id" = String, Path), ("item_id" = String, Path)), request_body = RenameBody, responses((status = 200, body = DriveItemRecord)))]
async fn rename_item(
    State(state): State<DriveState>,
    Path((workspace, item)): Path<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<RenameBody>,
) -> Result<Json<DriveItemRecord>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/items/{item}");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let item_id = parse_id(&item, &instance, request_id.as_ref())?;
    state
        .items
        .rename(
            workspace_id,
            &actor,
            item_id,
            body.expected_version,
            body.name,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/drive/items/move", params(("workspace_id" = String, Path)), request_body = MoveBody, responses((status = 200, body = ItemList)))]
async fn move_items(
    State(state): State<DriveState>,
    Path(workspace): Path<String>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<MoveBody>,
) -> Result<Json<ItemList>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/items/move");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    state
        .items
        .move_items(
            workspace_id,
            &actor,
            body.item_ids,
            body.drive_id,
            body.parent_id,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(|items| Json(ItemList { items }))
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/copy", params(("workspace_id" = String, Path), ("item_id" = String, Path)), request_body = CopyBody, responses((status = 201, body = DriveItemRecord)))]
async fn copy_item(
    State(state): State<DriveState>,
    Path((workspace, item)): Path<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<CopyBody>,
) -> Result<Response, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/items/{item}/copy");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let item_id = parse_id(&item, &instance, request_id.as_ref())?;
    state
        .items
        .copy(
            workspace_id,
            &actor,
            item_id,
            body.drive_id,
            body.parent_id,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(|item| (StatusCode::CREATED, Json(item)).into_response())
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(put, path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/star", params(("workspace_id" = String, Path), ("item_id" = String, Path)), responses((status = 204)))]
async fn star_item(
    state: State<DriveState>,
    path: Path<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    star(state, path, headers, request_id, true).await
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/star", params(("workspace_id" = String, Path), ("item_id" = String, Path)), responses((status = 204)))]
async fn unstar_item(
    state: State<DriveState>,
    path: Path<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    star(state, path, headers, request_id, false).await
}

async fn star(
    State(state): State<DriveState>,
    Path((workspace, item)): Path<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
    on: bool,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/items/{item}/star");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let item_id = parse_id(&item, &instance, request_id.as_ref())?;
    state
        .items
        .star(workspace_id, &actor, item_id, on)
        .await
        .map(|()| StatusCode::NO_CONTENT)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/view", params(("workspace_id" = String, Path), ("item_id" = String, Path)), responses((status = 204)))]
async fn view_item(
    State(state): State<DriveState>,
    Path((workspace, item)): Path<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/items/{item}/view");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let item_id = parse_id(&item, &instance, request_id.as_ref())?;
    state
        .items
        .record_view(workspace_id, &actor, item_id)
        .await
        .map(|()| StatusCode::NO_CONTENT)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct TrashBody {
    /// 1 to 100 items; a folder takes its subtree with it.
    #[schema(value_type = Vec<String>)]
    item_ids: Vec<Id>,
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/drive/items/trash", params(("workspace_id" = String, Path)), request_body = TrashBody, responses((status = 200, body = ItemList)))]
async fn trash_items(
    State(state): State<DriveState>,
    Path(workspace): Path<String>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<TrashBody>,
) -> Result<Json<ItemList>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/items/trash");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    state
        .trash
        .trash(
            workspace_id,
            &actor,
            body.item_ids,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(|items| Json(ItemList { items }))
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/restore", params(("workspace_id" = String, Path), ("item_id" = String, Path)), responses((status = 200, body = DriveItemRecord)))]
async fn restore_item(
    State(state): State<DriveState>,
    Path((workspace, item)): Path<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<DriveItemRecord>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/items/{item}/restore");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let item_id = parse_id(&item, &instance, request_id.as_ref())?;
    state
        .trash
        .restore(
            workspace_id,
            &actor,
            item_id,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}", params(("workspace_id" = String, Path), ("item_id" = String, Path)), responses((status = 204)))]
async fn delete_item_forever(
    State(state): State<DriveState>,
    Path((workspace, item)): Path<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/items/{item}");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let item_id = parse_id(&item, &instance, request_id.as_ref())?;
    state
        .trash
        .delete_forever(
            workspace_id,
            &actor,
            item_id,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(|()| StatusCode::NO_CONTENT)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/trash", params(("workspace_id" = String, Path), ("drive_id" = String, Path)), responses((status = 200, body = ItemList)))]
async fn list_trash(
    State(state): State<DriveState>,
    Path((workspace, drive)): Path<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<ItemList>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/drives/{drive}/trash");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let drive_id = parse_id(&drive, &instance, request_id.as_ref())?;
    state
        .trash
        .list(workspace_id, &actor, drive_id)
        .await
        .map(|items| Json(ItemList { items }))
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/drive/drives/{drive_id}/trash", params(("workspace_id" = String, Path), ("drive_id" = String, Path)), responses((status = 204)))]
async fn empty_trash(
    State(state): State<DriveState>,
    Path((workspace, drive)): Path<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/drives/{drive}/trash");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let drive_id = parse_id(&drive, &instance, request_id.as_ref())?;
    state
        .trash
        .empty(
            workspace_id,
            &actor,
            drive_id,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(|_| StatusCode::NO_CONTENT)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

/// Who sends a Drive request: the headers, the method and the path it came in on. The same handlers serve the
/// session routes (`/api/v1/…`) and the public API (`/api/public/v1/…`, API tokens); the path tells which.
pub(crate) struct Caller {
    headers: HeaderMap,
    method: Method,
    path: String,
}

impl Caller {
    pub(super) fn from_parts(parts: &Parts) -> Self {
        Self {
            headers: parts.headers.clone(),
            method: parts.method.clone(),
            path: parts
                .extensions
                .get::<OriginalUri>()
                .map_or(&parts.uri, |original| &original.0)
                .path()
                .to_owned(),
        }
    }

    /// The path of the request, as the client sent it.
    pub(super) fn path(&self) -> &str {
        &self.path
    }

    /// Whether the request came in on the public API, which takes API tokens and never a cookie.
    fn is_public(&self) -> bool {
        self.path.starts_with("/api/public/")
    }

    /// Reads and the tus `OPTIONS` need `drive:read`; every other method needs `drive:write`.
    fn needs_write(&self) -> bool {
        !matches!(self.method, Method::GET | Method::HEAD | Method::OPTIONS)
    }
}

impl std::ops::Deref for Caller {
    type Target = HeaderMap;

    fn deref(&self) -> &HeaderMap {
        &self.headers
    }
}

impl<S: Send + Sync> FromRequestParts<S> for Caller {
    type Rejection = std::convert::Infallible;

    async fn from_request_parts(parts: &mut Parts, _: &S) -> Result<Self, Self::Rejection> {
        Ok(Self::from_parts(parts))
    }
}

/// The user behind a request, and the session when it came with one.
pub(super) struct Identity {
    pub(super) user_id: Id,
    pub(super) session: Option<AuthenticatedSession>,
}

/// Authenticates the request: a session on `/api/v1`, an API token with `drive:read` (or, for a write or a
/// tus request when `write` is set, `drive:write`) on `/api/public/v1`. Everything after this (the member check,
/// `access`) is the same for both, so a token never sees more than its user does.
pub(super) async fn identify(
    state: &DriveState,
    caller: &Caller,
    workspace: &str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
    write: bool,
) -> Result<Identity, ApiError> {
    if !caller.is_public() {
        let session = authenticate_session(
            &state.identity,
            state.cookie_mode,
            caller,
            instance,
            request_id,
        )
        .await?;
        return Ok(Identity {
            user_id: session.user.id,
            session: Some(session),
        });
    }
    let unauthorized = || {
        ApiError::new(
            StatusCode::UNAUTHORIZED,
            "unauthorized",
            "Unauthorized",
            "Send a valid, unexpired API token as `Authorization: Bearer <token>`.",
            instance,
            request_id,
        )
    };
    let not_found = || drive_problem(DriveError::NotFound, instance.to_owned(), request_id);
    let mut values = caller.get_all(header::AUTHORIZATION).iter();
    let token = values
        .next()
        .and_then(|value| value.to_str().ok())
        .and_then(|value| value.split_once(' '))
        .filter(|(scheme, token)| scheme.eq_ignore_ascii_case("bearer") && !token.is_empty())
        .map(|(_, token)| token.trim().to_owned());
    let (true, Some(token), Some(tokens)) = (values.next().is_none(), token, &state.tokens) else {
        return Err(unauthorized());
    };
    let scope = if write || caller.needs_write() {
        ApiTokenScope::DriveWrite
    } else {
        ApiTokenScope::DriveRead
    };
    let principal = match tokens
        .authenticate(&token, Some(scope), TimestampMillis::now())
        .await
    {
        Ok(principal) => principal,
        Err(ApiTokenError::NotFound) => return Err(unauthorized()),
        Err(ApiTokenError::Forbidden) => {
            return Err(ApiError::new(
                StatusCode::FORBIDDEN,
                "insufficient_scope",
                "Insufficient scope",
                "The API token does not have the scope that this request needs.",
                instance,
                request_id,
            ));
        }
        Err(error) => {
            return Err(ApiError::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "internal_error",
                "Internal server error",
                "An unexpected error occurred. Use the request ID when contacting support.",
                instance,
                request_id,
            )
            .cause(error));
        }
    };
    // A token belongs to one workspace; another one is as good as missing. A service account never holds a
    // drive scope, but a stored one would act as the workspace owner, which Drive does not allow.
    if principal.service_account.is_some()
        || workspace.parse::<Id>().ok() != Some(principal.workspace_id)
    {
        return Err(not_found());
    }
    if scope == ApiTokenScope::DriveWrite {
        match write_access(state.identity.database(), principal.workspace_id).await {
            Ok(WorkspaceAccess::ReadOnly) => {
                return Err(ApiError::new(
                    StatusCode::PAYMENT_REQUIRED,
                    "workspace_read_only",
                    "Workspace is read-only",
                    READ_ONLY_DETAIL,
                    instance,
                    request_id,
                ));
            }
            Ok(_) => {}
            Err(error) => {
                return Err(ApiError::new(
                    StatusCode::SERVICE_UNAVAILABLE,
                    "service_unavailable",
                    "Service unavailable",
                    "Billing is unavailable. Try again later.",
                    instance,
                    request_id,
                )
                .cause(error));
            }
        }
    }
    Ok(Identity {
        user_id: principal.actor_id,
        session: None,
    })
}

/// The workspace id of the path and the non-guest member who sends the request.
pub(super) async fn scope(
    state: &DriveState,
    caller: &Caller,
    workspace: &str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<(Id, Actor), ApiError> {
    let identity = identify(state, caller, workspace, instance, request_id, false).await?;
    let workspace_id = parse_id(workspace, instance, request_id)?;
    let actor = state
        .drives
        .actor(workspace_id, identity.user_id)
        .await
        .map_err(|error| drive_problem(error, instance.to_owned(), request_id))?;
    Ok((workspace_id, actor))
}

/// [`scope`] for the admin routes: only a workspace owner or admin passes; a member gets 403. Admin powers
/// never give access to the content of a drive: that stays with `access`. The public API has no admin routes.
pub(super) async fn admin_scope(
    state: &DriveState,
    caller: &Caller,
    workspace: &str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<(Id, Actor), ApiError> {
    if caller.is_public() {
        return Err(drive_problem(
            DriveError::NotFound,
            instance.to_owned(),
            request_id,
        ));
    }
    let (workspace_id, actor) = scope(state, caller, workspace, instance, request_id).await?;
    if !matches!(actor.role, WorkspaceRole::Owner | WorkspaceRole::Admin) {
        return Err(drive_problem(
            DriveError::Forbidden,
            instance.to_owned(),
            request_id,
        ));
    }
    Ok((workspace_id, actor))
}

/// [`scope`] that also returns the session, for a route that runs the download check of another feature. A
/// session only: the public API does not have these routes.
pub(super) async fn scope_session(
    state: &DriveState,
    caller: &Caller,
    workspace: &str,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<(Id, Actor, AuthenticatedSession), ApiError> {
    let not_found = || drive_problem(DriveError::NotFound, instance.to_owned(), request_id);
    if caller.is_public() {
        return Err(not_found());
    }
    let identity = identify(state, caller, workspace, instance, request_id, false).await?;
    let session = identity.session.ok_or_else(not_found)?;
    let workspace_id = parse_id(workspace, instance, request_id)?;
    let actor = state
        .drives
        .actor(workspace_id, identity.user_id)
        .await
        .map_err(|error| drive_problem(error, instance.to_owned(), request_id))?;
    Ok((workspace_id, actor, session))
}

pub(super) fn parse_id(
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
        DriveError::Unprocessable(code) => ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            code,
            "Drive request cannot be done",
            "The request cannot be done with the current state of the drive.",
            instance,
            request_id,
        ),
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

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct SearchParams {
    q: Option<String>,
    kind: Option<String>,
    drive_id: Option<Id>,
    cursor: Option<String>,
    limit: Option<usize>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct LimitParams {
    limit: Option<usize>,
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/drive/search", params(("workspace_id" = String, Path)), responses((status = 200, body = HitPage)))]
async fn search_items(
    State(state): State<DriveState>,
    Path(workspace): Path<String>,
    ApiQuery(query): ApiQuery<SearchParams>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<HitPage>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/search");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    state
        .items
        .search(
            workspace_id,
            &actor,
            SearchQuery {
                q: query.q.unwrap_or_default(),
                kind: query.kind,
                drive_id: query.drive_id,
                cursor: query.cursor,
                limit: query.limit.unwrap_or(0),
            },
        )
        .await
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/drive/recent", params(("workspace_id" = String, Path)), responses((status = 200, body = HitPage)))]
async fn recent_items(
    State(state): State<DriveState>,
    Path(workspace): Path<String>,
    ApiQuery(query): ApiQuery<LimitParams>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<HitPage>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/recent");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    state
        .items
        .recent(workspace_id, &actor, query.limit.unwrap_or(0))
        .await
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/drive/starred", params(("workspace_id" = String, Path)), responses((status = 200, body = HitPage)))]
async fn starred_items(
    State(state): State<DriveState>,
    Path(workspace): Path<String>,
    ApiQuery(query): ApiQuery<LimitParams>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<HitPage>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/starred");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    state
        .items
        .starred(workspace_id, &actor, query.limit.unwrap_or(0))
        .await
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[derive(Clone, Copy, Deserialize, ToSchema)]
#[serde(rename_all = "snake_case")]
enum ShareRoleBody {
    Editor,
    Commenter,
    Viewer,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct SetShareBody {
    role: ShareRoleBody,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct SharedParams {
    cursor: Option<String>,
    limit: Option<usize>,
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/access", params(("workspace_id" = String, Path), ("item_id" = String, Path)), responses((status = 200, body = AccessList)))]
async fn item_access(
    State(state): State<DriveState>,
    Path((workspace, item)): Path<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<AccessList>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/items/{item}/access");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let item_id = parse_id(&item, &instance, request_id.as_ref())?;
    state
        .shares
        .list(workspace_id, &actor, item_id)
        .await
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(put, path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/shares/{user_id}", params(("workspace_id" = String, Path), ("item_id" = String, Path), ("user_id" = String, Path)), request_body = SetShareBody, responses((status = 200, body = DriveShareRecord)))]
async fn set_share(
    State(state): State<DriveState>,
    Path((workspace, item, user)): Path<(String, String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<SetShareBody>,
) -> Result<Json<DriveShareRecord>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/items/{item}/shares/{user}");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let item_id = parse_id(&item, &instance, request_id.as_ref())?;
    let user_id: Id = user
        .parse()
        .map_err(|_| validation("user_id", &instance, request_id.as_ref()))?;
    let role = match body.role {
        ShareRoleBody::Editor => ShareRole::Editor,
        ShareRoleBody::Commenter => ShareRole::Commenter,
        ShareRoleBody::Viewer => ShareRole::Viewer,
    };
    state
        .shares
        .set(
            workspace_id,
            &actor,
            item_id,
            user_id,
            Some(role),
            request_id_value(request_id.as_ref()),
        )
        .await
        .and_then(|share| share.ok_or(DriveError::NotFound))
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/shares/{user_id}", params(("workspace_id" = String, Path), ("item_id" = String, Path), ("user_id" = String, Path)), responses((status = 204)))]
async fn remove_share(
    State(state): State<DriveState>,
    Path((workspace, item, user)): Path<(String, String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/items/{item}/shares/{user}");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let item_id = parse_id(&item, &instance, request_id.as_ref())?;
    let user_id = parse_id(&user, &instance, request_id.as_ref())?;
    state
        .shares
        .set(
            workspace_id,
            &actor,
            item_id,
            user_id,
            None,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(|_| StatusCode::NO_CONTENT)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/drive/shared-with-me", params(("workspace_id" = String, Path)), responses((status = 200, body = ItemPage)))]
async fn shared_with_me(
    State(state): State<DriveState>,
    Path(workspace): Path<String>,
    ApiQuery(query): ApiQuery<SharedParams>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<ItemPage>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/shared-with-me");
    let (workspace_id, actor) =
        scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    state
        .shares
        .shared_with_me(
            workspace_id,
            &actor,
            query.cursor.as_deref(),
            query.limit.unwrap_or(0),
        )
        .await
        .map(Json)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}
