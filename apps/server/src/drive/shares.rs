//! Item shares: who an item (and everything below it) is shared with, and the notices that a new share sends.
//!
//! Every write takes `workspace_transaction`: a share reads and writes the rows of one workspace, and a
//! notice is one row guarded by its unique `dedupe_key`. The role is read inside the transaction, through
//! `access`. The push goes out after the commit, through the inbox pipeline (`PushService::push_inbox`), and
//! the live events after it. A share can only give `editor`, `commenter` or `viewer`: nobody shares an item
//! as manager, so an editor never gives more than the editor role they have.
//!
//! Targets: a non-guest member of the workspace. A guest or a user outside the workspace is a 422, as is the
//! actor themselves.

use std::collections::HashMap;

use orbit_domain::Actor;
use orbit_platform::{Database, Id, Row, TimestampMillis};
use serde::Serialize;
use serde_json::json;
use sqlx::AnyConnection;
use utoipa::ToSchema;

use super::access::{self, DriveRole, ITEM_CHAIN_CTE};
use super::drives::DriveError;
use super::events::{self, DriveChange};
use super::items::{
    ITEM_COLUMNS, ItemPage, decode_cursor, encode_cursor, item_from_row, item_row, parse_id, record,
};
use super::model::{DriveMemberRecord, DriveShareRecord};
use crate::repositories::membership;
use crate::repositories::project_access::ProjectScope;

const DEFAULT_PAGE: usize = 100;
const MAX_PAGE: usize = 200;

/// The roles an item can be shared with.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(crate) enum ShareRole {
    Editor,
    Commenter,
    Viewer,
}

impl ShareRole {
    pub(crate) fn as_str(self) -> &'static str {
        match self {
            Self::Editor => "editor",
            Self::Commenter => "commenter",
            Self::Viewer => "viewer",
        }
    }
}

/// The project a shared drive is linked to.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[schema(as = DriveProjectRef)]
pub(crate) struct ProjectRef {
    #[schema(value_type = String)]
    pub(crate) id: Id,
    pub(crate) name: String,
}

/// A share on an ancestor folder, which reaches the item too.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[schema(as = DriveInheritedShare)]
pub(crate) struct InheritedShare {
    #[schema(value_type = String)]
    pub(crate) from_item_id: Id,
    #[schema(value_type = String)]
    pub(crate) user_id: Id,
    pub(crate) role: String,
}

/// Who can reach an item, and how.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[schema(as = DriveAccessList)]
pub(crate) struct AccessList {
    /// Shares on the item itself.
    pub(crate) shares: Vec<DriveShareRecord>,
    /// The members of the item's shared drive. Empty for a user who reaches the item only through a share.
    pub(crate) drive_members: Vec<DriveMemberRecord>,
    /// The project that the drive is linked to (everyone who sees it is an editor).
    #[schema(required = true)]
    pub(crate) project: Option<ProjectRef>,
    /// Shares on ancestor folders. For a user who reaches the item only through a share, only the ones from
    /// the shared folder down.
    pub(crate) inherited: Vec<InheritedShare>,
}

/// What a notice is about.
pub(super) enum NoticeTarget {
    /// An item that was shared with the recipient.
    Item(Id),
    /// A shared drive that the recipient was added to.
    Drive(Id),
}

/// Inserts the "shared with you" notice of `recipient` unless one with the same key exists. The push follows
/// from the inbox pipeline. Call it inside the transaction of the change; nobody is notified of what they did
/// themselves.
pub(super) async fn notify_shared(
    conn: &mut AnyConnection,
    workspace_id: Id,
    recipient: Id,
    actor: &Actor,
    target: &NoticeTarget,
    now: TimestampMillis,
) -> Result<(), sqlx::Error> {
    if recipient == actor.user_id {
        return Ok(());
    }
    let (item, drive, key) = match target {
        NoticeTarget::Item(item) => (
            Some(item.to_string()),
            None,
            format!("drive_shared:{item}:{recipient}"),
        ),
        NoticeTarget::Drive(drive) => (
            None,
            Some(drive.to_string()),
            format!("drive_member:{drive}:{recipient}"),
        ),
    };
    sqlx::query(
        "INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, kind, dedupe_key, \
         created_at, drive_item_id, drive_id) VALUES ($1, $2, $3, $4, 'drive_shared', $5, $6, $7, $8) \
         ON CONFLICT (dedupe_key) DO NOTHING",
    )
    .bind(Id::new_v7().to_string())
    .bind(workspace_id.to_string())
    .bind(recipient.to_string())
    .bind(actor.user_id.to_string())
    .bind(key)
    .bind(now.as_millis())
    .bind(item)
    .bind(drive)
    .execute(&mut *conn)
    .await?;
    Ok(())
}

#[derive(Clone)]
pub(crate) struct ShareRepository {
    database: Database,
}

impl ShareRepository {
    #[must_use]
    pub(crate) fn new(database: Database) -> Self {
        Self { database }
    }

    /// Shares the item with `user_id` (`Some`), changes their role, or ends the share (`None`). Needs the
    /// editor role on the item. A new share notifies the user once.
    pub(crate) async fn set(
        &self,
        workspace_id: Id,
        actor: &Actor,
        item_id: Id,
        user_id: Id,
        role: Option<ShareRole>,
        request_id: &str,
    ) -> Result<Option<DriveShareRecord>, DriveError> {
        let now = TimestampMillis::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let own = access::role_on_item(&mut tx, workspace_id, actor, item_id)
            .await?
            .ok_or(DriveError::NotFound)?;
        if !own.can_share() {
            return Err(DriveError::Forbidden);
        }
        let item = item_row(&mut tx, workspace_id, item_id)
            .await?
            .ok_or(DriveError::NotFound)?;
        let Some(role) = role else {
            let removed =
                sqlx::query("DELETE FROM drive_shares WHERE item_id = $1 AND user_id = $2")
                    .bind(item_id.to_string())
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
                "drive.unshared",
                item_id,
                request_id,
                json!({ "user_id": user_id }),
                now,
            )
            .await?;
            let mut recipients = access::audience(&mut tx, workspace_id, item_id).await?;
            tx.commit().await?;
            let lost = !recipients.contains(&user_id);
            self.publish(workspace_id, &mut recipients, &item, user_id, lost)
                .await;
            return Ok(None);
        };
        if item.trashed_at.is_some() {
            return Err(DriveError::Unprocessable("item_trashed"));
        }
        if user_id == actor.user_id {
            return Err(DriveError::Unprocessable("share_with_self"));
        }
        match membership::chat_actor(&mut *tx, workspace_id, user_id).await? {
            None => return Err(DriveError::Validation("user_id")),
            Some(target) if target.is_guest() => {
                return Err(DriveError::Unprocessable("share_guest"));
            }
            Some(_) => {}
        }
        sqlx::query(
            "INSERT INTO drive_shares (item_id, user_id, role, shared_by, created_at) \
             VALUES ($1, $2, $3, $4, $5) ON CONFLICT (item_id, user_id) DO UPDATE SET \
             role = excluded.role, shared_by = excluded.shared_by",
        )
        .bind(item_id.to_string())
        .bind(user_id.to_string())
        .bind(role.as_str())
        .bind(actor.user_id.to_string())
        .bind(now.as_millis())
        .execute(&mut *tx)
        .await?;
        notify_shared(
            &mut tx,
            workspace_id,
            user_id,
            actor,
            &NoticeTarget::Item(item_id),
            now,
        )
        .await?;
        record(
            &mut tx,
            workspace_id,
            actor,
            "drive.shared",
            item_id,
            request_id,
            json!({ "user_id": user_id, "role": role.as_str(), "name": item.name }),
            now,
        )
        .await?;
        let share = share_row(&mut tx, item_id, user_id).await?;
        let mut recipients = access::audience(&mut tx, workspace_id, item_id).await?;
        tx.commit().await?;
        self.publish(workspace_id, &mut recipients, &item, user_id, false)
            .await;
        Ok(Some(share.ok_or(DriveError::NotFound)?))
    }

    /// Tells the users who see the item that its shares changed; `lost` also tells the user whose access
    /// ended that the item is gone from their view.
    async fn publish(
        &self,
        workspace_id: Id,
        recipients: &mut Vec<Id>,
        item: &super::model::DriveItemRecord,
        user_id: Id,
        lost: bool,
    ) {
        if lost {
            events::publish(
                &self.database,
                workspace_id,
                vec![user_id],
                DriveChange::ItemRemoved {
                    drive_id: item.drive_id,
                    item_id: item.id,
                },
            )
            .await;
        }
        events::publish(
            &self.database,
            workspace_id,
            std::mem::take(recipients),
            DriveChange::ItemChanged {
                drive_id: item.drive_id,
                item_id: item.id,
            },
        )
        .await;
    }

    /// Who can reach the item. Any role on the item may read it.
    pub(crate) async fn list(
        &self,
        workspace_id: Id,
        actor: &Actor,
        item_id: Id,
    ) -> Result<AccessList, DriveError> {
        let mut conn = self.database.pool().acquire().await?;
        access::role_on_item(&mut conn, workspace_id, actor, item_id)
            .await?
            .ok_or(DriveError::NotFound)?;
        let item = item_row(&mut conn, workspace_id, item_id)
            .await?
            .ok_or(DriveError::NotFound)?;
        let rows = sqlx::query(
            "SELECT item_id, user_id, role, shared_by, created_at FROM drive_shares WHERE item_id = $1 \
             ORDER BY created_at, user_id",
        )
        .bind(item_id.to_string())
        .fetch_all(&mut *conn)
        .await?;
        let shares = rows
            .iter()
            .map(share_from_row)
            .collect::<Result<Vec<_>, _>>()?;
        // A user who reaches the item only through a share sees neither the drive's members nor the
        // shares above the folder that was shared with them.
        let on_drive = access::role_on_drive(&mut conn, workspace_id, actor, item.drive_id)
            .await?
            .is_some();
        let mut drive_members = Vec::new();
        let mut project = None;
        let mut limit_depth = None;
        if on_drive {
            let rows = sqlx::query(
                "SELECT drive_id, user_id, role, added_by, created_at FROM drive_members \
                 WHERE drive_id = $1 ORDER BY CASE role WHEN 'manager' THEN 0 WHEN 'editor' THEN 1 \
                 WHEN 'commenter' THEN 2 ELSE 3 END, created_at, user_id",
            )
            .bind(item.drive_id.to_string())
            .fetch_all(&mut *conn)
            .await?;
            for row in &rows {
                drive_members.push(DriveMemberRecord {
                    drive_id: parse_id(row.get("drive_id"))?,
                    user_id: parse_id(row.get("user_id"))?,
                    role: row.get("role"),
                    added_by: parse_id(row.get("added_by"))?,
                    created_at: TimestampMillis::from_millis(row.get("created_at")),
                });
            }
            let scope = ProjectScope::of(actor);
            let row = sqlx::query(sqlx::AssertSqlSafe(format!(
                "SELECT projects.id, projects.name FROM drives \
                 JOIN projects ON projects.id = drives.project_id \
                 WHERE drives.id = $1 AND projects.deleted_at IS NULL AND {}",
                scope.project("projects.id")
            )))
            .bind(item.drive_id.to_string())
            .fetch_optional(&mut *conn)
            .await?;
            if let Some(row) = row {
                project = Some(ProjectRef {
                    id: parse_id(row.get("id"))?,
                    name: row.get("name"),
                });
            }
        } else if let Some(root) =
            access::share_root(&mut conn, workspace_id, actor, item_id).await?
        {
            let depth: Option<i64> = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
                "{ITEM_CHAIN_CTE} SELECT depth FROM chain WHERE id = $2"
            )))
            .bind(item_id.to_string())
            .bind(root.to_string())
            .fetch_optional(&mut *conn)
            .await?;
            limit_depth = depth;
        }
        let rows = sqlx::query(sqlx::AssertSqlSafe(format!(
            "{ITEM_CHAIN_CTE} SELECT drive_shares.item_id, drive_shares.user_id, drive_shares.role, \
             chain.depth FROM drive_shares JOIN chain ON chain.id = drive_shares.item_id \
             WHERE chain.depth > 0 ORDER BY chain.depth, drive_shares.user_id"
        )))
        .bind(item_id.to_string())
        .fetch_all(&mut *conn)
        .await?;
        let mut inherited = Vec::new();
        for row in &rows {
            if limit_depth.is_some_and(|limit| row.get::<i64, _>("depth") > limit) {
                continue;
            }
            inherited.push(InheritedShare {
                from_item_id: parse_id(row.get("item_id"))?,
                user_id: parse_id(row.get("user_id"))?,
                role: row.get("role"),
            });
        }
        Ok(AccessList {
            shares,
            drive_members,
            project,
            inherited,
        })
    }

    /// The live items with a share on them for the caller (not the ones reached through a drive role or a
    /// folder above), newest share first. The role is the highest of the share and the caller's drive role.
    pub(crate) async fn shared_with_me(
        &self,
        workspace_id: Id,
        actor: &Actor,
        cursor: Option<&str>,
        limit: usize,
    ) -> Result<ItemPage, DriveError> {
        let limit = if limit == 0 {
            DEFAULT_PAGE
        } else {
            limit.min(MAX_PAGE)
        };
        let after = cursor
            .map(|cursor| {
                let (_, key, id) = decode_cursor(cursor).ok_or(DriveError::Validation("cursor"))?;
                let created: i64 = key.parse().map_err(|_| DriveError::Validation("cursor"))?;
                Ok::<_, DriveError>((created, id))
            })
            .transpose()?;
        let columns: Vec<String> = ITEM_COLUMNS
            .split(", ")
            .map(|column| format!("drive_items.{column}"))
            .collect();
        let mut sql = orbit_platform::SqlBuilder::new(format!(
            "SELECT {}, drive_shares.role AS share_role, drive_shares.created_at AS shared_at FROM drive_shares \
             JOIN drive_items ON drive_items.id = drive_shares.item_id \
             JOIN drives ON drives.id = drive_items.drive_id \
             WHERE drive_shares.user_id = ",
            columns.join(", ")
        ));
        sql.push_bind(actor.user_id.to_string());
        sql.push(" AND drive_items.workspace_id = ")
            .push_bind(workspace_id.to_string());
        sql.push(" AND drive_items.trashed_at IS NULL AND drives.deleted_at IS NULL");
        if let Some((created, id)) = after {
            sql.push(" AND (drive_shares.created_at < ")
                .push_bind(created);
            sql.push(" OR (drive_shares.created_at = ")
                .push_bind(created);
            sql.push(" AND drive_items.id < ").push_bind(id);
            sql.push("))");
        }
        sql.push(" ORDER BY drive_shares.created_at DESC, drive_items.id DESC LIMIT ")
            .push_bind(i64::try_from(limit + 1).unwrap_or(i64::MAX));
        let mut conn = self.database.pool().acquire().await?;
        let rows = sql.build().fetch_all(&mut *conn).await?;
        let overflow = rows.len() > limit;
        let mut drive_roles: HashMap<Id, Option<DriveRole>> = HashMap::new();
        let mut items = Vec::new();
        let mut last = None;
        for row in rows.iter().take(limit) {
            let mut item = item_from_row(row)?;
            let share = DriveRole::parse(&row.get::<String, _>("share_role"));
            if let std::collections::hash_map::Entry::Vacant(entry) =
                drive_roles.entry(item.drive_id)
            {
                entry.insert(
                    access::role_on_drive(&mut conn, workspace_id, actor, item.drive_id).await?,
                );
            }
            item.role = share.max(drive_roles[&item.drive_id]);
            last = Some((row.get::<i64, _>("shared_at"), item.id));
            items.push(item);
        }
        let next_cursor = match (overflow, last) {
            (true, Some((shared_at, id))) => Some(encode_cursor(0, &shared_at.to_string(), id)),
            _ => None,
        };
        Ok(ItemPage { items, next_cursor })
    }
}

async fn share_row(
    conn: &mut AnyConnection,
    item_id: Id,
    user_id: Id,
) -> Result<Option<DriveShareRecord>, DriveError> {
    let row = sqlx::query(
        "SELECT item_id, user_id, role, shared_by, created_at FROM drive_shares \
         WHERE item_id = $1 AND user_id = $2",
    )
    .bind(item_id.to_string())
    .bind(user_id.to_string())
    .fetch_optional(&mut *conn)
    .await?;
    row.as_ref().map(share_from_row).transpose()
}

fn share_from_row(row: &sqlx::any::AnyRow) -> Result<DriveShareRecord, DriveError> {
    Ok(DriveShareRecord {
        item_id: parse_id(row.get("item_id"))?,
        user_id: parse_id(row.get("user_id"))?,
        role: row.get("role"),
        shared_by: parse_id(row.get("shared_by"))?,
        created_at: TimestampMillis::from_millis(row.get("created_at")),
    })
}
