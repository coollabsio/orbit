use crate::drive_fixture::{Fixture, TestUser};
use axum::http::StatusCode;
use image::ImageEncoder;
use orbit_domain::WorkspaceRole;
use orbit_platform::{Id, TimestampMillis};
use orbit_server::repositories::api_tokens::ApiTokenScope;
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
    let (status, _) = read(&fixture, &fixture.owner, "search?q=x%00y").await;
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

async fn read(fixture: &Fixture, user: &TestUser, tail: &str) -> (StatusCode, Value) {
    fixture
        .request("GET", &format!("{}/{tail}", base(fixture)), user, None)
        .await
}

fn hit_names(body: &Value) -> Vec<String> {
    body["items"]
        .as_array()
        .unwrap()
        .iter()
        .map(|hit| hit["item"]["name"].as_str().unwrap().to_owned())
        .collect()
}

#[tokio::test]
async fn drive_search_hides_unshared_ancestors() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let a = fixture.item(drive, None, "A", true).await;
    let b = fixture.item(drive, Some(a), "B", true).await;
    let report = fixture.item(drive, Some(b), "report.pdf", false).await;
    fixture.item(drive, Some(b), "other.pdf", false).await;
    let guest_of_one = fixture.member("Sharee", WorkspaceRole::Member).await;
    fixture.share(report, &guest_of_one, "viewer").await;

    let (status, body) = read(&fixture, &guest_of_one, "search?q=report").await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(hit_names(&body), ["report.pdf"]);
    assert_eq!(body["items"][0]["path"], json!([]));
    assert_eq!(body["items"][0]["item"]["role"], "viewer");
    let (_, body) = read(&fixture, &guest_of_one, "search?q=A").await;
    assert_eq!(hit_names(&body), Vec::<String>::new());
    let (_, body) = read(&fixture, &guest_of_one, "search?q=other").await;
    assert_eq!(hit_names(&body), Vec::<String>::new());

    // The owner sees the whole path.
    let (_, body) = read(&fixture, &fixture.owner, "search?q=REPORT").await;
    assert_eq!(hit_names(&body), ["report.pdf"]);
    let path: Vec<&str> = body["items"][0]["path"]
        .as_array()
        .unwrap()
        .iter()
        .map(|crumb| crumb["name"].as_str().unwrap())
        .collect();
    assert_eq!(path, ["A", "B"]);

    // A share on a folder starts the path at that folder.
    fixture.share(b, &guest_of_one, "editor").await;
    let (_, body) = read(&fixture, &guest_of_one, "search?q=report").await;
    assert_eq!(hit_names(&body), ["report.pdf"], "one row for two shares");
    assert_eq!(body["items"][0]["item"]["role"], "editor");
    assert_eq!(body["items"][0]["path"][0]["name"], "B");
    assert_eq!(body["items"][0]["path"].as_array().unwrap().len(), 1);
    // `get` and search build the same path.
    let (_, one) = read(&fixture, &guest_of_one, &format!("items/{report}")).await;
    assert_eq!(one["path"], body["items"][0]["path"]);
    let (_, one) = read(&fixture, &fixture.owner, &format!("items/{report}")).await;
    let (_, hits) = read(&fixture, &fixture.owner, "search?q=report").await;
    assert_eq!(one["path"], hits["items"][0]["path"]);
}

#[tokio::test]
async fn search_filters_pages_and_checks_the_workspace() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let other_drive = fixture.shared_drive("Team", None).await;
    fixture
        .drive_member(other_drive, &fixture.owner, "editor")
        .await;
    fixture.item(drive, None, "plan folder", true).await;
    let image = fixture.item(drive, None, "plan.png", false).await;
    let pdf = fixture.item(drive, None, "plan.pdf", false).await;
    let text = fixture.item(drive, None, "plan.txt", false).await;
    let blob = fixture.item(drive, None, "plan.bin", false).await;
    fixture.item(other_drive, None, "plan in team", false).await;
    for (id, media) in [
        (image, "image/png"),
        (pdf, "application/pdf"),
        (text, "text/plain"),
        (blob, "application/octet-stream"),
    ] {
        sqlx::query("UPDATE drive_items SET media_type = $1 WHERE id = $2")
            .bind(media)
            .bind(id.to_string())
            .execute(fixture.db().pool())
            .await
            .unwrap();
    }
    for (kind, expected) in [
        ("folder", vec!["plan folder"]),
        ("image", vec!["plan.png"]),
        ("pdf", vec!["plan.pdf"]),
        ("text", vec!["plan.txt"]),
        ("other", vec!["plan in team", "plan.bin"]),
    ] {
        let (status, body) = read(
            &fixture,
            &fixture.owner,
            &format!("search?q=plan&kind={kind}"),
        )
        .await;
        assert_eq!(status, StatusCode::OK, "{body}");
        assert_eq!(hit_names(&body), expected, "{kind}");
    }
    let (status, _) = read(&fixture, &fixture.owner, "search?q=plan&kind=zip").await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);

    let (_, body) = read(
        &fixture,
        &fixture.owner,
        &format!("search?q=plan&drive_id={other_drive}"),
    )
    .await;
    assert_eq!(hit_names(&body), ["plan in team"]);

    let mut seen = Vec::new();
    let mut cursor = String::new();
    loop {
        let (status, body) = read(
            &fixture,
            &fixture.owner,
            &format!("search?q=plan&limit=2{cursor}"),
        )
        .await;
        assert_eq!(status, StatusCode::OK, "{body}");
        seen.extend(hit_names(&body));
        match body["next_cursor"].as_str() {
            Some(next) => cursor = format!("&cursor={next}"),
            None => break,
        }
    }
    assert_eq!(seen.len(), 6);
    let mut sorted = seen.clone();
    sorted.sort();
    assert_eq!(seen, sorted);
    let (status, _) = read(&fixture, &fixture.owner, "search?q=plan&cursor=zz").await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);

    let outsider = fixture.member("Guesty", WorkspaceRole::Guest).await;
    let (status, _) = read(&fixture, &outsider, "search?q=plan").await;
    assert_eq!(status, StatusCode::FORBIDDEN);
}

#[tokio::test]
async fn search_escapes_like_wildcards() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    for name in [
        "100% done",
        "100 percent",
        "a_b",
        "axb",
        "back\\slash",
        "backslash",
    ] {
        fixture.item(drive, None, name, false).await;
    }
    for (q, expected) in [
        ("%25", vec!["100% done"]),
        ("_", vec!["a_b"]),
        ("a_b", vec!["a_b"]),
        ("%5C", vec!["back\\slash"]),
    ] {
        let (status, body) = read(&fixture, &fixture.owner, &format!("search?q={q}")).await;
        assert_eq!(status, StatusCode::OK, "{body}");
        assert_eq!(hit_names(&body), expected, "{q}");
    }
}

#[tokio::test]
async fn recent_lists_viewed_and_uploaded_newest_first() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let other = fixture.member("Other", WorkspaceRole::Member).await;
    let old = fixture.item(drive, None, "old.txt", false).await;
    let viewed = fixture.item(drive, None, "viewed.txt", false).await;
    let new = fixture.item(drive, None, "new.txt", false).await;
    let unseen = fixture.item(drive, None, "unseen.txt", false).await;
    for (id, created_at, created_by) in [
        (old, 1_000_i64, &fixture.owner.id),
        (viewed, 500, &other.id),
        (new, 2_000, &fixture.owner.id),
        (unseen, 4_000, &other.id),
    ] {
        sqlx::query("UPDATE drive_items SET created_at = $1, created_by = $2 WHERE id = $3")
            .bind(created_at)
            .bind(created_by)
            .bind(id.to_string())
            .execute(fixture.db().pool())
            .await
            .unwrap();
    }
    sqlx::query("INSERT INTO drive_item_views (user_id, item_id, viewed_at) VALUES ($1, $2, 3000)")
        .bind(&fixture.owner.id)
        .bind(viewed.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let (status, body) = read(&fixture, &fixture.owner, "recent").await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(hit_names(&body), ["viewed.txt", "new.txt", "old.txt"]);
    let (_, body) = read(&fixture, &fixture.owner, "recent?limit=2").await;
    assert_eq!(hit_names(&body), ["viewed.txt", "new.txt"]);

    // A trashed item and an item the user lost access to drop out.
    sqlx::query("UPDATE drive_items SET trashed_at = 1 WHERE id = $1")
        .bind(new.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let (_, body) = read(&fixture, &fixture.owner, "recent").await;
    assert_eq!(hit_names(&body), ["viewed.txt", "old.txt"]);
    let (_, body) = read(&fixture, &other, "recent").await;
    assert_eq!(hit_names(&body), Vec::<String>::new());
}

#[tokio::test]
async fn starred_drops_items_after_access_lost() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let shared = fixture.item(drive, None, "shared.txt", false).await;
    let mine = fixture.item(drive, None, "mine.txt", false).await;
    let other = fixture.member("Other", WorkspaceRole::Member).await;
    fixture.share(shared, &other, "viewer").await;
    for (user, item) in [
        (&other, shared),
        (&fixture.owner, mine),
        (&fixture.owner, shared),
    ] {
        let (status, _) = fixture
            .request(
                "PUT",
                &format!("{}/items/{item}/star", base(&fixture)),
                user,
                None,
            )
            .await;
        assert_eq!(status, StatusCode::NO_CONTENT);
    }
    let (status, body) = read(&fixture, &other, "starred").await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(hit_names(&body), ["shared.txt"]);
    let (_, body) = read(&fixture, &fixture.owner, "starred").await;
    assert_eq!(hit_names(&body).len(), 2);

    sqlx::query("DELETE FROM drive_shares WHERE item_id = $1")
        .bind(shared.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let (_, body) = read(&fixture, &other, "starred").await;
    assert_eq!(hit_names(&body), Vec::<String>::new());
    let (_, body) = read(&fixture, &fixture.owner, "starred").await;
    assert_eq!(hit_names(&body).len(), 2);
}

#[tokio::test]
async fn copy_leaves_out_files_that_are_not_ready() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let folder = fixture.item(drive, None, "Folder", true).await;
    fixture.item(drive, Some(folder), "done.txt", false).await;
    let uploading = fixture
        .item(drive, Some(folder), "uploading.txt", false)
        .await;
    let failed = fixture.item(drive, Some(folder), "failed.txt", false).await;
    for (item, status) in [(uploading, "processing"), (failed, "failed")] {
        sqlx::query("UPDATE drive_items SET status = $1 WHERE id = $2")
            .bind(status)
            .bind(item.to_string())
            .execute(fixture.db().pool())
            .await
            .unwrap();
    }

    // A folder copy takes only the ready files: no job would ever finish a copy of a processing one.
    let (status, copy) = fixture
        .request(
            "POST",
            &format!("{}/items/{folder}/copy", base(&fixture)),
            &fixture.owner,
            Some(json!({ "drive_id": drive.to_string(), "parent_id": null })),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{copy}");
    let (_, copied) = list(&fixture, &fixture.owner, drive, Some(id_of(&copy)), "").await;
    assert_eq!(names(&copied), ["done.txt"]);

    for item in [uploading, failed] {
        let (status, body) = fixture
            .request(
                "POST",
                &format!("{}/items/{item}/copy", base(&fixture)),
                &fixture.owner,
                Some(json!({ "drive_id": drive.to_string(), "parent_id": null })),
            )
            .await;
        assert_eq!(status, StatusCode::CONFLICT, "{body}");
        assert_eq!(body["code"], "item_not_ready");
    }
}

fn public(fixture: &Fixture) -> String {
    format!("/api/public/v1/workspaces/{}/drive", fixture.workspace_id)
}

#[tokio::test]
async fn personal_token_with_drive_read_lists_items() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let file = fixture.item(drive, None, "plan.txt", false).await;
    fixture.item(drive, None, "Reports", true).await;
    let token = fixture
        .token_user(&owner, &[ApiTokenScope::DriveRead])
        .await;

    let (status, body) = fixture
        .request("GET", &format!("{}/drives", public(&fixture)), &token, None)
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["items"][0]["id"], drive.to_string());

    let (status, body) = fixture
        .request(
            "GET",
            &format!("{}/drives/{drive}/items", public(&fixture)),
            &token,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(names(&body), ["Reports", "plan.txt"]);

    let (status, body) = fixture
        .request(
            "GET",
            &format!("{}/items/{file}", public(&fixture)),
            &token,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["item"]["name"], "plan.txt");

    let (status, body) = fixture
        .request(
            "GET",
            &format!("{}/search?q=plan", public(&fixture)),
            &token,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");

    // The token sees what its user sees: another member's personal drive is not there.
    let member = fixture.member("Mia", WorkspaceRole::Member).await;
    let theirs = fixture.personal_drive(&member).await;
    let secret = fixture.item(theirs, None, "secret.txt", false).await;
    let (status, _) = fixture
        .request(
            "GET",
            &format!("{}/items/{secret}", public(&fixture)),
            &token,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    let (status, _) = fixture
        .request(
            "GET",
            &format!("{}/drives/{theirs}/items", public(&fixture)),
            &token,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND);

    // A cookie does not open the public API, and a token does not open the session routes.
    let (status, _) = fixture
        .request("GET", &format!("{}/drives", public(&fixture)), &owner, None)
        .await;
    assert_eq!(status, StatusCode::UNAUTHORIZED);
    let (status, _) = fixture
        .request("GET", &format!("{}/drives", base(&fixture)), &token, None)
        .await;
    assert_eq!(status, StatusCode::UNAUTHORIZED);
    // A token of another scope has no Drive.
    let tasks = fixture.token_user(&owner, &[ApiTokenScope::DocsRead]).await;
    let (status, body) = fixture
        .request("GET", &format!("{}/drives", public(&fixture)), &tasks, None)
        .await;
    assert_eq!(status, StatusCode::FORBIDDEN, "{body}");
    assert_eq!(body["code"], "insufficient_scope");
}

#[tokio::test]
async fn drive_read_token_cannot_create_folder_403() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let file = fixture.item(drive, None, "a.txt", false).await;
    let read = fixture
        .token_user(&owner, &[ApiTokenScope::DriveRead])
        .await;
    let folder = json!({ "drive_id": drive.to_string(), "parent_id": null, "name": "New" });

    let (status, body) = fixture
        .request(
            "POST",
            &format!("{}/folders", public(&fixture)),
            &read,
            Some(folder.clone()),
        )
        .await;
    assert_eq!(status, StatusCode::FORBIDDEN, "{body}");
    assert_eq!(body["code"], "insufficient_scope");
    let (status, body) = fixture
        .request(
            "PATCH",
            &format!("{}/items/{file}", public(&fixture)),
            &read,
            Some(json!({ "expected_version": 0, "name": "b.txt" })),
        )
        .await;
    assert_eq!(status, StatusCode::FORBIDDEN, "{body}");
    let (status, _) = fixture
        .request(
            "POST",
            &format!("{}/items/trash", public(&fixture)),
            &read,
            Some(json!({ "item_ids": [file.to_string()] })),
        )
        .await;
    assert_eq!(status, StatusCode::FORBIDDEN);

    // drive:write includes drive:read, and writes go through the same checks as a session.
    let write = fixture
        .token_user(&owner, &[ApiTokenScope::DriveWrite])
        .await;
    let (status, body) = fixture
        .request(
            "POST",
            &format!("{}/folders", public(&fixture)),
            &write,
            Some(folder),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{body}");
    let folder_id = id_of(&body);
    let (status, body) = fixture
        .request(
            "PATCH",
            &format!("{}/items/{file}", public(&fixture)),
            &write,
            Some(json!({ "expected_version": 0, "name": "b.txt" })),
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    let (status, body) = fixture
        .request(
            "POST",
            &format!("{}/items/{file}/copy", public(&fixture)),
            &write,
            Some(json!({ "drive_id": drive.to_string(), "parent_id": folder_id.to_string() })),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{body}");
    let (status, body) = fixture
        .request(
            "POST",
            &format!("{}/items/trash", public(&fixture)),
            &write,
            Some(json!({ "item_ids": [file.to_string()] })),
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    let (status, body) = fixture
        .request(
            "POST",
            &format!("{}/items/{file}/restore", public(&fixture)),
            &write,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    let (status, _) = fixture
        .request(
            "GET",
            &format!("{}/drives/{drive}/items", public(&fixture)),
            &write,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK);
    // Not in the public API: deleting forever and the admin routes.
    let (status, _) = fixture
        .request(
            "DELETE",
            &format!("{}/items/{file}", public(&fixture)),
            &write,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::METHOD_NOT_ALLOWED);
    let (status, _) = fixture
        .request(
            "PATCH",
            &format!("{}/admin/drives/{drive}", public(&fixture)),
            &write,
            Some(json!({})),
        )
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn service_account_cannot_get_drive_scopes_422() {
    let fixture = Fixture::new().await;
    let project = fixture.project_id().await;
    let path = format!("/api/v1/workspaces/{}/api-tokens", fixture.workspace_id);
    for scope in ["drive:read", "drive:write"] {
        let (status, body) = fixture
            .request(
                "POST",
                &path,
                &fixture.owner,
                Some(json!({
                    "name": "Drive bot",
                    "project_ids": [project],
                    "scopes": ["tasks:read", scope],
                    "service_account": true,
                })),
            )
            .await;
        assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{scope}: {body}");
        assert_eq!(body["code"], "invalid_api_token");
    }
    // A personal token may hold them.
    let (status, body) = fixture
        .request(
            "POST",
            &path,
            &fixture.owner,
            Some(json!({ "name": "Drive", "scopes": ["drive:write"] })),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{body}");
    assert_eq!(body["scopes"], json!(["drive:write"]));
}

#[tokio::test]
async fn token_of_removed_member_404() {
    let fixture = Fixture::new().await;
    let admin = fixture.member("Ada", WorkspaceRole::Admin).await;
    let drive = fixture.personal_drive(&admin).await;
    let item = fixture.item(drive, None, "mine.txt", false).await;
    let token = fixture
        .token_user(&admin, &[ApiTokenScope::DriveRead])
        .await;
    let url = format!("{}/items/{item}", public(&fixture));
    let (status, body) = fixture.request("GET", &url, &token, None).await;
    assert_eq!(status, StatusCode::OK, "{body}");

    sqlx::query("DELETE FROM memberships WHERE workspace_id = $1 AND user_id = $2")
        .bind(&fixture.workspace_id)
        .bind(&admin.id)
        .execute(fixture.db().pool())
        .await
        .unwrap();
    // The token authenticates only for a current member, so the removed member's token is dead (401), and the
    // item is not reachable through it. The drive stays hidden from everyone else.
    let (status, _) = fixture.request("GET", &url, &token, None).await;
    assert_eq!(status, StatusCode::UNAUTHORIZED);
    let (status, _) = fixture
        .request(
            "GET",
            &format!("{}/items/{item}", base(&fixture)),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn guest_token_has_no_drive_access() {
    let fixture = Fixture::new().await;
    let admin = fixture.member("Gus", WorkspaceRole::Admin).await;
    let token = fixture
        .token_user(&admin, &[ApiTokenScope::DriveWrite])
        .await;
    let url = format!("{}/drives", public(&fixture));
    let (status, _) = fixture.request("GET", &url, &token, None).await;
    assert_eq!(status, StatusCode::OK);

    sqlx::query("UPDATE memberships SET role = 'guest' WHERE workspace_id = $1 AND user_id = $2")
        .bind(&fixture.workspace_id)
        .bind(&admin.id)
        .execute(fixture.db().pool())
        .await
        .unwrap();
    for (method, path, body) in [
        ("GET", url.clone(), None),
        ("GET", format!("{}/drives/personal", public(&fixture)), None),
        (
            "POST",
            format!("{}/folders", public(&fixture)),
            Some(json!({ "drive_id": Id::new_v7().to_string(), "name": "x" })),
        ),
    ] {
        let (status, _) = fixture.request(method, &path, &token, body).await;
        assert!(
            matches!(status, StatusCode::UNAUTHORIZED | StatusCode::NOT_FOUND),
            "{method} {path}: {status}"
        );
    }
}
