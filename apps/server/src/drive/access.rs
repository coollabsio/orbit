//! Who may do what in a drive. All Drive access checks live here: one Rust function for "role of a user on an
//! item" and one SQL fragment for "the items a user sees", the same pattern as `project_access`.
//!
//! A user's role on an item is the highest of: the owner of a personal drive (`Owner`); an explicit
//! `drive_members` role; for a drive linked to a project, `Editor` for whoever sees the project (`Manager` for
//! workspace owners and admins who see it), but nothing while the project is in the trash; and a
//! `drive_shares` role on the item or an ancestor folder.
//! Guests have no role. Workspace owners and admins get no role on other drives. A drive in the trash
//! (`deleted_at` set) gives nobody a role.

use orbit_domain::{Actor, WorkspaceRole};
use orbit_platform::{Flag, Id, Row, SqlBuilder};
use serde::{Serialize, Serializer};
use sqlx::AnyConnection;
use std::collections::{HashMap, HashSet};

use crate::repositories::project_access::user_sees_project_sql;

/// A role on a drive or an item, lowest first.
#[derive(Clone, Copy, Debug, Eq, Hash, Ord, PartialEq, PartialOrd)]
pub(crate) enum DriveRole {
    Viewer,
    Commenter,
    Editor,
    Manager,
    Owner,
}

impl DriveRole {
    #[must_use]
    pub(crate) fn as_str(self) -> &'static str {
        match self {
            Self::Viewer => "viewer",
            Self::Commenter => "commenter",
            Self::Editor => "editor",
            Self::Manager => "manager",
            Self::Owner => "owner",
        }
    }

    #[must_use]
    pub(crate) fn parse(value: &str) -> Option<Self> {
        match value {
            "viewer" => Some(Self::Viewer),
            "commenter" => Some(Self::Commenter),
            "editor" => Some(Self::Editor),
            "manager" => Some(Self::Manager),
            "owner" => Some(Self::Owner),
            _ => None,
        }
    }

    /// Upload, create, rename, move, trash and restore.
    #[must_use]
    pub(crate) fn can_edit(self) -> bool {
        self >= Self::Editor
    }

    /// Delete forever, empty the trash, drive settings and members.
    #[must_use]
    pub(crate) fn can_manage(self) -> bool {
        self >= Self::Manager
    }

    /// Share an item.
    #[must_use]
    pub(crate) fn can_share(self) -> bool {
        self >= Self::Editor
    }
}

impl Serialize for DriveRole {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_str(self.as_str())
    }
}

/// A drive row as far as access needs it.
struct DriveAccess {
    kind: String,
    owner_user_id: Option<String>,
    project_id: Option<String>,
}

async fn drive_access(
    conn: &mut AnyConnection,
    workspace_id: Id,
    drive_id: Id,
) -> Result<Option<DriveAccess>, sqlx::Error> {
    let row: Option<(String, Option<String>, Option<String>)> = sqlx::query_as(
        "SELECT kind, owner_user_id, project_id FROM drives \
         WHERE id = $1 AND workspace_id = $2 AND deleted_at IS NULL",
    )
    .bind(drive_id.to_string())
    .bind(workspace_id.to_string())
    .fetch_optional(&mut *conn)
    .await?;
    Ok(row.map(|(kind, owner_user_id, project_id)| DriveAccess {
        kind,
        owner_user_id,
        project_id,
    }))
}

/// The actor's role on the drive itself (not counting item shares), or `None`.
pub(crate) async fn role_on_drive(
    conn: &mut AnyConnection,
    workspace_id: Id,
    actor: &Actor,
    drive_id: Id,
) -> Result<Option<DriveRole>, sqlx::Error> {
    if actor.is_guest() {
        return Ok(None);
    }
    match drive_access(conn, workspace_id, drive_id).await? {
        Some(drive) => drive_role(conn, actor, drive_id, &drive).await,
        None => Ok(None),
    }
}

async fn drive_role(
    conn: &mut AnyConnection,
    actor: &Actor,
    drive_id: Id,
    drive: &DriveAccess,
) -> Result<Option<DriveRole>, sqlx::Error> {
    let user_id = actor.user_id.to_string();
    if drive.kind == "personal" {
        return Ok(
            (drive.owner_user_id.as_deref() == Some(user_id.as_str())).then_some(DriveRole::Owner)
        );
    }
    let member: Option<String> =
        sqlx::query_scalar("SELECT role FROM drive_members WHERE drive_id = $1 AND user_id = $2")
            .bind(drive_id.to_string())
            .bind(&user_id)
            .fetch_optional(&mut *conn)
            .await?;
    let mut sees = false;
    if let Some(project_id) = &drive.project_id {
        let Flag(seen) = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
            "SELECT EXISTS (SELECT 1 FROM users WHERE users.id = $1 AND {})",
            linked_project_sql("$2", "users.id")
        )))
        .bind(&user_id)
        .bind(project_id)
        .fetch_one(&mut *conn)
        .await?;
        sees = seen;
    }
    Ok(shared_drive_role(actor, member.as_deref(), sees))
}

/// The actor's role on a live shared drive from its `drive_members` role and whether they see the drive's linked
/// project (see the module comment).
fn shared_drive_role(actor: &Actor, member: Option<&str>, sees_project: bool) -> Option<DriveRole> {
    if actor.is_guest() {
        return None;
    }
    let role = member.and_then(DriveRole::parse);
    if !sees_project {
        return role;
    }
    let linked = if matches!(actor.role, WorkspaceRole::Owner | WorkspaceRole::Admin) {
        DriveRole::Manager
    } else {
        DriveRole::Editor
    };
    role.max(Some(linked))
}

/// SQL condition: the user sees the project that a drive is linked to, as [`user_sees_project_sql`], and the
/// project is not in the trash.
#[must_use]
pub(super) fn linked_project_sql(project_id_sql: &str, user_id_sql: &str) -> String {
    format!(
        "(EXISTS (SELECT 1 FROM projects AS linked_project WHERE linked_project.id = {project_id_sql} \
         AND linked_project.deleted_at IS NULL) AND {})",
        user_sees_project_sql(project_id_sql, user_id_sql)
    )
}

/// Columns that give, for each row of `drives` in a query, what [`shared_drive_role_of`] needs: the user's
/// `drive_members` role (`member_role`) and whether they see the linked project (`sees_project`). `user_bind` is
/// the placeholder of the user id. One query for a list of drives, instead of one [`role_on_drive`] each.
pub(crate) fn shared_drive_role_columns(user_bind: &str) -> String {
    format!(
        "(SELECT drive_members.role FROM drive_members WHERE drive_members.drive_id = drives.id \
         AND drive_members.user_id = {user_bind}) AS member_role, \
         CAST(CASE WHEN drives.project_id IS NOT NULL AND {} THEN 1 ELSE 0 END AS BIGINT) AS sees_project",
        linked_project_sql("drives.project_id", user_bind)
    )
}

/// The actor's role on a live shared drive row read with [`shared_drive_role_columns`].
pub(crate) fn shared_drive_role_of(
    actor: &Actor,
    row: &sqlx::any::AnyRow,
) -> Result<Option<DriveRole>, sqlx::Error> {
    let member: Option<String> = row.try_get("member_role")?;
    let sees: i64 = row.try_get("sees_project")?;
    Ok(shared_drive_role(actor, member.as_deref(), sees != 0))
}

/// The item and its ancestors, from the item (depth 0) up to the drive root. The depth cap is defence in
/// depth: a `parent_id` cycle (which a move refuses) must not hang a query.
pub(crate) const ITEM_CHAIN_CTE: &str = "WITH RECURSIVE chain(id, parent_id, depth) AS ( \
     SELECT id, parent_id, 0 FROM drive_items WHERE id = $1 \
     UNION ALL \
     SELECT parent.id, parent.parent_id, chain.depth + 1 FROM drive_items AS parent \
     JOIN chain ON parent.id = chain.parent_id WHERE chain.depth < 1000)";

async fn item_drive(
    conn: &mut AnyConnection,
    workspace_id: Id,
    item_id: Id,
) -> Result<Option<Id>, sqlx::Error> {
    let drive: Option<String> =
        sqlx::query_scalar("SELECT drive_id FROM drive_items WHERE id = $1 AND workspace_id = $2")
            .bind(item_id.to_string())
            .bind(workspace_id.to_string())
            .fetch_optional(&mut *conn)
            .await?;
    Ok(drive.and_then(|drive| drive.parse().ok()))
}

/// The actor's role on the item: the highest of the drive role and every share on the item or an ancestor.
pub(crate) async fn role_on_item(
    conn: &mut AnyConnection,
    workspace_id: Id,
    actor: &Actor,
    item_id: Id,
) -> Result<Option<DriveRole>, sqlx::Error> {
    if actor.is_guest() {
        return Ok(None);
    }
    let Some(drive_id) = item_drive(conn, workspace_id, item_id).await? else {
        return Ok(None);
    };
    let Some(drive) = drive_access(conn, workspace_id, drive_id).await? else {
        return Ok(None);
    };
    let mut role = drive_role(conn, actor, drive_id, &drive).await?;
    let shares: Vec<String> = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "{ITEM_CHAIN_CTE} SELECT drive_shares.role FROM drive_shares \
         JOIN chain ON chain.id = drive_shares.item_id WHERE drive_shares.user_id = $2"
    )))
    .bind(item_id.to_string())
    .bind(actor.user_id.to_string())
    .fetch_all(&mut *conn)
    .await?;
    for share in shares.iter().filter_map(|share| DriveRole::parse(share)) {
        role = role.max(Some(share));
    }
    Ok(role)
}

/// For a user who reaches the item only through shares (no role on its drive): the highest ancestor, or the
/// item itself, that is shared with them. Their path starts there ([`write_root`] is for writes). `None` when they
/// have a role on the drive, or no share on the item or an ancestor.
pub(crate) async fn share_root(
    conn: &mut AnyConnection,
    workspace_id: Id,
    actor: &Actor,
    item_id: Id,
) -> Result<Option<Id>, sqlx::Error> {
    if actor.is_guest() {
        return Ok(None);
    }
    let Some(drive_id) = item_drive(conn, workspace_id, item_id).await? else {
        return Ok(None);
    };
    Ok(
        share_roots(conn, workspace_id, actor, &[(item_id, drive_id)])
            .await?
            .remove(&item_id),
    )
}

/// [`share_root`] for writes: for a user who may edit the item only through shares (no role on its drive, or one
/// below `Editor`), the highest ancestor, or the item itself, that they have an editor share on. `None` when they
/// may edit the drive, or have no editor share on the item or an ancestor.
pub(crate) async fn write_root(
    conn: &mut AnyConnection,
    workspace_id: Id,
    actor: &Actor,
    item_id: Id,
) -> Result<Option<Id>, sqlx::Error> {
    if actor.is_guest() {
        return Ok(None);
    }
    let Some(drive_id) = item_drive(conn, workspace_id, item_id).await? else {
        return Ok(None);
    };
    let role = role_on_drive(conn, workspace_id, actor, drive_id).await?;
    if role.is_some_and(DriveRole::can_edit) {
        return Ok(None);
    }
    let root: Option<String> = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "{ITEM_CHAIN_CTE} SELECT chain.id FROM chain \
         JOIN drive_shares ON drive_shares.item_id = chain.id \
         WHERE drive_shares.user_id = $2 AND drive_shares.role = 'editor' \
         ORDER BY chain.depth DESC LIMIT 1"
    )))
    .bind(item_id.to_string())
    .bind(actor.user_id.to_string())
    .fetch_optional(&mut *conn)
    .await?;
    Ok(root.and_then(|root| root.parse().ok()))
}

/// `share_root` for many items at once, in a bounded number of queries. `items` are `(item id, drive id)`.
/// Returns the items that have a share root, with that root. An item is left out when the user has a role on
/// its drive, when its drive is in the trash, or when it has no share on it or an ancestor.
pub(crate) async fn share_roots(
    conn: &mut AnyConnection,
    workspace_id: Id,
    actor: &Actor,
    items: &[(Id, Id)],
) -> Result<HashMap<Id, Id>, sqlx::Error> {
    let mut roots = HashMap::new();
    if actor.is_guest() || items.is_empty() {
        return Ok(roots);
    }
    let mut with_role: HashMap<Id, bool> = HashMap::new();
    let mut share_only = Vec::new();
    for (item_id, drive_id) in items {
        if !with_role.contains_key(drive_id) {
            let has = role_on_drive(conn, workspace_id, actor, *drive_id)
                .await?
                .is_some();
            with_role.insert(*drive_id, has);
        }
        if !with_role[drive_id] {
            share_only.push(*item_id);
        }
    }
    let mut seen = HashSet::new();
    share_only.retain(|id| seen.insert(*id));
    for batch in share_only.chunks(200) {
        let mut sql = SqlBuilder::new(
            "WITH RECURSIVE chain(origin, id, parent_id, depth) AS ( \
             SELECT id, id, parent_id, 0 FROM drive_items WHERE id IN (",
        );
        {
            let mut list = sql.separated(", ");
            for id in batch {
                list.push_bind(id.to_string());
            }
        }
        sql.push(
            ") UNION ALL \
             SELECT chain.origin, parent.id, parent.parent_id, chain.depth + 1 FROM drive_items AS parent \
             JOIN chain ON parent.id = chain.parent_id WHERE chain.depth < 1000) \
             SELECT chain.origin, chain.id FROM chain \
             JOIN drive_items AS origin_item ON origin_item.id = chain.origin \
             JOIN drives AS origin_drive ON origin_drive.id = origin_item.drive_id \
             AND origin_drive.deleted_at IS NULL \
             JOIN drive_shares ON drive_shares.item_id = chain.id AND drive_shares.user_id = ",
        );
        sql.push_bind(actor.user_id.to_string());
        sql.push(" ORDER BY chain.origin, chain.depth DESC");
        let rows = sql.build().fetch_all(&mut *conn).await?;
        for row in &rows {
            let origin: String = row.get("origin");
            let root: String = row.get("id");
            if let (Ok(origin), Ok(root)) = (origin.parse::<Id>(), root.parse::<Id>()) {
                // Topmost first: keep the first row of each origin.
                roots.entry(origin).or_insert(root);
            }
        }
    }
    Ok(roots)
}

/// SQL: a `WITH RECURSIVE` clause that defines `visible(item_id, role)`: every item the user sees, with a role
/// they have on it. An item can appear in several rows (one per source of access); take the highest role.
/// `user_id_bind` is the SQL for the user's id, usually a placeholder such as `$1`; the caller binds it. Append
/// a `SELECT` that reads `visible`. Guests, users outside the drive's workspace and drives in the trash see
/// nothing. A folder's items come in through the drive roles or the share rows, as in `role_on_item`.
#[must_use]
pub(crate) fn visible_items_cte(user_id_bind: &str) -> String {
    let u = user_id_bind;
    let linked = linked_project_sql("visible_drive.project_id", u);
    // The user is a non-guest member of the drive's workspace.
    let member = format!(
        "EXISTS (SELECT 1 FROM memberships AS visible_member \
         WHERE visible_member.workspace_id = visible_drive.workspace_id \
         AND visible_member.user_id = {u} AND visible_member.role <> 'guest')"
    );
    format!(
        "WITH RECURSIVE visible_shared(item_id, role) AS ( \
         SELECT drive_shares.item_id, drive_shares.role FROM drive_shares \
         JOIN drive_items AS visible_root ON visible_root.id = drive_shares.item_id \
         JOIN drives AS visible_drive ON visible_drive.id = visible_root.drive_id \
         WHERE drive_shares.user_id = {u} AND visible_drive.deleted_at IS NULL AND {member} \
         UNION \
         SELECT child.id, visible_shared.role FROM drive_items AS child \
         JOIN visible_shared ON child.parent_id = visible_shared.item_id), \
         visible(item_id, role) AS ( \
         SELECT drive_items.id, 'owner' FROM drive_items \
         JOIN drives AS visible_drive ON visible_drive.id = drive_items.drive_id \
         WHERE visible_drive.kind = 'personal' AND visible_drive.owner_user_id = {u} \
         AND visible_drive.deleted_at IS NULL AND {member} \
         UNION ALL \
         SELECT drive_items.id, drive_members.role FROM drive_items \
         JOIN drives AS visible_drive ON visible_drive.id = drive_items.drive_id \
         JOIN drive_members ON drive_members.drive_id = visible_drive.id AND drive_members.user_id = {u} \
         WHERE visible_drive.kind = 'shared' AND visible_drive.deleted_at IS NULL AND {member} \
         UNION ALL \
         SELECT drive_items.id, (CASE WHEN EXISTS (SELECT 1 FROM memberships AS visible_admin \
         WHERE visible_admin.workspace_id = visible_drive.workspace_id AND visible_admin.user_id = {u} \
         AND visible_admin.role IN ('owner', 'admin')) THEN 'manager' ELSE 'editor' END) \
         FROM drive_items \
         JOIN drives AS visible_drive ON visible_drive.id = drive_items.drive_id \
         WHERE visible_drive.kind = 'shared' AND visible_drive.project_id IS NOT NULL \
         AND visible_drive.deleted_at IS NULL \
         AND {member} AND {linked} \
         UNION ALL \
         SELECT item_id, role FROM visible_shared) "
    )
}

/// Every non-guest member of the workspace who has any role on the item.
pub(crate) async fn audience(
    conn: &mut AnyConnection,
    workspace_id: Id,
    item_id: Id,
) -> Result<Vec<Id>, sqlx::Error> {
    let Some(drive_id) = item_drive(conn, workspace_id, item_id).await? else {
        return Ok(Vec::new());
    };
    let linked = linked_project_sql("drive_audience.project_id", "memberships.user_id");
    let rows: Vec<String> = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "{ITEM_CHAIN_CTE} SELECT DISTINCT memberships.user_id FROM memberships \
         JOIN drives AS drive_audience ON drive_audience.id = $2 \
         WHERE memberships.workspace_id = $3 AND memberships.role <> 'guest' \
         AND drive_audience.workspace_id = $3 AND drive_audience.deleted_at IS NULL AND ( \
         (drive_audience.kind = 'personal' AND drive_audience.owner_user_id = memberships.user_id) \
         OR (drive_audience.kind = 'shared' AND EXISTS (SELECT 1 FROM drive_members \
         WHERE drive_members.drive_id = drive_audience.id \
         AND drive_members.user_id = memberships.user_id)) \
         OR EXISTS (SELECT 1 FROM drive_shares JOIN chain ON chain.id = drive_shares.item_id \
         WHERE drive_shares.user_id = memberships.user_id) \
         OR (drive_audience.kind = 'shared' AND drive_audience.project_id IS NOT NULL AND {linked}))"
    )))
    .bind(item_id.to_string())
    .bind(drive_id.to_string())
    .bind(workspace_id.to_string())
    .fetch_all(&mut *conn)
    .await?;
    Ok(rows.iter().filter_map(|id| id.parse().ok()).collect())
}

/// SQL condition for the Inbox: the user whose id is the expression `user_sql` still has access to the item
/// whose id is the expression `item_sql` (a role on its drive, or a share on it or an ancestor). Both
/// expressions are columns of the outer query; it binds nothing. Used to hide the notice of a share that was
/// withdrawn.
#[must_use]
pub(crate) fn user_sees_item_sql(item_sql: &str, user_sql: &str) -> String {
    let linked = linked_project_sql("notice_drive.project_id", user_sql);
    format!(
        "EXISTS (WITH RECURSIVE notice_chain(id, parent_id, depth) AS ( \
         SELECT id, parent_id, 0 FROM drive_items WHERE id = {item_sql} \
         UNION ALL \
         SELECT parent.id, parent.parent_id, notice_chain.depth + 1 FROM drive_items AS parent \
         JOIN notice_chain ON parent.id = notice_chain.parent_id WHERE notice_chain.depth < 1000) \
         SELECT 1 FROM drive_items AS notice_item \
         JOIN drives AS notice_drive ON notice_drive.id = notice_item.drive_id \
         WHERE notice_item.id = {item_sql} AND notice_drive.deleted_at IS NULL \
         AND EXISTS (SELECT 1 FROM memberships AS notice_member \
         WHERE notice_member.workspace_id = notice_drive.workspace_id AND notice_member.user_id = {user_sql} \
         AND notice_member.role <> 'guest') AND ( \
         (notice_drive.kind = 'personal' AND notice_drive.owner_user_id = {user_sql}) \
         OR (notice_drive.kind = 'shared' AND EXISTS (SELECT 1 FROM drive_members \
         WHERE drive_members.drive_id = notice_drive.id AND drive_members.user_id = {user_sql})) \
         OR (notice_drive.kind = 'shared' AND notice_drive.project_id IS NOT NULL AND {linked}) \
         OR EXISTS (SELECT 1 FROM drive_shares JOIN notice_chain ON notice_chain.id = drive_shares.item_id \
         WHERE drive_shares.user_id = {user_sql})))"
    )
}

/// SQL condition for the Inbox: the user (`user_sql`) still has a role on the shared drive `drive_sql`.
#[must_use]
pub(crate) fn user_in_drive_sql(drive_sql: &str, user_sql: &str) -> String {
    let linked = linked_project_sql("notice_drive.project_id", user_sql);
    format!(
        "EXISTS (SELECT 1 FROM drives AS notice_drive WHERE notice_drive.id = {drive_sql} \
         AND notice_drive.kind = 'shared' AND notice_drive.deleted_at IS NULL \
         AND EXISTS (SELECT 1 FROM memberships AS notice_member \
         WHERE notice_member.workspace_id = notice_drive.workspace_id AND notice_member.user_id = {user_sql} \
         AND notice_member.role <> 'guest') AND ( \
         EXISTS (SELECT 1 FROM drive_members WHERE drive_members.drive_id = notice_drive.id \
         AND drive_members.user_id = {user_sql}) \
         OR (notice_drive.project_id IS NOT NULL AND {linked})))"
    )
}
