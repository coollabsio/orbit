use std::time::Duration;

use axum::http::header::{CONTENT_LENGTH, CONTENT_TYPE, UPGRADE};
use axum::http::{Method, Request};

/// Conservative request limits applied before application handlers run.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct HttpLimits {
    /// The largest `multipart/form-data` body: file uploads. The upload routes check their own
    /// limits too.
    pub max_body_bytes: usize,
    /// One upload route that may go above `max_body_bytes` (a whole-workspace archive import).
    pub large_upload: Option<LargeUpload>,
    /// Raw resumable-upload chunks (tus `PATCH`) may go above `max_other_body_bytes`.
    pub raw_upload: Option<RawUpload>,
    /// The largest body of any other request (JSON, forms, webhooks). `max_body_bytes` caps it too.
    pub max_other_body_bytes: usize,
    pub max_uri_bytes: usize,
    pub max_header_count: usize,
    pub max_header_bytes: usize,
    /// How long a normal request may take until its response starts; see [`HttpLimits::request_timeout`].
    pub request_timeout: Option<Duration>,
}

/// A multipart request whose path ends with `path_suffix` may send up to `max_bytes`.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct LargeUpload {
    pub path_suffix: &'static str,
    pub max_bytes: usize,
}

/// A request to a path containing `path_marker` with a raw `application/offset+octet-stream`
/// body (a tus chunk) may send up to `max_bytes` and has no request timeout.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct RawUpload {
    pub path_marker: &'static str,
    pub max_bytes: usize,
}

impl Default for HttpLimits {
    fn default() -> Self {
        Self {
            max_body_bytes: 1024 * 1024,
            large_upload: None,
            raw_upload: None,
            // Axum's default for its JSON and form extractors.
            max_other_body_bytes: 2 * 1024 * 1024,
            max_uri_bytes: 8 * 1024,
            max_header_count: 100,
            max_header_bytes: 32 * 1024,
            request_timeout: Some(Duration::from_secs(60)),
        }
    }
}

impl HttpLimits {
    /// The body limit of `request`: only uploads (multipart) may use the large one.
    pub(crate) fn body_limit<B>(&self, request: &Request<B>) -> usize {
        if let Some(raw) = self.raw_upload.filter(|_| is_raw_upload(self, request)) {
            return raw.max_bytes;
        }
        let multipart = request
            .headers()
            .get(CONTENT_TYPE)
            .and_then(|value| value.to_str().ok())
            .is_some_and(|value| {
                value
                    .trim_start()
                    .to_ascii_lowercase()
                    .starts_with("multipart/form-data")
            });
        if multipart {
            match self.large_upload {
                Some(large) if request.uri().path().ends_with(large.path_suffix) => {
                    large.max_bytes.max(self.max_body_bytes)
                }
                _ => self.max_body_bytes,
            }
        } else {
            self.max_other_body_bytes.min(self.max_body_bytes)
        }
    }

    /// The timeout of `request`. None for WebSockets, uploads, downloads (files and folder ZIPs) and exports (which can
    /// take long by design), or the admin routes (backups, storage moves, image compression).
    pub(crate) fn request_timeout<B>(&self, request: &Request<B>) -> Option<Duration> {
        let path = request.uri().path();
        let multipart = request
            .headers()
            .get(CONTENT_TYPE)
            .and_then(|value| value.to_str().ok())
            .is_some_and(|value| value.to_ascii_lowercase().starts_with("multipart/"));
        let long = request.headers().contains_key(UPGRADE)
            || request.method() == Method::CONNECT
            || multipart
            || is_raw_upload(self, request)
            || path.starts_with("/api/v1/admin/")
            || path.ends_with("/download")
            || is_drive_zip(request)
            || path.ends_with("/export");
        self.request_timeout.filter(|_| !long)
    }

    pub(crate) fn request_is_too_large<B>(&self, request: &Request<B>) -> bool {
        if request.uri().to_string().len() > self.max_uri_bytes
            || request.headers().len() > self.max_header_count
        {
            return true;
        }

        let header_bytes = request
            .headers()
            .iter()
            .fold(0usize, |total, (name, value)| {
                total.saturating_add(name.as_str().len() + value.as_bytes().len())
            });
        if header_bytes > self.max_header_bytes {
            return true;
        }

        request
            .headers()
            .get(CONTENT_LENGTH)
            .and_then(|value| value.to_str().ok())
            .and_then(|value| value.parse::<usize>().ok())
            .is_some_and(|length| length > self.body_limit(request))
    }
}

/// A tus chunk: the configured path and the raw offset content type.
/// `GET /api/v1/workspaces/{workspace}/drive/items/{item}/zip`: a folder ZIP streams for as long as it takes.
fn is_drive_zip<B>(request: &Request<B>) -> bool {
    if request.method() != Method::GET {
        return false;
    }
    let segments: Vec<&str> = request.uri().path().split('/').collect();
    matches!(
        segments.as_slice(),
        ["", "api", "v1", "workspaces", workspace, "drive", "items", item, "zip"]
            if !workspace.is_empty() && !item.is_empty()
    )
}

fn is_raw_upload<B>(limits: &HttpLimits, request: &Request<B>) -> bool {
    limits.raw_upload.is_some_and(|raw| {
        request.uri().path().contains(raw.path_marker)
            && request
                .headers()
                .get(CONTENT_TYPE)
                .and_then(|value| value.to_str().ok())
                .is_some_and(|value| {
                    value
                        .trim_start()
                        .to_ascii_lowercase()
                        .starts_with("application/offset+octet-stream")
                })
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn request(content_type: &str, length: usize) -> Request<()> {
        request_to("/api/v1/anything", content_type, length)
    }

    fn request_to(path: &str, content_type: &str, length: usize) -> Request<()> {
        Request::builder()
            .method("POST")
            .uri(path)
            .header(CONTENT_TYPE, content_type)
            .header(CONTENT_LENGTH, length)
            .body(())
            .unwrap()
    }

    #[test]
    fn long_running_and_streaming_requests_have_no_request_timeout() {
        let limits = HttpLimits::default();
        let request = |method: &str, path: &str, header: Option<(&str, &str)>| {
            let mut builder = Request::builder().method(method).uri(path);
            if let Some((name, value)) = header {
                builder = builder.header(name, value);
            }
            builder.body(()).unwrap()
        };
        for timed in [
            request("GET", "/api/v1/workspaces/w/tasks", None),
            request(
                "POST",
                "/api/v1/workspaces/w/tasks",
                Some(("content-type", "application/json")),
            ),
            // Only the Drive folder ZIP route streams without a timeout.
            request("POST", "/api/v1/workspaces/w/drive/items/i/zip", None),
            request("GET", "/api/v1/workspaces/w/anything/zip", None),
            request("GET", "/api/v1/workspaces/w/drive/items/i/x/zip", None),
        ] {
            assert!(limits.request_timeout(&timed).is_some(), "{}", timed.uri());
        }
        for excluded in [
            request(
                "GET",
                "/api/v1/workspaces/w/live",
                Some(("upgrade", "websocket")),
            ),
            request(
                "POST",
                "/api/v1/workspaces/w/chat/files",
                Some(("content-type", "multipart/form-data; boundary=x")),
            ),
            request("POST", "/api/v1/admin/backups", None),
            request("GET", "/api/v1/workspaces/w/exports/e/download", None),
            request("GET", "/api/v1/workspaces/w/drive/items/i/download", None),
            request("GET", "/api/v1/workspaces/w/drive/items/i/zip", None),
            request("GET", "/api/v1/workspaces/w/pages/p/export", None),
        ] {
            assert!(
                limits.request_timeout(&excluded).is_none(),
                "{}",
                excluded.uri()
            );
        }
    }

    #[test]
    fn only_multipart_bodies_may_use_the_upload_limit() {
        let limits = HttpLimits {
            max_body_bytes: 100 * 1024 * 1024,
            ..HttpLimits::default()
        };
        let three_mib = 3 * 1024 * 1024;
        assert!(limits.request_is_too_large(&request("application/json", three_mib)));
        assert!(!limits.request_is_too_large(&request("application/json", 1024)));
        assert!(
            !limits.request_is_too_large(&request("multipart/form-data; boundary=x", three_mib))
        );
        assert!(limits.request_is_too_large(&request(
            "multipart/form-data; boundary=x",
            101 * 1024 * 1024
        )));
    }

    #[test]
    fn only_the_large_upload_route_may_go_above_the_upload_limit() {
        let mib = 1024 * 1024;
        let limits = HttpLimits {
            max_body_bytes: 100 * mib,
            large_upload: Some(LargeUpload {
                path_suffix: "/imports/orbit/upload",
                max_bytes: 5 * 1024 * mib,
            }),
            ..HttpLimits::default()
        };
        let multipart = "multipart/form-data; boundary=x";
        let archive = "/api/v1/workspaces/w/imports/orbit/upload";
        assert!(!limits.request_is_too_large(&request_to(archive, multipart, 200 * mib)));
        assert!(limits.request_is_too_large(&request_to(archive, multipart, 5 * 1024 * mib + 1)));
        // Not multipart, or another upload route: the normal limits.
        assert!(limits.request_is_too_large(&request_to(archive, "application/json", 3 * mib)));
        assert!(limits.request_is_too_large(&request(multipart, 200 * mib)));
    }

    fn tus_limits() -> HttpLimits {
        HttpLimits {
            max_body_bytes: 100 * 1024 * 1024,
            raw_upload: Some(RawUpload {
                path_marker: "/drive/uploads/",
                max_bytes: 64 * 1024 * 1024,
            }),
            ..HttpLimits::default()
        }
    }

    const TUS_PATH: &str = "/api/v1/workspaces/x/drive/uploads/y";
    const TUS_TYPE: &str = "application/offset+octet-stream";

    #[test]
    fn tus_patch_may_use_raw_upload_limit() {
        let mib = 1024 * 1024;
        let limits = tus_limits();
        assert!(!limits.request_is_too_large(&request_to(TUS_PATH, TUS_TYPE, 40 * mib)));
        assert!(limits.request_is_too_large(&request_to(TUS_PATH, TUS_TYPE, 64 * mib + 1)));
    }

    #[test]
    fn raw_limit_needs_marker_and_content_type() {
        let mib = 1024 * 1024;
        let limits = tus_limits();
        assert!(limits.request_is_too_large(&request_to(
            "/api/v1/workspaces/x/other/y",
            TUS_TYPE,
            40 * mib
        )));
        assert!(limits.request_is_too_large(&request_to(TUS_PATH, "application/json", 40 * mib)));
    }

    #[test]
    fn tus_patch_has_no_request_timeout() {
        let limits = tus_limits();
        assert!(
            limits
                .request_timeout(&request_to(TUS_PATH, TUS_TYPE, 10))
                .is_none()
        );
        assert!(
            limits
                .request_timeout(&request_to(TUS_PATH, "application/json", 10))
                .is_some()
        );
        assert!(
            limits
                .request_timeout(&request_to("/api/v1/workspaces/x/other/y", TUS_TYPE, 10))
                .is_some()
        );
    }
}
