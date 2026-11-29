use std::collections::BTreeMap;
use std::fmt;
use std::fs::File;
use std::io::Read;
use std::net::{IpAddr, Ipv4Addr, SocketAddr};
use std::path::{Path, PathBuf};
use std::str::FromStr;

use axum::http::Uri;
use ipnet::IpNet;
use thiserror::Error;

mod instance;

pub use instance::{
    BackupSchedule, CallRoute, CallsConfig, InstanceConfig, OAuthClientConfig, OidcConfig,
    SmtpConfig, SmtpSecurity, TurnMode, oidc_display_name, oidc_issuer, valid_ice_url,
};

const MAX_SECRET_FILE_BYTES: u64 = 64 * 1024;
const HTTP_PORT_ENV: &str = "ORBIT_PORT";
const HTTP_BIND_ENV: &str = "ORBIT_BIND";
const HTTP_PUBLIC_ORIGIN_ENV: &str = "ORBIT_PUBLIC_ORIGIN";
const HTTP_TRUSTED_PROXIES_ENV: &str = "ORBIT_TRUSTED_PROXIES";
const HTTP_SHUTDOWN_DELAY_ENV: &str = "ORBIT_SHUTDOWN_DELAY_SECONDS";
const HTTP_DEV_NATIVE_REDIRECTS_ENV: &str = "ORBIT_DEV_NATIVE_REDIRECTS";
const ENVIRONMENT_ENV: &str = "ORBIT_ENV";
const DATA_DATABASE_ENV: &str = "ORBIT_DATABASE_PATH";
const DATA_DATABASE_URL_ENV: &str = "ORBIT_DATABASE_URL";
const DATA_DATABASE_MAX_CONNECTIONS_ENV: &str = "ORBIT_DATABASE_MAX_CONNECTIONS";
const DATA_WRITE_LOCK_ENV: &str = "ORBIT_WRITE_LOCK";
const DATA_ATTACHMENTS_ENV: &str = "ORBIT_ATTACHMENTS_PATH";
const DATA_BACKUPS_ENV: &str = "ORBIT_BACKUPS_PATH";
const JOBS_CONCURRENCY_ENV: &str = "ORBIT_JOBS_CONCURRENCY";
const UPLOADS_MAX_FILE_BYTES_ENV: &str = "ORBIT_UPLOAD_MAX_FILE_BYTES";
const UPLOADS_MAX_REQUEST_BYTES_ENV: &str = "ORBIT_UPLOAD_MAX_REQUEST_BYTES";
const METRICS_LISTEN_ENV: &str = "ORBIT_METRICS_LISTEN";
const UPDATE_CHECK_ENV: &str = "ORBIT_UPDATE_CHECK";
const RATE_LIMITS_ENV_PREFIX: &str = "ORBIT_RATE_LIMIT_";
const APP_KEY_ENV: &str = "ORBIT_APP_KEY";
const APP_KEY_FILE_ENV: &str = "ORBIT_APP_KEY_FILE";
const MAIL_ENABLED_ENV: &str = "ORBIT_MAIL_ENABLED";
const MAIL_HOSTNAME_ENV: &str = "ORBIT_MAIL_HOSTNAME";
const MAIL_SMTP_BIND_ENV: &str = "ORBIT_MAIL_SMTP_BIND";
const MAIL_SMTP_PORT_ENV: &str = "ORBIT_MAIL_SMTP_PORT";
const MAIL_MODE_ENV: &str = "ORBIT_MAIL_MODE";
const MAIL_RELAY_CIDRS_ENV: &str = "ORBIT_MAIL_RELAY_CIDRS";
const MAIL_RELAY_AUTHSERV_ID_ENV: &str = "ORBIT_MAIL_RELAY_AUTHSERV_ID";
const MAIL_PROXY_CIDRS_ENV: &str = "ORBIT_MAIL_PROXY_CIDRS";
const MAIL_TLS_CERT_ENV: &str = "ORBIT_MAIL_TLS_CERT";
const MAIL_TLS_KEY_ENV: &str = "ORBIT_MAIL_TLS_KEY";
const MAIL_MAX_MESSAGE_BYTES_ENV: &str = "ORBIT_MAIL_MAX_MESSAGE_BYTES";
const MAIL_DNS_RESOLVER_ENV: &str = "ORBIT_MAIL_DNS_RESOLVER";
const MAIL_CONTENT_ORIGIN_ENV: &str = "ORBIT_MAIL_CONTENT_ORIGIN";
const MAIL_ACME_DIRECTORY_ENV: &str = "ORBIT_MAIL_ACME_DIRECTORY";
const MAIL_ACME_ROOT_CA_ENV: &str = "ORBIT_MAIL_ACME_ROOT_CA";
/// Let's Encrypt production.
const DEFAULT_ACME_DIRECTORY: &str = "https://acme-v02.api.letsencrypt.org/directory";
/// The default Docker bridge gateway: every container on the bridge seems to connect from it.
const DOCKER_GATEWAY: IpAddr = IpAddr::V4(Ipv4Addr::new(172, 17, 0, 1));
const CLOUD_ENV: &str = "ORBIT_CLOUD";
const STRIPE_SECRET_KEY_ENV: &str = "ORBIT_STRIPE_SECRET_KEY";
const STRIPE_SECRET_KEY_FILE_ENV: &str = "ORBIT_STRIPE_SECRET_KEY_FILE";
const STRIPE_WEBHOOK_SECRET_ENV: &str = "ORBIT_STRIPE_WEBHOOK_SECRET";
const STRIPE_WEBHOOK_SECRET_FILE_ENV: &str = "ORBIT_STRIPE_WEBHOOK_SECRET_FILE";
const STRIPE_PRICES_ENV: &str = "ORBIT_STRIPE_PRICES";
const TRIAL_DAYS_ENV: &str = "ORBIT_TRIAL_DAYS";
const TRIAL_TASKS_ENV: &str = "ORBIT_TRIAL_TASKS";
const TRIAL_PAGES_ENV: &str = "ORBIT_TRIAL_PAGES";
const TRIAL_MEMBERS_ENV: &str = "ORBIT_TRIAL_MEMBERS";
const APNS_KEY_ENV: &str = "ORBIT_APNS_KEY";
const APNS_KEY_FILE_ENV: &str = "ORBIT_APNS_KEY_FILE";
const APNS_KEY_ID_ENV: &str = "ORBIT_APNS_KEY_ID";
const APNS_TEAM_ID_ENV: &str = "ORBIT_APNS_TEAM_ID";
const APNS_TOPIC_ENV: &str = "ORBIT_APNS_TOPIC";
const FCM_SERVICE_ACCOUNT_ENV: &str = "ORBIT_FCM_SERVICE_ACCOUNT";
const FCM_SERVICE_ACCOUNT_FILE_ENV: &str = "ORBIT_FCM_SERVICE_ACCOUNT_FILE";
/// The bundle id of the Orbit iOS app.
const APNS_DEFAULT_TOPIC: &str = "io.coollabs.orbit";
const STRIPE_API_BASE: &str = "https://api.stripe.com";
/// Variables that scripts and tests use, not the server.
const IGNORED_ENV_PREFIXES: [&str; 2] = ["ORBIT_DEV_", "ORBIT_TEST_"];

#[derive(Clone, Debug, Default, Eq, PartialEq)]
pub struct Config {
    pub environment: EnvironmentMode,
    pub http: HttpConfig,
    pub data: DataConfig,
    pub jobs: JobsConfig,
    pub uploads: UploadConfig,
    pub metrics: MetricsConfig,
    pub rate_limits: RateLimitConfig,
    pub mail: MailConfig,
    /// The key for secrets saved in the database (`ORBIT_APP_KEY`). Required: [`Config::validate`]
    /// refuses a configuration without it.
    pub app_key: Option<AppKey>,
    /// Stripe billing for Orbit Cloud (`ORBIT_CLOUD=true`); `None` on a self-hosted server.
    pub billing: Option<BillingConfig>,
    /// Native iOS pushes through Apple's push service (`ORBIT_APNS_*`); `None` when the key is not
    /// set: browsers still get Web Push.
    pub apns: Option<ApnsConfig>,
    /// Native Android pushes through Firebase Cloud Messaging (`ORBIT_FCM_SERVICE_ACCOUNT`);
    /// `None` when it is not set.
    pub fcm: Option<FcmConfig>,
    /// Instance settings from the environment (`ORBIT_SMTP_*`, `ORBIT_S3_*`, …): each one replaces the value
    /// saved in Admin.
    pub instance: InstanceConfig,
    /// `ORBIT_UPDATE_CHECK=false`: the server does not ask the coolLabs CDN for the latest Orbit version.
    pub no_update_check: bool,
}

/// The server's identity towards APNs: a token signing key (`.p8`) of the Apple developer team.
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct ApnsConfig {
    /// The PEM text of the `.p8` key (PKCS#8, P-256).
    pub key: Secret,
    /// The 10-character id of the key.
    pub key_id: String,
    /// The 10-character id of the Apple developer team.
    pub team_id: String,
    /// The bundle id of the app (`apns-topic`).
    pub topic: String,
}

/// The server's identity towards FCM: the JSON key of a Google service account of the Firebase
/// project. The server checks it when it starts.
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct FcmConfig {
    pub service_account: Secret,
}

/// The APNs variables, collected before they are checked together.
#[derive(Default)]
struct ApnsEnvironment {
    key: Option<String>,
    key_id: Option<String>,
    team_id: Option<String>,
    topic: Option<String>,
}

impl ApnsEnvironment {
    /// `None` when none of the key, its id and the team id is set; all three, or an error.
    fn into_config(self) -> Result<Option<ApnsConfig>, ConfigError> {
        let missing = [
            (APNS_KEY_ENV, self.key.is_none()),
            (APNS_KEY_ID_ENV, self.key_id.is_none()),
            (APNS_TEAM_ID_ENV, self.team_id.is_none()),
        ];
        if missing.iter().all(|(_, missing)| *missing) {
            return Ok(None);
        }
        if let Some((key, _)) = missing.iter().find(|(_, missing)| *missing) {
            return Err(ConfigError::InvalidSetting {
                key,
                detail: "ORBIT_APNS_KEY, ORBIT_APNS_KEY_ID and ORBIT_APNS_TEAM_ID are set together"
                    .to_owned(),
            });
        }
        Ok(Some(ApnsConfig {
            key: Secret::new(self.key.unwrap_or_default()),
            key_id: self.key_id.unwrap_or_default(),
            team_id: self.team_id.unwrap_or_default(),
            topic: self
                .topic
                .filter(|topic| !topic.is_empty())
                .unwrap_or_else(|| APNS_DEFAULT_TOPIC.to_owned()),
        }))
    }
}

#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub enum EnvironmentMode {
    #[default]
    Unspecified,
    Development,
    Production,
}

impl FromStr for EnvironmentMode {
    type Err = ();

    fn from_str(value: &str) -> Result<Self, Self::Err> {
        match value {
            "development" => Ok(Self::Development),
            "production" => Ok(Self::Production),
            _ => Err(()),
        }
    }
}

impl EnvironmentMode {
    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Unspecified => "unspecified",
            Self::Development => "development",
            Self::Production => "production",
        }
    }
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub struct HttpConfig {
    pub bind: IpAddr,
    pub port: u16,
    pub public_origin: String,
    pub trusted_proxies: Vec<IpNet>,
    /// How long the server still serves after a stop signal while `/health/ready` reports 503,
    /// so a load balancer takes it out first.
    pub shutdown_delay_seconds: u64,
    /// Extra redirect URIs a native sign-in may return to, besides `orbit://auth/callback`
    /// (`ORBIT_DEV_NATIVE_REDIRECTS`, comma-separated), for Expo Go. Refused in production.
    pub dev_native_redirects: Vec<String>,
}

impl Default for HttpConfig {
    fn default() -> Self {
        Self {
            bind: IpAddr::V4(Ipv4Addr::LOCALHOST),
            port: 8080,
            public_origin: "http://127.0.0.1:8080".to_owned(),
            trusted_proxies: Vec::new(),
            shutdown_delay_seconds: 0,
            dev_native_redirects: Vec::new(),
        }
    }
}

impl HttpConfig {
    #[must_use]
    pub const fn listen_addr(&self) -> SocketAddr {
        SocketAddr::new(self.bind, self.port)
    }
}

#[derive(Clone, Eq, PartialEq)]
pub struct DataConfig {
    /// The SQLite database; with `database_url` only the directory that holds `app.key`.
    pub database: PathBuf,
    /// A Postgres URL (`postgres://user:password@host/database`) used instead of SQLite.
    pub database_url: Option<String>,
    /// The size of each database pool; `None` uses 5 for SQLite and 20 for Postgres.
    pub max_connections: Option<u32>,
    /// Postgres only: `global` makes every write transaction take the global write lock.
    pub write_lock: crate::WriteLockMode,
    pub attachments: PathBuf,
    pub backups: PathBuf,
}

impl Default for DataConfig {
    fn default() -> Self {
        Self {
            database: PathBuf::from("data/orbit.sqlite"),
            database_url: None,
            max_connections: None,
            write_lock: crate::WriteLockMode::default(),
            attachments: PathBuf::from("data/attachments"),
            backups: PathBuf::from("backups"),
        }
    }
}

impl fmt::Debug for DataConfig {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter
            .debug_struct("DataConfig")
            .field("database", &self.database)
            .field(
                "database_url",
                &self.database_url.as_deref().map(redact_database_url),
            )
            .field("max_connections", &self.max_connections)
            .field("write_lock", &self.write_lock)
            .field("attachments", &self.attachments)
            .field("backups", &self.backups)
            .finish()
    }
}

/// `url` with its password replaced, for logs and error messages.
#[must_use]
pub fn redact_database_url(url: &str) -> String {
    match url::Url::parse(url) {
        Ok(mut parsed) => {
            if parsed.password().is_some() {
                let _ = parsed.set_password(Some("REDACTED"));
            }
            parsed.into()
        }
        Err(_) => "[invalid database URL]".to_owned(),
    }
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub struct JobsConfig {
    pub concurrency: usize,
}

impl Default for JobsConfig {
    fn default() -> Self {
        Self { concurrency: 4 }
    }
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub struct UploadConfig {
    pub max_file_bytes: u64,
    pub max_request_bytes: u64,
}

impl Default for UploadConfig {
    fn default() -> Self {
        Self {
            max_file_bytes: 25 * 1024 * 1024,
            max_request_bytes: 100 * 1024 * 1024,
        }
    }
}

#[derive(Clone, Debug, Default, Eq, PartialEq)]
pub struct MetricsConfig {
    pub listen: Option<SocketAddr>,
}

/// `ORBIT_MAIL_*`: the SMTP listener that receives mail for verified domains.
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct MailConfig {
    pub enabled: bool,
    /// The name for `EHLO`, the MX target and the certificate check. Required when enabled.
    pub hostname: Option<String>,
    pub smtp_bind: IpAddr,
    pub smtp_port: u16,
    pub mode: MailMode,
    /// Relay mode: the only sources that can connect.
    pub relay_cidrs: Vec<IpNet>,
    /// Relay mode: the `authserv-id` of the relay's `Authentication-Results` header, the only one Orbit trusts.
    pub relay_authserv_id: Option<String>,
    /// Sources that can send a PROXY protocol v2 header.
    pub proxy_cidrs: Vec<IpNet>,
    /// The listener's certificate files. Without them, the certificate comes from Admin → Mail (ACME).
    pub tls_cert: Option<PathBuf>,
    pub tls_key: Option<PathBuf>,
    /// The ACME directory for the listener's certificate.
    pub acme_directory: String,
    /// An extra trusted root (PEM file) for the ACME directory: a private CA, or Pebble in tests.
    pub acme_root_ca: Option<PathBuf>,
    /// The raw message size limit.
    pub max_message_bytes: u64,
    /// The DNS resolver for the checks; the system resolver when not set.
    pub dns_resolver: Option<SocketAddr>,
    /// A separate origin for HTML views and attachments.
    pub content_origin: Option<String>,
}

impl Default for MailConfig {
    fn default() -> Self {
        Self {
            enabled: false,
            hostname: None,
            smtp_bind: IpAddr::V4(Ipv4Addr::UNSPECIFIED),
            smtp_port: 2525,
            mode: MailMode::Relay,
            relay_cidrs: Vec::new(),
            relay_authserv_id: None,
            proxy_cidrs: Vec::new(),
            tls_cert: None,
            tls_key: None,
            acme_directory: DEFAULT_ACME_DIRECTORY.to_owned(),
            acme_root_ca: None,
            max_message_bytes: 50 * 1024 * 1024,
            dns_resolver: None,
            content_origin: None,
        }
    }
}

impl MailConfig {
    fn validate(&self) -> Result<(), ConfigError> {
        let invalid = |key, detail: &str| {
            Err(ConfigError::InvalidSetting {
                key,
                detail: detail.to_owned(),
            })
        };
        if self.max_message_bytes < 1024 * 1024 {
            return invalid(
                MAIL_MAX_MESSAGE_BYTES_ENV,
                "must be at least 1048576 (1 MiB)",
            );
        }
        if let Some(origin) = &self.content_origin
            && !is_http_origin(origin)
        {
            return invalid(
                MAIL_CONTENT_ORIGIN_ENV,
                "must be an absolute http or https origin without a path or query",
            );
        }
        if self
            .relay_cidrs
            .iter()
            .any(|cidr| cidr.prefix_len() == 0 || cidr.contains(&DOCKER_GATEWAY))
        {
            return invalid(
                MAIL_RELAY_CIDRS_ENV,
                "cannot contain the Docker gateway 172.17.0.1: every container would count as the relay",
            );
        }
        match (&self.tls_cert, &self.tls_key) {
            (Some(_), None) => {
                return invalid(MAIL_TLS_KEY_ENV, "is required with ORBIT_MAIL_TLS_CERT");
            }
            (None, Some(_)) => {
                return invalid(MAIL_TLS_CERT_ENV, "is required with ORBIT_MAIL_TLS_KEY");
            }
            _ => {}
        }
        if !self.acme_directory.starts_with("https://") {
            return invalid(MAIL_ACME_DIRECTORY_ENV, "must be an https URL");
        }
        if !self.enabled {
            return Ok(());
        }
        if self.hostname.as_deref().is_none_or(str::is_empty) {
            return invalid(
                MAIL_HOSTNAME_ENV,
                "is required when ORBIT_MAIL_ENABLED=true",
            );
        }
        match self.mode {
            MailMode::Relay if self.relay_cidrs.is_empty() => {
                invalid(MAIL_RELAY_CIDRS_ENV, "is required in relay mode")
            }
            MailMode::Relay if self.relay_authserv_id.as_deref().is_none_or(str::is_empty) => {
                invalid(MAIL_RELAY_AUTHSERV_ID_ENV, "is required in relay mode")
            }
            _ => Ok(()),
        }
    }
}

/// How mail reaches the listener (`ORBIT_MAIL_MODE`).
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub enum MailMode {
    /// A relay in front of Orbit receives the mail and checks it.
    #[default]
    Relay,
    /// Senders connect to Orbit and Orbit checks the mail.
    Direct,
}

impl FromStr for MailMode {
    type Err = ();

    fn from_str(value: &str) -> Result<Self, Self::Err> {
        match value {
            "relay" => Ok(Self::Relay),
            "direct" => Ok(Self::Direct),
            _ => Err(()),
        }
    }
}

impl MailMode {
    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Relay => "relay",
            Self::Direct => "direct",
        }
    }
}

/// `ORBIT_RATE_LIMIT_<FIELD>`. The `*_per_minute` limits apply to each client IP address, each credential
/// (session or token) and, multiplied by `workspace_multiplier`, each workspace. The email limits
/// hold for every server of the database.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct RateLimitConfig {
    pub authentication_per_minute: u32,
    pub recovery_per_minute: u32,
    pub invitation_per_minute: u32,
    pub upload_per_minute: u32,
    pub general_per_minute: u32,
    pub workspace_multiplier: u32,
    /// The time between two registration or password reset emails to one address.
    pub account_email_cooldown_seconds: u32,
    /// Registration and password reset emails to one address in 24 hours.
    pub account_emails_per_day: u32,
    pub invitation_emails_per_workspace_per_day: u32,
    pub invitation_emails_per_inviter_per_day: u32,
}

impl Default for RateLimitConfig {
    fn default() -> Self {
        Self {
            authentication_per_minute: 30,
            recovery_per_minute: 10,
            invitation_per_minute: 60,
            upload_per_minute: 120,
            general_per_minute: 600,
            workspace_multiplier: 10,
            account_email_cooldown_seconds: 60,
            account_emails_per_day: 5,
            invitation_emails_per_workspace_per_day: 100,
            invitation_emails_per_inviter_per_day: 50,
        }
    }
}

impl RateLimitConfig {
    /// The setting named `name` (the lowercase rest of its `ORBIT_RATE_LIMIT_` variable).
    fn setting_mut(&mut self, name: &str) -> Option<&mut u32> {
        Some(match name {
            "authentication_per_minute" => &mut self.authentication_per_minute,
            "recovery_per_minute" => &mut self.recovery_per_minute,
            "invitation_per_minute" => &mut self.invitation_per_minute,
            "upload_per_minute" => &mut self.upload_per_minute,
            "general_per_minute" => &mut self.general_per_minute,
            "workspace_multiplier" => &mut self.workspace_multiplier,
            "account_email_cooldown_seconds" => &mut self.account_email_cooldown_seconds,
            "account_emails_per_day" => &mut self.account_emails_per_day,
            "invitation_emails_per_workspace_per_day" => {
                &mut self.invitation_emails_per_workspace_per_day
            }
            "invitation_emails_per_inviter_per_day" => {
                &mut self.invitation_emails_per_inviter_per_day
            }
            _ => return None,
        })
    }

    fn validate(&self) -> Result<(), ConfigError> {
        let invalid = |key, detail: &str| {
            Err(ConfigError::InvalidSetting {
                key,
                detail: detail.to_owned(),
            })
        };
        let per_minute = [
            self.authentication_per_minute,
            self.recovery_per_minute,
            self.invitation_per_minute,
            self.upload_per_minute,
            self.general_per_minute,
        ];
        if per_minute.contains(&0) {
            return invalid(
                "ORBIT_RATE_LIMIT_*",
                "all endpoint-class limits must be positive",
            );
        }
        if per_minute.into_iter().any(|limit| limit > 1_000_000) {
            return invalid(
                "ORBIT_RATE_LIMIT_*",
                "endpoint-class limits cannot exceed 1000000 per minute",
            );
        }
        if !(1..=1_000).contains(&self.workspace_multiplier) {
            return invalid(
                "ORBIT_RATE_LIMIT_WORKSPACE_MULTIPLIER",
                "must be between 1 and 1000",
            );
        }
        if self.account_email_cooldown_seconds > 86_400 {
            return invalid(
                "ORBIT_RATE_LIMIT_ACCOUNT_EMAIL_COOLDOWN_SECONDS",
                "cannot exceed 86400 seconds",
            );
        }
        let per_day = [
            self.account_emails_per_day,
            self.invitation_emails_per_workspace_per_day,
            self.invitation_emails_per_inviter_per_day,
        ];
        if per_day
            .into_iter()
            .any(|limit| !(1..=100_000).contains(&limit))
        {
            return invalid(
                "ORBIT_RATE_LIMIT_*",
                "daily email limits must be between 1 and 100000",
            );
        }
        Ok(())
    }
}

/// The 32-byte key that encrypts secrets saved in the database. Set as base64 in `ORBIT_APP_KEY`.
#[derive(Clone, Copy, Eq, PartialEq)]
pub struct AppKey([u8; 32]);

impl AppKey {
    #[must_use]
    pub const fn new(bytes: [u8; 32]) -> Self {
        Self(bytes)
    }

    #[must_use]
    pub const fn bytes(&self) -> &[u8; 32] {
        &self.0
    }
}

impl FromStr for AppKey {
    type Err = ();

    fn from_str(value: &str) -> Result<Self, Self::Err> {
        use base64::Engine as _;

        base64::engine::general_purpose::STANDARD
            .decode(value.trim())
            .ok()
            .and_then(|bytes| <[u8; 32]>::try_from(bytes).ok())
            .map(Self)
            .ok_or(())
    }
}

impl fmt::Debug for AppKey {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("[REDACTED]")
    }
}

/// Orbit Cloud billing: every workspace needs a Stripe subscription to write.
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct BillingConfig {
    pub secret_key: Secret,
    pub webhook_secret: Secret,
    /// The plans offered, in `ORBIT_STRIPE_PRICES` order. Never empty, keys are unique.
    pub plans: Vec<Plan>,
    /// The Stripe API. Only tests change it.
    pub api_base: url::Url,
    pub trial: TrialConfig,
}

/// The trial of a workspace without a subscription: its length from the workspace's creation and
/// what it may hold (`ORBIT_TRIAL_*`).
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct TrialConfig {
    /// 0 to 365; 0 means no trial: a new workspace is read-only until it subscribes.
    pub days: u32,
    /// Tasks not in the trash.
    pub tasks: i64,
    /// Pages not in the trash.
    pub pages: i64,
    /// Members and pending invitations, the owner included, so at least 1.
    pub members: i64,
}

impl Default for TrialConfig {
    fn default() -> Self {
        Self {
            days: 7,
            tasks: 50,
            pages: 20,
            members: 3,
        }
    }
}

impl TrialConfig {
    /// The trial length in milliseconds.
    #[must_use]
    pub const fn millis(&self) -> i64 {
        self.days as i64 * 24 * 60 * 60 * 1000
    }

    fn validate(&self) -> Result<(), ConfigError> {
        let invalid = |key, detail: &str| {
            Err(ConfigError::InvalidSetting {
                key,
                detail: detail.to_owned(),
            })
        };
        if self.days > 365 {
            return invalid(TRIAL_DAYS_ENV, "must be 0 to 365 days");
        }
        if self.tasks < 0 {
            return invalid(TRIAL_TASKS_ENV, "must be 0 or more");
        }
        if self.pages < 0 {
            return invalid(TRIAL_PAGES_ENV, "must be 0 or more");
        }
        if self.members < 1 {
            return invalid(TRIAL_MEMBERS_ENV, "must be 1 or more (the owner counts)");
        }
        Ok(())
    }
}

impl BillingConfig {
    #[must_use]
    pub fn new(secret_key: Secret, webhook_secret: Secret, plans: Vec<Plan>) -> Self {
        Self {
            secret_key,
            webhook_secret,
            plans,
            api_base: url::Url::parse(STRIPE_API_BASE).expect("the Stripe API base is a URL"),
            trial: TrialConfig::default(),
        }
    }

    #[must_use]
    pub fn plan(&self, key: &str) -> Option<&Plan> {
        self.plans.iter().find(|plan| plan.key == key)
    }

    #[must_use]
    pub fn plan_for_price(&self, price_id: &str) -> Option<&Plan> {
        self.plans.iter().find(|plan| plan.price_id == price_id)
    }

    fn validate(&self) -> Result<(), ConfigError> {
        let invalid = |detail: String| {
            Err(ConfigError::InvalidSetting {
                key: STRIPE_PRICES_ENV,
                detail,
            })
        };
        if self.plans.is_empty() {
            return invalid("must name at least one plan".to_owned());
        }
        for (index, plan) in self.plans.iter().enumerate() {
            if !valid_plan_key(&plan.key) {
                return invalid(format!(
                    "plan key {:?} must be 1 to 32 lowercase letters, digits or hyphens",
                    plan.key
                ));
            }
            if plan.price_id.is_empty() || plan.price_id.contains(char::is_whitespace) {
                return invalid(format!("plan {:?} needs a Stripe price id", plan.key));
            }
            if self.plans[..index]
                .iter()
                .any(|other| other.key == plan.key)
            {
                return invalid(format!("plan {:?} is listed twice", plan.key));
            }
            if self.plans[..index]
                .iter()
                .any(|other| other.price_id == plan.price_id)
            {
                return invalid(format!("price {:?} is listed twice", plan.price_id));
            }
        }
        if self.secret_key.expose().is_empty() {
            return Err(ConfigError::InvalidSetting {
                key: STRIPE_SECRET_KEY_ENV,
                detail: "must not be empty".to_owned(),
            });
        }
        if self.webhook_secret.expose().is_empty() {
            return Err(ConfigError::InvalidSetting {
                key: STRIPE_WEBHOOK_SECRET_ENV,
                detail: "must not be empty".to_owned(),
            });
        }
        self.trial.validate()
    }
}

/// A plan a workspace can subscribe to: its key in Orbit and its Stripe price.
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct Plan {
    pub key: String,
    pub price_id: String,
}

fn valid_plan_key(key: &str) -> bool {
    (1..=32).contains(&key.len())
        && key
            .bytes()
            .all(|byte| byte.is_ascii_lowercase() || byte.is_ascii_digit() || byte == b'-')
}

/// A secret string (an API key) that `Debug` never prints.
#[derive(Clone, Eq, PartialEq)]
pub struct Secret(String);

impl Secret {
    #[must_use]
    pub fn new(value: impl Into<String>) -> Self {
        Self(value.into())
    }

    #[must_use]
    pub fn expose(&self) -> &str {
        &self.0
    }
}

impl fmt::Debug for Secret {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("[REDACTED]")
    }
}

/// The billing variables, collected before they are checked together.
#[derive(Default)]
struct BillingEnvironment {
    cloud: bool,
    secret_key: Option<String>,
    webhook_secret: Option<String>,
    prices: Option<String>,
    trial_days: Option<String>,
    trial_tasks: Option<String>,
    trial_pages: Option<String>,
    trial_members: Option<String>,
}

impl BillingEnvironment {
    fn into_config(self) -> Result<Option<BillingConfig>, ConfigError> {
        let missing = |key: &'static str| ConfigError::InvalidSetting {
            key,
            detail: "is required when ORBIT_CLOUD is true".to_owned(),
        };
        if !self.cloud {
            let set = [
                (STRIPE_SECRET_KEY_ENV, self.secret_key.is_some()),
                (STRIPE_WEBHOOK_SECRET_ENV, self.webhook_secret.is_some()),
                (STRIPE_PRICES_ENV, self.prices.is_some()),
                (TRIAL_DAYS_ENV, self.trial_days.is_some()),
                (TRIAL_TASKS_ENV, self.trial_tasks.is_some()),
                (TRIAL_PAGES_ENV, self.trial_pages.is_some()),
                (TRIAL_MEMBERS_ENV, self.trial_members.is_some()),
            ];
            return match set.into_iter().find(|(_, set)| *set) {
                Some((key, _)) => Err(ConfigError::InvalidSetting {
                    key,
                    detail: "is only used with ORBIT_CLOUD=true".to_owned(),
                }),
                None => Ok(None),
            };
        }
        let secret_key = self
            .secret_key
            .ok_or_else(|| missing(STRIPE_SECRET_KEY_ENV))?;
        let webhook_secret = self
            .webhook_secret
            .ok_or_else(|| missing(STRIPE_WEBHOOK_SECRET_ENV))?;
        let prices = self.prices.ok_or_else(|| missing(STRIPE_PRICES_ENV))?;
        let plans = prices
            .split(',')
            .map(str::trim)
            .filter(|entry| !entry.is_empty())
            .map(|entry| {
                let (key, price_id) =
                    entry
                        .split_once(':')
                        .ok_or_else(|| ConfigError::InvalidSetting {
                            key: STRIPE_PRICES_ENV,
                            detail: format!("{entry:?} must be plan:price_id"),
                        })?;
                Ok(Plan {
                    key: key.trim().to_owned(),
                    price_id: price_id.trim().to_owned(),
                })
            })
            .collect::<Result<Vec<_>, ConfigError>>()?;
        let defaults = TrialConfig::default();
        let trial = TrialConfig {
            days: parse_trial(TRIAL_DAYS_ENV, self.trial_days, defaults.days)?,
            tasks: parse_trial(TRIAL_TASKS_ENV, self.trial_tasks, defaults.tasks)?,
            pages: parse_trial(TRIAL_PAGES_ENV, self.trial_pages, defaults.pages)?,
            members: parse_trial(TRIAL_MEMBERS_ENV, self.trial_members, defaults.members)?,
        };
        Ok(Some(BillingConfig {
            trial,
            ..BillingConfig::new(
                Secret::new(secret_key.trim()),
                Secret::new(webhook_secret.trim()),
                plans,
            )
        }))
    }
}

fn parse_trial<T: std::str::FromStr>(
    key: &'static str,
    value: Option<String>,
    default: T,
) -> Result<T, ConfigError> {
    value.map_or(Ok(default), |value| {
        value
            .trim()
            .parse()
            .map_err(|_| ConfigError::InvalidSetting {
                key,
                detail: format!("{value:?} must be a whole number"),
            })
    })
}

#[derive(Debug, Error)]
pub enum ConfigError {
    #[error("invalid value for {key}: {value}")]
    InvalidEnvironment { key: String, value: String },
    #[error("invalid configuration setting {key}: {detail}")]
    InvalidSetting { key: &'static str, detail: String },
    #[error("unknown Orbit environment setting {0}")]
    UnknownEnvironment(String),
    #[error("both {key} and {key}_FILE are set")]
    AmbiguousSecret { key: String },
    #[error("failed to read secret for {key} from {path}: {source}")]
    ReadSecret {
        key: String,
        path: PathBuf,
        #[source]
        source: std::io::Error,
    },
    #[error("secret file for {key} is not a regular file: {path}")]
    SecretNotFile { key: String, path: PathBuf },
    #[error("secret file for {key} exceeds {MAX_SECRET_FILE_BYTES} bytes: {path}")]
    SecretTooLarge { key: String, path: PathBuf },
    #[error("secret file for {key} is not valid UTF-8: {path}")]
    SecretNotUtf8 { key: String, path: PathBuf },
}

impl Config {
    pub fn from_environment(env: BTreeMap<String, String>) -> Result<Self, ConfigError> {
        let mut config = Self::default();
        apply_environment(&mut config, &env)?;
        if !env.contains_key(HTTP_PUBLIC_ORIGIN_ENV) {
            config.http.public_origin = default_public_origin(config.http.bind, config.http.port);
        }
        config.validate()?;
        Ok(config)
    }

    /// Settings that are valid but unsafe on most networks. `orbit serve` logs each one at startup.
    #[must_use]
    pub fn warnings(&self) -> Vec<String> {
        let mut warnings = Vec::new();
        for proxy in &self.http.trusted_proxies {
            if proxy.prefix_len() == 0 {
                warnings.push(format!(
                    "{HTTP_TRUSTED_PROXIES_ENV} contains {proxy}, which trusts every address: anyone \
                     who reaches the port directly can fake their IP address (and get around rate \
                     limits) and HTTPS. List only the reverse proxy addresses."
                ));
            }
        }
        if let Some(address) = self.metrics.listen
            && !address.ip().is_loopback()
        {
            warnings.push(format!(
                "{METRICS_LISTEN_ENV}={address} is not a loopback address: /metrics has no \
                 authentication, so only the monitoring network may reach it."
            ));
        }
        warnings
    }

    pub fn validate(&self) -> Result<(), ConfigError> {
        if !is_http_origin(&self.http.public_origin) {
            return Err(ConfigError::InvalidSetting {
                key: HTTP_PUBLIC_ORIGIN_ENV,
                detail: "must be an absolute http or https origin without a path or query"
                    .to_owned(),
            });
        }
        match self.environment {
            EnvironmentMode::Unspecified => {
                return Err(ConfigError::InvalidSetting {
                    key: ENVIRONMENT_ENV,
                    detail: "must be explicitly set to development or production".to_owned(),
                });
            }
            EnvironmentMode::Development if !self.http.bind.is_loopback() => {
                return Err(ConfigError::InvalidSetting {
                    key: HTTP_BIND_ENV,
                    detail: "development mode must bind to a loopback address".to_owned(),
                });
            }
            EnvironmentMode::Development if !self.http.trusted_proxies.is_empty() => {
                return Err(ConfigError::InvalidSetting {
                    key: HTTP_TRUSTED_PROXIES_ENV,
                    detail: "development mode does not accept trusted proxies".to_owned(),
                });
            }
            EnvironmentMode::Production if !self.http.public_origin.starts_with("https://") => {
                return Err(ConfigError::InvalidSetting {
                    key: HTTP_PUBLIC_ORIGIN_ENV,
                    detail: format!(
                        "production mode requires an https public origin, got {:?}",
                        self.http.public_origin
                    ),
                });
            }
            EnvironmentMode::Production if !self.http.dev_native_redirects.is_empty() => {
                return Err(ConfigError::InvalidSetting {
                    key: HTTP_DEV_NATIVE_REDIRECTS_ENV,
                    detail: "is for development only and cannot be set in production mode"
                        .to_owned(),
                });
            }
            EnvironmentMode::Production if self.http.trusted_proxies.is_empty() => {
                return Err(ConfigError::InvalidSetting {
                    key: HTTP_TRUSTED_PROXIES_ENV,
                    detail: "production mode requires at least one trusted proxy for the HTTPS \
                             boundary: set it to the reverse proxy addresses, for example \
                             127.0.0.1/32 for a proxy on the same host"
                        .to_owned(),
                });
            }
            _ => {}
        }
        if let Some(url) = &self.data.database_url
            && !(url.starts_with("postgres://") || url.starts_with("postgresql://"))
        {
            return Err(ConfigError::InvalidSetting {
                key: DATA_DATABASE_URL_ENV,
                detail: "must be a postgres:// or postgresql:// URL".to_owned(),
            });
        }
        if self
            .data
            .max_connections
            .is_some_and(|connections| !(1..=500).contains(&connections))
        {
            return Err(ConfigError::InvalidSetting {
                key: DATA_DATABASE_MAX_CONNECTIONS_ENV,
                detail: "must be between 1 and 500".to_owned(),
            });
        }
        if self.app_key.is_none() {
            return Err(ConfigError::InvalidSetting {
                key: APP_KEY_ENV,
                detail: "is required: create it with `openssl rand -base64 32` and keep a copy \
                         outside the server, because saved secrets cannot be read without it"
                    .to_owned(),
            });
        }
        if self.jobs.concurrency == 0 {
            return Err(ConfigError::InvalidSetting {
                key: JOBS_CONCURRENCY_ENV,
                detail: "must be positive".to_owned(),
            });
        }
        if self.uploads.max_file_bytes == 0 {
            return Err(ConfigError::InvalidSetting {
                key: UPLOADS_MAX_FILE_BYTES_ENV,
                detail: "must be positive".to_owned(),
            });
        }
        if self.uploads.max_request_bytes < self.uploads.max_file_bytes {
            return Err(ConfigError::InvalidSetting {
                key: UPLOADS_MAX_REQUEST_BYTES_ENV,
                detail: "must be at least ORBIT_UPLOAD_MAX_FILE_BYTES".to_owned(),
            });
        }
        if self.http.shutdown_delay_seconds > 300 {
            return Err(ConfigError::InvalidSetting {
                key: HTTP_SHUTDOWN_DELAY_ENV,
                detail: "the delay cannot exceed 300 seconds".to_owned(),
            });
        }
        if let Some(policy) = &self.instance.frame_policy
            && crate::frame_origin(&self.http.public_origin).is_some_and(|own| policy.origins().contains(&own))
        {
            return Err(ConfigError::InvalidSetting {
                key: "ORBIT_FRAME_ORIGINS",
                detail: "cannot contain Orbit's own origin (ORBIT_PUBLIC_ORIGIN)".to_owned(),
            });
        }
        self.rate_limits.validate()?;
        self.mail.validate()?;
        match &self.billing {
            Some(billing) => billing.validate(),
            None => Ok(()),
        }
    }
}

fn is_http_origin(value: &str) -> bool {
    value.parse::<Uri>().ok().is_some_and(|origin| {
        matches!(origin.scheme_str(), Some("http" | "https"))
            && origin.authority().is_some()
            && origin.path() == "/"
            && origin.query().is_none()
    })
}

fn apply_environment(
    config: &mut Config,
    environment: &BTreeMap<String, String>,
) -> Result<(), ConfigError> {
    for key in [
        APP_KEY_ENV,
        STRIPE_SECRET_KEY_ENV,
        STRIPE_WEBHOOK_SECRET_ENV,
        APNS_KEY_ENV,
        FCM_SERVICE_ACCOUNT_ENV,
    ] {
        if environment.contains_key(key) && environment.contains_key(&format!("{key}_FILE")) {
            return Err(ConfigError::AmbiguousSecret {
                key: key.to_owned(),
            });
        }
    }
    let mut billing = BillingEnvironment::default();
    let mut apns = ApnsEnvironment::default();

    for (key, value) in environment {
        if key == ENVIRONMENT_ENV {
            config.environment = parse_environment(key, value)?;
        } else if key == HTTP_PORT_ENV {
            config.http.port = value.parse().map_err(|_| ConfigError::InvalidEnvironment {
                key: key.clone(),
                value: value.clone(),
            })?;
        } else if key == HTTP_BIND_ENV {
            config.http.bind = parse_environment(key, value)?;
        } else if key == HTTP_PUBLIC_ORIGIN_ENV {
            config.http.public_origin = value.clone();
        } else if key == HTTP_TRUSTED_PROXIES_ENV {
            config.http.trusted_proxies = parse_list(key, value)?;
        } else if key == HTTP_DEV_NATIVE_REDIRECTS_ENV {
            config.http.dev_native_redirects = value
                .split(',')
                .map(str::trim)
                .filter(|value| !value.is_empty())
                .map(str::to_owned)
                .collect();
        } else if key == HTTP_SHUTDOWN_DELAY_ENV {
            config.http.shutdown_delay_seconds = parse_environment(key, value)?;
        } else if key == DATA_DATABASE_ENV {
            config.data.database = PathBuf::from(value);
        } else if key == DATA_DATABASE_URL_ENV {
            config.data.database_url = Some(value.clone()).filter(|value| !value.is_empty());
        } else if key == DATA_DATABASE_MAX_CONNECTIONS_ENV {
            config.data.max_connections = Some(parse_environment(key, value)?);
        } else if key == DATA_WRITE_LOCK_ENV {
            config.data.write_lock = parse_environment(key, value)?;
        } else if key == DATA_ATTACHMENTS_ENV {
            config.data.attachments = PathBuf::from(value);
        } else if key == DATA_BACKUPS_ENV {
            config.data.backups = PathBuf::from(value);
        } else if key == JOBS_CONCURRENCY_ENV {
            config.jobs.concurrency = parse_environment(key, value)?;
        } else if key == UPLOADS_MAX_FILE_BYTES_ENV {
            config.uploads.max_file_bytes = parse_environment(key, value)?;
        } else if key == UPLOADS_MAX_REQUEST_BYTES_ENV {
            config.uploads.max_request_bytes = parse_environment(key, value)?;
        } else if key == METRICS_LISTEN_ENV {
            config.metrics.listen = Some(parse_environment(key, value)?);
        } else if key == UPDATE_CHECK_ENV {
            config.no_update_check = !parse_environment::<bool>(key, value)?;
        } else if let Some(setting) = key
            .strip_prefix(RATE_LIMITS_ENV_PREFIX)
            .and_then(|name| config.rate_limits.setting_mut(&name.to_ascii_lowercase()))
        {
            *setting = parse_environment(key, value)?;
        } else if key == MAIL_ENABLED_ENV {
            config.mail.enabled = parse_environment(key, value)?;
        } else if key == MAIL_HOSTNAME_ENV {
            config.mail.hostname = Some(value.trim().to_ascii_lowercase());
        } else if key == MAIL_SMTP_BIND_ENV {
            config.mail.smtp_bind = parse_environment(key, value)?;
        } else if key == MAIL_SMTP_PORT_ENV {
            config.mail.smtp_port = parse_environment(key, value)?;
        } else if key == MAIL_MODE_ENV {
            config.mail.mode = parse_environment(key, value)?;
        } else if key == MAIL_RELAY_CIDRS_ENV {
            config.mail.relay_cidrs = parse_list(key, value)?;
        } else if key == MAIL_RELAY_AUTHSERV_ID_ENV {
            config.mail.relay_authserv_id = Some(value.trim().to_owned());
        } else if key == MAIL_PROXY_CIDRS_ENV {
            config.mail.proxy_cidrs = parse_list(key, value)?;
        } else if key == MAIL_TLS_CERT_ENV {
            config.mail.tls_cert = Some(PathBuf::from(value));
        } else if key == MAIL_TLS_KEY_ENV {
            config.mail.tls_key = Some(PathBuf::from(value));
        } else if key == MAIL_MAX_MESSAGE_BYTES_ENV {
            config.mail.max_message_bytes = parse_environment(key, value)?;
        } else if key == MAIL_DNS_RESOLVER_ENV {
            config.mail.dns_resolver = Some(parse_environment(key, value)?);
        } else if key == MAIL_CONTENT_ORIGIN_ENV {
            config.mail.content_origin = Some(value.clone());
        } else if key == MAIL_ACME_DIRECTORY_ENV {
            config.mail.acme_directory = value.trim().to_owned();
        } else if key == MAIL_ACME_ROOT_CA_ENV {
            config.mail.acme_root_ca =
                Some(PathBuf::from(value)).filter(|path| !path.as_os_str().is_empty());
        } else if key == APP_KEY_ENV {
            config.app_key = Some(parse_app_key(value)?);
        } else if key == APP_KEY_FILE_ENV {
            config.app_key = Some(parse_app_key(&read_secret_file(key, Path::new(value))?)?);
        } else if key == CLOUD_ENV {
            billing.cloud = parse_environment(key, value)?;
        } else if key == STRIPE_SECRET_KEY_ENV {
            billing.secret_key = Some(value.clone());
        } else if key == STRIPE_SECRET_KEY_FILE_ENV {
            billing.secret_key = Some(read_secret_file(key, Path::new(value))?);
        } else if key == STRIPE_WEBHOOK_SECRET_ENV {
            billing.webhook_secret = Some(value.clone());
        } else if key == STRIPE_WEBHOOK_SECRET_FILE_ENV {
            billing.webhook_secret = Some(read_secret_file(key, Path::new(value))?);
        } else if key == STRIPE_PRICES_ENV {
            billing.prices = Some(value.clone());
        } else if key == TRIAL_DAYS_ENV {
            billing.trial_days = Some(value.clone());
        } else if key == TRIAL_TASKS_ENV {
            billing.trial_tasks = Some(value.clone());
        } else if key == TRIAL_PAGES_ENV {
            billing.trial_pages = Some(value.clone());
        } else if key == TRIAL_MEMBERS_ENV {
            billing.trial_members = Some(value.clone());
        } else if key == APNS_KEY_ENV {
            apns.key = Some(value.clone());
        } else if key == APNS_KEY_FILE_ENV {
            apns.key = Some(read_secret_file(key, Path::new(value))?);
        } else if key == APNS_KEY_ID_ENV {
            apns.key_id = Some(value.trim().to_owned());
        } else if key == APNS_TEAM_ID_ENV {
            apns.team_id = Some(value.trim().to_owned());
        } else if key == APNS_TOPIC_ENV {
            apns.topic = Some(value.trim().to_owned());
        } else if key == FCM_SERVICE_ACCOUNT_ENV {
            config.fcm = Some(FcmConfig {
                service_account: Secret::new(value.clone()),
            });
        } else if key == FCM_SERVICE_ACCOUNT_FILE_ENV {
            config.fcm = Some(FcmConfig {
                service_account: Secret::new(read_secret_file(key, Path::new(value))?),
            });
        } else if instance::is_instance_key(key) {
            // Read below, as a group.
        } else if key.starts_with("ORBIT_")
            && !IGNORED_ENV_PREFIXES
                .iter()
                .any(|prefix| key.starts_with(prefix))
        {
            return Err(ConfigError::UnknownEnvironment(key.clone()));
        }
    }
    config.billing = billing.into_config()?;
    config.apns = apns.into_config()?;
    config.instance = InstanceConfig::from_environment(environment)?;
    if config.billing.is_some()
        && config.instance.registration_open == Some(true)
        && config.instance.smtp.is_none()
    {
        return Err(ConfigError::InvalidSetting {
            key: "ORBIT_OPEN_REGISTRATION",
            detail: "Orbit Cloud needs ORBIT_SMTP_* to open registration".to_owned(),
        });
    }
    Ok(())
}

fn parse_environment<T>(key: &str, value: &str) -> Result<T, ConfigError>
where
    T: std::str::FromStr,
{
    value.parse().map_err(|_| ConfigError::InvalidEnvironment {
        key: key.to_owned(),
        value: value.to_owned(),
    })
}

/// A comma-separated list; empty items are skipped.
fn parse_list<T>(key: &str, value: &str) -> Result<Vec<T>, ConfigError>
where
    T: std::str::FromStr,
{
    value
        .split(',')
        .map(str::trim)
        .filter(|value| !value.is_empty())
        .map(|value| parse_environment(key, value))
        .collect()
}

fn display_ip(address: IpAddr) -> String {
    match address {
        IpAddr::V4(address) => address.to_string(),
        IpAddr::V6(address) => format!("[{address}]"),
    }
}

fn default_public_origin(bind: IpAddr, port: u16) -> String {
    format!("http://{}:{port}", display_ip(bind))
}

fn read_secret_file(key: &str, path: &Path) -> Result<String, ConfigError> {
    let file = File::open(path).map_err(|source| ConfigError::ReadSecret {
        key: key.to_owned(),
        path: path.to_owned(),
        source,
    })?;
    let metadata = file.metadata().map_err(|source| ConfigError::ReadSecret {
        key: key.to_owned(),
        path: path.to_owned(),
        source,
    })?;
    if !metadata.is_file() {
        return Err(ConfigError::SecretNotFile {
            key: key.to_owned(),
            path: path.to_owned(),
        });
    }
    if metadata.len() > MAX_SECRET_FILE_BYTES {
        return Err(ConfigError::SecretTooLarge {
            key: key.to_owned(),
            path: path.to_owned(),
        });
    }
    let mut bytes = Vec::new();
    file.take(MAX_SECRET_FILE_BYTES + 1)
        .read_to_end(&mut bytes)
        .map_err(|source| ConfigError::ReadSecret {
            key: key.to_owned(),
            path: path.to_owned(),
            source,
        })?;
    if bytes.len() as u64 > MAX_SECRET_FILE_BYTES {
        return Err(ConfigError::SecretTooLarge {
            key: key.to_owned(),
            path: path.to_owned(),
        });
    }
    String::from_utf8(bytes).map_err(|_| ConfigError::SecretNotUtf8 {
        key: key.to_owned(),
        path: path.to_owned(),
    })
}

/// Unlike [`parse_environment`], the error does not repeat the value: it is a secret.
fn parse_app_key(value: &str) -> Result<AppKey, ConfigError> {
    value.parse().map_err(|()| ConfigError::InvalidSetting {
        key: APP_KEY_ENV,
        detail: "must be base64 of 32 bytes (`openssl rand -base64 32`)".to_owned(),
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn production(extra: &[(&str, &str)]) -> Config {
        let mut env: BTreeMap<String, String> = [
            ("ORBIT_ENV", "production"),
            ("ORBIT_PUBLIC_ORIGIN", "https://orbit.example"),
            (
                "ORBIT_APP_KEY",
                "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=",
            ),
            ("ORBIT_TRUSTED_PROXIES", "172.30.0.2/32"),
        ]
        .into_iter()
        .map(|(key, value)| (key.to_owned(), value.to_owned()))
        .collect();
        env.extend(
            extra
                .iter()
                .map(|(key, value)| ((*key).to_owned(), (*value).to_owned())),
        );
        Config::from_environment(env).unwrap()
    }

    #[test]
    fn apns_is_off_without_its_key_and_needs_the_key_id_and_team_id_with_it() {
        assert_eq!(production(&[]).apns, None);
        let apns = production(&[
            ("ORBIT_APNS_KEY", "pem"),
            ("ORBIT_APNS_KEY_ID", "KEY1234567"),
            ("ORBIT_APNS_TEAM_ID", "TEAM123456"),
        ])
        .apns
        .unwrap();
        assert_eq!(
            (
                apns.key.expose(),
                apns.key_id.as_str(),
                apns.team_id.as_str(),
                apns.topic.as_str()
            ),
            ("pem", "KEY1234567", "TEAM123456", "io.coollabs.orbit")
        );
        let partial: BTreeMap<String, String> = [("ORBIT_APNS_KEY", "pem")]
            .into_iter()
            .map(|(key, value)| (key.to_owned(), value.to_owned()))
            .collect();
        assert!(matches!(
            Config::from_environment(partial),
            Err(ConfigError::InvalidSetting {
                key: "ORBIT_APNS_KEY_ID",
                ..
            })
        ));
    }

    #[test]
    fn fcm_is_off_without_its_service_account() {
        assert_eq!(production(&[]).fcm, None);
        let fcm = production(&[("ORBIT_FCM_SERVICE_ACCOUNT", "{}")])
            .fcm
            .unwrap();
        assert_eq!(fcm.service_account.expose(), "{}");
    }

    #[test]
    fn a_narrow_proxy_and_loopback_metrics_give_no_warning() {
        let config = production(&[("ORBIT_METRICS_LISTEN", "127.0.0.1:9090")]);
        assert!(config.warnings().is_empty(), "{:?}", config.warnings());
    }

    #[test]
    fn trusting_every_address_is_a_warning() {
        let config = production(&[("ORBIT_TRUSTED_PROXIES", "172.30.0.2/32,::/0")]);
        let warnings = config.warnings();
        assert_eq!(warnings.len(), 1, "{warnings:?}");
        assert!(warnings[0].starts_with("ORBIT_TRUSTED_PROXIES contains ::/0"));
    }

    #[test]
    fn public_metrics_listener_is_a_warning() {
        let config = production(&[("ORBIT_METRICS_LISTEN", "0.0.0.0:9090")]);
        let warnings = config.warnings();
        assert_eq!(warnings.len(), 1, "{warnings:?}");
        assert!(warnings[0].starts_with("ORBIT_METRICS_LISTEN=0.0.0.0:9090"));
    }
}
