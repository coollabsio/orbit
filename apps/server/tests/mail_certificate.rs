//! The listener's certificate from Admin → Mail: the renewal rule, the public HTTP-01 answer, the files that win
//! over it, the DNS check before the CA is asked, the reload that keeps the last good certificate, and the
//! Cloudflare token for automatic DNS-01 (against a fake Cloudflare API).

use std::path::PathBuf;
use std::sync::{Arc, Mutex};

use axum::body::{Body, to_bytes};
use axum::http::{Request, StatusCode, header};
use orbit_mail::TlsAcceptorHandle;
use orbit_platform::{
    AttachmentMutationCoordinator, LocalBlobStore, MailConfig, MailMode, PasswordService,
    TestDatabase, TimestampMillis, UploadLimits, UploadService,
};
use orbit_server::admin_alerts::{AdminAlerts, AlertKind};
use orbit_server::auth_routes::CookieMode;
use orbit_server::mail_certificate::{MailCertificates, renew_after};
use orbit_server::mail_dns::FakeDns;
use orbit_server::mail_hostname::MailHostname;
use orbit_server::mail_listener::MailListenerStatus;
use orbit_server::mail_routes::{MailSettings, MailState, mail_router};
use orbit_server::repositories::identity::{IdentityRepository, SetupRequest};
use orbit_server::repositories::mail::{ChallengeMethod, MailRepository, NewCert, PendingOrder};
use rcgen::{CertificateParams, KeyPair};
use serde_json::{Value, json};
use tower::ServiceExt;

const APP_KEY: [u8; 32] = [7; 32];
const HOSTNAME: &str = "mx.orbit.test";
const DAY: i64 = 24 * 60 * 60;

const ZONE_ID: &str = "0123456789abcdef0123456789abcdef";
const RECORD_ID: &str = "fedcba9876543210fedcba9876543210";
const TOKEN: &str = "cf-test-token_0123456789";

/// A Cloudflare API on a local port: it records each request and answers with the status set for its method.
#[derive(Clone, Default)]
struct FakeCloudflare {
    requests: Arc<Mutex<Vec<String>>>,
    statuses: Arc<Mutex<std::collections::HashMap<&'static str, StatusCode>>>,
}

impl FakeCloudflare {
    async fn start(&self) -> String {
        let fake = self.clone();
        let app = axum::Router::new().fallback(move |request: Request<Body>| {
            let fake = fake.clone();
            async move {
                let method = request.method().as_str().to_owned();
                let auth = request
                    .headers()
                    .get(header::AUTHORIZATION)
                    .map(|value| value.to_str().unwrap().to_owned())
                    .unwrap_or_default();
                fake.requests
                    .lock()
                    .unwrap()
                    .push(format!("{method} {} {auth}", request.uri()));
                let status = fake
                    .statuses
                    .lock()
                    .unwrap()
                    .get(method.as_str())
                    .copied()
                    .unwrap_or(StatusCode::OK);
                // Cloudflare's code for a malformed token comes with HTTP 400.
                let code = if status == StatusCode::BAD_REQUEST { 9106 } else { 1 };
                let body = if status.is_success() {
                    json!({ "success": true, "errors": [], "result": [] })
                } else {
                    json!({ "success": false, "errors": [{ "code": code, "message": "refused" }], "result": null })
                };
                (status, axum::Json(body))
            }
        });
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = listener.local_addr().unwrap();
        tokio::spawn(async move { axum::serve(listener, app).await.unwrap() });
        format!("http://{address}/client/v4")
    }

    fn answer(&self, method: &'static str, status: StatusCode) {
        self.statuses.lock().unwrap().insert(method, status);
    }

    fn requests(&self) -> Vec<String> {
        self.requests.lock().unwrap().clone()
    }
}

struct Fixture {
    _root: tempfile::TempDir,
    database: TestDatabase,
    cloudflare: FakeCloudflare,
    mail: Arc<MailRepository>,
    dns: FakeDns,
    app: axum::Router,
    certificates: Arc<MailCertificates>,
    alerts: AdminAlerts,
    tls: Arc<TlsAcceptorHandle>,
    cookie: String,
}

impl Fixture {
    /// `files`: `ORBIT_MAIL_TLS_CERT` / `ORBIT_MAIL_TLS_KEY` are set.
    async fn new(files: bool) -> Self {
        Self::with_hostname(files, MailHostname::new(None, "https://orbit.test")).await
    }

    /// `hostname`: a name from `ORBIT_MAIL_HOSTNAME`, or none (the fixture saves `HOSTNAME` in Admin → Mail).
    async fn with_hostname(files: bool, hostname: MailHostname) -> Self {
        let database = TestDatabase::new().await.unwrap();
        let identity = Arc::new(IdentityRepository::new((*database).clone()));
        let now = TimestampMillis::now();
        identity
            .store_setup_token(
                "operator-secret",
                TimestampMillis::from_millis(now.as_millis() + 60_000),
            )
            .await
            .unwrap();
        let setup = identity
            .complete_setup(
                SetupRequest {
                    token: "operator-secret".to_owned(),
                    email: "owner@example.com".to_owned(),
                    display_name: "Owner".to_owned(),
                    password_hash: PasswordService::default()
                        .hash("correct horse battery")
                        .unwrap(),
                    workspace_name: "Orbit".to_owned(),
                    project_name: "General".to_owned(),
                },
                now,
            )
            .await
            .unwrap();
        let root = tempfile::tempdir().unwrap();
        let uploads = UploadService::new(
            (*database).clone(),
            Arc::new(LocalBlobStore::new(root.path().join("attachments"))),
            AttachmentMutationCoordinator::default(),
            UploadLimits::default(),
        );
        let mail = Arc::new(MailRepository::new((*database).clone(), uploads, APP_KEY));
        let dns = FakeDns::new();
        let config = MailConfig {
            enabled: true,
            mode: MailMode::Direct,
            tls_cert: files.then(|| PathBuf::from("/c.pem")),
            tls_key: files.then(|| PathBuf::from("/k.pem")),
            // Unreachable: no test here may reach the CA.
            acme_directory: "https://127.0.0.1:9/dir".to_owned(),
            ..MailConfig::default()
        };
        let tls = Arc::new(TlsAcceptorHandle::empty());
        let cloudflare = FakeCloudflare::default();
        let alerts = AdminAlerts::new((*database).clone(), None);
        let certificates = Arc::new(
            MailCertificates::new(
                Arc::clone(&mail),
                &config,
                hostname.clone(),
                Arc::new(dns.clone()),
                (!files).then(|| Arc::clone(&tls)),
            )
            .unwrap()
            .with_cloudflare_api(cloudflare.start().await)
            .with_alerts(alerts.clone()),
        );
        if hostname.get().is_none() {
            certificates
                .set_hostname(Some(HOSTNAME), None, "setup")
                .await
                .unwrap();
        }
        let app = mail_router(
            MailState::new(
                Arc::clone(&identity),
                Arc::clone(&mail),
                CookieMode::secure(),
                MailSettings {
                    enabled: true,
                    hostname,
                    mode: MailMode::Direct,
                },
            )
            .with_health(
                Arc::new(MailListenerStatus::new(Some(Arc::clone(&tls)))),
                Arc::new(dns.clone()),
            )
            .with_certificates(Arc::clone(&certificates)),
        );
        Self {
            _root: root,
            database,
            cloudflare,
            mail,
            dns,
            app,
            certificates,
            alerts,
            tls,
            cookie: format!("__Host-orbit_session={}", setup.session.token),
        }
    }

    async fn send(&self, method: &str, path: &str, body: Option<Value>) -> (StatusCode, Value) {
        let request = Request::builder()
            .method(method)
            .uri(path)
            .header(header::COOKIE, &self.cookie)
            .header(header::CONTENT_TYPE, "application/json")
            .body(body.map_or_else(Body::empty, |body| Body::from(body.to_string())))
            .unwrap();
        let response = self.app.clone().oneshot(request).await.unwrap();
        let status = response.status();
        let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
        (
            status,
            serde_json::from_slice(&bytes).unwrap_or(Value::Null),
        )
    }

    /// The public challenge answer: status, content type and body.
    async fn challenge(&self, token: &str) -> (StatusCode, Option<String>, String) {
        let response = self
            .app
            .clone()
            .oneshot(
                Request::get(format!("/.well-known/acme-challenge/{token}"))
                    .header(header::HOST, HOSTNAME)
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        let status = response.status();
        let content_type = response
            .headers()
            .get(header::CONTENT_TYPE)
            .map(|value| value.to_str().unwrap().to_owned());
        let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
        (
            status,
            content_type,
            String::from_utf8(bytes.to_vec()).unwrap(),
        )
    }

    async fn store(&self, cert_pem: &str, key_pem: &str) -> i64 {
        self.mail
            .store_certificate(
                &NewCert {
                    cert_pem,
                    key_pem,
                    hostname: HOSTNAME,
                    not_before: 1_000,
                    not_after: 1_000 + 90 * DAY,
                    method: ChallengeMethod::Http,
                },
                None,
                "test",
                TimestampMillis::now(),
            )
            .await
            .unwrap()
    }
}

fn http_order(token: &str) -> PendingOrder {
    PendingOrder::Http {
        url: "https://ca.test/order/1".to_owned(),
        hostname: HOSTNAME.to_owned(),
        token: token.to_owned(),
        key_authorization: format!("{token}.thumbprint"),
        started_at: TimestampMillis::now(),
    }
}

fn self_signed(names: &[&str]) -> (String, String) {
    let key = KeyPair::generate().unwrap();
    let cert = CertificateParams::new(
        names
            .iter()
            .map(|name| (*name).to_owned())
            .collect::<Vec<_>>(),
    )
    .unwrap()
    .self_signed(&key)
    .unwrap();
    (cert.pem(), key.serialize_pem())
}

#[test]
fn renewal_is_due_after_two_thirds_or_30_days_before_expiry_but_not_before_half() {
    assert_eq!(
        renew_after(1_000_000, 1_000_000 + 90 * DAY),
        1_000_000 + 60 * DAY
    );
    // 75 days: 30 days before expiry (day 45) comes before 2/3 (day 50).
    assert_eq!(
        renew_after(1_000_000, 1_000_000 + 75 * DAY),
        1_000_000 + 45 * DAY
    );
    // 45 days: 30 days before expiry would be day 15; half of the lifetime is the floor.
    assert_eq!(
        renew_after(1_000_000, 1_000_000 + 45 * DAY),
        1_000_000 + 45 * DAY / 2
    );
    assert_eq!(
        renew_after(1_000_000, 1_000_000 + 6 * DAY),
        1_000_000 + 3 * DAY
    );
}

#[tokio::test]
async fn challenge_route_answers_only_the_pending_http_token() {
    let fixture = Fixture::new(false).await;
    assert_eq!(fixture.challenge("token-a").await.0, StatusCode::NOT_FOUND);

    fixture
        .mail
        .set_pending_order(&http_order("token-a"))
        .await
        .unwrap();
    assert_eq!(
        fixture.challenge("token-a").await,
        (
            StatusCode::OK,
            Some("text/plain; charset=utf-8".to_owned()),
            "token-a.thumbprint".to_owned()
        )
    );
    assert_eq!(fixture.challenge("token-b").await.0, StatusCode::NOT_FOUND);

    // A newer order replaces the token; a DNS order has none.
    fixture
        .mail
        .set_pending_order(&http_order("token-b"))
        .await
        .unwrap();
    assert_eq!(fixture.challenge("token-a").await.0, StatusCode::NOT_FOUND);
    assert_eq!(fixture.challenge("token-b").await.0, StatusCode::OK);
    fixture
        .mail
        .set_pending_order(&PendingOrder::Dns {
            url: "https://ca.test/order/2".to_owned(),
            hostname: HOSTNAME.to_owned(),
            name: format!("_acme-challenge.{HOSTNAME}"),
            value: "token-b".to_owned(),
            started_at: TimestampMillis::now(),
        })
        .await
        .unwrap();
    assert_eq!(fixture.challenge("token-b").await.0, StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn certificate_files_win_over_admin_mail() {
    let fixture = Fixture::new(true).await;
    fixture
        .mail
        .set_pending_order(&http_order("token-a"))
        .await
        .unwrap();
    assert_eq!(fixture.challenge("token-a").await.0, StatusCode::NOT_FOUND);

    let (status, view) = fixture
        .send("GET", "/api/v1/admin/mail/certificate", None)
        .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(view["source"], "environment");
    assert_eq!(view["hostname"], HOSTNAME);

    let (status, problem) = fixture
        .send(
            "POST",
            "/api/v1/admin/mail/certificate",
            Some(json!({ "method": "http" })),
        )
        .await;
    assert_eq!(status, StatusCode::CONFLICT);
    assert_eq!(problem["code"], "certificate_from_environment");
    let (status, problem) = fixture
        .send("POST", "/api/v1/admin/mail/certificate/verify", None)
        .await;
    assert_eq!(
        (status, problem["code"].as_str()),
        (StatusCode::CONFLICT, Some("certificate_from_environment"))
    );

    // A stored certificate is not loaded over the files.
    let (cert, key) = self_signed(&[HOSTNAME]);
    fixture.store(&cert, &key).await;
    fixture.certificates.reload_if_changed().await.unwrap();
    assert_eq!(fixture.tls.info(), None);
}

#[tokio::test]
async fn verify_refuses_a_missing_txt_record_before_asking_the_ca() {
    let fixture = Fixture::new(false).await;
    let (status, problem) = fixture
        .send("POST", "/api/v1/admin/mail/certificate/verify", None)
        .await;
    assert_eq!(
        (status, problem["code"].as_str()),
        (StatusCode::CONFLICT, Some("no_dns_order"))
    );

    let name = format!("_acme-challenge.{HOSTNAME}");
    fixture
        .mail
        .set_pending_order(&PendingOrder::Dns {
            url: "https://ca.test/order/1".to_owned(),
            hostname: HOSTNAME.to_owned(),
            name: name.clone(),
            value: "expected-value".to_owned(),
            started_at: TimestampMillis::now(),
        })
        .await
        .unwrap();
    fixture.dns.set_txt(&name, &["some-other-value"]);
    let (status, problem) = fixture
        .send("POST", "/api/v1/admin/mail/certificate/verify", None)
        .await;
    assert_eq!(
        (status, problem["code"].as_str()),
        (StatusCode::CONFLICT, Some("dns_record_not_found"))
    );

    // The order stays for the next try, without an error.
    let (status, view) = fixture
        .send("GET", "/api/v1/admin/mail/certificate", None)
        .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(view["source"], "none");
    assert_eq!(
        view["pending"],
        json!({ "method": "dns", "dns_name": name, "dns_value": "expected-value", "started_at": view["pending"]["started_at"] })
    );
    assert_eq!(view["last_error"], Value::Null);

    let (status, view) = fixture
        .send("DELETE", "/api/v1/admin/mail/certificate/order", None)
        .await;
    assert_eq!((status, &view["pending"]), (StatusCode::OK, &Value::Null));
}

#[tokio::test]
async fn reload_loads_a_new_version_and_keeps_the_last_good_certificate() {
    let fixture = Fixture::new(false).await;
    fixture.certificates.reload_if_changed().await.unwrap();
    assert_eq!(fixture.tls.info(), None);

    let (cert, key) = self_signed(&[HOSTNAME]);
    assert_eq!(fixture.store(&cert, &key).await, 1);
    fixture.certificates.reload_if_changed().await.unwrap();
    assert_eq!(fixture.tls.info().unwrap().names, vec![HOSTNAME.to_owned()]);

    let (view_status, view) = fixture
        .send("GET", "/api/v1/admin/mail/certificate", None)
        .await;
    assert_eq!(view_status, StatusCode::OK);
    assert_eq!(view["source"], "orbit");
    assert_eq!(view["active"]["names"], json!([HOSTNAME]));
    assert_eq!(view["active"]["covers_hostname"], true);
    assert_eq!(view["active"]["method"], "http");

    // Version 2 has a key that does not match its certificate: the listener keeps version 1.
    let (other_cert, _) = self_signed(&["mx2.orbit.test"]);
    assert_eq!(fixture.store(&other_cert, &key).await, 2);
    fixture.certificates.reload_if_changed().await.unwrap();
    assert_eq!(fixture.tls.info().unwrap().names, vec![HOSTNAME.to_owned()]);

    let (good_cert, good_key) = self_signed(&["mx3.orbit.test"]);
    assert_eq!(fixture.store(&good_cert, &good_key).await, 3);
    fixture.certificates.reload_if_changed().await.unwrap();
    assert_eq!(
        fixture.tls.info().unwrap().names,
        vec!["mx3.orbit.test".to_owned()]
    );
}

#[tokio::test]
async fn a_cloudflare_token_is_checked_on_the_zone_stored_sealed_and_never_sent_back() {
    let fixture = Fixture::new(false).await;
    let (status, view) = fixture
        .send(
            "PUT",
            "/api/v1/admin/mail/certificate/dns-provider",
            Some(json!({ "provider": "cloudflare", "zone_id": ZONE_ID, "api_token": TOKEN })),
        )
        .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(
        view["dns_provider"],
        json!({ "kind": "cloudflare", "zone_id": ZONE_ID, "zone_name": null })
    );
    assert!(!view.to_string().contains(TOKEN));
    assert_eq!(
        fixture.cloudflare.requests(),
        vec![format!(
            "GET /client/v4/zones/{ZONE_ID}/dns_records?type=TXT&name=_acme-challenge.{HOSTNAME} Bearer {TOKEN}"
        )]
    );
    let sealed = fixture
        .database
        .scalar::<Vec<u8>>("SELECT dns_token_sealed FROM mail_certificate WHERE id = 1")
        .await
        .unwrap();
    assert!(
        !sealed
            .windows(TOKEN.len())
            .any(|window| window == TOKEN.as_bytes())
    );
    let state = fixture.mail.certificate_state().await.unwrap();
    assert_eq!(state.dns.map(|dns| dns.token), Some(TOKEN.to_owned()));
    assert_eq!(
        fixture
            .database
            .scalar::<i64>(
                "SELECT COUNT(*) FROM audit_events WHERE action = 'instance.mail_dns_provider_set'"
            )
            .await
            .unwrap(),
        1
    );

    let (status, view) = fixture
        .send(
            "DELETE",
            "/api/v1/admin/mail/certificate/dns-provider",
            None,
        )
        .await;
    assert_eq!(
        (status, &view["dns_provider"]),
        (StatusCode::OK, &Value::Null)
    );
    assert!(
        fixture
            .mail
            .certificate_state()
            .await
            .unwrap()
            .dns
            .is_none()
    );
}

#[tokio::test]
async fn a_bad_zone_id_or_a_token_cloudflare_refuses_is_not_stored() {
    let fixture = Fixture::new(false).await;
    let put = |zone_id: &'static str| {
        fixture.send(
            "PUT",
            "/api/v1/admin/mail/certificate/dns-provider",
            Some(json!({ "provider": "cloudflare", "zone_id": zone_id, "api_token": TOKEN })),
        )
    };

    let (status, problem) = put("../user/tokens").await;
    assert_eq!(
        (status, problem["code"].as_str()),
        (
            StatusCode::UNPROCESSABLE_ENTITY,
            Some("dns_provider_rejected")
        )
    );
    assert!(fixture.cloudflare.requests().is_empty());

    for refusal in [StatusCode::FORBIDDEN, StatusCode::BAD_REQUEST] {
        fixture.cloudflare.answer("GET", refusal);
        let (status, problem) = put(ZONE_ID).await;
        assert_eq!(
            (status, problem["code"].as_str(), problem["detail"].as_str()),
            (
                StatusCode::UNPROCESSABLE_ENTITY,
                Some("dns_provider_rejected"),
                Some("Cloudflare refused the token. It needs Zone → DNS → Edit for this zone.")
            ),
            "{refusal}"
        );
    }
    assert!(
        fixture
            .mail
            .certificate_state()
            .await
            .unwrap()
            .dns
            .is_none()
    );
}

#[tokio::test]
async fn a_txt_record_a_stopped_order_left_is_deleted_until_cloudflare_confirms() {
    let fixture = Fixture::new(false).await;
    let (status, _) = fixture
        .send(
            "PUT",
            "/api/v1/admin/mail/certificate/dns-provider",
            Some(json!({ "provider": "cloudflare", "zone_id": ZONE_ID, "api_token": TOKEN })),
        )
        .await;
    assert_eq!(status, StatusCode::OK);
    fixture
        .mail
        .set_dns_record_id(Some(RECORD_ID))
        .await
        .unwrap();
    let delete =
        format!("DELETE /client/v4/zones/{ZONE_ID}/dns_records/{RECORD_ID} Bearer {TOKEN}");

    fixture.cloudflare.answer("DELETE", StatusCode::BAD_GATEWAY);
    fixture.certificates.renew_if_due().await.unwrap();
    assert_eq!(fixture.cloudflare.requests().last(), Some(&delete));
    assert_eq!(
        fixture
            .mail
            .certificate_state()
            .await
            .unwrap()
            .dns_record_id
            .as_deref(),
        Some(RECORD_ID)
    );

    // A record that is gone already counts as deleted.
    fixture.cloudflare.answer("DELETE", StatusCode::NOT_FOUND);
    fixture.certificates.renew_if_due().await.unwrap();
    assert_eq!(
        fixture
            .mail
            .certificate_state()
            .await
            .unwrap()
            .dns_record_id,
        None
    );

    fixture
        .mail
        .set_dns_record_id(Some(RECORD_ID))
        .await
        .unwrap();
    fixture.cloudflare.answer("DELETE", StatusCode::OK);
    let (status, _) = fixture
        .send(
            "DELETE",
            "/api/v1/admin/mail/certificate/dns-provider",
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(fixture.cloudflare.requests().last(), Some(&delete));
    let state = fixture.mail.certificate_state().await.unwrap();
    assert!(state.dns.is_none() && state.dns_record_id.is_none());
}

/// Another server's Cloudflare order is still running: its TXT record is not a leftover, so a new
/// request, a host name save or removing Cloudflare waits instead of deleting it.
#[tokio::test]
async fn a_running_cloudflare_order_keeps_its_txt_record() {
    let fixture = Fixture::new(false).await;
    let (status, _) = fixture
        .send(
            "PUT",
            "/api/v1/admin/mail/certificate/dns-provider",
            Some(json!({ "provider": "cloudflare", "zone_id": ZONE_ID, "api_token": TOKEN })),
        )
        .await;
    assert_eq!(status, StatusCode::OK);
    fixture
        .mail
        .set_pending_order(&PendingOrder::Dns {
            url: "https://ca.test/order/1".to_owned(),
            hostname: HOSTNAME.to_owned(),
            name: format!("_acme-challenge.{HOSTNAME}"),
            value: "txt-value".to_owned(),
            started_at: TimestampMillis::now(),
        })
        .await
        .unwrap();
    fixture
        .mail
        .set_dns_record_id(Some(RECORD_ID))
        .await
        .unwrap();
    let requests = fixture.cloudflare.requests().len();

    for (method, path, body) in [
        (
            "POST",
            "/api/v1/admin/mail/certificate",
            Some(json!({ "method": "dns" })),
        ),
        (
            "PUT",
            "/api/v1/admin/mail/hostname",
            Some(json!({ "hostname": "mx2.orbit.test" })),
        ),
        (
            "DELETE",
            "/api/v1/admin/mail/certificate/dns-provider",
            None,
        ),
    ] {
        let (status, body) = fixture.send(method, path, body).await;
        assert_eq!(status, StatusCode::CONFLICT, "{method} {path}");
        assert_eq!(body["code"], "certificate_busy", "{method} {path}");
    }
    assert_eq!(fixture.cloudflare.requests().len(), requests);
    let state = fixture.mail.certificate_state().await.unwrap();
    assert_eq!(state.dns_record_id.as_deref(), Some(RECORD_ID));
    assert!(state.dns.is_some() && state.pending.is_some());
}

/// A certificate for the old host name is replaced at once after the name changes, not when it is due.
#[tokio::test]
async fn a_certificate_for_another_host_name_is_renewed_at_once() {
    let fixture = Fixture::new(false).await;
    let now = TimestampMillis::now().as_millis() / 1000;
    let (cert, key) = self_signed(&[HOSTNAME]);
    fixture
        .mail
        .store_certificate(
            &NewCert {
                cert_pem: &cert,
                key_pem: &key,
                hostname: HOSTNAME,
                not_before: now,
                not_after: now + 90 * DAY,
                method: ChallengeMethod::Http,
            },
            None,
            "test",
            TimestampMillis::now(),
        )
        .await
        .unwrap();

    fixture.certificates.renew_if_due().await.unwrap();
    let state = fixture.mail.certificate_state().await.unwrap();
    assert!(state.last_error.is_none(), "a fresh certificate is kept");

    let (status, _) = fixture
        .send(
            "PUT",
            "/api/v1/admin/mail/hostname",
            Some(json!({ "hostname": "mx2.orbit.test" })),
        )
        .await;
    assert_eq!(status, StatusCode::OK);
    fixture.certificates.renew_if_due().await.unwrap();
    // The fixture's CA does not answer, so the attempt fails, but it was made, and the admins hear of it.
    let state = fixture.mail.certificate_state().await.unwrap();
    assert!(state.last_error.is_some());
    let alerts = fixture.alerts.open().await.unwrap();
    assert_eq!(alerts.len(), 1);
    assert_eq!(alerts[0].kind, AlertKind::CertificateRenewalFailed);
    assert!(
        alerts[0].message.contains("mx2.orbit.test"),
        "{}",
        alerts[0].message
    );
}

/// A certificate that expires within 14 days opens an alert; a renewed one ends it.
#[tokio::test]
async fn a_certificate_that_soon_expires_opens_an_alert() {
    let fixture = Fixture::new(false).await;
    let now = TimestampMillis::now().as_millis() / 1000;
    let (cert, key) = self_signed(&[HOSTNAME]);
    let store = |not_before: i64, not_after: i64| {
        let (mail, cert, key) = (Arc::clone(&fixture.mail), cert.clone(), key.clone());
        async move {
            mail.store_certificate(
                &NewCert {
                    cert_pem: &cert,
                    key_pem: &key,
                    hostname: HOSTNAME,
                    not_before,
                    not_after,
                    method: ChallengeMethod::Http,
                },
                None,
                "test",
                TimestampMillis::now(),
            )
            .await
            .unwrap();
        }
    };
    store(now - 80 * DAY, now + 5 * DAY).await;

    fixture.certificates.renew_if_due().await.unwrap();
    let kinds: Vec<AlertKind> = fixture
        .alerts
        .open()
        .await
        .unwrap()
        .iter()
        .map(|alert| alert.kind)
        .collect();
    assert!(kinds.contains(&AlertKind::CertificateExpiring), "{kinds:?}");

    store(now, now + 90 * DAY).await;
    fixture.certificates.renew_if_due().await.unwrap();
    let kinds: Vec<AlertKind> = fixture
        .alerts
        .open()
        .await
        .unwrap()
        .iter()
        .map(|alert| alert.kind)
        .collect();
    assert!(
        !kinds.contains(&AlertKind::CertificateExpiring),
        "{kinds:?}"
    );
}

/// Replacing or removing Cloudflare deletes a leftover TXT record with the stored token first. A record
/// that Cloudflare does not let Orbit delete is named in the card's error, so the admin can delete it by hand.
#[tokio::test]
async fn a_txt_record_left_when_cloudflare_changes_is_deleted_or_named() {
    let fixture = Fixture::new(false).await;
    let connect = |token: &'static str| {
        let fixture = &fixture;
        async move {
            let (status, _) = fixture
                .send(
                    "PUT",
                    "/api/v1/admin/mail/certificate/dns-provider",
                    Some(
                        json!({ "provider": "cloudflare", "zone_id": ZONE_ID, "api_token": token }),
                    ),
                )
                .await;
            assert_eq!(status, StatusCode::OK);
        }
    };
    let old_delete =
        format!("DELETE /client/v4/zones/{ZONE_ID}/dns_records/{RECORD_ID} Bearer {TOKEN}");
    connect(TOKEN).await;
    fixture
        .mail
        .set_dns_record_id(Some(RECORD_ID))
        .await
        .unwrap();

    // A new token: the record is deleted with the old one.
    connect("cf-new-token_0123456789").await;
    assert!(fixture.cloudflare.requests().contains(&old_delete));
    let state = fixture.mail.certificate_state().await.unwrap();
    assert_eq!(state.dns_record_id, None);
    assert!(fixture.alerts.open().await.unwrap().is_empty());

    // The token was revoked: the record cannot be deleted, so removing Cloudflare names it.
    fixture
        .mail
        .set_dns_record_id(Some(RECORD_ID))
        .await
        .unwrap();
    fixture.cloudflare.answer("DELETE", StatusCode::FORBIDDEN);
    let (status, _) = fixture
        .send(
            "DELETE",
            "/api/v1/admin/mail/certificate/dns-provider",
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK);
    let state = fixture.mail.certificate_state().await.unwrap();
    assert!(state.dns.is_none() && state.dns_record_id.is_none());
    let alerts = fixture.alerts.open().await.unwrap();
    assert_eq!(alerts.len(), 1);
    assert_eq!(alerts[0].kind, AlertKind::DnsRecordLeft);
    assert!(
        alerts[0].message.contains(RECORD_ID),
        "{}",
        alerts[0].message
    );
}

#[tokio::test]
async fn a_saved_host_name_drops_the_order_for_the_old_name_and_reaches_the_views() {
    let fixture = Fixture::new(false).await;
    fixture
        .mail
        .set_pending_order(&PendingOrder::Dns {
            url: "https://ca.test/order/1".to_owned(),
            hostname: HOSTNAME.to_owned(),
            name: format!("_acme-challenge.{HOSTNAME}"),
            value: "expected-value".to_owned(),
            started_at: TimestampMillis::now(),
        })
        .await
        .unwrap();
    let put = |hostname: Value| {
        fixture.send(
            "PUT",
            "/api/v1/admin/mail/hostname",
            Some(json!({ "hostname": hostname })),
        )
    };

    let (status, problem) = put(json!("not a host")).await;
    assert_eq!(
        (status, problem["code"].as_str()),
        (StatusCode::UNPROCESSABLE_ENTITY, Some("hostname_invalid"))
    );

    let (status, view) = put(json!(" MX2.Orbit.test ")).await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(
        (&view["hostname"], &view["pending"]),
        (&json!("mx2.orbit.test"), &Value::Null)
    );
    assert_eq!(
        fixture
            .database
            .scalar::<String>("SELECT mail_hostname FROM instance_settings WHERE id = 1")
            .await
            .unwrap(),
        "mx2.orbit.test"
    );
    let (status, admin) = fixture.send("GET", "/api/v1/admin/mail", None).await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(
        (&admin["hostname"], &admin["hostname_source"]),
        (&json!("mx2.orbit.test"), &json!("settings"))
    );

    let (status, view) = put(Value::Null).await;
    assert_eq!((status, &view["hostname"]), (StatusCode::OK, &Value::Null));
    let (_, admin) = fixture.send("GET", "/api/v1/admin/mail", None).await;
    assert_eq!(admin["hostname_source"], "none");
    assert_eq!(
        fixture
            .database
            .scalar::<i64>(
                "SELECT COUNT(*) FROM audit_events WHERE action IN \
                 ('instance.mail_hostname_set', 'instance.mail_hostname_removed')"
            )
            .await
            .unwrap(),
        3
    );
}

#[tokio::test]
async fn the_host_name_from_the_variable_cannot_be_changed() {
    let fixture =
        Fixture::with_hostname(false, MailHostname::from(Some(HOSTNAME.to_owned()))).await;
    let (status, problem) = fixture
        .send(
            "PUT",
            "/api/v1/admin/mail/hostname",
            Some(json!({ "hostname": "mx2.orbit.test" })),
        )
        .await;
    assert_eq!(
        (status, problem["code"].as_str()),
        (StatusCode::CONFLICT, Some("hostname_from_environment"))
    );
    let (_, admin) = fixture.send("GET", "/api/v1/admin/mail", None).await;
    assert_eq!(
        (&admin["hostname"], &admin["hostname_source"]),
        (&json!(HOSTNAME), &json!("environment"))
    );
}

#[tokio::test]
async fn a_new_host_name_cloudflare_refuses_keeps_the_old_one() {
    let fixture = Fixture::new(false).await;
    let (status, _) = fixture
        .send(
            "PUT",
            "/api/v1/admin/mail/certificate/dns-provider",
            Some(json!({ "provider": "cloudflare", "zone_id": ZONE_ID, "api_token": TOKEN })),
        )
        .await;
    assert_eq!(status, StatusCode::OK);
    fixture.cloudflare.answer("GET", StatusCode::FORBIDDEN);

    let (status, problem) = fixture
        .send(
            "PUT",
            "/api/v1/admin/mail/hostname",
            Some(json!({ "hostname": "mx.other.test" })),
        )
        .await;
    assert_eq!(
        (status, problem["code"].as_str(), problem["detail"].as_str()),
        (
            StatusCode::UNPROCESSABLE_ENTITY,
            Some("dns_provider_rejected"),
            Some(
                "Cloudflare refused the token. It needs Zone → DNS → Edit for this zone. \
                 Remove Cloudflare, or connect the zone of mx.other.test, first."
            )
        )
    );
    assert_eq!(
        fixture.cloudflare.requests().last().map(String::as_str),
        Some(
            format!(
                "GET /client/v4/zones/{ZONE_ID}/dns_records?type=TXT&name=_acme-challenge.mx.other.test Bearer {TOKEN}"
            )
            .as_str()
        )
    );
    assert_eq!(fixture.certificates.hostname().as_deref(), Some(HOSTNAME));
}
