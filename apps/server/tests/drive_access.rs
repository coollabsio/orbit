use crate::drive_fixture::Fixture;
use crate::drive_fixture::TestUser;
use orbit_domain::WorkspaceRole;
use orbit_platform::{Id, TimestampMillis};
use orbit_server::drive::testing as access;

async fn count(fixture: &Fixture, table: &str) -> i64 {
    let sql = match table {
        "drives" => "SELECT COUNT(*) FROM drives",
        "drive_items" => "SELECT COUNT(*) FROM drive_items",
        "drive_shares" => "SELECT COUNT(*) FROM drive_shares",
        "drive_uploads" => "SELECT COUNT(*) FROM drive_uploads",
        other => panic!("no count query for {other}"),
    };
    sqlx::query_scalar(sql)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

#[tokio::test]
async fn migration_creates_drive_tables() {
    let fixture = Fixture::new().await;
    for table in ["drives", "drive_items", "drive_shares", "drive_uploads"] {
        assert_eq!(count(&fixture, table).await, 0, "{table}");
    }

    let now = TimestampMillis::now().as_millis();
    let drive_id = Id::new_v7().to_string();
    let item_id = Id::new_v7().to_string();
    let pool = fixture.db().pool();
    sqlx::query(
        "INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, created_at, updated_at, version) \
         VALUES ($1, $2, 'personal', $3, $3, $4, $4, 0)",
    )
    .bind(&drive_id)
    .bind(&fixture.workspace_id)
    .bind(&fixture.owner.id)
    .bind(now)
    .execute(pool)
    .await
    .unwrap();
    sqlx::query(
        "INSERT INTO drive_items (id, workspace_id, drive_id, kind, name, name_key, created_by, updated_by, \
         created_at, updated_at, version) VALUES ($1, $2, $3, 'folder', 'Docs', 'docs', $4, $4, $5, $5, 0)",
    )
    .bind(&item_id)
    .bind(&fixture.workspace_id)
    .bind(&drive_id)
    .bind(&fixture.owner.id)
    .bind(now)
    .execute(pool)
    .await
    .unwrap();
    sqlx::query(
        "INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, kind, drive_item_id, \
         dedupe_key, created_at) VALUES ($1, $2, $3, $3, 'drive_shared', $4, 'drive-test', $5)",
    )
    .bind(Id::new_v7().to_string())
    .bind(&fixture.workspace_id)
    .bind(&fixture.owner.id)
    .bind(&item_id)
    .bind(now)
    .execute(pool)
    .await
    .unwrap();
    assert_eq!(count(&fixture, "drives").await, 1);
}

fn id(user: &TestUser) -> Id {
    user.id.parse().unwrap()
}

fn ws(fixture: &Fixture) -> Id {
    fixture.workspace_id.parse().unwrap()
}

async fn item_role(fixture: &Fixture, user: &TestUser, item: Id) -> Option<&'static str> {
    let mut conn = fixture.db().pool().acquire().await.unwrap();
    access::role_on_item(&mut conn, ws(fixture), id(user), item)
        .await
        .unwrap()
}

async fn drive_role(fixture: &Fixture, user: &TestUser, drive: Id) -> Option<&'static str> {
    let mut conn = fixture.db().pool().acquire().await.unwrap();
    access::role_on_drive(&mut conn, ws(fixture), id(user), drive)
        .await
        .unwrap()
}

#[tokio::test]
async fn owner_has_owner_role_on_personal_drive() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let item = fixture.item(drive, None, "a.txt", false).await;
    assert_eq!(
        drive_role(&fixture, &fixture.owner, drive).await,
        Some("owner")
    );
    assert_eq!(
        item_role(&fixture, &fixture.owner, item).await,
        Some("owner")
    );
}

#[tokio::test]
async fn other_member_has_none_on_personal_drive() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let item = fixture.item(drive, None, "a.txt", false).await;
    let member = fixture.member("Maya", WorkspaceRole::Member).await;
    let admin = fixture.member("Adam", WorkspaceRole::Admin).await;
    for user in [&member, &admin] {
        assert_eq!(drive_role(&fixture, user, drive).await, None);
        assert_eq!(item_role(&fixture, user, item).await, None);
    }
}

#[tokio::test]
async fn shared_drive_member_role_applies_to_all_items() {
    let fixture = Fixture::new().await;
    let member = fixture.member("Maya", WorkspaceRole::Member).await;
    let admin = fixture.member("Adam", WorkspaceRole::Admin).await;
    let drive = fixture.shared_drive("Marketing", None).await;
    fixture.drive_member(drive, &member, "viewer").await;
    let folder = fixture.item(drive, None, "A", true).await;
    let file = fixture.item(drive, Some(folder), "c.txt", false).await;
    assert_eq!(drive_role(&fixture, &member, drive).await, Some("viewer"));
    assert_eq!(item_role(&fixture, &member, file).await, Some("viewer"));
    // A workspace admin gets no automatic role on a shared drive that is not linked to a project.
    assert_eq!(item_role(&fixture, &admin, file).await, None);
}

#[tokio::test]
async fn share_on_folder_covers_descendants() {
    let fixture = Fixture::new().await;
    let member = fixture.member("Maya", WorkspaceRole::Member).await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let a = fixture.item(drive, None, "A", true).await;
    let b = fixture.item(drive, Some(a), "B", true).await;
    let c = fixture.item(drive, Some(b), "c.txt", false).await;
    let sibling = fixture.item(drive, None, "S", true).await;
    let sibling_file = fixture.item(drive, Some(sibling), "s.txt", false).await;
    fixture.share(a, &member, "editor").await;
    assert_eq!(item_role(&fixture, &member, a).await, Some("editor"));
    assert_eq!(item_role(&fixture, &member, c).await, Some("editor"));
    assert_eq!(item_role(&fixture, &member, sibling).await, None);
    assert_eq!(item_role(&fixture, &member, sibling_file).await, None);
    // The share gives no role on the drive itself.
    assert_eq!(drive_role(&fixture, &member, drive).await, None);

    let mut conn = fixture.db().pool().acquire().await.unwrap();
    let root = access::share_root(&mut conn, ws(&fixture), id(&member), c)
        .await
        .unwrap();
    assert_eq!(root, Some(a));
    // The drive owner has a drive role, so there is no share root.
    let root = access::share_root(&mut conn, ws(&fixture), id(&fixture.owner), c)
        .await
        .unwrap();
    assert_eq!(root, None);
}

#[tokio::test]
async fn share_root_is_the_highest_shared_ancestor() {
    let fixture = Fixture::new().await;
    let member = fixture.member("Maya", WorkspaceRole::Member).await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let a = fixture.item(drive, None, "A", true).await;
    let b = fixture.item(drive, Some(a), "B", true).await;
    let c = fixture.item(drive, Some(b), "c.txt", false).await;
    fixture.share(b, &member, "viewer").await;
    fixture.share(a, &member, "viewer").await;
    let mut conn = fixture.db().pool().acquire().await.unwrap();
    let root = access::share_root(&mut conn, ws(&fixture), id(&member), c)
        .await
        .unwrap();
    assert_eq!(root, Some(a));
}

#[tokio::test]
async fn highest_role_wins() {
    let fixture = Fixture::new().await;
    let member = fixture.member("Maya", WorkspaceRole::Member).await;
    let drive = fixture.shared_drive("Marketing", None).await;
    fixture.drive_member(drive, &member, "viewer").await;
    let folder = fixture.item(drive, None, "A", true).await;
    let file = fixture.item(drive, Some(folder), "c.txt", false).await;
    let other = fixture.item(drive, None, "o.txt", false).await;
    fixture.share(folder, &member, "editor").await;
    assert_eq!(item_role(&fixture, &member, file).await, Some("editor"));
    assert_eq!(item_role(&fixture, &member, other).await, Some("viewer"));
    // A lower share does not lower the drive role.
    let low = fixture.member("Lou", WorkspaceRole::Member).await;
    fixture.drive_member(drive, &low, "manager").await;
    fixture.share(file, &low, "viewer").await;
    assert_eq!(item_role(&fixture, &low, file).await, Some("manager"));
}

#[tokio::test]
async fn project_linked_drive_follows_project_access() {
    let fixture = Fixture::new().await;
    let member = fixture.member("Maya", WorkspaceRole::Member).await;
    let admin = fixture.member("Adam", WorkspaceRole::Admin).await;
    let project = fixture.project_id().await;
    let drive = fixture.shared_drive("Orbit", Some(&project)).await;
    let file = fixture.item(drive, None, "a.txt", false).await;
    assert_eq!(item_role(&fixture, &member, file).await, Some("editor"));
    assert_eq!(item_role(&fixture, &admin, file).await, Some("manager"));

    sqlx::query("UPDATE projects SET private = 1 WHERE id = $1")
        .bind(&project)
        .execute(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(item_role(&fixture, &member, file).await, None);
    assert_eq!(item_role(&fixture, &admin, file).await, Some("manager"));

    // An explicit membership still applies and can raise a role.
    fixture.drive_member(drive, &member, "viewer").await;
    assert_eq!(item_role(&fixture, &member, file).await, Some("viewer"));
    sqlx::query("UPDATE projects SET private = 0 WHERE id = $1")
        .bind(&project)
        .execute(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(item_role(&fixture, &member, file).await, Some("editor"));

    // A project in the trash gives no access; the membership stays.
    sqlx::query("UPDATE projects SET deleted_at = 1 WHERE id = $1")
        .bind(&project)
        .execute(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(item_role(&fixture, &member, file).await, Some("viewer"));
    assert_eq!(item_role(&fixture, &admin, file).await, None);
    let mut conn = fixture.db().pool().acquire().await.unwrap();
    let audience = access::audience(&mut conn, ws(&fixture), file)
        .await
        .unwrap();
    assert_eq!(audience, [id(&member)]);
    let visible = access::visible_item_ids(&mut conn, id(&admin))
        .await
        .unwrap();
    assert!(visible.is_empty());
}

#[tokio::test]
async fn control_characters_in_drive_names_and_icons_are_422() {
    let fixture = Fixture::new().await;
    for body in [
        serde_json::json!({ "name": "a\0b" }),
        serde_json::json!({ "name": "Design", "icon": "a\0b" }),
    ] {
        let (status, _) = fixture
            .request(
                "POST",
                &drive_path(&fixture, "/drives"),
                &fixture.owner,
                Some(body.clone()),
            )
            .await;
        assert_eq!(status, 422, "{body}");
    }
}

#[tokio::test]
async fn guest_has_no_role_even_with_share_row() {
    let fixture = Fixture::new().await;
    let guest = fixture.member("Gus", WorkspaceRole::Guest).await;
    let drive = fixture.shared_drive("Marketing", None).await;
    fixture.drive_member(drive, &guest, "manager").await;
    let file = fixture.item(drive, None, "a.txt", false).await;
    fixture.share(file, &guest, "editor").await;
    assert_eq!(drive_role(&fixture, &guest, drive).await, None);
    assert_eq!(item_role(&fixture, &guest, file).await, None);
    let mut conn = fixture.db().pool().acquire().await.unwrap();
    assert!(
        access::visible_item_ids(&mut conn, id(&guest))
            .await
            .unwrap()
            .is_empty()
    );
    let audience = access::audience(&mut conn, ws(&fixture), file)
        .await
        .unwrap();
    assert!(!audience.contains(&id(&guest)));
}

#[tokio::test]
async fn deleted_drive_gives_no_role() {
    let fixture = Fixture::new().await;
    let member = fixture.member("Maya", WorkspaceRole::Member).await;
    let drive = fixture.shared_drive("Old", None).await;
    fixture.drive_member(drive, &member, "manager").await;
    let file = fixture.item(drive, None, "a.txt", false).await;
    sqlx::query("UPDATE drives SET deleted_at = 1 WHERE id = $1")
        .bind(drive.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(item_role(&fixture, &member, file).await, None);
    let mut conn = fixture.db().pool().acquire().await.unwrap();
    assert!(
        access::visible_item_ids(&mut conn, id(&member))
            .await
            .unwrap()
            .is_empty()
    );
}

#[tokio::test]
async fn visible_items_cte_matches_role_on_item() {
    let fixture = Fixture::new().await;
    let maya = fixture.member("Maya", WorkspaceRole::Member).await;
    let adam = fixture.member("Adam", WorkspaceRole::Admin).await;
    let gus = fixture.member("Gus", WorkspaceRole::Guest).await;
    let owner = fixture.owner.clone();
    let project = fixture.project_id().await;

    let personal = fixture.personal_drive(&owner).await;
    let folder = fixture.item(personal, None, "A", true).await;
    let shared_file = fixture.item(personal, Some(folder), "c.txt", false).await;
    let hidden = fixture.item(personal, None, "h.txt", false).await;
    let team = fixture.shared_drive("Team", None).await;
    fixture.drive_member(team, &maya, "viewer").await;
    let team_file = fixture.item(team, None, "t.txt", false).await;
    let linked = fixture.shared_drive("Orbit", Some(&project)).await;
    let linked_file = fixture.item(linked, None, "l.txt", false).await;
    fixture.share(folder, &maya, "viewer").await;
    fixture.share(folder, &gus, "viewer").await;
    fixture.share(hidden, &adam, "viewer").await;

    // A stray member row on a personal drive must not open it.
    fixture.drive_member(personal, &adam, "manager").await;
    // A personal drive cannot be linked to a project.
    assert!(
        sqlx::query("UPDATE drives SET project_id = $1 WHERE id = $2")
            .bind(&project)
            .bind(personal.to_string())
            .execute(fixture.db().pool())
            .await
            .is_err()
    );

    let items = [folder, shared_file, hidden, team_file, linked_file];
    let mut conn = fixture.db().pool().acquire().await.unwrap();
    let mut some = 0;
    for user in [&owner, &maya, &adam, &gus] {
        let visible = access::visible_item_ids(&mut conn, id(user)).await.unwrap();
        for item in items {
            let role = access::role_on_item(&mut conn, ws(&fixture), id(user), item)
                .await
                .unwrap();
            assert_eq!(
                role.is_some(),
                visible.contains(&item),
                "{} {item}",
                user.id
            );
            some += usize::from(role.is_some());
        }
    }
    assert!(some >= 10, "the sample must exercise both outcomes");

    let audience = access::audience(&mut conn, ws(&fixture), shared_file)
        .await
        .unwrap();
    let mut expected = vec![id(&owner), id(&maya)];
    expected.sort_by_key(ToString::to_string);
    let mut audience = audience;
    audience.sort_by_key(ToString::to_string);
    assert_eq!(audience, expected);
}

#[tokio::test]
async fn sibling_names_unique_at_root() {
    let fixture = Fixture::new().await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let first = fixture.item(drive, None, "Report.txt", false).await;
    let now = TimestampMillis::now().as_millis();
    let insert = |name: &'static str| {
        let sql = "INSERT INTO drive_items (id, workspace_id, drive_id, kind, name, name_key, created_by, \
                   updated_by, created_at, updated_at, version) VALUES ($1, $2, $3, 'file', $4, $5, $6, $6, $7, $7, 0)";
        sqlx::query(sql)
            .bind(Id::new_v7().to_string())
            .bind(fixture.workspace_id.clone())
            .bind(drive.to_string())
            .bind(name)
            .bind(name.to_lowercase())
            .bind(fixture.owner.id.clone())
            .bind(now)
    };
    let pool = fixture.db().pool();
    assert!(insert("report.TXT").execute(pool).await.is_err());
    sqlx::query("UPDATE drive_items SET trashed_at = $1 WHERE id = $2")
        .bind(now)
        .bind(first.to_string())
        .execute(pool)
        .await
        .unwrap();
    insert("report.TXT").execute(pool).await.unwrap();
}

#[tokio::test]
async fn share_root_is_scoped_to_the_workspace() {
    let fixture = Fixture::new().await;
    let member = fixture.member("Maya", WorkspaceRole::Member).await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let item = fixture.item(drive, None, "A", true).await;
    fixture.share(item, &member, "viewer").await;
    let mut conn = fixture.db().pool().acquire().await.unwrap();
    let other_workspace = Id::new_v7();
    let root = access::share_root(&mut conn, other_workspace, id(&member), item)
        .await
        .unwrap();
    assert_eq!(root, None);
    let root = access::share_root(&mut conn, ws(&fixture), id(&member), item)
        .await
        .unwrap();
    assert_eq!(root, Some(item));
}

fn drive_path(fixture: &Fixture, rest: &str) -> String {
    format!("/api/v1/workspaces/{}/drive{rest}", fixture.workspace_id)
}

#[tokio::test]
async fn personal_drive_is_created_once() {
    let fixture = Fixture::new().await;
    let path = drive_path(&fixture, "/drives/personal");
    let (status, first) = fixture.request("GET", &path, &fixture.owner, None).await;
    assert_eq!(status, 200, "{first}");
    let (status, second) = fixture.request("GET", &path, &fixture.owner, None).await;
    assert_eq!(status, 200, "{second}");
    assert_eq!(first["id"], second["id"]);
    assert_eq!(first["kind"], "personal");
    assert_eq!(first["role"], "owner");
    assert_eq!(count(&fixture, "drives").await, 1);

    let (status, list) = fixture
        .request(
            "GET",
            &drive_path(&fixture, "/drives"),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, 200, "{list}");
    assert_eq!(list["items"].as_array().unwrap().len(), 1);
}

#[tokio::test]
async fn member_creates_shared_drive_as_manager() {
    let fixture = Fixture::new().await;
    let maya = fixture.member("Maya", WorkspaceRole::Member).await;
    let (status, drive) = fixture
        .request(
            "POST",
            &drive_path(&fixture, "/drives"),
            &maya,
            Some(serde_json::json!({ "name": "Design", "icon": "🎨" })),
        )
        .await;
    assert_eq!(status, 201, "{drive}");
    assert_eq!(drive["kind"], "shared");
    assert_eq!(drive["name"], "Design");
    assert_eq!(drive["role"], "manager");

    let members = drive_path(
        &fixture,
        &format!("/drives/{}/members", drive["id"].as_str().unwrap()),
    );
    let (status, list) = fixture.request("GET", &members, &maya, None).await;
    assert_eq!(status, 200, "{list}");
    assert_eq!(list["items"][0]["user_id"], maya.id);
    assert_eq!(list["items"][0]["role"], "manager");

    // Another member sees nothing of it.
    let (status, list) = fixture
        .request(
            "GET",
            &drive_path(&fixture, "/drives"),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, 200, "{list}");
    assert!(
        list["items"]
            .as_array()
            .unwrap()
            .iter()
            .all(|item| item["name"] != "Design")
    );
}

#[tokio::test]
async fn viewer_cannot_rename_drive_403() {
    let fixture = Fixture::new().await;
    let maya = fixture.member("Maya", WorkspaceRole::Member).await;
    let drive = fixture.shared_drive("Design", None).await;
    fixture.drive_member(drive, &maya, "viewer").await;
    let (status, body) = fixture
        .request(
            "PATCH",
            &drive_path(&fixture, &format!("/drives/{drive}")),
            &maya,
            Some(serde_json::json!({ "expected_version": 0, "name": "Mine" })),
        )
        .await;
    assert_eq!(status, 403, "{body}");
}

#[tokio::test]
async fn linking_project_twice_is_409() {
    let fixture = Fixture::new().await;
    let project = fixture.project_id().await;
    let mut ids = Vec::new();
    for name in ["One", "Two"] {
        let (status, drive) = fixture
            .request(
                "POST",
                &drive_path(&fixture, "/drives"),
                &fixture.owner,
                Some(serde_json::json!({ "name": name })),
            )
            .await;
        assert_eq!(status, 201, "{drive}");
        ids.push(drive["id"].as_str().unwrap().to_owned());
    }
    let link = serde_json::json!({ "expected_version": 0, "project_id": project });
    let (status, body) = fixture
        .request(
            "PATCH",
            &drive_path(&fixture, &format!("/drives/{}", ids[0])),
            &fixture.owner,
            Some(link.clone()),
        )
        .await;
    assert_eq!(status, 200, "{body}");
    assert_eq!(body["project_id"], project);
    let (status, body) = fixture
        .request(
            "PATCH",
            &drive_path(&fixture, &format!("/drives/{}", ids[1])),
            &fixture.owner,
            Some(link),
        )
        .await;
    assert_eq!(status, 409, "{body}");
    assert_eq!(body["code"], "project_has_drive");
}

#[tokio::test]
async fn adding_guest_member_is_422() {
    let fixture = Fixture::new().await;
    let guest = fixture.member("Gus", WorkspaceRole::Guest).await;
    let maya = fixture.member("Maya", WorkspaceRole::Member).await;
    let drive = fixture.shared_drive("Design", None).await;
    fixture.drive_member(drive, &fixture.owner, "manager").await;
    let (status, body) = fixture
        .request(
            "PUT",
            &drive_path(&fixture, &format!("/drives/{drive}/members/{}", guest.id)),
            &fixture.owner,
            Some(serde_json::json!({ "role": "viewer" })),
        )
        .await;
    assert_eq!(status, 422, "{body}");

    // A member can be added, changed and removed.
    let member = drive_path(&fixture, &format!("/drives/{drive}/members/{}", maya.id));
    let (status, body) = fixture
        .request(
            "PUT",
            &member,
            &fixture.owner,
            Some(serde_json::json!({ "role": "editor" })),
        )
        .await;
    assert_eq!(status, 200, "{body}");
    assert_eq!(body["role"], "editor");
    let (status, body) = fixture
        .request("DELETE", &member, &fixture.owner, None)
        .await;
    assert_eq!(status, 204, "{body}");
}

#[tokio::test]
async fn stale_version_is_409_with_current() {
    let fixture = Fixture::new().await;
    let (_, drive) = fixture
        .request(
            "POST",
            &drive_path(&fixture, "/drives"),
            &fixture.owner,
            Some(serde_json::json!({ "name": "Design" })),
        )
        .await;
    let path = drive_path(
        &fixture,
        &format!("/drives/{}", drive["id"].as_str().unwrap()),
    );
    let (status, body) = fixture
        .request(
            "PATCH",
            &path,
            &fixture.owner,
            Some(serde_json::json!({ "expected_version": 0, "name": "Renamed" })),
        )
        .await;
    assert_eq!(status, 200, "{body}");
    assert_eq!(body["version"], 1);
    let (status, body) = fixture
        .request(
            "PATCH",
            &path,
            &fixture.owner,
            Some(serde_json::json!({ "expected_version": 0, "name": "Again" })),
        )
        .await;
    assert_eq!(status, 409, "{body}");
    assert_eq!(body["conflict"]["current_version"], 1);
    assert_eq!(body["conflict"]["current"]["name"], "Renamed");

    let (status, body) = fixture
        .request(
            "DELETE",
            &format!("{path}?expected_version=1"),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, 204, "{body}");
    let (status, list) = fixture
        .request(
            "GET",
            &drive_path(&fixture, "/drives"),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, 200, "{list}");
    assert!(
        list["items"]
            .as_array()
            .unwrap()
            .iter()
            .all(|item| item["name"] != "Renamed")
    );
}
