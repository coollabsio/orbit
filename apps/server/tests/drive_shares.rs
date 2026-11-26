mod drive_fixture;

use std::sync::{Arc, Mutex};

use axum::http::StatusCode;
use drive_fixture::{Fixture, TestUser};
use futures_util::future::BoxFuture;
use orbit_domain::WorkspaceRole;
use orbit_platform::{Id, TimestampMillis};
use orbit_server::push::{PushSender, PushService, SendError, Subscription, Vapid};
use serde_json::{Value, json};

const KEY: &str =
    "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4";
const AUTH: &str = "BTBZMqHH6r4Tts7J_aSIgg";

fn base(fixture: &Fixture) -> String {
    format!("/api/v1/workspaces/{}/drive", fixture.workspace_id)
}

fn share_path(fixture: &Fixture, item: Id, user: &TestUser) -> String {
    format!("{}/items/{item}/shares/{}", base(fixture), user.id)
}

async fn share(
    fixture: &Fixture,
    by: &TestUser,
    item: Id,
    user: &TestUser,
    role: &str,
) -> (StatusCode, Value) {
    fixture
        .request(
            "PUT",
            &share_path(fixture, item, user),
            by,
            Some(json!({ "role": role })),
        )
        .await
}

async fn count(fixture: &Fixture, sql: &'static str) -> i64 {
    sqlx::query_scalar(sql)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

/// The Inbox of `user`: the notifications that the API returns.
async fn inbox(fixture: &Fixture, user: &TestUser) -> Vec<Value> {
    let (status, body) = fixture
        .request(
            "GET",
            &format!("/api/v1/workspaces/{}/notifications", fixture.workspace_id),
            user,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    body["items"].as_array().unwrap().clone()
}

/// A personal drive of the owner with a folder `Launch` holding a file `launch.mp4`.
async fn owner_items(fixture: &Fixture) -> (Id, Id, Id) {
    let drive = fixture.personal_drive(&fixture.owner).await;
    let folder = fixture.item(drive, None, "Launch", true).await;
    let file = fixture.item(drive, Some(folder), "launch.mp4", false).await;
    (drive, folder, file)
}

#[derive(Default)]
struct FakeSender {
    sent: Mutex<Vec<(String, Value)>>,
}

impl PushSender for FakeSender {
    fn send(
        &self,
        _vapid: Vapid,
        subscription: Subscription,
        payload: Vec<u8>,
    ) -> BoxFuture<'static, Result<(), SendError>> {
        let payload = serde_json::from_slice(&payload).unwrap();
        self.sent
            .lock()
            .unwrap()
            .push((subscription.endpoint, payload));
        Box::pin(async { Ok(()) })
    }
}

/// A push service that records its sends, and a browser subscription of `user`.
async fn push_for(fixture: &Fixture, user: &TestUser) -> (PushService, Arc<FakeSender>) {
    let sender = Arc::new(FakeSender::default());
    let push = PushService::with_sender(fixture.db(), sender.clone());
    let session: String = sqlx::query_scalar("SELECT id FROM sessions WHERE user_id = $1")
        .bind(&user.id)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    push.subscribe(
        user.id.parse().unwrap(),
        session.parse().unwrap(),
        &format!("https://web.push.apple.com/{}", user.id),
        KEY,
        AUTH,
        "Safari",
        TimestampMillis::now(),
    )
    .await
    .unwrap();
    (push, sender)
}

#[tokio::test]
async fn share_creates_inbox_notification_once() {
    let fixture = Fixture::new().await;
    let ada = fixture.member("Ada", WorkspaceRole::Member).await;
    let (_, _, file) = owner_items(&fixture).await;
    let (status, body) = share(&fixture, &fixture.owner, file, &ada, "viewer").await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["role"], "viewer");
    // Sharing again (a new role) keeps one notice.
    let (status, body) = share(&fixture, &fixture.owner, file, &ada, "editor").await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["role"], "editor");
    let notices = inbox(&fixture, &ada).await;
    assert_eq!(notices.len(), 1, "{notices:?}");
    assert_eq!(notices[0]["kind"], "drive_shared");
    assert_eq!(notices[0]["drive_item_id"], file.to_string());
    assert_eq!(notices[0]["drive_id"], Value::Null);
    assert_eq!(notices[0]["drive_item_name"], "launch.mp4");
    assert_eq!(notices[0]["drive_item_kind"], "file");
    assert_eq!(notices[0]["drive_name"], Value::Null);
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM notifications WHERE kind = 'drive_shared'"
        )
        .await,
        1
    );
    let key: String =
        sqlx::query_scalar("SELECT dedupe_key FROM notifications WHERE kind = 'drive_shared'")
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(key, format!("drive_shared:{file}:{}", ada.id));
    // The owner is not notified of what they did, and both changes are audited.
    assert!(inbox(&fixture, &fixture.owner).await.is_empty());
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM audit_events WHERE action = 'drive.shared'"
        )
        .await,
        2
    );
}

#[tokio::test]
async fn a_share_to_someone_with_a_drive_role_is_stored_but_notified_once() {
    let fixture = Fixture::new().await;
    let ada = fixture.member("Ada", WorkspaceRole::Member).await;
    let drive = fixture.shared_drive("Design", None).await;
    fixture.drive_member(drive, &fixture.owner, "manager").await;
    fixture.drive_member(drive, &ada, "manager").await;
    let file = fixture.item(drive, None, "plan.pdf", false).await;
    for _ in 0..2 {
        let (status, body) = share(&fixture, &fixture.owner, file, &ada, "viewer").await;
        assert_eq!(status, StatusCode::OK, "{body}");
    }
    assert_eq!(
        count(&fixture, "SELECT COUNT(*) FROM drive_shares").await,
        1
    );
    assert_eq!(inbox(&fixture, &ada).await.len(), 1);
}

#[tokio::test]
async fn share_to_guest_is_422() {
    let fixture = Fixture::new().await;
    let guest = fixture.member("Gus", WorkspaceRole::Guest).await;
    let (_, _, file) = owner_items(&fixture).await;
    let (status, body) = share(&fixture, &fixture.owner, file, &guest, "viewer").await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{body}");
    assert_eq!(body["code"], "share_guest");
    // A user who is no member (or not a user at all), and the actor themselves, are 422 too.
    let stranger = TestUser {
        id: Id::new_v7().to_string(),
        cookie: String::new(),
    };
    let (status, body) = share(&fixture, &fixture.owner, file, &stranger, "viewer").await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{body}");
    let owner = fixture.owner.clone();
    let (status, body) = share(&fixture, &fixture.owner, file, &owner, "viewer").await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{body}");
    assert_eq!(
        count(&fixture, "SELECT COUNT(*) FROM drive_shares").await,
        0
    );
    assert_eq!(
        count(&fixture, "SELECT COUNT(*) FROM notifications").await,
        0
    );
}

#[tokio::test]
async fn editor_cannot_grant_above_editor() {
    let fixture = Fixture::new().await;
    let ada = fixture.member("Ada", WorkspaceRole::Member).await;
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    let (_, _, file) = owner_items(&fixture).await;
    let (status, _) = share(&fixture, &fixture.owner, file, &ada, "editor").await;
    assert_eq!(status, StatusCode::OK);
    // A share has no manager (or owner) role.
    for role in ["manager", "owner"] {
        let (status, body) = share(&fixture, &ada, file, &bob, role).await;
        assert!(status.is_client_error(), "{role}: {status} {body}");
        assert_eq!(
            count(&fixture, "SELECT COUNT(*) FROM drive_shares WHERE role NOT IN ('editor', 'commenter', 'viewer')").await,
            0
        );
    }
    assert_eq!(count(&fixture, "SELECT COUNT(*) FROM drive_shares WHERE user_id = (SELECT id FROM users WHERE display_name = 'Bob')").await, 0);
    // An editor shares as editor.
    let (status, body) = share(&fixture, &ada, file, &bob, "editor").await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["shared_by"], ada.id);
}

#[tokio::test]
async fn viewer_cannot_share_403() {
    let fixture = Fixture::new().await;
    let ada = fixture.member("Ada", WorkspaceRole::Member).await;
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    let (_, _, file) = owner_items(&fixture).await;
    for role in ["viewer", "commenter"] {
        let (status, _) = share(&fixture, &fixture.owner, file, &ada, role).await;
        assert_eq!(status, StatusCode::OK);
        let (status, body) = share(&fixture, &ada, file, &bob, "viewer").await;
        assert_eq!(status, StatusCode::FORBIDDEN, "{role}: {body}");
        let (status, _) = fixture
            .request("DELETE", &share_path(&fixture, file, &ada), &ada, None)
            .await;
        assert_eq!(status, StatusCode::FORBIDDEN, "{role}");
    }
    // Someone with no access at all does not learn that the item exists.
    let (status, _) = share(&fixture, &bob, file, &ada, "viewer").await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    assert_eq!(count(&fixture, "SELECT COUNT(*) FROM drive_shares WHERE user_id = (SELECT id FROM users WHERE display_name = 'Bob')").await, 0);
}

#[tokio::test]
async fn shared_with_me_lists_direct_shares_only() {
    let fixture = Fixture::new().await;
    let ada = fixture.member("Ada", WorkspaceRole::Member).await;
    let (_, folder, file) = owner_items(&fixture).await;
    // Ada: a share on the folder (the file below it is reached, not shared), a member of a shared drive.
    let drive = fixture.shared_drive("Design", None).await;
    fixture.drive_member(drive, &ada, "viewer").await;
    fixture.item(drive, None, "spec.md", false).await;
    let direct = fixture.item(drive, None, "direct.md", false).await;
    let (status, _) = share(&fixture, &fixture.owner, folder, &ada, "commenter").await;
    assert_eq!(status, StatusCode::OK);
    fixture.share(direct, &ada, "editor").await;
    let (status, body) = fixture
        .request(
            "GET",
            &format!("{}/shared-with-me", base(&fixture)),
            &ada,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    let items = body["items"].as_array().unwrap();
    let ids: Vec<&str> = items
        .iter()
        .map(|item| item["id"].as_str().unwrap())
        .collect();
    assert_eq!(ids.len(), 2, "{body}");
    assert!(ids.contains(&folder.to_string().as_str()));
    assert!(ids.contains(&direct.to_string().as_str()));
    assert!(!ids.contains(&file.to_string().as_str()));
    let roles: Vec<(&str, &str)> = items
        .iter()
        .map(|item| (item["id"].as_str().unwrap(), item["role"].as_str().unwrap()))
        .collect();
    assert!(roles.contains(&(folder.to_string().as_str(), "commenter")));
    // The highest of the share and the drive role.
    assert!(roles.contains(&(direct.to_string().as_str(), "editor")));
    // A trashed item leaves the list.
    sqlx::query("UPDATE drive_items SET trashed_at = 1 WHERE id = $1")
        .bind(direct.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let (_, body) = fixture
        .request(
            "GET",
            &format!("{}/shared-with-me", base(&fixture)),
            &ada,
            None,
        )
        .await;
    assert_eq!(body["items"].as_array().unwrap().len(), 1);
    // Paging.
    let (_, body) = fixture
        .request(
            "GET",
            &format!("{}/shared-with-me?limit=1", base(&fixture)),
            &ada,
            None,
        )
        .await;
    assert_eq!(body["items"].as_array().unwrap().len(), 1);
    assert_eq!(body["next_cursor"], Value::Null);
}

#[tokio::test]
async fn shared_with_me_pages_by_cursor() {
    let fixture = Fixture::new().await;
    let ada = fixture.member("Ada", WorkspaceRole::Member).await;
    let drive = fixture.personal_drive(&fixture.owner).await;
    let mut ids = Vec::new();
    for name in ["a", "b", "c"] {
        let item = fixture.item(drive, None, name, false).await;
        fixture.share(item, &ada, "viewer").await;
        ids.push(item.to_string());
    }
    let mut seen = Vec::new();
    let mut cursor = String::new();
    loop {
        let (status, body) = fixture
            .request(
                "GET",
                &format!("{}/shared-with-me?limit=2{cursor}", base(&fixture)),
                &ada,
                None,
            )
            .await;
        assert_eq!(status, StatusCode::OK, "{body}");
        seen.extend(
            body["items"]
                .as_array()
                .unwrap()
                .iter()
                .map(|i| i["id"].as_str().unwrap().to_owned()),
        );
        match body["next_cursor"].as_str() {
            Some(next) => cursor = format!("&cursor={next}"),
            None => break,
        }
    }
    seen.sort();
    ids.sort();
    assert_eq!(seen, ids);
}

#[tokio::test]
async fn unshare_removes_access_and_hides_notification() {
    let fixture = Fixture::new().await;
    let ada = fixture.member("Ada", WorkspaceRole::Member).await;
    let (_, folder, file) = owner_items(&fixture).await;
    let (status, _) = share(&fixture, &fixture.owner, folder, &ada, "viewer").await;
    assert_eq!(status, StatusCode::OK);
    let item_path = format!("{}/items/{file}", base(&fixture));
    let (status, _) = fixture.request("GET", &item_path, &ada, None).await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(inbox(&fixture, &ada).await.len(), 1);

    let (status, body) = fixture
        .request(
            "DELETE",
            &share_path(&fixture, folder, &ada),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{body}");
    let (status, _) = fixture.request("GET", &item_path, &ada, None).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    // The notice row stays, but the Inbox hides it; sharing again shows it again, without a second notice.
    assert!(inbox(&fixture, &ada).await.is_empty());
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM notifications WHERE kind = 'drive_shared'"
        )
        .await,
        1
    );
    // A second removal is a 404; the audit log has one entry for each change.
    let (status, _) = fixture
        .request(
            "DELETE",
            &share_path(&fixture, folder, &ada),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    assert_eq!(
        count(
            &fixture,
            "SELECT COUNT(*) FROM audit_events WHERE action = 'drive.unshared'"
        )
        .await,
        1
    );
    let (status, _) = share(&fixture, &fixture.owner, folder, &ada, "viewer").await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(inbox(&fixture, &ada).await.len(), 1);
}

#[tokio::test]
async fn access_list_shows_shares_members_project_and_inherited() {
    let fixture = Fixture::new().await;
    let ada = fixture.member("Ada", WorkspaceRole::Member).await;
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    let project = fixture.project_id().await;
    let drive = fixture.shared_drive("Design", Some(&project)).await;
    fixture.drive_member(drive, &fixture.owner, "manager").await;
    let folder = fixture.item(drive, None, "Specs", true).await;
    let sub = fixture.item(drive, Some(folder), "Sub", true).await;
    let file = fixture.item(drive, Some(sub), "a.md", false).await;
    fixture.share(folder, &ada, "viewer").await;
    fixture.share(file, &bob, "editor").await;
    let path = format!("{}/items/{file}/access", base(&fixture));
    let (status, body) = fixture.request("GET", &path, &fixture.owner, None).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["shares"].as_array().unwrap().len(), 1);
    assert_eq!(body["shares"][0]["user_id"], bob.id);
    assert_eq!(body["drive_members"].as_array().unwrap().len(), 1);
    assert_eq!(body["project"]["id"], project);
    assert_eq!(body["inherited"].as_array().unwrap().len(), 1);
    assert_eq!(body["inherited"][0]["from_item_id"], folder.to_string());
    assert_eq!(body["inherited"][0]["user_id"], ada.id);
    // A user who reaches an item only through a share sees neither the drive's members nor the shares above
    // the folder that was shared with them.
    let plain = fixture.shared_drive("Plain", None).await;
    fixture.drive_member(plain, &fixture.owner, "manager").await;
    let top = fixture.item(plain, None, "Top", true).await;
    let mid = fixture.item(plain, Some(top), "Mid", true).await;
    let leaf = fixture.item(plain, Some(mid), "b.md", false).await;
    fixture.share(top, &bob, "viewer").await;
    fixture.share(mid, &ada, "editor").await;
    let path = format!("{}/items/{leaf}/access", base(&fixture));
    let (status, body) = fixture.request("GET", &path, &fixture.owner, None).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["inherited"].as_array().unwrap().len(), 2);
    assert_eq!(body["project"], Value::Null);
    let (status, body) = fixture.request("GET", &path, &ada, None).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["drive_members"], json!([]));
    assert_eq!(body["project"], Value::Null);
    let inherited = body["inherited"].as_array().unwrap();
    assert_eq!(inherited.len(), 1, "{body}");
    assert_eq!(inherited[0]["user_id"], ada.id);
    // No access, no list.
    let carl = fixture.member("Carl", WorkspaceRole::Member).await;
    let (status, _) = fixture.request("GET", &path, &carl, None).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn push_pref_drive_off_skips_push() {
    let fixture = Fixture::new().await;
    let ada = fixture.member("Ada", WorkspaceRole::Member).await;
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    let (push_a, sent_a) = push_for(&fixture, &ada).await;
    let (_, _, file) = owner_items(&fixture).await;
    let (status, _) = share(&fixture, &fixture.owner, file, &ada, "viewer").await;
    assert_eq!(status, StatusCode::OK);
    push_a.push_inbox().await.unwrap();
    {
        let sent = sent_a.sent.lock().unwrap();
        assert_eq!(sent.len(), 1, "{sent:?}");
        assert_eq!(
            sent[0].1["title"],
            "Owner shared \u{201c}launch.mp4\u{201d} with you"
        );
        assert_eq!(sent[0].1["url"], format!("/drive/file/{file}"));
    }

    // Bob turned the Drive pref off: the notice is in his Inbox, and nothing is pushed.
    let (push_b, sent_b) = push_for(&fixture, &bob).await;
    let prefs = json!({ "direct_messages": true, "chat_mentions": true, "thread_replies": true,
        "channel_messages": true, "task_assigned": true, "mentions": true, "github": true,
        "drive": false });
    let (status, body) = fixture
        .request("PUT", "/api/v1/notification-preferences", &bob, Some(prefs))
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["drive"], false);
    let (status, _) = share(&fixture, &fixture.owner, file, &bob, "viewer").await;
    assert_eq!(status, StatusCode::OK);
    push_b.push_inbox().await.unwrap();
    assert!(sent_b.sent.lock().unwrap().is_empty());
    assert_eq!(inbox(&fixture, &bob).await.len(), 1);
}

#[tokio::test]
async fn a_withdrawn_share_is_not_pushed() {
    let fixture = Fixture::new().await;
    let ada = fixture.member("Ada", WorkspaceRole::Member).await;
    let (push, sent) = push_for(&fixture, &ada).await;
    let (_, _, file) = owner_items(&fixture).await;
    share(&fixture, &fixture.owner, file, &ada, "viewer").await;
    let (status, _) = fixture
        .request(
            "DELETE",
            &share_path(&fixture, file, &ada),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT);
    push.push_inbox().await.unwrap();
    assert!(sent.sent.lock().unwrap().is_empty());
}

#[tokio::test]
async fn adding_a_drive_member_notifies_once_and_removal_hides_it() {
    let fixture = Fixture::new().await;
    let ada = fixture.member("Ada", WorkspaceRole::Member).await;
    let (push, sent) = push_for(&fixture, &ada).await;
    let drive = fixture.shared_drive("Design", None).await;
    fixture.drive_member(drive, &fixture.owner, "manager").await;
    let member = format!("{}/drives/{drive}/members/{}", base(&fixture), ada.id);
    for role in ["viewer", "editor"] {
        let (status, body) = fixture
            .request(
                "PUT",
                &member,
                &fixture.owner,
                Some(json!({ "role": role })),
            )
            .await;
        assert_eq!(status, StatusCode::OK, "{body}");
    }
    let notices = inbox(&fixture, &ada).await;
    assert_eq!(notices.len(), 1, "{notices:?}");
    assert_eq!(notices[0]["drive_id"], drive.to_string());
    assert_eq!(notices[0]["drive_item_id"], Value::Null);
    assert_eq!(notices[0]["drive_name"], "Design");
    assert_eq!(notices[0]["drive_item_name"], Value::Null);
    let key: String =
        sqlx::query_scalar("SELECT dedupe_key FROM notifications WHERE kind = 'drive_shared'")
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(key, format!("drive_member:{drive}:{}", ada.id));
    push.push_inbox().await.unwrap();
    {
        let sent = sent.sent.lock().unwrap();
        assert_eq!(sent.len(), 1, "{sent:?}");
        assert_eq!(sent[0].1["title"], "Owner added you to a shared drive");
        assert_eq!(sent[0].1["body"], "Design");
        assert_eq!(sent[0].1["url"], format!("/drive/{drive}"));
    }
    let (status, _) = fixture
        .request("DELETE", &member, &fixture.owner, None)
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT);
    assert!(inbox(&fixture, &ada).await.is_empty());
}

#[tokio::test]
async fn the_last_manager_cannot_leave_or_step_down() {
    let fixture = Fixture::new().await;
    let ada = fixture.member("Ada", WorkspaceRole::Member).await;
    let drive = fixture.shared_drive("Design", None).await;
    fixture.drive_member(drive, &fixture.owner, "manager").await;
    let owner_path = format!(
        "{}/drives/{drive}/members/{}",
        base(&fixture),
        fixture.owner.id
    );
    let (status, body) = fixture
        .request("DELETE", &owner_path, &fixture.owner, None)
        .await;
    assert_eq!(status, StatusCode::CONFLICT, "{body}");
    assert_eq!(body["code"], "last_manager");
    let (status, body) = fixture
        .request(
            "PUT",
            &owner_path,
            &fixture.owner,
            Some(json!({ "role": "editor" })),
        )
        .await;
    assert_eq!(status, StatusCode::CONFLICT, "{body}");
    assert_eq!(body["code"], "last_manager");
    // Staying manager is fine, and with a second manager the first can step down.
    let (status, _) = fixture
        .request(
            "PUT",
            &owner_path,
            &fixture.owner,
            Some(json!({ "role": "manager" })),
        )
        .await;
    assert_eq!(status, StatusCode::OK);
    fixture.drive_member(drive, &ada, "manager").await;
    let (status, body) = fixture
        .request(
            "PUT",
            &owner_path,
            &fixture.owner,
            Some(json!({ "role": "editor" })),
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    let ada_path = format!("{}/drives/{drive}/members/{}", base(&fixture), ada.id);
    let (status, body) = fixture.request("DELETE", &ada_path, &ada, None).await;
    assert_eq!(status, StatusCode::CONFLICT, "{body}");
}

#[tokio::test]
async fn a_notice_is_either_for_an_item_or_for_a_drive() {
    let fixture = Fixture::new().await;
    let (drive, _, file) = owner_items(&fixture).await;
    let insert = |kind: &'static str, item: Option<Id>, drive: Option<Id>| {
        let pool = fixture.db().pool().clone();
        let workspace = fixture.workspace_id.clone();
        let owner = fixture.owner.id.clone();
        async move {
            sqlx::query(
                "INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, kind, \
                 dedupe_key, created_at, drive_item_id, drive_id) VALUES ($1, $2, $3, $3, $4, $1, 1, $5, $6)",
            )
            .bind(Id::new_v7().to_string())
            .bind(workspace)
            .bind(owner)
            .bind(kind)
            .bind(item.map(|id| id.to_string()))
            .bind(drive.map(|id| id.to_string()))
            .execute(&pool)
            .await
        }
    };
    assert!(insert("drive_shared", Some(file), None).await.is_ok());
    assert!(insert("drive_shared", None, Some(drive)).await.is_ok());
    assert!(insert("drive_shared", None, None).await.is_err());
    assert!(
        insert("drive_shared", Some(file), Some(drive))
            .await
            .is_err()
    );
    assert!(insert("task_assigned", None, Some(drive)).await.is_err());
}

#[tokio::test]
async fn a_lost_share_hides_its_notice_from_mark_read_and_the_audit_has_no_names() {
    let fixture = Fixture::new().await;
    let ada = fixture.member("Ada", WorkspaceRole::Member).await;
    let (_, _, file) = owner_items(&fixture).await;
    let (status, body) = share(&fixture, &fixture.owner, file, &ada, "viewer").await;
    assert_eq!(status, StatusCode::OK, "{body}");
    let notice = inbox(&fixture, &ada).await[0]["id"]
        .as_str()
        .unwrap()
        .to_owned();
    let read = format!(
        "/api/v1/workspaces/{}/notifications/{notice}/read",
        fixture.workspace_id
    );
    let (status, body) = fixture.request("POST", &read, &ada, None).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["drive_item_name"], "launch.mp4");

    let (status, body) = fixture
        .request(
            "DELETE",
            &share_path(&fixture, file, &ada),
            &fixture.owner,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{body}");
    let (status, body) = fixture.request("POST", &read, &ada, None).await;
    assert_eq!(status, StatusCode::NOT_FOUND, "{body}");

    // Drive audit events carry ids, never file or folder names.
    let metadata: Vec<String> =
        sqlx::query_scalar("SELECT metadata_json FROM audit_events WHERE action LIKE 'drive.%'")
            .fetch_all(fixture.db().pool())
            .await
            .unwrap();
    assert!(!metadata.is_empty());
    for row in metadata {
        assert!(
            !row.contains("launch.mp4") && !row.contains("\"name\""),
            "{row}"
        );
    }
}
