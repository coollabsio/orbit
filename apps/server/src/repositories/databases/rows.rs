//! A database's rows: the repository methods that create, change, trash and move them, and the
//! queries that read rows and write their values.

use std::collections::{BTreeMap, HashMap, HashSet};

use orbit_platform::Row;
use orbit_platform::{Database, Id, SqlBuilder, TimestampMillis};
use serde_json::{Value, json};
use sqlx::{Any, Transaction};

use super::computed::RelatedPage;
use super::search::{SearchRows, refresh_search_text, refresh_search_text_later};
use super::templates::Children;
use super::{
    CellValue, ComputeScope, DatabaseError, DatabaseRepository, DatabaseRow, NOT_TEMPLATE, NewRow,
    Property, PropertyKind, RowPlacement, ensure_row_capacity, open, parse_id, parse_value,
    properties_in_tx, record_with, store_computed_rows, title_key,
};
use super::{cells, computed, files, relations, search, templates, unique_id};
use crate::billing::TrialLimit;
use crate::collab::CollabHub;
use crate::repositories::billing::ensure_trial_capacity;
use crate::repositories::pages::{POSITION_GAP, PageSpace, renumber_spaced};

impl DatabaseRepository {
    pub async fn create_row(
        &self,
        workspace_id: Id,
        database_id: Id,
        actor_id: Id,
        input: NewRow,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<DatabaseRow, DatabaseError> {
        self.insert_row(
            Id::new_v7(),
            workspace_id,
            database_id,
            actor_id,
            input,
            None,
            request_id,
            now,
        )
        .await
    }

    /// [`Self::create_row`] with a caller-chosen id, so a resumable job (the Notion import) can
    /// record the id before the row exists. Unique ID numbers in `input` are kept.
    #[allow(clippy::too_many_arguments)]
    pub async fn create_row_with_id(
        &self,
        row_id: Id,
        workspace_id: Id,
        database_id: Id,
        actor_id: Id,
        mut input: NewRow,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<DatabaseRow, DatabaseError> {
        let mut tx = self.database.immediate_transaction().await?;
        let properties = properties_in_tx(&mut tx, database_id).await?;
        let numbers = unique_id::take_imported(&properties, &mut input.values);
        let mut row = Self::insert_row_in_tx(
            &self.database,
            &mut tx,
            row_id,
            workspace_id,
            database_id,
            actor_id,
            input,
            None,
            request_id,
            now,
        )
        .await?;
        unique_id::keep_imported(
            &mut tx,
            workspace_id,
            database_id,
            &mut row,
            numbers,
            actor_id,
            now,
        )
        .await?;
        tx.commit().await?;
        Ok(row)
    }

    /// A new row, filled from `template` (its id and the day "today" means) when given.
    #[allow(clippy::too_many_arguments)]
    pub(super) async fn insert_row(
        &self,
        row_id: Id,
        workspace_id: Id,
        database_id: Id,
        actor_id: Id,
        input: NewRow,
        template: Option<(Id, String)>,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<DatabaseRow, DatabaseError> {
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let row = Self::insert_row_in_tx(
            &self.database,
            &mut tx,
            row_id,
            workspace_id,
            database_id,
            actor_id,
            input,
            template,
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        Ok(row)
    }

    /// [`Self::insert_row`] inside the caller's write transaction (a button's `add_row`).
    #[allow(clippy::too_many_arguments)]
    pub(in crate::repositories) async fn insert_row_in_tx(
        database: &Database,
        tx: &mut Transaction<'_, Any>,
        row_id: Id,
        workspace_id: Id,
        database_id: Id,
        actor_id: Id,
        mut input: NewRow,
        template: Option<(Id, String)>,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<DatabaseRow, DatabaseError> {
        let page = open(tx, workspace_id, database_id, actor_id).await?;
        ensure_row_capacity(tx, database_id, 1).await?;
        ensure_trial_capacity(database, tx, workspace_id, TrialLimit::Pages, 1).await?;
        let mut properties = properties_in_tx(tx, database_id).await?;
        let fill = match template {
            Some((template_id, today)) => Some(
                templates::fill(
                    tx,
                    workspace_id,
                    database_id,
                    template_id,
                    actor_id,
                    &today,
                    &properties,
                )
                .await?,
            ),
            None => None,
        };
        if let Some(fill) = &fill {
            fill.apply(&mut input);
        }
        let mut values = parse_values(tx, workspace_id, &properties, &input.values).await?;
        let space = page.space(actor_id);
        let position = row_position(
            tx,
            workspace_id,
            space,
            database_id,
            row_id,
            input.placement,
        )
        .await?;
        let search_values: HashMap<Id, CellValue> = values
            .iter()
            .filter_map(|(id, value)| Some((*id, value.clone()?)))
            .collect();
        sqlx::query(
            "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, owner_id, title, icon, position, \
             creator_id, updated_by, version, created_at, updated_at, content_json, content_text, property_text, \
             title_key) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 0, $11, $12, '[]', '', $13, $14)",
        )
        .bind(row_id.to_string())
        .bind(workspace_id.to_string())
        .bind(database_id.to_string())
        .bind(space.teamspace_column())
        .bind(space.owner_column())
        .bind(&input.title)
        .bind(&input.icon)
        .bind(position)
        .bind(actor_id.to_string())
        .bind(actor_id.to_string())
        .bind(now.as_millis())
        .bind(now.as_millis())
        .bind(search::search_text(&properties, &search_values))
        .bind(title_key(&input.title))
        .execute(&mut **tx)
        .await?;
        if let Some(fill) = &fill {
            let copies = templates::copy_into_row(
                database,
                tx,
                workspace_id,
                fill,
                row_id,
                space,
                actor_id,
                request_id,
                now,
            )
            .await?;
            files::remap_values(&mut values, fill.page_id, &copies);
        }
        files::check_page_files(tx, workspace_id, row_id, &mut values).await?;
        let row = row_id.to_string();
        for (property_id, value) in &values {
            if let Some(CellValue::Pages(ids)) = value {
                relations::write_cell(tx, workspace_id, actor_id, row_id, *property_id, ids, now)
                    .await?;
                continue;
            }
            if let Some(value) = value {
                cells::upsert(tx, workspace_id, &row, *property_id, value, actor_id, now).await?;
            }
        }
        let numbered = unique_id::number_rows(
            tx,
            workspace_id,
            database_id,
            &mut properties,
            actor_id,
            now,
        )
        .await?;
        if numbered == [row_id] {
            refresh_search_text(
                tx,
                workspace_id,
                database_id,
                &properties,
                SearchRows::One(row_id),
            )
            .await?;
        } else if !numbered.is_empty() {
            refresh_search_text_later(tx, database_id, now).await?;
        }
        store_computed_rows(tx, workspace_id, database_id, &[row_id], now).await?;
        record_with(
            tx,
            workspace_id,
            actor_id,
            "database.row_created",
            database_id,
            json!({ "row_id": row }),
            request_id,
            now,
        )
        .await?;
        let scope = ComputeScope::utc(workspace_id, actor_id);
        single_row(tx, &scope, database_id, row_id).await
    }

    /// Sets (or clears, with `null`) values of a row. Last write wins; the row's `updated_*`
    /// change, its version does not.
    #[allow(clippy::too_many_arguments)]
    pub async fn update_values(
        &self,
        workspace_id: Id,
        database_id: Id,
        row_id: Id,
        actor_id: Id,
        input: Vec<(Id, Value)>,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<DatabaseRow, DatabaseError> {
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        open(&mut tx, workspace_id, database_id, actor_id).await?;
        // A template's values are written here too (its "me" and "today" kept aside).
        let children = templates::child_kind(&mut tx, database_id, row_id)
            .await?
            .ok_or(DatabaseError::NotFound)?;
        let properties = properties_in_tx(&mut tx, database_id).await?;
        let (input, placeholders) = match children {
            Children::Templates => templates::split_placeholders(&properties, input),
            Children::Rows => (input, Vec::new()),
        };
        let mut values = parse_values(&mut tx, workspace_id, &properties, &input).await?;
        files::check_page_files(&mut tx, workspace_id, row_id, &mut values).await?;
        write_values(&mut tx, workspace_id, row_id, &values, actor_id, now).await?;
        templates::write_placeholders(&mut tx, row_id, placeholders, now).await?;
        relations::notify_dependents(
            &mut tx,
            workspace_id,
            actor_id,
            database_id,
            request_id,
            now,
        )
        .await?;
        refresh_search_text(
            &mut tx,
            workspace_id,
            database_id,
            &properties,
            SearchRows::One(row_id),
        )
        .await?;
        store_computed_rows(&mut tx, workspace_id, database_id, &[row_id], now).await?;
        record_with(
            &mut tx,
            workspace_id,
            actor_id,
            "database.values_updated",
            database_id,
            json!({
                "row_id": row_id.to_string(),
                "property_ids": values.iter().map(|(id, _)| id.to_string()).collect::<Vec<_>>(),
            }),
            request_id,
            now,
        )
        .await?;
        let scope = ComputeScope::utc(workspace_id, actor_id);
        let row = match children {
            Children::Rows => single_row(&mut tx, &scope, database_id, row_id).await?,
            Children::Templates => {
                templates::template_row(&mut tx, &scope, database_id, row_id).await?
            }
        };
        tx.commit().await?;
        Ok(row)
    }

    /// Trashes live rows of the database, each with its sub-pages as its own trash batch (so each
    /// one restores on its own, back into the database). Ids that are not live rows of this
    /// database are skipped, so a retry converges.
    pub async fn trash_rows(
        &self,
        workspace_id: Id,
        database_id: Id,
        actor_id: Id,
        row_ids: &[Id],
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<(), DatabaseError> {
        let mut tx = self.database.immediate_transaction().await?;
        let page = open(&mut tx, workspace_id, database_id, actor_id).await?;
        let space = page.space(actor_id);
        let live: HashSet<Id> =
            templates::row_ids(&mut tx, workspace_id, space, database_id, database_id)
                .await?
                .into_iter()
                .collect();
        let mut trashed = 0;
        for row_id in row_ids.iter().filter(|id| live.contains(id)) {
            trashed += sqlx::query(
                "WITH RECURSIVE subtree(id) AS ( \
                     SELECT $1 \
                     UNION ALL \
                     SELECT pages.id FROM pages JOIN subtree ON pages.parent_id = subtree.id \
                     WHERE pages.deleted_at IS NULL \
                 ) \
                 UPDATE pages SET deleted_at = $2, trashed_with = $3, updated_by = $4, updated_at = $5, version = version + 1 \
                 WHERE workspace_id = $6 AND deleted_at IS NULL AND id IN (SELECT id FROM subtree)",
            )
            .bind(row_id.to_string())
            .bind(now.as_millis())
            .bind(row_id.to_string())
            .bind(actor_id.to_string())
            .bind(now.as_millis())
            .bind(workspace_id.to_string())
            .execute(&mut *tx)
            .await?
            .rows_affected();
        }
        if trashed == 0 {
            tx.rollback().await?;
            return Ok(());
        }
        record_with(
            &mut tx,
            workspace_id,
            actor_id,
            "database.rows_trashed",
            database_id,
            json!({ "pages": trashed }),
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        CollabHub::revalidate_database(&self.database, Some(workspace_id));
        Ok(())
    }

    /// Puts a row first (`None`) or right after another row (manual order), and writes `values`
    /// in the same transaction (a board card moved to another column).
    #[allow(clippy::too_many_arguments)]
    pub async fn move_row(
        &self,
        workspace_id: Id,
        database_id: Id,
        row_id: Id,
        actor_id: Id,
        after: Option<Id>,
        values: Vec<(Id, Value)>,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<DatabaseRow, DatabaseError> {
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let page = open(&mut tx, workspace_id, database_id, actor_id).await?;
        require_row(&mut tx, database_id, row_id).await?;
        if !values.is_empty() {
            let properties = properties_in_tx(&mut tx, database_id).await?;
            let values = parse_values(&mut tx, workspace_id, &properties, &values).await?;
            write_values(&mut tx, workspace_id, row_id, &values, actor_id, now).await?;
            refresh_search_text(
                &mut tx,
                workspace_id,
                database_id,
                &properties,
                SearchRows::One(row_id),
            )
            .await?;
            store_computed_rows(&mut tx, workspace_id, database_id, &[row_id], now).await?;
        }
        let placement = after.map_or(RowPlacement::First, RowPlacement::After);
        let position = row_position(
            &mut tx,
            workspace_id,
            page.space(actor_id),
            database_id,
            row_id,
            placement,
        )
        .await?;
        sqlx::query("UPDATE pages SET position = $1 WHERE id = $2")
            .bind(position)
            .bind(row_id.to_string())
            .execute(&mut *tx)
            .await?;
        record_with(
            &mut tx,
            workspace_id,
            actor_id,
            "database.row_moved",
            database_id,
            json!({ "row_id": row_id.to_string() }),
            request_id,
            now,
        )
        .await?;
        let scope = ComputeScope::utc(workspace_id, actor_id);
        let row = single_row(&mut tx, &scope, database_id, row_id).await?;
        tx.commit().await?;
        Ok(row)
    }
}

impl DatabaseRepository {
    /// Gives the rows of one database whose positions have no room between them (numbered
    /// `0..n` before rows got gaps) positions with gaps, in one short transaction. Returns how
    /// many databases it spread: 0 when none is left, so a caller repeats until then. A request
    /// then never spreads a large database itself. Safe to run again: a spread database is not
    /// picked again.
    pub async fn spread_dense_rows(&self) -> Result<usize, DatabaseError> {
        let next = sqlx::query(sqlx::AssertSqlSafe(format!(
            "SELECT parent.workspace_id AS workspace_id, parent.id AS database_id FROM pages \
             JOIN pages AS parent ON parent.id = pages.parent_id AND parent.kind = 'database' \
             WHERE pages.deleted_at IS NULL AND {NOT_TEMPLATE} \
             GROUP BY parent.workspace_id, parent.id \
             HAVING COUNT(*) > 1 AND MAX(pages.position) - MIN(pages.position) < (COUNT(*) - 1) * 2 \
             LIMIT 1"
        )))
        .fetch_optional(self.database.pool())
        .await?;
        let Some(next) = next else {
            return Ok(0);
        };
        let workspace_id = parse_id(&next.get::<String, _>("workspace_id"))?;
        let database_id = parse_id(&next.get::<String, _>("database_id"))?;
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let ids: Vec<Id> = sqlx::query_scalar::<_, String>(sqlx::AssertSqlSafe(format!(
            "SELECT id FROM pages WHERE parent_id = $1 AND deleted_at IS NULL AND {NOT_TEMPLATE} \
             ORDER BY position, id"
        )))
        .bind(database_id.to_string())
        .fetch_all(&mut *tx)
        .await?
        .iter()
        .map(|id| parse_id(id))
        .collect::<Result<_, _>>()?;
        renumber_spaced(&mut tx, &ids).await?;
        tx.commit().await?;
        Ok(1)
    }
}

pub(super) async fn require_row(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
    row_id: Id,
) -> Result<(), DatabaseError> {
    sqlx::query(sqlx::AssertSqlSafe(format!(
        "SELECT 1 FROM pages WHERE id = $1 AND parent_id = $2 AND deleted_at IS NULL AND {NOT_TEMPLATE}"
    )))
        .bind(row_id.to_string())
        .bind(database_id.to_string())
        .fetch_optional(&mut **tx)
        .await?
        .map(|_| ())
        .ok_or(DatabaseError::NotFound)
}

pub(super) fn insert_index(position: Option<i64>, len: usize) -> usize {
    position.map_or(len, |position| {
        usize::try_from(position.max(0)).unwrap_or(len).min(len)
    })
}

/// The position for a row (`row_id`, left out of its siblings) at `placement` among the live rows
/// of `database_id` in `space`: the middle of its neighbours, so no other row is written. When the
/// neighbours have no room left, every row of the database is spread once.
async fn row_position(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    space: PageSpace,
    database_id: Id,
    row_id: Id,
    placement: RowPlacement,
) -> Result<i64, DatabaseError> {
    let siblings = Siblings {
        workspace_id,
        space,
        database_id,
        row_id,
    };
    if let Some(position) = siblings.free_position(tx, placement).await? {
        return Ok(position);
    }
    let ids = templates::row_ids(tx, workspace_id, space, database_id, row_id).await?;
    renumber_spaced(tx, &ids).await?;
    siblings
        .free_position(tx, placement)
        .await?
        .ok_or(DatabaseError::Corrupt)
}

struct Siblings {
    workspace_id: Id,
    space: PageSpace,
    database_id: Id,
    row_id: Id,
}

enum Edge {
    First,
    Last,
    Row(Id),
    Next(i64, String),
}

impl Siblings {
    /// `None` when `placement` falls between two rows without room.
    async fn free_position(
        &self,
        tx: &mut Transaction<'_, Any>,
        placement: RowPlacement,
    ) -> Result<Option<i64>, DatabaseError> {
        Ok(match placement {
            RowPlacement::First => Some(
                self.edge(tx, Edge::First)
                    .await?
                    .map_or(0, |(position, _)| position - POSITION_GAP),
            ),
            RowPlacement::Last => Some(
                self.edge(tx, Edge::Last)
                    .await?
                    .map_or(0, |(position, _)| position + POSITION_GAP),
            ),
            RowPlacement::After(after) => {
                let (before, id) = self
                    .edge(tx, Edge::Row(after))
                    .await?
                    .ok_or_else(|| DatabaseError::invalid("after_row_id"))?;
                match self.edge(tx, Edge::Next(before, id)).await? {
                    None => Some(before + POSITION_GAP),
                    Some((next, _)) if next - before >= 2 => Some(before + (next - before) / 2),
                    Some(_) => None,
                }
            }
        })
    }

    /// `(position, id)` of the sibling at `edge`, in the order `position, id`.
    async fn edge(
        &self,
        tx: &mut Transaction<'_, Any>,
        edge: Edge,
    ) -> Result<Option<(i64, String)>, sqlx::Error> {
        let tail = match &edge {
            Edge::First => "ORDER BY position, id LIMIT 1",
            Edge::Last => "ORDER BY position DESC, id DESC LIMIT 1",
            Edge::Row(_) => "AND id = $5",
            Edge::Next(..) => {
                "AND (position > $5 OR (position = $6 AND id > $7)) ORDER BY position, id LIMIT 1"
            }
        };
        // `=` and `IS NULL`, not `IS NOT DISTINCT FROM`: Postgres cannot estimate the latter, and
        // then sorts every row of the database in place of reading the first one of the index.
        let (space, space_id) = match self.space {
            PageSpace::Teamspace(id) => ("teamspace_id = $2 AND owner_id IS NULL", id),
            PageSpace::Private(owner) => ("teamspace_id IS NULL AND owner_id = $2", owner),
        };
        let query = sqlx::query(sqlx::AssertSqlSafe(format!(
            "SELECT position, id FROM pages WHERE workspace_id = $1 AND {space} \
             AND parent_id = $3 AND deleted_at IS NULL AND id <> $4 AND {NOT_TEMPLATE} {tail}"
        )))
        .bind(self.workspace_id.to_string())
        .bind(space_id.to_string())
        .bind(self.database_id.to_string())
        .bind(self.row_id.to_string());
        let query = match edge {
            Edge::First | Edge::Last => query,
            Edge::Row(id) => query.bind(id.to_string()),
            Edge::Next(position, id) => query.bind(position).bind(position).bind(id),
        };
        Ok(query
            .fetch_optional(&mut **tx)
            .await?
            .map(|row| (row.get("position"), row.get("id"))))
    }
}

/// Parses each value against its property (and person ids against the members), so the write
/// itself cannot fail on input. Errors name `values.<property id>`.
pub(super) async fn parse_values(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    properties: &[Property],
    input: &[(Id, Value)],
) -> Result<Vec<(Id, Option<CellValue>)>, DatabaseError> {
    let mut members: Option<HashSet<String>> = None;
    let mut values = Vec::with_capacity(input.len());
    for (property_id, raw) in input {
        let path = || DatabaseError::invalid(format!("values.{property_id}"));
        let property = properties
            .iter()
            .find(|property| property.id == *property_id)
            .ok_or_else(path)?;
        // Unique ID numbers are the server's.
        if matches!(property.kind, PropertyKind::UniqueId(_)) {
            return Err(path());
        }
        let value = parse_value(&property.kind, raw).map_err(|()| path())?;
        // An empty relation cell still replaces its visible links.
        let value = match (&property.kind, value) {
            (PropertyKind::Relation(_), None) => Some(CellValue::Pages(Vec::new())),
            (_, value) => value,
        };
        if let Some(CellValue::People(people)) = &value {
            if members.is_none() {
                members = Some(
                    sqlx::query_scalar::<_, String>(
                        "SELECT user_id FROM memberships WHERE workspace_id = $1 AND role <> 'guest'",
                    )
                    .bind(workspace_id.to_string())
                    .fetch_all(&mut **tx)
                    .await?
                    .into_iter()
                    .collect(),
                );
            }
            let members = members.as_ref().ok_or(DatabaseError::Corrupt)?;
            if !people.iter().all(|id| members.contains(&id.to_string())) {
                return Err(path());
            }
        }
        values.push((*property_id, value));
    }
    Ok(values)
}

/// Writes parsed values (`None` clears) and stamps the row's `updated_at` and `updated_by`.
pub(super) async fn write_values(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    row_id: Id,
    values: &[(Id, Option<CellValue>)],
    actor_id: Id,
    now: TimestampMillis,
) -> Result<(), DatabaseError> {
    let row = row_id.to_string();
    for (property_id, value) in values {
        match value {
            Some(CellValue::Pages(ids)) => {
                relations::write_cell(tx, workspace_id, actor_id, row_id, *property_id, ids, now)
                    .await?;
            }
            Some(value) => {
                cells::upsert(tx, workspace_id, &row, *property_id, value, actor_id, now).await?;
            }
            None => cells::delete(tx, &row, *property_id).await?,
        }
    }
    sqlx::query(
            "UPDATE pages SET updated_by = $1, updated_at = CASE WHEN updated_at < $2 THEN $3 ELSE updated_at + 1 END \
             WHERE id = $4",
        )
        .bind(actor_id.to_string())
        .bind(now.as_millis())
        .bind(now.as_millis())
        .bind(&row)
        .execute(&mut **tx)
        .await?;
    Ok(())
}

/// Live rows in manual order (one row with `only`), with their stored values.
pub(super) async fn rows_in_tx(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
    only: Option<Id>,
) -> Result<Vec<DatabaseRow>, DatabaseError> {
    children_in_tx(tx, database_id, Children::Rows, only).await
}

/// Live rows or templates in manual order (one with `only`), with their stored values.
pub(super) async fn children_in_tx(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
    children: Children,
    only: Option<Id>,
) -> Result<Vec<DatabaseRow>, DatabaseError> {
    let only = only.map(|id| [id.to_string()]);
    load_children(
        tx,
        database_id,
        children,
        only.as_ref().map(<[String; 1]>::as_slice),
    )
    .await
}

/// Ids per query of [`rows_among`], well below the bind limits of both backends.
const ID_BATCH: usize = 500;

/// The live rows of `database_id` whose ids are in `ids` (in no set order), with their stored
/// values. Other ids are skipped.
pub(super) async fn rows_among(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
    ids: &[String],
) -> Result<Vec<DatabaseRow>, DatabaseError> {
    let mut rows = Vec::with_capacity(ids.len());
    for batch in ids.chunks(ID_BATCH) {
        rows.extend(load_children(tx, database_id, Children::Rows, Some(batch)).await?);
    }
    Ok(rows)
}

/// Where a walk over a database's rows in manual order stands: the last row it read.
#[derive(Clone, Debug)]
pub(in crate::repositories) struct RowKey {
    pub position: i64,
    pub id: String,
}

/// The next `limit` live rows of `database_id` (of `workspace_id`) after `after`, in manual
/// order. One read of the `pages_workspace_parent_position` index.
pub(in crate::repositories) async fn row_keys_after(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    database_id: Id,
    after: Option<&RowKey>,
    limit: usize,
) -> Result<Vec<RowKey>, sqlx::Error> {
    let mut query = SqlBuilder::new("SELECT position, id FROM pages WHERE workspace_id = ");
    query
        .push_bind(workspace_id.to_string())
        .push(" AND parent_id = ")
        .push_bind(database_id.to_string())
        .push(format_args!(" AND deleted_at IS NULL AND {NOT_TEMPLATE}"));
    if let Some(after) = after {
        query
            .push(" AND (position, id) > (")
            .push_bind(after.position)
            .push(", ")
            .push_bind(after.id.clone())
            .push(")");
    }
    query
        .push(" ORDER BY position, id LIMIT ")
        .push_bind(i64::try_from(limit).unwrap_or(i64::MAX));
    let rows = query.build().fetch_all(&mut **tx).await?;
    Ok(rows
        .into_iter()
        .map(|row| RowKey {
            position: row.get("position"),
            id: row.get("id"),
        })
        .collect())
}

/// The next `limit` live rows of `database_id` after `after` in manual order, with their stored
/// values.
pub(super) async fn rows_after(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    database_id: Id,
    after: Option<&RowKey>,
    limit: usize,
) -> Result<Vec<DatabaseRow>, DatabaseError> {
    let ids: Vec<String> = row_keys_after(tx, workspace_id, database_id, after, limit)
        .await?
        .into_iter()
        .map(|key| key.id)
        .collect();
    let mut rows = rows_among(tx, database_id, &ids).await?;
    rows.sort_by_key(|row| (row.position, row.id));
    Ok(rows)
}

/// Live rows or templates in manual order (only those in `ids` when given), with their stored
/// values.
async fn load_children(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
    children: Children,
    ids: Option<&[String]>,
) -> Result<Vec<DatabaseRow>, DatabaseError> {
    let filter = children.filter();
    let among = |query: &mut SqlBuilder, column: &str| {
        if let Some(ids) = ids {
            query.push(format_args!(" AND {column} IN ("));
            let mut list = query.separated(", ");
            for id in ids {
                list.push_bind(id.clone());
            }
            query.push(")");
        }
    };
    let mut query = SqlBuilder::new(
        "SELECT id, title, icon, position, version, created_at, creator_id, updated_at, updated_by, \
         content_text <> '' AS has_content FROM pages WHERE parent_id = ",
    );
    query
        .push_bind(database_id.to_string())
        .push(format_args!(" AND deleted_at IS NULL AND {filter}"));
    among(&mut query, "id");
    query.push(" ORDER BY position, id");
    let rows = query.build().fetch_all(&mut **tx).await?;
    let mut query = SqlBuilder::new(
        "SELECT page_property_values.page_id AS page_id, page_property_values.property_id AS property_id, \
         page_property_values.value_json AS value_json FROM page_property_values \
         JOIN pages ON pages.id = page_property_values.page_id WHERE pages.parent_id = ",
    );
    query
        .push_bind(database_id.to_string())
        .push(format_args!(" AND pages.deleted_at IS NULL AND {filter}"));
    among(&mut query, "pages.id");
    let stored = query.build().fetch_all(&mut **tx).await?;
    let mut values: HashMap<String, BTreeMap<String, Value>> = HashMap::new();
    for row in stored {
        let value: Value = serde_json::from_str(&row.get::<String, _>("value_json"))
            .map_err(|_| DatabaseError::Corrupt)?;
        values
            .entry(row.get("page_id"))
            .or_default()
            .insert(row.get("property_id"), value);
    }
    rows.into_iter()
        .map(|row| {
            let id: String = row.get("id");
            Ok(DatabaseRow {
                id: parse_id(&id)?,
                title: row.get("title"),
                icon: row.get("icon"),
                position: row.get("position"),
                version: u64::try_from(row.get::<i64, _>("version"))
                    .map_err(|_| DatabaseError::Corrupt)?,
                created_at: TimestampMillis::from_millis(row.get("created_at")),
                created_by: parse_id(&row.get::<String, _>("creator_id"))?,
                updated_at: TimestampMillis::from_millis(row.get("updated_at")),
                updated_by: parse_id(&row.get::<String, _>("updated_by"))?,
                has_content: row.get("has_content"),
                values: values.remove(&id).unwrap_or_default(),
                hidden_links: BTreeMap::new(),
                preview: None,
            })
        })
        .collect()
}

/// One live row with its computed values (in UTC), as a write returns it.
pub(super) async fn single_row(
    tx: &mut Transaction<'_, Any>,
    scope: &ComputeScope,
    database_id: Id,
    row_id: Id,
) -> Result<DatabaseRow, DatabaseError> {
    Ok(single_row_with_related(tx, scope, database_id, row_id)
        .await?
        .0)
}

/// [`single_row`] and the pages its relation values link to, by page id.
pub(super) async fn single_row_with_related(
    tx: &mut Transaction<'_, Any>,
    scope: &ComputeScope,
    database_id: Id,
    row_id: Id,
) -> Result<(DatabaseRow, BTreeMap<String, RelatedPage>), DatabaseError> {
    let mut rows = rows_in_tx(tx, database_id, Some(row_id)).await?;
    if rows.is_empty() {
        return Err(DatabaseError::NotFound);
    }
    let properties = properties_in_tx(tx, database_id).await?;
    let computed = computed::fill(tx, scope, database_id, &properties, &mut rows).await?;
    let row = rows.pop().ok_or(DatabaseError::NotFound)?;
    Ok((row, computed.related_pages))
}
