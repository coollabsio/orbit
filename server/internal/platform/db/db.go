// Package db opens Orbit's database, SQLite or Postgres: the pragmas, pool sizes, ownership locks, write lock
// scopes and migration catalog. Databases of older servers (Orbit 0.5.1 and earlier) open without a change.
package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
	"modernc.org/sqlite"

	"github.com/coollabsio/orbit/server/internal/platform/config"
)

const (
	// Held by the connection that owns a Postgres database, for the whole process: shared by the servers and
	// online CLI commands, exclusive for restore and reset.
	postgresSharedOwnershipLock    = "SELECT pg_try_advisory_lock_shared(8030594652542119799)"
	postgresExclusiveOwnershipLock = "SELECT pg_try_advisory_lock(8030594652542119799)"
	// Session advisory lock that lets one process at a time apply migrations.
	postgresMigrationLock   = "SELECT pg_advisory_lock(8030594652542123517)"
	postgresMigrationUnlock = "SELECT pg_advisory_unlock(8030594652542123517)"
	// How long the ownership connection may take to answer before the lock counts as lost.
	postgresOwnershipTimeout = 5 * time.Second
	// True when the database orders and folds text like SQLite: code-point order (BINARY) and Unicode case
	// folding, also in the text search parser.
	postgresLocaleCheck = "SELECT 'B' < 'a' AND lower('Ü') = 'ü' AND to_tsvector('simple', 'Ü') = to_tsvector('simple', 'ü')"
)

// ErrOwned is the error of an open while another Orbit process owns the database.
var ErrOwned = errors.New("database is already owned by another Orbit process")

type Backend int

const (
	Sqlite Backend = iota
	Postgres
)

func (b Backend) String() string {
	if b == Postgres {
		return "postgres"
	}
	return "sqlite"
}

// Access is how an open holds the database against other Orbit processes. A SQLite database is always held
// alone; on Postgres several servers share it, and restore and reset need it alone.
type Access int

const (
	Exclusive Access = iota
	Shared
)

type Config struct {
	// The SQLite database. With PostgresURL it is not opened, but still anchors files that live next to the
	// database (app.key).
	Path string
	// Opens this Postgres database instead of the SQLite file at Path.
	PostgresURL    string
	MaxConnections int
	BusyTimeout    time.Duration
	Access         Access
	// Postgres only.
	WriteLock config.WriteLockMode
}

func NewConfig(path string) Config {
	return Config{Path: path, MaxConnections: 5, BusyTimeout: 5 * time.Second}
}

// ForData is the database of config.DataConfig: Postgres when DatabaseURL is set, else the SQLite file.
func ForData(data config.DataConfig) Config {
	c := NewConfig(data.Database)
	c.PostgresURL = data.DatabaseURL
	if c.PostgresURL != "" {
		c.MaxConnections = 20
	}
	if data.MaxConnections != nil {
		c.MaxConnections = int(*data.MaxConnections)
	}
	c.WriteLock = data.WriteLock
	return c
}

// Database is an open database with its pool.
type Database struct {
	pool      *sql.DB
	backend   Backend
	writeLock config.WriteLockMode
	path      string
	// SQLite: the <database>.lock file, held with flock.
	lockFile *os.File
	// Postgres: the connection that holds the ownership advisory lock (and the migration lock).
	ownerMu sync.Mutex
	owner   *pgx.Conn
}

// Open opens the SQLite database at c.Path, or the Postgres database of c.PostgresURL.
func Open(ctx context.Context, c Config) (*Database, error) {
	if parent := filepath.Dir(c.Path); parent != "" {
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return nil, fmt.Errorf("failed to create database directory %s: %w", parent, unwrapPathError(err))
		}
	}
	if c.PostgresURL != "" {
		return openPostgres(ctx, c)
	}
	return openSqlite(ctx, c)
}

func openSqlite(ctx context.Context, c Config) (*Database, error) {
	lockFile, err := LockDatabaseOwnership(c.Path)
	if err != nil {
		return nil, err
	}
	openError := func(err error) error {
		lockFile.Close()
		return fmt.Errorf("failed to open SQLite database %s: %w", c.Path, sqliteOpenError(err))
	}
	absolute, err := canonicalize(c.Path)
	if err != nil {
		lockFile.Close()
		return nil, fmt.Errorf("failed to open database ownership lock %s: %w", c.Path, unwrapPathError(err))
	}
	// _txlock=immediate: a write transaction (BeginTx without ReadOnly) starts with BEGIN IMMEDIATE, and
	// Transaction asks for ReadOnly to get a plain deferred BEGIN. See Database.Transaction.
	dsn := fmt.Sprintf("file:%s?mode=rwc&_pragma=foreign_keys(1)&_pragma=busy_timeout(%d)&_txlock=immediate",
		percentEncodePath(absolute), c.BusyTimeout.Milliseconds())
	connector, err := newSqliteConnector(dsn)
	if err != nil {
		return nil, openError(err)
	}
	pool := sql.OpenDB(connector)
	configurePool(pool, c.MaxConnections)
	// WAL is a persistent mode of the file: set it once, on the first connection.
	if _, err := pool.ExecContext(ctx, "PRAGMA journal_mode = WAL"); err != nil {
		pool.Close()
		return nil, openError(err)
	}
	return &Database{pool: pool, backend: Sqlite, writeLock: c.WriteLock, path: c.Path, lockFile: lockFile}, nil
}

// configurePool sets the pool limits: max connections, idle timeout 10 min, max lifetime 30 min.
func configurePool(pool *sql.DB, max int) {
	pool.SetMaxOpenConns(max)
	pool.SetMaxIdleConns(max)
	pool.SetConnMaxIdleTime(10 * time.Minute)
	pool.SetConnMaxLifetime(30 * time.Minute)
}

func openPostgres(ctx context.Context, c Config) (*Database, error) {
	redacted := config.RedactDatabaseURL(c.PostgresURL)
	openError := func(err error) error {
		return fmt.Errorf("failed to open Postgres database %s: %w", redacted, postgresConnectError(err))
	}
	owner, err := pgx.Connect(ctx, c.PostgresURL)
	if err != nil {
		return nil, openError(err)
	}
	fail := func(err error) (*Database, error) {
		owner.Close(context.Background())
		return nil, err
	}
	lock := postgresExclusiveOwnershipLock
	if c.Access == Shared {
		lock = postgresSharedOwnershipLock
	}
	// A closed owner's session can take a moment to end on the server, so a reopen retries briefly before it
	// reports the database as owned.
	for attempts := 1; ; attempts++ {
		var owned bool
		if err := owner.QueryRow(ctx, lock).Scan(&owned); err != nil {
			return fail(openError(err))
		}
		if owned {
			break
		}
		if attempts == 20 {
			return fail(fmt.Errorf("%w: %s", ErrOwned, c.Path))
		}
		time.Sleep(100 * time.Millisecond)
	}
	var localeOK bool
	if err := owner.QueryRow(ctx, postgresLocaleCheck).Scan(&localeOK); err != nil {
		return fail(openError(err))
	}
	if !localeOK {
		return fail(fmt.Errorf("Postgres database %s does not order and fold text like Orbit needs; create it with "+
			"CREATE DATABASE <name> TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER builtin "+
			"BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'", redacted))
	}
	pool, err := sql.Open("pgx", c.PostgresURL)
	if err != nil {
		return fail(openError(err))
	}
	configurePool(pool, c.MaxConnections)
	if err := pool.PingContext(ctx); err != nil {
		pool.Close()
		return fail(openError(err))
	}
	return &Database{pool: pool, backend: Postgres, writeLock: c.WriteLock, path: c.Path, owner: owner}, nil
}

// LockDatabaseOwnership takes the lock that makes this process the only owner of the database at path, creating
// an empty database file if none exists. The lock is a separate <database>.lock file next to the resolved
// database path, held with flock, which older servers (Orbit 0.5.1) also take, so they are excluded too. Symlink
// aliases resolve to the same lock file; hard links are refused, because SQLite does not support them.
func LockDatabaseOwnership(path string) (*os.File, error) {
	openError := func(err error) error {
		return fmt.Errorf("failed to open database ownership lock %s: %w", path, unwrapPathError(err))
	}
	// An existing file is not opened: closing a file descriptor drops this process's fcntl locks on that file,
	// including the locks of SQLite connections that are open on it.
	databasePath, err := canonicalize(path)
	if errors.Is(err, os.ErrNotExist) {
		file, createErr := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
		if createErr != nil {
			return nil, openError(createErr)
		}
		file.Close()
		databasePath, err = canonicalize(path)
	}
	if err != nil {
		return nil, openError(err)
	}
	info, err := os.Stat(databasePath)
	if err != nil {
		return nil, openError(err)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink > 1 {
		return nil, fmt.Errorf("database file has more than one hard link, which SQLite does not support: %s", path)
	}
	lockPath := databasePath + ".lock"
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("failed to open database ownership lock %s: %w", lockPath, unwrapPathError(err))
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lockFile.Close()
		return nil, fmt.Errorf("%w: %s", ErrOwned, path)
	}
	return lockFile, nil
}

func canonicalize(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(absolute)
}

func unwrapPathError(err error) error {
	var pathError *os.PathError
	if errors.As(err, &pathError) {
		return pathError.Err
	}
	return err
}

// percentEncodePath encodes a path for a file: URI; SQLite decodes it again (spaces, ?, #, % and non-ASCII
// characters survive).
func percentEncodePath(path string) string {
	var b strings.Builder
	for _, c := range []byte(path) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("/-._~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func (d *Database) Backend() Backend { return d.backend }

// Pool is the connection pool; queries use $1, $2, … placeholders on both backends (SQLite gets them as ?, see
// positionalSQL).
func (d *Database) Pool() *sql.DB { return d.pool }

// Path is the SQLite database path; on Postgres the configured path that files such as app.key live next to.
func (d *Database) Path() string { return d.path }

func (d *Database) WriteLockMode() config.WriteLockMode { return d.writeLock }

// Close closes the pool and releases the ownership lock.
func (d *Database) Close() error {
	err := d.pool.Close()
	if d.lockFile != nil {
		d.lockFile.Close()
	}
	if d.owner != nil {
		d.ownerMu.Lock()
		d.owner.Close(context.Background())
		d.ownerMu.Unlock()
	}
	return err
}

// Transaction begins a plain transaction (BEGIN, deferred on SQLite). On SQLite the pool turns a BeginTx into
// BEGIN IMMEDIATE (_txlock=immediate); only a ReadOnly one starts with a plain BEGIN, and modernc's ReadOnly does
// nothing else, so the transaction can still write. A test guards this.
func (d *Database) Transaction(ctx context.Context) (*sql.Tx, error) {
	if d.backend == Sqlite {
		return d.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	}
	return d.beginTx(ctx, nil)
}

// MigrationLock is held while this process applies migrations; Release lets the next one in.
type MigrationLock struct{ d *Database }

// LockMigrations waits until no other process applies migrations to this database. It holds the ownership
// connection, so a process that dies releases the lock with its session. SQLite has one owner and no lock.
func (d *Database) LockMigrations(ctx context.Context) (*MigrationLock, error) {
	if d.owner == nil {
		return &MigrationLock{}, nil
	}
	d.ownerMu.Lock()
	if _, err := d.owner.Exec(ctx, postgresMigrationLock); err != nil {
		d.ownerMu.Unlock()
		return nil, err
	}
	return &MigrationLock{d: d}, nil
}

func (l *MigrationLock) Release(ctx context.Context) error {
	if l.d == nil {
		return nil
	}
	defer l.d.ownerMu.Unlock()
	_, err := l.d.owner.Exec(ctx, postgresMigrationUnlock)
	l.d = nil
	return err
}

// VerifyOwnership fails when this process may no longer hold the database: on Postgres the session that holds
// the ownership lock is gone or does not answer. A SQLite file lock cannot be lost.
func (d *Database) VerifyOwnership(ctx context.Context) error {
	if d.owner == nil {
		return nil
	}
	d.ownerMu.Lock()
	defer d.ownerMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, postgresOwnershipTimeout)
	defer cancel()
	if err := d.owner.Ping(ctx); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errors.New("lost the database ownership lock: the lock connection did not answer")
		}
		return fmt.Errorf("lost the database ownership lock: %w", err)
	}
	return nil
}

// Singleton is held by the one process of the database that does some work now (TrySingleton).
type Singleton struct{ conn *sql.Conn }

// Release closes the singleton's connection, which ends its session lock (a pooled connection would keep it).
func (s *Singleton) Release() {
	if s.conn == nil {
		return
	}
	_ = s.conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = s.conn.Close()
	s.conn = nil
}

// TrySingleton takes the lock named name if no other process of the database holds it. A SQLite database has
// one process, so it always gets it.
func (d *Database) TrySingleton(ctx context.Context, name string) (*Singleton, error) {
	if d.backend != Postgres {
		return &Singleton{}, nil
	}
	conn, err := d.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var held bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", singletonKey(name)).Scan(&held); err != nil {
		conn.Close()
		return nil, err
	}
	if !held {
		conn.Close()
		return nil, nil
	}
	return &Singleton{conn: conn}, nil
}

// PoolTimeout is how long an operation waits for a free connection of the pool.
const PoolTimeout = 30 * time.Second

// poolTimeout is PoolTimeout; tests shorten it.
var poolTimeout = PoolTimeout

// ErrPoolTimeout is a wait for a free connection that took longer than PoolTimeout.
var ErrPoolTimeout = errors.New("pool timed out while waiting for an open connection")

// Conn takes a connection of the pool, waiting at most PoolTimeout for a free one; close it to give it back.
// database/sql itself waits as long as ctx allows, so code that must not queue forever behind a busy pool
// (transactions, background loops) takes its connection here.
func (d *Database) Conn(ctx context.Context) (*sql.Conn, error) {
	wait, cancel := context.WithTimeout(ctx, poolTimeout)
	defer cancel()
	conn, err := d.pool.Conn(wait)
	if err != nil && ctx.Err() == nil && errors.Is(wait.Err(), context.DeadlineExceeded) {
		return nil, ErrPoolTimeout
	}
	return conn, err
}

// beginTx begins a transaction on a connection from Conn. The *sql.Conn is closed at once: database/sql makes
// that Close wait until the transaction ends, and then the connection goes back to the pool.
func (d *Database) beginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	for attempt := 0; ; attempt++ {
		conn, err := d.Conn(ctx)
		if err != nil {
			return nil, err
		}
		tx, err := conn.BeginTx(ctx, opts)
		if err != nil {
			conn.Close()
			// database/sql's own BeginTx tries two more connections when one turns out to be broken.
			if errors.Is(err, driver.ErrBadConn) && attempt < 2 {
				continue
			}
			return nil, err
		}
		go conn.Close()
		return tx, nil
	}
}

// IsTransientLockError reports whether err only means that the database is busy: SQLite's SQLITE_BUSY /
// SQLITE_LOCKED after the busy timeout, a wait for a pool connection longer than PoolTimeout, or a Postgres
// lock timeout, deadlock or serialization failure. The same
// statement can succeed later, so a background loop retries it on its next round.
func IsTransientLockError(err error) bool {
	if errors.Is(err, ErrPoolTimeout) {
		return true
	}
	var sqliteError *sqlite.Error
	if errors.As(err, &sqliteError) {
		code := sqliteError.Code() & 0xff
		return code == 5 || code == 6
	}
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) {
		switch pgError.Code {
		case "55P03", "40P01", "40001":
			return true
		}
	}
	return false
}

var sqliteCodeSuffix = regexp.MustCompile(`^(.*) \((\d+)\)$`)

// sqliteOpenError words a SQLite error as "error returned from database: (code: 26) file is not a
// database" (modernc writes "file is not a database (26)").
func sqliteOpenError(err error) error {
	match := sqliteCodeSuffix.FindStringSubmatch(err.Error())
	if match == nil {
		return err
	}
	message := strings.TrimSuffix(match[1], ": out of memory")
	return fmt.Errorf("error returned from database: (code: %s) %s", match[2], message)
}

// postgresConnectError words a connect failure in one stable form ("error returned from database: password
// authentication failed for user \"orbit\" at line 329", "error communicating with database: Connection refused
// (os error 111)"), because pgx lists every address it tried.
func postgresConnectError(err error) error {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) {
		return fmt.Errorf("error returned from database: %s at line %d", pgError.Message, pgError.Line)
	}
	var dnsError *net.DNSError
	if errors.As(err, &dnsError) {
		return errors.New("error communicating with database: failed to lookup address information: " +
			"Name or service not known")
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		text := errno.Error()
		if text != "" {
			text = strings.ToUpper(text[:1]) + text[1:]
		}
		return fmt.Errorf("error communicating with database: %s (os error %d)", text, int(errno))
	}
	return err
}
