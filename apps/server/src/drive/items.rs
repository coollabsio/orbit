//! The tree of a drive: folders, names, move, copy, stars and views.
//!
//! Every write takes `workspace_transaction`: it reads and writes the rows of one workspace. Roles are read
//! inside the transaction, through `access`. The events go out after the commit; a failure there is only
//! logged. A missing role is `NotFound` (the item stays hidden); a role that is too low is `Forbidden`.

use std::collections::HashMap;

use orbit_domain::Actor;
use orbit_platform::{Database, Id, Row, SqlBuilder, TimestampMillis};
use serde::Serialize;
use serde_json::{Value, json};
use sqlx::{Any, AnyConnection, Transaction};
use utoipa::ToSchema;

use super::access::{self, DriveRole, ITEM_CHAIN_CTE};
use super::drives::DriveError;
use super::events::{self, DriveChange};
use super::model::DriveItemRecord;
use crate::audit::{self, AuditOutcome};

pub(super) const ITEM_COLUMNS: &str = "id, drive_id, parent_id, kind, name, media_type, byte_size, status, created_by, \
     updated_by, created_at, updated_at, trashed_at, version";
const NAME_LIMIT: usize = 255;
const DEFAULT_PAGE: usize = 100;
const MAX_PAGE: usize = 200;
pub(super) const MAX_MOVE_ITEMS: usize = 100;
/// The deepest an item may sit: a root item is at depth 1.
pub(crate) const MAX_DEPTH: i64 = 100;
/// Rows per multi-row `INSERT`.
const BATCH: usize = 200;
/// A copy runs in one transaction, so a subtree has an upper size.
const MAX_COPY_ITEMS: usize = 500;
/// Stops a name search that cannot end (`name (1)`, `name (2)`, …).
const MAX_SUFFIX: usize = 10_000;

/// What a folder listing sorts by. Folders always come first.
#[derive(Clone, Copy, Debug, Eq, PartialEq, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub(crate) enum SortKey {
    Name,
    Modified,
    Size,
}

#[derive(Clone, Debug)]
pub(crate) struct ListQuery {
    /// The `next_cursor` of the previous page.
    pub(crate) cursor: Option<String>,
    /// 1 to 200.
    pub(crate) limit: usize,
    pub(crate) sort: SortKey,
    pub(crate) desc: bool,
}

impl Default for ListQuery {
    fn default() -> Self {
        Self {
            cursor: None,
            limit: DEFAULT_PAGE,
            sort: SortKey::Name,
            desc: false,
        }
    }
}

/// One page of a folder. `next_cursor` is opaque; `null` on the last page.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[schema(as = DriveItemPage)]
pub(crate) struct ItemPage {
    pub(crate) items: Vec<DriveItemRecord>,
    #[schema(required = true)]
    pub(crate) next_cursor: Option<String>,
}

/// One step of a path.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[schema(as = DriveCrumb)]
pub(crate) struct Crumb {
    #[schema(value_type = String)]
    pub(crate) id: Id,
    pub(crate) name: String,
}

/// An item with what a screen needs to show it.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[schema(as = DriveItemView)]
pub(crate) struct ItemView {
    pub(crate) item: DriveItemRecord,
    /// The caller's role on the item.
    #[schema(value_type = String)]
    pub(crate) role: DriveRole,
    /// The ancestors of the item, top first (the item itself is not in it). For a user who reaches the item
    /// only through a share, it starts at the shared folder.
    pub(crate) path: Vec<Crumb>,
    pub(crate) starred: bool,
}

#[derive(Clone)]
pub(crate) struct ItemRepository {
    database: Database,
}

impl ItemRepository {
    #[must_use]
    pub(crate) fn new(database: Database) -> Self {
        Self { database }
    }

    /// The live items of a folder (`parent_id`) or of the drive root, folders first.
    pub(crate) async fn children(
        &self,
        workspace_id: Id,
        actor: &Actor,
        drive_id: Id,
        parent_id: Option<Id>,
        query: ListQuery,
    ) -> Result<ItemPage, DriveError> {
        if query.limit == 0 {
            return Err(DriveError::Validation("limit"));
        }
        let limit = query.limit.min(MAX_PAGE);
        let mut conn = self.database.pool().acquire().await?;
        let role = match parent_id {
            Some(parent) => {
                let role = access::role_on_item(&mut conn, workspace_id, actor, parent)
                    .await?
                    .ok_or(DriveError::NotFound)?;
                let folder = live_item(&mut conn, workspace_id, parent)
                    .await?
                    .ok_or(DriveError::NotFound)?;
                if folder.drive_id != drive_id {
                    return Err(DriveError::NotFound);
                }
                if folder.kind != "folder" {
                    return Err(DriveError::Validation("parent_id"));
                }
                role
            }
            None => access::role_on_drive(&mut conn, workspace_id, actor, drive_id)
                .await?
                .ok_or(DriveError::NotFound)?,
        };
        let key_column = match query.sort {
            SortKey::Name => "name_key",
            SortKey::Modified => "updated_at",
            SortKey::Size => "byte_size",
        };
        let group = "(CASE WHEN kind = 'folder' THEN 0 ELSE 1 END)";
        let (compare, direction) = if query.desc {
            ("<", "DESC")
        } else {
            (">", "ASC")
        };
        let mut sql = SqlBuilder::new(format!(
            "SELECT {ITEM_COLUMNS}, name_key FROM drive_items WHERE workspace_id = "
        ));
        sql.push_bind(workspace_id.to_string());
        sql.push(" AND drive_id = ").push_bind(drive_id.to_string());
        sql.push(" AND trashed_at IS NULL");
        match parent_id {
            Some(parent) => {
                sql.push(" AND parent_id = ").push_bind(parent.to_string());
            }
            None => {
                sql.push(" AND parent_id IS NULL");
            }
        }
        if let Some(cursor) = &query.cursor {
            let (cursor_group, key, cursor_id) =
                decode_cursor(cursor).ok_or(DriveError::Validation("cursor"))?;
            sql.push(format_args!(" AND ({group} > "))
                .push_bind(cursor_group);
            sql.push(format_args!(" OR ({group} = "))
                .push_bind(cursor_group);
            sql.push(format_args!(" AND ({key_column} {compare} "));
            bind_key(&mut sql, query.sort, &key)?;
            sql.push(format_args!(" OR ({key_column} = "));
            bind_key(&mut sql, query.sort, &key)?;
            sql.push(format_args!(" AND id {compare} "))
                .push_bind(cursor_id);
            sql.push("))))");
        }
        sql.push(format_args!(
            " ORDER BY {group} ASC, {key_column} {direction}, id {direction} LIMIT "
        ))
        .push_bind(i64::try_from(limit + 1).unwrap_or(i64::MAX));
        let rows = sql.build().fetch_all(&mut *conn).await?;
        let mut items = Vec::with_capacity(rows.len());
        let mut last_key = String::new();
        let overflow = rows.len() > limit;
        for (index, row) in rows.iter().enumerate().take(limit) {
            let mut item = item_from_row(row)?;
            item.role = Some(role);
            if index + 1 == limit {
                last_key = match query.sort {
                    SortKey::Name => row.get::<String, _>("name_key"),
                    SortKey::Modified => item.updated_at.as_millis().to_string(),
                    SortKey::Size => item.byte_size.to_string(),
                };
            }
            items.push(item);
        }
        let next_cursor = match (overflow, items.last()) {
            (true, Some(last)) => Some(encode_cursor(
                i64::from(last.kind != "folder"),
                &last_key,
                last.id,
            )),
            _ => None,
        };
        Ok(ItemPage { items, next_cursor })
    }

    /// One item with the caller's role, its path and the caller's star. Trashed items can be read.
    pub(crate) async fn get(
        &self,
        workspace_id: Id,
        actor: &Actor,
        item_id: Id,
    ) -> Result<ItemView, DriveError> {
        let mut conn = self.database.pool().acquire().await?;
        let role = access::role_on_item(&mut conn, workspace_id, actor, item_id)
            .await?
            .ok_or(DriveError::NotFound)?;
        let mut item = item_row(&mut conn, workspace_id, item_id)
            .await?
            .ok_or(DriveError::NotFound)?;
        item.role = Some(role);
        let path = path_of(&mut conn, workspace_id, actor, item_id, item.drive_id).await?;
        let starred: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM drive_stars WHERE user_id = $1 AND item_id = $2",
        )
        .bind(actor.user_id.to_string())
        .bind(item_id.to_string())
        .fetch_one(&mut *conn)
        .await?;
        Ok(ItemView {
            item,
            role,
            path,
            starred: starred > 0,
        })
    }

    /// Creates a folder; a name that is taken gets a ` (1)` suffix.
    pub(crate) async fn create_folder(
        &self,
        workspace_id: Id,
        actor: &Actor,
        drive_id: Id,
        parent_id: Option<Id>,
        name: String,
        request_id: &str,
    ) -> Result<DriveItemRecord, DriveError> {
        let name = item_name(&name)?;
        let id = Id::new_v7();
        let now = TimestampMillis::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let role = target_role(&mut tx, workspace_id, actor, drive_id, parent_id).await?;
        if let Some(parent) = parent_id
            && chain_stats(&mut tx, parent, parent).await?.1 + 1 > MAX_DEPTH
        {
            return Err(DriveError::Unprocessable("too_deep"));
        }
        let name = unique_name_with(&mut tx, drive_id, parent_id, &name, false).await?;
        sqlx::query(
            "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, created_by, \
             updated_by, created_at, updated_at, version) VALUES ($1, $2, $3, $4, 'folder', $5, $6, $7, $7, $8, $8, 0)",
        )
        .bind(id.to_string())
        .bind(workspace_id.to_string())
        .bind(drive_id.to_string())
        .bind(parent_id.map(|parent| parent.to_string()))
        .bind(&name)
        .bind(name_key(&name))
        .bind(actor.user_id.to_string())
        .bind(now.as_millis())
        .execute(&mut *tx)
        .await?;
        record(
            &mut tx,
            workspace_id,
            actor,
            "drive.folder_created",
            id,
            request_id,
            json!({ "drive_id": drive_id, "parent_id": parent_id }),
            now,
        )
        .await?;
        let recipients = access::audience(&mut tx, workspace_id, id).await?;
        let item = item_row(&mut tx, workspace_id, id).await?;
        tx.commit().await?;
        publish_changed(&self.database, workspace_id, recipients, drive_id, id).await;
        let mut item = item.ok_or(DriveError::NotFound)?;
        item.role = Some(role);
        Ok(item)
    }

    /// Renames an item. A name that a sibling holds is a conflict: a rename never adds a suffix.
    pub(crate) async fn rename(
        &self,
        workspace_id: Id,
        actor: &Actor,
        item_id: Id,
        expected_version: u64,
        name: String,
        request_id: &str,
    ) -> Result<DriveItemRecord, DriveError> {
        let name = item_name(&name)?;
        let now = TimestampMillis::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let (current, role) = editable_item(&mut tx, workspace_id, actor, item_id).await?;
        if expected_version != current.version {
            return Err(version_conflict(&current, role)?);
        }
        let key = name_key(&name);
        let taken: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM drive_items WHERE drive_id = $1 AND COALESCE(parent_id, '') = $2 \
             AND name_key = $3 AND trashed_at IS NULL AND id <> $4",
        )
        .bind(current.drive_id.to_string())
        .bind(parent_key(current.parent_id))
        .bind(&key)
        .bind(item_id.to_string())
        .fetch_one(&mut *tx)
        .await?;
        if taken > 0 {
            return Err(DriveError::Conflict("name_taken"));
        }
        let updated = sqlx::query(
            "UPDATE drive_items SET name = $1, name_key = $2, updated_by = $3, updated_at = $4, \
             version = version + 1 WHERE id = $5 AND workspace_id = $6 AND version = $7",
        )
        .bind(&name)
        .bind(&key)
        .bind(actor.user_id.to_string())
        .bind(now.as_millis())
        .bind(item_id.to_string())
        .bind(workspace_id.to_string())
        .bind(expected_version as i64)
        .execute(&mut *tx)
        .await;
        match updated {
            Ok(_) => {}
            // A sibling took the name between the check and the update.
            Err(sqlx::Error::Database(error)) if error.is_unique_violation() => {
                return Err(DriveError::Conflict("name_taken"));
            }
            Err(error) => return Err(error.into()),
        }
        record(
            &mut tx,
            workspace_id,
            actor,
            "drive.item_renamed",
            item_id,
            request_id,
            json!({ "drive_id": current.drive_id }),
            now,
        )
        .await?;
        let recipients = access::audience(&mut tx, workspace_id, item_id).await?;
        let item = item_row(&mut tx, workspace_id, item_id).await?;
        tx.commit().await?;
        publish_changed(
            &self.database,
            workspace_id,
            recipients,
            current.drive_id,
            item_id,
        )
        .await;
        let mut item = item.ok_or(DriveError::NotFound)?;
        item.role = Some(role);
        Ok(item)
    }

    /// Moves items (with their subtrees) into a folder or a drive root, in this drive or another one. A name
    /// that is taken at the target gets a ` (1)` suffix.
    pub(crate) async fn move_items(
        &self,
        workspace_id: Id,
        actor: &Actor,
        ids: Vec<Id>,
        target_drive: Id,
        target_parent: Option<Id>,
        request_id: &str,
    ) -> Result<Vec<DriveItemRecord>, DriveError> {
        let mut seen = std::collections::HashSet::new();
        let ids: Vec<Id> = ids.into_iter().filter(|id| seen.insert(*id)).collect();
        if ids.is_empty() {
            return Err(DriveError::Validation("item_ids"));
        }
        if ids.len() > MAX_MOVE_ITEMS {
            return Err(DriveError::Unprocessable("too_many_items"));
        }
        let now = TimestampMillis::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        target_role(&mut tx, workspace_id, actor, target_drive, target_parent).await?;
        let mut moved = Vec::with_capacity(ids.len());
        let mut events = Vec::new();
        for id in ids {
            let (item, role) = editable_item(&mut tx, workspace_id, actor, id).await?;
            if let Some(root) = access::write_root(&mut tx, workspace_id, actor, id).await? {
                // A user who may edit the item only through a share stays inside the shared subtree and
                // never moves the shared folder itself.
                let inside = match target_parent {
                    Some(parent) if item.drive_id == target_drive => {
                        chain_contains(&mut tx, parent, root).await?
                    }
                    _ => false,
                };
                if root == id || !inside {
                    return Err(DriveError::Forbidden);
                }
            }
            if item.drive_id != target_drive {
                let source =
                    access::role_on_drive(&mut tx, workspace_id, actor, item.drive_id).await?;
                if !source.is_some_and(DriveRole::can_manage) {
                    return Err(DriveError::Forbidden);
                }
            }
            let parent_depth = match target_parent {
                Some(parent) => {
                    let (found, depth) = chain_stats(&mut tx, parent, id).await?;
                    if found {
                        return Err(DriveError::Unprocessable("move_into_descendant"));
                    }
                    depth
                }
                None => 0,
            };
            if item.drive_id == target_drive && item.parent_id == target_parent {
                let mut same = item;
                same.role = Some(role);
                moved.push(same);
                continue;
            }
            if parent_depth + subtree_height(&mut tx, id).await? > MAX_DEPTH {
                return Err(DriveError::Unprocessable("too_deep"));
            }
            let before = access::audience(&mut tx, workspace_id, id).await?;
            let name = unique_name_with(
                &mut tx,
                target_drive,
                target_parent,
                &item.name,
                item.kind != "folder",
            )
            .await?;
            sqlx::query(
                "UPDATE drive_items SET drive_id = $1, parent_id = $2, name = $3, name_key = $4, \
                 updated_by = $5, updated_at = $6, version = version + 1 WHERE id = $7 AND workspace_id = $8",
            )
            .bind(target_drive.to_string())
            .bind(target_parent.map(|parent| parent.to_string()))
            .bind(&name)
            .bind(name_key(&name))
            .bind(actor.user_id.to_string())
            .bind(now.as_millis())
            .bind(id.to_string())
            .bind(workspace_id.to_string())
            .execute(&mut *tx)
            .await?;
            if item.drive_id != target_drive {
                // One statement: the whole subtree changes drive together.
                sqlx::query(sqlx::AssertSqlSafe(
                    "UPDATE drive_items SET drive_id = $1 WHERE id IN (WITH RECURSIVE sub(id, depth) AS ( \
                     SELECT id, 0 FROM drive_items WHERE parent_id = $2 \
                     UNION ALL SELECT child.id, sub.depth + 1 FROM drive_items AS child \
                     JOIN sub ON child.parent_id = sub.id WHERE sub.depth < 1000) SELECT id FROM sub) \
                     AND workspace_id = $3"
                        .to_string(),
                ))
                .bind(target_drive.to_string())
                .bind(id.to_string())
                .bind(workspace_id.to_string())
                .execute(&mut *tx)
                .await?;
            }
            record(
                &mut tx,
                workspace_id,
                actor,
                "drive.item_moved",
                id,
                request_id,
                json!({
                    "from_drive_id": item.drive_id, "from_parent_id": item.parent_id,
                    "to_drive_id": target_drive, "to_parent_id": target_parent,
                }),
                now,
            )
            .await?;
            let after = access::audience(&mut tx, workspace_id, id).await?;
            let mut row = item_row(&mut tx, workspace_id, id)
                .await?
                .ok_or(DriveError::NotFound)?;
            row.role = access::role_on_item(&mut tx, workspace_id, actor, id).await?;
            events.push((item.drive_id, id, before, after));
            moved.push(row);
        }
        tx.commit().await?;
        for (old_drive, id, before, after) in events {
            let lost: Vec<Id> = before
                .into_iter()
                .filter(|user| !after.contains(user))
                .collect();
            events::publish(
                &self.database,
                workspace_id,
                lost,
                DriveChange::ItemRemoved {
                    drive_id: old_drive,
                    item_id: id,
                },
            )
            .await;
            publish_changed(&self.database, workspace_id, after, target_drive, id).await;
        }
        Ok(moved)
    }

    /// Copies an item with its live subtree. The copy shares the blobs of the files; files that are not
    /// `ready` (still uploading, or failed) are left out, and copying such a file is 409 `item_not_ready`.
    /// Reading the source is enough; the target needs the editor role.
    pub(crate) async fn copy(
        &self,
        workspace_id: Id,
        actor: &Actor,
        item_id: Id,
        target_drive: Id,
        target_parent: Option<Id>,
        request_id: &str,
    ) -> Result<DriveItemRecord, DriveError> {
        let now = TimestampMillis::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        access::role_on_item(&mut tx, workspace_id, actor, item_id)
            .await?
            .ok_or(DriveError::NotFound)?;
        let source = live_item(&mut tx, workspace_id, item_id)
            .await?
            .ok_or(DriveError::NotFound)?;
        // A file still `processing` (or `failed`) has no blob yet; a copy of it would never be finished.
        if source.kind != "folder" && source.status != "ready" {
            return Err(DriveError::Conflict("item_not_ready"));
        }
        let role = target_role(&mut tx, workspace_id, actor, target_drive, target_parent).await?;
        let parent_depth = match target_parent {
            Some(parent) => {
                let (found, depth) = chain_stats(&mut tx, parent, item_id).await?;
                if found {
                    return Err(DriveError::Unprocessable("move_into_descendant"));
                }
                depth
            }
            None => 0,
        };
        if parent_depth + subtree_height(&mut tx, item_id).await? > MAX_DEPTH {
            return Err(DriveError::Unprocessable("too_deep"));
        }
        let rows = sqlx::query(sqlx::AssertSqlSafe(format!(
            "WITH RECURSIVE sub(id, depth) AS ( \
             SELECT id, 0 FROM drive_items WHERE id = $1 \
             UNION ALL SELECT child.id, sub.depth + 1 FROM drive_items AS child \
             JOIN sub ON child.parent_id = sub.id WHERE child.trashed_at IS NULL AND sub.depth < 1000) \
             SELECT drive_items.id, drive_items.parent_id, drive_items.kind, drive_items.name, \
             drive_items.blob_id, drive_items.media_type, drive_items.byte_size, drive_items.status \
             FROM drive_items JOIN sub ON sub.id = drive_items.id \
             WHERE drive_items.kind = 'folder' OR drive_items.status = 'ready' \
             ORDER BY sub.depth, drive_items.name_key, drive_items.id LIMIT {}",
            MAX_COPY_ITEMS + 1
        )))
        .bind(item_id.to_string())
        .fetch_all(&mut *tx)
        .await?;
        if rows.len() > MAX_COPY_ITEMS {
            return Err(DriveError::Unprocessable("copy_too_large"));
        }
        let root_name = unique_name_with(
            &mut tx,
            target_drive,
            target_parent,
            &source.name,
            source.kind != "folder",
        )
        .await?;
        let new_root = Id::new_v7();
        let mut new_ids: HashMap<String, Id> = HashMap::with_capacity(rows.len());
        let mut copies = Vec::with_capacity(rows.len());
        for row in &rows {
            let old_id: String = row.get("id");
            let is_root = old_id == item_id.to_string();
            let new_id = if is_root { new_root } else { Id::new_v7() };
            let parent = if is_root {
                target_parent
            } else {
                let old_parent: Option<String> = row.get("parent_id");
                old_parent.and_then(|parent| new_ids.get(&parent).copied())
            };
            let name = if is_root {
                root_name.clone()
            } else {
                row.get::<String, _>("name")
            };
            new_ids.insert(old_id, new_id);
            copies.push(CopyRow {
                id: new_id,
                parent,
                kind: row.get("kind"),
                name,
                blob_id: row.get("blob_id"),
                media_type: row.get("media_type"),
                byte_size: row.get("byte_size"),
                status: row.get("status"),
            });
        }
        for chunk in copies.chunks(BATCH) {
            let mut sql = SqlBuilder::new(
                "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, blob_id, \
                 media_type, byte_size, status, created_by, updated_by, created_at, updated_at, version) VALUES ",
            );
            for (index, copy) in chunk.iter().enumerate() {
                if index > 0 {
                    sql.push(", ");
                }
                sql.push("(").push_bind(copy.id.to_string());
                sql.push(", ").push_bind(workspace_id.to_string());
                sql.push(", ").push_bind(target_drive.to_string());
                sql.push(", ")
                    .push_bind(copy.parent.map(|parent| parent.to_string()));
                sql.push(", ").push_bind(copy.kind.clone());
                sql.push(", ").push_bind(copy.name.clone());
                sql.push(", ").push_bind(name_key(&copy.name));
                sql.push(", ").push_bind(copy.blob_id.clone());
                sql.push(", ").push_bind(copy.media_type.clone());
                sql.push(", ").push_bind(copy.byte_size);
                sql.push(", ").push_bind(copy.status.clone());
                sql.push(", ").push_bind(actor.user_id.to_string());
                sql.push(", ").push_bind(actor.user_id.to_string());
                sql.push(", ").push_bind(now.as_millis());
                sql.push(", ").push_bind(now.as_millis());
                sql.push(", 0)");
            }
            sql.build().execute(&mut *tx).await?;
        }
        record(
            &mut tx,
            workspace_id,
            actor,
            "drive.item_copied",
            new_root,
            request_id,
            json!({
                "source_id": item_id, "drive_id": target_drive, "parent_id": target_parent,
                "items": copies.len(),
            }),
            now,
        )
        .await?;
        let recipients = access::audience(&mut tx, workspace_id, new_root).await?;
        let item = item_row(&mut tx, workspace_id, new_root).await?;
        tx.commit().await?;
        publish_changed(
            &self.database,
            workspace_id,
            recipients,
            target_drive,
            new_root,
        )
        .await;
        let mut item = item.ok_or(DriveError::NotFound)?;
        item.role = Some(role);
        Ok(item)
    }

    /// Stars or unstars an item for the caller. Any role on the item may star it.
    pub(crate) async fn star(
        &self,
        workspace_id: Id,
        actor: &Actor,
        item_id: Id,
        on: bool,
    ) -> Result<(), DriveError> {
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        require_visible(&mut tx, workspace_id, actor, item_id).await?;
        if on {
            sqlx::query(
                "INSERT INTO drive_stars (user_id, item_id, created_at) VALUES ($1, $2, $3) \
                 ON CONFLICT (user_id, item_id) DO NOTHING",
            )
            .bind(actor.user_id.to_string())
            .bind(item_id.to_string())
            .bind(TimestampMillis::now().as_millis())
            .execute(&mut *tx)
            .await?;
        } else {
            sqlx::query("DELETE FROM drive_stars WHERE user_id = $1 AND item_id = $2")
                .bind(actor.user_id.to_string())
                .bind(item_id.to_string())
                .execute(&mut *tx)
                .await?;
        }
        tx.commit().await?;
        Ok(())
    }

    /// Items whose name contains `q`, among everything the caller sees (live items only), by name.
    pub(crate) async fn search(
        &self,
        workspace_id: Id,
        actor: &Actor,
        query: SearchQuery,
    ) -> Result<HitPage, DriveError> {
        let limit = page_limit(query.limit);
        let q = query.q.trim();
        if q.chars().count() > NAME_LIMIT || q.chars().any(char::is_control) {
            return Err(DriveError::Validation("q"));
        }
        let kind = query.kind.as_deref().map(kind_condition).transpose()?;
        let cursor = query
            .cursor
            .as_deref()
            .map(|cursor| decode_cursor(cursor).ok_or(DriveError::Validation("cursor")))
            .transpose()?;
        let mut conn = self.database.pool().acquire().await?;
        let mut sql = visible_query(workspace_id, actor, "", "");
        sql.push(" AND drive_items.name_key LIKE ")
            .push_bind(format!("%{}%", escape_like(&name_key(q))));
        sql.push(" ESCAPE '\\'");
        if let Some(kind) = kind {
            sql.push(format_args!(" AND ({kind})"));
        }
        if let Some(drive_id) = query.drive_id {
            sql.push(" AND drive_items.drive_id = ")
                .push_bind(drive_id.to_string());
        }
        if let Some((_, key, id)) = cursor {
            sql.push(" AND (drive_items.name_key > ")
                .push_bind(key.clone());
            sql.push(" OR (drive_items.name_key = ").push_bind(key);
            sql.push(" AND drive_items.id > ").push_bind(id);
            sql.push("))");
        }
        sql.push(" ORDER BY drive_items.name_key ASC, drive_items.id ASC LIMIT ")
            .push_bind(i64::try_from(limit + 1).unwrap_or(i64::MAX));
        let rows = sql.build().fetch_all(&mut *conn).await?;
        let overflow = rows.len() > limit;
        let rows = &rows[..rows.len().min(limit)];
        let next_cursor = match (overflow, rows.last()) {
            (true, Some(last)) => Some(encode_cursor(
                0,
                &last.get::<String, _>("name_key"),
                parse_id(last.get("id"))?,
            )),
            _ => None,
        };
        let items = hits_from_rows(&mut conn, workspace_id, actor, rows).await?;
        Ok(HitPage { items, next_cursor })
    }

    /// The items the caller opened or created (files), newest activity first.
    pub(crate) async fn recent(
        &self,
        workspace_id: Id,
        actor: &Actor,
        limit: usize,
    ) -> Result<HitPage, DriveError> {
        let limit = page_limit(limit);
        let mut conn = self.database.pool().acquire().await?;
        let activity = "(CASE WHEN drive_item_views.viewed_at IS NOT NULL \
             AND drive_item_views.viewed_at > drive_items.created_at \
             THEN drive_item_views.viewed_at ELSE drive_items.created_at END)";
        let mut sql = visible_query(
            workspace_id,
            actor,
            "",
            " LEFT JOIN drive_item_views ON drive_item_views.item_id = drive_items.id \
              AND drive_item_views.user_id = $1",
        );
        sql.push(" AND (drive_item_views.user_id IS NOT NULL OR (drive_items.created_by = $1 AND drive_items.kind = 'file'))");
        sql.push(format_args!(
            " ORDER BY {activity} DESC, drive_items.id DESC LIMIT "
        ))
        .push_bind(i64::try_from(limit).unwrap_or(i64::MAX));
        let rows = sql.build().fetch_all(&mut *conn).await?;
        let items = hits_from_rows(&mut conn, workspace_id, actor, &rows).await?;
        Ok(HitPage {
            items,
            next_cursor: None,
        })
    }

    /// The items the caller starred and still sees, the latest star first.
    pub(crate) async fn starred(
        &self,
        workspace_id: Id,
        actor: &Actor,
        limit: usize,
    ) -> Result<HitPage, DriveError> {
        let limit = page_limit(limit);
        let mut conn = self.database.pool().acquire().await?;
        let mut sql = visible_query(
            workspace_id,
            actor,
            "",
            " JOIN drive_stars ON drive_stars.item_id = drive_items.id AND drive_stars.user_id = $1",
        );
        sql.push(" ORDER BY drive_stars.created_at DESC, drive_items.id DESC LIMIT ")
            .push_bind(i64::try_from(limit).unwrap_or(i64::MAX));
        let rows = sql.build().fetch_all(&mut *conn).await?;
        let items = hits_from_rows(&mut conn, workspace_id, actor, &rows).await?;
        Ok(HitPage {
            items,
            next_cursor: None,
        })
    }

    /// Notes that the caller opened the item (for Recent).
    pub(crate) async fn record_view(
        &self,
        workspace_id: Id,
        actor: &Actor,
        item_id: Id,
    ) -> Result<(), DriveError> {
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        require_visible(&mut tx, workspace_id, actor, item_id).await?;
        sqlx::query(
            "INSERT INTO drive_item_views (user_id, item_id, viewed_at) VALUES ($1, $2, $3) \
             ON CONFLICT (user_id, item_id) DO UPDATE SET viewed_at = excluded.viewed_at",
        )
        .bind(actor.user_id.to_string())
        .bind(item_id.to_string())
        .bind(TimestampMillis::now().as_millis())
        .execute(&mut *tx)
        .await?;
        tx.commit().await?;
        Ok(())
    }
}

/// The ancestors of an item, top first (the item itself is not in it). For a user who reaches the item only
/// through a share, the path starts at the shared folder, so the ancestors above it are never shown.
async fn path_of(
    conn: &mut AnyConnection,
    workspace_id: Id,
    actor: &Actor,
    item_id: Id,
    drive_id: Id,
) -> Result<Vec<Crumb>, DriveError> {
    Ok(paths_of(conn, workspace_id, actor, &[(item_id, drive_id)])
        .await?
        .remove(&item_id)
        .unwrap_or_default())
}

/// [`path_of`] for many items (`(item id, drive id)`) in a bounded number of queries: one for all the chains,
/// one for each drive's role and one for the share roots.
async fn paths_of(
    conn: &mut AnyConnection,
    workspace_id: Id,
    actor: &Actor,
    items: &[(Id, Id)],
) -> Result<HashMap<Id, Vec<Crumb>>, DriveError> {
    let mut paths: HashMap<Id, Vec<Crumb>> = HashMap::new();
    for (item_id, _) in items {
        paths.entry(*item_id).or_default();
    }
    for batch in items.chunks(MAX_PAGE) {
        let mut sql = SqlBuilder::new(
            "WITH RECURSIVE chain(origin, id, parent_id, depth) AS ( \
             SELECT id, id, parent_id, 0 FROM drive_items WHERE id IN (",
        );
        {
            let mut list = sql.separated(", ");
            for (id, _) in batch {
                list.push_bind(id.to_string());
            }
        }
        sql.push(
            ") UNION ALL \
             SELECT chain.origin, parent.id, parent.parent_id, chain.depth + 1 FROM drive_items AS parent \
             JOIN chain ON parent.id = chain.parent_id WHERE chain.depth < 1000) \
             SELECT chain.origin, drive_items.id, drive_items.name FROM chain \
             JOIN drive_items ON drive_items.id = chain.id WHERE chain.depth > 0 \
             ORDER BY chain.origin, chain.depth DESC",
        );
        let rows = sql.build().fetch_all(&mut *conn).await?;
        for row in &rows {
            let origin = parse_id(row.get("origin"))?;
            paths.entry(origin).or_default().push(Crumb {
                id: parse_id(row.get("id"))?,
                name: row.get("name"),
            });
        }
    }
    let roots = access::share_roots(conn, workspace_id, actor, items).await?;
    for (item_id, root) in roots {
        // The ancestors above the shared folder are never shown.
        if let Some(path) = paths.get_mut(&item_id) {
            *path = match path.iter().position(|crumb| crumb.id == root) {
                Some(position) => path.split_off(position),
                None => Vec::new(),
            };
        }
    }
    Ok(paths)
}

/// `value` as a `LIKE` pattern that matches it literally (with `ESCAPE '\'`).
fn escape_like(value: &str) -> String {
    let mut pattern = String::with_capacity(value.len());
    for character in value.chars() {
        if matches!(character, '%' | '_' | '\\') {
            pattern.push('\\');
        }
        pattern.push(character);
    }
    pattern
}

/// An item the caller sees, with the path they may see.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[schema(as = DriveItemHit)]
pub(crate) struct ItemHit {
    pub(crate) item: DriveItemRecord,
    /// The ancestors the caller may see, top first.
    pub(crate) path: Vec<Crumb>,
}

/// One page of hits. `next_cursor` is opaque; `null` on the last page (and always for Recent and Starred).
#[derive(Clone, Debug, Serialize, ToSchema)]
#[schema(as = DriveHitPage)]
pub(crate) struct HitPage {
    pub(crate) items: Vec<ItemHit>,
    #[schema(required = true)]
    pub(crate) next_cursor: Option<String>,
}

#[derive(Clone, Debug, Default)]
pub(crate) struct SearchQuery {
    /// Part of a name, without regard to case. May be empty when `kind` is set.
    pub(crate) q: String,
    /// `folder`, `image`, `video`, `audio`, `pdf`, `text` or `other`.
    pub(crate) kind: Option<String>,
    pub(crate) drive_id: Option<Id>,
    pub(crate) cursor: Option<String>,
    /// 1 to 200; 0 means the default.
    pub(crate) limit: usize,
}

/// The SQL that keeps the files of a type filter.
fn kind_condition(kind: &str) -> Result<&'static str, DriveError> {
    Ok(match kind {
        "folder" => "drive_items.kind = 'folder'",
        "image" => "drive_items.kind = 'file' AND drive_items.media_type LIKE 'image/%'",
        "video" => "drive_items.kind = 'file' AND drive_items.media_type LIKE 'video/%'",
        "audio" => "drive_items.kind = 'file' AND drive_items.media_type LIKE 'audio/%'",
        "pdf" => "drive_items.kind = 'file' AND drive_items.media_type = 'application/pdf'",
        "text" => "drive_items.kind = 'file' AND drive_items.media_type LIKE 'text/%'",
        "other" => {
            "drive_items.kind = 'file' AND NOT (COALESCE(drive_items.media_type, '') LIKE 'image/%' \
             OR COALESCE(drive_items.media_type, '') LIKE 'video/%' \
             OR COALESCE(drive_items.media_type, '') LIKE 'audio/%' \
             OR COALESCE(drive_items.media_type, '') = 'application/pdf' \
             OR COALESCE(drive_items.media_type, '') LIKE 'text/%')"
        }
        _ => return Err(DriveError::Validation("kind")),
    })
}

/// The start of a query over the items the caller sees in the workspace, live only, one row for each item
/// with the highest role. It binds the caller and the workspace, so the text that follows is a list of
/// conditions joined with `AND`.
fn visible_query(
    workspace_id: Id,
    actor: &Actor,
    extra_columns: &str,
    extra_join: &str,
) -> SqlBuilder {
    let columns: Vec<String> = ITEM_COLUMNS
        .split(", ")
        .map(|column| format!("drive_items.{column}"))
        .collect();
    let mut sql = SqlBuilder::new(format!(
        "{} SELECT {}, drive_items.name_key, visible_rank.role_rank{extra_columns} FROM drive_items \
         JOIN (SELECT item_id, CAST(MAX(CASE role WHEN 'viewer' THEN 1 WHEN 'commenter' THEN 2 \
         WHEN 'editor' THEN 3 WHEN 'manager' THEN 4 ELSE 5 END) AS BIGINT) AS role_rank \
         FROM visible GROUP BY item_id) AS visible_rank ON visible_rank.item_id = drive_items.id{extra_join} \
         WHERE EXISTS (SELECT 1 FROM memberships AS hit_member WHERE hit_member.user_id = ",
        access::visible_items_cte("$1"),
        columns.join(", "),
    ));
    sql.push_bind(actor.user_id.to_string());
    sql.push(" AND hit_member.workspace_id = ")
        .push_bind(workspace_id.to_string());
    sql.push(") AND drive_items.workspace_id = ")
        .push_bind(workspace_id.to_string());
    sql.push(" AND drive_items.trashed_at IS NULL");
    sql
}

fn role_from_rank(rank: i64) -> DriveRole {
    match rank {
        1 => DriveRole::Viewer,
        2 => DriveRole::Commenter,
        3 => DriveRole::Editor,
        4 => DriveRole::Manager,
        _ => DriveRole::Owner,
    }
}

async fn hits_from_rows(
    conn: &mut AnyConnection,
    workspace_id: Id,
    actor: &Actor,
    rows: &[sqlx::any::AnyRow],
) -> Result<Vec<ItemHit>, DriveError> {
    let mut items = Vec::with_capacity(rows.len());
    for row in rows {
        let mut item = item_from_row(row)?;
        item.role = Some(role_from_rank(row.get::<i64, _>("role_rank")));
        items.push(item);
    }
    let keys: Vec<(Id, Id)> = items.iter().map(|item| (item.id, item.drive_id)).collect();
    let mut paths = paths_of(conn, workspace_id, actor, &keys).await?;
    Ok(items
        .into_iter()
        .map(|item| {
            let path = paths.remove(&item.id).unwrap_or_default();
            ItemHit { item, path }
        })
        .collect())
}

fn page_limit(limit: usize) -> usize {
    if limit == 0 {
        DEFAULT_PAGE
    } else {
        limit.min(MAX_PAGE)
    }
}

struct CopyRow {
    id: Id,
    parent: Option<Id>,
    kind: String,
    name: String,
    blob_id: Option<String>,
    media_type: Option<String>,
    byte_size: i64,
    status: String,
}

/// The first of `name`, `name (1)`, `name (2)`, … that no live sibling holds (compared without regard to
/// case). The suffix goes before the extension: `report (1).pdf`. For create, upload, move, copy and restore.
/// A name of the full length loses the end of its stem, so the result never exceeds `NAME_LIMIT` characters.
pub(super) async fn unique_name(
    conn: &mut AnyConnection,
    drive_id: Id,
    parent_id: Option<Id>,
    wanted: &str,
) -> Result<String, sqlx::Error> {
    unique_name_with(conn, drive_id, parent_id, wanted, true).await
}

/// As [`unique_name`]; `split_extension` is false for a folder, whose name has no extension.
///
/// One query reads the keys of the siblings that start like the name; the free number is picked in memory.
pub(crate) async fn unique_name_with(
    conn: &mut AnyConnection,
    drive_id: Id,
    parent_id: Option<Id>,
    wanted: &str,
    split_extension: bool,
) -> Result<String, sqlx::Error> {
    let (stem, extension) = if split_extension {
        split_name(wanted)
    } else {
        (wanted, "")
    };
    // The last character of a key can depend on what follows it (a final sigma), so it stays out of the prefix.
    // A long stem is trimmed to fit a suffix of up to ` (10000)`, so only its start is common to all candidates.
    let shared: String = stem
        .chars()
        .take(NAME_LIMIT.saturating_sub(8 + extension.chars().count()))
        .collect();
    let mut prefix: Vec<char> = name_key(&shared).chars().collect();
    prefix.pop();
    let mut pattern = escape_like(&prefix.into_iter().collect::<String>());
    pattern.push('%');
    let taken: std::collections::HashSet<String> = sqlx::query_scalar(
        "SELECT name_key FROM drive_items WHERE drive_id = $1 AND COALESCE(parent_id, '') = $2 \
         AND trashed_at IS NULL AND name_key LIKE $3 ESCAPE '\\'",
    )
    .bind(drive_id.to_string())
    .bind(parent_key(parent_id))
    .bind(pattern)
    .fetch_all(&mut *conn)
    .await?
    .into_iter()
    .collect();
    if !taken.contains(&name_key(wanted)) {
        return Ok(wanted.to_owned());
    }
    for number in 1..=MAX_SUFFIX {
        let suffix = format!(" ({number})");
        let room = NAME_LIMIT.saturating_sub(suffix.chars().count() + extension.chars().count());
        let kept: String = stem.chars().take(room).collect();
        let candidate = format!("{kept}{suffix}{extension}");
        if !taken.contains(&name_key(&candidate)) {
            return Ok(candidate);
        }
    }
    Err(sqlx::Error::Protocol(
        "no free name among the siblings".to_owned(),
    ))
}

/// `("report", ".pdf")` for `report.pdf`; a leading dot or a very long tail is not an extension.
fn split_name(name: &str) -> (&str, &str) {
    match name.rfind('.') {
        Some(index) if index > 0 && index + 1 < name.len() && name.len() - index <= 16 => {
            name.split_at(index)
        }
        _ => (name, ""),
    }
}

pub(crate) fn name_key(name: &str) -> String {
    name.to_lowercase()
}

/// The sibling-index key of a parent: the root is the empty string, as in the unique index.
pub(crate) fn parent_key(parent: Option<Id>) -> String {
    parent.map(|parent| parent.to_string()).unwrap_or_default()
}

pub(crate) fn item_name(value: &str) -> Result<String, DriveError> {
    let value = value.trim();
    if value.is_empty()
        || value.chars().count() > NAME_LIMIT
        || value.contains('/')
        || value.chars().any(char::is_control)
        || value == "."
        || value == ".."
    {
        return Err(DriveError::Validation("name"));
    }
    Ok(value.to_owned())
}

/// Whether `ancestor` is `item` or one of its ancestors, and how many items the chain from `item` up to its
/// root holds (the depth of `item`). A chain that ends before a root (a cycle, or deeper than the walk cap)
/// is an error, never "not an ancestor".
pub(super) async fn chain_stats(
    conn: &mut AnyConnection,
    item: Id,
    ancestor: Id,
) -> Result<(bool, i64), sqlx::Error> {
    let (count, hits, roots): (i64, i64, i64) = sqlx::query_as(sqlx::AssertSqlSafe(format!(
        "{ITEM_CHAIN_CTE} SELECT COUNT(*), \
         CAST(COALESCE(SUM(CASE WHEN id = $2 THEN 1 ELSE 0 END), 0) AS BIGINT), \
         CAST(COALESCE(SUM(CASE WHEN parent_id IS NULL THEN 1 ELSE 0 END), 0) AS BIGINT) FROM chain"
    )))
    .bind(item.to_string())
    .bind(ancestor.to_string())
    .fetch_one(&mut *conn)
    .await?;
    if count > 0 && roots == 0 {
        return Err(sqlx::Error::Protocol(
            "the parent chain of a drive item has a cycle or is too deep".to_owned(),
        ));
    }
    Ok((hits > 0, count))
}

async fn chain_contains(
    conn: &mut AnyConnection,
    item: Id,
    ancestor: Id,
) -> Result<bool, sqlx::Error> {
    Ok(chain_stats(conn, item, ancestor).await?.0)
}

/// The height of the subtree of `item`: 1 for an item without children. A walk that reaches the cap counts
/// as too deep.
pub(super) async fn subtree_height(conn: &mut AnyConnection, item: Id) -> Result<i64, sqlx::Error> {
    let deepest: i64 = sqlx::query_scalar(
        "WITH RECURSIVE sub(id, depth) AS ( \
         SELECT id, 1 FROM drive_items WHERE id = $1 \
         UNION ALL SELECT child.id, sub.depth + 1 FROM drive_items AS child \
         JOIN sub ON child.parent_id = sub.id WHERE sub.depth < 1000) \
         SELECT CAST(COALESCE(MAX(depth), 0) AS BIGINT) FROM sub",
    )
    .bind(item.to_string())
    .fetch_one(&mut *conn)
    .await?;
    Ok(deepest)
}

/// The role on a folder or drive root that receives new items: it must exist (else `NotFound`), the folder
/// must be live and in `drive_id`, and the role must allow editing (else `Forbidden`).
pub(super) async fn target_role(
    conn: &mut AnyConnection,
    workspace_id: Id,
    actor: &Actor,
    drive_id: Id,
    parent_id: Option<Id>,
) -> Result<DriveRole, DriveError> {
    let role = match parent_id {
        Some(parent) => {
            let role = access::role_on_item(conn, workspace_id, actor, parent)
                .await?
                .ok_or(DriveError::NotFound)?;
            let folder = live_item(conn, workspace_id, parent)
                .await?
                .ok_or(DriveError::NotFound)?;
            if folder.drive_id != drive_id || folder.kind != "folder" {
                return Err(DriveError::Validation("parent_id"));
            }
            role
        }
        None => access::role_on_drive(conn, workspace_id, actor, drive_id)
            .await?
            .ok_or(DriveError::NotFound)?,
    };
    if role.can_edit() {
        Ok(role)
    } else {
        Err(DriveError::Forbidden)
    }
}

/// A live item the actor may edit: no role or a trashed item is `NotFound`, a low role `Forbidden`.
pub(super) async fn editable_item(
    conn: &mut AnyConnection,
    workspace_id: Id,
    actor: &Actor,
    item_id: Id,
) -> Result<(DriveItemRecord, DriveRole), DriveError> {
    let role = access::role_on_item(conn, workspace_id, actor, item_id)
        .await?
        .ok_or(DriveError::NotFound)?;
    let item = live_item(conn, workspace_id, item_id)
        .await?
        .ok_or(DriveError::NotFound)?;
    if !role.can_edit() {
        return Err(DriveError::Forbidden);
    }
    Ok((item, role))
}

async fn require_visible(
    conn: &mut AnyConnection,
    workspace_id: Id,
    actor: &Actor,
    item_id: Id,
) -> Result<(), DriveError> {
    access::role_on_item(conn, workspace_id, actor, item_id)
        .await?
        .ok_or(DriveError::NotFound)?;
    Ok(())
}

pub(super) async fn item_row(
    conn: &mut AnyConnection,
    workspace_id: Id,
    item_id: Id,
) -> Result<Option<DriveItemRecord>, DriveError> {
    let row = sqlx::query(sqlx::AssertSqlSafe(format!(
        "SELECT {ITEM_COLUMNS} FROM drive_items WHERE id = $1 AND workspace_id = $2"
    )))
    .bind(item_id.to_string())
    .bind(workspace_id.to_string())
    .fetch_optional(&mut *conn)
    .await?;
    row.as_ref().map(item_from_row).transpose()
}

pub(super) async fn live_item(
    conn: &mut AnyConnection,
    workspace_id: Id,
    item_id: Id,
) -> Result<Option<DriveItemRecord>, DriveError> {
    Ok(item_row(conn, workspace_id, item_id)
        .await?
        .filter(|item| item.trashed_at.is_none()))
}

pub(super) fn item_from_row(row: &sqlx::any::AnyRow) -> Result<DriveItemRecord, DriveError> {
    Ok(DriveItemRecord {
        id: parse_id(row.get("id"))?,
        drive_id: parse_id(row.get("drive_id"))?,
        parent_id: row
            .get::<Option<String>, _>("parent_id")
            .map(parse_id)
            .transpose()?,
        kind: row.get("kind"),
        name: row.get("name"),
        media_type: row.get("media_type"),
        byte_size: row.get("byte_size"),
        status: row.get("status"),
        created_by: parse_id(row.get("created_by"))?,
        updated_by: parse_id(row.get("updated_by"))?,
        created_at: TimestampMillis::from_millis(row.get("created_at")),
        updated_at: TimestampMillis::from_millis(row.get("updated_at")),
        trashed_at: row
            .get::<Option<i64>, _>("trashed_at")
            .map(TimestampMillis::from_millis),
        version: u64::try_from(row.get::<i64, _>("version"))
            .map_err(|error| sqlx::Error::Decode(Box::new(error)))?,
        role: None,
    })
}

pub(super) fn parse_id(value: String) -> Result<Id, sqlx::Error> {
    value
        .parse()
        .map_err(|error| sqlx::Error::Decode(Box::new(error)))
}

fn version_conflict(current: &DriveItemRecord, role: DriveRole) -> Result<DriveError, DriveError> {
    let mut shown = current.clone();
    shown.role = Some(role);
    let value =
        serde_json::to_value(&shown).map_err(|error| sqlx::Error::Encode(Box::new(error)))?;
    Ok(DriveError::VersionConflict {
        current: Box::new(value),
    })
}

#[allow(clippy::too_many_arguments)]
pub(super) async fn record(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    actor: &Actor,
    action: &str,
    item_id: Id,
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
        "drive_item",
        Some(item_id),
        request_id,
        metadata,
        now,
    )
    .await?;
    Ok(())
}

pub(super) async fn publish_changed(
    database: &Database,
    workspace_id: Id,
    recipients: Vec<Id>,
    drive_id: Id,
    item_id: Id,
) {
    events::publish(
        database,
        workspace_id,
        recipients,
        DriveChange::ItemChanged { drive_id, item_id },
    )
    .await;
}

/// Binds the sort value of a cursor with the type of the sort column.
fn bind_key(sql: &mut SqlBuilder, sort: SortKey, key: &str) -> Result<(), DriveError> {
    match sort {
        SortKey::Name => {
            sql.push_bind(key.to_owned());
        }
        SortKey::Modified | SortKey::Size => {
            let number: i64 = key.parse().map_err(|_| DriveError::Validation("cursor"))?;
            sql.push_bind(number);
        }
    }
    Ok(())
}

/// The cursor is the hex of `group \n id \n sort value`; the sort value is last, as a name may hold anything.
pub(super) fn encode_cursor(group: i64, key: &str, id: Id) -> String {
    let text = format!("{group}\n{id}\n{key}");
    text.bytes().map(|byte| format!("{byte:02x}")).collect()
}

pub(super) fn decode_cursor(cursor: &str) -> Option<(i64, String, String)> {
    if !cursor.len().is_multiple_of(2) || !cursor.is_ascii() {
        return None;
    }
    let bytes: Option<Vec<u8>> = (0..cursor.len())
        .step_by(2)
        .map(|index| u8::from_str_radix(&cursor[index..index + 2], 16).ok())
        .collect();
    let text = String::from_utf8(bytes?).ok()?;
    let mut parts = text.splitn(3, '\n');
    let group: i64 = parts
        .next()?
        .parse()
        .ok()
        .filter(|group| [0, 1].contains(group))?;
    let id = parts.next()?.parse::<Id>().ok()?.to_string();
    // Postgres refuses a NUL in text.
    let key = parts.next().filter(|key| !key.contains('\0'))?.to_owned();
    Some((group, key, id))
}

#[cfg(test)]
mod tests {
    use super::{decode_cursor, encode_cursor, split_name};
    use orbit_platform::Id;

    #[test]
    fn names_split_before_the_extension() {
        assert_eq!(split_name("report.pdf"), ("report", ".pdf"));
        assert_eq!(split_name("a.tar.gz"), ("a.tar", ".gz"));
        assert_eq!(split_name(".env"), (".env", ""));
        assert_eq!(split_name("Docs"), ("Docs", ""));
        assert_eq!(split_name("end."), ("end.", ""));
    }

    #[test]
    fn cursors_round_trip() {
        let id = Id::new_v7();
        let cursor = encode_cursor(1, "na\nme", id);
        assert_eq!(
            decode_cursor(&cursor),
            Some((1, "na\nme".to_owned(), id.to_string()))
        );
        assert_eq!(decode_cursor("zz"), None);
        assert_eq!(decode_cursor(""), None);
    }
}
