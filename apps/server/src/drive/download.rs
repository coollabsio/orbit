//! Downloads: a file with `Range` and `If-Range`, and a folder as a streamed ZIP.
//!
//! Access goes through `access` (no access answers 404). Neither route holds a database transaction while it
//! streams.
//!
//! Decisions:
//! - A trashed item downloads like it reads (`ItemRepository::get`): any role that sees it can.
//! - An empty file with a `Range` header answers 416, as RFC 9110 says no range of zero bytes is satisfiable.
//! - The ZIP stores entries without compression, except text, JSON and XML (deflated): media files are already
//!   compressed, and a 5 GB deflate would only burn CPU.

use std::collections::{HashMap, HashSet};
use std::io::{self, Write};

use axum::body::{Body, Bytes};
use axum::extract::{Extension, Path, State};
use axum::http::header::{
    ACCEPT_RANGES, CACHE_CONTROL, CONTENT_DISPOSITION, CONTENT_LENGTH, CONTENT_RANGE, CONTENT_TYPE,
    ETAG, IF_RANGE, LAST_MODIFIED, RANGE, RETRY_AFTER,
};
use axum::http::{HeaderMap, HeaderValue, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::get;
use futures_util::StreamExt;
use orbit_domain::Actor;
use orbit_platform::{Id, RequestId, Row, TimestampMillis, UploadService};
use tokio::sync::mpsc;
use tokio_stream::wrappers::ReceiverStream;
use tokio_util::io::ReaderStream;
use zip::write::SimpleFileOptions;
use zip::{CompressionMethod, ZipWriter};

use super::access;
use super::drives::DriveError;
use super::items::item_row;
use super::routes::{Caller, DriveState, drive_problem, parse_id, scope};
use crate::attachment_routes::content_headers;
use crate::export::names::{ascii_file_name, rfc5987};
use crate::export::zip_time;
use crate::task_routes::ApiError;

/// A folder with more entries than this is not zipped.
const MAX_ZIP_ENTRIES: usize = 10_000;
/// Bytes that the blob reader hands over at once.
const CHUNK_BYTES: usize = 64 * 1024;
/// A file that needs a ZIP64 header, with room for the entry's own headers.
const ZIP64_FILE_BYTES: i64 = 3 * 1024 * 1024 * 1024;

pub(crate) fn router() -> axum::Router<DriveState> {
    axum::Router::new()
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/download",
            get(download_item),
        )
        .route(
            "/api/v1/workspaces/{workspace_id}/drive/items/{item_id}/zip",
            get(zip_folder),
        )
}

/// The same routes for the public API.
pub(crate) fn public_router() -> axum::Router<DriveState> {
    axum::Router::new()
        .route(
            "/api/public/v1/workspaces/{workspace_id}/drive/items/{item_id}/download",
            get(download_item),
        )
        .route(
            "/api/public/v1/workspaces/{workspace_id}/drive/items/{item_id}/zip",
            get(zip_folder),
        )
}

/// What a `Range` header asks for, against a file of a known size.
#[derive(Debug, Eq, PartialEq)]
enum RangeOutcome {
    /// No range, or one to ignore: serve the whole file with 200.
    Full,
    /// Serve bytes `start..=end` with 206.
    Partial { start: u64, end: u64 },
    /// Answer 416.
    Unsatisfiable,
}

fn digits(value: &str) -> Option<u64> {
    if value.is_empty() || !value.bytes().all(|byte| byte.is_ascii_digit()) {
        return None;
    }
    value.parse().ok()
}

/// Reads `bytes=a-b`, `a-` and `-n` against `size`. More than one range, another unit and a malformed value are
/// ignored (the whole file is served); a first byte past the end, `a > b` and `-0` are unsatisfiable.
fn evaluate_range(header: Option<&str>, size: u64) -> RangeOutcome {
    let Some(header) = header else {
        return RangeOutcome::Full;
    };
    let header = header.trim();
    let Some(unit) = header
        .get(..6)
        .filter(|unit| unit.eq_ignore_ascii_case("bytes="))
    else {
        return RangeOutcome::Full;
    };
    let spec = header[unit.len()..].trim();
    if spec.contains(',') {
        return RangeOutcome::Full;
    }
    let Some((first, last)) = spec.split_once('-') else {
        return RangeOutcome::Full;
    };
    match (first.trim(), last.trim()) {
        ("", last) => {
            let Some(length) = digits(last) else {
                return RangeOutcome::Full;
            };
            if length == 0 || size == 0 {
                return RangeOutcome::Unsatisfiable;
            }
            RangeOutcome::Partial {
                start: size.saturating_sub(length),
                end: size - 1,
            }
        }
        (first, "") => {
            let Some(start) = digits(first) else {
                return RangeOutcome::Full;
            };
            if start >= size {
                return RangeOutcome::Unsatisfiable;
            }
            RangeOutcome::Partial {
                start,
                end: size - 1,
            }
        }
        (first, last) => {
            let (Some(start), Some(end)) = (digits(first), digits(last)) else {
                return RangeOutcome::Full;
            };
            if start > end || start >= size {
                return RangeOutcome::Unsatisfiable;
            }
            RangeOutcome::Partial {
                start,
                end: end.min(size - 1),
            }
        }
    }
}

fn internal(
    instance: String,
    request_id: Option<&Extension<RequestId>>,
    cause: impl std::fmt::Display,
) -> ApiError {
    ApiError::new(
        StatusCode::INTERNAL_SERVER_ERROR,
        "internal_error",
        "Internal server error",
        "An unexpected error occurred. Use the request ID when contacting support.",
        instance,
        request_id,
    )
    .cause(cause)
}

/// `attachment` (or `inline`) with the plain and the RFC 5987 file name.
fn disposition(kind: &str, name: &str) -> Option<HeaderValue> {
    HeaderValue::from_str(&format!(
        "{kind}; filename=\"{}\"; filename*={}",
        ascii_file_name(name),
        rfc5987(name)
    ))
    .ok()
}

/// The same policy on every Drive download: an HTML or SVG file that a browser opens cannot run script or reach
/// the app.
const DOWNLOAD_CSP: &str =
    "default-src 'none'; img-src 'self'; media-src 'self'; sandbox; frame-ancestors 'none'";

/// ZIP streams that one server builds at once.
const MAX_ZIP_STREAMS: usize = 8;
static ZIP_STREAMS: std::sync::LazyLock<std::sync::Arc<tokio::sync::Semaphore>> =
    std::sync::LazyLock::new(|| std::sync::Arc::new(tokio::sync::Semaphore::new(MAX_ZIP_STREAMS)));

/// The `type/subtype` of a media type, lowercase, without parameters. Anything that is not exactly one such pair
/// of RFC 7230 token characters (a list, a space, a comma) becomes `application/octet-stream`, so a stored value
/// can never put a second type in a `Content-Type` header.
pub(crate) fn normalize_media_type(value: &str) -> String {
    const FALLBACK: &str = "application/octet-stream";
    let essence = value
        .split(';')
        .next()
        .unwrap_or("")
        .trim()
        .to_ascii_lowercase();
    let token = |part: &str| {
        !part.is_empty()
            && part
                .bytes()
                .all(|byte| byte.is_ascii_alphanumeric() || b"!#$%&'*+-.^_`|~".contains(&byte))
    };
    match essence.split_once('/') {
        Some((kind, subtype)) if token(kind) && token(subtype) => essence,
        _ => FALLBACK.to_owned(),
    }
}

#[derive(serde::Deserialize)]
struct DownloadParams {
    inline: Option<String>,
}

async fn download_item(
    State(state): State<DriveState>,
    Path((workspace, item)): Path<(String, String)>,
    method: axum::http::Method,
    crate::task_routes::ApiQuery(params): crate::task_routes::ApiQuery<DownloadParams>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<Response, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/items/{item}/download");
    let request_id = request_id.as_ref();
    let (workspace_id, actor) = scope(&state, &headers, &workspace, &instance, request_id).await?;
    let item_id = parse_id(&item, &instance, request_id)?;
    let uploads = state
        .uploads
        .as_ref()
        .ok_or_else(|| drive_problem(DriveError::NotFound, instance.clone(), request_id))?;
    let problem = |error: DriveError| drive_problem(error, instance.clone(), request_id);

    // One short read; the connection goes back before the file streams.
    let (record, blob) = {
        let mut conn = state
            .identity
            .database()
            .pool()
            .acquire()
            .await
            .map_err(|error| problem(error.into()))?;
        access::role_on_item(&mut conn, workspace_id, &actor, item_id)
            .await
            .map_err(|error| problem(error.into()))?
            .ok_or_else(|| problem(DriveError::NotFound))?;
        let record = item_row(&mut conn, workspace_id, item_id)
            .await
            .map_err(&problem)?
            .ok_or_else(|| problem(DriveError::NotFound))?;
        if record.kind == "folder" {
            return Err(problem(DriveError::Unprocessable("item_is_folder")));
        }
        let blob = if record.status == "ready" {
            sqlx::query(
                "SELECT blob.storage_key, blob.sha256 FROM drive_items AS item \
                 JOIN attachment_blobs AS blob ON blob.id = item.blob_id WHERE item.id = $1",
            )
            .bind(item_id.to_string())
            .fetch_optional(&mut *conn)
            .await
            .map_err(|error| problem(error.into()))?
            .map(|row| {
                (
                    row.get::<String, _>("storage_key"),
                    row.get::<String, _>("sha256"),
                )
            })
        } else {
            None
        };
        (record, blob)
    };
    let Some((storage_key, sha256)) = blob else {
        return Err(problem(DriveError::Conflict("item_not_ready")));
    };

    let size = u64::try_from(record.byte_size).unwrap_or(0);
    let etag = format!("\"{sha256}\"");
    let range_header = headers.get(RANGE).and_then(|value| value.to_str().ok());
    let mut outcome = evaluate_range(range_header, size);
    if outcome != RangeOutcome::Full
        && let Some(validator) = headers.get(IF_RANGE)
        && validator.as_bytes() != etag.as_bytes()
    {
        outcome = RangeOutcome::Full;
    }

    let mut response_headers = HeaderMap::new();
    response_headers.insert(ACCEPT_RANGES, HeaderValue::from_static("bytes"));
    response_headers.insert(
        ETAG,
        HeaderValue::from_str(&etag)
            .map_err(|error| internal(instance.clone(), request_id, error))?,
    );
    if outcome == RangeOutcome::Unsatisfiable {
        let mut response = Response::new(Body::empty());
        *response.status_mut() = StatusCode::RANGE_NOT_SATISFIABLE;
        response_headers.insert(
            CONTENT_RANGE,
            HeaderValue::from_str(&format!("bytes */{size}"))
                .map_err(|error| internal(instance.clone(), request_id, error))?,
        );
        response.headers_mut().extend(response_headers);
        return Ok(response);
    }

    let media_type = normalize_media_type(
        record
            .media_type
            .as_deref()
            .unwrap_or("application/octet-stream"),
    );
    let metadata = UploadService::download_metadata(&media_type, &record.name);
    let inline = params.inline.as_deref() == Some("1")
        && metadata.disposition == orbit_platform::ContentDisposition::Inline;
    let mut content = content_headers(&metadata)
        .ok_or_else(|| internal(instance.clone(), request_id, "invalid stored file headers"))?;
    let value = disposition(if inline { "inline" } else { "attachment" }, &record.name)
        .ok_or_else(|| internal(instance.clone(), request_id, "invalid file name"))?;
    content.insert(CONTENT_DISPOSITION, value);
    content.insert(
        axum::http::header::CONTENT_SECURITY_POLICY,
        HeaderValue::from_static(DOWNLOAD_CSP),
    );
    content.insert(CACHE_CONTROL, HeaderValue::from_static("private, no-cache"));
    if let Ok(value) =
        HeaderValue::from_str(&super::uploads::http_date(record.updated_at.as_millis()))
    {
        content.insert(LAST_MODIFIED, value);
    }
    response_headers.extend(content);

    if method == axum::http::Method::HEAD {
        // Headers only: no blob is opened and no view is recorded.
        let (status, length) = match outcome {
            RangeOutcome::Partial { start, end } => {
                response_headers.insert(
                    CONTENT_RANGE,
                    HeaderValue::from_str(&format!("bytes {start}-{end}/{size}"))
                        .map_err(|error| internal(instance.clone(), request_id, error))?,
                );
                (StatusCode::PARTIAL_CONTENT, end - start + 1)
            }
            _ => (StatusCode::OK, size),
        };
        response_headers.insert(CONTENT_LENGTH, HeaderValue::from(length));
        let mut response = Response::new(Body::empty());
        *response.status_mut() = status;
        response.headers_mut().extend(response_headers);
        return Ok(response);
    }

    let (status, reader, length) = match outcome {
        RangeOutcome::Partial { start, end } => {
            response_headers.insert(
                CONTENT_RANGE,
                HeaderValue::from_str(&format!("bytes {start}-{end}/{size}"))
                    .map_err(|error| internal(instance.clone(), request_id, error))?,
            );
            let reader = uploads
                .uploads
                .open_blob_range(&storage_key, start, end)
                .await
                .map_err(|error| internal(instance.clone(), request_id, error))?;
            (StatusCode::PARTIAL_CONTENT, reader, end - start + 1)
        }
        _ => {
            let reader = uploads
                .uploads
                .open_blob(&storage_key)
                .await
                .map_err(|error| internal(instance.clone(), request_id, error))?;
            (StatusCode::OK, reader, size)
        }
    };
    response_headers.insert(CONTENT_LENGTH, HeaderValue::from(length));

    // Recent: only for a read from the start, never for each chunk of a seeking player.
    if range_header.is_none_or(|value| value.trim().eq_ignore_ascii_case("bytes=0-"))
        && let Err(error) = state.items.record_view(workspace_id, &actor, item_id).await
    {
        tracing::warn!(%error, "could not record a Drive view");
    }

    let mut response = Response::new(Body::from_stream(ReaderStream::with_capacity(
        reader,
        CHUNK_BYTES,
    )));
    *response.status_mut() = status;
    response.headers_mut().extend(response_headers);
    Ok(response)
}

/// A name that is one safe path segment of a ZIP entry.
fn entry_name(name: &str) -> String {
    let cleaned: String = name
        .chars()
        .map(|character| match character {
            '/' | '\\' => '_',
            character if character.is_control() => '_',
            character => character,
        })
        .collect();
    match cleaned.trim() {
        "" | "." | ".." => "_".to_owned(),
        _ => cleaned,
    }
}

/// Text, JSON and XML (by essence) shrink well; everything else, including Office files, is stored.
fn deflates(media_type: &str) -> bool {
    media_type.starts_with("text/")
        || media_type == "application/json"
        || media_type == "application/xml"
        || media_type.ends_with("+json")
        || media_type.ends_with("+xml")
}

enum Entry {
    Folder {
        path: String,
        modified: i64,
    },
    File {
        path: String,
        modified: i64,
        storage_key: String,
        size: i64,
        deflate: bool,
    },
}

/// The entries of a ZIP of `folder_id`, parents before children, and the total size of the files. Everything the
/// user sees, from one query on `visible_items_cte`.
async fn zip_entries(
    state: &DriveState,
    workspace_id: Id,
    actor: &Actor,
    folder_id: Id,
) -> Result<(Vec<Entry>, i64, bool), sqlx::Error> {
    let sql = format!(
        "{} , tree(id, depth) AS ( \
         SELECT id, CAST(1 AS BIGINT) FROM drive_items \
         WHERE parent_id = $3 AND workspace_id = $2 AND trashed_at IS NULL \
         UNION ALL \
         SELECT child.id, tree.depth + 1 FROM drive_items AS child JOIN tree ON child.parent_id = tree.id \
         WHERE child.trashed_at IS NULL AND child.workspace_id = $2 AND tree.depth < 1000) \
         SELECT i.id, i.parent_id, i.name, i.kind, i.status, i.byte_size, i.media_type, i.updated_at, \
         b.storage_key FROM tree JOIN drive_items AS i ON i.id = tree.id \
         LEFT JOIN attachment_blobs AS b ON b.id = i.blob_id \
         WHERE EXISTS (SELECT 1 FROM visible WHERE visible.item_id = i.id) \
         ORDER BY tree.depth, i.name_key, i.id LIMIT $4",
        access::visible_items_cte("$1")
    );
    let rows = sqlx::query(sqlx::AssertSqlSafe(sql))
        .bind(actor.user_id.to_string())
        .bind(workspace_id.to_string())
        .bind(folder_id.to_string())
        .bind(i64::try_from(MAX_ZIP_ENTRIES + 1).unwrap_or(i64::MAX))
        .fetch_all(state.identity.database().pool())
        .await?;
    let root = folder_id.to_string();
    let mut folders: HashMap<String, String> = HashMap::new();
    let mut used: HashSet<String> = HashSet::new();
    let mut entries = Vec::new();
    let mut total = 0_i64;
    for row in &rows {
        let id: String = row.get("id");
        let parent: Option<String> = row.get("parent_id");
        let prefix = match parent.as_deref() {
            Some(parent) if parent == root => String::new(),
            // A parent that is not in the ZIP (not visible) takes its children with it.
            Some(parent) => match folders.get(parent) {
                Some(path) => path.clone(),
                None => continue,
            },
            None => continue,
        };
        let name: String = row.get("name");
        let kind: String = row.get("kind");
        let modified: i64 = row.get("updated_at");
        let is_folder = kind == "folder";
        let base = format!("{prefix}{}", entry_name(&name));
        let mut unique = base.clone();
        let mut copy = 1;
        while !used.insert(unique.to_lowercase()) {
            // `a (1).txt`: the suffix goes before the extension of the last segment.
            let segment = base.rfind('/').map_or(0, |slash| slash + 1);
            unique = match base[segment..]
                .rfind('.')
                .filter(|dot| *dot > 0 && !is_folder)
            {
                Some(dot) => {
                    let dot = segment + dot;
                    format!("{} ({copy}){}", &base[..dot], &base[dot..])
                }
                None => format!("{base} ({copy})"),
            };
            copy += 1;
        }
        let mut path = unique;
        if is_folder {
            path.push('/');
        }
        if is_folder {
            folders.insert(id, path.clone());
            entries.push(Entry::Folder { path, modified });
            continue;
        }
        let status: String = row.get("status");
        let storage_key: Option<String> = row.get("storage_key");
        let (true, Some(storage_key)) = (status == "ready", storage_key) else {
            continue;
        };
        let size: i64 = row.get("byte_size");
        let media_type: Option<String> = row.get("media_type");
        let media_type = media_type.unwrap_or_default();
        total = total.saturating_add(size);
        entries.push(Entry::File {
            path,
            modified,
            storage_key,
            size,
            deflate: deflates(&normalize_media_type(&media_type)),
        });
    }
    // More rows than the cap: the query stopped, so the ZIP would miss files.
    let over = rows.len() > MAX_ZIP_ENTRIES;
    Ok((entries, total, over))
}

enum Message {
    Folder(String, zip::DateTime),
    File {
        path: String,
        modified: zip::DateTime,
        deflate: bool,
        large: bool,
    },
    Chunk(Bytes),
    /// The blob could not be read: stop without closing the archive.
    Abort,
}

/// Writes to the response body from the blocking ZIP thread.
struct ChannelWriter(mpsc::Sender<Result<Bytes, io::Error>>);

impl Write for ChannelWriter {
    fn write(&mut self, buffer: &[u8]) -> io::Result<usize> {
        self.0
            .blocking_send(Ok(Bytes::copy_from_slice(buffer)))
            .map_err(|_| io::Error::from(io::ErrorKind::BrokenPipe))?;
        Ok(buffer.len())
    }

    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

fn zip_error(error: zip::result::ZipError) -> io::Error {
    io::Error::other(error)
}

/// Builds the archive on a blocking thread from the messages of the blob reader.
fn write_zip(mut messages: mpsc::Receiver<Message>, output: ChannelWriter) -> io::Result<()> {
    let mut archive = ZipWriter::new_stream(io::BufWriter::with_capacity(CHUNK_BYTES, output))
        .set_auto_large_file();
    while let Some(message) = messages.blocking_recv() {
        match message {
            Message::Folder(path, modified) => archive
                .add_directory(
                    path,
                    SimpleFileOptions::default()
                        .compression_method(CompressionMethod::Stored)
                        .last_modified_time(modified),
                )
                .map_err(zip_error)?,
            Message::File {
                path,
                modified,
                deflate,
                large,
            } => archive
                .start_file(
                    path,
                    SimpleFileOptions::default()
                        .compression_method(if deflate {
                            CompressionMethod::Deflated
                        } else {
                            CompressionMethod::Stored
                        })
                        .last_modified_time(modified)
                        .large_file(large),
                )
                .map_err(zip_error)?,
            Message::Chunk(bytes) => archive.write_all(&bytes)?,
            Message::Abort => return Err(io::Error::other("a file could not be read")),
        }
    }
    archive.finish().map_err(zip_error)?.flush()
}

/// Reads each blob in turn and sends it to the ZIP thread. A read that fails ends the response with an error, so
/// the client sees a download that did not finish rather than a valid but short archive.
async fn feed_zip(
    uploads: UploadService,
    entries: Vec<Entry>,
    messages: mpsc::Sender<Message>,
    output: mpsc::Sender<Result<Bytes, io::Error>>,
    _permit: tokio::sync::OwnedSemaphorePermit,
) {
    for entry in entries {
        match entry {
            Entry::Folder { path, modified } => {
                let modified = zip_time(TimestampMillis::from_millis(modified));
                if messages
                    .send(Message::Folder(path, modified))
                    .await
                    .is_err()
                {
                    return;
                }
            }
            Entry::File {
                path,
                modified,
                storage_key,
                size,
                deflate,
            } => {
                let reader = match uploads.open_blob(&storage_key).await {
                    Ok(reader) => reader,
                    Err(error) => {
                        abort(&messages, &output, &path, &error.to_string()).await;
                        return;
                    }
                };
                let file = Message::File {
                    path: path.clone(),
                    modified: zip_time(TimestampMillis::from_millis(modified)),
                    deflate,
                    large: size >= ZIP64_FILE_BYTES,
                };
                if messages.send(file).await.is_err() {
                    return;
                }
                let mut chunks = ReaderStream::with_capacity(reader, CHUNK_BYTES);
                while let Some(chunk) = chunks.next().await {
                    match chunk {
                        Ok(bytes) => {
                            if messages.send(Message::Chunk(bytes)).await.is_err() {
                                return;
                            }
                        }
                        Err(error) => {
                            abort(&messages, &output, &path, &error.to_string()).await;
                            return;
                        }
                    }
                }
            }
        }
    }
}

async fn abort(
    messages: &mpsc::Sender<Message>,
    output: &mpsc::Sender<Result<Bytes, io::Error>>,
    path: &str,
    error: &str,
) {
    tracing::error!(%error, entry = path, "a Drive ZIP stopped: the file could not be read");
    // The error goes first, so the body ends with it and the archive is never closed.
    let _ = output
        .send(Err(io::Error::other("a file could not be read")))
        .await;
    let _ = messages.send(Message::Abort).await;
}

fn too_large(instance: String, request_id: Option<&Extension<RequestId>>) -> ApiError {
    ApiError::new(
        StatusCode::PAYLOAD_TOO_LARGE,
        "zip_too_large",
        "Folder too large",
        "The folder has too many files or is larger than the file limit of this Orbit. Download a smaller folder.",
        instance,
        request_id,
    )
}

async fn zip_folder(
    State(state): State<DriveState>,
    Path((workspace, item)): Path<(String, String)>,
    headers: Caller,
    request_id: Option<Extension<RequestId>>,
) -> Result<Response, ApiError> {
    let instance = format!("/api/v1/workspaces/{workspace}/drive/items/{item}/zip");
    let request_id = request_id.as_ref();
    let (workspace_id, actor) = scope(&state, &headers, &workspace, &instance, request_id).await?;
    let folder_id = parse_id(&item, &instance, request_id)?;
    let uploads = state
        .uploads
        .as_ref()
        .ok_or_else(|| drive_problem(DriveError::NotFound, instance.clone(), request_id))?;
    let problem = |error: DriveError| drive_problem(error, instance.clone(), request_id);

    let folder = {
        let mut conn = state
            .identity
            .database()
            .pool()
            .acquire()
            .await
            .map_err(|error| problem(error.into()))?;
        access::role_on_item(&mut conn, workspace_id, &actor, folder_id)
            .await
            .map_err(|error| problem(error.into()))?
            .ok_or_else(|| problem(DriveError::NotFound))?;
        item_row(&mut conn, workspace_id, folder_id)
            .await
            .map_err(&problem)?
            .ok_or_else(|| problem(DriveError::NotFound))?
    };
    if folder.kind != "folder" {
        return Err(problem(DriveError::Unprocessable("item_not_folder")));
    }
    let (entries, total, over) = zip_entries(&state, workspace_id, &actor, folder_id)
        .await
        .map_err(|error| problem(error.into()))?;
    let limit = uploads.max_file_bytes().await.map_err(&problem)?;
    if over || u64::try_from(total).unwrap_or(0) > limit {
        return Err(too_large(instance, request_id));
    }

    let Ok(permit) = std::sync::Arc::clone(&ZIP_STREAMS).try_acquire_owned() else {
        let mut busy = ApiError::new(
            StatusCode::SERVICE_UNAVAILABLE,
            "zip_busy",
            "Too many downloads",
            "This server is building other folder downloads. Try again shortly.",
            instance,
            request_id,
        )
        .into_response();
        busy.headers_mut()
            .insert(RETRY_AFTER, HeaderValue::from_static("5"));
        return Ok(busy);
    };
    let (message_tx, message_rx) = mpsc::channel(4);
    let (output_tx, output_rx) = mpsc::channel(4);
    let writer_output = output_tx.clone();
    tokio::task::spawn_blocking(move || {
        if let Err(error) = write_zip(message_rx, ChannelWriter(writer_output.clone()))
            && error.kind() != io::ErrorKind::BrokenPipe
        {
            tracing::warn!(%error, "a Drive ZIP could not be written");
            let _ = writer_output.blocking_send(Err(error));
        }
    });
    tokio::spawn(feed_zip(
        uploads.uploads.clone(),
        entries,
        message_tx,
        output_tx,
        permit,
    ));

    let mut response = Response::new(Body::from_stream(ReceiverStream::new(output_rx)));
    let headers = response.headers_mut();
    headers.insert(CONTENT_TYPE, HeaderValue::from_static("application/zip"));
    if let Some(value) = disposition("attachment", &format!("{}.zip", entry_name(&folder.name))) {
        headers.insert(CONTENT_DISPOSITION, value);
    }
    headers.insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    headers.insert(
        axum::http::header::CONTENT_SECURITY_POLICY,
        HeaderValue::from_static(DOWNLOAD_CSP),
    );
    headers.insert(
        "x-content-type-options",
        HeaderValue::from_static("nosniff"),
    );
    Ok(response)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn range(value: &str, size: u64) -> RangeOutcome {
        evaluate_range(Some(value), size)
    }

    #[test]
    fn range_forms() {
        assert_eq!(evaluate_range(None, 10), RangeOutcome::Full);
        assert_eq!(
            range("bytes=0-3", 10),
            RangeOutcome::Partial { start: 0, end: 3 }
        );
        assert_eq!(
            range("bytes=4-", 10),
            RangeOutcome::Partial { start: 4, end: 9 }
        );
        assert_eq!(
            range("bytes=-3", 10),
            RangeOutcome::Partial { start: 7, end: 9 }
        );
        assert_eq!(
            range("bytes=-30", 10),
            RangeOutcome::Partial { start: 0, end: 9 }
        );
        assert_eq!(
            range("bytes=8-99", 10),
            RangeOutcome::Partial { start: 8, end: 9 }
        );
        assert_eq!(
            range("BYTES=1-2", 10),
            RangeOutcome::Partial { start: 1, end: 2 }
        );
        for bad in ["bytes=10-", "bytes=20-30", "bytes=5-2", "bytes=-0"] {
            assert_eq!(range(bad, 10), RangeOutcome::Unsatisfiable, "{bad}");
        }
        for ignored in [
            "bytes=0-1,4-5",
            "items=0-1",
            "bytes=x-1",
            "bytes=",
            "bytes=-",
            "bytes=+1-2",
        ] {
            assert_eq!(range(ignored, 10), RangeOutcome::Full, "{ignored}");
        }
    }

    #[test]
    fn a_range_of_an_empty_file_is_unsatisfiable() {
        for value in ["bytes=0-", "bytes=0-0", "bytes=-1"] {
            assert_eq!(range(value, 0), RangeOutcome::Unsatisfiable, "{value}");
        }
    }

    #[test]
    fn media_types_are_one_lowercase_essence() {
        assert_eq!(normalize_media_type("TEXT/HTML"), "text/html");
        assert_eq!(
            normalize_media_type("text/plain; charset=utf-8"),
            "text/plain"
        );
        for bad in [
            "text/plain, text/html",
            "video/mp4,text/html",
            "text",
            "a/b/c",
            "",
            "/x",
            "x/",
            "te xt/plain",
        ] {
            assert_eq!(
                normalize_media_type(bad),
                "application/octet-stream",
                "{bad}"
            );
        }
    }

    #[test]
    fn entry_names_are_one_safe_segment() {
        assert_eq!(entry_name("a/b\\c"), "a_b_c");
        assert_eq!(entry_name(".."), "_");
        assert_eq!(entry_name("."), "_");
        assert_eq!(entry_name("x\u{7}y"), "x_y");
        assert_eq!(entry_name("report.pdf"), "report.pdf");
    }
}
