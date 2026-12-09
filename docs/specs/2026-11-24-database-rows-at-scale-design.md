# Databases at scale: server paging, then SQL queries

> **Note (2026-12-08).** The server is now Go (`server/`), not Rust. Paths such as `rows.rs` below name the Rust
> code of that time. The branch `go-database-rows-at-scale` ports this plan to Go: sparse row positions (4.3) and
> property delete in batches (9.14).

Date: 2026-11-24. Status: design. Measured on 2026-11-24 (section 9). Rollout step 1 is done. Section 9.4
changes the rollout: the Phase 1 snapshot cache is dropped.

## 1. Problem

A Docs database holds at most 5,000 live rows (`MAX_ROWS`, `apps/server/src/repositories/databases.rs:109`). Users
hit this limit with log, CRM and asset databases. The cap exists because every layer works on **all** rows:

| Layer | Today | File |
|---|---|---|
| Read | `GET …/databases/{db}` returns every row with stored and computed values. No limit, no cursor. | `database_routes.rs:256`, `databases.rs:473` (`get_with`) |
| Storage | One `page_property_values` row per cell, `value_json` TEXT. No index on the value, so SQL cannot filter or sort. | `migrations/postgres/0086_page_databases.sql:43` |
| Computed | Rollups and formulas are calculated on every read. A rollup loads **all rows of the target database** (`rows_in_tx`). | `databases/computed.rs:141`, `rollups.rs:217` |
| Client | `applyView` filters, sorts and searches all rows. Calculations and board counts run over all rows. | `packages/database/src/view.ts:140`, `calculate.ts:64`, `board.ts:90` |
| API query | `agent_query` loads the full detail, then filters and pages in memory (offset cursor). | `databases/agent.rs:796`, `query.rs:39` |
| Order | `pages.position` is dense `0..n`. Create and move renumber every sibling, one `UPDATE` each. | `pages.rs:3003`, `databases/rows.rs:186`, `:422` |
| Bulk writes | Property create, type change, delete, option removal, unique-id numbering and CSV import update every row in **one** transaction. | `properties.rs`, `search.rs:83`, `unique_id.rs:134`, `import.rs:610` |
| Pickers | Relation pickers fetch the whole target database. | web `cells/RelationCell.tsx:102`, `RelationConfig.tsx:135`; mobile `Relation.tsx:72` |

Raising the constant alone gives slow phones, large responses, long write locks (lock timeout 30 s) and a risk of
OOM on the server.

## 2. Goals and non-goals

**Goals**

- Phase 1: 50,000 rows per database, with no full row list on the client and bounded server memory.
- Phase 2: no practical limit (tested at 1,000,000 rows). Request cost depends on the page size, not the row count.
- Each request has a known upper bound on memory and time.
- Both phases work on SQLite and Postgres.
- Web and mobile change together.

**Non-goals**

- Offline mode, live cursors, CRDT for cells.
- A change to the Notion import cap (`notion/import.rs:66`, `MAX_PAGES = 5_000`). It is a separate limit.
- Search ranking changes in the global search.

## 3. One idea for both phases: a query endpoint

Both phases use **one** API. Only the engine behind it changes:

```
POST /api/v1/workspaces/{ws}/databases/{db}/query
{
  "view_id": "…",              // saved view config (filter, sorts, group, range)
  "config": { … },             // optional: unsaved local view (viewers who cannot edit, section 7.1 of P1)
  "search": "acme",            // optional
  "group": { "key": "opt_1" }, // optional: one board column or lane
  "range": { "from": "…", "to": "…" }, // optional: calendar and timeline window
  "cursor": "…",               // optional
  "limit": 100,                // 1..200, default 100
  "tz": "Europe/Budapest",
  "link_id": "…"               // as GET today
}
→ {
  "rows": [DatabaseRow…],      // same shape as today
  "next_cursor": "…" | null,
  "total": 48211,              // rows that match filter + search
  "groups": [{ "key": "opt_1", "count": 120 }…],   // board only, first request only
  "calculations": { "<property id>": <value> }      // footer, first request only
}
```

`GET …/databases/{db}` keeps the head, properties, views, templates and `row_count`. It stops returning `rows`.
Orbit is not public yet, so there are no old mobile builds to support: web and mobile move in the same change.

The engine is chosen per request by a **planner** (`databases/planner.rs`):

1. Phase 2: every filter, sort, search and group term can run in SQL → **SQL engine**.
2. Else, the database has ≤ `MEMORY_ENGINE_ROWS` (50,000) live rows → **memory engine** (Phase 1).
3. Else → 422 `database_query_unsupported` with the term that blocks it (for example "sort by a formula that uses
   `now()`"). The UI shows the reason on the view.

After Phase 2, the memory engine stays as a fallback for the few terms that SQL cannot do. Thus the two phases do
not need a rewrite of each other.

### 3.1 Cursor

The cursor is keyset, not offset, in both engines: `base64(json{ v: <view hash>, k: [<sort key values>…], id: <row
id> })`. The view hash covers config, search, group, range and tz (as `agent.rs:672` today).

- Memory engine: binary search for the first row after `(k, id)` in the sorted list.
- SQL engine: `WHERE (k1, …, id) > ($1, …, $n)`, written out as `OR` terms for mixed directions.
- An edit between two pages does not skip or repeat rows. A changed view hash returns 400 `cursor_mismatch`, and
  the client starts again from the top.
- `query_database` (MCP, REST) switches to this cursor too. Its limit stays 1..100.

## 4. Phase 1: memory engine on the server (cap 50,000)

### 4.1 Server

**Snapshot.** `DatabaseSnapshot` holds the stored data of one database in a compact form: row ids, titles, positions,
timestamps, and the parsed values per property (`Vec<Option<CellValue>>` per column, not JSON text), plus relation
links. It does not hold computed values.

**Snapshot cache.** A process-wide LRU (`databases/snapshot_cache.rs`):

- Key: `(database_id, workspace realtime sequence)`. Every write records an audit event, and the
  `realtime_sequences` trigger bumps the sequence in the same transaction (`0046_baseline.sql:809`). One
  `SELECT sequence` per request (`realtime.rs:126`) tells whether the snapshot is fresh. This is coarse (any write in
  the workspace makes a new snapshot), but it is correct on several servers and needs no new write-path code.
- A write path that does not record an audit event would leave the snapshot stale. Step 1 of the rollout lists all
  database write paths and adds a test for each one: write, then query, then expect the new value.
- Budget: 256 MB by estimated bytes. An entry larger than the budget is not cached.
- Single flight: concurrent requests for the same key wait for one build.

**Request flow.**

1. Check access (as `get_with` today).
2. Get the snapshot. Build it on a cache miss: two queries, read in batches of 2,000 rows (no full `fetch_all` of
   JSON text).
3. Compute rollups and formulas **only for the columns the view needs**: filtered, sorted, grouped, calculated
   columns over all rows. The columns that are only shown are computed for the returned page only.
4. Filter, search, sort, group and calculate with the Rust engine (`query.rs`, plus a Rust port of `calculate.ts`
   and the board grouping).
5. Return one page. Access filtering of relations (`relations.rs:218`) stays per request, because it depends on the
   actor.

**Guards against OOM and slow requests.**

- A semaphore allows at most `max(2, cpus / 2)` snapshot builds and memory-engine queries at the same time. Others
  wait up to 5 s, then get 503 `database_busy` with `Retry-After: 1`.
- The CPU work runs in `spawn_blocking`.
- A query that runs longer than 10 s stops and returns 503 `database_query_timeout`.
- Rollups read the target database through the same cache. Rollup depth stays 2 (`computed.rs:41`).

### 4.2 Writes that touch every row

At 50,000 rows, one transaction that updates every row would hold the write lock for too long. Each such write
becomes a short transaction plus a batched, idempotent job (batches of 200, `jobs` queue, transient lock errors mean
"retry next round"):

| Write | Inside the transaction | Job |
|---|---|---|
| Property create, type change, delete (search text) | One `UPDATE pages SET property_text = NULL WHERE parent_id = $1`. | Reuse `fill_search_text`, which already fills `NULL` rows in batches (`search.rs:209`). |
| Option removal | Remove the option from the property config. | Clear the option from values, 200 rows per transaction. Reads ignore unknown option ids until then (as `repair` does for views). |
| Unique-id numbering | Save the config. | Number the rows that have no value, in batches, in row order. |
| Type change (value conversion) | Save the new type and a `converting` flag on the property. | Convert values in batches; clear the flag at the end. The UI shows "Converting…" on the column. |
| CSV import | Create the database and its properties. | Insert rows in batches of 200; the job keeps the last CSV line done, so a restart continues from there. |

### 4.3 Row order: sparse positions

Keep the integer `pages.position` column. New rows get gaps: position `k * 1024`.

- Insert between two rows: the midpoint. Insert first or last: min − 1024 or max + 1024.
- When two neighbours have no gap left, renumber that database with gaps again in a job (batches of 200). The insert
  that found no gap renumbers only a local window of 100 rows in its own transaction.
- Code that expects `0..n` (`insert_index`, `placement_index`, client drag code) changes to "order by position, id".
  The API never exposes the position as an index.
- A migration does not rewrite old rows. They get gaps on the first renumber.

### 4.4 Clients (web and mobile)

- Use `useInfiniteQuery` per view, with `maxPages: 10` (at most 1,000 rows in memory) and both `getNextPageParam`
  and `getPreviousPageParam`. Sources: [useInfiniteQuery reference](https://tanstack.com/query/v5/docs/framework/react/reference/useInfiniteQuery),
  [Infinite queries guide](https://tanstack.com/query/v5/docs/framework/react/guides/infinite-queries).
- Table (web): the virtualizer (`DatabaseTable.tsx:102`) sizes the scroll area from `total`, and loads the next or
  previous page near the edge of the loaded window. Rows not loaded show a placeholder.
- Board: the first request returns `groups` with counts. Each column loads its own pages with `group`. "Show N more"
  stays (`DatabaseBoard.tsx:21`).
- Calendar and timeline: one request per visible window with `range`.
- Gallery and list: as the table.
- Footer calculations and board counts come from the server.
- Search box: debounce 250 ms, then a new query.
- Optimistic edits patch the loaded pages in place. A row that no longer matches the filter stays until the next
  refetch, as in Notion.
- Realtime: `workspace.changed` refetches the loaded pages only (TanStack refetches each stored page in sequence).
- Relation pickers call the query endpoint with `search` and `limit: 50`.
- `@orbit/database` keeps `matchesFilter`, `sortRows` and `calculate` for the optimistic edits and for the shared
  test cases. `applyView` is no longer used on full data.
- Mobile: `FlatList` with `onEndReached`, the same hooks and the same endpoint (`DatabaseView.tsx`,
  `Gallery.tsx`, `Relation.tsx`, `data/database-card.ts`).

### 4.5 Other paths

- Export (`export.rs:173`) and duplicate (`copy.rs`) read rows in batches of 2,000 and write the output as a stream.
- Backup restore keeps the row-capacity check.
- `MAX_ROWS` becomes 50,000. Import (`import.rs:142`) and the 409 error keep the same rule.

### 4.6 Gate for Phase 1

Before the cap changes, a benchmark on a 50,000-row database with 20 properties, 5 formulas, 2 rollups (target
database also 50,000 rows), 3 sorts and 5 filter rules must give:

| Measure | Limit |
|---|---|
| Snapshot build (cold) | ≤ 1.5 s |
| Query, warm snapshot | ≤ 300 ms p95 |
| Snapshot size | ≤ 60 MB |
| Server RSS with 4 such databases open | ≤ 400 MB |
| Longest write transaction (property delete, import batch) | ≤ 500 ms |

If a limit fails, ship with a lower cap (for example 20,000) and record the measured numbers here.

## 5. Phase 2: SQL engine (no practical limit)

### 5.1 Typed sort and filter keys

Add NULL-able key columns to `page_property_values` (same migration on SQLite and Postgres):

| Column | Type | Filled for |
|---|---|---|
| `num_key` | `DOUBLE PRECISION` / `REAL` | number, checkbox (0/1), unique id, number formulas and rollups |
| `text_key` | `TEXT` | text, url, email, phone, single select and status (option position as a zero-padded key for sort; option id for filter), text formulas. `lower(…)`, first 200 characters. |
| `date_key` | `BIGINT` | date start (Unix ms, UTC), date formulas |
| `date_end_key` | `BIGINT` | date end |

Multi-value cells (multi-select, person, relation, files) go to a new table:

```
page_property_items (
  page_id, property_id, item TEXT, position BIGINT,
  PRIMARY KEY (page_id, property_id, item)
)
INDEX (property_id, item, page_id)
```

Indexes: `(property_id, num_key, page_id)`, `(property_id, text_key, page_id)`, `(property_id, date_key, page_id)`.
Title and timestamps already live on `pages`. Add `pages (parent_id, lower(title), id)` for title sort.

**Writes:** `write_values`, `upsert_value` and `update_value` (`rows.rs:525-602`) compute the keys from the
parsed `CellValue` in the same statement. One function, `CellValue::sort_keys()`, gives the keys, so the write
paths cannot differ.

**Backfill:** a job fills the keys in batches of 200 per database, then sets `databases.sql_ready = 1`. Until then
the planner uses the memory engine (and the 50,000 cap still applies to that database).

### 5.2 Stored formulas and rollups

- Formula and rollup results are written to `page_property_values` with `computed = 1` and the same keys.
- **On a row write:** recompute that row's formulas in the same transaction (one row, cheap).
- **Rollups:** a write to row R enqueues `recompute_rollups(property, rows)` for the rows that link to R
  (`page_relations` index on `(related_page_id, property_id)`). The job runs in batches of 200.
- **On a formula or rollup config change:** the property gets a `computing` flag, and a job recomputes every row.
  The UI shows "Calculating…" on the column, and the planner treats the column as not ready (memory engine or 422).
- **Not stored (stay at read time):**
  - Volatile formulas (`now()`, `today()`, and date functions that depend on `tz`). They are computed for the
    returned page. Filter or sort on them uses the memory engine (≤ 50,000 rows) or returns 422.
  - Rollups over a relation whose target pages have different access from the database (another teamspace or a
    private page). A stored value would show data that the viewer cannot read. These are computed per request, as
    today.

### 5.3 SQL compiler

`databases/sql_query.rs` builds the query with `orbit_platform::SqlBuilder` from the view config:

- One `LEFT JOIN page_property_values v{i} ON v{i}.page_id = p.id AND v{i}.property_id = $n` for each filtered or
  sorted property; `EXISTS (SELECT 1 FROM page_property_items …)` for multi-value rules.
- `AND` / `OR` groups up to `MAX_FILTER_LEVELS` map to SQL directly.
- Empty values sort last in both directions, as the client does today. Portable form: `ORDER BY (v1.num_key IS
  NULL), v1.num_key DESC, p.id`.
- Relative dates ("today", "next week") are resolved in Rust with `tz` before the query and bound as numbers.
- Search: `page_search` restricted to `parent_id = $db` (FTS5 on SQLite, tsvector on Postgres).
  **Behaviour change:** today's view search is a substring match; FTS matches word prefixes ("acm" finds "Acme",
  "cme" does not). The UI search uses prefix matching on both backends.
- Aggregates: `COUNT`, `SUM`, `AVG`, `MIN`, `MAX`, count empty and count distinct on the keys; board groups with
  `GROUP BY text_key` or `item`.
- Range: `date_key < $to AND COALESCE(date_end_key, date_key) >= $from`.

**One truth for filter and sort:** the existing shared cases (`packages/database/cases/filter.json`, `sort.json`)
run against three engines: TypeScript, Rust memory and SQL on SQLite and Postgres. A case that fails on one engine
blocks the merge.

### 5.3a Step 7 design (2026-11-25, replaces the key rules of 5.1 where they differ)

- **Keys do not depend on the property config.** A select or status stores its option id in `text_key`, not its
  position, so an option reorder or rename writes no row. The SQL compiler sorts by option order with
  `CASE text_key WHEN $1 THEN 0 … END` from the config. A person sorts the same way, by a member-name order bound
  from Rust.
- **Text keys sort as the memory engine.** `text_key` is the text in lower case, with each run of digits written
  with its leading zeros removed and padded on the left to 20 digits, first 200 characters. Byte order of this key
  is the order of `compare_text` (case ignored, "Item 2" before "Item 10"). Both databases compare bytes: Postgres
  runs with the `C.UTF-8` builtin locale, SQLite with `BINARY`. A filter on text (contains, equals) uses
  `value_json` text, not the key, because the key is cut at 200 characters.
- **Dates.** `date_key` and `date_end_key` are Unix ms: a time value is its UTC time; a day value is its UTC
  midnight, and `date_day = 1` marks it. The SQL compiler turns a day value into the request time zone when a
  query mixes days and times.
- **Which columns:** number and unique id → `num_key`; checkbox → `num_key = 1` (an unticked box has no row);
  text, URL, email, phone → `text_key`; select, status → `text_key` = option id; date → `date_key`,
  `date_end_key`, `date_day`; multi-select, person, files → one `page_property_items` row per item (option id,
  user id, file id) with its list position, and no key. Relations already have `page_relations`.
- **One writer.** Every write of `page_property_values` goes through one module (`databases/cells.rs`), which
  writes the value, its keys and its items together. A test reads the server source and fails when SQL that
  inserts or updates `page_property_values` or `page_property_items` appears in another file.
- **Readiness is per row, and heals itself.** A `keys_version` column holds the version of the key rules that
  wrote the row (`KEYS_VERSION = 1`); a row written before this step, or by a backup restore of an older backup,
  has `NULL`. A partial index on the rows with `keys_version IS NULL` makes "does this database have a row without
  keys?" one cheap `EXISTS`. The planner uses the SQL engine only when the answer is no. The job
  `docs.cell_keys` (startup, then hourly) fills 200 rows per transaction until none is left. A change of the key
  rules ships as a migration that sets `keys_version = NULL` again. No `sql_ready` flag can go stale this way.

### 5.4 Removing the cap

- `MAX_ROWS` is 50,000 (9.14). The plan was 1,000,000, but the page query gate failed at 100,000 rows.
- `ensure_row_capacity` keeps the `COUNT(*)`; it uses the `pages_workspace_parent_position` index.
- Export, duplicate and backup stream in batches (section 4.5).

### 5.5 Gate for Phase 2

Benchmark at 1,000,000 rows, 20 properties, on SQLite and on Postgres:

| Measure | Limit |
|---|---|
| First page, 2 sorts + 3 filters | ≤ 200 ms p95 |
| Next page (keyset) | ≤ 100 ms p95 |
| Board group counts | ≤ 500 ms |
| Footer calculation (sum) | ≤ 500 ms |
| Server RSS during the run | no growth with row count |
| Row write incl. keys and own formulas | ≤ 50 ms |

## 6. Rollout (each step ends in a state you can check)

| # | Step | Check |
|---|---|---|
| 1 | List every database write path; test write → query returns the new value. | Server tests, SQLite + Postgres |
| 2 | Bulk writes as jobs (4.2) and sparse positions (4.3), cap still 5,000. | Tests: lock time per batch, restart in the middle |
| 3 | Snapshot cache, query endpoint, keyset cursor, memory engine, guards (3, 4.1). `query_database` uses it. | Tests + shared cases in Rust |
| 4 | Web: paged table, board, calendar, timeline, gallery, list, pickers (4.4). | Dev env in a browser at 50,000 seeded rows |
| 5 | Mobile port of step 4. | `bunx tsc --noEmit -p .`, `bun test src`, iOS bundle on Metro |
| 6 | Remove `rows` from `GET`. Benchmark gate 4.6. Cap to 50,000. **`rows` removed (9.11). Go port: the cap is 50,000; gate 4.6 at 50,000 in 9.20 and 9.21.** | Benchmark numbers in this file |
| 7 | Key columns, items table, backfill job, `sql_ready` (5.1). | Migration on a copy of a large dev database |
| 8 | Stored formulas and rollups (5.2). | Tests: change a related row, wait for the job, query |
| 9 | SQL compiler and planner (5.3); shared cases on 3 engines. | Tests on both backends |
| 10 | Benchmark gate 5.5. Cap to 1,000,000 (5.4). **Gate failed at 100,000 rows; the cap is 50,000 (9.14). Go port: the cap is 50,000, a memory-only query above 5,000 rows is refused, and the heavy paths work in batches (9.21).** | Benchmark numbers in this file |

Steps 1–6 are Phase 1. Steps 7–10 are Phase 2.

## 7. Risks

| # | Risk | Mitigation |
|---|---|---|
| 1 | A write path with no audit event leaves a stale snapshot. | Step 1 test per write path. |
| 2 | Busy workspaces invalidate snapshots often (coarse sequence key). | Measure the hit rate in step 6. If low, add a per-database `data_version` column, bumped by the write paths. |
| 3 | Stored rollups show data a viewer cannot read. | Store only when access matches (5.2); else compute per request. |
| 4 | Three filter engines disagree. | One shared case file, run on all engines in CI. |
| 5 | Search changes from substring to word prefix. | Write it in the release notes. |
| 6 | A user waits on "Calculating…" for a long time after a formula change on a big database. | Show progress (done / total) from the job. |
| 7 | Scroll position with keyset pages and `maxPages`. | Test scroll to bottom and back on 50,000 rows in step 4. |

## 8. Open questions

| # | Question | Proposal |
|---|---|---|
| OQ-1 | Should Phase 1 ship alone (50,000) before Phase 2 starts? | Yes. It removes the user problem for most cases. |
| OQ-2 | Snapshot budget: a fixed 256 MB, or a setting? | Fixed. Add a setting only if a real install needs it. |
| OQ-3 | Should a row that stops matching the filter after an edit disappear at once? | No, keep it until refetch (as Notion). |
| OQ-4 | 422 for an unsupported query on a large database, or a slow memory query with a lower page cap? | 422 with the reason. A slow query hurts every user of the server. |
| OQ-5 | Should the Notion import cap (5,000 pages) rise with Phase 1? | Separate task. |

## 9. Measurements (2026-11-24)

Harnesses: `apps/server/tests/database_scale_bench.rs` (server, release build, `BENCH_ROWS`, both backends; raise
`MAX_ROWS` locally to measure the row create above the cap) and `BENCH_ROWS=50000 bun run src/bench.ts` in
`packages/database` (client engine). Data: 20 properties (5 text, 3 number, 2 select, multi-select, 2 date,
checkbox, URL, relation with 1 to 3 links, 2 rollups, 5 formulas) and a related database of the same size. The
machine had 12 cores and a load average of 7 to 11 from other sessions during the server runs, so the ranges are
wide. Each number is the median of 5 runs unless it says otherwise.

### 9.1 Server (current full-load engine)

| Measure | SQLite 5k | SQLite 50k | Postgres 5k | Postgres 50k |
|---|---|---|---|---|
| `GET` (all rows + computed) | 355 ms | 5,539 ms (3,715..5,629) | 494 ms | 4,450 ms (3,390..5,095) |
| `query_database`, 2 filters, 2 sorts, 50 rows | 489 ms | 5,164 ms | 371 ms | 2,566 ms |
| Response size | 8.5 MB | 85.1 MB | 8.5 MB | 85.1 MB |
| Peak RSS added by one `GET` | 1 to 22 MB | 84 to 283 MB | 10 MB | 131 to 138 MB |
| Create a row at the top (renumbers all) | 126 ms | 989 ms | 1,904 ms | 7,246 ms |
| Add a text property (search text of all rows) | 344 ms | 5,382 ms | 2,783 ms | 13,518 ms |
| Delete a text property | 340 ms | 3,542 ms | 2,510 ms | 11,604 ms |

The write rows are single runs.

**What limits the read at 50k.** Temporary timers in `get_with` and `computed::fill_at` (removed again) split one
`GET`:

| Part | SQLite | Postgres |
|---|---|---|
| `rows_in_tx` (pages + 1M cell rows, JSON parse, merge) | 1.7 to 3.2 s | 0.8 to 1.1 s |
| `relations::fill` (about 100k links, access filter) | 0.54 to 0.79 s | 0.47 to 0.90 s |
| `fill_rollups` (loads the 50k-row target database) | 0.62 to 0.82 s | 0.44 to 0.87 s |
| `formula::fill_rows` (5 formulas) | 0.13 to 0.21 s | 0.12 to 0.26 s |

Computing formulas is cheap. Reading every cell from the database, plus the relations, is the cost.

### 9.2 Client engine (`applyView`, desktop)

| Rows | No search | Search with hits | Search without hits |
|---|---|---|---|
| 5,000 | 8.7 ms | 12.9 ms | 26.8 ms |
| 50,000 | 82 ms | 119 ms | 275 ms |

Medians of 25 runs. Phones are slower (not measured).

### 9.3 Dev env, real HTTP path

The dev env (debug build, Postgres, load average 1.0) got a generated database with 50,000 rows and 5 properties
(225,000 values). The data was deleted after the run.

- `GET` over HTTP: median 2.6 s (2.57..2.73 s, 6 runs). Wire size 30.1 MB. **The API sends no compression**:
  `--compressed` gets the same 30.1 MB. Gzip of the same body is 1.78 MB (17×).
- In the browser: the fetch takes 2.68 to 2.80 s and `JSON.parse` 21 to 43 ms. The 1-row database takes 21 to
  50 ms. The table showed its first row 5.4 s after navigation, with a JS heap of 212 MB.

### 9.4 What the numbers change

1. **The Phase 1 gate fails.** A snapshot build is a full load (2.5 to 4.5 s at 50k), against the 1.5 s gate.
   A cache only makes warm reads fast, and its key has a known gap (9.5). **Drop the snapshot cache.** Server
   paging with the memory engine stays, without a cache and with the cap at 5,000. Rows above 5,000 come with the
   SQL engine (Phase 2), which never loads every cell.
2. **The writes are a problem now, not at 50k.** On Postgres at 5,000 rows, a row added at the top (1.9 s) and a
   property change (2.5 to 2.8 s) already hold the global write lock longer than the 2 s warning. At 50k they take
   7 to 13.5 s, close to the 30 s lock timeout. Section 4.2 (jobs) and 4.3 (sparse positions) come first.
3. **No gzip step.** Gzip would make today's full `GET` about 17× smaller, but after paging (step 4) one page
   is about 170 KB, so the gain is small. It is not part of this plan.

New rollout order, replacing section 6:

| # | Step | Check |
|---|---|---|
| 1 | Write-path test (`apps/server/tests/database_write_sequence.rs`, 37 writes). **Done**; passes on SQLite and Postgres. | Done |
| 2 | Bulk writes: search text in a job, and row positions with gaps (9.6). **Done.** | Done |
| 3 | Query endpoint with keyset cursor (3, 3.1) on the memory engine, **no cache**, cap 5,000. | Tests + shared cases in Rust |
| 4 | Web and mobile paging (4.4). | Dev env in a browser; mobile checks |
| 6 | `GET` without `rows`; one row through `GET …/rows/{row_id}` (9.11). **Done**; the cap stays 5,000. | Done |
| 5 | Phase 2 steps 7 to 10 of section 6, then the cap rises. | Gate 5.5 |

### 9.5 Write paths the realtime sequence does not see

Found by step 1. Clients also depend on these events (`workspace.changed` refetches), so they matter without a
cache too. Both are fixed:

- Live editor (collab) edits of a row body: `collab/hub.rs:1033` audits at most every 10 minutes. A page that
  became empty or not empty again within that time changed `has_content` with no event. Now
  `project_collab_content` audits such a change at once (test:
  `collab_api::a_page_that_becomes_empty_or_not_empty_is_audited_within_the_interval`).
- Cleanup of links to a trashed page (`unlink_trashed`, `pages.rs`): it rewrote linking pages in their own
  transactions with no audit event. A page block has no text, so this never changes `has_content`, but clients
  that show the linking page stayed stale. Now each rewritten page records `page.updated` (test:
  `database_write_sequence::trashing_a_page_that_a_row_body_links_to_sends_an_event_for_the_row`).

### 9.6 Step 2 result (2026-11-24)

What changed:

- **Search text.** A schema change (property create, type or config change, delete, CSV import, numbering of
  many rows) writes no row any more. It queues the `docs.search_text` job with `{"database_id": …}`
  (`search.rs`, `refresh_search_text_later`). The job computes the text of every row of that database again, 200
  rows per transaction in id order, then fills rows without text (`run_search_text_job`). Until the job reaches a
  row, search matches the row's old text. On the dev env the job ran 0.5 s after the request.
- **Row positions.** A new or moved row takes the middle of the gap between its neighbours (`rows.rs`,
  `row_position`, gap 65,536). No other row is written. When a gap has no room (after about 16 rows put into one
  gap, or rows numbered `0..n` by older code or page moves), all rows of the database are spread once with
  `renumber_spaced`. Trashing rows no longer renumbers.
- **`renumber`** (all page lists) writes one statement per 200 rows, and only rows whose position changes.
- Clients no longer shift the other rows by +1 after a create (web `api.ts`, mobile `hooks/database.ts`).

Measured with `database_scale_bench`, Postgres, single runs:

| Write | 5k before | 5k after | 50k before | 50k after |
|---|---|---|---|---|
| Create a row at the top | 1,904 ms | 37 ms | 7,246 ms | 287 ms |
| Add a text property | 2,783 ms | 411 ms¹ | 13,518 ms | 6 ms |
| Delete a text property | 2,510 ms | 382 ms¹ | 11,604 ms | 25 ms |
| Slowest search text job transaction | — | 189 ms¹ | — | 411 ms |
| First move in a database with `0..n` positions (spreads all rows once) | — | 278 ms | — | 2,495 ms |

¹ The 5k runs used the first version, which set the text of all rows to `NULL` inside the request (4.3 s at 50k).
The job version replaced it.

Follow-up fixes (same day):

- **`renumber` keeps positions.** It reads the current positions, keeps those of the longest run that is already
  in order, and gives each other page an evenly spaced free position between its kept neighbours
  (`pages.rs`, `placed`). Only when a stretch has no room is the whole list spread with gaps. All page lists
  use it (page tree, rows moved into or out of a database, restore, duplicate), so these paths write only the
  pages that move and no longer number a database's rows `0..n` again. Page-tree positions now have gaps too;
  clients send list indexes for moves and sort by position, so they need no change.
- **Restore** puts a page before the first sibling at or after its stored position (before: it used the
  stored position as a list index, which breaks with gaps).
- **`docs.row_positions` job** (daily, first at startup): gives the rows of each database numbered `0..n`
  positions with gaps, a database per transaction (`spread_dense_rows`). A request then never spreads a large
  old database. On the dev env the job spread a 4-row `0..n` database within 24 s of being due.
- Creating a row at 50k took 287 ms. Profile on Postgres (2026-11-25, timers per step):

  | Step | Time | Cause | Fix |
  |---|---|---|---|
  | Return the row (`single_row`) | 194 ms | Each rollup read and computed every row of the target database (50k) | `rollups::fill` reads only the linked rows (`rows_among`, batches of 500); above 2,000 links it reads the whole database in one pass |
  | Row position (`Siblings::edge`) | 20 ms | Postgres cannot estimate `IS NOT DISTINCT FROM`, so it sorted every row in place of reading the index `pages_workspace_parent_position` | `=` and `IS NULL` per space: 0.5 ms |
  | Row cap (`ensure_row_capacity`) | 11 ms | `COUNT(*)` over the rows | Kept; the cap changes in Phase 2 |

  After the fixes, at 50k rows on Postgres: create a row at the top 24 ms, move the last row to the middle 25 ms
  (the benchmark now seeds gap positions, as the job leaves old rows; with `0..n` rows a move spreads all rows,
  2.4 s), full GET 2.6 s (no change). The same rollup fix speeds up every row write that returns the row
  (value updates too).
- A relation cell write read the ids of every row of the target database to check access
  (`readable_rows`). It now checks only the pages of the write and the cell's current links
  (`readable_among`, batches of 500): linking a row to 3 target rows at 50k, Postgres, 118 ms → 21 ms.

### 9.7 Step 3 progress (2026-11-25)

The Rust engine (`query.rs`) only filtered and sorted. Search, board groups, footer calculations and the calendar
and timeline ranges exist only in `@orbit/database`. Step 3 therefore ships in units:

| Unit | Content | State |
|---|---|---|
| 3a | `query_page` with a keyset `RowKey` (sort keys, then `position`, `id`); `POST …/databases/{db}/query` (`view_id`, unsaved `config`, `link_id`, `tz`, `cursor`, `limit` 1..200); `query_database` (MCP, REST, token API) on the same cursor | Done |
| 3b | `search` (title and shown properties, as `applyView`; numbers match as plain text, dates as ISO text); shared cases `cases/search.json` | Done |
| 3c | Board `group` (one column, or one lane of it) and `groups` / `lanes` counts on the first page (`board.ts` ported to `board.rs`); shared cases `cases/board.json` | Done |
| 3d | Footer `calculations` on the first page: `{ raw, date?, days_only? }` per property of the config's `calculations`, over the rows after filter, search and `group` (`calculationResult` of `calculate.ts` ported to `calculate.rs`; the client keeps `formatCalculation`); shared cases `cases/calculate.json` | Done |
| 3e | Calendar and timeline `range` (`{ from, to }`, local days, at most 3,700 days apart) and `undated`, by `rowSpan` of `calendar.ts` and `barOf` of `timeline.ts` (ported to `window.rs`); timeline `bounds` (first bar start, last bar end) on the first page, all that `timelineRange` reads of the bars; shared cases `cases/range.json` | Done |

- The cursor error is 400 `invalid_cursor` (as the task cursor), not `cursor_mismatch`. It covers a cursor that
  does not decode, is longer than 8,192 characters, or was made for another query. The old `"{offset}.{hash}"`
  cursor of `query_database` and its 422 are gone.
- Footer calculations (3d) differ from `calculate.ts` in these ways:
  - `sum` adds the values in stored row order, `calculate.ts` in the view's order. The 15-digit clean hides the
    different binary noise, except for a sum with more than 15 significant digits.
  - A day point counts from its local midnight in both engines. In a zone where midnight falls in a DST gap,
    jiff and `dayStartMs` may pick different times (not tested), so `raw` can differ by the gap.
- Calendar and timeline windows (3e) follow `calendar.ts` and `timeline.ts`, with these choices the client code
  does not make:
  - `range` and `undated` together are refused (422 `range`) on both view types: no undated row covers a day.
  - `bounds` ignore `undated` as well as `range`, so the first request of either kind gives the axis.
- Each page is a full load (no cache), about 0.4 s of server time at 5,000 rows. One `GET` today costs the same
  and then the client filters for free, so clients should not move to paging (step 4) before the SQL engine makes
  a page cheap.

### 9.8 Step 7 result (2026-11-25)

Built as 5.3a: migration `20261125113805_cell_keys`, `databases/cells.rs` (the only writer of
`page_property_values` and `page_property_items`, checked by the test `cells::tests::only_cells_writes_values`),
the job `docs.cell_keys` (startup, then hourly, 200 values per transaction) and `cell_keys_ready`. A backup restore
writes values through `cells.rs`, so restored rows get their keys at once. The test helper `assert_cell_keys`
checks every stored row against the key function after each write path (`database_cell_keys`, `backup_items_api`,
`notion_import_api` and others).

Backfill of the 50,000-row benchmark database (739,285 values, release build, load average 4 to 15):

| Backend | Time | Values/s | Transactions | Slowest |
|---|---|---|---|---|
| Postgres | 111 s | 6,634 | 3,697 | 409 ms |
| SQLite | 171 s | 4,333 | 3,697 | 859 ms |

No `slow write transaction` warning. Known limit: two numbers in a text with more than 20 digits and different
lengths sort by their first digit in the key, not by value.

### 9.9 Step 9 result (2026-11-25)

Built as 5.3: `databases/planner.rs` and `databases/sql_query.rs` behind `POST …/databases/{db}/query`.
The planner is a pure function. It takes the resolved view config, the request (search, board pick, window,
footer calculations) and facts read before planning, and returns `Plan::Sql` or `Plan::Memory(blocker)` with the
first term that has no exact SQL form. The server logs that term at debug. The engine is part of the cursor hash,
so a cursor of one engine is refused by the other. The SQL engine reads ids and sort keys only, then loads the page
with `rows_among`, `computed::fill` and `gallery::fill`.

**Planner rules.**

- **Filter.**
  - `AND` / `OR` map to SQL. A condition is never SQL `NULL`, so the memory engine's two-valued logic holds.
  - Text rules read the stored value (`value_json`), not `text_key`, which is cut. A NUL reads as U+FFFD, and the
    Kelvin sign and the dotted capital I are folded first, then `lower()`. Contains is `instr` / `strpos`. Starts
    with is `substr`; ends with is `substr(…, -n)` / `right`.
  - Dates, "me" and the time zone are resolved in Rust. A rule day becomes two pairs of bounds: UTC midnights for
    day values, and the first instants of the local days for time values (`date_day` picks the pair).
- **Sort.**
  - Every key is bound: the option position by `CASE`, multi-select positions as three digits, and member name keys
    for people and authors.
  - A day value sorts at its local midnight: its UTC midnight plus the offset of the last zone change it reaches,
    read from the `MIN` / `MAX` of the stored keys (at most 64 changes).
  - Order: empty last, then `position`, then `id`. The keyset is OR expansion, with every value bound.
- **Board.**
  - Groups come from `GROUP BY`: `COALESCE(text_key, default)` for a status, the `page_property_items` item for a
    multi-select or a person, and `'true'` / `'false'` for a checkbox. Three queries give columns, lanes and lane
    cells.
  - `board::ordered_groups` orders them as the memory engine does. A column pick is one more condition.
- **Window.** `start day ≤ last` and (`end day ≥ first` or `start day ≥ first`), with the same day bounds as the
  filter. Undated is a `NULL` start key.
- **Bounds.** The `MIN` / `MAX` of the local-midnight keys over the view's filter become local days in Rust. This
  holds only where the local date never steps back in the span of the dates.
- **Footer.**
  - Each `Tally` (rows, filled, values, unique) is one `COUNT` or `COUNT(DISTINCT …)`.
  - Min, max and range read `MIN` / `MAX`. Sum, average and median read the numbers in stored order and reuse
    `numeric_result`, so the floating-point sum is the same.
  - Earliest, latest and date range read one row each, `ORDER BY` key then stored order, so the first row wins a
    tie as in memory.

**Memory-only terms**, each with the reason it has no exact SQL form:

| Term | Why |
|---|---|
| Any search | Substring search over shown columns stays in memory (5.3 FTS is a later decision) |
| A database with a value without current keys | Keys are not ready (`docs.cell_keys` fills them) |
| Formula and rollup filters, sorts and footers | Not stored (step 8) |
| Relation filters and footers | Linked titles and hidden links depend on the reader |
| Text rule with a non-ASCII or NUL value | SQLite `lower()` folds ASCII only |
| Title sort | Titles have no key |
| Text sort when a stored key is ≥ 200 characters or has a digit run over 20 | The key order is not `compare_text` |
| Person or author sort with more than 500 named members, or a name with a digit run over 20 | Too many binds, or no exact key |
| A date rule or window day next to a zone change that steps the local date back | The local day has no single pair of bounds |
| Date sort, footer or bounds with more than 64 offset changes in the span of the dates | Too many binds |
| Timeline bounds where the local date steps back in the span of the dates | The day of the maximum is not the maximum of the days |
| `count_unique` of files | Files are unique by their whole list, which no key holds |

**Tests** (all pass on SQLite and Postgres):

- `sql_query::cases`: the shared cases through SQL.
  - Filter: 12 of the cases stay in memory (relation 4, rollup 6, formula 2).
  - Sort: 6 stay in memory (title 2, rollup 3, formula 1).
  - Board: every case runs through SQL, with counts and the rows of each column and lane cell picked.
  - Calculate: 5 stay in memory (relation 2, rollup 2, files unique 1).
  - Range: every case runs through SQL.
  - Each count is pinned.
- Two random differential tests over 40 rows of 12 kinds with dates around the Budapest DST changes:
  - 400 filter and sort queries in pages of three: 350 on SQL.
  - 300 board, footer, window and bounds queries: all on SQL.
- HTTP tests in `database_query.rs`:
  - `the_sql_and_memory_engines_return_the_same_pages`
  - `…_same_counts_footers_and_bounds`
  - `a_cursor_of_one_engine_is_refused_by_the_other`
  - `a_text_sort_whose_keys_were_cut_stays_on_the_memory_engine`

**Benchmark** (`database_scale_bench.rs`, 50,000 rows × 20 properties with 5 formulas and 2 rollups, release, HTTP
`POST …/query`, limit 50, median of 5, load average about 4). SQL runs after the `docs.cell_keys` fill. Memory runs
with one value whose key is not current. The responses of the two engines are equal.

| Query (matching rows) | SQLite SQL | SQLite memory | Postgres SQL | Postgres memory |
|---|---|---|---|---|
| First page, 2 sorts + 3 filters (18,735) | 911 ms | 5,393 ms | 460 ms | 2,223 ms |
| Next page (18,735) | 835 ms | 5,217 ms | 451 ms | 2,221 ms |
| Board counts, 13 columns (18,735) | 831 ms | 5,151 ms | 481 ms | 2,157 ms |
| Sum footer (18,735) | 721 ms | 5,196 ms | 705 ms | 2,149 ms |
| Calendar window, June 15 to July 15 (2,144) | 551 ms | 6,292 ms | 427 ms | 2,740 ms |

Where the SQLite first page spends its time (a second run with timing probes, 747 ms in all):

| Part | Time |
|---|---|
| `keys_ready` | 75 ms |
| Count and page query | 300 to 370 ms |
| `computed::fill` of the 50 rows (formulas, rollups over the 50,000-row target) | 340 to 400 ms |
| Everything else | under 5 ms |

**EXPLAIN** (`sql_query::cases::explain_the_first_page_at_scale`, the same view over 50,000 rows of its shape,
after `ANALYZE`):

- SQLite drives the bench's view from `page_property_values_num_key` (`property_id=? AND num_key>?`). It reads the
  other values by primary key, then sorts in a temporary B-tree. `sql_page` takes 184 to 203 ms.
- Postgres scans `pages` and hashes the date property's values. It reads the other values by primary key, then does
  a top-N heapsort. Execution takes 130 ms; `sql_page` takes 197 ms.
- On a selective filter (`N0 = 5`), both use `page_property_values_num_key`. SQLite uses it as a covering index;
  Postgres as an index-only scan. `sql_page` takes 1 to 2 ms.
- So the key indexes serve the filters. No index can serve the sort, because the sort keys are `CASE` expressions
  over joined rows: every query sorts all the matching rows. At 1,000,000 rows the gate in 5.5 (200 ms for the
  first page) needs more than this step.

**Findings.**

- **SQLite runs without statistics.** The server never runs `ANALYZE` or `PRAGMA optimize`. Without statistics,
  `keys_ready` takes 84 ms on 50,000 rows, against 4 ms after `ANALYZE`. Postgres is not affected, because
  autovacuum analyzes. Next step: run `PRAGMA optimize` on connection open and from a periodic job.
- **`computed::fill` is half of the page time.** It computes formulas and rollups for the 50 returned rows. Step 8
  (stored formulas and rollups) removes it.
- **A sum footer reads every matching number in stored order** (about 250 ms more than the page on Postgres), so
  that the floating-point sum is the memory engine's. An exact SQL sum would need a decision on rounding.
- **NUL in a text value (step 7 defect):** `cells.rs` stores the text in `text_key`, and Postgres refuses a NUL in a
  text column. Writing such a value fails on Postgres. The random tests leave NUL out of text values on Postgres.

### 9.10 Step 8 result (2026-11-25)

Built as 5.2, with the changes below. Migration `20261125171823_computed_values`. `databases/computed_deps.rs`
holds the pure rules: what a stored value depends on, and what is never stored. `databases/computed_store.rs` is the
only writer of the new tables (checked by `cells::tests::only_cells_writes_values`). The job
`docs.computed_values` runs at startup, then hourly, and after each write that marks rows.

**Where it differs from 5.2.**

- **Own tables, not `computed = 1`.** `page_computed_values` has the keys of `page_property_values`, plus
  `text_json` (the string a text rule reads) and `epoch`. `page_computed_items` holds the items of a list value.
  `page_computed_properties` holds one row per stored property: its fingerprint, its epoch and `ready`.
  `page_computed_sources` lists the relations whose links feed a stored value, and on which side.
- **Triggers mark dirty rows, not app code.** Triggers on `page_property_values`, `pages`, `database_templates`
  and `page_relations` write `page_computed_dirty` in the same transaction as the write. Every write path is
  covered, including imports, restores and duplicates. Each mark bumps a `generation`. The job clears a mark, and
  writes its value, only when the generation is the one it read.
- **A config change does not bump the epoch in its transaction.** A read computes the fingerprint of each
  formula and rollup from the current config and compares it with the stored one. A mismatch makes the values
  unusable at once. The job then sets the epoch to `max(old + 1, now)` and `ready = 0`, and its full pass writes
  every row again.
- **Own-row formulas are written in the write's transaction** (create, values, move, button), as 5.2 says.
  Rollups and formulas that read related rows are written by the job from the marks.
- **The planner** reads a usable stored property as a plain kind: a number as Number, a checkbox as Checkbox, a
  text or a list of texts as Text, a date as Date. `count_values` and `count_unique` of a list read
  `page_computed_items`.

**Events that mark or rewrite stored values.**

| Event | Effect |
|---|---|
| Row created, value set or cleared, title changed, row moved, button pressed | The row's own formulas are written in the same transaction |
| Row becomes a template, or a template becomes a row | The row is marked |
| Row trashed | The rows that link to it are marked |
| Row restored | The row and the rows that link to it are marked (9.23) |
| Link added, removed or reordered | The row on the property's side is marked |
| Value, title, trash, restore of a related row, or a new related row | The rows that link to it are marked |
| A change on the other side of a two-way relation | The rows on the synced side are marked |
| Expression, option rename, type change, property delete, rollup function, rolled-up property config | The fingerprint changes: the full pass |
| Any property change next to a formula that fails to compile | Its fingerprint follows the whole schema: the full pass |

**Never stored** (the planner keeps these terms on the memory engine):

- A formula that reads `now()` or `today()`.
- A formula that calls a date function, reads a date, created time or last edited time, or gives a date. Its
  value depends on the time zone.
- A formula that reads people (person, created by, last edited by), or whose result is a person or a page.
- A rollup over people, a relation, a formula, a rollup or last edited time.
- A relation, rollup or formula whose relation target is not in a teamspace. A stored value would show rows that
  the reader cannot read.
- A value that timed out. Its mark stays, so the job tries again.

**Cost of a page (8a).** `relations::fill` read every link of the property when a call covered more than one row.
So a page of 50 rows read all 50,000 links. It now reads the links of the page's rows (up to 2,000 rows, in
batches of 500). The relation fill went from 320 to 364 ms down to 0.6 to 1.0 ms. The first page went from 729 to
348 ms (SQLite, release, median of 5).

**Tests** (all pass on SQLite and Postgres):

- `computed_deps` unit tests:
  - `volatile_and_time_zone_formulas_are_not_stored`
  - `reader_dependent_formulas_and_rollups_are_not_stored`
  - `a_formula_depends_on_what_it_reads_and_nothing_else`
  - `a_rollup_depends_on_its_relation_and_rolled_up_property`
  - `a_synced_relation_reads_its_links_from_the_other_side`
  - `a_failed_formula_follows_every_property`
- `sql_query::cases` stores the fixture's formulas and rollups. Filter: 4 cases stay in memory (relations).
  Sort: 2 (titles). Calculate: 3 (relations 2, files unique 1).
- `database_computed_values.rs`. After each write, `assert_stored` compares every stored value with a fresh
  compute in UTC, Europe/Budapest and Pacific/Kiritimati.
  - `stored_formulas_follow_every_write_of_their_row`
  - `volatile_and_reader_dependent_formulas_are_never_stored`
  - `a_formula_sort_and_a_rollup_filter_give_the_same_pages_on_both_engines` (HTTP, pages of 7)
  - `rollups_and_relation_formulas_follow_their_related_rows`
  - `a_rollup_over_a_private_database_is_never_stored`

**Benchmark** (`database_scale_bench.rs`, 50,000 rows, release, median of 5; SQLite load average 4 to 11,
Postgres 1 to 5; SQLite runs after the trigger fix below). The responses of the two engines are equal.

| Step | SQLite | Postgres |
|---|---|---|
| Job full pass: 350,000 values in 252 transactions | 16.4 s (21,288 values/s) | 27.5 s (12,737 values/s) |
| Slowest job transaction | 317 ms | 542 ms |
| View: 2 formula sorts, formula and rollup filters, formula sum (37,319 rows), SQL | 428 ms | 293 ms |
| The same view on memory | 4,845 ms | 2,035 ms |
| First page, 2 sorts + 3 filters (18,735 rows), SQL | 346 ms | 151 ms |
| Edit a number of a row (writes its 7 formulas and rollups) | 2 ms | 7 ms |
| Edit the rolled-up number of a target row (marks the rows that link to it) | under 1 ms | 3 ms |
| Then the job's drain | 2 ms | 6 ms |
| Delete a text property (50,000 values) | 657 ms (462 ms before step 8) | 1,066 ms |

No job transaction reaches the 2 s of the `slow write transaction` warning (the bench asserts it).

**Finding.** The first run of the bench took 192 s on SQLite to delete a text property. Each deleted value fires
the mark trigger. In its own order, the SQLite planner scanned every link of the relation for each mark, because no
index of `page_relations` leads with `page_id`. The trigger now reads the sources first (`CROSS JOIN`) and names
the index for the other side. A mark is one index search per source again.

**Not done.**

- The values of a property that is no longer stored stay in the tables. Nothing reads them, and no job removes
  them.
- An import or a duplicate writes no stored values in its transaction. The job writes them from the marks.
- On Postgres, a read checks the stored values and then queries the page in two READ COMMITTED statements. A job
  commit in between can change the values between the two.
- `computed::fill` still computes the formulas and rollups of each returned page. Reading the stored values there
  is the next step for the page cost.

### 9.11 Step 6 result (2026-11-26)

`GET …/databases/{db}` no longer loads rows. It reads the head, properties, views and templates, and counts the live
rows (`row_count`). Its `related_pages` now covers only the templates' relation values. The cap stays 5,000
(`MAX_ROWS`); gate 4.6 was not run.

**What changed.**

- `GET …/databases/{db}/rows/{row_id}?tz=&link=` returns `{ row, related_pages }`: one live row with its computed
  values, and the pages its relations link to. Access and link checks are those of `GET`. A trashed row, a template,
  a row of another database and a non-member get 404 `page_not_found`.
- Code that still loads every row (`get_with_all_rows`): the memory engines of `query_view` and `agent_query` (MCP
  and REST `query_database`). They filter and sort in memory. Export, duplicate and MCP `get_database` did not read
  rows from `get_with`. `agent_row` (MCP and REST row reads) uses the single-row read.
- Web and mobile: the row page and the peek read their row from its own query (key `[…database, 'row', id]`, under
  the database key, so `workspace.changed` and write refetches reach it). Writes patch that query as they patch the
  loaded pages: value edits, title, move with values, and button press. A new row seeds its query. The detail cache
  keeps only templates and `row_count`.
- `row_count` is a `COUNT(*)`. Its `deleted_at` filter read every page row. Migration
  `20261125231250_pages_live_children` adds `pages (workspace_id, parent_id, deleted_at, id)`, so the count reads
  the index only.

**Benchmark.** `database_scale_bench` (`GET main`), 50,000 rows, 20 properties, 2 rollups, 5 formulas, release,
median of 5:

| | SQLite | Postgres |
|---|---|---|
| Before (full load) | 5,133 ms (3,536..5,217), 85.3 MB, load average 11.8 | 2,470 ms (2,301..2,521), 85.3 MB, load average 2.0 |
| After, count reads page rows | 40 ms (39..43), load average 10.9 | not run |
| After, count from the index | 24 ms (23..25), 9.2 KB, load average 1.3 | 10 ms (9..12), 9.2 KB, load average 1.8 |

- The SQLite "before" run shared the machine with other builds (load average 11.8), so its number is high by an
  unknown amount. The Postgres "before" ran at a low load. Both are full loads and agree with 9.3.
- What remains is the count. It grows with the rows: 2 ms at 5,000 rows, 24 ms at 50,000 (SQLite). On a synthetic
  SQLite table of 50,000 rows with 3 KB bodies, the same count took 37 ms from the page rows and 6 ms from the new
  index. An O(1) count would need a stored counter.
- One SQLite run after the index gave 80 ms (23..81) right after a release build; the rerun at load average 1.3 gave
  24 ms. The table uses the rerun.
- The bench no longer reads all rows through `GET`. It reads row order from the table, because paging 50,000 rows
  through `POST …/query` on the memory engine takes about 5 s a page.

**Not done.**

- The cap stays 5,000. Gate 4.6 (snapshot build, warm query, RSS) was not run; 9.4 dropped the snapshot cache.
- `row_count` is still a count over the database's index entries, not a stored number.


### 9.12 Step 10 U2: title sort and search on the SQL engine (2026-11-26)

On a database of more than 5,000 rows, a sort by the title and a search returned 422
`database_query_unsupported`. Both now run on the SQL engine on SQLite and Postgres.

**Title sort.**

- Migration `20261126083723_page_title_keys` adds `pages.title_key`: the `text_key` of the title (5.3a rules, first
  200 characters). It is set for every page, not only for rows, so a page moved into a database needs no write.
- Every SQL statement that writes `pages.title` also writes `title_key` (pages, rows, templates, CSV import, page
  duplicate, version restore, backup item restore). The test `title_writers_write_the_key` reads the server source.
  It fails when an `INSERT INTO pages (…title…)` or an `UPDATE pages SET title = …` has no `title_key`.
- `NULL` means not filled: pages from before the migration, or from an older backup or workspace import. The
  partial index `pages_title_key_missing` makes `keys_ready` one probe. The job `docs.cell_keys` fills 200 pages of
  one workspace per transaction after the value keys. Until the job is done, a large database answers 503
  `database_indexing`, as it does for missing value keys.
- A title key that was cut at 200 characters, or that has a digit run of more than 20 digits, makes the title sort
  stay on the memory engine (`Fact::LossyTitle`), as for text properties. The partial index
  `pages_title_key_lossy` uses the same predicate text as the query, so this check is also one probe.
- The sort key is `NULLIF(title_key, '')`, so an empty title sorts last, as in the memory engine. A title filter
  already had an SQL form (`TextOf::Title`).

**Search.** The planner compiles the term into an `OR` of these conditions:

| Shown property | SQL condition | Index |
|---|---|---|
| Title (always) | The words of the term are in the `title` column of `page_search` | FTS5 / GIN |
| Text, URL, email, phone, number, unique ID, date | The words are in `props` (`pages.property_text`), and the property's display text contains the term | FTS5 / GIN, then a check on the found rows |
| Select, status, multi-select | The value is an option whose name contains the term (ids found in Rust) | `text_key` / items |
| Person, created by, last edited by | The value is a member whose name contains the term (ids found in Rust) | items / page column |
| Checkbox | The box is ticked and "true" contains the term | `num_key` |
| Button | Never matches | none |
| Relation, files, formula, rollup, created time, last edited time | `Blocker::Search`: "Search in "X" (reason)" | none |

- The words follow docs search (`fts_query_in`, `pg_tsquery_in`). Each word must match a whole word, the last word
  only its start, in any order. On Postgres, the title is weight A and `props` is weight C.
- The check on the property's own text makes sure that a hidden property never matches. `props` holds every
  property of the row, so without the check a hidden column would match.
- A database of at most 5,000 rows keeps the memory engine for search (`Blocker::SmallSearch`). Its substring search
  is unchanged. A view sort or filter on a small database still uses the SQL engine.

**Semantic changes on a large database** (risk 5, release notes):

- A title or text value matches by word prefix: "acm" finds "Acme", "cme" does not. The words can be in any order
  ("launch pl" finds "Plan launch"). A term without a letter or digit matches no title or text.
- A text, number or date matches only when its row's words are in `property_text`. A row whose `property_text` is
  `NULL` (for example, after the restore of an older backup) is found by its title, options and members only, until the job
  `docs.search_text` fills it. A bulk write refreshes `property_text` in that job, so for a short time a search can
  find the old text.
- Option, member and "true" names match as substrings, as before.
- On SQLite, the check on the shown text folds only ASCII letters to lower case. A non-ASCII term that differs only
  in case from the text matches the FTS words but not the check. Postgres folds all letters.
- A number is checked against its JSON text (`3.0` where the memory engine reads `3`).

**Tests.** `sql_query::cases::the_search_cases_pass_on_the_sql_engine` runs the shared search cases. 17 cases stay
on the memory engine, because the fixture's table shows a relation, files, formula and rollup column. With those
columns hidden, every case returns what the memory engine returns. `a_sql_search_matches_title_words_by_prefix`
pins the word-prefix rules. `database_query::a_large_database_searches_titles_and_shown_columns_by_word` tests the
HTTP path at 5,001 rows. The sort cases have 0 cases on the memory engine (before: 2, the title sorts).

**Not done.** Search in relation, files, formula, rollup and timestamp columns still blocks on a large database. No
benchmark was run at 1,000,000 rows.

### 9.13 Export, duplicate, restore and import in batches (2026-11-26)

Before `MAX_ROWS` goes up, these paths no longer read every row at once or hold a write lock for every row:

| Path | Before | Now |
|---|---|---|
| Page and workspace export (`export_data`) | `rows_in_tx` and `computed::fill` for all rows | 2,000 rows at a time by `(position, id)` (`rows_after`), computed per batch, in one read transaction (`REPEATABLE READ READ ONLY` on Postgres, so the batches read one snapshot) |
| Duplicate (`duplicate_page`) | Every page of the subtree in one `immediate_transaction` | A database with more than 200 rows: the request copies its page, properties, views and templates. The `docs.copy_rows` job copies its rows with their sub-pages, 200 rows per `workspace_transaction` |
| Backup page restore (`write_pages`) | Every page, value and file in one `immediate_transaction` | The checks, the blobs and the first 200 pages commit together. After that, each 200 pages, the values of 200 pages, or 200 files go in one `workspace_transaction` (`WriteBatches`) |
| CSV import (`import_csv`) and a new database from a CSV | Every row in one `immediate_transaction` (200 rows per statement) | The schema change commits with the first 200 rows, then 200 rows per `workspace_transaction`. A new database gets its rows after the commit that made it |

- **`docs.copy_rows`.** The payload holds the source and copy database ids and the copied property ids. Each row copy gets
  an id derived from the copy database id and the row id (a UUIDv7 with the copy's time). A batch skips the rows that
  already have a copy, so a run after a stop goes on where it stopped. A link from one row's content to another row
  of the same database points at the other row's copy, which has the same derived id. The job ends when the copy or
  the original database goes to the trash. The `docs.copy_rows` job copies only databases outside the rows of other
  databases. A database nested in a row of another database is copied with that row.
- **Archive.** It is not streamed. `export::plan` builds the Markdown and CSV text of every page in memory, and the
  workspace export loads every page first. The page export refuses an archive larger than 200 MB only after the plan
  is built.
- **Partial results.** A restore or an import that fails part way keeps the pages or rows that it already
  committed. It cannot continue: a resumable job needs the snapshot rows or the CSV rows saved first.
- **Not batched yet.** After an import into a database with a unique-ID property, `unique_id::number_rows` numbers
  all new rows in the last transaction. The copy job does not check `MAX_ROWS` again, so rows that users add to the
  copy while the job runs can take it a little over the cap.
- **Tests.** `database_export::a_database_larger_than_a_read_batch_exports_every_row_in_order` (2,050 rows),
  `pages_api::duplicate_copies_a_large_database_in_batches_by_a_job` (450 rows, one batch, then two full runs),
  `backup_items_api::a_large_database_restores_every_row_in_order` (452 rows) and
  `database_csv::an_import_larger_than_a_write_batch_writes_every_row_in_order` (450 rows, existing and new
  database). They pass on SQLite and Postgres.

### 9.14 Step 10 result: the cap is 50,000 (2026-11-26)

Two unlimited runs of the bench at 1,000,000 rows froze the dev machine: a 17.5 GB SQLite file plus a 6 GB WAL, and no
out-of-memory kill in the log. Benches now run only through `scripts/scale-bench <rows> [sqlite|postgres]`, which
sets a 6 GB memory limit with no swap, 4 cores, a low I/O weight, and stops below 40 GB of free disk.

**Gate 5.5 at 100,000 rows (SQLite), median of 3:** first page 457 ms (limit 200), next page 460 ms (limit 100),
board counts 412 ms, footer sum 443 ms. A page costs time in proportion to the matching rows (224 ms at 50,000, 457 ms
at 100,000), and the next page costs as much as the first. So the gate cannot pass at 1,000,000 without a change to
the query, and the cap is 50,000, the Phase 1 target (gate 4.6).

**50,000 rows, 20 properties, release build, median (p95) of 3:**

| Measure | SQLite | Postgres | Gate 4.6 / 5.5 limit |
|---|---|---|---|
| First page, 2 sorts + 3 filters | 229 (231) ms | 214 (219) ms | 300 ms pass |
| Next page (keyset) | 220 (225) ms | 198 (203) ms | 300 ms pass |
| Board group counts | 199 (200) ms | 332 (349) ms | 300 ms: Postgres over; 500 ms pass |
| Footer sum | 225 (226) ms | 348 (359) ms | 300 ms: Postgres over; 500 ms pass |
| Edit a value (keys + own formulas) | 17 (161) ms | 18 (19) ms | 50 ms: one SQLite run over |
| Create a row / move a row | 12 / 12 ms | 27 / 25 ms | 50 ms pass |
| RSS added by queries and writes | +24 MB | +9 MB | flat |
| `docs.cell_keys` fill, slowest transaction | 64 s, 373 ms | 148 s, 641 ms | 500 ms: Postgres over |
| `docs.computed_values` fill, slowest transaction | 21 s, 378 ms | 30 s, 431 ms | 500 ms pass |
| `ANALYZE page_property_values` (holds the SQLite write lock) | 455 ms | n/a | 500 ms pass |
| Delete a text property (request) | 1,672 ms | 2,841 ms | see below |

- **Property delete.** It cascaded every value in the global write transaction (1,227 ms at 50,000 on SQLite). Now
  `delete_property` checks access first, deletes the values and stored values 1,000 per workspace transaction, and
  then deletes the property in the global transaction. With 200 per transaction the request took 3.5 s on both
  databases; with 1,000 it takes 1.7 s (SQLite) and 2.8 s (Postgres). It is longer than before, but no transaction holds a
  lock for long.
- **Open.** The Postgres board counts and footer sum are between 300 and 500 ms. The first keys fill on Postgres has
  one 641 ms batch. A page query reads every matching row; a faster page needs an order that an index can give.

### 9.15 Go port: steps 3 and 6 on the memory engine (2026-12-08)

The Go server has `POST …/query` (3, 3.1, 9.7: search, board groups and lanes, footer calculations, calendar and
timeline windows, keyset cursor, 400 `invalid_cursor`), `GET …/rows/{row_id}` and `GET …/databases/{db}` without
rows (9.11, index `pages_workspace_parent_deleted`). `query_database` (MCP, REST, token API) pages with the same
cursor and engine. The shared cases `search`, `board`, `calculate` and `range` pass in Go. The cap stays 5,000.

**Bench** (`TestScaleBench`, 20 properties, 5 formulas, a relation, 2 rollups, 10,000 target rows), one run per size
and backend under `systemd-run` (4 cores, 6 GB), load average 4 to 6 from other work; median (max) of 5 requests:

| Measure | 5,000 SQLite | 5,000 Postgres | 50,000 SQLite | 50,000 Postgres |
|---|---|---|---|---|
| Query first page, 2 sorts + 3 filters | 268 (292) ms | 227 (235) ms | 1,871 (2,171) ms | 1,808 (1,861) ms |
| Query next page (keyset) | 200 (282) ms | 215 (227) ms | 2,134 (2,549) ms | 1,720 (1,726) ms |
| First page with footer sum | 263 (289) ms | 224 (237) ms | 2,106 (2,445) ms | 1,732 (1,898) ms |
| Board first page with group counts | 261 (283) ms | 213 (239) ms | 2,070 (2,147) ms | 1,686 (2,195) ms |
| Board column page (`group`) | 296 (332) ms | 201 (230) ms | 2,110 (2,188) ms | 1,565 (2,057) ms |
| Full load alone | 208 (264) ms | 216 (222) ms | 2,043 (2,170) ms | 1,684 (2,064) ms |
| `GET` database (no rows) | 4 (4) ms | 10 (13) ms | 29 (30) ms | 12 (18) ms |
| `GET` one row | 46 (46) ms | 48 (62) ms | 67 (86) ms | 82 (106) ms |

- **Gate 4.6 fails at 50,000:** a query takes about 2 s against 300 ms p95. The full load (rows, values, formulas,
  rollups) takes the same time as the whole query, so filter, search, sort and grouping cost little next to it. Only
  the SQL engine (Phase 2) can lift the cap.
- At 5,000 rows a query stays near 300 ms at its slowest on SQLite, as in Rust (9.7: about 0.4 s a page).

### 9.16 Go port: property delete and `GET` one row, causes (2026-12-08)

Measured with temporary timers per phase and transaction in `TestScaleBench` at 5,000 rows (one run per backend,
load average about 5), and `EXPLAIN` on both backends.

**Property delete.** Two causes:

| Phase of "delete a text property", 5,000 rows | SQLite | Postgres |
|---|---|---|
| 5 value batches of 1,000, together | 89 ms | 56 ms to 2,369 ms (two runs) |
| Slowest value batch | 21 ms | 786 ms |
| Search text of every row, in the final global transaction | 387 ms | 982 ms to 1,681 ms (two runs) |
| Rest of the final transaction | 4 ms | 12 ms |
| Request | 480 ms | 1,753 ms to 3,360 ms |

- **Search text in the global transaction.** `DeleteProperty` ended with `refreshSearchText(…, searchAll)`: it read
  every row and its values and wrote `property_text` of every row (the `page_search` triggers then index it), while
  it held the global write lock. That cost grows with the rows (about 0.08 ms a row on SQLite, 0.2 to 0.34 ms on
  Postgres), so at 50,000 rows the one transaction holds the lock for seconds. Now the final transaction queues
  `docs.search_text` with `{"database_id": …}` (`refreshSearchTextLater`, `search.go`), as the Rust server did
  (9.6). The job recomputes the rows of that database, 500 per workspace transaction in id order, then fills rows
  that have none. Until it reaches a row, search matches the row's old text.
- **Value batches on Postgres.** Each batch was `DELETE … WHERE property_id = $1 AND page_id IN (SELECT page_id …
  WHERE property_id = $2 LIMIT 1000)`. `EXPLAIN ANALYZE` shows a hash semi join whose outer side is a bitmap heap
  scan over every remaining value of the property (4,997, then 3,997, 2,997 … rows), so the batches together read
  O(n²/1,000) values. With warm buffers a batch took 4 ms; in the first run, with other work on the machine, the
  batches took 786, 682, 491, 314 and 97 ms, falling with the rows left. SQLite plans the same statement as a list
  subquery and primary key lookups, so its batches stay flat. Now a batch reads up to 1,000 page ids, then deletes
  those rows by key (`deletePropertyBatch`, `properties.go`).

**`GET` one row.** `fillRollups` loaded and computed every row of each rollup's target database: 10,000 target rows
took 42 to 84 ms of the 46 ms request (SQLite) for a row that links 2 of them. The same cost hit every write that
returns its row (create, edit a value: 75 to 98 ms at 5,000 rows). Now a rollup reads only the target rows that the
read's rows link to, 500 ids per query (`rowsAmong`, `rows.go`), and the whole target database above 2,000 linked
rows (`linkedLoad`), as the Rust server did (b57c7019). The query endpoint has no separate page fill: it runs the
full load (9.15), whose 50,000 rows link the 10,000 targets, so it still reads every target row.

**After.** Not measured yet: on 2026-12-08 the load average of the shared machine stayed between 7 and 27 for more
than 20 minutes, above the bench limit of 6. Rerun `TestScaleBench` at 5,000 and 50,000 rows; it now also times
the search text job after the delete.

### 9.17 Go port: step 7 and title keys (2026-12-09)

Built as 5.3a and the title half of 9.12, with one change to the text key rule (below). Migration
`20261209072041_cell_keys` adds the key columns, `page_property_items` and `pages.title_key` with the partial
indexes `page_property_values_keys_missing` and `pages_title_key_missing`. No query reads the keys yet: the SQL
engine is the next step.

- **One writer.** `server/internal/databases/cells.go` holds every statement that inserts or updates value and
  item rows: `upsertValue`, `updateValue`, `insertCells` (CSV import, multi-row), `insertStoredValues` (database
  and row duplicate, backup restore: the keys come from the property kinds in the transaction), `copyPageValues`
  (template from a row) and `writeKeys` (the job, file remaps). Deletes stay where they are: items go with their
  value row (`ON DELETE CASCADE`). `TestOnlyCellsWritesValueRows` reads the server source and fails on value SQL
  elsewhere; `TestTitleWritersWriteTheKey` fails on SQL that writes `pages.title` without `title_key` (9 writers in
  `databases`, `pages` and `backupitems`).
- **Text key.** The memory engine compares the first 64 characters of a text (`sortTextRunes`, 492bfdc6), so
  `TextKey` is made from that same part (`sortText`): lower case, NUL as U+FFFD, each digit run without its
  leading zeros padded to 64 digits, not 20. A run of 64 characters has at most 64 digits, so the byte order of
  two keys is the `compareText` order of the two texts for every text, and the Rust limits go away: no cut at 200
  characters, no wrong order for runs over 20 digits, no `pages_title_key_lossy` index. A cursor must keep the
  cut text, as now, not the key: a key can reach 2,176 bytes, and 10 of them pass the 8,192-character cursor
  limit. Cost: a key with
  digits is longer ("Item 2" is 69 bytes, not 25); the longest index entry stays under the 2,704-byte btree limit
  of Postgres. The one remaining difference: a text with NUL sorts as if it held U+FFFD.
- **Job.** `docs.cell_keys` (startup, then hourly, one at a time on the cluster) writes 200 value rows of one
  database per workspace transaction, then 200 page titles of one workspace. `keysReady(databaseID)` is two
  `EXISTS` probes of the partial indexes; SQLite names them with `INDEXED BY` (Rust d307d0ad).
- **Tests.** `cells_test.go` on both backends: key rules (20,000 random pairs against `compareText`), keys of
  each kind, every write path through the API, the job on a database seeded without keys (twice), readiness and
  title keys. The fixture of every `databases` test fails on a stored key that differs from its value.

Backfill (`TestCellKeysBackfillBench`, 50,000 rows of 12 values and a title, `systemd-run` 4 cores and 6 GB,
load average 2.5 to 5.4, one run per backend):

| Backend | Time | Values/s | Transactions | Slowest |
|---|---|---|---|---|
| SQLite | 34.6 s | 17,329 | 3,251 | 262 ms |
| Postgres | 111.9 s | 5,360 | 3,251 | 304 ms |

Each value is two statements (`UPDATE`, item `DELETE`) and a multi-value cell a third (item `INSERT`), so
Postgres pays about 1.25 million round trips (inferred limit, not profiled); no transaction comes near the 2 s
warning.

### 9.18 Go port: step 9, the SQL engine, and search in SQL (2026-12-09)

Built as 5.3, 9.9 and the search half of 9.12. `QueryView` and `AgentQuery` share `runQuery`
(`server/internal/databases/view_query.go`). It runs a query on the SQL engine when the keys of the database
are ready (9.17) and `plan` (`planner.go`, pure) finds an SQL form for every term of the query. Otherwise it
runs the query on the memory engine, which is the code as it was before. `plan` returns the first term that
keeps a query in memory as a typed `Blocker`, and a debug log names it. `sql_query.go` runs the plan:

- `total`
- the ids of the page (keyset, `limit + 1`)
- on the first page: the board columns and lanes, the footers and the timeline bounds
- `rowsAmong` and `computedFill` for the ids of the page only

The next cursor is `sortKeyOf` of the last row, so a cursor has the memory format. The engine is part of the
cursor hash (`"engine":"sql"`), so each engine refuses a cursor of the other with `ErrInvalidCursor`. The memory
hash is unchanged.

- **What runs in SQL.**
  - Filter groups: `and` and `or`, nested.
  - Every operator of the memory engine on stored kinds:
    - Text operators read `value_json` and the title, because keys are cut. Case is folded with `lower` plus
      U+0130 and U+212A.
    - Numbers.
    - Dates, absolute and relative, in the request time zone. A local day is the span of instants from its
      first instant to the next day's (`dayStart`, also across a skipped midnight).
    - Checkbox.
    - Select and status by option id. A status without a value reads as its default option.
    - Multi-select, person and files through `page_property_items`.
    - Empty and not empty.
    - Created and edited time and by.
  - Sorts:
    - Select and status: option position.
    - Multi-select: option positions in item order.
    - Person and created/edited by: member names, bound as a `CASE`.
    - Title: `title_key`.
    - Dates: local midnight ms. The offset changes in the span of the dates are bound, at most 64.
    - Files: their count.
    - Relation and button: a constant key, as in memory.
    - Ties: position, then id.
  - Board group counts and lanes, and one picked column or lane.
  - Footers on stored kinds. The sum reads every number in position order, so the floating-point sum is the
    memory sum (9.9).
  - Calendar and timeline windows, undated rows and timeline bounds.
- **Blockers** (`Blocker{Kind, Property, Reason}`). The query runs on the memory engine:
  - `keys`: the keys are not ready.
  - `small search`: a search on a database of at most 5,000 live rows (below).
  - `filter on`:
    - a formula or rollup (not stored yet: P3)
    - a relation (its titles depend on the reader)
    - a text rule with a non-ASCII value
    - a relative date rule on a day where the local date steps back
  - `sort by`:
    - a formula or rollup
    - more than 64 offset changes in the span of the dates
    - more than 500 named members
    - a person value whose joined names can pass the 64 compared characters
  - `search in`: a shown relation, files, formula, rollup, or created/edited time column.
  - `calculation of`:
    - a formula, rollup or relation
    - unique files
    - dates with too many offset changes
  - `dates of`: a calendar or timeline date that is not stored, or a span whose local date steps back.
- **Search.** A database with more than 5,000 live rows (`Store.searchMemoryRows`) searches in SQL. Each term
  matches when one of these holds:
  - The title matches the words of the term in `page_search` (`fts.Query`, FTS5 on SQLite; `fts.TSQuery`,
    weight A, on Postgres).
  - The row's indexed property text (`props`, weight C) matches the words, and a shown text, URL, email, phone,
    number, unique id or date value contains the term.
  - A shown select, status or multi-select value holds an option whose name contains the term. A shown person
    value, or the creator or editor, is a member whose name contains the term. Names resolve to ids in Go first.
  - A shown checkbox is checked and the term is part of "true".

  `server/internal/platform/fts` now builds the query strings for page search and database search. A database of
  5,000 rows or fewer keeps the memory search, which matches substrings, as Rust does. Semantic differences of the
  SQL search on a larger database:
  - Words match by prefix, not as substrings: "cme" does not find "Acme".
  - A number matches its JSON text.
  - SQLite folds ASCII case only in the check of the shown value.
  - A person term can match across the ", " that joins the names.

  Nobody sees these differences before P4, because the cap is still 5,000.
- **Shared cases** (`sql_query_test.go`, both backends). Every case of `packages/database/cases` runs on the
  planned engine and again on the memory engine (title keys removed). Both must give the expected ids, in pages
  of two and in one page, and the same totals. Board cases also check each column and each lane cell with a pick.

  | File | Cases | SQL | Memory (blocker) |
  |---|---|---|---|
  | filter | 61 | 49 | 12 (relation 4, rollup 6, formula 2) |
  | sort | 24 | 20 | 4 (rollup 3, formula 1) |
  | search | 22 | 5 | 17 (a relation column is shown) |
  | search, computed columns hidden | 22 | 22 | 0 |
  | board | 9 | 9 | 0 |
  | calculate | 55 | 50 | 5 |
  | range | 12 | 12 | 0 |

  The 38 cases that run on the memory engine are listed with their blockers but not asserted, because the
  seeded database stores no computed values. `sql_engine_behavior_test.go` covers the rest:
  - more than two pages of equal keys around the Budapest offset change, against memory and a single page
  - each engine refuses the other's cursor
  - `AgentQuery` uses the same engines
  - the memory engine runs until the keys are filled
  - search above and below 5,000 rows
  - blocker names
  - local day bounds
- **Benchmark** (`TestQueryEngineBench`, scale bench schema: 21 properties, 5 formulas, 2 rollups over 10,000
  target rows; keys filled, no `ANALYZE`; `systemd-run` 4 cores and 6 GB, load average about 2). The bench seeds
  above the 5,000 cap with SQL. Times are p95 of 20 runs (median in brackets), limit 100. Memory is one run with
  one title key missing.

  | Query | 5,000 SQLite | 5,000 Postgres | 50,000 SQLite | 50,000 Postgres |
  |---|---|---|---|---|
  | First page, 2 sorts + 3 filters (805 / 9,490 match) | sql 76 (69) ms | sql 68 (65) ms | sql 786 (771) ms | sql 386 (370) ms |
  | Next page (keyset) | sql 73 (69) ms | sql 62 (60) ms | sql 804 (778) ms | sql 503 (395) ms |
  | First page with sum footer | sql 86 (85) ms | sql 88 (78) ms | sql 961 (936) ms | sql 603 (561) ms |
  | Board counts (3 columns) | sql 62 (61) ms | sql 45 (41) ms | sql 663 (636) ms | sql 325 (297) ms |
  | First page on memory | 188 ms | 181 ms | 1,569 ms | 1,461 ms |

  **Gate 4.6 (p95 ≤ 300 ms at 50,000) fails on both backends.** Rust failed it at the same step too (9.9: 911 and
  460 ms). Timing probes on the SQLite first page at 5,000 rows, 20 runs, show where the time goes:
  - total: 27 ms (16 ms after `ANALYZE`)
  - page ids: 17 ms
  - `computedFill` of the 100 rows: 20 ms
  - everything else: under 3 ms

  The count and the page query grow with the rows (×10 from 5,000 to 50,000). Each one reads three joined
  values of every row and the JSON text of the note. `computedFill` does not grow, because the rollup target
  stays at 10,000 rows. So the limit at 50,000 is the two scans of the matching rows. Rust passed the gate
  (9.14) after step 8 removed `computedFill` from the page, and with `ANALYZE`.
- **Next.**
  - P3 stores formula and rollup values. That lifts their filter, sort, search and calculation blockers and
    removes `computedFill` from the page.
  - P4:
    - Run `PRAGMA optimize` (SQLite).
    - Cut the second scan, for example a `COUNT(*) OVER ()` in the page query.
    - Run this bench again to pass gate 4.6.
    - Then raise `MaxRows` to 50,000 and refuse memory-only queries above 5,000 rows, as Rust does with a 422.
    - Add a `.changes` file for the search semantics.

### 9.19 Go port: P3, stored formula and rollup values (2026-12-09)

Built as 5.2, on the tables and triggers of the Rust migration (`20261209081759_computed_values`, SQLite and
Postgres). `computed_deps.go` decides what is stored. `computed_store.go` is the job, the only writer of stored
values, and `readStored`.

- **Tables.** `page_computed_properties` holds one entry per stored property: fingerprint, epoch and ready.
  `page_computed_sources` lists the relations that feed it. `page_computed_values` holds the value with the keys of
  9.17 and `text_json`, the display text that text rules and search read. `page_computed_items` holds the items of
  a text list. `page_computed_dirty` holds the marks, each with a generation.
- **Stored.** A formula or rollup is stored only when its value is the same for every reader at every time:
  - A rollup of numbers, checkboxes or text over a relation whose target every reader of the database can read.
  - A formula whose result reads as a number, checkbox, text or text list. It reads only such properties and
    stored rollups.
- **Never stored** (`storageOf` gives the reason, and the planner names it):
  - `now()`, `today()` or any date function, a date result, or a formula that reads a date: the time zone.
  - Person or page results, formulas that read people, and rollups of member names: names can change.
  - Rollups of a computed value, of titles one level further, or of the last edited time.
  - A relation whose target some reader cannot read, such as a private database.
- **Fingerprint.** It is the sha256 of the JSON of `computeVersion`, the property's id, type and config, each
  property it reads, and the relation and rolled-up property of a rollup. A changed fingerprint gives a new epoch
  and clears ready, so the old values are never read.
- **Marks.** The triggers mark a row in the transaction of every write that can change one of its stored values:
  - its own values and its title
  - an insert, a trash or a restore of the row (a restore marks the row itself too, 9.23)
  - a template being added or removed
  - a link added, moved or removed
  - a write to a linked row, which marks the rows that link to it through `page_computed_sources`

  Each mark bumps a generation. A property config change, a property delete and a CSV import queue a sync. A
  property delete drops the entry first, then deletes its values in batches.
- **Job `docs.computed_values`.** One job runs at a time on the cluster (`ComputedValuesKind`, concurrency 1). A
  schedule runs it at startup and hourly, like `docs.cell_keys`. Writes that leave a mark queue a drain. A read
  that finds stale values queues one after its transaction. A new job is not queued when the same one waits. Each
  round computes in a read, then writes at most 200 rows in one workspace transaction:
  - sync: entries and sources from the current config
  - fill: rows that lack a value of the current epoch, then ready
  - drain: marked rows; a mark is cleared, and its value kept, only when its generation is the one the round read

  A second run writes nothing. A formula that runs out of time is stored as its error and logged once per
  property, so it never keeps its property from being ready.
- **Reads.** A stored value is current when its property's fingerprint is the one the current config gives, the
  property is ready, the value has its epoch, and its row has no mark. `readStored` checks this in one statement.
  `computedFill` reads current values for every caller (query pages, `GET` one row, `AgentQuery`) and computes
  only the rest. A formula that an evaluated formula reads is evaluated too. Values go through
  `jsonx.FormatFloat`, so a stored number reads back with the same bytes (20,000 random floats in a test).
- **Planner.** A usable stored property reads as a plain kind (number, checkbox, text, date), and its join reads
  `page_computed_values`. `count_values` and `count_unique` of a text list read `page_computed_items`. Blockers:
  - `not ready`: the property is stored but some value is not current.
  - The `storageOf` reason when the property is never stored.
  - A search term that is not ASCII, on a stored text: it matches as a substring there.
- **Differences from Rust.**
  - The write transaction stores no value of its own row. The row is marked, and the job stores it. A read
    computes a marked value until then. P4 may need this store to keep the SQL engine on a busy database.
  - Values of a property that stops being stored are never deleted. They stay unread.
  - Grouping by a formula stays in memory, because `boardFits` does not allow it.
  - On Postgres (READ COMMITTED) the state check and the queries of one read can see different commits.
- **Relations per page.** `relationsFill` read every link of the database (about 37 ms at 5,000 rows). It now
  reads the links of the rows it fills when there are at most 2,000 rows, as in Rust d96ee366. The fill of 100 rows
  takes 8.8 ms.
- **Shared cases.** 14 of the 38 memory cases now run on SQL: filter 8, sort 4, calculate 2. The other 24 stay
  in memory for relations and files: filter 4, search 17 (a relation column is shown), calculate 3. All cases give
  the same ids and order on both engines when the values are stored. A fixture's cleanup runs the job and compares
  every stored value with a read's value.

  | File | Cases on memory before | After |
  |---|---|---|
  | filter | 12 | 4 |
  | sort | 4 | 0 |
  | search | 17 | 17 |
  | calculate | 5 | 3 |

- **Benchmark** (`TestQueryEngineBench`, as 9.18, plus a query that sorts by a formula, filters by a rollup and
  sums a formula). Times are p95 of 20 runs, limit 100. Gate 4.6 is a p95 of 300 ms at 50,000. The bench now runs
  `ANALYZE` on Postgres before it times the queries. Without statistics, Postgres nests loops over the matching
  rows: the first run at 5,000 had a p95 of 719 ms for the first page and 995 ms with the footer, and `ANALYZE`
  brought them to 48 and 61 ms. Autovacuum gives a server the statistics. SQLite has no `ANALYZE` yet (P4).

  | | 5,000 SQLite | 5,000 Postgres | 50,000 SQLite | 50,000 Postgres |
  |---|---|---|---|---|
  | Job fill | 1.6 s | 1.4 s | 75.2 s | 32.9 s |
  | Values (transactions) | 34,979 (27) | 34,979 (27) | 350,000 (252) | 350,000 (252) |
  | Slowest job transaction | 275 ms | 52 ms | 507 ms | 296 ms |
  | First page, 2 sorts + 3 filters | 69 ms | 48 ms | 586 ms (fail) | 159 ms |
  | Next page (keyset) | 67 ms | 43 ms | 567 ms (fail) | 166 ms |
  | First page with sum footer | 78 ms | 61 ms | 859 ms (fail) | 242 ms |
  | Board counts | 39 ms | 21 ms | 301 ms (fail) | 63 ms |
  | Formula sort, rollup filter, formula sum | 34 ms | 34 ms | 382 ms (fail) | 99 ms |
  | First page on memory (one run) | 266 ms | 213 ms | 2,640 ms | 1,767 ms |

  Postgres passes gate 4.6 at 50,000. SQLite fails it: the count and the page query still scan the matching rows
  twice without statistics (9.18). The 5,000 Postgres column is the run with `ANALYZE`.
- **Next (P4).**
  - Run `PRAGMA optimize` on SQLite, cut the second scan of the matching rows, and run this bench again for gate
    4.6.
  - Raise `MaxRows` to 50,000 and refuse memory-only queries above 5,000 rows.
  - Decide whether a write stores its own row's values in its transaction, so a busy database stays on SQL.
  - Find why the SQLite job fill takes 75 s at 50,000 rows (Postgres takes 33 s).
  - Add a `.changes` file for the search semantics.

### 9.20 Go port: P4a, gate 4.6 on SQLite (2026-12-09)

Only performance. The cap stays at 5,000 and nothing refuses a memory query (P4b).

- **Method.** One seeded 50,000 row SQLite database, saved after the job stored its values. Timing probes on each
  step of `sqlQuery` and of a fill round, `EXPLAIN QUERY PLAN` through the Go driver, and SQL variants on copies of
  that file. The probes are not in the code.
- **Noise.** The machine has 6 cores with 2 threads each, and other work kept the load at 4 to 7. The same query
  on the same connection took either about t or about 2t (count: 169 or 335 ms), depending on whether the core's
  other thread was busy. So the probe numbers below are the fastest of 5 runs, and the gate numbers are p95.
- **Causes.**
  - The fill rounds of `docs.computed_values` read pages in id order from the first row, without the workspace.
    SQLite scanned the primary key past every stored row (`SCAN pages USING INDEX sqlite_autoindex_pages_1`). The
    reads took 88 of the 107 s, from 4 ms in the first round to 790 ms in the last (O(n²)). Rust kept a cursor
    (`after`) that the port lost.
  - The ready check ran for seven properties in one transaction. Without the workspace it scanned the whole pages
    index: 1.9 s.
  - A sorted page read the matching rows three times: the count (168 ms), the page (190 ms), and on the first page
    every number of a footer sum (about 165 ms).
  - There were no planner statistics on SQLite. Without them the plan read the rows from the index of the first
    filter. With `ANALYZE` it reads them from pages and looks up each value: count 168 to 145 ms, page 190 to
    171 ms.
  - Each value lookup searched the primary key index `(page_id, property_id)`, then the table for the keys. A
    covering index of the keys: count 145 to 130 ms, page 171 to 142 ms, board count by column 92 to 58 ms.
  - A board counted every row twice on the first page: the total (10 ms), then the rows per column.
- **Fixes.**
  - The fill goes on after the last row of the round before, through the workspace's page index, and looks once
    more from the start before a property is ready. A row restored during the pass can lack a value behind the
    cursor (`TestTheFullPassStoresARowRestoredBehindItsCursor`). Each property's ready check has its own
    transaction.
  - Job `database.statistics`, hourly and at startup, as Rust 93a95c1e. It runs a full `ANALYZE` of each table
    whose statistics are missing (also those of one index: the planner does not pick an index without them) or
    whose row count moved 25%, one write transaction per table. SQLite connections already live 30 minutes. It does
    nothing on Postgres. At 50,000 rows the first run analyzes 33 tables in 1.4 to 1.9 s.
  - A sorted page carries `COUNT(*) OVER ()` and the footer aggregates as window aggregates of its own scan
    (197 ms for the page and the count, against 168 + 190 ms). Without sorts the page reads rows in position order
    up to its limit, and one aggregate query gives the total and the footers. Folded footers: count, min, max and
    range. A sum or an average folds when every number is an integer and the count times the largest magnitude is
    at most 2^53, so that every order of addition gives the memory engine's sum. Otherwise, and for the median, the
    footer reads every number as before. The total is on every page, because the client reads `pages[0].total`,
    and `maxPages` can drop the first page (`TestTheSQLEngineGivesTheTotalOnEveryPage`).
  - A board whose rows are each in one column takes its total from the column counts.
  - Migration `20261209094524_value_keys_covering_index`: `page_property_values (page_id, property_id, num_key,
    text_key, date_key, date_end_key, date_day)` on both backends.
- **Not done.**
  - `PRAGMA optimize` and `analysis_limit`, for the reasons of 93a95c1e.
  - Counting only on the first page: see the client above.
  - The modernc driver runs the same plans about 1.35 times as slowly as the sqlite3 shell 3.46, without
    statistics: count 168 against 124 ms, page 190 against 142 ms. A cgo driver is not part of this step.
- **Benchmark** (`TestQueryEngineBench`, as 9.19; SQLite now runs `RefreshStatistics` and opens new connections
  before it times the queries). p95 of 20 runs, limit 100. Load average 5.3 at the start of the 50,000 run, 3.0 at
  the 5,000 run.

  | | 50,000 SQLite before | after | 50,000 Postgres before | after |
  |---|---|---|---|---|
  | First page, 2 sorts + 3 filters | 586 ms | 181 ms | 159 ms | 105 ms |
  | Next page (keyset) | 567 ms | 186 ms | 166 ms | 108 ms |
  | First page with sum footer | 859 ms | 183 ms | 242 ms | 115 ms |
  | Board counts | 301 ms | 167 ms | 63 ms | 62 ms |
  | Formula sort, rollup filter, formula sum | 382 ms | 124 ms | 99 ms | 59 ms |
  | Job fill | 75.2 s | 12.8 s | 32.9 s | 14.8 s |
  | Slowest job transaction | 507 ms | 402 ms | 296 ms | 291 ms |

  | | 5,000 SQLite before | after | 5,000 Postgres before | after |
  |---|---|---|---|---|
  | First page | 69 ms | 31 ms | 48 ms | 32 ms |
  | Next page | 67 ms | 28 ms | 43 ms | 43 ms |
  | First page with sum footer | 78 ms | 28 ms | 61 ms | 38 ms |
  | Board counts | 39 ms | 25 ms | 21 ms | 21 ms |
  | Formula sort, rollup filter, formula sum | 34 ms | 24 ms | 34 ms | 26 ms |
  | Job fill (slowest transaction) | 1.6 s (275 ms) | 0.9 s (26 ms) | 1.4 s (52 ms) | 1.4 s (46 ms) |

  **Gate 4.6 passes on both backends at 50,000.** Before the board total and the covering index, the board failed
  on SQLite (p95 306 ms) and the next page was at 297 ms. The slowest job transaction at 50,000 is a ready check of
  one property, which reads every row of the database. The keys fill (`docs.cell_keys`, P1) took 30.3 s against
  27.8 s on SQLite and 111 s against 101 s on Postgres, one run each: the new index is one more index to write.
- **Next (P4b).** Raise `MaxRows` to 50,000, refuse memory-only queries above 5,000 rows, and add the `.changes`
  files.

### 9.21 Go port: P4b, the guard, batches and the cap of 50,000 (2026-12-09)

- **Guard.** `runQuery` counts the live rows once (`liveRowCount`, the index of a page's live children). Above
  `MemoryEngineRows` (5,000), a query that `plan` keeps on the memory engine is refused. A search of 5,000 rows or
  fewer stays on the memory engine, as before (9.18). The same refusal reaches the web query route, REST
  `query_database` and MCP `query_database`.
  - Keys not filled (`blockKeys`), or a stored formula or rollup whose values are not ready: 503
    `database_indexing`, "This database is being indexed. Try again shortly.", with `Retry-After: 30`.
  - Any other blocker: 422 `database_query_unsupported`. The detail names the term, for example
    `Sort by "Today" (<reason>) is not supported in a database this large.` MCP adds "Send the query without that
    term."
  - Web and mobile show the server's sentence where the rows of the view would be (Rust ed07a79b). React Query
    does not retry a 422. On a 503 it refetches every 30 s until the query answers.
  - The memory engine (`memoryQuery`) is the only Go path that loads every row for a request. `GET` of a database
    reads `row_count` only (9.11), and a formula preview reads the first rows (`rowsAfter`).
  - Test hooks `LowerRowCap` and `LowerMemoryEngineRows` lower the limits of one database, so a test reaches them
    with 20 rows. `TestALargeDatabaseRefusesQueriesOnlyTheMemoryEngineRuns` uses the real 5,001 rows.
- **Batches** (the Go form of 9.13).

  | Path | Now |
  |---|---|
  | Export (`exportOne`) | 2,000 rows at a time by `(position, id)` (`rowsAfter`), computed per batch, in one read transaction (`REPEATABLE READ READ ONLY` on Postgres) |
  | CSV import (`ImportCSV`, `InsertSchemaRows`) | `WriteBatches`: 200 rows per `WorkspaceTransaction`. A new database gets its rows after the commit that made it. The search text goes to the `docs.search_text` job |
  | Backup page restore (`writePages`) | `WriteBatches`: 200 pages, the values of 200 pages, or 200 files per transaction |
  | Duplicate (`Duplicate`) | A database with more than 200 rows: the request copies its page, properties, views and templates, and queues `docs.copy_rows`. The job copies 200 rows with their sub-pages per `WorkspaceTransaction`, with derived UUIDv7 ids, so a run after a stop skips the copied rows |
  | Notion import | Already one row per transaction (`CreateRowWithID`); only its message changed |

  `copyLinks` reads the links of the copied rows only, so a batch does not read the links of the whole database.
  Left as in Rust: `numberRows` numbers all new import rows in the last transaction, and the copy job does not
  check `MaxRows` again.
- **Cap.** `MaxRows` is 50,000. Every 409 `database_row_limit` says "A database holds at most 50,000 rows."
  (`RowLimitDetail`). The CSV limit of the clients, the Notion import text and `openapi.json` say 50,000.
- **Benchmark** (`TestScaleBench`, `BENCH_ROWS=50000`, one run per backend under the limits of 9.14). The bench now
  fills the keys, runs `docs.computed_values` and reads the planner statistics before it queries, because a query
  without them gets 503. Queries are p95 of 20 runs through the HTTP route, limit 100. Load average 2.3 at the
  start, 2.9 between the backends.

  | Measure | SQLite | Postgres | Limit |
  |---|---|---|---|
  | First page, 2 sorts + 3 filters | 191 ms | 154 ms | 300 ms pass |
  | Next page (keyset) | 195 ms | 308 ms | 300 ms: Postgres over |
  | First page with sum footer | 220 ms | 133 ms | 300 ms pass |
  | Board first page with group counts | 125 ms | 86 ms | 300 ms pass |
  | Board column page | 87 ms | 107 ms | 300 ms pass |
  | Formula sort, rollup filter, formula sum | 265 ms | 89 ms | 300 ms pass |
  | `query_database`, 50 rows (median of 3) | 199 ms | 123 ms | |
  | Process RSS after the queries | 61 MB | 53 MB | 400 MB pass |
  | `docs.computed_values` fill, slowest transaction | 11.9 s, 311 ms | 15.0 s, 271 ms | 500 ms pass |
  | `docs.cell_keys` fill | 35.8 s | 104.9 s | |
  | Statistics (`RefreshStatistics`) | 1.6 s, 33 tables | `ANALYZE` | |
  | `GET` database, median of 5 | 25 ms | 19 ms | |
  | `GET` one row, median of 5 | 1 ms | 3 ms | |
  | Create a row at the top, median of 3 | 125 ms | 74 ms | 50 ms: over |
  | Edit a number, median of 3 | 4 ms | 6 ms | 50 ms pass |
  | Move a row, median of 3 | 54 ms | 59 ms | 50 ms: over |
  | First move (spreads the seeded 0..n positions) | 920 ms | 1,334 ms | |
  | Delete a text property (request) | 2.9 s | 5.2 s | |
  | Search text job after the delete | 5.1 s | 8.9 s | |

  - The Postgres next page has a median of 140 ms. Two of its 20 runs took 2.2 and 2.7 times the median, the
    pattern of a busy sibling core that 9.20 recorded. The brief allowed one run, so this is not settled.
  - A row create or move reads the `(id, position)` of every live row (`rowSlots` in `placeRow`) before it finds
    its gap: about 50 ms at 50,000 rows. A create at the top took 125 ms on SQLite. Reading only the neighbours of
    the gap is the next step.


### 9.22 Go port: bounded placement and own-row values in the write (2026-12-09)

The two items that 9.21 left.

- **Placement.** `placeRow` reads the anchor row (`after_row_id`) and the rows next to the place with keyset
  `LIMIT` reads of `pages_workspace_parent_position (workspace_id, parent_id, position, id)`. The index already
  existed, so this step adds no migration.
  - While the gap has room, a create or move reads at most 2 rows on each side of the place and writes one row.
  - When the gap has no room, it reads the window that `sparsePositions` grows (1, 3, 7, … rows on each side), plus
    one row past each end, and spreads it with the same `spread`. A list numbered 0..n still grows to one end on its
    first write, as before.
  - When two of the rows that it read share a position (older data), it places the row in the whole list
    (`placeAmongAll`, the old path). That path gives those rows positions of their own.
  - `TestPlaceBetweenGivesThePositionsOfTheWholeList` compares the result with `sparsePositions` over the whole
    list on 3,000 random lists (0..n, crowded, sparse). `PlaceRows` (page moves, restore), CSV import append and
    template order are not changed.
- **Own-row values in the write.** `storeRowValues` is the Go form of Rust `store_rows`. The writes that call it are
  row create, value update, move with values, a button press that writes values, a page title change, and
  `ReplaceContent`. In the write's transaction, it computes the row's stored formulas and rollups, writes them, and
  clears the row's marks. Then it queues a drain for the marks that are left, for example the rows that link to the
  edited row. A title change did not queue a drain before, so its marks waited for the hourly schedule.
  - It stores only properties that are `ready`. When a property is ready, no fill round of the job runs for it, so
    no fill round can write an older value over the stored one.
  - **Race fixed.** A new mark has generation 0. Suppose that a drain round reads mark 0 of a row. A write then
    clears that mark, and an edit of a linked row marks the row again with generation 0. The drain's
    `DELETE … generation = 0` succeeds and leaves its older value with no mark. Rust has the same gap. Now each
    write that calls `storeRowValues` changes the row's `version` or `updated_at`. In its write transaction, the drain
    skips each row whose `(version, updated_at)` changed after its read (`pageStamps`). The next round computes the
    row again. A button press that writes no value only queues a drain.
- **Retry-After.** `ErrIndexing` is now an `IndexingError` that has the seconds to wait. The wait is 3 s
  (`IndexingMarksRetrySeconds`) when every stored property has its current fingerprint and is ready, and only
  marked rows wait for the drain that the write queued. The wait stays 30 s for missing keys or a full pass (a new
  fingerprint, or values that are not ready). The web route and the REST API send this value. `ApiProblem` keeps
  the `Retry-After` header (seconds only). `refetchWhileIndexing` in `@orbit/database/errors` asks again after that
  time, which web and mobile both use. Without the header, it waits 30 s.
- **Benchmark** (`TestScaleBench`, `BENCH_ROWS=50000`, one run of both backends in one process under the limits of
  9.14). The load average was 2.0 at the start and 10.3 during the SQLite run. Many Postgres numbers are slower
  than in 9.21, including paths that this step did not change: property delete 10.3 s against 5.2 s, and the
  search text job 21.0 s against 8.9 s. So the Postgres run had noise. One run is not enough to compare the two
  sections closely.

  | Measure | SQLite 9.21 | SQLite now | Postgres 9.21 | Postgres now | Limit |
  |---|---|---|---|---|---|
  | Create a row at the top, median of 3 | 125 ms | 34 ms (20..96) | 74 ms | 61 ms (48..71) | 50 ms: Postgres over |
  | Move a row, median of 3 | 54 ms | 11 ms | 59 ms | 6 ms | 50 ms pass |
  | Edit a number (now also stores 7 own values), median of 3 | 4 ms | 5 ms | 6 ms | 20 ms | 50 ms pass |
  | Edit a number, then the formula sort (200, no 503) | | 161 ms | | 236 ms | |
  | First move (spreads the seeded 0..n positions) | 920 ms | 976 ms | 1,334 ms | 2,625 ms | |
  | First page, 2 sorts + 3 filters (p95) | 191 ms | 182 ms | 154 ms | 301 ms | 300 ms: Postgres at the limit |
  | Next page (p95) | 195 ms | 190 ms | 308 ms | 267 ms | 300 ms pass |
  | First page with sum footer (p95) | 220 ms | 231 ms | 133 ms | 263 ms | 300 ms pass |
  | Board first page (p95) | 125 ms | 200 ms | 86 ms | 154 ms | 300 ms pass |
  | Board column page (p95) | 87 ms | 76 ms | 107 ms | 198 ms | 300 ms pass |
  | Formula sort, rollup filter, formula sum (p95) | 265 ms | 160 ms | 89 ms | 218 ms | 300 ms pass |
  | `GET` database (live row count), median of 5 | 25 ms | 26 ms | 19 ms | 34 ms | |

  The first Postgres page had one run of 982 ms out of 20, so its p95 is that outlier's neighbour (301 ms). Its
  median was 230 ms.
- **Left.**
  - A create still counts the live rows for the row cap (`ensureRowCapacity`). This count is a scan of the same
    form as the live row count of `GET` database (26 ms SQLite, 34 ms Postgres at 50,000), so most of the create
    time is probably this count (inferred, not profiled). A count that is kept up to date, or a check that stops at
    the cap, would remove it.
  - Run the Postgres numbers again on a quiet machine before you compare them with 9.21.

### 9.23 Go port: review fixes of the SQL engine branch (2026-12-09)

- **Escaped backslashes in stored texts.** `storedText` (`planner.go`) replaced `\\` with `\` in `value_json` and
  `text_json` before it parsed them, to keep a NUL escape apart from a backslash followed by `u0000`. The SQL
  literal `'\\'` is two backslashes, so every escaped backslash became a lone one. A text that ended in `\` made
  `json_extract` and `::jsonb` fail, and the whole view query answered 500. `C:\new` read as `C:`, a newline and
  `ew`. Text rules, the search of shown texts and stored formula or rollup texts, and `count_unique` all read
  through `storedText`. Now each `\\` becomes `\u005c`, the same character. `replace` scans from left to right,
  and in a JSON string a backslash pair starts where an escape starts, so the only `\u0000` left is a NUL. That
  NUL then reads as U+FFFD. The shared cases `packages/database/cases/text_escapes.json` (`a\`, `C:\new`, a literal
  `\u0000`, a NUL) run every text operator, search and `count_unique` on both engines and both backends, and in
  TypeScript.
- **NUL in the search text.** `searchText` wrote a NUL into `pages.property_text`, which Postgres refuses, so
  creating a row whose text held NUL answered 500 on Postgres. This also happens on main. It now writes U+FFFD,
  as `TextKey` does.
- **Cap and trial in every import batch.** A batched import (9.21) checked the cap and the trial only in its first
  transaction. A write that landed between two batches could then take the database past 50,000 rows. Each
  batch now checks its own rows in its transaction and stops with 409 `database_row_limit`. The batches that
  committed stay, as before. A database created from a CSV (`InsertSchemaRows`) does not check the trial for its
  rows, which is also true on main.
- **Unique IDs per batch.** The import numbered its rows with `numberRows` in its last transaction: up to 50,000
  upserts in one write transaction. Each batch now numbers its own rows in CSV order, from the larger of the
  property's `next` and the highest stored number + 1, read in that batch's transaction. The numbers go into the
  batch's multi-row value insert, and `next` is stored with the batch. A row created between two batches takes the
  next number, and the numbers have no gap.
- **The fill skips changed rows.** `fillComputed` wrote every row that it had computed. A row purged between the
  read and the write failed the job run with a foreign-key error. A row edited in between got an older value. The
  write transaction now compares page stamps (`pageStamps`), as the drain does (9.22).
- **A restore marks the row.** The trigger `pages_computed_trash` cleared `ready` for every stored property of the
  database on any restore. Every large view on a stored formula then answered 503 for at least 30 s. Migration
  `20261209112351_computed_restore_marks_row` replaces the trigger: a restore marks the row itself and the rows
  that link to it, so a view waits for the drain (`Retry-After: 3`). The drain brings back the values that the
  job dropped while the row was in the trash. A restore of many rows writes one mark per row and stored property,
  where it wrote one `ready` update per property before.
- **Message.** The 503 `database_indexing` detail is now "This database is being indexed. Try again shortly.",
  because the wait can be 3 s.
