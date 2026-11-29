use crate::drive_fixture::{Fixture, TestUser};
use axum::http::StatusCode;
use orbit_domain::WorkspaceRole;
use orbit_platform::{Id, TimestampMillis};
use orbit_server::repositories::workspaces::WorkspaceRepository;
use serde_json::{Value, json};

fn base(fixture: &Fixture) -> String {
    format!("/api/v1/workspaces/{}/drive", fixture.workspace_id)
}

/// Removes `user` from the workspace, as the owner does.
async fn remove(fixture: &Fixture, user: &TestUser) {
    let (membership, version): (String, i64) = sqlx::query_as(
        "SELECT id, version FROM memberships WHERE workspace_id = $1 AND user_id = $2",
    )
    .bind(&fixture.workspace_id)
    .bind(&user.id)
    .fetch_one(fixture.db().pool())
    .await
    .unwrap();
    WorkspaceRepository::new((**fixture.db()).clone())
        .remove_member(
            fixture.workspace_id.parse().unwrap(),
            membership.parse().unwrap(),
            fixture.owner.id.parse().unwrap(),
            u64::try_from(version).unwrap(),
            "request",
            TimestampMillis::now(),
        )
        .await
        .unwrap();
}

async fn count(fixture: &Fixture, sql: &'static str, binds: &[&str]) -> i64 {
    let mut query = sqlx::query_scalar(sql);
    for bind in binds {
        query = query.bind(*bind);
    }
    query.fetch_one(fixture.db().pool()).await.unwrap()
}

async fn set_size(fixture: &Fixture, item: Id, bytes: i64) {
    sqlx::query("UPDATE drive_items SET byte_size = $1 WHERE id = $2")
        .bind(bytes)
        .bind(item.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
}

async fn pending_upload(fixture: &Fixture, user: &TestUser, drive: Id) -> String {
    let id = Id::new_v7().to_string();
    let now = TimestampMillis::now().as_millis();
    sqlx::query(
        "INSERT INTO drive_uploads (id, workspace_id, user_id, drive_id, name, size, storage, staging_key, \
         created_at, expires_at, lease_until) VALUES ($1, $2, $3, $4, 'big.bin', 10, 'local', 'k', $5, $6, $6)",
    )
    .bind(&id)
    .bind(&fixture.workspace_id)
    .bind(&user.id)
    .bind(drive.to_string())
    .bind(now)
    .bind(now + 86_400_000)
    .execute(fixture.db().pool())
    .await
    .unwrap();
    id
}

async fn admin_get(fixture: &Fixture, user: &TestUser, path: &str) -> (StatusCode, Value) {
    fixture
        .request(
            "GET",
            &format!("{}/admin/{path}", base(fixture)),
            user,
            None,
        )
        .await
}

async fn transfer(fixture: &Fixture, user: &TestUser, drive: Id, to: Value) -> (StatusCode, Value) {
    fixture
        .request(
            "POST",
            &format!("{}/admin/orphans/{drive}/transfer", base(fixture)),
            user,
            Some(json!({ "to": to })),
        )
        .await
}

async fn names_in(fixture: &Fixture, drive: Id, parent: Option<Id>) -> Vec<String> {
    let rows: Vec<String> = sqlx::query_scalar(
        "SELECT name FROM drive_items WHERE drive_id = $1 AND COALESCE(parent_id, '') = $2 ORDER BY name",
    )
    .bind(drive.to_string())
    .bind(parent.map(|p| p.to_string()).unwrap_or_default())
    .fetch_all(fixture.db().pool())
    .await
    .unwrap();
    rows
}

#[tokio::test]
async fn removed_member_loses_drive_but_shares_they_made_remain() {
    let fixture = Fixture::new().await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let shared = fixture.shared_drive("Team", None).await;
    fixture.drive_member(shared, &ann, "editor").await;
    let owner_drive = fixture.personal_drive(&fixture.owner).await;
    let to_ann = fixture.item(owner_drive, None, "to-ann.txt", false).await;
    fixture.share(to_ann, &ann, "viewer").await;
    let ann_drive = fixture.personal_drive(&ann).await;
    let by_ann = fixture.item(ann_drive, None, "by-ann.txt", false).await;
    sqlx::query(
        "INSERT INTO drive_shares (item_id, user_id, role, shared_by, created_at) VALUES ($1, $2, 'viewer', $3, 1)",
    )
    .bind(by_ann.to_string())
    .bind(&fixture.owner.id)
    .bind(&ann.id)
    .execute(fixture.db().pool())
    .await
    .unwrap();

    remove(&fixture, &ann).await;

    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM drive_members WHERE user_id = $1",
            &[&ann.id]
        )
        .await,
        0
    );
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM drive_shares WHERE user_id = $1",
            &[&ann.id]
        )
        .await,
        0
    );
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM drive_shares WHERE shared_by = $1",
            &[&ann.id]
        )
        .await,
        1
    );
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM drives WHERE id = $1",
            &[&ann_drive.to_string()]
        )
        .await,
        1
    );
}

#[tokio::test]
async fn leaver_pending_uploads_are_expired() {
    let fixture = Fixture::new().await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let shared = fixture.shared_drive("Team", None).await;
    fixture.drive_member(shared, &ann, "editor").await;
    let upload = pending_upload(&fixture, &ann, shared).await;
    let other = pending_upload(&fixture, &fixture.owner, shared).await;
    let before = TimestampMillis::now().as_millis();

    remove(&fixture, &ann).await;

    let (expires, lease): (i64, Option<i64>) =
        sqlx::query_as("SELECT expires_at, lease_until FROM drive_uploads WHERE id = $1")
            .bind(&upload)
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert!(expires >= before && expires <= TimestampMillis::now().as_millis());
    assert_eq!(lease, None);
    let (other_expires,): (i64,) =
        sqlx::query_as("SELECT expires_at FROM drive_uploads WHERE id = $1")
            .bind(&other)
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert!(other_expires > TimestampMillis::now().as_millis());
}

#[tokio::test]
async fn admin_lists_shared_drives_without_content_access() {
    let fixture = Fixture::new().await;
    let admin = fixture.member("Ada", WorkspaceRole::Admin).await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let shared = fixture.shared_drive("Team", None).await;
    fixture.drive_member(shared, &ann, "manager").await;
    let folder = fixture.item(shared, None, "Docs", true).await;
    let file = fixture.item(shared, Some(folder), "a.bin", false).await;
    let trashed = fixture.item(shared, None, "b.bin", false).await;
    set_size(&fixture, file, 100).await;
    set_size(&fixture, trashed, 20).await;
    set_size(&fixture, folder, 999).await;
    sqlx::query("UPDATE drive_items SET trashed_at = 1, trashed_root_id = id WHERE id = $1")
        .bind(trashed.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    fixture.shared_drive("Empty", None).await;

    let (status, body) = admin_get(&fixture, &admin, "drives").await;

    assert_eq!(status, StatusCode::OK, "{body}");
    let items = body["items"].as_array().unwrap();
    assert_eq!(items.len(), 2);
    assert_eq!(items[0]["name"], "Empty");
    assert_eq!(items[0]["byte_size"], 0);
    assert_eq!(items[1]["name"], "Team");
    assert_eq!(items[1]["members"], 1);
    assert_eq!(items[1]["byte_size"], 120);
    // The admin is no member: the content stays closed.
    let (status, _) = fixture
        .request(
            "GET",
            &format!("{}/drives/{shared}/items", base(&fixture)),
            &admin,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn member_cannot_use_admin_routes_403() {
    let fixture = Fixture::new().await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let guest = fixture.member("Gus", WorkspaceRole::Guest).await;
    let shared = fixture.shared_drive("Team", None).await;
    let orphan = fixture.personal_drive(&ann).await;
    for user in [&ann, &guest] {
        for path in ["drives", "orphans"] {
            let (status, _) = admin_get(&fixture, user, path).await;
            assert_eq!(status, StatusCode::FORBIDDEN, "{path}");
        }
        let (status, _) = transfer(&fixture, user, orphan, json!({ "user_id": ann.id })).await;
        assert_eq!(status, StatusCode::FORBIDDEN);
        let (status, _) = fixture
            .request(
                "DELETE",
                &format!("{}/admin/orphans/{orphan}", base(&fixture)),
                user,
                None,
            )
            .await;
        assert_eq!(status, StatusCode::FORBIDDEN);
        let (status, _) = fixture
            .request(
                "PATCH",
                &format!("{}/admin/drives/{shared}", base(&fixture)),
                user,
                Some(json!({ "expected_version": 0, "name": "x" })),
            )
            .await;
        assert_eq!(status, StatusCode::FORBIDDEN);
        let (status, _) = fixture
            .request(
                "DELETE",
                &format!(
                    "{}/admin/drives/{shared}/members/{}",
                    base(&fixture),
                    ann.id
                ),
                user,
                None,
            )
            .await;
        assert_eq!(status, StatusCode::FORBIDDEN);
        let (status, _) = fixture
            .request(
                "PUT",
                &format!(
                    "{}/admin/drives/{shared}/members/{}",
                    base(&fixture),
                    ann.id
                ),
                user,
                Some(json!({ "role": "manager" })),
            )
            .await;
        assert_eq!(status, StatusCode::FORBIDDEN);
    }
}

#[tokio::test]
async fn admin_patches_shared_drive_without_membership() {
    let fixture = Fixture::new().await;
    let admin = fixture.member("Ada", WorkspaceRole::Admin).await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    let shared = fixture.shared_drive("Team", None).await;
    fixture.drive_member(shared, &ann, "manager").await;
    let path = format!("{}/admin/drives/{shared}", base(&fixture));

    let (status, body) = fixture
        .request(
            "PATCH",
            &path,
            &admin,
            Some(json!({ "expected_version": 0, "name": "Renamed" })),
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["name"], "Renamed");
    assert_eq!(body["role"], Value::Null);

    let member = format!("{path}/members/{}", bob.id);
    let (status, body) = fixture
        .request("PUT", &member, &admin, Some(json!({ "role": "editor" })))
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["role"], "editor");

    // The last manager still cannot leave.
    let (status, body) = fixture
        .request(
            "DELETE",
            &format!("{path}/members/{}", ann.id),
            &admin,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::CONFLICT, "{body}");
    let (status, _) = fixture.request("DELETE", &member, &admin, None).await;
    assert_eq!(status, StatusCode::NO_CONTENT);

    // A drive that lost its last manager (a leaver) is fixed by the admin.
    remove(&fixture, &ann).await;
    let (status, body) = fixture
        .request(
            "PUT",
            &format!("{path}/members/{}", fixture.owner.id),
            &admin,
            Some(json!({ "role": "manager" })),
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    // A personal drive is not a shared drive.
    let personal = fixture.personal_drive(&bob).await;
    let (status, _) = fixture
        .request(
            "PATCH",
            &format!("{}/admin/drives/{personal}", base(&fixture)),
            &admin,
            Some(json!({ "expected_version": 0, "name": "x" })),
        )
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    // Still no content access.
    let (status, _) = fixture
        .request(
            "GET",
            &format!("{}/drives/{shared}/items", base(&fixture)),
            &admin,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn transfer_moves_items_and_keeps_shares() {
    let fixture = Fixture::new().await;
    let admin = fixture.member("Ada", WorkspaceRole::Admin).await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    let ann_drive = fixture.personal_drive(&ann).await;
    let folder = fixture.item(ann_drive, None, "Plans", true).await;
    let file = fixture.item(ann_drive, Some(folder), "q1.txt", false).await;
    fixture.item(ann_drive, None, "loose.txt", false).await;
    fixture.share(folder, &bob, "viewer").await;
    remove(&fixture, &ann).await;

    let (status, body) = admin_get(&fixture, &admin, "orphans").await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["items"][0]["owner_email"], "ann@example.com");
    assert_eq!(body["items"][0]["owner_name"], "Ann");

    // A removed member is no target.
    let (status, _) = transfer(&fixture, &admin, ann_drive, json!({ "user_id": ann.id })).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);
    let (status, _) = transfer(&fixture, &admin, ann_drive, json!({})).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);

    let (status, body) = transfer(&fixture, &admin, ann_drive, json!({ "user_id": bob.id })).await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{body}");

    let bob_drive: String =
        sqlx::query_scalar("SELECT id FROM drives WHERE kind = 'personal' AND owner_user_id = $1")
            .bind(&bob.id)
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    let bob_drive: Id = bob_drive.parse().unwrap();
    let (name_folder, folder_id): (String, String) = sqlx::query_as(
        "SELECT name, id FROM drive_items WHERE drive_id = $1 AND parent_id IS NULL",
    )
    .bind(bob_drive.to_string())
    .fetch_one(fixture.db().pool())
    .await
    .unwrap();
    assert_eq!(name_folder, "Ann");
    let ann_folder: Id = folder_id.parse().unwrap();
    assert_eq!(
        names_in(&fixture, bob_drive, Some(ann_folder)).await,
        ["Plans", "loose.txt"]
    );
    let (drive_of_file,): (String,) =
        sqlx::query_as("SELECT drive_id FROM drive_items WHERE id = $1")
            .bind(file.to_string())
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(drive_of_file, bob_drive.to_string());
    // The share stays, and the orphan drive is gone.
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM drive_shares WHERE item_id = $1",
            &[&folder.to_string()]
        )
        .await,
        1
    );
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM drives WHERE id = $1",
            &[&ann_drive.to_string()]
        )
        .await,
        0
    );
    let (_, body) = admin_get(&fixture, &admin, "orphans").await;
    assert_eq!(body["items"].as_array().unwrap().len(), 0);
    let (status, _) = fixture
        .request(
            "GET",
            &format!("{}/items/{file}", base(&fixture)),
            &bob,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK);
}

#[tokio::test]
async fn transfer_to_shared_drive_root_uses_unique_names() {
    let fixture = Fixture::new().await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let ann_drive = fixture.personal_drive(&ann).await;
    let shared = fixture.shared_drive("Team", None).await;
    fixture.item(shared, None, "report.pdf", false).await;
    let folder = fixture.item(ann_drive, None, "Docs", true).await;
    fixture.item(ann_drive, Some(folder), "in.txt", false).await;
    fixture.item(ann_drive, None, "report.pdf", false).await;
    remove(&fixture, &ann).await;

    let (status, body) = transfer(
        &fixture,
        &fixture.owner,
        ann_drive,
        json!({ "drive_id": shared.to_string() }),
    )
    .await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{body}");

    assert_eq!(
        names_in(&fixture, shared, None).await,
        ["Docs", "report (1).pdf", "report.pdf"]
    );
    assert_eq!(names_in(&fixture, shared, Some(folder)).await, ["in.txt"]);
    // A drive that is not a live shared drive is refused.
    let other = fixture.personal_drive(&fixture.owner).await;
    let orphan2 = fixture.member("Zed", WorkspaceRole::Member).await;
    let zed_drive = fixture.personal_drive(&orphan2).await;
    remove(&fixture, &orphan2).await;
    let (status, _) = transfer(
        &fixture,
        &fixture.owner,
        zed_drive,
        json!({ "drive_id": other.to_string() }),
    )
    .await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);
}

#[tokio::test]
async fn transfer_refuses_a_tree_that_gets_too_deep() {
    let fixture = Fixture::new().await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let ann_drive = fixture.personal_drive(&ann).await;
    let mut parent = None;
    for level in 0..100 {
        parent = Some(
            fixture
                .item(ann_drive, parent, &format!("d{level}"), true)
                .await,
        );
    }
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    remove(&fixture, &ann).await;

    // 100 levels fit a drive root but not one folder deeper.
    let (status, body) = transfer(
        &fixture,
        &fixture.owner,
        ann_drive,
        json!({ "user_id": bob.id }),
    )
    .await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{body}");
    assert_eq!(body["code"], "too_deep");
    let shared = fixture.shared_drive("Team", None).await;
    let (status, body) = transfer(
        &fixture,
        &fixture.owner,
        ann_drive,
        json!({ "drive_id": shared.to_string() }),
    )
    .await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{body}");
}

#[tokio::test]
async fn orphans_list_and_delete_purges_later() {
    let fixture = Fixture::new().await;
    let admin = fixture.member("Ada", WorkspaceRole::Admin).await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let ann_drive = fixture.personal_drive(&ann).await;
    let folder = fixture.item(ann_drive, None, "Old", true).await;
    let file = fixture.item(ann_drive, Some(folder), "a.bin", false).await;
    set_size(&fixture, file, 42).await;
    fixture.personal_drive(&admin).await;
    let upload = pending_upload(&fixture, &ann, ann_drive).await;
    remove(&fixture, &ann).await;

    let (status, body) = admin_get(&fixture, &admin, "orphans").await;
    assert_eq!(status, StatusCode::OK, "{body}");
    let items = body["items"].as_array().unwrap();
    assert_eq!(items.len(), 1);
    assert_eq!(items[0]["drive_id"], ann_drive.to_string());
    assert_eq!(items[0]["owner_user_id"], ann.id);
    assert_eq!(items[0]["byte_size"], 42);

    // A current member's drive is not an orphan.
    let member_drive = admin_drive(&fixture, &admin).await;
    let (status, _) = fixture
        .request(
            "DELETE",
            &format!("{}/admin/orphans/{member_drive}", base(&fixture)),
            &admin,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND);

    let (status, body) = fixture
        .request(
            "DELETE",
            &format!("{}/admin/orphans/{ann_drive}", base(&fixture)),
            &admin,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{body}");
    // Gone at once from the list, but the rows wait for the purge.
    let (_, body) = admin_get(&fixture, &admin, "orphans").await;
    assert_eq!(body["items"].as_array().unwrap().len(), 0);
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM drive_items WHERE drive_id = $1",
            &[&ann_drive.to_string()]
        )
        .await,
        2
    );
    let (expires,): (i64,) = sqlx::query_as("SELECT expires_at FROM drive_uploads WHERE id = $1")
        .bind(&upload)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert!(expires <= TimestampMillis::now().as_millis());

    let workspaces = WorkspaceRepository::new((**fixture.db()).clone());
    workspaces
        .purge_retention(TimestampMillis::now())
        .await
        .unwrap();
    // The pending upload still needs its staging aborted: the items (its parent cascades) and the drive wait.
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM drive_items WHERE drive_id = $1",
            &[&ann_drive.to_string()]
        )
        .await,
        2
    );
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM drive_uploads WHERE id = $1",
            &[&upload]
        )
        .await,
        1
    );
    // The expiry job aborted the staging and removed the row.
    sqlx::query("DELETE FROM drive_uploads WHERE id = $1")
        .bind(&upload)
        .execute(fixture.db().pool())
        .await
        .unwrap();
    workspaces
        .purge_retention(TimestampMillis::now())
        .await
        .unwrap();
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM drive_items WHERE drive_id = $1",
            &[&ann_drive.to_string()]
        )
        .await,
        0
    );
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM drives WHERE id = $1",
            &[&ann_drive.to_string()]
        )
        .await,
        0
    );
}

async fn admin_drive(fixture: &Fixture, user: &TestUser) -> String {
    sqlx::query_scalar("SELECT id FROM drives WHERE kind = 'personal' AND owner_user_id = $1")
        .bind(&user.id)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

/// Adds `user` back to the workspace, as an invitation does.
async fn rejoin(fixture: &Fixture, user: &TestUser) {
    let now = TimestampMillis::now().as_millis();
    sqlx::query(
        "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) \
         VALUES ($1, $2, $3, 'member', 0, $4, $4)",
    )
    .bind(Id::new_v7().to_string())
    .bind(&fixture.workspace_id)
    .bind(&user.id)
    .bind(now)
    .execute(fixture.db().pool())
    .await
    .unwrap();
}

async fn my_drive(fixture: &Fixture, user: &TestUser) -> Value {
    let (status, body) = fixture
        .request(
            "GET",
            &format!("{}/drives/personal", base(fixture)),
            user,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    body
}

#[tokio::test]
async fn rejoining_user_gets_an_untouched_orphan_drive_back() {
    let fixture = Fixture::new().await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let drive = fixture.personal_drive(&ann).await;
    let file = fixture.item(drive, None, "keep.txt", false).await;
    remove(&fixture, &ann).await;
    rejoin(&fixture, &ann).await;

    let mine = my_drive(&fixture, &ann).await;

    assert_eq!(mine["id"], drive.to_string());
    let (status, _) = fixture
        .request(
            "GET",
            &format!("{}/items/{file}", base(&fixture)),
            &ann,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK);
}

#[tokio::test]
async fn rejoining_user_gets_a_fresh_drive_after_an_admin_delete() {
    let fixture = Fixture::new().await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let drive = fixture.personal_drive(&ann).await;
    fixture.item(drive, None, "gone.txt", false).await;
    remove(&fixture, &ann).await;
    let (status, _) = fixture
        .request(
            "DELETE",
            &format!("{}/admin/orphans/{drive}", base(&fixture)),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT);
    rejoin(&fixture, &ann).await;

    let mine = my_drive(&fixture, &ann).await;

    assert_ne!(mine["id"], drive.to_string());
    let fresh = mine["id"].as_str().unwrap();
    let (status, body) = fixture
        .request(
            "GET",
            &format!("{}/drives/{fresh}/items", base(&fixture)),
            &ann,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["items"].as_array().unwrap().len(), 0);
    let (status, body) = fixture
        .request(
            "POST",
            &format!("{}/folders", base(&fixture)),
            &ann,
            Some(json!({ "drive_id": fresh, "parent_id": null, "name": "New" })),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{body}");
}

#[tokio::test]
async fn transfer_with_a_pending_upload_marks_the_drive_and_expires_the_upload() {
    let fixture = Fixture::new().await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    let drive = fixture.personal_drive(&ann).await;
    fixture.item(drive, None, "a.txt", false).await;
    let upload = pending_upload(&fixture, &ann, drive).await;
    remove(&fixture, &ann).await;

    let (status, body) = transfer(
        &fixture,
        &fixture.owner,
        drive,
        json!({ "user_id": bob.id }),
    )
    .await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{body}");

    let (deleted_at,): (Option<i64>,) =
        sqlx::query_as("SELECT deleted_at FROM drives WHERE id = $1")
            .bind(drive.to_string())
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert!(deleted_at.is_some());
    let (expires,): (i64,) = sqlx::query_as("SELECT expires_at FROM drive_uploads WHERE id = $1")
        .bind(&upload)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert!(expires <= TimestampMillis::now().as_millis());
    let (_, body) = admin_get(&fixture, &fixture.owner, "orphans").await;
    assert_eq!(body["items"].as_array().unwrap().len(), 0);
}

#[tokio::test]
async fn orphans_of_another_workspace_stay_hidden() {
    let fixture = Fixture::new().await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    let (workspace, membership, drive) = (Id::new_v7(), Id::new_v7(), Id::new_v7());
    let mut tx = fixture.db().pool().begin().await.unwrap();
    sqlx::query(
        "INSERT INTO workspaces (id, name, created_at, updated_at, owner_membership_id) VALUES ($1, 'Other', 1, 1, $2)",
    )
    .bind(workspace.to_string())
    .bind(membership.to_string())
    .execute(&mut *tx)
    .await
    .unwrap();
    sqlx::query(
        "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ($1, $2, $3, 'owner', 1, 1)",
    )
    .bind(membership.to_string())
    .bind(workspace.to_string())
    .bind(&bob.id)
    .execute(&mut *tx)
    .await
    .unwrap();
    sqlx::query(
        "INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, created_at, updated_at) \
         VALUES ($1, $2, 'personal', $3, $3, 1, 1)",
    )
    .bind(drive.to_string())
    .bind(workspace.to_string())
    .bind(&ann.id)
    .execute(&mut *tx)
    .await
    .unwrap();
    tx.commit().await.unwrap();

    let (_, body) = admin_get(&fixture, &fixture.owner, "orphans").await;
    assert_eq!(body["items"].as_array().unwrap().len(), 0);
    let (status, _) = transfer(
        &fixture,
        &fixture.owner,
        drive,
        json!({ "user_id": bob.id }),
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    let (status, _) = fixture
        .request(
            "DELETE",
            &format!("{}/admin/orphans/{drive}", base(&fixture)),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM drives WHERE id = $1 AND deleted_at IS NULL",
            &[&drive.to_string()]
        )
        .await,
        1
    );
}

const RETENTION_MILLIS: i64 = 30 * 24 * 60 * 60 * 1000;

async fn create_drive(fixture: &Fixture, name: &str, project: &str) -> (StatusCode, Value) {
    fixture
        .request(
            "POST",
            &format!("{}/drives", base(fixture)),
            &fixture.owner,
            Some(json!({ "name": name, "project_id": project })),
        )
        .await
}

#[tokio::test]
async fn deleted_shared_drive_frees_its_project_and_is_purged_after_30_days() {
    let fixture = Fixture::new().await;
    let project = fixture.project_id().await;
    let (status, drive) = create_drive(&fixture, "Old", &project).await;
    assert_eq!(status, StatusCode::CREATED, "{drive}");
    let drive_id: Id = drive["id"].as_str().unwrap().parse().unwrap();
    let folder = fixture.item(drive_id, None, "Folder", true).await;
    let file = fixture.item(drive_id, Some(folder), "a.bin", false).await;
    let finalization = fixture.uploads.begin_finalization().await;
    let prepared = finalization
        .prepare_bytes(
            fixture.workspace_id.parse().unwrap(),
            b"shared drive bytes!",
        )
        .await
        .unwrap();
    let mut transaction = fixture.db().immediate_transaction().await.unwrap();
    let stored = finalization
        .finalize_bytes_in_transaction(&mut transaction, &prepared)
        .await
        .unwrap();
    transaction.commit().await.unwrap();
    drop(finalization);
    let blob = stored.id.to_string();
    sqlx::query("UPDATE attachment_blobs SET quarantine_until = 0 WHERE id = $1")
        .bind(&blob)
        .execute(fixture.db().pool())
        .await
        .unwrap();
    sqlx::query("UPDATE drive_items SET blob_id = $1, byte_size = 10 WHERE id = $2")
        .bind(&blob)
        .bind(file.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let upload = pending_upload(&fixture, &fixture.owner, drive_id).await;
    // A share holder with no role on the drive.
    sqlx::query("UPDATE projects SET private = 1 WHERE id = $1")
        .bind(&project)
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let holder = fixture.member("Holder", WorkspaceRole::Member).await;
    fixture.share(folder, &holder, "viewer").await;

    let (status, body) = fixture
        .request(
            "DELETE",
            &format!(
                "{}/drives/{drive_id}?expected_version={}",
                base(&fixture),
                drive["version"]
            ),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{body}");
    let (deleted_at, project_id): (i64, Option<String>) =
        sqlx::query_as("SELECT deleted_at, project_id FROM drives WHERE id = $1")
            .bind(drive_id.to_string())
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(project_id, None);
    let told: String = sqlx::query_scalar(
        "SELECT recipients_json FROM live_events WHERE frame LIKE '%drive_removed%'",
    )
    .fetch_one(fixture.db().pool())
    .await
    .unwrap();
    assert!(
        told.contains(&holder.id) && told.contains(&fixture.owner.id),
        "{told}"
    );
    let expires: i64 = sqlx::query_scalar("SELECT expires_at FROM drive_uploads WHERE id = $1")
        .bind(&upload)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert!(expires <= TimestampMillis::now().as_millis());

    // The project can get a new drive at once.
    let (status, body) = create_drive(&fixture, "New", &project).await;
    assert_eq!(status, StatusCode::CREATED, "{body}");
    assert_eq!(body["project_id"], project);

    // The expiry job aborted the staging and removed the upload row.
    sqlx::query("DELETE FROM drive_uploads WHERE id = $1")
        .bind(&upload)
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let items = "SELECT COUNT(*) FROM drive_items WHERE drive_id = $1";
    let workspaces = WorkspaceRepository::new((**fixture.db()).clone());
    workspaces
        .purge_retention(TimestampMillis::from_millis(
            deleted_at + RETENTION_MILLIS - 1,
        ))
        .await
        .unwrap();
    assert_eq!(count(&fixture, items, &[&drive_id.to_string()]).await, 2);

    workspaces
        .purge_retention(TimestampMillis::from_millis(deleted_at + RETENTION_MILLIS))
        .await
        .unwrap();
    assert_eq!(count(&fixture, items, &[&drive_id.to_string()]).await, 0);
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM drives WHERE id = $1",
            &[&drive_id.to_string()]
        )
        .await,
        0
    );
    // Nothing refers to the blob any more, so it leaves storage and stops counting in the quota.
    let later = deleted_at + RETENTION_MILLIS + 48 * 60 * 60 * 1000;
    let reconciled = fixture.uploads.reconcile(later).await.unwrap();
    assert_eq!(reconciled.deleted_blobs, 1);
    assert!(!fixture.store.path(&stored.storage_key).unwrap().exists());
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM attachment_blobs WHERE id = $1 AND deleted_at IS NULL",
            &[&blob]
        )
        .await,
        0
    );
}

#[tokio::test]
async fn deleted_account_loses_drive_access_and_the_last_manager_check_holds() {
    let fixture = Fixture::new().await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    let shared = fixture.shared_drive("Team", None).await;
    fixture.drive_member(shared, &ann, "manager").await;
    fixture.drive_member(shared, &bob, "manager").await;
    let owner_drive = fixture.personal_drive(&fixture.owner).await;
    let to_ann = fixture.item(owner_drive, None, "to-ann.txt", false).await;
    fixture.share(to_ann, &ann, "viewer").await;
    let ann_drive = fixture.personal_drive(&ann).await;
    let upload = pending_upload(&fixture, &ann, ann_drive).await;

    orbit_server::repositories::identity::IdentityRepository::new((**fixture.db()).clone())
        .delete_account(ann.id.parse().unwrap(), "request", TimestampMillis::now())
        .await
        .unwrap();

    for sql in [
        "SELECT COUNT(*) FROM drive_members WHERE user_id = $1",
        "SELECT COUNT(*) FROM drive_shares WHERE user_id = $1",
    ] {
        assert_eq!(count(&fixture, sql, &[&ann.id]).await, 0, "{sql}");
    }
    let expires: i64 = sqlx::query_scalar("SELECT expires_at FROM drive_uploads WHERE id = $1")
        .bind(&upload)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert!(expires <= TimestampMillis::now().as_millis());
    // Bob is the only manager left, so he cannot step down.
    let (status, body) = fixture
        .request(
            "PUT",
            &format!("{}/drives/{shared}/members/{}", base(&fixture), bob.id),
            &bob,
            Some(json!({ "role": "editor" })),
        )
        .await;
    assert_eq!(status, StatusCode::CONFLICT, "{body}");
    assert_eq!(body["code"], "last_manager");
    // The account's My Drive is an orphan for the admins.
    let (_, body) = admin_get(&fixture, &fixture.owner, "orphans").await;
    assert_eq!(body["items"][0]["drive_id"], ann_drive.to_string());
}

#[tokio::test]
async fn deleted_account_is_cleaned_up_in_every_workspace_and_no_one_else_is() {
    let mut fixture = Fixture::new().await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    let first = fixture.workspace_id.clone();
    let (status, body) = fixture
        .request(
            "POST",
            "/api/v1/workspaces",
            &fixture.owner,
            Some(json!({ "name": "Two" })),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{body}");
    let second = body["id"].as_str().unwrap().to_owned();
    for user in [&ann, &bob] {
        sqlx::query(
            "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) \
             VALUES ($1, $2, $3, 'member', 0, 1, 1)",
        )
        .bind(Id::new_v7().to_string())
        .bind(&second)
        .bind(&user.id)
        .execute(fixture.db().pool())
        .await
        .unwrap();
    }
    let mut uploads = Vec::new();
    for workspace in [first, second] {
        fixture.workspace_id = workspace;
        let shared = fixture.shared_drive("Team", None).await;
        let drive = fixture.personal_drive(&fixture.owner).await;
        let item = fixture.item(drive, None, "file.txt", false).await;
        for user in [&ann, &bob] {
            fixture.drive_member(shared, user, "manager").await;
            fixture.share(item, user, "viewer").await;
            let own = fixture.personal_drive(user).await;
            uploads.push((user.id == ann.id, pending_upload(&fixture, user, own).await));
        }
    }

    orbit_server::repositories::identity::IdentityRepository::new((**fixture.db()).clone())
        .delete_account(ann.id.parse().unwrap(), "request", TimestampMillis::now())
        .await
        .unwrap();

    for sql in [
        "SELECT COUNT(*) FROM drive_members WHERE user_id = $1",
        "SELECT COUNT(*) FROM drive_shares WHERE user_id = $1",
    ] {
        assert_eq!(count(&fixture, sql, &[&ann.id]).await, 0, "{sql}");
        assert_eq!(count(&fixture, sql, &[&bob.id]).await, 2, "{sql}");
    }
    let now = TimestampMillis::now().as_millis();
    for (anns, upload) in uploads {
        let expires: i64 = sqlx::query_scalar("SELECT expires_at FROM drive_uploads WHERE id = $1")
            .bind(&upload)
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
        assert_eq!(expires <= now, anns);
    }
}

/// Changes `user`'s role in the workspace, as the owner does.
async fn set_role(fixture: &Fixture, user: &TestUser, role: WorkspaceRole) {
    let (membership, version): (String, i64) = sqlx::query_as(
        "SELECT id, version FROM memberships WHERE workspace_id = $1 AND user_id = $2",
    )
    .bind(&fixture.workspace_id)
    .bind(&user.id)
    .fetch_one(fixture.db().pool())
    .await
    .unwrap();
    WorkspaceRepository::new((**fixture.db()).clone())
        .change_role(
            fixture.workspace_id.parse().unwrap(),
            membership.parse().unwrap(),
            fixture.owner.id.parse().unwrap(),
            role,
            u64::try_from(version).unwrap(),
            "request",
            TimestampMillis::now(),
        )
        .await
        .unwrap();
}

/// Adds `user` back to the workspace as a guest, as an invitation for a guest does.
async fn rejoin_as_guest(fixture: &Fixture, user: &TestUser) {
    let now = TimestampMillis::now().as_millis();
    sqlx::query(
        "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) \
         VALUES ($1, $2, $3, 'guest', 0, $4, $4)",
    )
    .bind(Id::new_v7().to_string())
    .bind(&fixture.workspace_id)
    .bind(&user.id)
    .bind(now)
    .execute(fixture.db().pool())
    .await
    .unwrap();
}

#[tokio::test]
async fn a_member_back_as_a_guest_leaves_an_orphan_drive_that_can_be_transferred() {
    let fixture = Fixture::new().await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    let ann_drive = fixture.personal_drive(&ann).await;
    fixture.item(ann_drive, None, "mine.txt", false).await;
    remove(&fixture, &ann).await;
    rejoin_as_guest(&fixture, &ann).await;

    // A guest has no Drive, so their My Drive stays an orphan for the admins.
    let (status, body) = admin_get(&fixture, &fixture.owner, "orphans").await;
    assert_eq!(status, StatusCode::OK, "{body}");
    let items = body["items"].as_array().unwrap();
    assert_eq!(items.len(), 1, "{body}");
    assert_eq!(items[0]["drive_id"], ann_drive.to_string());

    let (status, body) = transfer(
        &fixture,
        &fixture.owner,
        ann_drive,
        json!({ "user_id": bob.id }),
    )
    .await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{body}");
    let bob_drive = admin_drive(&fixture, &bob).await;
    assert_eq!(
        names_in(&fixture, bob_drive.parse().unwrap(), None).await,
        ["Ann"]
    );
}

#[tokio::test]
async fn guest_promoted_again_gets_an_untouched_drive_back() {
    let fixture = Fixture::new().await;
    let ann = fixture.member("Ann", WorkspaceRole::Member).await;
    let drive = fixture.personal_drive(&ann).await;
    let file = fixture.item(drive, None, "keep.txt", false).await;
    remove(&fixture, &ann).await;
    rejoin_as_guest(&fixture, &ann).await;
    set_role(&fixture, &ann, WorkspaceRole::Member).await;

    let mine = my_drive(&fixture, &ann).await;

    assert_eq!(mine["id"], drive.to_string());
    let (_, body) = admin_get(&fixture, &fixture.owner, "orphans").await;
    assert_eq!(body["items"].as_array().unwrap().len(), 0);
    let (status, _) = fixture
        .request(
            "GET",
            &format!("{}/items/{file}", base(&fixture)),
            &ann,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK);
}
