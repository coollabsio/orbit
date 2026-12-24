// Package workspaceexport lets a member starts an
// export, a workspace.export job writes a ZIP (layout in README, archive.go) and stores it, and the requester
// downloads it until it expires. A full export (owners and admins) holds the workspace as the requester sees it;
// a personal one (any member but a guest) only the requester's private pages, private channels and DMs.
//
// State machine (workspace_exports.status): queued → running → ready, or failed after the job's last attempt.
// One export per (workspace, requester, mode) is queued or running at a time. The ZIP is
// exports/{workspace_id}/{id}.zip where new attachment blobs of the workspace go (its own bucket, the
// installation bucket, or the server's disk under the backups directory). Retention deletes it with its row
// ExportTTLMillis after it is ready; a member keeps at most maxReady ready exports per mode.
//
// The Orbit import (D9a) and the public API (D8a) use this package's types (ExportMode, WorkspaceExportStatus,
// WorkspaceExport) and Service methods (Start, Get, Download); the archive layout is README.
package workspaceexport

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/export"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// ExportJob is the job kind that writes an archive.
const ExportJob = "workspace.export"

// ExportTTLMillis: a ready export is deleted this long after it was written.
const ExportTTLMillis int64 = 7 * 24 * 60 * 60 * 1000

const (
	// stalledAfterMillis: an export still queued or running after this long failed without its job noticing.
	stalledAfterMillis int64 = 24 * 60 * 60 * 1000
	maxListed          int64 = 20
	// maxReady ready exports are kept per (workspace, requester, mode); a newer one deletes the oldest.
	maxReady int64 = 3
	active         = "('queued', 'running')"
)

// JobKind: two exports at a time on all servers, one per workspace, and two retries for storage outages.
func JobKind() jobs.JobKind {
	return jobs.NewJobKind(ExportJob).WithConcurrencyLimit(2).WithWorkspaceLimit(1).
		WithRetryPolicy(3, []time.Duration{time.Minute, 10 * time.Minute})
}

// ExportMode is what an export holds; also what an export API token may start.
type ExportMode string

const (
	// ModeFull is the workspace as the requester sees it.
	ModeFull ExportMode = "full"
	// ModePersonal is only the requester's private pages, the private channels and DMs they are in, and the
	// members who appear in them.
	ModePersonal ExportMode = "personal"
)

// ParseMode is ExportMode::parse: anything but "personal" is full.
func ParseMode(value string) ExportMode {
	if value == string(ModePersonal) {
		return ModePersonal
	}
	return ModeFull
}

// Permission is the permission that runs an export of the mode.
func (m ExportMode) Permission() policy.Permission {
	if m == ModePersonal {
		return policy.WorkspaceExportPersonal
	}
	return policy.WorkspaceExport
}

type WorkspaceExportStatus string

const (
	StatusQueued  WorkspaceExportStatus = "queued"
	StatusRunning WorkspaceExportStatus = "running"
	StatusReady   WorkspaceExportStatus = "ready"
	StatusFailed  WorkspaceExportStatus = "failed"
)

// ParseStatus is WorkspaceExportStatus::parse: an unknown value is failed.
func ParseStatus(value string) WorkspaceExportStatus {
	switch WorkspaceExportStatus(value) {
	case StatusQueued, StatusRunning, StatusReady:
		return WorkspaceExportStatus(value)
	}
	return StatusFailed
}

// location is where a ready archive is stored: "local" (the server's disk, {backups}/exports/…), "bucket" (the
// installation's bucket) or "workspace_bucket" (the workspace's own bucket).
type location string

const (
	locationLocal           location = "local"
	locationBucket          location = "bucket"
	locationWorkspaceBucket location = "workspace_bucket"
)

func parseLocation(value *string) (location, bool) {
	if value == nil {
		return "", false
	}
	switch location(*value) {
	case locationLocal, locationBucket, locationWorkspaceBucket:
		return location(*value), true
	}
	return "", false
}

type WorkspaceExport struct {
	ID     id.ID                 `json:"id"`
	Status WorkspaceExportStatus `json:"status"`
	Mode   ExportMode            `json:"mode"`
	// The member who started it; null when the account is gone.
	RequestedByName *string `json:"requested_by_name"`
	// Size of the ZIP archive once it is ready.
	SizeBytes   *uint64           `json:"size_bytes"`
	CreatedAt   timestamp.Millis  `json:"created_at"`
	CompletedAt *timestamp.Millis `json:"completed_at"`
	// The archive is deleted at this time.
	ExpiresAt timestamp.Millis `json:"expires_at"`
}

type WorkspaceExportList struct {
	// The newest exports first, without expired ones.
	Items []WorkspaceExport `json:"items"`
}

// Download is a ready archive opened for download. Close Reader.
type Download struct {
	Reader    io.ReadCloser
	SizeBytes uint64
	FileName  string
}

var (
	// ErrNotFound: not a member, an unknown workspace, or no such (ready, unexpired) export.
	ErrNotFound = errors.New("workspace export not found")
	// ErrForbidden: not allowed to run an export of this mode (owners and admins for a full export).
	ErrForbidden  = errors.New("the member may not run this export")
	ErrInProgress = errors.New("another export of the member is in progress")
	ErrCancelled  = errors.New("the export was stopped")
)

// StorageError is ExportError::Storage.
type StorageError struct{ Message string }

func (e *StorageError) Error() string { return "workspace export storage failed: " + e.Message }

func storageError(err error) error { return &StorageError{Message: err.Error()} }

// UnavailableError is ExportError::Unavailable: a database error.
type UnavailableError struct{ Err error }

func (e *UnavailableError) Error() string { return "workspace export repository is unavailable" }
func (e *UnavailableError) Unwrap() error { return e.Err }

// dbErr wraps a database error as Unavailable; errors of this package pass.
func dbErr(err error) error {
	var storage *StorageError
	var unavailable *UnavailableError
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden) || errors.Is(err, ErrInProgress) ||
		errors.Is(err, ErrCancelled) || errors.As(err, &storage) || errors.As(err, &unavailable) {
		return err
	}
	return &UnavailableError{Err: err}
}

// BlobOpener reads stored blobs (the server's BlobStore).
type BlobOpener interface {
	Open(ctx context.Context, storageKey string) (io.ReadCloser, error)
}

// Service is WorkspaceExportService.
type Service struct {
	db      *db.Database
	blobs   BlobOpener
	storage *files.ObjectStorage
	// localRoot holds exports/… for archives on the server's disk (the backups directory).
	localRoot string
	// Links to pages outside the export use this origin.
	publicOrigin string
	// The app version written into manifest.json.
	version string
}

func NewService(database *db.Database, blobs BlobOpener, storage *files.ObjectStorage, localRoot, publicOrigin,
	version string) *Service {
	return &Service{db: database, blobs: blobs, storage: storage, localRoot: localRoot, publicOrigin: publicOrigin,
		version: version}
}

func storageKey(workspaceID, exportID string) string {
	return "exports/" + workspaceID + "/" + exportID + ".zip"
}

func databaseNow(ctx context.Context, database *db.Database) (timestamp.Millis, error) {
	query := "SELECT CAST(strftime('%s', 'now') AS INTEGER) * 1000 + CAST(substr(strftime('%f', 'now'), 4, 3) AS INTEGER)"
	if database.Backend() == db.Postgres {
		query = "SELECT (EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT"
	}
	var millis int64
	err := database.Pool().QueryRowContext(ctx, query).Scan(&millis)
	return timestamp.Millis(millis), dbErr(err)
}

func requireExporter(ctx context.Context, q db.Querier, workspaceID, userID id.ID, mode ExportMode) error {
	actor, err := access.Actor(ctx, q, workspaceID, userID)
	if err != nil {
		return dbErr(err)
	}
	if actor == nil {
		return ErrNotFound
	}
	if !actor.Can(mode.Permission()) {
		return ErrForbidden
	}
	return nil
}

const selectExport = "SELECT workspace_exports.id, workspace_exports.status, workspace_exports.mode, " +
	"workspace_exports.size_bytes, workspace_exports.created_at, workspace_exports.completed_at, " +
	"workspace_exports.expires_at, users.display_name FROM workspace_exports " +
	"LEFT JOIN users ON users.id = workspace_exports.requested_by"

type scanner interface{ Scan(dest ...any) error }

func scanExport(row scanner) (WorkspaceExport, error) {
	var export WorkspaceExport
	var rawID, status, mode string
	var size, completed *int64
	if err := row.Scan(&rawID, &status, &mode, &size, &export.CreatedAt, &completed, &export.ExpiresAt,
		&export.RequestedByName); err != nil {
		return WorkspaceExport{}, err
	}
	parsed, err := id.Parse(rawID)
	if err != nil {
		return WorkspaceExport{}, &StorageError{Message: "invalid export id"}
	}
	export.ID = parsed
	export.Status = ParseStatus(status)
	export.Mode = ParseMode(mode)
	if size != nil && *size >= 0 {
		value := uint64(*size)
		export.SizeBytes = &value
	}
	if completed != nil {
		value := timestamp.Millis(*completed)
		export.CompletedAt = &value
	}
	return export, nil
}

// Create queues a full export of the workspace as actorID (whose visibility it uses); ErrInProgress while the
// actor's previous full export is queued or running.
func (s *Service) Create(ctx context.Context, workspaceID, actorID id.ID, requestID string) (WorkspaceExport,
	error) {
	return s.queue(ctx, workspaceID, actorID, ModeFull, false, requestID)
}

// Start returns the actor's queued or running export of mode, or queues a new one. Another instance's importer
// calls it, so a retried request never starts a second export; a ready export is not reused.
func (s *Service) Start(ctx context.Context, workspaceID, actorID id.ID, mode ExportMode, requestID string) (
	WorkspaceExport, error) {
	return s.queue(ctx, workspaceID, actorID, mode, true, requestID)
}

func (s *Service) queue(ctx context.Context, workspaceID, actorID id.ID, mode ExportMode, reuse bool,
	requestID string) (WorkspaceExport, error) {
	now, err := databaseNow(ctx, s.db)
	if err != nil {
		return WorkspaceExport{}, err
	}
	exportID := id.New()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return WorkspaceExport{}, dbErr(err)
	}
	defer tx.Rollback()
	if err := requireExporter(ctx, tx, workspaceID, actorID, mode); err != nil {
		return WorkspaceExport{}, err
	}
	existing, err := scanExport(tx.QueryRowContext(ctx, selectExport+" WHERE workspace_exports.workspace_id = $1 "+
		"AND workspace_exports.requested_by = $2 AND workspace_exports.mode = $3 "+
		"AND workspace_exports.expires_at > $4 AND workspace_exports.status IN "+active+" "+
		"ORDER BY workspace_exports.created_at DESC, workspace_exports.id DESC LIMIT 1",
		workspaceID, actorID, string(mode), now))
	switch {
	case err == nil && reuse:
		return existing, nil
	case err == nil:
		return WorkspaceExport{}, ErrInProgress
	case !errors.Is(err, sql.ErrNoRows):
		return WorkspaceExport{}, dbErr(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_exports (id, workspace_id, requested_by, status, mode, "+
		"created_at, expires_at) VALUES ($1, $2, $3, 'queued', $4, $5, $6)",
		exportID, workspaceID, actorID, string(mode), now, now.Int64()+ExportTTLMillis); err != nil {
		return WorkspaceExport{}, dbErr(err)
	}
	payload, _ := json.Marshal(map[string]string{"export_id": exportID.String()})
	if _, err := jobs.EnqueueIn(ctx, tx, jobs.NewJob(JobKind(), payload, now).WithWorkspace(workspaceID.String())); err != nil {
		return WorkspaceExport{}, storageError(err)
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "workspace.export_created",
		Outcome: audit.Success, ResourceType: "workspace_export", ResourceID: &exportID, RequestID: requestID,
		Metadata: map[string]any{"mode": string(mode)}, Now: now}); err != nil {
		return WorkspaceExport{}, dbErr(err)
	}
	created, err := scanExport(tx.QueryRowContext(ctx, selectExport+" WHERE workspace_exports.id = $1", exportID))
	if err != nil {
		return WorkspaceExport{}, dbErr(err)
	}
	if err := tx.Commit(); err != nil {
		return WorkspaceExport{}, dbErr(err)
	}
	return created, nil
}

// List is the actor's own unexpired exports, newest first: an archive holds what its requester sees, so
// nobody else lists or downloads it.
func (s *Service) List(ctx context.Context, workspaceID, actorID id.ID, mode ExportMode) ([]WorkspaceExport, error) {
	pool := s.db.Pool()
	if err := requireExporter(ctx, pool, workspaceID, actorID, mode); err != nil {
		return nil, err
	}
	now, err := databaseNow(ctx, s.db)
	if err != nil {
		return nil, err
	}
	rows, err := pool.QueryContext(ctx, selectExport+" WHERE workspace_exports.workspace_id = $1 "+
		"AND workspace_exports.requested_by = $2 AND workspace_exports.expires_at > $3 "+
		"AND workspace_exports.mode = $5 "+
		"ORDER BY workspace_exports.created_at DESC, workspace_exports.id DESC LIMIT $4",
		workspaceID, actorID, now, maxListed, string(mode))
	if err != nil {
		return nil, dbErr(err)
	}
	defer rows.Close()
	items := []WorkspaceExport{}
	for rows.Next() {
		item, err := scanExport(rows)
		if err != nil {
			return nil, dbErr(err)
		}
		items = append(items, item)
	}
	return items, dbErr(rows.Err())
}

// Get is one unexpired export of mode that the actor requested, while they may still run it.
func (s *Service) Get(ctx context.Context, workspaceID, exportID, actorID id.ID, mode ExportMode) (WorkspaceExport,
	error) {
	pool := s.db.Pool()
	if err := requireExporter(ctx, pool, workspaceID, actorID, mode); err != nil {
		return WorkspaceExport{}, err
	}
	now, err := databaseNow(ctx, s.db)
	if err != nil {
		return WorkspaceExport{}, err
	}
	export, err := scanExport(pool.QueryRowContext(ctx, selectExport+" WHERE workspace_exports.id = $1 "+
		"AND workspace_exports.workspace_id = $2 AND workspace_exports.requested_by = $3 "+
		"AND workspace_exports.mode = $4 AND workspace_exports.expires_at > $5",
		exportID, workspaceID, actorID, string(mode), now))
	if errors.Is(err, sql.ErrNoRows) {
		return WorkspaceExport{}, ErrNotFound
	}
	return export, dbErr(err)
}

// Download opens a ready, unexpired export of mode for the member who requested it (while they may still run
// it) and audits the download.
func (s *Service) Download(ctx context.Context, workspaceID, exportID, actorID id.ID, mode ExportMode,
	requestID string) (*Download, error) {
	pool := s.db.Pool()
	if err := requireExporter(ctx, pool, workspaceID, actorID, mode); err != nil {
		return nil, err
	}
	now, err := databaseNow(ctx, s.db)
	if err != nil {
		return nil, err
	}
	var rawLocation *string
	var size *int64
	var createdAt timestamp.Millis
	var name string
	err = pool.QueryRowContext(ctx, "SELECT workspace_exports.location, workspace_exports.size_bytes, "+
		"workspace_exports.created_at, workspaces.name FROM workspace_exports "+
		"JOIN workspaces ON workspaces.id = workspace_exports.workspace_id "+
		"WHERE workspace_exports.id = $1 AND workspace_exports.workspace_id = $2 "+
		"AND workspace_exports.requested_by = $3 AND workspace_exports.mode = $4 "+
		"AND workspace_exports.status = 'ready' AND workspace_exports.expires_at > $5",
		exportID, workspaceID, actorID, string(mode), now).Scan(&rawLocation, &size, &createdAt, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, dbErr(err)
	}
	where, ok := parseLocation(rawLocation)
	if !ok {
		return nil, ErrNotFound
	}
	reader, err := s.open(ctx, workspaceID.String(), exportID.String(), where)
	if err != nil {
		return nil, err
	}
	if reader == nil {
		return nil, ErrNotFound
	}
	if err := s.audit(ctx, workspaceID, actorID, exportID, mode, requestID, now); err != nil {
		reader.Close()
		return nil, err
	}
	kind := "export"
	if mode == ModePersonal {
		kind = "personal export"
	}
	sizeBytes := uint64(0)
	if size != nil && *size > 0 {
		sizeBytes = uint64(*size)
	}
	day := createdAt.String()[:10]
	return &Download{Reader: reader, SizeBytes: sizeBytes,
			FileName: export.SanitizeSegment(name, export.StemMaxChars, "Workspace") + " " + kind + " " + day + ".zip"},
		nil
}

func (s *Service) audit(ctx context.Context, workspaceID, actorID, exportID id.ID, mode ExportMode,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return dbErr(err)
	}
	defer tx.Rollback()
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "workspace.export_downloaded",
		Outcome: audit.Success, ResourceType: "workspace_export", ResourceID: &exportID, RequestID: requestID,
		Metadata: map[string]any{"mode": string(mode)}, Now: now}); err != nil {
		return dbErr(err)
	}
	return dbErr(tx.Commit())
}

// Run is the export job: writes the archive, stores it and marks the export ready. An export that is no longer
// active, or whose requester lost the permission, ends without an archive.
func (s *Service) Run(ctx context.Context, exportID id.ID) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return dbErr(err)
	}
	var workspace, mode string
	var requester *string
	err = tx.QueryRowContext(ctx, "UPDATE workspace_exports SET status = 'running' WHERE id = $1 "+
		"AND status IN "+active+" RETURNING workspace_id, requested_by, mode", exportID).
		Scan(&workspace, &requester, &mode)
	if errors.Is(err, sql.ErrNoRows) {
		tx.Rollback()
		return nil
	}
	if err != nil {
		tx.Rollback()
		return dbErr(err)
	}
	if err := tx.Commit(); err != nil {
		return dbErr(err)
	}
	workspaceID, err := id.Parse(workspace)
	if err != nil {
		return &StorageError{Message: "invalid workspace id"}
	}
	exportMode := ParseMode(mode)
	var actorID *id.ID
	if requester != nil {
		if parsed, err := id.Parse(*requester); err == nil {
			switch err := requireExporter(ctx, s.db.Pool(), workspaceID, parsed, exportMode); {
			case err == nil:
				actorID = &parsed
			case errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden):
			default:
				return err
			}
		}
	}
	if actorID == nil {
		return s.Fail(ctx, exportID)
	}

	key := storageKey(workspace, exportID.String())
	partial := filepath.Join(s.localRoot, key+".partial")
	if err := os.MkdirAll(filepath.Dir(partial), 0o755); err != nil {
		return storageError(err)
	}
	now, err := databaseNow(ctx, s.db)
	if err != nil {
		return err
	}
	source := &source{db: s.db, blobs: s.blobs, workspaceID: workspaceID, actorID: *actorID, mode: exportMode,
		origin: s.publicOrigin, version: s.version, now: now}
	size, err := writeArchive(ctx, source, partial)
	var where location
	if err == nil {
		where, err = s.store(ctx, workspace, key, partial)
	}
	_ = os.Remove(partial)
	if err != nil {
		return err
	}

	completed, err := databaseNow(ctx, s.db)
	if err != nil {
		return err
	}
	tx, err = s.db.ImmediateTransaction(ctx)
	if err != nil {
		return dbErr(err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE workspace_exports SET status = 'ready', location = $1, "+
		"size_bytes = $2, completed_at = $3, expires_at = $4 WHERE id = $5 AND status = 'running'",
		string(where), int64(min(size, uint64(1<<63-1))), completed, completed.Int64()+ExportTTLMillis, exportID)
	if err != nil {
		return dbErr(err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return dbErr(err)
	}
	var superseded []expiredRow
	if updated != 0 {
		rows, err := tx.QueryContext(ctx, "UPDATE workspace_exports SET expires_at = $1 WHERE workspace_id = $2 "+
			"AND requested_by = $3 AND mode = $4 AND status = 'ready' AND expires_at > $1 "+
			"AND id NOT IN (SELECT id FROM workspace_exports WHERE workspace_id = $2 "+
			"AND requested_by = $3 AND mode = $4 AND status = 'ready' AND expires_at > $1 "+
			"ORDER BY completed_at DESC, id DESC LIMIT $5) "+
			"RETURNING id, workspace_id, location", completed, workspace, *actorID, string(exportMode), maxReady)
		if err != nil {
			return dbErr(err)
		}
		superseded, err = scanExpired(rows)
		if err != nil {
			return dbErr(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return dbErr(err)
	}
	if updated == 0 {
		if err := s.deleteStored(ctx, workspace, key, where); err != nil {
			return err
		}
	}
	_, err = s.deleteExpired(ctx, superseded)
	return err
}

// Fail marks an active export failed (the job gave up).
func (s *Service) Fail(ctx context.Context, exportID id.ID) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return dbErr(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_exports SET status = 'failed' WHERE id = $1 AND status IN "+
		active, exportID); err != nil {
		return dbErr(err)
	}
	return dbErr(tx.Commit())
}

// Expire is the retention step: fails stalled exports, then deletes expired exports with their archives. An
// archive that cannot be deleted now keeps its row for the next run. It returns the rows deleted.
func (s *Service) Expire(ctx context.Context, now timestamp.Millis) (int64, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return 0, dbErr(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_exports SET status = 'failed' WHERE status IN "+active+
		" AND created_at < $1", now.Int64()-stalledAfterMillis); err != nil {
		return 0, dbErr(err)
	}
	if err := tx.Commit(); err != nil {
		return 0, dbErr(err)
	}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT id, workspace_id, location FROM workspace_exports "+
		"WHERE expires_at <= $1", now)
	if err != nil {
		return 0, dbErr(err)
	}
	expired, err := scanExpired(rows)
	if err != nil {
		return 0, dbErr(err)
	}
	return s.deleteExpired(ctx, expired)
}

type expiredRow struct {
	id, workspaceID string
	location        *string
}

func scanExpired(rows *sql.Rows) ([]expiredRow, error) {
	defer rows.Close()
	var list []expiredRow
	for rows.Next() {
		var row expiredRow
		if err := rows.Scan(&row.id, &row.workspaceID, &row.location); err != nil {
			return nil, err
		}
		list = append(list, row)
	}
	return list, rows.Err()
}

// deleteExpired deletes expired export rows with their archives.
func (s *Service) deleteExpired(ctx context.Context, rows []expiredRow) (int64, error) {
	var deleted int64
	for _, row := range rows {
		key := storageKey(row.workspaceID, row.id)
		_ = os.Remove(filepath.Join(s.localRoot, key+".partial"))
		if where, ok := parseLocation(row.location); ok {
			if err := s.deleteStored(ctx, row.workspaceID, key, where); err != nil {
				slog.Warn("expired workspace export could not be deleted", "error", err.Error(), "export_id", row.id)
				continue
			}
		}
		tx, err := s.db.ImmediateTransaction(ctx)
		if err != nil {
			return deleted, dbErr(err)
		}
		result, err := tx.ExecContext(ctx, "DELETE FROM workspace_exports WHERE id = $1", row.id)
		if err != nil {
			tx.Rollback()
			return deleted, dbErr(err)
		}
		count, _ := result.RowsAffected()
		if err := tx.Commit(); err != nil {
			return deleted, dbErr(err)
		}
		deleted += count
	}
	return deleted, nil
}

// store puts the archive where new attachment blobs of the workspace go.
func (s *Service) store(ctx context.Context, workspace, key, file string) (location, error) {
	state := s.storage.Current()
	where, bucket := locationLocal, (*files.S3Bucket)(nil)
	if own, ok := state.WorkspaceBuckets[workspace]; ok && own.Active {
		where, bucket = locationWorkspaceBucket, own.Bucket
	} else if state.Bucket != nil && state.Attachments {
		where, bucket = locationBucket, state.Bucket
	}
	if bucket != nil {
		if err := bucket.PutFile(ctx, key, file); err != nil {
			return "", storageError(err)
		}
		return where, nil
	}
	if err := os.Rename(file, filepath.Join(s.localRoot, key)); err != nil {
		return "", storageError(err)
	}
	return where, nil
}

func (s *Service) bucket(workspace string, where location) *files.S3Bucket {
	state := s.storage.Current()
	switch where {
	case locationBucket:
		return state.Bucket
	case locationWorkspaceBucket:
		if own, ok := state.WorkspaceBuckets[workspace]; ok {
			return own.Bucket
		}
	}
	return nil
}

// open is the stored archive; nil when it is gone.
func (s *Service) open(ctx context.Context, workspace, exportID string, where location) (io.ReadCloser, error) {
	key := storageKey(workspace, exportID)
	if where == locationLocal {
		file, err := os.Open(filepath.Join(s.localRoot, key))
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, storageError(err)
		}
		return file, nil
	}
	bucket := s.bucket(workspace, where)
	if bucket == nil {
		return nil, nil
	}
	reader, found, err := bucket.Get(ctx, key)
	if err != nil {
		return nil, storageError(err)
	}
	if !found {
		return nil, nil
	}
	return reader, nil
}

func (s *Service) deleteStored(ctx context.Context, workspace, key string, where location) error {
	if where == locationLocal {
		if err := os.Remove(filepath.Join(s.localRoot, key)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return storageError(err)
		}
		return nil
	}
	// A bucket removed from the settings: its objects are out of Orbit's reach.
	if bucket := s.bucket(workspace, where); bucket != nil {
		if err := bucket.Delete(ctx, key); err != nil {
			return storageError(err)
		}
	}
	return nil
}

func payloadExportID(payload json.RawMessage) (id.ID, bool) {
	var body map[string]any
	if json.Unmarshal(payload, &body) != nil {
		return id.ID{}, false
	}
	text, ok := body["export_id"].(string)
	if !ok {
		return id.ID{}, false
	}
	parsed, err := id.Parse(text)
	return parsed, err == nil
}

// JobHandler runs workspace.export jobs (register_job).
func (s *Service) JobHandler() jobs.Handler {
	return func(ctx context.Context, job jobs.JobContext) error {
		exportID, ok := payloadExportID(job.Job.Payload)
		if !ok {
			return jobs.Permanent("invalid workspace.export payload")
		}
		err := s.Run(ctx, exportID)
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			// Server shutdown: the job runs again later.
			return jobs.Retryable("workspace export stopped")
		}
		slog.Warn("workspace export failed", "error", err.Error(), "export_id", exportID.String())
		if job.Claim.Attempt >= job.Job.MaxAttempts {
			if err := s.Fail(ctx, exportID); err != nil {
				return jobs.Retryable(err.Error())
			}
			return jobs.Permanent(err.Error())
		}
		return jobs.Retryable(err.Error())
	}
}
