use std::future::Ready;
use std::io;
use std::net::{Ipv4Addr, SocketAddr};
use std::str::FromStr;
use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::task::{Context, Poll, Waker};

use axum::body::{Body, to_bytes};
use axum::extract::ConnectInfo;
use axum::http::header::{CONTENT_LENGTH, CONTENT_SECURITY_POLICY, CONTENT_TYPE};
use axum::http::{HeaderMap, HeaderValue, Request, StatusCode};
use axum::routing::{get, post};
use axum::response::IntoResponse;
use axum::{Extension, Json, Router};
use ipnet::IpNet;
use orbit_platform::{
    ClientIp, CspFrameSources, HealthCheck, HealthRegistry, HttpLimits, HttpPlatformLayer, Id, OriginPolicy,
    RateLimitConfig, RequestId, RequestTransport,
};
use serde_json::Value;
use tower::{Layer, Service, ServiceExt, service_fn};

#[derive(Clone)]
struct PendingService;

impl Service<Request<Body>> for PendingService {
    type Response = axum::response::Response;
    type Error = io::Error;
    type Future = Ready<Result<Self::Response, Self::Error>>;

    fn poll_ready(&mut self, _context: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
        Poll::Pending
    }

    fn call(&mut self, _request: Request<Body>) -> Self::Future {
        panic!("a pending service must not be called")
    }
}

#[derive(Clone)]
struct ReadinessErrorService;

impl Service<Request<Body>> for ReadinessErrorService {
    type Response = axum::response::Response;
    type Error = io::Error;
    type Future = Ready<Result<Self::Response, Self::Error>>;

    fn poll_ready(&mut self, _context: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
        Poll::Ready(Err(io::Error::other("database password=hunter2")))
    }

    fn call(&mut self, _request: Request<Body>) -> Self::Future {
        panic!("a service with failed readiness must not be called")
    }
}

fn test_app(policy: OriginPolicy) -> Router {
    Router::new()
        .route(
            "/probe",
            get(
                |Extension(request_id): Extension<RequestId>,
                 Extension(ip): Extension<ClientIp>| async move {
                    format!("{request_id}|{}", ip.0)
                },
            )
            .post(|| async { StatusCode::NO_CONTENT }),
        )
        .route(
            "/failure",
            get(|| async {
                (
                    StatusCode::INTERNAL_SERVER_ERROR,
                    "database password=hunter2",
                )
            }),
        )
        .route(
            "/unavailable",
            get(|| async { StatusCode::SERVICE_UNAVAILABLE }),
        )
        .route(
            "/forwarding-view",
            get(
                |headers: HeaderMap,
                 Extension(request_id): Extension<RequestId>,
                 Extension(ip): Extension<ClientIp>,
                 Extension(transport): Extension<RequestTransport>| async move {
                    Json(serde_json::json!({
                        "request_id": request_id.as_str(),
                        "client_ip": ip.0.to_string(),
                        "secure": transport.is_secure(),
                        "has_request_id_header": headers.contains_key("x-request-id"),
                        "has_forwarded_for_header": headers.contains_key("x-forwarded-for"),
                        "has_forwarded_proto_header": headers.contains_key("x-forwarded-proto"),
                    }))
                },
            ),
        )
        .layer(HttpPlatformLayer::new(policy))
}

fn request(method: &str, uri: &str) -> Request<Body> {
    Request::builder()
        .method(method)
        .uri(uri)
        .body(Body::empty())
        .unwrap()
}

async fn body_json(response: axum::response::Response) -> Value {
    let bytes = to_bytes(response.into_body(), 64 * 1024).await.unwrap();
    serde_json::from_slice(&bytes).unwrap()
}

#[tokio::test]
async fn unsafe_requests_reject_foreign_and_missing_origins_as_problem_details() {
    let app = test_app(OriginPolicy::new("https://orbit.test"));

    for origin in [Some("https://evil.test"), None] {
        let mut request = request("POST", "/probe");
        if let Some(origin) = origin {
            request
                .headers_mut()
                .insert("origin", HeaderValue::from_static(origin));
        } else {
            request
                .headers_mut()
                .insert("cookie", HeaderValue::from_static("session=browser"));
        }

        let response = app.clone().oneshot(request).await.unwrap();
        assert_eq!(response.status(), StatusCode::FORBIDDEN);
        assert_eq!(response.headers()[CONTENT_TYPE], "application/problem+json");
        let problem = body_json(response).await;
        assert_eq!(problem["code"], "origin_forbidden");
        assert!(
            problem["request_id"]
                .as_str()
                .is_some_and(|id| !id.is_empty())
        );
    }
}

#[tokio::test]
async fn every_unsafe_request_requires_an_origin() {
    let app = test_app(OriginPolicy::new("https://orbit.test"));

    let response = app.oneshot(request("POST", "/probe")).await.unwrap();

    assert_eq!(response.status(), StatusCode::FORBIDDEN);
}

#[tokio::test]
async fn mcp_origin_exception_is_exact_and_still_rejects_foreign_origins() {
    let app = Router::new()
        .route("/mcp", post(|| async { StatusCode::NO_CONTENT }))
        .route("/mcp/other", post(|| async { StatusCode::NO_CONTENT }))
        .layer(HttpPlatformLayer::new(OriginPolicy::new(
            "https://orbit.test",
        )));
    let response = app.clone().oneshot(request("POST", "/mcp")).await.unwrap();
    assert_eq!(response.status(), StatusCode::NO_CONTENT);
    let response = app
        .clone()
        .oneshot(request("POST", "/mcp/other"))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::FORBIDDEN);
    let mut req = request("POST", "/mcp");
    req.headers_mut()
        .insert("origin", HeaderValue::from_static("https://evil.test"));
    let response = app.oneshot(req).await.unwrap();
    assert_eq!(response.status(), StatusCode::FORBIDDEN);
}

#[tokio::test]
async fn same_origin_unsafe_request_reaches_the_handler() {
    let app = test_app(OriginPolicy::new("https://orbit.test"));
    let mut request = request("POST", "/probe");
    request
        .headers_mut()
        .insert("origin", HeaderValue::from_static("https://orbit.test"));

    let response = app.oneshot(request).await.unwrap();

    assert_eq!(response.status(), StatusCode::NO_CONTENT);
}

#[tokio::test]
async fn development_policy_accepts_any_valid_http_or_https_origin() {
    let app = test_app(OriginPolicy::new("http://127.0.0.1:8888").allow_any_http_origin());

    for origin in [
        "http://localhost:18888",
        "https://jean-server.tail661ee3.ts.net:8888",
    ] {
        let response = app
            .clone()
            .oneshot(
                Request::post("/probe")
                    .header("origin", origin)
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();

        assert_eq!(response.status(), StatusCode::NO_CONTENT, "{origin}");
    }
}

#[tokio::test]
async fn development_policy_rejects_missing_malformed_and_non_http_origins() {
    let app = test_app(OriginPolicy::new("http://127.0.0.1:8888").allow_any_http_origin());

    for origin in [
        None,
        Some("not-an-origin"),
        Some("ftp://localhost:18888"),
        Some("http://:18888"),
        Some("http://localhost:notaport"),
        Some("http://localhost:65536"),
        Some("http://127.0.0.1:8888////"),
    ] {
        let mut request = Request::post("/probe").body(Body::empty()).unwrap();
        if let Some(origin) = origin {
            request
                .headers_mut()
                .insert("origin", HeaderValue::from_str(origin).unwrap());
        }
        let response = app.clone().oneshot(request).await.unwrap();

        assert_eq!(response.status(), StatusCode::FORBIDDEN, "{origin:?}");
    }
}

#[tokio::test]
async fn production_policy_still_requires_the_configured_exact_origin() {
    let app = test_app(OriginPolicy::new("https://orbit.example"));

    for origin in [
        "https://other.example",
        "https://orbit.example/",
        "https://orbit.example////",
    ] {
        let response = app
            .clone()
            .oneshot(
                Request::post("/probe")
                    .header("origin", origin)
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::FORBIDDEN, "{origin}");
    }

    let exact = app
        .oneshot(
            Request::post("/probe")
                .header("origin", "https://orbit.example")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(exact.status(), StatusCode::NO_CONTENT);
}

#[tokio::test]
async fn unsafe_request_rejects_ambiguous_multiple_origin_headers() {
    let app = test_app(OriginPolicy::new("https://orbit.test"));
    let mut request = request("POST", "/probe");
    request
        .headers_mut()
        .append("origin", HeaderValue::from_static("https://orbit.test"));
    request
        .headers_mut()
        .append("origin", HeaderValue::from_static("https://evil.test"));

    let response = app.oneshot(request).await.unwrap();

    assert_eq!(response.status(), StatusCode::FORBIDDEN);
}

#[tokio::test]
async fn untrusted_forwarded_headers_are_ignored_and_a_uuid_v7_request_id_is_generated() {
    let policy =
        OriginPolicy::new("https://orbit.test").trust_proxy(IpNet::from_str("10.0.0.0/8").unwrap());
    let app = test_app(policy);
    let mut request = request("GET", "/forwarding-view");
    request
        .extensions_mut()
        .insert(ConnectInfo(SocketAddr::from((
            Ipv4Addr::new(192, 0, 2, 10),
            4123,
        ))));
    request
        .headers_mut()
        .insert("x-request-id", HeaderValue::from_static("upstream-id"));
    request
        .headers_mut()
        .insert("x-forwarded-for", HeaderValue::from_static("203.0.113.9"));
    request
        .headers_mut()
        .insert("x-forwarded-proto", HeaderValue::from_static("https"));

    let response = app.oneshot(request).await.unwrap();
    let response_id = response.headers()["x-request-id"]
        .to_str()
        .unwrap()
        .to_owned();
    assert_ne!(response_id, "upstream-id");
    assert!(Id::from_str(&response_id).is_ok());
    assert!(
        response
            .headers()
            .get("strict-transport-security")
            .is_none()
    );
    let body = body_json(response).await;
    assert_eq!(body["request_id"], response_id);
    assert_eq!(body["client_ip"], "192.0.2.10");
    assert_eq!(body["secure"], false);
    assert_eq!(body["has_request_id_header"], false);
    assert_eq!(body["has_forwarded_for_header"], false);
    assert_eq!(body["has_forwarded_proto_header"], false);
}

#[tokio::test]
async fn trusted_proxy_headers_are_validated_and_used() {
    let policy =
        OriginPolicy::new("https://orbit.test").trust_proxy(IpNet::from_str("10.0.0.0/8").unwrap());
    let app = test_app(policy);
    let mut request = request("GET", "/forwarding-view");
    request
        .extensions_mut()
        .insert(ConnectInfo(SocketAddr::from((
            Ipv4Addr::new(10, 1, 2, 3),
            4123,
        ))));
    request
        .headers_mut()
        .insert("x-request-id", HeaderValue::from_static("edge-request-123"));
    request
        .headers_mut()
        .insert("x-forwarded-for", HeaderValue::from_static("203.0.113.9"));
    request
        .headers_mut()
        .insert("x-forwarded-proto", HeaderValue::from_static("https"));

    let response = app.oneshot(request).await.unwrap();

    assert_eq!(response.headers()["x-request-id"], "edge-request-123");
    assert!(response.headers().contains_key("strict-transport-security"));
    let body = body_json(response).await;
    assert_eq!(body["request_id"], "edge-request-123");
    assert_eq!(body["client_ip"], "203.0.113.9");
    assert_eq!(body["secure"], true);
    assert_eq!(body["has_request_id_header"], false);
    assert_eq!(body["has_forwarded_for_header"], false);
    assert_eq!(body["has_forwarded_proto_header"], false);
}

#[tokio::test]
async fn trusted_proxy_replaces_an_unusable_client_request_id() {
    let policy =
        OriginPolicy::new("https://orbit.test").trust_proxy(IpNet::from_str("10.0.0.0/8").unwrap());
    let app = test_app(policy);
    let send = |values: &'static [&'static str]| {
        let mut request = request("GET", "/forwarding-view");
        request
            .extensions_mut()
            .insert(ConnectInfo(SocketAddr::from((
                Ipv4Addr::new(10, 1, 2, 3),
                4123,
            ))));
        for value in values {
            request
                .headers_mut()
                .append("x-request-id", HeaderValue::from_static(value));
        }
        app.clone().oneshot(request)
    };

    // ChatGPT's MCP client sends IDs with a slash suffix (issue #52).
    let response = send(&["69bbe4ed-800c-4d1c-93fd-59cb80a7ccdf/tvke"])
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(
        body_json(response).await["request_id"],
        "69bbe4ed-800c-4d1c-93fd-59cb80a7ccdf/tvke"
    );

    for values in [&["bad id with spaces"][..], &["a", "b"][..]] {
        let response = send(values).await.unwrap();
        assert_eq!(response.status(), StatusCode::OK);
        let generated = response.headers()["x-request-id"]
            .to_str()
            .unwrap()
            .to_owned();
        assert!(
            generated.parse::<orbit_platform::Id>().is_ok(),
            "{generated}"
        );
        assert_eq!(body_json(response).await["request_id"], generated.as_str());
    }
}

#[tokio::test]
async fn trusted_proxy_rejects_ambiguous_forwarded_headers() {
    let policy =
        OriginPolicy::new("https://orbit.test").trust_proxy(IpNet::from_str("10.0.0.0/8").unwrap());
    let app = test_app(policy);
    let mut request = request("GET", "/probe");
    request
        .extensions_mut()
        .insert(ConnectInfo(SocketAddr::from((
            Ipv4Addr::new(10, 1, 2, 3),
            4123,
        ))));
    request
        .headers_mut()
        .append("x-forwarded-proto", HeaderValue::from_static("https"));
    request
        .headers_mut()
        .append("x-forwarded-proto", HeaderValue::from_static("http"));

    let response = app.oneshot(request).await.unwrap();

    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    assert_eq!(body_json(response).await["code"], "invalid_proxy_headers");
}

#[tokio::test]
async fn trusted_proxy_accepts_equivalent_https_and_wss_forwarded_proto_values() {
    let policy =
        OriginPolicy::new("https://orbit.test").trust_proxy(IpNet::from_str("10.0.0.0/8").unwrap());
    let app = test_app(policy);
    let mut request = request("GET", "/forwarding-view");
    request
        .extensions_mut()
        .insert(ConnectInfo(SocketAddr::from((
            Ipv4Addr::new(10, 1, 2, 3),
            4123,
        ))));
    request
        .headers_mut()
        .append("x-forwarded-proto", HeaderValue::from_static("https"));
    request
        .headers_mut()
        .append("x-forwarded-proto", HeaderValue::from_static("wss"));

    let response = app.oneshot(request).await.unwrap();

    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(body_json(response).await["secure"], true);
}

#[tokio::test]
async fn trusted_proxy_accepts_forwarded_for_split_across_header_lines() {
    let policy =
        OriginPolicy::new("https://orbit.test").trust_proxy(IpNet::from_str("10.0.0.0/8").unwrap());
    let app = test_app(policy);
    let mut request = request("GET", "/forwarding-view");
    request
        .extensions_mut()
        .insert(ConnectInfo(SocketAddr::from((
            Ipv4Addr::new(10, 1, 2, 3),
            4123,
        ))));
    request
        .headers_mut()
        .append("x-forwarded-for", HeaderValue::from_static("203.0.113.9"));
    request
        .headers_mut()
        .append("x-forwarded-for", HeaderValue::from_static("10.2.3.4"));
    request
        .headers_mut()
        .append("x-request-id", HeaderValue::from_static("edge-request-123"));
    request
        .headers_mut()
        .append("x-request-id", HeaderValue::from_static("edge-request-123"));

    let response = app.oneshot(request).await.unwrap();

    assert_eq!(response.status(), StatusCode::OK);
    let body = body_json(response).await;
    assert_eq!(body["client_ip"], "203.0.113.9");
    assert_eq!(body["request_id"], "edge-request-123");
}

#[tokio::test]
async fn forwarded_chain_cannot_spoof_an_address_before_the_nearest_untrusted_hop() {
    let policy =
        OriginPolicy::new("https://orbit.test").trust_proxy(IpNet::from_str("10.0.0.0/8").unwrap());
    let app = test_app(policy);
    let mut request = request("GET", "/probe");
    request
        .extensions_mut()
        .insert(ConnectInfo(SocketAddr::from((
            Ipv4Addr::new(10, 1, 2, 3),
            4123,
        ))));
    request.headers_mut().insert(
        "x-forwarded-for",
        HeaderValue::from_static("192.0.2.66, 203.0.113.9, 10.2.3.4"),
    );

    let response = app.oneshot(request).await.unwrap();
    let body = to_bytes(response.into_body(), 1024).await.unwrap();

    assert!(
        String::from_utf8(body.to_vec())
            .unwrap()
            .ends_with("|203.0.113.9")
    );
}

#[tokio::test]
async fn security_headers_are_added_to_every_response() {
    let app = test_app(OriginPolicy::new("https://orbit.test"));

    let response = app.oneshot(request("GET", "/probe")).await.unwrap();

    let csp = response.headers()[CONTENT_SECURITY_POLICY]
        .to_str()
        .unwrap();
    assert!(csp.contains("default-src 'self'"));
    assert!(csp.contains("frame-ancestors 'none'"));
    assert!(csp.contains("form-action 'self' https://github.com"));
    assert_eq!(response.headers()["x-content-type-options"], "nosniff");
    assert_eq!(
        response.headers()["referrer-policy"],
        "strict-origin-when-cross-origin"
    );
    assert!(response.headers().contains_key("permissions-policy"));
}

#[tokio::test]
async fn internal_errors_are_replaced_with_safe_problem_details_and_the_request_id() {
    let app = test_app(OriginPolicy::new("https://orbit.test"));

    let response = app.oneshot(request("GET", "/failure")).await.unwrap();

    assert_eq!(response.status(), StatusCode::INTERNAL_SERVER_ERROR);
    assert_eq!(response.headers()[CONTENT_TYPE], "application/problem+json");
    let response_id = response.headers()["x-request-id"]
        .to_str()
        .unwrap()
        .to_owned();
    let problem = body_json(response).await;
    assert_eq!(problem["code"], "internal_error");
    assert_eq!(problem["request_id"], response_id);
    assert!(!problem.to_string().contains("hunter2"));
}

#[tokio::test]
async fn fallible_inner_service_error_becomes_a_safe_correlated_problem_response() {
    let service = HttpPlatformLayer::new(OriginPolicy::new("https://orbit.test")).layer(
        service_fn(|_request: Request<Body>| async {
            Err::<axum::response::Response, _>(io::Error::other("database password=hunter2"))
        }),
    );

    let response = service
        .oneshot(request("GET", "/fallible"))
        .await
        .expect("the platform boundary must absorb inner service errors");

    assert_eq!(response.status(), StatusCode::INTERNAL_SERVER_ERROR);
    assert_eq!(response.headers()[CONTENT_TYPE], "application/problem+json");
    assert_eq!(response.headers()["x-content-type-options"], "nosniff");
    assert!(response.headers().contains_key(CONTENT_SECURITY_POLICY));
    let response_id = response.headers()["x-request-id"]
        .to_str()
        .unwrap()
        .to_owned();
    assert!(Id::from_str(&response_id).is_ok());
    let problem = body_json(response).await;
    assert_eq!(problem["request_id"], response_id);
    assert_eq!(problem["code"], "internal_error");
    assert!(!problem.to_string().contains("hunter2"));
}

#[test]
fn pending_inner_readiness_applies_backpressure_at_the_platform_boundary() {
    let mut service =
        HttpPlatformLayer::new(OriginPolicy::new("https://orbit.test")).layer(PendingService);
    let mut context = Context::from_waker(Waker::noop());

    assert!(matches!(service.poll_ready(&mut context), Poll::Pending));
}

#[tokio::test]
async fn inner_readiness_error_becomes_a_safe_correlated_problem_response() {
    let service = HttpPlatformLayer::new(OriginPolicy::new("https://orbit.test"))
        .layer(ReadinessErrorService);

    let response = service
        .oneshot(request("GET", "/readiness-error"))
        .await
        .expect("the platform boundary must absorb inner readiness errors");

    assert_eq!(response.status(), StatusCode::INTERNAL_SERVER_ERROR);
    assert_eq!(response.headers()[CONTENT_TYPE], "application/problem+json");
    assert_eq!(response.headers()["x-content-type-options"], "nosniff");
    let response_id = response.headers()["x-request-id"]
        .to_str()
        .unwrap()
        .to_owned();
    let problem = body_json(response).await;
    assert_eq!(problem["request_id"], response_id);
    assert_eq!(problem["code"], "internal_error");
    assert!(!problem.to_string().contains("hunter2"));
}

#[tokio::test]
async fn expected_operational_unavailability_keeps_its_status() {
    let app = test_app(OriginPolicy::new("https://orbit.test"));

    let response = app.oneshot(request("GET", "/unavailable")).await.unwrap();

    assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
}

#[tokio::test]
async fn incompatible_contract_header_is_rejected_as_problem_details() {
    let app = Router::new()
        .route("/api/v1/probe", get(|| async { StatusCode::NO_CONTENT }))
        .layer(
            HttpPlatformLayer::new(OriginPolicy::new("https://orbit.test"))
                .with_contract_id("orbit-api-v1"),
        );
    let request = Request::builder()
        .uri("/api/v1/probe")
        .header("x-orbit-contract", "orbit-api-v0")
        .body(Body::empty())
        .unwrap();

    let response = app.oneshot(request).await.unwrap();

    assert_eq!(response.status(), StatusCode::CONFLICT);
    assert_eq!(response.headers()[CONTENT_TYPE], "application/problem+json");
    assert_eq!(body_json(response).await["code"], "contract_mismatch");
}

#[tokio::test]
async fn oversized_request_is_rejected_before_the_handler() {
    let layer =
        HttpPlatformLayer::new(OriginPolicy::new("https://orbit.test")).with_limits(HttpLimits {
            max_body_bytes: 3,
            ..HttpLimits::default()
        });
    let app = Router::new()
        .route("/probe", post(|| async { StatusCode::NO_CONTENT }))
        .layer(layer);
    let request = Request::builder()
        .method("POST")
        .uri("/probe")
        .header("origin", "https://orbit.test")
        .header(CONTENT_LENGTH, "4")
        .body(Body::from("four"))
        .unwrap();

    let response = app.oneshot(request).await.unwrap();

    assert_eq!(response.status(), StatusCode::PAYLOAD_TOO_LARGE);
    assert_eq!(body_json(response).await["code"], "request_too_large");
}

#[tokio::test]
async fn body_limit_is_streaming_and_does_not_poll_before_inner_auth_rejection() {
    let polls = Arc::new(AtomicUsize::new(0));
    let observed = Arc::clone(&polls);
    let stream = futures_util::stream::poll_fn(move |_| {
        observed.fetch_add(1, Ordering::SeqCst);
        Poll::<Option<Result<axum::body::Bytes, io::Error>>>::Ready(None)
    });
    let app = Router::new()
        .route("/probe", post(|| async { StatusCode::UNAUTHORIZED }))
        .layer(
            HttpPlatformLayer::new(OriginPolicy::new("https://orbit.test")).with_limits(
                HttpLimits {
                    max_body_bytes: 3,
                    ..HttpLimits::default()
                },
            ),
        );
    let response = app
        .oneshot(
            Request::builder()
                .method("POST")
                .uri("/probe")
                .header("origin", "https://orbit.test")
                .body(Body::from_stream(stream))
                .unwrap(),
        )
        .await
        .unwrap();

    assert_eq!(response.status(), StatusCode::UNAUTHORIZED);
    assert_eq!(polls.load(Ordering::SeqCst), 0);
}

#[tokio::test]
async fn readiness_requires_every_named_platform_check() {
    let registry = HealthRegistry::new()
        .with_check(HealthCheck::Migrations, || async { Ok(()) })
        .with_check(HealthCheck::Database, || async { Ok(()) })
        .with_check(HealthCheck::WritableStorage, || async { Ok(()) })
        .with_check(HealthCheck::Scheduler, || async {
            Err("worker stopped".to_owned())
        })
        .with_check(HealthCheck::CriticalConfig, || async { Ok(()) })
        .with_check(HealthCheck::Accepting, || async { Ok(()) });

    assert!(registry.is_live());
    let readiness = registry.readiness().await;
    assert!(!readiness.ready);
    assert_eq!(readiness.checks.len(), 6);
    assert!(!readiness.checks["scheduler"].ready);
}

#[tokio::test]
async fn endpoint_class_limits_return_correlated_problem_details() {
    let app = Router::new()
        .route(
            "/api/v1/recovery/request",
            post(|| async { StatusCode::OK }),
        )
        .layer(
            HttpPlatformLayer::new(OriginPolicy::new("http://127.0.0.1")).with_rate_limits(
                RateLimitConfig {
                    recovery_per_minute: 1,
                    ..RateLimitConfig::default()
                },
            ),
        );
    let request = || {
        Request::post("/api/v1/recovery/request")
            .header("origin", "http://127.0.0.1")
            .extension(ConnectInfo(SocketAddr::from(([127, 0, 0, 1], 4567))))
            .body(Body::empty())
            .unwrap()
    };

    assert_eq!(
        app.clone().oneshot(request()).await.unwrap().status(),
        StatusCode::OK
    );
    let response = app.oneshot(request()).await.unwrap();
    assert_eq!(response.status(), StatusCode::TOO_MANY_REQUESTS);
    assert_eq!(response.headers()[CONTENT_TYPE], "application/problem+json");
    let retry_after: u64 = response.headers()["retry-after"]
        .to_str()
        .unwrap()
        .parse()
        .unwrap();
    assert!((1..=60).contains(&retry_after));
    let response_request_id = response.headers()["x-request-id"]
        .to_str()
        .unwrap()
        .to_owned();
    let problem: serde_json::Value =
        serde_json::from_slice(&to_bytes(response.into_body(), usize::MAX).await.unwrap()).unwrap();
    assert_eq!(problem["code"], "rate_limit_exceeded");
    assert_eq!(problem["request_id"], response_request_id);
}

#[tokio::test]
async fn refused_credentials_do_not_use_up_a_workspace_budget() {
    let app = Router::new()
        .route(
            "/api/v1/workspaces/w1/tasks",
            get(|headers: HeaderMap| async move {
                let member = headers
                    .get("cookie")
                    .is_some_and(|cookie| cookie.as_bytes().starts_with(b"session=member"));
                if member {
                    StatusCode::OK
                } else {
                    StatusCode::UNAUTHORIZED
                }
            }),
        )
        .layer(
            HttpPlatformLayer::new(OriginPolicy::new("http://127.0.0.1"))
                .with_session_cookie("session")
                .with_rate_limits(RateLimitConfig {
                    general_per_minute: 2,
                    workspace_multiplier: 1,
                    ..RateLimitConfig::default()
                }),
        );
    let request = |host: u8, cookie: &str| {
        Request::get("/api/v1/workspaces/w1/tasks")
            .header("cookie", cookie)
            .extension(ConnectInfo(SocketAddr::from(([10, 0, 0, host], 4567))))
            .body(Body::empty())
            .unwrap()
    };
    // Made-up cookies from many hosts are all refused by the route.
    for host in 1..=20 {
        let cookie = format!("session=made-up-{host}");
        let response = app.clone().oneshot(request(host, &cookie)).await.unwrap();
        assert_eq!(response.status(), StatusCode::UNAUTHORIZED);
    }
    // Members still have the whole workspace budget, and then it ends.
    for (host, cookie) in [(100, "session=member-a"), (101, "session=member-b")] {
        let response = app.clone().oneshot(request(host, cookie)).await.unwrap();
        assert_eq!(response.status(), StatusCode::OK);
    }
    let response = app.oneshot(request(102, "session=member-c")).await.unwrap();
    assert_eq!(response.status(), StatusCode::TOO_MANY_REQUESTS);
}

#[tokio::test]
async fn csp_allows_only_the_verified_bootstrap_hash_and_local_image_variants() {
    let app = Router::new()
        .route("/", get(|| async { StatusCode::OK }))
        .layer(
            HttpPlatformLayer::new(OriginPolicy::new("http://127.0.0.1"))
                .with_csp_script_hash("sha256-YWJj"),
        );

    let response = app
        .oneshot(Request::get("/").body(Body::empty()).unwrap())
        .await
        .unwrap();
    let csp = response.headers()[CONTENT_SECURITY_POLICY]
        .to_str()
        .unwrap();
    assert!(csp.contains("script-src 'self' 'sha256-YWJj'"));
    // External https images load (covers, image blocks); plain http and other sources stay blocked.
    assert!(csp.contains("img-src 'self' data: blob: https:;"));
    assert!(csp.contains("style-src 'self' 'sha256-47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU='; style-src-attr 'unsafe-inline'"));
    assert!(!csp.contains("http:"));
    assert_eq!(
        csp,
        "default-src 'self'; script-src 'self' 'sha256-YWJj'; style-src 'self' 'sha256-47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU='; style-src-attr 'unsafe-inline'; img-src 'self' data: blob: https:; frame-src 'self' blob: https://www.youtube-nocookie.com https://player.vimeo.com; media-src 'self' https:; frame-ancestors 'none'; object-src 'none'; base-uri 'none'; form-action 'self' https://github.com"
    );
}

/// The app frames the sandboxed mail view document (from its own origin, or from `ORBIT_MAIL_CONTENT_ORIGIN`), and a
/// document also frames the custom page origins that its handler sets: only valid origins, and at most 2 KB of them.
#[tokio::test]
async fn csp_frames_the_mail_content_origin_and_the_document_custom_page_origins() {
    let many: Vec<String> = (0..200).map(|n| format!("https://page-{n:03}.example.com")).collect();
    let app = Router::new()
        .route("/", get(|| async { StatusCode::OK }))
        .route(
            "/document",
            get(|| async {
                let mut response = StatusCode::OK.into_response();
                response.extensions_mut().insert(CspFrameSources(vec![
                    "https://grafana.example.com".to_owned(),
                    "https://bad.example.com; script-src *".to_owned(),
                ]));
                response
            }),
        )
        .route(
            "/many",
            get(move || {
                let many = many.clone();
                async move {
                    let mut response = StatusCode::OK.into_response();
                    response.extensions_mut().insert(CspFrameSources(many));
                    response
                }
            }),
        )
        .layer(
            HttpPlatformLayer::new(OriginPolicy::new("https://orbit.test"))
                .with_csp_frame_source("https://mail.orbit-content.test"),
        );
    let frame_src = |path: &'static str| {
        let app = app.clone();
        async move {
            let response = app
                .oneshot(Request::get(path).body(Body::empty()).unwrap())
                .await
                .unwrap();
            let csp = response.headers()[CONTENT_SECURITY_POLICY].to_str().unwrap().to_owned();
            csp.split("; ").find(|part| part.starts_with("frame-src")).unwrap().to_owned()
        }
    };
    assert_eq!(
        frame_src("/").await,
        "frame-src 'self' https://mail.orbit-content.test blob: https://www.youtube-nocookie.com https://player.vimeo.com"
    );
    assert_eq!(
        frame_src("/document").await,
        "frame-src 'self' https://mail.orbit-content.test https://grafana.example.com blob: https://www.youtube-nocookie.com https://player.vimeo.com"
    );
    // Each origin is 28 bytes and a space: 70 fit in 2048 bytes.
    let many = frame_src("/many").await;
    assert!(many.contains("https://page-069.example.com blob:"), "{many}");
    assert!(!many.contains("page-070"), "{many}");
}

#[tokio::test]
async fn production_boundary_rejects_requests_without_verified_https_transport() {
    let app = Router::new()
        .route("/", get(|| async { StatusCode::OK }))
        .layer(
            HttpPlatformLayer::new(
                OriginPolicy::new("https://orbit.test")
                    .trust_proxy(IpNet::from_str("127.0.0.1/32").unwrap()),
            )
            .require_secure_transport(),
        );

    let response = app
        .oneshot(
            Request::get("/")
                .extension(ConnectInfo(SocketAddr::from(([127, 0, 0, 1], 4567))))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();

    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    let problem: serde_json::Value =
        serde_json::from_slice(&to_bytes(response.into_body(), usize::MAX).await.unwrap()).unwrap();
    assert_eq!(problem["code"], "https_required");
}

#[tokio::test]
async fn production_boundary_serves_only_acme_challenges_over_plain_http() {
    let app = Router::new()
        .route(
            "/.well-known/acme-challenge/{token}",
            get(|| async { "key-authorization" }),
        )
        .route("/.well-known/other", get(|| async { StatusCode::OK }))
        .layer(
            HttpPlatformLayer::new(
                OriginPolicy::new("https://orbit.test")
                    .trust_proxy(IpNet::from_str("127.0.0.1/32").unwrap()),
            )
            .require_secure_transport(),
        );
    let plain = |path: &str| {
        Request::get(path)
            .header("host", "mx.orbit.test")
            .extension(ConnectInfo(SocketAddr::from(([127, 0, 0, 1], 4567))))
            .body(Body::empty())
            .unwrap()
    };

    let response = app
        .clone()
        .oneshot(plain("/.well-known/acme-challenge/abc"))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(
        to_bytes(response.into_body(), usize::MAX).await.unwrap(),
        "key-authorization"
    );

    let response = app.oneshot(plain("/.well-known/other")).await.unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    assert_eq!(body_json(response).await["code"], "https_required");
}

/// `orbit healthcheck` with `ORBIT_BIND=::` connects from `::1`, which the trusted proxies may not
/// list: the probes still answer, other paths still need HTTPS.
#[tokio::test]
async fn production_boundary_serves_health_probes_to_an_untrusted_peer() {
    let app = Router::new()
        .route("/health/live", get(|| async { StatusCode::OK }))
        .route("/health/ready", get(|| async { StatusCode::OK }))
        .route("/health/other", get(|| async { StatusCode::OK }))
        .layer(
            HttpPlatformLayer::new(
                OriginPolicy::new("https://orbit.test")
                    .trust_proxy(IpNet::from_str("127.0.0.1/32").unwrap()),
            )
            .require_secure_transport(),
        );
    let from_ipv6_loopback = |path: &str| {
        Request::get(path)
            .header("host", "localhost")
            .header("x-forwarded-proto", "https")
            .extension(ConnectInfo(SocketAddr::from((
                std::net::Ipv6Addr::LOCALHOST,
                4567,
            ))))
            .body(Body::empty())
            .unwrap()
    };

    for path in ["/health/live", "/health/ready"] {
        let response = app.clone().oneshot(from_ipv6_loopback(path)).await.unwrap();
        assert_eq!(response.status(), StatusCode::OK, "{path}");
    }
    let response = app
        .oneshot(from_ipv6_loopback("/health/other"))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    assert_eq!(body_json(response).await["code"], "https_required");
}

/// With `ORBIT_BIND=::`, a proxy at `172.18.0.3` connects as `::ffff:172.18.0.3`: it is still
/// the trusted proxy, and the client address comes from its header.
#[tokio::test]
async fn ipv4_mapped_peer_matches_an_ipv4_trusted_proxy() {
    let app = Router::new()
        .route(
            "/",
            get(|Extension(ip): Extension<ClientIp>| async move { ip.0.to_string() }),
        )
        .layer(
            HttpPlatformLayer::new(
                OriginPolicy::new("https://orbit.test")
                    .trust_proxy(IpNet::from_str("172.18.0.0/16").unwrap()),
            )
            .require_secure_transport(),
        );
    let mapped = "::ffff:172.18.0.3".parse::<std::net::IpAddr>().unwrap();
    let response = app
        .oneshot(
            Request::get("/")
                .header("x-forwarded-proto", "https")
                .header("x-forwarded-for", "203.0.113.7")
                .extension(ConnectInfo(SocketAddr::new(mapped, 4567)))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();

    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(
        to_bytes(response.into_body(), usize::MAX).await.unwrap(),
        "203.0.113.7"
    );
}

/// A dual-stack proxy writes IPv4 hops as `::ffff:a.b.c.d`: they must count as IPv4, so a
/// mapped trusted hop is skipped and IPv4 clients do not share one rate-limit key.
#[tokio::test]
async fn ipv4_mapped_forwarded_for_addresses_are_read_as_ipv4() {
    let app = Router::new()
        .route(
            "/",
            get(|Extension(ip): Extension<ClientIp>| async move { ip.0.to_string() }),
        )
        .layer(HttpPlatformLayer::new(
            OriginPolicy::new("https://orbit.test")
                .trust_proxy(IpNet::from_str("172.18.0.0/16").unwrap()),
        ));
    let response = app
        .oneshot(
            Request::get("/")
                .header("x-forwarded-for", "::ffff:203.0.113.7, ::ffff:172.18.0.9")
                .extension(ConnectInfo(SocketAddr::from((
                    Ipv4Addr::new(172, 18, 0, 3),
                    4567,
                ))))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();

    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(
        to_bytes(response.into_body(), usize::MAX).await.unwrap(),
        "203.0.113.7"
    );
}

/// A proxy that `ORBIT_TRUSTED_PROXIES` lists in mapped form (`::ffff:172.18.0.3`) stays trusted
/// now that IPv4 peers are read as IPv4.
#[tokio::test]
async fn ipv4_mapped_trusted_proxy_matches_an_ipv4_peer() {
    let app = Router::new()
        .route(
            "/",
            get(|Extension(ip): Extension<ClientIp>| async move { ip.0.to_string() }),
        )
        .layer(HttpPlatformLayer::new(
            OriginPolicy::new("https://orbit.test")
                .trust_proxy(IpNet::from_str("::ffff:172.18.0.3/128").unwrap()),
        ));
    let mapped = "::ffff:172.18.0.3".parse::<std::net::IpAddr>().unwrap();
    let response = app
        .oneshot(
            Request::get("/")
                .header("x-forwarded-for", "203.0.113.7")
                .extension(ConnectInfo(SocketAddr::new(mapped, 4567)))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();

    assert_eq!(
        to_bytes(response.into_body(), usize::MAX).await.unwrap(),
        "203.0.113.7"
    );
}

#[tokio::test]
async fn production_transport_ignores_absolute_https_targets_from_cleartext_peers() {
    let app = Router::new()
        .route("/api/v1/probe", post(|| async { StatusCode::NO_CONTENT }))
        .layer(
            HttpPlatformLayer::new(
                OriginPolicy::new("https://orbit.test")
                    .trust_proxy(IpNet::from_str("10.0.0.0/8").unwrap()),
            )
            .require_secure_transport(),
        );
    let direct = Request::post("https://orbit.test/api/v1/probe")
        .header("origin", "https://orbit.test")
        .extension(ConnectInfo(SocketAddr::from((
            Ipv4Addr::new(192, 0, 2, 10),
            4567,
        ))))
        .body(Body::empty())
        .unwrap();

    let response = app.clone().oneshot(direct).await.unwrap();

    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    assert_eq!(body_json(response).await["code"], "https_required");

    let proxied = Request::post("https://orbit.test/api/v1/probe")
        .header("origin", "https://orbit.test")
        .header("x-forwarded-proto", "https")
        .extension(ConnectInfo(SocketAddr::from((
            Ipv4Addr::new(10, 1, 2, 3),
            4567,
        ))))
        .body(Body::empty())
        .unwrap();
    assert_eq!(
        app.oneshot(proxied).await.unwrap().status(),
        StatusCode::NO_CONTENT
    );
}

#[tokio::test]
async fn websocket_upgrade_requires_an_allowed_origin_even_for_get() {
    let app = test_app(OriginPolicy::new("https://orbit.example.com"));
    for (origin, expected) in [
        (None, StatusCode::FORBIDDEN),
        (Some("https://evil.example"), StatusCode::FORBIDDEN),
        (Some("https://orbit.example.com"), StatusCode::OK),
    ] {
        let mut request = Request::get("/probe").header("upgrade", "websocket");
        if let Some(origin) = origin {
            request = request.header("origin", origin);
        }
        assert_eq!(
            app.clone()
                .oneshot(request.body(Body::empty()).unwrap())
                .await
                .unwrap()
                .status(),
            expected
        );
    }
}

#[tokio::test]
async fn oauth_protocol_and_mcp_requests_are_rate_limited_without_session_origins() {
    let limits = RateLimitConfig {
        authentication_per_minute: 1,
        general_per_minute: 1,
        ..Default::default()
    };
    let app = Router::new()
        .route("/oauth/register", post(|| async { StatusCode::NO_CONTENT }))
        .route("/oauth/token", post(|| async { StatusCode::NO_CONTENT }))
        .route("/mcp", post(|| async { StatusCode::NO_CONTENT }))
        .layer(
            HttpPlatformLayer::new(OriginPolicy::new("https://orbit.test"))
                .with_rate_limits(limits),
        );
    assert_eq!(
        app.clone()
            .oneshot(request("POST", "/oauth/register"))
            .await
            .unwrap()
            .status(),
        StatusCode::NO_CONTENT
    );
    assert_eq!(
        app.clone()
            .oneshot(request("POST", "/oauth/token"))
            .await
            .unwrap()
            .status(),
        StatusCode::TOO_MANY_REQUESTS
    );
    assert_eq!(
        app.clone()
            .oneshot(request("POST", "/mcp"))
            .await
            .unwrap()
            .status(),
        StatusCode::NO_CONTENT
    );
    assert_eq!(
        app.oneshot(request("POST", "/mcp")).await.unwrap().status(),
        StatusCode::TOO_MANY_REQUESTS
    );
}

#[tokio::test]
async fn native_provider_sign_in_posts_need_no_origin_but_other_paths_do() {
    let app = Router::new()
        .route(
            "/api/v1/auth/providers/{provider}/start",
            post(|| async { StatusCode::NO_CONTENT }),
        )
        .route(
            "/api/v1/auth/providers/exchange",
            post(|| async { StatusCode::NO_CONTENT }),
        )
        .route(
            "/api/v1/auth/providers/link",
            post(|| async { StatusCode::NO_CONTENT }),
        )
        .route(
            "/api/v1/auth/providers/{provider}/other",
            post(|| async { StatusCode::NO_CONTENT }),
        )
        .route(
            "/api/v1/auth/passkey/app/{step}",
            post(|| async { StatusCode::NO_CONTENT }),
        )
        .route(
            "/api/v1/auth/connected-accounts",
            post(|| async { StatusCode::NO_CONTENT }),
        )
        .layer(HttpPlatformLayer::new(OriginPolicy::new(
            "https://orbit.test",
        )));
    for (path, status) in [
        (
            "/api/v1/auth/providers/google/start",
            StatusCode::NO_CONTENT,
        ),
        ("/api/v1/auth/providers/exchange", StatusCode::NO_CONTENT),
        ("/api/v1/auth/providers/link", StatusCode::NO_CONTENT),
        ("/api/v1/auth/providers/google/other", StatusCode::FORBIDDEN),
        // The app starts a passkey sign-in; only the web page, with its Origin, finishes the browser step.
        ("/api/v1/auth/passkey/app/start", StatusCode::NO_CONTENT),
        ("/api/v1/auth/passkey/app/finish", StatusCode::FORBIDDEN),
        ("/api/v1/auth/providers/a/b/start", StatusCode::FORBIDDEN),
        ("/api/v1/auth/connected-accounts", StatusCode::FORBIDDEN),
    ] {
        let response = app.clone().oneshot(request("POST", path)).await.unwrap();
        assert_eq!(response.status(), status, "{path}");
    }
    let mut with_cookie = request("POST", "/api/v1/auth/providers/exchange");
    with_cookie
        .headers_mut()
        .insert("cookie", HeaderValue::from_static("session=browser"));
    let response = app.oneshot(with_cookie).await.unwrap();
    assert_eq!(response.status(), StatusCode::FORBIDDEN);
}

#[tokio::test]
async fn mail_provider_webhooks_need_no_origin() {
    // providers post from servers, without an Origin; their signature is checked by the handler
    let app = Router::new()
        .route(
            "/api/v1/mail/inbound/{kind}/{id}",
            post(|| async { StatusCode::NO_CONTENT }),
        )
        .route(
            "/api/v1/mail/inbound/{kind}/{id}/mime",
            post(|| async { StatusCode::NO_CONTENT }),
        )
        .route(
            "/api/v1/mail/other",
            post(|| async { StatusCode::NO_CONTENT }),
        )
        .layer(HttpPlatformLayer::new(OriginPolicy::new(
            "https://orbit.test",
        )));
    for path in [
        "/api/v1/mail/inbound/cloudflare/0190e7a5-0000-7000-8000-000000000001",
        "/api/v1/mail/inbound/mailgun/0190e7a5-0000-7000-8000-000000000001/mime",
    ] {
        let response = app.clone().oneshot(request("POST", path)).await.unwrap();
        assert_eq!(response.status(), StatusCode::NO_CONTENT, "{path}");
    }
    let response = app
        .oneshot(request("POST", "/api/v1/mail/other"))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::FORBIDDEN);
}
