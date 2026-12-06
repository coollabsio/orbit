package obsidian

// A member uploads a zip of a vault, an obsidian.scan job checks it and lists its folders and
// notes as a page tree, the member picks everything or some of it plus a destination, and an obsidian.import job
// creates the Orbit pages.
//
// State machine (obsidian_imports.status): scanning → ready → queued → importing → completed; any active state can
// become failed or cancelled, and a ready import that is not started within 24 hours becomes expired. The archive
// is deleted in every final state (the hourly cleanup retries a deletion that failed).
//
// Jobs carry only the import id. Progress lives in obsidian_import_items, so a restarted job continues where it
// stopped: pass 1 creates every page (parents first, each with an id recorded before the page exists), pass 2 reads
// each note from the archive, attaches the files it links to or embeds as page files, and saves its content with
// links pointing to the new pages. A page that fails is recorded and the import continues. When an import fails or
// is cancelled, the pages pass 1 created but pass 2 never filled are moved to the trash; filled pages stay.
//
// The API methods (this file) take the request's context. The job methods (jobs.go, items.go) write to the
// database with a context without the job's cancellation, so the job's cancellation does not cancel them.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// MaxPages is the most pages one import creates.
	MaxPages = 5_000
	// ReadyTTL: a scanned import waits this long for "start" before its archive is deleted.
	ReadyTTL = 24 * time.Hour
	// stalledAfter: an active import that made no progress for this long is failed by the cleanup.
	stalledAfter = 24 * time.Hour
	// maxContentBytes is the Notion import's page size cap: below the 1 MiB page body limit.
	maxContentBytes    = 900 * 1024
	maxTitleChars      = 500
	maxTitleBytes      = 2_000
	maxFileNameChars   = 255
	maxFailuresListed  = 200
	maxListedImports   = 20
	activeStatuses     = "('scanning', 'queued', 'importing')"
	openStatuses       = "('scanning', 'ready', 'queued', 'importing')"
	finalStatuses      = "('completed', 'failed', 'cancelled', 'expired')"
	repeatedErrorsText = "The import stopped after repeated errors."
)

// ObsidianImportSettings are the service settings.
type ObsidianImportSettings struct {
	// MaxArchiveBytes is the largest upload (the request size limit).
	MaxArchiveBytes uint64
	// MaxFileBytes is the largest file inside the archive that is imported (the upload limit for one file).
	MaxFileBytes uint64
}

func (s ObsidianImportSettings) limits() VaultLimits { return NewVaultLimits(s.MaxFileBytes) }

// ObsidianImportService is the Obsidian import: the API methods and the two jobs.
type ObsidianImportService struct {
	db       *db.Database
	pages    *pages.Store
	files    *pagefiles.Store
	jobs     *jobs.JobStore
	archives *ArchiveStore
	settings ObsidianImportSettings
}

func NewObsidianImportService(database *db.Database, files *pagefiles.Store, storage *files.ObjectStorage,
	localRoot string, settings ObsidianImportSettings) *ObsidianImportService {
	return &ObsidianImportService{db: database, pages: pages.NewStore(database), files: files,
		jobs: jobs.NewJobStore(database), archives: NewArchiveStore(storage, localRoot), settings: settings}
}

// Errors of the import API (ObsidianImportError). Any other error is Unavailable (a 500).
var (
	ErrNotFound          = errors.New("import not found")
	ErrInProgress        = errors.New("another import is in progress")
	ErrStateConflict     = errors.New("the import is not in a state that allows this")
	ErrTooLarge          = errors.New("the selection has more than 5000 pages")
	ErrArchiveTooLarge   = errors.New("the archive is larger than the upload limit")
	ErrArchiveInvalid    = errors.New("the upload is not a zip archive")
	ErrPageNotFound      = errors.New("destination page not found")
	ErrTeamspaceNotFound = errors.New("destination teamspace not found")
)

// InvalidError is ObsidianImportError::Invalid.
type InvalidError struct{ Field string }

func (e *InvalidError) Error() string { return "invalid input: " + e.Field }

func unavailable(message string) error {
	return errors.New("import storage is unavailable: " + message)
}

// ObsidianImportStatus is obsidian_imports.status.
type ObsidianImportStatus string

const (
	// StatusScanning: the scan job is checking the archive and listing its notes.
	StatusScanning ObsidianImportStatus = "scanning"
	// StatusReady: the tree is ready; waiting for start (the archive is deleted after 24 hours).
	StatusReady ObsidianImportStatus = "ready"
	// StatusQueued: started; waiting for a job slot.
	StatusQueued    ObsidianImportStatus = "queued"
	StatusImporting ObsidianImportStatus = "importing"
	StatusCompleted ObsidianImportStatus = "completed"
	// StatusFailed: the archive was refused (see error) or the import stopped.
	StatusFailed    ObsidianImportStatus = "failed"
	StatusCancelled ObsidianImportStatus = "cancelled"
	// StatusExpired: not started within 24 hours; the archive was deleted.
	StatusExpired ObsidianImportStatus = "expired"
)

func parseStatus(value string) (ObsidianImportStatus, error) {
	switch status := ObsidianImportStatus(value); status {
	case StatusScanning, StatusReady, StatusQueued, StatusImporting, StatusCompleted, StatusFailed, StatusCancelled,
		StatusExpired:
		return status, nil
	}
	return "", unavailable("unknown import status")
}

type ObsidianImportProgress struct {
	// Total is the pages to import (folders and notes).
	Total  uint64 `json:"total"`
	Done   uint64 `json:"done"`
	Failed uint64 `json:"failed"`
}

// ObsidianImportDestination is where the import puts its top-level pages.
type ObsidianImportDestination struct {
	// TeamspaceID is nil for the importer's private space.
	TeamspaceID *id.ID `json:"teamspace_id"`
	Private     bool   `json:"private"`
	// ParentPageID is the page the imported top-level pages go under, if any.
	ParentPageID *id.ID `json:"parent_page_id"`
}

// ObsidianImportFailure is a page the import could not create or fill.
type ObsidianImportFailure struct {
	Path  string `json:"path"`
	Title string `json:"title"`
	Error string `json:"error"`
}

// ObsidianImportReport is what the import carried over and what it left out.
type ObsidianImportReport struct {
	// FilesImported: files attached to the new pages.
	FilesImported uint32 `json:"files_imported"`
	// MissingFiles: linked or embedded files that could not be attached.
	MissingFiles uint32 `json:"missing_files"`
	// UnresolvedLinks: links whose target is not an imported page or file; they stayed as text.
	UnresolvedLinks uint32 `json:"unresolved_links"`
	// TruncatedBlocks: top-level blocks cut from notes larger than the page size limit.
	TruncatedBlocks uint32 `json:"truncated_blocks"`
	// SkippedFiles: files of the archive that were not imported, by reason.
	SkippedFiles ObsidianSkippedFiles `json:"skipped_files"`
	// UnfilledPagesTrashed: pages the import created but never filled because it failed or was cancelled; they
	// were moved to the trash (a restored page no longer counts).
	UnfilledPagesTrashed uint32 `json:"unfilled_pages_trashed"`
	// Failures: the first 200 failed pages.
	Failures []ObsidianImportFailure `json:"failures"`
}

// ObsidianImport is an Obsidian import.
type ObsidianImport struct {
	ID          id.ID                `json:"id"`
	WorkspaceID id.ID                `json:"workspace_id"`
	Status      ObsidianImportStatus `json:"status"`
	// FileName is the uploaded file's name.
	FileName string `json:"file_name"`
	// ArchiveBytes is the uploaded file's size.
	ArchiveBytes uint64                 `json:"archive_bytes"`
	Progress     ObsidianImportProgress `json:"progress"`
	// Error: why the archive was refused, or why the import failed or expired.
	Error *string `json:"error"`
	// Destination: set once the import was started.
	Destination *ObsidianImportDestination `json:"destination"`
	// Tree: the scan result, once ready. Only in GET …/imports/obsidian/{id}?include=tree.
	Tree *ObsidianImportTree `json:"tree"`
	// Report: import summary, once the import started.
	Report *ObsidianImportReport `json:"report"`
	// RootPageIDs: the imported top-level pages that still exist, in order.
	RootPageIDs []id.ID          `json:"root_page_ids"`
	CreatedAt   timestamp.Millis `json:"created_at"`
	UpdatedAt   timestamp.Millis `json:"updated_at"`
}

// ImportSelection is which folders and notes to import: All, or Paths with all their descendants.
type ImportSelection struct {
	All   bool
	Paths []string
}

// ImportDestination is the requested destination; with a parent page the pages join the parent's space.
type ImportDestination struct {
	TeamspaceID  *id.ID
	Private      *bool
	ParentPageID *id.ID
}

// Upload is an upload being received: the route writes the file to Path, then calls Create.
type Upload struct {
	ID   id.ID
	Path string
}

// storedReport is report_json (every field defaults).
type storedReport struct {
	FilesImported   uint32               `json:"files_imported"`
	MissingFiles    uint32               `json:"missing_files"`
	UnresolvedLinks uint32               `json:"unresolved_links"`
	TruncatedBlocks uint32               `json:"truncated_blocks"`
	Skipped         ObsidianSkippedFiles `json:"skipped"`
}

// decodeReport reads the stored report JSON, or an empty report when it is missing or malformed.
func decodeReport(text *string) storedReport {
	var report storedReport
	if text == nil || json.Unmarshal([]byte(*text), &report) != nil {
		return storedReport{}
	}
	return report
}

// storedSelection is selection_json.
type storedSelection struct {
	All          bool     `json:"all"`
	Paths        []string `json:"paths"`
	ParentPageID *string  `json:"parent_page_id"`
}

// marshal encodes v as JSON text, or "" on an error.
func marshal(v any) string {
	encoded, err := jsonx.Marshal(v)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func ptr[T any](v T) *T { return &v }

// MaxArchiveBytes is the largest upload the route accepts.
func (s *ObsidianImportService) MaxArchiveBytes() uint64 { return s.settings.MaxArchiveBytes }

// Prepare checks that the member may upload now and returns where to write the upload. A member has at most one
// active import.
func (s *ObsidianImportService) Prepare(ctx context.Context, workspaceID, userID id.ID) (Upload, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return Upload{}, err
	}
	if _, err := s.ExpireStale(ctx, timestamp.Now()); err != nil {
		return Upload{}, err
	}
	active, err := s.hasActiveImport(ctx, userID)
	if err != nil {
		return Upload{}, err
	}
	if active {
		return Upload{}, ErrInProgress
	}
	importID := id.New()
	path, err := s.archives.PartialPath(workspaceID, importID)
	if err != nil {
		return Upload{}, unavailable(err.Error())
	}
	return Upload{ID: importID, Path: path}, nil
}

// Create stores a received upload and queues the scan. The member's unstarted imports in this workspace are
// cancelled. The upload file is gone afterwards in every case.
func (s *ObsidianImportService) Create(ctx context.Context, workspaceID, userID id.ID, upload Upload,
	fileName string, size uint64) (ObsidianImport, error) {
	importID, err := s.storeUpload(ctx, workspaceID, userID, upload, fileName, size)
	_ = os.Remove(upload.Path)
	if err != nil {
		return ObsidianImport{}, err
	}
	if err := s.releaseFinalArchives(ctx); err != nil {
		return ObsidianImport{}, err
	}
	if err := s.enqueue(ctx, ScanJobKind(), importID, workspaceID); err != nil {
		if err := s.finish(ctx, importID, "failed", ptr("The scan could not be queued.")); err != nil {
			return ObsidianImport{}, err
		}
		return ObsidianImport{}, err
	}
	return s.Get(ctx, workspaceID, userID, importID, false)
}

func (s *ObsidianImportService) storeUpload(ctx context.Context, workspaceID, userID id.ID, upload Upload,
	fileName string, size uint64) (id.ID, error) {
	if !isZip(upload.Path) {
		return id.ID{}, ErrArchiveInvalid
	}
	location, err := s.archives.Store(ctx, workspaceID, upload.ID, upload.Path)
	if err != nil {
		return id.ID{}, unavailable(err.Error())
	}
	if err := s.insert(ctx, workspaceID, userID, upload.ID, fileName, size, location); err != nil {
		_ = s.archives.Delete(context.WithoutCancel(ctx), workspaceID, upload.ID, location)
		return id.ID{}, err
	}
	return upload.ID, nil
}

func (s *ObsidianImportService) insert(ctx context.Context, workspaceID, userID, importID id.ID, fileName string,
	size uint64, location Location) error {
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var active int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM obsidian_imports WHERE user_id = $1 AND status IN "+
		activeStatuses, userID).Scan(&active); err != nil {
		return err
	}
	if active > 0 {
		return ErrInProgress
	}
	if _, err := tx.ExecContext(ctx, "UPDATE obsidian_imports SET status = 'cancelled', updated_at = $1 "+
		"WHERE user_id = $2 AND workspace_id = $3 AND status = 'ready'", now, userID, workspaceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO obsidian_imports (id, workspace_id, user_id, status, file_name, "+
		"archive_bytes, archive_location, created_at, updated_at) "+
		"VALUES ($1, $2, $3, 'scanning', $4, $5, $6, $7, $8)", importID, workspaceID, userID,
		notion.Clamp(strings.TrimSpace(fileName), maxFileNameChars, 1_000), int64(min(size, 1<<63-1)),
		string(location), now, now); err != nil {
		return err
	}
	return tx.Commit()
}

// List is the member's recent imports in this workspace, newest first (no trees).
func (s *ObsidianImportService) List(ctx context.Context, workspaceID, userID id.ID) ([]ObsidianImport, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return nil, err
	}
	if _, err := s.ExpireStale(ctx, timestamp.Now()); err != nil {
		return nil, err
	}
	ids, err := queryStrings(ctx, s.db.Pool(), "SELECT id FROM obsidian_imports WHERE workspace_id = $1 "+
		"AND user_id = $2 ORDER BY created_at DESC, id DESC LIMIT $3", workspaceID, userID, int64(maxListedImports))
	if err != nil {
		return nil, err
	}
	imports := make([]ObsidianImport, 0, len(ids))
	for _, raw := range ids {
		importID, err := id.Parse(raw)
		if err != nil {
			return nil, unavailable("invalid import id")
		}
		view, err := s.loadView(ctx, workspaceID, userID, importID, false)
		if err != nil {
			return nil, err
		}
		imports = append(imports, view)
	}
	return imports, nil
}

// Get is one of the member's imports; the scan tree only withTree. Other members (admins included) get
// ErrNotFound.
func (s *ObsidianImportService) Get(ctx context.Context, workspaceID, userID, importID id.ID,
	withTree bool) (ObsidianImport, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return ObsidianImport{}, err
	}
	if _, err := s.ExpireStale(ctx, timestamp.Now()); err != nil {
		return ObsidianImport{}, err
	}
	return s.loadView(ctx, workspaceID, userID, importID, withTree)
}

// Start plans the import of selection into destination and queues the import job.
func (s *ObsidianImportService) Start(ctx context.Context, workspaceID, userID, importID id.ID,
	selection ImportSelection, destination ImportDestination) (ObsidianImport, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return ObsidianImport{}, err
	}
	if _, err := s.ExpireStale(ctx, timestamp.Now()); err != nil {
		return ObsidianImport{}, err
	}
	var (
		status   string
		treeJSON *string
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT status, tree_json FROM obsidian_imports WHERE id = $1 "+
		"AND workspace_id = $2 AND user_id = $3", importID, workspaceID, userID).Scan(&status, &treeJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return ObsidianImport{}, ErrNotFound
	}
	if err != nil {
		return ObsidianImport{}, err
	}
	if status != string(StatusReady) {
		return ObsidianImport{}, ErrStateConflict
	}
	var tree ObsidianImportTree
	if treeJSON == nil || json.Unmarshal([]byte(*treeJSON), &tree) != nil {
		return ObsidianImport{}, unavailable("invalid stored tree")
	}

	space, err := s.pages.ResolveDestination(ctx, workspaceID, userID, destination.ParentPageID,
		pages.SpaceRequest{TeamspaceID: destination.TeamspaceID, Private: destination.Private})
	if err != nil {
		var invalid *pages.InvalidError
		switch {
		case pages.IsNotFound(err) && destination.ParentPageID != nil:
			return ObsidianImport{}, ErrPageNotFound
		case pages.IsNotFound(err):
			return ObsidianImport{}, ErrNotFound
		case errors.Is(err, pages.ErrTeamspaceNotFound):
			return ObsidianImport{}, ErrTeamspaceNotFound
		case errors.As(err, &invalid):
			return ObsidianImport{}, &InvalidError{Field: invalid.Field}
		}
		return ObsidianImport{}, unavailable(pages.ErrorText(err))
	}

	plan, err := planItems(&tree, selection)
	if err != nil {
		return ObsidianImport{}, err
	}
	if len(plan) > MaxPages {
		return ObsidianImport{}, ErrTooLarge
	}
	report := storedReport{Skipped: tree.Skipped}
	stored := storedSelection{All: selection.All, Paths: []string{}}
	if !selection.All {
		stored.Paths = selection.Paths
	}
	if destination.ParentPageID != nil {
		stored.ParentPageID = ptr(destination.ParentPageID.String())
	}
	private := int64(0)
	if space.Private {
		private = 1
	}

	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return ObsidianImport{}, err
	}
	defer tx.Rollback()
	var running int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM obsidian_imports WHERE user_id = $1 AND id <> $2 "+
		"AND status IN "+activeStatuses, userID, importID).Scan(&running); err != nil {
		return ObsidianImport{}, err
	}
	if running > 0 {
		return ObsidianImport{}, ErrInProgress
	}
	result, err := tx.ExecContext(ctx, "UPDATE obsidian_imports SET status = 'queued', selection_json = $1, "+
		"target_teamspace_id = $2, target_private = $3, target_parent_page_id = $4, total = $5, done = 0, "+
		"failed = 0, report_json = $6, updated_at = $7, started_at = $7 "+
		"WHERE id = $8 AND status = 'ready' AND archive_location IS NOT NULL",
		marshal(stored), space.TeamspaceID(), private, destination.ParentPageID, int64(len(plan)), marshal(report),
		now, importID)
	if err != nil {
		return ObsidianImport{}, err
	}
	if updated, err := result.RowsAffected(); err != nil || updated != 1 {
		if err == nil {
			err = ErrStateConflict
		}
		return ObsidianImport{}, err
	}
	// One INSERT per item: at most 5,000 short rows in this transaction.
	for position, item := range plan {
		if _, err := tx.ExecContext(ctx, "INSERT INTO obsidian_import_items (import_id, path, kind, note_path, "+
			"parent_path, position, title) VALUES ($1, $2, $3, $4, $5, $6, $7)",
			importID, item.path, string(item.kind), item.notePath, item.parentPath, int64(position),
			notion.Clamp(item.title, maxTitleChars, maxTitleBytes)); err != nil {
			return ObsidianImport{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return ObsidianImport{}, err
	}
	if err := s.enqueue(ctx, ImportJobKind(), importID, workspaceID); err != nil {
		if err := s.finish(ctx, importID, "failed", ptr("The import could not be queued.")); err != nil {
			return ObsidianImport{}, err
		}
		return ObsidianImport{}, err
	}
	return s.Get(ctx, workspaceID, userID, importID, false)
}

// Cancel cancels an open import and deletes its archive. A running job stops before its next page.
func (s *ObsidianImportService) Cancel(ctx context.Context, workspaceID, userID, importID id.ID) (ObsidianImport,
	error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return ObsidianImport{}, err
	}
	updated, err := s.exec(ctx, "UPDATE obsidian_imports SET status = 'cancelled', updated_at = $1 "+
		"WHERE id = $2 AND workspace_id = $3 AND user_id = $4 AND status IN "+openStatuses,
		timestamp.Now(), importID, workspaceID, userID)
	if err != nil {
		return ObsidianImport{}, err
	}
	if updated == 0 {
		if _, err := s.loadView(ctx, workspaceID, userID, importID, false); err != nil {
			return ObsidianImport{}, err
		}
		return ObsidianImport{}, ErrStateConflict
	}
	// A running job trashes its unfilled pages itself once it sees the cancellation (the page it is filling right
	// now must not be trashed under it). Otherwise clean up now.
	running, err := s.isRunning(ctx, importID)
	if err != nil {
		return ObsidianImport{}, err
	}
	if !running {
		if _, err := s.trashUnfilledPages(ctx, importID); err != nil {
			return ObsidianImport{}, err
		}
	}
	if err := s.releaseFinalArchives(ctx); err != nil {
		return ObsidianImport{}, err
	}
	return s.loadView(ctx, workspaceID, userID, importID, false)
}

// releaseFinalArchives deletes the archives of imports in a final state. A deletion that fails is retried by the
// next call (the hourly cleanup at the latest).
func (s *ObsidianImportService) releaseFinalArchives(ctx context.Context) error {
	type stored struct{ id, workspace, location string }
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT id, workspace_id, archive_location FROM obsidian_imports "+
		"WHERE status IN "+finalStatuses+" AND archive_location IS NOT NULL LIMIT 100")
	if err != nil {
		return err
	}
	var archives []stored
	for rows.Next() {
		var row stored
		if err := rows.Scan(&row.id, &row.workspace, &row.location); err != nil {
			rows.Close()
			return err
		}
		archives = append(archives, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, row := range archives {
		importID, err1 := id.Parse(row.id)
		workspaceID, err2 := id.Parse(row.workspace)
		location, ok := ParseLocation(row.location)
		if err1 != nil || err2 != nil || !ok {
			continue
		}
		if err := s.archives.Delete(ctx, workspaceID, importID, location); err != nil {
			slog.Warn("Obsidian import archive could not be deleted", "import_id", importID.String(),
				"error", err.Error())
			continue
		}
		if _, err := s.db.Pool().ExecContext(ctx, "UPDATE obsidian_imports SET archive_location = NULL "+
			"WHERE id = $1", row.id); err != nil {
			return err
		}
	}
	return nil
}

func (s *ObsidianImportService) exec(ctx context.Context, query string, args ...any) (int64, error) {
	result, err := s.db.Pool().ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// queryStrings is the first column of every row as text.
func queryStrings(ctx context.Context, q db.Querier, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// importIDOfJob is the import id in a job's payload, per backend.
func (s *ObsidianImportService) importIDOfJob() string {
	if s.db.Backend() == db.Postgres {
		return "(jobs.payload_json::jsonb ->> 'import_id')"
	}
	return "json_extract(jobs.payload_json, '$.import_id')"
}

// isRunning is whether the obsidian.import job of the import runs now, on any server.
func (s *ObsidianImportService) isRunning(ctx context.Context, importID id.ID) (bool, error) {
	var running db.Flag
	err := s.db.Pool().QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM jobs WHERE jobs.kind = '"+ImportJob+"' "+
		"AND jobs.state = 'running' AND "+s.importIDOfJob()+" = $1)", importID).Scan(&running)
	return bool(running), err
}

// finish moves an open import to a final state; releaseFinalArchives deletes its archive.
func (s *ObsidianImportService) finish(ctx context.Context, importID id.ID, status string, message *string) error {
	if message != nil {
		message = ptr(notion.Clamp(*message, 500, 2_000))
	}
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE obsidian_imports SET status = $1, error = $2, updated_at = $3 "+
		"WHERE id = $4 AND status IN "+openStatuses, status, message, timestamp.Now(), importID)
	return err
}

func (s *ObsidianImportService) enqueue(ctx context.Context, kind jobs.JobKind, importID, workspaceID id.ID) error {
	payload, err := jsonx.Marshal(map[string]string{"import_id": importID.String()})
	if err != nil {
		return err
	}
	job := jobs.NewJob(kind, payload, timestamp.Now()).WithWorkspace(workspaceID.String())
	if _, err := s.jobs.Enqueue(ctx, job); err != nil {
		return unavailable(err.Error())
	}
	return nil
}

func (s *ObsidianImportService) requireMember(ctx context.Context, workspaceID, userID id.ID) error {
	actor, err := access.Actor(ctx, s.db.Pool(), workspaceID, userID)
	if err != nil {
		return err
	}
	if actor == nil {
		return ErrNotFound
	}
	return nil
}

func (s *ObsidianImportService) hasActiveImport(ctx context.Context, userID id.ID) (bool, error) {
	var count int64
	err := s.db.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM obsidian_imports WHERE user_id = $1 "+
		"AND status IN "+activeStatuses, userID).Scan(&count)
	return count > 0, err
}

func (s *ObsidianImportService) loadView(ctx context.Context, workspaceID, userID, importID id.ID,
	withTree bool) (ObsidianImport, error) {
	// tree_json is only read withTree (CASE WHEN $1 THEN tree_json END).
	treeColumn := "NULL"
	if withTree {
		treeColumn = "tree_json"
	}
	var (
		view                                         ObsidianImport
		status                                       string
		treeJSON, selectionJSON, reportJSON          *string
		teamspaceRaw, parentRaw                      *string
		archiveBytes, total, done, failed, createdAt int64
		updated                                      int64
		private                                      db.Flag
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT id, workspace_id, status, file_name, archive_bytes, "+
		treeColumn+" AS tree_json, selection_json, target_teamspace_id, target_private, target_parent_page_id, "+
		"total, done, failed, report_json, error, created_at, updated_at FROM obsidian_imports "+
		"WHERE id = $1 AND workspace_id = $2 AND user_id = $3", importID, workspaceID, userID).
		Scan(&view.ID, &view.WorkspaceID, &status, &view.FileName, &archiveBytes, &treeJSON, &selectionJSON,
			&teamspaceRaw, &private, &parentRaw, &total, &done, &failed, &reportJSON, &view.Error, &createdAt,
			&updated)
	if errors.Is(err, sql.ErrNoRows) {
		return ObsidianImport{}, ErrNotFound
	}
	if err != nil {
		return ObsidianImport{}, err
	}
	if view.Status, err = parseStatus(status); err != nil {
		return ObsidianImport{}, err
	}
	if treeJSON != nil {
		var tree ObsidianImportTree
		if err := json.Unmarshal([]byte(*treeJSON), &tree); err != nil {
			return ObsidianImport{}, unavailable("invalid stored tree")
		}
		view.Tree = &tree
	}
	if started := selectionJSON != nil; started {
		destination := ObsidianImportDestination{Private: bool(private)}
		for _, field := range []struct {
			raw *string
			dst **id.ID
		}{{teamspaceRaw, &destination.TeamspaceID}, {parentRaw, &destination.ParentPageID}} {
			if field.raw == nil {
				continue
			}
			parsed, err := id.Parse(*field.raw)
			if err != nil {
				return ObsidianImport{}, unavailable("invalid stored import")
			}
			*field.dst = &parsed
		}
		view.Destination = &destination

		stored := decodeReport(reportJSON)
		report := ObsidianImportReport{FilesImported: stored.FilesImported, MissingFiles: stored.MissingFiles,
			UnresolvedLinks: stored.UnresolvedLinks, TruncatedBlocks: stored.TruncatedBlocks,
			SkippedFiles: stored.Skipped, Failures: []ObsidianImportFailure{}}
		rows, err := s.db.Pool().QueryContext(ctx, "SELECT path, title, error FROM obsidian_import_items "+
			"WHERE import_id = $1 AND status = 'failed' ORDER BY position LIMIT $2", importID,
			int64(maxFailuresListed))
		if err != nil {
			return ObsidianImport{}, err
		}
		for rows.Next() {
			var (
				failure ObsidianImportFailure
				message *string
			)
			if err := rows.Scan(&failure.Path, &failure.Title, &message); err != nil {
				rows.Close()
				return ObsidianImport{}, err
			}
			if message != nil {
				failure.Error = *message
			}
			report.Failures = append(report.Failures, failure)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return ObsidianImport{}, err
		}
		var trashed int64
		if err := s.db.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM obsidian_import_items AS items "+
			"JOIN pages ON pages.id = items.page_id WHERE items.import_id = $1 AND items.status = 'created' "+
			"AND pages.deleted_at IS NOT NULL", importID).Scan(&trashed); err != nil {
			return ObsidianImport{}, err
		}
		if trashed >= 0 && trashed <= 1<<32-1 {
			report.UnfilledPagesTrashed = uint32(trashed)
		}
		view.Report = &report
	}
	roots, err := queryStrings(ctx, s.db.Pool(), "SELECT items.page_id FROM obsidian_import_items AS items "+
		"JOIN pages ON pages.id = items.page_id "+
		"WHERE items.import_id = $1 AND items.parent_path IS NULL "+
		"AND items.status IN ('created', 'done') AND pages.workspace_id = $2 "+
		"AND pages.deleted_at IS NULL AND (pages.teamspace_id IS NOT NULL OR pages.owner_id = $3) "+
		"ORDER BY items.position", importID, workspaceID, userID)
	if err != nil {
		return ObsidianImport{}, err
	}
	view.RootPageIDs = make([]id.ID, 0, len(roots))
	for _, raw := range roots {
		pageID, err := id.Parse(raw)
		if err != nil {
			return ObsidianImport{}, unavailable("invalid stored import")
		}
		view.RootPageIDs = append(view.RootPageIDs, pageID)
	}
	count := func(value int64) uint64 { return uint64(max(value, 0)) }
	view.ArchiveBytes = count(archiveBytes)
	view.Progress = ObsidianImportProgress{Total: count(total), Done: count(done), Failed: count(failed)}
	view.CreatedAt = timestamp.FromMillis(createdAt)
	view.UpdatedAt = timestamp.FromMillis(updated)
	return view, nil
}

// isZip is whether a file starts like a zip archive with entries (a local file header).
func isZip(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	magic := make([]byte, 4)
	_, err = io.ReadFull(file, magic)
	return err == nil && string(magic) == "PK\x03\x04"
}

// plannedItem is one obsidian_import_items row to insert.
type plannedItem struct {
	path       string
	kind       ObsidianImportNodeKind
	notePath   *string
	parentPath *string
	title      string
}

// planItems is the selected nodes (a selected folder brings everything in it) in tree order. A node whose parent
// is not selected becomes a top-level page of the import.
func planItems(tree *ObsidianImportTree, selection ImportSelection) ([]plannedItem, error) {
	known := make(map[string]bool, len(tree.Nodes))
	for _, node := range tree.Nodes {
		known[node.Path] = true
	}
	selected := map[string]bool{}
	if selection.All {
		for _, node := range tree.Nodes {
			selected[node.Path] = true
		}
	} else {
		if len(selection.Paths) == 0 {
			return nil, &InvalidError{Field: "selection"}
		}
		for _, path := range selection.Paths {
			if !known[path] {
				return nil, &InvalidError{Field: "selection"}
			}
			selected[path] = true
		}
		// Tree order puts parents first, so one pass adds every descendant.
		for _, node := range tree.Nodes {
			if node.ParentPath != nil && selected[*node.ParentPath] {
				selected[node.Path] = true
			}
		}
	}
	var plan []plannedItem
	for _, node := range tree.Nodes {
		if !selected[node.Path] {
			continue
		}
		var parent *string
		if node.ParentPath != nil && selected[*node.ParentPath] {
			parent = node.ParentPath
		}
		plan = append(plan, plannedItem{path: node.Path, kind: node.Kind, notePath: node.NotePath,
			parentPath: parent, title: node.Title})
	}
	return plan, nil
}
