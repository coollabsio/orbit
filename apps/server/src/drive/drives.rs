//! Personal and shared drives and the members of shared drives.
//!
//! Every write takes `workspace_transaction`: a Drive write reads and writes the rows of one workspace. The
//! events go out after the commit.

use orbit_domain::Actor;
use orbit_platform::{Database, Flag, Id, Row, TimestampMillis};
use serde_json::{Value, json};
use sqlx::{Any, AnyConnection, Transaction};
use thiserror::Error;

use super::access::{self, DriveRole};
use super::admin::share_holders;
use super::events::{self, DriveChange};
use super::model::{DriveMemberRecord, DriveRecord};
use super::shares;
use crate::audit::{self, AuditOutcome};
use crate::repositories::membership;
use crate::repositories::project_access::ProjectScope;

const DRIVE_COLUMNS: &str = "id, workspace_id, kind, owner_user_id, name, icon, project_id, created_by, \
     created_at, updated_at, deleted_at, version";
const NAME_LIMIT: usize = 100;
const ICON_LIMIT: usize = 64;

#[derive(Debug, Error)]
pub(crate) enum DriveError {
    #[error("drive item was not found")]
    NotFound,
    #[error("the user's role does not allow this")]
    Forbidden,
    /// A conflict with another drive or item; the text is the problem code.
    #[error("conflict: {0}")]
    Conflict(&'static str),
    #[error("stale version")]
    VersionConflict { current: Box<Value> },
    /// The request is well formed but cannot be done; the text is the problem code.
    #[error("unprocessable: {0}")]
    Unprocessable(&'static str),
    /// The named field is invalid.
    #[error("invalid {0}")]
    Validation(&'static str),
    #[error("storage quota exceeded")]
    QuotaExceeded,
    #[error("file too large")]
    TooLarge,
    #[error("drive repository is unavailable")]
    Unavailable(#[from] sqlx::Error),
}

#[derive(Clone, Debug)]
pub(crate) struct CreateDrive {
    pub(crate) name: String,
    pub(crate) icon: Option<String>,
    pub(crate) project_id: Option<Id>,
}

/// `None` leaves a field unchanged; `Some(None)` clears the icon or unlinks the project.
#[derive(Clone, Debug, Default)]
pub(crate) struct UpdateDrive {
    pub(crate) expected_version: u64,
    pub(crate) name: Option<String>,
    pub(crate) icon: Option<Option<String>>,
    pub(crate) project_id: Option<Option<Id>>,
}

/// The roles a member of a shared drive can have.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(crate) enum MemberRole {
    Manager,
    Editor,
    Commenter,
    Viewer,
}

impl MemberRole {
    pub(crate) fn as_str(self) -> &'static str {
        match self {
            Self::Manager => "manager",
            Self::Editor => "editor",
            Self::Commenter => "commenter",
            Self::Viewer => "viewer",
        }
    }
}

#[derive(Clone)]
pub(crate) struct DriveRepository {
    database: Database,
}

impl DriveRepository {
    #[must_use]
    pub(crate) fn new(database: Database) -> Self {
        Self { database }
    }

    /// The non-guest member behind a request. A user outside the workspace gets `NotFound`, a guest `Forbidden`.
    pub(crate) async fn actor(&self, workspace_id: Id, user_id: Id) -> Result<Actor, DriveError> {
        match membership::chat_actor(self.database.pool(), workspace_id, user_id).await? {
            None => Err(DriveError::NotFound),
            Some(actor) if actor.is_guest() => Err(DriveError::Forbidden),
            Some(actor) => Ok(actor),
        }
    }

    /// The actor's personal drive, created on first use.
    pub(crate) async fn personal(
        &self,
        workspace_id: Id,
        actor: &Actor,
    ) -> Result<DriveRecord, DriveError> {
        let mut connection = self.database.pool().acquire().await?;
        if let Some(mut drive) = personal_row(&mut connection, workspace_id, actor.user_id).await? {
            drive.role = Some(DriveRole::Owner);
            return Ok(drive);
        }
        drop(connection);
        let now = TimestampMillis::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        // Two first requests can race: the unique index lets one insert and the other read.
        sqlx::query(
            "INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, created_at, updated_at, version) \
             VALUES ($1, $2, 'personal', $3, $3, $4, $4, 0) ON CONFLICT DO NOTHING",
        )
        .bind(Id::new_v7().to_string())
        .bind(workspace_id.to_string())
        .bind(actor.user_id.to_string())
        .bind(now.as_millis())
        .execute(&mut *tx)
        .await?;
        let drive = personal_row(&mut tx, workspace_id, actor.user_id).await?;
        tx.commit().await?;
        let mut drive = drive.ok_or(DriveError::NotFound)?;
        drive.role = Some(DriveRole::Owner);
        Ok(drive)
    }

    /// The personal drive, then the shared drives the actor has a role on, by name.
    pub(crate) async fn list_for(
        &self,
        workspace_id: Id,
        actor: &Actor,
    ) -> Result<Vec<DriveRecord>, DriveError> {
        let mut drives = vec![self.personal(workspace_id, actor).await?];
        // The roles come with the rows: one query, however many shared drives the workspace has.
        let rows = sqlx::query(sqlx::AssertSqlSafe(format!(
            "SELECT {DRIVE_COLUMNS}, {} FROM drives WHERE workspace_id = $1 AND kind = 'shared' \
             AND deleted_at IS NULL ORDER BY lower(name), id",
            access::shared_drive_role_columns("$2")
        )))
        .bind(workspace_id.to_string())
        .bind(actor.user_id.to_string())
        .fetch_all(self.database.pool())
        .await?;
        for row in rows {
            if let Some(role) = access::shared_drive_role_of(actor, &row)? {
                let mut drive = drive_from_row(&row)?;
                drive.role = Some(role);
                drives.push(drive);
            }
        }
        Ok(drives)
    }

    /// Creates a shared drive; the creator becomes its manager.
    pub(crate) async fn create_shared(
        &self,
        workspace_id: Id,
        actor: &Actor,
        create: CreateDrive,
        request_id: &str,
    ) -> Result<DriveRecord, DriveError> {
        let name = name(create.name)?;
        let icon = create.icon.map(icon).transpose()?;
        let id = Id::new_v7();
        let now = TimestampMillis::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        if let Some(project_id) = create.project_id {
            check_link(&mut tx, workspace_id, actor, project_id, None).await?;
        }
        let inserted = sqlx::query(
            "INSERT INTO drives (id, workspace_id, kind, name, icon, project_id, created_by, created_at, updated_at, \
             version) VALUES ($1, $2, 'shared', $3, $4, $5, $6, $7, $7, 0)",
        )
        .bind(id.to_string())
        .bind(workspace_id.to_string())
        .bind(&name)
        .bind(&icon)
        .bind(create.project_id.map(|project| project.to_string()))
        .bind(actor.user_id.to_string())
        .bind(now.as_millis())
        .execute(&mut *tx)
        .await;
        map_unique(inserted)?;
        sqlx::query(
            "INSERT INTO drive_members (drive_id, user_id, role, added_by, created_at) \
             VALUES ($1, $2, 'manager', $2, $3)",
        )
        .bind(id.to_string())
        .bind(actor.user_id.to_string())
        .bind(now.as_millis())
        .execute(&mut *tx)
        .await?;
        record(
            &mut tx,
            workspace_id,
            actor,
            "drive.created",
            id,
            request_id,
            json!({ "project_id": create.project_id }),
            now,
        )
        .await?;
        let recipients = drive_audience(&mut tx, workspace_id, id).await?;
        let drive = drive_row(&mut tx, workspace_id, id).await?;
        tx.commit().await?;
        events::publish(
            &self.database,
            workspace_id,
            recipients,
            DriveChange::DriveCreated(id),
        )
        .await;
        let mut drive = drive.ok_or(DriveError::NotFound)?;
        drive.role = Some(DriveRole::Manager);
        Ok(drive)
    }

    /// Renames a shared drive, sets its icon or links it to a project (or unlinks it). Needs the manager role.
    pub(crate) async fn update(
        &self,
        workspace_id: Id,
        actor: &Actor,
        drive_id: Id,
        update: UpdateDrive,
        request_id: &str,
        admin: bool,
    ) -> Result<DriveRecord, DriveError> {
        let now = TimestampMillis::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let role = require_manager(&mut tx, workspace_id, actor, drive_id, admin).await?;
        let current = drive_row(&mut tx, workspace_id, drive_id)
            .await?
            .ok_or(DriveError::NotFound)?;
        if current.kind != "shared" {
            return Err(DriveError::Validation("drive"));
        }
        if update.expected_version != current.version {
            return Err(version_conflict(&current, role)?);
        }
        let new_name = match update.name {
            Some(value) => Some(name(value)?),
            None => current.name.clone(),
        };
        let new_icon = match update.icon {
            Some(Some(value)) => Some(icon(value)?),
            Some(None) => None,
            None => current.icon.clone(),
        };
        let new_project = update.project_id.unwrap_or(current.project_id);
        if let Some(project_id) = new_project.filter(|project| current.project_id != Some(*project))
        {
            check_link(&mut tx, workspace_id, actor, project_id, Some(drive_id)).await?;
        }
        let updated = sqlx::query(
            "UPDATE drives SET name = $1, icon = $2, project_id = $3, updated_at = $4, version = version + 1 \
             WHERE id = $5 AND workspace_id = $6 AND version = $7",
        )
        .bind(&new_name)
        .bind(&new_icon)
        .bind(new_project.map(|project| project.to_string()))
        .bind(now.as_millis())
        .bind(drive_id.to_string())
        .bind(workspace_id.to_string())
        .bind(update.expected_version as i64)
        .execute(&mut *tx)
        .await;
        map_unique(updated)?;
        record(
            &mut tx,
            workspace_id,
            actor,
            "drive.updated",
            drive_id,
            request_id,
            json!({ "project_id": new_project }),
            now,
        )
        .await?;
        // Linking or unlinking a project changes who sees the drive: tell both the old and the new audience.
        let mut recipients = drive_audience(&mut tx, workspace_id, drive_id).await?;
        let drive = drive_row(&mut tx, workspace_id, drive_id)
            .await?
            .ok_or(DriveError::NotFound)?;
        if drive.project_id != current.project_id {
            // Read before the commit: nothing after it may fail the request.
            recipients.extend(users_of_unlinked(&mut tx, workspace_id, &current).await?);
            recipients.sort();
            recipients.dedup();
        }
        tx.commit().await?;
        let mut shown = drive.clone();
        shown.role = role;
        events::publish(
            &self.database,
            workspace_id,
            recipients,
            DriveChange::DriveUpdated(drive_id),
        )
        .await;
        Ok(shown)
    }

    /// Sets the role of a member of a shared drive; `None` removes the member. Needs the manager role.
    #[allow(clippy::too_many_arguments)]
    pub(crate) async fn set_member(
        &self,
        workspace_id: Id,
        actor: &Actor,
        drive_id: Id,
        user_id: Id,
        role: Option<MemberRole>,
        request_id: &str,
        admin: bool,
    ) -> Result<Option<DriveMemberRecord>, DriveError> {
        let now = TimestampMillis::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        require_manager(&mut tx, workspace_id, actor, drive_id, admin).await?;
        let kind: Option<String> =
            sqlx::query_scalar("SELECT kind FROM drives WHERE id = $1 AND workspace_id = $2")
                .bind(drive_id.to_string())
                .bind(workspace_id.to_string())
                .fetch_optional(&mut *tx)
                .await?;
        if kind.as_deref() != Some("shared") {
            return Err(DriveError::Validation("drive"));
        }
        // The drive keeps a manager: the last one cannot leave or step down.
        if role != Some(MemberRole::Manager) {
            let managers: i64 = sqlx::query_scalar(
                "SELECT COUNT(*) FROM drive_members WHERE drive_id = $1 AND role = 'manager' \
                 AND user_id <> $2",
            )
            .bind(drive_id.to_string())
            .bind(user_id.to_string())
            .fetch_one(&mut *tx)
            .await?;
            let is_manager: Option<String> = sqlx::query_scalar(
                "SELECT role FROM drive_members WHERE drive_id = $1 AND user_id = $2 AND role = 'manager'",
            )
            .bind(drive_id.to_string())
            .bind(user_id.to_string())
            .fetch_optional(&mut *tx)
            .await?;
            if is_manager.is_some() && managers == 0 {
                return Err(DriveError::Conflict("last_manager"));
            }
        }
        let Some(role) = role else {
            let removed =
                sqlx::query("DELETE FROM drive_members WHERE drive_id = $1 AND user_id = $2")
                    .bind(drive_id.to_string())
                    .bind(user_id.to_string())
                    .execute(&mut *tx)
                    .await?
                    .rows_affected();
            if removed == 0 {
                return Err(DriveError::NotFound);
            }
            record(
                &mut tx,
                workspace_id,
                actor,
                "drive.member_removed",
                drive_id,
                request_id,
                json!({ "user_id": user_id }),
                now,
            )
            .await?;
            let mut recipients = drive_audience(&mut tx, workspace_id, drive_id).await?;
            tx.commit().await?;
            // The removed user may keep access through the project; the event is right either way, as
            // the client refetches the drive list.
            recipients.push(user_id);
            recipients.sort();
            recipients.dedup();
            events::publish(
                &self.database,
                workspace_id,
                recipients,
                DriveChange::DriveMembersChanged(drive_id),
            )
            .await;
            return Ok(None);
        };
        // Only non-guest members of this workspace can be members of a drive.
        if membership::actor(&mut *tx, workspace_id, user_id)
            .await?
            .is_none()
        {
            return Err(DriveError::Validation("user_id"));
        }
        let existed = member_row(&mut tx, drive_id, user_id).await?.is_some();
        sqlx::query(
            "INSERT INTO drive_members (drive_id, user_id, role, added_by, created_at) \
             VALUES ($1, $2, $3, $4, $5) ON CONFLICT (drive_id, user_id) DO UPDATE SET role = excluded.role",
        )
        .bind(drive_id.to_string())
        .bind(user_id.to_string())
        .bind(role.as_str())
        .bind(actor.user_id.to_string())
        .bind(now.as_millis())
        .execute(&mut *tx)
        .await?;
        if !existed {
            shares::notify_shared(
                &mut tx,
                workspace_id,
                user_id,
                actor,
                &shares::NoticeTarget::Drive(drive_id),
                now,
            )
            .await?;
        }
        record(
            &mut tx,
            workspace_id,
            actor,
            "drive.member_set",
            drive_id,
            request_id,
            json!({ "user_id": user_id, "role": role.as_str() }),
            now,
        )
        .await?;
        let member = member_row(&mut tx, drive_id, user_id).await?;
        let recipients = drive_audience(&mut tx, workspace_id, drive_id).await?;
        tx.commit().await?;
        events::publish(
            &self.database,
            workspace_id,
            recipients,
            DriveChange::DriveMembersChanged(drive_id),
        )
        .await;
        Ok(Some(member.ok_or(DriveError::NotFound)?))
    }

    /// The members of a drive, managers first. Any role on the drive may read them.
    pub(crate) async fn members(
        &self,
        workspace_id: Id,
        actor: &Actor,
        drive_id: Id,
    ) -> Result<Vec<DriveMemberRecord>, DriveError> {
        let mut connection = self.database.pool().acquire().await?;
        if access::role_on_drive(&mut connection, workspace_id, actor, drive_id)
            .await?
            .is_none()
        {
            return Err(DriveError::NotFound);
        }
        let rows = sqlx::query(
            "SELECT drive_id, user_id, role, added_by, created_at FROM drive_members WHERE drive_id = $1 \
             ORDER BY CASE role WHEN 'manager' THEN 0 WHEN 'editor' THEN 1 WHEN 'commenter' THEN 2 ELSE 3 END, \
             created_at, user_id",
        )
        .bind(drive_id.to_string())
        .fetch_all(&mut *connection)
        .await?;
        rows.iter().map(member_from_row).collect()
    }

    /// Deletes a shared drive: it disappears at once and the retention purge deletes its files after 30 days.
    /// Needs the manager role.
    pub(crate) async fn trash_drive(
        &self,
        workspace_id: Id,
        actor: &Actor,
        drive_id: Id,
        expected_version: u64,
        request_id: &str,
    ) -> Result<(), DriveError> {
        let now = TimestampMillis::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let role = require_manager(&mut tx, workspace_id, actor, drive_id, false).await?;
        let current = drive_row(&mut tx, workspace_id, drive_id)
            .await?
            .ok_or(DriveError::NotFound)?;
        if current.kind != "shared" {
            return Err(DriveError::Validation("drive"));
        }
        if expected_version != current.version {
            return Err(version_conflict(&current, role)?);
        }
        // Who sees the drive is decided before it goes: nobody has a role on a trashed drive. Share holders lose
        // the shared items too.
        let mut recipients = drive_audience(&mut tx, workspace_id, drive_id).await?;
        recipients.extend(share_holders(&mut tx, drive_id).await?);
        recipients.sort_unstable();
        recipients.dedup();
        // There is no restore: the retention purge deletes the drive and its files 30 days later. The project
        // is free for a new drive at once, and the pending uploads expire now, so the hourly job aborts their
        // staging (no storage call runs in a write transaction).
        sqlx::query(
            "UPDATE drive_uploads SET expires_at = $1, lease_until = NULL WHERE drive_id = $2 AND item_id IS NULL",
        )
        .bind(now.as_millis())
        .bind(drive_id.to_string())
        .execute(&mut *tx)
        .await?;
        sqlx::query(
            "UPDATE drives SET deleted_at = $1, updated_at = $1, project_id = NULL, version = version + 1 \
             WHERE id = $2 AND workspace_id = $3 AND version = $4",
        )
        .bind(now.as_millis())
        .bind(drive_id.to_string())
        .bind(workspace_id.to_string())
        .bind(expected_version as i64)
        .execute(&mut *tx)
        .await?;
        record(
            &mut tx,
            workspace_id,
            actor,
            "drive.trashed",
            drive_id,
            request_id,
            json!({}),
            now,
        )
        .await?;
        tx.commit().await?;
        events::publish(
            &self.database,
            workspace_id,
            recipients,
            DriveChange::DriveRemoved(drive_id),
        )
        .await;
        Ok(())
    }
}

/// Everyone who had access through the project the drive was linked to before the update.
async fn users_of_unlinked(
    conn: &mut AnyConnection,
    workspace_id: Id,
    before: &DriveRecord,
) -> Result<Vec<Id>, DriveError> {
    let Some(project_id) = before.project_id else {
        return Ok(Vec::new());
    };
    let linked = access::linked_project_sql("$2", "memberships.user_id");
    let rows: Vec<String> = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "SELECT memberships.user_id FROM memberships WHERE memberships.workspace_id = $1 \
         AND memberships.role <> 'guest' AND {linked}"
    )))
    .bind(workspace_id.to_string())
    .bind(project_id.to_string())
    .fetch_all(&mut *conn)
    .await?;
    Ok(rows.iter().filter_map(|id| id.parse().ok()).collect())
}

/// The actor's role on the drive, which must allow managing it. No role at all is `NotFound`, so a drive the
/// user cannot see stays hidden.
///
/// `admin`: the caller is a workspace owner or admin acting through the admin routes. The drive must be a live
/// shared drive of the workspace; no membership is needed, and the role that comes back (`None` without one)
/// is what the admin really has on the content, which these powers do not change.
async fn require_manager(
    conn: &mut AnyConnection,
    workspace_id: Id,
    actor: &Actor,
    drive_id: Id,
    admin: bool,
) -> Result<Option<DriveRole>, DriveError> {
    let role = access::role_on_drive(conn, workspace_id, actor, drive_id).await?;
    if admin {
        let Flag(live) = sqlx::query_scalar(
            "SELECT EXISTS (SELECT 1 FROM drives WHERE id = $1 AND workspace_id = $2 AND kind = 'shared' \
             AND deleted_at IS NULL)",
        )
        .bind(drive_id.to_string())
        .bind(workspace_id.to_string())
        .fetch_one(&mut *conn)
        .await?;
        return if live {
            Ok(role)
        } else {
            Err(DriveError::NotFound)
        };
    }
    match role {
        None => Err(DriveError::NotFound),
        Some(role) if role.can_manage() => Ok(Some(role)),
        Some(_) => Err(DriveError::Forbidden),
    }
}

/// A project can be linked when the actor sees it and no other drive holds it.
async fn check_link(
    conn: &mut AnyConnection,
    workspace_id: Id,
    actor: &Actor,
    project_id: Id,
    drive_id: Option<Id>,
) -> Result<(), DriveError> {
    let scope = ProjectScope::of(actor);
    let Flag(sees) = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "SELECT EXISTS (SELECT 1 FROM projects WHERE id = $1 AND workspace_id = $2 AND deleted_at IS NULL AND {})",
        scope.project("projects.id")
    )))
    .bind(project_id.to_string())
    .bind(workspace_id.to_string())
    .fetch_one(&mut *conn)
    .await?;
    if !sees {
        return Err(DriveError::Validation("project_id"));
    }
    let Flag(taken) = sqlx::query_scalar(
        "SELECT EXISTS (SELECT 1 FROM drives WHERE project_id = $1 AND deleted_at IS NULL \
         AND id IS DISTINCT FROM $2)",
    )
    .bind(project_id.to_string())
    .bind(drive_id.map(|id| id.to_string()))
    .fetch_one(&mut *conn)
    .await?;
    if taken {
        return Err(DriveError::Conflict("project_has_drive"));
    }
    Ok(())
}

/// A unique violation on `drives.project_id` that slipped past `check_link` (a race) is the same conflict.
fn map_unique(result: Result<sqlx::any::AnyQueryResult, sqlx::Error>) -> Result<(), DriveError> {
    match result {
        Ok(_) => Ok(()),
        Err(sqlx::Error::Database(error)) if error.is_unique_violation() => {
            Err(DriveError::Conflict("project_has_drive"))
        }
        Err(error) => Err(error.into()),
    }
}

fn version_conflict(
    current: &DriveRecord,
    role: Option<DriveRole>,
) -> Result<DriveError, DriveError> {
    let mut shown = current.clone();
    shown.role = role;
    let value =
        serde_json::to_value(&shown).map_err(|error| sqlx::Error::Encode(Box::new(error)))?;
    Ok(DriveError::VersionConflict {
        current: Box::new(value),
    })
}

fn name(value: String) -> Result<String, DriveError> {
    let value = value.trim().to_owned();
    if value.is_empty() || value.chars().count() > NAME_LIMIT || value.chars().any(char::is_control)
    {
        return Err(DriveError::Validation("name"));
    }
    Ok(value)
}

fn icon(value: String) -> Result<String, DriveError> {
    let value = value.trim().to_owned();
    if value.is_empty() || value.chars().count() > ICON_LIMIT || value.chars().any(char::is_control)
    {
        return Err(DriveError::Validation("icon"));
    }
    Ok(value)
}

#[allow(clippy::too_many_arguments)]
async fn record(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    actor: &Actor,
    action: &str,
    drive_id: Id,
    request_id: &str,
    metadata: Value,
    now: TimestampMillis,
) -> Result<(), DriveError> {
    audit::record(
        tx,
        workspace_id,
        Some(actor.user_id),
        action,
        AuditOutcome::Success,
        "drive",
        Some(drive_id),
        request_id,
        metadata,
        now,
    )
    .await?;
    Ok(())
}

/// Every non-guest member who has a role on the drive itself (not through an item share).
pub(super) async fn drive_audience(
    conn: &mut AnyConnection,
    workspace_id: Id,
    drive_id: Id,
) -> Result<Vec<Id>, DriveError> {
    let linked = access::linked_project_sql("drive_audience.project_id", "memberships.user_id");
    let rows: Vec<String> = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "SELECT DISTINCT memberships.user_id FROM memberships \
         JOIN drives AS drive_audience ON drive_audience.id = $1 \
         WHERE memberships.workspace_id = $2 AND memberships.role <> 'guest' \
         AND drive_audience.workspace_id = $2 AND ( \
         (drive_audience.kind = 'personal' AND drive_audience.owner_user_id = memberships.user_id) \
         OR (drive_audience.kind = 'shared' AND EXISTS (SELECT 1 FROM drive_members \
         WHERE drive_members.drive_id = drive_audience.id AND drive_members.user_id = memberships.user_id)) \
         OR (drive_audience.kind = 'shared' AND drive_audience.project_id IS NOT NULL AND {linked}))"
    )))
    .bind(drive_id.to_string())
    .bind(workspace_id.to_string())
    .fetch_all(&mut *conn)
    .await?;
    Ok(rows.iter().filter_map(|id| id.parse().ok()).collect())
}

async fn drive_row(
    conn: &mut AnyConnection,
    workspace_id: Id,
    drive_id: Id,
) -> Result<Option<DriveRecord>, DriveError> {
    let row = sqlx::query(sqlx::AssertSqlSafe(format!(
        "SELECT {DRIVE_COLUMNS} FROM drives WHERE id = $1 AND workspace_id = $2"
    )))
    .bind(drive_id.to_string())
    .bind(workspace_id.to_string())
    .fetch_optional(&mut *conn)
    .await?;
    row.as_ref().map(drive_from_row).transpose()
}

/// The live personal drive of a user. A person who is added to the workspace again gets the old drive back when
/// nobody deleted it as an orphan; after an admin deleted it, the next request creates a fresh, empty one.
async fn personal_row(
    conn: &mut AnyConnection,
    workspace_id: Id,
    user_id: Id,
) -> Result<Option<DriveRecord>, DriveError> {
    let row = sqlx::query(sqlx::AssertSqlSafe(format!(
        "SELECT {DRIVE_COLUMNS} FROM drives WHERE workspace_id = $1 AND kind = 'personal' AND owner_user_id = $2 \
         AND deleted_at IS NULL"
    )))
    .bind(workspace_id.to_string())
    .bind(user_id.to_string())
    .fetch_optional(&mut *conn)
    .await?;
    row.as_ref().map(drive_from_row).transpose()
}

async fn member_row(
    conn: &mut AnyConnection,
    drive_id: Id,
    user_id: Id,
) -> Result<Option<DriveMemberRecord>, DriveError> {
    let row = sqlx::query(
        "SELECT drive_id, user_id, role, added_by, created_at FROM drive_members \
         WHERE drive_id = $1 AND user_id = $2",
    )
    .bind(drive_id.to_string())
    .bind(user_id.to_string())
    .fetch_optional(&mut *conn)
    .await?;
    row.as_ref().map(member_from_row).transpose()
}

fn parse_id(value: String) -> Result<Id, sqlx::Error> {
    value
        .parse()
        .map_err(|error| sqlx::Error::Decode(Box::new(error)))
}

fn drive_from_row(row: &sqlx::any::AnyRow) -> Result<DriveRecord, DriveError> {
    Ok(DriveRecord {
        id: parse_id(row.get("id"))?,
        workspace_id: parse_id(row.get("workspace_id"))?,
        kind: row.get("kind"),
        owner_user_id: row
            .get::<Option<String>, _>("owner_user_id")
            .map(parse_id)
            .transpose()?,
        name: row.get("name"),
        icon: row.get("icon"),
        project_id: row
            .get::<Option<String>, _>("project_id")
            .map(parse_id)
            .transpose()?,
        created_by: parse_id(row.get("created_by"))?,
        created_at: TimestampMillis::from_millis(row.get("created_at")),
        updated_at: TimestampMillis::from_millis(row.get("updated_at")),
        deleted_at: row
            .get::<Option<i64>, _>("deleted_at")
            .map(TimestampMillis::from_millis),
        version: u64::try_from(row.get::<i64, _>("version"))
            .map_err(|error| sqlx::Error::Decode(Box::new(error)))?,
        role: None,
    })
}

fn member_from_row(row: &sqlx::any::AnyRow) -> Result<DriveMemberRecord, DriveError> {
    Ok(DriveMemberRecord {
        drive_id: parse_id(row.get("drive_id"))?,
        user_id: parse_id(row.get("user_id"))?,
        role: row.get("role"),
        added_by: parse_id(row.get("added_by"))?,
        created_at: TimestampMillis::from_millis(row.get("created_at")),
    })
}
