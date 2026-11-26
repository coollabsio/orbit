//! The one writer of stored formula and rollup values (spec 5.2, step 8): `page_computed_values`,
//! `page_computed_items`, `page_computed_properties` and `page_computed_sources`, and the only
//! code that clears marks of `page_computed_dirty`. The triggers of migration
//! `20261125171823_computed_values` mark a row dirty in the transaction of every write that can
//! change one of its stored values; [`computed_deps::storage`] decides what is stored.
//!
//! - **Usable:** the SQL engine reads the stored values of a property only when [`usable`] says
//!   so: its fingerprint is the one the current config gives, every live row has a value of the
//!   current epoch (`ready`), and no row is marked. A value that may be stale is never read.
//! - **Own row:** [`store_rows`] computes and stores the values of the rows a write changed, in
//!   the write's transaction, and clears their marks.
//! - **Job** `docs.computed_values` ([`DatabaseRepository::run_computed_values_job`]): syncs each
//!   property's fingerprint (a change bumps its epoch), stores every row of a property that is
//!   not ready, then recomputes the marked rows. It computes in a read before each write
//!   transaction of 200 rows, and the write keeps a value only when its epoch and mark did not
//!   change meanwhile.

use std::collections::{HashMap, HashSet};
use std::time::Instant;

use orbit_platform::TimestampMillis;
use orbit_platform::{Flag, Id, Job, JobKind, JobStore, JobStoreError, Row, SqlBuilder};
use serde_json::{Value, json};
use sqlx::{Any, Transaction};

use super::cells::{CellKey, KeyColumns, text_key};
use super::computed::{self, ComputeScope, Served};
use super::computed_deps::{Form, Storage, Stored, Target, storage};
use super::query::{Cell, computed_cell};
use super::rows::rows_among;
use super::{
    DatabaseError, DatabaseRepository, DatabaseRow, DateConfig, NOT_TEMPLATE, Property,
    PropertyKind, formula, parse_id, properties_in_tx,
};

pub const COMPUTED_VALUES_JOB: &str = "docs.computed_values";

#[must_use]
pub fn computed_values_job_kind() -> JobKind {
    JobKind::new(COMPUTED_VALUES_JOB).with_concurrency_limit(1)
}

/// Rows per transaction of the job.
const BATCH: usize = 200;
/// Value rows per multi-row insert (10 binds each).
const VALUE_BATCH: usize = 200;
/// Item rows per multi-row insert (4 binds each).
const ITEM_BATCH: usize = 500;

/// A computed value as the SQL engine reads it: the keys of `page_property_values` taken from
/// the memory engine's cell of the value, so the two engines read the same thing.
#[derive(Clone, Debug, PartialEq)]
pub(super) struct StoredValue {
    pub value_json: Option<String>,
    /// The JSON string a text rule reads: a text, or a rollup list joined with ", ".
    pub text_json: Option<String>,
    pub key: KeyColumns,
    /// The texts of a rollup list, in order.
    pub items: Vec<String>,
}

/// The stored form of `value`, a value of the formula or rollup `property`.
pub(super) fn stored_value(property: &Property, value: Option<&Value>) -> StoredValue {
    let cell = value.and_then(|raw| computed_cell(&property.kind, raw));
    let (key, text, items) = match cell {
        Some(Cell::Number(number)) => (CellKey::Number(number), None, Vec::new()),
        Some(Cell::Checked) => (CellKey::Number(1.0), None, Vec::new()),
        Some(Cell::Text(text)) => (CellKey::Text(text_key(&text)), Some(text), Vec::new()),
        Some(Cell::List(items)) => {
            let joined = items.join(", ");
            (CellKey::Text(text_key(&joined)), Some(joined), items)
        }
        Some(Cell::Date(..)) => (
            value
                .and_then(|raw| {
                    CellKey::of_stored(&PropertyKind::Date(DateConfig::default()), &raw.to_string())
                        .ok()
                })
                .unwrap_or(CellKey::None),
            None,
            Vec::new(),
        ),
        _ => (CellKey::None, None, Vec::new()),
    };
    StoredValue {
        value_json: value.map(Value::to_string),
        text_json: text.map(|text| Value::String(text).to_string()),
        key: key.columns(),
        items,
    }
}

/// A stored property of a database, as `page_computed_properties` holds it.
#[derive(Debug)]
struct Entry {
    property_id: Id,
    fingerprint: String,
    epoch: i64,
    ready: bool,
}

async fn entries(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
) -> Result<Vec<Entry>, DatabaseError> {
    sqlx::query(
        "SELECT property_id, fingerprint, epoch, ready FROM page_computed_properties \
         WHERE database_id = $1 ORDER BY property_id",
    )
    .bind(database_id.to_string())
    .fetch_all(&mut **tx)
    .await?
    .into_iter()
    .map(|row| {
        Ok(Entry {
            property_id: parse_id(&row.get::<String, _>("property_id"))?,
            fingerprint: row.get("fingerprint"),
            epoch: row.get("epoch"),
            ready: row.get::<i64, _>("ready") == 1,
        })
    })
    .collect()
}

/// The databases the relations of `properties` link to: their properties, and whether every
/// reader can read their rows (a teamspace database).
pub(super) async fn targets(
    tx: &mut Transaction<'_, Any>,
    properties: &[Property],
) -> Result<HashMap<Id, Target>, DatabaseError> {
    let mut targets = HashMap::new();
    for property in properties {
        let PropertyKind::Relation(config) = &property.kind else {
            continue;
        };
        if targets.contains_key(&config.database_id) {
            continue;
        }
        let space: Option<Option<String>> = sqlx::query_scalar(
            "SELECT teamspace_id FROM pages WHERE id = $1 AND kind = 'database'",
        )
        .bind(config.database_id.to_string())
        .fetch_optional(&mut **tx)
        .await?;
        let Some(space) = space else {
            continue;
        };
        targets.insert(
            config.database_id,
            Target {
                properties: properties_in_tx(tx, config.database_id).await?,
                open: space.is_some(),
            },
        );
    }
    Ok(targets)
}

/// A stored property whose fingerprint is the one its current config gives.
struct Current {
    property: Property,
    epoch: i64,
    ready: bool,
}

/// The entries of `database_id` (whose properties are `properties`) that are current.
async fn current(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
    properties: &[Property],
) -> Result<Vec<Current>, DatabaseError> {
    let entries = entries(tx, database_id).await?;
    if entries.is_empty() {
        return Ok(Vec::new());
    }
    let targets = targets(tx, properties).await?;
    Ok(entries
        .into_iter()
        .filter_map(|entry| {
            let property = properties.iter().find(|p| p.id == entry.property_id)?;
            match storage(property, properties, &targets) {
                Storage::Stored(stored) if stored.fingerprint == entry.fingerprint => {
                    Some(Current {
                        property: property.clone(),
                        epoch: entry.epoch,
                        ready: entry.ready,
                    })
                }
                _ => None,
            }
        })
        .collect())
}

/// The formula and rollup properties of `database_id` whose stored values the SQL engine can
/// read, with how it reads them: current, ready, and without a marked row.
pub(super) async fn usable(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
    properties: &[Property],
) -> Result<HashMap<Id, Form>, DatabaseError> {
    let rows = sqlx::query(
        "SELECT p.property_id AS property_id, p.fingerprint AS fingerprint, \
         EXISTS (SELECT 1 FROM page_computed_dirty d WHERE d.property_id = p.property_id) AS dirty \
         FROM page_computed_properties p WHERE p.database_id = $1 AND p.ready = 1",
    )
    .bind(database_id.to_string())
    .fetch_all(&mut **tx)
    .await?;
    if rows.is_empty() {
        return Ok(HashMap::new());
    }
    let targets = targets(tx, properties).await?;
    let mut usable = HashMap::new();
    for row in rows {
        let Flag(dirty) = row.get("dirty");
        let fingerprint: String = row.get("fingerprint");
        let id = parse_id(&row.get::<String, _>("property_id"))?;
        let Some(property) = properties.iter().find(|p| p.id == id) else {
            continue;
        };
        if let Storage::Stored(stored) = storage(property, properties, &targets)
            && stored.fingerprint == fingerprint
            && !dirty
        {
            usable.insert(id, stored.form);
        }
    }
    Ok(usable)
}

/// Rows per query of [`read_stored`] by id; a larger read takes the database's values at once.
const STORED_ROWS: usize = 500;

/// Puts into `rows` (rows of `database_id`) the stored value of each formula and rollup that is
/// current for the row, and returns those pairs. Current: the property's fingerprint is the one
/// its config gives, it is ready, the value has its epoch, the row is live and not a template,
/// and the row has no mark. One statement checks all of it, so a job commit cannot fall between
/// the checks.
pub(super) async fn read_stored(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
    properties: &[Property],
    rows: &mut [DatabaseRow],
) -> Result<Served, DatabaseError> {
    let mut served = Served::default();
    let ready: Vec<(String, String)> = sqlx::query(
        "SELECT property_id, fingerprint FROM page_computed_properties \
         WHERE database_id = $1 AND ready = 1",
    )
    .bind(database_id.to_string())
    .fetch_all(&mut **tx)
    .await?
    .iter()
    .map(|row| (row.get("property_id"), row.get("fingerprint")))
    .collect();
    if ready.is_empty() {
        return Ok(served);
    }
    let targets = targets(tx, properties).await?;
    let current: Vec<(String, String)> = properties
        .iter()
        .filter_map(|property| match storage(property, properties, &targets) {
            Storage::Stored(stored) => {
                let id = property.id.to_string();
                ready
                    .iter()
                    .any(|(ready, fingerprint)| *ready == id && *fingerprint == stored.fingerprint)
                    .then_some((id, stored.fingerprint))
            }
            Storage::NotStored(_) => None,
        })
        .collect();
    if current.is_empty() {
        return Ok(served);
    }
    let ids: Vec<String> = rows.iter().map(|row| row.id.to_string()).collect();
    let batches: Vec<Option<&[String]>> = if ids.len() > STORED_ROWS * 4 {
        vec![None]
    } else {
        ids.chunks(STORED_ROWS).map(Some).collect()
    };
    let mut values: HashMap<(String, String), Option<String>> = HashMap::new();
    for batch in batches {
        let mut query = SqlBuilder::new(format!(
            "SELECT v.page_id AS page_id, v.property_id AS property_id, \
             v.value_json AS value_json FROM page_computed_values v \
             JOIN page_computed_properties p ON p.property_id = v.property_id \
             AND p.epoch = v.epoch AND p.ready = 1 \
             JOIN pages ON pages.id = v.page_id AND pages.deleted_at IS NULL AND {NOT_TEMPLATE} \
             WHERE NOT EXISTS (SELECT 1 FROM page_computed_dirty d \
             WHERE d.property_id = v.property_id AND d.page_id = v.page_id) AND ("
        ));
        for (at, (property, fingerprint)) in current.iter().enumerate() {
            if at > 0 {
                query.push(" OR ");
            }
            query.push("(v.property_id = ");
            query.push_bind(property.clone());
            query.push(" AND p.fingerprint = ");
            query.push_bind(fingerprint.clone());
            query.push(")");
        }
        query.push(") AND pages.parent_id = ");
        query.push_bind(database_id.to_string());
        if let Some(batch) = batch {
            query.push(" AND v.page_id IN (");
            let mut list = query.separated(", ");
            for id in batch {
                list.push_bind(id.clone());
            }
            query.push(")");
        }
        for row in query.build().fetch_all(&mut **tx).await? {
            values.insert(
                (row.get("page_id"), row.get("property_id")),
                row.get("value_json"),
            );
        }
    }
    for (row, page) in rows.iter_mut().zip(&ids) {
        for (property, _) in &current {
            let Some(value) = values.remove(&(page.clone(), property.clone())) else {
                continue;
            };
            match value {
                Some(json) => {
                    let value = serde_json::from_str(&json).map_err(|_| DatabaseError::Corrupt)?;
                    row.values.insert(property.clone(), value);
                }
                None => {
                    row.values.remove(property);
                }
            }
            served.insert(row.id, parse_id(property)?);
        }
    }
    Ok(served)
}

/// The rows of `ids` with their computed values, as every reader sees them: the actor is the
/// database itself, which owns no page, so only teamspace pages count as readable.
async fn computed_rows(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    database_id: Id,
    properties: &[Property],
    ids: &[String],
) -> Result<Vec<DatabaseRow>, DatabaseError> {
    let mut rows = rows_among(tx, database_id, ids).await?;
    let scope = ComputeScope::utc(workspace_id, database_id);
    computed::compute(tx, &scope, database_id, properties, &mut rows).await?;
    Ok(rows)
}

/// The value of `property` in `row`; `None` when it timed out and must not be stored.
fn value_of(row: &DatabaseRow, property: &Property) -> Option<StoredValue> {
    let value = row.values.get(&property.id.to_string());
    if value.is_some_and(formula::timed_out) {
        tracing::warn!(
            property_id = %property.id,
            row_id = %row.id,
            "a formula ran out of time: its value is not stored"
        );
        return None;
    }
    Some(stored_value(property, value))
}

/// Stores the values of `rows` (rows of `database_id` a write changed in `tx`) for every
/// current stored property, and clears their marks. Rows that are not live are skipped (the
/// job drops their marks). Then queues the job when marks are left (rows that link to them).
pub(super) async fn store_rows(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    database_id: Id,
    rows: &[Id],
    now: TimestampMillis,
) -> Result<(), DatabaseError> {
    if has_entries(tx, database_id).await? {
        let properties = properties_in_tx(tx, database_id).await?;
        let current = current(tx, database_id, &properties).await?;
        if !current.is_empty() {
            let ids: Vec<String> = rows.iter().map(Id::to_string).collect();
            let rows = computed_rows(tx, workspace_id, database_id, &properties, &ids).await?;
            for entry in &current {
                let values: Vec<(String, StoredValue)> = rows
                    .iter()
                    .filter_map(|row| Some((row.id.to_string(), value_of(row, &entry.property)?)))
                    .collect();
                let property = entry.property.id.to_string();
                write_values(tx, &property, entry.epoch, &values).await?;
                let pages: Vec<String> = values.into_iter().map(|(page, _)| page).collect();
                clear_marks(tx, &property, &pages).await?;
            }
        }
    }
    Ok(queue_if_needed(tx, now).await?)
}

/// [`store_rows`] for one page, when it is a row of a database.
pub(super) async fn store_page(
    tx: &mut Transaction<'_, Any>,
    page_id: Id,
    now: TimestampMillis,
) -> Result<(), DatabaseError> {
    let parent = sqlx::query(
        "SELECT pages.workspace_id AS workspace_id, parent.id AS database_id FROM pages \
         JOIN pages AS parent ON parent.id = pages.parent_id AND parent.kind = 'database' \
         WHERE pages.id = $1",
    )
    .bind(page_id.to_string())
    .fetch_optional(&mut **tx)
    .await?;
    match parent {
        Some(parent) => {
            let workspace_id = parse_id(&parent.get::<String, _>("workspace_id"))?;
            let database_id = parse_id(&parent.get::<String, _>("database_id"))?;
            store_rows(tx, workspace_id, database_id, &[page_id], now).await
        }
        None => Ok(queue_if_needed(tx, now).await?),
    }
}

async fn has_entries(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
) -> Result<bool, DatabaseError> {
    let Flag(found) = sqlx::query_scalar(
        "SELECT EXISTS (SELECT 1 FROM page_computed_properties WHERE database_id = $1)",
    )
    .bind(database_id.to_string())
    .fetch_one(&mut **tx)
    .await?;
    Ok(found)
}

/// Queues the job without its fingerprint sync when a mark or a property that is not ready is
/// left, unless such a job is already queued.
pub(in crate::repositories) async fn queue_if_needed(
    tx: &mut Transaction<'_, Any>,
    now: TimestampMillis,
) -> Result<(), sqlx::Error> {
    let Flag(needed) = sqlx::query_scalar(
        "SELECT EXISTS (SELECT 1 FROM page_computed_dirty) \
         OR EXISTS (SELECT 1 FROM page_computed_properties WHERE ready = 0)",
    )
    .fetch_one(&mut **tx)
    .await?;
    if needed {
        queue(tx, json!({ "drain": true }), now).await?;
    }
    Ok(())
}

/// Queues the job with its fingerprint sync, after a change of properties (their config, type,
/// options, a deletion): the values of a formula or rollup may follow it.
pub(in crate::repositories) async fn sync_later(
    tx: &mut Transaction<'_, Any>,
    now: TimestampMillis,
) -> Result<(), sqlx::Error> {
    queue(tx, json!({}), now).await
}

async fn queue(
    tx: &mut Transaction<'_, Any>,
    payload: Value,
    now: TimestampMillis,
) -> Result<(), sqlx::Error> {
    let Flag(queued) = sqlx::query_scalar(
        "SELECT EXISTS (SELECT 1 FROM jobs WHERE kind = $1 AND state = 'queued' AND payload_json = $2)",
    )
    .bind(COMPUTED_VALUES_JOB)
    .bind(payload.to_string())
    .fetch_one(&mut **tx)
    .await?;
    if queued {
        return Ok(());
    }
    let job = Job::new(computed_values_job_kind(), payload, now);
    JobStore::enqueue_in(tx, &job)
        .await
        .map_err(|error| match error {
            JobStoreError::Database(error) => error,
            other => sqlx::Error::Protocol(other.to_string()),
        })?;
    Ok(())
}

/// Replaces the stored values of `property` for the pages of `values`, at `epoch`.
pub(super) async fn write_values(
    tx: &mut Transaction<'_, Any>,
    property: &str,
    epoch: i64,
    values: &[(String, StoredValue)],
) -> Result<(), sqlx::Error> {
    for chunk in values.chunks(VALUE_BATCH) {
        for table in ["page_computed_items", "page_computed_values"] {
            let mut query = SqlBuilder::new(format!("DELETE FROM {table} WHERE property_id = "));
            query
                .push_bind(property.to_owned())
                .push(" AND page_id IN (");
            let mut list = query.separated(", ");
            for (page, _) in chunk {
                list.push_bind(page.clone());
            }
            query.push(")");
            query.build().execute(&mut **tx).await?;
        }
        let mut query = SqlBuilder::new(
            "INSERT INTO page_computed_values (page_id, property_id, value_json, text_json, \
             num_key, text_key, date_key, date_end_key, date_day, epoch) VALUES ",
        );
        for (at, (page, value)) in chunk.iter().enumerate() {
            if at > 0 {
                query.push(", ");
            }
            query.push("(").push_bind(page.clone()).push(", ");
            query.push_bind(property.to_owned()).push(", ");
            query.push_bind(value.value_json.clone()).push(", ");
            query.push_bind(value.text_json.clone()).push(", ");
            // sqlx 0.9 binds a NULL f64 as a Postgres `float4`, and the cached statement then
            // rejects the next 8-byte value: an empty number key is the literal NULL.
            match value.key.num {
                Some(num) => query.push_bind(num).push(", "),
                None => query.push("NULL, "),
            };
            query.push_bind(value.key.text.clone()).push(", ");
            query.push_bind(value.key.date).push(", ");
            query.push_bind(value.key.date_end).push(", ");
            query.push_bind(value.key.date_day).push(", ");
            query.push_bind(epoch).push(")");
        }
        query.build().execute(&mut **tx).await?;
        let items: Vec<(&str, i64, &str)> = chunk
            .iter()
            .flat_map(|(page, value)| {
                (0_i64..)
                    .zip(&value.items)
                    .map(move |(position, item)| (page.as_str(), position, item.as_str()))
            })
            .collect();
        for items in items.chunks(ITEM_BATCH) {
            let mut query = SqlBuilder::new(
                "INSERT INTO page_computed_items (page_id, property_id, position, item) VALUES ",
            );
            for (at, (page, position, item)) in items.iter().enumerate() {
                if at > 0 {
                    query.push(", ");
                }
                query.push("(").push_bind((*page).to_owned()).push(", ");
                query.push_bind(property.to_owned()).push(", ");
                query.push_bind(*position).push(", ");
                query.push_bind((*item).to_owned()).push(")");
            }
            query.build().execute(&mut **tx).await?;
        }
    }
    Ok(())
}

async fn clear_marks(
    tx: &mut Transaction<'_, Any>,
    property: &str,
    pages: &[String],
) -> Result<(), sqlx::Error> {
    for chunk in pages.chunks(VALUE_BATCH) {
        let mut query = SqlBuilder::new("DELETE FROM page_computed_dirty WHERE property_id = ");
        query
            .push_bind(property.to_owned())
            .push(" AND page_id IN (");
        let mut list = query.separated(", ");
        for page in chunk {
            list.push_bind(page.clone());
        }
        query.push(")");
        query.build().execute(&mut **tx).await?;
    }
    Ok(())
}

/// Clears one mark if it is still the one the job read; whether it did.
async fn clear_mark(
    tx: &mut Transaction<'_, Any>,
    property: &str,
    page: &str,
    generation: i64,
) -> Result<bool, sqlx::Error> {
    Ok(sqlx::query(
        "DELETE FROM page_computed_dirty WHERE property_id = $1 AND page_id = $2 AND generation = $3",
    )
    .bind(property)
    .bind(page)
    .bind(generation)
    .execute(&mut **tx)
    .await?
    .rows_affected()
        == 1)
}

/// Writes the entries and sources of `database_id` that its current config gives: a property
/// whose fingerprint changed gets a new epoch and is not ready; a property that is no longer
/// stored loses its entry. Whether anything changed.
async fn sync_database(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
    now: TimestampMillis,
) -> Result<bool, DatabaseError> {
    let properties = properties_in_tx(tx, database_id).await?;
    let targets = targets(tx, &properties).await?;
    let mut held: HashMap<Id, Entry> = entries(tx, database_id)
        .await?
        .into_iter()
        .map(|entry| (entry.property_id, entry))
        .collect();
    let mut changed = false;
    for property in &properties {
        let Storage::Stored(stored) = storage(property, &properties, &targets) else {
            continue;
        };
        let entry = held.remove(&property.id);
        if entry
            .as_ref()
            .is_some_and(|entry| entry.fingerprint == stored.fingerprint)
        {
            continue;
        }
        // Epochs only grow, also across a removed entry: no value of an older config can be
        // taken for one of this config.
        let epoch = entry
            .map_or(0, |entry| entry.epoch + 1)
            .max(now.as_millis());
        write_entry(tx, database_id, property.id, &stored, epoch).await?;
        changed = true;
    }
    for property_id in held.into_keys() {
        let id = property_id.to_string();
        for table in ["page_computed_sources", "page_computed_properties"] {
            sqlx::query(sqlx::AssertSqlSafe(format!(
                "DELETE FROM {table} WHERE property_id = $1"
            )))
            .bind(&id)
            .execute(&mut **tx)
            .await?;
        }
        changed = true;
    }
    Ok(changed)
}

async fn write_entry(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
    property_id: Id,
    stored: &Stored,
    epoch: i64,
) -> Result<(), sqlx::Error> {
    let id = property_id.to_string();
    sqlx::query(
        "INSERT INTO page_computed_properties (property_id, database_id, fingerprint, epoch, ready) \
         VALUES ($1, $2, $3, $4, 0) ON CONFLICT (property_id) DO UPDATE SET \
         fingerprint = excluded.fingerprint, epoch = excluded.epoch, ready = 0",
    )
    .bind(&id)
    .bind(database_id.to_string())
    .bind(&stored.fingerprint)
    .bind(epoch)
    .execute(&mut **tx)
    .await?;
    sqlx::query("DELETE FROM page_computed_sources WHERE property_id = $1")
        .bind(&id)
        .execute(&mut **tx)
        .await?;
    for source in &stored.sources {
        sqlx::query(
            "INSERT INTO page_computed_sources (property_id, relation_key, side) VALUES ($1, $2, $3)",
        )
        .bind(&id)
        .bind(source.relation_key.to_string())
        .bind(source.side.flag())
        .execute(&mut **tx)
        .await?;
    }
    Ok(())
}

/// What one run of the job did.
#[derive(Clone, Debug, Default)]
pub struct ComputedValuesRun {
    /// Databases whose entries changed.
    pub synced: usize,
    /// Values written by the full passes.
    pub stored: usize,
    /// Marks cleared (their rows computed again, or dropped for a row that is not live).
    pub cleared: usize,
    /// Write transactions, and the slowest of them in ms.
    pub transactions: usize,
    pub slowest_ms: f64,
}

impl ComputedValuesRun {
    fn timed(&mut self, started: Instant) {
        self.transactions += 1;
        self.slowest_ms = self
            .slowest_ms
            .max(started.elapsed().as_secs_f64() * 1000.0);
    }
}

/// A database with stored properties, and its workspace.
async fn databases(
    database: &orbit_platform::Database,
    sql: &str,
) -> Result<Vec<(Id, Id)>, DatabaseError> {
    sqlx::query(sqlx::AssertSqlSafe(sql.to_owned()))
        .fetch_all(database.pool())
        .await?
        .into_iter()
        .map(|row| {
            Ok((
                parse_id(&row.get::<String, _>("database_id"))?,
                parse_id(&row.get::<String, _>("workspace_id"))?,
            ))
        })
        .collect()
}

impl DatabaseRepository {
    /// Runs `docs.computed_values`. Without `{"drain": true}` in `payload` it first syncs the
    /// entries of every database with a formula or rollup. Then it stores every row of each
    /// property that is not ready and recomputes every marked row, 200 rows per transaction.
    /// Safe to run again after a stop: a stored value is current or its row is marked.
    pub async fn run_computed_values_job(
        &self,
        payload: &Value,
    ) -> Result<ComputedValuesRun, DatabaseError> {
        let mut run = ComputedValuesRun::default();
        if payload.get("drain").and_then(Value::as_bool) != Some(true) {
            self.sync_computed(&mut run).await?;
        }
        let pending = databases(
            &self.database,
            "SELECT DISTINCT p.database_id AS database_id, pages.workspace_id AS workspace_id \
             FROM page_computed_properties p JOIN pages ON pages.id = p.database_id \
             WHERE p.ready = 0 ORDER BY p.database_id",
        )
        .await?;
        for (database_id, workspace_id) in pending {
            self.full_pass(&mut run, workspace_id, database_id).await?;
        }
        self.drain(&mut run).await?;
        Ok(run)
    }

    async fn sync_computed(&self, run: &mut ComputedValuesRun) -> Result<(), DatabaseError> {
        let candidates = databases(
            &self.database,
            "SELECT database_id, workspace_id FROM database_properties \
             WHERE type IN ('formula', 'rollup') \
             UNION SELECT p.database_id AS database_id, pages.workspace_id AS workspace_id \
             FROM page_computed_properties p JOIN pages ON pages.id = p.database_id \
             ORDER BY database_id",
        )
        .await?;
        for (database_id, workspace_id) in candidates {
            let started = Instant::now();
            let mut tx = self.database.workspace_transaction(workspace_id).await?;
            if sync_database(&mut tx, database_id, TimestampMillis::now()).await? {
                tx.commit().await?;
                run.synced += 1;
                run.timed(started);
            } else {
                tx.rollback().await?;
            }
        }
        Ok(())
    }

    /// Stores every live row of `database_id` that lacks a value of the current epoch of a
    /// property that is not ready, then marks the property ready when no row lacks one.
    async fn full_pass(
        &self,
        run: &mut ComputedValuesRun,
        workspace_id: Id,
        database_id: Id,
    ) -> Result<(), DatabaseError> {
        let mut after = String::new();
        loop {
            let mut read = self.database.transaction().await?;
            let properties = properties_in_tx(&mut read, database_id).await?;
            let pending: Vec<Current> = current(&mut read, database_id, &properties)
                .await?
                .into_iter()
                .filter(|entry| !entry.ready)
                .collect();
            if pending.is_empty() {
                read.rollback().await?;
                return Ok(());
            }
            let mut query = SqlBuilder::new("SELECT pages.id AS id FROM pages WHERE parent_id = ");
            query.push_bind(database_id.to_string());
            query.push(format_args!(
                " AND deleted_at IS NULL AND {NOT_TEMPLATE} AND pages.id > "
            ));
            query.push_bind(after.clone()).push(" AND (");
            lacking(&mut query, &pending);
            query.push(") ORDER BY pages.id LIMIT ").push(BATCH);
            let ids: Vec<String> = query
                .build()
                .fetch_all(&mut *read)
                .await?
                .iter()
                .map(|row| row.get("id"))
                .collect();
            let Some(last) = ids.last().cloned() else {
                read.rollback().await?;
                return self
                    .mark_ready(run, workspace_id, database_id, &pending)
                    .await;
            };
            let rows =
                computed_rows(&mut read, workspace_id, database_id, &properties, &ids).await?;
            read.rollback().await?;

            let started = Instant::now();
            let mut tx = self.database.workspace_transaction(workspace_id).await?;
            let epochs = epochs(&mut tx, database_id).await?;
            for entry in &pending {
                if epochs.get(&entry.property.id) != Some(&entry.epoch) {
                    continue;
                }
                let property = entry.property.id.to_string();
                let done = at_epoch(&mut tx, &property, entry.epoch, &ids).await?;
                let values: Vec<(String, StoredValue)> = rows
                    .iter()
                    .filter(|row| !done.contains(&row.id.to_string()))
                    .filter_map(|row| Some((row.id.to_string(), value_of(row, &entry.property)?)))
                    .collect();
                write_values(&mut tx, &property, entry.epoch, &values).await?;
                run.stored += values.len();
            }
            tx.commit().await?;
            run.timed(started);
            after = last;
        }
    }

    async fn mark_ready(
        &self,
        run: &mut ComputedValuesRun,
        workspace_id: Id,
        database_id: Id,
        pending: &[Current],
    ) -> Result<(), DatabaseError> {
        let started = Instant::now();
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        for entry in pending {
            let mut query = SqlBuilder::new(
                "UPDATE page_computed_properties SET ready = 1 WHERE property_id = ",
            );
            query.push_bind(entry.property.id.to_string());
            query.push(" AND epoch = ").push_bind(entry.epoch);
            query.push(" AND NOT EXISTS (SELECT 1 FROM pages WHERE parent_id = ");
            query.push_bind(database_id.to_string());
            query.push(format_args!(
                " AND deleted_at IS NULL AND {NOT_TEMPLATE} AND "
            ));
            lacking(&mut query, std::slice::from_ref(entry));
            query.push(")");
            query.build().execute(&mut *tx).await?;
        }
        tx.commit().await?;
        run.timed(started);
        Ok(())
    }

    /// Recomputes every marked row: for each database with marks, 200 marks per transaction in
    /// (page, property) order. A mark is cleared only if it did not change since the read, and
    /// the value is written only then. A mark of a page that is not a live row is dropped with
    /// the page's value. Marks of properties that are no longer stored are dropped first.
    async fn drain(&self, run: &mut ComputedValuesRun) -> Result<(), DatabaseError> {
        loop {
            let started = Instant::now();
            let mut tx = self.database.immediate_transaction().await?;
            let dropped = sqlx::query(
                "DELETE FROM page_computed_dirty WHERE (property_id, page_id) IN \
                 (SELECT d.property_id, d.page_id FROM page_computed_dirty d WHERE NOT EXISTS \
                 (SELECT 1 FROM page_computed_properties p WHERE p.property_id = d.property_id) \
                 LIMIT 200)",
            )
            .execute(&mut *tx)
            .await?
            .rows_affected();
            tx.commit().await?;
            if dropped == 0 {
                break;
            }
            run.cleared += usize::try_from(dropped).unwrap_or(usize::MAX);
            run.timed(started);
        }
        let marked = databases(
            &self.database,
            "SELECT DISTINCT p.database_id AS database_id, pages.workspace_id AS workspace_id \
             FROM page_computed_dirty d \
             JOIN page_computed_properties p ON p.property_id = d.property_id \
             JOIN pages ON pages.id = p.database_id ORDER BY p.database_id",
        )
        .await?;
        for (database_id, workspace_id) in marked {
            self.drain_database(run, workspace_id, database_id).await?;
        }
        Ok(())
    }

    async fn drain_database(
        &self,
        run: &mut ComputedValuesRun,
        workspace_id: Id,
        database_id: Id,
    ) -> Result<(), DatabaseError> {
        let mut after = (String::new(), String::new());
        loop {
            let mut read = self.database.transaction().await?;
            let marks: Vec<(String, String, i64)> = sqlx::query(
                "SELECT d.page_id AS page_id, d.property_id AS property_id, d.generation AS generation \
                 FROM page_computed_dirty d \
                 JOIN page_computed_properties p ON p.property_id = d.property_id \
                 WHERE p.database_id = $1 AND (d.page_id > $2 OR (d.page_id = $3 AND d.property_id > $4)) \
                 ORDER BY d.page_id, d.property_id LIMIT 200",
            )
            .bind(database_id.to_string())
            .bind(&after.0)
            .bind(&after.0)
            .bind(&after.1)
            .fetch_all(&mut *read)
            .await?
            .iter()
            .map(|row| (row.get("page_id"), row.get("property_id"), row.get("generation")))
            .collect();
            let Some((page, property, _)) = marks.last().cloned() else {
                read.rollback().await?;
                return Ok(());
            };
            let properties = properties_in_tx(&mut read, database_id).await?;
            let current: HashMap<String, Current> = current(&mut read, database_id, &properties)
                .await?
                .into_iter()
                .map(|entry| (entry.property.id.to_string(), entry))
                .collect();
            let mut ids: Vec<String> = marks.iter().map(|(page, _, _)| page.clone()).collect();
            ids.dedup();
            let rows: HashMap<String, DatabaseRow> =
                computed_rows(&mut read, workspace_id, database_id, &properties, &ids)
                    .await?
                    .into_iter()
                    .map(|row| (row.id.to_string(), row))
                    .collect();
            read.rollback().await?;

            let started = Instant::now();
            let mut tx = self.database.workspace_transaction(workspace_id).await?;
            let epochs = epochs(&mut tx, database_id).await?;
            for (page, property, generation) in &marks {
                let Some(entry) = current.get(property) else {
                    continue;
                };
                if epochs.get(&entry.property.id) != Some(&entry.epoch) {
                    continue;
                }
                match rows.get(page) {
                    None => {
                        if clear_mark(&mut tx, property, page, *generation).await? {
                            drop_value(&mut tx, property, page).await?;
                            run.cleared += 1;
                        }
                    }
                    Some(row) => {
                        let Some(value) = value_of(row, &entry.property) else {
                            continue;
                        };
                        if clear_mark(&mut tx, property, page, *generation).await? {
                            write_values(&mut tx, property, entry.epoch, &[(page.clone(), value)])
                                .await?;
                            run.cleared += 1;
                        }
                    }
                }
            }
            tx.commit().await?;
            run.timed(started);
            after = (page, property);
        }
    }

    /// The live rows of `workspace_id` whose stored value of a usable property is not what a
    /// read computes now (with the reader's time zone `tz`), as `row/property: stored …
    /// expected …`; and a usable property with a live row without a value (for tests).
    pub async fn computed_value_mismatches(
        &self,
        workspace_id: Id,
        tz: &str,
    ) -> Result<Vec<String>, DatabaseError> {
        let mut tx = self.database.transaction().await?;
        let databases: Vec<String> = sqlx::query_scalar(
            "SELECT DISTINCT p.database_id FROM page_computed_properties p \
             JOIN pages ON pages.id = p.database_id WHERE pages.workspace_id = $1 \
             ORDER BY p.database_id",
        )
        .bind(workspace_id.to_string())
        .fetch_all(&mut *tx)
        .await?;
        let mut mismatches = Vec::new();
        for database in databases {
            let database_id = parse_id(&database)?;
            let properties = properties_in_tx(&mut tx, database_id).await?;
            let usable = usable(&mut tx, database_id, &properties).await?;
            if usable.is_empty() {
                continue;
            }
            let mut rows = super::rows::rows_in_tx(&mut tx, database_id, None).await?;
            let scope = ComputeScope::with_tz(workspace_id, Id::new_v7(), Some(tz))
                .ok_or_else(|| DatabaseError::invalid("tz"))?;
            computed::compute(&mut tx, &scope, database_id, &properties, &mut rows).await?;
            for property in properties.iter().filter(|p| usable.contains_key(&p.id)) {
                let key = property.id.to_string();
                let held = held_values(&mut tx, &key).await?;
                for row in &rows {
                    let expected = Some(stored_value(property, row.values.get(&key)));
                    let stored = held.get(&row.id.to_string()).cloned();
                    if stored != expected {
                        mismatches.push(format!(
                            "{}/{} ({}): stored {stored:?}, expected {expected:?}",
                            row.id, property.name, property.id
                        ));
                    }
                }
            }
        }
        Ok(mismatches)
    }

    /// Whether the SQL engine can read the stored values of `property_id` of `database_id`.
    pub async fn computed_usable(
        &self,
        database_id: Id,
        property_id: Id,
    ) -> Result<bool, DatabaseError> {
        let mut tx = self.database.transaction().await?;
        let properties = properties_in_tx(&mut tx, database_id).await?;
        Ok(usable(&mut tx, database_id, &properties)
            .await?
            .contains_key(&property_id))
    }
}

/// `pages` lacks a value of the current epoch of one of `pending`.
fn lacking(query: &mut SqlBuilder, pending: &[Current]) {
    for (at, entry) in pending.iter().enumerate() {
        if at > 0 {
            query.push(" OR ");
        }
        query.push(
            "NOT EXISTS (SELECT 1 FROM page_computed_values v WHERE v.page_id = pages.id \
             AND v.property_id = ",
        );
        query.push_bind(entry.property.id.to_string());
        query
            .push(" AND v.epoch = ")
            .push_bind(entry.epoch)
            .push(")");
    }
}

async fn epochs(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
) -> Result<HashMap<Id, i64>, DatabaseError> {
    Ok(entries(tx, database_id)
        .await?
        .into_iter()
        .map(|entry| (entry.property_id, entry.epoch))
        .collect())
}

/// The pages of `ids` whose value of `property` is already of `epoch`.
async fn at_epoch(
    tx: &mut Transaction<'_, Any>,
    property: &str,
    epoch: i64,
    ids: &[String],
) -> Result<HashSet<String>, sqlx::Error> {
    let mut query =
        SqlBuilder::new("SELECT page_id FROM page_computed_values WHERE property_id = ");
    query
        .push_bind(property.to_owned())
        .push(" AND epoch = ")
        .push_bind(epoch);
    query.push(" AND page_id IN (");
    let mut list = query.separated(", ");
    for id in ids {
        list.push_bind(id.clone());
    }
    query.push(")");
    Ok(query
        .build()
        .fetch_all(&mut **tx)
        .await?
        .iter()
        .map(|row| row.get("page_id"))
        .collect())
}

async fn drop_value(
    tx: &mut Transaction<'_, Any>,
    property: &str,
    page: &str,
) -> Result<(), sqlx::Error> {
    for table in ["page_computed_items", "page_computed_values"] {
        sqlx::query(sqlx::AssertSqlSafe(format!(
            "DELETE FROM {table} WHERE property_id = $1 AND page_id = $2"
        )))
        .bind(property)
        .bind(page)
        .execute(&mut **tx)
        .await?;
    }
    Ok(())
}

/// Every stored value of `property`, by page.
async fn held_values(
    tx: &mut Transaction<'_, Any>,
    property: &str,
) -> Result<HashMap<String, StoredValue>, sqlx::Error> {
    let mut items: HashMap<String, Vec<String>> = HashMap::new();
    for row in sqlx::query(
        "SELECT page_id, item FROM page_computed_items WHERE property_id = $1 ORDER BY page_id, position",
    )
    .bind(property)
    .fetch_all(&mut **tx)
    .await?
    {
        items.entry(row.get("page_id")).or_default().push(row.get("item"));
    }
    Ok(sqlx::query(
        "SELECT page_id, value_json, text_json, num_key, text_key, date_key, date_end_key, \
         date_day FROM page_computed_values WHERE property_id = $1",
    )
    .bind(property)
    .fetch_all(&mut **tx)
    .await?
    .into_iter()
    .map(|row| {
        let page: String = row.get("page_id");
        let value = StoredValue {
            value_json: row.get("value_json"),
            text_json: row.get("text_json"),
            key: KeyColumns {
                num: row.get("num_key"),
                text: row.get("text_key"),
                date: row.get("date_key"),
                date_end: row.get("date_end_key"),
                date_day: row.get("date_day"),
            },
            items: items.remove(&page).unwrap_or_default(),
        };
        (page, value)
    })
    .collect())
}
