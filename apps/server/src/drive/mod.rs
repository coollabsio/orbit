//! Drive: files and folders in personal and shared drives.
//!
//! Every permission check of Drive goes through `access`; no route writes its own.

pub(crate) mod access;
pub(crate) mod admin;
pub(crate) mod download;
pub(crate) mod drives;
pub(crate) mod events;
pub mod finalize;
pub(crate) mod items;
pub(crate) mod model;
pub mod routes;
pub(crate) mod save;
pub(crate) mod shares;
pub(crate) mod trash;
pub mod uploads;

/// Drive's part of a user leaving the workspace, losing their account or becoming a guest: they lose their drive
/// memberships and the shares granted to them. The shares they made stay, and so does their personal drive, which
/// becomes an orphan for the admins (a guest's too, until they are a member again). A shared drive that loses its
/// last manager is allowed: the admin routes manage any shared drive. Their unfinished uploads expire now, so the
/// hourly job aborts the staged bytes (no storage call runs in the caller's write transaction).
pub(crate) async fn leaver_cleanup(
    conn: &mut sqlx::AnyConnection,
    workspace_id: orbit_platform::Id,
    user_id: orbit_platform::Id,
    now: orbit_platform::TimestampMillis,
) -> Result<(), sqlx::Error> {
    sqlx::query(
        "DELETE FROM drive_members WHERE user_id = $1 \
         AND drive_id IN (SELECT id FROM drives WHERE workspace_id = $2)",
    )
    .bind(user_id.to_string())
    .bind(workspace_id.to_string())
    .execute(&mut *conn)
    .await?;
    sqlx::query(
        "DELETE FROM drive_shares WHERE user_id = $1 \
         AND item_id IN (SELECT id FROM drive_items WHERE workspace_id = $2)",
    )
    .bind(user_id.to_string())
    .bind(workspace_id.to_string())
    .execute(&mut *conn)
    .await?;
    sqlx::query(
        "UPDATE drive_uploads SET expires_at = $1, lease_until = NULL \
         WHERE user_id = $2 AND workspace_id = $3 AND item_id IS NULL",
    )
    .bind(now.as_millis())
    .bind(user_id.to_string())
    .bind(workspace_id.to_string())
    .execute(&mut *conn)
    .await?;
    Ok(())
}

/// `leaver_cleanup` for every workspace an account leaves at once: the same three statements, whatever the number of
/// workspaces. It reads the account's memberships, so it runs before they are deleted; a membership that owns its
/// workspace stays, as in `delete_account`.
pub(crate) async fn account_cleanup(
    conn: &mut sqlx::AnyConnection,
    user_id: orbit_platform::Id,
    now: orbit_platform::TimestampMillis,
) -> Result<(), sqlx::Error> {
    sqlx::query(
        "DELETE FROM drive_members WHERE user_id = $1 AND drive_id IN (\
         SELECT drive.id FROM drives AS drive \
         JOIN memberships AS membership ON membership.workspace_id = drive.workspace_id \
         WHERE membership.user_id = $1 AND membership.id NOT IN \
         (SELECT owner_membership_id FROM workspaces WHERE owner_membership_id IS NOT NULL))",
    )
    .bind(user_id.to_string())
    .execute(&mut *conn)
    .await?;
    // From the account's shares outward: the workspaces can hold far more items than were shared with it.
    sqlx::query(
        "DELETE FROM drive_shares WHERE user_id = $1 AND item_id IN (\
         SELECT share.item_id FROM drive_shares AS share \
         JOIN drive_items AS item ON item.id = share.item_id \
         JOIN memberships AS membership ON membership.workspace_id = item.workspace_id \
         WHERE share.user_id = $1 AND membership.user_id = $1 AND membership.id NOT IN \
         (SELECT owner_membership_id FROM workspaces WHERE owner_membership_id IS NOT NULL))",
    )
    .bind(user_id.to_string())
    .execute(&mut *conn)
    .await?;
    sqlx::query(
        "UPDATE drive_uploads SET expires_at = $1, lease_until = NULL \
         WHERE user_id = $2 AND item_id IS NULL AND workspace_id IN (\
         SELECT workspace_id FROM memberships WHERE user_id = $2 AND id NOT IN \
         (SELECT owner_membership_id FROM workspaces WHERE owner_membership_id IS NOT NULL))",
    )
    .bind(now.as_millis())
    .bind(user_id.to_string())
    .execute(&mut *conn)
    .await?;
    Ok(())
}

/// Tests only: `access` for integration tests, which cannot reach `pub(crate)` items. Each function takes
/// a user id and applies `membership::actor` first, as the routes do.
#[doc(hidden)]
pub mod testing {
    use orbit_platform::Id;

    use super::access;
    use crate::repositories::membership;

    async fn actor(
        conn: &mut sqlx::AnyConnection,
        workspace_id: Id,
        user_id: Id,
    ) -> Result<Option<orbit_domain::Actor>, sqlx::Error> {
        membership::actor(&mut *conn, workspace_id, user_id).await
    }

    pub async fn role_on_drive(
        conn: &mut sqlx::AnyConnection,
        workspace_id: Id,
        user_id: Id,
        drive_id: Id,
    ) -> Result<Option<&'static str>, sqlx::Error> {
        let Some(actor) = actor(conn, workspace_id, user_id).await? else {
            return Ok(None);
        };
        Ok(access::role_on_drive(conn, workspace_id, &actor, drive_id)
            .await?
            .map(access::DriveRole::as_str))
    }

    pub async fn role_on_item(
        conn: &mut sqlx::AnyConnection,
        workspace_id: Id,
        user_id: Id,
        item_id: Id,
    ) -> Result<Option<&'static str>, sqlx::Error> {
        let Some(actor) = actor(conn, workspace_id, user_id).await? else {
            return Ok(None);
        };
        Ok(access::role_on_item(conn, workspace_id, &actor, item_id)
            .await?
            .map(access::DriveRole::as_str))
    }

    pub async fn share_root(
        conn: &mut sqlx::AnyConnection,
        workspace_id: Id,
        user_id: Id,
        item_id: Id,
    ) -> Result<Option<Id>, sqlx::Error> {
        let Some(actor) = actor(conn, workspace_id, user_id).await? else {
            return Ok(None);
        };
        access::share_root(conn, workspace_id, &actor, item_id).await
    }

    pub async fn audience(
        conn: &mut sqlx::AnyConnection,
        workspace_id: Id,
        item_id: Id,
    ) -> Result<Vec<Id>, sqlx::Error> {
        access::audience(conn, workspace_id, item_id).await
    }

    /// The ids of the items the user sees, from `visible_items_cte`.
    pub async fn visible_item_ids(
        conn: &mut sqlx::AnyConnection,
        user_id: Id,
    ) -> Result<Vec<Id>, sqlx::Error> {
        let sql = format!(
            "{} SELECT DISTINCT item_id FROM visible",
            access::visible_items_cte("$1")
        );
        let rows: Vec<String> = sqlx::query_scalar(sqlx::AssertSqlSafe(sql))
            .bind(user_id.to_string())
            .fetch_all(conn)
            .await?;
        Ok(rows.iter().filter_map(|id| id.parse().ok()).collect())
    }
}
