//! The one writer of `page_property_values` and `page_property_items` (spec 5.3a): every write
//! stores the value with its sort and filter key, so the two cannot differ. The job
//! `docs.cell_keys` fills the keys of rows written before them.

use std::collections::HashMap;

use orbit_platform::{Backend, Flag, Id, Row, SqlBuilder, TimestampMillis};
use serde_json::Value;
use sqlx::{Any, Transaction};

use super::{
    CellValue, DatabaseError, DatabaseRepository, DatePoint, NOT_TEMPLATE, Property, PropertyKind,
};
use super::{parse_id, parse_value, properties_in_tx};

/// The version of the key rules below. A change of the rules ships with a migration that sets
/// `keys_version = NULL`, so the job rewrites every key.
pub(super) const KEYS_VERSION: i64 = 1;
/// Value rows per transaction of the job and per multi-row insert.
const BATCH: usize = 200;
/// Item rows per multi-row insert (4 binds each).
const ITEM_BATCH: usize = 500;
/// A digit run of a text key is padded to this many digits.
pub(super) const DIGITS: usize = 20;
pub(super) const TEXT_KEY_CHARS: usize = 200;
const COLUMNS: &str = "page_id, property_id, workspace_id, value_json, updated_by, updated_at, \
                       num_key, text_key, date_key, date_end_key, date_day, keys_version";

/// What a stored value is sorted, filtered and grouped by. It does not depend on the property's
/// config: a select stores its option id, and the query orders the ids by the config.
#[derive(Clone, Debug, PartialEq)]
pub(super) enum CellKey {
    None,
    /// Number, unique id, ticked checkbox (1).
    Number(f64),
    /// Text, URL, email and phone as [`text_key`]; select and status as the option id.
    Text(String),
    /// Unix ms: a time is its UTC time, a day its UTC midnight.
    Date {
        start: i64,
        end: Option<i64>,
        day: bool,
    },
    /// Multi-select option ids, person ids, file ids, in list order.
    Items(Vec<String>),
}

impl CellKey {
    pub(super) fn of(value: &CellValue) -> Self {
        match value {
            CellValue::Number(number) => Self::Number(*number),
            #[allow(clippy::cast_precision_loss)]
            CellValue::UniqueId(number) => Self::Number(*number as f64),
            CellValue::Checked => Self::Number(1.0),
            CellValue::Text(text) | CellValue::Url(text) => Self::Text(text_key(text)),
            CellValue::Choice(id) => Self::Text(id.clone()),
            CellValue::Date(date) => {
                let day = matches!(date.start, DatePoint::Day(_));
                match (unix_ms(&date.start), date.end.as_ref().map(unix_ms)) {
                    (Some(start), None) => Self::Date {
                        start,
                        end: None,
                        day,
                    },
                    (Some(start), Some(Some(end))) => Self::Date {
                        start,
                        end: Some(end),
                        day,
                    },
                    _ => Self::None,
                }
            }
            CellValue::Choices(ids) => Self::Items(ids.clone()),
            CellValue::People(ids) => Self::Items(ids.iter().map(ToString::to_string).collect()),
            CellValue::Files(files) => {
                Self::Items(files.iter().map(|file| file.file_id.to_string()).collect())
            }
            // Relations live in `page_relations`.
            CellValue::Pages(_) => Self::None,
        }
    }

    /// The key of a stored `value_json` under a property of `kind`; `Err` when it is not a value
    /// of that kind (or is empty).
    pub(super) fn of_stored(kind: &PropertyKind, value_json: &str) -> Result<Self, ()> {
        let raw: Value = serde_json::from_str(value_json).map_err(|_| ())?;
        match parse_value(kind, &raw)? {
            Some(value) => Ok(Self::of(&value)),
            None => Err(()),
        }
    }

    fn items(&self) -> &[String] {
        match self {
            Self::Items(items) => items,
            _ => &[],
        }
    }

    pub(super) fn columns(&self) -> KeyColumns {
        let mut columns = KeyColumns::default();
        match self {
            Self::None | Self::Items(_) => {}
            Self::Number(number) => columns.num = Some(*number),
            Self::Text(key) => columns.text = Some(key.clone()),
            Self::Date { start, end, day } => {
                columns.date = Some(*start);
                columns.date_end = *end;
                columns.date_day = Some(i64::from(*day));
            }
        }
        columns
    }

    /// Binds `num_key, text_key, date_key, date_end_key, date_day, keys_version`.
    fn push_columns(&self, query: &mut SqlBuilder) {
        let columns = self.columns();
        // sqlx 0.9 binds a NULL f64 as a Postgres `float4`, and the cached statement then
        // rejects the next 8-byte value: an empty number key is the literal NULL.
        match columns.num {
            Some(num) => query.push_bind(num).push(", "),
            None => query.push("NULL, "),
        };
        query.push_bind(columns.text).push(", ");
        query.push_bind(columns.date).push(", ");
        query.push_bind(columns.date_end).push(", ");
        query.push_bind(columns.date_day).push(", ");
        query.push_bind(KEYS_VERSION);
    }
}

/// The key columns of a value row.
#[derive(Clone, Debug, Default, PartialEq)]
pub(super) struct KeyColumns {
    pub num: Option<f64>,
    pub text: Option<String>,
    pub date: Option<i64>,
    pub date_end: Option<i64>,
    pub date_day: Option<i64>,
}

/// Lower case, each digit run without its leading zeros and padded on the left to 20 digits,
/// first 200 characters. Byte order of the keys is the order of `query::compare_text`.
pub(super) fn text_key(text: &str) -> String {
    key_of(text, TEXT_KEY_CHARS)
}

/// `pages.title_key`: the [`text_key`] of a page's title. Every SQL that writes `pages.title`
/// writes it too (`title_writers_write_the_key`).
pub(in crate::repositories) fn title_key(title: &str) -> String {
    text_key(title)
}

/// [`text_key`] without the cut, for a text the query binds rather than stores (a member's
/// name); `None` when a digit run of more than 20 digits makes the key order differ from
/// `compare_text`.
pub(super) fn exact_text_key(text: &str) -> Option<String> {
    let key = key_of(text, usize::MAX);
    let mut run = 0;
    for byte in key.bytes() {
        run = if byte.is_ascii_digit() { run + 1 } else { 0 };
        if run > DIGITS {
            return None;
        }
    }
    Some(key)
}

fn key_of(text: &str, limit: usize) -> String {
    let mut key = String::new();
    let mut length = 0;
    let mut chars = text.chars().peekable();
    while length < limit
        && let Some(next) = chars.next()
    {
        if next.is_ascii_digit() {
            let mut run = String::from(next);
            while let Some(digit) = chars.next_if(char::is_ascii_digit) {
                run.push(digit);
            }
            let digits = run.trim_start_matches('0');
            let padding = DIGITS.saturating_sub(digits.len());
            key.extend(std::iter::repeat_n('0', padding));
            key.push_str(digits);
            length += padding + digits.len();
        } else if next == '\0' {
            // Postgres refuses NUL in a text column; the SQL text rules read it as U+FFFD too.
            key.push(char::REPLACEMENT_CHARACTER);
            length += 1;
        } else {
            for lower in next.to_lowercase() {
                key.push(lower);
                length += 1;
            }
        }
    }
    key.chars().take(limit).collect()
}

fn unix_ms(point: &DatePoint) -> Option<i64> {
    let timestamp = match point {
        DatePoint::Day(day) => day
            .parse::<jiff::civil::Date>()
            .ok()?
            .to_zoned(jiff::tz::TimeZone::UTC)
            .ok()?
            .timestamp(),
        DatePoint::Moment(moment) => moment.parse::<jiff::Timestamp>().ok()?,
    };
    Some(timestamp.as_millisecond())
}

/// A value row for [`insert_many`].
pub(super) struct NewCell {
    pub page_id: String,
    pub property_id: String,
    pub value_json: String,
    pub key: CellKey,
}

impl NewCell {
    pub(super) fn of(page_id: String, property_id: Id, value: &CellValue) -> Self {
        Self {
            page_id,
            property_id: property_id.to_string(),
            value_json: value.to_json().to_string(),
            key: CellKey::of(value),
        }
    }
}

/// Writes `value` (insert or replace) and stamps who changed it.
pub(super) async fn upsert(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    row: &str,
    property_id: Id,
    value: &CellValue,
    actor_id: Id,
    now: TimestampMillis,
) -> Result<(), sqlx::Error> {
    let key = CellKey::of(value);
    let mut query = SqlBuilder::new(format!(
        "INSERT INTO page_property_values ({COLUMNS}) VALUES ("
    ));
    query.push_bind(row.to_owned()).push(", ");
    query.push_bind(property_id.to_string()).push(", ");
    query.push_bind(workspace_id.to_string()).push(", ");
    query.push_bind(value.to_json().to_string()).push(", ");
    query.push_bind(actor_id.to_string()).push(", ");
    query.push_bind(now.as_millis()).push(", ");
    key.push_columns(&mut query);
    query.push(
        ") ON CONFLICT (page_id, property_id) DO UPDATE SET value_json = excluded.value_json, \
         updated_by = excluded.updated_by, updated_at = excluded.updated_at, \
         num_key = excluded.num_key, text_key = excluded.text_key, date_key = excluded.date_key, \
         date_end_key = excluded.date_end_key, date_day = excluded.date_day, \
         keys_version = excluded.keys_version",
    );
    query.build().execute(&mut **tx).await?;
    replace_items(tx, row, &property_id.to_string(), key.items()).await
}

/// Replaces a stored value without touching who changed it last (conversions, option removal,
/// file remaps). A row without the value stays without it.
pub(super) async fn update(
    tx: &mut Transaction<'_, Any>,
    row: &str,
    property_id: Id,
    value: &CellValue,
) -> Result<(), sqlx::Error> {
    let property = property_id.to_string();
    write_key(
        tx,
        row,
        &property,
        Some(value.to_json().to_string()),
        &CellKey::of(value),
    )
    .await
}

pub(super) async fn delete(
    tx: &mut Transaction<'_, Any>,
    row: &str,
    property_id: Id,
) -> Result<(), sqlx::Error> {
    sqlx::query("DELETE FROM page_property_values WHERE page_id = $1 AND property_id = $2")
        .bind(row)
        .bind(property_id.to_string())
        .execute(&mut **tx)
        .await?;
    Ok(())
}

/// Inserts new value rows (none may exist yet) with multi-row statements.
pub(super) async fn insert_many(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    cells: &[NewCell],
    actor_id: Id,
    now: TimestampMillis,
) -> Result<(), sqlx::Error> {
    let (workspace, actor) = (workspace_id.to_string(), actor_id.to_string());
    for chunk in cells.chunks(BATCH) {
        let mut query = SqlBuilder::new(format!(
            "INSERT INTO page_property_values ({COLUMNS}) VALUES "
        ));
        for (at, cell) in chunk.iter().enumerate() {
            if at > 0 {
                query.push(", ");
            }
            query.push("(").push_bind(cell.page_id.clone()).push(", ");
            query.push_bind(cell.property_id.clone()).push(", ");
            query.push_bind(workspace.clone()).push(", ");
            query.push_bind(cell.value_json.clone()).push(", ");
            query.push_bind(actor.clone()).push(", ");
            query.push_bind(now.as_millis()).push(", ");
            cell.key.push_columns(&mut query);
            query.push(")");
        }
        query.build().execute(&mut **tx).await?;
    }
    let items: Vec<(&str, &str, &str, i64)> = cells
        .iter()
        .flat_map(|cell| {
            (0_i64..).zip(cell.key.items()).map(|(position, item)| {
                (
                    cell.page_id.as_str(),
                    cell.property_id.as_str(),
                    item.as_str(),
                    position,
                )
            })
        })
        .collect();
    insert_items(tx, &items).await
}

/// Copies every value of `from` (with its keys and items) to the new page `to`.
pub(super) async fn copy_page(
    tx: &mut Transaction<'_, Any>,
    from: Id,
    to: Id,
    actor_id: Id,
    now: TimestampMillis,
) -> Result<(), sqlx::Error> {
    sqlx::query(sqlx::AssertSqlSafe(format!(
        "INSERT INTO page_property_values ({COLUMNS}) \
         SELECT $1, property_id, workspace_id, value_json, $2, $3, num_key, text_key, date_key, \
         date_end_key, date_day, keys_version FROM page_property_values WHERE page_id = $4"
    )))
    .bind(to.to_string())
    .bind(actor_id.to_string())
    .bind(now.as_millis())
    .bind(from.to_string())
    .execute(&mut **tx)
    .await?;
    sqlx::query(
        "INSERT INTO page_property_items (page_id, property_id, item, position) \
         SELECT $1, property_id, item, position FROM page_property_items WHERE page_id = $2",
    )
    .bind(to.to_string())
    .bind(from.to_string())
    .execute(&mut **tx)
    .await?;
    Ok(())
}

/// Sets the key (and the value, when given) of one stored value row and replaces its items.
async fn write_key(
    tx: &mut Transaction<'_, Any>,
    row: &str,
    property: &str,
    value_json: Option<String>,
    key: &CellKey,
) -> Result<(), sqlx::Error> {
    let mut query = SqlBuilder::new("UPDATE page_property_values SET ");
    if let Some(value_json) = value_json {
        query.push("value_json = ").push_bind(value_json).push(", ");
    }
    query.push("(num_key, text_key, date_key, date_end_key, date_day, keys_version) = (");
    key.push_columns(&mut query);
    query.push(") WHERE page_id = ").push_bind(row.to_owned());
    query
        .push(" AND property_id = ")
        .push_bind(property.to_owned());
    if query.build().execute(&mut **tx).await?.rows_affected() == 0 {
        return Ok(());
    }
    replace_items(tx, row, property, key.items()).await
}

async fn replace_items(
    tx: &mut Transaction<'_, Any>,
    row: &str,
    property: &str,
    items: &[String],
) -> Result<(), sqlx::Error> {
    sqlx::query("DELETE FROM page_property_items WHERE page_id = $1 AND property_id = $2")
        .bind(row)
        .bind(property)
        .execute(&mut **tx)
        .await?;
    let items: Vec<(&str, &str, &str, i64)> = (0_i64..)
        .zip(items)
        .map(|(position, item)| (row, property, item.as_str(), position))
        .collect();
    insert_items(tx, &items).await
}

async fn insert_items(
    tx: &mut Transaction<'_, Any>,
    items: &[(&str, &str, &str, i64)],
) -> Result<(), sqlx::Error> {
    for chunk in items.chunks(ITEM_BATCH) {
        let mut query = SqlBuilder::new(
            "INSERT INTO page_property_items (page_id, property_id, item, position) VALUES ",
        );
        for (at, (page, property, item, position)) in chunk.iter().enumerate() {
            if at > 0 {
                query.push(", ");
            }
            query.push("(").push_bind((*page).to_owned()).push(", ");
            query.push_bind((*property).to_owned()).push(", ");
            query.push_bind((*item).to_owned()).push(", ");
            query.push_bind(*position).push(")");
        }
        query.build().execute(&mut **tx).await?;
    }
    Ok(())
}

/// Whether every value of the live rows of `database_id` has keys of [`KEYS_VERSION`], and every
/// live row a title key (`pages_title_key_missing` holds the pages without one). As
/// `property_id IN (…)`, both backends probe the partial index of rows without keys once per
/// property; with a join, SQLite scanned each property's whole value index instead. SQLite
/// names the index: statistics taken before the keys job filled the keys count every value in
/// it, and with them SQLite read each property's values (85 ms at 50,000 rows, not 0.1 ms).
pub(super) async fn keys_ready(
    tx: &mut Transaction<'_, Any>,
    backend: Backend,
    database_id: Id,
) -> Result<bool, sqlx::Error> {
    let index = match backend {
        Backend::Sqlite => " INDEXED BY page_property_values_keys_missing",
        Backend::Postgres => "",
    };
    let Flag(missing) = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "SELECT EXISTS (SELECT 1 FROM page_property_values{index} \
         JOIN pages ON pages.id = page_property_values.page_id \
         WHERE page_property_values.property_id IN \
         (SELECT id FROM database_properties WHERE database_id = $1) \
         AND page_property_values.keys_version IS NULL AND pages.deleted_at IS NULL AND {NOT_TEMPLATE})"
    )))
    .bind(database_id.to_string())
    .fetch_one(&mut **tx)
    .await?;
    if missing {
        return Ok(false);
    }
    let Flag(missing) = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "SELECT EXISTS (SELECT 1 FROM pages WHERE parent_id = $1 AND title_key IS NULL \
         AND deleted_at IS NULL AND {NOT_TEMPLATE})"
    )))
    .bind(database_id.to_string())
    .fetch_one(&mut **tx)
    .await?;
    Ok(!missing)
}

impl DatabaseRepository {
    /// One round of `docs.cell_keys`: keys for up to 200 value rows without them, all of one
    /// database (so one workspace), else title keys for up to 200 pages of one workspace.
    /// Returns how many it wrote; 0 when none is left.
    pub async fn fill_cell_keys(&self) -> Result<usize, DatabaseError> {
        let written = self.fill_value_keys().await?;
        if written > 0 {
            return Ok(written);
        }
        self.fill_title_keys().await
    }

    async fn fill_title_keys(&self) -> Result<usize, DatabaseError> {
        let Some(workspace_id) = sqlx::query_scalar::<_, String>(
            "SELECT workspace_id FROM pages WHERE title_key IS NULL LIMIT 1",
        )
        .fetch_optional(self.database.pool())
        .await?
        else {
            return Ok(0);
        };
        let mut tx = self
            .database
            .workspace_transaction(parse_id(&workspace_id)?)
            .await?;
        // Without the partial index, SQLite walks the pages that already have a key: each batch
        // takes longer than the one before.
        let index = match self.database.backend() {
            Backend::Sqlite => " INDEXED BY pages_title_key_missing",
            Backend::Postgres => "",
        };
        let pages = sqlx::query(sqlx::AssertSqlSafe(format!(
            "SELECT id, title FROM pages{index} WHERE workspace_id = $1 AND title_key IS NULL \
             LIMIT {BATCH}"
        )))
        .bind(&workspace_id)
        .fetch_all(&mut *tx)
        .await?;
        for page in &pages {
            let title: String = page.get("title");
            // A title written since the read wrote its own key.
            sqlx::query("UPDATE pages SET title_key = $1 WHERE id = $2 AND title = $3")
                .bind(title_key(&title))
                .bind(page.get::<String, _>("id"))
                .bind(&title)
                .execute(&mut *tx)
                .await?;
        }
        tx.commit().await?;
        Ok(pages.len())
    }

    async fn fill_value_keys(&self) -> Result<usize, DatabaseError> {
        let next = sqlx::query(
            "SELECT database_properties.workspace_id AS workspace_id, \
             database_properties.database_id AS database_id FROM page_property_values \
             JOIN database_properties ON database_properties.id = page_property_values.property_id \
             WHERE page_property_values.keys_version IS NULL LIMIT 1",
        )
        .fetch_optional(self.database.pool())
        .await?;
        let Some(next) = next else {
            return Ok(0);
        };
        let workspace_id = parse_id(&next.get::<String, _>("workspace_id"))?;
        let database_id = parse_id(&next.get::<String, _>("database_id"))?;
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        // Without the partial index, SQLite walks the values of the property that already have
        // keys: each batch takes longer than the one before.
        let index = match self.database.backend() {
            Backend::Sqlite => " INDEXED BY page_property_values_keys_missing",
            Backend::Postgres => "",
        };
        let mut query = SqlBuilder::new(format!(
            "SELECT page_property_values.page_id AS page_id, \
             page_property_values.property_id AS property_id, \
             page_property_values.value_json AS value_json FROM page_property_values{index} \
             WHERE page_property_values.property_id IN \
             (SELECT id FROM database_properties WHERE database_id = "
        ));
        query
            .push_bind(database_id.to_string())
            .push(") AND page_property_values.keys_version IS NULL LIMIT ")
            .push(BATCH);
        let stored = query.build().fetch_all(&mut *tx).await?;
        let kinds: HashMap<String, PropertyKind> = properties_in_tx(&mut tx, database_id)
            .await?
            .into_iter()
            .map(|property| (property.id.to_string(), property.kind))
            .collect();
        for row in &stored {
            let (page, property): (String, String) = (row.get("page_id"), row.get("property_id"));
            let value_json: String = row.get("value_json");
            let key = kinds
                .get(&property)
                .ok_or(())
                .and_then(|kind| CellKey::of_stored(kind, &value_json))
                .unwrap_or_else(|()| {
                    tracing::warn!(
                        page_id = %page,
                        property_id = %property,
                        "a stored database value does not parse for its property: it gets no sort key"
                    );
                    CellKey::None
                });
            write_key(&mut tx, &page, &property, None, &key).await?;
        }
        tx.commit().await?;
        Ok(stored.len())
    }

    /// The value rows of `workspace_id` whose stored keys, items or key version are not those
    /// of their value, as `page/property: stored … expected …` (for tests).
    pub async fn cell_key_mismatches(
        &self,
        workspace_id: Id,
    ) -> Result<Vec<String>, DatabaseError> {
        let mut tx = self.database.transaction().await?;
        let mut items: HashMap<(String, String), Vec<String>> = HashMap::new();
        for row in sqlx::query(
            "SELECT page_property_items.page_id AS page_id, page_property_items.property_id AS property_id, \
             page_property_items.item AS item FROM page_property_items \
             JOIN page_property_values ON page_property_values.page_id = page_property_items.page_id \
             AND page_property_values.property_id = page_property_items.property_id \
             WHERE page_property_values.workspace_id = $1 ORDER BY page_property_items.position",
        )
        .bind(workspace_id.to_string())
        .fetch_all(&mut *tx)
        .await?
        {
            items
                .entry((row.get("page_id"), row.get("property_id")))
                .or_default()
                .push(row.get("item"));
        }
        let rows = sqlx::query(
            "SELECT v.page_id AS page_id, v.property_id AS property_id, v.value_json AS value_json, \
             v.num_key AS num_key, v.text_key AS text_key, v.date_key AS date_key, \
             v.date_end_key AS date_end_key, v.date_day AS date_day, v.keys_version AS keys_version, \
             p.name AS name, p.type AS type, p.config_json AS config_json, p.position AS position \
             FROM page_property_values v JOIN database_properties p ON p.id = v.property_id \
             WHERE v.workspace_id = $1 ORDER BY v.page_id, v.property_id",
        )
        .bind(workspace_id.to_string())
        .fetch_all(&mut *tx)
        .await?;
        let mut mismatches = Vec::new();
        for row in rows {
            let (page, property_id): (String, String) =
                (row.get("page_id"), row.get("property_id"));
            let property = Property::from_stored(
                &property_id,
                row.get("name"),
                &row.get::<String, _>("type"),
                &row.get::<String, _>("config_json"),
                row.get("position"),
            )?;
            let value_json: String = row.get("value_json");
            let key = CellKey::of_stored(&property.kind, &value_json).unwrap_or(CellKey::None);
            let expected = (key.columns(), Some(KEYS_VERSION), key.items().to_vec());
            let stored_items = items.remove(&(page.clone(), property_id.clone()));
            let stored = (
                KeyColumns {
                    num: row.get("num_key"),
                    text: row.get("text_key"),
                    date: row.get("date_key"),
                    date_end: row.get("date_end_key"),
                    date_day: row.get("date_day"),
                },
                row.get::<Option<i64>, _>("keys_version"),
                stored_items.unwrap_or_default(),
            );
            if stored != expected {
                mismatches.push(format!(
                    "{page}/{property_id} {value_json}: stored {stored:?}, expected {expected:?}"
                ));
            }
        }
        Ok(mismatches)
    }

    /// [`keys_ready`] for `database_id`.
    pub async fn cell_keys_ready(&self, database_id: Id) -> Result<bool, DatabaseError> {
        let mut tx = self.database.transaction().await?;
        Ok(keys_ready(&mut tx, self.database.backend(), database_id).await?)
    }
}

#[cfg(test)]
mod tests {
    use std::cmp::Ordering;

    use super::super::query::compare_text;
    use super::*;

    #[test]
    fn text_keys_order_as_compare_text() {
        let pairs = [
            ("Item 2", "Item 10"),
            ("a", "B"),
            ("B", "c"),
            ("x01", "x1"),
            ("x1", "x01b"),
            ("item", "Item 1"),
            ("a 9", "a b"),
            ("a!", "a0"),
            ("007", "7"),
            ("v1.10", "v1.9"),
            ("0", "00"),
            ("Zeta", "alpha"),
            ("ab", "abc"),
            ("1a", "a"),
            ("2026-11-09", "2026-11-10"),
        ];
        for (left, right) in pairs {
            for (a, b) in [(left, right), (right, left)] {
                assert_eq!(
                    text_key(a).cmp(&text_key(b)),
                    compare_text(a, b),
                    "{a:?} vs {b:?}: keys {:?} and {:?}",
                    text_key(a),
                    text_key(b)
                );
            }
        }
        assert_eq!(compare_text("Item 2", "Item 10"), Ordering::Less);
        assert_eq!(compare_text("x01", "x1"), Ordering::Equal);
    }

    #[test]
    fn text_keys_are_lower_padded_and_cut() {
        assert_eq!(text_key("A\0b"), "a\u{fffd}b");
        assert_eq!(text_key("Item 2"), "item 00000000000000000002");
        assert_eq!(text_key("x007y"), "x00000000000000000007y");
        assert_eq!(text_key(&"A".repeat(300)), "a".repeat(200));
        assert_eq!(text_key(&"12345".repeat(50)).chars().count(), 200);
    }

    #[test]
    fn keys_of_values() {
        use super::super::{DateValue, FileRef};
        assert_eq!(CellKey::of(&CellValue::Number(2.5)), CellKey::Number(2.5));
        assert_eq!(CellKey::of(&CellValue::UniqueId(7)), CellKey::Number(7.0));
        assert_eq!(CellKey::of(&CellValue::Checked), CellKey::Number(1.0));
        assert_eq!(
            CellKey::of(&CellValue::Url("https://A.test/2".into())),
            CellKey::Text("https://a.test/00000000000000000002".into())
        );
        assert_eq!(
            CellKey::of(&CellValue::Choice("Opt".into())),
            CellKey::Text("Opt".into())
        );
        assert_eq!(
            CellKey::of(&CellValue::Date(DateValue {
                start: DatePoint::Day("2026-11-09".into()),
                end: Some(DatePoint::Day("2026-11-10".into())),
            })),
            CellKey::Date {
                start: 1_794_182_400_000,
                end: Some(1_794_268_800_000),
                day: true
            }
        );
        assert_eq!(
            CellKey::of(&CellValue::Date(DateValue {
                start: DatePoint::Moment("2026-11-09T14:00:00Z".into()),
                end: None,
            })),
            CellKey::Date {
                start: 1_794_232_800_000,
                end: None,
                day: false
            }
        );
        let person = Id::new_v7();
        assert_eq!(
            CellKey::of(&CellValue::People(vec![person])),
            CellKey::Items(vec![person.to_string()])
        );
        let file = Id::new_v7();
        assert_eq!(
            CellKey::of(&CellValue::Files(vec![FileRef {
                file_id: file,
                name: "a.png".into()
            }])),
            CellKey::Items(vec![file.to_string()])
        );
        assert_eq!(
            CellKey::of(&CellValue::Choices(vec!["b".into(), "a".into()])),
            CellKey::Items(vec!["b".into(), "a".into()])
        );
    }

    /// Spec 5.3a: SQL that inserts or updates value rows lives in this file only, so no write
    /// path can store a value without its keys. The same holds for stored formula and rollup
    /// values (spec 5.2) and `computed_store.rs`, which also alone clears their dirty marks.
    #[test]
    fn only_cells_writes_values() {
        const WRITERS: [(&str, &[&str], &[&str]); 2] = [
            (
                "repositories/databases/cells.rs",
                &["INSERT INTO", "UPDATE"],
                &["page_property_values", "page_property_items"],
            ),
            (
                "repositories/databases/computed_store.rs",
                &["INSERT INTO", "UPDATE", "DELETE FROM"],
                &[
                    "page_computed_values",
                    "page_computed_items",
                    "page_computed_properties",
                    "page_computed_sources",
                    "page_computed_dirty",
                ],
            ),
        ];
        fn visit(dir: &std::path::Path, found: &mut Vec<String>) {
            for entry in std::fs::read_dir(dir).unwrap() {
                let path = entry.unwrap().path();
                if path.is_dir() {
                    visit(&path, found);
                } else if path.extension().is_some_and(|ext| ext == "rs") {
                    let source = std::fs::read_to_string(&path).unwrap();
                    let flat = source.split_whitespace().collect::<Vec<_>>().join(" ");
                    for (writer, verbs, tables) in WRITERS {
                        if path.ends_with(writer) {
                            continue;
                        }
                        for verb in verbs {
                            for table in tables {
                                if flat.contains(&format!("{verb} {table}")) {
                                    found.push(format!("{}: {verb} {table}", path.display()));
                                }
                            }
                        }
                    }
                }
            }
        }
        let mut found = Vec::new();
        visit(
            &std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src"),
            &mut found,
        );
        assert!(
            found.is_empty(),
            "write value rows through repositories/databases/cells.rs, and stored formula and \
             rollup values through repositories/databases/computed_store.rs: {found:?}"
        );
    }

    /// Spec 9.12: SQL that writes `pages.title` writes `title_key` too, so a title never sorts
    /// by the key of an older title.
    #[test]
    fn title_writers_write_the_key() {
        fn visit(dir: &std::path::Path, found: &mut Vec<String>) {
            for entry in std::fs::read_dir(dir).unwrap() {
                let path = entry.unwrap().path();
                if path.is_dir() {
                    visit(&path, found);
                } else if path.extension().is_some_and(|ext| ext == "rs") {
                    let source = std::fs::read_to_string(&path).unwrap();
                    let flat = source.split_whitespace().collect::<Vec<_>>().join(" ");
                    let statements = flat
                        .split("INSERT INTO pages (")
                        .skip(1)
                        .filter_map(|rest| rest.split(')').next())
                        .filter(|columns| columns.split([',', ' ']).any(|c| c == "title"))
                        .chain(
                            flat.split("UPDATE pages SET ")
                                .skip(1)
                                .filter_map(|rest| rest.split(" WHERE ").next())
                                .filter(|set| set.contains("title = ")),
                        );
                    for statement in statements {
                        if !statement.contains("title_key") {
                            found.push(format!("{}: {statement}", path.display()));
                        }
                    }
                }
            }
        }
        let mut found = Vec::new();
        visit(
            &std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src"),
            &mut found,
        );
        assert!(
            found.is_empty(),
            "write `title_key = title_key(title)` with every `pages.title`: {found:#?}"
        );
    }
}
