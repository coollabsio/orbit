//! The rows of a large database in a page duplicate: the request copies the database page, its
//! properties, views and templates, and the `docs.copy_rows` job copies the rows with their
//! sub-pages, [`COPY_BATCH`] rows per write transaction. A row's copy has an id derived from the
//! database copy and the row, so a batch that committed is skipped when the job runs again.

use std::collections::{HashMap, HashSet};

use orbit_platform::{Id, JobKind, Row, SqlBuilder, TimestampMillis};
use orbit_platform::{Job, JobStore, JobStoreError};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sha2::{Digest, Sha256};
use sqlx::{Any, Transaction};

use super::{
    CopyInto, NOT_TEMPLATE, PAGE_COLUMNS, PageError, PageRecord, PageRepository, PageSpace,
    copy_pages, live_subtree, page_from_row, parse_id, parse_optional_id,
};
use crate::repositories::databases::{RowKey, RowsInto, row_keys_after};

/// Rows per write transaction of the job. A database with more rows is copied by the job.
pub const COPY_BATCH: usize = 200;

pub const COPY_ROWS_JOB: &str = "docs.copy_rows";

#[must_use]
pub fn copy_rows_job_kind() -> JobKind {
    JobKind::new(COPY_ROWS_JOB).with_concurrency_limit(1)
}

/// The payload of a `docs.copy_rows` job: copy the rows of `source_id` into `copy_id`.
#[derive(Clone, Debug, Deserialize, Serialize)]
pub(in crate::repositories) struct CopyRows {
    pub workspace_id: Id,
    pub source_id: Id,
    pub copy_id: Id,
    pub actor_id: Id,
    pub request_id: String,
    /// The properties of the duplicated databases → their copies.
    pub properties: HashMap<Id, Id>,
}

/// The databases in the subtree of `page_id` (outside the rows of other databases) that have
/// more than [`COPY_BATCH`] live rows, with their row counts.
pub(super) async fn large_databases(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    page_id: Id,
) -> Result<Vec<(Id, i64)>, PageError> {
    let databases: Vec<String> = sqlx::query_scalar(
        "WITH RECURSIVE walk(page_id, kind) AS ( \
             SELECT id, kind FROM pages WHERE id = $1 \
             UNION ALL \
             SELECT pages.id, pages.kind FROM pages JOIN walk ON pages.parent_id = walk.page_id \
             WHERE pages.deleted_at IS NULL AND walk.kind <> 'database' \
         ) \
         SELECT page_id FROM walk WHERE kind = 'database'",
    )
    .bind(page_id.to_string())
    .fetch_all(&mut **tx)
    .await?;
    let mut large = Vec::new();
    for database_id in databases {
        let rows: i64 = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
            "SELECT CAST(COUNT(*) AS BIGINT) FROM pages WHERE workspace_id = $1 AND parent_id = $2 \
             AND deleted_at IS NULL AND {NOT_TEMPLATE}"
        )))
        .bind(workspace_id.to_string())
        .bind(&database_id)
        .fetch_one(&mut **tx)
        .await?;
        if rows > COPY_BATCH as i64 {
            large.push((parse_id(database_id)?, rows));
        }
    }
    Ok(large)
}

/// The live subtree of `page_id` as [`live_subtree`] reads it, without the rows (and their
/// sub-pages) of the databases in `deferred`. Their templates stay.
pub(super) async fn subtree_without_rows(
    tx: &mut Transaction<'_, Any>,
    page_id: Id,
    deferred: &[Id],
) -> Result<Vec<PageRecord>, PageError> {
    if deferred.is_empty() {
        return live_subtree(tx, page_id).await;
    }
    let mut query = SqlBuilder::new("WITH RECURSIVE subtree(page_id, depth) AS (SELECT ");
    query.push_bind(page_id.to_string()).push(
        ", 0 UNION ALL SELECT pages.id, subtree.depth + 1 FROM pages \
         JOIN subtree ON pages.parent_id = subtree.page_id WHERE pages.deleted_at IS NULL \
         AND NOT (pages.parent_id IN (",
    );
    let mut list = query.separated(", ");
    for id in deferred {
        list.push_bind(id.to_string());
    }
    query.push(format_args!(
        ") AND {NOT_TEMPLATE})) SELECT {PAGE_COLUMNS} FROM pages \
         JOIN subtree ON subtree.page_id = pages.id \
         WHERE subtree.depth > 0 ORDER BY subtree.depth, pages.parent_id, pages.position, pages.id"
    ));
    let rows = query.build().fetch_all(&mut **tx).await?;
    rows.into_iter().map(page_from_row).collect()
}

/// Queues the job that copies the rows of `job.source_id` into `job.copy_id`, in the
/// transaction that made the copy.
pub(super) async fn queue(
    tx: &mut Transaction<'_, Any>,
    job: CopyRows,
    now: TimestampMillis,
) -> Result<(), PageError> {
    let payload = serde_json::to_value(&job).map_err(|_| PageError::Corrupt)?;
    let job =
        Job::new(copy_rows_job_kind(), payload, now).with_workspace(job.workspace_id.to_string());
    JobStore::enqueue_in(tx, &job)
        .await
        .map_err(|error| match error {
            JobStoreError::Database(error) => PageError::Unavailable(error),
            _ => PageError::Corrupt,
        })?;
    Ok(())
}

/// The id of the copy of `original` in the copy rooted at `copy_id`: the same on every run of
/// the job. A UUIDv7 with the time of `copy_id`.
fn copy_id(copy_id: Id, original: Id) -> Id {
    let digest = Sha256::new()
        .chain_update(copy_id.to_bytes())
        .chain_update(original.to_bytes())
        .finalize();
    let mut bytes = copy_id.to_bytes();
    bytes[6..].copy_from_slice(&digest[..10]);
    bytes[6] = 0x70 | (bytes[6] & 0x0f);
    bytes[8] = 0x80 | (bytes[8] & 0x3f);
    Id::from_bytes(bytes).unwrap_or(original)
}

/// The page ids that [`super::Remap::value`] would rewrite in `value`: `pageId` and
/// `databaseId` props and `/docs/<id>` links.
fn page_refs(value: &Value, key: Option<&str>, found: &mut HashSet<String>) {
    match value {
        Value::Array(items) => items.iter().for_each(|item| page_refs(item, None, found)),
        Value::Object(map) => map
            .iter()
            .for_each(|(key, item)| page_refs(item, Some(key), found)),
        Value::String(text) => match key {
            Some("text" | "linkId") => {}
            Some("pageId" | "databaseId") => {
                found.insert(text.clone());
            }
            _ => {
                if let Some(id) = text.strip_prefix("/docs/") {
                    found.insert(id.to_owned());
                }
            }
        },
        _ => {}
    }
}

impl PageRepository {
    /// Runs a `docs.copy_rows` job to the end. Safe to run again after a stop: rows that have a
    /// copy are skipped. A copy or original that went away ends the job.
    pub async fn run_copy_rows_job(&self, payload: &Value) -> Result<(), PageError> {
        let job: CopyRows =
            serde_json::from_value(payload.clone()).map_err(|_| PageError::Corrupt)?;
        let mut after = None;
        while let Some(last) = self.copy_rows_batch(&job, after.as_ref()).await? {
            after = Some(last);
        }
        Ok(())
    }

    /// [`Self::run_copy_rows_job`] for one batch of rows, from the start: the job as a stop
    /// after its first transaction leaves it.
    pub async fn run_copy_rows_batch(&self, payload: &Value) -> Result<(), PageError> {
        let job: CopyRows =
            serde_json::from_value(payload.clone()).map_err(|_| PageError::Corrupt)?;
        self.copy_rows_batch(&job, None).await?;
        Ok(())
    }

    /// Copies the rows after `after` (manual order) that have no copy yet, up to
    /// [`COPY_BATCH`], in one workspace write transaction. Returns the last row read, `None` at
    /// the end.
    async fn copy_rows_batch(
        &self,
        job: &CopyRows,
        after: Option<&RowKey>,
    ) -> Result<Option<RowKey>, PageError> {
        let workspace = job.workspace_id.to_string();
        let mut tx = self
            .database
            .workspace_transaction(job.workspace_id)
            .await?;
        let live = |id: Id| {
            sqlx::query(
                "SELECT teamspace_id, owner_id FROM pages WHERE id = $1 AND workspace_id = $2 \
                 AND kind = 'database' AND deleted_at IS NULL",
            )
            .bind(id.to_string())
            .bind(workspace.clone())
        };
        let copy = live(job.copy_id).fetch_optional(&mut *tx).await?;
        let source = live(job.source_id).fetch_optional(&mut *tx).await?;
        let (Some(copy), Some(_)) = (copy, source) else {
            return Ok(None);
        };
        let space = match (
            parse_optional_id(copy.get("teamspace_id"))?,
            parse_optional_id(copy.get("owner_id"))?,
        ) {
            (Some(teamspace), _) => PageSpace::Teamspace(teamspace),
            (None, Some(owner)) => PageSpace::Private(owner),
            (None, None) => return Err(PageError::Corrupt),
        };
        let keys =
            row_keys_after(&mut tx, job.workspace_id, job.source_id, after, COPY_BATCH).await?;
        let Some(last) = keys.last().cloned() else {
            return Ok(None);
        };
        let ids: Vec<Id> = keys
            .iter()
            .map(|key| parse_id(key.id.clone()))
            .collect::<Result<_, _>>()?;
        let copied = existing(&mut tx, ids.iter().map(|id| copy_id(job.copy_id, *id))).await?;
        let fresh: Vec<Id> = ids
            .into_iter()
            .filter(|id| !copied.contains(&copy_id(job.copy_id, *id)))
            .collect();
        if !fresh.is_empty() {
            self.copy_batch(&mut tx, job, space, &fresh).await?;
        }
        tx.commit().await?;
        Ok((keys.len() == COPY_BATCH).then_some(last))
    }

    /// Copies the rows `fresh` (in manual order) with their sub-pages into `job.copy_id`.
    async fn copy_batch(
        &self,
        tx: &mut Transaction<'_, Any>,
        job: &CopyRows,
        space: PageSpace,
        fresh: &[Id],
    ) -> Result<(), PageError> {
        let mut query = SqlBuilder::new(format!("SELECT {PAGE_COLUMNS} FROM pages WHERE id IN ("));
        let mut list = query.separated(", ");
        for id in fresh {
            list.push_bind(id.to_string());
        }
        query.push(") ORDER BY position, id");
        let mut originals: Vec<PageRecord> = query
            .build()
            .fetch_all(&mut **tx)
            .await?
            .into_iter()
            .map(page_from_row)
            .collect::<Result<_, _>>()?;
        for row in fresh {
            originals.extend(live_subtree(tx, *row).await?);
        }
        let pages: HashMap<Id, Id> = originals
            .iter()
            .map(|page| (page.id, copy_id(job.copy_id, page.id)))
            .collect();
        let linked = linked_rows(tx, job, &originals, &pages).await?;
        let first_position: i64 = sqlx::query_scalar(
            "SELECT CAST(COALESCE(MAX(position), -1) + 1 AS BIGINT) FROM pages \
             WHERE workspace_id = $1 AND parent_id = $2",
        )
        .bind(job.workspace_id.to_string())
        .bind(job.copy_id.to_string())
        .fetch_one(&mut **tx)
        .await?;
        let into = CopyInto {
            copy_id: job.copy_id,
            first_position,
            rows: RowsInto {
                database_id: job.source_id,
                properties: &job.properties,
            },
            linked: &linked,
        };
        let mut pages_with_parent = pages.clone();
        pages_with_parent.insert(job.source_id, job.copy_id);
        copy_pages(
            tx,
            job.workspace_id,
            &originals,
            &pages_with_parent,
            space,
            job.actor_id,
            &job.request_id,
            TimestampMillis::now(),
            Some(&into),
        )
        .await?;
        Ok(())
    }
}

/// Which of `ids` are pages (live or in the trash).
async fn existing(
    tx: &mut Transaction<'_, Any>,
    ids: impl Iterator<Item = Id>,
) -> Result<HashSet<Id>, PageError> {
    let mut query = SqlBuilder::new("SELECT id FROM pages WHERE id IN (");
    let mut list = query.separated(", ");
    for id in ids {
        list.push_bind(id.to_string());
    }
    query.push(")");
    query
        .build()
        .fetch_all(&mut **tx)
        .await?
        .into_iter()
        .map(|row| parse_id(row.get("id")))
        .collect()
}

/// The copies of the source's rows outside the batch that the batch's pages link to: they get
/// their copy (with the same id) in their own batch.
async fn linked_rows(
    tx: &mut Transaction<'_, Any>,
    job: &CopyRows,
    originals: &[PageRecord],
    pages: &HashMap<Id, Id>,
) -> Result<HashMap<Id, Id>, PageError> {
    let mut found = HashSet::new();
    for page in originals {
        for block in &page.content {
            page_refs(block, None, &mut found);
        }
        if let Some(cover) = &page.cover_url {
            page_refs(&Value::String(cover.clone()), None, &mut found);
        }
    }
    let wanted: Vec<String> = found
        .into_iter()
        .filter(|id| {
            id.parse::<Id>()
                .is_ok_and(|id| !pages.contains_key(&id) && id != job.source_id)
        })
        .collect();
    let mut linked = HashMap::new();
    for chunk in wanted.chunks(500) {
        let mut query = SqlBuilder::new("SELECT id FROM pages WHERE workspace_id = ");
        query
            .push_bind(job.workspace_id.to_string())
            .push(" AND parent_id = ")
            .push_bind(job.source_id.to_string())
            .push(format_args!(
                " AND deleted_at IS NULL AND {NOT_TEMPLATE} AND id IN ("
            ));
        let mut list = query.separated(", ");
        for id in chunk {
            list.push_bind(id.clone());
        }
        query.push(")");
        for row in query.build().fetch_all(&mut **tx).await? {
            let id = parse_id(row.get("id"))?;
            linked.insert(id, copy_id(job.copy_id, id));
        }
    }
    Ok(linked)
}
