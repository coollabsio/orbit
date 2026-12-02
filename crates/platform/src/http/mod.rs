mod limits;
mod rate_limit;
mod request_id;
mod security;

use std::convert::Infallible;
use std::future::Future;
use std::net::SocketAddr;
use std::pin::Pin;
use std::task::{Context, Poll};

use axum::body::Body;
use axum::extract::ConnectInfo;
use axum::http::header::{CONTENT_TYPE, HeaderName, HeaderValue, RETRY_AFTER};
use axum::http::{Request, Response, StatusCode};
use axum::response::Response as AxumResponse;
use tower::{Layer, Service};
use tracing::Instrument;

use crate::{Database, Problem, RateLimitConfig};
use rate_limit::RateLimiter;

pub use limits::{HttpLimits, LargeUpload};
pub use rate_limit::rate_limit_ip;
pub use request_id::RequestId;
pub use security::{ClientIp, OriginPolicy, RequestTransport, bearer_token};

/// Why a handler answered 5xx. The handler puts it in the response extensions, and the HTTP layer writes it to the
/// `http request failed` log line. The client never sees it: it gets only the request ID.
#[derive(Clone, Debug)]
pub struct ErrorCause(pub String);
use security::{CspSources, add_security_headers, inspect_request, strip_forwarding_headers};

/// Applies Orbit's request identity, proxy, origin, limit, and response policy.
#[derive(Clone, Debug)]
pub struct HttpPlatformLayer {
    origin_policy: OriginPolicy,
    limits: HttpLimits,
    contract_id: Option<String>,
    csp: CspSources,
    rate_limiter: RateLimiter,
    secure_transport_required: bool,
}

impl HttpPlatformLayer {
    #[must_use]
    pub fn new(origin_policy: OriginPolicy) -> Self {
        Self {
            origin_policy,
            limits: HttpLimits::default(),
            contract_id: None,
            csp: CspSources::default(),
            rate_limiter: RateLimiter::default(),
            secure_transport_required: false,
        }
    }

    #[must_use]
    pub fn with_limits(mut self, limits: HttpLimits) -> Self {
        self.limits = limits;
        self
    }

    #[must_use]
    pub fn with_contract_id(mut self, contract_id: impl Into<String>) -> Self {
        self.contract_id = Some(contract_id.into());
        self
    }

    #[must_use]
    pub fn with_csp_script_hash(mut self, hash: impl Into<String>) -> Self {
        self.csp.script_hash = Some(hash.into());
        self
    }

    /// Lets the app frame pages of `origin` (the mail view documents' own origin, when they have one).
    #[must_use]
    pub fn with_csp_frame_source(mut self, origin: impl Into<String>) -> Self {
        self.csp.frame_sources.push(origin.into());
        self
    }

    #[must_use]
    pub fn with_rate_limits(mut self, config: RateLimitConfig) -> Self {
        self.rate_limiter = self.rate_limiter.with_config(config);
        self
    }

    /// Counts the requests of each session (the cookie `name`) against its own limits too.
    #[must_use]
    pub fn with_session_cookie(mut self, name: &'static str) -> Self {
        self.rate_limiter = self.rate_limiter.with_session_cookie(name);
        self
    }

    /// Counts the sensitive endpoint classes in `database`, so their limits hold for every server
    /// of the database.
    #[must_use]
    pub fn with_shared_rate_limits(mut self, database: Database) -> Self {
        self.rate_limiter = self.rate_limiter.with_database(database);
        self
    }

    #[must_use]
    pub fn require_secure_transport(mut self) -> Self {
        self.secure_transport_required = true;
        self
    }
}

/// HTTP-01 challenge answers: served without HTTPS in production.
const ACME_CHALLENGE_PREFIX: &str = "/.well-known/acme-challenge/";
/// Health probes: served without HTTPS in production, so `orbit healthcheck` works whatever the
/// bind address and the trusted proxies are. They return nothing that is not public.
const HEALTH_PATHS: [&str; 2] = ["/health/live", "/health/ready"];

impl<S> Layer<S> for HttpPlatformLayer {
    type Service = HttpPlatformService<S>;

    fn layer(&self, inner: S) -> Self::Service {
        HttpPlatformService {
            inner,
            origin_policy: self.origin_policy.clone(),
            limits: self.limits,
            contract_id: self.contract_id.clone(),
            csp: self.csp.clone(),
            rate_limiter: self.rate_limiter.clone(),
            secure_transport_required: self.secure_transport_required,
            readiness: InnerReadiness::Checking,
        }
    }
}

#[derive(Clone, Copy, Debug)]
enum InnerReadiness {
    Checking,
    Ready,
    Failed,
}

#[derive(Debug)]
pub struct HttpPlatformService<S> {
    inner: S,
    origin_policy: OriginPolicy,
    limits: HttpLimits,
    contract_id: Option<String>,
    csp: CspSources,
    rate_limiter: RateLimiter,
    secure_transport_required: bool,
    readiness: InnerReadiness,
}

impl<S: Clone> Clone for HttpPlatformService<S> {
    fn clone(&self) -> Self {
        Self {
            inner: self.inner.clone(),
            origin_policy: self.origin_policy.clone(),
            limits: self.limits,
            contract_id: self.contract_id.clone(),
            csp: self.csp.clone(),
            rate_limiter: self.rate_limiter.clone(),
            secure_transport_required: self.secure_transport_required,
            readiness: InnerReadiness::Checking,
        }
    }
}

impl<S> Service<Request<Body>> for HttpPlatformService<S>
where
    S: Service<Request<Body>, Response = AxumResponse> + Clone + Send + 'static,
    S::Future: Send + 'static,
    S::Error: Send + 'static,
{
    type Response = AxumResponse;
    type Error = Infallible;
    type Future = Pin<Box<dyn Future<Output = Result<Self::Response, Self::Error>> + Send>>;

    fn poll_ready(&mut self, context: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
        match self.readiness {
            InnerReadiness::Ready | InnerReadiness::Failed => Poll::Ready(Ok(())),
            InnerReadiness::Checking => match self.inner.poll_ready(context) {
                Poll::Pending => Poll::Pending,
                Poll::Ready(Ok(())) => {
                    self.readiness = InnerReadiness::Ready;
                    Poll::Ready(Ok(()))
                }
                Poll::Ready(Err(_)) => {
                    self.readiness = InnerReadiness::Failed;
                    Poll::Ready(Ok(()))
                }
            },
        }
    }

    fn call(&mut self, request: Request<Body>) -> Self::Future {
        let readiness = std::mem::replace(&mut self.readiness, InnerReadiness::Checking);
        let clone = self.inner.clone();
        let mut inner = std::mem::replace(&mut self.inner, clone);
        let policy = self.origin_policy.clone();
        let limits = self.limits;
        let contract_id = self.contract_id.clone();
        let csp = self.csp.clone();
        let rate_limiter = self.rate_limiter.clone();
        let secure_transport_required = self.secure_transport_required;

        Box::pin(async move {
            let peer = request
                .extensions()
                .get::<ConnectInfo<SocketAddr>>()
                // A dual-stack listener (`ORBIT_BIND=::`) gives IPv4 peers as `::ffff:a.b.c.d`.
                .map(|connect| connect.0.ip().to_canonical());
            let inspected = inspect_request(request.headers(), peer, &policy);
            let (request_id, client_ip, transport) = match inspected {
                Ok(values) => (values.request_id, values.client_ip, values.transport),
                Err(()) => {
                    let request_id = RequestId::new();
                    return Ok(finish_response(
                        problem_response(
                            StatusCode::BAD_REQUEST,
                            "invalid_proxy_headers",
                            "Invalid proxy headers",
                            "A trusted proxy supplied invalid forwarding headers.",
                            &request_id,
                            request.uri().path(),
                        ),
                        &request_id,
                        false,
                        &csp,
                    ));
                }
            };

            // The ACME CA fetches HTTP-01 challenges over plain HTTP (RFC 8555 §8.3).
            if secure_transport_required
                && !transport.is_secure()
                && !request.uri().path().starts_with(ACME_CHALLENGE_PREFIX)
                && !HEALTH_PATHS.contains(&request.uri().path())
            {
                return Ok(finish_response(
                    problem_response(
                        StatusCode::BAD_REQUEST,
                        "https_required",
                        "HTTPS required",
                        "Production requests must arrive through the configured HTTPS proxy boundary.",
                        &request_id,
                        request.uri().path(),
                    ),
                    &request_id,
                    false,
                    &csp,
                ));
            }

            if !policy.permits(request.method(), request.uri(), request.headers()) {
                return Ok(finish_response(
                    problem_response(
                        StatusCode::FORBIDDEN,
                        "origin_forbidden",
                        "Forbidden origin",
                        "The request origin is not allowed.",
                        &request_id,
                        request.uri().path(),
                    ),
                    &request_id,
                    transport.is_secure(),
                    &csp,
                ));
            }

            if contract_id.as_deref().is_some_and(|expected| {
                request
                    .headers()
                    .get("x-orbit-contract")
                    .is_some_and(|actual| actual.as_bytes() != expected.as_bytes())
            }) {
                return Ok(finish_response(
                    problem_response(
                        StatusCode::CONFLICT,
                        "contract_mismatch",
                        "API contract mismatch",
                        "The client contract is not supported by this server. Refresh or update the client.",
                        &request_id,
                        request.uri().path(),
                    ),
                    &request_id,
                    transport.is_secure(),
                    &csp,
                ));
            }

            let workspace_charge = match rate_limiter
                .check(
                    client_ip.0,
                    request.method(),
                    request.uri().path(),
                    request.headers(),
                )
                .await
            {
                Ok(charge) => charge,
                Err(refused) => {
                    let mut response = problem_response(
                        StatusCode::TOO_MANY_REQUESTS,
                        "rate_limit_exceeded",
                        "Rate limit exceeded",
                        "Too many requests were made to this endpoint class.",
                        &request_id,
                        request.uri().path(),
                    );
                    response.headers_mut().insert(
                        RETRY_AFTER,
                        HeaderValue::from(refused.retry_after.as_secs()),
                    );
                    return Ok(finish_response(
                        response,
                        &request_id,
                        transport.is_secure(),
                        &csp,
                    ));
                }
            };

            if limits.request_is_too_large(&request) {
                return Ok(finish_response(
                    too_large_response(&request_id, request.uri().path()),
                    &request_id,
                    transport.is_secure(),
                    &csp,
                ));
            }

            if matches!(readiness, InnerReadiness::Failed) {
                tracing::error!(
                    request_id = request_id.as_str(),
                    error_type = std::any::type_name::<S::Error>(),
                    "inner HTTP service readiness failed"
                );
                return Ok(finish_response(
                    Problem::internal(request_id.as_str(), request.uri().path()).into_response(),
                    &request_id,
                    transport.is_secure(),
                    &csp,
                ));
            }

            let body_limit = limits.body_limit(&request);
            let timeout = limits.request_timeout(&request);
            let (mut parts, body) = request.into_parts();
            let instance = parts.uri.path().to_owned();
            let method = parts.method.clone();
            // Keep the body lazy so route authentication runs before an upload is read.
            let body = Body::new(http_body_util::Limited::new(body, body_limit));
            strip_forwarding_headers(&mut parts.headers);
            parts.extensions.insert(request_id.clone());
            parts.extensions.insert(client_ip);
            parts.extensions.insert(transport);

            tracing::debug!(
                request_id = request_id.as_str(),
                %method,
                path = %instance,
                "http request"
            );
            // Logs written while the handler runs carry the request ID, method and path, so an error a handler
            // logs can be matched to the request that failed.
            let span = tracing::info_span!(
                "request",
                request_id = request_id.as_str(),
                %method,
                path = %instance
            );
            let call = inner
                .call(Request::from_parts(parts, body))
                .instrument(span);
            let result = match timeout {
                Some(timeout) => match tokio::time::timeout(timeout, call).await {
                    Ok(result) => result,
                    Err(_) => {
                        tracing::warn!(
                            request_id = request_id.as_str(),
                            %method,
                            path = %instance,
                            ?timeout,
                            "request timed out"
                        );
                        return Ok(finish_response(
                            problem_response(
                                StatusCode::REQUEST_TIMEOUT,
                                "request_timeout",
                                "Request timed out",
                                "The request took too long. Try again.",
                                &request_id,
                                &instance,
                            ),
                            &request_id,
                            transport.is_secure(),
                            &csp,
                        ));
                    }
                },
                None => call.await,
            };
            let response = match result {
                Ok(response) => response,
                Err(_) => {
                    tracing::error!(
                        request_id = request_id.as_str(),
                        %method,
                        path = %instance,
                        error_type = std::any::type_name::<S::Error>(),
                        "inner HTTP service failed"
                    );
                    return Ok(finish_response(
                        Problem::internal(request_id.as_str(), &instance).into_response(),
                        &request_id,
                        transport.is_secure(),
                        &csp,
                    ));
                }
            };
            if let Some(charge) = workspace_charge
                && rate_limit::WorkspaceCharge::applies_to(response.status())
            {
                rate_limiter.charge(charge).await;
            }
            let status = response.status();
            if status.is_server_error() {
                let cause = response
                    .extensions()
                    .get::<ErrorCause>()
                    .map_or("not recorded", |cause| cause.0.as_str());
                // A 500 is a bug or an outage; a 502, 503 or 504 (an upstream or a busy resource) is a warning.
                if status == StatusCode::INTERNAL_SERVER_ERROR {
                    tracing::error!(
                        request_id = request_id.as_str(),
                        %method,
                        path = %instance,
                        %status,
                        cause,
                        "http request failed"
                    );
                } else {
                    tracing::warn!(
                        request_id = request_id.as_str(),
                        %method,
                        path = %instance,
                        %status,
                        cause,
                        "http request failed"
                    );
                }
            }
            let response = if status == StatusCode::INTERNAL_SERVER_ERROR {
                Problem::internal(request_id.as_str(), &instance).into_response()
            } else {
                response
            };

            Ok(finish_response(
                response,
                &request_id,
                transport.is_secure(),
                &csp,
            ))
        })
    }
}

fn too_large_response(request_id: &RequestId, instance: &str) -> AxumResponse {
    problem_response(
        StatusCode::PAYLOAD_TOO_LARGE,
        "request_too_large",
        "Request too large",
        "The request exceeds the configured limit.",
        request_id,
        instance,
    )
}

fn problem_response(
    status: StatusCode,
    code: &str,
    title: &str,
    detail: &str,
    request_id: &RequestId,
    instance: &str,
) -> AxumResponse {
    let problem = Problem {
        type_uri: format!("https://docs.orbit.dev/problems/{code}"),
        title: title.to_owned(),
        status: status.as_u16(),
        code: code.to_owned(),
        detail: detail.to_owned(),
        instance: instance.to_owned(),
        request_id: request_id.to_string(),
        errors: None,
        conflict: None,
    };
    let body = serde_json::to_vec(&problem).expect("Problem serialization cannot fail");
    Response::builder()
        .status(status)
        .header(CONTENT_TYPE, "application/problem+json")
        .body(Body::from(body))
        .expect("static Problem response is valid")
}

trait ProblemResponse {
    fn into_response(self) -> AxumResponse;
}

impl ProblemResponse for Problem {
    fn into_response(self) -> AxumResponse {
        let body = serde_json::to_vec(&self).expect("Problem serialization cannot fail");
        Response::builder()
            .status(self.status)
            .header(CONTENT_TYPE, "application/problem+json")
            .body(Body::from(body))
            .expect("Problem response is valid")
    }
}

fn finish_response(
    mut response: AxumResponse,
    request_id: &RequestId,
    secure: bool,
    csp: &CspSources,
) -> AxumResponse {
    let request_id = HeaderValue::from_str(request_id.as_str())
        .expect("validated request IDs are valid header values");
    response
        .headers_mut()
        .insert(HeaderName::from_static("x-request-id"), request_id);
    let custom = response.extensions_mut().remove::<crate::CspFrameSources>();
    add_security_headers(
        response.headers_mut(),
        secure,
        csp,
        custom.as_ref().map_or(&[], |sources| sources.0.as_slice()),
    );
    response
}

#[cfg(test)]
mod tests {
    use std::time::Duration;

    use axum::Router;
    use axum::routing::get;
    use tower::ServiceExt;

    use super::*;

    #[tokio::test]
    async fn a_timed_out_request_gets_the_request_id_and_security_headers() {
        let app = Router::new()
            .route(
                "/slow",
                get(|| async {
                    tokio::time::sleep(Duration::from_secs(30)).await;
                    StatusCode::NO_CONTENT
                }),
            )
            .layer(
                HttpPlatformLayer::new(OriginPolicy::new("https://orbit.test")).with_limits(
                    HttpLimits {
                        request_timeout: Some(Duration::from_millis(50)),
                        ..HttpLimits::default()
                    },
                ),
            );
        let response = app
            .oneshot(Request::builder().uri("/slow").body(Body::empty()).unwrap())
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::REQUEST_TIMEOUT);
        assert_eq!(response.headers()[CONTENT_TYPE], "application/problem+json");
        for name in [
            "x-request-id",
            "content-security-policy",
            "x-content-type-options",
            "x-frame-options",
            "cross-origin-opener-policy",
        ] {
            assert!(response.headers().contains_key(name), "{name}");
        }
    }
}
