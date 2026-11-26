//! Admin management of drives: the shared drives of a workspace, and the personal drives of members who left
//! (orphans), which an admin transfers or deletes.
//!
//! These powers never give access to content: `access` still decides who sees an item. The routes are for
//! workspace owners and admins. Settings and member changes of a shared drive are the code of `drives`, run with
//! its admin override. Every write takes `workspace_transaction`; the events go out after the commit.

use axum::extract::{Extension, Path, State};
use axum::http::{HeaderMap, StatusCode};
use axum::routing::{delete, get, post};
use axum::{Json, Router};
use orbit_domain::Actor;
use orbit_platform::{Database, Flag, Id, RequestId, Row, TimestampMillis};
use serde::{Deserialize, Serialize};
use serde_json::json;
use sqlx::{Any, Transaction};
use utoipa::ToSchema;

use super::drives::{self, DriveError};
use super::events::{self, DriveChange};
use super::items::{MAX_DEPTH, item_name, name_key, unique_name_with};
use super::routes::{DriveState, admin_scope, drive_problem, parse_id};
use crate::audit::{self, AuditOutcome};
use crate::repositories::membership;
use crate::task_routes::{ApiError, ApiJson, request_id_value, validation};

/// A shared drive in the admin list.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct AdminDriveRecord {
    #[schema(value_type = String)]
    pub id: Id,
    pub name: Option<String>,
    pub icon: Option<String>,
    #[schema(value_type = Option<String>)]
    pub project_id: Option<Id>,
    pub members: i64,
    /// The sum of the sizes of all files, the trashed ones included.
    pub byte_size: i64,
    pub version: u64,
    #[schema(value_type = String, format = DateTime)]
    pub created_at: TimestampMillis,
}

/// The personal drive of a user who left the workspace.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct OrphanRecord {
    #[schema(value_type = String)]
    pub drive_id: Id,
    #[schema(value_type = String)]
    pub owner_user_id: Id,
    /// The owner's last known name and email.
    pub owner_name: String,
    pub owner_email: String,
    pub byte_size: i64,
    #[schema(value_type = String, format = DateTime)]
    pub created_at: TimestampMillis,
}

/// Where the content of an orphan goes.
#[derive(Clone, Copy, Debug)]
pub(crate) enum TransferTarget {
    /// Into a new folder named after the leaver in the My Drive of this member.
    User(Id),
    /// Into the root of this shared drive.
    Drive(Id),
}

#[derive(Clone)]
pub(crate) struct AdminRepository {
    database: Database,
}

impl AdminRepository {
    #[must_use]
    pub(crate) fn new(database: Database) -> Self {
        Self { database }
    }

    /// The live shared drives with their member counts and sizes: one grouped query for the sizes.
    pub(crate) async fn shared_drives(
        &self,
        workspace_id: Id,
    ) -> Result<Vec<AdminDriveRecord>, DriveError> {
        let rows = sqlx::query(
            "SELECT d.id, d.name, d.icon, d.project_id, d.version, d.created_at, \
             (SELECT COUNT(*) FROM drive_members m WHERE m.drive_id = d.id) AS members, \
             COALESCE(sizes.bytes, 0) AS bytes FROM drives d \
             LEFT JOIN (SELECT drive_id, CAST(SUM(byte_size) AS BIGINT) AS bytes FROM drive_items \
             WHERE workspace_id = $1 AND kind <> 'folder' GROUP BY drive_id) sizes ON sizes.drive_id = d.id \
             WHERE d.workspace_id = $1 AND d.kind = 'shared' AND d.deleted_at IS NULL \
             ORDER BY lower(d.name), d.id",
        )
        .bind(workspace_id.to_string())
        .fetch_all(self.database.pool())
        .await?;
        rows.iter()
            .map(|row| {
                Ok(AdminDriveRecord {
                    id: id(row.get("id"))?,
                    name: row.get("name"),
                    icon: row.get("icon"),
                    project_id: row
                        .get::<Option<String>, _>("project_id")
                        .map(id)
                        .transpose()?,
                    members: row.get("members"),
                    byte_size: row.get("bytes"),
                    version: u64::try_from(row.get::<i64, _>("version"))
                        .map_err(|error| sqlx::Error::Decode(Box::new(error)))?,
                    created_at: TimestampMillis::from_millis(row.get("created_at")),
                })
            })
            .collect()
    }

    /// The personal drives of this workspace whose owner is no longer a member of it.
    pub(crate) async fn orphans(&self, workspace_id: Id) -> Result<Vec<OrphanRecord>, DriveError> {
        let rows = sqlx::query(
            "SELECT d.id, d.owner_user_id, d.created_at, u.display_name, u.email, \
             COALESCE(sizes.bytes, 0) AS bytes FROM drives d JOIN users u ON u.id = d.owner_user_id \
             LEFT JOIN (SELECT drive_id, CAST(SUM(byte_size) AS BIGINT) AS bytes FROM drive_items \
             WHERE workspace_id = $1 AND kind <> 'folder' GROUP BY drive_id) sizes ON sizes.drive_id = d.id \
             WHERE d.workspace_id = $1 AND d.kind = 'personal' AND d.deleted_at IS NULL \
             AND NOT EXISTS (SELECT 1 FROM memberships WHERE memberships.workspace_id = $1 \
             AND memberships.user_id = d.owner_user_id) ORDER BY lower(u.display_name), d.id",
        )
        .bind(workspace_id.to_string())
        .fetch_all(self.database.pool())
        .await?;
        rows.iter()
            .map(|row| {
                Ok(OrphanRecord {
                    drive_id: id(row.get("id"))?,
                    owner_user_id: id(row.get("owner_user_id"))?,
                    owner_name: row.get("display_name"),
                    owner_email: row.get("email"),
                    byte_size: row.get("bytes"),
                    created_at: TimestampMillis::from_millis(row.get("created_at")),
                })
            })
            .collect()
    }

    /// Moves everything of an orphan drive to `target` and removes the orphan drive. One transaction with
    /// set-based statements: a rare admin action, as for trash. Shares stay, as the items keep their ids.
    pub(crate) async fn transfer(
        &self,
        workspace_id: Id,
        actor: &Actor,
        orphan_id: Id,
        target: TransferTarget,
        request_id: &str,
    ) -> Result<(), DriveError> {
        let now = TimestampMillis::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let owner = orphan_owner(&mut tx, workspace_id, orphan_id).await?;
        // Read before the items move.
        let holders = share_holders(&mut tx, orphan_id).await?;
        // The deepest item of the orphan drive; its subtree gets a new parent at depth 0 (a shared drive) or
        // 1 (the folder of the leaver).
        let height: i64 = sqlx::query_scalar(
            "WITH RECURSIVE sub(id, depth) AS ( \
             SELECT id, 1 FROM drive_items WHERE drive_id = $1 AND parent_id IS NULL \
             UNION ALL SELECT child.id, sub.depth + 1 FROM drive_items AS child \
             JOIN sub ON child.parent_id = sub.id WHERE sub.depth < 1000) \
             SELECT CAST(COALESCE(MAX(depth), 0) AS BIGINT) FROM sub",
        )
        .bind(orphan_id.to_string())
        .fetch_one(&mut *tx)
        .await?;
        let to_user = match target {
            TransferTarget::User(user) => Some(user),
            TransferTarget::Drive(_) => None,
        };
        let (target_drive, new_parent, notified, folder_name) = match target {
            TransferTarget::User(user_id) => {
                // Only a current non-guest member has a My Drive to receive it.
                if membership::actor(&mut *tx, workspace_id, user_id)
                    .await?
                    .is_none()
                {
                    return Err(DriveError::Validation("to"));
                }
                if 1 + height > MAX_DEPTH {
                    return Err(DriveError::Unprocessable("too_deep"));
                }
                sqlx::query(
                    "INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, created_at, \
                     updated_at, version) VALUES ($1, $2, 'personal', $3, $3, $4, $4, 0) ON CONFLICT DO NOTHING",
                )
                .bind(Id::new_v7().to_string())
                .bind(workspace_id.to_string())
                .bind(user_id.to_string())
                .bind(now.as_millis())
                .execute(&mut *tx)
                .await?;
                let drive: String = sqlx::query_scalar(
                    "SELECT id FROM drives WHERE workspace_id = $1 AND kind = 'personal' \
                     AND owner_user_id = $2 AND deleted_at IS NULL",
                )
                .bind(workspace_id.to_string())
                .bind(user_id.to_string())
                .fetch_one(&mut *tx)
                .await?;
                let target_drive: Id = id(drive)?;
                let wanted = leaver_folder_name(&owner.display_name, &owner.email)?;
                let name = unique_name_with(&mut tx, target_drive, None, &wanted, false).await?;
                let folder = Id::new_v7();
                sqlx::query(
                    "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, \
                     created_by, updated_by, created_at, updated_at, version) \
                     VALUES ($1, $2, $3, NULL, 'folder', $4, $5, $6, $6, $7, $7, 0)",
                )
                .bind(folder.to_string())
                .bind(workspace_id.to_string())
                .bind(target_drive.to_string())
                .bind(&name)
                .bind(name_key(&name))
                .bind(actor.user_id.to_string())
                .bind(now.as_millis())
                .execute(&mut *tx)
                .await?;
                (target_drive, Some(folder), vec![user_id], name)
            }
            TransferTarget::Drive(drive_id) => {
                let Flag(live) = sqlx::query_scalar(
                    "SELECT EXISTS (SELECT 1 FROM drives WHERE id = $1 AND workspace_id = $2 \
                     AND kind = 'shared' AND deleted_at IS NULL)",
                )
                .bind(drive_id.to_string())
                .bind(workspace_id.to_string())
                .fetch_one(&mut *tx)
                .await?;
                if !live {
                    return Err(DriveError::Validation("to"));
                }
                if height > MAX_DEPTH {
                    return Err(DriveError::Unprocessable("too_deep"));
                }
                let audience = drives::drive_audience(&mut tx, workspace_id, drive_id).await?;
                (drive_id, None, audience, String::new())
            }
        };
        match new_parent {
            Some(folder) => {
                // The names are unique in the orphan root already, so they stay unique in the new folder.
                sqlx::query(
                    "UPDATE drive_items SET drive_id = $1, parent_id = $2, updated_by = $3, updated_at = $4, \
                     version = version + 1 WHERE drive_id = $5 AND parent_id IS NULL AND workspace_id = $6",
                )
                .bind(target_drive.to_string())
                .bind(folder.to_string())
                .bind(actor.user_id.to_string())
                .bind(now.as_millis())
                .bind(orphan_id.to_string())
                .bind(workspace_id.to_string())
                .execute(&mut *tx)
                .await?;
            }
            None => {
                // The root of a shared drive holds names of its own. One statement moves every live root whose
                // name is free there; the few that collide get a free name one by one.
                sqlx::query(
                    "UPDATE drive_items SET drive_id = $1, updated_by = $2, updated_at = $3, \
                     version = version + 1 WHERE drive_id = $4 AND parent_id IS NULL AND trashed_at IS NULL \
                     AND workspace_id = $5 AND NOT EXISTS (SELECT 1 FROM drive_items AS taken \
                     WHERE taken.drive_id = $1 AND taken.parent_id IS NULL AND taken.trashed_at IS NULL \
                     AND taken.name_key = drive_items.name_key)",
                )
                .bind(target_drive.to_string())
                .bind(actor.user_id.to_string())
                .bind(now.as_millis())
                .bind(orphan_id.to_string())
                .bind(workspace_id.to_string())
                .execute(&mut *tx)
                .await?;
                let roots: Vec<(String, String, String)> = sqlx::query_as(
                    "SELECT id, name, kind FROM drive_items WHERE drive_id = $1 AND parent_id IS NULL \
                     AND trashed_at IS NULL AND workspace_id = $2 ORDER BY id",
                )
                .bind(orphan_id.to_string())
                .bind(workspace_id.to_string())
                .fetch_all(&mut *tx)
                .await?;
                for (item, name, kind) in roots {
                    let name =
                        unique_name_with(&mut tx, target_drive, None, &name, kind != "folder")
                            .await?;
                    sqlx::query(
                        "UPDATE drive_items SET drive_id = $1, name = $2, name_key = $3, updated_by = $4, \
                         updated_at = $5, version = version + 1 WHERE id = $6",
                    )
                    .bind(target_drive.to_string())
                    .bind(&name)
                    .bind(name_key(&name))
                    .bind(actor.user_id.to_string())
                    .bind(now.as_millis())
                    .bind(item)
                    .execute(&mut *tx)
                    .await?;
                }
                // Trashed roots are in no sibling index: they keep their names.
                sqlx::query(
                    "UPDATE drive_items SET drive_id = $1, updated_by = $2, updated_at = $3, \
                     version = version + 1 WHERE drive_id = $4 AND parent_id IS NULL AND workspace_id = $5",
                )
                .bind(target_drive.to_string())
                .bind(actor.user_id.to_string())
                .bind(now.as_millis())
                .bind(orphan_id.to_string())
                .bind(workspace_id.to_string())
                .execute(&mut *tx)
                .await?;
            }
        }
        // Every descendant follows its root into the new drive: one statement.
        sqlx::query(
            "UPDATE drive_items SET drive_id = $1 WHERE drive_id = $2 AND workspace_id = $3",
        )
        .bind(target_drive.to_string())
        .bind(orphan_id.to_string())
        .bind(workspace_id.to_string())
        .execute(&mut *tx)
        .await?;
        let mut notified = notified;
        notified.extend(holders);
        notified.sort();
        notified.dedup();
        retire_orphan(&mut tx, workspace_id, orphan_id, now, false).await?;
        audit::record(
            &mut tx,
            workspace_id,
            Some(actor.user_id),
            "drive.transferred",
            AuditOutcome::Success,
            "drive",
            Some(orphan_id),
            request_id,
            json!({
                "owner_user_id": owner.user_id,
                "to_user_id": to_user,
                "to_drive_id": target_drive,
                "folder": folder_name,
            }),
            now,
        )
        .await?;
        tx.commit().await?;
        let change = match new_parent {
            Some(folder) => DriveChange::ItemChanged {
                drive_id: target_drive,
                item_id: folder,
            },
            None => DriveChange::DriveUpdated(target_drive),
        };
        events::publish(&self.database, workspace_id, notified, change).await;
        Ok(())
    }

    /// Deletes an orphan drive: it and its content disappear at once (access needs a live drive), and the
    /// retention purge removes the rows and the blob references in chunks later.
    pub(crate) async fn delete_orphan(
        &self,
        workspace_id: Id,
        actor: &Actor,
        orphan_id: Id,
        request_id: &str,
    ) -> Result<(), DriveError> {
        let now = TimestampMillis::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let owner = orphan_owner(&mut tx, workspace_id, orphan_id).await?;
        let holders = share_holders(&mut tx, orphan_id).await?;
        retire_orphan(&mut tx, workspace_id, orphan_id, now, true).await?;
        audit::record(
            &mut tx,
            workspace_id,
            Some(actor.user_id),
            "drive.orphan_deleted",
            AuditOutcome::Success,
            "drive",
            Some(orphan_id),
            request_id,
            json!({ "owner_user_id": owner.user_id }),
            now,
        )
        .await?;
        tx.commit().await?;
        // Share holders lose the shared items.
        events::publish(
            &self.database,
            workspace_id,
            holders,
            DriveChange::DriveRemoved(orphan_id),
        )
        .await;
        Ok(())
    }
}

/// The users who hold a share on an item that is in `drive_id` (read before the items move).
async fn share_holders(tx: &mut Transaction<'_, Any>, drive_id: Id) -> Result<Vec<Id>, DriveError> {
    let rows: Vec<String> = sqlx::query_scalar(
        "SELECT DISTINCT user_id FROM drive_shares WHERE item_id IN \
         (SELECT id FROM drive_items WHERE drive_id = $1)",
    )
    .bind(drive_id.to_string())
    .fetch_all(&mut **tx)
    .await?;
    Ok(rows.iter().filter_map(|id| id.parse().ok()).collect())
}

struct Owner {
    user_id: Id,
    display_name: String,
    email: String,
}

/// The owner of a live personal drive whose owner left the workspace; anything else is `NotFound`, so a drive
/// of another workspace or of a current member cannot be reached.
async fn orphan_owner(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    drive_id: Id,
) -> Result<Owner, DriveError> {
    let row = sqlx::query(
        "SELECT u.id, u.display_name, u.email FROM drives d JOIN users u ON u.id = d.owner_user_id \
         WHERE d.id = $1 AND d.workspace_id = $2 AND d.kind = 'personal' AND d.deleted_at IS NULL \
         AND NOT EXISTS (SELECT 1 FROM memberships WHERE memberships.workspace_id = $2 \
         AND memberships.user_id = d.owner_user_id)",
    )
    .bind(drive_id.to_string())
    .bind(workspace_id.to_string())
    .fetch_optional(&mut **tx)
    .await?
    .ok_or(DriveError::NotFound)?;
    Ok(Owner {
        user_id: id(row.get("id"))?,
        display_name: row.get("display_name"),
        email: row.get("email"),
    })
}

/// Takes the orphan drive out of use. Its pending uploads expire now, so the hourly job aborts their storage
/// (no storage call runs in a write transaction). The row is deleted at once only when no upload row refers to
/// it (the delete would cascade them and lose the staging keys); else, and always for `keep_content`, it gets
/// `deleted_at` and the purge removes it, with its items, in chunks.
async fn retire_orphan(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    drive_id: Id,
    now: TimestampMillis,
    keep_content: bool,
) -> Result<(), DriveError> {
    sqlx::query(
        "UPDATE drive_uploads SET expires_at = $1, lease_until = NULL WHERE drive_id = $2 AND item_id IS NULL",
    )
    .bind(now.as_millis())
    .bind(drive_id.to_string())
    .execute(&mut **tx)
    .await?;
    if !keep_content {
        let Flag(has_uploads) =
            sqlx::query_scalar("SELECT EXISTS (SELECT 1 FROM drive_uploads WHERE drive_id = $1)")
                .bind(drive_id.to_string())
                .fetch_one(&mut **tx)
                .await?;
        if !has_uploads {
            sqlx::query("DELETE FROM drives WHERE id = $1 AND workspace_id = $2")
                .bind(drive_id.to_string())
                .bind(workspace_id.to_string())
                .execute(&mut **tx)
                .await?;
            return Ok(());
        }
    }
    sqlx::query(
        "UPDATE drives SET deleted_at = $1, updated_at = $1, version = version + 1 \
         WHERE id = $2 AND workspace_id = $3",
    )
    .bind(now.as_millis())
    .bind(drive_id.to_string())
    .bind(workspace_id.to_string())
    .execute(&mut **tx)
    .await?;
    Ok(())
}

/// The name of the folder that holds a leaver's files: their name, or their email.
fn leaver_folder_name(display_name: &str, email: &str) -> Result<String, DriveError> {
    let cleaned: String = display_name
        .chars()
        .map(|c| if c == '/' || c.is_control() { ' ' } else { c })
        .collect();
    item_name(&cleaned)
        .or_else(|_| item_name(&email.replace('/', " ")))
        .or_else(|_| Ok("Former member".to_owned()))
}

fn id(value: String) -> Result<Id, sqlx::Error> {
    value
        .parse()
        .map_err(|error| sqlx::Error::Decode(Box::new(error)))
}

pub(crate) fn router() -> Router<DriveState> {
    Router::new()
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/admin/drives",
            get(list_shared),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/admin/orphans",
            get(list_orphans),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/admin/orphans/{drive_id}/transfer",
            post(transfer_orphan),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/admin/orphans/{drive_id}",
            delete(delete_orphan),
        )
}

#[derive(Serialize, ToSchema)]
struct AdminDriveList {
    items: Vec<AdminDriveRecord>,
}

#[derive(Serialize, ToSchema)]
struct OrphanList {
    items: Vec<OrphanRecord>,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct TransferBody {
    to: TransferToBody,
}

/// Exactly one of the two.
#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
struct TransferToBody {
    /// A current non-guest member: the files go into a new folder in their My Drive.
    #[schema(value_type = Option<String>)]
    user_id: Option<Id>,
    /// A shared drive of the workspace: the files go into its root.
    #[schema(value_type = Option<String>)]
    drive_id: Option<Id>,
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/drive/admin/drives", params(("workspace_id" = String, Path)), responses((status = 200, body = AdminDriveList)))]
async fn list_shared(
    State(state): State<DriveState>,
    Path(workspace): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<AdminDriveList>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/admin/drives");
    let (workspace_id, _) =
        admin_scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    state
        .admin
        .shared_drives(workspace_id)
        .await
        .map(|items| Json(AdminDriveList { items }))
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/drive/admin/orphans", params(("workspace_id" = String, Path)), responses((status = 200, body = OrphanList)))]
async fn list_orphans(
    State(state): State<DriveState>,
    Path(workspace): Path<String>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<Json<OrphanList>, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/admin/orphans");
    let (workspace_id, _) =
        admin_scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    state
        .admin
        .orphans(workspace_id)
        .await
        .map(|items| Json(OrphanList { items }))
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/drive/admin/orphans/{drive_id}/transfer", params(("workspace_id" = String, Path), ("drive_id" = String, Path)), request_body = TransferBody, responses((status = 204)))]
async fn transfer_orphan(
    State(state): State<DriveState>,
    Path((workspace, drive)): Path<(String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
    ApiJson(body): ApiJson<TransferBody>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/admin/orphans/{drive}/transfer");
    let (workspace_id, actor) =
        admin_scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let drive_id = parse_id(&drive, &instance, request_id.as_ref())?;
    let target = match (body.to.user_id, body.to.drive_id) {
        (Some(user), None) => TransferTarget::User(user),
        (None, Some(drive)) => TransferTarget::Drive(drive),
        _ => return Err(validation("to", &instance, request_id.as_ref())),
    };
    state
        .admin
        .transfer(
            workspace_id,
            &actor,
            drive_id,
            target,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(|()| StatusCode::NO_CONTENT)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}

#[utoipa::path(delete, path = "/api/v1/workspaces/{workspace_id}/drive/admin/orphans/{drive_id}", params(("workspace_id" = String, Path), ("drive_id" = String, Path)), responses((status = 204)))]
async fn delete_orphan(
    State(state): State<DriveState>,
    Path((workspace, drive)): Path<(String, String)>,
    headers: HeaderMap,
    request_id: Option<Extension<RequestId>>,
) -> Result<StatusCode, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/admin/orphans/{drive}");
    let (workspace_id, actor) =
        admin_scope(&state, &headers, &workspace, &instance, request_id.as_ref()).await?;
    let drive_id = parse_id(&drive, &instance, request_id.as_ref())?;
    state
        .admin
        .delete_orphan(
            workspace_id,
            &actor,
            drive_id,
            request_id_value(request_id.as_ref()),
        )
        .await
        .map(|()| StatusCode::NO_CONTENT)
        .map_err(|error| drive_problem(error, instance, request_id.as_ref()))
}
