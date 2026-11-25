mod drive_fixture;

use axum::http::StatusCode;
use drive_fixture::{Fixture, TestUser};
use image::ImageEncoder;
use orbit_domain::WorkspaceRole;
use orbit_platform::{Id, TimestampMillis};
use serde_json::{Value, json};

fn base(fixture: &Fixture) -> String {
    format!("/api/v1/workspaces/{}/drive", fixture.workspace_id)
}

async fn create_folder(
    fixture: &Fixture,
    user: &TestUser,
    drive: Id,
    parent: Option<Id>,
    name: &str,
) -> (StatusCode, Value) {
    fixture
        .request(
            "POST",
            &format!("{}/folders", base(fixture)),
            user,
            Some(json!({ "drive_id": drive.to_string(), "parent_id": parent.map(|p| p.to_string()), "name": name })),
        )
        .await
}

async fn list(
    fixture: &Fixture,
    user: &TestUser,
    drive: Id,
    parent: Option<Id>,
    extra: &str,
) -> (StatusCode, Value) {
    let parent = parent.map_or(String::new(), |p| format!("parent_id={p}&"));
    fixture
        .request(
            "GET",
            &format!("{}/drives/{drive}/items?{parent}{extra}", base(fixture)),
            user,
            None,
        )
        .await
}

async fn move_items(
    fixture: &Fixture,
    user: &TestUser,
    ids: &[Id],
    drive: Id,
    parent: Option<Id>,
) -> (StatusCode, Value) {
    let ids: Vec<String> = ids.iter().map(Id::to_string).collect();
    fixture
        .request(
            "POST",
            &format!("{}/items/move", base(fixture)),
            user,
            Some(json!({ "item_ids": ids, "drive_id": drive.to_string(), "parent_id": parent.map(|p| p.to_string()) })),
        )
        .await
}

fn names(body: &Value) -> Vec<String> {
    body["items"]
        .as_array()
        .unwrap()
        .iter()
        .map(|item| item["name"].as_str().unwrap().to_owned())
        .collect()
}

fn id_of(value: &Value) -> Id {
    value["id"].as_str().unwrap().parse().unwrap()
}

#[tokio::test]
async fn create_and_list_folder_children_sorted_folders_first() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    fixture.item(drive, None, "c.txt", false).await;
    fixture.item(drive, None, "z.txt", false).await;
    let (status, folder) = create_folder(&fixture, &fixture.owner, drive, None, "b").await;
    assert_eq!(status, StatusCode::CREATED, "{folder}");
    assert_eq!(folder["kind"], "folder");
    create_folder(&fixture, &fixture.owner, drive, None, "a").await;

    let (status, body) = list(&fixture, &fixture.owner, drive, None, "").await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(names(&body), ["a", "b", "c.txt", "z.txt"]);
    let (_, body) = list(&fixture, &fixture.owner, drive, None, "sort=name&desc=true").await;
    assert_eq!(names(&body), ["b", "a", "z.txt", "c.txt"]);
    let (status, _) = list(&fixture, &fixture.owner, drive, None, "sort=bogus").await;
    assert_eq!(status, StatusCode::BAD_REQUEST);
}

#[tokio::test]
async fn upload_with_existing_name_gets_suffix() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let (_, first) = create_folder(&fixture, &fixture.owner, drive, None, "Docs").await;
    let (_, second) = create_folder(&fixture, &fixture.owner, drive, None, "Docs").await;
    assert_eq!(first["name"], "Docs");
    assert_eq!(second["name"], "Docs (1)");
    let (_, third) = create_folder(&fixture, &fixture.owner, drive, None, "docs").await;
    assert_eq!(third["name"], "docs (2)");

    let (_, other) = create_folder(&fixture, &fixture.owner, drive, None, "Other").await;
    let parent = id_of(&other);
    create_folder(&fixture, &fixture.owner, drive, Some(parent), "Docs").await;
    let (_, again) = create_folder(&fixture, &fixture.owner, drive, Some(parent), "docs").await;
    assert_eq!(again["name"], "docs (1)");

    for bad in ["", "  ", "a/b", ".", "..", &"x".repeat(256)] {
        let (status, _) = create_folder(&fixture, &fixture.owner, drive, None, bad).await;
        assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{bad:?}");
    }
}

#[tokio::test]
async fn rename_to_taken_name_is_409() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let a = fixture.item(drive, None, "a", true).await;
    fixture.item(drive, None, "b", true).await;
    let path = format!("{}/items/{a}", base(&fixture));
    let (status, body) = fixture
        .request(
            "PATCH",
            &path,
            &fixture.owner,
            Some(json!({ "expected_version": 0, "name": "B" })),
        )
        .await;
    assert_eq!(status, StatusCode::CONFLICT, "{body}");
    assert_eq!(body["code"], "name_taken");
    let (status, body) = fixture
        .request(
            "PATCH",
            &path,
            &fixture.owner,
            Some(json!({ "expected_version": 5, "name": "c" })),
        )
        .await;
    assert_eq!(status, StatusCode::CONFLICT, "{body}");
    let (status, body) = fixture
        .request(
            "PATCH",
            &path,
            &fixture.owner,
            Some(json!({ "expected_version": 0, "name": "A2" })),
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["name"], "A2");
    assert_eq!(body["version"], 1);
}

#[tokio::test]
async fn move_into_descendant_is_422() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let a = fixture.item(drive, None, "a", true).await;
    let b = fixture.item(drive, Some(a), "b", true).await;
    let c = fixture.item(drive, Some(b), "c", true).await;
    for target in [a, b, c] {
        let (status, body) = move_items(&fixture, &fixture.owner, &[a], drive, Some(target)).await;
        assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{body}");
        assert_eq!(body["code"], "move_into_descendant");
    }
    let (status, body) = move_items(&fixture, &fixture.owner, &[c], drive, None).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["items"][0]["parent_id"], Value::Null);
}

#[tokio::test]
async fn move_renames_on_clash_and_skips_trashed() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let target = fixture.item(drive, None, "target", true).await;
    fixture.item(drive, Some(target), "same", true).await;
    let moving = fixture.item(drive, None, "Same", true).await;
    let (status, body) = move_items(&fixture, &fixture.owner, &[moving], drive, Some(target)).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["items"][0]["name"], "Same (1)");

    let gone = fixture.item(drive, None, "gone", true).await;
    sqlx::query("UPDATE drive_items SET trashed_at = $1 WHERE id = $2")
        .bind(TimestampMillis::now().as_millis())
        .bind(gone.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let (status, _) = move_items(&fixture, &fixture.owner, &[gone], drive, Some(target)).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn share_editor_cannot_move_share_root_or_out_of_drive() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let root = fixture.item(drive, None, "root", true).await;
    let inner = fixture.item(drive, Some(root), "inner", true).await;
    let leaf = fixture.item(drive, Some(root), "leaf", false).await;
    let outside = fixture.item(drive, None, "outside", true).await;
    let editor = fixture.member("Ed", WorkspaceRole::Member).await;
    fixture.share(root, &editor, "editor").await;

    // A target the editor cannot see is a 404; a second share is visible but outside the first share root.
    let (status, _) = move_items(&fixture, &editor, &[leaf], drive, Some(outside)).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    let other = fixture.item(drive, None, "other", true).await;
    fixture.share(other, &editor, "editor").await;
    let (status, _) = move_items(&fixture, &editor, &[leaf], drive, Some(other)).await;
    assert_eq!(status, StatusCode::FORBIDDEN);
    let (status, _) = move_items(&fixture, &editor, &[root], drive, Some(other)).await;
    assert_eq!(status, StatusCode::FORBIDDEN);
    let (status, _) = move_items(&fixture, &editor, &[inner], drive, Some(root)).await;
    assert_eq!(status, StatusCode::OK);
    let (status, _) = move_items(&fixture, &editor, &[leaf], drive, None).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    let (status, body) = move_items(&fixture, &editor, &[leaf], drive, Some(inner)).await;
    assert_eq!(status, StatusCode::OK, "{body}");

    let viewer = fixture.member("Vi", WorkspaceRole::Member).await;
    fixture.share(root, &viewer, "viewer").await;
    let (status, _) = move_items(&fixture, &viewer, &[leaf], drive, Some(root)).await;
    assert_eq!(status, StatusCode::FORBIDDEN);
    let stranger = fixture.member("Stranger", WorkspaceRole::Member).await;
    let (status, _) = move_items(&fixture, &stranger, &[leaf], drive, Some(root)).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn cross_drive_move_needs_manager_on_source() {
    let fixture = Fixture::new().await;
    let source = fixture.shared_drive("Source", None).await;
    let target = fixture.shared_drive("Target", None).await;
    let editor = fixture.member("Ed", WorkspaceRole::Member).await;
    let manager = fixture.member("Man", WorkspaceRole::Member).await;
    for user in [&editor, &manager] {
        fixture.drive_member(target, user, "editor").await;
    }
    fixture.drive_member(source, &editor, "editor").await;
    fixture.drive_member(source, &manager, "manager").await;
    let folder = fixture.item(source, None, "folder", true).await;
    let child = fixture.item(source, Some(folder), "child", false).await;

    let (status, _) = move_items(&fixture, &editor, &[folder], target, None).await;
    assert_eq!(status, StatusCode::FORBIDDEN);
    let (status, body) = move_items(&fixture, &manager, &[folder], target, None).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["items"][0]["drive_id"], target.to_string());
    let drive_of_child: String =
        sqlx::query_scalar("SELECT drive_id FROM drive_items WHERE id = $1")
            .bind(child.to_string())
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(drive_of_child, target.to_string());
}

#[tokio::test]
async fn copy_folder_copies_subtree_and_shares_blobs() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let folder = fixture.item(drive, None, "Folder", true).await;
    let sub = fixture.item(drive, Some(folder), "sub", true).await;
    let file = fixture.item(drive, Some(sub), "a.txt", false).await;
    let blob = Id::new_v7().to_string();
    sqlx::query(
        "INSERT INTO attachment_blobs (id, workspace_id, sha256, byte_size, storage_key, created_at, quarantine_until) \
         VALUES ($1, $2, 'abc', 10, 'drive/test-blob', 1, 1)",
    )
    .bind(&blob)
    .bind(&fixture.workspace_id)
    .execute(fixture.db().pool())
    .await
    .unwrap();
    sqlx::query("UPDATE drive_items SET blob_id = $1, byte_size = 10, media_type = 'text/plain' WHERE id = $2")
        .bind(&blob)
        .bind(file.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();

    let (status, copy) = fixture
        .request(
            "POST",
            &format!("{}/items/{folder}/copy", base(&fixture)),
            &fixture.owner,
            Some(json!({ "drive_id": drive.to_string(), "parent_id": null })),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{copy}");
    assert_eq!(copy["name"], "Folder (1)");
    let copy_id = id_of(&copy);
    assert_ne!(copy_id, folder);

    let (_, level1) = list(&fixture, &fixture.owner, drive, Some(copy_id), "").await;
    assert_eq!(names(&level1), ["sub"]);
    let sub_copy = id_of(&level1["items"][0]);
    assert_ne!(sub_copy, sub);
    let (_, level2) = list(&fixture, &fixture.owner, drive, Some(sub_copy), "").await;
    assert_eq!(names(&level2), ["a.txt"]);
    assert_eq!(level2["items"][0]["byte_size"], 10);
    let blobs: Vec<Option<String>> =
        sqlx::query_scalar("SELECT blob_id FROM drive_items WHERE name = 'a.txt' ORDER BY id")
            .fetch_all(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(blobs, [Some(blob.clone()), Some(blob)]);
    // The original is untouched.
    let (_, original) = list(&fixture, &fixture.owner, drive, Some(folder), "").await;
    assert_eq!(names(&original), ["sub"]);

    let (status, body) = fixture
        .request(
            "POST",
            &format!("{}/items/{folder}/copy", base(&fixture)),
            &fixture.owner,
            Some(json!({ "drive_id": drive.to_string(), "parent_id": sub.to_string() })),
        )
        .await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{body}");
}

#[tokio::test]
async fn path_stops_at_share_root() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let top = fixture.item(drive, None, "top", true).await;
    let shared = fixture.item(drive, Some(top), "shared", true).await;
    let leaf = fixture.item(drive, Some(shared), "leaf", false).await;
    let viewer = fixture.member("Vi", WorkspaceRole::Member).await;
    fixture.share(shared, &viewer, "viewer").await;

    let (status, body) = fixture
        .request(
            "GET",
            &format!("{}/items/{leaf}", base(&fixture)),
            &viewer,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["role"], "viewer");
    let path: Vec<&str> = body["path"]
        .as_array()
        .unwrap()
        .iter()
        .map(|c| c["name"].as_str().unwrap())
        .collect();
    assert_eq!(path, ["shared"]);

    let (_, body) = fixture
        .request(
            "GET",
            &format!("{}/items/{leaf}", base(&fixture)),
            &fixture.owner,
            None,
        )
        .await;
    let path: Vec<&str> = body["path"]
        .as_array()
        .unwrap()
        .iter()
        .map(|c| c["name"].as_str().unwrap())
        .collect();
    assert_eq!(path, ["top", "shared"]);
    assert_eq!(body["role"], "owner");

    let (status, _) = fixture
        .request(
            "GET",
            &format!("{}/items/{top}", base(&fixture)),
            &viewer,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn cursor_pagination_returns_all_once() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    for index in 0..250 {
        // Equal sizes and a mix of folders and files exercise the id tie-break.
        fixture
            .item(drive, None, &format!("item-{index:03}"), index % 5 == 0)
            .await;
    }
    for sort in ["name", "modified", "size"] {
        for desc in [false, true] {
            let mut seen = Vec::new();
            let mut cursor: Option<String> = None;
            loop {
                let mut extra = format!("limit=100&sort={sort}&desc={desc}");
                if let Some(cursor) = &cursor {
                    extra.push_str(&format!("&cursor={cursor}"));
                }
                let (status, body) = list(&fixture, &fixture.owner, drive, None, &extra).await;
                assert_eq!(status, StatusCode::OK, "{body}");
                seen.extend(names(&body));
                match body["next_cursor"].as_str() {
                    Some(next) => cursor = Some(next.to_owned()),
                    None => break,
                }
            }
            let mut unique = seen.clone();
            unique.sort();
            unique.dedup();
            assert_eq!(seen.len(), 250, "{sort} {desc}");
            assert_eq!(unique.len(), 250, "{sort} {desc}");
        }
    }
}

#[tokio::test]
async fn star_and_view_round_trip() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let item = fixture.item(drive, None, "a", false).await;
    let url = format!("{}/items/{item}", base(&fixture));
    let (status, _) = fixture
        .request("PUT", &format!("{url}/star"), &fixture.owner, None)
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT);
    let (status, _) = fixture
        .request("PUT", &format!("{url}/star"), &fixture.owner, None)
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT);
    let (_, body) = fixture.request("GET", &url, &fixture.owner, None).await;
    assert_eq!(body["starred"], true);
    let (status, _) = fixture
        .request("POST", &format!("{url}/view"), &fixture.owner, None)
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT);
    fixture
        .request("POST", &format!("{url}/view"), &fixture.owner, None)
        .await;
    let views: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM drive_item_views")
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(views, 1);
    let (status, _) = fixture
        .request("DELETE", &format!("{url}/star"), &fixture.owner, None)
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT);
    let (_, body) = fixture.request("GET", &url, &fixture.owner, None).await;
    assert_eq!(body["starred"], false);

    let other = fixture.member("Other", WorkspaceRole::Member).await;
    let (status, _) = fixture
        .request("PUT", &format!("{url}/star"), &other, None)
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn copy_of_a_file_puts_the_suffix_before_the_extension() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let file = fixture.item(drive, None, "Report.final.PDF", false).await;
    let (status, copy) = fixture
        .request(
            "POST",
            &format!("{}/items/{file}/copy", base(&fixture)),
            &fixture.owner,
            Some(json!({ "drive_id": drive.to_string(), "parent_id": null })),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{copy}");
    assert_eq!(copy["name"], "Report.final (1).PDF");
}

/// A chain of `count` nested folders `d1`..`d{count}`; returns their ids, top first.
async fn chain(fixture: &Fixture, drive: Id, count: usize) -> Vec<Id> {
    let mut ids: Vec<Id> = Vec::new();
    for index in 1..=count {
        let parent = ids.last().copied();
        ids.push(
            fixture
                .item(drive, parent, &format!("d{index}"), true)
                .await,
        );
    }
    ids
}

#[tokio::test]
async fn create_beyond_max_depth_is_422() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let ids = chain(&fixture, drive, 99).await;
    let (status, deepest) =
        create_folder(&fixture, &fixture.owner, drive, ids.last().copied(), "x").await;
    assert_eq!(status, StatusCode::CREATED, "{deepest}");
    let (status, body) =
        create_folder(&fixture, &fixture.owner, drive, Some(id_of(&deepest)), "y").await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{body}");
    assert_eq!(body["code"], "too_deep");
}

#[tokio::test]
async fn move_making_tree_too_deep_is_422() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let ids = chain(&fixture, drive, 99).await;
    let x = fixture.item(drive, None, "x", true).await;
    let y = fixture.item(drive, Some(x), "y", true).await;
    fixture.item(drive, Some(y), "z", true).await;
    // x has height 3: under d98 its deepest item would sit at 101.
    let (status, body) = move_items(&fixture, &fixture.owner, &[x], drive, Some(ids[97])).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{body}");
    assert_eq!(body["code"], "too_deep");
    let (status, body) = fixture
        .request(
            "POST",
            &format!("{}/items/{x}/copy", base(&fixture)),
            &fixture.owner,
            Some(json!({ "drive_id": drive.to_string(), "parent_id": ids[97].to_string() })),
        )
        .await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{body}");
    assert_eq!(body["code"], "too_deep");
    // y has height 2: its deepest item lands at exactly 100.
    let (status, body) = move_items(&fixture, &fixture.owner, &[y], drive, Some(ids[97])).await;
    assert_eq!(status, StatusCode::OK, "{body}");
}

#[tokio::test]
async fn moving_too_many_items_is_422() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let ids: Vec<Id> = (0..101).map(|_| Id::new_v7()).collect();
    let (status, body) = move_items(&fixture, &fixture.owner, &ids, drive, None).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{body}");
    assert_eq!(body["code"], "too_many_items");
}

#[tokio::test]
async fn unique_name_fills_gaps_and_ignores_other_prefixes() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    for name in [
        "Doc", "doc (1)", "DOC (3)", "Doc (x)", "Document", "Do_ (2)", "100%",
    ] {
        fixture.item(drive, None, name, true).await;
    }
    let (_, second) = create_folder(&fixture, &fixture.owner, drive, None, "Doc").await;
    assert_eq!(second["name"], "Doc (2)");
    let (_, third) = create_folder(&fixture, &fixture.owner, drive, None, "doc").await;
    assert_eq!(third["name"], "doc (4)");
    // `_` and `%` in a name are not wildcards.
    let (_, wild) = create_folder(&fixture, &fixture.owner, drive, None, "Do_").await;
    assert_eq!(wild["name"], "Do_");
    let (_, pct) = create_folder(&fixture, &fixture.owner, drive, None, "100%").await;
    assert_eq!(pct["name"], "100% (1)");
}

#[tokio::test]
async fn suffixed_name_never_exceeds_255_characters() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let long = "é".repeat(255);
    let (status, first) = create_folder(&fixture, &fixture.owner, drive, None, &long).await;
    assert_eq!(status, StatusCode::CREATED, "{first}");
    let (status, second) = create_folder(&fixture, &fixture.owner, drive, None, &long).await;
    assert_eq!(status, StatusCode::CREATED, "{second}");
    let name = second["name"].as_str().unwrap();
    assert_eq!(name.chars().count(), 255);
    assert!(name.ends_with(" (1)"), "{name}");
    let (_, third) = create_folder(&fixture, &fixture.owner, drive, None, &long).await;
    assert!(third["name"].as_str().unwrap().ends_with(" (2)"));
    assert_eq!(third["name"].as_str().unwrap().chars().count(), 255);
}

#[tokio::test]
async fn control_characters_in_names_are_422() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    for bad in [
        "a\0b",
        "a\nb",
        "tab\there",
        "bell\u{7}",
        "del\u{7f}x",
        "c1\u{85}x",
    ] {
        let (status, _) = create_folder(&fixture, &fixture.owner, drive, None, bad).await;
        assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{bad:?}");
    }
    let a = fixture.item(drive, None, "a", true).await;
    let (status, _) = fixture
        .request(
            "PATCH",
            &format!("{}/items/{a}", base(&fixture)),
            &fixture.owner,
            Some(json!({ "expected_version": 0, "name": "x\0y" })),
        )
        .await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);
}

/// Stores `bytes` as a blob of the fixture workspace (no reference yet) and returns its id and storage key.
async fn store_blob(fixture: &Fixture, bytes: &[u8]) -> (String, String) {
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
    (blob.id.to_string(), blob.storage_key)
}

/// Makes `item` a file that holds `blob_id`.
async fn attach_blob(fixture: &Fixture, item: Id, blob_id: &str, media_type: &str, size: usize) {
    sqlx::query(
        "UPDATE drive_items SET blob_id = $1, media_type = $2, byte_size = $3 WHERE id = $4",
    )
    .bind(blob_id)
    .bind(media_type)
    .bind(i64::try_from(size).unwrap())
    .bind(item.to_string())
    .execute(fixture.db().pool())
    .await
    .unwrap();
}

#[tokio::test]
async fn blob_referenced_only_by_drive_item_survives_reconcile() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let item = fixture.item(drive, None, "report.bin", false).await;
    let bytes = b"drive file bytes".to_vec();
    let (blob_id, storage_key) = store_blob(&fixture, &bytes).await;
    attach_blob(
        &fixture,
        item,
        &blob_id,
        "application/octet-stream",
        bytes.len(),
    )
    .await;
    sqlx::query("UPDATE attachment_blobs SET quarantine_until = 0")
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let later = TimestampMillis::now().as_millis() + 48 * 60 * 60 * 1000;

    let kept = fixture.uploads.reconcile(later).await.unwrap();
    assert_eq!(kept.deleted_blobs, 0);
    assert!(fixture.store.path(&storage_key).unwrap().exists());

    sqlx::query("DELETE FROM drive_items WHERE id = $1")
        .bind(item.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let deleted = fixture.uploads.reconcile(later).await.unwrap();
    assert_eq!(deleted.deleted_blobs, 1);
    assert!(!fixture.store.path(&storage_key).unwrap().exists());
}

/// A noisy PNG wider than the 2560 px limit: over 512 KiB, and smaller once shrunk.
fn large_png(seed: u32) -> Vec<u8> {
    let mut state = seed;
    let pixels: Vec<u8> = (0..3000 * 600 * 3)
        .map(|_| {
            state = state.wrapping_mul(1_664_525).wrapping_add(1_013_904_223);
            (state >> 24) as u8
        })
        .collect();
    let mut png = Vec::new();
    image::codecs::png::PngEncoder::new(&mut png)
        .write_image(&pixels, 3000, 600, image::ExtendedColorType::Rgb8)
        .unwrap();
    png
}

#[tokio::test]
async fn compress_images_skips_drive_blobs() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let item = fixture.item(drive, None, "photo.png", false).await;
    let drive_png = large_png(1);
    let task_png = large_png(2);
    let (drive_blob, drive_key) = store_blob(&fixture, &drive_png).await;
    let (task_blob, task_key) = store_blob(&fixture, &task_png).await;
    attach_blob(&fixture, item, &drive_blob, "image/png", drive_png.len()).await;
    sqlx::query(
        "INSERT INTO attachment_references (id, workspace_id, task_id, owner_id, blob_id, display_name, \
         media_type, byte_size, created_at) VALUES ($1, $2, $3, $4, $5, 'task.png', 'image/png', $6, 1)",
    )
    .bind(Id::new_v7().to_string())
    .bind(&fixture.workspace_id)
    .bind(Id::new_v7().to_string())
    .bind(&fixture.owner.id)
    .bind(&task_blob)
    .bind(i64::try_from(task_png.len()).unwrap())
    .execute(fixture.db().pool())
    .await
    .unwrap();

    let dry = orbit_server::image_compression::compress_images(
        fixture.db(),
        &fixture.uploads,
        true,
        |_| {},
    )
    .await
    .unwrap();
    assert_eq!((dry.compressed, dry.skipped), (1, 0));

    let done = orbit_server::image_compression::compress_images(
        fixture.db(),
        &fixture.uploads,
        false,
        |_| {},
    )
    .await
    .unwrap();
    assert_eq!(done.compressed, 1);
    let keys: Vec<(String, String)> =
        sqlx::query_as("SELECT id, storage_key FROM attachment_blobs ORDER BY id")
            .fetch_all(fixture.db().pool())
            .await
            .unwrap();
    let key_of = |id: &str| keys.iter().find(|(blob, _)| blob == id).unwrap().1.clone();
    assert_eq!(
        key_of(&drive_blob),
        drive_key,
        "Drive bytes are never recompressed"
    );
    assert_ne!(key_of(&task_blob), task_key);
    assert_eq!(
        fixture.uploads.read_blob(&drive_key).await.unwrap(),
        drive_png
    );
}
