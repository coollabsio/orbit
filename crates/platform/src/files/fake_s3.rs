//! An in-memory S3 server for tests: path-style URLs and only the requests Orbit sends. It checks that requests
//! are signed, not the signature itself (the signer has its own test against AWS's example).

use std::collections::BTreeMap;
use std::sync::{Arc, Mutex};

use axum::Router;
use axum::body::Bytes;
use axum::extract::{Request, State};
use axum::http::{HeaderMap, Method, StatusCode, header};
use axum::response::{IntoResponse, Response};
use chrono::Utc;

use super::S3Config;

/// Starts the server on a free local port and returns a bucket configuration for it (access key `key`).
pub async fn start_fake_s3() -> S3Config {
    start_fake_s3_with_stats().await.0
}

/// What the fake saw, for tests that check how a client talked to it.
#[derive(Clone)]
pub struct FakeS3Stats(Store);

impl FakeS3Stats {
    /// Every UploadPartCopy so far as (destination key, first byte, last byte inclusive), in arrival order.
    #[must_use]
    pub fn part_copies(&self) -> Vec<(String, u64, u64)> {
        self.0
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .part_copies
            .clone()
    }

    /// Every UploadPart (not a copy) so far as (destination key, part number, byte count), in arrival order.
    #[must_use]
    pub fn part_uploads(&self) -> Vec<(String, u32, usize)> {
        self.0
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .part_uploads
            .clone()
    }

    /// Every CopyObject from another key so far as (source key, destination key), in arrival order.
    #[must_use]
    pub fn object_copies(&self) -> Vec<(String, String)> {
        self.0
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .object_copies
            .clone()
    }

    /// CopyObject requests onto the same key (`touch`) so far.
    #[must_use]
    pub fn self_copies(&self) -> usize {
        self.0
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .self_copies
    }

    /// Multipart uploads that were completed.
    #[must_use]
    pub fn completed_uploads(&self) -> usize {
        self.0
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .completed_uploads
    }

    /// Multipart uploads that were started and neither completed nor aborted.
    #[must_use]
    pub fn uploads_in_flight(&self) -> usize {
        self.0
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .uploads
            .len()
    }
}

/// [`start_fake_s3`] and a handle on the requests the server saw.
pub async fn start_fake_s3_with_stats() -> (S3Config, FakeS3Stats) {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
        .await
        .expect("bind fake S3");
    let address = listener.local_addr().expect("fake S3 address");
    let store = Store::default();
    let router = Router::new().fallback(fake_s3).with_state(store.clone());
    tokio::spawn(async move { axum::serve(listener, router).await });
    let config = S3Config {
        endpoint: format!("http://{address}"),
        region: "us-east-1".to_owned(),
        bucket: "orbit".to_owned(),
        prefix: String::new(),
        access_key_id: "key".to_owned(),
        secret_access_key: "secret".to_owned(),
        path_style: true,
    };
    (config, FakeS3Stats(store))
}

type Store = Arc<Mutex<Data>>;

#[derive(Default)]
struct Data {
    objects: BTreeMap<String, (Vec<u8>, chrono::DateTime<Utc>)>,
    uploads: BTreeMap<String, Upload>,
    next_upload: u64,
    part_copies: Vec<(String, u64, u64)>,
    part_uploads: Vec<(String, u32, usize)>,
    completed_uploads: usize,
    object_copies: Vec<(String, String)>,
    self_copies: usize,
}

/// A multipart upload in progress: its target key and the parts uploaded so far, by part number (bytes, ETag).
struct Upload {
    key: String,
    parts: BTreeMap<u32, (Vec<u8>, String)>,
}

fn query_value(query: &str, name: &str) -> Option<String> {
    query.split('&').find_map(|pair| {
        let (key, value) = pair.split_once('=').unwrap_or((pair, ""));
        (key == name).then(|| percent_decode(value))
    })
}

fn percent_decode(value: &str) -> String {
    let bytes = value.as_bytes();
    let mut decoded = Vec::with_capacity(bytes.len());
    let mut index = 0;
    while index < bytes.len() {
        let hex = bytes
            .get(index + 1..index + 3)
            .and_then(|hex| std::str::from_utf8(hex).ok())
            .and_then(|hex| u8::from_str_radix(hex, 16).ok());
        match (bytes[index], hex) {
            (b'%', Some(byte)) => {
                decoded.push(byte);
                index += 3;
            }
            (byte, _) => {
                decoded.push(byte);
                index += 1;
            }
        }
    }
    String::from_utf8_lossy(&decoded).into_owned()
}

fn etag(bytes: &[u8]) -> String {
    use sha2::{Digest, Sha256};
    let digest = Sha256::digest(bytes);
    format!(
        "\"{}\"",
        digest
            .iter()
            .take(16)
            .map(|byte| format!("{byte:02x}"))
            .collect::<String>()
    )
}

fn no_such_upload() -> Response {
    (
        StatusCode::NOT_FOUND,
        "<Error><Code>NoSuchUpload</Code><Message>missing</Message></Error>",
    )
        .into_response()
}

/// `bytes=a-b` as an inclusive range.
fn parse_range(value: &str) -> Option<(usize, usize)> {
    let (start, end) = value.strip_prefix("bytes=")?.split_once('-')?;
    Some((start.parse().ok()?, end.parse().ok()?))
}

async fn fake_s3(State(store): State<Store>, request: Request) -> Response {
    let method = request.method().clone();
    let headers = request.headers().clone();
    let path = request.uri().path().to_owned();
    let query = request.uri().query().unwrap_or_default().to_owned();
    let body = axum::body::to_bytes(request.into_body(), usize::MAX)
        .await
        .unwrap_or_default();
    if !headers
        .get(header::AUTHORIZATION)
        .and_then(|value| value.to_str().ok())
        .is_some_and(|value| value.starts_with("AWS4-HMAC-SHA256 Credential=key/"))
    {
        return StatusCode::FORBIDDEN.into_response();
    }
    let key = path
        .trim_start_matches('/')
        .split_once('/')
        .map(|(_, key)| key.to_owned())
        .unwrap_or_default();
    let mut data = store
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner);
    let data = &mut *data;
    let objects = &mut data.objects;
    let uploads = &mut data.uploads;
    let upload_id = query_value(&query, "uploadId");
    match method {
        Method::POST if query.split('&').any(|pair| pair.starts_with("uploads")) => {
            data.next_upload += 1;
            let id = format!("upload-{}", data.next_upload);
            uploads.insert(
                id.clone(),
                Upload {
                    key,
                    parts: BTreeMap::new(),
                },
            );
            format!("<InitiateMultipartUploadResult><UploadId>{id}</UploadId></InitiateMultipartUploadResult>")
                .into_response()
        }
        Method::POST => {
            let Some(upload_id) = upload_id else {
                return no_such_upload();
            };
            let Some(upload) = uploads.get(&upload_id) else {
                return no_such_upload();
            };
            let body = String::from_utf8_lossy(&body);
            let mut assembled = Vec::new();
            let mut last = 0;
            for part in body.split("<Part>").skip(1) {
                let number = part
                    .split_once("<PartNumber>")
                    .and_then(|(_, rest)| rest.split_once("</PartNumber>"))
                    .and_then(|(number, _)| number.parse::<u32>().ok());
                let wanted = part
                    .split_once("<ETag>")
                    .and_then(|(_, rest)| rest.split_once("</ETag>"))
                    .map(|(etag, _)| etag.replace("&quot;", "\""));
                let stored = number.and_then(|number| upload.parts.get(&number));
                match (number, wanted, stored) {
                    (Some(number), Some(wanted), Some((bytes, etag)))
                        if number > last && *etag == wanted =>
                    {
                        last = number;
                        assembled.extend_from_slice(bytes);
                    }
                    _ => {
                        return (
                            StatusCode::BAD_REQUEST,
                            "<Error><Code>InvalidPart</Code><Message>bad part list</Message></Error>",
                        )
                            .into_response();
                    }
                }
            }
            // Like S3, a rejected part list leaves the upload open.
            let key = upload.key.clone();
            uploads.remove(&upload_id);
            objects.insert(key, (assembled, Utc::now()));
            data.completed_uploads += 1;
            "<CompleteMultipartUploadResult/>".into_response()
        }
        Method::PUT if query.contains("partNumber=") => {
            let Some(upload) = upload_id.and_then(|id| uploads.get_mut(&id)) else {
                return no_such_upload();
            };
            let Some(number) = query_value(&query, "partNumber").and_then(|n| n.parse().ok())
            else {
                return StatusCode::BAD_REQUEST.into_response();
            };
            if let Some(source) = headers
                .get("x-amz-copy-source")
                .and_then(|value| value.to_str().ok())
            {
                let source = percent_decode(source);
                let source = source
                    .trim_start_matches('/')
                    .split_once('/')
                    .map_or("", |(_, key)| key);
                let range = headers
                    .get("x-amz-copy-source-range")
                    .and_then(|value| value.to_str().ok())
                    .and_then(parse_range);
                if let Some((start, end)) = range {
                    data.part_copies
                        .push((upload.key.clone(), start as u64, end as u64));
                }
                let slice = objects.get(source).and_then(|(bytes, _)| match range {
                    Some((start, end)) => bytes.get(start..=end),
                    None => Some(bytes.as_slice()),
                });
                let Some(slice) = slice else {
                    return no_such_key();
                };
                let etag = etag(slice);
                upload.parts.insert(number, (slice.to_vec(), etag.clone()));
                return format!("<CopyPartResult><ETag>{etag}</ETag></CopyPartResult>")
                    .into_response();
            }
            let etag = etag(&body);
            data.part_uploads
                .push((upload.key.clone(), number, body.len()));
            upload.parts.insert(number, (body.to_vec(), etag.clone()));
            let mut response = StatusCode::OK.into_response();
            response
                .headers_mut()
                .insert(header::ETAG, etag.parse().expect("valid header"));
            response
        }
        Method::DELETE if upload_id.is_some() => {
            match upload_id.and_then(|id| uploads.remove(&id)) {
                Some(_) => StatusCode::NO_CONTENT.into_response(),
                None => no_such_upload(),
            }
        }
        Method::GET if headers.contains_key(header::RANGE) && !query.contains("list-type=2") => {
            let range = headers
                .get(header::RANGE)
                .and_then(|value| value.to_str().ok())
                .and_then(parse_range);
            match (objects.get(&key), range) {
                (None, _) => no_such_key(),
                (Some((bytes, _)), Some((start, end))) if start < bytes.len() => {
                    let end = end.min(bytes.len() - 1);
                    let mut response = (
                        StatusCode::PARTIAL_CONTENT,
                        Bytes::from(bytes[start..=end].to_vec()),
                    )
                        .into_response();
                    response.headers_mut().insert(
                        header::CONTENT_RANGE,
                        format!("bytes {start}-{end}/{}", bytes.len())
                            .parse()
                            .expect("valid header"),
                    );
                    response
                }
                _ => StatusCode::RANGE_NOT_SATISFIABLE.into_response(),
            }
        }
        Method::GET if query.contains("list-type=2") => {
            let prefix = query
                .split('&')
                .find_map(|pair| pair.strip_prefix("prefix="))
                .map(|value| value.replace("%2F", "/"))
                .unwrap_or_default();
            let contents: String = objects
                .iter()
                .filter(|(name, _)| name.starts_with(&prefix))
                .map(|(name, (bytes, modified))| {
                    format!(
                        "<Contents><Key>{name}</Key><LastModified>{}</LastModified><Size>{}</Size></Contents>",
                        modified.to_rfc3339_opts(chrono::SecondsFormat::Millis, true),
                        bytes.len()
                    )
                })
                .collect();
            format!(
                "<ListBucketResult><IsTruncated>false</IsTruncated>{contents}</ListBucketResult>"
            )
            .into_response()
        }
        Method::PUT if headers.contains_key("x-amz-copy-source") => {
            let source = headers
                .get("x-amz-copy-source")
                .and_then(|value| value.to_str().ok())
                .map(percent_decode)
                .unwrap_or_default();
            let source = source
                .trim_start_matches('/')
                .split_once('/')
                .map_or(String::new(), |(_, key)| key.to_owned());
            let Some((bytes, _)) = objects.get(&source) else {
                return no_such_key();
            };
            // A copy onto itself only refreshes the modified time.
            let bytes = bytes.clone();
            if source == key {
                data.self_copies += 1;
            } else {
                data.object_copies.push((source, key.clone()));
            }
            objects.insert(key, (bytes, Utc::now()));
            "<CopyObjectResult/>".into_response()
        }
        Method::PUT => {
            objects.insert(key, (body.to_vec(), Utc::now()));
            StatusCode::OK.into_response()
        }
        Method::GET | Method::HEAD => match objects.get(&key) {
            Some((bytes, modified)) => {
                let mut headers = HeaderMap::new();
                headers.insert(
                    header::LAST_MODIFIED,
                    modified.to_rfc2822().parse().expect("valid header"),
                );
                (headers, Bytes::from(bytes.clone())).into_response()
            }
            None => no_such_key(),
        },
        Method::DELETE => {
            objects.remove(&key);
            StatusCode::NO_CONTENT.into_response()
        }
        _ => StatusCode::METHOD_NOT_ALLOWED.into_response(),
    }
}

fn no_such_key() -> Response {
    (
        StatusCode::NOT_FOUND,
        "<Error><Code>NoSuchKey</Code><Message>missing</Message></Error>",
    )
        .into_response()
}
