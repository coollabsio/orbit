//! The Drive section of an export: `drive/drives.json` and `drive/<drive-id>/items-<n>.json`.
//!
//! A full export holds the My Drive of the requester and the shared drives the requester has a role on (a member,
//! or someone who sees the linked project), a personal export only the My Drive. Another member's My Drive is never
//! exported, not even for an owner or an administrator, and neither are items that are only reachable through a share
//! on another member's My Drive. Only live (not trashed), `ready` folders and files are written, like the trashed
//! pages that no export holds; unfinished uploads are not. Items go out in pages of [`PAGE`] rows, parents before
//! children, and the file bytes stream through [`Files`], so no step holds a whole drive in memory.

use orbit_platform::{Row, SqlBuilder};
use serde_json::{Value, json};

use super::{ExportError, ExportMode, Files, People, Source, ZipSink, time};
use crate::drive::access;
use crate::repositories::membership;

/// Items per `items-<n>.json` file.
const PAGE: i64 = 500;

/// Folders and files of a drive, parents first: by depth, then id. The depth cap only stops a `parent_id` cycle.
const ITEMS: &str = "WITH RECURSIVE tree(id, depth) AS ( \
     SELECT id, 1 FROM drive_items WHERE drive_id = $1 AND parent_id IS NULL AND trashed_at IS NULL \
     AND status = 'ready' AND kind IN ('folder', 'file') \
     UNION ALL \
     SELECT child.id, tree.depth + 1 FROM drive_items AS child JOIN tree ON child.parent_id = tree.id \
     WHERE child.trashed_at IS NULL AND child.status = 'ready' AND child.kind IN ('folder', 'file') \
     AND tree.depth < 1000) \
     SELECT drive_items.id, drive_items.parent_id, drive_items.kind, drive_items.name, drive_items.media_type, \
     drive_items.byte_size, drive_items.created_by, drive_items.updated_by, drive_items.created_at, \
     drive_items.updated_at, drive_items.blob_id, CAST(tree.depth AS BIGINT) AS depth, \
     attachment_blobs.storage_key, attachment_blobs.deleted_at AS blob_deleted_at \
     FROM tree JOIN drive_items ON drive_items.id = tree.id \
     LEFT JOIN attachment_blobs ON attachment_blobs.id = drive_items.blob_id \
     WHERE tree.depth > $2 OR (tree.depth = $2 AND drive_items.id > $3) \
     ORDER BY tree.depth, drive_items.id LIMIT $4";

pub(super) async fn drives(
    source: &Source<'_>,
    zip: &ZipSink,
    people: &People,
    files: &mut Files,
) -> Result<(), ExportError> {
    let pool = source.database.pool();
    let workspace = source.workspace_id.to_string();
    let actor = source.actor_id.to_string();
    let mut listed: Vec<sqlx::any::AnyRow> = sqlx::query(
        "SELECT id, kind, name, icon, project_id, owner_user_id, created_by, created_at FROM drives \
         WHERE workspace_id = $1 AND kind = 'personal' AND owner_user_id = $2 AND deleted_at IS NULL",
    )
    .bind(&workspace)
    .bind(&actor)
    .fetch_all(pool)
    .await?;
    if source.mode == ExportMode::Full
        && let Some(requester) =
            membership::actor(pool, source.workspace_id, source.actor_id).await?
    {
        let shared = sqlx::query(
            "SELECT id, kind, name, icon, project_id, owner_user_id, created_by, created_at FROM drives \
             WHERE workspace_id = $1 AND kind = 'shared' AND deleted_at IS NULL ORDER BY lower(name), id",
        )
        .bind(&workspace)
        .fetch_all(pool)
        .await?;
        let mut connection = pool.acquire().await?;
        for drive in shared {
            let Ok(id) = drive.get::<String, _>("id").parse() else {
                continue;
            };
            if access::role_on_drive(&mut connection, source.workspace_id, &requester, id)
                .await?
                .is_some()
            {
                listed.push(drive);
            }
        }
    }
    if listed.is_empty() {
        return Ok(());
    }

    let mut documents = Vec::with_capacity(listed.len());
    for drive in listed {
        if source.cancel.is_cancelled() {
            return Err(ExportError::Cancelled);
        }
        let id: String = drive.get("id");
        let members: Vec<Value> = sqlx::query(
            "SELECT user_id, role, added_by, created_at FROM drive_members WHERE drive_id = $1 \
             ORDER BY created_at, user_id",
        )
        .bind(&id)
        .fetch_all(pool)
        .await?
        .into_iter()
        .map(|member| {
            json!({
                "user": people.of(Some(member.get("user_id"))),
                "role": member.get::<String, _>("role"),
                "added_by": people.of(Some(member.get("added_by"))),
                "created_at": time(member.get("created_at")),
            })
        })
        .collect();
        items(source, zip, people, files, &id).await?;
        documents.push(json!({
            "id": id,
            "kind": drive.get::<String, _>("kind"),
            "name": drive.get::<Option<String>, _>("name"),
            "icon": drive.get::<Option<String>, _>("icon"),
            "project_id": drive.get::<Option<String>, _>("project_id"),
            "owner": people.of(drive.get("owner_user_id")),
            "created_by": people.of(drive.get("created_by")),
            "created_at": time(drive.get("created_at")),
            "members": members,
        }));
    }
    zip.json(
        "drive/drives.json".to_owned(),
        &json!({"drives": documents}),
    )
    .await
}

/// Writes the items of one drive, a page at a time.
async fn items(
    source: &Source<'_>,
    zip: &ZipSink,
    people: &People,
    files: &mut Files,
    drive_id: &str,
) -> Result<(), ExportError> {
    let pool = source.database.pool();
    let (mut depth, mut after) = (0_i64, String::new());
    let mut page = 1_u32;
    loop {
        if source.cancel.is_cancelled() {
            return Err(ExportError::Cancelled);
        }
        let rows = sqlx::query(sqlx::AssertSqlSafe(ITEMS))
            .bind(drive_id)
            .bind(depth)
            .bind(&after)
            .bind(PAGE)
            .fetch_all(pool)
            .await?;
        let Some(last) = rows.last() else {
            return Ok(());
        };
        depth = last.get("depth");
        after = last.get("id");

        let mut query = SqlBuilder::new(
            "SELECT item_id, user_id, role, shared_by, created_at FROM drive_shares WHERE item_id IN (",
        );
        {
            let mut ids = query.separated(", ");
            for row in &rows {
                ids.push_bind(row.get::<String, _>("id"));
            }
        }
        query.push(") ORDER BY item_id, created_at, user_id");
        let mut shares: std::collections::HashMap<String, Vec<Value>> =
            std::collections::HashMap::new();
        for share in query.build().fetch_all(pool).await? {
            super::push(
                &mut shares,
                share.get("item_id"),
                json!({
                    "user": people.of(Some(share.get("user_id"))),
                    "role": share.get::<String, _>("role"),
                    "shared_by": people.of(Some(share.get("shared_by"))),
                    "created_at": time(share.get("created_at")),
                }),
            );
        }

        let mut document = Vec::with_capacity(rows.len());
        for row in &rows {
            let id: String = row.get("id");
            let name: String = row.get("name");
            let media_type: Option<String> = row.get("media_type");
            let path = match row.get::<Option<String>, _>("blob_id") {
                Some(_) => files.add(
                    row,
                    &name,
                    media_type.as_deref().unwrap_or("application/octet-stream"),
                ),
                None => Value::Null,
            };
            document.push(json!({
                "id": id,
                "parent_id": row.get::<Option<String>, _>("parent_id"),
                "kind": row.get::<String, _>("kind"),
                "name": name,
                "media_type": media_type,
                "size_bytes": row.get::<i64, _>("byte_size"),
                "depth": row.get::<i64, _>("depth"),
                "created_by": people.of(Some(row.get("created_by"))),
                "updated_by": people.of(Some(row.get("updated_by"))),
                "created_at": time(row.get("created_at")),
                "updated_at": time(row.get("updated_at")),
                "blob_id": row.get::<Option<String>, _>("blob_id"),
                "path": path,
                "shares": shares.remove(&id).unwrap_or_default(),
            }));
        }
        let last_page = i64::try_from(rows.len()).unwrap_or(PAGE) < PAGE;
        zip.json(
            format!("drive/{drive_id}/items-{page:05}.json"),
            &Value::Array(document),
        )
        .await?;
        if last_page {
            return Ok(());
        }
        page += 1;
    }
}
