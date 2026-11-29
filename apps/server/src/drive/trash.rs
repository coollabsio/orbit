//! The trash of a drive: trash, restore, delete forever and empty.
//!
//! Trashing a folder marks its whole subtree (`trashed_root_id` is the item the user trashed). Restoring clears
//! the mark of the subtree. A retention job deletes a trash root 30 days after `trashed_at`; the children go with
//! it by CASCADE. Every write takes `workspace_transaction`; roles are read inside it, through `access`.

use std::collections::HashSet;

use orbit_domain::Actor;
use orbit_platform::{Database, Id, TimestampMillis};
use serde_json::json;
use sqlx::AnyConnection;

use super::access::{self, DriveRole};
use super::drives::DriveError;
use super::events::{self, DriveChange};
use super::items::{
    ITEM_COLUMNS, MAX_DEPTH, MAX_MOVE_ITEMS, chain_stats, editable_item, item_from_row, item_row,
    live_item, parse_id, publish_changed, record, subtree_height, unique_name_with,
};
use super::model::DriveItemRecord;

/// Trash roots of one batch when a trash is emptied: each batch is one write transaction.
const EMPTY_BATCH: usize = 200;
/// Rows of a hard delete per write transaction.
pub(crate) const DELETE_CHUNK: i64 = 500;
/// The longest trash list.
const MAX_LIST: i64 = 1_000;
/// How long an item stays in the trash, in milliseconds.
pub(crate) const RETENTION_MILLIS: i64 = 30 * 24 * 60 * 60 * 1_000;

/// The item and all its descendants; `$n` is the placeholder of the item id.
fn subtree_ids(placeholder: &str) -> String {
    format!(
        "WITH RECURSIVE sub(id, depth) AS ( SELECT id, 0 FROM drive_items WHERE id = {placeholder} \
         UNION ALL SELECT child.id, sub.depth + 1 FROM drive_items AS child \
         JOIN sub ON child.parent_id = sub.id WHERE sub.depth < 1000) SELECT id FROM sub"
    )
}

#[derive(Clone)]
pub(crate) struct TrashRepository {
    database: Database,
}

/// Who trashed an item, and the root of that trash.
struct Marks {
    trashed_by: Option<String>,
    trashed_root_id: Option<String>,
}

async fn marks(conn: &mut AnyConnection, item_id: Id) -> Result<Marks, sqlx::Error> {
    let (trashed_by, trashed_root_id): (Option<String>, Option<String>) =
        sqlx::query_as("SELECT trashed_by, trashed_root_id FROM drive_items WHERE id = $1")
            .bind(item_id.to_string())
            .fetch_one(&mut *conn)
            .await?;
    Ok(Marks {
        trashed_by,
        trashed_root_id,
    })
}

impl TrashRepository {
    #[must_use]
    pub(crate) fn new(database: Database) -> Self {
        Self { database }
    }

    /// Moves items (with their subtrees) to the trash. A share-editor may trash inside the shared subtree,
    /// never the shared item itself. Items that an earlier id of the same call already trashed are skipped.
    pub(crate) async fn trash(
        &self,
        workspace_id: Id,
        actor: &Actor,
        ids: Vec<Id>,
        request_id: &str,
    ) -> Result<Vec<DriveItemRecord>, DriveError> {
        let mut seen = HashSet::new();
        let ids: Vec<Id> = ids.into_iter().filter(|id| seen.insert(*id)).collect();
        if ids.is_empty() {
            return Err(DriveError::Validation("item_ids"));
        }
        if ids.len() > MAX_MOVE_ITEMS {
            return Err(DriveError::Unprocessable("too_many_items"));
        }
        let now = TimestampMillis::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let mut roots: HashSet<String> = HashSet::new();
        let mut trashed = Vec::new();
        let mut events = Vec::new();
        for id in ids {
            if item_row(&mut tx, workspace_id, id)
                .await?
                .is_some_and(|item| item.trashed_at.is_some())
                && marks(&mut tx, id)
                    .await?
                    .trashed_root_id
                    .is_some_and(|root| roots.contains(&root))
            {
                continue;
            }
            let (item, role) = editable_item(&mut tx, workspace_id, actor, id).await?;
            if access::write_root(&mut tx, workspace_id, actor, id).await? == Some(id) {
                return Err(DriveError::Forbidden);
            }
            sqlx::query(sqlx::AssertSqlSafe(format!(
                "UPDATE drive_items SET trashed_at = $1, trashed_by = $2, trashed_root_id = $3 \
                 WHERE workspace_id = $4 AND trashed_at IS NULL AND id IN ({})",
                subtree_ids("$5")
            )))
            .bind(now.as_millis())
            .bind(actor.user_id.to_string())
            .bind(id.to_string())
            .bind(workspace_id.to_string())
            .bind(id.to_string())
            .execute(&mut *tx)
            .await?;
            sqlx::query(
                "UPDATE drive_items SET updated_at = $1, version = version + 1 \
                 WHERE id = $2 AND workspace_id = $3",
            )
            .bind(now.as_millis())
            .bind(id.to_string())
            .bind(workspace_id.to_string())
            .execute(&mut *tx)
            .await?;
            roots.insert(id.to_string());
            record(
                &mut tx,
                workspace_id,
                actor,
                "drive.item_trashed",
                id,
                request_id,
                json!({ "drive_id": item.drive_id }),
                now,
            )
            .await?;
            let recipients = access::audience(&mut tx, workspace_id, id).await?;
            let mut row = item_row(&mut tx, workspace_id, id)
                .await?
                .ok_or(DriveError::NotFound)?;
            row.role = Some(role);
            events.push((item.drive_id, id, recipients));
            trashed.push(row);
        }
        tx.commit().await?;
        for (drive_id, item_id, recipients) in events {
            events::publish(
                &self.database,
                workspace_id,
                recipients,
                DriveChange::ItemRemoved { drive_id, item_id },
            )
            .await;
        }
        Ok(trashed)
    }

    /// Restores a trash root with its subtree. The item returns to its parent when that is live and the tree
    /// stays within `MAX_DEPTH`; otherwise it goes to the root of its drive. A name that is taken gets a suffix.
    /// A share-editor restores only what they trashed.
    pub(crate) async fn restore(
        &self,
        workspace_id: Id,
        actor: &Actor,
        item_id: Id,
        request_id: &str,
    ) -> Result<DriveItemRecord, DriveError> {
        let now = TimestampMillis::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let role = access::role_on_item(&mut tx, workspace_id, actor, item_id)
            .await?
            .ok_or(DriveError::NotFound)?;
        let item = item_row(&mut tx, workspace_id, item_id)
            .await?
            .ok_or(DriveError::NotFound)?;
        if !role.can_edit() {
            return Err(DriveError::Forbidden);
        }
        let mark = marks(&mut tx, item_id).await?;
        let share_only = access::write_root(&mut tx, workspace_id, actor, item_id)
            .await?
            .is_some();
        if share_only && mark.trashed_by.as_deref() != Some(&*actor.user_id.to_string()) {
            return Err(DriveError::Forbidden);
        }
        let Some(trashed_at) = item.trashed_at else {
            return Err(DriveError::Unprocessable("not_trashed"));
        };
        if mark.trashed_root_id.as_deref() != Some(&*item_id.to_string()) {
            return Err(DriveError::Unprocessable("not_trashed"));
        }
        if trashed_at.as_millis() <= now.as_millis() - RETENTION_MILLIS {
            // Expired: the next retention run deletes it.
            return Err(DriveError::NotFound);
        }
        let mut parent = item.parent_id;
        if let Some(candidate) = parent {
            let usable = match live_item(&mut tx, workspace_id, candidate).await? {
                Some(folder) if folder.kind == "folder" && folder.drive_id == item.drive_id => {
                    let depth = chain_stats(&mut tx, candidate, candidate).await?.1;
                    depth + subtree_height(&mut tx, item_id).await? <= MAX_DEPTH
                }
                _ => false,
            };
            if !usable {
                parent = None;
            }
        }
        if share_only && parent != item.parent_id {
            // The drive root is outside the share: the user would lose the item.
            return Err(DriveError::Unprocessable("parent_unavailable"));
        }
        let target = match parent {
            Some(parent) => access::role_on_item(&mut tx, workspace_id, actor, parent).await?,
            None => access::role_on_drive(&mut tx, workspace_id, actor, item.drive_id).await?,
        };
        if !target.is_some_and(DriveRole::can_edit) {
            return Err(DriveError::Forbidden);
        }
        let name = unique_name_with(
            &mut tx,
            item.drive_id,
            parent,
            &item.name,
            item.kind != "folder",
        )
        .await?;
        sqlx::query(
            "UPDATE drive_items SET parent_id = $1, name = $2, name_key = $3, trashed_at = NULL, \
             trashed_by = NULL, trashed_root_id = NULL, updated_at = $4, version = version + 1 \
             WHERE id = $5 AND workspace_id = $6",
        )
        .bind(parent.map(|parent| parent.to_string()))
        .bind(&name)
        .bind(name.to_lowercase())
        .bind(now.as_millis())
        .bind(item_id.to_string())
        .bind(workspace_id.to_string())
        .execute(&mut *tx)
        .await?;
        sqlx::query(
            "UPDATE drive_items SET trashed_at = NULL, trashed_by = NULL, trashed_root_id = NULL \
             WHERE trashed_root_id = $1 AND workspace_id = $2",
        )
        .bind(item_id.to_string())
        .bind(workspace_id.to_string())
        .execute(&mut *tx)
        .await?;
        record(
            &mut tx,
            workspace_id,
            actor,
            "drive.item_restored",
            item_id,
            request_id,
            json!({ "drive_id": item.drive_id, "parent_id": parent }),
            now,
        )
        .await?;
        let recipients = access::audience(&mut tx, workspace_id, item_id).await?;
        let restored = item_row(&mut tx, workspace_id, item_id).await?;
        tx.commit().await?;
        publish_changed(
            &self.database,
            workspace_id,
            recipients,
            item.drive_id,
            item_id,
        )
        .await;
        let mut restored = restored.ok_or(DriveError::NotFound)?;
        restored.role = Some(role);
        Ok(restored)
    }

    /// Deletes a trashed item and its subtree for good. Managers and owners only. Files drop their blob
    /// reference with the row; the blob store's cleanup deletes the bytes. The subtree goes in chunks of
    /// `DELETE_CHUNK` rows, deepest first, one write transaction each; the root stays a trash root until its
    /// last row is deleted, so a run that stops midway is finished by calling it again.
    pub(crate) async fn delete_forever(
        &self,
        workspace_id: Id,
        actor: &Actor,
        item_id: Id,
        request_id: &str,
    ) -> Result<(), DriveError> {
        self.purge_root(workspace_id, actor, item_id, request_id, false)
            .await
    }

    /// Deletes one trash root in chunks. `skip_missing`: a root that is already gone is not an error.
    async fn purge_root(
        &self,
        workspace_id: Id,
        actor: &Actor,
        item_id: Id,
        request_id: &str,
        skip_missing: bool,
    ) -> Result<(), DriveError> {
        let mut first = true;
        loop {
            let now = TimestampMillis::now();
            let mut tx = self.database.workspace_transaction(workspace_id).await?;
            // The role is read again in every transaction.
            let role = access::role_on_item(&mut tx, workspace_id, actor, item_id).await?;
            let item = item_row(&mut tx, workspace_id, item_id).await?;
            let (Some(role), Some(item)) = (role, item) else {
                // Gone: finished by an earlier chunk or by another run.
                return if first && !skip_missing {
                    Err(DriveError::NotFound)
                } else {
                    Ok(())
                };
            };
            if !role.can_manage() {
                return Err(DriveError::Forbidden);
            }
            if item.trashed_at.is_none() {
                return Err(DriveError::Unprocessable("not_trashed"));
            }
            first = false;
            let recipients = access::audience(&mut tx, workspace_id, item_id).await?;
            delete_chunk(&mut tx, item_id, DELETE_CHUNK, now).await?;
            let gone = item_row(&mut tx, workspace_id, item_id).await?.is_none();
            if gone {
                record(
                    &mut tx,
                    workspace_id,
                    actor,
                    "drive.item_deleted",
                    item_id,
                    request_id,
                    json!({ "drive_id": item.drive_id, "kind": item.kind }),
                    now,
                )
                .await?;
            }
            tx.commit().await?;
            if gone {
                events::publish(
                    &self.database,
                    workspace_id,
                    recipients,
                    DriveChange::ItemRemoved {
                        drive_id: item.drive_id,
                        item_id,
                    },
                )
                .await;
                return Ok(());
            }
        }
    }

    /// Deletes every trash root of the drive for good, one root at a time in chunks (see `delete_forever`). A
    /// run that stops midway is finished by calling it again. Returns the number of roots.
    pub(crate) async fn empty(
        &self,
        workspace_id: Id,
        actor: &Actor,
        drive_id: Id,
        request_id: &str,
    ) -> Result<u64, DriveError> {
        let mut total = 0_u64;
        loop {
            let mut tx = self.database.workspace_transaction(workspace_id).await?;
            let role = access::role_on_drive(&mut tx, workspace_id, actor, drive_id)
                .await?
                .ok_or(DriveError::NotFound)?;
            if !role.can_manage() {
                return Err(DriveError::Forbidden);
            }
            let ids: Vec<String> = sqlx::query_scalar(
                "SELECT id FROM drive_items WHERE drive_id = $1 AND workspace_id = $2 \
                 AND trashed_at IS NOT NULL AND trashed_root_id = id ORDER BY id LIMIT $3",
            )
            .bind(drive_id.to_string())
            .bind(workspace_id.to_string())
            .bind(i64::try_from(EMPTY_BATCH).unwrap_or(i64::MAX))
            .fetch_all(&mut *tx)
            .await?;
            tx.commit().await?;
            for id in &ids {
                let id = parse_id(id.clone())?;
                self.purge_root(workspace_id, actor, id, request_id, true)
                    .await?;
            }
            total += ids.len() as u64;
            if ids.len() < EMPTY_BATCH {
                return Ok(total);
            }
        }
    }

    /// The trash roots of a drive: all of them for a manager or owner, else the ones the caller trashed.
    pub(crate) async fn list(
        &self,
        workspace_id: Id,
        actor: &Actor,
        drive_id: Id,
    ) -> Result<Vec<DriveItemRecord>, DriveError> {
        let mut conn = self.database.pool().acquire().await?;
        let role: DriveRole = access::role_on_drive(&mut conn, workspace_id, actor, drive_id)
            .await?
            .ok_or(DriveError::NotFound)?;
        let mut sql = format!(
            "SELECT {ITEM_COLUMNS} FROM drive_items WHERE drive_id = $1 AND workspace_id = $2 \
             AND trashed_at IS NOT NULL AND trashed_root_id = id"
        );
        if !role.can_manage() {
            sql.push_str(" AND trashed_by = $4");
        }
        sql.push_str(" ORDER BY trashed_at DESC, id LIMIT $3");
        let mut query = sqlx::query(sqlx::AssertSqlSafe(sql))
            .bind(drive_id.to_string())
            .bind(workspace_id.to_string())
            .bind(MAX_LIST);
        if !role.can_manage() {
            query = query.bind(actor.user_id.to_string());
        }
        let rows = query.fetch_all(&mut *conn).await?;
        let mut items = Vec::with_capacity(rows.len());
        for row in &rows {
            let mut item = item_from_row(row)?;
            item.role = Some(role);
            items.push(item);
        }
        Ok(items)
    }
}

/// Deletes up to `limit` rows of the subtree of `root`, the deepest first, so each row goes after its
/// children and the cascade of a `DELETE` stays small. The root is the last row.
///
/// The unfinished uploads into a folder of the subtree and the uploads of its files expire first (their `parent_id`
/// or `item_id` becomes NULL with the row), so the hourly job removes their staging, an S3 multipart upload too, and
/// none of them completes: a late HEAD of a finished one would make its file again.
async fn delete_chunk(
    conn: &mut AnyConnection,
    root: Id,
    limit: i64,
    now: TimestampMillis,
) -> Result<u64, sqlx::Error> {
    let subtree = subtree_ids("$2");
    sqlx::query(sqlx::AssertSqlSafe(format!(
        "UPDATE drive_uploads SET expires_at = $1 WHERE expires_at > $1 \
         AND (item_id IN ({subtree}) OR (item_id IS NULL AND parent_id IN ({subtree})))"
    )))
    .bind(now.as_millis())
    .bind(root.to_string())
    .execute(&mut *conn)
    .await?;
    let sql = String::from(
        "DELETE FROM drive_items WHERE id IN (WITH RECURSIVE sub(id, depth) AS ( \
         SELECT id, 0 FROM drive_items WHERE id = $1 \
         UNION ALL SELECT child.id, sub.depth + 1 FROM drive_items AS child \
         JOIN sub ON child.parent_id = sub.id WHERE sub.depth < 1000) \
         SELECT id FROM sub ORDER BY depth DESC LIMIT $2)",
    );
    Ok(sqlx::query(sqlx::AssertSqlSafe(sql))
        .bind(root.to_string())
        .bind(limit)
        .execute(&mut *conn)
        .await?
        .rows_affected())
}
