//! Runs the shared cases of `packages/database/cases/` through the SQL engine: each fixture's
//! properties and rows go into a fresh test database (values through `cells.rs`, formula and
//! rollup results through `computed_store.rs`, so the keys are real), and every case the planner compiles must return its `expected_ids`, in one page
//! and in pages of two. A case the planner keeps on the memory engine is listed, never skipped
//! in silence.

use std::collections::HashMap;
use std::str::FromStr;

use orbit_platform::{Database, Id, TestDatabase, TimestampMillis};
use serde_json::{Value, json};
use sqlx::{Any, Transaction};

use super::super::calculate::CalculationResult;
use super::super::cells::{self, CellKey, NewCell, keys_ready};
use super::super::computed_deps::{Form, form};
use super::super::computed_store::{StoredValue, stored_value, write_values};
use super::super::planner::{Facts, Plan, PlanInput, SqlPlan, facts_needed, plan, stand_ins};
use super::super::query::Search;
use super::super::query::cases::{Fixture, load};
use super::super::search::search_text;
use super::super::view_query::board_counts;
use super::super::window::{DaySpan, Placement, Window};
use super::super::{
    BoardPick, Calculation, FilterGroup, Property, PropertyKind, ViewConfig, ViewType,
    insert_property, is_computed, parse_value,
};
use super::{SqlKey, SqlPage, SqlSummary, facts, sql_page, sql_summary};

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
             updated_by, created_at, updated_at, owner_id, title_key) \
             VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)",
        )
        .bind(id.to_string())
        .bind(workspace.to_string())
        .bind(parent.map(|parent| parent.to_string()))
        .bind(&title)
        .bind(kind)
        .bind(position)
        .bind(creator.to_string())
        .bind(editor.to_string())
        .bind(created)
        .bind(updated)
        .bind(actor.to_string())
        .bind(cells::title_key(&title))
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
    let mut computed: HashMap<Id, Vec<(String, StoredValue)>> = HashMap::new();
    for row in &fixture.rows {
        let mut parsed = HashMap::new();
        for (property_id, raw) in &row.values {
            let property = fixture
                .properties
                .iter()
                .find(|property| property.id.to_string() == *property_id)
                .unwrap();
            if form(&property.kind).is_some() {
                computed
                    .entry(property.id)
                    .or_default()
                    .push((row.id.to_string(), stored_value(property, Some(raw))));
                continue;
            }
            if is_computed(&property.kind) || !stored(&property.kind) {
                continue;
            }
            match parse_value(&property.kind, raw) {
                Ok(Some(value)) => {
                    values.push(NewCell::of(row.id.to_string(), property.id, &value));
                    parsed.insert(property.id, value);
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
        // The search text a row write stores, which the `page_search` index copies.
        sqlx::query("UPDATE pages SET property_text = $1 WHERE id = $2")
            .bind(search_text(&fixture.properties, &parsed))
            .bind(row.id.to_string())
            .execute(&mut *tx)
            .await
            .unwrap();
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
    // A row without a formula or rollup value stores an empty one, as the job does.
    for property in fixture
        .properties
        .iter()
        .filter(|p| form(&p.kind).is_some())
    {
        let mut held = computed.remove(&property.id).unwrap_or_default();
        for row in &fixture.rows {
            if !held.iter().any(|(page, _)| *page == row.id.to_string()) {
                held.push((row.id.to_string(), stored_value(property, None)));
            }
        }
        write_values(&mut tx, &property.id.to_string(), 1, &held)
            .await
            .unwrap();
    }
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
    let planned = Planned::of(&fixture);
    let (mut failures, mut memory) = (Vec::new(), Vec::new());
    for case in &fixture.cases {
        let case_name = case["name"].as_str().unwrap();
        let config = config_of(case);
        let expected: Vec<String> = serde_json::from_value(case["expected_ids"].clone()).unwrap();
        let mut tx = database.transaction().await.unwrap();
        let ready = keys_ready(&mut tx, database.backend(), database_id)
            .await
            .unwrap();
        assert!(ready, "every seeded value has keys");
        let needed = facts_needed(&config, &planned.properties, &[], None);
        let facts = facts(
            &mut tx,
            database.backend(),
            database_id,
            &needed,
            &planned.stored,
        )
        .await
        .unwrap();
        let plan = plan(&PlanInput {
            config: &config,
            properties: &planned.properties,
            stored: &planned.stored,
            ctx: &fixture.ctx,
            keys_ready: ready,
            facts: &facts,
            search: None,
            board: None,
            pick: None,
            window: None,
            timeline: None,
            calculations: &[],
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
    // Relation titles depend on the reader (4). Rollups and formulas read their stored values.
    report("filter", &memory, 4);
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
    // Rollups and formulas read their stored values; titles sort by `pages.title_key`.
    report("sort", &memory, 0);
}

/// The search cases (spec 9.12): each as written, where the SQL engine must return its
/// `expected_ids`, and with the columns it cannot search hidden, where it must return what the
/// memory engine returns for that config.
#[tokio::test]
async fn the_search_cases_pass_on_the_sql_engine() {
    use super::super::query::{filter_rows, sort_page};

    let fixture = load("search");
    let database = TestDatabase::new().await.unwrap();
    let (workspace, database_id) = seed(&database, &fixture).await;
    let planned = Planned::of(&fixture);
    let unsearchable: Vec<String> = fixture
        .properties
        .iter()
        .filter(|property| {
            matches!(
                property.kind,
                PropertyKind::Relation(_)
                    | PropertyKind::Files
                    | PropertyKind::Formula(_)
                    | PropertyKind::Rollup(_)
                    | PropertyKind::CreatedTime
                    | PropertyKind::LastEditedTime
            )
        })
        .map(|property| property.id.to_string())
        .collect();
    let (mut failures, mut memory) = (Vec::new(), Vec::new());
    for case in &fixture.cases {
        let name = case["name"].as_str().unwrap();
        let view_type: ViewType = serde_json::from_value(case["view"]["type"].clone()).unwrap();
        let mut searchable = case["view"]["config"].clone();
        let columns = searchable["columns"]
            .as_array()
            .cloned()
            .unwrap_or_default();
        searchable["columns"] = json!(
            columns
                .into_iter()
                .chain(
                    unsearchable
                        .iter()
                        .map(|id| json!({"property_id": id, "width": 200, "hidden": true}))
                )
                .collect::<Vec<_>>()
        );
        if let Some(cards) = searchable
            .get_mut("card_properties")
            .and_then(Value::as_array_mut)
        {
            cards.retain(|id| !unsearchable.iter().any(|hidden| id == hidden));
        }
        let expected: Vec<String> = serde_json::from_value(case["expected_ids"].clone()).unwrap();
        for (variant, raw, expected) in [
            ("as written", case["view"]["config"].clone(), Some(expected)),
            ("searchable columns", searchable, None),
        ] {
            let mut config: ViewConfig = serde_json::from_value(raw).unwrap();
            config.repair(view_type, &fixture.properties);
            let term = case["search"].as_str().unwrap();
            let Some(search) = Search::new(term, view_type, &config, &fixture.properties) else {
                continue;
            };
            let expected = expected.unwrap_or_else(|| {
                let mut rows = filter_rows(
                    fixture.rows.clone(),
                    &fixture.properties,
                    &config.filter,
                    &fixture.ctx,
                );
                rows.retain(|row| search.matches(row, &fixture.ctx));
                sort_page(
                    rows,
                    &fixture.properties,
                    &[],
                    &fixture.ctx,
                    None,
                    usize::MAX,
                )
                .rows
                .iter()
                .map(|row| row.id.to_string())
                .collect()
            });
            let facts = Facts::default();
            let plan = match plan(&PlanInput {
                search: Some(&search),
                ..input(&planned, &fixture, &config, &facts)
            }) {
                Plan::Sql(plan) => plan,
                Plan::Memory(blocker) => {
                    memory.push(format!("{name} ({variant}): {blocker}"));
                    continue;
                }
            };
            let mut tx = database.transaction().await.unwrap();
            let page = sql_page(
                &mut tx,
                database.backend(),
                workspace,
                database_id,
                &plan,
                None,
                200,
            )
            .await
            .unwrap_or_else(|error| panic!("{name}: {error:?}"));
            tx.rollback().await.unwrap();
            if page.ids != expected || page.total != expected.len() as u64 {
                failures.push(format!(
                    "{name} ({variant}): got {:?}, expected {expected:?}",
                    page.ids
                ));
            }
        }
    }
    assert!(failures.is_empty(), "{failures:#?}");
    // A table shows the relation, files, formula and rollup columns, which the SQL engine does
    // not search (17).
    report("search", &memory, 17);
}

/// Spec 9.12: the SQL engine matches the words of a title in any order, the last by prefix,
/// where the memory engine matches a substring.
#[tokio::test]
async fn a_sql_search_matches_title_words_by_prefix() {
    let fixture = load("search");
    let database = TestDatabase::new().await.unwrap();
    let (workspace, database_id) = seed(&database, &fixture).await;
    let planned = Planned::of(&fixture);
    let mut config = ViewConfig::default();
    config.repair(ViewType::Gallery, &fixture.properties);
    let mut found = Vec::new();
    for term in ["spe", "rite", "WRITE SP", "launch pl", "-"] {
        let search = Search::new(term, ViewType::Gallery, &config, &fixture.properties).unwrap();
        let facts = Facts::default();
        let Plan::Sql(plan) = plan(&PlanInput {
            search: Some(&search),
            ..input(&planned, &fixture, &config, &facts)
        }) else {
            panic!("{term}: a title search runs on the SQL engine");
        };
        let mut tx = database.transaction().await.unwrap();
        let page = sql_page(
            &mut tx,
            database.backend(),
            workspace,
            database_id,
            &plan,
            None,
            200,
        )
        .await
        .unwrap();
        tx.rollback().await.unwrap();
        found.push((term, page.ids));
    }
    let row = |n: u32| vec![id(n).to_string()];
    assert_eq!(
        found,
        [
            ("spe", row(101)),
            ("rite", vec![]),
            ("WRITE SP", row(101)),
            ("launch pl", row(103)),
            ("-", vec![]),
        ]
    );
}

/// The properties of a seeded fixture as the planner gets them: each formula and rollup is
/// stored ([`seed`] wrote its values).
struct Planned {
    properties: Vec<Property>,
    stored: HashMap<Id, Form>,
}

impl Planned {
    fn of(fixture: &Fixture) -> Self {
        let stored: HashMap<Id, Form> = fixture
            .properties
            .iter()
            .filter_map(|property| Some((property.id, form(&property.kind)?)))
            .collect();
        Self {
            properties: stand_ins(&fixture.properties, &stored),
            stored,
        }
    }
}

/// A plan input with only a filter and sorts.
fn input<'a>(
    planned: &'a Planned,
    fixture: &'a Fixture,
    config: &'a ViewConfig,
    facts: &'a Facts,
) -> PlanInput<'a> {
    PlanInput {
        config,
        properties: &planned.properties,
        stored: &planned.stored,
        ctx: &fixture.ctx,
        keys_ready: true,
        facts,
        search: None,
        board: None,
        pick: None,
        window: None,
        timeline: None,
        calculations: &[],
    }
}

/// The first page of `plan` (every row of the fixtures), with its summary.
async fn first_page(
    tx: &mut Transaction<'_, Any>,
    database: &Database,
    (workspace, database_id): (Id, Id),
    plan: &SqlPlan,
    time_zone: &jiff::tz::TimeZone,
) -> (SqlPage, SqlSummary) {
    let backend = database.backend();
    let page = sql_page(tx, backend, workspace, database_id, plan, None, 200)
        .await
        .unwrap();
    let summary = sql_summary(
        tx,
        backend,
        workspace,
        database_id,
        plan,
        page.total,
        time_zone,
    )
    .await
    .unwrap();
    (page, summary)
}

fn property<'a>(fixture: &'a Fixture, id: &Value) -> &'a Property {
    fixture
        .properties
        .iter()
        .find(|property| property.id.to_string() == id.as_str().unwrap())
        .unwrap()
}

/// The board counts and the rows of each column and lane, through `query_view`'s pick.
#[tokio::test]
async fn the_board_cases_pass_on_the_sql_engine() {
    let fixture = load("board");
    let database = TestDatabase::new().await.unwrap();
    let seeded = seed(&database, &fixture).await;
    let planned = Planned::of(&fixture);
    let mut failures = Vec::new();
    for case in &fixture.cases {
        let name = case["name"].as_str().unwrap();
        let config: ViewConfig = serde_json::from_value(case["config"].clone()).unwrap();
        let columns = property(&fixture, &case["group_by"]);
        let lanes = case
            .get("sub_group_by")
            .map(|lanes| property(&fixture, lanes));
        let facts = Facts::default();
        let compiled = |pick: Option<&BoardPick>| match plan(&PlanInput {
            board: Some((columns, lanes)),
            pick,
            ..input(&planned, &fixture, &config, &facts)
        }) {
            Plan::Sql(plan) => plan,
            Plan::Memory(blocker) => panic!("{name}: {blocker}"),
        };
        let mut tx = database.transaction().await.unwrap();
        let (_, summary) = first_page(
            &mut tx,
            &database,
            seeded,
            &compiled(None),
            &fixture.ctx.time_zone,
        )
        .await;
        let (groups, got_lanes) = board_counts(
            summary.groups.as_ref().unwrap(),
            columns,
            lanes,
            &config,
            &fixture.ctx.members,
        );
        let count = |group: &Value| {
            json!({
                "key": group["key"],
                "count": group["ids"].as_array().unwrap().len(),
                "hidden": group["hidden"],
            })
        };
        let expected_groups: Vec<Value> = case["groups"]
            .as_array()
            .unwrap()
            .iter()
            .map(count)
            .collect();
        let expected_lanes: Option<Vec<Value>> = case.get("lanes").map(|lanes| {
            lanes
                .as_array()
                .unwrap()
                .iter()
                .map(|lane| {
                    let mut value = count(lane);
                    value["columns"] = lane["columns"]
                        .as_array()
                        .unwrap()
                        .iter()
                        .map(|column| {
                            json!({"key": column["key"], "count": column["ids"].as_array().unwrap().len()})
                        })
                        .collect();
                    value
                })
                .collect()
        });
        let got = json!({"groups": groups, "lanes": got_lanes});
        let expected = json!({"groups": expected_groups, "lanes": expected_lanes});
        if got != expected {
            failures.push(format!("{name}: counts {got}, expected {expected}"));
        }
        let mut picks = Vec::new();
        for group in case["groups"].as_array().unwrap() {
            picks.push((group["key"].clone(), None, group["ids"].clone()));
        }
        for lane in case
            .get("lanes")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
        {
            for column in lane["columns"].as_array().unwrap() {
                picks.push((
                    column["key"].clone(),
                    Some(lane["key"].clone()),
                    column["ids"].clone(),
                ));
            }
        }
        for (key, lane, ids) in picks {
            let pick = BoardPick {
                key: key.as_str().map(str::to_owned),
                lane: lane.map(|lane| lane.as_str().map(str::to_owned)),
            };
            let (page, _) = first_page(
                &mut tx,
                &database,
                seeded,
                &compiled(Some(&pick)),
                &fixture.ctx.time_zone,
            )
            .await;
            let expected: Vec<String> = serde_json::from_value(ids).unwrap();
            if page.ids != expected || page.total != expected.len() as u64 {
                failures.push(format!("{name}: {pick:?} got {:?}", page.ids));
            }
        }
        tx.rollback().await.unwrap();
    }
    assert!(failures.is_empty(), "{failures:#?}");
}

/// Each footer calculation over the case's rows: the others are in the trash for the case.
#[tokio::test]
async fn the_calculate_cases_pass_on_the_sql_engine() {
    let fixture = load("calculate");
    let database = TestDatabase::new().await.unwrap();
    let seeded = seed(&database, &fixture).await;
    let planned = Planned::of(&fixture);
    let config = ViewConfig::default();
    let (mut failures, mut memory) = (Vec::new(), Vec::new());
    for case in &fixture.cases {
        let name = case["name"].as_str().unwrap();
        let property = property(&fixture, &case["property_id"]);
        let function: Calculation = serde_json::from_value(case["calculation"].clone()).unwrap();
        let calculations = [(property, function)];
        let mut tx = database.workspace_transaction(seeded.0).await.unwrap();
        if let Some(ids) = case["row_ids"].as_array() {
            let mut query = orbit_platform::SqlBuilder::new(
                "UPDATE pages SET deleted_at = 1 WHERE parent_id = ",
            );
            query
                .push_bind(seeded.1.to_string())
                .push(" AND id NOT IN ('-'");
            for id in ids {
                query.push(", ").push_bind(id.as_str().unwrap().to_owned());
            }
            query.push(")");
            query.build().execute(&mut *tx).await.unwrap();
            // The case's rows in its order: a tie goes to the first row in stored order.
            for (position, id) in (0_i64..).zip(ids) {
                sqlx::query("UPDATE pages SET position = $1 WHERE id = $2")
                    .bind(position)
                    .bind(id.as_str().unwrap())
                    .execute(&mut *tx)
                    .await
                    .unwrap();
            }
        }
        let needed = facts_needed(&config, &planned.properties, &calculations, None);
        let facts = facts(
            &mut tx,
            database.backend(),
            seeded.1,
            &needed,
            &planned.stored,
        )
        .await
        .unwrap();
        let plan = match plan(&PlanInput {
            calculations: &calculations,
            ..input(&planned, &fixture, &config, &facts)
        }) {
            Plan::Sql(plan) => plan,
            Plan::Memory(blocker) => {
                memory.push(format!("{name}: {blocker}"));
                tx.rollback().await.unwrap();
                continue;
            }
        };
        let (_, summary) =
            first_page(&mut tx, &database, seeded, &plan, &fixture.ctx.time_zone).await;
        tx.rollback().await.unwrap();
        let expected = &case["expected"];
        let expected = CalculationResult {
            raw: expected["raw"].as_f64(),
            date: expected["date"].as_str().map(str::to_owned),
            days_only: expected["days_only"].as_bool(),
        };
        let got = &summary.calculations[0];
        if got.0 != property.id || got.1 != expected {
            failures.push(format!("{name}: got {:?}", got.1));
        }
    }
    assert!(failures.is_empty(), "{failures:#?}");
    // Relation titles depend on the reader (2); files are unique by their whole list (1),
    // which no key holds. Rollups read their stored values.
    report("calculate", &memory, 3);
}

/// The rows of a calendar or timeline window, its undated rows, and a timeline's bounds.
#[tokio::test]
async fn the_range_cases_pass_on_the_sql_engine() {
    let fixture = load("range");
    let database = TestDatabase::new().await.unwrap();
    let seeded = seed(&database, &fixture).await;
    let planned = Planned::of(&fixture);
    let day = |value: &Value| jiff::civil::Date::from_str(value.as_str().unwrap()).unwrap();
    let (mut failures, mut memory) = (Vec::new(), Vec::new());
    for case in &fixture.cases {
        let name = case["name"].as_str().unwrap();
        let view_type: ViewType = serde_json::from_value(case["view"]["type"].clone()).unwrap();
        let mut config: ViewConfig =
            serde_json::from_value(case["view"]["config"].clone()).unwrap();
        config.repair(view_type, &fixture.properties);
        let placement = Placement::of(view_type, &config, &fixture.properties).unwrap();
        let window = match case.get("range") {
            Some(range) => Window::Days(DaySpan {
                start: day(&range["from"]),
                end: day(&range["to"]),
            }),
            None => Window::Undated,
        };
        let timeline =
            Some(placement).filter(|placement| matches!(placement, Placement::Timeline { .. }));
        let mut tx = database.transaction().await.unwrap();
        let needed = facts_needed(&config, &planned.properties, &[], timeline);
        let facts = facts(
            &mut tx,
            database.backend(),
            seeded.1,
            &needed,
            &planned.stored,
        )
        .await
        .unwrap();
        let plan = match plan(&PlanInput {
            window: Some((placement, window)),
            timeline,
            ..input(&planned, &fixture, &config, &facts)
        }) {
            Plan::Sql(plan) => plan,
            Plan::Memory(blocker) => {
                memory.push(format!("{name}: {blocker}"));
                tx.rollback().await.unwrap();
                continue;
            }
        };
        let (page, summary) =
            first_page(&mut tx, &database, seeded, &plan, &fixture.ctx.time_zone).await;
        tx.rollback().await.unwrap();
        let bounds = summary
            .bounds
            .map(|days| json!({"start": days.start.to_string(), "end": days.end.to_string()}));
        let got = json!({"ids": page.ids, "bounds": bounds});
        let expected = json!({"ids": case["expected_ids"], "bounds": case.get("bounds")});
        if got != expected {
            failures.push(format!("{name}: got {got}"));
        }
    }
    assert!(failures.is_empty(), "{failures:#?}");
    report("range", &memory, 0);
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

/// 40 rows of 12 property kinds, with dates around the 2026 DST changes of Budapest, and the
/// generator that made them.
fn random_fixture() -> (Fixture, Random) {
    use std::collections::{BTreeMap, HashMap};
    use std::str::FromStr;

    use jiff::Timestamp;
    use jiff::tz::TimeZone;

    use super::super::DatabaseRow;
    use super::super::query::QueryContext;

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
    (fixture, random)
}

/// Random rows over most property types, and a random filter and sort for each round, run on
/// both engines over the same stored rows: the SQL engine must return the memory engine's rows
/// in the same order, with the same total, in pages of three.
#[tokio::test]
async fn random_queries_match_the_memory_engine() {
    use super::super::ViewSort;
    use super::super::query::query_page;
    use super::super::rows::rows_in_tx;

    let (fixture, mut random) = random_fixture();
    let people = [id(301), id(302), id(303), id(304)];
    let database = TestDatabase::new().await.unwrap();
    let (workspace, database_id) = seed(&database, &fixture).await;
    let planned = Planned::of(&fixture);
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
        let needed = facts_needed(&config, &planned.properties, &[], None);
        let facts = facts(
            &mut tx,
            database.backend(),
            database_id,
            &needed,
            &planned.stored,
        )
        .await
        .unwrap();
        let plan = match plan(&PlanInput {
            config: &config,
            properties: &planned.properties,
            stored: &planned.stored,
            ctx: &fixture.ctx,
            keys_ready: true,
            facts: &facts,
            search: None,
            board: None,
            pick: None,
            window: None,
            timeline: None,
            calculations: &[],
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

/// Footers, board counts, calendar and timeline windows and timeline bounds of random views
/// over the random rows, against `calculation_result`, `group_rows`, `lane_rows`,
/// `window_rows` and `bounds`.
#[tokio::test]
async fn random_footers_boards_and_windows_match_the_memory_engine() {
    use super::super::board::{BoardGroup, group_rows, lane_rows};
    use super::super::calculate::calculation_result;
    use super::super::rows::rows_in_tx;
    use super::super::window::{bounds, window_rows};

    let (fixture, mut random) = random_fixture();
    let database = TestDatabase::new().await.unwrap();
    let seeded = seed(&database, &fixture).await;
    let planned = Planned::of(&fixture);
    let mut tx = database.transaction().await.unwrap();
    let stored = rows_in_tx(&mut tx, seeded.1, None).await.unwrap();
    tx.rollback().await.unwrap();
    let properties = &fixture.properties;
    let tz = &fixture.ctx.time_zone;
    let functions = [
        Calculation::CountAll,
        Calculation::CountValues,
        Calculation::CountUnique,
        Calculation::CountEmpty,
        Calculation::CountNotEmpty,
        Calculation::PercentEmpty,
        Calculation::PercentNotEmpty,
        Calculation::Sum,
        Calculation::Average,
        Calculation::Median,
        Calculation::Min,
        Calculation::Max,
        Calculation::Range,
        Calculation::EarliestDate,
        Calculation::LatestDate,
        Calculation::DateRange,
        Calculation::Checked,
        Calculation::Unchecked,
        Calculation::PercentChecked,
        Calculation::PercentUnchecked,
    ];
    let days = [
        "2026-03-28",
        "2026-03-29",
        "2026-03-30",
        "2026-10-24",
        "2026-10-25",
        "2026-10-26",
        "2027-01-01",
    ];
    let (mut failures, mut memory, mut checked) = (Vec::new(), Vec::new(), 0);
    for round in 0..300 {
        let property = random.pick(properties);
        let fitting: Vec<Calculation> = functions
            .iter()
            .copied()
            .filter(|function| function.fits(property.kind.filter_type()))
            .collect();
        let calculations = [(property, *random.pick(&fitting))];
        // Date (6) or created time (10); a timeline ends at the start's own end or at another
        // date.
        let start = &properties[*random.pick(&[6, 10])];
        let placement = match random.below(3) {
            0 => Placement::Calendar(start),
            1 => Placement::Timeline { start, end: None },
            _ => Placement::Timeline {
                start,
                end: Some(&properties[*random.pick(&[6, 10])]),
            },
        };
        let window = match random.below(4) {
            0 => Window::Undated,
            _ => {
                let (a, b) = (random.pick(&days), random.pick(&days));
                let (from, to) = if a <= b { (a, b) } else { (b, a) };
                Window::Days(DaySpan {
                    start: from.parse().unwrap(),
                    end: to.parse().unwrap(),
                })
            }
        };
        let timeline =
            Some(placement).filter(|placement| matches!(placement, Placement::Timeline { .. }));
        let columns = &properties[*random.pick(&[3, 4, 5, 7])];
        let lanes = [None, Some(3), Some(5), Some(7), Some(8)]
            .iter()
            .map(|at| at.map(|at| &properties[at]))
            .filter(|lanes| lanes.is_none_or(|lanes| lanes.id != columns.id))
            .collect::<Vec<_>>();
        let lanes = *random.pick(&lanes);
        let config = ViewConfig {
            hide_empty_groups: random.below(2) == 0,
            ..ViewConfig::default()
        };
        let mut tx = database.transaction().await.unwrap();
        let needed = facts_needed(&config, properties, &calculations, timeline);
        let facts = facts(
            &mut tx,
            database.backend(),
            seeded.1,
            &needed,
            &planned.stored,
        )
        .await
        .unwrap();
        let plan = match plan(&PlanInput {
            board: Some((columns, lanes)),
            window: Some((placement, window)),
            timeline,
            calculations: &calculations,
            ..input(&planned, &fixture, &config, &facts)
        }) {
            Plan::Sql(plan) => plan,
            Plan::Memory(blocker) => {
                memory.push(blocker.to_string());
                tx.rollback().await.unwrap();
                continue;
            }
        };
        let (page, summary) = first_page(&mut tx, &database, seeded, &plan, tz).await;
        tx.rollback().await.unwrap();
        checked += 1;

        let mut rows = stored.clone();
        window_rows(&mut rows, placement, window, tz);
        let ids: Vec<String> = rows.iter().map(|row| row.id.to_string()).collect();
        let count = |groups: Vec<BoardGroup>| -> Vec<(Option<String>, usize, bool)> {
            groups
                .into_iter()
                .map(|group| (group.key, group.rows.len(), group.hidden))
                .collect()
        };
        let members = &fixture.ctx.members;
        let expected_groups = count(group_rows(&rows, columns, &config, members));
        let expected_lanes = lanes.map(|lanes| {
            lane_rows(&rows, columns, lanes, &config, members)
                .into_iter()
                .map(|lane| {
                    let key = lane.group.key.clone();
                    let total = lane.group.rows.len();
                    (key, total, lane.group.hidden, count(lane.columns))
                })
                .collect::<Vec<_>>()
        });
        let (groups, got_lanes) = board_counts(
            summary.groups.as_ref().unwrap(),
            columns,
            lanes,
            &config,
            members,
        );
        let groups: Vec<(Option<String>, usize, bool)> = groups
            .unwrap()
            .into_iter()
            .map(|group| (group.key, group.count as usize, group.hidden))
            .collect();
        let got_lanes = got_lanes.map(|lanes| {
            lanes
                .into_iter()
                .map(|lane| {
                    let columns = lane
                        .columns
                        .into_iter()
                        .zip(&groups)
                        .map(|(column, group)| (column.key, column.count as usize, group.2))
                        .collect();
                    (lane.key, lane.count as usize, lane.hidden, columns)
                })
                .collect::<Vec<_>>()
        });
        let expected_calculation =
            calculation_result(&rows, calculations[0].0, calculations[0].1, tz);
        let expected_bounds = timeline.and_then(|placement| bounds(&stored, placement, tz));
        let mismatches = [
            (page.ids != ids).then(|| format!("rows {:?} memory {ids:?}", page.ids)),
            (groups != expected_groups).then(|| format!("groups {groups:?} {expected_groups:?}")),
            (got_lanes != expected_lanes)
                .then(|| format!("lanes {got_lanes:?} {expected_lanes:?}")),
            (summary.calculations[0].1 != expected_calculation).then(|| {
                format!(
                    "{:?} of {}: {:?} memory {expected_calculation:?}",
                    calculations[0].1, property.name, summary.calculations[0].1
                )
            }),
            (summary.bounds != expected_bounds)
                .then(|| format!("bounds {:?} memory {expected_bounds:?}", summary.bounds)),
        ];
        for mismatch in mismatches.into_iter().flatten() {
            failures.push(format!("round {round}: {mismatch}"));
        }
    }
    println!(
        "{checked} random summaries on the SQL engine, {} on memory",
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
    assert!(checked > 200, "most random summaries run on SQL: {checked}");
}

/// The query plan of the first page of the scale bench's table view (`database_scale_bench.rs`)
/// over `BENCH_ROWS` rows of its shape, and of a selective variant:
/// `BENCH_ROWS=50000 cargo test --release -p orbit-server --lib explain_ -- --ignored --nocapture`.
#[tokio::test]
#[ignore = "a benchmark; run it with --release --ignored --nocapture"]
async fn explain_the_first_page_at_scale() {
    use std::collections::BTreeMap;

    use orbit_platform::{Backend, Row};

    use super::super::DatabaseRow;
    use super::Sql;

    let count: u32 = std::env::var("BENCH_ROWS")
        .ok()
        .and_then(|raw| raw.parse().ok())
        .unwrap_or(50_000);
    let (mut fixture, _) = random_fixture();
    let options = json!({"options": (0..12)
        .map(|n| json!({"id": format!("s{n}"), "name": format!("S{n}"), "color": "default"}))
        .collect::<Vec<_>>()});
    let kinds = [
        ("number", json!({"format": "number"})),
        ("number", json!({"format": "number"})),
        ("select", options),
        ("checkbox", json!({})),
        (
            "date",
            json!({"date_format": "short", "time_format": "24h"}),
        ),
    ];
    fixture.properties = kinds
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
    let template = fixture.rows[0].clone();
    fixture.rows = (0..count)
        .map(|at| {
            let n = at as usize;
            let mut values = BTreeMap::new();
            let mut put = |property: usize, value: Value| {
                values.insert(fixture.properties[property].id.to_string(), value);
            };
            put(0, json!((n * 3) % 997));
            put(1, json!((n * 4) % 997));
            put(2, json!(format!("s{}", (n * 5) % 12)));
            if n.is_multiple_of(2) {
                put(3, json!(true));
            }
            put(
                4,
                json!({"start": format!("2026-{:02}-{:02}", n % 12 + 1, n % 28 + 1)}),
            );
            DatabaseRow {
                id: Id::new_v7(),
                title: format!("Row {at}"),
                position: i64::from(at) * 65_536,
                values,
                ..template.clone()
            }
        })
        .collect();
    let database = TestDatabase::new().await.unwrap();
    let (workspace, database_id) = seed(&database, &fixture).await;
    let planned = Planned::of(&fixture);
    let keys_ready_ms = async || {
        let mut tx = database.transaction().await.unwrap();
        let started = std::time::Instant::now();
        assert!(
            keys_ready(&mut tx, database.backend(), database_id)
                .await
                .unwrap()
        );
        let ms = started.elapsed().as_secs_f64() * 1000.0;
        tx.rollback().await.unwrap();
        ms
    };
    let before = keys_ready_ms().await;
    sqlx::query("ANALYZE")
        .execute(database.pool())
        .await
        .unwrap();
    println!(
        "keys_ready: {before:.1} ms before ANALYZE, {:.1} ms after",
        keys_ready_ms().await
    );
    let ids: Vec<String> = fixture
        .properties
        .iter()
        .map(|property| property.id.to_string())
        .collect();
    let views = [
        (
            "the bench's view: N0 >= 100, Done, D0 on or after March 1; N1 desc, S0",
            json!({"op": "and", "children": [
                {"property_id": ids[0], "operator": ">=", "value": 100},
                {"property_id": ids[3], "operator": "is", "value": true},
                {"property_id": ids[4], "operator": "on_or_after", "value": "2026-03-01"}]}),
        ),
        (
            "selective: N0 = 5; N1 desc, S0",
            json!({"op": "and", "children": [
                {"property_id": ids[0], "operator": "=", "value": 5}]}),
        ),
    ];
    for (label, filter) in views {
        let config = ViewConfig {
            filter: serde_json::from_value(filter).unwrap(),
            sorts: serde_json::from_value(json!([
                {"property_id": ids[1], "direction": "desc"},
                {"property_id": ids[2], "direction": "asc"}]))
            .unwrap(),
            ..ViewConfig::default()
        };
        let mut tx = database.transaction().await.unwrap();
        let needed = facts_needed(&config, &planned.properties, &[], None);
        let facts = facts(
            &mut tx,
            database.backend(),
            database_id,
            &needed,
            &planned.stored,
        )
        .await
        .unwrap();
        let Plan::Sql(plan) = plan(&input(&planned, &fixture, &config, &facts)) else {
            panic!("the bench's view runs on SQL");
        };
        let sql = Sql {
            backend: database.backend(),
            workspace_id: workspace,
            database_id,
            plan: &plan,
        };
        let prefix = match database.backend() {
            Backend::Sqlite => "EXPLAIN QUERY PLAN ",
            Backend::Postgres => "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF) ",
        };
        let rows = sql
            .page_query(prefix, None, 50)
            .build()
            .fetch_all(&mut *tx)
            .await
            .unwrap();
        tx.rollback().await.unwrap();
        let lines: Vec<String> = rows
            .iter()
            .map(|row| match database.backend() {
                Backend::Sqlite => row.get::<String, _>("detail"),
                Backend::Postgres => row.get::<String, _>(0),
            })
            .collect();
        let mut times = Vec::new();
        let mut total = 0;
        for _ in 0..5 {
            let mut tx = database.transaction().await.unwrap();
            let started = std::time::Instant::now();
            let page = sql_page(
                &mut tx,
                database.backend(),
                workspace,
                database_id,
                &plan,
                None,
                50,
            )
            .await
            .unwrap();
            times.push(started.elapsed().as_secs_f64() * 1000.0);
            total = page.total;
            tx.rollback().await.unwrap();
        }
        times.sort_by(f64::total_cmp);
        println!(
            "{count} rows, {label} (total {total}, sql_page median {:.0} ms):\n  {}",
            times[2],
            lines.join("\n  ")
        );
    }
}
