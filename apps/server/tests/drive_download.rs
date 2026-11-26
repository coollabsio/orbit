//! Downloads with `Range` and `If-Range`, the inline rules, and the folder ZIP.

mod drive_fixture;

use std::io::Read;

use axum::body::{Body, to_bytes};
use axum::http::{HeaderMap, Request, StatusCode, header};
use base64::Engine;
use drive_fixture::{Fixture, TestUser};
use orbit_domain::WorkspaceRole;
use orbit_platform::{Id, ObjectStorageState, S3Bucket, start_fake_s3_with_stats};
use orbit_server::drive::finalize::finalize_upload;
use orbit_server::drive::uploads::DriveUploads;
use orbit_server::repositories::api_tokens::ApiTokenScope;
use tower::ServiceExt;

struct Reply {
    status: StatusCode,
    headers: HeaderMap,
    bytes: Vec<u8>,
}

impl Reply {
    fn header(&self, name: &str) -> &str {
        self.headers
            .get(name)
            .unwrap_or_else(|| panic!("missing header {name}"))
            .to_str()
            .unwrap()
    }
}

async fn get(
    fixture: &Fixture,
    user: Option<&TestUser>,
    path: &str,
    headers: &[(&str, &str)],
) -> Reply {
    let mut builder = Request::builder().method("GET").uri(path);
    if let Some(user) = user {
        builder = user.apply(builder);
    }
    for (name, value) in headers {
        builder = builder.header(*name, *value);
    }
    let response = fixture
        .app
        .clone()
        .oneshot(builder.body(Body::empty()).unwrap())
        .await
        .unwrap();
    let status = response.status();
    let headers = response.headers().clone();
    let bytes = to_bytes(response.into_body(), usize::MAX)
        .await
        .map(|bytes| bytes.to_vec())
        .unwrap_or_default();
    Reply {
        status,
        headers,
        bytes,
    }
}

fn download_path(fixture: &Fixture, item: Id, query: &str) -> String {
    format!(
        "/api/v1/workspaces/{}/drive/items/{item}/download{query}",
        fixture.workspace_id
    )
}

fn zip_path(fixture: &Fixture, item: Id) -> String {
    format!(
        "/api/v1/workspaces/{}/drive/items/{item}/zip",
        fixture.workspace_id
    )
}

fn drive_uploads(fixture: &Fixture) -> DriveUploads {
    DriveUploads::new(
        (**fixture.db()).clone(),
        fixture.uploads.clone(),
        fixture.storage.clone(),
    )
}

/// Uploads `bytes` (one PATCH) and returns the item once its upload is finalized.
async fn ready_file(
    fixture: &Fixture,
    user: &TestUser,
    drive: Id,
    parent: Option<Id>,
    name: &str,
    bytes: &[u8],
) -> Id {
    let encode = |value: &str| base64::engine::general_purpose::STANDARD.encode(value);
    let mut metadata = format!(
        "drive_id {},name {},type {}",
        encode(&drive.to_string()),
        encode(name),
        encode("application/octet-stream")
    );
    if let Some(parent) = parent {
        metadata.push_str(&format!(",parent_id {}", encode(&parent.to_string())));
    }
    let uploads = format!("/api/v1/workspaces/{}/drive/uploads", fixture.workspace_id);
    let created = fixture
        .app
        .clone()
        .oneshot(
            Request::builder()
                .method("POST")
                .uri(&uploads)
                .header(header::COOKIE, &user.cookie)
                .header("tus-resumable", "1.0.0")
                .header("upload-length", bytes.len().to_string())
                .header("upload-metadata", metadata)
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(created.status(), StatusCode::CREATED);
    let location = created.headers()["location"].to_str().unwrap().to_owned();
    let upload: Id = location.rsplit('/').next().unwrap().parse().unwrap();
    let patched = fixture
        .app
        .clone()
        .oneshot(
            Request::builder()
                .method("PATCH")
                .uri(&location)
                .header(header::COOKIE, &user.cookie)
                .header("tus-resumable", "1.0.0")
                .header(header::CONTENT_TYPE, "application/offset+octet-stream")
                .header("upload-offset", "0")
                .header(header::CONTENT_LENGTH, bytes.len().to_string())
                .body(Body::from(bytes.to_vec()))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(patched.status(), StatusCode::NO_CONTENT);
    let item: Id = patched.headers()["orbit-item-id"]
        .to_str()
        .unwrap()
        .parse()
        .unwrap();
    finalize_upload(&drive_uploads(fixture), upload)
        .await
        .unwrap();
    item
}

async fn set_media_type(fixture: &Fixture, item: Id, media_type: &str) {
    sqlx::query("UPDATE drive_items SET media_type = $1 WHERE id = $2")
        .bind(media_type)
        .bind(item.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
}

fn pattern(length: usize) -> Vec<u8> {
    (0..length).map(|index| (index % 251) as u8).collect()
}

async fn range_cases(fixture: &Fixture) {
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let bytes = pattern(100);
    let item = ready_file(fixture, &owner, drive, None, "data.bin", &bytes).await;
    let path = download_path(fixture, item, "");
    let ask = |range: &'static str| {
        let path = path.clone();
        let owner = owner.clone();
        async move { get(fixture, Some(&owner), &path, &[("range", range)]).await }
    };

    let full = get(fixture, Some(&owner), &path, &[]).await;
    assert_eq!(full.status, StatusCode::OK);
    assert_eq!(full.bytes, bytes);
    assert_eq!(full.header("accept-ranges"), "bytes");
    assert_eq!(full.header("content-length"), "100");
    let etag = full.header("etag").to_owned();
    assert!(etag.starts_with('"') && etag.ends_with('"'), "{etag}");

    let first = ask("bytes=0-9").await;
    assert_eq!(first.status, StatusCode::PARTIAL_CONTENT);
    assert_eq!(first.bytes, bytes[0..10]);
    assert_eq!(first.header("content-range"), "bytes 0-9/100");
    assert_eq!(first.header("content-length"), "10");

    let open = ask("bytes=10-").await;
    assert_eq!(open.status, StatusCode::PARTIAL_CONTENT);
    assert_eq!(open.bytes, bytes[10..]);
    assert_eq!(open.header("content-range"), "bytes 10-99/100");

    let suffix = ask("bytes=-5").await;
    assert_eq!(suffix.status, StatusCode::PARTIAL_CONTENT);
    assert_eq!(suffix.bytes, bytes[95..]);
    assert_eq!(suffix.header("content-range"), "bytes 95-99/100");

    let long_suffix = ask("bytes=-500").await;
    assert_eq!(long_suffix.status, StatusCode::PARTIAL_CONTENT);
    assert_eq!(long_suffix.bytes, bytes);
    assert_eq!(long_suffix.header("content-range"), "bytes 0-99/100");

    let clamped = ask("bytes=90-999").await;
    assert_eq!(clamped.status, StatusCode::PARTIAL_CONTENT);
    assert_eq!(clamped.bytes, bytes[90..]);
    assert_eq!(clamped.header("content-range"), "bytes 90-99/100");

    for unsatisfiable in ["bytes=100-", "bytes=500-600", "bytes=50-10", "bytes=-0"] {
        let reply = ask(unsatisfiable).await;
        assert_eq!(
            reply.status,
            StatusCode::RANGE_NOT_SATISFIABLE,
            "{unsatisfiable}"
        );
        assert_eq!(
            reply.header("content-range"),
            "bytes */100",
            "{unsatisfiable}"
        );
    }

    // Several ranges, other units and malformed values are served whole.
    for whole in [
        "bytes=0-4,10-14",
        "items=0-4",
        "bytes=abc",
        "bytes=-",
        "bytes=1-2-3",
    ] {
        let reply = ask(whole).await;
        assert_eq!(reply.status, StatusCode::OK, "{whole}");
        assert_eq!(reply.bytes, bytes, "{whole}");
    }

    // `If-Range`: a matching validator keeps the range; a stale one sends the whole file.
    let matched = get(
        fixture,
        Some(&owner),
        &path,
        &[("range", "bytes=0-9"), ("if-range", &etag)],
    )
    .await;
    assert_eq!(matched.status, StatusCode::PARTIAL_CONTENT);
    let stale = get(
        fixture,
        Some(&owner),
        &path,
        &[("range", "bytes=0-9"), ("if-range", "\"other\"")],
    )
    .await;
    assert_eq!(stale.status, StatusCode::OK);
    assert_eq!(stale.bytes, bytes);
}

#[tokio::test]
async fn range_requests_on_local_and_s3() {
    let fixture = Fixture::new().await;
    range_cases(&fixture).await;

    let fixture = Fixture::new().await;
    let (config, _stats) = start_fake_s3_with_stats().await;
    fixture.storage.configure(ObjectStorageState {
        bucket: Some(S3Bucket::new(config).unwrap()),
        attachments: true,
        ..ObjectStorageState::default()
    });
    range_cases(&fixture).await;
}

#[tokio::test]
async fn download_requires_access_404() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let item = ready_file(&fixture, &owner, drive, None, "private.bin", b"secret").await;
    let path = download_path(&fixture, item, "");
    let other = fixture.member("Other", WorkspaceRole::Member).await;

    let denied = get(&fixture, Some(&other), &path, &[]).await;
    assert_eq!(denied.status, StatusCode::NOT_FOUND);
    let anonymous = get(&fixture, None, &path, &[]).await;
    assert_eq!(anonymous.status, StatusCode::UNAUTHORIZED);

    fixture.share(item, &other, "viewer").await;
    let allowed = get(&fixture, Some(&other), &path, &[]).await;
    assert_eq!(allowed.status, StatusCode::OK);
    assert_eq!(allowed.bytes, b"secret");
}

#[tokio::test]
async fn html_is_never_inline() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let page = ready_file(
        &fixture,
        &owner,
        drive,
        None,
        "page.html",
        b"<script>1</script>",
    )
    .await;
    for media_type in [
        "text/plain, text/html",
        "video/mp4,text/html",
        "TEXT/HTML",
        "text/html",
        "image/svg+xml",
        "application/xml",
        "application/octet-stream",
    ] {
        set_media_type(&fixture, page, media_type).await;
        let reply = get(
            &fixture,
            Some(&owner),
            &download_path(&fixture, page, "?inline=1"),
            &[],
        )
        .await;
        assert_eq!(reply.status, StatusCode::OK);
        assert!(
            reply
                .header("content-disposition")
                .starts_with("attachment;"),
            "{media_type}: {}",
            reply.header("content-disposition")
        );
        assert!(!reply.header("content-type").contains(','));
        assert_eq!(reply.header("x-content-type-options"), "nosniff");
        assert!(reply.header("content-security-policy").contains("sandbox"));
    }

    // A real image is inline on request, and an attachment by default.
    let image = ready_file(
        &fixture,
        &owner,
        drive,
        None,
        "photo é.png",
        b"\x89PNG\r\n\x1a\nxx",
    )
    .await;
    set_media_type(&fixture, image, "image/png").await;
    let inline = get(
        &fixture,
        Some(&owner),
        &download_path(&fixture, image, "?inline=1"),
        &[],
    )
    .await;
    assert_eq!(inline.header("content-type"), "image/png");
    let disposition = inline.header("content-disposition");
    assert!(disposition.starts_with("inline;"), "{disposition}");
    assert!(
        disposition.contains("filename*=UTF-8''photo%20%C3%A9.png"),
        "{disposition}"
    );
    let default = get(
        &fixture,
        Some(&owner),
        &download_path(&fixture, image, ""),
        &[],
    )
    .await;
    assert!(
        default
            .header("content-disposition")
            .starts_with("attachment;")
    );
}

#[tokio::test]
async fn unfinished_and_folder_items_do_not_download() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let item = ready_file(&fixture, &owner, drive, None, "late.bin", b"bytes").await;
    sqlx::query("UPDATE drive_items SET status = 'processing' WHERE id = $1")
        .bind(item.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let processing = get(
        &fixture,
        Some(&owner),
        &download_path(&fixture, item, ""),
        &[],
    )
    .await;
    assert_eq!(processing.status, StatusCode::CONFLICT);
    assert!(String::from_utf8_lossy(&processing.bytes).contains("item_not_ready"));

    let folder = fixture.item(drive, None, "Folder", true).await;
    let reply = get(
        &fixture,
        Some(&owner),
        &download_path(&fixture, folder, ""),
        &[],
    )
    .await;
    assert_eq!(reply.status, StatusCode::UNPROCESSABLE_ENTITY);
    let not_folder = get(&fixture, Some(&owner), &zip_path(&fixture, item), &[]).await;
    assert_eq!(not_folder.status, StatusCode::UNPROCESSABLE_ENTITY);
}

#[tokio::test]
async fn download_records_a_view_only_for_whole_reads() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let item = ready_file(&fixture, &owner, drive, None, "seen.bin", &pattern(50)).await;
    let views = || async {
        sqlx::query_scalar::<_, i64>("SELECT COUNT(*) FROM drive_item_views WHERE item_id = $1")
            .bind(item.to_string())
            .fetch_one(fixture.db().pool())
            .await
            .unwrap()
    };
    let path = download_path(&fixture, item, "");
    get(&fixture, Some(&owner), &path, &[("range", "bytes=10-20")]).await;
    assert_eq!(views().await, 0);
    get(&fixture, Some(&owner), &path, &[("range", "bytes=0-")]).await;
    assert_eq!(views().await, 1);
}

fn zip_entries(bytes: &[u8]) -> Vec<(String, Vec<u8>)> {
    let mut archive = zip::ZipArchive::new(std::io::Cursor::new(bytes)).unwrap();
    let mut entries = Vec::new();
    for index in 0..archive.len() {
        let mut file = archive.by_index(index).unwrap();
        let mut content = Vec::new();
        file.read_to_end(&mut content).unwrap();
        entries.push((file.name().unwrap().into_owned(), content));
    }
    entries.sort();
    entries
}

#[tokio::test]
async fn zip_skips_items_without_access() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    // Bob reaches the folder through his role on a shared drive; the owner is its manager.
    let drive = fixture.shared_drive("Reports drive", None).await;
    fixture.drive_member(drive, &owner, "manager").await;
    fixture.drive_member(drive, &bob, "viewer").await;
    let folder = fixture.item(drive, None, "Reports", true).await;
    ready_file(&fixture, &owner, drive, Some(folder), "a.txt", b"alpha").await;
    let nested = fixture.item(drive, Some(folder), "nested", true).await;
    ready_file(&fixture, &owner, drive, Some(nested), "b.txt", b"beta").await;
    let trashed = ready_file(&fixture, &owner, drive, Some(folder), "gone.txt", b"gone").await;
    sqlx::query("UPDATE drive_items SET trashed_at = $1 WHERE id = $2")
        .bind(1_i64)
        .bind(trashed.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    // A sub-folder that came from a shared drive where Bob has a role stays visible.
    let other = fixture.shared_drive("Team", None).await;
    fixture.drive_member(other, &owner, "manager").await;
    fixture.drive_member(other, &bob, "viewer").await;
    let moved = fixture.item(other, Some(folder), "moved", true).await;
    ready_file(&fixture, &owner, other, Some(moved), "c.txt", b"gamma").await;
    // One that sits in a drive Bob has no role in (and no share) is left out, with everything below it.
    let hidden_drive = fixture.shared_drive("Hidden", None).await;
    fixture.drive_member(hidden_drive, &owner, "manager").await;
    let hidden = fixture
        .item(hidden_drive, Some(folder), "hidden", true)
        .await;
    ready_file(
        &fixture,
        &owner,
        hidden_drive,
        Some(hidden),
        "secret.txt",
        b"nope",
    )
    .await;

    let reply = get(&fixture, Some(&bob), &zip_path(&fixture, folder), &[]).await;
    assert_eq!(reply.status, StatusCode::OK);
    assert_eq!(reply.header("content-type"), "application/zip");
    assert!(reply.header("content-disposition").contains("Reports.zip"));
    let names: Vec<_> = zip_entries(&reply.bytes)
        .into_iter()
        .map(|(name, content)| (name, String::from_utf8(content).unwrap()))
        .collect();
    let expected = [
        ("a.txt", "alpha"),
        ("moved/", ""),
        ("moved/c.txt", "gamma"),
        ("nested/", ""),
        ("nested/b.txt", "beta"),
    ];
    assert_eq!(
        names,
        expected
            .iter()
            .map(|(name, content)| ((*name).to_owned(), (*content).to_owned()))
            .collect::<Vec<_>>()
    );

    // The trashed file is absent for the owner too.
    let all = get(&fixture, Some(&owner), &zip_path(&fixture, folder), &[]).await;
    let all: Vec<_> = zip_entries(&all.bytes)
        .into_iter()
        .map(|entry| entry.0)
        .collect();
    assert!(all.contains(&"a.txt".to_owned()));
    assert!(!all.iter().any(|name| name.contains("gone")));

    let denied = get(
        &fixture,
        Some(&fixture.member("Eve", WorkspaceRole::Member).await),
        &zip_path(&fixture, folder),
        &[],
    )
    .await;
    assert_eq!(denied.status, StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn zip_over_limit_is_413() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let folder = fixture.item(drive, None, "Big", true).await;
    ready_file(&fixture, &owner, drive, Some(folder), "one.bin", &[1; 8]).await;
    ready_file(&fixture, &owner, drive, Some(folder), "two.bin", &[2; 8]).await;
    let ok = get(&fixture, Some(&owner), &zip_path(&fixture, folder), &[]).await;
    assert_eq!(ok.status, StatusCode::OK);
    sqlx::query("UPDATE instance_settings SET drive_max_file_bytes = 10")
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let reply = get(&fixture, Some(&owner), &zip_path(&fixture, folder), &[]).await;
    assert_eq!(reply.status, StatusCode::PAYLOAD_TOO_LARGE);
    assert!(String::from_utf8_lossy(&reply.bytes).contains("zip_too_large"));
}

#[tokio::test]
async fn zip_of_a_shared_folder_has_paths_relative_to_it() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let bob = fixture.member("Bob", WorkspaceRole::Member).await;
    let drive = fixture.personal_drive(&owner).await;
    let top = fixture.item(drive, None, "Top", true).await;
    let shared = fixture.item(drive, Some(top), "Shared", true).await;
    fixture.share(shared, &bob, "viewer").await;
    ready_file(&fixture, &owner, drive, Some(shared), "a.txt", b"alpha").await;
    ready_file(&fixture, &owner, drive, Some(top), "outside.txt", b"x").await;
    let reply = get(&fixture, Some(&bob), &zip_path(&fixture, shared), &[]).await;
    assert_eq!(reply.status, StatusCode::OK);
    let names: Vec<_> = zip_entries(&reply.bytes)
        .into_iter()
        .map(|entry| entry.0)
        .collect();
    assert_eq!(names, ["a.txt"]);
    let outside = get(&fixture, Some(&bob), &zip_path(&fixture, top), &[]).await;
    assert_eq!(outside.status, StatusCode::NOT_FOUND);
}

async fn views(fixture: &Fixture, item: Id) -> i64 {
    sqlx::query_scalar("SELECT COUNT(*) FROM drive_item_views WHERE item_id = $1")
        .bind(item.to_string())
        .fetch_one(fixture.db().pool())
        .await
        .unwrap()
}

async fn head(fixture: &Fixture, user: &TestUser, path: &str) -> Reply {
    let response = fixture
        .app
        .clone()
        .oneshot(
            Request::builder()
                .method("HEAD")
                .uri(path)
                .header(header::COOKIE, &user.cookie)
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    Reply {
        status: response.status(),
        headers: response.headers().clone(),
        bytes: Vec::new(),
    }
}

#[tokio::test]
async fn plain_get_records_a_view_and_head_does_not() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let item = ready_file(&fixture, &owner, drive, None, "v.bin", &pattern(20)).await;
    let path = download_path(&fixture, item, "");
    let reply = head(&fixture, &owner, &path).await;
    assert_eq!(reply.status, StatusCode::OK);
    assert_eq!(reply.header("content-length"), "20");
    assert!(reply.header("last-modified").ends_with("GMT"));
    assert_eq!(views(&fixture, item).await, 0);
    get(&fixture, Some(&owner), &path, &[]).await;
    assert_eq!(views(&fixture, item).await, 1);
}

#[tokio::test]
async fn guest_gets_403_and_trashed_item_downloads_for_the_owner() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let guest = fixture.member("Guest", WorkspaceRole::Guest).await;
    let drive = fixture.personal_drive(&owner).await;
    let folder = fixture.item(drive, None, "Folder", true).await;
    let item = ready_file(&fixture, &owner, drive, Some(folder), "t.bin", b"trash").await;
    for path in [
        download_path(&fixture, item, ""),
        zip_path(&fixture, folder),
    ] {
        let reply = get(&fixture, Some(&guest), &path, &[]).await;
        assert_eq!(reply.status, StatusCode::FORBIDDEN, "{path}");
    }
    sqlx::query("UPDATE drive_items SET trashed_at = $1 WHERE id = $2")
        .bind(1_i64)
        .bind(item.to_string())
        .execute(fixture.db().pool())
        .await
        .unwrap();
    let reply = get(
        &fixture,
        Some(&owner),
        &download_path(&fixture, item, ""),
        &[],
    )
    .await;
    assert_eq!(reply.status, StatusCode::OK);
    assert_eq!(reply.bytes, b"trash");
}

#[tokio::test]
async fn zip_names_get_their_suffix_before_the_extension() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let folder = fixture.item(drive, None, "Dupes", true).await;
    // Names that collide once `/` is replaced, or that differ only by case.
    ready_file(&fixture, &owner, drive, Some(folder), "a_b.txt", b"1").await;
    ready_file(&fixture, &owner, drive, Some(folder), "A_B.txt", b"2").await;
    let reply = get(&fixture, Some(&owner), &zip_path(&fixture, folder), &[]).await;
    let names: Vec<_> = zip_entries(&reply.bytes)
        .into_iter()
        .map(|entry| entry.0)
        .collect();
    assert_eq!(names.len(), 2);
    assert!(
        names.iter().any(|name| name.ends_with(" (1).txt")),
        "{names:?}"
    );
}

#[tokio::test]
async fn token_download_range_works() {
    let fixture = Fixture::new().await;
    let owner = fixture.owner.clone();
    let drive = fixture.personal_drive(&owner).await;
    let bytes = pattern(100);
    let item = ready_file(&fixture, &owner, drive, None, "data.bin", &bytes).await;
    let path = format!(
        "/api/public/v1/workspaces/{}/drive/items/{item}/download",
        fixture.workspace_id
    );
    let token = fixture
        .token_user(&owner, &[ApiTokenScope::DriveRead])
        .await;

    let full = get(&fixture, Some(&token), &path, &[]).await;
    assert_eq!(full.status, StatusCode::OK);
    assert_eq!(full.bytes, bytes);
    let part = get(&fixture, Some(&token), &path, &[("range", "bytes=10-19")]).await;
    assert_eq!(part.status, StatusCode::PARTIAL_CONTENT);
    assert_eq!(part.bytes, bytes[10..20]);
    assert_eq!(part.header("content-range"), "bytes 10-19/100");
    let beyond = get(&fixture, Some(&token), &path, &[("range", "bytes=500-")]).await;
    assert_eq!(beyond.status, StatusCode::RANGE_NOT_SATISFIABLE);

    // The ZIP of a folder works with the token, too.
    let folder = fixture.item(drive, None, "Folder", true).await;
    let zip = format!(
        "/api/public/v1/workspaces/{}/drive/items/{folder}/zip",
        fixture.workspace_id
    );
    assert_eq!(
        get(&fixture, Some(&token), &zip, &[]).await.status,
        StatusCode::OK
    );
    // No token, no bytes; a cookie is not a token here.
    assert_eq!(
        get(&fixture, None, &path, &[]).await.status,
        StatusCode::UNAUTHORIZED
    );
    assert_eq!(
        get(&fixture, Some(&owner), &path, &[]).await.status,
        StatusCode::UNAUTHORIZED
    );
}
