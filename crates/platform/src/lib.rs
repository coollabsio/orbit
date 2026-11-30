//! Reusable platform interfaces for Orbit.

mod auth;
mod backup;
mod config;
mod db;
mod files;
mod frame_origins;
mod health;
mod http;
mod id;
mod integrity;
mod jobs;
mod net;
mod observability;
mod problem;
mod time;

pub use auth::{
    AuthenticatedUser, COMMON_PASSWORD_DATASET_VERSION, EmailFailures, InMemorySessionStore,
    IssuedSession, IssuedToken, LoginReservation, LoginThrottler, OneTimeTokenStore, PasswordError,
    PasswordExecutor, PasswordService, PasswordVerification, SessionError, SessionRecord,
    SessionStore, THROTTLE_WINDOW_MILLIS, ThrottleDecision, TokenError, TokenKind,
    generate_opaque_token, normalize_email,
};
pub use backup::{
    AttachmentMutationCoordinator, AttachmentMutationGuard, AttachmentOperationGuard,
    BackupEncryption, BackupError, BackupFile, BackupKind, BackupManifest, BackupService,
    BackupSnapshot, SnapshotReader, SnapshotRow,
};
pub use config::{
    ApnsConfig, AppKey, BackupSchedule, BillingConfig, Config, ConfigError, DataConfig,
    EnvironmentMode, FcmConfig, HttpConfig, InstanceConfig, JobsConfig, MailConfig, MailMode,
    MetricsConfig, OAuthClientConfig, OidcConfig, Plan, RateLimitConfig, Secret, SmtpConfig,
    SmtpSecurity, TrialConfig, UploadConfig, oidc_display_name, oidc_issuer, redact_database_url,
};
pub use db::{
    Access, Backend, Column, Database, DatabaseConfig, DatabaseError, Flag, GuardedMigrationError,
    Migration, MigrationError, MigrationRunner, NotBool, PendingMigration, Row, Separated,
    Singleton, SqlBuilder, TestDatabase, TestDatabaseError, WriteLockMode, WriteScope,
    begin_write_transaction, is_transient_lock_error, lock_database_ownership,
    run_guarded_migrations, run_write_lock_monitor, testing_postgres, write_lock_sql,
};
pub use files::detect_media_type;
pub use files::{
    AdoptedObject, AuthorizedAttachment, BLOB_REFERENCE_COUNT, BlobDownload, BlobFuture,
    BlobMoveStatus, BlobObject, BlobReader, BlobStore, BlobStoreError, ContentDisposition,
    DownloadMetadata, FinalizedAttachment, FinalizedBlob, INLINE_IMAGE_TYPES, LocalBlobStore,
    NewAttachmentReference, ObjectStorage, ObjectStorageState, PreparedBlob, PreparedUpload,
    ReconcileResult, S3_DELETE_DELAY_MILLIS, S3Bucket, S3Config, S3Error, S3Object,
    SHRINK_MIN_BYTES, SigV4Credentials, SigV4Request, StagedUpload, StoredObject, TieredBlobStore,
    UploadError, UploadFinalization, UploadLimitError, UploadLimits, UploadService,
    WORKSPACE_STORAGE_USED, WorkspaceBucket, shrink_image, sigv4_authorization,
};
#[cfg(any(test, feature = "test-support"))]
pub use files::{FakeS3Stats, start_fake_s3, start_fake_s3_with_stats};
pub use frame_origins::{CspFrameSources, FramePolicy, frame_origin, frame_origin_list};
pub use health::{HealthCheck, HealthCheckResult, HealthRegistry, ReadinessReport};
pub use http::{
    ClientIp, ErrorCause, HttpLimits, HttpPlatformLayer, LargeUpload, OriginPolicy, RawUpload,
    RequestId, RequestTransport, bearer_token, rate_limit_ip,
};
pub use id::{Id, ParseIdError};
pub use integrity::{IntegrityError, IntegrityService};
pub use jobs::{
    CatchUpMode, Claim, ClaimSelection, CronSchedule, Job, JobContext, JobError, JobKind,
    JobKindRegistrationError, JobKindRegistry, JobLimits, JobPriority, JobQueue, JobState,
    JobStore, JobStoreError, RecurringSchedule, ScheduleError, Scheduler, Worker, WorkerConfig,
    WorkerConfigError, WorkerError, load_limit_overrides,
};
pub use net::{PublicResolver, is_public_ip};
pub use observability::{TracingFormat, init_tracing};
pub use problem::{ConflictMetadata, Problem};
pub use time::TimestampMillis;
