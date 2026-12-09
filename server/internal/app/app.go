// Package app is the composition root: it opens the database, runs the migrations, builds the
// router from every domain's mount, wraps it in the platform middleware and serves it until shutdown. Only
// server/cmd/orbit imports it.
package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/backup"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/integrity"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/objectstorage"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/webapp"
)

const (
	// ContractID is the API contract of this server: openapi.json info.version and the
	// x-orbit-contract header the web app sends.
	ContractID = "orbit-api-v1"
	// How long background services and requests in flight may take to finish after shutdown.
	backgroundDrain = 30 * time.Second
	// How long a client may take to send its request line and headers (slowloris).
	headerReadTimeout = 30 * time.Second
	// How often a server checks that it still holds the database ownership lock.
	ownershipCheckInterval = 5 * time.Second
	// How often stale uploads and unreferenced blobs are cleaned up.
	reconcileInterval = time.Hour
)

// Options are what the binary gives the app besides the configuration.
type Options struct {
	// Version is the app version that schema_migrations records.
	Version string
	// Frontend is the web build (apps/web/dist); empty without the webdist build tag.
	Frontend fs.FS
}

// App is a built server: migrated database, router, health checks, job worker and scheduler.
type App struct {
	config    config.Config
	database  *db.Database
	handler   http.Handler
	metrics   *httpx.Metrics
	health    *health
	mount     *Mount
	jobs      *jobs.JobStore
	scheduler *jobs.Scheduler
	worker    *jobs.Worker
	mover     *objectstorage.Mover
	// integrityFailed is closed when the weekly full integrity check finds damage; the server then stops.
	integrityFailed chan struct{}
	// draining is set when the server stops: readiness fails, so a load balancer takes it out.
	draining atomic.Bool
}

type service struct {
	name string
	run  func(ctx context.Context) error
}

// Build prepares the server: every check that can fail runs before a listener is bound.
func Build(ctx context.Context, cfg config.Config, options Options) (*App, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	for _, warning := range cfg.Warnings() {
		slog.Warn(warning)
	}
	cookies, err := cookieMode(cfg)
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{cfg.Data.Attachments, cfg.Data.Backups} {
		if err := ensureWritableDirectory(dir); err != nil {
			return nil, err
		}
	}
	if err := ensureSafeDataLayout(cfg.Data.Database, cfg.Data.Attachments, cfg.Data.Backups); err != nil {
		return nil, err
	}

	dbConfig := db.ForData(cfg.Data)
	dbConfig.Access = db.Shared
	database, err := db.Open(ctx, dbConfig)
	if err != nil {
		return nil, fmt.Errorf("database initialization failed: %w", err)
	}
	a := &App{config: cfg, database: database, integrityFailed: make(chan struct{})}
	fail := func(err error) (*App, error) {
		database.Close()
		return nil, err
	}
	runner, err := db.Embedded(options.Version)
	if err != nil {
		return fail(fmt.Errorf("migration failed before listener bind: %w", err))
	}
	runner = runner.WithPreMigrationBackup(backup.PreMigrationBackup(cfg, options.Version))
	if _, err := db.RunGuarded(ctx, database, runner); err != nil {
		return fail(fmt.Errorf("migration failed before listener bind: %w", err))
	}

	if err := checkIntegrity(ctx, database); err != nil {
		return fail(fmt.Errorf("database integrity check failed before listener bind: %w", err))
	}
	if cfg.AppKey != nil && cfg.Data.DatabaseURL == "" {
		if err := secretbox.CheckOldAppKeyFile(*cfg.AppKey, cfg.Data.Database); err != nil {
			return fail(fmt.Errorf("invalid configuration: %w", err))
		}
	}
	storage, err := setUpObjectStorage(ctx, cfg, database)
	if err != nil {
		return fail(err)
	}
	backups, err := backup.NewService(cfg.Data.Backups, cfg.Data.Attachments, options.Version)
	if err != nil {
		return fail(fmt.Errorf("production service initialization failed before listener bind: %w", err))
	}
	backups = backups.WithObjectStorage(storage.Storage()).WithAppKey(cfg.AppKey)
	blobStore := files.NewTieredBlobStore(files.NewLocalBlobStore(cfg.Data.Attachments), storage.Storage(),
		backups.AttachmentMutations())
	uploadLimits, err := files.NewUploadLimits(cfg.Uploads.MaxFileBytes, cfg.Uploads.MaxRequestBytes)
	if err != nil {
		return fail(fmt.Errorf("invalid configuration: %w", err))
	}
	uploads := files.NewUploadService(database, blobStore, backups.AttachmentMutations(), uploadLimits)
	if _, err := uploads.Reconcile(ctx, time.Now().UnixMilli()); err != nil {
		// An unreachable bucket must not keep Orbit from starting; the reconcile service retries.
		var s3Error *files.S3Error
		if !errors.As(err, &s3Error) {
			return fail(fmt.Errorf("writable storage readiness failed before listener bind: %w", err))
		}
		slog.Warn("startup attachment reconcile could not reach S3", "error", err)
	}
	a.mover = &objectstorage.Mover{Database: database, Uploads: uploads, Store: blobStore, Storage: storage.Storage(),
		Applied: storage, Environment: &cfg.Instance, StorageChanged: func() { hooks.StorageChanged() }}

	assets, err := webapp.Verified(options.Frontend, ContractID)
	if err != nil {
		if cfg.Environment != config.EnvironmentDevelopment {
			return fail(fmt.Errorf("embedded frontend validation failed: %w", err))
		}
		// Development without a web build (no webdist tag): Vite serves the web app; the server serves the API.
		slog.Warn("serving the API without the web app", "reason", err.Error())
		assets = nil
	}

	workerConfig, err := jobs.NewWorkerConfig(int(min(cfg.Jobs.Concurrency, 1<<31-1)))
	if err != nil {
		return fail(fmt.Errorf("production service initialization failed before listener bind: %w", err))
	}
	a.jobs = jobs.NewJobStore(database)
	a.scheduler = jobs.NewScheduler(a.jobs)
	a.worker = jobs.NewWorker(a.jobs, workerConfig)

	router := httpx.NewRouter()
	router.HandleUndocumented("GET /health/live", func(c *httpx.Ctx) error { return c.OK(map[string]bool{"live": true}) })
	router.HandleUndocumented("GET /health/ready", a.readiness)
	mount := &Mount{Config: cfg, DB: database, Router: router, Auth: session.NewAuthenticator(database, cookies),
		Assets: assets, Jobs: a.jobs, Backups: backups, ObjectStorage: storage, BlobStore: blobStore, Uploads: uploads,
		worker: a.worker, steps: map[string][]maintenanceStep{}}
	a.mount = mount
	if err := runMounts(mount); err != nil {
		return fail(err)
	}
	for _, s := range mount.startup {
		if err := s.run(ctx); err != nil {
			// A taken mail port reads like the HTTP one, without the step name.
			if s.name == mailListenerBindStep {
				return fail(err)
			}
			return fail(fmt.Errorf("%s: %w", s.name, err))
		}
	}
	if err := a.registerBuiltinJobs(mount, a.signalIntegrityFailure); err != nil {
		return fail(fmt.Errorf("production service initialization failed before listener bind: %w", err))
	}
	if err := a.ensureSchedules(ctx); err != nil {
		return fail(fmt.Errorf("production service initialization failed before listener bind: %w", err))
	}

	a.health = newHealth(cfg, database, runner, &a.draining)
	if report := a.health.readiness(ctx); !report.Ready {
		return fail(fmt.Errorf("application readiness failed before listener bind: %s", report.failed()))
	}

	cspScriptHash := ""
	if assets != nil {
		router.HandleHTTP("GET /", assets.Index(), true)
		router.Fallback(assets)
		cspScriptHash = assets.CSPScriptHash()
	} else {
		router.Fallback(http.HandlerFunc(routeNotFound))
	}

	var frameSources []string
	if cfg.Mail.ContentOrigin != nil {
		frameSources = append(frameSources, *cfg.Mail.ContentOrigin)
	}
	platform := httpx.Platform(httpx.PlatformOptions{
		PublicOrigin:       cfg.HTTP.PublicOrigin,
		AllowAnyHTTPOrigin: cfg.Environment == config.EnvironmentDevelopment,
		TrustedProxies:     cfg.HTTP.TrustedProxies,
		ContractID:         ContractID,
		Limits:             limits(cfg, mount.largeUpload),
		RateLimits:         cfg.RateLimits,
		SessionCookie:      cookies.CookieName(),
		Database:           database,
		CSPScriptHash:      cspScriptHash,
		CSPFrameSources:    frameSources,
		// The billing guard (D1) wraps the router here (Mount.Wrap), inside the platform layer.
		RequireSecureTransport: cfg.Environment == config.EnvironmentProduction,
	}, mount.wrap(router))
	a.metrics = &httpx.Metrics{}
	a.handler = a.metrics.Instrument(router.WithAllow(platform))
	return a, nil
}

// checkIntegrity runs SQLite's quick check, and the full check when a weekly check did not finish (it may have
// been stopped by the damage it found).
func checkIntegrity(ctx context.Context, database *db.Database) error {
	checks := integrity.NewService(database)
	if err := checks.Quick(ctx); err != nil {
		return err
	}
	var unfinished int64
	if err := database.Pool().QueryRowContext(ctx,
		"SELECT COUNT(*) FROM jobs WHERE kind = 'integrity.weekly' AND state != 'succeeded'").Scan(&unfinished); err != nil {
		return err
	}
	if unfinished > 0 {
		return checks.Full(ctx)
	}
	return nil
}

// setUpObjectStorage checks the ORBIT_S3_* bucket, then applies the saved storage settings.
func setUpObjectStorage(ctx context.Context, cfg config.Config, database *db.Database) (*objectstorage.Applied, error) {
	if cfg.AppKey != nil {
		if err := objectstorage.CheckEnvironmentBucket(ctx, database, &cfg.Instance, cfg.AppKey); err != nil {
			return nil, fmt.Errorf("invalid configuration: object storage: %w", err)
		}
	}
	storage := objectstorage.NewApplied(database, files.NewObjectStorage(), &cfg.Instance, cfg.AppKey)
	saved, err := objectstorage.LoadSaved(ctx, database, &cfg.Instance)
	if err != nil {
		return nil, fmt.Errorf("database initialization failed: %w", err)
	}
	// Record the bucket only after it builds: a bad endpoint must not stay recorded.
	if err := storage.ApplyAndKeep(&saved); err != nil {
		return nil, fmt.Errorf("invalid configuration: object storage: %w", err)
	}
	if installation := saved.Installation; installation.S3 != nil && installation.AttachmentsInS3 {
		if err := objectstorage.KeepFilesBucket(ctx, database, installation.S3); err != nil {
			return nil, fmt.Errorf("database initialization failed: %w", err)
		}
	}
	return storage, nil
}

func (a *App) signalIntegrityFailure() {
	select {
	case <-a.integrityFailed:
	default:
		close(a.integrityFailed)
	}
}

// Handler is the whole HTTP stack, for tests.
func (a *App) Handler() http.Handler { return a.handler }

// Database is the open database.
func (a *App) Database() *db.Database { return a.database }

// SetupURL is the initial setup URL, "" when the instance is set up (D1 records it).
func (a *App) SetupURL() string { return a.mount.setupURL }

// Close closes the database.
func (a *App) Close() error { return a.database.Close() }

func (a *App) readiness(c *httpx.Ctx) error {
	report := a.health.readiness(c.Context())
	status := http.StatusOK
	if !report.Ready {
		status = http.StatusServiceUnavailable
	}
	return c.JSON(status, report)
}

func routeNotFound(w http.ResponseWriter, r *http.Request) {
	httpx.WriteProblem(w, httpx.NewProblem(http.StatusNotFound, "route_not_found", "Route not found",
		"The requested route does not exist.", r.URL.Path, httpx.InfoOf(r).RequestID))
}

func limits(cfg config.Config, largeUpload *httpx.LargeUpload) httpx.Limits {
	l := httpx.DefaultLimits()
	l.MaxBodyBytes = int64(min(cfg.Uploads.MaxRequestBytes, uint64(1<<63-1)))
	l.LargeUpload = largeUpload
	// Drive tus upload chunks (32 MiB from the client, plus slack).
	l.RawUpload = &httpx.RawUpload{PathMarker: "/drive/uploads/", MaxBytes: 64 * 1024 * 1024}
	return l
}

// mailListenerBindStep is the Startup step that binds the SMTP port.
const mailListenerBindStep = "mail listener bind"

// Run binds the configured address and serves until ctx ends.
func (a *App) Run(ctx context.Context) error {
	address := a.config.HTTP.ListenAddr().String()
	listener, err := net.Listen(config.ListenNetwork(a.config.HTTP.Bind), address)
	if err != nil {
		return fmt.Errorf("failed to bind %s: %w", address, unwrapPath(err))
	}
	return a.Serve(ctx, listener)
}

// Serve serves on listener until ctx ends, then drains: readiness fails first, requests keep
// being served for the shutdown delay, then the server stops accepting and waits up to 30 s for requests and
// background services, and then runs the shutdown steps (collab and live sockets). A background service that
// ends early, with an error or without, stops the server, and so does damage that the weekly integrity check
// finds.
func (a *App) Serve(ctx context.Context, listener net.Listener) error {
	serviceCtx, stopServices := context.WithCancel(context.Background())
	defer stopServices()
	type ended struct {
		name string
		err  error
	}
	finished := make(chan ended, len(a.mount.services)+8)
	running := 0
	start := func(name string, run func(context.Context) error) {
		running++
		go func() { finished <- ended{name, run(serviceCtx)} }()
	}

	if a.config.Metrics.Listen.IsValid() {
		metricsListener, err := net.Listen(config.ListenNetwork(a.config.Metrics.Listen.Addr()), a.config.Metrics.Listen.String())
		if err != nil {
			listener.Close()
			return fmt.Errorf("failed to bind metrics listener %s: %w", a.config.Metrics.Listen, unwrapPath(err))
		}
		metricsServer := newServer(a.metrics.Handler())
		start("metrics server", func(ctx context.Context) error { return serveUntil(ctx, metricsServer, metricsListener) })
	}
	start("job worker", a.worker.Run)
	start("database ownership watch", a.watchOwnership)
	start("scheduler", a.scheduler.Run)
	start("object storage mover", func(ctx context.Context) error { a.mover.Run(ctx); return nil })
	if a.database.Backend() == db.Postgres {
		start("write lock monitor", func(ctx context.Context) error { db.RunWriteLockMonitor(ctx, a.database); return nil })
	}
	start("attachment reconciliation", a.reconcileAttachments)
	for _, s := range a.mount.services {
		start(s.name, s.run)
	}
	for _, s := range a.mount.background {
		go func() {
			if err := s.run(serviceCtx); err != nil && serviceCtx.Err() == nil {
				slog.Warn("background task failed", "task", s.name, "error", err)
			}
		}()
	}

	server := newServer(a.handler)
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()

	var httpErr, backgroundErr error
	httpDone := false
	select {
	case httpErr = <-served:
		httpDone = true
	case <-ctx.Done():
		// Readiness fails first; requests in flight and new ones that the load balancer still sends are served
		// during the delay.
		a.draining.Store(true)
		select {
		case httpErr = <-served:
			httpDone = true
		case <-time.After(time.Duration(a.config.HTTP.ShutdownDelaySeconds) * time.Second):
		}
	case <-a.integrityFailed:
		backgroundErr = errors.New("weekly full database integrity check failed")
	case e := <-finished:
		running--
		backgroundErr = serviceError(e.name, e.err)
	}

	stopServices()
	drainCtx, cancel := context.WithTimeout(context.Background(), backgroundDrain)
	defer cancel()
	if !httpDone {
		go func() {
			if err := server.Shutdown(drainCtx); err != nil {
				served <- err
			}
		}()
	}
	drained := true
	for drained && (running > 0 || !httpDone) {
		select {
		case err := <-served:
			httpDone = true
			if httpErr == nil && !errors.Is(err, http.ErrServerClosed) {
				httpErr = err
			}
		case e := <-finished:
			running--
			if backgroundErr == nil && e.err != nil && !errors.Is(e.err, context.Canceled) {
				backgroundErr = serviceError(e.name, e.err)
			}
		case <-drainCtx.Done():
			drained = false
		}
	}
	// Also after a drain timeout: open documents write their pending edits, and collab and live sockets close
	// (1012), so the clients reconnect at once.
	a.runShutdownSteps()
	if !drained {
		return errors.New("background services did not drain within 30 seconds")
	}
	if httpErr != nil && !errors.Is(httpErr, http.ErrServerClosed) {
		return fmt.Errorf("HTTP server failed: %w", httpErr)
	}
	if backgroundErr != nil {
		return fmt.Errorf("background service failed: %w", backgroundErr)
	}
	return nil
}

func (a *App) runShutdownSteps() {
	var wait sync.WaitGroup
	for _, s := range a.mount.shutdown {
		wait.Add(1)
		go func() {
			defer wait.Done()
			if err := s.run(context.Background()); err != nil {
				slog.Warn("shutdown step failed", "step", s.name, "error", err)
			}
		}()
	}
	wait.Wait()
}

// reconcileAttachments cleans up attachment storage: at start and every hour, expired staged
// uploads and unreferenced blobs go. A busy database and an unreachable bucket wait for the next round.
func (a *App) reconcileAttachments(ctx context.Context) error {
	for {
		if _, err := a.mount.Uploads.Reconcile(ctx, time.Now().UnixMilli()); err != nil && ctx.Err() == nil {
			var s3Error *files.S3Error
			switch {
			case db.IsTransientLockError(err):
				slog.Warn("attachment reconciliation: the database is busy; retrying on the next round", "error", err)
			case errors.As(err, &s3Error):
				// Wrong or rotated S3 credentials must not stop the server: the admin fixes them in Admin → Storage.
				slog.Warn("attachment reconciliation could not reach object storage; retrying on the next round",
					"error", err)
			default:
				return err
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(reconcileInterval):
		}
	}
}

func newServer(handler http.Handler) *http.Server {
	return &http.Server{Handler: handler, ReadHeaderTimeout: headerReadTimeout,
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug)}
}

func serveUntil(ctx context.Context, server *http.Server, listener net.Listener) error {
	go func() {
		<-ctx.Done()
		server.Close()
	}()
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// watchOwnership stops the server when it may no longer hold the database (Postgres ownership session lost).
func (a *App) watchOwnership(ctx context.Context) error {
	ticker := time.NewTicker(ownershipCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := a.database.VerifyOwnership(ctx); err != nil {
				return err
			}
		}
	}
}

func cookieMode(cfg config.Config) (session.CookieMode, error) {
	switch cfg.Environment {
	case config.EnvironmentProduction:
		return session.SecureCookies(), nil
	case config.EnvironmentDevelopment:
		mode, err := session.LoopbackDevelopment(cfg.HTTP.ListenAddr())
		if err != nil {
			return mode, fmt.Errorf("invalid configuration: %w", err)
		}
		return mode, nil
	}
	return session.CookieMode{}, errors.New("invalid configuration: environment must be explicitly configured")
}

func ensureWritableDirectory(path string) error {
	fail := func(err error) error {
		return fmt.Errorf("writable storage readiness failed before listener bind: %s: %w", path, unwrapPath(err))
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		return fail(err)
	}
	probe := filepath.Join(path, fmt.Sprintf(".orbit-write-probe-%d-%s", os.Getpid(), id.New()))
	file, err := os.OpenFile(probe, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return fail(err)
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return fail(err)
	}
	file.Close()
	if err := os.Remove(probe); err != nil {
		return fail(err)
	}
	return nil
}

func ensureSafeDataLayout(database, attachments, backups string) error {
	storage := func(err error) error {
		return fmt.Errorf("writable storage readiness failed before listener bind: %w", unwrapPath(err))
	}
	attachmentsDir, err := canonical(attachments)
	if err != nil {
		return storage(err)
	}
	backupsDir, err := canonical(backups)
	if err != nil {
		return storage(err)
	}
	if attachmentsDir == backupsDir || within(attachmentsDir, backupsDir) || within(backupsDir, attachmentsDir) {
		return errors.New("invalid configuration: backup directory must be outside live attachment storage")
	}
	name := filepath.Base(database)
	if database == "" || name == "." || name == string(filepath.Separator) || strings.HasSuffix(database, "..") {
		return errors.New("invalid configuration: database path must name a file")
	}
	parent := filepath.Dir(database)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return storage(err)
	}
	parentDir, err := canonical(parent)
	if err != nil {
		return storage(err)
	}
	databasePath := filepath.Join(parentDir, name)
	if within(databasePath, attachmentsDir) || within(databasePath, backupsDir) {
		return errors.New("invalid configuration: database file must be outside attachment and backup storage")
	}
	return nil
}

func canonical(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(absolute)
}

// within reports whether path is dir or below it, by whole path components.
func within(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
}

func unwrapPath(err error) error {
	var pathError *os.PathError
	if errors.As(err, &pathError) {
		err = pathError.Err
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		text := errno.Error()
		if text != "" {
			text = strings.ToUpper(text[:1]) + text[1:]
		}
		return fmt.Errorf("%s (os error %d)", text, int(errno))
	}
	return err
}
