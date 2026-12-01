//! Admin alerts: one open alert per kind, one email per opened alert of an emailing kind (to every installation
//! admin, when a mail server is set), and the Admin → Alerts API.

use std::sync::Arc;
use std::time::Duration;

use axum::body::{Body, to_bytes};
use axum::http::{Request, StatusCode, header};
use orbit_platform::{PasswordService, TestDatabase, TimestampMillis};
use orbit_server::admin_alerts::{AdminAlerts, AlertKind};
use orbit_server::mail::{Mailer, Outbox};
use orbit_server::repositories::identity::{IdentityRepository, SetupRequest};
use orbit_server::workspace_routes::{WorkspaceState, workspace_router};
use serde_json::Value;
use tower::ServiceExt;

struct Fixture {
    _database: TestDatabase,
    alerts: AdminAlerts,
    outbox: Outbox,
    app: axum::Router,
    cookie: String,
}

async fn fixture() -> Fixture {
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
                email: "root@example.com".to_owned(),
                display_name: "Root".to_owned(),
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
    let (mailer, outbox) = Mailer::recording((*database).clone(), "https://orbit.test");
    let alerts = AdminAlerts::new((*database).clone(), Some(mailer.clone()));
    let app = workspace_router(
        WorkspaceState::new(
            Arc::clone(&identity),
            "https://orbit.test".to_owned(),
            orbit_server::auth_routes::CookieMode::secure(),
        )
        .with_mailer(mailer),
    );
    Fixture {
        _database: database,
        alerts,
        outbox,
        app,
        cookie: format!("__Host-orbit_session={}", setup.session.token),
    }
}

impl Fixture {
    async fn call(&self, method: &str, uri: &str) -> (StatusCode, Value) {
        let request = Request::builder()
            .method(method)
            .uri(uri)
            .header(header::COOKIE, &self.cookie)
            .body(Body::empty())
            .unwrap();
        let response = self.app.clone().oneshot(request).await.unwrap();
        let status = response.status();
        let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
        (
            status,
            serde_json::from_slice(&bytes).unwrap_or(Value::Null),
        )
    }

    /// The emails sent so far (`send_later` sends from a task), as `to: subject`.
    async fn sent(&self) -> Vec<String> {
        tokio::time::sleep(Duration::from_millis(50)).await;
        self.outbox
            .lock()
            .unwrap()
            .iter()
            .map(|email| format!("{}: {}", email.to, email.subject))
            .collect()
    }
}

#[tokio::test]
async fn an_alert_emails_the_admins_once_until_it_ends_and_opens_again() {
    let fixture = fixture().await;
    let subject = "root@example.com: An Orbit backup failed";

    fixture
        .alerts
        .raise(
            AlertKind::BackupFailed,
            "The scheduled backup failed: disk full",
        )
        .await;
    fixture
        .alerts
        .raise(
            AlertKind::BackupFailed,
            "The scheduled backup failed: still full",
        )
        .await;
    assert_eq!(fixture.sent().await, [subject]);
    let open = fixture.alerts.open().await.unwrap();
    assert_eq!(open.len(), 1);
    assert_eq!(open[0].message, "The scheduled backup failed: still full");
    let email = fixture.outbox.lock().unwrap()[0].body.clone();
    assert!(
        email.contains("disk full") && email.contains("https://orbit.test/admin/backups"),
        "{email}"
    );

    // A kind that shows only in the app sends nothing.
    fixture
        .alerts
        .raise(
            AlertKind::CertificateExpiring,
            "The mail certificate expires in 3 day(s)",
        )
        .await;
    assert_eq!(fixture.sent().await, [subject]);

    fixture.alerts.resolve(AlertKind::BackupFailed).await;
    fixture
        .alerts
        .raise(AlertKind::BackupFailed, "The scheduled backup failed again")
        .await;
    assert_eq!(fixture.sent().await, [subject, subject]);
}

#[tokio::test]
async fn admins_list_and_dismiss_open_alerts() {
    let fixture = fixture().await;
    let (status, body) = fixture.call("GET", "/api/v1/admin/alerts").await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(body, Value::Array(Vec::new()));

    fixture
        .alerts
        .raise(AlertKind::DnsRecordLeft, "Delete the TXT record by hand")
        .await;
    let (status, body) = fixture.call("GET", "/api/v1/admin/alerts").await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(body[0]["kind"], "dns_record_left");
    assert_eq!(body[0]["message"], "Delete the TXT record by hand");
    assert_eq!(body[0]["link"], "/admin/mail/server");

    let dismiss = "/api/v1/admin/alerts/dns_record_left/dismiss";
    assert_eq!(
        fixture.call("POST", dismiss).await.0,
        StatusCode::NO_CONTENT
    );
    let (status, body) = fixture.call("POST", dismiss).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    assert_eq!(body["code"], "alert_not_found");
    assert_eq!(
        fixture
            .call("POST", "/api/v1/admin/alerts/no_such_kind/dismiss")
            .await
            .0,
        StatusCode::NOT_FOUND
    );
    assert!(fixture.alerts.open().await.unwrap().is_empty());
}
