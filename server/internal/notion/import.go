package notion

// A member pastes a Notion token, a notion.scan job lists what the token can see as a page tree,
// the member picks everything or some pages plus a destination, and a notion.import job creates the Orbit pages.
//
// State machine (notion_imports.status): scanning → ready → queued → importing → completed; any active state can
// become failed or cancelled, and a ready import that is not started within 24 hours becomes expired. The token is
// stored only as ciphertext under the app key and is wiped (NULL) in every final state (a CHECK constraint
// enforces it).
//
// Jobs carry only the import id. Progress lives in notion_import_items, so a restarted job continues where it
// stopped: pass 1 creates every page (parents first, each with an id recorded before the page exists; a database
// with the schema, views and rows of its Notion data source, fetched before any write), pass 2 fetches each page's
// blocks, downloads its Notion-hosted files as page files, converts the blocks with links rewritten to the new
// pages, and saves content, cover and child order. A page that fails is recorded and the import continues; a
// revoked token fails the import. When an import fails or is cancelled, the pages pass 1 created but pass 2 never
// filled are moved to the trash (audited as page.deleted); filled pages stay.
//
// The API methods (this file) take the request's context. The job methods (import_jobs.go, import_items.go) write
// to the database with a context without the job's cancellation: the queries are not cancelled by the job's
// token; the job's ctx stops the Notion requests and tells shutdown apart.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// MaxPages is the most pages one import lists and imports.
	MaxPages = 5_000
	// ReadyTTL: a scanned import waits this long for "start" before its token is deleted.
	ReadyTTL = 24 * time.Hour
	// stalledAfter: an active import that made no progress for this long is failed by the cleanup.
	stalledAfter       = 24 * time.Hour
	maxTokenChars      = 1_024
	maxIconChars       = 64
	maxCoverURLChars   = 2_048
	maxFailuresListed  = 200
	maxListedImports   = 20
	activeStatuses     = "('scanning', 'queued', 'importing')"
	openStatuses       = "('scanning', 'ready', 'queued', 'importing')"
	repeatedErrorsText = "The import stopped after repeated errors."
)

// NotionImportSettings are the service settings.
type NotionImportSettings struct {
	// Client is the Notion client settings for scan and import jobs (API origin, request rate).
	Client NotionClientConfig
	// AppKey is the server app key; without it no import can store its token.
	AppKey *[32]byte
	// MaxFileBytes is the largest file the import downloads (the upload limit).
	MaxFileBytes uint64
}

// NotionImportService is the Notion import: the API methods and the two jobs.
type NotionImportService struct {
	db        *db.Database
	pages     *pages.Store
	databases *databases.Store
	files     *pagefiles.Store
	jobs      *jobs.JobStore
	settings  NotionImportSettings
}

func NewNotionImportService(database *db.Database, files *pagefiles.Store,
	settings NotionImportSettings) *NotionImportService {
	return &NotionImportService{db: database, pages: pages.NewStore(database), databases: databases.NewStore(database),
		files: files, jobs: jobs.NewJobStore(database), settings: settings}
}

// Errors of the import API (ImportError). Any other error is Unavailable (a 500).
var (
	ErrNotFound          = errors.New("import not found")
	ErrAppKeyMissing     = errors.New("the app key is not configured")
	ErrTokenInvalid      = errors.New("the Notion token is invalid")
	ErrNotionUnavailable = errors.New("Notion is unavailable")
	ErrInProgress        = errors.New("another import is in progress")
	ErrStateConflict     = errors.New("the import is not in a state that allows this")
	ErrTooLarge          = errors.New("the selection has more than 5000 pages")
	ErrPageNotFound      = errors.New("destination page not found")
	ErrTeamspaceNotFound = errors.New("destination teamspace not found")
)

// InvalidError is ImportError::Invalid.
type InvalidError struct{ Field string }

func (e *InvalidError) Error() string { return "invalid input: " + e.Field }

func unavailable(message string) error {
	return errors.New("import storage is unavailable: " + message)
}

// NotionImportStatus is notion_imports.status.
type NotionImportStatus string

const (
	// StatusScanning: the scan job is listing what the token can see.
	StatusScanning NotionImportStatus = "scanning"
	// StatusReady: the tree is ready; waiting for start (the token is deleted after 24 hours).
	StatusReady NotionImportStatus = "ready"
	// StatusQueued: started; waiting for a job slot.
	StatusQueued    NotionImportStatus = "queued"
	StatusImporting NotionImportStatus = "importing"
	StatusCompleted NotionImportStatus = "completed"
	StatusFailed    NotionImportStatus = "failed"
	StatusCancelled NotionImportStatus = "cancelled"
	// StatusExpired: not started within 24 hours; the token was deleted.
	StatusExpired NotionImportStatus = "expired"
)

func parseStatus(value string) (NotionImportStatus, error) {
	switch status := NotionImportStatus(value); status {
	case StatusScanning, StatusReady, StatusQueued, StatusImporting, StatusCompleted, StatusFailed, StatusCancelled,
		StatusExpired:
		return status, nil
	}
	return "", unavailable("unknown import status")
}

type NotionImportProgress struct {
	// Total is the pages to import (pages, databases and database rows).
	Total  uint64 `json:"total"`
	Done   uint64 `json:"done"`
	Failed uint64 `json:"failed"`
}

// NotionImportDestination is where the import puts its root pages.
type NotionImportDestination struct {
	// TeamspaceID is nil for the importer's private space.
	TeamspaceID *id.ID `json:"teamspace_id"`
	Private     bool   `json:"private"`
	// ParentPageID is the page the imported root pages go under, if any.
	ParentPageID *id.ID `json:"parent_page_id"`
}

// NotionImportFailure is a page the import could not create or fill.
type NotionImportFailure struct {
	NotionID string `json:"notion_id"`
	Title    string `json:"title"`
	Error    string `json:"error"`
}

// NotionImportReport is what the conversion could not carry over, summed over all imported pages.
type NotionImportReport struct {
	// Skipped counts blocks dropped, by Notion type.
	Skipped map[string]uint32 `json:"skipped"`
	// Lossy counts blocks converted with information loss, by kind.
	Lossy map[string]uint32 `json:"lossy"`
	// UnresolvedPageLinks counts links to Notion pages that were not part of the import.
	UnresolvedPageLinks uint32 `json:"unresolved_page_links"`
	// MissingFiles counts Notion-hosted files that could not be downloaded.
	MissingFiles uint32 `json:"missing_files"`
	// TruncatedBlocks counts top-level blocks cut from pages larger than the page size limit.
	TruncatedBlocks uint32 `json:"truncated_blocks"`
	// FilesImported counts files downloaded and attached to the new pages.
	FilesImported uint32 `json:"files_imported"`
	// PreviouslyImported counts selected pages this member imported before (the import creates new copies).
	PreviouslyImported uint32 `json:"previously_imported"`
	// DatabasesImported counts Notion data sources imported as Orbit databases.
	DatabasesImported uint32 `json:"databases_imported"`
	// RowsTruncated counts database rows not imported because their database holds the most rows allowed.
	RowsTruncated uint32 `json:"rows_truncated"`
	// UnfilledPagesTrashed counts pages the import created but never filled because it failed or was cancelled;
	// they were moved to the trash (a restored page no longer counts).
	UnfilledPagesTrashed uint32 `json:"unfilled_pages_trashed"`
	// Failures are the first 200 failed pages.
	Failures []NotionImportFailure `json:"failures"`
}

// NotionImport is a Notion import. It never contains the token.
type NotionImport struct {
	ID          id.ID              `json:"id"`
	WorkspaceID id.ID              `json:"workspace_id"`
	Status      NotionImportStatus `json:"status"`
	// NotionWorkspaceName is the Notion workspace name (connection tokens) or the token owner's name (personal
	// access tokens).
	NotionWorkspaceName *string              `json:"notion_workspace_name"`
	Progress            NotionImportProgress `json:"progress"`
	// Error says why the import failed or expired.
	Error *string `json:"error"`
	// Destination is set once the import was started.
	Destination *NotionImportDestination `json:"destination"`
	// Tree is the scan result, once ready; only in GET …/imports/notion/{id}?include=tree.
	Tree *NotionImportTree `json:"tree"`
	// Report is the conversion summary, once the import started.
	Report *NotionImportReport `json:"report"`
	// RootPageIDs are the imported top-level pages that still exist, in order.
	RootPageIDs []id.ID          `json:"root_page_ids"`
	CreatedAt   timestamp.Millis `json:"created_at"`
	UpdatedAt   timestamp.Millis `json:"updated_at"`
}

// ImportSelection is which pages to import: All, or NotionIDs and all their descendants.
type ImportSelection struct {
	All       bool
	NotionIDs []string
}

// ImportDestination is the requested destination; with a parent page the pages join the parent's space.
type ImportDestination struct {
	TeamspaceID  *id.ID
	Private      *bool
	ParentPageID *id.ID
}

// storedReport is report_json: the ConvertReport flattened, then the import's own counters.
type storedReport struct {
	ConvertReport
	FilesImported      uint32 `json:"files_imported"`
	PreviouslyImported uint32 `json:"previously_imported"`
	DatabasesImported  uint32 `json:"databases_imported"`
	RowsTruncated      uint32 `json:"rows_truncated"`
}

func newStoredReport() storedReport { return storedReport{ConvertReport: NewConvertReport()} }

// UnmarshalJSON decodes as a flattened struct: the ConvertReport fields are required, the counters default to 0.
func (r *storedReport) UnmarshalJSON(data []byte) error {
	var convert ConvertReport
	if err := convert.UnmarshalJSON(data); err != nil {
		return err
	}
	var counters struct {
		FilesImported      uint32 `json:"files_imported"`
		PreviouslyImported uint32 `json:"previously_imported"`
		DatabasesImported  uint32 `json:"databases_imported"`
		RowsTruncated      uint32 `json:"rows_truncated"`
	}
	if err := json.Unmarshal(data, &counters); err != nil {
		return err
	}
	*r = storedReport{ConvertReport: convert, FilesImported: counters.FilesImported,
		PreviouslyImported: counters.PreviouslyImported, DatabasesImported: counters.DatabasesImported,
		RowsTruncated: counters.RowsTruncated}
	return nil
}

// decodeReport is report_json parsed, or the default when it is missing or invalid (.ok().unwrap_or_default()).
func decodeReport(text *string) storedReport {
	report := newStoredReport()
	if text == nil || json.Unmarshal([]byte(*text), &report) != nil {
		return newStoredReport()
	}
	return report
}

// storedSelection is selection_json.
type storedSelection struct {
	All          bool     `json:"all"`
	NotionIDs    []string `json:"notion_ids"`
	ParentPageID *string  `json:"parent_page_id"`
}

// marshal is the JSON text of v, or "" when encoding fails.
func marshal(v any) string {
	encoded, err := jsonx.Marshal(v)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func ptr[T any](v T) *T { return &v }

// Create validates token with Notion (GET /v1/users/me), stores it encrypted and queues the scan. A member has at
// most one active import; their unstarted scans in this workspace are cancelled (their tokens deleted).
func (s *NotionImportService) Create(ctx context.Context, workspaceID, userID id.ID, token string) (NotionImport, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return NotionImport{}, err
	}
	key := s.settings.AppKey
	if key == nil {
		return NotionImport{}, ErrAppKeyMissing
	}
	token = strings.TrimFunc(token, unicode.IsSpace)
	if token == "" || len([]rune(token)) > maxTokenChars || !asciiGraphic(token) {
		return NotionImport{}, ErrTokenInvalid
	}
	now := timestamp.Now()
	if _, err := s.ExpireStale(ctx, now); err != nil {
		return NotionImport{}, err
	}
	if active, err := s.hasActiveImport(ctx, userID); err != nil || active {
		if err == nil {
			err = ErrInProgress
		}
		return NotionImport{}, err
	}
	validation := s.settings.Client
	validation.MaxAttempts = 2
	validation.RequestTimeout = 20 * time.Second
	validation.MaxRetryAfter = 5 * time.Second
	client, err := NewNotionClient(token, validation)
	if err != nil {
		return NotionImport{}, ErrTokenInvalid
	}
	var name *string
	me, err := client.Me(ctx)
	switch {
	case err == nil:
		if workspace, ok := me.WorkspaceName(); ok {
			name = &workspace
		} else if me.Name != nil && strings.TrimFunc(*me.Name, unicode.IsSpace) != "" {
			name = me.Name
		}
		if name != nil {
			name = ptr(Clamp(*name, 200, 800))
		}
	// A connection without the "read user information" capability.
	case IsKind(err, KindRestrictedResource):
	case IsKind(err, KindUnauthorized, KindConfig):
		return NotionImport{}, ErrTokenInvalid
	default:
		slog.Warn("Notion token validation failed", "error", err)
		return NotionImport{}, ErrNotionUnavailable
	}
	ciphertext, err := secretbox.EncryptSecret(key, token)
	if err != nil {
		return NotionImport{}, unavailable("token encryption failed")
	}

	importID := id.New()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return NotionImport{}, err
	}
	defer tx.Rollback()
	var running int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM notion_imports WHERE user_id = $1 AND status IN "+
		activeStatuses, userID).Scan(&running); err != nil {
		return NotionImport{}, err
	}
	if running > 0 {
		return NotionImport{}, ErrInProgress
	}
	if _, err := tx.ExecContext(ctx, "UPDATE notion_imports SET status = 'cancelled', token_ciphertext = NULL, "+
		"updated_at = $1 WHERE user_id = $2 AND workspace_id = $3 AND status = 'ready'",
		now, userID, workspaceID); err != nil {
		return NotionImport{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO notion_imports (id, workspace_id, user_id, status, "+
		"token_ciphertext, notion_workspace_name, created_at, updated_at) "+
		"VALUES ($1, $2, $3, 'scanning', $4, $5, $6, $7)",
		importID, workspaceID, userID, ciphertext, name, now, now); err != nil {
		return NotionImport{}, err
	}
	if err := tx.Commit(); err != nil {
		return NotionImport{}, err
	}
	if err := s.enqueue(ctx, ScanJobKind(), importID, workspaceID); err != nil {
		if err := s.finish(ctx, importID, "failed", ptr("The scan could not be queued.")); err != nil {
			return NotionImport{}, err
		}
		return NotionImport{}, err
	}
	return s.Get(ctx, workspaceID, userID, importID, false)
}

// asciiGraphic is char::is_ascii_graphic for every character.
func asciiGraphic(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

// List is the member's recent imports in this workspace, newest first (no trees).
func (s *NotionImportService) List(ctx context.Context, workspaceID, userID id.ID) ([]NotionImport, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return nil, err
	}
	if _, err := s.ExpireStale(ctx, timestamp.Now()); err != nil {
		return nil, err
	}
	ids, err := queryStrings(ctx, s.db.Pool(), "SELECT id FROM notion_imports WHERE workspace_id = $1 "+
		"AND user_id = $2 ORDER BY created_at DESC, id DESC LIMIT $3", workspaceID, userID, maxListedImports)
	if err != nil {
		return nil, err
	}
	imports := make([]NotionImport, 0, len(ids))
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
func (s *NotionImportService) Get(ctx context.Context, workspaceID, userID, importID id.ID,
	withTree bool) (NotionImport, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return NotionImport{}, err
	}
	if _, err := s.ExpireStale(ctx, timestamp.Now()); err != nil {
		return NotionImport{}, err
	}
	return s.loadView(ctx, workspaceID, userID, importID, withTree)
}

// Start plans the import of selection into destination and queues the import job.
func (s *NotionImportService) Start(ctx context.Context, workspaceID, userID, importID id.ID,
	selection ImportSelection, destination ImportDestination) (NotionImport, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return NotionImport{}, err
	}
	if _, err := s.ExpireStale(ctx, timestamp.Now()); err != nil {
		return NotionImport{}, err
	}
	var (
		status   string
		treeJSON *string
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT status, tree_json FROM notion_imports WHERE id = $1 "+
		"AND workspace_id = $2 AND user_id = $3", importID, workspaceID, userID).Scan(&status, &treeJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return NotionImport{}, ErrNotFound
	}
	if err != nil {
		return NotionImport{}, err
	}
	if status != string(StatusReady) {
		return NotionImport{}, ErrStateConflict
	}
	var tree NotionImportTree
	if treeJSON == nil || json.Unmarshal([]byte(*treeJSON), &tree) != nil {
		return NotionImport{}, unavailable("invalid stored tree")
	}

	space, err := s.pages.ResolveDestination(ctx, workspaceID, userID, destination.ParentPageID,
		pages.SpaceRequest{TeamspaceID: destination.TeamspaceID, Private: destination.Private})
	if err != nil {
		var invalid *pages.InvalidError
		switch {
		case pages.IsNotFound(err) && destination.ParentPageID != nil:
			return NotionImport{}, ErrPageNotFound
		case pages.IsNotFound(err):
			return NotionImport{}, ErrNotFound
		case errors.Is(err, pages.ErrTeamspaceNotFound):
			return NotionImport{}, ErrTeamspaceNotFound
		case errors.As(err, &invalid):
			return NotionImport{}, &InvalidError{Field: invalid.Field}
		}
		return NotionImport{}, unavailable(pages.ErrorText(err))
	}

	plan, err := planItems(&tree, selection)
	if err != nil {
		return NotionImport{}, err
	}
	if len(plan) > MaxPages {
		return NotionImport{}, ErrTooLarge
	}
	previous, err := queryStrings(ctx, s.db.Pool(), "SELECT DISTINCT items.notion_id FROM notion_import_items "+
		"AS items JOIN notion_imports ON notion_imports.id = items.import_id "+
		"WHERE notion_imports.workspace_id = $1 AND notion_imports.user_id = $2 "+
		"AND notion_imports.id <> $3 AND items.status = 'done'", workspaceID, userID, importID)
	if err != nil {
		return NotionImport{}, err
	}
	previously := make(map[string]bool, len(previous))
	for _, notionID := range previous {
		previously[notionID] = true
	}
	report := newStoredReport()
	for _, item := range plan {
		if previously[item.notionID] {
			report.PreviouslyImported++
		}
	}
	stored := storedSelection{All: selection.All, NotionIDs: []string{}}
	if !selection.All {
		stored.NotionIDs = selection.NotionIDs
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
		return NotionImport{}, err
	}
	defer tx.Rollback()
	var running int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM notion_imports WHERE user_id = $1 AND id <> $2 "+
		"AND status IN "+activeStatuses, userID, importID).Scan(&running); err != nil {
		return NotionImport{}, err
	}
	if running > 0 {
		return NotionImport{}, ErrInProgress
	}
	result, err := tx.ExecContext(ctx, "UPDATE notion_imports SET status = 'queued', selection_json = $1, "+
		"target_teamspace_id = $2, target_private = $3, target_parent_page_id = $4, total = $5, done = 0, "+
		"failed = 0, report_json = $6, updated_at = $7, started_at = $7 "+
		"WHERE id = $8 AND status = 'ready' AND token_ciphertext IS NOT NULL",
		marshal(stored), space.TeamspaceID(), private, destination.ParentPageID, int64(len(plan)), marshal(report),
		now, importID)
	if err != nil {
		return NotionImport{}, err
	}
	if updated, err := result.RowsAffected(); err != nil || updated != 1 {
		if err == nil {
			err = ErrStateConflict
		}
		return NotionImport{}, err
	}
	for position, item := range plan {
		if _, err := tx.ExecContext(ctx, "INSERT INTO notion_import_items (import_id, notion_id, kind, "+
			"parent_notion_id, position, title, icon) VALUES ($1, $2, $3, $4, $5, $6, $7)",
			importID, item.notionID, item.kind, item.parentNotionID, int64(position), item.title,
			item.icon); err != nil {
			return NotionImport{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return NotionImport{}, err
	}
	if err := s.enqueue(ctx, ImportJobKind(), importID, workspaceID); err != nil {
		if err := s.finish(ctx, importID, "failed", ptr("The import could not be queued.")); err != nil {
			return NotionImport{}, err
		}
		return NotionImport{}, err
	}
	return s.Get(ctx, workspaceID, userID, importID, false)
}

// Cancel cancels an open import and deletes its token. A running job stops before its next page.
func (s *NotionImportService) Cancel(ctx context.Context, workspaceID, userID, importID id.ID) (NotionImport, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return NotionImport{}, err
	}
	updated, err := s.exec(ctx, "UPDATE notion_imports SET status = 'cancelled', token_ciphertext = NULL, "+
		"updated_at = $1 WHERE id = $2 AND workspace_id = $3 AND user_id = $4 AND status IN "+openStatuses,
		timestamp.Now(), importID, workspaceID, userID)
	if err != nil {
		return NotionImport{}, err
	}
	if updated == 0 {
		if _, err := s.loadView(ctx, workspaceID, userID, importID, false); err != nil {
			return NotionImport{}, err
		}
		return NotionImport{}, ErrStateConflict
	}
	// A running job trashes its unfilled pages itself once it sees the cancellation (the page it is filling right
	// now must not be trashed under it). Otherwise (queued, or waiting for a retry) clean up now.
	running, err := s.isRunning(ctx, importID)
	if err != nil {
		return NotionImport{}, err
	}
	if !running {
		if _, err := s.trashUnfilledPages(ctx, importID); err != nil {
			return NotionImport{}, err
		}
	}
	return s.loadView(ctx, workspaceID, userID, importID, false)
}

func (s *NotionImportService) exec(ctx context.Context, query string, args ...any) (int64, error) {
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
func (s *NotionImportService) importIDOfJob() string {
	if s.db.Backend() == db.Postgres {
		return "(jobs.payload_json::jsonb ->> 'import_id')"
	}
	return "json_extract(jobs.payload_json, '$.import_id')"
}

// isRunning is whether the notion.import job of the import runs now, on any server.
func (s *NotionImportService) isRunning(ctx context.Context, importID id.ID) (bool, error) {
	var running db.Flag
	err := s.db.Pool().QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM jobs WHERE jobs.kind = '"+ImportJob+"' "+
		"AND jobs.state = 'running' AND "+s.importIDOfJob()+" = $1)", importID).Scan(&running)
	return bool(running), err
}

// finish moves an open import to a final state and deletes its token.
func (s *NotionImportService) finish(ctx context.Context, importID id.ID, status string, message *string) error {
	if message != nil {
		message = ptr(Clamp(*message, 500, 2_000))
	}
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE notion_imports SET status = $1, token_ciphertext = NULL, "+
		"error = $2, updated_at = $3 WHERE id = $4 AND status IN "+openStatuses,
		status, message, timestamp.Now(), importID)
	return err
}

// clientFor is client_for: the client of the stored token, or nil and why not.
func (s *NotionImportService) clientFor(ciphertext []byte) (*NotionClient, string) {
	if s.settings.AppKey == nil {
		return nil, "The server app key is not configured."
	}
	if ciphertext == nil {
		return nil, "The Notion token was deleted."
	}
	token, err := secretbox.DecryptSecret(s.settings.AppKey, ciphertext)
	if err != nil {
		return nil, "The Notion token could not be decrypted."
	}
	client, err := NewNotionClient(token, s.settings.Client)
	if err != nil {
		return nil, "The Notion token is invalid."
	}
	return client, ""
}

func (s *NotionImportService) enqueue(ctx context.Context, kind jobs.JobKind, importID, workspaceID id.ID) error {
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

func (s *NotionImportService) requireMember(ctx context.Context, workspaceID, userID id.ID) error {
	actor, err := access.Actor(ctx, s.db.Pool(), workspaceID, userID)
	if err != nil {
		return err
	}
	if actor == nil {
		return ErrNotFound
	}
	return nil
}

func (s *NotionImportService) hasActiveImport(ctx context.Context, userID id.ID) (bool, error) {
	var count int64
	err := s.db.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM notion_imports WHERE user_id = $1 "+
		"AND id IS DISTINCT FROM $2 AND status IN "+activeStatuses, userID, nil).Scan(&count)
	return count > 0, err
}

func (s *NotionImportService) loadView(ctx context.Context, workspaceID, userID, importID id.ID,
	withTree bool) (NotionImport, error) {
	// tree_json is only read withTree.
	treeColumn := "NULL"
	if withTree {
		treeColumn = "tree_json"
	}
	var (
		view                                    NotionImport
		status                                  string
		treeJSON, selectionJSON, reportJSON     *string
		teamspaceRaw, parentRaw                 *string
		total, done, failed, createdAt, updated int64
		private                                 db.Flag
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT id, workspace_id, status, notion_workspace_name, "+
		treeColumn+" AS tree_json, selection_json, target_teamspace_id, target_private, target_parent_page_id, "+
		"total, done, failed, report_json, error, created_at, updated_at FROM notion_imports "+
		"WHERE id = $1 AND workspace_id = $2 AND user_id = $3", importID, workspaceID, userID).
		Scan(&view.ID, &view.WorkspaceID, &status, &view.NotionWorkspaceName, &treeJSON, &selectionJSON,
			&teamspaceRaw, &private, &parentRaw, &total, &done, &failed, &reportJSON, &view.Error, &createdAt,
			&updated)
	if errors.Is(err, sql.ErrNoRows) {
		return NotionImport{}, ErrNotFound
	}
	if err != nil {
		return NotionImport{}, err
	}
	if view.Status, err = parseStatus(status); err != nil {
		return NotionImport{}, err
	}
	if treeJSON != nil {
		var tree NotionImportTree
		if err := json.Unmarshal([]byte(*treeJSON), &tree); err != nil {
			return NotionImport{}, unavailable("invalid stored tree")
		}
		view.Tree = &tree
	}
	if started := selectionJSON != nil; started {
		destination := NotionImportDestination{Private: bool(private)}
		for _, field := range []struct {
			raw *string
			dst **id.ID
		}{{teamspaceRaw, &destination.TeamspaceID}, {parentRaw, &destination.ParentPageID}} {
			if field.raw == nil {
				continue
			}
			parsed, err := id.Parse(*field.raw)
			if err != nil {
				return NotionImport{}, unavailable("invalid stored import")
			}
			*field.dst = &parsed
		}
		view.Destination = &destination

		stored := decodeReport(reportJSON)
		report := NotionImportReport{Skipped: stored.Skipped, Lossy: stored.Lossy,
			UnresolvedPageLinks: stored.UnresolvedPageLinks, MissingFiles: stored.MissingFiles,
			TruncatedBlocks: stored.TruncatedBlocks, FilesImported: stored.FilesImported,
			PreviouslyImported: stored.PreviouslyImported, DatabasesImported: stored.DatabasesImported,
			RowsTruncated: stored.RowsTruncated, Failures: []NotionImportFailure{}}
		rows, err := s.db.Pool().QueryContext(ctx, "SELECT notion_id, title, error FROM notion_import_items "+
			"WHERE import_id = $1 AND status = 'failed' ORDER BY position LIMIT $2", importID, maxFailuresListed)
		if err != nil {
			return NotionImport{}, err
		}
		for rows.Next() {
			var (
				failure NotionImportFailure
				message *string
			)
			if err := rows.Scan(&failure.NotionID, &failure.Title, &message); err != nil {
				rows.Close()
				return NotionImport{}, err
			}
			if message != nil {
				failure.Error = *message
			}
			report.Failures = append(report.Failures, failure)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return NotionImport{}, err
		}
		var trashed int64
		if err := s.db.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM notion_import_items AS items "+
			"JOIN pages ON pages.id = items.page_id WHERE items.import_id = $1 AND items.status = 'created' "+
			"AND pages.deleted_at IS NOT NULL", importID).Scan(&trashed); err != nil {
			return NotionImport{}, err
		}
		if trashed >= 0 && trashed <= 1<<32-1 {
			report.UnfilledPagesTrashed = uint32(trashed)
		}
		view.Report = &report
	}
	roots, err := queryStrings(ctx, s.db.Pool(), "SELECT items.page_id FROM notion_import_items AS items "+
		"JOIN pages ON pages.id = items.page_id "+
		"WHERE items.import_id = $1 AND items.parent_notion_id IS NULL "+
		"AND items.status IN ('created', 'done') AND pages.workspace_id = $2 "+
		"AND pages.deleted_at IS NULL AND (pages.teamspace_id IS NOT NULL OR pages.owner_id = $3) "+
		"ORDER BY items.position", importID, workspaceID, userID)
	if err != nil {
		return NotionImport{}, err
	}
	view.RootPageIDs = make([]id.ID, 0, len(roots))
	for _, raw := range roots {
		pageID, err := id.Parse(raw)
		if err != nil {
			return NotionImport{}, unavailable("invalid stored import")
		}
		view.RootPageIDs = append(view.RootPageIDs, pageID)
	}
	count := func(value int64) uint64 { return uint64(max(value, 0)) }
	view.Progress = NotionImportProgress{Total: count(total), Done: count(done), Failed: count(failed)}
	view.CreatedAt = timestamp.FromMillis(createdAt)
	view.UpdatedAt = timestamp.FromMillis(updated)
	return view, nil
}

// plannedItem is one notion_import_items row to insert.
type plannedItem struct {
	notionID       string
	kind           string
	parentNotionID *string
	title          string
	icon           *string
}

// planItems is the selected nodes (a selected node brings all its descendants) in tree order. A node whose parent
// is not selected becomes a root of the import.
func planItems(tree *NotionImportTree, selection ImportSelection) ([]plannedItem, error) {
	kinds := make(map[string]NotionImportNodeKind, len(tree.Nodes))
	for _, node := range tree.Nodes {
		kinds[node.NotionID] = node.Kind
	}
	selected := map[string]bool{}
	if selection.All {
		for _, node := range tree.Nodes {
			selected[node.NotionID] = true
		}
	} else {
		if len(selection.NotionIDs) == 0 {
			return nil, &InvalidError{Field: "selection"}
		}
		for _, raw := range selection.NotionIDs {
			notionID, ok := NormalizeID(raw)
			if !ok {
				return nil, &InvalidError{Field: "selection"}
			}
			if _, ok := kinds[notionID]; !ok {
				return nil, &InvalidError{Field: "selection"}
			}
			selected[notionID] = true
		}
		// Tree order puts parents first, so one pass adds every descendant.
		for _, node := range tree.Nodes {
			if node.ParentID != nil && selected[*node.ParentID] {
				selected[node.NotionID] = true
			}
		}
	}
	var plan []plannedItem
	for _, node := range tree.Nodes {
		if !selected[node.NotionID] {
			continue
		}
		var parent *string
		if node.ParentID != nil && selected[*node.ParentID] {
			parent = node.ParentID
		}
		kind := "page"
		switch {
		case node.Kind == NodeDatabase:
			kind = "database"
		case node.ParentID != nil && kinds[*node.ParentID] == NodeDatabase:
			kind = "row"
		}
		plan = append(plan, plannedItem{notionID: node.NotionID, kind: kind, parentNotionID: parent,
			title: node.Title, icon: node.Icon})
	}
	return plan, nil
}
