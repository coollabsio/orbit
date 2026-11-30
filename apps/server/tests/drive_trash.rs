use crate::drive_fixture::{Fixture, TestUser};
use axum::http::StatusCode;
use orbit_domain::WorkspaceRole;
use orbit_platform::{Id, TimestampMillis};
use orbit_server::repositories::workspaces::WorkspaceRepository;
use serde_json::{Value, json};

const RETENTION_MILLIS: i64 = 30 * 24 * 60 * 60 * 1_000;

fn base(fixture: &Fixture) -> String {
    format!("/api/v1/workspaces/{}/drive", fixture.workspace_id)
}

async fn trash(fixture: &Fixture, user: &TestUser, ids: &[Id]) -> (StatusCode, Value) {
    let ids: Vec<String> = ids.iter().map(Id::to_string).collect();
    fixture
        .request(
            "POST",
            &format!("{}/items/trash", base(fixture)),
            user,
            Some(json!({ "item_ids": ids })),
        )
        .await
}

async fn restore(fixture: &Fixture, user: &TestUser, id: Id) -> (StatusCode, Value) {
    fixture
        .request(
            "POST",
            &format!("{}/items/{id}/restore", base(fixture)),
            user,
            None,
        )
        .await
}

async fn delete_forever(fixture: &Fixture, user: &TestUser, id: Id) -> (StatusCode, Value) {
    fixture
        .request(
            "DELETE",
            &format!("{}/items/{id}", base(fixture)),
            user,
            None,
        )
        .await
}

async fn trash_list(fixture: &Fixture, user: &TestUser, drive: Id) -> (StatusCode, Value) {
    fixture
        .request(
            "GET",
            &format!("{}/drives/{drive}/trash", base(fixture)),
            user,
            None,
        )
        .await
}

async fn children(
    fixture: &Fixture,
    user: &TestUser,
    drive: Id,
    parent: Option<Id>,
) -> Vec<String> {
    let parent = parent.map_or(String::new(), |p| format!("?parent_id={p}"));
    let (status, body) = fixture
        .request(
            "GET",
            &format!("{}/drives/{drive}/items{parent}", base(fixture)),
            user,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    body["items"]
        .as_array()
        .unwrap()
        .iter()
        .map(|item| item["name"].as_str().unwrap().to_owned())
        .collect()
}

async fn get(fixture: &Fixture, user: &TestUser, id: Id) -> StatusCode {
    fixture
        .request("GET", &format!("{}/items/{id}", base(fixture)), user, None)
        .await
        .0
}

async fn count(fixture: &Fixture, id: Id) -> i64 {
    sqlx::query_scalar("SELECT COUNT(*) FROM drive_items WHERE id = $1")
        .bind(id.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

fn names(body: &Value) -> Vec<String> {
    body["items"]
        .as_array()
        .unwrap()
        .iter()
        .map(|item| item["name"].as_str().unwrap().to_owned())
        .collect()
}

#[tokio::test]
async fn trash_folder_hides_subtree_from_children_and_search() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let folder = fixture.item(drive, None, "Plans", true).await;
    let inner = fixture.item(drive, Some(folder), "Inner", true).await;
    let file = fixture.item(drive, Some(inner), "a.txt", false).await;
    fixture.item(drive, None, "keep.txt", false).await;

    let (status, body) = trash(&fixture, &fixture.owner, &[folder]).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(names(&body), ["Plans"]);
    assert!(body["items"][0]["trashed_at"].is_string());

    assert_eq!(
        children(&fixture, &fixture.owner, drive, None).await,
        ["keep.txt"]
    );
    // A trashed folder no longer lists its children.
    let (status, _) = fixture
        .request(
            "GET",
            &format!("{}/drives/{drive}/items?parent_id={folder}", base(&fixture)),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    // The root is readable (the trashed banner); the descendants are marked with the same root.
    assert_eq!(get(&fixture, &fixture.owner, folder).await, StatusCode::OK);
    let roots: Vec<(String, Option<String>)> = sqlx::query_as(
        "SELECT id, trashed_root_id FROM drive_items WHERE trashed_at IS NOT NULL ORDER BY name",
    )
    .fetch_all(fixture.db().pool())
    .await
    .unwrap();
    assert_eq!(roots.len(), 3);
    assert!(
        roots
            .iter()
            .all(|(_, root)| root.as_deref() == Some(&*folder.to_string()))
    );
    let (status, body) = fixture
        .request(
            "GET",
            &format!("{}/search?q=a.txt", base(&fixture)),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(body["items"].as_array().unwrap().is_empty(), "{body}");
    let (_, body) = fixture
        .request(
            "GET",
            &format!("{}/search?q=txt", base(&fixture)),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(body["items"].as_array().unwrap().len(), 1, "{body}");

    // Only the trash root is listed in the trash.
    let (status, body) = trash_list(&fixture, &fixture.owner, drive).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(names(&body), ["Plans"]);
    let _ = file;
}

#[tokio::test]
async fn restore_brings_back_the_subtree() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let folder = fixture.item(drive, None, "Plans", true).await;
    let inner = fixture.item(drive, Some(folder), "Inner", true).await;
    fixture.item(drive, Some(inner), "a.txt", false).await;
    trash(&fixture, &fixture.owner, &[folder]).await;

    let (status, body) = restore(&fixture, &fixture.owner, folder).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["name"], "Plans");
    assert!(body["trashed_at"].is_null());
    assert_eq!(
        children(&fixture, &fixture.owner, drive, None).await,
        ["Plans"]
    );
    assert_eq!(
        children(&fixture, &fixture.owner, drive, Some(inner)).await,
        ["a.txt"]
    );
    let left: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM drive_items WHERE trashed_at IS NOT NULL OR trashed_root_id IS NOT NULL",
    )
    .fetch_one(fixture.db().pool())
    .await
    .unwrap();
    assert_eq!(left, 0);
    // A live item cannot be restored.
    let (status, _) = restore(&fixture, &fixture.owner, folder).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);
}

#[tokio::test]
async fn restore_into_trashed_parent_goes_to_root() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let parent = fixture.item(drive, None, "Parent", true).await;
    let child = fixture.item(drive, Some(parent), "Child", true).await;
    fixture.item(drive, Some(child), "a.txt", false).await;
    assert_eq!(
        trash(&fixture, &fixture.owner, &[child]).await.0,
        StatusCode::OK
    );
    assert_eq!(
        trash(&fixture, &fixture.owner, &[parent]).await.0,
        StatusCode::OK
    );

    let (status, body) = restore(&fixture, &fixture.owner, child).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(body["parent_id"].is_null(), "{body}");
    assert_eq!(
        children(&fixture, &fixture.owner, drive, None).await,
        ["Child"]
    );
    assert_eq!(
        children(&fixture, &fixture.owner, drive, Some(child)).await,
        ["a.txt"]
    );
    // The parent is still in the trash.
    assert_eq!(
        trash_list(&fixture, &fixture.owner, drive).await.1["items"]
            .as_array()
            .unwrap()
            .len(),
        1
    );
    // Restoring the parent leaves the restored child where it is.
    assert_eq!(
        restore(&fixture, &fixture.owner, parent).await.0,
        StatusCode::OK
    );
    assert_eq!(
        children(&fixture, &fixture.owner, drive, None).await,
        ["Child", "Parent"]
    );
}

#[tokio::test]
async fn restore_into_live_parent_keeps_the_parent() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let parent = fixture.item(drive, None, "Parent", true).await;
    let file = fixture.item(drive, Some(parent), "a.txt", false).await;
    trash(&fixture, &fixture.owner, &[file]).await;
    let (status, body) = restore(&fixture, &fixture.owner, file).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["parent_id"], parent.to_string());
}

#[tokio::test]
async fn restore_with_name_clash_gets_suffix() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let first = fixture.item(drive, None, "report.pdf", false).await;
    trash(&fixture, &fixture.owner, &[first]).await;
    fixture.item(drive, None, "Report.pdf", false).await;

    let (status, body) = restore(&fixture, &fixture.owner, first).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["name"], "report (1).pdf");
}

#[tokio::test]
async fn restore_that_would_be_too_deep_goes_to_root() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let anchor = fixture.item(drive, None, "anchor", true).await;
    let mover = fixture.item(drive, Some(anchor), "mover", true).await;
    fixture.item(drive, Some(mover), "inner", true).await;
    trash(&fixture, &fixture.owner, &[mover]).await;
    // The anchor now sits at depth 99, so the two-level subtree (depth 101) no longer fits under it.
    let mut parent = fixture.item(drive, None, "d1", true).await;
    for depth in 2..=98 {
        parent = fixture
            .item(drive, Some(parent), &format!("d{depth}"), true)
            .await;
    }
    sqlx::query("UPDATE drive_items SET parent_id = $1 WHERE id = $2")
        .bind(parent.to_string())
        .bind(anchor.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let (status, body) = restore(&fixture, &fixture.owner, mover).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(body["parent_id"].is_null(), "{body}");
}

#[tokio::test]
async fn share_editor_cannot_trash_share_root() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let shared = fixture.item(drive, None, "Shared", true).await;
    let inside = fixture.item(drive, Some(shared), "inside.txt", false).await;
    let other = fixture.item(drive, Some(shared), "other.txt", false).await;
    let editor = fixture.member("Ed", WorkspaceRole::Member).await;
    fixture.share(shared, &editor, "editor").await;

    let (status, body) = trash(&fixture, &editor, &[shared]).await;
    assert_eq!(status, StatusCode::FORBIDDEN, "{body}");
    assert_eq!(count(&fixture, shared).await, 1);
    let live: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM drive_items WHERE trashed_at IS NULL")
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(live, 3);

    let (status, body) = trash(&fixture, &editor, &[inside]).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    // The editor restores what they trashed, but not what the owner trashed.
    trash(&fixture, &fixture.owner, &[other]).await;
    assert_eq!(
        restore(&fixture, &editor, other).await.0,
        StatusCode::FORBIDDEN
    );
    let (status, body) = restore(&fixture, &editor, inside).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    // The trash of the drive belongs to its owner.
    assert_eq!(
        trash_list(&fixture, &editor, drive).await.0,
        StatusCode::NOT_FOUND
    );
}

#[tokio::test]
async fn viewer_cannot_trash_or_restore() {
    let fixture = Fixture::new().await;
    let drive = fixture.shared_drive("Team", None).await;
    let viewer = fixture.member("View", WorkspaceRole::Member).await;
    fixture.drive_member(drive, &viewer, "viewer").await;
    let file = fixture.item(drive, None, "a.txt", false).await;
    assert_eq!(
        trash(&fixture, &viewer, &[file]).await.0,
        StatusCode::FORBIDDEN
    );
    trash(&fixture, &fixture.owner, &[file]).await;
    assert_eq!(
        restore(&fixture, &viewer, file).await.0,
        StatusCode::FORBIDDEN
    );
    let stranger = fixture.member("Stranger", WorkspaceRole::Member).await;
    assert_eq!(
        trash(&fixture, &stranger, &[file]).await.0,
        StatusCode::NOT_FOUND
    );
}

#[tokio::test]
async fn editor_cannot_delete_forever_403() {
    let fixture = Fixture::new().await;
    let drive = fixture.shared_drive("Team", None).await;
    let editor = fixture.member("Ed", WorkspaceRole::Member).await;
    let manager = fixture.member("Boss", WorkspaceRole::Member).await;
    fixture.drive_member(drive, &editor, "editor").await;
    fixture.drive_member(drive, &manager, "manager").await;
    let file = fixture.item(drive, None, "a.txt", false).await;
    let other = fixture.item(drive, None, "b.txt", false).await;
    trash(&fixture, &editor, &[file, other]).await;

    let (status, body) = delete_forever(&fixture, &editor, file).await;
    assert_eq!(status, StatusCode::FORBIDDEN, "{body}");
    assert_eq!(count(&fixture, file).await, 1);
    let empty = fixture
        .request(
            "DELETE",
            &format!("{}/drives/{drive}/trash", base(&fixture)),
            &editor,
            None,
        )
        .await;
    assert_eq!(empty.0, StatusCode::FORBIDDEN);

    let (status, body) = delete_forever(&fixture, &manager, file).await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{body}");
    assert_eq!(count(&fixture, file).await, 0);
    // A live item is not deleted forever.
    let live = fixture.item(drive, None, "c.txt", false).await;
    let (status, _) = delete_forever(&fixture, &manager, live).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);
    assert_eq!(count(&fixture, live).await, 1);
    let action: i64 =
        sqlx::query_scalar("SELECT COUNT(*) FROM audit_events WHERE action = 'drive.item_deleted'")
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(action, 1);
}

#[tokio::test]
async fn empty_trash_deletes_trash_roots_and_their_subtrees() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let folder = fixture.item(drive, None, "F", true).await;
    let inner = fixture.item(drive, Some(folder), "x.txt", false).await;
    let loose = fixture.item(drive, None, "y.txt", false).await;
    let live = fixture.item(drive, None, "live.txt", false).await;
    trash(&fixture, &fixture.owner, &[folder, loose]).await;

    let (status, body) = fixture
        .request(
            "DELETE",
            &format!("{}/drives/{drive}/trash", base(&fixture)),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{body}");
    for id in [folder, inner, loose] {
        assert_eq!(count(&fixture, id).await, 0);
    }
    assert_eq!(count(&fixture, live).await, 1);
    assert_eq!(
        trash_list(&fixture, &fixture.owner, drive).await.1["items"],
        json!([])
    );
}

#[tokio::test]
async fn trash_accepts_at_most_100_items() {
    let fixture = Fixture::new().await;
    fixture.personal_drive(&fixture.owner).await;
    let ids: Vec<Id> = (0..101).map(|_| Id::new_v7()).collect();
    let (status, body) = trash(&fixture, &fixture.owner, &ids).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{body}");
    assert_eq!(body["code"], "too_many_items");
    let (status, _) = trash(&fixture, &fixture.owner, &[]).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);
}

#[tokio::test]
async fn trashing_a_parent_and_its_child_together_works() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let folder = fixture.item(drive, None, "F", true).await;
    let child = fixture.item(drive, Some(folder), "c.txt", false).await;
    let (status, body) = trash(&fixture, &fixture.owner, &[folder, child]).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(names(&body), ["F"]);
}

#[tokio::test]
async fn retention_purges_after_30_days_only() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let folder = fixture.item(drive, None, "Old", true).await;
    let child = fixture.item(drive, Some(folder), "a.txt", false).await;
    let live = fixture.item(drive, None, "live.txt", false).await;
    trash(&fixture, &fixture.owner, &[folder]).await;
    let trashed_at: i64 = sqlx::query_scalar("SELECT trashed_at FROM drive_items WHERE id = $1")
        .bind(folder.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    let workspaces = WorkspaceRepository::new((**fixture.db()).clone());

    workspaces
        .purge_retention(TimestampMillis::from_millis(
            trashed_at + RETENTION_MILLIS - 1,
        ))
        .await
        .unwrap();
    assert_eq!(count(&fixture, folder).await, 1);
    assert_eq!(count(&fixture, child).await, 1);

    workspaces
        .purge_retention(TimestampMillis::from_millis(trashed_at + RETENTION_MILLIS))
        .await
        .unwrap();
    assert_eq!(count(&fixture, folder).await, 0);
    assert_eq!(count(&fixture, child).await, 0);
    assert_eq!(count(&fixture, live).await, 1);
}

/// A folder with 3 subfolders of 400 files each: more than two chunks of 500 rows. Returns the root, the
/// first subfolder and the number of rows.
async fn big_tree(fixture: &Fixture, drive: Id) -> (Id, Id, i64) {
    let root = fixture.item(drive, None, "Big", true).await;
    let mut first = None;
    for sub in 0..3 {
        let folder = fixture
            .item(drive, Some(root), &format!("sub{sub}"), true)
            .await;
        first.get_or_insert(folder);
        for file in 0..400 {
            fixture
                .item(drive, Some(folder), &format!("f{file}.txt"), false)
                .await;
        }
    }
    (root, first.unwrap(), 1 + 3 + 1_200)
}

async fn rows(fixture: &Fixture) -> i64 {
    sqlx::query_scalar("SELECT COUNT(*) FROM drive_items")
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

#[tokio::test]
async fn delete_forever_removes_a_big_subtree_in_chunks_and_resumes() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let (root, sub, total) = big_tree(&fixture, drive).await;
    let keep = fixture.item(drive, None, "keep.txt", false).await;
    trash(&fixture, &fixture.owner, &[root]).await;
    assert_eq!(rows(&fixture).await, total + 1);

    // An interrupted run: some descendants are already gone, the root is still a trash root.
    sqlx::query("DELETE FROM drive_items WHERE parent_id = $1")
        .bind(sub.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let (status, body) = delete_forever(&fixture, &fixture.owner, root).await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{body}");
    assert_eq!(rows(&fixture).await, 1);
    assert_eq!(count(&fixture, keep).await, 1);
    let audited: i64 =
        sqlx::query_scalar("SELECT COUNT(*) FROM audit_events WHERE action = 'drive.item_deleted'")
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(audited, 1);
    // Empty works the same way.
    let (root, _, _) = big_tree(&fixture, drive).await;
    trash(&fixture, &fixture.owner, &[root]).await;
    let (status, _) = fixture
        .request(
            "DELETE",
            &format!("{}/drives/{drive}/trash", base(&fixture)),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT);
    assert_eq!(rows(&fixture).await, 1);
}

#[tokio::test]
async fn retention_removes_a_big_subtree_in_chunks_and_resumes() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let (root, sub, _) = big_tree(&fixture, drive).await;
    let keep = fixture.item(drive, None, "keep.txt", false).await;
    trash(&fixture, &fixture.owner, &[root]).await;
    let trashed_at: i64 = sqlx::query_scalar("SELECT trashed_at FROM drive_items WHERE id = $1")
        .bind(root.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    sqlx::query("DELETE FROM drive_items WHERE parent_id = $1")
        .bind(sub.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    WorkspaceRepository::new((**fixture.db()).clone())
        .purge_retention(TimestampMillis::from_millis(trashed_at + RETENTION_MILLIS))
        .await
        .unwrap();
    assert_eq!(rows(&fixture).await, 1);
    assert_eq!(count(&fixture, keep).await, 1);
}

#[tokio::test]
async fn a_drive_viewer_with_an_editor_share_stays_inside_the_share() {
    let fixture = Fixture::new().await;
    let drive = fixture.shared_drive("Team", None).await;
    let editor = fixture.member("Ed", WorkspaceRole::Member).await;
    fixture.drive_member(drive, &editor, "viewer").await;
    let folder = fixture.item(drive, None, "F", true).await;
    let inside = fixture.item(drive, Some(folder), "inside.txt", false).await;
    let other = fixture.item(drive, Some(folder), "other.txt", false).await;
    fixture.share(folder, &editor, "editor").await;
    let move_to = async |id: Id, parent: Option<Id>| {
        fixture
            .request(
                "POST",
                &format!("{}/items/move", base(&fixture)),
                &editor,
                Some(json!({
                    "item_ids": [id.to_string()], "drive_id": drive.to_string(),
                    "parent_id": parent.map(|id| id.to_string()),
                })),
            )
            .await
            .0
    };

    // Not the shared folder itself, nor out of it.
    assert_eq!(
        trash(&fixture, &editor, &[folder]).await.0,
        StatusCode::FORBIDDEN
    );
    let second = fixture.item(drive, None, "Second", true).await;
    fixture.share(second, &editor, "editor").await;
    assert_eq!(move_to(folder, Some(second)).await, StatusCode::FORBIDDEN);
    assert_eq!(move_to(inside, Some(second)).await, StatusCode::FORBIDDEN);
    assert_eq!(move_to(inside, None).await, StatusCode::FORBIDDEN);

    // Inside it: yes, but only what they trashed comes back.
    let (status, body) = trash(&fixture, &editor, &[inside]).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    let (status, body) = restore(&fixture, &editor, inside).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    let manager = fixture.member("Man", WorkspaceRole::Member).await;
    fixture.drive_member(drive, &manager, "manager").await;
    trash(&fixture, &manager, &[other]).await;
    assert_eq!(
        restore(&fixture, &editor, other).await.0,
        StatusCode::FORBIDDEN
    );

    // An item whose folder is gone does not go to the root of the drive, which they may only view.
    trash(&fixture, &editor, &[inside]).await;
    trash(&fixture, &manager, &[folder]).await;
    let (status, body) = restore(&fixture, &editor, inside).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{body}");
    assert_eq!(body["code"], "parent_unavailable");
}

#[tokio::test]
async fn restore_needs_an_editor_role_on_the_parent() {
    let fixture = Fixture::new().await;
    let drive = fixture.shared_drive("Team", None).await;
    let editor = fixture.member("Ed", WorkspaceRole::Member).await;
    fixture.drive_member(drive, &editor, "editor").await;
    let folder = fixture.item(drive, None, "F", true).await;
    fixture.share(folder, &editor, "editor").await;
    let (status, body) = trash(&fixture, &editor, &[folder]).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    // Now only a viewer of the drive: the share is on the folder, not on the root it returns to.
    sqlx::query("UPDATE drive_members SET role = 'viewer' WHERE user_id = $1")
        .bind(&editor.id)
        .execute(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(
        restore(&fixture, &editor, folder).await.0,
        StatusCode::FORBIDDEN
    );
}

#[tokio::test]
async fn a_purged_workspace_deletes_a_big_tree_and_queues_its_blobs() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let workspace: Id = fixture.workspace_id.parse().unwrap();
    let finalization = fixture.uploads.begin_finalization().await;
    let prepared = finalization
        .prepare_bytes(workspace, b"purged with its workspace")
        .await
        .unwrap();
    let mut transaction = fixture.db().immediate_transaction().await.unwrap();
    let blob = finalization
        .finalize_bytes_in_transaction(&mut transaction, &prepared)
        .await
        .unwrap();
    // A folder with files, which sort before more than a batch of other files at the root.
    let mut parent = None;
    for index in 0..5 {
        let folder = Id::new_v7();
        sqlx::query(
            "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, created_by, \
             updated_by, created_at, updated_at, version) VALUES ($1, $2, $3, $4, 'folder', $5, $5, $6, $6, 1, 1, 0)",
        )
        .bind(folder.to_string())
        .bind(&fixture.workspace_id)
        .bind(drive.to_string())
        .bind(parent)
        .bind(format!("a{index}"))
        .bind(&fixture.owner.id)
        .execute(&mut *transaction)
        .await
        .unwrap();
        parent = Some(folder.to_string());
    }
    for index in 0..2_700 {
        let inside = index < 600;
        sqlx::query(
            "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, blob_id, \
             byte_size, created_by, updated_by, created_at, updated_at, version) \
             VALUES ($1, $2, $3, $4, 'file', $5, $5, $6, 25, $7, $7, 1, 1, 0)",
        )
        .bind(Id::new_v7().to_string())
        .bind(&fixture.workspace_id)
        .bind(drive.to_string())
        .bind(parent.clone().filter(|_| inside))
        .bind(format!("{}{index:04}", if inside { "b" } else { "c" }))
        .bind(blob.id.to_string())
        .bind(&fixture.owner.id)
        .execute(&mut *transaction)
        .await
        .unwrap();
    }
    sqlx::query("UPDATE workspaces SET deleted_at = 1 WHERE id = $1")
        .bind(&fixture.workspace_id)
        .execute(&mut *transaction)
        .await
        .unwrap();
    transaction.commit().await.unwrap();
    drop(finalization);

    WorkspaceRepository::new((**fixture.db()).clone())
        .purge_retention(TimestampMillis::now())
        .await
        .unwrap();

    assert_eq!(rows(&fixture).await, 0);
    let left: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM workspaces WHERE id = $1")
        .bind(&fixture.workspace_id)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(left, 0);
    let queued: Vec<String> =
        sqlx::query_scalar("SELECT path FROM attachment_file_deletions WHERE path_kind = 'blob'")
            .fetch_all(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(queued, [blob.storage_key]);
}
