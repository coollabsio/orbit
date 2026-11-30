//! The Drive side of an import. A shared drive is created again with its members (matched by email; a person without
//! an account here, a guest or a suspended member is left out, and the importer becomes a manager). A My Drive goes to
//! the member it belongs to (the importer, in a personal import); when that member has a My Drive already (there is only
//! one), the items go into a new folder named after the import. Folders and files get new ids, parents before children
//! (the archive lists them in that order); names are validated and made unique among the items already there. An item
//! deeper than [`MAX_DEPTH`] is moved up into the deepest folder that fits instead of being left out. Shares are matched
//! by email like members.
//!
//! The file bytes are copied out of the archive to a temporary file, staged and hashed outside any write transaction;
//! rows go in with multi-row inserts, about [`BATCH_ROWS`] to a transaction. Each source drive and item records a link
//! in `orbit_import_links` in the same transaction as its row, so a run that stops can run again and finds what is
//! done. Nothing is announced: no notice, no live event.

use std::collections::{HashMap, HashSet};

use orbit_platform::{
    Id, PreparedUpload, Row, SqlBuilder, StagedUpload, TimestampMillis, UploadError,
};

use super::archive::{self, Archive, ArchiveError};
use super::model::{self, DriveItem, Person};
use super::tasks::source_time;
use super::{OrbitImportService, OrbitImportTreeDrive, Run, StoredFailure, record_link_in};
use crate::drive::access::DriveRole;
use crate::drive::download::normalize_media_type;
use crate::drive::finalize::media_type;
use crate::drive::items::{MAX_DEPTH, item_name, name_key, parent_key, unique_name_with};
use crate::notion::import::clamp;
use crate::task_import::{Failure, stopped};
use crate::workspace_export::ExportMode;

/// Rows of one write transaction.
const BATCH_ROWS: usize = 200;
/// Files of one write transaction: the staged bytes of a batch wait on disk until it commits.
const BATCH_FILES: usize = 16;
/// Staged bytes of one write transaction.
const BATCH_BYTES: u64 = 1024 * 1024 * 1024;
/// Files left out that the report names.
const MAX_SKIPPED_LISTED: usize = 200;
/// Rows of one multi-row statement of shares: 5 binds each.
const SHARE_ROWS: usize = 500;
const ITEM_NAME_CHARS: usize = 255;
const DRIVE_NAME_CHARS: usize = 100;

fn items_prefix(drive_id: &str) -> String {
    format!("drive/{drive_id}/items-")
}

/// The drives of the archive with their item counts. Blocking.
pub(super) fn tree(
    archive: &Archive,
    mode: ExportMode,
) -> Result<Vec<OrbitImportTreeDrive>, ArchiveError> {
    if archive.size("drive/drives.json").is_none() {
        return Ok(Vec::new());
    }
    let index: model::DriveIndex = archive.read_json("drive/drives.json")?;
    let mut drives = Vec::new();
    for drive in index.drives {
        // A personal archive holds only the member's My Drive; a crafted one does not bring a shared drive.
        if drive.id.is_empty() || (mode == ExportMode::Personal && drive.kind != "personal") {
            continue;
        }
        let mut item_count = 0;
        for path in archive.paths(&items_prefix(&drive.id), ".json") {
            let items: Vec<DriveItem> = archive.read_json(&path)?;
            item_count += items.len() as u64;
        }
        let name = if drive.kind == "personal" {
            "My Drive".to_owned()
        } else {
            clamp(drive.name.as_deref().unwrap_or(""), DRIVE_NAME_CHARS, 400)
        };
        let owner_name = if drive.kind == "personal" {
            drive
                .owner
                .as_ref()
                .and_then(|owner| owner.name.as_deref())
                .map(|owner| clamp(owner, DRIVE_NAME_CHARS, 400))
                .filter(|owner| !owner.trim().is_empty())
        } else {
            None
        };
        drives.push(OrbitImportTreeDrive {
            id: drive.id,
            kind: drive.kind,
            name,
            owner_name,
            item_count,
        });
    }
    Ok(drives)
}

/// Where the children of a source folder go.
#[derive(Clone, Copy)]
struct Slot {
    /// `None` for the top of the drive.
    id: Option<Id>,
    /// Folders from the top of the drive to this one; 0 for the top itself.
    depth: i64,
    /// The folder this one sits in, for items that no longer fit below it.
    parent: Option<Id>,
}

struct DriveState {
    drive_id: Id,
    /// The member whose My Drive this is.
    owner: Option<Id>,
    root: Slot,
    folders: HashMap<String, Slot>,
}

/// One folder or file waiting for its transaction.
struct Pending {
    source_id: String,
    id: Id,
    parent: Option<Id>,
    folder: bool,
    name: String,
    declared_type: Option<String>,
    created_by: Id,
    updated_by: Id,
    created_at: i64,
    updated_at: i64,
    staged: Option<StagedUpload>,
    /// `(user, role, shared by)`.
    shares: Vec<(Id, &'static str, Id)>,
}

struct Insert {
    id: Id,
    parent: Option<Id>,
    folder: bool,
    name: String,
    blob_id: Option<Id>,
    media_type: Option<String>,
    size: i64,
    created_by: Id,
    updated_by: Id,
    created_at: i64,
    updated_at: i64,
}

pub(super) async fn import_drives(
    service: &OrbitImportService,
    run: &mut Run,
) -> Result<(), Failure> {
    if run.selection.drive_ids.is_empty() {
        return Ok(());
    }
    let selected = run.selection.drive_ids.clone();
    let index = archive::blocking(&run.archive, |archive| {
        if archive.size("drive/drives.json").is_none() {
            return Ok(model::DriveIndex::default());
        }
        archive.read_json::<model::DriveIndex>("drive/drives.json")
    })
    .await?;
    let manifest = archive::blocking(&run.archive, Archive::manifest).await?;
    let max_file: i64 =
        sqlx::query_scalar("SELECT drive_max_file_bytes FROM instance_settings WHERE id = 1")
            .fetch_one(service.database().pool())
            .await?;
    let max_file = u64::try_from(max_file).unwrap_or(0);
    // The items count toward the progress once, not again when the job runs after a stop.
    if run.report.drive_items_planned == 0 {
        let mode = run.mode;
        let counts = archive::blocking(&run.archive, move |archive| tree(archive, mode)).await?;
        let planned: u64 = counts
            .iter()
            .filter(|drive| selected.contains(&drive.id))
            .map(|drive| drive.item_count)
            .sum();
        run.report.drive_items_planned = planned.max(1);
        sqlx::query("UPDATE orbit_imports SET total = total + $1, updated_at = $2 WHERE id = $3")
            .bind(i64::try_from(planned).unwrap_or(i64::MAX))
            .bind(TimestampMillis::now().as_millis())
            .bind(run.import_id.to_string())
            .execute(service.database().pool())
            .await?;
        service.save_report(run).await?;
    }
    for drive in index.drives {
        if !selected.contains(&drive.id)
            || (run.mode == ExportMode::Personal && drive.kind != "personal")
        {
            continue;
        }
        if service.should_stop(run).await? {
            return stopped(&run.job);
        }
        match import_drive(service, run, &drive, &manifest.workspace_name, max_file).await {
            Ok(()) => {}
            Err(Failure::Item(message)) => {
                tracing::warn!(drive = %drive.id, %message, "a drive could not be imported");
            }
            Err(other) => return Err(other),
        }
    }
    Ok(())
}

async fn import_drive(
    service: &OrbitImportService,
    run: &mut Run,
    drive: &model::Drive,
    workspace_name: &str,
    max_file: u64,
) -> Result<(), Failure> {
    let Some(mut state) = ensure_drive(service, run, drive, workspace_name).await? else {
        return Ok(());
    };
    let mut pending: Vec<Pending> = Vec::new();
    for path in run.archive.paths(&items_prefix(&drive.id), ".json") {
        let read_path = path.clone();
        let items: Vec<DriveItem> =
            archive::blocking(&run.archive, move |archive| archive.read_json(&read_path))
                .await
                .map_err(|error| Failure::Item(error.to_string()))?;
        let ids: Vec<&str> = items.iter().map(|item| item.id.as_str()).collect();
        let existing = existing_items(service, run, state.drive_id, &ids).await?;
        for item in &items {
            if service.should_stop(run).await? {
                flush(service, run, &state, &mut pending).await?;
                return stopped(&run.job);
            }
            let Some(parent_slot) = (match &item.parent_id {
                None => Some(state.root),
                Some(parent) => state.folders.get(parent).copied(),
            }) else {
                tracing::warn!(item = %item.id, "a drive item was left out: its folder was not imported");
                continue;
            };
            let folder = item.kind == "folder";
            if item.id.is_empty() || (!folder && item.kind != "file") {
                continue;
            }
            if let Some((id, parent, here)) = existing.get(&item.id) {
                // Trashed or moved to another drive since an earlier run: left there, with what was in it.
                if folder && *here {
                    let depth = if *parent == parent_slot.id {
                        parent_slot.depth + 1
                    } else {
                        parent_slot.depth
                    };
                    state.folders.insert(
                        item.id.clone(),
                        Slot {
                            id: Some(*id),
                            depth,
                            parent: *parent,
                        },
                    );
                }
                continue;
            }
            let Some(name) = valid_name(&item.name, ITEM_NAME_CHARS) else {
                tracing::warn!(item = %item.id, "a drive item was left out: its name is not valid");
                continue;
            };
            let (parent, depth) = if parent_slot.depth + 1 > MAX_DEPTH {
                (parent_slot.parent, parent_slot.depth)
            } else {
                (parent_slot.id, parent_slot.depth + 1)
            };
            let staged = if folder {
                None
            } else {
                match stage_file(service, run, item, &name, max_file).await? {
                    Some(staged) => Some(staged),
                    None => continue,
                }
            };
            let id = Id::new_v7();
            if folder {
                state.folders.insert(
                    item.id.clone(),
                    Slot {
                        id: Some(id),
                        depth,
                        parent,
                    },
                );
            }
            let created_by = person(run, item.created_by.as_ref());
            let updated_by = item
                .updated_by
                .as_ref()
                .map_or(created_by, |_| person(run, item.updated_by.as_ref()));
            let mut shares = Vec::new();
            for share in &item.shares {
                let Some(user) = share
                    .user
                    .as_ref()
                    .and_then(|user| run.member(&user.id, user.name.as_deref()))
                else {
                    continue;
                };
                let Some(role) = role(&share.role, false) else {
                    continue;
                };
                if Some(user) != state.owner {
                    shares.push((user, role, person(run, share.shared_by.as_ref())));
                }
            }
            pending.push(Pending {
                source_id: item.id.clone(),
                id,
                parent,
                folder,
                name,
                declared_type: item.media_type.clone(),
                created_by,
                updated_by,
                created_at: source_time(&item.created_at).as_millis(),
                updated_at: source_time(&item.updated_at).as_millis(),
                staged,
                shares,
            });
            let files = pending.iter().filter(|row| row.staged.is_some()).count();
            let bytes: u64 = pending
                .iter()
                .filter_map(|row| row.staged.as_ref())
                .map(|staged| staged.size_bytes)
                .sum();
            if pending.len() >= BATCH_ROWS || files >= BATCH_FILES || bytes >= BATCH_BYTES {
                flush(service, run, &state, &mut pending).await?;
            }
        }
        flush(service, run, &state, &mut pending).await?;
    }
    Ok(())
}

/// A role of the archive as the stored name; never the owner, and a manager only where `manager` is allowed.
fn role(value: &str, manager: bool) -> Option<&'static str> {
    DriveRole::parse(value)
        .filter(|role| *role != DriveRole::Owner && (manager || *role != DriveRole::Manager))
        .map(DriveRole::as_str)
}

/// Who an imported record names: the member here with that person's email, else the importer. In a personal import
/// the archive is the importer's own upload, so the importer is everyone.
fn person(run: &mut Run, person: Option<&Person>) -> Id {
    if run.mode == ExportMode::Personal {
        return run.user_id;
    }
    person
        .and_then(|person| run.member(&person.id, person.name.as_deref()))
        .unwrap_or(run.user_id)
}

/// The name as an item name: valid as it is, else with `/` and control characters replaced and cut to length.
fn valid_name(name: &str, limit: usize) -> Option<String> {
    if let Ok(valid) = item_name(name) {
        return Some(valid);
    }
    let cleaned: String = name
        .chars()
        .map(|c| if c == '/' || c.is_control() { '_' } else { c })
        .take(limit)
        .collect();
    item_name(&cleaned).ok()
}

/// The new ids of the page's items that an earlier run imported, with the folder each sits in and whether it is
/// still in `drive_id` and not in the trash.
async fn existing_items(
    service: &OrbitImportService,
    run: &Run,
    drive_id: Id,
    ids: &[&str],
) -> Result<HashMap<String, (Id, Option<Id>, bool)>, Failure> {
    if ids.is_empty() {
        return Ok(HashMap::new());
    }
    let mut query = SqlBuilder::new(
        "SELECT orbit_import_links.source_id, drive_items.id, drive_items.drive_id, drive_items.parent_id, \
         drive_items.trashed_at FROM orbit_import_links \
         JOIN drive_items ON drive_items.id = orbit_import_links.orbit_id \
         WHERE orbit_import_links.workspace_id = ",
    );
    query
        .push_bind(run.workspace_id.to_string())
        .push(" AND orbit_import_links.source_workspace_id = ")
        .push_bind(run.source_workspace_id.clone())
        .push(" AND orbit_import_links.scope = ")
        .push_bind(run.link_scope.clone())
        .push(" AND orbit_import_links.kind = 'drive_item' AND orbit_import_links.source_id IN (");
    {
        let mut list = query.separated(", ");
        for id in ids {
            list.push_bind(id.to_string());
        }
    }
    query.push(")");
    let mut found = HashMap::new();
    for row in query.build().fetch_all(service.database().pool()).await? {
        let Ok(id) = row.get::<String, _>("id").parse::<Id>() else {
            continue;
        };
        let parent = row
            .get::<Option<String>, _>("parent_id")
            .and_then(|parent| parent.parse::<Id>().ok());
        let here = row.get::<Option<i64>, _>("trashed_at").is_none()
            && row.get::<String, _>("drive_id") == drive_id.to_string();
        found.insert(row.get("source_id"), (id, parent, here));
    }
    Ok(found)
}

/// The drive the items go to, created (with its members) the first time. `None` when the drive is left out.
async fn ensure_drive(
    service: &OrbitImportService,
    run: &mut Run,
    drive: &model::Drive,
    workspace_name: &str,
) -> Result<Option<DriveState>, Failure> {
    let personal = drive.kind == "personal";
    if !personal && drive.kind != "shared" {
        return Ok(None);
    }
    let owner = if !personal {
        None
    } else if run.mode == ExportMode::Personal {
        Some(run.user_id)
    } else {
        drive
            .owner
            .as_ref()
            .and_then(|owner| run.member(&owner.id, owner.name.as_deref()))
    };
    if personal && owner.is_none() {
        tracing::warn!(drive = %drive.id, "a My Drive was left out: its owner has no account here");
        return Ok(None);
    }
    let root_source = format!("{}#root", drive.id);
    // A drive that was deleted since an earlier run is made again; it gets nothing from this run otherwise.
    let linked = match service.linked(run, "drive", &drive.id).await? {
        Some(drive_id) => {
            let live: i64 = sqlx::query_scalar(
                "SELECT COUNT(*) FROM drives WHERE id = $1 AND deleted_at IS NULL",
            )
            .bind(drive_id.to_string())
            .fetch_one(service.database().pool())
            .await?;
            (live > 0).then_some(drive_id)
        }
        None => None,
    };
    if let Some(drive_id) = linked {
        let root = match service.linked(run, "drive_item", &root_source).await? {
            Some(folder) => {
                // The folder of a merge that was trashed or moved to another drive since: the drive is left alone,
                // not filled again.
                let live: i64 = sqlx::query_scalar(
                    "SELECT COUNT(*) FROM drive_items WHERE id = $1 AND drive_id = $2 AND trashed_at IS NULL",
                )
                .bind(folder.to_string())
                .bind(drive_id.to_string())
                .fetch_one(service.database().pool())
                .await?;
                if live == 0 {
                    tracing::warn!(drive = %drive.id, "a drive was left out: its import folder is in the trash or another drive");
                    return Ok(None);
                }
                Slot {
                    id: Some(folder),
                    depth: 1,
                    parent: None,
                }
            }
            None => Slot {
                id: None,
                depth: 0,
                parent: None,
            },
        };
        return Ok(Some(DriveState {
            drive_id,
            owner,
            root,
            folders: HashMap::new(),
        }));
    }

    let now = TimestampMillis::now().as_millis();
    // Members are matched before the transaction: the lookup records unmatched people in the report.
    let mut members: Vec<(Id, &'static str)> = Vec::new();
    if !personal {
        for member in &drive.members {
            let Some(user) = member
                .user
                .as_ref()
                .and_then(|user| run.member(&user.id, user.name.as_deref()))
            else {
                continue;
            };
            let Some(role) = role(&member.role, true) else {
                continue;
            };
            if user != run.user_id {
                members.push((user, role));
            }
        }
    }
    let project = match &drive.project_id {
        Some(project) if !personal => service.linked(run, "project", project).await?,
        _ => None,
    };
    let mut tx = service
        .database()
        .workspace_transaction(run.workspace_id)
        .await?;
    let mut root = Slot {
        id: None,
        depth: 0,
        parent: None,
    };
    let drive_id = match owner {
        Some(owner) => {
            let id = Id::new_v7();
            let inserted = sqlx::query(
                "INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, created_at, updated_at, version) \
                 VALUES ($1, $2, 'personal', $3, $3, $4, $4, 0) ON CONFLICT DO NOTHING",
            )
            .bind(id.to_string())
            .bind(run.workspace_id.to_string())
            .bind(owner.to_string())
            .bind(now)
            .execute(&mut *tx)
            .await?
            .rows_affected();
            if inserted == 1 {
                id
            } else {
                // The member has a My Drive: the items go into a folder of it.
                let existing: String = sqlx::query_scalar(
                    "SELECT id FROM drives WHERE workspace_id = $1 AND kind = 'personal' AND owner_user_id = $2 \
                     AND deleted_at IS NULL",
                )
                .bind(run.workspace_id.to_string())
                .bind(owner.to_string())
                .fetch_one(&mut *tx)
                .await?;
                let existing: Id = existing
                    .parse()
                    .map_err(|_| Failure::Fatal("Stored drive data is invalid.".to_owned()))?;
                let wanted = valid_name(
                    &format!("Imported from {}", clamp(workspace_name, 80, 320)),
                    ITEM_NAME_CHARS,
                )
                .unwrap_or_else(|| "Imported drive".to_owned());
                let name = unique_name_with(&mut tx, existing, None, &wanted, false).await?;
                let folder = Id::new_v7();
                insert_rows(
                    &mut tx,
                    run,
                    existing,
                    &[Insert {
                        id: folder,
                        parent: None,
                        folder: true,
                        name,
                        blob_id: None,
                        media_type: None,
                        size: 0,
                        created_by: owner,
                        updated_by: owner,
                        created_at: now,
                        updated_at: now,
                    }],
                )
                .await?;
                record_link_in(
                    &mut *tx,
                    run.workspace_id,
                    &run.source_workspace_id,
                    &run.link_scope,
                    "drive_item",
                    &root_source,
                    folder,
                )
                .await?;
                root = Slot {
                    id: Some(folder),
                    depth: 1,
                    parent: None,
                };
                existing
            }
        }
        None => {
            let id = Id::new_v7();
            let name = valid_name(drive.name.as_deref().unwrap_or(""), DRIVE_NAME_CHARS)
                .unwrap_or_else(|| "Imported drive".to_owned());
            // A project has at most one drive.
            let project = match project {
                Some(project) => {
                    let taken: i64 = sqlx::query_scalar(
                        "SELECT COUNT(*) FROM drives WHERE project_id = $1 AND deleted_at IS NULL",
                    )
                    .bind(project.to_string())
                    .fetch_one(&mut *tx)
                    .await?;
                    (taken == 0).then_some(project)
                }
                None => None,
            };
            sqlx::query(
                "INSERT INTO drives (id, workspace_id, kind, name, project_id, created_by, created_at, updated_at, \
                 version) VALUES ($1, $2, 'shared', $3, $4, $5, $6, $6, 0)",
            )
            .bind(id.to_string())
            .bind(run.workspace_id.to_string())
            .bind(name)
            .bind(project.map(|project| project.to_string()))
            .bind(run.user_id.to_string())
            .bind(now)
            .execute(&mut *tx)
            .await?;
            members.insert(0, (run.user_id, "manager"));
            let mut query = SqlBuilder::new(
                "INSERT INTO drive_members (drive_id, user_id, role, added_by, created_at) VALUES ",
            );
            for (index, (user, role)) in members.iter().enumerate() {
                if index > 0 {
                    query.push(", ");
                }
                query
                    .push("(")
                    .push_bind(id.to_string())
                    .push(", ")
                    .push_bind(user.to_string())
                    .push(", ")
                    .push_bind(*role)
                    .push(", ")
                    .push_bind(run.user_id.to_string())
                    .push(", ")
                    .push_bind(now)
                    .push(")");
            }
            query.push(" ON CONFLICT (drive_id, user_id) DO NOTHING");
            query.build().execute(&mut *tx).await?;
            id
        }
    };
    record_link_in(
        &mut *tx,
        run.workspace_id,
        &run.source_workspace_id,
        &run.link_scope,
        "drive",
        &drive.id,
        drive_id,
    )
    .await?;
    tx.commit().await?;
    run.report.created.drives += 1;
    Ok(Some(DriveState {
        drive_id,
        owner,
        root,
        folders: HashMap::new(),
    }))
}

/// Logs a file that is left out and lists it in the report (the first [`MAX_SKIPPED_LISTED`]).
fn skip_file(run: &mut Run, item: &DriveItem, reason: &str) {
    tracing::warn!(item = %item.id, reason, "a drive file was left out");
    if run.report.skipped_drive_files.len() < MAX_SKIPPED_LISTED {
        run.report.skipped_drive_files.push(StoredFailure {
            title: clamp(&item.name, 255, 1_000),
            error: reason.to_owned(),
        });
    }
}

/// Copies the file out of the archive and stages it with its exact bytes. `None` when it is left out: no bytes in
/// the archive, too large or unreadable.
async fn stage_file(
    service: &OrbitImportService,
    run: &mut Run,
    item: &DriveItem,
    name: &str,
    max_file: u64,
) -> Result<Option<StagedUpload>, Failure> {
    let Some(path) = item
        .path
        .as_deref()
        .filter(|path| path.starts_with("files/"))
    else {
        skip_file(run, item, "The archive has no bytes for this file.");
        return Ok(None);
    };
    match run.archive.size(path) {
        Some(size) if size <= max_file => {}
        Some(_) => {
            skip_file(
                run,
                item,
                "The file is larger than the Drive file size limit.",
            );
            return Ok(None);
        }
        None => {
            skip_file(run, item, "The file is not in the archive.");
            return Ok(None);
        }
    }
    let uploads = &service.inner.uploads;
    let temporary = uploads
        .temporary_path_for(Id::new_v7())
        .map_err(|error| Failure::Transient(error.to_string()))?;
    let (entry, destination) = (path.to_owned(), temporary.clone());
    match archive::blocking(&run.archive, move |archive| {
        archive.extract(&entry, &destination, max_file)
    })
    .await
    {
        Ok(_) => {}
        Err(error @ (ArchiveError::EntryTooLarge(..) | ArchiveError::Read(_))) => {
            skip_file(run, item, &format!("The file could not be read: {error}"));
            return Ok(None);
        }
        Err(error) => return Err(Failure::from(error)),
    }
    let staged = match uploads
        .stage_existing_file(run.workspace_id, run.user_id, name, &temporary)
        .await
    {
        Ok(staged) => Ok(staged),
        // A name the store refuses is not worth losing the file for.
        Err(_) => {
            uploads
                .stage_existing_file(run.workspace_id, run.user_id, "file", &temporary)
                .await
        }
    };
    let _ = tokio::fs::remove_file(&temporary).await;
    match staged {
        Ok(staged) => Ok(Some(staged)),
        Err(error) => {
            skip_file(run, item, &format!("The file could not be stored: {error}"));
            Ok(None)
        }
    }
}

/// Writes the pending rows in one transaction; the staged files of a failed batch are given up.
async fn flush(
    service: &OrbitImportService,
    run: &mut Run,
    state: &DriveState,
    pending: &mut Vec<Pending>,
) -> Result<(), Failure> {
    if pending.is_empty() {
        return Ok(());
    }
    let batch = std::mem::take(pending);
    let result = write_batch(service, run, state, &batch).await;
    match result {
        Ok(()) => Ok(()),
        Err(error) => {
            for row in &batch {
                if let Some(staged) = &row.staged {
                    let _ = service.inner.uploads.discard(staged).await;
                }
            }
            Err(error)
        }
    }
}

async fn write_batch(
    service: &OrbitImportService,
    run: &mut Run,
    state: &DriveState,
    batch: &[Pending],
) -> Result<(), Failure> {
    let uploads = &service.inner.uploads;
    let has_files = batch.iter().any(|row| row.staged.is_some());
    let mut left_out: Vec<usize> = Vec::new();
    let mut prepared: HashMap<usize, PreparedUpload> = HashMap::new();
    let written = async {
        for (index, row) in batch.iter().enumerate() {
            let Some(staged) = &row.staged else {
                continue;
            };
            // The storage's operation lock is held for one file at a time, so the uploads of this server go on
            // between the files. A blob that was reclaimed or changed meanwhile fails its finalize below.
            let finalization = uploads.begin_finalization().await;
            match finalization.prepare(staged).await {
                Ok(upload) => {
                    prepared.insert(index, upload);
                }
                Err(UploadError::StorageQuotaExceeded { .. }) => {
                    tracing::warn!(item = %row.source_id, "a drive file was left out: the storage quota is full");
                    left_out.push(index);
                }
                Err(error) => return Err(Failure::Transient(error.to_string())),
            }
        }
        let finalization = if has_files {
            Some(uploads.begin_finalization().await)
        } else {
            None
        };
        let now = service.database().database_now().await?;
        let mut tx = if has_files {
            service.database().immediate_transaction().await?
        } else {
            service
                .database()
                .workspace_transaction(run.workspace_id)
                .await?
        };
        let mut inserts: Vec<Insert> = Vec::new();
        let mut links: Vec<(&str, Id)> = Vec::new();
        let mut shares: Vec<(Id, Id, &'static str, Id)> = Vec::new();
        let mut taken = taken_names(&mut tx, state.drive_id, batch).await?;
        for (index, row) in batch.iter().enumerate() {
            if left_out.contains(&index) {
                continue;
            }
            let mut name = row.name.clone();
            // A sibling has the name (an upload, a moved item, an item that was moved up): it gets a suffix.
            if taken.contains(&(parent_key(row.parent), name_key(&name))) {
                insert_rows(&mut tx, run, state.drive_id, &inserts).await?;
                inserts.clear();
                name = unique_name_with(&mut tx, state.drive_id, row.parent, &name, !row.folder)
                    .await?;
            }
            taken.insert((parent_key(row.parent), name_key(&name)));
            let (mut blob_id, mut stored_type, mut size) = (None, None, 0);
            if let (Some(finalization), Some(staged), Some(upload)) =
                (&finalization, &row.staged, prepared.get(&index))
            {
                let blob = finalization
                    .finalize_blob_in_transaction(&mut tx, upload, now)
                    .await
                    .map_err(|error| Failure::Transient(error.to_string()))?;
                blob_id = Some(blob.id);
                size = i64::try_from(staged.size_bytes).unwrap_or(i64::MAX);
                let declared = row.declared_type.as_deref().map(normalize_media_type);
                stored_type = Some(media_type(&staged.detected_media_type, declared.as_deref()));
            }
            inserts.push(Insert {
                id: row.id,
                parent: row.parent,
                folder: row.folder,
                name,
                blob_id,
                media_type: stored_type,
                size,
                created_by: row.created_by,
                updated_by: row.updated_by,
                created_at: row.created_at,
                updated_at: row.updated_at,
            });
            links.push((row.source_id.as_str(), row.id));
            for (user, role, by) in &row.shares {
                shares.push((row.id, *user, role, *by));
            }
        }
        insert_rows(&mut tx, run, state.drive_id, &inserts).await?;
        for chunk in shares.chunks(SHARE_ROWS) {
            let mut query = SqlBuilder::new(
                "INSERT INTO drive_shares (item_id, user_id, role, shared_by, created_at) VALUES ",
            );
            for (index, (item, user, role, by)) in chunk.iter().enumerate() {
                if index > 0 {
                    query.push(", ");
                }
                query
                    .push("(")
                    .push_bind(item.to_string())
                    .push(", ")
                    .push_bind(user.to_string())
                    .push(", ")
                    .push_bind(*role)
                    .push(", ")
                    .push_bind(by.to_string())
                    .push(", ")
                    .push_bind(now.as_millis())
                    .push(")");
            }
            query.push(" ON CONFLICT (item_id, user_id) DO NOTHING");
            query.build().execute(&mut *tx).await?;
        }
        for chunk in links.chunks(SHARE_ROWS) {
            let mut query = SqlBuilder::new(
                "INSERT INTO orbit_import_links (workspace_id, source_workspace_id, scope, kind, source_id, orbit_id, \
                 created_at) VALUES ",
            );
            for (index, (source, orbit)) in chunk.iter().enumerate() {
                if index > 0 {
                    query.push(", ");
                }
                query
                    .push("(")
                    .push_bind(run.workspace_id.to_string())
                    .push(", ")
                    .push_bind(run.source_workspace_id.clone())
                    .push(", ")
                    .push_bind(run.link_scope.clone())
                    .push(", 'drive_item', ")
                    .push_bind(source.to_string())
                    .push(", ")
                    .push_bind(orbit.to_string())
                    .push(", ")
                    .push_bind(now.as_millis())
                    .push(")");
            }
            query.push(
                " ON CONFLICT (workspace_id, source_workspace_id, scope, kind, source_id) \
                 DO UPDATE SET orbit_id = EXCLUDED.orbit_id",
            );
            query.build().execute(&mut *tx).await?;
        }
        let committed = (batch.len() - left_out.len()) as u64;
        sqlx::query(
            "UPDATE orbit_imports SET done = done + $1, updated_at = $2 WHERE id = $3",
        )
        .bind(i64::try_from(committed).unwrap_or(i64::MAX))
        .bind(now.as_millis())
        .bind(run.import_id.to_string())
        .execute(&mut *tx)
        .await?;
        tx.commit().await?;
        Ok::<(), Failure>(())
    }
    .await;
    // The batch's lock is released: the blobs of a failed batch stop counting toward the quota, and files that were
    // left out are given up now.
    if written.is_err() && !prepared.is_empty() {
        let finalization = uploads.begin_finalization().await;
        for upload in prepared.values() {
            finalization.abandon_upload(upload).await;
        }
    }
    for index in &left_out {
        if let Some(staged) = &batch[*index].staged {
            let _ = uploads.discard(staged).await;
        }
    }
    for index in &left_out {
        if run.report.skipped_drive_files.len() < MAX_SKIPPED_LISTED {
            run.report.skipped_drive_files.push(StoredFailure {
                title: clamp(&batch[*index].name, 255, 1_000),
                error: "The workspace's storage quota is full.".to_owned(),
            });
        }
    }
    written?;
    run.report.created.drive_folders += batch
        .iter()
        .enumerate()
        .filter(|(index, row)| row.folder && !left_out.contains(index))
        .count() as u64;
    run.report.created.files += batch
        .iter()
        .enumerate()
        .filter(|(index, row)| row.staged.is_some() && !left_out.contains(index))
        .count() as u64;
    Ok(())
}

/// The names of the batch that live items already have in the folders it goes to, as `(parent key, name key)`.
async fn taken_names(
    tx: &mut sqlx::Transaction<'_, sqlx::Any>,
    drive_id: Id,
    batch: &[Pending],
) -> Result<HashSet<(String, String)>, sqlx::Error> {
    let parents: HashSet<String> = batch.iter().map(|row| parent_key(row.parent)).collect();
    let names: HashSet<String> = batch.iter().map(|row| name_key(&row.name)).collect();
    let mut query =
        SqlBuilder::new("SELECT parent_id, name_key FROM drive_items WHERE drive_id = ");
    query
        .push_bind(drive_id.to_string())
        .push(" AND trashed_at IS NULL");
    for (column, values) in [
        ("COALESCE(parent_id, '')", parents),
        ("name_key", names),
    ] {
        query.push(format_args!(" AND {column} IN ("));
        let mut list = query.separated(", ");
        for value in values {
            list.push_bind(value);
        }
        query.push(")");
    }
    Ok(query
        .build()
        .fetch_all(&mut **tx)
        .await?
        .iter()
        .map(|row| {
            (
                row.get::<Option<String>, _>("parent_id").unwrap_or_default(),
                row.get("name_key"),
            )
        })
        .collect())
}

async fn insert_rows(
    tx: &mut sqlx::Transaction<'_, sqlx::Any>,
    run: &Run,
    drive_id: Id,
    rows: &[Insert],
) -> Result<(), sqlx::Error> {
    if rows.is_empty() {
        return Ok(());
    }
    let mut query = SqlBuilder::new(
        "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, blob_id, \
         media_type, byte_size, status, created_by, updated_by, created_at, updated_at, version) VALUES ",
    );
    for (index, row) in rows.iter().enumerate() {
        if index > 0 {
            query.push(", ");
        }
        query
            .push("(")
            .push_bind(row.id.to_string())
            .push(", ")
            .push_bind(run.workspace_id.to_string())
            .push(", ")
            .push_bind(drive_id.to_string())
            .push(", ")
            .push_bind(row.parent.map(|parent| parent.to_string()))
            .push(", ")
            .push_bind(if row.folder { "folder" } else { "file" })
            .push(", ")
            .push_bind(row.name.clone())
            .push(", ")
            .push_bind(name_key(&row.name))
            .push(", ")
            .push_bind(row.blob_id.map(|blob| blob.to_string()))
            .push(", ")
            .push_bind(row.media_type.clone())
            .push(", ")
            .push_bind(row.size)
            .push(", 'ready', ")
            .push_bind(row.created_by.to_string())
            .push(", ")
            .push_bind(row.updated_by.to_string())
            .push(", ")
            .push_bind(row.created_at)
            .push(", ")
            .push_bind(row.updated_at)
            .push(", 0)");
    }
    query.build().execute(&mut **tx).await?;
    Ok(())
}
