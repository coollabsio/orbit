mod builder;
mod migrate;
mod row;
mod test_db;
mod write_lock;

use std::any::Any;
use std::fmt;
use std::fs::{self, File, OpenOptions};
use std::panic::Location;
use std::path::{Path, PathBuf};
use std::str::FromStr;
use std::sync::{Arc, Mutex, PoisonError};
use std::time::Duration;

use fs2::FileExt;
use sha2::{Digest, Sha256};
use sqlx::any::AnyPoolOptions;
use sqlx::postgres::{PgConnectOptions, PgConnection, PgPool, PgPoolOptions};
use sqlx::sqlite::{SqliteConnectOptions, SqliteConnection, SqliteJournalMode};
use sqlx::{AnyPool, Connection, Decode, Transaction, Type};
use thiserror::Error;

use crate::{Id, TimestampMillis};

pub use builder::{Separated, SqlBuilder};
pub(crate) use migrate::metadata_table_sql;
pub use migrate::{
    GuardedMigrationError, Migration, MigrationError, MigrationRunner, PendingMigration,
    run_guarded_migrations,
};
pub use row::{Column, Flag, NotBool, Row};
pub use test_db::{TestDatabase, TestDatabaseError};
pub use write_lock::{
    WriteLockMode, WriteScope, begin_write_transaction, run_write_lock_monitor, write_lock_sql,
};

/// Server URL (e.g. `postgres://orbit:orbit@127.0.0.1:15432/orbit`) that makes tests run on
/// Postgres; see [`Database::open`].
const TEST_POSTGRES_ENV: &str = "ORBIT_TEST_POSTGRES_URL";
/// Advisory lock held by the connection that owns a Postgres database, for the whole process:
/// shared by the servers and online CLI commands, exclusive for restore and reset.
const POSTGRES_SHARED_OWNERSHIP_LOCK: &str =
    "SELECT pg_try_advisory_lock_shared(8030594652542119799)";
const POSTGRES_EXCLUSIVE_OWNERSHIP_LOCK: &str = "SELECT pg_try_advisory_lock(8030594652542119799)";
/// Session advisory lock that lets one process at a time apply migrations.
const POSTGRES_MIGRATION_LOCK: &str = "SELECT pg_advisory_lock(8030594652542123517)";
const POSTGRES_MIGRATION_UNLOCK: &str = "SELECT pg_advisory_unlock(8030594652542123517)";
/// How long the ownership connection may take to answer before the lock counts as lost.
const POSTGRES_OWNERSHIP_TIMEOUT: Duration = Duration::from_secs(5);
/// A SQLite connection plans with the statistics it read when it opened: an `ANALYZE` on another
/// connection does not reach it. So connections are replaced after this time, and new ones read
/// the statistics of [`Database::refresh_statistics`].
const SQLITE_CONNECTION_LIFETIME: Duration = Duration::from_secs(30 * 60);
/// [`Database::refresh_statistics`] analyzes a table again when its row count moved this
/// fraction away from the count of its statistics.
const STATISTICS_DRIFT: f64 = 0.25;
/// True when the database orders and folds text like SQLite: code-point order (BINARY) and
/// Unicode case folding, also in the text search parser.
const POSTGRES_LOCALE_CHECK: &str = "SELECT 'B' < 'a' AND lower('Ü') = 'ü' AND to_tsvector('simple', 'Ü') = to_tsvector('simple', 'ü')";
/// How Orbit creates (or needs) a Postgres database: see `POSTGRES_LOCALE_CHECK`.
const POSTGRES_DATABASE_OPTIONS: &str = "TEMPLATE template0 ENCODING 'UTF8' \
    LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'";
/// Whether tests run on Postgres (`ORBIT_TEST_POSTGRES_URL` is set), for tests that only make
/// sense on SQLite (files, PRAGMAs, old SQLite migrations).
#[must_use]
pub fn testing_postgres() -> bool {
    test_postgres_url().is_some()
}

/// Whether `error` only means that the database is busy: SQLite's `SQLITE_BUSY` /
/// `SQLITE_LOCKED` after the busy timeout, a Postgres lock timeout, deadlock or serialization
/// failure, or no free pool connection within the acquire timeout. The same statement can succeed
/// later, so a background loop retries it on its next round instead of stopping the server.
#[must_use]
pub fn is_transient_lock_error(error: &sqlx::Error) -> bool {
    if matches!(error, sqlx::Error::PoolTimedOut) {
        return true;
    }
    let Some(error) = error.as_database_error() else {
        return false;
    };
    let code = error.code().unwrap_or_default();
    if error
        .try_downcast_ref::<sqlx::sqlite::SqliteError>()
        .is_some()
    {
        // An extended result code; its low byte is the primary one.
        return code
            .parse::<i32>()
            .is_ok_and(|code| matches!(code & 0xff, 5 | 6));
    }
    error
        .try_downcast_ref::<sqlx::postgres::PgDatabaseError>()
        .is_some_and(|_| matches!(code.as_ref(), "55P03" | "40P01" | "40001"))
}

fn test_postgres_url() -> Option<String> {
    std::env::var(TEST_POSTGRES_ENV)
        .ok()
        .filter(|url| !url.is_empty())
}

#[derive(Clone, Copy, Debug, Default, Eq, PartialEq, serde::Deserialize, serde::Serialize)]
#[serde(rename_all = "snake_case")]
pub enum Backend {
    #[default]
    Sqlite,
    Postgres,
}

/// How an open holds the database against other Orbit processes. A SQLite database is always
/// held alone; on Postgres several servers share it, and restore and reset need it alone.
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub enum Access {
    #[default]
    Exclusive,
    Shared,
}

#[derive(Clone, Eq, PartialEq)]
pub struct DatabaseConfig {
    /// The SQLite database. With `postgres_url` it is not opened, but still anchors files that
    /// live next to the database (e.g. `app.key`).
    pub path: PathBuf,
    /// Opens this Postgres database instead of the SQLite file at `path`.
    pub postgres_url: Option<String>,
    pub max_connections: u32,
    pub busy_timeout: Duration,
    pub access: Access,
    /// Postgres only: see [`WriteLockMode`].
    pub write_lock: WriteLockMode,
}

impl DatabaseConfig {
    #[must_use]
    pub fn new(path: impl Into<PathBuf>) -> Self {
        Self {
            path: path.into(),
            postgres_url: None,
            max_connections: 5,
            busy_timeout: Duration::from_secs(5),
            access: Access::Exclusive,
            write_lock: WriteLockMode::default(),
        }
    }

    /// Lets other Orbit processes use the Postgres database at the same time (no effect on SQLite).
    #[must_use]
    pub fn shared(self) -> Self {
        Self {
            access: Access::Shared,
            ..self
        }
    }

    /// The database of `[data]`: Postgres when `database_url` is set, else the SQLite file.
    #[must_use]
    pub fn for_data(data: &crate::DataConfig) -> Self {
        let default = Self::new(&data.database);
        let backend_default = if data.database_url.is_some() {
            20
        } else {
            default.max_connections
        };
        Self {
            postgres_url: data.database_url.clone(),
            max_connections: data.max_connections.unwrap_or(backend_default),
            write_lock: data.write_lock,
            ..default
        }
    }
}

impl fmt::Debug for DatabaseConfig {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter
            .debug_struct("DatabaseConfig")
            .field("path", &self.path)
            .field(
                "postgres_url",
                &self.postgres_url.as_deref().map(crate::redact_database_url),
            )
            .field("max_connections", &self.max_connections)
            .field("busy_timeout", &self.busy_timeout)
            .field("access", &self.access)
            .field("write_lock", &self.write_lock)
            .finish()
    }
}

#[derive(Clone, Debug)]
pub struct Database {
    inner: Arc<DatabaseInner>,
}

#[derive(Debug)]
struct DatabaseInner {
    pool: AnyPool,
    backend: Backend,
    /// The native pool of a Postgres database, for `COPY` (backups), which the Any driver lacks.
    postgres: Option<PgPool>,
    write_lock: WriteLockMode,
    path: PathBuf,
    ownership: Ownership,
    extensions: Extensions,
}

/// What keeps other Orbit processes from opening the database while this one runs.
#[derive(Debug)]
enum Ownership {
    /// The `<database>.lock` file next to the SQLite database.
    File { _lock: File },
    /// The connection that holds the ownership advisory lock, and in tests on Postgres also the
    /// lock file of the SQLite path the database stands in for.
    Postgres {
        connection: tokio::sync::Mutex<PgConnection>,
        _file: Option<File>,
    },
}

/// Held by the one process of the database that does some work now (see
/// [`Database::try_singleton`]). Dropping it releases it: on Postgres its connection closes.
pub struct Singleton(Option<sqlx::pool::PoolConnection<sqlx::Postgres>>);

impl Drop for Singleton {
    fn drop(&mut self) {
        if let Some(connection) = self.0.as_mut() {
            connection.close_on_drop();
        }
    }
}

/// Held while this process applies migrations; [`MigrationLock::release`] lets the next one in.
pub(crate) struct MigrationLock<'a>(Option<tokio::sync::MutexGuard<'a, PgConnection>>);

impl MigrationLock<'_> {
    pub(crate) async fn release(self) -> Result<(), sqlx::Error> {
        if let Some(mut connection) = self.0 {
            sqlx::query(POSTGRES_MIGRATION_UNLOCK)
                .execute(&mut *connection)
                .await?;
        }
        Ok(())
    }
}

/// Process-wide services bound to one open database (at most one value per type), e.g. the
/// server's in-memory co-editing hub, which must be shared by every repository of the database.
#[derive(Default)]
struct Extensions(Mutex<Vec<Arc<dyn Any + Send + Sync>>>);

impl fmt::Debug for Extensions {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("Extensions")
    }
}

#[derive(Debug, Error)]
pub enum DatabaseError {
    #[error("failed to create database directory {path}: {source}")]
    CreateDirectory {
        path: PathBuf,
        #[source]
        source: std::io::Error,
    },
    #[error("failed to open database ownership lock {path}: {source}")]
    OpenOwnershipLock {
        path: PathBuf,
        #[source]
        source: std::io::Error,
    },
    #[error("database is already owned by another Orbit process: {path}")]
    AlreadyOwned { path: PathBuf },
    #[error("lost the database ownership lock: {reason}")]
    OwnershipLost { reason: String },
    #[error("database file has more than one hard link, which SQLite does not support: {path}")]
    HardLinked { path: PathBuf },
    #[error("failed to open SQLite database {path}: {source}")]
    OpenDatabase {
        path: PathBuf,
        #[source]
        source: sqlx::Error,
    },
    /// `url` has its password redacted.
    #[error("failed to open Postgres database {url}: {source}")]
    OpenPostgres {
        url: String,
        #[source]
        source: sqlx::Error,
    },
    /// `url` has its password redacted.
    #[error(
        "Postgres database {url} does not order and fold text like Orbit needs; create it with \
         CREATE DATABASE <name> TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER builtin \
         BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'"
    )]
    PostgresLocale { url: String },
}

/// Takes the lock that makes this process the only owner of the database at `path`, creating an
/// empty database file if none exists. The lock is a separate `<database>.lock` file next to the
/// resolved database path: on macOS a `flock` on the database file itself also blocks SQLite's own
/// `fcntl` locks, so SQLite fails with "database is locked" (code 5). Symlink aliases resolve to the
/// same lock file; hard links are refused, because SQLite does not support them.
pub fn lock_database_ownership(path: &Path) -> Result<File, DatabaseError> {
    let open_error = |source| DatabaseError::OpenOwnershipLock {
        path: path.to_owned(),
        source,
    };
    // An existing file is not opened: closing a file descriptor drops this process's `fcntl`
    // locks on that file, including the locks of SQLite connections that are open on it.
    let database_path = match fs::canonicalize(path) {
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
            OpenOptions::new()
                .create(true)
                .write(true)
                .truncate(false)
                .open(path)
                .map_err(open_error)?;
            fs::canonicalize(path)
        }
        result => result,
    }
    .map_err(open_error)?;

    #[cfg(unix)]
    {
        use std::os::unix::fs::MetadataExt;

        if fs::metadata(&database_path).map_err(open_error)?.nlink() > 1 {
            return Err(DatabaseError::HardLinked {
                path: path.to_owned(),
            });
        }
    }

    let mut lock_path = database_path.into_os_string();
    lock_path.push(".lock");
    let lock_path = PathBuf::from(lock_path);
    let ownership_lock = OpenOptions::new()
        .create(true)
        .read(true)
        .write(true)
        .truncate(false)
        .open(&lock_path)
        .map_err(|source| DatabaseError::OpenOwnershipLock {
            path: lock_path,
            source,
        })?;
    ownership_lock
        .try_lock_exclusive()
        .map_err(|_| DatabaseError::AlreadyOwned {
            path: path.to_owned(),
        })?;
    Ok(ownership_lock)
}

impl Database {
    /// Opens the SQLite database at `config.path`, or the Postgres database of
    /// `config.postgres_url`.
    ///
    /// Test-only switch: when `ORBIT_TEST_POSTGRES_URL` names a Postgres server and the config is
    /// SQLite-only, the SQLite path is mapped to its own database on that server,
    /// `orbit_t_<first 20 hex digits of sha256(absolute path)>`, so every existing test runs on
    /// Postgres unchanged. A path that did not exist before this open gets a fresh database; an
    /// existing one keeps its data, like a reopened SQLite file.
    pub async fn open(config: &DatabaseConfig) -> Result<Self, DatabaseError> {
        sqlx::any::install_default_drivers();
        if let Some(parent) = config.path.parent() {
            fs::create_dir_all(parent).map_err(|source| DatabaseError::CreateDirectory {
                path: parent.to_owned(),
                source,
            })?;
        }

        if let Some(url) = &config.postgres_url {
            return Self::open_postgres(config, url, None).await;
        }
        if let Some(server) = test_postgres_url() {
            let existed = config.path.exists();
            let ownership_lock = lock_database_ownership(&config.path)?;
            let url = create_test_database(&server, &config.path, !existed)
                .await
                .map_err(|source| DatabaseError::OpenPostgres {
                    url: crate::redact_database_url(&server),
                    source,
                })?;
            return Self::open_postgres(config, &url, Some(ownership_lock)).await;
        }
        Self::open_sqlite(config).await
    }

    async fn open_sqlite(config: &DatabaseConfig) -> Result<Self, DatabaseError> {
        let ownership_lock = lock_database_ownership(&config.path)?;
        let open_error = |source| DatabaseError::OpenDatabase {
            path: config.path.clone(),
            source,
        };

        let options = SqliteConnectOptions::new()
            .filename(&config.path)
            .create_if_missing(true)
            .foreign_keys(true)
            .journal_mode(SqliteJournalMode::Wal)
            .busy_timeout(config.busy_timeout);
        // The Any driver only takes a URL. A native connection creates the file and switches it to
        // WAL (a persistent mode); the per-connection settings are applied after connecting.
        SqliteConnection::connect_with(&options)
            .await
            .map_err(open_error)?
            .close()
            .await
            .map_err(open_error)?;
        let absolute =
            fs::canonicalize(&config.path).map_err(|source| DatabaseError::OpenOwnershipLock {
                path: config.path.clone(),
                source,
            })?;
        let url = format!("sqlite://{}?mode=rwc", percent_encode_path(&absolute));
        let busy_timeout = config.busy_timeout.as_millis();
        let pool = AnyPoolOptions::new()
            .max_connections(config.max_connections)
            .max_lifetime(SQLITE_CONNECTION_LIFETIME)
            .after_connect(move |connection, _| {
                Box::pin(async move {
                    sqlx::raw_sql(sqlx::AssertSqlSafe(format!(
                        "PRAGMA foreign_keys = ON; PRAGMA busy_timeout = {busy_timeout};"
                    )))
                    .execute(connection)
                    .await?;
                    Ok(())
                })
            })
            .connect(&url)
            .await
            .map_err(open_error)?;

        Ok(Self {
            inner: Arc::new(DatabaseInner {
                pool,
                backend: Backend::Sqlite,
                postgres: None,
                write_lock: config.write_lock,
                path: config.path.clone(),
                ownership: Ownership::File {
                    _lock: ownership_lock,
                },
                extensions: Extensions::default(),
            }),
        })
    }

    async fn open_postgres(
        config: &DatabaseConfig,
        url: &str,
        ownership_file: Option<File>,
    ) -> Result<Self, DatabaseError> {
        let open_error = |source| DatabaseError::OpenPostgres {
            url: crate::redact_database_url(url),
            source,
        };
        let options = PgConnectOptions::from_str(url).map_err(open_error)?;

        // A closed owner's session can take a moment to end on the server, so a reopen retries
        // briefly before it reports the database as owned.
        let mut connection = PgConnection::connect_with(&options)
            .await
            .map_err(open_error)?;
        let lock = match config.access {
            Access::Exclusive => POSTGRES_EXCLUSIVE_OWNERSHIP_LOCK,
            Access::Shared => POSTGRES_SHARED_OWNERSHIP_LOCK,
        };
        let mut attempts = 0;
        loop {
            let owned: bool = sqlx::query_scalar(lock)
                .fetch_one(&mut connection)
                .await
                .map_err(open_error)?;
            if owned {
                break;
            }
            attempts += 1;
            if attempts == 20 {
                return Err(DatabaseError::AlreadyOwned {
                    path: config.path.clone(),
                });
            }
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        let locale_ok: bool = sqlx::query_scalar(POSTGRES_LOCALE_CHECK)
            .fetch_one(&mut connection)
            .await
            .map_err(open_error)?;
        if !locale_ok {
            return Err(DatabaseError::PostgresLocale {
                url: crate::redact_database_url(url),
            });
        }

        let postgres = PgPoolOptions::new()
            .max_connections(config.max_connections)
            .connect_with(options)
            .await
            .map_err(open_error)?;
        let pool = AnyPoolOptions::new()
            .max_connections(config.max_connections)
            .connect(url)
            .await
            .map_err(open_error)?;

        Ok(Self {
            inner: Arc::new(DatabaseInner {
                pool,
                backend: Backend::Postgres,
                postgres: Some(postgres),
                write_lock: config.write_lock,
                path: config.path.clone(),
                ownership: Ownership::Postgres {
                    connection: tokio::sync::Mutex::new(connection),
                    _file: ownership_file,
                },
                extensions: Extensions::default(),
            }),
        })
    }

    #[must_use]
    pub fn backend(&self) -> Backend {
        self.inner.backend
    }

    /// Waits until no other process applies migrations to this database. Holds the ownership
    /// connection, so a process that dies releases the lock with its session.
    pub(crate) async fn lock_migrations(&self) -> Result<MigrationLock<'_>, sqlx::Error> {
        let Ownership::Postgres { connection, .. } = &self.inner.ownership else {
            return Ok(MigrationLock(None));
        };
        let mut connection = connection.lock().await;
        sqlx::query(POSTGRES_MIGRATION_LOCK)
            .execute(&mut *connection)
            .await?;
        Ok(MigrationLock(Some(connection)))
    }

    /// Takes the lock named `name` if no other process of the database holds it: work that one
    /// server at a time does. A SQLite database has one process, so it always gets it.
    pub async fn try_singleton(&self, name: &str) -> Result<Option<Singleton>, sqlx::Error> {
        let Some(postgres) = &self.inner.postgres else {
            return Ok(Some(Singleton(None)));
        };
        let digest = Sha256::digest(format!("orbit.singleton.{name}").as_bytes());
        let key = i64::from_be_bytes(digest[..8].try_into().expect("a digest has 8 bytes"));
        let mut connection = postgres.acquire().await?;
        let held: bool = sqlx::query_scalar("SELECT pg_try_advisory_lock($1)")
            .bind(key)
            .fetch_one(&mut *connection)
            .await?;
        Ok(held.then(|| Singleton(Some(connection))))
    }

    /// Fails when this process may no longer hold the database: on Postgres the session that holds
    /// the ownership lock is gone or does not answer, so the server holds no lock and must stop.
    /// A SQLite file lock cannot be lost.
    pub async fn verify_ownership(&self) -> Result<(), DatabaseError> {
        let Ownership::Postgres { connection, .. } = &self.inner.ownership else {
            return Ok(());
        };
        let mut connection = connection.lock().await;
        match tokio::time::timeout(POSTGRES_OWNERSHIP_TIMEOUT, connection.ping()).await {
            Ok(Ok(())) => Ok(()),
            Ok(Err(error)) => Err(DatabaseError::OwnershipLost {
                reason: error.to_string(),
            }),
            Err(_) => Err(DatabaseError::OwnershipLost {
                reason: "the lock connection did not answer".to_owned(),
            }),
        }
    }

    /// SQLite: a full `ANALYZE` of each table whose statistics are missing or whose row count
    /// moved [`STATISTICS_DRIFT`] away from them, one table per statement, so the write lock is
    /// held for one table at a time. Returns the tables it analyzed. Postgres: nothing
    /// (autovacuum analyzes).
    ///
    /// Not `PRAGMA optimize` (<https://sqlite.org/pragma.html#pragma_optimize>): it analyzes a
    /// table again only after a tenfold change of its size. An approximate `ANALYZE`
    /// (`analysis_limit`, <https://sqlite.org/lang_analyze.html>) counts about one value per
    /// sampled row for an index that leads with a few values (`property_id`), and plans with it
    /// were slower than without statistics.
    pub async fn refresh_statistics(&self) -> Result<Vec<String>, sqlx::Error> {
        if self.inner.backend != Backend::Sqlite {
            return Ok(Vec::new());
        }
        let pool = &self.inner.pool;
        let tables: Vec<String> = sqlx::query_scalar(
            "SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%' \
             AND sql NOT LIKE 'CREATE VIRTUAL TABLE%' ORDER BY name",
        )
        .fetch_all(pool)
        .await?;
        let has_stats: bool = sqlx::query_scalar::<_, i64>(
            "SELECT COUNT(*) FROM sqlite_schema WHERE name = 'sqlite_stat1'",
        )
        .fetch_one(pool)
        .await?
            > 0;
        let mut analyzed = Vec::new();
        for table in tables {
            let quoted = format!("\"{}\"", table.replace('"', "\"\""));
            // The first number of a row is the entries of its index: the most is the table's
            // rows (a partial index holds fewer).
            let stats: Vec<String> = if has_stats {
                sqlx::query_scalar("SELECT stat FROM sqlite_stat1 WHERE tbl = $1")
                    .bind(&table)
                    .fetch_all(pool)
                    .await?
            } else {
                Vec::new()
            };
            let counted: i64 = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
                "SELECT COUNT(*) FROM {quoted}"
            )))
            .fetch_one(pool)
            .await?;
            let known = stats
                .iter()
                .filter_map(|stat| stat.split(' ').next()?.parse::<f64>().ok())
                .reduce(f64::max);
            let stale = match known {
                Some(known) => (counted as f64 - known).abs() > known * STATISTICS_DRIFT,
                None => counted > 0,
            };
            if stale {
                sqlx::raw_sql(sqlx::AssertSqlSafe(format!("ANALYZE {quoted}")))
                    .execute(pool)
                    .await?;
                analyzed.push(table);
            }
        }
        Ok(analyzed)
    }

    pub async fn execute(&self, query: &str) -> Result<u64, sqlx::Error> {
        // Callers are operator tools and tests that pass trusted SQL.
        Ok(sqlx::raw_sql(sqlx::AssertSqlSafe(query.to_owned()))
            .execute(&self.inner.pool)
            .await?
            .rows_affected())
    }

    pub async fn scalar<T>(&self, query: &str) -> Result<T, sqlx::Error>
    where
        T: for<'row> Decode<'row, sqlx::Any> + Type<sqlx::Any> + Send + Unpin,
    {
        sqlx::query_scalar(sqlx::AssertSqlSafe(query.to_owned()))
            .fetch_one(&self.inner.pool)
            .await
    }

    /// The SQLite database path; on Postgres the configured path that files such as `app.key`
    /// live next to.
    #[must_use]
    pub fn path(&self) -> &Path {
        &self.inner.path
    }

    pub async fn transaction(&self) -> Result<Transaction<'_, sqlx::Any>, sqlx::Error> {
        self.inner.pool.begin().await
    }

    /// A write transaction that excludes every other writer of the database, on both backends, so
    /// read-then-write logic sees no concurrent writer. SQLite takes the write lock with
    /// `BEGIN IMMEDIATE`, Postgres the global advisory lock ([`WriteScope::Global`]).
    #[track_caller]
    pub fn immediate_transaction(
        &self,
    ) -> impl Future<Output = Result<Transaction<'_, sqlx::Any>, sqlx::Error>> + Send + '_ {
        self.write_transaction(WriteScope::Global, Location::caller())
    }

    /// A write transaction that excludes the other writers of `workspace_id` and every
    /// [`Self::immediate_transaction`], but not the writers of other workspaces (on Postgres; a
    /// SQLite database has one writer). Use it only when the transaction reads and writes rows
    /// of this workspace only, plus rows that a unique constraint or one atomic statement
    /// protects; anything else needs `immediate_transaction`.
    ///
    /// On Postgres it takes the global lock shared, then the workspace's lock. With
    /// `ORBIT_WRITE_LOCK=global` it is an `immediate_transaction`.
    #[track_caller]
    pub fn workspace_transaction(
        &self,
        workspace_id: Id,
    ) -> impl Future<Output = Result<Transaction<'_, sqlx::Any>, sqlx::Error>> + Send + '_ {
        self.write_transaction(WriteScope::Workspace(workspace_id), Location::caller())
    }

    /// A write transaction of the job store: it excludes the other job store writers and every
    /// [`Self::immediate_transaction`], but not the writers of the workspaces (on Postgres; a
    /// SQLite database has one writer). So code outside the job store that reads `jobs` or
    /// `job_limits` and then writes them needs `immediate_transaction`.
    ///
    /// On Postgres it takes the global lock shared, then the job queue's lock. With
    /// `ORBIT_WRITE_LOCK=global` it is an `immediate_transaction`.
    #[track_caller]
    pub fn jobs_transaction(
        &self,
    ) -> impl Future<Output = Result<Transaction<'_, sqlx::Any>, sqlx::Error>> + Send + '_ {
        self.write_transaction(WriteScope::Jobs, Location::caller())
    }

    async fn write_transaction(
        &self,
        scope: WriteScope,
        caller: &'static Location<'static>,
    ) -> Result<Transaction<'_, sqlx::Any>, sqlx::Error> {
        let inner = &self.inner;
        begin_write_transaction(&inner.pool, inner.backend, inner.write_lock, scope, caller).await
    }

    #[must_use]
    pub fn write_lock_mode(&self) -> WriteLockMode {
        self.inner.write_lock
    }

    /// Returns UTC wall time as observed by the database, at millisecond precision.
    pub async fn database_now(&self) -> Result<TimestampMillis, sqlx::Error> {
        let query = match self.inner.backend {
            Backend::Sqlite => {
                "SELECT CAST(strftime('%s', 'now') AS INTEGER) * 1000 \
                 + CAST(substr(strftime('%f', 'now'), 4, 3) AS INTEGER)"
            }
            Backend::Postgres => "SELECT (EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT",
        };
        let milliseconds = sqlx::query_scalar(query)
            .fetch_one(&self.inner.pool)
            .await?;
        Ok(TimestampMillis::from_millis(milliseconds))
    }

    pub fn pool(&self) -> &AnyPool {
        &self.inner.pool
    }

    pub fn postgres_pool(&self) -> Option<&PgPool> {
        self.inner.postgres.as_ref()
    }

    /// The database's extension of type `T`, created by `init` on first use. Extensions live as
    /// long as the database (they must not hold a `Database` clone, or it is never closed).
    pub fn extension<T: Any + Send + Sync>(&self, init: impl FnOnce() -> T) -> Arc<T> {
        let mut extensions = self
            .inner
            .extensions
            .0
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        if let Some(existing) = extensions
            .iter()
            .find_map(|extension| Arc::clone(extension).downcast::<T>().ok())
        {
            return existing;
        }
        let created = Arc::new(init());
        extensions.push(Arc::clone(&created) as Arc<dyn Any + Send + Sync>);
        created
    }

    /// The database's extension of type `T`, if one was created.
    #[must_use]
    pub fn existing_extension<T: Any + Send + Sync>(&self) -> Option<Arc<T>> {
        self.inner
            .extensions
            .0
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .iter()
            .find_map(|extension| Arc::clone(extension).downcast::<T>().ok())
    }
}

/// Percent-encodes a path for a `sqlite://` URL; sqlx decodes it again (spaces, `?`, `#`, `%`
/// and non-ASCII characters survive).
fn percent_encode_path(path: &Path) -> String {
    let mut encoded = String::new();
    for &byte in path.as_os_str().as_encoded_bytes() {
        if byte.is_ascii_alphanumeric() || b"/-._~".contains(&byte) {
            encoded.push(char::from(byte));
        } else {
            encoded.push_str(&format!("%{byte:02X}"));
        }
    }
    encoded
}

/// The test database that stands in for the SQLite file at `path` (see [`Database::open`]).
pub(crate) fn test_postgres_database(path: &Path) -> Option<(String, String)> {
    let server = test_postgres_url()?;
    let absolute = fs::canonicalize(path).ok()?;
    let digest = format!(
        "{:x}",
        Sha256::digest(absolute.as_os_str().as_encoded_bytes())
    );
    Some((server, format!("orbit_t_{}", &digest[..20])))
}

/// Creates (if `fresh`, recreates) the test database for `path` and returns its URL.
async fn create_test_database(
    server: &str,
    path: &Path,
    fresh: bool,
) -> Result<String, sqlx::Error> {
    let (_, name) = test_postgres_database(path).ok_or_else(|| {
        sqlx::Error::Configuration(format!("cannot resolve {}", path.display()).into())
    })?;
    let mut connection = PgConnection::connect(server).await?;
    if fresh {
        sqlx::raw_sql(sqlx::AssertSqlSafe(format!(
            "DROP DATABASE IF EXISTS {name} WITH (FORCE)"
        )))
        .execute(&mut connection)
        .await?;
    }
    let created = sqlx::raw_sql(sqlx::AssertSqlSafe(format!(
        "CREATE DATABASE {name} {POSTGRES_DATABASE_OPTIONS}"
    )))
    .execute(&mut connection)
    .await;
    match created {
        Err(sqlx::Error::Database(error)) if error.code().as_deref() == Some("42P04") => {}
        result => {
            result?;
        }
    }
    connection.close().await?;

    let mut url =
        url::Url::parse(server).map_err(|error| sqlx::Error::Configuration(error.into()))?;
    url.set_path(&name);
    Ok(url.into())
}

/// Drops the test database of `path`, if tests run on Postgres.
pub(crate) async fn drop_test_database(path: &Path) -> Result<(), sqlx::Error> {
    let Some((server, name)) = test_postgres_database(path) else {
        return Ok(());
    };
    let mut connection = PgConnection::connect(&server).await?;
    sqlx::raw_sql(sqlx::AssertSqlSafe(format!(
        "DROP DATABASE IF EXISTS {name} WITH (FORCE)"
    )))
    .execute(&mut connection)
    .await?;
    connection.close().await
}

#[cfg(test)]
mod tests {
    use super::{TestDatabase, testing_postgres};

    #[tokio::test]
    async fn statistics_follow_a_table_whose_size_moved() {
        let database = TestDatabase::new().await.unwrap();
        let refresh = async || {
            let mut tables = database.refresh_statistics().await.unwrap();
            tables.retain(|table| table == "stats_probe");
            tables
        };
        database
            .execute("CREATE TABLE stats_probe (id INTEGER PRIMARY KEY, kind TEXT)")
            .await
            .unwrap();
        database
            .execute("CREATE INDEX stats_probe_kind ON stats_probe (kind)")
            .await
            .unwrap();
        let insert = async |from: i64, to: i64| {
            database
                .execute(&format!(
                    "WITH RECURSIVE n(i) AS (SELECT {from} UNION ALL SELECT i + 1 FROM n \
                     WHERE i < {to}) INSERT INTO stats_probe SELECT i, 'k' || (i % 3) FROM n"
                ))
                .await
                .unwrap();
        };
        if testing_postgres() {
            insert(1, 1000).await;
            assert!(
                refresh().await.is_empty(),
                "Postgres leaves it to autovacuum"
            );
            return;
        }
        assert!(
            refresh().await.is_empty(),
            "an empty table has nothing to analyze"
        );
        insert(1, 1000).await;
        assert_eq!(refresh().await, ["stats_probe"], "statistics were missing");
        let stat: String = database
            .scalar("SELECT stat FROM sqlite_stat1 WHERE idx = 'stats_probe_kind'")
            .await
            .unwrap();
        assert_eq!(stat, "1000 334", "a full ANALYZE: 1,000 rows, 3 kinds");
        assert!(refresh().await.is_empty(), "the statistics are current");
        insert(1001, 1200).await;
        assert!(refresh().await.is_empty(), "20% more rows");
        insert(1201, 1300).await;
        assert_eq!(refresh().await, ["stats_probe"], "30% more rows");
    }
}
