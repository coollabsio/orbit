//! Drive in the workspace export archive and in the Orbit import: who sees what in an export, and a tree that
//! survives the trip into another workspace.

use std::collections::{BTreeMap, BTreeSet};
use std::io::Read;
use std::path::{Path, PathBuf};
use std::sync::Arc;

use crate::drive_fixture::Fixture;
use orbit_domain::WorkspaceRole;
use orbit_platform::{BlobStore, Id};
use orbit_server::orbit_import::{
    OrbitImportSelection, OrbitImportService, OrbitImportSettings, OrbitImportStatus,
    OrbitImportTreeDrive,
};
use orbit_server::task_import::JobRun;
use orbit_server::workspace_export::{ExportMode, WorkspaceExportService};
use serde_json::Value;
use tokio::io::AsyncReadExt;
use tokio_util::sync::CancellationToken;

/// Stores `bytes` as a blob of the fixture workspace and returns its id.
async fn store_blob(fixture: &Fixture, bytes: &[u8]) -> String {
    let finalization = fixture.uploads.begin_finalization().await;
    let prepared = finalization
        .prepare_bytes(fixture.workspace_id.parse().unwrap(), bytes)
        .await
        .unwrap();
    let mut transaction = fixture.db().immediate_transaction().await.unwrap();
    let blob = finalization
        .finalize_bytes_in_transaction(&mut transaction, &prepared)
        .await
        .unwrap();
    transaction.commit().await.unwrap();
    blob.id.to_string()
}

/// A file with `bytes` in `parent` of `drive`.
async fn file(fixture: &Fixture, drive: Id, parent: Option<Id>, name: &str, bytes: &[u8]) -> Id {
    let id = fixture.item(drive, parent, name, false).await;
    let blob = store_blob(fixture, bytes).await;
    sqlx::query(
        "UPDATE drive_items SET blob_id = $1, media_type = 'text/plain', byte_size = $2 WHERE id = $3",
    )
    .bind(blob)
    .bind(i64::try_from(bytes.len()).unwrap())
    .bind(id.to_string())
    .execute(fixture.db().pool())
    .await
    .unwrap();
    id
}

async fn set_item(fixture: &Fixture, item: Id, sql: &'static str) {
    sqlx::query(sql)
        .bind(item.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
}

/// Runs an export as `actor` and returns the entries of the archive.
async fn export(
    fixture: &Fixture,
    actor: &str,
    mode: ExportMode,
) -> (PathBuf, BTreeMap<String, Vec<u8>>) {
    let root = tempfile::tempdir().unwrap().keep();
    let service = WorkspaceExportService::new(
        (**fixture.db()).clone(),
        Arc::new(fixture.store.clone()) as Arc<dyn BlobStore>,
        fixture.storage.clone(),
        &root,
        "https://orbit.test",
    );
    let workspace: Id = fixture.workspace_id.parse().unwrap();
    let created = service
        .start(workspace, actor.parse().unwrap(), mode, "test")
        .await
        .unwrap();
    service
        .run(created.id, &CancellationToken::new())
        .await
        .unwrap();
    let path = root.join(format!("exports/{workspace}/{}.zip", created.id));
    let mut zip = zip::ZipArchive::new(std::fs::File::open(&path).unwrap()).unwrap();
    let mut entries = BTreeMap::new();
    for index in 0..zip.len() {
        let mut entry = zip.by_index(index).unwrap();
        let mut bytes = Vec::new();
        entry.read_to_end(&mut bytes).unwrap();
        entries.insert(entry.name().unwrap().into_owned(), bytes);
    }
    (path, entries)
}

fn json(entries: &BTreeMap<String, Vec<u8>>, path: &str) -> Value {
    serde_json::from_slice(
        entries
            .get(path)
            .unwrap_or_else(|| panic!("{path} is not in the archive")),
    )
    .unwrap()
}

/// `(kind, name)` of the exported drives.
fn drive_names(entries: &BTreeMap<String, Vec<u8>>) -> BTreeSet<(String, String)> {
    if !entries.contains_key("drive/drives.json") {
        return BTreeSet::new();
    }
    json(entries, "drive/drives.json")["drives"]
        .as_array()
        .unwrap()
        .iter()
        .map(|drive| {
            (
                drive["kind"].as_str().unwrap().to_owned(),
                drive["name"].as_str().unwrap_or("").to_owned(),
            )
        })
        .collect()
}

/// The names of every exported item.
fn item_names(entries: &BTreeMap<String, Vec<u8>>) -> BTreeSet<String> {
    let mut names = BTreeSet::new();
    for (path, bytes) in entries {
        if path.starts_with("drive/") && path.contains("/items-") {
            let items: Vec<Value> = serde_json::from_slice(bytes).unwrap();
            names.extend(
                items
                    .iter()
                    .map(|item| item["name"].as_str().unwrap().to_owned()),
            );
        }
    }
    names
}

fn member(email_of: &str) -> String {
    format!("{}@example.com", email_of.to_lowercase())
}

#[tokio::test]
async fn full_export_excludes_other_members_my_drive() {
    let fixture = Fixture::new().await;
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    let mine = fixture.personal_drive(&fixture.owner).await;
    file(&fixture, mine, None, "mine.txt", b"mine").await;
    let bobs = fixture.personal_drive(&bob).await;
    file(&fixture, bobs, None, "bob-secret.txt", b"secret").await;
    let team = fixture.shared_drive("Team", None).await;
    fixture.drive_member(team, &fixture.owner, "manager").await;
    file(&fixture, team, None, "plan.txt", b"plan").await;
    // The workspace owner is no member of this one, so it is not in the owner's export.
    let other = fixture.shared_drive("Other", None).await;
    fixture.drive_member(other, &bob, "manager").await;
    file(&fixture, other, None, "other.txt", b"other").await;

    let (_, entries) = export(&fixture, &fixture.owner.id, ExportMode::Full).await;

    assert_eq!(
        drive_names(&entries),
        BTreeSet::from([
            ("personal".to_owned(), String::new()),
            ("shared".to_owned(), "Team".to_owned()),
        ])
    );
    assert_eq!(
        item_names(&entries),
        BTreeSet::from(["mine.txt".to_owned(), "plan.txt".to_owned()])
    );
    assert!(entries.keys().all(|path| !path.contains(&bobs.to_string())));
    assert!(
        entries
            .values()
            .all(|bytes| !String::from_utf8_lossy(bytes).contains("bob-secret"))
    );
    // The files are in the archive once, under files/.
    assert!(
        entries
            .keys()
            .any(|path| path.starts_with("files/") && path.ends_with("/plan.txt"))
    );
    assert!(
        entries
            .get("README.txt")
            .is_some_and(|readme| String::from_utf8_lossy(readme).contains("drive/drives.json"))
    );
}

#[tokio::test]
async fn personal_export_has_only_my_drive() {
    let fixture = Fixture::new().await;
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    let mine = fixture.personal_drive(&bob).await;
    file(&fixture, mine, None, "bob.txt", b"bob").await;
    let owners = fixture.personal_drive(&fixture.owner).await;
    file(&fixture, owners, None, "owner-secret.txt", b"secret").await;
    let team = fixture.shared_drive("Team", None).await;
    fixture.drive_member(team, &bob, "editor").await;
    file(&fixture, team, None, "plan.txt", b"plan").await;

    let (_, entries) = export(&fixture, &bob.id, ExportMode::Personal).await;

    assert_eq!(
        drive_names(&entries),
        BTreeSet::from([("personal".to_owned(), String::new())])
    );
    assert_eq!(item_names(&entries), BTreeSet::from(["bob.txt".to_owned()]));
    assert!(
        entries
            .values()
            .all(|bytes| !String::from_utf8_lossy(bytes).contains("owner-secret"))
    );
}

#[tokio::test]
async fn export_skips_processing_items() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let keep = fixture.item(drive, None, "keep", true).await;
    file(&fixture, drive, Some(keep), "ok.txt", b"ok").await;
    let processing = fixture.item(drive, None, "processing.bin", false).await;
    set_item(
        &fixture,
        processing,
        "UPDATE drive_items SET status = 'processing' WHERE id = $1",
    )
    .await;
    let failed = fixture.item(drive, None, "failed.bin", false).await;
    set_item(
        &fixture,
        failed,
        "UPDATE drive_items SET status = 'failed' WHERE id = $1",
    )
    .await;
    let trashed = fixture.item(drive, None, "trashed", true).await;
    file(&fixture, drive, Some(trashed), "inside.txt", b"inside").await;
    set_item(
        &fixture,
        trashed,
        "UPDATE drive_items SET trashed_at = 1 WHERE id = $1",
    )
    .await;
    let gone = file(&fixture, drive, None, "gone.txt", b"gone").await;
    set_item(
        &fixture,
        gone,
        "UPDATE drive_items SET trashed_at = 1 WHERE id = $1",
    )
    .await;

    let (_, entries) = export(&fixture, &fixture.owner.id, ExportMode::Full).await;

    assert_eq!(
        item_names(&entries),
        BTreeSet::from(["keep".to_owned(), "ok.txt".to_owned()])
    );
    let files: Vec<&String> = entries
        .keys()
        .filter(|path| path.starts_with("files/"))
        .collect();
    assert_eq!(files.len(), 1, "{files:?}");
}

/// Uploads the archive at `zip` as the owner of `target` and scans it.
async fn scan(
    target: &Fixture,
    zip: &Path,
) -> (OrbitImportService, Id, Id, Id, Vec<OrbitImportTreeDrive>) {
    let root = tempfile::tempdir().unwrap().keep();
    let service = OrbitImportService::new(
        (**target.db()).clone(),
        target.uploads.clone(),
        target.storage.clone(),
        &root,
        OrbitImportSettings {
            app_key: Some([7; 32]),
            max_file_bytes: 1024 * 1024,
            max_archive_bytes: 64 * 1024 * 1024,
            allow_local: false,
        },
    );
    let workspace: Id = target.workspace_id.parse().unwrap();
    let owner: Id = target.owner.id.parse().unwrap();
    let upload = service.prepare_upload(workspace, owner).await.unwrap();
    std::fs::copy(zip, &upload.path).unwrap();
    let size = std::fs::metadata(zip).unwrap().len();
    let created = service
        .create_upload(workspace, owner, upload, size)
        .await
        .unwrap();
    service
        .run_fetch(created.id, &JobRun::default())
        .await
        .unwrap();
    let ready = service
        .get(workspace, owner, created.id, true)
        .await
        .unwrap();
    assert_eq!(ready.status, OrbitImportStatus::Ready, "{:?}", ready.error);
    (
        service,
        workspace,
        owner,
        created.id,
        ready.tree.unwrap().drives,
    )
}

async fn run_selected(
    service: &OrbitImportService,
    workspace: Id,
    owner: Id,
    import_id: Id,
    drive_ids: Vec<String>,
) {
    service
        .start(
            workspace,
            owner,
            import_id,
            OrbitImportSelection {
                drive_ids,
                ..OrbitImportSelection::default()
            },
        )
        .await
        .unwrap();
    service
        .run_import(import_id, &JobRun::default())
        .await
        .unwrap();
    let done = service
        .get(workspace, owner, import_id, false)
        .await
        .unwrap();
    assert_eq!(
        done.status,
        OrbitImportStatus::Completed,
        "{:?}",
        done.error
    );
}

/// Imports the archive at `zip` into `target` as its owner, with every drive of the archive selected.
async fn import(target: &Fixture, zip: &Path) -> (OrbitImportService, Id, Id) {
    let (service, workspace, owner, import_id, drives) = scan(target, zip).await;
    let drive_ids = drives.into_iter().map(|drive| drive.id).collect();
    run_selected(&service, workspace, owner, import_id, drive_ids).await;
    (service, workspace, import_id)
}

/// A copy of the archive whose manifest says it is a personal export, as a crafted upload would.
fn as_personal(zip: &Path) -> PathBuf {
    use std::io::Write;
    let mut reader = zip::ZipArchive::new(std::fs::File::open(zip).unwrap()).unwrap();
    let out = zip.with_extension("personal.zip");
    let mut writer = zip::ZipWriter::new(std::fs::File::create(&out).unwrap());
    for index in 0..reader.len() {
        let mut entry = reader.by_index(index).unwrap();
        let name = entry.name().unwrap().into_owned();
        let mut bytes = Vec::new();
        entry.read_to_end(&mut bytes).unwrap();
        if name == "manifest.json" {
            let mut manifest: Value = serde_json::from_slice(&bytes).unwrap();
            manifest["mode"] = Value::from("personal");
            bytes = serde_json::to_vec(&manifest).unwrap();
        }
        writer
            .start_file(name, zip::write::SimpleFileOptions::default())
            .unwrap();
        writer.write_all(&bytes).unwrap();
    }
    writer.finish().unwrap();
    out
}

/// `name` → (id, parent id) of the live items of the drives of `target`, by drive name (`My Drive` for a personal one).
async fn items_of(
    target: &Fixture,
    drive_name: &str,
) -> BTreeMap<String, (String, Option<String>)> {
    let rows: Vec<(String, String, Option<String>)> = sqlx::query_as(
        "SELECT drive_items.name, drive_items.id, drive_items.parent_id FROM drive_items \
         JOIN drives ON drives.id = drive_items.drive_id \
         WHERE drives.workspace_id = $1 AND drives.deleted_at IS NULL AND drive_items.trashed_at IS NULL \
         AND COALESCE(drives.name, 'My Drive') = $2",
    )
    .bind(&target.workspace_id)
    .bind(drive_name)
    .fetch_all(target.db().pool())
    .await
    .unwrap();
    rows.into_iter()
        .map(|(name, id, parent)| (name, (id, parent)))
        .collect()
}

async fn blob_bytes(target: &Fixture, item_id: &str) -> Vec<u8> {
    let key: String = sqlx::query_scalar(
        "SELECT attachment_blobs.storage_key FROM drive_items \
         JOIN attachment_blobs ON attachment_blobs.id = drive_items.blob_id WHERE drive_items.id = $1",
    )
    .bind(item_id)
    .fetch_one(target.db().pool())
    .await
    .unwrap();
    let mut reader = target.store.open(&key).await.unwrap();
    let mut bytes = Vec::new();
    reader.read_to_end(&mut bytes).await.unwrap();
    bytes
}

async fn members_of(target: &Fixture, drive_name: &str) -> BTreeSet<(String, String)> {
    let rows: Vec<(String, String)> = sqlx::query_as(
        "SELECT users.email, drive_members.role FROM drive_members \
         JOIN drives ON drives.id = drive_members.drive_id JOIN users ON users.id = drive_members.user_id \
         WHERE drives.workspace_id = $1 AND drives.name = $2",
    )
    .bind(&target.workspace_id)
    .bind(drive_name)
    .fetch_all(target.db().pool())
    .await
    .unwrap();
    rows.into_iter().collect()
}

async fn shares_of(target: &Fixture, item_id: &str) -> BTreeSet<(String, String)> {
    let rows: Vec<(String, String)> = sqlx::query_as(
        "SELECT users.email, drive_shares.role FROM drive_shares JOIN users ON users.id = drive_shares.user_id \
         WHERE drive_shares.item_id = $1",
    )
    .bind(item_id)
    .fetch_all(target.db().pool())
    .await
    .unwrap();
    rows.into_iter().collect()
}

fn pair(email: &str, role: &str) -> (String, String) {
    (member(email), role.to_owned())
}

#[tokio::test]
async fn export_import_roundtrip_keeps_tree_and_shares() {
    let source = Fixture::new().await;
    let bob = source.member("Bob", WorkspaceRole::Member).await;
    let carol = source.member("Carol", WorkspaceRole::Member).await;
    let mine = source.personal_drive(&source.owner).await;
    file(&source, mine, None, "mine.txt", b"mine bytes").await;
    let bobs = source.personal_drive(&bob).await;
    file(&source, bobs, None, "bob-secret.txt", b"secret").await;
    let team = source.shared_drive("Team", None).await;
    source.drive_member(team, &source.owner, "manager").await;
    source.drive_member(team, &bob, "editor").await;
    let docs = source.item(team, None, "docs", true).await;
    let sub = source.item(team, Some(docs), "sub", true).await;
    file(&source, team, Some(sub), "report.pdf", b"PDF-BYTES").await;
    file(&source, team, None, "notes.txt", b"notes bytes").await;
    source.share(docs, &carol, "viewer").await;
    let (zip, _) = export(&source, &source.owner.id, ExportMode::Full).await;

    let target = Fixture::new().await;
    target.member("Bob", WorkspaceRole::Member).await;
    target.member("Carol", WorkspaceRole::Member).await;
    let (_, _, _) = import(&target, &zip).await;

    let team_items = items_of(&target, "Team").await;
    assert_eq!(
        team_items.keys().cloned().collect::<BTreeSet<_>>(),
        BTreeSet::from(["docs", "sub", "report.pdf", "notes.txt"].map(str::to_owned))
    );
    let id = |name: &str| team_items[name].0.clone();
    assert_eq!(team_items["docs"].1, None);
    assert_eq!(team_items["sub"].1, Some(id("docs")));
    assert_eq!(team_items["report.pdf"].1, Some(id("sub")));
    assert_eq!(team_items["notes.txt"].1, None);
    // New ids, and the bytes of the files.
    assert_ne!(id("docs"), docs.to_string());
    assert_eq!(blob_bytes(&target, &id("report.pdf")).await, b"PDF-BYTES");
    assert_eq!(blob_bytes(&target, &id("notes.txt")).await, b"notes bytes");
    assert_eq!(
        members_of(&target, "Team").await,
        BTreeSet::from([pair("owner", "manager"), pair("bob", "editor")])
    );
    assert_eq!(
        shares_of(&target, &id("docs")).await,
        BTreeSet::from([pair("carol", "viewer")])
    );
    // The owner's My Drive; nobody else's.
    let personal = items_of(&target, "My Drive").await;
    assert_eq!(personal.keys().cloned().collect::<Vec<_>>(), ["mine.txt"]);
    assert_eq!(personal["mine.txt"].1, None);
    assert_eq!(
        blob_bytes(&target, &personal["mine.txt"].0).await,
        b"mine bytes"
    );
    let drives: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM drives WHERE workspace_id = $1")
        .bind(&target.workspace_id)
        .fetch_one(target.db().pool())
        .await
        .unwrap();
    assert_eq!(drives, 2);
}

#[tokio::test]
async fn import_into_existing_my_drive_merges_into_folder() {
    let source = Fixture::new().await;
    let mine = source.personal_drive(&source.owner).await;
    file(&source, mine, None, "mine.txt", b"from the archive").await;
    let pics = source.item(mine, None, "pics", true).await;
    file(&source, mine, Some(pics), "cat.txt", b"cat").await;
    let (zip, _) = export(&source, &source.owner.id, ExportMode::Full).await;

    let target = Fixture::new().await;
    let existing = target.personal_drive(&target.owner).await;
    let kept = file(&target, existing, None, "mine.txt", b"already here").await;
    import(&target, &zip).await;

    let personal: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM drives WHERE workspace_id = $1 AND kind = 'personal' AND deleted_at IS NULL",
    )
    .bind(&target.workspace_id)
    .fetch_one(target.db().pool())
    .await
    .unwrap();
    assert_eq!(personal, 1);
    let items = items_of(&target, "My Drive").await;
    let folder = items
        .iter()
        .find(|(name, (_, parent))| name.starts_with("Imported from") && parent.is_none())
        .map(|(_, (id, _))| id.clone())
        .expect("a folder named after the import");
    // The member's own file is untouched; the archive's files are inside the folder.
    let root_file: String = sqlx::query_scalar(
        "SELECT id FROM drive_items WHERE drive_id = $1 AND parent_id IS NULL AND name = 'mine.txt'",
    )
    .bind(existing.to_string())
    .fetch_one(target.db().pool())
    .await
    .unwrap();
    assert_eq!(root_file, kept.to_string());
    assert_eq!(
        blob_bytes(&target, &kept.to_string()).await,
        b"already here"
    );
    let inside: BTreeMap<String, String> = sqlx::query_as::<_, (String, String)>(
        "SELECT name, id FROM drive_items WHERE parent_id = $1 AND trashed_at IS NULL",
    )
    .bind(&folder)
    .fetch_all(target.db().pool())
    .await
    .unwrap()
    .into_iter()
    .collect();
    assert_eq!(
        inside.keys().cloned().collect::<Vec<_>>(),
        ["mine.txt", "pics"]
    );
    assert_eq!(
        blob_bytes(&target, &inside["mine.txt"]).await,
        b"from the archive"
    );
}

#[tokio::test]
async fn import_skips_unknown_and_guest_members() {
    let source = Fixture::new().await;
    let bob = source.member("Bob", WorkspaceRole::Member).await;
    let dave = source.member("Dave", WorkspaceRole::Member).await;
    let eve = source.member("Eve", WorkspaceRole::Member).await;
    let team = source.shared_drive("Team", None).await;
    source.drive_member(team, &source.owner, "manager").await;
    source.drive_member(team, &bob, "editor").await;
    source.drive_member(team, &dave, "editor").await;
    source.drive_member(team, &eve, "editor").await;
    let docs = source.item(team, None, "docs", true).await;
    source.share(docs, &bob, "commenter").await;
    source.share(docs, &dave, "viewer").await;
    source.share(docs, &eve, "viewer").await;
    let (zip, _) = export(&source, &source.owner.id, ExportMode::Full).await;

    let target = Fixture::new().await;
    target.member("Bob", WorkspaceRole::Member).await;
    // A guest here: no member row, no share.
    target.member("Dave", WorkspaceRole::Guest).await;
    import(&target, &zip).await;

    assert_eq!(
        members_of(&target, "Team").await,
        BTreeSet::from([pair("owner", "manager"), pair("bob", "editor")])
    );
    let docs = items_of(&target, "Team").await["docs"].0.clone();
    assert_eq!(
        shares_of(&target, &docs).await,
        BTreeSet::from([pair("bob", "commenter")])
    );
}

#[tokio::test]
async fn import_moves_items_deeper_than_max_depth_up() {
    let source = Fixture::new().await;
    let team = source.shared_drive("Deep", None).await;
    source.drive_member(team, &source.owner, "manager").await;
    let mut parent = None;
    let mut chain = Vec::new();
    for index in 1..=101 {
        let id = source.item(team, parent, &format!("d{index}"), true).await;
        chain.push(id);
        parent = Some(id);
    }
    file(&source, team, parent, "z.txt", b"deep").await;
    file(&source, team, parent, "d101", b"same name as the folder").await;
    let (zip, _) = export(&source, &source.owner.id, ExportMode::Full).await;

    let target = Fixture::new().await;
    import(&target, &zip).await;

    let items = items_of(&target, "Deep").await;
    assert_eq!(items.len(), 103, "{:?}", items.keys().collect::<Vec<_>>());
    let deepest: i64 = sqlx::query_scalar(
        "WITH RECURSIVE chain(id, depth) AS ( \
         SELECT drive_items.id, 1 FROM drive_items JOIN drives ON drives.id = drive_items.drive_id \
         WHERE drives.workspace_id = $1 AND drives.name = 'Deep' AND drive_items.parent_id IS NULL \
         UNION ALL SELECT child.id, chain.depth + 1 FROM drive_items AS child JOIN chain ON child.parent_id = chain.id) \
         SELECT CAST(MAX(depth) AS BIGINT) FROM chain",
    )
    .bind(&target.workspace_id)
    .fetch_one(target.db().pool())
    .await
    .unwrap();
    assert_eq!(deepest, 100);
    // What did not fit sits in the folder at depth 99, and a clashing name gets a suffix.
    let d99 = items["d99"].0.clone();
    assert_eq!(items["d101"].1, Some(d99.clone()));
    assert_eq!(items["z.txt"].1, Some(d99.clone()));
    assert_eq!(items["d101 (1)"].1, Some(d99));
    assert_eq!(blob_bytes(&target, &items["z.txt"].0).await, b"deep");
}

#[tokio::test]
async fn import_can_run_again_after_a_stop() {
    let source = Fixture::new().await;
    let mine = source.personal_drive(&source.owner).await;
    let docs = source.item(mine, None, "docs", true).await;
    file(&source, mine, Some(docs), "a.txt", b"a").await;
    let (zip, _) = export(&source, &source.owner.id, ExportMode::Full).await;

    let target = Fixture::new().await;
    import(&target, &zip).await;
    let before: i64 =
        sqlx::query_scalar("SELECT COUNT(*) FROM drive_items WHERE workspace_id = $1")
            .bind(&target.workspace_id)
            .fetch_one(target.db().pool())
            .await
            .unwrap();
    // The same archive again, as after a run that stopped: nothing is written twice.
    import(&target, &zip).await;
    let after: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM drive_items WHERE workspace_id = $1")
        .bind(&target.workspace_id)
        .fetch_one(target.db().pool())
        .await
        .unwrap();
    assert_eq!(before, 2);
    assert_eq!(after, before);
}

#[tokio::test]
async fn personal_import_lists_and_imports_only_my_drive() {
    let source = Fixture::new().await;
    let mine = source.personal_drive(&source.owner).await;
    file(&source, mine, None, "mine.txt", b"mine").await;
    let team = source.shared_drive("Team", None).await;
    source.drive_member(team, &source.owner, "manager").await;
    file(&source, team, None, "plan.txt", b"plan").await;
    let (full, _) = export(&source, &source.owner.id, ExportMode::Full).await;
    // A crafted upload: a personal manifest on an archive that holds a shared drive.
    let crafted = as_personal(&full);

    let target = Fixture::new().await;
    let (service, workspace, owner, import_id, drives) = scan(&target, &crafted).await;
    assert_eq!(
        drives
            .iter()
            .map(|drive| drive.kind.as_str())
            .collect::<Vec<_>>(),
        ["personal"]
    );
    let refused = service
        .start(
            workspace,
            owner,
            import_id,
            OrbitImportSelection {
                drive_ids: vec![team.to_string()],
                ..OrbitImportSelection::default()
            },
        )
        .await;
    assert!(refused.is_err());
    run_selected(
        &service,
        workspace,
        owner,
        import_id,
        drives.into_iter().map(|drive| drive.id).collect(),
    )
    .await;
    let shared: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM drives WHERE workspace_id = $1 AND kind = 'shared'",
    )
    .bind(&target.workspace_id)
    .fetch_one(target.db().pool())
    .await
    .unwrap();
    assert_eq!(shared, 0);
    assert_eq!(
        items_of(&target, "My Drive")
            .await
            .keys()
            .cloned()
            .collect::<Vec<_>>(),
        ["mine.txt"]
    );
}

#[tokio::test]
async fn personal_import_gives_the_importer_their_my_drive() {
    let source = Fixture::new().await;
    let bob = source.member("Bob", WorkspaceRole::Member).await;
    let mine = source.personal_drive(&bob).await;
    let docs = source.item(mine, None, "docs", true).await;
    file(&source, mine, Some(docs), "a.txt", b"bob's bytes").await;
    let (zip, _) = export(&source, &bob.id, ExportMode::Personal).await;

    // The importer is the target's owner, not Bob: the archive is their own upload.
    let target = Fixture::new().await;
    import(&target, &zip).await;

    let items = items_of(&target, "My Drive").await;
    assert_eq!(items.keys().cloned().collect::<Vec<_>>(), ["a.txt", "docs"]);
    assert_eq!(items["a.txt"].1, Some(items["docs"].0.clone()));
    assert_eq!(blob_bytes(&target, &items["a.txt"].0).await, b"bob's bytes");
    let (owner, creator): (String, String) = sqlx::query_as(
        "SELECT drives.owner_user_id, drive_items.created_by FROM drive_items \
         JOIN drives ON drives.id = drive_items.drive_id WHERE drive_items.id = $1",
    )
    .bind(&items["a.txt"].0)
    .fetch_one(target.db().pool())
    .await
    .unwrap();
    assert_eq!(owner, target.owner.id);
    assert_eq!(creator, target.owner.id);
}

#[tokio::test]
async fn import_gives_a_taken_name_a_suffix() {
    let source = Fixture::new().await;
    let team = source.shared_drive("Team", None).await;
    source.drive_member(team, &source.owner, "manager").await;
    let docs = source.item(team, None, "docs", true).await;
    file(&source, team, Some(docs), "a.txt", b"a").await;
    file(&source, team, Some(docs), "a (1).txt", b"a1").await;
    file(&source, team, None, "b.txt", b"b").await;
    let (zip, _) = export(&source, &source.owner.id, ExportMode::Full).await;

    let target = Fixture::new().await;
    import(&target, &zip).await;
    let items = items_of(&target, "Team").await;
    let drive: Id = sqlx::query_scalar::<_, String>("SELECT id FROM drives WHERE name = 'Team'")
        .fetch_one(target.db().pool())
        .await
        .unwrap()
        .parse()
        .unwrap();
    // The run stopped before the files; somebody uploaded files with their names meanwhile.
    for name in ["a.txt", "a (1).txt", "b.txt"] {
        sqlx::query("DELETE FROM drive_items WHERE id = $1")
            .bind(&items[name].0)
            .execute(target.db().pool())
            .await
            .unwrap();
    }
    let docs: Id = items["docs"].0.parse().unwrap();
    target.item(drive, Some(docs), "A.txt", false).await;
    target.item(drive, None, "b.txt", false).await;
    import(&target, &zip).await;

    let items = items_of(&target, "Team").await;
    assert!(items.contains_key("b (1).txt"), "{items:?}");
    assert_eq!(blob_bytes(&target, &items["b (1).txt"].0).await, b"b");
    let mut inside = Vec::new();
    for (name, (id, parent)) in &items {
        if *parent == Some(docs.to_string()) && name != "A.txt" {
            inside.push(blob_bytes(&target, id).await);
        }
    }
    inside.sort();
    assert_eq!(inside, [b"a".to_vec(), b"a1".to_vec()]);
}

#[tokio::test]
async fn import_leaves_a_folder_that_moved_to_another_drive_alone() {
    let source = Fixture::new().await;
    let mine = source.personal_drive(&source.owner).await;
    file(&source, mine, None, "mine.txt", b"mine").await;
    let team = source.shared_drive("Team", None).await;
    source.drive_member(team, &source.owner, "manager").await;
    let docs = source.item(team, None, "docs", true).await;
    file(&source, team, Some(docs), "a.txt", b"a").await;
    let (zip, _) = export(&source, &source.owner.id, ExportMode::Full).await;

    let target = Fixture::new().await;
    target.personal_drive(&target.owner).await;
    import(&target, &zip).await;
    // The files went; the folder and the merge folder moved to another drive.
    let other = target.shared_drive("Other", None).await;
    sqlx::query("DELETE FROM drive_items WHERE kind = 'file'")
        .execute(target.db().pool())
        .await
        .unwrap();
    sqlx::query("UPDATE drive_items SET drive_id = $1")
        .bind(other.to_string())
        .execute(target.db().pool())
        .await
        .unwrap();
    import(&target, &zip).await;

    let files: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM drive_items WHERE kind = 'file'")
        .fetch_one(target.db().pool())
        .await
        .unwrap();
    assert_eq!(files, 0);
    assert_eq!(items_of(&target, "Other").await.len(), 2);
}
