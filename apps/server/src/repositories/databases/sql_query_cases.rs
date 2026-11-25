//! Runs the shared cases of `packages/database/cases/` through the SQL engine: each fixture's
//! properties and rows go into a fresh test database (values through `cells.rs`, so the keys
//! are real), and every case the planner compiles must return its `expected_ids`, in one page
//! and in pages of two. A case the planner keeps on the memory engine is listed, never skipped
//! in silence.

use orbit_platform::{Database, Id, TestDatabase, TimestampMillis};
use serde_json::Value;

use super::super::cells::{self, CellKey, NewCell, keys_ready};
use super::super::planner::{Plan, PlanInput, facts_needed, plan};
use super::super::query::cases::{Fixture, load};
use super::super::{
    FilterGroup, PropertyKind, ViewConfig, insert_property, is_computed, parse_value,
};
use super::{SqlKey, facts, sql_page};

/// Users, a workspace, the database page, its properties, rows and stored values.
pub(in crate::repositories::databases) async fn seed(
    database: &Database,
    fixture: &Fixture,
) -> (Id, Id) {
    let (workspace, database_id) = (Id::new_v7(), Id::new_v7());
    let actor = fixture.ctx.user_id;
    let mut users: Vec<Id> = fixture.ctx.members.keys().copied().collect();
    users.push(actor);
    users.extend(
        fixture
            .rows
            .iter()
            .flat_map(|row| [row.created_by, row.updated_by]),
    );
    users.sort();
    users.dedup();
    let mut tx = database.workspace_transaction(workspace).await.unwrap();
    for user in &users {
        sqlx::query(
            "INSERT INTO users (id, email, normalized_email, display_name, password_hash, \
             created_at, updated_at) VALUES ($1, $2, $2, $3, 'x', 0, 0)",
        )
        .bind(user.to_string())
        .bind(format!("{user}@cases.test"))
        .bind(fixture.ctx.members.get(user).cloned().unwrap_or_default())
        .execute(&mut *tx)
        .await
        .unwrap();
    }
    let owner = Id::new_v7().to_string();
    sqlx::query(
        "INSERT INTO workspaces (id, name, owner_membership_id, created_at, updated_at) \
         VALUES ($1, 'Cases', $2, 0, 0)",
    )
    .bind(workspace.to_string())
    .bind(&owner)
    .execute(&mut *tx)
    .await
    .unwrap();
    sqlx::query(
        "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) \
         VALUES ($1, $2, $3, 'owner', 0, 0)",
    )
    .bind(&owner)
    .bind(workspace.to_string())
    .bind(actor.to_string())
    .execute(&mut *tx)
    .await
    .unwrap();
    let page = |id: Id, parent: Option<Id>, title: &str, kind: &str, position: i64| {
        (id, parent, title.to_owned(), kind.to_owned(), position)
    };
    let mut pages = vec![(
        page(database_id, None, "Cases", "database", 0),
        actor,
        actor,
        0,
        0,
    )];
    for row in &fixture.rows {
        pages.push((
            page(row.id, Some(database_id), &row.title, "page", row.position),
            row.created_by,
            row.updated_by,
            row.created_at.as_millis(),
            row.updated_at.as_millis(),
        ));
    }
    for ((id, parent, title, kind, position), creator, editor, created, updated) in pages {
        sqlx::query(
            "INSERT INTO pages (id, workspace_id, parent_id, title, kind, position, creator_id, \
             updated_by, created_at, updated_at, owner_id) \
             VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)",
        )
        .bind(id.to_string())
        .bind(workspace.to_string())
        .bind(parent.map(|parent| parent.to_string()))
        .bind(title)
        .bind(kind)
        .bind(position)
        .bind(creator.to_string())
        .bind(editor.to_string())
        .bind(created)
        .bind(updated)
        .bind(actor.to_string())
        .execute(&mut *tx)
        .await
        .unwrap();
    }
    for property in &fixture.properties {
        insert_property(
            &mut tx,
            workspace,
            database_id,
            property,
            TimestampMillis::from_millis(0),
        )
        .await
        .unwrap();
    }
    let mut values = Vec::new();
    for row in &fixture.rows {
        for (property_id, raw) in &row.values {
            let property = fixture
                .properties
                .iter()
                .find(|property| property.id.to_string() == *property_id)
                .unwrap();
            if is_computed(&property.kind) || !stored(&property.kind) {
                continue;
            }
            match parse_value(&property.kind, raw) {
                Ok(Some(value)) => {
                    values.push(NewCell::of(row.id.to_string(), property.id, &value))
                }
                Ok(None) => {}
                // A value that no longer parses (a deleted option) is stored without keys, as
                // the job `docs.cell_keys` leaves it.
                Err(()) => values.push(NewCell {
                    page_id: row.id.to_string(),
                    property_id: property.id.to_string(),
                    value_json: raw.to_string(),
                    key: CellKey::None,
                }),
            }
        }
    }
    cells::insert_many(
        &mut tx,
        workspace,
        &values,
        actor,
        TimestampMillis::from_millis(0),
    )
    .await
    .unwrap();
    tx.commit().await.unwrap();
    (workspace, database_id)
}

/// Kinds that keep a value in `page_property_values`.
fn stored(kind: &PropertyKind) -> bool {
    !matches!(
        kind,
        PropertyKind::Title
            | PropertyKind::CreatedTime
            | PropertyKind::CreatedBy
            | PropertyKind::LastEditedTime
            | PropertyKind::LastEditedBy
            | PropertyKind::Button(_)
    )
}

/// Every case of `name` with the config `config_of` gives it: the failures, and the cases the
/// planner keeps on the memory engine (with the term that blocked SQL).
async fn run(name: &str, config_of: impl Fn(&Value) -> ViewConfig) -> (Vec<String>, Vec<String>) {
    let fixture = load(name);
    let database = TestDatabase::new().await.unwrap();
    let (workspace, database_id) = seed(&database, &fixture).await;
    let (mut failures, mut memory) = (Vec::new(), Vec::new());
    for case in &fixture.cases {
        let case_name = case["name"].as_str().unwrap();
        let config = config_of(case);
        let expected: Vec<String> = serde_json::from_value(case["expected_ids"].clone()).unwrap();
        let mut tx = database.transaction().await.unwrap();
        let ready = keys_ready(&mut tx, database_id).await.unwrap();
        assert!(ready, "every seeded value has keys");
        let needed = facts_needed(&config, &fixture.properties);
        let facts = facts(&mut tx, database.backend(), &needed).await.unwrap();
        let plan = plan(&PlanInput {
            config: &config,
            properties: &fixture.properties,
            ctx: &fixture.ctx,
            keys_ready: ready,
            facts: &facts,
            search: false,
            board: false,
            window: false,
            timeline: false,
            calculations: false,
        });
        let plan = match plan {
            Plan::Sql(plan) => plan,
            Plan::Memory(blocker) => {
                memory.push(format!("{case_name}: {blocker}"));
                continue;
            }
        };
        let page = |after: Option<SqlKey>, limit| {
            let (plan, database) = (&plan, &database);
            async move {
                let mut tx = database.transaction().await.unwrap();
                let page = sql_page(
                    &mut tx,
                    database.backend(),
                    workspace,
                    database_id,
                    plan,
                    after.as_ref(),
                    limit,
                )
                .await;
                tx.rollback().await.unwrap();
                page.unwrap_or_else(|error| panic!("{case_name}: {error:?}"))
            }
        };
        let whole = page(None, 200).await;
        let mut paged = Vec::new();
        let mut next = None;
        loop {
            let part = page(next, 2).await;
            assert_eq!(
                part.total, whole.total,
                "{case_name}: the total of every page"
            );
            paged.extend(part.ids);
            next = part.next;
            if next.is_none() {
                break;
            }
        }
        if whole.ids != expected || paged != expected || whole.total != expected.len() as u64 {
            failures.push(format!(
                "{case_name}: got {:?}, in pages of two {paged:?}, total {}",
                whole.ids, whole.total
            ));
        }
        tx.rollback().await.unwrap();
    }
    (failures, memory)
}

/// The cases on the memory engine, printed with their blocker; their number is pinned, so a
/// new case that leaves SQL is a decision, not an accident.
fn report(name: &str, memory: &[String], expected: usize) {
    println!("{name}: {} cases on the memory engine", memory.len());
    for line in memory {
        println!("  {line}");
    }
    assert_eq!(
        memory.len(),
        expected,
        "{name} cases on the memory engine: {memory:#?}"
    );
}

#[tokio::test]
async fn the_filter_cases_pass_on_the_sql_engine() {
    let (failures, memory) = run("filter", |case| ViewConfig {
        filter: serde_json::from_value(case["filter"].clone()).unwrap(),
        ..ViewConfig::default()
    })
    .await;
    assert!(failures.is_empty(), "{failures:#?}");
    // Relation titles (4), rollups (6) and formulas (2) are computed on read.
    report("filter", &memory, 12);
}

#[tokio::test]
async fn the_sort_cases_pass_on_the_sql_engine() {
    let (failures, memory) = run("sort", |case| ViewConfig {
        filter: FilterGroup::default(),
        sorts: serde_json::from_value(case["sorts"].clone()).unwrap(),
        ..ViewConfig::default()
    })
    .await;
    assert!(failures.is_empty(), "{failures:#?}");
    // Titles have no key (2); rollups (3) and formulas (1) are computed on read.
    report("sort", &memory, 6);
}

/// A small xorshift generator, so the differential test is the same on every run.
struct Random(u64);

impl Random {
    fn next(&mut self) -> u64 {
        self.0 ^= self.0 << 13;
        self.0 ^= self.0 >> 7;
        self.0 ^= self.0 << 17;
        self.0
    }

    fn below(&mut self, n: usize) -> usize {
        usize::try_from(self.next() % n as u64).unwrap()
    }

    fn pick<'a, T>(&mut self, items: &'a [T]) -> &'a T {
        &items[self.below(items.len())]
    }
}

const TEXTS: [&str; 18] = [
    "Item 2",
    "item 10",
    "ITEM 02",
    "École",
    "\u{212A}elvin",
    "\u{130}stanbul",
    "istanbul",
    "a\"b\\c",
    "line\nnext",
    "nul\u{0}byte",
    "rust and ts",
    "Rust review",
    "u0000 literal \\u0000",
    "zeta",
    "Zeta",
    "\u{1F600} smile",
    "x 123456789012345678901234567890",
    "x 123456789012345678901234567891",
];
const NEEDLES: [&str; 12] = [
    "item",
    "ITEM 2",
    "kelvin",
    "k",
    "i",
    "stanbul",
    "\"b\\",
    "e\nn",
    "rust",
    "u0000",
    "zeta",
    "\u{E9}cole",
];
const DATES: [&str; 14] = [
    "2026-03-28",
    "2026-03-29",
    "2026-03-30",
    "2026-03-28T23:00:00Z",
    "2026-03-28T22:59:59Z",
    "2026-03-29T00:30:00Z",
    "2026-10-24T22:00:00Z",
    "2026-10-24T21:59:00Z",
    "2026-10-25",
    "2026-10-25T23:00:00Z",
    "2026-10-26",
    "2026-10-25T22:30:00Z",
    "2027-01-01",
    "1999-12-31T23:30:00Z",
];
const RULE_DAYS: [&str; 10] = [
    "2026-03-29",
    "2026-03-30",
    "2026-10-25",
    "2026-10-26",
    "today",
    "yesterday",
    "one_week_ago",
    "one_month_from_now",
    "2026-10-24T22:30:00Z",
    "2000-01-01",
];

fn id(n: u32) -> Id {
    format!("00000000-0000-7000-8000-{n:012}").parse().unwrap()
}

/// Random rows over most property types, and a random filter and sort for each round, run on
/// both engines over the same stored rows: the SQL engine must return the memory engine's rows
/// in the same order, with the same total, in pages of three.
#[tokio::test]
async fn random_queries_match_the_memory_engine() {
    use std::collections::{BTreeMap, HashMap};

    use std::str::FromStr;

    use jiff::Timestamp;
    use jiff::tz::TimeZone;
    use serde_json::json;

    use super::super::query::{QueryContext, query_page};
    use super::super::rows::rows_in_tx;
    use super::super::{DatabaseRow, Property, ViewSort};

    let options = json!({"options": [
        {"id": "o1", "name": "One", "color": "default"},
        {"id": "o2", "name": "Two", "color": "default"},
        {"id": "o3", "name": "Three", "color": "default"}]});
    let statuses = json!({"options": [
        {"id": "s1", "name": "Later", "color": "default", "group": "todo"},
        {"id": "s2", "name": "Now", "color": "default", "group": "in_progress"},
        {"id": "s3", "name": "Done", "color": "default", "group": "done"}]});
    let kinds: [(&str, Value); 12] = [
        ("title", json!({})),
        ("text", json!({})),
        ("number", json!({"format": "number"})),
        ("select", options.clone()),
        ("status", statuses),
        ("multi_select", options),
        (
            "date",
            json!({"date_format": "short", "time_format": "24h"}),
        ),
        ("person", json!({})),
        ("checkbox", json!({})),
        ("url", json!({})),
        ("created_time", json!({})),
        ("created_by", json!({})),
    ];
    let properties: Vec<Property> = kinds
        .iter()
        .zip(0..)
        .map(|((kind, config), at)| {
            Property::from_stored(
                &id(200 + at).to_string(),
                format!("P{at}"),
                kind,
                &config.to_string(),
                i64::from(at),
            )
            .unwrap()
        })
        .collect();
    let people = [id(301), id(302), id(303), id(304)];
    let members: HashMap<Id, String> = [
        (people[0], "Ada".to_owned()),
        (people[1], "ada".to_owned()),
        (people[2], "Ann Lee".to_owned()),
        (people[3], String::new()),
    ]
    .into_iter()
    .collect();
    let mut random = Random(0x9e37_79b9_7f4a_7c15);
    let rows: Vec<DatabaseRow> = (0..40)
        .map(|n| {
            let mut values = BTreeMap::new();
            let mut put = |at: usize, value: Value| {
                values.insert(properties[at].id.to_string(), value);
            };
            // A NUL in a text key fails on Postgres (`cells.rs` stores it in `text_key`).
            let text = random.pick(&TEXTS[..16]);
            if random.below(4) > 0 && !(orbit_platform::testing_postgres() && text.contains('\0')) {
                put(1, json!(text));
            }
            if random.below(4) > 0 {
                put(
                    2,
                    json!(*random.pick(&[0.0, -0.0, 1.5, -2.0, 3.0, 10.0, 1e9])),
                );
            }
            if random.below(3) > 0 {
                put(3, json!(random.pick(&["o1", "o2", "o3"])));
            }
            if random.below(3) > 0 {
                put(4, json!(random.pick(&["s1", "s2", "s3"])));
            }
            let lists = [
                json!(["o2"]),
                json!(["o1", "o3"]),
                json!(["o3", "o1"]),
                json!(["o1"]),
            ];
            if random.below(3) > 0 {
                put(5, random.pick(&lists).clone());
            }
            if random.below(5) > 0 {
                let start = *random.pick(&DATES);
                let end = DATES
                    .iter()
                    .copied()
                    .find(|end| end.len() == start.len() && *end > start && random.below(3) == 0);
                put(6, json!({"start": start, "end": end}));
            }
            let teams = [
                json!([people[0].to_string()]),
                json!([people[1].to_string(), people[0].to_string()]),
                json!([people[2].to_string()]),
                json!([people[0].to_string(), people[2].to_string()]),
                json!([people[3].to_string()]),
                json!([people[3].to_string(), people[1].to_string()]),
            ];
            if random.below(3) > 0 {
                put(7, random.pick(&teams).clone());
            }
            if random.below(2) > 0 {
                put(8, json!(true));
            }
            if random.below(3) > 0 {
                put(
                    9,
                    json!(random.pick(&["https://a.test/2", "https://A.test/10", "http://b.test"])),
                );
            }
            let created = Timestamp::from_str(random.pick(&DATES[3..8]))
                .unwrap()
                .as_millisecond();
            DatabaseRow {
                id: id(1000 + n),
                // Postgres cannot hold a NUL in a title column.
                title: random.pick(&TEXTS).replace('\0', ""),
                icon: None,
                position: i64::try_from(random.below(5)).unwrap(),
                version: 1,
                created_at: TimestampMillis::from_millis(created),
                created_by: *random.pick(&people),
                updated_at: TimestampMillis::from_millis(created),
                updated_by: people[0],
                has_content: false,
                values,
                hidden_links: BTreeMap::new(),
                preview: None,
            }
        })
        .collect();
    let ctx = QueryContext {
        user_id: people[0],
        now: Timestamp::from_str("2026-10-25T21:30:00Z").unwrap(),
        time_zone: TimeZone::get("Europe/Budapest").unwrap(),
        members,
        related: HashMap::new(),
    };
    let fixture = Fixture {
        properties,
        rows,
        ctx,
        cases: Vec::new(),
    };
    let database = TestDatabase::new().await.unwrap();
    let (workspace, database_id) = seed(&database, &fixture).await;
    let mut tx = database.transaction().await.unwrap();
    let stored = rows_in_tx(&mut tx, database_id, None).await.unwrap();
    tx.rollback().await.unwrap();

    let operators: [&[&str]; 12] = [
        &[
            "equals",
            "not_equals",
            "contains",
            "not_contains",
            "starts_with",
            "ends_with",
            "is_empty",
        ],
        &[
            "equals",
            "not_equals",
            "contains",
            "not_contains",
            "starts_with",
            "ends_with",
            "is_empty",
        ],
        &["=", "!=", ">", "<", ">=", "<=", "is_empty", "is_not_empty"],
        &["is", "is_not", "is_empty", "is_not_empty"],
        &["is", "is_not", "is_empty"],
        &["contains", "not_contains", "is_empty", "is_not_empty"],
        &[
            "is",
            "before",
            "after",
            "on_or_before",
            "on_or_after",
            "is_empty",
        ],
        &["contains", "not_contains", "is_empty"],
        &["is"],
        &["contains", "starts_with", "ends_with", "is_not_empty"],
        &["is", "before", "after", "on_or_before", "on_or_after"],
        &["is", "is_not"],
    ];
    let rule = |random: &mut Random| {
        let at = random.below(12);
        let operator = *random.pick(operators[at]);
        let value = match at {
            0 | 1 | 9 => json!(random.pick(&NEEDLES)),
            2 => json!(*random.pick(&[0.0, 1.5, 3.0, -2.0])),
            3 => json!([random.pick(&["o1", "o2", "o3"])]),
            4 => json!([random.pick(&["s1", "s2"])]),
            5 => json!([random.pick(&["o1", "o3"])]),
            6 | 10 => json!(random.pick(&RULE_DAYS)),
            7 | 11 => json!([random.pick(&["me", &people[2].to_string()]).to_string()]),
            _ => json!(random.below(2) == 0),
        };
        json!({"property_id": fixture.properties[at].id, "operator": operator, "value": value})
    };
    let (mut checked, mut memory, mut failures) = (0, Vec::new(), Vec::new());
    for round in 0..400 {
        let rules: Vec<Value> = (0..random.below(3)).map(|_| rule(&mut random)).collect();
        let op = if random.below(2) == 0 { "and" } else { "or" };
        let filter: FilterGroup =
            serde_json::from_value(json!({"op": op, "children": rules})).unwrap();
        let sorts: Vec<ViewSort> = (0..1 + random.below(2))
            .map(|_| ViewSort {
                property_id: fixture.properties[random.below(12)].id,
                direction: if random.below(2) == 0 {
                    super::super::SortDirection::Asc
                } else {
                    super::super::SortDirection::Desc
                },
            })
            .collect();
        let config = ViewConfig {
            filter: filter.clone(),
            sorts: sorts.clone(),
            ..ViewConfig::default()
        };
        let mut tx = database.transaction().await.unwrap();
        let needed = facts_needed(&config, &fixture.properties);
        let facts = facts(&mut tx, database.backend(), &needed).await.unwrap();
        let plan = match plan(&PlanInput {
            config: &config,
            properties: &fixture.properties,
            ctx: &fixture.ctx,
            keys_ready: true,
            facts: &facts,
            search: false,
            board: false,
            window: false,
            timeline: false,
            calculations: false,
        }) {
            Plan::Sql(plan) => plan,
            Plan::Memory(blocker) => {
                memory.push(blocker.to_string());
                continue;
            }
        };
        let expected = query_page(
            stored.clone(),
            &fixture.properties,
            &filter,
            &sorts,
            &fixture.ctx,
            None,
            usize::MAX,
        );
        let expected: Vec<String> = expected.rows.iter().map(|row| row.id.to_string()).collect();
        let (mut got, mut next, mut totals) = (Vec::new(), None, Vec::new());
        loop {
            let page = sql_page(
                &mut tx,
                database.backend(),
                workspace,
                database_id,
                &plan,
                next.as_ref(),
                3,
            )
            .await
            .unwrap_or_else(|error| panic!("round {round}: {error:?} for {config:?}"));
            totals.push(page.total);
            got.extend(page.ids);
            next = page.next;
            if next.is_none() {
                break;
            }
        }
        tx.rollback().await.unwrap();
        checked += 1;
        if got != expected || totals.iter().any(|total| *total != expected.len() as u64) {
            failures.push(format!(
                "round {round}: filter {} sorts {} → sql {got:?} memory {expected:?}",
                serde_json::to_string(&filter).unwrap(),
                serde_json::to_string(&sorts).unwrap()
            ));
        }
    }
    println!(
        "{checked} random queries on the SQL engine, {} on memory",
        memory.len()
    );
    let mut reasons = memory.clone();
    reasons.sort();
    reasons.dedup();
    println!("memory blockers: {reasons:#?}");
    assert!(
        failures.is_empty(),
        "{} failures: {:#?}",
        failures.len(),
        &failures[..failures.len().min(8)]
    );
    assert!(checked > 250, "most random queries run on SQL: {checked}");
}
