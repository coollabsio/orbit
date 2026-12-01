//! Problems that the instance admins must know about, also when they do not look at the Admin pages: a failed
//! certificate renewal or backup, a certificate that soon expires, a DNS record Orbit could not delete. Each kind
//! has at most one open alert. The admins see the open alerts in the sidebar and in Admin → Alerts, and get one
//! email when an alert of an emailing kind opens and a mail server is set.

use orbit_platform::{Database, Row, TimestampMillis};
use serde::Serialize;
use utoipa::ToSchema;

use crate::mail::{Mailer, templates};

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, ToSchema)]
#[serde(rename_all = "snake_case")]
pub enum AlertKind {
    /// The daily renewal of the mail certificate failed. Emailed.
    CertificateRenewalFailed,
    /// The mail certificate expires within 14 days.
    CertificateExpiring,
    /// Orbit could not delete its DNS-01 TXT record at Cloudflare. Only an admin can end it (dismiss).
    DnsRecordLeft,
    /// A scheduled backup failed. Emailed.
    BackupFailed,
}

impl AlertKind {
    pub const ALL: [Self; 4] = [
        Self::CertificateRenewalFailed,
        Self::CertificateExpiring,
        Self::DnsRecordLeft,
        Self::BackupFailed,
    ];

    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::CertificateRenewalFailed => "certificate_renewal_failed",
            Self::CertificateExpiring => "certificate_expiring",
            Self::DnsRecordLeft => "dns_record_left",
            Self::BackupFailed => "backup_failed",
        }
    }

    #[must_use]
    pub fn parse(value: &str) -> Option<Self> {
        Self::ALL.into_iter().find(|kind| kind.as_str() == value)
    }

    /// The email subject; `None`: the kind shows only in the app.
    const fn email_subject(self) -> Option<&'static str> {
        match self {
            Self::CertificateRenewalFailed => Some("Orbit could not renew the mail certificate"),
            Self::BackupFailed => Some("An Orbit backup failed"),
            Self::CertificateExpiring | Self::DnsRecordLeft => None,
        }
    }

    /// The page in the web app where the admin fixes it.
    const fn link(self) -> &'static str {
        match self {
            Self::CertificateRenewalFailed | Self::CertificateExpiring | Self::DnsRecordLeft => {
                "/admin/mail/server"
            }
            Self::BackupFailed => "/admin/backups",
        }
    }
}

/// An open alert.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct AdminAlert {
    pub kind: AlertKind,
    /// What happened, for the admin.
    pub message: String,
    /// The web app path where the admin fixes it.
    pub link: String,
    /// When the alert opened (Unix milliseconds).
    pub created_at: i64,
    /// When the problem was seen last (Unix milliseconds).
    pub updated_at: i64,
}

#[derive(Clone)]
pub struct AdminAlerts {
    database: Database,
    mailer: Option<Mailer>,
}

impl AdminAlerts {
    #[must_use]
    pub fn new(database: Database, mailer: Option<Mailer>) -> Self {
        Self { database, mailer }
    }

    /// Opens the alert of `kind`, or updates the message of the open one. The first time an alert of an
    /// emailing kind opens, the admins get an email (once over all servers). A failure is logged: an alert
    /// never changes the result of the work that raised it.
    pub async fn raise(&self, kind: AlertKind, message: &str) {
        if let Err(error) = self.try_raise(kind, message).await {
            tracing::warn!(kind = kind.as_str(), %error, "admin alert not saved");
        }
    }

    async fn try_raise(&self, kind: AlertKind, message: &str) -> Result<(), sqlx::Error> {
        let now = TimestampMillis::now().as_millis();
        let mut transaction = self.database.immediate_transaction().await?;
        sqlx::query(
            "INSERT INTO instance_alerts (kind, message, link, created_at, updated_at) \
             VALUES ($1, $2, $3, $4, $4) \
             ON CONFLICT (kind) DO UPDATE SET message = excluded.message, link = excluded.link, \
             updated_at = excluded.updated_at, \
             created_at = CASE WHEN instance_alerts.resolved_at IS NULL THEN instance_alerts.created_at \
                          ELSE excluded.created_at END, \
             emailed_at = CASE WHEN instance_alerts.resolved_at IS NULL THEN instance_alerts.emailed_at \
                          ELSE NULL END, \
             resolved_at = NULL",
        )
        .bind(kind.as_str())
        .bind(message)
        .bind(kind.link())
        .bind(now)
        .execute(&mut *transaction)
        .await?;
        // one server claims the email of the open alert
        let email = kind.email_subject().is_some()
            && sqlx::query(
                "UPDATE instance_alerts SET emailed_at = $2 WHERE kind = $1 AND emailed_at IS NULL",
            )
            .bind(kind.as_str())
            .bind(now)
            .execute(&mut *transaction)
            .await?
            .rows_affected()
                == 1;
        transaction.commit().await?;
        if email {
            self.email_admins(kind, message).await?;
        }
        Ok(())
    }

    async fn email_admins(&self, kind: AlertKind, message: &str) -> Result<(), sqlx::Error> {
        let (Some(mailer), Some(subject)) = (&self.mailer, kind.email_subject()) else {
            return Ok(());
        };
        if !mailer.enabled().await? {
            return Ok(());
        }
        let emails = sqlx::query_scalar::<_, String>(
            "SELECT email FROM users WHERE installation_admin = 1 AND suspended_at IS NULL \
             AND deleted_at IS NULL ORDER BY email",
        )
        .fetch_all(self.database.pool())
        .await?;
        let url = mailer.link(kind.link());
        for email in &emails {
            mailer.send_later(templates::admin_alert(email, subject, message, &url));
        }
        Ok(())
    }

    /// Ends the open alert of `kind`, when the problem ended. A failure is logged.
    pub async fn resolve(&self, kind: AlertKind) {
        if let Err(error) = self.try_resolve(kind).await {
            tracing::warn!(kind = kind.as_str(), %error, "admin alert not resolved");
        }
    }

    /// Ends the open alert of `kind` (an admin dismissed it). Returns whether one was open.
    pub async fn try_resolve(&self, kind: AlertKind) -> Result<bool, sqlx::Error> {
        let mut transaction = self.database.immediate_transaction().await?;
        let resolved = sqlx::query(
            "UPDATE instance_alerts SET resolved_at = $2 WHERE kind = $1 AND resolved_at IS NULL",
        )
        .bind(kind.as_str())
        .bind(TimestampMillis::now().as_millis())
        .execute(&mut *transaction)
        .await?
        .rows_affected()
            == 1;
        transaction.commit().await?;
        Ok(resolved)
    }

    /// The open alerts, newest first.
    pub async fn open(&self) -> Result<Vec<AdminAlert>, sqlx::Error> {
        let rows = sqlx::query(
            "SELECT kind, message, link, created_at, updated_at FROM instance_alerts \
             WHERE resolved_at IS NULL ORDER BY created_at DESC, kind",
        )
        .fetch_all(self.database.pool())
        .await?;
        Ok(rows
            .iter()
            .filter_map(|row| {
                Some(AdminAlert {
                    kind: AlertKind::parse(&row.get::<String, _>("kind"))?,
                    message: row.get("message"),
                    link: row.get("link"),
                    created_at: row.get("created_at"),
                    updated_at: row.get("updated_at"),
                })
            })
            .collect())
    }
}
