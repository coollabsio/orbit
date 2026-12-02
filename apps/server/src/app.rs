use crate::mail::Mailer;
use std::fmt;
use std::fs::{self, OpenOptions};
use std::net::SocketAddr;
use std::path::Path;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Duration;

use axum::Router;
use axum::extract::ConnectInfo;
use hyper_util::rt::{TokioExecutor, TokioIo, TokioTimer};
use hyper_util::server::conn::auto::Builder as ConnectionBuilder;
use hyper_util::service::TowerToHyperService;
use orbit_platform::{
    BackupService, BlobStoreError, Config, Database, DatabaseConfig, HealthCheck, HealthRegistry,
    HttpLimits, IntegrityError, IntegrityService, JobError, JobKind, JobStore, LargeUpload,
    LocalBlobStore, MigrationError, MigrationRunner, ObjectStorage, OriginPolicy,
    RecurringSchedule, ScheduleError, Scheduler, TieredBlobStore, TimestampMillis, UploadLimits,
    UploadService, Worker, WorkerConfig, run_guarded_migrations,
};
use serde_json::json;
use thiserror::Error;
use tokio::task::JoinSet;
use tokio_util::sync::CancellationToken;
use tower::ServiceExt;

use crate::asana::client::AsanaClientConfig;
use crate::asana::import::{AsanaImportService, AsanaImportSettings};
use crate::asana_import_routes::AsanaImportState;
use crate::attachment_routes::AttachmentState;
use crate::auth_routes::{CookieMode, initialize_auth};
use crate::chat_routes::ChatState;
use crate::custom_page_routes::CustomPageState;
use crate::export_routes::ExportState;
use crate::import_people_routes::ImportPeopleState;
use crate::import_routes::ImportState;
use crate::integration_routes::IntegrationState;
use crate::linear::client::LinearClientConfig;
use crate::linear::import::{LinearImportService, LinearImportSettings};
use crate::linear_import_routes::LinearImportState;
use crate::mail_certificate::{MailCertificates, RENEW_JOB as MAIL_CERTIFICATE_RENEW};
use crate::mail_delivery::ProviderIntake;
use crate::mail_dns::{DnsChecker, DnsLookup, HickoryDns};
use crate::mail_hostname::MailHostname;
use crate::mail_intake::MailIntake;
use crate::mail_listener::{MailListener, MailListenerStatus, TRACE_HEADROOM};
use crate::mail_routes::{MailSettings, MailState};
use crate::mail_send::{run_send_job, send_job_outbound};
use crate::metrics::Metrics;
use crate::notion::client::NotionClientConfig;
use crate::notion::import::{NotionImportService, NotionImportSettings};
use crate::obsidian::import::{ObsidianImportService, ObsidianImportSettings};
use crate::obsidian_import_routes::ObsidianImportState;
use crate::orbit_import::{OrbitImportService, OrbitImportSettings};
use crate::orbit_import_routes::OrbitImportState;
use crate::page_comment_routes::PageCommentState;
use crate::page_file_routes::PageFileState;
use crate::page_routes::PageState;
use crate::repositories::api_tokens::ApiTokenRepository;
use crate::repositories::identity::IdentityRepository;
use crate::repositories::mail::{
    DNS_CHECK_JOB, MailRepository, PENDING_CHECK_MS, PURGE_JOB, SEND_POLICY_JOB, SEND_SWEEP_JOB,
    SEND_SWEEP_MS, dns_check_kind, mail_ingest_kind, mail_purge_kind, mail_send_kind,
    mail_send_sweep_kind, run_ingest_job, send_policy_kind,
};
use crate::repositories::page_files::PageFileRepository;
use crate::repositories::tasks::TaskRepository;
use crate::repositories::workspaces::WorkspaceRepository;
use crate::router::{ApiRoutes, production_router};
use crate::socket_ticket::SocketTickets;
use crate::static_assets::{Frontend, StaticAssetError, StaticAssets};
use crate::task_routes::TaskState;
use crate::teamspace_routes::TeamspaceState;
use crate::trello::client::TrelloClientConfig;
use crate::trello::import::{TrelloImportService, TrelloImportSettings};
use crate::trello_import_routes::TrelloImportState;
use crate::workspace_export::WorkspaceExportService;
use crate::workspace_export_routes::WorkspaceExportState;
use crate::workspace_routes::WorkspaceState;

const BACKGROUND_DRAIN: Duration = Duration::from_secs(30);
/// How long a client may take to send a request's line and headers, so slow clients cannot hold
/// connections open (slowloris).
const HEADER_READ_TIMEOUT: Duration = Duration::from_secs(30);

/// How often a server checks that it still holds the database ownership lock.
const OWNERSHIP_CHECK_INTERVAL: Duration = Duration::from_secs(5);
/// Hourly: deletes tokens of Notion scans not started within 24 hours.
const NOTION_CLEANUP: &str = "notion.cleanup";
/// Hourly: creates a backup when the saved schedule (Admin → Storage) says one is due.
const SCHEDULED_BACKUP: &str = "backup.scheduled";
/// Hourly and first at startup: computes the searchable property values of database rows that
/// have none. After a database schema change: computes those of every row of that database again.
/// A batch per transaction.
const SEARCH_TEXT_FILL: &str = crate::repositories::databases::SEARCH_TEXT_JOB;
/// Daily, and first at startup: gives database rows numbered `0..n` (before rows got gaps)
/// positions with gaps, a database per transaction.
const ROW_POSITIONS_SPREAD: &str = "docs.row_positions";
/// Hourly, and first at startup: writes the sort and filter keys of database values that have
/// none (written before keys, or restored from an older backup), 200 per transaction.
const CELL_KEYS_FILL: &str = "docs.cell_keys";
/// Hourly, first at startup, and queued by database writes: stores formula and rollup values
/// (`repositories/databases/computed_store.rs`), 200 rows per transaction.
const COMPUTED_VALUES_FILL: &str = crate::repositories::databases::COMPUTED_VALUES_JOB;
/// Hourly, and first at startup: SQLite planner statistics of the tables whose size moved
/// (`Database::refresh_statistics`). Nothing on Postgres.
const STATISTICS_REFRESH: &str = "database.statistics";

pub struct App {
    config: Config,
    database: Database,
    router: Router,
    setup_url: Option<String>,
    attachments: AttachmentState,
    metrics: Metrics,
    backups: BackupService,
    workspaces: Arc<WorkspaceRepository>,
    object_storage: ObjectStorage,
    blob_store: TieredBlobStore,
    workspace_exports: WorkspaceExportService,
    production_services: Option<ProductionServices>,
    /// Set when the server stops: readiness fails, so a load balancer takes it out.
    draining: Arc<AtomicBool>,
    /// Built when `ORBIT_MAIL_ENABLED=true`; `serve` binds and runs it.
    mail_listener: Option<MailListener>,
    mail_status: Arc<MailListenerStatus>,
    mail_certificates: Arc<MailCertificates>,
    /// Shared by mail and content images; its limit follows Admin → Limits.
    image_proxy: Arc<crate::mail_image_proxy::ImageProxy>,
}

struct ProductionServices {
    worker: Worker,
    scheduler: Scheduler,
    integrity_failure: CancellationToken,
}

impl fmt::Debug for App {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter
            .debug_struct("App")
            .field("listen", &self.config.http.listen_addr())
            .field("database", &self.config.data.database)
            .finish_non_exhaustive()
    }
}

#[derive(Debug, Error)]
pub enum AppError {
    #[error("invalid configuration: {0}")]
    Config(String),
    #[error("database initialization failed: {0}")]
    Database(String),
    #[error("migration failed before listener bind: {0}")]
    Migration(String),
    #[error("pre-migration backup failed before listener bind: {0}")]
    PreMigrationBackup(String),
    #[error("database integrity check failed before listener bind: {0}")]
    Integrity(String),
    #[error("writable storage readiness failed before listener bind: {0}")]
    WritableStorage(String),
    #[error("authentication initialization failed: {0}")]
    Authentication(String),
    #[error("embedded frontend validation failed: {0}")]
    StaticAssets(#[from] StaticAssetError),
    #[error("application readiness failed before listener bind")]
    Readiness,
    #[error("failed to bind {address}: {source}")]
    Bind {
        address: SocketAddr,
        source: std::io::Error,
    },
    #[error("failed to bind metrics listener {address}: {source}")]
    MetricsBind {
        address: SocketAddr,
        source: std::io::Error,
    },
    #[error("HTTP server failed: {0}")]
    Http(std::io::Error),
    #[error("background service failed: {0}")]
    Background(String),
    #[error("background services did not drain within 30 seconds")]
    DrainTimeout,
    #[error("production service initialization failed before listener bind: {0}")]
    ProductionServices(String),
}

impl App {
    pub async fn build(config: Config, frontend: Frontend) -> Result<Self, AppError> {
        config
            .validate()
            .map_err(|error| AppError::Config(error.to_string()))?;
        for warning in config.warnings() {
            tracing::warn!("{warning}");
        }
        let cookie_mode = cookie_mode(&config)?;
        ensure_writable_directory(&config.data.attachments)?;
        ensure_writable_directory(&config.data.backups)?;
        ensure_safe_data_layout(
            &config.data.database,
            &config.data.attachments,
            &config.data.backups,
        )?;

        let database = Database::open(&DatabaseConfig::for_data(&config.data).shared())
            .await
            .map_err(|error| AppError::Database(error.to_string()))?;
        let migrations = MigrationRunner::embedded(env!("CARGO_PKG_VERSION"));
        run_guarded_migrations(&config, &database, &migrations)
            .await
            .map_err(|error| AppError::Migration(error.to_string()))?;

        let integrity = IntegrityService::new(database.clone());
        integrity
            .quick()
            .await
            .map_err(|error| AppError::Integrity(error.to_string()))?;
        let unfinished_integrity_jobs: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM jobs WHERE kind = 'integrity.weekly' AND state != 'succeeded'",
        )
        .fetch_one(database.pool())
        .await
        .map_err(|error| AppError::Integrity(error.to_string()))?;
        if unfinished_integrity_jobs > 0 {
            integrity
                .full()
                .await
                .map_err(|error| AppError::Integrity(error.to_string()))?;
        }

        TaskRepository::new(database.clone())
            .reconcile_github_attribution(orbit_platform::TimestampMillis::now())
            .await
            .map_err(|error| AppError::Database(error.to_string()))?;
        // Imports made before their people were kept; in the background, never fatal.
        tokio::spawn(crate::import_people::backfill(database.clone()));

        let identity = Arc::new(IdentityRepository::new(database.clone()));
        let (auth, setup) = initialize_auth(
            Arc::clone(&identity),
            cookie_mode,
            config.http.public_origin.clone(),
        )
        .await
        .map_err(|error| AppError::Authentication(error.to_string()))?;

        let app_key = config.app_key.as_ref().map(|key| *key.bytes());
        if let Some(key) = &config.app_key
            && config.data.database_url.is_none()
        {
            crate::secret_box::check_old_app_key_file(key, &config.data.database)
                .map_err(AppError::Config)?;
        }
        if let Some(key) = &app_key {
            let environment =
                crate::repositories::environment_settings::EnvironmentSettings::from_config(
                    &config.instance,
                    key,
                )
                .map_err(AppError::Config)?;
            environment
                .check_bucket(&database, key)
                .await
                .map_err(|error| AppError::Config(format!("object storage: {error}")))?;
            environment.install(&database);
        }
        let object_storage = ObjectStorage::default();
        let storage_settings = crate::object_storage::load_saved(&database)
            .await
            .map_err(|error| AppError::Database(error.to_string()))?;
        // Record the bucket only after it builds: a bad endpoint must not stay recorded.
        crate::object_storage::apply_and_keep(
            &database,
            &object_storage,
            &storage_settings,
            app_key.as_ref(),
        )
        .map_err(|error| AppError::Config(format!("object storage: {error}")))?;
        if let Some(s3) = storage_settings
            .installation
            .s3
            .as_ref()
            .filter(|_| storage_settings.installation.attachments_in_s3)
        {
            crate::repositories::instance_settings::InstanceSettingsRepository::new(
                database.clone(),
            )
            .keep_files_bucket(&crate::repositories::instance_settings::BucketLocation::of(
                s3,
            ))
            .await
            .map_err(|error| AppError::Database(error.to_string()))?;
        }
        let backups = BackupService::new(&config.data.backups, &config.data.attachments)
            .with_object_storage(object_storage.clone())
            .with_app_key(app_key);
        let blob_store = TieredBlobStore::new(
            LocalBlobStore::new(&config.data.attachments),
            object_storage.clone(),
            backups.attachment_mutations(),
        );
        let store: Arc<dyn orbit_platform::BlobStore> = Arc::new(blob_store.clone());
        let workspace_exports = WorkspaceExportService::new(
            database.clone(),
            Arc::clone(&store),
            object_storage.clone(),
            &config.data.backups,
            config.http.public_origin.clone(),
        );
        let workspaces = Arc::new(WorkspaceRepository::with_blob_store_and_mutations(
            database.clone(),
            Arc::clone(&store),
            backups.attachment_mutations(),
        ));
        let upload_limits = UploadLimits::new(
            config.uploads.max_file_bytes,
            config.uploads.max_request_bytes,
        )
        .map_err(|error| AppError::Config(error.to_string()))?;
        let attachment_state = AttachmentState::new(
            Arc::clone(&identity),
            UploadService::new(
                database.clone(),
                store,
                backups.attachment_mutations(),
                upload_limits,
            ),
            cookie_mode,
        );
        match attachment_state
            .reconcile_at(orbit_platform::TimestampMillis::now().as_millis())
            .await
        {
            // An unreachable bucket must not keep Orbit from starting; the reconcile service retries.
            Err(orbit_platform::UploadError::BlobStore(BlobStoreError::ObjectStorage(error))) => {
                tracing::warn!(%error, "startup attachment reconcile could not reach S3");
            }
            result => result.map_err(|error| AppError::WritableStorage(error.to_string()))?,
        }

        let mailer = Mailer::new(database.clone(), app_key, &config.http.public_origin);
        let chat_mailer = mailer.clone();
        let import_notices =
            crate::import_notice::ImportNotices::new(database.clone(), mailer.clone());
        let notion_imports = NotionImportService::new(
            database.clone(),
            PageFileRepository::new(database.clone(), attachment_state.uploads.clone()),
            NotionImportSettings {
                client: NotionClientConfig::default(),
                app_key,
                max_file_bytes: config.uploads.max_file_bytes,
            },
        );

        // `validate` requires the app key.
        let mail_key =
            app_key.ok_or_else(|| AppError::Config("ORBIT_APP_KEY is required".to_owned()))?;
        let mail = Arc::new(
            MailRepository::new(database.clone(), attachment_state.uploads.clone(), mail_key)
                .with_cloud(config.billing.is_some())
                .with_link_origin(
                    config
                        .mail
                        .content_origin
                        .clone()
                        .filter(|origin| !origin.trim().is_empty())
                        .unwrap_or_else(|| config.http.public_origin.clone()),
                ),
        );
        let mail_hostname =
            MailHostname::new(config.mail.hostname.clone(), &config.http.public_origin);
        if let Err(error) = mail_hostname.refresh(&mail).await {
            tracing::warn!(%error, "mail host name not loaded; retrying in the background");
        }
        let mail_listener = if config.mail.enabled {
            let intake = MailIntake::new(
                Arc::clone(&mail),
                config.mail.max_message_bytes + TRACE_HEADROOM,
            );
            Some(
                MailListener::new(
                    config.mail.clone(),
                    mail_hostname.clone(),
                    intake,
                    Arc::clone(&mail),
                    config.environment != orbit_platform::EnvironmentMode::Development,
                )
                .map_err(|error| AppError::Config(format!("mail listener: {error}")))?,
            )
        } else {
            None
        };
        let mail_status = mail_listener
            .as_ref()
            .map_or_else(Arc::default, MailListener::status);
        let mail_dns: Arc<dyn DnsLookup> = Arc::new(HickoryDns::new(config.mail.dns_resolver));
        let mail_certificates = Arc::new(
            MailCertificates::new(
                Arc::clone(&mail),
                &config.mail,
                mail_hostname.clone(),
                Arc::clone(&mail_dns),
                mail_listener.as_ref().and_then(MailListener::tls_handle),
            )
            .map_err(|error| AppError::Config(format!("mail certificate: {error}")))?
            .with_alerts(crate::admin_alerts::AdminAlerts::new(
                database.clone(),
                Some(mailer.clone()),
            )),
        );
        if let Err(error) = mail_certificates.reload_if_changed().await {
            tracing::warn!(%error, "stored mail TLS certificate not loaded; retrying in the background");
        }
        // Mail from providers' webhooks works without the listener: no port 25 on this server.
        let provider_intake = match config.mail.dns_resolver {
            Some(resolver) => orbit_mail::Authenticator::with_resolver(resolver),
            None => orbit_mail::Authenticator::system(),
        }
        .map(|auth| {
            Arc::new(ProviderIntake::new(
                Arc::clone(&mail),
                config.mail.max_message_bytes,
                Arc::new(auth),
                mail_hostname.clone(),
            ))
        })
        .inspect_err(|error| tracing::warn!(%error, "mail from providers is off: no DNS resolver"))
        .ok();
        let dns_checker = DnsChecker::new(
            Arc::clone(&mail),
            Arc::clone(&mail_dns),
            mail_hostname.clone(),
            config.mail.mode,
        );
        // One context for each `allow_private` (each has its own HTTP client): workspace routes
        // and direct sending reach public addresses only; an instance relay may be private.
        let send_resolver: Arc<dyn crate::mail_send::MxLookup> =
            Arc::new(HickoryDns::new(config.mail.dns_resolver));
        let send_jobs = crate::mail_send::SendJobState {
            mail: Arc::clone(&mail),
            delivery: crate::mail_send::DeliveryContext::new(
                mail_hostname.clone(),
                Arc::clone(&send_resolver),
                false,
            ),
            instance_delivery: crate::mail_send::DeliveryContext::new(
                mail_hostname.clone(),
                send_resolver,
                true,
            ),
            intake: MailIntake::new(
                Arc::clone(&mail),
                config.mail.max_message_bytes + TRACE_HEADROOM,
            ),
            live: crate::live::LiveHub::of(&database),
            send_timeout: std::time::Duration::from_millis(
                crate::mail_send::SEND_TIMEOUT_MS.unsigned_abs(),
            ),
        };

        let linear_imports = LinearImportService::new(
            database.clone(),
            crate::repositories::attachments::AttachmentRepository::new(
                database.clone(),
                attachment_state.uploads.clone(),
            ),
            LinearImportSettings {
                client: LinearClientConfig::default(),
                app_key,
                max_file_bytes: config.uploads.max_file_bytes,
            },
        );
        let trello_imports = TrelloImportService::new(
            database.clone(),
            crate::repositories::attachments::AttachmentRepository::new(
                database.clone(),
                attachment_state.uploads.clone(),
            ),
            TrelloImportSettings {
                client: TrelloClientConfig::default(),
                app_key,
                max_file_bytes: config.uploads.max_file_bytes,
            },
        );
        let obsidian_imports = ObsidianImportService::new(
            database.clone(),
            PageFileRepository::new(database.clone(), attachment_state.uploads.clone()),
            object_storage.clone(),
            &config.data.backups,
            ObsidianImportSettings {
                max_archive_bytes: config.uploads.max_request_bytes,
                max_file_bytes: config.uploads.max_file_bytes,
            },
        );
        // Development only: an import may name http://127.0.0.1:<port> as the other instance,
        // for a second local server (`ORBIT_DEV_ORBIT_IMPORT_LOCAL=1`).
        let orbit_import_local = config.environment == orbit_platform::EnvironmentMode::Development
            && std::env::var("ORBIT_DEV_ORBIT_IMPORT_LOCAL").is_ok_and(|value| value == "1");
        let orbit_imports = OrbitImportService::new(
            database.clone(),
            attachment_state.uploads.clone(),
            object_storage.clone(),
            &config.data.backups,
            OrbitImportSettings {
                app_key,
                max_file_bytes: config.uploads.max_file_bytes,
                max_archive_bytes: crate::orbit_import::MAX_ARCHIVE_BYTES,
                allow_local: orbit_import_local,
            },
        );
        let asana_imports = AsanaImportService::new(
            database.clone(),
            crate::repositories::attachments::AttachmentRepository::new(
                database.clone(),
                attachment_state.uploads.clone(),
            ),
            AsanaImportSettings {
                client: AsanaClientConfig::default(),
                app_key,
                max_file_bytes: config.uploads.max_file_bytes,
            },
        );

        let billing = config.billing.clone().map(|billing| {
            crate::billing::Billing::new(billing, database.clone(), &config.http.public_origin)
        });
        if billing.is_some()
            && crate::repositories::instance_settings::InstanceSettingsRepository::new(
                database.clone(),
            )
            .get()
            .await
            .map_err(|error| AppError::Database(error.to_string()))?
            .smtp
            .is_none()
        {
            tracing::warn!(
                "Orbit Cloud has no mail server: email change, invitations by email, password reset and sign-up do not work until one is saved in Admin → System email"
            );
        }
        let production_services = initialize_production_services(
            &database,
            backups.clone(),
            Arc::clone(&workspaces),
            integrity.clone(),
            notion_imports.clone(),
            dns_checker,
            Arc::clone(&mail),
            Arc::clone(&mail_certificates),
            send_jobs,
            asana_imports.clone(),
            linear_imports.clone(),
            trello_imports.clone(),
            obsidian_imports.clone(),
            import_notices,
            orbit_imports.clone(),
            workspace_exports.clone(),
            billing.clone(),
            crate::webhooks::Deliverer::new(
                database.clone(),
                app_key,
                config.environment == orbit_platform::EnvironmentMode::Development,
            ),
            config.jobs.concurrency,
            crate::admin_alerts::AdminAlerts::new(database.clone(), Some(mailer.clone())),
        )
        .await?;

        let draining = Arc::new(AtomicBool::new(false));
        let health = health_registry(&config, &database, &draining);
        if !health.readiness().await.ready {
            return Err(AppError::Readiness);
        }

        let assets = StaticAssets::verified(frontend, crate::openapi::CONTRACT_ID)?;
        let mut origin_policy = OriginPolicy::new(&config.http.public_origin);
        if config.environment == orbit_platform::EnvironmentMode::Development {
            origin_policy = origin_policy.allow_any_http_origin();
        }
        for proxy in &config.http.trusted_proxies {
            origin_policy = origin_policy.trust_proxy(*proxy);
        }
        let metrics = Metrics::default();
        // Development only: sample pull requests from a local stand-in for GitHub (`ORBIT_DEV_DEMO_GITHUB=1`).
        let github_endpoints = if config.environment == orbit_platform::EnvironmentMode::Development
            && crate::github::demo::enabled()
        {
            let base = crate::github::demo::start_demo_github().await;
            tracing::info!(%base, "demo GitHub with sample pull requests");
            crate::github::GithubEndpoints::local(&base)
        } else {
            crate::github::GithubEndpoints::production()
        };
        let oauth = crate::oauth::OAuthState::new(
            Arc::clone(&identity),
            cookie_mode,
            &config.http.public_origin,
        );
        // One image proxy for mail and content images, so its limit on fetches at once is global.
        let image_proxy = Arc::new(crate::mail_image_proxy::ImageProxy::new());
        let router = metrics.instrument(production_router(
            ApiRoutes {
                billing: billing.clone(),
                mcp: crate::mcp::router(
                    crate::mcp::McpState::new(
                        Arc::new(ApiTokenRepository::new(database.clone())),
                        Arc::new(TaskRepository::new(database.clone())),
                    )
                    .with_content(
                        Arc::new(crate::repositories::pages::PageRepository::new(
                            database.clone(),
                        )),
                        Arc::new(crate::repositories::chat::ChatRepository::new(
                            database.clone(),
                            attachment_state.uploads.clone(),
                        )),
                    )
                    .with_oauth(oauth.clone())
                    .with_mail(Arc::clone(&mail))
                    .with_uploads(attachment_state.uploads.clone()),
                    &config.http.public_origin,
                ),
                public_api: crate::public_api::router(
                    crate::public_api::PublicApiState::new(
                        Arc::new(ApiTokenRepository::new(database.clone())),
                        Arc::new(TaskRepository::new(database.clone())),
                        &config.http.public_origin,
                    )
                    .with_pages(Arc::new(crate::repositories::pages::PageRepository::new(
                        database.clone(),
                    )))
                    .with_chat(Arc::new(crate::repositories::chat::ChatRepository::new(
                        database.clone(),
                        attachment_state.uploads.clone(),
                    )))
                    .with_exports(workspace_exports.clone())
                    .with_mail(Arc::clone(&mail))
                    .with_uploads(attachment_state.uploads.clone()),
                ),
                oauth: crate::oauth::router(oauth),
                auth: {
                    let auth = auth
                        .with_mailer(mailer.clone())
                        .with_rate_limits(config.rate_limits)
                        .with_uploads(attachment_state.uploads.clone())
                        .with_billing_enabled(billing.is_some())
                        .with_native_redirects(&config.http.dev_native_redirects);
                    match app_key {
                        Some(app_key) => auth.with_app_key(app_key),
                        None => auth,
                    }
                },
                workspaces: WorkspaceState::with_repository(
                    Arc::clone(&identity),
                    Arc::clone(&workspaces),
                    config.http.public_origin.clone(),
                    cookie_mode,
                    backups.clone(),
                )
                .with_mailer(mailer)
                // Orbit Cloud runs the newest build: only a self-hosted server asks for updates
                .with_update_check((!config.no_update_check && billing.is_none()).then(|| {
                    crate::update_check::UpdateCheck::new(crate::update_check::VERSION_URL)
                }))
                .with_rate_limits(config.rate_limits)
                .with_object_storage(object_storage.clone(), blob_store.clone())
                .with_uploads(attachment_state.uploads.clone())
                .with_image_compressor(
                    crate::image_compression::ImageCompressor::new(
                        database.clone(),
                        attachment_state.uploads.clone(),
                    ),
                ),
                backup_items: crate::backup_item_routes::BackupItemState::new(
                    Arc::clone(&identity),
                    Some(backups.clone()),
                    attachment_state.uploads.clone(),
                    cookie_mode,
                ),
                tasks: TaskState::new(Arc::clone(&identity), cookie_mode)
                    .with_socket_tickets(app_key.as_ref().map(SocketTickets::new))
                    .with_uploads(attachment_state.uploads.clone()),
                pages: PageState::new(Arc::clone(&identity), cookie_mode)
                    .with_socket_tickets(app_key.as_ref().map(SocketTickets::new)),
                page_comments: PageCommentState::new(Arc::clone(&identity), cookie_mode),
                page_files: PageFileState::new(
                    Arc::clone(&identity),
                    attachment_state.uploads.clone(),
                    cookie_mode,
                ),
                exports: ExportState::new(
                    Arc::clone(&identity),
                    attachment_state.uploads.clone(),
                    cookie_mode,
                    config.http.public_origin.clone(),
                ),
                workspace_exports: WorkspaceExportState::new(
                    Arc::clone(&identity),
                    workspace_exports.clone(),
                    cookie_mode,
                ),
                teamspaces: TeamspaceState::new(Arc::clone(&identity), cookie_mode),
                custom_pages: CustomPageState::new(
                    Arc::clone(&identity),
                    config.http.public_origin.as_str(),
                    cookie_mode,
                ),
                attachments: attachment_state.clone(),
                integrations: IntegrationState::new(
                    Arc::new(ApiTokenRepository::new(database.clone())),
                    Arc::new(TaskRepository::new(database.clone())),
                )
                .with_github_settings(
                    Arc::clone(&identity),
                    cookie_mode,
                    config.http.public_origin.clone(),
                    config.environment == orbit_platform::EnvironmentMode::Development,
                    app_key,
                )
                .with_github_endpoints(github_endpoints)
                .with_native_redirects(&config.http.dev_native_redirects),
                imports: ImportState::new(Arc::clone(&identity), notion_imports, cookie_mode),
                asana_imports: AsanaImportState::new(
                    Arc::clone(&identity),
                    asana_imports,
                    cookie_mode,
                ),
                linear_imports: LinearImportState::new(
                    Arc::clone(&identity),
                    linear_imports,
                    cookie_mode,
                ),
                trello_imports: TrelloImportState::new(
                    Arc::clone(&identity),
                    trello_imports,
                    cookie_mode,
                ),
                obsidian_imports: ObsidianImportState::new(
                    Arc::clone(&identity),
                    obsidian_imports,
                    cookie_mode,
                ),
                import_people: ImportPeopleState::new(Arc::clone(&identity), cookie_mode),
                orbit_imports: OrbitImportState::new(
                    Arc::clone(&identity),
                    orbit_imports,
                    cookie_mode,
                ),
                chat: ChatState::new(
                    Arc::clone(&identity),
                    attachment_state.uploads.clone(),
                    cookie_mode,
                )
                .with_public_origin(&config.http.public_origin)
                .with_image_proxy(Arc::clone(&image_proxy))
                .with_mailer(chat_mailer)
                .with_interactivity(
                    app_key,
                    config.environment == orbit_platform::EnvironmentMode::Development,
                ),
                mail: MailState::new(
                    Arc::clone(&identity),
                    mail,
                    cookie_mode,
                    MailSettings {
                        enabled: config.mail.enabled,
                        hostname: mail_hostname.clone(),
                        mode: config.mail.mode,
                    },
                )
                .with_origins(
                    config.http.public_origin.clone(),
                    config.mail.content_origin.clone(),
                )
                .with_health(Arc::clone(&mail_status), mail_dns)
                .with_certificates(Arc::clone(&mail_certificates))
                .with_inbound_opt(provider_intake)
                .with_image_proxy(Arc::clone(&image_proxy)),
                webhooks: crate::webhooks::routes::WebhookState::new(
                    Arc::clone(&identity),
                    cookie_mode,
                    app_key,
                    config.environment == orbit_platform::EnvironmentMode::Development,
                ),
            },
            health,
            assets,
            origin_policy,
            HttpLimits {
                max_body_bytes: usize::try_from(upload_limits.max_request_bytes())
                    .unwrap_or(usize::MAX),
                // Orbit archive imports go above the upload limit; the route checks its own.
                large_upload: Some(LargeUpload {
                    path_suffix: crate::orbit_import_routes::UPLOAD_PATH_SUFFIX,
                    max_bytes: crate::orbit_import_routes::upload_body_limit(
                        crate::orbit_import::MAX_ARCHIVE_BYTES,
                    ),
                }),
                ..HttpLimits::default()
            },
            config.rate_limits,
            config.environment == orbit_platform::EnvironmentMode::Production,
        ));

        Ok(Self {
            config,
            database,
            router,
            setup_url: setup.map(|setup| setup.url),
            attachments: attachment_state,
            metrics,
            backups,
            workspaces,
            object_storage,
            blob_store,
            workspace_exports,
            production_services: Some(production_services),
            draining,
            mail_listener,
            mail_status,
            mail_certificates,
            image_proxy,
        })
    }

    /// The SMTP listener's state for the health card.
    #[must_use]
    pub fn mail_listener_status(&self) -> Arc<MailListenerStatus> {
        Arc::clone(&self.mail_status)
    }

    /// Replaces the SPF, DKIM and DMARC checker of the direct mode listener (tests use fixed DNS
    /// answers).
    #[must_use]
    pub fn with_mail_authenticator(mut self, authenticator: orbit_mail::Authenticator) -> Self {
        if let Some(listener) = &mut self.mail_listener {
            listener.set_authenticator(authenticator);
        }
        self
    }

    pub fn router(&self) -> Router {
        self.router.clone()
    }

    pub fn metrics_router(&self) -> Router {
        self.metrics.router()
    }

    #[must_use]
    pub fn database(&self) -> &Database {
        &self.database
    }

    #[must_use]
    pub fn setup_url(&self) -> Option<&str> {
        self.setup_url.as_deref()
    }

    #[must_use]
    pub fn listen_addr(&self) -> SocketAddr {
        self.config.http.listen_addr()
    }

    #[must_use]
    pub fn production_services_ready(&self) -> bool {
        self.production_services.is_some()
    }

    pub async fn create_backup(&self) -> Result<String, AppError> {
        self.backups
            .create(&self.database)
            .await
            .map(|snapshot| snapshot.id)
            .map_err(|error| AppError::Background(error.to_string()))
    }

    /// Full workspace exports (start, run a job, expire), for tests and tools.
    #[must_use]
    pub fn workspace_exports(&self) -> &WorkspaceExportService {
        &self.workspace_exports
    }

    pub async fn run_retention_maintenance(&self) -> Result<(), AppError> {
        self.workspace_exports
            .expire(orbit_platform::TimestampMillis::now())
            .await
            .map_err(|error| AppError::Background(error.to_string()))?;
        self.workspaces
            .run_retention_maintenance()
            .await
            .map_err(|error| AppError::Background(error.to_string()))
    }

    pub async fn run(self, shutdown: CancellationToken) -> Result<(), AppError> {
        let address = self.listen_addr();
        let listener = tokio::net::TcpListener::bind(address)
            .await
            .map_err(|source| AppError::Bind { address, source })?;
        self.serve(listener, shutdown).await
    }

    pub async fn serve(
        mut self,
        listener: tokio::net::TcpListener,
        shutdown: CancellationToken,
    ) -> Result<(), AppError> {
        let service_shutdown = CancellationToken::new();
        let mut services = JoinSet::new();

        if let Some(address) = self.config.metrics.listen {
            let listener = tokio::net::TcpListener::bind(address)
                .await
                .map_err(|source| AppError::MetricsBind { address, source })?;
            let router = self.metrics.router();
            let token = service_shutdown.clone();
            spawn_service(&mut services, "metrics server", async move {
                serve_http(listener, router, HEADER_READ_TIMEOUT, token)
                    .await
                    .map_err(|error| error.to_string())
            });
        }

        let production = self.production_services.take().ok_or_else(|| {
            AppError::ProductionServices("production services were already started".to_owned())
        })?;
        let integrity_failure = production.integrity_failure.clone();
        let token = service_shutdown.clone();
        spawn_service(&mut services, "job worker", async move {
            production
                .worker
                .run(token)
                .await
                .map_err(|error| error.to_string())
        });
        let database = self.database.clone();
        let token = service_shutdown.clone();
        spawn_service(
            &mut services,
            "database ownership watch",
            watch_database_ownership(database, token),
        );
        let database = self.database.clone();
        let image_proxy = Arc::clone(&self.image_proxy);
        let token = service_shutdown.clone();
        spawn_service(
            &mut services,
            "image proxy limit",
            follow_image_proxy_limit(database, image_proxy, token),
        );
        let database = self.database.clone();
        let scheduler = production.scheduler;
        let token = service_shutdown.clone();
        spawn_service(
            &mut services,
            "scheduler",
            run_scheduler_service(scheduler, database, token),
        );
        // Subscribed before HTTP starts: nothing the first clients do is missed.
        let member = crate::cluster::join(&self.database)
            .await
            .map_err(|error| AppError::Background(error.to_string()))?;
        let token = service_shutdown.clone();
        spawn_service(&mut services, "cluster member", async move {
            member.run(token).await
        });
        let push = crate::push::PushService::of(&self.database);
        push.set_origin(&self.config.http.public_origin);
        if let Some(apns) = &self.config.apns {
            let client = crate::push::apns::ApnsClient::new(apns).map_err(AppError::Background)?;
            push.set_apns_sender(std::sync::Arc::new(client));
        }
        if let Some(fcm) = &self.config.fcm {
            let client = crate::push::fcm::FcmClient::new(fcm).map_err(AppError::Background)?;
            push.set_fcm_sender(std::sync::Arc::new(client));
        }
        let token = service_shutdown.clone();
        spawn_service(&mut services, "push inbox", async move {
            push.run_inbox_service(token).await
        });
        let mover = crate::object_storage::run_mover(
            self.database.clone(),
            self.attachments.uploads.clone(),
            self.blob_store.clone(),
            self.object_storage.clone(),
            service_shutdown.clone(),
        );
        spawn_service(&mut services, "object storage mover", mover);
        let attachments = self.attachments.clone();
        let token = service_shutdown.clone();
        if self.database.backend() == orbit_platform::Backend::Postgres {
            let monitor = orbit_platform::run_write_lock_monitor(
                self.database.clone(),
                service_shutdown.clone(),
            );
            spawn_service(&mut services, "write lock monitor", async move {
                monitor.await;
                Ok(())
            });
        }
        spawn_service(&mut services, "attachment reconciliation", async move {
            attachments
                .run_reconciliation_service(token)
                .await
                .map_err(|error| error.to_string())
        });
        let certificates = Arc::clone(&self.mail_certificates);
        let token = service_shutdown.clone();
        spawn_service(&mut services, "mail certificate reload", async move {
            certificates.run_reloader(token).await
        });
        if let Some(mail) = self.mail_listener.take() {
            let address = SocketAddr::new(self.config.mail.smtp_bind, self.config.mail.smtp_port);
            let listener = MailListener::bind(&self.config.mail)
                .await
                .map_err(|source| AppError::Bind { address, source })?;
            let token = service_shutdown.clone();
            services.spawn(async move { mail.run(listener, token, BACKGROUND_DRAIN).await });
        }
        let http_shutdown = CancellationToken::new();
        let server = serve_http(
            listener,
            self.router.clone(),
            HEADER_READ_TIMEOUT,
            http_shutdown.clone(),
        );
        tokio::pin!(server);

        let mut background_error = None;
        let mut http_result = None;
        tokio::select! {
            result = &mut server => http_result = Some(result),
            () = shutdown.cancelled() => {
                // Readiness fails first; requests in flight and new ones that the load balancer
                // still sends are served during the delay.
                self.draining.store(true, Ordering::SeqCst);
                let delay = Duration::from_secs(self.config.http.shutdown_delay_seconds);
                tokio::select! {
                    result = &mut server => http_result = Some(result),
                    () = tokio::time::sleep(delay) => {}
                }
            }
            () = integrity_failure.cancelled() => {
                background_error = Some("weekly full database integrity check failed".to_owned());
            }
            result = services.join_next() => {
                background_error = Some(joined_service_error(result));
            }
        }

        http_shutdown.cancel();
        service_shutdown.cancel();
        let drain = async {
            if http_result.is_none() {
                http_result = Some(server.await);
            }
            while let Some(result) = services.join_next().await {
                if background_error.is_none() {
                    let error = joined_service_error(Some(result));
                    if error != "background service stopped after shutdown" {
                        background_error = Some(error);
                    }
                }
            }
        };
        let drained = tokio::time::timeout(BACKGROUND_DRAIN, drain).await.is_ok();
        if !drained {
            abort_services(&mut services);
        }
        // Also after a drain timeout. Open documents: write and project every pending edit, close
        // their sockets (1012). Live sockets: close them (1012), so the clients reconnect at once.
        let collab = async {
            if let Some(hub) = crate::collab::CollabHub::existing(&self.database) {
                hub.shutdown().await;
            }
        };
        let live = async {
            if let Some(hub) = crate::live::LiveHub::existing(&self.database) {
                hub.shutdown().await;
            }
        };
        tokio::join!(collab, live);
        if !drained {
            return Err(AppError::DrainTimeout);
        }
        http_result
            .expect("HTTP server result is recorded during drain")
            .map_err(AppError::Http)?;
        match background_error {
            Some(error) => Err(AppError::Background(error)),
            None => Ok(()),
        }
    }
}

/// Serves `router` until `shutdown`, then waits for the requests in flight (like `axum::serve` with
/// graceful shutdown). Unlike `axum::serve`, a client must send its headers within
/// `header_timeout`: hyper only enforces that with a timer.
async fn serve_http(
    listener: tokio::net::TcpListener,
    router: Router,
    header_timeout: Duration,
    shutdown: CancellationToken,
) -> std::io::Result<()> {
    let mut builder = ConnectionBuilder::new(TokioExecutor::new());
    builder
        .http1()
        .timer(TokioTimer::new())
        .header_read_timeout(header_timeout);
    // CONNECT for WebSockets over HTTP/2.
    builder
        .http2()
        .timer(TokioTimer::new())
        .enable_connect_protocol();
    let builder = Arc::new(builder);
    let graceful = hyper_util::server::graceful::GracefulShutdown::new();
    loop {
        let (stream, remote) = tokio::select! {
            accepted = listener.accept() => match accepted {
                Ok(accepted) => accepted,
                Err(error) => {
                    // Like axum::serve: out of file descriptors and the like pass, so wait and retry.
                    tracing::warn!(%error, "accepting a connection failed");
                    tokio::time::sleep(Duration::from_secs(1)).await;
                    continue;
                }
            },
            () = shutdown.cancelled() => break,
        };
        // Small y-sync frames otherwise wait for Nagle + delayed ACK (~40 ms stalls).
        let _ = stream.set_nodelay(true);
        let service = TowerToHyperService::new(router.clone().map_request(
            move |mut request: axum::http::Request<hyper::body::Incoming>| {
                request.extensions_mut().insert(ConnectInfo(remote));
                request
            },
        ));
        let builder = Arc::clone(&builder);
        let watcher = graceful.watcher();
        tokio::spawn(async move {
            let connection = builder.serve_connection_with_upgrades(TokioIo::new(stream), service);
            if let Err(error) = watcher.watch(connection).await {
                tracing::trace!(%error, "connection ended with an error");
            }
        });
    }
    drop(listener);
    graceful.shutdown().await;
    Ok(())
}

fn cookie_mode(config: &Config) -> Result<CookieMode, AppError> {
    match config.environment {
        orbit_platform::EnvironmentMode::Production => Ok(CookieMode::secure()),
        orbit_platform::EnvironmentMode::Development => {
            CookieMode::loopback_development(config.http.listen_addr())
                .map_err(|error| AppError::Config(error.to_string()))
        }
        orbit_platform::EnvironmentMode::Unspecified => Err(AppError::Config(
            "environment must be explicitly configured".to_owned(),
        )),
    }
}

fn ensure_writable_directory(path: &Path) -> Result<(), AppError> {
    fs::create_dir_all(path)
        .map_err(|error| AppError::WritableStorage(format!("{}: {error}", path.display())))?;
    let probe = path.join(format!(
        ".orbit-write-probe-{}-{}",
        std::process::id(),
        orbit_platform::Id::new_v7()
    ));
    let file = OpenOptions::new()
        .create_new(true)
        .write(true)
        .open(&probe)
        .map_err(|error| AppError::WritableStorage(format!("{}: {error}", path.display())))?;
    file.sync_all()
        .map_err(|error| AppError::WritableStorage(format!("{}: {error}", path.display())))?;
    drop(file);
    fs::remove_file(&probe)
        .map_err(|error| AppError::WritableStorage(format!("{}: {error}", path.display())))?;
    Ok(())
}

fn ensure_safe_data_layout(
    database: &Path,
    attachments: &Path,
    backups: &Path,
) -> Result<(), AppError> {
    let attachments = fs::canonicalize(attachments)
        .map_err(|error| AppError::WritableStorage(error.to_string()))?;
    let backups =
        fs::canonicalize(backups).map_err(|error| AppError::WritableStorage(error.to_string()))?;
    if attachments == backups
        || attachments.starts_with(&backups)
        || backups.starts_with(&attachments)
    {
        return Err(AppError::Config(
            "backup directory must be outside live attachment storage".to_owned(),
        ));
    }
    let database_name = database
        .file_name()
        .ok_or_else(|| AppError::Config("database path must name a file".to_owned()))?;
    let database_parent = database
        .parent()
        .filter(|parent| !parent.as_os_str().is_empty())
        .unwrap_or_else(|| Path::new("."));
    fs::create_dir_all(database_parent)
        .map_err(|error| AppError::WritableStorage(error.to_string()))?;
    let database = fs::canonicalize(database_parent)
        .map_err(|error| AppError::WritableStorage(error.to_string()))?
        .join(database_name);
    if database.starts_with(&attachments) || database.starts_with(&backups) {
        return Err(AppError::Config(
            "database file must be outside attachment and backup storage".to_owned(),
        ));
    }
    Ok(())
}

fn health_registry(
    config: &Config,
    database: &Database,
    draining: &Arc<AtomicBool>,
) -> HealthRegistry {
    let migrations_database = database.clone();
    let mut health = HealthRegistry::new().with_check(HealthCheck::Migrations, move || {
        let database = migrations_database.clone();
        async move {
            match MigrationRunner::embedded(env!("CARGO_PKG_VERSION"))
                .pending(&database)
                .await
            {
                Ok(pending) if pending.is_empty() => Ok(()),
                Ok(_) => Err("pending migrations".to_owned()),
                // A newer release migrated the database during a rolling upgrade (migrations keep
                // the previous release working); this server serves until it is replaced.
                Err(MigrationError::SchemaNewer { .. }) => Ok(()),
                Err(error) => Err(error.to_string()),
            }
        }
    });
    let readiness_database = database.clone();
    health.register(HealthCheck::Database, move || {
        let database = readiness_database.clone();
        async move {
            database
                .scalar::<i64>("SELECT 1")
                .await
                .map(drop)
                .map_err(|error| error.to_string())
        }
    });
    let attachment_path = config.data.attachments.clone();
    let backup_path = config.data.backups.clone();
    health.register(HealthCheck::WritableStorage, move || {
        let attachment_path = attachment_path.clone();
        let backup_path = backup_path.clone();
        async move {
            tokio::task::spawn_blocking(move || {
                ensure_writable_directory(&attachment_path).map_err(|error| error.to_string())?;
                ensure_writable_directory(&backup_path).map_err(|error| error.to_string())
            })
            .await
            .map_err(|error| error.to_string())?
        }
    });
    let scheduler_database = database.clone();
    health.register(HealthCheck::Scheduler, move || {
        let database = scheduler_database.clone();
        async move {
            let count = database
                .scalar::<i64>(
                    "SELECT COUNT(DISTINCT job_kind) FROM schedules WHERE enabled = 1 \
                     AND job_kind IN ('workspace.retention', 'integrity.weekly')",
                )
                .await
                .map_err(|error| error.to_string())?;
            if count == 2 {
                Scheduler::new(JobStore::new(database))
                    .validate_enabled()
                    .await
                    .map_err(|error| error.to_string())
            } else {
                Err("critical production schedules are not initialized".to_owned())
            }
        }
    });
    let checked_config = config.clone();
    health.register(HealthCheck::CriticalConfig, move || {
        let config = checked_config.clone();
        async move { config.validate().map_err(|error| error.to_string()) }
    });
    let draining = Arc::clone(draining);
    health.register(HealthCheck::Accepting, move || {
        let stopping = draining.load(Ordering::SeqCst);
        async move {
            if stopping {
                Err("the server is stopping".to_owned())
            } else {
                Ok(())
            }
        }
    });
    health
}

#[allow(clippy::too_many_arguments)]
async fn initialize_production_services(
    database: &Database,
    backups: BackupService,
    workspaces: Arc<WorkspaceRepository>,
    integrity: IntegrityService,
    notion_imports: NotionImportService,
    dns_checker: DnsChecker,
    mail: Arc<MailRepository>,
    mail_certificates: Arc<MailCertificates>,
    send_jobs: crate::mail_send::SendJobState,
    asana_imports: AsanaImportService,
    linear_imports: LinearImportService,
    trello_imports: TrelloImportService,
    obsidian_imports: ObsidianImportService,
    import_notices: crate::import_notice::ImportNotices,
    orbit_imports: OrbitImportService,
    workspace_exports: WorkspaceExportService,
    billing: Option<crate::billing::Billing>,
    webhooks: crate::webhooks::Deliverer,
    concurrency: usize,
    alerts: crate::admin_alerts::AdminAlerts,
) -> Result<ProductionServices, AppError> {
    let store = JobStore::new(database.clone());
    let scheduler = Scheduler::new(store.clone());
    let failure = CancellationToken::new();
    let retention_repository = Arc::clone(&workspaces);
    let retention_database = database.clone();
    let retention_exports = workspace_exports.clone();
    let integrity_service = integrity;
    let integrity_failure = failure.clone();
    let worker_config = WorkerConfig::new(concurrency)
        .map_err(|error| AppError::ProductionServices(error.to_string()))?;
    let worker = Worker::new(store, worker_config)
        .with_handler(maintenance_kind("workspace.retention"), move |_| {
            let repository = Arc::clone(&retention_repository);
            let database = retention_database.clone();
            let exports = retention_exports.clone();
            async move {
                exports.expire(TimestampMillis::now()).await.map_err(|_| {
                    JobError::Retryable("workspace export cleanup failed".to_owned())
                })?;
                repository
                    .run_retention_maintenance()
                    .await
                    .map_err(|_| JobError::Retryable("retention maintenance failed".to_owned()))?;
                crate::oauth::prune_clients(&database)
                    .await
                    .map(|_| ())
                    .map_err(|_| JobError::Retryable("OAuth client pruning failed".to_owned()))
            }
        })
        .and_then(|worker| {
            worker.with_handler(integrity_kind(), move |_| {
                let integrity = integrity_service.clone();
                let failure = integrity_failure.clone();
                async move {
                    integrity.full().await.map_err(|error| match error {
                        IntegrityError::Busy { .. } => JobError::Retryable(error.to_string()),
                        IntegrityError::Failed { .. } => {
                            failure.cancel();
                            JobError::Permanent(error.to_string())
                        }
                    })
                }
            })
        })
        .and_then(|worker| {
            let cleanup = notion_imports.clone();
            let asana_cleanup = asana_imports.clone();
            let linear_cleanup = linear_imports.clone();
            let trello_cleanup = trello_imports.clone();
            let obsidian_cleanup = obsidian_imports.clone();
            let orbit_cleanup = orbit_imports.clone();
            // One hourly schedule expires and fails stale imports of every source.
            worker.with_handler(maintenance_kind(NOTION_CLEANUP), move |_| {
                let service = cleanup.clone();
                let asana = asana_cleanup.clone();
                let linear = linear_cleanup.clone();
                let trello = trello_cleanup.clone();
                let obsidian = obsidian_cleanup.clone();
                let orbit = orbit_cleanup.clone();
                async move {
                    service
                        .expire_stale(TimestampMillis::now())
                        .await
                        .map(|_| ())
                        .map_err(|_| {
                            JobError::Retryable("Notion import cleanup failed".to_owned())
                        })?;
                    asana
                        .expire_stale(TimestampMillis::now())
                        .await
                        .map_err(|_| {
                            JobError::Retryable("Asana import cleanup failed".to_owned())
                        })?;
                    linear
                        .expire_stale(TimestampMillis::now())
                        .await
                        .map_err(|_| {
                            JobError::Retryable("Linear import cleanup failed".to_owned())
                        })?;
                    trello
                        .expire_stale(TimestampMillis::now())
                        .await
                        .map_err(|_| {
                            JobError::Retryable("Trello import cleanup failed".to_owned())
                        })?;
                    obsidian
                        .expire_stale(TimestampMillis::now())
                        .await
                        .map_err(|_| {
                            JobError::Retryable("Obsidian import cleanup failed".to_owned())
                        })?;
                    orbit
                        .expire_stale(TimestampMillis::now())
                        .await
                        .map(|_| ())
                        .map_err(|_| JobError::Retryable("Orbit import cleanup failed".to_owned()))
                }
            })
        })
        .and_then(|worker| {
            let database = database.clone();
            worker.with_handler(maintenance_kind(SCHEDULED_BACKUP), move |_| {
                let database = database.clone();
                let backups = backups.clone();
                let alerts = alerts.clone();
                async move {
                    crate::object_storage::run_scheduled_backup(&database, &backups, &alerts)
                        .await
                        .map_err(JobError::Retryable)
                }
            })
        })
        .and_then(|worker| {
            let databases =
                crate::repositories::databases::DatabaseRepository::new(database.clone());
            worker.with_handler(
                crate::repositories::databases::search_text_job_kind(),
                move |context| {
                    let databases = databases.clone();
                    async move {
                        databases
                            .run_search_text_job(&context.job.payload)
                            .await
                            .map_err(|error| {
                                JobError::Retryable(format!("filling search text failed: {error}"))
                            })
                    }
                },
            )
        })
        .and_then(|worker| {
            let pages = crate::repositories::pages::PageRepository::new(database.clone());
            worker.with_handler(
                crate::repositories::pages::copy_rows_job_kind(),
                move |context| {
                    let pages = pages.clone();
                    async move {
                        pages
                            .run_copy_rows_job(&context.job.payload)
                            .await
                            .map_err(|error| {
                                JobError::Retryable(format!(
                                    "copying database rows failed: {error}"
                                ))
                            })
                    }
                },
            )
        })
        .and_then(|worker| {
            let databases =
                crate::repositories::databases::DatabaseRepository::new(database.clone());
            worker.with_handler(maintenance_kind(ROW_POSITIONS_SPREAD), move |_| {
                let databases = databases.clone();
                async move {
                    while databases.spread_dense_rows().await.map_err(|error| {
                        JobError::Retryable(format!("spreading row positions failed: {error}"))
                    })? > 0
                    {}
                    Ok(())
                }
            })
        })
        .and_then(|worker| {
            let database = database.clone();
            worker.with_handler(maintenance_kind(STATISTICS_REFRESH), move |_| {
                let database = database.clone();
                async move {
                    let tables = database.refresh_statistics().await.map_err(|error| {
                        JobError::Retryable(format!(
                            "refreshing planner statistics failed: {error}"
                        ))
                    })?;
                    if !tables.is_empty() {
                        tracing::info!(?tables, "refreshed planner statistics");
                    }
                    Ok(())
                }
            })
        })
        .and_then(|worker| {
            let databases =
                crate::repositories::databases::DatabaseRepository::new(database.clone());
            worker.with_handler(maintenance_kind(CELL_KEYS_FILL), move |_| {
                let databases = databases.clone();
                async move {
                    while databases.fill_cell_keys().await.map_err(|error| {
                        JobError::Retryable(format!("filling cell keys failed: {error}"))
                    })? > 0
                    {}
                    Ok(())
                }
            })
        })
        .and_then(|worker| {
            let databases =
                crate::repositories::databases::DatabaseRepository::new(database.clone());
            worker.with_handler(
                crate::repositories::databases::computed_values_job_kind(),
                move |context| {
                    let databases = databases.clone();
                    async move {
                        databases
                            .run_computed_values_job(&context.job.payload)
                            .await
                            .map(|_| ())
                            .map_err(|error| {
                                JobError::Retryable(format!(
                                    "storing formula and rollup values failed: {error}"
                                ))
                            })
                    }
                },
            )
        })
        .and_then(|worker| {
            crate::notion::import::register_jobs(worker, notion_imports, import_notices.clone())
        })
        .and_then(|worker| {
            crate::asana::import::register_jobs(worker, asana_imports, import_notices.clone())
        })
        .and_then(|worker| {
            crate::linear::import::register_jobs(worker, linear_imports, import_notices.clone())
        })
        .and_then(|worker| {
            crate::trello::import::register_jobs(worker, trello_imports, import_notices.clone())
        })
        .and_then(|worker| {
            crate::obsidian::import::register_jobs(worker, obsidian_imports, import_notices.clone())
        })
        .and_then(|worker| crate::orbit_import::register_jobs(worker, orbit_imports))
        .and_then(|worker| {
            worker.with_handler(dns_check_kind(), move |context| {
                let checker = dns_checker.clone();
                async move { checker.run(&context.job.payload).await }
            })
        })
        .and_then(|worker| {
            let mail = Arc::clone(&mail);
            worker.with_handler(mail_ingest_kind(), move |context| {
                let mail = Arc::clone(&mail);
                async move {
                    run_ingest_job(
                        &mail,
                        &context.job.payload,
                        context.claim.attempt,
                        context.job.max_attempts,
                    )
                    .await
                }
            })
        })
        .and_then(|worker| {
            worker.with_handler(mail_send_kind(), move |context| {
                let send = send_jobs.clone();
                async move {
                    let outbound_id = send_job_outbound(&context.job.payload)?;
                    let now = send
                        .mail
                        .database()
                        .database_now()
                        .await
                        .map_err(|error| JobError::Retryable(error.to_string()))?;
                    run_send_job(&send, outbound_id, now).await
                }
            })
        })
        .and_then(|worker| {
            let mail = Arc::clone(&mail);
            worker.with_handler(mail_send_sweep_kind(), move |_| {
                let mail = Arc::clone(&mail);
                async move {
                    let now = mail
                        .database()
                        .database_now()
                        .await
                        .map_err(|error| JobError::Retryable(error.to_string()))?;
                    mail.sweep_releases(now)
                        .await
                        .map_err(|error| JobError::Retryable(error.to_string()))?;
                    mail.sweep_deliveries(now)
                        .await
                        .map(|_| ())
                        .map_err(|error| JobError::Retryable(error.to_string()))
                }
            })
        })
        .and_then(|worker| {
            let mail = Arc::clone(&mail);
            worker.with_handler(send_policy_kind(), move |_| {
                let mail = Arc::clone(&mail);
                async move {
                    let now = mail
                        .database()
                        .database_now()
                        .await
                        .map_err(|error| JobError::Retryable(error.to_string()))?;
                    mail.run_send_policy(now)
                        .await
                        .map(|_| ())
                        .map_err(|error| JobError::Retryable(error.to_string()))
                }
            })
        })
        .and_then(|worker| {
            let mail = Arc::clone(&mail);
            worker.with_handler(mail_purge_kind(), move |_| {
                let mail = Arc::clone(&mail);
                async move {
                    let now = TimestampMillis::now();
                    mail.purge(now)
                        .await
                        .map_err(|error| JobError::Retryable(error.to_string()))?;
                    mail.purge_rejected(now)
                        .await
                        .map(|_| ())
                        .map_err(|error| JobError::Retryable(error.to_string()))
                }
            })
        })
        .and_then(|worker| {
            worker.with_handler(maintenance_kind(MAIL_CERTIFICATE_RENEW), move |_| {
                let certificates = Arc::clone(&mail_certificates);
                async move {
                    certificates
                        .renew_if_due()
                        .await
                        .map_err(|error| JobError::Retryable(error.to_string()))
                }
            })
        })
        .and_then(|worker| crate::workspace_export::register_job(worker, workspace_exports))
        .and_then(|worker| crate::import_people::register_job(worker, database.clone()))
        .and_then(|worker| crate::webhooks::delivery::register_job(worker, webhooks))
        .and_then(|worker| match billing {
            Some(billing) => crate::billing::register_jobs(worker, billing),
            None => Ok(worker),
        })
        .map_err(|error| AppError::ProductionServices(error.to_string()))?;

    let now = database
        .database_now()
        .await
        .map_err(|error| AppError::ProductionServices(error.to_string()))?;
    ensure_schedule(
        &scheduler,
        "workspace.retention",
        Duration::from_secs(24 * 60 * 60),
        now,
    )
    .await?;
    database
        .execute("UPDATE schedules SET enabled = 0 WHERE job_kind = 'backup.daily'")
        .await
        .map_err(|error| AppError::ProductionServices(error.to_string()))?;
    database
        .execute("DELETE FROM jobs WHERE kind = 'backup.daily'")
        .await
        .map_err(|error| AppError::ProductionServices(error.to_string()))?;
    ensure_schedule(
        &scheduler,
        "integrity.weekly",
        Duration::from_secs(7 * 24 * 60 * 60),
        now,
    )
    .await?;
    ensure_schedule(
        &scheduler,
        SCHEDULED_BACKUP,
        Duration::from_secs(60 * 60),
        now,
    )
    .await?;
    ensure_schedule(
        &scheduler,
        NOTION_CLEANUP,
        Duration::from_secs(60 * 60),
        now,
    )
    .await?;
    // Pending domains every 10 minutes; the job picks the domains that are due.
    ensure_schedule(
        &scheduler,
        DNS_CHECK_JOB,
        Duration::from_millis(PENDING_CHECK_MS.unsigned_abs()),
        now,
    )
    .await?;
    // Stranded releases (a failed release, a DKIM key active again) every 5 minutes.
    ensure_schedule(
        &scheduler,
        SEND_SWEEP_JOB,
        Duration::from_millis(SEND_SWEEP_MS.unsigned_abs()),
        now,
    )
    .await?;
    // Promotes `new` workspaces that sent cleanly for 14 days.
    ensure_schedule(
        &scheduler,
        SEND_POLICY_JOB,
        Duration::from_secs(24 * 60 * 60),
        now,
    )
    .await?;
    ensure_schedule(
        &scheduler,
        PURGE_JOB,
        Duration::from_secs(24 * 60 * 60),
        now,
    )
    .await?;
    ensure_schedule(
        &scheduler,
        MAIL_CERTIFICATE_RENEW,
        Duration::from_secs(24 * 60 * 60),
        now,
    )
    .await?;
    ensure_schedule(
        &scheduler,
        SEARCH_TEXT_FILL,
        Duration::from_secs(60 * 60),
        now,
    )
    .await?;
    ensure_schedule(
        &scheduler,
        ROW_POSITIONS_SPREAD,
        Duration::from_secs(24 * 60 * 60),
        now,
    )
    .await?;
    ensure_schedule(
        &scheduler,
        CELL_KEYS_FILL,
        Duration::from_secs(60 * 60),
        now,
    )
    .await?;
    ensure_schedule(
        &scheduler,
        COMPUTED_VALUES_FILL,
        Duration::from_secs(60 * 60),
        now,
    )
    .await?;
    ensure_schedule(
        &scheduler,
        STATISTICS_REFRESH,
        Duration::from_secs(60 * 60),
        now,
    )
    .await?;
    scheduler
        .validate_enabled()
        .await
        .map_err(|error| AppError::ProductionServices(error.to_string()))?;

    Ok(ProductionServices {
        worker,
        scheduler,
        integrity_failure: failure,
    })
}

async fn ensure_schedule(
    scheduler: &Scheduler,
    kind: &str,
    cadence: Duration,
    now: TimestampMillis,
) -> Result<(), AppError> {
    scheduler
        .ensure(&RecurringSchedule::interval(
            if kind == "integrity.weekly" {
                integrity_kind()
            } else {
                maintenance_kind(kind)
            },
            json!({}),
            cadence,
            now,
        ))
        .await
        .map_err(|error| AppError::ProductionServices(error.to_string()))
}

fn maintenance_kind(name: &str) -> JobKind {
    JobKind::new(name).with_concurrency_limit(1)
}

fn integrity_kind() -> JobKind {
    JobKind::new("integrity.weekly")
        .with_retry_policy(1, Vec::new())
        .with_concurrency_limit(1)
}

async fn run_scheduler_service(
    scheduler: Scheduler,
    database: Database,
    shutdown: CancellationToken,
) -> Result<(), String> {
    loop {
        let materialized = match database.database_now().await {
            Ok(now) => scheduler.materialize_due(now).await.map(drop),
            Err(error) => Err(ScheduleError::from(error)),
        };
        match materialized {
            Ok(()) => {}
            Err(ScheduleError::Database(error))
                if orbit_platform::is_transient_lock_error(&error) =>
            {
                tracing::warn!(%error, "scheduler: the database is busy; retrying on the next round");
            }
            Err(error) => return Err(error.to_string()),
        }
        tokio::select! {
            () = shutdown.cancelled() => return Ok(()),
            () = tokio::time::sleep(Duration::from_secs(60)) => {}
        }
    }
}

/// Stops serving when the database ownership lock is lost (e.g. a dropped Postgres connection
/// releases it), so a restore cannot run while this server still writes.
async fn watch_database_ownership(
    database: Database,
    shutdown: CancellationToken,
) -> Result<(), String> {
    loop {
        tokio::select! {
            () = shutdown.cancelled() => return Ok(()),
            () = tokio::time::sleep(OWNERSHIP_CHECK_INTERVAL) => {}
        }
        database
            .verify_ownership()
            .await
            .map_err(|error| error.to_string())?;
    }
}

/// Applies the saved image proxy limit (Admin → Limits or `ORBIT_IMAGE_PROXY_FETCHES`) now and every minute, so
/// a change reaches every server without a restart. A failed read keeps the current limit until the next round.
async fn follow_image_proxy_limit(
    database: Database,
    proxy: Arc<crate::mail_image_proxy::ImageProxy>,
    shutdown: CancellationToken,
) -> Result<(), String> {
    let settings =
        crate::repositories::instance_settings::InstanceSettingsRepository::new(database);
    loop {
        match settings.limits().await {
            Ok(limits) => proxy.set_max_fetches(limits.image_proxy_fetches as usize),
            Err(error) => tracing::warn!(%error, "the image proxy limit could not be read"),
        }
        tokio::select! {
            () = shutdown.cancelled() => return Ok(()),
            () = tokio::time::sleep(Duration::from_secs(60)) => {}
        }
    }
}

/// Runs a background service of [`App::serve`]; its error names it.
fn spawn_service(
    services: &mut JoinSet<Result<(), String>>,
    name: &'static str,
    service: impl Future<Output = Result<(), String>> + Send + 'static,
) {
    services.spawn(async move { service.await.map_err(|error| format!("{name}: {error}")) });
}

fn joined_service_error(
    result: Option<Result<Result<(), String>, tokio::task::JoinError>>,
) -> String {
    match result {
        None => "all background services stopped unexpectedly".to_owned(),
        Some(Ok(Ok(()))) => "background service stopped after shutdown".to_owned(),
        Some(Ok(Err(error))) => error,
        Some(Err(error)) => error.to_string(),
    }
}

fn abort_services(services: &mut JoinSet<Result<(), String>>) {
    services.abort_all();
}

#[cfg(test)]
async fn drain_services(services: &mut JoinSet<Result<(), String>>, deadline: Duration) -> bool {
    let drain = async { while services.join_next().await.is_some() {} };
    if tokio::time::timeout(deadline, drain).await.is_err() {
        abort_services(services);
        true
    } else {
        false
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use orbit_platform::{EnvironmentMode, Id};
    use tempfile::TempDir;
    use tokio::io::AsyncWriteExt;

    use crate::static_assets::TEST_FRONTEND;

    #[tokio::test]
    async fn a_client_that_does_not_finish_its_headers_is_disconnected() {
        use tokio::io::AsyncReadExt;

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = listener.local_addr().unwrap();
        let router = Router::new().route(
            "/peer",
            axum::routing::get(|ConnectInfo(peer): ConnectInfo<SocketAddr>| async move {
                peer.ip().to_string()
            }),
        );
        let shutdown = CancellationToken::new();
        let server = tokio::spawn(serve_http(
            listener,
            router,
            Duration::from_millis(200),
            shutdown.clone(),
        ));

        // A complete request is served, with the peer address.
        let mut client = tokio::net::TcpStream::connect(address).await.unwrap();
        client
            .write_all(b"GET /peer HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
            .await
            .unwrap();
        let mut response = String::new();
        client.read_to_string(&mut response).await.unwrap();
        assert!(response.starts_with("HTTP/1.1 200"), "{response}");
        assert!(response.ends_with("127.0.0.1"), "{response}");

        // One that stops in the middle of its headers is closed after the timeout.
        let mut slow = tokio::net::TcpStream::connect(address).await.unwrap();
        slow.write_all(b"GET /peer HTTP/1.1\r\nHost: x\r\n")
            .await
            .unwrap();
        let mut rest = Vec::new();
        tokio::time::timeout(Duration::from_secs(5), slow.read_to_end(&mut rest))
            .await
            .expect("the server closes a connection whose headers never end")
            .ok();

        shutdown.cancel();
        tokio::time::timeout(Duration::from_secs(5), server)
            .await
            .expect("the server stops after shutdown")
            .unwrap()
            .unwrap();
    }

    fn test_config(root: &TempDir) -> Config {
        let mut config = Config {
            environment: EnvironmentMode::Development,
            app_key: Some(orbit_platform::AppKey::new([1; 32])),
            ..Config::default()
        };
        config.data.database = root.path().join("data/orbit.sqlite");
        config.data.attachments = root.path().join("data/attachments");
        config.data.backups = root.path().join("backups");
        config
    }

    #[tokio::test]
    async fn composed_backup_waits_for_a_live_upload_mutation() {
        let root = TempDir::new().unwrap();
        let app = App::build(test_config(&root), &TEST_FRONTEND)
            .await
            .unwrap();
        let uploads = app.attachments.uploads.clone();
        let (mut writer, reader) = tokio::io::duplex(64);
        writer.write_all(b"in progress").await.unwrap();
        let upload = tokio::spawn(async move {
            uploads
                .stage(Id::new_v7(), Id::new_v7(), "progress.txt", reader)
                .await
        });
        let temporary = root.path().join("data/attachments/temporary");
        tokio::time::timeout(Duration::from_secs(2), async {
            loop {
                if std::fs::read_dir(&temporary).is_ok_and(|mut entries| entries.next().is_some()) {
                    break;
                }
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();

        let backups = app.backups.clone();
        let database = app.database.clone();
        let mut backup = tokio::spawn(async move { backups.create(&database).await });
        assert!(
            tokio::time::timeout(Duration::from_millis(50), &mut backup)
                .await
                .is_err(),
            "backup must wait while the composed upload service holds the mutation guard"
        );

        drop(writer);
        upload.await.unwrap().unwrap();
        tokio::time::timeout(Duration::from_secs(2), backup)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
    }

    #[tokio::test]
    async fn composed_backup_waits_for_retention_attachment_mutation() {
        let root = TempDir::new().unwrap();
        let app = App::build(test_config(&root), &TEST_FRONTEND)
            .await
            .unwrap();
        let transaction = app.database.immediate_transaction().await.unwrap();
        let workspaces = Arc::clone(&app.workspaces);
        let retention = tokio::spawn(async move { workspaces.run_retention_maintenance().await });
        tokio::time::sleep(Duration::from_millis(50)).await;

        let backups = app.backups.clone();
        let database = app.database.clone();
        let mut backup = tokio::spawn(async move { backups.create(&database).await });
        assert!(
            tokio::time::timeout(Duration::from_millis(50), &mut backup)
                .await
                .is_err(),
            "backup must wait while retention holds the shared mutation guard"
        );

        transaction.rollback().await.unwrap();
        retention.await.unwrap().unwrap();
        tokio::time::timeout(Duration::from_secs(2), backup)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn shutdown_deadline_does_not_join_a_non_yielding_service() {
        let mut services = JoinSet::new();
        services.spawn(async {
            std::thread::sleep(Duration::from_millis(500));
            Ok::<(), String>(())
        });

        let started = std::time::Instant::now();
        assert!(drain_services(&mut services, Duration::from_millis(20)).await);
        assert!(started.elapsed() < Duration::from_millis(250));
    }
}
