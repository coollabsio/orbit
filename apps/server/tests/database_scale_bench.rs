//! Phase 2 gate of `docs/specs/2026-11-24-database-rows-at-scale-design.md` (section 5.5): the SQL
//! engine at `BENCH_ROWS` rows (default 1,000,000) and 20 properties. Each step prints its median,
//! p95, range and work count; a gate step also prints its limit.
//!
//! Run it only through `scripts/scale-bench <rows> [sqlite|postgres]`: it sets memory, CPU and disk
//! limits (an unlimited 1,000,000-row run froze the dev machine twice).
//! (add `ORBIT_TEST_POSTGRES_URL=…` for Postgres, `BENCH_RUNS=…` for more than 3 runs a step).

use crate::database_fixture;

use std::time::{Duration, Instant};

use database_fixture::{Fixture, id_of, option_id, property};
use orbit_platform::{Id, TimestampMillis};
use orbit_server::repositories::databases::DatabaseRepository;
use serde_json::{Value, json};
use sqlx::pool::PoolConnection;
use sqlx::{Any, AnyConnection};

/// Rows of the relation's target database: the rollups need targets, not a million of them.
const TARGET_ROWS: usize = 10_000;
/// Bind parameters per `INSERT`. SQLite finds each parameter's name by a scan of the list, so
/// a statement costs the square of its parameters: 30,000 seeded 3,400 values a second.
const BINDS: usize = 600;

fn env_number(name: &str, default: usize) -> usize {
    std::env::var(name)
        .ok()
        .and_then(|raw| raw.parse().ok())
        .unwrap_or(default)
}

fn runs() -> usize {
    env_number("BENCH_RUNS", 3)
}

fn ms(started: Instant) -> f64 {
    started.elapsed().as_secs_f64() * 1000.0
}

/// Median and p95 (nearest rank: with 3 runs, the slowest) of `times`.
fn stats(mut times: Vec<f64>) -> (f64, f64, String) {
    times.sort_by(f64::total_cmp);
    let median = times[times.len() / 2];
    let p95 = times[(times.len() * 95).div_ceil(100) - 1];
    let text = format!(
        "median {median:.0} ms, p95 {p95:.0} ms (range {:.0}..{:.0}, {} runs)",
        times[0],
        times[times.len() - 1],
        times.len()
    );
    (median, p95, text)
}

fn gate(label: &str, value: f64, limit: f64) {
    let verdict = if value <= limit { "PASS" } else { "FAIL" };
    println!("GATE {label}: {value:.0} ms, limit {limit:.0} ms: {verdict}");
}

fn status_kb(field: &str) -> u64 {
    let status = std::fs::read_to_string("/proc/self/status").unwrap();
    status
        .lines()
        .find_map(|line| line.strip_prefix(field))
        .and_then(|rest| rest.trim().trim_end_matches("kB").trim().parse().ok())
        .unwrap()
}

/// Peak resident memory of the process while `work` runs, and how much above the start it went,
/// in MB: resets the high-water mark first.
async fn peak_mb<T>(work: impl Future<Output = T>) -> (T, String) {
    std::fs::write("/proc/self/clear_refs", "5").unwrap();
    let before = status_kb("VmRSS:");
    let out = work.await;
    let peak = status_kb("VmHWM:");
    let text = format!(
        "RSS {:.0} MB at the start, peak {:.0} MB (+{:.0} MB)",
        before as f64 / 1024.0,
        peak as f64 / 1024.0,
        peak.saturating_sub(before) as f64 / 1024.0
    );
    (out, text)
}

/// `GET databases/{id}`: the properties and views, without rows.
async fn schema(fixture: &Fixture, id: &str) -> Value {
    fixture.ok("GET", &format!("databases/{id}"), None).await
}

/// The ids of the database's live rows in manual order, read from the table.
async fn row_order(fixture: &Fixture, id: &str) -> Vec<String> {
    sqlx::query_scalar(
        "SELECT id FROM pages WHERE parent_id = $1 AND deleted_at IS NULL \
         AND NOT EXISTS (SELECT 1 FROM database_templates WHERE page_id = pages.id) \
         ORDER BY position, id",
    )
    .bind(id)
    .fetch_all(fixture.database.pool())
    .await
    .unwrap()
}

/// Multi-row `INSERT`s of `records`, built a statement at a time.
async fn insert(
    connection: &mut AnyConnection,
    table: &str,
    columns: &[&str],
    records: impl Iterator<Item = Vec<Value>>,
) {
    let per_statement = BINDS / columns.len();
    let mut chunk = Vec::with_capacity(per_statement);
    for record in records {
        chunk.push(record);
        if chunk.len() == per_statement {
            flush(connection, table, columns, &chunk).await;
            chunk.clear();
        }
    }
    if !chunk.is_empty() {
        flush(connection, table, columns, &chunk).await;
    }
}

async fn flush(
    connection: &mut AnyConnection,
    table: &str,
    columns: &[&str],
    chunk: &[Vec<Value>],
) {
    let mut sql = format!("INSERT INTO {table} ({}) VALUES ", columns.join(", "));
    let mut n = 0;
    for (at, record) in chunk.iter().enumerate() {
        if at > 0 {
            sql.push_str(", ");
        }
        let marks: Vec<String> = record
            .iter()
            .map(|_| {
                n += 1;
                format!("${n}")
            })
            .collect();
        sql.push_str(&format!("({})", marks.join(", ")));
    }
    let mut query = sqlx::query(sqlx::AssertSqlSafe(sql));
    for record in chunk {
        for value in record {
            query = match value {
                Value::Number(number) => query.bind(number.as_i64().unwrap()),
                Value::String(text) => query.bind(text.clone()),
                other => query.bind(other.to_string()),
            };
        }
    }
    query.execute(connection).await.unwrap();
}

/// Writes the rows on one connection. On SQLite it gets a page cache of 256 MB (the default
/// 2 MB reads most pages of the growing indexes from the OS again), and is closed at the end, so
/// no server connection keeps that cache.
struct Seeder<'a> {
    fixture: &'a Fixture,
    teamspace: String,
    now: i64,
    connection: PoolConnection<Any>,
}

impl Seeder<'_> {
    async fn new<'b>(fixture: &'b Fixture, db: &str) -> Seeder<'b> {
        let teamspace = fixture
            .database
            .scalar(&format!("SELECT teamspace_id FROM pages WHERE id = '{db}'"))
            .await
            .unwrap();
        let mut connection = fixture.database.pool().acquire().await.unwrap();
        if !orbit_platform::testing_postgres() {
            sqlx::raw_sql("PRAGMA cache_size = -262144")
                .execute(&mut *connection)
                .await
                .unwrap();
        }
        Seeder {
            fixture,
            teamspace,
            now: TimestampMillis::now().as_millis(),
            connection,
        }
    }

    async fn finish(self) {
        self.connection.close().await.unwrap();
    }

    async fn rows(&mut self, db: &str, count: usize) -> Vec<String> {
        let ids: Vec<String> = (0..count).map(|_| Id::new_v7().to_string()).collect();
        let owner = self.fixture.owner_id.to_string();
        let records = ids.iter().enumerate().map(|(at, id)| {
            vec![
                json!(id),
                json!(self.fixture.workspace_id),
                json!(db),
                json!(self.teamspace),
                json!(format!("Row {at} {}", WORDS[at % WORDS.len()])),
                // Gaps of `POSITION_GAP`, as the `docs.row_positions` job leaves old rows.
                json!(at as i64 * 65_536),
                json!(owner),
                json!(owner),
                json!(self.now),
                json!(self.now),
            ]
        });
        insert(
            &mut self.connection,
            "pages",
            &[
                "id",
                "workspace_id",
                "parent_id",
                "teamspace_id",
                "title",
                "position",
                "creator_id",
                "updated_by",
                "created_at",
                "updated_at",
            ],
            records,
        )
        .await;
        ids
    }

    /// The stored values of `rows`, without keys (as values written before keys), a row at a
    /// time: each column is a property and the JSON text of its value at a row index, or `None`.
    /// In row order, each index grows at a few points; in property order, the primary key
    /// `(page_id, property_id)` takes inserts all over and SQLite seeds 10 times slower.
    async fn values(&mut self, rows: &[String], columns: &[Column<'_>]) {
        let (fixture, now) = (self.fixture, self.now);
        let owner = fixture.owner_id.to_string();
        let records = rows.iter().enumerate().flat_map(|(at, row)| {
            let owner = &owner;
            columns.iter().filter_map(move |(property, value)| {
                value(at).map(|json| {
                    vec![
                        json!(row),
                        json!(property),
                        json!(fixture.workspace_id),
                        Value::String(json),
                        json!(owner),
                        json!(now),
                    ]
                })
            })
        });
        insert(
            &mut self.connection,
            "page_property_values",
            &[
                "page_id",
                "property_id",
                "workspace_id",
                "value_json",
                "updated_by",
                "updated_at",
            ],
            records,
        )
        .await;
    }

    async fn links(&mut self, rows: &[String], property: &str, targets: &[String]) {
        let (fixture, now) = (self.fixture, self.now);
        let records = rows.iter().enumerate().flat_map(|(at, row)| {
            (0..(at % 3) + 1).map(move |k| {
                vec![
                    json!(property),
                    json!(row),
                    json!(targets[(at * 7 + k * 13) % targets.len()]),
                    json!(fixture.workspace_id),
                    json!(k as i64),
                    json!(now),
                ]
            })
        });
        insert(
            &mut self.connection,
            "page_relations",
            &[
                "property_id",
                "page_id",
                "related_page_id",
                "workspace_id",
                "position",
                "created_at",
            ],
            records,
        )
        .await;
    }
}

/// A property and the JSON text of its value at a row index.
type Column<'a> = (String, Box<dyn Fn(usize) -> Option<String> + 'a>);

const WORDS: [&str; 10] = [
    "alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel", "india", "juliet",
];

fn options(prefix: &str, count: usize) -> Value {
    json!({"options": (0..count).map(|i| json!({"name": format!("{prefix}{i}")})).collect::<Vec<_>>()})
}

struct Seeded {
    main: String,
    text: String,
}

/// `count` rows with 20 properties: 5 texts, 3 numbers, 2 selects, a multi-select, 2 dates, a
/// checkbox, a URL, a relation, 2 rollups over it and 5 formulas.
async fn seed(fixture: &Fixture, count: usize) -> Seeded {
    let target = fixture.create_database("Target").await;
    let amount = fixture.property_id(&target, "Amount", "number", None).await;
    let main = fixture.create_database("Main").await;
    let mut texts = Vec::new();
    for n in 0..5 {
        texts.push(
            fixture
                .property_id(&main, &format!("T{n}"), "text", None)
                .await,
        );
    }
    let mut numbers = Vec::new();
    for n in 0..3 {
        numbers.push(
            fixture
                .property_id(&main, &format!("N{n}"), "number", None)
                .await,
        );
    }
    let mut selects = Vec::new();
    for n in 0..2 {
        let config = options(&format!("s{n}-"), 12);
        fixture
            .property_id(&main, &format!("S{n}"), "select", Some(config))
            .await;
        let detail = schema(fixture, &main).await;
        let select = property(&detail, &format!("S{n}"));
        let ids: Vec<String> = (0..12)
            .map(|i| option_id(select, &format!("s{n}-{i}")))
            .collect();
        selects.push((id_of(select).to_owned(), ids));
    }
    fixture
        .property_id(&main, "M", "multi_select", Some(options("m", 20)))
        .await;
    let detail = schema(fixture, &main).await;
    let multi = property(&detail, "M");
    let multi_ids: Vec<String> = (0..20)
        .map(|i| option_id(multi, &format!("m{i}")))
        .collect();
    let multi = id_of(multi).to_owned();
    let mut dates = Vec::new();
    for n in 0..2 {
        dates.push(
            fixture
                .property_id(&main, &format!("D{n}"), "date", None)
                .await,
        );
    }
    let check = fixture.property_id(&main, "Done", "checkbox", None).await;
    let url = fixture.property_id(&main, "Link", "url", None).await;
    let relation = fixture
        .property_id(
            &main,
            "Orders",
            "relation",
            Some(json!({"database_id": target, "limit": "none", "two_way": false})),
        )
        .await;
    for (name, function) in [("Total", "sum"), ("Count", "count_all")] {
        fixture
            .property_id(
                &main,
                name,
                "rollup",
                Some(json!({"relation_property_id": relation, "target_property_id": amount, "function": function})),
            )
            .await;
    }
    for (name, expression) in [
        ("F0", "prop(\"N0\") * prop(\"N1\")"),
        ("F1", "if(prop(\"F0\") > 500, \"big\", \"small\")"),
        ("F2", "prop(\"Total\") + prop(\"N2\")"),
        ("F3", "format(prop(\"N0\"))"),
        ("F4", "if(prop(\"Done\"), 1, 0) + prop(\"Count\")"),
    ] {
        fixture
            .property_id(
                &main,
                name,
                "formula",
                Some(json!({"expression": expression})),
            )
            .await;
    }

    let mut seeder = Seeder::new(fixture, &main).await;
    let started = Instant::now();
    let target_rows = seeder.rows(&target, count.min(TARGET_ROWS)).await;
    let amounts: Column = (amount, Box::new(|at| Some(((at * 37) % 1000).to_string())));
    seeder.values(&target_rows, &[amounts]).await;
    let rows = seeder.rows(&main, count).await;
    let mut columns: Vec<Column> = Vec::new();
    for (n, text) in texts.iter().enumerate() {
        columns.push((
            text.clone(),
            Box::new(move |at| {
                (at % 7 != n).then(|| {
                    json!(format!(
                        "{} {} {}",
                        WORDS[(at + n) % 10],
                        WORDS[(at * 3 + n) % 10],
                        at
                    ))
                    .to_string()
                })
            }),
        ));
    }
    for (n, number) in numbers.iter().enumerate() {
        columns.push((
            number.clone(),
            Box::new(move |at| Some(((at * (n + 3)) % 997).to_string())),
        ));
    }
    for (property, ids) in &selects {
        columns.push((
            property.clone(),
            Box::new(move |at| Some(json!(ids[(at * 5) % ids.len()]).to_string())),
        ));
    }
    let multi_ids = &multi_ids;
    columns.push((
        multi.clone(),
        Box::new(move |at| Some(json!([multi_ids[at % 20], multi_ids[(at + 7) % 20]]).to_string())),
    ));
    for (n, date) in dates.iter().enumerate() {
        columns.push((
            date.clone(),
            Box::new(move |at| {
                Some(json!({"start": format!("2026-{:02}-{:02}", (at + n) % 12 + 1, at % 28 + 1), "end": null}).to_string())
            }),
        ));
    }
    columns.push((
        check.clone(),
        Box::new(|at| (at % 2 == 0).then(|| "true".to_owned())),
    ));
    columns.push((
        url.clone(),
        Box::new(|at| Some(json!(format!("https://example.com/{at}")).to_string())),
    ));
    seeder.values(&rows, &columns).await;
    seeder.links(&rows, &relation, &target_rows).await;
    seeder.finish().await;
    let values = fixture
        .count(
            "SELECT CAST(COUNT(*) AS BIGINT) FROM page_property_values WHERE workspace_id = $1",
            &fixture.workspace_id,
        )
        .await;
    println!(
        "seeded {count} rows x 20 properties ({values} values, +{} target rows) in {:.1} s",
        target_rows.len(),
        started.elapsed().as_secs_f64()
    );
    Seeded {
        main,
        text: texts[0].clone(),
    }
}

/// The `docs.cell_keys` and `docs.computed_values` jobs over the seeded rows, as the server runs
/// them after an upgrade: every value and title without keys, every formula and rollup unstored.
async fn fill_jobs(fixture: &Fixture, repository: &DatabaseRepository, database: Id, main: &str) {
    assert!(!repository.cell_keys_ready(database).await.unwrap());
    let ((), memory) = peak_mb(async {
        let started = Instant::now();
        let (mut batches, mut keyed, mut slowest) = (0, 0, 0.0_f64);
        loop {
            let batch = Instant::now();
            let count = repository.fill_cell_keys().await.unwrap();
            if count == 0 {
                break;
            }
            slowest = slowest.max(ms(batch));
            (batches, keyed) = (batches + 1, keyed + count);
        }
        let seconds = started.elapsed().as_secs_f64();
        assert!(repository.cell_keys_ready(database).await.unwrap());
        println!(
            "docs.cell_keys: {keyed} values and titles in {batches} transactions, {seconds:.1} s \
             ({:.0} a second), slowest transaction {slowest:.0} ms",
            keyed as f64 / seconds
        );
    })
    .await;
    println!("  {memory}");
    let (run, memory) = peak_mb(async {
        let started = Instant::now();
        let run = repository
            .run_computed_values_job(&json!({}))
            .await
            .unwrap();
        (run, started.elapsed().as_secs_f64())
    })
    .await;
    let (run, seconds) = run;
    let formula = id_of(property(&schema(fixture, main).await, "F2")).to_owned();
    assert!(
        repository
            .computed_usable(database, formula.parse().unwrap())
            .await
            .unwrap(),
        "the formulas are stored"
    );
    println!(
        "docs.computed_values: {} values in {} transactions, {seconds:.1} s ({:.0} a second), \
         slowest transaction {:.0} ms\n  {memory}",
        run.stored,
        run.transactions,
        run.stored as f64 / seconds,
        run.slowest_ms
    );
}

/// The hourly `database.statistics` job (SQLite only): its run, then each table's `ANALYZE` on
/// its own (the job runs one `ANALYZE` statement a table, each holding the write lock), then a
/// row write that starts during the `ANALYZE` of `page_property_values`.
async fn statistics(fixture: &Fixture, main: &str, row: &str, n0: &str) {
    if orbit_platform::testing_postgres() {
        // `refresh_statistics` does nothing on Postgres; autovacuum analyzes. Run it once, as
        // autovacuum would have by now.
        let started = Instant::now();
        fixture.database.execute("ANALYZE").await.unwrap();
        println!("postgres ANALYZE (all tables): {:.0} ms", ms(started));
        return;
    }
    let started = Instant::now();
    let analyzed = fixture.database.refresh_statistics().await.unwrap();
    println!(
        "database.statistics job: ANALYZE of {} tables in {:.0} ms",
        analyzed.len(),
        ms(started)
    );
    let mut tables = Vec::new();
    for table in &analyzed {
        let started = Instant::now();
        fixture
            .database
            .execute(&format!("ANALYZE \"{table}\""))
            .await
            .unwrap();
        tables.push((ms(started), table.clone()));
    }
    tables.sort_by(|a, b| b.0.total_cmp(&a.0));
    for (time, table) in tables.iter().take(6) {
        let rows: i64 = fixture
            .database
            .scalar(&format!("SELECT CAST(COUNT(*) AS BIGINT) FROM \"{table}\""))
            .await
            .unwrap();
        println!("  ANALYZE {table} ({rows} rows): {time:.0} ms");
    }
    let pool = fixture.database.pool().clone();
    let analyze = tokio::spawn(async move {
        let started = Instant::now();
        sqlx::raw_sql("ANALYZE page_property_values")
            .execute(&pool)
            .await
            .unwrap();
        ms(started)
    });
    tokio::time::sleep(Duration::from_millis(100)).await;
    let started = Instant::now();
    let (status, body) = fixture
        .call(
            "PATCH",
            &format!("databases/{main}/rows/{row}/values"),
            Some(json!({ n0: 7 })),
        )
        .await;
    let write = ms(started);
    let analyze = analyze.await.unwrap();
    println!(
        "  a row write 100 ms into ANALYZE page_property_values ({analyze:.0} ms): {status} after \
         {write:.0} ms{}",
        if status.is_success() {
            String::new()
        } else {
            format!(" {body}")
        }
    );
    // Each connection plans with the statistics it read when it opened.
    let pool = fixture.database.pool();
    let mut held = Vec::new();
    for _ in 0..pool.options().get_max_connections() {
        held.push(pool.acquire().await.unwrap());
    }
    for connection in held {
        connection.close().await.unwrap();
    }
}

/// `POST …/query` of the gate's views on the SQL engine (the memory engine refuses a database of
/// this size): table with 2 sorts and 3 filters, its next page, board counts and a sum footer.
async fn gate_queries(fixture: &Fixture, main: &str) {
    let detail = schema(fixture, main).await;
    let id = |name| id_of(property(&detail, name)).to_owned();
    let (n0, n1, s0, done, d0) = (id("N0"), id("N1"), id("S0"), id("Done"), id("D0"));
    drop(detail);
    let filter = json!({"op": "and", "children": [
        {"property_id": n0, "operator": ">=", "value": 100},
        {"property_id": done, "operator": "is", "value": true},
        {"property_id": d0, "operator": "on_or_after", "value": "2026-03-01"},
    ]});
    let sorts = json!([{"property_id": n1, "direction": "desc"},
                       {"property_id": s0, "direction": "asc"}]);
    let view = async |name, kind, config: Value| {
        id_of(&fixture.add_view(main, name, kind, Some(config)).await).to_owned()
    };
    let table = view(
        "Bench table",
        "table",
        json!({"filter": filter, "sorts": sorts}),
    )
    .await;
    let board = view(
        "Bench board",
        "board",
        json!({"filter": filter, "group_by": s0}),
    )
    .await;
    let footer = view(
        "Bench footer",
        "table",
        json!({"filter": filter, "calculations": {&n0: "sum"}}),
    )
    .await;
    let tz = "Europe/Budapest";
    let post = async |body: &Value| {
        let (status, page) = fixture
            .call(
                "POST",
                &format!("databases/{main}/query"),
                Some(body.clone()),
            )
            .await;
        assert!(status.is_success(), "{status} {page}");
        page
    };
    // Page sizes of the web client: `PAGE_ROWS` for a table, `PAGE` for a board column.
    let first = json!({"view_id": table, "tz": tz, "limit": 100});
    let first_page = post(&first).await;
    let mut next = first.clone();
    next["cursor"] = first_page["next_cursor"].clone();
    assert!(next["cursor"].is_string(), "the first page has a next page");
    let cases = [
        ("first page, 2 sorts + 3 filters", first, 200.0),
        ("next page (keyset)", next, 100.0),
        (
            "board group counts",
            json!({"view_id": board, "tz": tz, "limit": 50}),
            500.0,
        ),
        (
            "footer sum",
            json!({"view_id": footer, "tz": tz, "limit": 100}),
            500.0,
        ),
    ];
    for (label, body, limit) in &cases {
        let mut page = post(body).await;
        let mut times = Vec::new();
        for _ in 0..runs() {
            let started = Instant::now();
            page = post(body).await;
            times.push(ms(started));
        }
        let total = page["total"].as_u64().unwrap();
        let rows = page["rows"].as_array().unwrap();
        assert!(total > 0, "{label}: rows matched");
        if let Some(groups) = page["groups"].as_array() {
            let counted: u64 = groups.iter().map(|g| g["count"].as_u64().unwrap()).sum();
            assert_eq!(counted, total, "{label}: every matching row is in a column");
            println!("  {} columns", groups.len());
        } else {
            let limit = body["limit"].as_u64().unwrap() as usize;
            assert_eq!(
                rows.len(),
                (total as usize).min(limit),
                "{label}: a full page"
            );
        }
        if body.get("cursor").is_some() {
            let first: Vec<&Value> = first_page["rows"]
                .as_array()
                .unwrap()
                .iter()
                .map(|r| &r["id"])
                .collect();
            assert!(
                rows.iter().all(|row| !first.contains(&&row["id"])),
                "{label}: new rows"
            );
        }
        if *label == "footer sum" {
            let sum = page["calculations"][&n0]["raw"].as_f64();
            assert!(
                sum.is_some_and(|sum| sum > 0.0),
                "{label}: {}",
                page["calculations"]
            );
            println!("  sum {}", sum.unwrap());
        }
        let (_, p95, text) = stats(times);
        println!(
            "view query: {label} (total {total}, {} rows): {text}",
            rows.len()
        );
        gate(label, p95, *limit);
    }
}

/// Row writes through the API: a value edit (keys and the row's own formulas in the same
/// transaction), a new row at the top, a move.
async fn row_writes(fixture: &Fixture, main: &str, count: usize) {
    let detail = schema(fixture, main).await;
    let (n0, n1, f0) = (
        id_of(property(&detail, "N0")).to_owned(),
        id_of(property(&detail, "N1")).to_owned(),
        id_of(property(&detail, "F0")).to_owned(),
    );
    drop(detail);
    let rows = row_order(fixture, main).await;
    let middle = rows[rows.len() / 2].clone();
    let mut times = Vec::new();
    for run in 0..runs() {
        let started = Instant::now();
        fixture
            .ok(
                "PATCH",
                &format!("databases/{main}/rows/{middle}/values"),
                Some(json!({ &n0: 1000 + run })),
            )
            .await;
        times.push(ms(started));
    }
    let stored = |property: String| {
        let middle = middle.clone();
        async move {
            let raw: String = sqlx::query_scalar(
                "SELECT value_json FROM page_computed_values WHERE page_id = $1 AND property_id = $2",
            )
            .bind(&middle)
            .bind(&property)
            .fetch_one(fixture.database.pool())
            .await
            .unwrap();
            raw.parse::<f64>().unwrap()
        }
    };
    let n1_value: String = sqlx::query_scalar(
        "SELECT value_json FROM page_property_values WHERE page_id = $1 AND property_id = $2",
    )
    .bind(&middle)
    .bind(&n1)
    .fetch_one(fixture.database.pool())
    .await
    .unwrap();
    let expected = (1000 + runs() - 1) as f64 * n1_value.parse::<f64>().unwrap();
    assert_eq!(stored(f0).await, expected, "the edit stored F0 = N0 * N1");
    let (_, p95, text) = stats(times);
    println!("edit a number of a row (writes its keys and own formulas): {text}");
    gate("row write: edit a value", p95, 50.0);

    // The database is full (see `lower_row_cap` below `seed`): room for the new rows.
    let mut times = Vec::new();
    for row in &rows[rows.len() - runs()..] {
        let started = Instant::now();
        fixture
            .ok(
                "POST",
                &format!("databases/{main}/rows/trash"),
                Some(json!({"row_ids": [row]})),
            )
            .await;
        times.push(ms(started));
    }
    println!("trash a row: {}", stats(times).2);
    let mut times = Vec::new();
    let mut created = String::new();
    for run in 0..runs() {
        let started = Instant::now();
        let (status, body) = fixture
            .call(
                "POST",
                &format!("databases/{main}/rows"),
                Some(json!({"title": format!("Top {run}"), "after_row_id": null})),
            )
            .await;
        times.push(ms(started));
        assert!(status.is_success(), "{status} {body}");
        created = body["id"].as_str().unwrap().to_owned();
    }
    let (_, p95, text) = stats(times);
    println!("create a row at the top: {text}");
    gate("row write: create a row", p95, 50.0);
    let order = row_order(fixture, main).await;
    assert_eq!(order[0], created, "the new row comes first");
    let (status, body) = fixture
        .call("POST", &format!("databases/{main}/rows"), Some(json!({})))
        .await;
    assert_eq!(body["code"], "database_row_limit", "{status} past the cap");
    println!("a row past the cap of {count}: {status} database_row_limit");
    let mut times = Vec::new();
    for run in 0..runs() {
        let moving = order[order.len() - 1 - run].clone();
        let started = Instant::now();
        fixture
            .ok(
                "POST",
                &format!("databases/{main}/rows/{moving}/move"),
                Some(json!({"after_row_id": middle})),
            )
            .await;
        times.push(ms(started));
    }
    let moved = row_order(fixture, main).await;
    let at = moved.iter().position(|id| *id == middle).unwrap();
    assert_eq!(
        moved[at + 1],
        order[order.len() - runs()],
        "the last move follows the middle row"
    );
    let (_, p95, text) = stats(times);
    println!("move a row to the middle: {text}");
    gate("row write: move a row", p95, 50.0);
}

#[tokio::test]
#[ignore = "a benchmark; run it with --release --ignored --nocapture"]
async fn sql_engine_at_scale() {
    let count = env_number("BENCH_ROWS", 1_000_000);
    let fixture = Fixture::new().await;
    let backend = if orbit_platform::testing_postgres() {
        "postgres"
    } else {
        "sqlite"
    };
    println!(
        "backend {backend}, {count} rows, {} runs a step, load average {}",
        runs(),
        std::fs::read_to_string("/proc/loadavg").unwrap().trim()
    );
    let s = seed(&fixture, count).await;
    // Full at any `BENCH_ROWS`, so the row writes run at the cap, as at `MAX_ROWS`.
    fixture.lower_row_cap(&s.main, count as i64);
    let repository = DatabaseRepository::new((*fixture.database).clone());
    let database: Id = s.main.parse().unwrap();
    fill_jobs(&fixture, &repository, database, &s.main).await;
    let detail = schema(&fixture, &s.main).await;
    assert_eq!(detail["database"]["row_count"], count, "every row is live");
    let n0 = id_of(property(&detail, "N0")).to_owned();
    drop(detail);
    let rows = row_order(&fixture, &s.main).await;
    statistics(&fixture, &s.main, &rows[rows.len() / 3], &n0).await;
    drop(rows);
    println!(
        "load average before the queries {}",
        std::fs::read_to_string("/proc/loadavg").unwrap().trim()
    );

    let ((), memory) = peak_mb(async {
        let path = format!("databases/{}", s.main);
        let mut times = Vec::new();
        for _ in 0..runs() {
            let started = Instant::now();
            fixture.ok("GET", &path, None).await;
            times.push(ms(started));
        }
        println!("GET the database (counts its rows): {}", stats(times).2);
        gate_queries(&fixture, &s.main).await;
        row_writes(&fixture, &s.main, count).await;
    })
    .await;
    println!("queries and row writes: {memory}");

    let started = Instant::now();
    let (status, body) = fixture
        .call(
            "DELETE",
            &format!("databases/{}/properties/{}", s.main, s.text),
            None,
        )
        .await;
    assert!(status.is_success(), "{status} {body}");
    println!("delete a text property: {:.0} ms", ms(started));
}
