package app

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/backup"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/objectstorage"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/webapp"
)

// Mount is what a domain gets to add itself to the server: its routes, hooks, jobs, startup steps, background
// services and shutdown steps. Each domain has one file mount_<domain>.go in this package with an init function
// that calls register, so domain agents never edit the same file.
type Mount struct {
	Config config.Config
	DB     *db.Database
	Router *httpx.Router
	Auth   *session.Authenticator
	// Assets is the web build; nil in development without one.
	Assets *webapp.Assets
	// Jobs is the job store of the server's worker: enqueue jobs with it.
	Jobs *jobs.JobStore
	// Backups, ObjectStorage, BlobStore and Uploads are the server's file services.
	Backups       *backup.Service
	ObjectStorage *objectstorage.Applied
	BlobStore     *files.TieredBlobStore
	Uploads       *files.UploadService
	// BackupAlerts gets the result of each scheduled backup ; D1 sets it. Without it a failed
	// backup is only logged.
	BackupAlerts objectstorage.BackupAlerts

	worker      *jobs.Worker
	steps       map[string][]maintenanceStep
	startup     []step
	services    []service
	background  []step
	shutdown    []step
	setupURL    string
	largeUpload *httpx.LargeUpload
	wrappers    []func(http.Handler) http.Handler
}

type step struct {
	name string
	run  func(ctx context.Context) error
}

type maintenanceStep struct {
	failure string
	run     func(ctx context.Context) error
}

// Job registers the handler of a job kind. An error is a kind registered twice with different policies.
func (m *Mount) Job(kind jobs.JobKind, handler jobs.Handler) error {
	return m.worker.WithHandler(kind, handler)
}

// MaintenanceStep adds a step to a built-in maintenance job that several domains share: WorkspaceRetention or
// ImportCleanup. The job runs its steps in registration order and stops at the first error, which it reports as
// retryable with the text failure (e.g. "retention maintenance failed").
func (m *Mount) MaintenanceStep(kind, failure string, run func(ctx context.Context) error) {
	m.steps[kind] = append(m.steps[kind], maintenanceStep{failure: failure, run: run})
}

// maintenanceOrder is the order of each maintenance job's steps, by failure text. A step stops the job when it
// fails, so the order decides which steps still run. Mount files register in file-name order, which is not this
// order.
var maintenanceOrder = map[string][]string{
	WorkspaceRetention: {"workspace export cleanup failed", "retention maintenance failed",
		"Drive retention maintenance failed", "OAuth client pruning failed"},
	ImportCleanup: {"Notion import cleanup failed", "Asana import cleanup failed", "Linear import cleanup failed",
		"Trello import cleanup failed", "Obsidian import cleanup failed", "Orbit import cleanup failed"},
}

// orderedSteps is the steps of kind in maintenanceOrder. A step that the table does not name is an error, so a new
// step must get its place in the table.
func (m *Mount) orderedSteps(kind string) ([]maintenanceStep, error) {
	order := maintenanceOrder[kind]
	position := make(map[string]int, len(order))
	for i, failure := range order {
		position[failure] = i
	}
	list := slices.Clone(m.steps[kind])
	for _, step := range list {
		if _, ok := position[step.failure]; !ok {
			return nil, fmt.Errorf("maintenance step %q of %s has no place in maintenanceOrder", step.failure, kind)
		}
	}
	slices.SortStableFunc(list, func(a, b maintenanceStep) int { return position[a.failure] - position[b.failure] })
	return list, nil
}

// Startup runs run once in Build, after every mount and before the jobs and schedules are set up and the
// readiness check runs. An error stops the server before it listens. Steps run in registration order.
func (m *Mount) Startup(name string, run func(ctx context.Context) error) {
	m.startup = append(m.startup, step{name: name, run: run})
}

// Service runs run in the background while the server serves; ctx ends at shutdown. A service that ends before
// shutdown, with an error or without, stops the server (Serve). Retry transient errors
// (db.IsTransientLockError, S3 errors) inside the loop instead of returning them.
func (m *Mount) Service(name string, run func(ctx context.Context) error) {
	m.services = append(m.services, service{name: name, run: run})
}

// Background runs run once, in their own goroutine, when the server starts serving: its end and its
// error do not stop the server (log the error). ctx ends at shutdown.
func (m *Mount) Background(name string, run func(ctx context.Context) error) {
	m.background = append(m.background, step{name: name, run: run})
}

// OnShutdown runs run after the HTTP server and the background services drained (also after a drain timeout),
// at the same time as the other shutdown steps: the collab hub (D4) and the live hub (D6) close their sockets
// with 1012 here.
func (m *Mount) OnShutdown(name string, run func(ctx context.Context) error) {
	m.shutdown = append(m.shutdown, step{name: name, run: run})
}

// SetupURL records the initial setup URL that `orbit serve` prints (initialize_auth, D1).
func (m *Mount) SetupURL(url string) { m.setupURL = url }

// LargeUpload lets one route take bodies above the upload limit (the Orbit archive import).
func (m *Mount) LargeUpload(upload httpx.LargeUpload) { m.largeUpload = &upload }

// Wrap puts middleware around the router, inside the platform layer (the billing guard).
func (m *Mount) Wrap(middleware func(http.Handler) http.Handler) {
	m.wrappers = append(m.wrappers, middleware)
}

func (m *Mount) wrap(h http.Handler) http.Handler {
	for _, middleware := range m.wrappers {
		h = middleware(h)
	}
	return h
}

// mounts run in the order of their files' names (Go runs init functions file by file).
var mounts []func(*Mount) error

func register(mount func(*Mount) error) { mounts = append(mounts, mount) }

func runMounts(m *Mount) error {
	for _, mount := range mounts {
		if err := mount(m); err != nil {
			return err
		}
	}
	return nil
}
