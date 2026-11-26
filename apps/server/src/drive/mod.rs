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
