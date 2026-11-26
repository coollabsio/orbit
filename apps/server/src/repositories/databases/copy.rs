//! Database data copied with pages: the properties, views, templates and values of a set of
//! pages, loaded for a duplicate or a backup and written back under new ids.

use std::collections::{HashMap, HashSet};

use orbit_platform::Row;
use orbit_platform::{Id, TimestampMillis};
use serde_json::Value;
use sqlx::{Any, Transaction};

use super::cells::{self, CellKey, NewCell};
use super::{
    DatabaseView, FileCopies, Property, PropertyKind, TemplateCopy, Views, insert_property,
    insert_view, page_error, parse_id, parse_value, properties_in_tx, raw_views,
};
use super::{files, relations, search, templates};
use crate::repositories::pages::PageError;

/// The database data of a set of pages, keyed by their original ids: the properties and views
/// of each database, and the values of each page.
#[derive(Default)]
pub(in crate::repositories) struct DatabaseData {
    pub properties: Vec<(Id, Property)>,
    pub views: Vec<(Id, DatabaseView)>,
    /// `(page, property, value_json)`.
    pub values: Vec<(Id, Id, String)>,
    /// The templates of the databases.
    pub templates: Vec<TemplateCopy>,
}

/// The live data of the databases in `databases` and the values of the pages in `pages`.
pub(in crate::repositories) async fn load_database_data(
    tx: &mut Transaction<'_, Any>,
    databases: &[Id],
    pages: impl Iterator<Item = Id>,
) -> Result<DatabaseData, PageError> {
    let mut data = DatabaseData {
        templates: templates::load_copies(tx, databases)
            .await
            .map_err(page_error)?,
        ..DatabaseData::default()
    };
    for database_id in databases {
        for property in properties_in_tx(tx, *database_id)
            .await
            .map_err(page_error)?
        {
            data.properties.push((*database_id, property));
        }
        for view in raw_views(tx, *database_id, Views::Own)
            .await
            .map_err(page_error)?
        {
            data.views.push((*database_id, view));
        }
    }
    for page_id in pages {
        let rows = sqlx::query(
            "SELECT property_id, value_json FROM page_property_values WHERE page_id = $1 ORDER BY property_id",
        )
        .bind(page_id.to_string())
        .fetch_all(&mut **tx)
        .await?;
        for row in rows {
            let property_id = parse_id(&row.get::<String, _>("property_id")).map_err(page_error)?;
            data.values
                .push((page_id, property_id, row.get::<String, _>("value_json")));
        }
    }
    Ok(data)
}

/// Writes `data` under the copies in `pages` (original id → copy id): properties and views get
/// new ids, views point at the copied properties, and values move to the copied property.
/// `copied` names properties copied before (rows put into a database copy that exists). A value
/// of a property that is in neither (a duplicated row stays in its database) keeps its property.
#[allow(clippy::too_many_arguments)]
async fn write_database_data(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    data: DatabaseData,
    pages: &HashMap<Id, Id>,
    copied: &HashMap<Id, Id>,
    files: &FileCopies,
    actor_id: Id,
    now: TimestampMillis,
) -> Result<HashMap<Id, Id>, PageError> {
    let DatabaseData {
        properties,
        views,
        values,
        templates,
    } = data;
    let property_ids = write_database_schema(
        tx,
        workspace_id,
        &properties,
        views,
        &templates,
        pages,
        copied,
        now,
    )
    .await?;
    write_row_values(
        tx,
        workspace_id,
        &properties,
        values,
        pages,
        &property_ids,
        files,
        actor_id,
        now,
    )
    .await?;
    Ok(property_ids)
}

/// The schema part of [`write_database_data`]: properties, templates and views. Returns the
/// property ids (original id → copy id), `copied` included.
#[allow(clippy::too_many_arguments)]
pub(in crate::repositories) async fn write_database_schema(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    properties: &[(Id, Property)],
    views: Vec<(Id, DatabaseView)>,
    templates: &[TemplateCopy],
    pages: &HashMap<Id, Id>,
    copied: &HashMap<Id, Id>,
    now: TimestampMillis,
) -> Result<HashMap<Id, Id>, PageError> {
    let mut property_ids = copied.clone();
    property_ids.extend(
        properties
            .iter()
            .map(|(_, property)| (property.id, Id::new_v7())),
    );
    for (database_id, property) in properties {
        let copy = Property {
            id: property_ids[&property.id],
            kind: relations::copied_kind(&property.kind, &property_ids),
            ..property.clone()
        };
        insert_property(tx, workspace_id, pages[database_id], &copy, now).await?;
    }
    templates::write_copies(tx, workspace_id, templates, pages, &property_ids, now)
        .await
        .map_err(page_error)?;
    for (database_id, mut view) in views {
        view.config.remap(&property_ids);
        templates::remap_default(&mut view.config, pages);
        view.id = Id::new_v7();
        insert_view(tx, workspace_id, pages[&database_id], None, &view, now)
            .await
            .map_err(page_error)?;
    }
    Ok(property_ids)
}

/// The row part of [`write_database_data`] for the copies in `pages`: the relation links of the
/// copied `properties`, the `values` (of pages in `pages`) under `property_ids`, and the search
/// text of the copied rows.
#[allow(clippy::too_many_arguments)]
pub(in crate::repositories) async fn write_row_values(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    properties: &[(Id, Property)],
    values: Vec<(Id, Id, String)>,
    pages: &HashMap<Id, Id>,
    property_ids: &HashMap<Id, Id>,
    files: &FileCopies,
    actor_id: Id,
    now: TimestampMillis,
) -> Result<(), PageError> {
    relations::copy_links(tx, workspace_id, properties, property_ids, pages, now)
        .await
        .map_err(page_error)?;
    // A value keeps its keys' meaning under the copied property; a value of a property that
    // was not copied is keyed by the live one.
    let mut kinds: HashMap<Id, PropertyKind> = properties
        .iter()
        .map(|(_, property)| (property.id, property.kind.clone()))
        .collect();
    let mut copies = Vec::with_capacity(values.len());
    for (page_id, property_id, value_json) in values {
        let Some(value_json) = files::remap_stored(value_json, page_id, files) else {
            continue;
        };
        if !kinds.contains_key(&property_id)
            && let Some((_, property)) = relations::property_by_id(tx, property_id)
                .await
                .map_err(page_error)?
        {
            kinds.insert(property_id, property.kind);
        }
        let key = kinds
            .get(&property_id)
            .ok_or(())
            .and_then(|kind| CellKey::of_stored(kind, &value_json))
            .unwrap_or(CellKey::None);
        copies.push(NewCell {
            page_id: pages[&page_id].to_string(),
            property_id: property_ids
                .get(&property_id)
                .unwrap_or(&property_id)
                .to_string(),
            value_json,
            key,
        });
    }
    cells::insert_many(tx, workspace_id, &copies, actor_id, now).await?;
    search::refresh_rows(tx, pages.values().copied())
        .await
        .map_err(page_error)?;
    Ok(())
}

/// Keeps only the values of `page_id` that fit `database_id`'s live properties: the property
/// still exists and the stored value parses against its current type (empty ones go too).
pub(in crate::repositories) async fn retain_fitting_values(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
    page_id: Id,
    values: &mut Vec<(Id, Id, String)>,
) -> Result<(), PageError> {
    let properties = properties_in_tx(tx, database_id)
        .await
        .map_err(page_error)?;
    values.retain(|(page, property_id, value_json)| {
        *page != page_id
            || properties
                .iter()
                .find(|property| property.id == *property_id)
                .is_some_and(|property| {
                    // A restored row gets a new number.
                    !matches!(property.kind, PropertyKind::UniqueId(_))
                        && serde_json::from_str::<Value>(value_json).is_ok_and(|raw| {
                            matches!(parse_value(&property.kind, &raw), Ok(Some(_)))
                        })
                })
    });
    Ok(())
}

/// Rows copied into a copy of their database that was made before (a batch of a large
/// duplicate): `properties` maps the database's properties to the copy's.
pub(in crate::repositories) struct RowsInto<'a> {
    pub database_id: Id,
    pub properties: &'a HashMap<Id, Id>,
}

/// Copies database data for a page duplicate: the properties and views of each database in
/// `databases` and the values of every copied page (`pages`: original id → copy id). With
/// `into`, the copied rows of that database get their values and relation links under the
/// copy's properties, and values of other properties are left out. Returns the copied property
/// ids (original id → copy id).
#[allow(clippy::too_many_arguments)]
pub(in crate::repositories) async fn copy_database_data(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    databases: &[Id],
    pages: &HashMap<Id, Id>,
    into: Option<&RowsInto<'_>>,
    files: &FileCopies,
    actor_id: Id,
    now: TimestampMillis,
) -> Result<HashMap<Id, Id>, PageError> {
    let mut data = load_database_data(tx, databases, pages.keys().copied()).await?;
    let Some(into) = into else {
        return write_database_data(
            tx,
            workspace_id,
            data,
            pages,
            &HashMap::new(),
            files,
            actor_id,
            now,
        )
        .await;
    };
    let ours: HashSet<Id> = data
        .properties
        .iter()
        .map(|(_, property)| property.id)
        .collect();
    data.values.retain(|(_, property, _)| {
        into.properties.contains_key(property) || ours.contains(property)
    });
    let ids = write_database_data(
        tx,
        workspace_id,
        data,
        pages,
        into.properties,
        files,
        actor_id,
        now,
    )
    .await?;
    let properties: Vec<(Id, Property)> = properties_in_tx(tx, into.database_id)
        .await
        .map_err(page_error)?
        .into_iter()
        .map(|property| (into.database_id, property))
        .collect();
    relations::copy_links(tx, workspace_id, &properties, into.properties, pages, now)
        .await
        .map_err(page_error)?;
    Ok(ids)
}
