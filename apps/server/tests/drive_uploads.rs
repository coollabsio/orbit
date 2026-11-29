use crate::drive_fixture::{Fixture, TestUser};
use axum::body::{Body, Bytes, to_bytes};
use axum::http::{HeaderMap, Request, StatusCode, header};
use base64::Engine;
use orbit_domain::WorkspaceRole;
use orbit_platform::{
    Id, NewAttachmentReference, ObjectStorageState, S3Bucket, TimestampMillis,
    WORKSPACE_STORAGE_USED, start_fake_s3_with_stats,
};
use orbit_server::drive::finalize::finalize_upload;
use orbit_server::drive::uploads::DriveUploads;
use orbit_server::repositories::api_tokens::ApiTokenScope;
use orbit_server::repositories::workspaces::WorkspaceRepository;
use serde_json::Value;
use tower::ServiceExt;

const TUS: &str = "1.0.0";
const OFFSET_TYPE: &str = "application/offset+octet-stream";

fn uploads_path(fixture: &Fixture) -> String {
    format!("/api/v1/workspaces/{}/drive/uploads", fixture.workspace_id)
}

fn metadata(pairs: &[(&str, &str)]) -> String {
    pairs
        .iter()
        .map(|(key, value)| {
            format!(
                "{key} {}",
                base64::engine::general_purpose::STANDARD.encode(value)
            )
        })
        .collect::<Vec<_>>()
        .join(",")
}

struct Reply {
    status: StatusCode,
    headers: HeaderMap,
    body: Value,
}

impl Reply {
    fn header(&self, name: &str) -> Option<&str> {
        self.headers.get(name).and_then(|value| value.to_str().ok())
    }
}

async fn send(
    fixture: &Fixture,
    method: &str,
    path: &str,
    user: Option<&TestUser>,
    headers: &[(&str, String)],
    body: Body,
) -> Reply {
    let mut builder = Request::builder().method(method).uri(path);
    if let Some(user) = user {
        builder = user.apply(builder);
    }
    for (name, value) in headers {
        builder = builder.header(*name, value);
    }
    let response = fixture
        .app
        .clone()
        .oneshot(builder.body(body).unwrap())
        .await
        .unwrap();
    let status = response.status();
    let headers = response.headers().clone();
    let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    let body = serde_json::from_slice(&bytes).unwrap_or(Value::Null);
    Reply {
        status,
        headers,
        body,
    }
}

/// Creates an upload of `size` bytes named `name` in `drive` (under `parent`).
async fn create(
    fixture: &Fixture,
    user: &TestUser,
    drive: Id,
    parent: Option<Id>,
    name: &str,
    size: u64,
) -> Reply {
    let drive = drive.to_string();
    let parent = parent.map(|parent| parent.to_string());
    let mut pairs = vec![
        ("drive_id", drive.as_str()),
        ("name", name),
        ("type", "application/pdf"),
    ];
    if let Some(parent) = parent.as_deref() {
        pairs.push(("parent_id", parent));
    }
    send(
        fixture,
        "POST",
        &uploads_path(fixture),
        Some(user),
        &[
            ("tus-resumable", TUS.to_owned()),
            ("upload-length", size.to_string()),
            ("upload-metadata", metadata(&pairs)),
        ],
        Body::empty(),
    )
    .await
}

/// The upload path and id from a create reply.
fn location(reply: &Reply) -> (String, Id) {
    assert_eq!(reply.status, StatusCode::CREATED, "{}", reply.body);
    let location = reply.header("location").expect("Location").to_owned();
    let id = location.rsplit('/').next().unwrap().parse().unwrap();
    (location, id)
}

async fn patch(
    fixture: &Fixture,
    user: &TestUser,
    path: &str,
    offset: u64,
    bytes: Vec<u8>,
) -> Reply {
    send(
        fixture,
        "PATCH",
        path,
        Some(user),
        &[
            ("tus-resumable", TUS.to_owned()),
            ("content-type", OFFSET_TYPE.to_owned()),
            ("upload-offset", offset.to_string()),
            ("content-length", bytes.len().to_string()),
        ],
        Body::from(bytes),
    )
    .await
}

async fn head(fixture: &Fixture, user: &TestUser, path: &str) -> Reply {
    send(
        fixture,
        "HEAD",
        path,
        Some(user),
        &[("tus-resumable", TUS.to_owned())],
        Body::empty(),
    )
    .await
}

async fn upload_offset(fixture: &Fixture, id: Id) -> i64 {
    sqlx::query_scalar("SELECT upload_offset FROM drive_uploads WHERE id = $1")
        .bind(id.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

async fn uploads_count(fixture: &Fixture) -> i64 {
    sqlx::query_scalar("SELECT COUNT(*) FROM drive_uploads")
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

async fn set_instance(fixture: &Fixture, column: &str, value: i64) {
    let sql = match column {
        "drive_max_file_bytes" => "UPDATE instance_settings SET drive_max_file_bytes = $1",
        "workspace_storage_quota_bytes" => {
            "UPDATE instance_settings SET workspace_storage_quota_bytes = $1"
        }
        other => panic!("no update for {other}"),
    };
    sqlx::query(sql)
        .bind(value)
        .execute(fixture.db().pool())
        .await
        .unwrap();
}

fn drive_uploads(fixture: &Fixture) -> DriveUploads {
    DriveUploads::new(
        (**fixture.db()).clone(),
        fixture.uploads.clone(),
        fixture.storage.clone(),
    )
}

#[tokio::test]
async fn create_head_patch_complete_creates_processing_item() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let folder = fixture.item(drive, None, "Reports", true).await;
    fixture.item(drive, Some(folder), "Report.pdf", false).await;
    set_instance(&fixture, "drive_max_file_bytes", 1_000_000).await;

    let options = send(
        &fixture,
        "OPTIONS",
        &uploads_path(&fixture),
        Some(&owner),
        &[],
        Body::empty(),
    )
    .await;
    assert_eq!(options.status, StatusCode::NO_CONTENT);
    assert_eq!(options.header("tus-resumable"), Some(TUS));
    assert_eq!(options.header("tus-version"), Some(TUS));
    assert_eq!(
        options.header("tus-extension"),
        Some("creation,termination,expiration")
    );
    assert_eq!(options.header("tus-max-size"), Some("1000000"));

    let created = create(&fixture, &owner, drive, Some(folder), "report.pdf", 11).await;
    assert_eq!(created.header("tus-resumable"), Some(TUS));
    assert!(created.header("upload-expires").is_some());
    let (path, id) = location(&created);
    assert!(path.ends_with(&format!("/drive/uploads/{id}")));

    let state = head(&fixture, &owner, &path).await;
    assert_eq!(state.status, StatusCode::OK);
    assert_eq!(state.header("upload-offset"), Some("0"));
    assert_eq!(state.header("upload-length"), Some("11"));
    assert_eq!(state.header("cache-control"), Some("no-store"));
    assert_eq!(state.header("tus-resumable"), Some(TUS));

    let first = patch(&fixture, &owner, &path, 0, b"hello ".to_vec()).await;
    assert_eq!(first.status, StatusCode::NO_CONTENT, "{}", first.body);
    assert_eq!(first.header("upload-offset"), Some("6"));
    assert!(first.header("upload-expires").is_some());
    assert!(first.header("orbit-item-id").is_none());
    assert_eq!(
        head(&fixture, &owner, &path).await.header("upload-offset"),
        Some("6")
    );

    let last = patch(&fixture, &owner, &path, 6, b"world".to_vec()).await;
    assert_eq!(last.status, StatusCode::NO_CONTENT, "{}", last.body);
    assert_eq!(last.header("upload-offset"), Some("11"));
    let item: Id = last.header("orbit-item-id").unwrap().parse().unwrap();

    let (name, kind, status, blob, size, media, parent): (
        String,
        String,
        String,
        Option<String>,
        i64,
        Option<String>,
        Option<String>,
    ) = sqlx::query_as(
        "SELECT name, kind, status, blob_id, byte_size, media_type, parent_id FROM drive_items WHERE id = $1",
    )
    .bind(item.to_string())
    .fetch_one(fixture.db().pool())
    .await
    .unwrap();
    // A sibling holds the name (in another case), so the upload gets a suffix.
    assert_eq!(name, "report (1).pdf");
    assert_eq!(kind, "file");
    assert_eq!(status, "processing");
    assert_eq!(blob, None);
    assert_eq!(size, 11);
    assert_eq!(media.as_deref(), Some("application/pdf"));
    assert_eq!(parent, Some(folder.to_string()));

    let linked: Option<String> =
        sqlx::query_scalar("SELECT item_id FROM drive_uploads WHERE id = $1")
            .bind(id.to_string())
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(linked, Some(item.to_string()));
    let jobs: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM jobs WHERE kind = 'drive.finalize'")
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(jobs, 1);
    let staged = std::fs::read(fixture.uploads.temporary_path_for(id).unwrap()).unwrap();
    assert_eq!(staged, b"hello world");

    // HEAD of the finished upload names the item, for a client that lost the last reply.
    let done = head(&fixture, &owner, &path).await;
    assert_eq!(done.header("upload-offset"), Some("11"));
    assert_eq!(
        done.header("orbit-item-id"),
        Some(item.to_string().as_str())
    );
}

#[tokio::test]
async fn patch_at_wrong_offset_is_409() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (path, id) = location(&create(&fixture, &owner, drive, None, "a.bin", 10).await);

    let ahead = patch(&fixture, &owner, &path, 4, b"abcd".to_vec()).await;
    assert_eq!(ahead.status, StatusCode::CONFLICT);
    assert_eq!(ahead.header("tus-resumable"), Some(TUS));
    assert_eq!(upload_offset(&fixture, id).await, 0);

    assert_eq!(
        patch(&fixture, &owner, &path, 0, b"abcd".to_vec())
            .await
            .status,
        StatusCode::NO_CONTENT
    );
    // The same chunk again: the offset moved on.
    let again = patch(&fixture, &owner, &path, 0, b"abcd".to_vec()).await;
    assert_eq!(again.status, StatusCode::CONFLICT);
    assert_eq!(upload_offset(&fixture, id).await, 4);

    // A body past the declared length is refused.
    let long = patch(&fixture, &owner, &path, 4, b"0123456789".to_vec()).await;
    assert_eq!(long.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(upload_offset(&fixture, id).await, 4);

    // Without the offset content type: 415.
    let wrong_type = send(
        &fixture,
        "PATCH",
        &path,
        Some(&owner),
        &[
            ("tus-resumable", TUS.to_owned()),
            ("content-type", "application/json".to_owned()),
            ("upload-offset", "4".to_owned()),
        ],
        Body::from("{}"),
    )
    .await;
    assert_eq!(wrong_type.status, StatusCode::UNSUPPORTED_MEDIA_TYPE);
}

#[tokio::test]
async fn cut_patch_leaves_offset_unchanged() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (path, id) = location(&create(&fixture, &owner, drive, None, "a.bin", 100).await);

    // The connection drops after 10 of the 50 announced bytes.
    let chunks: Vec<Result<Bytes, std::io::Error>> = vec![
        Ok(Bytes::from_static(b"0123456789")),
        Err(std::io::Error::new(
            std::io::ErrorKind::ConnectionReset,
            "client went away",
        )),
    ];
    let cut = send(
        &fixture,
        "PATCH",
        &path,
        Some(&owner),
        &[
            ("tus-resumable", TUS.to_owned()),
            ("content-type", OFFSET_TYPE.to_owned()),
            ("upload-offset", "0".to_owned()),
            ("content-length", "50".to_owned()),
        ],
        Body::from_stream(futures_util::stream::iter(chunks)),
    )
    .await;
    assert!(cut.status.is_client_error(), "{}", cut.status);
    assert_eq!(upload_offset(&fixture, id).await, 0);

    // A body that ends early without an error is cut too.
    let short = send(
        &fixture,
        "PATCH",
        &path,
        Some(&owner),
        &[
            ("tus-resumable", TUS.to_owned()),
            ("content-type", OFFSET_TYPE.to_owned()),
            ("upload-offset", "0".to_owned()),
            ("content-length", "50".to_owned()),
        ],
        Body::from_stream(futures_util::stream::iter(vec![Ok::<_, std::io::Error>(
            Bytes::from_static(b"0123456789"),
        )])),
    )
    .await;
    assert!(short.status.is_client_error(), "{}", short.status);
    assert_eq!(upload_offset(&fixture, id).await, 0);
    let staged = std::fs::read(fixture.uploads.temporary_path_for(id).unwrap()).unwrap();
    assert!(staged.is_empty());

    // The client resumes from 0.
    let resumed = patch(&fixture, &owner, &path, 0, vec![7; 50]).await;
    assert_eq!(resumed.status, StatusCode::NO_CONTENT);
    assert_eq!(upload_offset(&fixture, id).await, 50);
    // No request temp file is left behind: only the staging file.
    let temporary = fixture.store.root().join("temporary");
    let names: Vec<String> = std::fs::read_dir(&temporary)
        .unwrap()
        .map(|entry| entry.unwrap().file_name().to_string_lossy().into_owned())
        .collect();
    assert_eq!(names, vec![format!("upload-drive-{id}")]);
}

#[tokio::test]
async fn over_drive_limit_is_413() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    set_instance(&fixture, "drive_max_file_bytes", 10).await;

    let reply = create(&fixture, &owner, drive, None, "big.bin", 11).await;
    assert_eq!(reply.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(reply.body["code"], "drive_file_too_large");
    assert_eq!(reply.header("tus-resumable"), Some(TUS));
    assert_eq!(uploads_count(&fixture).await, 0);
    assert_eq!(
        create(&fixture, &owner, drive, None, "fits.bin", 10)
            .await
            .status,
        StatusCode::CREATED
    );
}

#[tokio::test]
async fn over_quota_is_413() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    set_instance(&fixture, "workspace_storage_quota_bytes", 10).await;

    let reply = create(&fixture, &owner, drive, None, "big.bin", 11).await;
    assert_eq!(reply.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(reply.body["code"], "storage_quota_exceeded");
    assert_eq!(uploads_count(&fixture).await, 0);
}

#[tokio::test]
async fn open_uploads_count_toward_the_quota() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    set_instance(&fixture, "workspace_storage_quota_bytes", 10).await;

    let (_, id) = location(&create(&fixture, &owner, drive, None, "a.bin", 8).await);
    let reply = create(&fixture, &owner, drive, None, "b.bin", 3).await;
    assert_eq!(reply.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(reply.body["code"], "storage_quota_exceeded");
    // The refused upload leaves no staging file.
    assert_eq!(temporary_files(&fixture), 1);
    location(&create(&fixture, &owner, drive, None, "c.bin", 2).await);
    // An expired one no longer counts.
    sqlx::query("UPDATE drive_uploads SET expires_at = 1 WHERE id = $1")
        .bind(id.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    location(&create(&fixture, &owner, drive, None, "b.bin", 3).await);
}

#[tokio::test]
async fn a_slow_upload_expires_seven_days_after_its_creation() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (path, id) = location(&create(&fixture, &owner, drive, None, "a.bin", 8).await);
    let hour = 60 * 60 * 1000;
    let created_at = TimestampMillis::now().as_millis() - (7 * 24 - 1) * hour;
    sqlx::query("UPDATE drive_uploads SET created_at = $1 WHERE id = $2")
        .bind(created_at)
        .bind(id.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let reply = patch(&fixture, &owner, &path, 0, b"abcd".to_vec()).await;
    assert_eq!(reply.status, StatusCode::NO_CONTENT, "{}", reply.body);
    let expires: i64 = sqlx::query_scalar("SELECT expires_at FROM drive_uploads WHERE id = $1")
        .bind(id.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(expires, created_at + 7 * 24 * hour);
}

#[tokio::test]
async fn a_late_head_does_not_bring_back_a_deleted_file() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let base = format!("/api/v1/workspaces/{}/drive", fixture.workspace_id);
    let mut paths = Vec::new();
    for name in ["forever.bin", "retention.bin"] {
        let (id, item) = upload_file(&fixture, &owner, drive, name, b"bytes").await;
        paths.push((format!("{}/{id}", uploads_path(&fixture)), item));
    }
    let items: Vec<String> = paths.iter().map(|(_, item)| item.to_string()).collect();
    let (status, body) = fixture
        .request(
            "POST",
            &format!("{base}/items/trash"),
            &owner,
            Some(serde_json::json!({ "item_ids": items })),
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    let (status, body) = fixture
        .request(
            "DELETE",
            &format!("{base}/items/{}", items[0]),
            &owner,
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{body}");
    sqlx::query("UPDATE drive_items SET trashed_at = 1 WHERE id = $1")
        .bind(&items[1])
        .execute(fixture.db().pool())
        .await
        .unwrap();
    WorkspaceRepository::new((**fixture.db()).clone())
        .purge_retention(TimestampMillis::now())
        .await
        .unwrap();

    for (path, _) in &paths {
        assert_eq!(
            head(&fixture, &owner, path).await.status,
            StatusCode::NOT_FOUND
        );
    }
    let left: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM drive_items")
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(left, 0);
    let removed = drive_uploads(&fixture)
        .expire(TimestampMillis::now())
        .await
        .unwrap();
    assert_eq!(removed, 2);
    assert_eq!(temporary_files(&fixture), 0);
}

#[tokio::test]
async fn other_user_head_is_404() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let other = fixture.member("Other", WorkspaceRole::Member).await;
    let guest = fixture.member("Guest", WorkspaceRole::Guest).await;
    let drive = fixture.shared_drive("Team", None).await;
    fixture.drive_member(drive, &owner, "manager").await;
    fixture.drive_member(drive, &other, "editor").await;
    let (path, id) = location(&create(&fixture, &owner, drive, None, "a.bin", 4).await);

    // Even an editor of the same drive cannot see or touch someone else's upload.
    assert_eq!(
        head(&fixture, &other, &path).await.status,
        StatusCode::NOT_FOUND
    );
    assert_eq!(
        patch(&fixture, &other, &path, 0, b"abcd".to_vec())
            .await
            .status,
        StatusCode::NOT_FOUND
    );
    let delete = send(
        &fixture,
        "DELETE",
        &path,
        Some(&other),
        &[("tus-resumable", TUS.to_owned())],
        Body::empty(),
    )
    .await;
    assert_eq!(delete.status, StatusCode::NOT_FOUND);
    assert_eq!(
        head(&fixture, &guest, &path).await.status,
        StatusCode::NOT_FOUND
    );
    assert_eq!(
        create(&fixture, &guest, drive, None, "g.bin", 4)
            .await
            .status,
        StatusCode::NOT_FOUND
    );
    assert_eq!(upload_offset(&fixture, id).await, 0);

    // The creator ends it (termination): the row and the staging file go.
    let staging = fixture.uploads.temporary_path_for(id).unwrap();
    assert!(staging.exists());
    let delete = send(
        &fixture,
        "DELETE",
        &path,
        Some(&owner),
        &[("tus-resumable", TUS.to_owned())],
        Body::empty(),
    )
    .await;
    assert_eq!(delete.status, StatusCode::NO_CONTENT);
    assert_eq!(delete.header("tus-resumable"), Some(TUS));
    assert_eq!(uploads_count(&fixture).await, 0);
    assert!(!staging.exists());
    assert_eq!(
        head(&fixture, &owner, &path).await.status,
        StatusCode::NOT_FOUND
    );
}

#[tokio::test]
async fn expired_upload_is_removed_by_job() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (path, id) = location(&create(&fixture, &owner, drive, None, "a.bin", 8).await);
    let (_, fresh) = location(&create(&fixture, &owner, drive, None, "b.bin", 8).await);
    assert_eq!(
        patch(&fixture, &owner, &path, 0, b"abcd".to_vec())
            .await
            .status,
        StatusCode::NO_CONTENT
    );
    let now = TimestampMillis::now().as_millis();
    // A day from creation for the untouched upload; a day from its last chunk for the other.
    let untouched: i64 =
        sqlx::query_scalar("SELECT expires_at - created_at FROM drive_uploads WHERE id = $1")
            .bind(fresh.to_string())
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(untouched, 24 * 60 * 60 * 1000);
    let written: i64 =
        sqlx::query_scalar("SELECT expires_at - created_at FROM drive_uploads WHERE id = $1")
            .bind(id.to_string())
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert!(written >= 24 * 60 * 60 * 1000, "{written}");
    sqlx::query("UPDATE drive_uploads SET expires_at = $1 WHERE id = $2")
        .bind(now - 1)
        .bind(id.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    // An expired upload answers 404 before the job runs.
    assert_eq!(
        head(&fixture, &owner, &path).await.status,
        StatusCode::NOT_FOUND
    );
    let staging = fixture.uploads.temporary_path_for(id).unwrap();
    assert!(staging.exists());

    let removed = drive_uploads(&fixture)
        .expire(TimestampMillis::now())
        .await
        .unwrap();
    assert_eq!(removed, 1);
    assert!(!staging.exists());
    let left: Vec<String> = sqlx::query_scalar("SELECT id FROM drive_uploads")
        .fetch_all(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(left, vec![fresh.to_string()]);
    // Running again is harmless.
    assert_eq!(
        drive_uploads(&fixture)
            .expire(TimestampMillis::now())
            .await
            .unwrap(),
        0
    );
}

#[tokio::test]
async fn viewer_cannot_create_upload_404_or_403() {
    let fixture = Fixture::new().await;
    let viewer = fixture.member("Viewer", WorkspaceRole::Member).await;
    let stranger = fixture.member("Stranger", WorkspaceRole::Member).await;
    let drive = fixture.shared_drive("Team", None).await;
    fixture.drive_member(drive, &viewer, "viewer").await;
    let folder = fixture.item(drive, None, "Docs", true).await;

    let root = create(&fixture, &viewer, drive, None, "a.bin", 4).await;
    assert_eq!(root.status, StatusCode::FORBIDDEN);
    let inside = create(&fixture, &viewer, drive, Some(folder), "a.bin", 4).await;
    assert_eq!(inside.status, StatusCode::FORBIDDEN);
    let hidden = create(&fixture, &stranger, drive, Some(folder), "a.bin", 4).await;
    assert_eq!(hidden.status, StatusCode::NOT_FOUND);
    let unknown = create(&fixture, &stranger, Id::new_v7(), None, "a.bin", 4).await;
    assert_eq!(unknown.status, StatusCode::NOT_FOUND);
    assert_eq!(uploads_count(&fixture).await, 0);

    // A share as editor on the folder is enough.
    fixture.share(folder, &stranger, "editor").await;
    let shared = create(&fixture, &stranger, drive, Some(folder), "a.bin", 4).await;
    assert_eq!(shared.status, StatusCode::CREATED, "{}", shared.body);

    // A bad name is a validation error.
    let bad = create(&fixture, &stranger, drive, Some(folder), "a/b", 4).await;
    assert_eq!(bad.status, StatusCode::UNPROCESSABLE_ENTITY);
}

#[tokio::test]
async fn concurrent_patch_one_wins_other_409() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (path, id) = location(&create(&fixture, &owner, drive, None, "a.bin", 8).await);

    // Another server holds the upload while it writes the chunk at offset 0.
    let held = TimestampMillis::now().as_millis() + 60_000;
    sqlx::query("UPDATE drive_uploads SET lease_until = $1 WHERE id = $2")
        .bind(held)
        .bind(id.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let busy = patch(&fixture, &owner, &path, 0, b"abcd".to_vec()).await;
    assert_eq!(busy.status, StatusCode::CONFLICT);
    assert_eq!(busy.body["code"], "upload_busy");
    assert_eq!(upload_offset(&fixture, id).await, 0);
    let staged = std::fs::read(fixture.uploads.temporary_path_for(id).unwrap()).unwrap();
    assert!(staged.is_empty());

    // A stale lease (its server died) does not block the upload.
    sqlx::query("UPDATE drive_uploads SET lease_until = $1 WHERE id = $2")
        .bind(TimestampMillis::now().as_millis() - 1)
        .bind(id.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();

    // Two PATCHes at the same offset at once: one writes, the other gets 409.
    let (left, right) = tokio::join!(
        patch(&fixture, &owner, &path, 0, b"abcd".to_vec()),
        patch(&fixture, &owner, &path, 0, b"wxyz".to_vec()),
    );
    let mut statuses = [left.status, right.status];
    statuses.sort();
    assert_eq!(statuses, [StatusCode::NO_CONTENT, StatusCode::CONFLICT]);
    assert_eq!(upload_offset(&fixture, id).await, 4);
    let lease: Option<i64> =
        sqlx::query_scalar("SELECT lease_until FROM drive_uploads WHERE id = $1")
            .bind(id.to_string())
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(lease, None);
    let staged = std::fs::read(fixture.uploads.temporary_path_for(id).unwrap()).unwrap();
    assert!(staged == b"abcd" || staged == b"wxyz", "{staged:?}");
}

#[tokio::test]
async fn other_tus_version_is_412() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let reply = send(
        &fixture,
        "POST",
        &uploads_path(&fixture),
        Some(&owner),
        &[
            ("tus-resumable", "0.2.2".to_owned()),
            ("upload-length", "4".to_owned()),
        ],
        Body::empty(),
    )
    .await;
    assert_eq!(reply.status, StatusCode::PRECONDITION_FAILED);
    assert_eq!(reply.header("tus-version"), Some(TUS));
    assert_eq!(reply.header("tus-resumable"), Some(TUS));
}

#[tokio::test]
async fn s3_upload_parts_complete_on_last_patch() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (config, stats) = start_fake_s3_with_stats().await;
    let bucket = S3Bucket::new(config).unwrap();
    fixture.storage.configure(ObjectStorageState {
        bucket: Some(bucket.clone()),
        attachments: true,
        ..ObjectStorageState::default()
    });

    let part = 5 * 1024 * 1024;
    let size = part as u64 + 3;
    let (path, id) = location(&create(&fixture, &owner, drive, None, "movie.mp4", size).await);
    let (storage, key): (String, String) =
        sqlx::query_as("SELECT storage, staging_key FROM drive_uploads WHERE id = $1")
            .bind(id.to_string())
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(storage, "s3");
    assert_eq!(stats.uploads_in_flight(), 1);

    // A part below S3's 5 MiB minimum that is not the last one is refused.
    let small = patch(&fixture, &owner, &path, 0, vec![1; 1024]).await;
    assert_eq!(small.status, StatusCode::BAD_REQUEST);
    assert_eq!(small.body["code"], "part_too_small");
    assert_eq!(upload_offset(&fixture, id).await, 0);

    let mut bytes: Vec<u8> = (0..part).map(|index| (index % 251) as u8).collect();
    let first = patch(&fixture, &owner, &path, 0, bytes.clone()).await;
    assert_eq!(first.status, StatusCode::NO_CONTENT, "{}", first.body);
    assert_eq!(stats.completed_uploads(), 0);
    let last = patch(&fixture, &owner, &path, part as u64, b"end".to_vec()).await;
    assert_eq!(last.status, StatusCode::NO_CONTENT, "{}", last.body);
    assert!(last.header("orbit-item-id").is_some());

    let uploads = stats.part_uploads();
    assert_eq!(uploads.len(), 2);
    assert_eq!((uploads[0].1, uploads[0].2), (1, part));
    assert_eq!((uploads[1].1, uploads[1].2), (2, 3));
    // The last PATCH joins the parts into the staging object.
    assert_eq!(stats.completed_uploads(), 1);
    assert_eq!(stats.uploads_in_flight(), 0);
    bytes.extend_from_slice(b"end");
    assert_eq!(bucket.get_bytes(&key).await.unwrap(), Some(bytes));
    let parts: String = sqlx::query_scalar("SELECT parts FROM drive_uploads WHERE id = $1")
        .bind(id.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    let parts: Value = serde_json::from_str(&parts).unwrap();
    assert_eq!(parts.as_array().unwrap().len(), 2);
    // No request temp file is left on the disk.
    let temporary = fixture.store.root().join("temporary");
    let left = std::fs::read_dir(&temporary).map_or(0, Iterator::count);
    assert_eq!(left, 0);

    // An expired S3 upload is aborted.
    let (_, other) = location(&create(&fixture, &owner, drive, None, "b.bin", size).await);
    assert_eq!(stats.uploads_in_flight(), 1);
    sqlx::query("UPDATE drive_uploads SET expires_at = 0 WHERE id = $1")
        .bind(other.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(
        drive_uploads(&fixture)
            .expire(TimestampMillis::now())
            .await
            .unwrap(),
        1
    );
    assert_eq!(stats.uploads_in_flight(), 0);
}

async fn lease_of(fixture: &Fixture, id: Id) -> Option<i64> {
    sqlx::query_scalar("SELECT lease_until FROM drive_uploads WHERE id = $1")
        .bind(id.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

async fn set_trashed(fixture: &Fixture, item: Id, trashed: bool) {
    sqlx::query("UPDATE drive_items SET trashed_at = $1 WHERE id = $2")
        .bind(trashed.then(|| TimestampMillis::now().as_millis()))
        .bind(item.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
}

async fn item_of(fixture: &Fixture, id: Id) -> Option<String> {
    sqlx::query_scalar("SELECT item_id FROM drive_uploads WHERE id = $1")
        .bind(id.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

#[tokio::test]
async fn interrupted_completion_heals_on_head_and_empty_patch() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let folder = fixture.item(drive, None, "Inbox", true).await;

    for heal in ["HEAD", "PATCH"] {
        let name = format!("{heal}.bin");
        let (path, id) = location(&create(&fixture, &owner, drive, Some(folder), &name, 8).await);
        assert_eq!(
            patch(&fixture, &owner, &path, 0, b"abcd".to_vec())
                .await
                .status,
            StatusCode::NO_CONTENT
        );
        // The folder goes to the trash before the last chunk: the bytes are kept, the completion fails.
        set_trashed(&fixture, folder, true).await;
        let last = patch(&fixture, &owner, &path, 4, b"efgh".to_vec()).await;
        assert_eq!(last.status, StatusCode::NOT_FOUND, "{heal}: {}", last.body);
        assert_eq!(upload_offset(&fixture, id).await, 8);
        assert_eq!(item_of(&fixture, id).await, None);
        assert_eq!(lease_of(&fixture, id).await, None);
        // While the folder stays in the trash, HEAD answers the completion's error.
        assert_eq!(
            head(&fixture, &owner, &path).await.status,
            StatusCode::NOT_FOUND
        );

        set_trashed(&fixture, folder, false).await;
        let healed = if heal == "HEAD" {
            let reply = head(&fixture, &owner, &path).await;
            assert_eq!(reply.status, StatusCode::OK);
            reply
        } else {
            let reply = patch(&fixture, &owner, &path, 8, Vec::new()).await;
            assert_eq!(reply.status, StatusCode::NO_CONTENT, "{}", reply.body);
            reply
        };
        assert_eq!(healed.header("upload-offset"), Some("8"));
        let item = healed.header("orbit-item-id").expect("item").to_owned();
        assert_eq!(item_of(&fixture, id).await, Some(item.clone()));
        let (status, parent): (String, Option<String>) =
            sqlx::query_as("SELECT status, parent_id FROM drive_items WHERE id = $1")
                .bind(&item)
                .fetch_one(fixture.db().pool())
                .await
                .unwrap();
        assert_eq!(status, "processing");
        assert_eq!(parent, Some(folder.to_string()));
        // Asking again returns the same item.
        assert_eq!(
            head(&fixture, &owner, &path).await.header("orbit-item-id"),
            Some(item.as_str())
        );
    }
    let jobs: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM jobs WHERE kind = 'drive.finalize'")
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(jobs, 2);
}

#[tokio::test]
async fn patch_moves_expiry_forward() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (path, id) = location(&create(&fixture, &owner, drive, None, "a.bin", 8).await);
    // The upload has been idle for most of a day.
    let soon = TimestampMillis::now().as_millis() + 60_000;
    sqlx::query("UPDATE drive_uploads SET expires_at = $1 WHERE id = $2")
        .bind(soon)
        .bind(id.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let before = TimestampMillis::now().as_millis();
    let reply = patch(&fixture, &owner, &path, 0, b"abcd".to_vec()).await;
    assert_eq!(reply.status, StatusCode::NO_CONTENT);
    assert!(reply.header("upload-expires").is_some());
    let expires: i64 = sqlx::query_scalar("SELECT expires_at FROM drive_uploads WHERE id = $1")
        .bind(id.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert!(expires >= before + 24 * 60 * 60 * 1000, "{expires}");
    // An expired upload cannot be revived by a PATCH.
    sqlx::query("UPDATE drive_uploads SET expires_at = $1 WHERE id = $2")
        .bind(before - 1)
        .bind(id.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(
        patch(&fixture, &owner, &path, 4, b"efgh".to_vec())
            .await
            .status,
        StatusCode::NOT_FOUND
    );
}

#[tokio::test]
async fn delete_while_leased_is_409() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (path, id) = location(&create(&fixture, &owner, drive, None, "a.bin", 8).await);
    sqlx::query("UPDATE drive_uploads SET lease_until = $1 WHERE id = $2")
        .bind(TimestampMillis::now().as_millis() + 60_000)
        .bind(id.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let delete = |user: TestUser| {
        let path = path.clone();
        let fixture = &fixture;
        async move {
            send(
                fixture,
                "DELETE",
                &path,
                Some(&user),
                &[("tus-resumable", TUS.to_owned())],
                Body::empty(),
            )
            .await
        }
    };
    let busy = delete(owner.clone()).await;
    assert_eq!(busy.status, StatusCode::CONFLICT);
    assert_eq!(busy.body["code"], "upload_busy");
    assert_eq!(uploads_count(&fixture).await, 1);
    assert!(fixture.uploads.temporary_path_for(id).unwrap().exists());
    // The expiry job leaves a leased upload alone too.
    sqlx::query("UPDATE drive_uploads SET expires_at = 0 WHERE id = $1")
        .bind(id.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(
        drive_uploads(&fixture)
            .expire(TimestampMillis::now())
            .await
            .unwrap(),
        0
    );
    assert_eq!(uploads_count(&fixture).await, 1);
}

#[tokio::test]
async fn dropped_patch_leaves_no_temp_file_or_lease() {
    use futures_util::StreamExt;

    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (path, id) = location(&create(&fixture, &owner, drive, None, "a.bin", 100).await);
    // The client sends 10 of 50 bytes and then hangs; the server drops the request.
    let body = futures_util::stream::once(async {
        Ok::<_, std::io::Error>(Bytes::from_static(b"0123456789"))
    })
    .chain(futures_util::stream::pending());
    let request = Request::builder()
        .method("PATCH")
        .uri(&path)
        .header(header::COOKIE, &owner.cookie)
        .header("tus-resumable", TUS)
        .header("content-type", OFFSET_TYPE)
        .header("upload-offset", "0")
        .header("content-length", "50")
        .body(Body::from_stream(body))
        .unwrap();
    let dropped = tokio::time::timeout(
        std::time::Duration::from_millis(500),
        fixture.app.clone().oneshot(request),
    )
    .await;
    assert!(dropped.is_err(), "the request should still be waiting");

    let temporary = fixture.store.root().join("temporary");
    let names: Vec<String> = std::fs::read_dir(&temporary)
        .unwrap()
        .map(|entry| entry.unwrap().file_name().to_string_lossy().into_owned())
        .collect();
    assert_eq!(names, vec![format!("upload-drive-{id}")]);
    assert_eq!(lease_of(&fixture, id).await, None);
    assert_eq!(upload_offset(&fixture, id).await, 0);
    assert_eq!(
        patch(&fixture, &owner, &path, 0, vec![1; 50]).await.status,
        StatusCode::NO_CONTENT
    );
}

#[tokio::test]
async fn patch_after_losing_access_is_404_or_403() {
    let fixture = Fixture::new().await;
    let member = fixture.member("Member", WorkspaceRole::Member).await;
    let drive = fixture.shared_drive("Team", None).await;
    fixture.drive_member(drive, &member, "editor").await;
    let (path, id) = location(&create(&fixture, &member, drive, None, "a.bin", 8).await);

    let set_role = |role: Option<&'static str>| {
        let fixture = &fixture;
        let member = member.clone();
        async move {
            sqlx::query("DELETE FROM drive_members WHERE drive_id = $1 AND user_id = $2")
                .bind(drive.to_string())
                .bind(&member.id)
                .execute(fixture.db().pool())
                .await
                .unwrap();
            if let Some(role) = role {
                fixture.drive_member(drive, &member, role).await;
            }
        }
    };
    set_role(Some("viewer")).await;
    let viewer = patch(&fixture, &member, &path, 0, b"abcd".to_vec()).await;
    assert_eq!(viewer.status, StatusCode::FORBIDDEN);
    set_role(None).await;
    let outsider = patch(&fixture, &member, &path, 0, b"abcd".to_vec()).await;
    assert_eq!(outsider.status, StatusCode::NOT_FOUND);
    assert_eq!(upload_offset(&fixture, id).await, 0);
    assert_eq!(lease_of(&fixture, id).await, None);
    set_role(Some("editor")).await;
    assert_eq!(
        patch(&fixture, &member, &path, 0, b"abcd".to_vec())
            .await
            .status,
        StatusCode::NO_CONTENT
    );
}

#[tokio::test]
async fn head_while_completion_runs_is_423() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (path, id) = location(&create(&fixture, &owner, drive, None, "a.bin", 8).await);
    assert_eq!(
        patch(&fixture, &owner, &path, 0, b"abcd".to_vec())
            .await
            .status,
        StatusCode::NO_CONTENT
    );
    // All bytes are in and another request (the last PATCH, on any server) holds the lease while it completes.
    sqlx::query("UPDATE drive_uploads SET upload_offset = 8, lease_until = $1 WHERE id = $2")
        .bind(TimestampMillis::now().as_millis() + 60_000)
        .bind(id.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    // 423 (which tus clients retry), never a 409 that would make them upload the file again.
    let locked = head(&fixture, &owner, &path).await;
    assert_eq!(locked.status, StatusCode::LOCKED);
    assert_eq!(locked.header("tus-resumable"), Some(TUS));
    let empty = patch(&fixture, &owner, &path, 8, Vec::new()).await;
    assert_eq!(empty.status, StatusCode::LOCKED);
    assert_eq!(empty.body["code"], "upload_locked");
    assert_eq!(item_of(&fixture, id).await, None);

    // The holder died: once its lease runs out, HEAD completes the upload.
    sqlx::query("UPDATE drive_uploads SET lease_until = $1 WHERE id = $2")
        .bind(TimestampMillis::now().as_millis() - 1)
        .bind(id.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let healed = head(&fixture, &owner, &path).await;
    assert_eq!(healed.status, StatusCode::OK);
    assert!(healed.header("orbit-item-id").is_some());
    assert!(item_of(&fixture, id).await.is_some());
}

// Finalize (`drive.finalize`)

/// Uploads `bytes` as `name` in one PATCH and returns the upload and its item.
async fn upload_file(
    fixture: &Fixture,
    user: &TestUser,
    drive: Id,
    name: &str,
    bytes: &[u8],
) -> (Id, Id) {
    let size = bytes.len() as u64;
    let (path, id) = location(&create(fixture, user, drive, None, name, size).await);
    let reply = patch(fixture, user, &path, 0, bytes.to_vec()).await;
    assert_eq!(reply.status, StatusCode::NO_CONTENT, "{}", reply.body);
    let item = reply
        .header("orbit-item-id")
        .expect("item")
        .parse()
        .unwrap();
    (id, item)
}

async fn finalize(fixture: &Fixture, id: Id) {
    finalize_upload(&drive_uploads(fixture), id).await.unwrap();
}

/// `(status, blob_id, media_type, byte_size)` of an item.
async fn item_state(fixture: &Fixture, item: Id) -> (String, Option<String>, Option<String>, i64) {
    sqlx::query_as("SELECT status, blob_id, media_type, byte_size FROM drive_items WHERE id = $1")
        .bind(item.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

async fn blob_key(fixture: &Fixture, blob_id: &str) -> String {
    sqlx::query_scalar("SELECT storage_key FROM attachment_blobs WHERE id = $1")
        .bind(blob_id)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

/// The stored bytes of a blob, read through the blob store.
async fn blob_bytes(fixture: &Fixture, blob_id: &str) -> Vec<u8> {
    let key = blob_key(fixture, blob_id).await;
    fixture.uploads.read_blob(&key).await.unwrap()
}

async fn blob_count(fixture: &Fixture) -> i64 {
    sqlx::query_scalar("SELECT COUNT(*) FROM attachment_blobs")
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

async fn storage_used(fixture: &Fixture) -> i64 {
    sqlx::query_scalar(sqlx::AssertSqlSafe(WORKSPACE_STORAGE_USED))
        .bind(&fixture.workspace_id)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

/// Files left in the blob store's temporary directory.
fn temporary_files(fixture: &Fixture) -> usize {
    std::fs::read_dir(fixture.store.root().join("temporary")).map_or(0, Iterator::count)
}

/// A noisy PNG wider than the 2560 px limit: over 512 KiB, and smaller once shrunk.
fn large_png(seed: u32) -> Vec<u8> {
    use image::ImageEncoder;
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

const PNG_START: &[u8] = b"\x89PNG\r\n\x1a\n";

#[tokio::test]
async fn finalize_marks_item_ready_with_sniffed_type() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    // The client declares application/pdf (see `create`); the bytes are a PNG.
    let mut png = PNG_START.to_vec();
    png.extend_from_slice(b"rest of the image");
    let (id, item) = upload_file(&fixture, &owner, drive, "picture.pdf", &png).await;
    let staging = fixture.uploads.temporary_path_for(id).unwrap();
    assert!(staging.exists());

    finalize(&fixture, id).await;
    let (status, blob, media, size) = item_state(&fixture, item).await;
    assert_eq!(status, "ready");
    assert_eq!(media.as_deref(), Some("image/png"));
    assert_eq!(size, png.len() as i64);
    assert_eq!(blob_bytes(&fixture, &blob.unwrap()).await, png);
    // The staging, its hard link and the upload row are gone.
    assert!(!staging.exists());
    assert_eq!(temporary_files(&fixture), 0);
    assert_eq!(uploads_count(&fixture).await, 0);
    let pending: Vec<String> = sqlx::query_scalar("SELECT state FROM pending_uploads")
        .fetch_all(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(pending, vec!["complete".to_owned()]);

    // Bytes the sniffer does not know keep the declared type.
    let (id, item) = upload_file(&fixture, &owner, drive, "notes.pdf", b"just some words").await;
    finalize(&fixture, id).await;
    let (status, _, media, _) = item_state(&fixture, item).await;
    assert_eq!(status, "ready");
    assert_eq!(media.as_deref(), Some("application/pdf"));
}

#[tokio::test]
async fn identical_bytes_reuse_existing_blob() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let workspace: Id = fixture.workspace_id.parse().unwrap();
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
            Some(serde_json::json!({ "project_id": project, "status_id": status_id, "title": "Numbers" })),
        )
        .await;
    assert_eq!(created, StatusCode::CREATED, "{body}");
    let task: String = sqlx::query_scalar("SELECT id FROM tasks WHERE workspace_id = $1")
        .bind(&fixture.workspace_id)
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    let bytes = b"quarterly numbers, the same in a task and in Drive".repeat(20);
    let staged = fixture
        .uploads
        .stage(
            workspace,
            owner.id.parse().unwrap(),
            "numbers.csv",
            &bytes[..],
        )
        .await
        .unwrap();
    let attachment = fixture
        .uploads
        .finalize(
            &staged,
            NewAttachmentReference::new(task.parse().unwrap(), None),
        )
        .await
        .unwrap();
    let used = storage_used(&fixture).await;
    let blobs = blob_count(&fixture).await;

    let (id, item) = upload_file(&fixture, &owner, drive, "numbers.csv", &bytes).await;
    // Full now: only bytes the workspace stores already still fit.
    set_instance(&fixture, "workspace_storage_quota_bytes", used).await;
    finalize(&fixture, id).await;
    let (status, blob, _, _) = item_state(&fixture, item).await;
    assert_eq!(status, "ready");
    assert_eq!(blob, Some(attachment.id.to_string()));
    assert_eq!(storage_used(&fixture).await, used);
    assert_eq!(blob_count(&fixture).await, blobs);
    assert_eq!(uploads_count(&fixture).await, 0);
}

#[tokio::test]
async fn large_png_is_not_shrunk() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let png = large_png(7);
    // A task attachment of these bytes would be stored smaller.
    assert!(orbit_platform::shrink_image(&png).is_some());

    let (id, item) = upload_file(&fixture, &owner, drive, "big.png", &png).await;
    finalize(&fixture, id).await;
    let (status, blob, media, size) = item_state(&fixture, item).await;
    assert_eq!(status, "ready");
    assert_eq!(media.as_deref(), Some("image/png"));
    assert_eq!(size, png.len() as i64);
    assert!(
        blob_bytes(&fixture, &blob.unwrap()).await == png,
        "the stored bytes differ from the upload"
    );
}

#[tokio::test]
async fn quota_exceeded_at_finalize_marks_failed() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    set_instance(&fixture, "workspace_storage_quota_bytes", 1000).await;
    // Both fit when they are created: uploads in progress do not count.
    let (first, first_item) = upload_file(&fixture, &owner, drive, "a.bin", &[1; 600]).await;
    let (second, second_item) = upload_file(&fixture, &owner, drive, "b.bin", &[2; 600]).await;
    let staging = fixture.uploads.temporary_path_for(second).unwrap();

    finalize(&fixture, first).await;
    assert_eq!(item_state(&fixture, first_item).await.0, "ready");
    finalize(&fixture, second).await;
    let (status, blob, _, _) = item_state(&fixture, second_item).await;
    assert_eq!(status, "failed");
    assert_eq!(blob, None);
    assert_eq!(blob_count(&fixture).await, 1);
    assert_eq!(storage_used(&fixture).await, 600);
    assert!(!staging.exists());
    assert_eq!(temporary_files(&fixture), 0);
    assert_eq!(uploads_count(&fixture).await, 0);
    let recorded: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM audit_events WHERE action = 'drive.file_upload_failed' AND resource_id = $1",
    )
    .bind(second_item.to_string())
    .fetch_one(fixture.db().pool())
    .await
    .unwrap();
    assert_eq!(recorded, 1);
}

#[tokio::test]
async fn missing_staging_marks_failed() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (id, item) = upload_file(&fixture, &owner, drive, "gone.bin", b"bytes that go").await;
    // Reconcile removed the staging file of an upload that waited too long.
    std::fs::remove_file(fixture.uploads.temporary_path_for(id).unwrap()).unwrap();

    finalize(&fixture, id).await;
    let (status, blob, _, _) = item_state(&fixture, item).await;
    assert_eq!(status, "failed");
    assert_eq!(blob, None);
    assert_eq!(uploads_count(&fixture).await, 0);
    // Once more is a no-op.
    finalize(&fixture, id).await;
    assert_eq!(item_state(&fixture, item).await.0, "failed");
}

#[tokio::test]
async fn finalize_is_idempotent() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (id, item) = upload_file(&fixture, &owner, drive, "a.txt", b"first file").await;
    finalize(&fixture, id).await;
    let ready = item_state(&fixture, item).await;
    assert_eq!(ready.0, "ready");
    finalize(&fixture, id).await;
    assert_eq!(item_state(&fixture, item).await, ready);
    assert_eq!(blob_count(&fixture).await, 1);

    // A run that committed but stopped before its cleanup: the next run only cleans up.
    let (crashed, crashed_item) =
        upload_file(&fixture, &owner, drive, "b.txt", b"second file").await;
    sqlx::query("UPDATE drive_items SET status = 'ready', blob_id = $1 WHERE id = $2")
        .bind(ready.1.as_deref())
        .bind(crashed_item.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let staging = fixture.uploads.temporary_path_for(crashed).unwrap();
    assert!(staging.exists());
    finalize(&fixture, crashed).await;
    assert!(!staging.exists());
    assert_eq!(uploads_count(&fixture).await, 0);
    assert_eq!(item_state(&fixture, crashed_item).await.1, ready.1);
    assert_eq!(blob_count(&fixture).await, 1);

    // Such a row that nothing runs again goes with the expiry job, with its staging.
    let (left, left_item) = upload_file(&fixture, &owner, drive, "c.txt", b"third file").await;
    sqlx::query("UPDATE drive_items SET status = 'failed' WHERE id = $1")
        .bind(left_item.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    sqlx::query("UPDATE drive_uploads SET expires_at = 0 WHERE id = $1")
        .bind(left.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let staging = fixture.uploads.temporary_path_for(left).unwrap();
    assert_eq!(
        drive_uploads(&fixture)
            .expire(TimestampMillis::now())
            .await
            .unwrap(),
        1
    );
    assert!(!staging.exists());
    assert_eq!(uploads_count(&fixture).await, 0);
}

#[tokio::test]
async fn trashed_item_still_gets_its_file() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (id, item) = upload_file(&fixture, &owner, drive, "kept.txt", b"restore me later").await;
    set_trashed(&fixture, item, true).await;
    finalize(&fixture, id).await;
    let (status, blob, _, _) = item_state(&fixture, item).await;
    assert_eq!(status, "ready");
    assert_eq!(
        blob_bytes(&fixture, &blob.unwrap()).await,
        b"restore me later"
    );
}

#[tokio::test]
async fn s3_finalize_copies_staging_into_blob() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (config, stats) = start_fake_s3_with_stats().await;
    let bucket = S3Bucket::new(config).unwrap();
    fixture.storage.configure(ObjectStorageState {
        bucket: Some(bucket.clone()),
        attachments: true,
        ..ObjectStorageState::default()
    });
    let mut bytes = PNG_START.to_vec();
    bytes.extend_from_slice(&[9; 4096]);

    let (id, item) = upload_file(&fixture, &owner, drive, "photo.png", &bytes).await;
    let staging: String = sqlx::query_scalar("SELECT staging_key FROM drive_uploads WHERE id = $1")
        .bind(id.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert!(bucket.get_bytes(&staging).await.unwrap().is_some());
    let parts = stats.part_uploads().len();
    finalize(&fixture, id).await;
    let (status, blob, media, _) = item_state(&fixture, item).await;
    assert_eq!(status, "ready");
    assert_eq!(media.as_deref(), Some("image/png"));
    let blob = blob.unwrap();
    let key = blob_key(&fixture, &blob).await;
    // Copied on the bucket's server: no bytes were uploaded again.
    assert_eq!(stats.object_copies(), vec![(staging.clone(), key.clone())]);
    assert_eq!(stats.part_uploads().len(), parts);
    assert_eq!(bucket.get_bytes(&key).await.unwrap(), Some(bytes.clone()));
    assert_eq!(bucket.get_bytes(&staging).await.unwrap(), None);
    assert_eq!(blob_bytes(&fixture, &blob).await, bytes);
    assert_eq!(uploads_count(&fixture).await, 0);

    // The same bytes again: the blob is reused, nothing is copied, the staging object goes.
    let (again, again_item) = upload_file(&fixture, &owner, drive, "copy.png", &bytes).await;
    let again_staging: String =
        sqlx::query_scalar("SELECT staging_key FROM drive_uploads WHERE id = $1")
            .bind(again.to_string())
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    finalize(&fixture, again).await;
    let (status, again_blob, _, _) = item_state(&fixture, again_item).await;
    assert_eq!(status, "ready");
    assert_eq!(again_blob, Some(blob));
    assert_eq!(stats.object_copies().len(), 1);
    assert_eq!(bucket.get_bytes(&again_staging).await.unwrap(), None);

    // A staging object that is gone fails the item.
    let (gone, gone_item) = upload_file(&fixture, &owner, drive, "gone.png", b"lost bytes").await;
    let gone_staging: String =
        sqlx::query_scalar("SELECT staging_key FROM drive_uploads WHERE id = $1")
            .bind(gone.to_string())
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    bucket.delete(&gone_staging).await.unwrap();
    finalize(&fixture, gone).await;
    assert_eq!(item_state(&fixture, gone_item).await.0, "failed");
    assert_eq!(uploads_count(&fixture).await, 0);
}

#[tokio::test]
async fn s3_finalize_dedupe_does_not_self_copy_large_objects() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (config, stats) = start_fake_s3_with_stats().await;
    let bucket = S3Bucket::new(config).unwrap();
    fixture.storage.configure(ObjectStorageState {
        bucket: Some(bucket.clone()),
        attachments: true,
        ..ObjectStorageState::default()
    });
    let bytes = b"the same large video, twice".repeat(64);

    let (first, first_item) = upload_file(&fixture, &owner, drive, "a.mp4", &bytes).await;
    finalize(&fixture, first).await;
    assert_eq!(item_state(&fixture, first_item).await.0, "ready");
    assert_eq!(stats.object_copies().len(), 1);

    // The blob is in the bucket: a HEAD finds it. A self-copy would fail above S3's 5 GiB copy limit.
    let (second, second_item) = upload_file(&fixture, &owner, drive, "b.mp4", &bytes).await;
    finalize(&fixture, second).await;
    let (status, blob, _, _) = item_state(&fixture, second_item).await;
    assert_eq!(status, "ready");
    assert_eq!(blob, item_state(&fixture, first_item).await.1);
    assert_eq!(stats.self_copies(), 0);
    assert_eq!(stats.object_copies().len(), 1);
    assert_eq!(uploads_count(&fixture).await, 0);
}

#[tokio::test]
async fn stuck_processing_upload_fails_on_expiry() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let day = 24 * 60 * 60 * 1000;
    let now = TimestampMillis::now().as_millis();
    // Its finalize job died for good: nothing will finish the item.
    let (stuck, stuck_item) =
        upload_file(&fixture, &owner, drive, "stuck.bin", b"never finalized").await;
    // Only just expired: a retry of its job can still run.
    let (recent, recent_item) =
        upload_file(&fixture, &owner, drive, "recent.bin", b"still retrying").await;
    for (id, expires_at) in [(stuck, now - day - 1000), (recent, now - 1000)] {
        sqlx::query("UPDATE drive_uploads SET expires_at = $1 WHERE id = $2")
            .bind(expires_at)
            .bind(id.to_string())
            .execute(fixture.db().pool())
            .await
            .unwrap();
    }
    let staging = fixture.uploads.temporary_path_for(stuck).unwrap();

    let removed = drive_uploads(&fixture)
        .expire(TimestampMillis::now())
        .await
        .unwrap();
    assert_eq!(removed, 1);
    let (status, blob, _, _) = item_state(&fixture, stuck_item).await;
    assert_eq!(status, "failed");
    assert_eq!(blob, None);
    assert!(!staging.exists());
    let recorded: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM audit_events WHERE action = 'drive.file_upload_failed' AND resource_id = $1",
    )
    .bind(stuck_item.to_string())
    .fetch_one(fixture.db().pool())
    .await
    .unwrap();
    assert_eq!(recorded, 1);
    assert_eq!(item_state(&fixture, recent_item).await.0, "processing");
    let left: Vec<String> = sqlx::query_scalar("SELECT id FROM drive_uploads")
        .fetch_all(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(left, vec![recent.to_string()]);

    // Running again is harmless, and a late finalize of the failed item only cleans up.
    assert_eq!(
        drive_uploads(&fixture)
            .expire(TimestampMillis::now())
            .await
            .unwrap(),
        0
    );
    finalize(&fixture, stuck).await;
    assert_eq!(item_state(&fixture, stuck_item).await.0, "failed");
}

fn public_uploads_path(fixture: &Fixture) -> String {
    format!(
        "/api/public/v1/workspaces/{}/drive/uploads",
        fixture.workspace_id
    )
}

#[tokio::test]
async fn token_tus_upload_completes() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let token = fixture
        .token_user(&owner, &[ApiTokenScope::DriveWrite])
        .await;
    let drive_text = drive.to_string();
    let pairs = [("drive_id", drive_text.as_str()), ("name", "api.txt")];
    let created = send(
        &fixture,
        "POST",
        &public_uploads_path(&fixture),
        Some(&token),
        &[
            ("tus-resumable", TUS.to_owned()),
            ("upload-length", "11".to_owned()),
            ("upload-metadata", metadata(&pairs)),
        ],
        Body::empty(),
    )
    .await;
    let (path, id) = location(&created);
    // The Location points back into the public API, so the client keeps using its token.
    assert!(path.starts_with("/api/public/v1/"), "{path}");

    let state = head(&fixture, &token, &path).await;
    assert_eq!(state.status, StatusCode::OK);
    assert_eq!(state.header("upload-offset"), Some("0"));
    let first = patch(&fixture, &token, &path, 0, b"hello ".to_vec()).await;
    assert_eq!(first.status, StatusCode::NO_CONTENT, "{}", first.body);
    let last = patch(&fixture, &token, &path, 6, b"world".to_vec()).await;
    assert_eq!(last.status, StatusCode::NO_CONTENT, "{}", last.body);
    let item: Id = last.header("orbit-item-id").unwrap().parse().unwrap();
    let created_by: String = sqlx::query_scalar("SELECT created_by FROM drive_items WHERE id = $1")
        .bind(item.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(created_by, owner.id);
    assert_eq!(upload_offset(&fixture, id).await, 11);

    // Another user's token does not see the upload, and a session still works on the session route.
    let other = fixture.member("Otto", WorkspaceRole::Admin).await;
    let other_token = fixture
        .token_user(&other, &[ApiTokenScope::DriveWrite])
        .await;
    assert_eq!(
        head(&fixture, &other_token, &path).await.status,
        StatusCode::NOT_FOUND
    );
    let session_path = path.replace("/api/public/v1/", "/api/v1/");
    assert_eq!(
        head(&fixture, &owner, &session_path).await.status,
        StatusCode::OK
    );
    // A cookie is not a token on the public path.
    assert_eq!(
        head(&fixture, &owner, &path).await.status,
        StatusCode::UNAUTHORIZED
    );
}

#[tokio::test]
async fn drive_read_token_cannot_patch_tus_403() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let write = fixture
        .token_user(&owner, &[ApiTokenScope::DriveWrite])
        .await;
    let read = fixture
        .token_user(&owner, &[ApiTokenScope::DriveRead])
        .await;
    let drive_text = drive.to_string();
    let pairs = [("drive_id", drive_text.as_str()), ("name", "ro.txt")];
    let headers = [
        ("tus-resumable", TUS.to_owned()),
        ("upload-length", "5".to_owned()),
        ("upload-metadata", metadata(&pairs)),
    ];
    let refused = send(
        &fixture,
        "POST",
        &public_uploads_path(&fixture),
        Some(&read),
        &headers,
        Body::empty(),
    )
    .await;
    assert_eq!(refused.status, StatusCode::FORBIDDEN, "{}", refused.body);
    assert_eq!(refused.body["code"], "insufficient_scope");
    assert_eq!(uploads_count(&fixture).await, 0);

    let created = send(
        &fixture,
        "POST",
        &public_uploads_path(&fixture),
        Some(&write),
        &headers,
        Body::empty(),
    )
    .await;
    let (path, id) = location(&created);
    for reply in [
        head(&fixture, &read, &path).await,
        patch(&fixture, &read, &path, 0, b"abc".to_vec()).await,
        send(
            &fixture,
            "DELETE",
            &path,
            Some(&read),
            &[("tus-resumable", TUS.to_owned())],
            Body::empty(),
        )
        .await,
    ] {
        assert_eq!(reply.status, StatusCode::FORBIDDEN, "{}", reply.body);
    }
    assert_eq!(upload_offset(&fixture, id).await, 0);
}

#[tokio::test]
async fn deleting_a_folder_expires_its_pending_uploads() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let folder = fixture.item(drive, None, "Inbox", true).await;
    let base = format!("/api/v1/workspaces/{}/drive", fixture.workspace_id);
    // `full` has all its bytes, but its completion failed while the folder was in the trash; `partial` has half.
    let (full_path, full) =
        location(&create(&fixture, &owner, drive, Some(folder), "full.bin", 8).await);
    let (partial_path, partial) =
        location(&create(&fixture, &owner, drive, Some(folder), "partial.bin", 8).await);
    for path in [&full_path, &partial_path] {
        let reply = patch(&fixture, &owner, path, 0, b"abcd".to_vec()).await;
        assert_eq!(reply.status, StatusCode::NO_CONTENT, "{}", reply.body);
    }
    let (status, body) = fixture
        .request(
            "POST",
            &format!("{base}/items/trash"),
            &owner,
            Some(serde_json::json!({ "item_ids": [folder.to_string()] })),
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{body}");
    let last = patch(&fixture, &owner, &full_path, 4, b"efgh".to_vec()).await;
    assert_eq!(last.status, StatusCode::NOT_FOUND, "{}", last.body);
    assert_eq!(upload_offset(&fixture, full).await, 8);

    let (status, body) = fixture
        .request("DELETE", &format!("{base}/items/{folder}"), &owner, None)
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{body}");

    let now = TimestampMillis::now().as_millis();
    for id in [full, partial] {
        let (expires_at, parent): (i64, Option<String>) =
            sqlx::query_as("SELECT expires_at, parent_id FROM drive_uploads WHERE id = $1")
                .bind(id.to_string())
                .fetch_one(fixture.db().pool())
                .await
                .unwrap();
        assert!(expires_at <= now);
        assert_eq!(parent, None);
    }
    // Neither completes now, and nothing lands at the root of the drive.
    assert_eq!(
        head(&fixture, &owner, &full_path).await.status,
        StatusCode::NOT_FOUND
    );
    assert_eq!(
        patch(&fixture, &owner, &full_path, 8, Vec::new())
            .await
            .status,
        StatusCode::NOT_FOUND
    );
    assert_eq!(
        patch(&fixture, &owner, &partial_path, 4, b"efgh".to_vec())
            .await
            .status,
        StatusCode::NOT_FOUND
    );
    let items: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM drive_items WHERE drive_id = $1")
        .bind(drive.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    assert_eq!(items, 0);

    // The hourly job aborts the staging and removes the rows.
    let staging: Vec<_> = [full, partial]
        .iter()
        .map(|id| fixture.uploads.temporary_path_for(*id).unwrap())
        .collect();
    assert!(staging.iter().all(|path| path.exists()));
    let removed = drive_uploads(&fixture)
        .expire(TimestampMillis::now())
        .await
        .unwrap();
    assert_eq!(removed, 2);
    assert!(staging.iter().all(|path| !path.exists()));
    assert_eq!(uploads_count(&fixture).await, 0);
}

#[tokio::test]
async fn upload_into_a_folder_moved_to_another_drive_completes_there() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let shared = fixture.shared_drive("Team", None).await;
    fixture.drive_member(shared, &owner, "manager").await;
    let folder = fixture.item(drive, None, "Inbox", true).await;
    let (path, id) = location(&create(&fixture, &owner, drive, Some(folder), "a.bin", 8).await);
    let reply = patch(&fixture, &owner, &path, 0, b"abcd".to_vec()).await;
    assert_eq!(reply.status, StatusCode::NO_CONTENT, "{}", reply.body);
    sqlx::query("UPDATE drive_items SET drive_id = $1 WHERE id = $2")
        .bind(shared.to_string())
        .bind(folder.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();

    let last = patch(&fixture, &owner, &path, 4, b"efgh".to_vec()).await;

    assert_eq!(last.status, StatusCode::NO_CONTENT, "{}", last.body);
    let item = item_of(&fixture, id).await.expect("item");
    let (item_drive, parent): (String, Option<String>) =
        sqlx::query_as("SELECT drive_id, parent_id FROM drive_items WHERE id = $1")
            .bind(&item)
            .fetch_one(fixture.db().pool())
            .await
            .unwrap();
    assert_eq!(item_drive, shared.to_string());
    assert_eq!(parent, Some(folder.to_string()));
}

#[tokio::test]
async fn s3_join_that_fails_answers_423_and_heals_later() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let (config, stats) = start_fake_s3_with_stats().await;
    let bucket = S3Bucket::new(config).unwrap();
    fixture.storage.configure(ObjectStorageState {
        bucket: Some(bucket.clone()),
        attachments: true,
        ..ObjectStorageState::default()
    });
    let part = 5 * 1024 * 1024;
    let size = part as u64 + 3;
    let (path, id) = location(&create(&fixture, &owner, drive, None, "movie.mp4", size).await);
    let first = patch(&fixture, &owner, &path, 0, vec![7; part]).await;
    assert_eq!(first.status, StatusCode::NO_CONTENT, "{}", first.body);
    // A wrong ETag makes S3 refuse the join, and the staging object does not exist: the outcome is not known
    // to be a success, so the client is told to retry.
    let parts: String = sqlx::query_scalar("SELECT parts FROM drive_uploads WHERE id = $1")
        .bind(id.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    let broken = parts.replace("\"etag\":\"", "\"etag\":\"x");
    assert_ne!(broken, parts);
    sqlx::query("UPDATE drive_uploads SET parts = $1 WHERE id = $2")
        .bind(&broken)
        .bind(id.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();

    let last = patch(&fixture, &owner, &path, part as u64, b"end".to_vec()).await;

    assert_eq!(last.status, StatusCode::LOCKED, "{}", last.body);
    assert_eq!(last.body["code"], "upload_locked");
    assert_eq!(upload_offset(&fixture, id).await, size as i64);
    assert_eq!(item_of(&fixture, id).await, None);
    assert_eq!(lease_of(&fixture, id).await, None);
    assert_eq!(stats.completed_uploads(), 0);
    // Once S3 accepts the join, the client's HEAD completes the upload.
    let fixed: String = sqlx::query_scalar("SELECT parts FROM drive_uploads WHERE id = $1")
        .bind(id.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap();
    sqlx::query("UPDATE drive_uploads SET parts = $1 WHERE id = $2")
        .bind(fixed.replace("\"etag\":\"x", "\"etag\":\""))
        .bind(id.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let healed = head(&fixture, &owner, &path).await;
    assert_eq!(healed.status, StatusCode::OK);
    assert!(healed.header("orbit-item-id").is_some());
    assert_eq!(stats.completed_uploads(), 1);
}
