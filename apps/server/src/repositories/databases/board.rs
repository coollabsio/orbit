//! Board grouping (spec P2 8): the property whose groups are the columns, the optional property
//! whose groups are the lanes, and the group ids each of them has.

use std::cmp::Ordering;
use std::collections::{HashMap, HashSet};

use orbit_platform::{Id, Row};
use sqlx::{Any, Transaction};

use super::query::{Cell, cell_of, compare_text};
use super::{
    DatabaseError, DatabaseRow, MAX_OPTIONS, Property, PropertyKind, ViewConfig, ViewType,
};

/// A property whose groups can be a board's columns.
pub(super) const fn groupable(kind: &PropertyKind) -> bool {
    matches!(
        kind,
        PropertyKind::Select(_)
            | PropertyKind::Status(_)
            | PropertyKind::MultiSelect(_)
            | PropertyKind::Person
    )
}

/// A property whose groups can be a board's lanes: a column property or a checkbox.
pub(super) const fn laneable(kind: &PropertyKind) -> bool {
    groupable(kind) || matches!(kind, PropertyKind::Checkbox)
}

/// Whether `group` is a group of a property of `kind`: an option id or a user id, `null` for "no
/// value", and `"true"` or `"false"` for a checkbox (which has no empty group).
pub(super) fn fits(kind: &PropertyKind, group: Option<&str>) -> bool {
    match (kind, group) {
        (PropertyKind::Checkbox, group) => matches!(group, Some("true" | "false")),
        (_, None) => true,
        (PropertyKind::Person, Some(id)) => id.parse::<Id>().is_ok(),
        (kind, Some(id)) => kind.has_option(id),
    }
}

/// One board column or lane (`BoardGroup` of `board.ts`): a group of the property, and the
/// indexes of its rows in the rows it was made from.
pub(super) struct BoardGroup {
    pub key: Option<String>,
    pub rows: Vec<usize>,
    pub hidden: bool,
}

/// A lane: its group, and the board's columns with only the lane's rows.
pub(super) struct BoardLane {
    pub group: BoardGroup,
    pub columns: Vec<BoardGroup>,
}

/// The groups a row belongs to (`groupIdsOf` of `board.ts`). A select or status has one (a row
/// with no status sits in its first `todo` option); a multi-select or person has one per value.
/// A value naming a deleted option counts as no value. A checkbox is `"true"` or `"false"`.
pub(super) fn group_ids(row: &DatabaseRow, property: &Property) -> Vec<Option<String>> {
    let cell = cell_of(row, property);
    let ids: Vec<String> = match (&property.kind, cell) {
        (PropertyKind::Checkbox, cell) => {
            return vec![Some(
                if cell.is_some() { "true" } else { "false" }.to_owned(),
            )];
        }
        (PropertyKind::Person, Some(Cell::People(ids))) => {
            ids.iter().map(ToString::to_string).collect()
        }
        (kind, Some(Cell::Choice(id))) => {
            [id].into_iter().filter(|id| kind.has_option(id)).collect()
        }
        (kind, Some(Cell::Choices(ids))) => {
            ids.into_iter().filter(|id| kind.has_option(id)).collect()
        }
        _ => Vec::new(),
    };
    if ids.is_empty() {
        vec![None]
    } else {
        ids.into_iter().map(Some).collect()
    }
}

/// The groups of `property` in order (`groupsOf` of `board.ts`), each with whether it is
/// hidden: `order` first, then the rest. A select or multi-select follows its option order, with
/// "No <property>" first; a status has no such group. A person lists `people` (the people the
/// rows name) by name (`members`; unknown users last), then "No <property>". A checkbox is
/// unchecked, then checked.
pub(super) fn ordered_groups(
    property: &Property,
    people: impl IntoIterator<Item = String>,
    order: &[Option<String>],
    hidden: &[Option<String>],
    members: &HashMap<Id, String>,
) -> Vec<(Option<String>, bool)> {
    let person = property.kind == PropertyKind::Person;
    let options = || {
        property
            .kind
            .options()
            .into_iter()
            .map(|(id, _)| Some(id.to_owned()))
    };
    let rest: Vec<Option<String>> = match &property.kind {
        PropertyKind::Checkbox => vec![Some("false".to_owned()), Some("true".to_owned())],
        PropertyKind::Person => {
            let mut seen = HashSet::new();
            let mut people: Vec<String> = people
                .into_iter()
                .filter(|id| seen.insert(id.clone()))
                .collect();
            let name = |id: &str| id.parse::<Id>().ok().and_then(|id| members.get(&id));
            people.sort_by(|a, b| {
                let (name_a, name_b) = (name(a), name(b));
                name_a
                    .is_none()
                    .cmp(&name_b.is_none())
                    .then_with(|| match (name_a, name_b) {
                        (Some(name_a), Some(name_b)) => compare_text(name_a, name_b),
                        _ => Ordering::Equal,
                    })
                    .then_with(|| a.cmp(b))
            });
            people.into_iter().map(Some).chain([None]).collect()
        }
        PropertyKind::Status(_) => options().collect(),
        _ => [None].into_iter().chain(options()).collect(),
    };
    let mut seen = HashSet::new();
    order
        .iter()
        .filter(|id| rest.contains(id) || (person && id.is_some()))
        .chain(&rest)
        .filter(|id| seen.insert(*id))
        .map(|id| (id.clone(), hidden.contains(id)))
        .collect()
}

fn groups_of(
    rows: &[DatabaseRow],
    property: &Property,
    order: &[Option<String>],
    hidden: &[Option<String>],
    hide_empty: bool,
    members: &HashMap<Id, String>,
) -> Vec<BoardGroup> {
    let people = rows
        .iter()
        .flat_map(|row| group_ids(row, property))
        .flatten();
    let mut groups: Vec<BoardGroup> = ordered_groups(property, people, order, hidden, members)
        .into_iter()
        .map(|(key, hidden)| BoardGroup {
            key,
            rows: Vec::new(),
            hidden,
        })
        .collect();
    let at: HashMap<Option<String>, usize> = groups
        .iter()
        .enumerate()
        .map(|(index, group)| (group.key.clone(), index))
        .collect();
    for (index, row) in rows.iter().enumerate() {
        for id in group_ids(row, property) {
            if let Some(&group) = at.get(&id) {
                groups[group].rows.push(index);
            }
        }
    }
    if hide_empty {
        groups.retain(|group| !group.rows.is_empty());
    }
    groups
}

/// The board columns of `rows` (`groupRows` of `board.ts`), grouped by `property` in
/// `group_order`, then the property's other groups. A row with several values is in each of
/// their columns. Hidden columns stay with `hidden: true`; `hide_empty_groups` leaves out the
/// columns with no rows.
pub(super) fn group_rows(
    rows: &[DatabaseRow],
    property: &Property,
    config: &ViewConfig,
    members: &HashMap<Id, String>,
) -> Vec<BoardGroup> {
    groups_of(
        rows,
        property,
        &config.group_order,
        &config.hidden_groups,
        config.hide_empty_groups,
        members,
    )
}

/// The lanes of a board with sub-groups (`laneRows` of `board.ts`): the groups of
/// `lane_property` in `sub_group_order`, each with the board's columns (`group_rows` of all
/// rows, so every lane has the same columns) holding only the lane's rows. `hide_empty_groups`
/// leaves out the lanes with no rows.
pub(super) fn lane_rows(
    rows: &[DatabaseRow],
    property: &Property,
    lane_property: &Property,
    config: &ViewConfig,
    members: &HashMap<Id, String>,
) -> Vec<BoardLane> {
    let columns = group_rows(rows, property, config, members);
    groups_of(
        rows,
        lane_property,
        &config.sub_group_order,
        &config.hidden_sub_groups,
        config.hide_empty_groups,
        members,
    )
    .into_iter()
    .map(|lane| {
        let in_lane: HashSet<usize> = lane.rows.iter().copied().collect();
        let columns = columns
            .iter()
            .map(|column| BoardGroup {
                key: column.key.clone(),
                rows: column
                    .rows
                    .iter()
                    .copied()
                    .filter(|row| in_lane.contains(row))
                    .collect(),
                hidden: column.hidden,
            })
            .collect();
        BoardLane {
            group: lane,
            columns,
        }
    })
    .collect()
}

/// Drops groups that are not groups of `kind`, and repeats.
fn retain_groups(groups: &mut Vec<Option<String>>, kind: Option<&PropertyKind>) {
    let mut seen = HashSet::new();
    groups.retain(|group| {
        kind.is_some_and(|kind| fits(kind, group.as_deref())) && seen.insert(group.clone())
    });
}

/// The property a board groups by when it names none: the first status, else the first select.
fn default_group_by(properties: &[Property]) -> Option<Id> {
    properties
        .iter()
        .find(|property| matches!(property.kind, PropertyKind::Status(_)))
        .or_else(|| {
            properties
                .iter()
                .find(|property| matches!(property.kind, PropertyKind::Select(_)))
        })
        .map(|property| property.id)
}

/// The board part of `ViewConfig::repair`. A board whose group property is gone or cannot group
/// groups by the default one, with the default order; a lane property that is gone, cannot group
/// lanes or is the group property is dropped with its order. Groups that are not groups of their
/// property go.
pub(super) fn repair(config: &mut ViewConfig, view_type: ViewType, properties: &[Property]) {
    let kind = |id: Id| {
        properties
            .iter()
            .find(|property| property.id == id)
            .map(|property| &property.kind)
    };
    let group_by = config
        .group_by
        .filter(|id| kind(*id).is_some_and(groupable));
    let group_by = match view_type {
        ViewType::Board => group_by.or_else(|| default_group_by(properties)),
        _ => group_by,
    };
    if group_by != config.group_by {
        config.group_order.clear();
        config.hidden_groups.clear();
        config.group_by = group_by;
    }
    let sub_group_by = config
        .sub_group_by
        .filter(|id| Some(*id) != group_by && kind(*id).is_some_and(laneable));
    if sub_group_by != config.sub_group_by {
        config.sub_group_order.clear();
        config.hidden_sub_groups.clear();
        config.sub_group_by = sub_group_by;
    }
    let group_kind = group_by.and_then(kind);
    retain_groups(&mut config.group_order, group_kind);
    retain_groups(&mut config.hidden_groups, group_kind);
    let lane_kind = sub_group_by.and_then(kind);
    retain_groups(&mut config.sub_group_order, lane_kind);
    retain_groups(&mut config.hidden_sub_groups, lane_kind);
}

/// Checks the board fields a client sends; errors name the field path.
pub(super) fn check(config: &ViewConfig, properties: &[Property]) -> Result<(), String> {
    for (field, groups) in [
        ("group_order", &config.group_order),
        ("hidden_groups", &config.hidden_groups),
        ("sub_group_order", &config.sub_group_order),
        ("hidden_sub_groups", &config.hidden_sub_groups),
    ] {
        if groups.len() > MAX_OPTIONS + 1 {
            return Err(format!("config.{field}"));
        }
    }
    let kind = |id: Option<Id>| {
        properties
            .iter()
            .find(|property| Some(property.id) == id)
            .map(|property| &property.kind)
    };
    if kind(config.group_by).is_some_and(|kind| !groupable(kind)) {
        return Err("config.group_by".to_owned());
    }
    if config.sub_group_by.is_some()
        && (config.sub_group_by == config.group_by
            || kind(config.sub_group_by).is_some_and(|kind| !laneable(kind)))
    {
        return Err("config.sub_group_by".to_owned());
    }
    Ok(())
}

/// Drops the groups of person properties that name a user who is no longer a member of the
/// database's workspace. Reads the members only when a config groups by a person.
pub(super) async fn drop_former_members(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
    properties: &[Property],
    configs: &mut [&mut ViewConfig],
) -> Result<(), DatabaseError> {
    let people: HashSet<Id> = properties
        .iter()
        .filter(|property| property.kind == PropertyKind::Person)
        .map(|property| property.id)
        .collect();
    let by_person = |id: Option<Id>| id.is_some_and(|id| people.contains(&id));
    if !configs
        .iter()
        .any(|config| by_person(config.group_by) || by_person(config.sub_group_by))
    {
        return Ok(());
    }
    let members: HashSet<String> = sqlx::query(
        "SELECT memberships.user_id AS user_id FROM memberships \
         JOIN pages ON pages.workspace_id = memberships.workspace_id \
         WHERE pages.id = $1 AND memberships.role <> 'guest'",
    )
    .bind(database_id.to_string())
    .fetch_all(&mut **tx)
    .await?
    .iter()
    .map(|row| row.get("user_id"))
    .collect();
    let keep = |groups: &mut Vec<Option<String>>| {
        groups.retain(|group| group.as_ref().is_none_or(|id| members.contains(id)));
    };
    for config in configs {
        if by_person(config.group_by) {
            keep(&mut config.group_order);
            keep(&mut config.hidden_groups);
        }
        if by_person(config.sub_group_by) {
            keep(&mut config.sub_group_order);
            keep(&mut config.hidden_sub_groups);
        }
    }
    Ok(())
}
