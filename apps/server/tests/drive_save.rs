//! Save to Drive: files of tasks, pages, chat and mail become drive items.

mod drive_fixture;

use std::net::{IpAddr, Ipv4Addr};
use std::sync::Arc;

use axum::http::StatusCode;
use drive_fixture::{Fixture, TestUser};
use orbit_domain::WorkspaceRole;
use orbit_mail::{AuthOutcome, DmarcVerdict, Verdict};
use orbit_platform::{Id, NewAttachmentReference, TimestampMillis, WORKSPACE_STORAGE_USED};
use orbit_server::mail_intake::{InboundMessage, MailIntake, Recipient, Source};
use orbit_server::repositories::chat::ChatRepository;
use orbit_server::repositories::instance_settings::InstanceSettingsRepository;
use orbit_server::repositories::mail::{IngestOutcome, MailboxKind, NewMailbox};
use orbit_server::repositories::page_files::PageFileRepository;
use serde_json::{Value, json};

fn url(fixture: &Fixture) -> String {
    format!("/api/v1/workspaces/{}/drive/save", fixture.workspace_id)
}

async fn save(
    fixture: &Fixture,
    user: &TestUser,
    source: Value,
    drive: Id,
    parent: Option<Id>,
) -> (StatusCode, Value) {
    fixture
        .request(
            "POST",
            &url(fixture),
            user,
            Some(json!({
                "source": source,
                "drive_id": drive.to_string(),
                "parent_id": parent.map(|parent| parent.to_string()),
            })),
        )
        .await
}

fn workspace(fixture: &Fixture) -> Id {
    fixture.workspace_id.parse().unwrap()
}

async fn storage_used(fixture: &Fixture) -> i64 {
    sqlx::query_scalar(sqlx::AssertSqlSafe(WORKSPACE_STORAGE_USED))
        .bind(&fixture.workspace_id)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

async fn blob_count(fixture: &Fixture) -> i64 {
    sqlx::query_scalar("SELECT COUNT(*) FROM attachment_blobs")
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

async fn blob_of(fixture: &Fixture, item: &str) -> Option<String> {
    sqlx::query_scalar("SELECT blob_id FROM drive_items WHERE id = $1")
        .bind(item)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

/// A task with an attachment of `bytes`; returns the attachment id and its blob id.
async fn task_attachment(fixture: &Fixture, name: &str, bytes: &[u8]) -> (Id, String) {
    let owner = fixture.owner.clone();
    let project = fixture.project_id().await;
    let status_id: String = sqlx::query_scalar(
        "SELECT id FROM task_statuses WHERE project_id = $1 ORDER BY position, id LIMIT 1",
    )
    .bind(&project)
    .fetch_one(fixture.db().pool())
    .await
    .unwrap();
    let (created, body) = fixture
        .request(
            "POST",
            &format!("/api/v1/workspaces/{}/tasks", fixture.workspace_id),
            &owner,
            Some(json!({ "project_id": project, "status_id": status_id, "title": "Numbers" })),
        )
        .await;
    assert_eq!(created, StatusCode::CREATED, "{body}");
    let task: String = sqlx::query_scalar("SELECT id FROM tasks WHERE workspace_id = $1")
        .bind(&fixture.workspace_id)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    let staged = fixture
        .uploads
        .stage(workspace(fixture), owner.id.parse().unwrap(), name, bytes)
        .await
        .unwrap();
    let blob = fixture
        .uploads
        .finalize(
            &staged,
            NewAttachmentReference::new(task.parse().unwrap(), None),
        )
        .await
        .unwrap();
    let attachment: String =
        sqlx::query_scalar("SELECT id FROM attachment_references WHERE task_id = $1")
            .bind(&task)
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    (attachment.parse().unwrap(), blob.id.to_string())
}

/// A chat file the user uploaded and has not sent: only its uploader opens it.
async fn chat_file(fixture: &Fixture, user: &TestUser, name: &str, bytes: &[u8]) -> (Id, String) {
    let user_id: Id = user.id.parse().unwrap();
    let staged = fixture
        .uploads
        .stage(workspace(fixture), user_id, name, bytes)
        .await
        .unwrap();
    let file = ChatRepository::new((**fixture.db()).clone(), fixture.uploads.clone())
        .finalize_file(workspace(fixture), user_id, &staged, None, None)
        .await
        .unwrap();
    let blob: String = sqlx::query_scalar("SELECT blob_id FROM chat_message_files WHERE id = $1")
        .bind(file.id.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    (file.id, blob)
}

async fn set_quota(fixture: &Fixture, bytes: i64) {
    sqlx::query("UPDATE instance_settings SET workspace_storage_quota_bytes = $1")
        .bind(bytes)
        .execute(fixture.db().pool())
        .await
        .unwrap();
}

#[tokio::test]
async fn save_task_attachment_shares_blob_no_quota_change() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let bytes = b"quarterly numbers".repeat(30);
    let (attachment, blob) = task_attachment(&fixture, "numbers.csv", &bytes).await;
    let used = storage_used(&fixture).await;
    let blobs = blob_count(&fixture).await;

    let (status, item) = save(
        &fixture,
        &owner,
        json!({ "kind": "task_attachment", "id": attachment.to_string() }),
        drive,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::CREATED, "{item}");
    assert_eq!(item["name"], "numbers.csv");
    assert_eq!(item["kind"], "file");
    assert_eq!(item["status"], "ready");
    assert_eq!(item["byte_size"], bytes.len());
    assert_eq!(item["role"], "owner");
    assert_eq!(
        blob_of(&fixture, item["id"].as_str().unwrap()).await,
        Some(blob)
    );
    assert_eq!(storage_used(&fixture).await, used);
    assert_eq!(blob_count(&fixture).await, blobs);
    // The audit trail names the save.
    let audits: i64 =
        sqlx::query_scalar("SELECT COUNT(*) FROM audit_events WHERE action = 'drive.file_saved'")
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(audits, 1);
}

#[tokio::test]
async fn save_without_source_access_404() {
    let fixture = Fixture::new().await;
    let member = fixture.member("Mia", WorkspaceRole::Member).await;
    let drive = fixture.personal_drive(&member).await;
    // An unsent chat file is its uploader's alone.
    let (file, _) = chat_file(&fixture, &fixture.owner, "private.txt", b"secret notes").await;
    let (status, body) = save(
        &fixture,
        &member,
        json!({ "kind": "chat_file", "id": file.to_string() }),
        drive,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND, "{body}");
    // Nothing is guessable: ids that do not exist answer the same.
    for kind in ["task_attachment", "page_file", "chat_file", "mail_file"] {
        let (status, _) = save(
            &fixture,
            &member,
            json!({ "kind": kind, "id": Id::new_v7().to_string() }),
            drive,
            None,
        )
        .await;
        assert_eq!(status, StatusCode::NOT_FOUND, "{kind}");
    }
    let count: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM drive_items WHERE kind = 'file'")
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(count, 0);
}

#[tokio::test]
async fn save_into_viewer_folder_403() {
    let fixture = Fixture::new().await;
    let member = fixture.member("Mia", WorkspaceRole::Member).await;
    let stranger = fixture.member("Sam", WorkspaceRole::Member).await;
    let guest = fixture.member("Gus", WorkspaceRole::Guest).await;
    let drive = fixture.shared_drive("Team", None).await;
    fixture.drive_member(drive, &member, "viewer").await;
    let folder = fixture.item(drive, None, "Docs", true).await;
    let (file, _) = chat_file(&fixture, &member, "mine.txt", b"my own file").await;
    let source = json!({ "kind": "chat_file", "id": file.to_string() });

    for parent in [None, Some(folder)] {
        let (status, body) = save(&fixture, &member, source.clone(), drive, parent).await;
        assert_eq!(status, StatusCode::FORBIDDEN, "{body}");
    }
    // A drive the caller cannot see is not there.
    let (status, _) = save(&fixture, &stranger, source.clone(), drive, None).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    // Guests have no Drive.
    let (status, _) = save(&fixture, &guest, source, drive, None).await;
    assert_eq!(status, StatusCode::FORBIDDEN);
}

#[tokio::test]
async fn save_page_file_and_chat_file() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let folder = fixture.item(drive, None, "Inbox", true).await;
    let (status, page) = fixture
        .request(
            "POST",
            &format!("/api/v1/workspaces/{}/pages", fixture.workspace_id),
            &owner,
            Some(json!({ "title": "Files" })),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{page}");
    let page_id: Id = page["id"].as_str().unwrap().parse().unwrap();
    let file = PageFileRepository::new((**fixture.db()).clone(), fixture.uploads.clone())
        .create_from_bytes(
            workspace(&fixture),
            page_id,
            owner.id.parse().unwrap(),
            "plan.txt",
            b"page file bytes",
            "request",
        )
        .await
        .unwrap();
    let page_blob: String = sqlx::query_scalar("SELECT blob_id FROM page_files WHERE id = $1")
        .bind(file.id.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    let (chat, chat_blob) = chat_file(&fixture, &owner, "chat.txt", b"chat file bytes").await;
    let used = storage_used(&fixture).await;
    let blobs = blob_count(&fixture).await;

    let (status, saved) = save(
        &fixture,
        &owner,
        json!({ "kind": "page_file", "id": file.id.to_string() }),
        drive,
        Some(folder),
    )
    .await;
    assert_eq!(status, StatusCode::CREATED, "{saved}");
    assert_eq!(saved["name"], "plan.txt");
    assert_eq!(saved["parent_id"], folder.to_string());
    assert_eq!(
        blob_of(&fixture, saved["id"].as_str().unwrap()).await,
        Some(page_blob)
    );
    let (status, saved) = save(
        &fixture,
        &owner,
        json!({ "kind": "chat_file", "id": chat.to_string() }),
        drive,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::CREATED, "{saved}");
    assert_eq!(saved["name"], "chat.txt");
    assert_eq!(
        blob_of(&fixture, saved["id"].as_str().unwrap()).await,
        Some(chat_blob)
    );
    assert_eq!(storage_used(&fixture).await, used);
    assert_eq!(blob_count(&fixture).await, blobs);
}

#[tokio::test]
async fn save_cross_workspace_source_404() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    // The owner belongs to a second workspace, which holds an unsent chat file of theirs.
    let other = Id::new_v7().to_string();
    let now = TimestampMillis::now().as_millis();
    let membership = Id::new_v7().to_string();
    let mut tx = fixture.db().pool().begin().await.unwrap();
    sqlx::query(
        "INSERT INTO workspaces (id, name, owner_membership_id, created_at, updated_at) VALUES ($1, 'Other', $2, $3, $3)",
    )
    .bind(&other)
    .bind(&membership)
    .bind(now)
    .execute(&mut *tx)
    .await
    .unwrap();
    sqlx::query(
        "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) \
         VALUES ($1, $2, $3, 'owner', 0, $4, $4)",
    )
    .bind(&membership)
    .bind(&other)
    .bind(&owner.id)
    .bind(now)
    .execute(&mut *tx)
    .await
    .unwrap();
    tx.commit().await.unwrap();
    let blob = Id::new_v7().to_string();
    sqlx::query(
        "INSERT INTO attachment_blobs (id, workspace_id, sha256, byte_size, storage_key, created_at, quarantine_until) \
         VALUES ($1, $2, 'abc', 10, 'drive/other-blob', 1, 1)",
    )
    .bind(&blob)
    .bind(&other)
    .execute(fixture.db().pool())
    .await
    .unwrap();
    let file = Id::new_v7().to_string();
    sqlx::query(
        "INSERT INTO chat_message_files (id, workspace_id, blob_id, file_name, mime_type, size_bytes, uploaded_by, \
         created_at) VALUES ($1, $2, $3, 'other.txt', 'text/plain', 10, $4, $5)",
    )
    .bind(&file)
    .bind(&other)
    .bind(&blob)
    .bind(&owner.id)
    .bind(now)
    .execute(fixture.db().pool())
    .await
    .unwrap();

    let (status, body) = save(
        &fixture,
        &owner,
        json!({ "kind": "chat_file", "id": file }),
        drive,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND, "{body}");
}

#[tokio::test]
async fn save_name_collision_gets_unique_name() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (file, _) = chat_file(&fixture, &owner, "report.txt", b"the report").await;
    let source = json!({ "kind": "chat_file", "id": file.to_string() });
    let mut names = Vec::new();
    for _ in 0..3 {
        let (status, item) = save(&fixture, &owner, source.clone(), drive, None).await;
        assert_eq!(status, StatusCode::CREATED, "{item}");
        names.push(item["name"].as_str().unwrap().to_owned());
    }
    assert_eq!(names, ["report.txt", "report (1).txt", "report (2).txt"]);
}

#[tokio::test]
async fn save_into_trashed_folder_404() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let folder = fixture.item(drive, None, "Old", true).await;
    let plain = fixture.item(drive, None, "plain.txt", false).await;
    sqlx::query("UPDATE drive_items SET trashed_at = 1 WHERE id = $1")
        .bind(folder.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let (file, _) = chat_file(&fixture, &owner, "a.txt", b"bytes").await;
    let source = json!({ "kind": "chat_file", "id": file.to_string() });
    let (status, body) = save(&fixture, &owner, source.clone(), drive, Some(folder)).await;
    assert_eq!(status, StatusCode::NOT_FOUND, "{body}");
    // A file is no parent.
    let (status, _) = save(&fixture, &owner, source, drive, Some(plain)).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);
}

#[tokio::test]
async fn save_too_deep_422() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let mut parent = None;
    for depth in 0..100 {
        parent = Some(
            fixture
                .item(drive, parent, &format!("d{depth}"), true)
                .await,
        );
    }
    let (file, _) = chat_file(&fixture, &owner, "a.txt", b"bytes").await;
    let (status, body) = save(
        &fixture,
        &owner,
        json!({ "kind": "chat_file", "id": file.to_string() }),
        drive,
        parent,
    )
    .await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{body}");
    assert_eq!(body["code"], "too_deep");
}

const ATTACHED: &[u8] = b"attached text of a message, long enough to count as bytes";

struct Mail {
    message: Id,
    attachment: Id,
}

/// Delivers a message with one text attachment to a shared mailbox of the owner.
async fn deliver(fixture: &Fixture) -> Mail {
    use base64::Engine as _;
    let owner_id: Id = fixture.owner.id.parse().unwrap();
    let now = TimestampMillis::now();
    InstanceSettingsRepository::new((**fixture.db()).clone())
        .set_mail_enabled(owner_id, true, "request", now)
        .await
        .unwrap();
    let membership: String =
        sqlx::query_scalar("SELECT id FROM memberships WHERE workspace_id = $1 AND user_id = $2")
            .bind(&fixture.workspace_id)
            .bind(&fixture.owner.id)
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    let domain = Id::new_v7();
    sqlx::query(
        "INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, created_at, updated_at) \
         VALUES ($1, $2, 'one.test', 'verified', 'token', $3, $3)",
    )
    .bind(domain.to_string())
    .bind(&fixture.workspace_id)
    .bind(now.as_millis())
    .execute(fixture.db().pool())
    .await
    .unwrap();
    let mailbox = fixture
        .mail
        .create_mailbox(
            workspace(fixture),
            owner_id,
            NewMailbox {
                kind: MailboxKind::Shared,
                name: "Team".to_owned(),
                domain_id: domain,
                local_part: "team".to_owned(),
                owner_membership_id: None,
                member_ids: vec![membership.parse().unwrap()],
            },
            "request",
        )
        .await
        .unwrap();
    let encoded = base64::engine::general_purpose::STANDARD.encode(ATTACHED);
    let raw = format!(
        "From: Carl <carl@sender.test>\r\nTo: team@one.test\r\nSubject: With a file\r\n\
         Message-ID: <save@sender.test>\r\nMIME-Version: 1.0\r\n\
         Content-Type: multipart/mixed; boundary=\"mix\"\r\n\r\n\
         --mix\r\nContent-Type: text/plain\r\n\r\nSee the file.\r\n\
         --mix\r\nContent-Type: text/plain; name=\"notes.txt\"\r\n\
         Content-Disposition: attachment; filename=\"notes.txt\"\r\n\
         Content-Transfer-Encoding: base64\r\n\r\n{encoded}\r\n--mix--\r\n"
    )
    .into_bytes();
    let intake = MailIntake::new(Arc::clone(&fixture.mail), 52_428_800);
    let ids = intake
        .accept(InboundMessage {
            source: Source::Smtp,
            trace_len: 0,
            raw,
            mail_from: Some("carl@sender.test".to_owned()),
            recipients: vec![Recipient::Mailbox {
                workspace_id: workspace(fixture),
                address_id: mailbox.addresses[0].id,
                rcpt: "team@one.test".to_owned(),
            }],
            peer_ip: IpAddr::V4(Ipv4Addr::new(192, 0, 2, 1)),
            helo: "mx.sender.test".to_owned(),
            tls: None,
            auth: AuthOutcome {
                spf: Verdict::Pass,
                dkim: Verdict::Pass,
                dmarc: DmarcVerdict::Pass,
                aligned_domain: Some("sender.test".to_owned()),
                temp_error: false,
                spf_domain: Some("sender.test".to_owned()),
                dkim_domain: Some("sender.test".to_owned()),
                from_domain: Some("sender.test".to_owned()),
            },
        })
        .await
        .unwrap();
    let IngestOutcome::Ingested { message_id, .. } = fixture
        .mail
        .ingest(ids[0], TimestampMillis::now())
        .await
        .unwrap()
    else {
        panic!("not ingested");
    };
    let attachment: String = sqlx::query_scalar(
        "SELECT id FROM mail_attachments WHERE message_id = $1 AND filename = 'notes.txt'",
    )
    .bind(message_id.to_string())
    .fetch_one(fixture.db().pool())
    .await
    .unwrap();
    Mail {
        message: message_id,
        attachment: attachment.parse().unwrap(),
    }
}

#[tokio::test]
async fn save_mail_part_creates_new_blob_and_counts_quota() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let mail = deliver(&fixture).await;
    let used = storage_used(&fixture).await;
    let blobs = blob_count(&fixture).await;
    let source = json!({
        "kind": "mail_part",
        "id": mail.message.to_string(),
        "part_id": mail.attachment.to_string(),
    });

    let (status, item) = save(&fixture, &owner, source.clone(), drive, None).await;
    assert_eq!(status, StatusCode::CREATED, "{item}");
    assert_eq!(item["name"], "notes.txt");
    assert_eq!(item["status"], "ready");
    assert_eq!(item["byte_size"], ATTACHED.len());
    let blob = blob_of(&fixture, item["id"].as_str().unwrap())
        .await
        .unwrap();
    assert_eq!(blob_count(&fixture).await, blobs + 1);
    assert_eq!(
        storage_used(&fixture).await,
        used + i64::try_from(ATTACHED.len()).unwrap()
    );
    // The bytes download as the part had them.
    let storage_key: String =
        sqlx::query_scalar("SELECT storage_key FROM attachment_blobs WHERE id = $1")
            .bind(&blob)
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(
        fixture.uploads.read_blob(&storage_key).await.unwrap(),
        ATTACHED
    );

    // A second save shares the blob it made: the same bytes cost nothing more.
    let (status, again) = save(&fixture, &owner, source.clone(), drive, None).await;
    assert_eq!(status, StatusCode::CREATED, "{again}");
    assert_eq!(again["name"], "notes (1).txt");
    assert_eq!(blob_count(&fixture).await, blobs + 1);

    // Another member does not read the mailbox: 404, and the part id must belong to the message.
    let outsider = fixture.member("Sam", WorkspaceRole::Member).await;
    let theirs = fixture.personal_drive(&outsider).await;
    let (status, _) = save(&fixture, &outsider, source, theirs, None).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    let (status, _) = save(
        &fixture,
        &owner,
        json!({ "kind": "mail_part", "id": Id::new_v7().to_string(), "part_id": mail.attachment.to_string() }),
        drive,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    let (status, _) = save(
        &fixture,
        &owner,
        json!({ "kind": "mail_part", "id": mail.message.to_string() }),
        drive,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);
}

#[tokio::test]
async fn save_mail_part_over_quota_or_limit_leaves_nothing() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let mail = deliver(&fixture).await;
    let used = storage_used(&fixture).await;
    let blobs = blob_count(&fixture).await;
    let source = json!({
        "kind": "mail_part",
        "id": mail.message.to_string(),
        "part_id": mail.attachment.to_string(),
    });

    set_quota(&fixture, used + 10).await;
    let (status, body) = save(&fixture, &owner, source.clone(), drive, None).await;
    assert_eq!(status, StatusCode::PAYLOAD_TOO_LARGE, "{body}");
    assert_eq!(body["code"], "storage_quota_exceeded");
    set_quota(&fixture, 0).await;

    sqlx::query("UPDATE instance_settings SET drive_max_file_bytes = 10")
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let (status, body) = save(&fixture, &owner, source, drive, None).await;
    assert_eq!(status, StatusCode::PAYLOAD_TOO_LARGE, "{body}");
    assert_eq!(body["code"], "drive_file_too_large");

    assert_eq!(storage_used(&fixture).await, used);
    assert_eq!(blob_count(&fixture).await, blobs);
    let items: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM drive_items")
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(items, 0);
}

/// A sent message of `membership` in the team mailbox that carries a file link to `blob`; returns the link id.
async fn file_link(fixture: &Fixture, membership: &str, blob: &str, filename: &str) -> Id {
    let mailbox: String = sqlx::query_scalar("SELECT id FROM mailboxes LIMIT 1")
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    let now = TimestampMillis::now().as_millis();
    let outbound = Id::new_v7().to_string();
    sqlx::query(
        "INSERT INTO mail_outbound (id, workspace_id, membership_id, mailbox_id, status, release_at, created_at, \
         updated_at) VALUES ($1, $2, $3, $4, 'done', $5, $5, $5)",
    )
    .bind(&outbound)
    .bind(&fixture.workspace_id)
    .bind(membership)
    .bind(&mailbox)
    .bind(now)
    .execute(fixture.db().pool())
    .await
    .unwrap();
    let link = Id::new_v7();
    let token = format!(
        "{}{}",
        Id::new_v7().to_string().replace('-', ""),
        Id::new_v7().to_string().replace('-', "")
    );
    sqlx::query(
        "INSERT INTO mail_file_links (id, workspace_id, outbound_id, blob_id, filename, size, token_sha256, \
         expires_at, created_at) VALUES ($1, $2, $3, $4, $5, 20, $6, $7, $8)",
    )
    .bind(link.to_string())
    .bind(&fixture.workspace_id)
    .bind(&outbound)
    .bind(blob)
    .bind(filename)
    .bind(&token)
    .bind(now + 86_400_000)
    .bind(now)
    .execute(fixture.db().pool())
    .await
    .unwrap();
    link
}

async fn membership_of(fixture: &Fixture, user: &TestUser) -> String {
    sqlx::query_scalar("SELECT id FROM memberships WHERE workspace_id = $1 AND user_id = $2")
        .bind(&fixture.workspace_id)
        .bind(&user.id)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

#[tokio::test]
async fn save_mail_file_follows_the_sender_rule() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    // Mail on, with a mailbox.
    deliver(&fixture).await;
    let sam = fixture.member("Sam", WorkspaceRole::Member).await;
    let sam_drive = fixture.personal_drive(&sam).await;
    let (_, blob) = task_attachment(
        &fixture,
        "blob.bin",
        b"%PDF-1.4 a large file sent as a link",
    )
    .await;
    let used = storage_used(&fixture).await;
    let blobs = blob_count(&fixture).await;

    // An unknown link is not there.
    let (status, _) = save(
        &fixture,
        &owner,
        json!({ "kind": "mail_file", "id": Id::new_v7().to_string() }),
        drive,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND);

    // A link of another member's message is not the caller's.
    let sams = file_link(
        &fixture,
        &membership_of(&fixture, &sam).await,
        &blob,
        "theirs.pdf",
    )
    .await;
    let (status, _) = save(
        &fixture,
        &owner,
        json!({ "kind": "mail_file", "id": sams.to_string() }),
        drive,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND);

    // The sender saves it: the blob is shared and its type comes from the bytes.
    let mine = file_link(
        &fixture,
        &membership_of(&fixture, &owner).await,
        &blob,
        "sent.pdf",
    )
    .await;
    let (status, item) = save(
        &fixture,
        &owner,
        json!({ "kind": "mail_file", "id": mine.to_string() }),
        drive,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::CREATED, "{item}");
    assert_eq!(item["name"], "sent.pdf");
    assert_eq!(item["media_type"], "application/pdf");
    assert_eq!(
        blob_of(&fixture, item["id"].as_str().unwrap()).await,
        Some(blob)
    );
    assert_eq!(storage_used(&fixture).await, used);
    assert_eq!(blob_count(&fixture).await, blobs);
    // Sam, who sent the other one, saves theirs; the owner's is 404 for Sam.
    let (status, _) = save(
        &fixture,
        &sam,
        json!({ "kind": "mail_file", "id": sams.to_string() }),
        sam_drive,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::CREATED);
    let (status, _) = save(
        &fixture,
        &sam,
        json!({ "kind": "mail_file", "id": mine.to_string() }),
        sam_drive,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn save_names_that_are_nothing_become_attachment() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let mut names = Vec::new();
    for name in ["..", "   "] {
        let (file, _) = chat_file(&fixture, &owner, "plain.txt", name.as_bytes()).await;
        sqlx::query("UPDATE chat_message_files SET file_name = $1 WHERE id = $2")
            .bind(name)
            .bind(file.to_string())
            .execute(fixture.db().pool())
            .await
            .unwrap();
        let (status, item) = save(
            &fixture,
            &owner,
            json!({ "kind": "chat_file", "id": file.to_string() }),
            drive,
            None,
        )
        .await;
        assert_eq!(status, StatusCode::CREATED, "{item}");
        names.push(item["name"].as_str().unwrap().to_owned());
    }
    assert_eq!(names, ["attachment", "attachment (1)"]);
}
