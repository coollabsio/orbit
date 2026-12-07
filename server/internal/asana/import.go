package asana

// A member pastes an Asana personal access token, an asana.scan job lists the workspaces and projects it
// can see, the member picks projects, and an asana.import job copies them into Orbit Tasks.
//
// State machine (asana_imports.status), as for Notion imports: scanning → ready → queued → importing → completed;
// any active state can become failed or cancelled, and a ready import that is not started within 24 hours becomes
// expired. The token is stored only as ciphertext under the app key and is wiped (NULL) in every final state (a
// CHECK constraint enforces it).
//
// Jobs carry only the import id. Progress lives in asana_import_items, so a restarted job continues where it
// stopped, and every step converges on a second run:
//   - Phase A, per selected project: create the Orbit project (its id recorded first), map the sections to
//     statuses by name, and list its tasks and subtasks as items (a task already listed under another project is
//     skipped).
//   - Phase B, per task, parents first: create the Orbit task (its id recorded first) silently, without
//     notifications.
//   - Phase C, per task: comments (skipping as many as the importer already wrote on the task), time tracking
//     entries (skipping ones already imported, by Asana gid), Asana-hosted files (skipping ones already
//     attached), and "blocked by" relations.
//
// A task that fails is recorded and the import continues; a revoked token fails the import. What was imported
// before a failure or cancellation stays. A later import of the same project reuses what a finished earlier
// import in the workspace made: its Orbit project and its tasks, while they exist.
//
// Database writes of a run use a context without the job's cancellation (the job's cancellation does not cancel
// them); the job's ctx stops the Asana requests and tells shutdown apart.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/importpeople"
	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// Job kind names.
const (
	ScanJob   = "asana.scan"
	ImportJob = "asana.import"
)

const (
	// MaxTasks is the most tasks (subtasks included) one import creates.
	MaxTasks = 10_000
	// MaxSubtaskDepth is the subtask levels below a top-level task that are imported.
	MaxSubtaskDepth = 5
	// ReadyTTL: a scanned import waits this long for "start" before its token is deleted.
	ReadyTTL = 24 * time.Hour
	// stalledAfter: an active import that made no progress for this long is failed by the cleanup.
	stalledAfter      = 24 * time.Hour
	maxTokenChars     = 1_024
	maxFailuresListed = 200
	maxListedImports  = 20
	active            = "('scanning', 'queued', 'importing')"
	open              = "('scanning', 'ready', 'queued', 'importing')"
	// itemBatch is the time tracking entries (TIME_ENTRY_BATCH), and the listed task items, per write transaction.
	itemBatch = 200
)

var tables = taskimport.Tables{Imports: "asana_imports", Items: "asana_import_items", SourceID: "asana_gid",
	ProjectKind: "project", TaskKind: "task"}

func ScanJobKind() jobs.JobKind   { return taskimport.JobKind(ScanJob) }
func ImportJobKind() jobs.JobKind { return taskimport.JobKind(ImportJob) }

// Settings is AsanaImportSettings.
type Settings struct {
	// Client is the Asana client settings for scan and import jobs (API root, request rate).
	Client ClientConfig
	// AppKey is the server app key; without it no import can store its token.
	AppKey *[32]byte
	// MaxFileBytes is the largest file the import downloads (the upload limit).
	MaxFileBytes uint64
}

// Service is AsanaImportService.
type Service struct {
	db          *db.Database
	tasks       *tasks.Store
	attachments *attachments.Store
	jobs        *jobs.JobStore
	settings    Settings
}

func NewService(database *db.Database, files *attachments.Store, jobStore *jobs.JobStore, settings Settings) *Service {
	return &Service{db: database, tasks: tasks.NewStore(database), attachments: files, jobs: jobStore,
		settings: settings}
}

// Errors of the import API (AsanaImportError). Any other error is Unavailable (a 500).
var (
	ErrNotFound         = errors.New("import not found")
	ErrAppKeyMissing    = errors.New("the app key is not configured")
	ErrTokenInvalid     = errors.New("the Asana token is invalid")
	ErrAsanaUnavailable = errors.New("Asana is unavailable")
	ErrInProgress       = errors.New("another import is in progress")
	ErrStateConflict    = errors.New("the import is not in a state that allows this")
)

// InvalidError is AsanaImportError::Invalid.
type InvalidError struct{ Field string }

func (e *InvalidError) Error() string { return "invalid input: " + e.Field }

func unavailable(message string) error {
	return errors.New("import storage is unavailable: " + message)
}

// Status is asana_imports.status.
type Status string

const (
	// StatusScanning: the scan job is listing workspaces and projects.
	StatusScanning Status = "scanning"
	// StatusReady: the tree is ready; waiting for start (the token is deleted after 24 hours).
	StatusReady Status = "ready"
	// StatusQueued: started; waiting for a job slot.
	StatusQueued    Status = "queued"
	StatusImporting Status = "importing"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
	StatusCancelled Status = "cancelled"
	// StatusExpired: not started within 24 hours; the token was deleted.
	StatusExpired Status = "expired"
)

func parseStatus(value string) (Status, error) {
	switch status := Status(value); status {
	case StatusScanning, StatusReady, StatusQueued, StatusImporting, StatusCompleted, StatusFailed, StatusCancelled,
		StatusExpired:
		return status, nil
	}
	return "", unavailable("unknown import status")
}

// Progress is AsanaImportProgress.
type Progress struct {
	// Total is the tasks found so far (subtasks included); grows while projects are listed.
	Total uint64 `json:"total"`
	// Done is the tasks imported with their comments, files and dependencies.
	Done uint64 `json:"done"`
	// Failed is the tasks and projects that could not be imported.
	Failed uint64 `json:"failed"`
}

// FailureItem is AsanaImportFailure: a project or task the import could not create or fill.
type FailureItem struct {
	AsanaGID string `json:"asana_gid"`
	// Kind is project or task.
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Error string `json:"error"`
}

// Report is AsanaImportReport: what the import carried over besides the tasks themselves.
type Report struct {
	CommentsImported uint32 `json:"comments_imported"`
	// FilesImported is the Asana-hosted files downloaded and attached to the tasks.
	FilesImported uint32 `json:"files_imported"`
	// MissingFiles is the Asana-hosted files that could not be downloaded (too large, gone, refused).
	MissingFiles uint32 `json:"missing_files"`
	// LinksAdded is the Google Drive, Dropbox and other linked attachments, added to the descriptions as links.
	LinksAdded uint32 `json:"links_added"`
	// DependenciesLinked is the "blocked by" relations between imported tasks.
	DependenciesLinked uint32 `json:"dependencies_linked"`
	// UnmatchedAssignees is the tasks whose Asana assignee has no Orbit member with the same email.
	UnmatchedAssignees uint32 `json:"unmatched_assignees"`
	// SkippedSubtasks is the subtasks deeper than five levels, not imported.
	SkippedSubtasks uint32 `json:"skipped_subtasks"`
	// TimeEntriesImported is the Asana time tracking entries added to the tasks.
	TimeEntriesImported uint32 `json:"time_entries_imported"`
	// SkippedTimeEntries is the time tracking entries Orbit cannot hold (0 or more than 1,440 minutes, no valid day).
	SkippedTimeEntries uint32 `json:"skipped_time_entries"`
	// Failures are the first 200 failures.
	Failures []FailureItem `json:"failures"`
}

// storedReport is the report's counts as asana_imports.report_json keeps them.
type storedReport struct {
	CommentsImported    uint32 `json:"comments_imported"`
	FilesImported       uint32 `json:"files_imported"`
	MissingFiles        uint32 `json:"missing_files"`
	LinksAdded          uint32 `json:"links_added"`
	DependenciesLinked  uint32 `json:"dependencies_linked"`
	UnmatchedAssignees  uint32 `json:"unmatched_assignees"`
	SkippedSubtasks     uint32 `json:"skipped_subtasks"`
	TimeEntriesImported uint32 `json:"time_entries_imported"`
	SkippedTimeEntries  uint32 `json:"skipped_time_entries"`
}

func decodeReport(text *string) storedReport {
	var report storedReport
	if text != nil {
		if err := json.Unmarshal([]byte(*text), &report); err != nil {
			report = storedReport{}
		}
	}
	return report
}

// Import is AsanaImport. It never contains the token.
type Import struct {
	ID          id.ID  `json:"id"`
	WorkspaceID id.ID  `json:"workspace_id"`
	Status      Status `json:"status"`
	// AsanaUserName is the Asana user the token belongs to.
	AsanaUserName *string  `json:"asana_user_name"`
	Progress      Progress `json:"progress"`
	// Error is why the import failed or expired.
	Error *string `json:"error"`
	// Tree is the scan result, once ready; only with ?include=tree.
	Tree *Tree `json:"tree"`
	// Report is set once the import was started.
	Report *Report `json:"report"`
	// ProjectIDs are the Orbit projects the import created that still exist, in selection order.
	ProjectIDs []id.ID          `json:"project_ids"`
	CreatedAt  timestamp.Millis `json:"created_at"`
	UpdatedAt  timestamp.Millis `json:"updated_at"`
}

type storedSelection struct {
	ProjectGIDs []string `json:"project_gids"`
}

// storedProject is what phase A recorded for a project: its sections' statuses (section gid, status id), in
// board order.
type storedProject struct {
	Sections [][2]string `json:"sections"`
}

type item struct {
	asanaGID   string
	projectGID string
	parentGID  *string
	title      string
	dataJSON   *string
	orbitID    *id.ID
	state      string
}

// failureOf is the Failure of an AsanaError, and FailureOf for any other error.
func failureOf(err error) *taskimport.Failure {
	var asana *Error
	if !errors.As(err, &asana) {
		return taskimport.FailureOf(err)
	}
	switch asana.Kind {
	case KindUnauthorized:
		return taskimport.FatalFailure("The Asana token was revoked or is no longer valid.")
	case KindForbidden:
		return taskimport.FatalFailure("The Asana token lost access to a selected project.")
	case KindRateLimited, KindHTTP:
		return taskimport.TransientFailure(asana.Error())
	case KindAPI:
		if asana.Status >= 500 {
			return taskimport.TransientFailure(asana.Error())
		}
	}
	return taskimport.ItemFailure(asana.Error())
}

// taskScoped: within one task, a resource the token cannot read fails the task, not the import.
func taskScoped(err error) error {
	var asana *Error
	if errors.As(err, &asana) && (asana.Kind == KindForbidden || asana.Kind == KindNotFound) {
		return taskimport.ItemFailure("Asana refused a request for this task: " + asana.Message)
	}
	return failureOf(err)
}

func isItem(err error) (string, bool) {
	var failure *taskimport.Failure
	if errors.As(err, &failure) && failure.Kind == taskimport.Item {
		return failure.Message, true
	}
	return "", false
}

// projectContext is the Orbit side of one imported project, built from its item.
type projectContext struct {
	projectID id.ID
	// sections maps section gid → status id.
	sections   map[string]id.ID
	categories map[id.ID]string
	// openStatus is the status of an open task without a usable section.
	openStatus id.ID
	// completedStatus is the status of a completed task whose section is not a completed status.
	completedStatus id.ID
	// labels maps lowercase name → label id.
	labels map[string]id.ID
}

// run is the shared state of one import run.
type run struct {
	// ctx is the job's context (shutdown); db is the context of database writes.
	ctx, db     context.Context
	importID    id.ID
	workspaceID id.ID
	userID      id.ID
	client      *Client
	requestID   string
	report      storedReport
	// members maps lowercase email → member id.
	members map[string]id.ID
	// mapped maps name key → member of the Asana people an admin mapped (Settings → Import).
	mapped map[string]id.ID
	// projectNames maps selected project gid → name.
	projectNames map[string]string
	projects     map[string]*projectContext
}

func marshal(v any) string {
	encoded, err := jsonx.Marshal(v)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func ptr[T any](v T) *T { return &v }

// asciiGraphic is char::is_ascii_graphic for every character.
func asciiGraphic(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

// Create validates token with Asana (GET /users/me), stores it encrypted and queues the scan. A member has at most
// one active Asana import; their unstarted scans in this workspace are cancelled (their tokens deleted).
func (s *Service) Create(ctx context.Context, workspaceID, userID id.ID, token string) (Import, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return Import{}, err
	}
	appKey := s.settings.AppKey
	if appKey == nil {
		return Import{}, ErrAppKeyMissing
	}
	token = taskimport.TrimSpace(token)
	if token == "" || utf8.RuneCountInString(token) > maxTokenChars || !asciiGraphic(token) {
		return Import{}, ErrTokenInvalid
	}
	now := timestamp.Now()
	if _, err := s.ExpireStale(ctx, now); err != nil {
		return Import{}, err
	}
	validation := s.settings.Client
	validation.MaxAttempts = 2
	validation.RequestTimeout = 20 * time.Second
	validation.MaxRetryAfter = 5 * time.Second
	client, err := NewClient(token, validation)
	if err != nil {
		return Import{}, ErrTokenInvalid
	}
	me, err := client.Me(ctx)
	if err != nil {
		if isKind(err, KindUnauthorized, KindConfig) {
			return Import{}, ErrTokenInvalid
		}
		slog.Warn("Asana token validation failed", "error", err)
		return Import{}, ErrAsanaUnavailable
	}
	var userName *string
	if me.Name != nil && taskimport.TrimSpace(*me.Name) != "" {
		userName = ptr(taskimport.Clamp(taskimport.TrimSpace(*me.Name), 200, 800))
	}
	ciphertext, err := secretbox.EncryptSecret(appKey, token)
	if err != nil {
		return Import{}, unavailable("token encryption failed")
	}

	importID := id.New()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Import{}, err
	}
	defer tx.Rollback()
	var running int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM asana_imports WHERE user_id = $1 AND status IN "+active,
		userID).Scan(&running); err != nil {
		return Import{}, err
	}
	if running > 0 {
		return Import{}, ErrInProgress
	}
	if _, err := tx.ExecContext(ctx, "UPDATE asana_imports SET status = 'cancelled', token_ciphertext = NULL, "+
		"updated_at = $1 WHERE user_id = $2 AND workspace_id = $3 AND status = 'ready'",
		now, userID, workspaceID); err != nil {
		return Import{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO asana_imports (id, workspace_id, user_id, status, token_ciphertext, "+
		"asana_user_name, created_at, updated_at) VALUES ($1, $2, $3, 'scanning', $4, $5, $6, $7)",
		importID, workspaceID, userID, ciphertext, userName, now, now); err != nil {
		return Import{}, err
	}
	if err := tx.Commit(); err != nil {
		return Import{}, err
	}
	if err := s.enqueue(ctx, ScanJobKind(), importID, workspaceID); err != nil {
		if err := s.finish(ctx, importID, "failed", ptr("The scan could not be queued.")); err != nil {
			return Import{}, err
		}
		return Import{}, err
	}
	return s.Get(ctx, workspaceID, userID, importID, false)
}

// List is the member's recent imports in this workspace, newest first (no trees).
func (s *Service) List(ctx context.Context, workspaceID, userID id.ID) ([]Import, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return nil, err
	}
	if _, err := s.ExpireStale(ctx, timestamp.Now()); err != nil {
		return nil, err
	}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT id FROM asana_imports WHERE workspace_id = $1 AND user_id = $2 "+
		"ORDER BY created_at DESC, id DESC LIMIT $3", workspaceID, userID, maxListedImports)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, raw)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	imports := make([]Import, 0, len(ids))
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
func (s *Service) Get(ctx context.Context, workspaceID, userID, importID id.ID, withTree bool) (Import, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return Import{}, err
	}
	if _, err := s.ExpireStale(ctx, timestamp.Now()); err != nil {
		return Import{}, err
	}
	return s.loadView(ctx, workspaceID, userID, importID, withTree)
}

// Start plans the import of the selected projects and queues the import job. Every gid must be a project of the
// scan tree.
func (s *Service) Start(ctx context.Context, workspaceID, userID, importID id.ID, projectGIDs []string) (Import, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return Import{}, err
	}
	if _, err := s.ExpireStale(ctx, timestamp.Now()); err != nil {
		return Import{}, err
	}
	var (
		status   string
		treeJSON *string
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT status, tree_json FROM asana_imports WHERE id = $1 AND "+
		"workspace_id = $2 AND user_id = $3", importID, workspaceID, userID).Scan(&status, &treeJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return Import{}, ErrNotFound
	}
	if err != nil {
		return Import{}, err
	}
	if status != "ready" {
		return Import{}, ErrStateConflict
	}
	var tree Tree
	if treeJSON == nil || json.Unmarshal([]byte(*treeJSON), &tree) != nil {
		return Import{}, unavailable("invalid stored tree")
	}
	seen := map[string]bool{}
	var projects []TreeProject
	for _, gid := range projectGIDs {
		project, ok := tree.project(gid)
		if !ok {
			return Import{}, &InvalidError{Field: "project_gids"}
		}
		if !seen[gid] {
			seen[gid] = true
			projects = append(projects, project)
		}
	}
	if len(projects) == 0 || len(projects) > MaxProjects {
		return Import{}, &InvalidError{Field: "project_gids"}
	}
	selection := storedSelection{ProjectGIDs: []string{}}
	for _, project := range projects {
		selection.ProjectGIDs = append(selection.ProjectGIDs, project.GID)
	}

	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Import{}, err
	}
	defer tx.Rollback()
	var running int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM asana_imports WHERE user_id = $1 AND id <> $2 AND "+
		"status IN "+active, userID, importID).Scan(&running); err != nil {
		return Import{}, err
	}
	if running > 0 {
		return Import{}, ErrInProgress
	}
	result, err := tx.ExecContext(ctx, "UPDATE asana_imports SET status = 'queued', selection_json = $1, total = 0, "+
		"done = 0, failed = 0, report_json = $2, updated_at = $3, started_at = $3 "+
		"WHERE id = $4 AND status = 'ready' AND token_ciphertext IS NOT NULL",
		marshal(selection), marshal(storedReport{}), now, importID)
	if err != nil {
		return Import{}, err
	}
	if updated, err := result.RowsAffected(); err != nil {
		return Import{}, err
	} else if updated != 1 {
		return Import{}, ErrStateConflict
	}
	for position, project := range projects {
		if _, err := tx.ExecContext(ctx, "INSERT INTO asana_import_items (import_id, kind, asana_gid, project_gid, "+
			"position, title) VALUES ($1, 'project', $2, $3, $4, $5)",
			importID, project.GID, project.GID, int64(position), project.Name); err != nil {
			return Import{}, err
		}
	}
	if err := taskimport.ReuseEarlierProjects(ctx, tx, tables, importID, workspaceID); err != nil {
		return Import{}, err
	}
	if err := tx.Commit(); err != nil {
		return Import{}, err
	}
	if err := s.enqueue(ctx, ImportJobKind(), importID, workspaceID); err != nil {
		if err := s.finish(ctx, importID, "failed", ptr("The import could not be queued.")); err != nil {
			return Import{}, err
		}
		return Import{}, err
	}
	return s.Get(ctx, workspaceID, userID, importID, false)
}

// Cancel cancels an open import and deletes its token. A running job stops before its next item; what it already
// imported stays.
func (s *Service) Cancel(ctx context.Context, workspaceID, userID, importID id.ID) (Import, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return Import{}, err
	}
	updated, err := s.exec(ctx, "UPDATE asana_imports SET status = 'cancelled', token_ciphertext = NULL, "+
		"updated_at = $1 WHERE id = $2 AND workspace_id = $3 AND user_id = $4 AND status IN "+open,
		timestamp.Now(), importID, workspaceID, userID)
	if err != nil {
		return Import{}, err
	}
	if updated == 0 {
		if _, err := s.loadView(ctx, workspaceID, userID, importID, false); err != nil {
			return Import{}, err
		}
		return Import{}, ErrStateConflict
	}
	return s.loadView(ctx, workspaceID, userID, importID, false)
}

// ExpireStale expires scanned imports that were not started within 24 hours and fails active imports that made no
// progress for 24 hours; both lose their token. Returns the rows changed.
func (s *Service) ExpireStale(ctx context.Context, now timestamp.Millis) (int64, error) {
	readyCutoff := now.Int64() - ReadyTTL.Milliseconds()
	stalledCutoff := now.Int64() - stalledAfter.Milliseconds()
	expired, err := s.exec(ctx, "UPDATE asana_imports SET status = 'expired', token_ciphertext = NULL, "+
		"error = 'The import was not started within 24 hours.', updated_at = $1 "+
		"WHERE status = 'ready' AND updated_at < $2", now, readyCutoff)
	if err != nil {
		return 0, err
	}
	stalled, err := s.exec(ctx, "UPDATE asana_imports SET status = 'failed', token_ciphertext = NULL, "+
		"error = 'The import stopped making progress.', updated_at = $1 "+
		"WHERE status IN "+active+" AND updated_at < $2", now, stalledCutoff)
	if err != nil {
		return 0, err
	}
	dead, err := s.failImportsWithDeadJobs(ctx)
	if err != nil {
		return 0, err
	}
	return expired + stalled + dead, nil
}

func (s *Service) exec(ctx context.Context, query string, args ...any) (int64, error) {
	result, err := s.db.Pool().ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// AfterAttempt: when a job attempt that was not interrupted by shutdown fails for the last time, the job is about
// to go dead: fail the import now instead of leaving it active until the stall rule.
func (s *Service) AfterAttempt(ctx context.Context, importID id.ID, job taskimport.JobRun, result error) error {
	if result != nil && job.LastAttempt && ctx.Err() == nil {
		if err := s.finish(ctx, importID, "failed", ptr("The import stopped after repeated errors.")); err != nil {
			slog.Warn("Asana import could not be finalized", "import_id", importID.String(), "error", result,
				"cleanup", err)
		}
	}
	return result
}

// failImportsWithDeadJobs fails active imports whose job is dead and that have no live job left.
func (s *Service) failImportsWithDeadJobs(ctx context.Context) (int64, error) {
	importIDOfJob := "json_extract(jobs.payload_json, '$.import_id')"
	if s.db.Backend() == db.Postgres {
		importIDOfJob = "(jobs.payload_json::jsonb ->> 'import_id')"
	}
	kinds := "('" + ScanJob + "', '" + ImportJob + "')"
	return s.exec(ctx, "UPDATE asana_imports SET status = 'failed', token_ciphertext = NULL, "+
		"error = 'The import stopped after repeated errors.', updated_at = $1 "+
		"WHERE status IN "+active+" "+
		"AND EXISTS (SELECT 1 FROM jobs WHERE jobs.kind IN "+kinds+" "+
		"AND jobs.state = 'dead' AND "+importIDOfJob+" = asana_imports.id) "+
		"AND NOT EXISTS (SELECT 1 FROM jobs WHERE jobs.kind IN "+kinds+" "+
		"AND jobs.state IN ('queued', 'running') AND "+importIDOfJob+" = asana_imports.id)", timestamp.Now())
}

// RunScan is the asana.scan job: it lists workspaces and projects and stores the tree.
func (s *Service) RunScan(ctx context.Context, importID id.ID, job taskimport.JobRun) error {
	dbctx := context.WithoutCancel(ctx)
	var (
		status     string
		ciphertext []byte
	)
	err := s.db.Pool().QueryRowContext(dbctx, "SELECT status, token_ciphertext FROM asana_imports WHERE id = $1",
		importID).Scan(&status, &ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return taskimport.Retryable(err)
	}
	if status != "scanning" {
		return nil
	}
	client, message := s.clientFor(ciphertext)
	if client == nil {
		if err := s.finish(dbctx, importID, "failed", &message); err != nil {
			return taskimport.Retryable(err)
		}
		return nil
	}
	tree, err := buildTree(ctx, client, s.db, importID)
	switch {
	case err != nil:
		return s.jobFailure(ctx, importID, failureOf(err), job)
	case tree == nil && ctx.Err() != nil:
		return jobs.Retryable("interrupted by shutdown")
	case tree == nil:
		return nil
	}
	encoded, err := jsonx.Marshal(tree)
	if err != nil {
		return taskimport.Retryable(err)
	}
	if _, err := s.db.Pool().ExecContext(dbctx, "UPDATE asana_imports SET status = 'ready', tree_json = $1, "+
		"updated_at = $2 WHERE id = $3 AND status = 'scanning'", string(encoded), timestamp.Now(), importID); err != nil {
		return taskimport.Retryable(err)
	}
	return nil
}

// RunImport is the asana.import job.
func (s *Service) RunImport(ctx context.Context, importID id.ID, job taskimport.JobRun) error {
	if err := s.importRun(ctx, importID); err != nil {
		return s.jobFailure(ctx, importID, failureOf(err), job)
	}
	return nil
}

func (s *Service) jobFailure(ctx context.Context, importID id.ID, failure *taskimport.Failure,
	job taskimport.JobRun) error {
	cancelled := ctx.Err() != nil
	switch {
	case failure.Kind == taskimport.Interrupted:
		return jobs.Retryable("interrupted by shutdown")
	case failure.Kind == taskimport.Transient && !job.LastAttempt && !cancelled:
		slog.Warn("Asana import will retry", "import_id", importID.String(), "error", failure.Message)
		return jobs.Retryable(failure.Message)
	case failure.Kind == taskimport.Transient && cancelled:
		return jobs.Retryable(failure.Message)
	}
	if err := s.finish(context.WithoutCancel(ctx), importID, "failed", &failure.Message); err != nil {
		return taskimport.Retryable(err)
	}
	return nil
}

func (s *Service) importRun(ctx context.Context, importID id.ID) error {
	dbctx := context.WithoutCancel(ctx)
	var (
		workspaceRaw, userRaw, status string
		ciphertext                    []byte
		reportJSON                    *string
	)
	err := s.db.Pool().QueryRowContext(dbctx, "SELECT workspace_id, user_id, status, token_ciphertext, report_json "+
		"FROM asana_imports WHERE id = $1", importID).Scan(&workspaceRaw, &userRaw, &status, &ciphertext, &reportJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if status != "queued" && status != "importing" {
		return nil
	}
	workspaceID, err := taskimport.ParseStoredID(workspaceRaw)
	if err != nil {
		return err
	}
	userID, err := taskimport.ParseStoredID(userRaw)
	if err != nil {
		return err
	}
	if err := taskimport.EnsureWritable(dbctx, workspaceID); err != nil {
		return err
	}
	report := decodeReport(reportJSON)
	client, message := s.clientFor(ciphertext)
	if client == nil {
		return taskimport.FatalFailure(message)
	}
	if _, err := s.db.Pool().ExecContext(dbctx, "UPDATE asana_imports SET status = 'importing', updated_at = $1 "+
		"WHERE id = $2 AND status = 'queued'", timestamp.Now(), importID); err != nil {
		return err
	}
	members, err := taskimport.MemberEmails(dbctx, s.db.Pool(), workspaceID)
	if err != nil {
		return err
	}
	mapped, err := importpeople.MappedMembers(dbctx, s.db, workspaceID, importpeople.Asana)
	if err != nil {
		return err
	}
	r := &run{ctx: ctx, db: dbctx, importID: importID, workspaceID: workspaceID, userID: userID, client: client,
		requestID: "asana-import-" + importID.String(), report: report, members: members, mapped: mapped,
		projectNames: map[string]string{}, projects: map[string]*projectContext{}}

	// Phase A: projects, their statuses, and the task list.
	projects, err := s.loadItems(dbctx, importID, "project")
	if err != nil {
		return err
	}
	for _, project := range projects {
		r.projectNames[project.asanaGID] = project.title
	}
	for index, project := range projects {
		if project.state == "filled" || project.state == "failed" {
			continue
		}
		if stop, err := s.shouldStop(r); err != nil {
			return err
		} else if stop {
			return taskimport.Stopped(ctx)
		}
		if err := s.prepareProject(r, project, index); err != nil {
			message, ok := isItem(failureOf(err))
			if !ok {
				return err
			}
			if err := s.failItem(dbctx, importID, "project", project.asanaGID, message); err != nil {
				return err
			}
		}
	}
	projects, err = s.loadItems(dbctx, importID, "project")
	if err != nil {
		return err
	}
	for _, project := range projects {
		if project.state == "filled" {
			pc, err := s.projectContext(r, project)
			if err != nil {
				return err
			}
			r.projects[project.asanaGID] = pc
		}
	}

	// Phase B: create every task, parents first.
	items, err := s.loadItems(dbctx, importID, "task")
	if err != nil {
		return err
	}
	for index := range items {
		if items[index].state != "pending" {
			continue
		}
		if stop, err := s.shouldStop(r); err != nil {
			return err
		} else if stop {
			if err := s.saveReport(r); err != nil {
				return err
			}
			return taskimport.Stopped(ctx)
		}
		var parent *id.ID
		if parentGID := items[index].parentGID; parentGID != nil {
			for _, other := range items {
				if other.asanaGID == *parentGID && (other.state == "created" || other.state == "filled") {
					parent = other.orbitID
					break
				}
			}
		}
		if err := s.createTask(r, &items[index], parent); err != nil {
			message, ok := isItem(failureOf(err))
			if !ok {
				if err := s.saveReport(r); err != nil {
					return err
				}
				return err
			}
			if err := s.failItem(dbctx, importID, "task", items[index].asanaGID, message); err != nil {
				return err
			}
			items[index].state = "failed"
			continue
		}
		items[index].state = "created"
	}
	if err := s.saveReport(r); err != nil {
		return err
	}

	// Phase C: comments, files and dependencies.
	created := map[string]id.ID{}
	for _, it := range items {
		if (it.state == "created" || it.state == "filled") && it.orbitID != nil {
			created[it.asanaGID] = *it.orbitID
		}
	}
	for _, it := range items {
		if it.state != "created" {
			continue
		}
		if stop, err := s.shouldStop(r); err != nil {
			return err
		} else if stop {
			if err := s.saveReport(r); err != nil {
				return err
			}
			return taskimport.Stopped(ctx)
		}
		if err := s.fillTask(r, it, created); err != nil {
			message, ok := isItem(failureOf(err))
			if !ok {
				if err := s.saveReport(r); err != nil {
					return err
				}
				return err
			}
			if err := s.failItem(dbctx, importID, "task", it.asanaGID, message); err != nil {
				return err
			}
			if err := s.saveReport(r); err != nil {
				return err
			}
			continue
		}
		if _, err := s.db.Pool().ExecContext(dbctx, "UPDATE asana_import_items SET state = 'filled', data_json = NULL, "+
			"error = NULL WHERE import_id = $1 AND kind = 'task' AND asana_gid = $2", importID, it.asanaGID); err != nil {
			return err
		}
		if _, err := s.db.Pool().ExecContext(dbctx, "UPDATE asana_imports SET done = done + 1, updated_at = $1 "+
			"WHERE id = $2", timestamp.Now(), importID); err != nil {
			return err
		}
		if err := s.saveReport(r); err != nil {
			return err
		}
	}

	_, err = s.db.Pool().ExecContext(dbctx, "UPDATE asana_imports SET status = 'completed', token_ciphertext = NULL, "+
		"updated_at = $1 WHERE id = $2 AND status = 'importing'", timestamp.Now(), importID)
	return err
}

// prepareProject is phase A for one project: the Orbit project, a status per section, and the task items.
func (s *Service) prepareProject(r *run, it item, index int) error {
	projectID, err := s.ensureProject(r, it, index)
	if err != nil {
		return err
	}
	sections, err := r.client.Sections(r.ctx, it.asanaGID)
	if err != nil {
		return err
	}
	columns := make([]taskimport.Column, 0, len(sections))
	for _, section := range sections {
		name := ""
		if section.Name != nil {
			name = taskimport.Clamp(taskimport.TrimSpace(*section.Name), 100, 100)
		}
		if name == "" {
			name = "Untitled section"
		}
		columns = append(columns, taskimport.Column{ID: section.GID, Name: name})
	}
	mapped, err := taskimport.ColumnStatuses(r.db, s.db, s.tasks, r.workspaceID, projectID, r.userID, r.requestID,
		columns)
	if err != nil {
		return err
	}
	stored := storedProject{Sections: [][2]string{}}
	for _, pair := range mapped {
		stored.Sections = append(stored.Sections, [2]string{pair.ColumnID, pair.StatusID})
	}
	if _, err := s.db.Pool().ExecContext(r.db, "UPDATE asana_import_items SET data_json = $1 WHERE import_id = $2 AND "+
		"kind = 'project' AND asana_gid = $3", marshal(stored), r.importID, it.asanaGID); err != nil {
		return err
	}
	if err := s.listTasks(r, it.asanaGID); err != nil {
		return err
	}
	if _, err := s.db.Pool().ExecContext(r.db, "UPDATE asana_import_items SET state = 'filled' WHERE import_id = $1 "+
		"AND kind = 'project' AND asana_gid = $2", r.importID, it.asanaGID); err != nil {
		return err
	}
	return s.touch(r.db, r.importID)
}

// ensureProject creates the Orbit project of it unless an earlier attempt did; returns its id.
func (s *Service) ensureProject(r *run, it item, index int) (id.ID, error) {
	projectID := id.New()
	if it.orbitID != nil {
		projectID = *it.orbitID
	} else if err := s.recordOrbitID(r.db, r.importID, "project", it.asanaGID, projectID); err != nil {
		return id.ID{}, err
	}
	if err := taskimport.EnsureProject(r.db, s.db, s.tasks, taskimport.NewProject{
		ID: projectID, WorkspaceID: r.workspaceID, UserID: r.userID, Name: it.title, FallbackName: "Asana project",
		KeyBase:   taskimport.ProjectKeyBase(taskimport.Clamp(taskimport.TrimSpace(it.title), 200, 200), "ASANA"),
		Color:     taskimport.ProjectColors[index%len(taskimport.ProjectColors)],
		RequestID: r.requestID,
	}); err != nil {
		return id.ID{}, err
	}
	if _, err := s.db.Pool().ExecContext(r.db, "UPDATE asana_import_items SET state = 'created' WHERE import_id = $1 "+
		"AND kind = 'project' AND asana_gid = $2 AND state = 'pending'", r.importID, it.asanaGID); err != nil {
		return id.ID{}, err
	}
	return projectID, nil
}

type foundTask struct {
	task   Task
	parent *string
}

// listTasks lists the project's tasks and their subtasks (breadth first, so parents come first) as pending items.
// A task already listed (under another project) keeps its first place.
func (s *Service) listTasks(r *run, projectGID string) error {
	var listed int64
	if err := s.db.Pool().QueryRowContext(r.db, "SELECT COUNT(*) FROM asana_import_items WHERE import_id = $1 AND "+
		"kind = 'task'", r.importID).Scan(&listed); err != nil {
		return err
	}
	room := max(MaxTasks-int(min(max(listed, 0), MaxTasks)), 0)
	type queued struct {
		gid   string
		depth int
	}
	var found []foundTask
	var queue []queued
	top, err := r.client.ProjectTasks(r.ctx, projectGID, room+1)
	if err != nil {
		return err
	}
	for _, task := range top {
		if task.NumSubtasks > 0 {
			queue = append(queue, queued{task.GID, 1})
		}
		found = append(found, foundTask{task: task})
	}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		if len(found) > room {
			break
		}
		if stop, err := s.shouldStop(r); err != nil {
			return err
		} else if stop {
			return taskimport.Stopped(r.ctx)
		}
		children, err := r.client.Subtasks(r.ctx, next.gid, room+1)
		if err != nil {
			if !isKind(err, KindNotFound, KindForbidden) {
				return err
			}
			children = nil
		}
		for _, child := range children {
			if next.depth >= MaxSubtaskDepth {
				r.report.SkippedSubtasks++
				continue
			}
			if child.NumSubtasks > 0 {
				queue = append(queue, queued{child.GID, next.depth + 1})
			}
			found = append(found, foundTask{task: child, parent: ptr(next.gid)})
		}
	}
	if len(found) > room {
		return taskimport.FatalFailure(fmt.Sprintf("The selected projects have more than %d tasks. Import fewer "+
			"projects at a time.", MaxTasks))
	}
	// The rows are encoded before the write transactions. Every batch is one transaction: each converges on a retry (ON CONFLICT, total counts only the inserted rows).
	type row struct {
		gid, title, data string
		parent           *string
	}
	rows := make([]row, 0, len(found))
	for _, f := range found {
		title := ""
		if f.task.Name != nil {
			title = *f.task.Name
		}
		rows = append(rows, row{gid: f.task.GID, title: taskimport.Clamp(title, 500, 2_000), data: f.task.stored(),
			parent: f.parent})
	}
	for start := 0; start == 0 || start < len(rows); start += itemBatch {
		batch := rows[start:min(start+itemBatch, len(rows))]
		tx, err := s.db.ImmediateTransaction(r.db)
		if err != nil {
			return err
		}
		inserted := int64(0)
		for _, row := range batch {
			result, err := tx.ExecContext(r.db, "INSERT INTO asana_import_items (import_id, kind, asana_gid, "+
				"project_gid, parent_gid, position, title, data_json) VALUES ($1, 'task', $2, $3, $4, "+
				"(SELECT COALESCE(MAX(position) + 1, 0) FROM asana_import_items WHERE import_id = $5), $6, $7) "+
				"ON CONFLICT (import_id, kind, asana_gid) DO NOTHING",
				r.importID, row.gid, projectGID, row.parent, r.importID, row.title, row.data)
			if err != nil {
				tx.Rollback()
				return err
			}
			affected, err := result.RowsAffected()
			if err != nil {
				tx.Rollback()
				return err
			}
			inserted += affected
		}
		if _, err := tx.ExecContext(r.db, "UPDATE asana_imports SET total = total + $1, updated_at = $2 WHERE id = $3",
			inserted, timestamp.Now(), r.importID); err != nil {
			tx.Rollback()
			return err
		}
		if err := taskimport.ReuseEarlierTasks(r.db, tx, tables, r.importID, r.workspaceID); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// asciiEqualFold compares ASCII case-insensitively.
func asciiEqualFold(a, b string) bool { return asciiLower(a) == asciiLower(b) }

// projectContext is the statuses and labels of a project whose phase A finished.
func (s *Service) projectContext(r *run, project item) (*projectContext, error) {
	if project.orbitID == nil {
		return nil, taskimport.FatalFailure("Stored import data is invalid.")
	}
	projectID := *project.orbitID
	var stored storedProject
	if project.dataJSON != nil && json.Unmarshal([]byte(*project.dataJSON), &stored) != nil {
		stored = storedProject{}
	}
	statuses, err := taskimport.ProjectStatuses(r.db, s.db.Pool(), projectID)
	if err != nil {
		return nil, err
	}
	categories := map[id.ID]string{}
	for _, status := range statuses {
		categories[status.ID] = status.Category
	}
	sections := map[string]id.ID{}
	for _, pair := range stored.Sections {
		if statusID, err := id.Parse(pair[1]); err == nil {
			if _, ok := categories[statusID]; ok {
				sections[pair[0]] = statusID
			}
		}
	}
	var openStatus *id.ID
	for _, pair := range stored.Sections {
		statusID, err := id.Parse(pair[1])
		if err != nil {
			continue
		}
		if category, ok := categories[statusID]; ok && (category == "unstarted" || category == "started") {
			openStatus = &statusID
			break
		}
	}
	if openStatus == nil {
		for _, status := range statuses {
			if status.Category == "unstarted" && status.Name == "Todo" {
				openStatus = ptr(status.ID)
				break
			}
		}
	}
	if openStatus == nil {
		for _, status := range statuses {
			if status.Category == "unstarted" {
				openStatus = ptr(status.ID)
				break
			}
		}
	}
	if openStatus == nil {
		return nil, taskimport.ItemFailure("The project has no open status.")
	}
	var completedStatus *id.ID
	for _, status := range statuses {
		if status.Category == "completed" && asciiEqualFold(status.Name, "done") {
			completedStatus = ptr(status.ID)
			break
		}
	}
	if completedStatus == nil {
		for _, status := range statuses {
			if status.Category == "completed" {
				completedStatus = ptr(status.ID)
				break
			}
		}
	}
	if completedStatus == nil {
		return nil, taskimport.ItemFailure("The project has no completed status.")
	}
	rows, err := s.db.Pool().QueryContext(r.db, "SELECT id, name FROM labels WHERE workspace_id = $1 AND project_id = $2",
		r.workspaceID, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	labels := map[string]id.ID{}
	for rows.Next() {
		var raw, name string
		if err := rows.Scan(&raw, &name); err != nil {
			return nil, err
		}
		if labelID, err := id.Parse(raw); err == nil {
			labels[strings.ToLower(name)] = labelID
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &projectContext{projectID: projectID, sections: sections, categories: categories,
		openStatus: *openStatus, completedStatus: *completedStatus, labels: labels}, nil
}

func noProject() error { return taskimport.ItemFailure("Its project could not be imported.") }

// decodeTask reads a stored task from its data_json, false when it does not decode.
func decodeTask(data *string) (Task, bool) {
	var task Task
	if data == nil || json.Unmarshal([]byte(*data), &task) != nil {
		return Task{}, false
	}
	return task, true
}

// createTask is phase B for one task: its Orbit task, created silently under the recorded id.
func (s *Service) createTask(r *run, it *item, parent *id.ID) error {
	if _, ok := r.projects[it.projectGID]; !ok {
		return noProject()
	}
	task, ok := decodeTask(it.dataJSON)
	if !ok {
		return taskimport.ItemFailure("The stored Asana task is invalid.")
	}
	taskID := id.New()
	if it.orbitID != nil {
		taskID = *it.orbitID
	} else {
		if err := s.recordOrbitID(r.db, r.importID, "task", it.asanaGID, taskID); err != nil {
			return err
		}
		it.orbitID = &taskID
	}
	var exists int64
	if err := s.db.Pool().QueryRowContext(r.db, "SELECT COUNT(*) FROM tasks WHERE id = $1", taskID).
		Scan(&exists); err != nil {
		return err
	}
	if task.Attachments == nil {
		// Listed once and kept: links go into the description of a new task, files are fetched in phase C (also
		// for a task an earlier import created but did not fill).
		listed, err := r.client.Attachments(r.ctx, task.GID)
		if err != nil {
			return taskScoped(err)
		}
		task.Attachments = &listed
		data := task.stored()
		if _, err := s.db.Pool().ExecContext(r.db, "UPDATE asana_import_items SET data_json = $1 WHERE "+
			"import_id = $2 AND kind = 'task' AND asana_gid = $3", data, r.importID, it.asanaGID); err != nil {
			return err
		}
		it.dataJSON = &data
	}
	if exists == 0 {
		input, err := s.taskInput(r, it.projectGID, task, parent)
		if err != nil {
			return err
		}
		var completedAt *timestamp.Millis
		if task.Completed && task.CompletedAt != nil {
			if millis, ok := taskimport.ParseInstantMillis(*task.CompletedAt); ok {
				completedAt = ptr(timestamp.FromMillis(millis))
			}
		}
		_, err = s.tasks.ImportTask(r.db, taskID, r.workspaceID, r.userID, input,
			tasks.ImportedTask{CompletedAt: completedAt}, r.requestID, timestamp.Now())
		// The parent was deleted meanwhile: keep the task at the top level.
		if errors.Is(err, tasks.ErrParentInvalid) && input.ParentTaskID != nil {
			input.ParentTaskID = nil
			_, err = s.tasks.ImportTask(r.db, taskID, r.workspaceID, r.userID, input,
				tasks.ImportedTask{CompletedAt: completedAt}, r.requestID, timestamp.Now())
		}
		if err != nil {
			return err
		}
	}
	if found, name, ok := sourceAssignee(r, task); ok && found.Kind != importpeople.ByEmail {
		if err := importpeople.Record(r.db, s.db, r.workspaceID, importpeople.Asana, name, task.Assignee.Email,
			taskID); err != nil {
			return err
		}
	}
	if _, err := s.db.Pool().ExecContext(r.db, "UPDATE asana_import_items SET state = 'created' WHERE import_id = $1 "+
		"AND kind = 'task' AND asana_gid = $2", r.importID, it.asanaGID); err != nil {
		return err
	}
	return s.touch(r.db, r.importID)
}

// taskInput is the Orbit task for an Asana task: status from its section, priority, assignee by email, labels
// from tags, dates, and a description with what Orbit has no field for.
func (s *Service) taskInput(r *run, projectGID string, task Task, parent *id.ID) (tasks.CreateTask, error) {
	labels := []id.ID{}
	for _, tag := range task.Tags {
		if tag.Name == nil {
			continue
		}
		name := taskimport.Clamp(taskimport.TrimSpace(*tag.Name), 100, 100)
		if name == "" {
			continue
		}
		labelID, err := s.ensureLabel(r, projectGID, name)
		if err != nil {
			return tasks.CreateTask{}, err
		}
		if !containsID(labels, labelID) {
			labels = append(labels, labelID)
		}
	}
	project, ok := r.projects[projectGID]
	if !ok {
		return tasks.CreateTask{}, noProject()
	}
	var sectionStatus *id.ID
	for _, membership := range task.Memberships {
		if membership.Project == nil || membership.Project.GID != projectGID || membership.Section == nil {
			continue
		}
		if statusID, ok := project.sections[membership.Section.GID]; ok {
			sectionStatus = &statusID
		}
		break
	}
	closed := func(statusID id.ID) bool {
		category := project.categories[statusID]
		return category == "completed" || category == "cancelled"
	}
	var statusID id.ID
	switch {
	case sectionStatus != nil && task.Completed && project.categories[*sectionStatus] == "completed":
		statusID = *sectionStatus
	case task.Completed:
		statusID = project.completedStatus
	case sectionStatus != nil && !closed(*sectionStatus):
		statusID = *sectionStatus
	default:
		statusID = project.openStatus
	}
	assignees := []id.ID{}
	var unmatched *string
	if found, name, ok := sourceAssignee(r, task); ok {
		if user := found.User(); user != nil {
			assignees = append(assignees, *user)
		}
		if found.Kind == importpeople.Unmatched {
			r.report.UnmatchedAssignees++
			unmatched = &name
		}
	}
	var otherProjects []string
	for _, membership := range task.Memberships {
		if membership.Project == nil || membership.Project.GID == projectGID {
			continue
		}
		if name, ok := r.projectNames[membership.Project.GID]; ok {
			otherProjects = append(otherProjects, name)
		}
	}
	var links [][2]string
	if task.Attachments != nil {
		for _, attachment := range *task.Attachments {
			if attachment.IsHosted() {
				continue
			}
			url := attachment.ViewURL
			if url == nil {
				url = attachment.PermanentURL
			}
			if url == nil || !(strings.HasPrefix(*url, "https://") || strings.HasPrefix(*url, "http://")) {
				continue
			}
			name := *url
			if attachment.Name != nil {
				name = *attachment.Name
			}
			links = append(links, [2]string{name, *url})
		}
	}
	r.report.LinksAdded += uint32(min(len(links), int(^uint32(0))))
	var fields [][2]string
	for _, field := range task.CustomFields {
		if isPriorityField(field.Name) || field.DisplayValue == nil {
			continue
		}
		value := taskimport.TrimSpace(*field.DisplayValue)
		if value == "" {
			continue
		}
		name := "Field"
		if field.Name != nil {
			name = *field.Name
		}
		fields = append(fields, [2]string{name, value})
	}
	descriptionText, descriptionJSON := description(task, extras{fields: fields, assignee: unmatched,
		otherProjects: otherProjects, links: links})
	var dueAt, start *int64
	if task.DueAt != nil {
		if millis, ok := taskimport.ParseInstantMillis(*task.DueAt); ok {
			dueAt = &millis
		}
	}
	if dueAt == nil && task.DueOn != nil {
		if millis, ok := taskimport.ParseDateMillis(*task.DueOn); ok {
			dueAt = &millis
		}
	}
	if task.StartAt != nil {
		if millis, ok := taskimport.ParseInstantMillis(*task.StartAt); ok {
			start = &millis
		}
	}
	if start == nil && task.StartOn != nil {
		if millis, ok := taskimport.ParseDateMillis(*task.StartOn); ok {
			start = &millis
		}
	}
	if start != nil && (dueAt == nil || *start > *dueAt) {
		start = nil
	}
	name := ""
	if task.Name != nil {
		name = *task.Name
	}
	title := taskimport.Clamp(taskimport.TrimSpace(name), 500, 500)
	if title == "" {
		title = "Untitled task"
	}
	var sourceURL *string
	if task.PermalinkURL != nil && strings.HasPrefix(*task.PermalinkURL, "https://") && len(*task.PermalinkURL) <= 2_048 {
		sourceURL = task.PermalinkURL
	}
	input := tasks.CreateTask{ProjectID: project.projectID, StatusID: statusID, Title: title,
		Description: descriptionText, DescriptionJSON: descriptionJSON, SourceURL: sourceURL, Priority: priority(task),
		AssigneeIDs: assignees, LabelIDs: labels, ParentTaskID: parent}
	if start != nil {
		input.DueStartAt = ptr(timestamp.FromMillis(*start))
	}
	if dueAt != nil {
		input.DueAt = ptr(timestamp.FromMillis(*dueAt))
	}
	return input, nil
}

func containsID(ids []id.ID, wanted id.ID) bool {
	for _, candidate := range ids {
		if candidate == wanted {
			return true
		}
	}
	return false
}

// ensureLabel is the project's label with this name, created on first use.
func (s *Service) ensureLabel(r *run, projectGID, name string) (id.ID, error) {
	key := strings.ToLower(name)
	project, ok := r.projects[projectGID]
	if !ok {
		return id.ID{}, noProject()
	}
	if labelID, ok := project.labels[key]; ok {
		return labelID, nil
	}
	color := taskimport.LabelColors[len(project.labels)%len(taskimport.LabelColors)]
	labelID, err := taskimport.FindOrCreateLabel(r.db, s.db, s.tasks, r.workspaceID, project.projectID, r.userID, name,
		color, r.requestID)
	if err != nil {
		return id.ID{}, err
	}
	project.labels[key] = labelID
	return labelID, nil
}

// lines splits a text: split at \n, a \r before it dropped, no last empty line.
func lines(value string) []string {
	if value == "" {
		return nil
	}
	parts := strings.Split(strings.TrimSuffix(value, "\n"), "\n")
	for i, part := range parts {
		parts[i] = strings.TrimSuffix(part, "\r")
	}
	return parts
}

// fillTask is phase C for one task: comments, time entries, files and "blocked by" relations. Each step skips
// what an earlier attempt already did.
func (s *Service) fillTask(r *run, it item, created map[string]id.ID) error {
	if it.orbitID == nil {
		return taskimport.ItemFailure("The task was not created.")
	}
	taskID := *it.orbitID
	task, _ := decodeTask(it.dataJSON)

	// Comments, in Asana order. The import writes them in that order, so the importer's comments already on the
	// task are the first ones.
	stories, err := r.client.Stories(r.ctx, it.asanaGID)
	if err != nil {
		return taskScoped(err)
	}
	var written int64
	if err := s.db.Pool().QueryRowContext(r.db, "SELECT COUNT(*) FROM task_comments WHERE task_id = $1 AND "+
		"author_id = $2", taskID, r.userID).Scan(&written); err != nil {
		return err
	}
	comment := int64(0)
	for _, story := range stories {
		if !story.IsComment() {
			continue
		}
		comment++
		if comment <= written {
			continue
		}
		author := "Asana user"
		if story.CreatedBy != nil && story.CreatedBy.Name != nil {
			author = *story.CreatedBy.Name
		}
		header := []any{bold(author)}
		if story.CreatedAt != nil {
			header = append(header, text(" · "+taskimport.DisplayInstant(*story.CreatedAt)))
		}
		blocks := []any{paragraph(header)}
		var body []any
		if story.HTMLText != nil {
			body = HTMLToBlocks(*story.HTMLText)
		}
		if len(body) > 0 {
			blocks = append(blocks, body...)
		} else {
			plain := ""
			if story.Text != nil {
				plain = *story.Text
			}
			for _, line := range lines(plain) {
				blocks = append(blocks, paragraph([]any{text(line)}))
			}
		}
		if _, err := s.tasks.CreateComment(r.db, r.workspaceID, taskID, r.userID, nil, tasks.BlocksContent(blocks),
			r.requestID, timestamp.Now()); err != nil {
			return err
		}
		r.report.CommentsImported++
	}

	skippedTimeEntries, err := s.importTimeEntries(r, it.asanaGID, taskID)
	if err != nil {
		return err
	}

	// Asana-hosted files. The download URL lives about two minutes, so each attachment is read right before its
	// download.
	attached, err := s.attachments.TaskFiles(r.db, r.workspaceID, taskID)
	if err != nil {
		return taskimport.TransientFailure(err.Error())
	}
	maxBytes := s.settings.MaxFileBytes
	if task.Attachments != nil {
		for _, listed := range *task.Attachments {
			if !listed.IsHosted() {
				continue
			}
			if listed.Size != nil && *listed.Size > maxBytes {
				r.report.MissingFiles++
				continue
			}
			file, err := r.client.Attachment(r.ctx, listed.GID)
			if err != nil {
				if isKind(err, KindUnauthorized, KindRateLimited, KindHTTP) {
					return failureOf(err)
				}
				r.report.MissingFiles++
				continue
			}
			if file.DownloadURL == nil {
				r.report.MissingFiles++
				continue
			}
			downloaded, err := r.client.DownloadFile(r.ctx, *file.DownloadURL, maxBytes)
			if err != nil {
				slog.Warn("Asana file download skipped", "attachment", listed.GID, "error", err)
				r.report.MissingFiles++
				continue
			}
			name := file.Name
			if name == nil {
				name = listed.Name
			}
			fileName := downloaded.FileName
			if name != nil && taskimport.TrimSpace(*name) != "" {
				fileName = *name
			}
			switch kind, _ := taskimport.AttachOnce(r.db, s.attachments, &attached, r.workspaceID, taskID, r.userID,
				notion.SanitizeFileName(fileName), downloaded.Bytes); kind {
			case taskimport.AttachedCreated:
				r.report.FilesImported++
			case taskimport.AttachedRefused:
				r.report.MissingFiles++
			}
		}
	}

	// Dependencies between tasks of this import. Free Asana plans have none (402).
	dependencies, err := r.client.Dependencies(r.ctx, it.asanaGID)
	if err != nil {
		if !isKind(err, KindPaymentRequired, KindForbidden, KindNotFound) {
			return failureOf(err)
		}
		dependencies = nil
	}
	for _, dependency := range dependencies {
		blocker, ok := created[dependency.GID]
		if !ok {
			continue
		}
		_, err := s.tasks.AddTaskRelation(r.db, r.workspaceID, taskID, r.userID, tasks.NewRelationBlockedBy, blocker,
			r.requestID, timestamp.Now())
		if err == nil {
			r.report.DependenciesLinked++
			continue
		}
		// TaskError::Unavailable stops; a blocker deleted meanwhile, or a reverse relation someone added, does not.
		if failure := taskimport.FailureOf(err); failure.Kind == taskimport.Transient {
			return failure
		}
	}
	// Counted once, when the task is filled: a retry of the task meets the same entries.
	r.report.SkippedTimeEntries += skippedTimeEntries
	return nil
}

// timeEntryRow is a time tracking entry ready to insert; created_by is always the importer.
type timeEntryRow struct {
	// externalID is asana:<gid>.
	externalID string
	userID     id.ID
	minutes    int64
	workedOn   string
	note       string
	billable   int64
	createdAt  int64
}

// importTimeEntries imports the task's Asana time tracking entries, in Asana order, and returns the number Orbit
// cannot hold. Each entry keeps its Asana gid (external_id), so a retry, or a later import that reuses the task,
// skips the entries already written. Each batch is one transaction. A domain without time tracking (402) has
// none.
func (s *Service) importTimeEntries(r *run, asanaGID string, taskID id.ID) (uint32, error) {
	entries, err := r.client.TimeEntries(r.ctx, asanaGID)
	if err != nil {
		if isKind(err, KindPaymentRequired, KindForbidden, KindNotFound) {
			return 0, nil
		}
		return 0, failureOf(err)
	}
	now := timestamp.Now().Int64()
	var pending []timeEntryRow
	skipped := uint32(0)
	for _, entry := range entries {
		if entry.DurationMinutes == nil || *entry.DurationMinutes < 1 || *entry.DurationMinutes > tasks.MaxMinutes {
			skipped++
			continue
		}
		if entry.EnteredOn == nil {
			skipped++
			continue
		}
		workedOn, err := tasks.ParseWorkedOn(*entry.EnteredOn)
		if err != nil {
			skipped++
			continue
		}
		person := entry.Assignee
		if person == nil {
			person = entry.CreatedBy
		}
		name := "Asana user"
		var user *id.ID
		if person != nil {
			if person.Name != nil {
				name = *person.Name
			} else if person.Email != nil {
				name = *person.Email
			}
			user = importpeople.MatchAssignee(r.members, r.mapped, person.Email, name).User()
		}
		note := ""
		if entry.Description != nil {
			note = taskimport.TrimSpace(*entry.Description)
		}
		if user == nil {
			if note == "" {
				note = "**" + taskimport.EscapeMarkdown(name) + "**"
			} else {
				note = "**" + taskimport.EscapeMarkdown(name) + "**\n\n" + note
			}
		}
		createdAt := now
		if entry.CreatedAt != nil {
			if millis, ok := taskimport.ParseInstantMillis(*entry.CreatedAt); ok {
				createdAt = millis
			}
		}
		if utf8.RuneCountInString(note) > tasks.MaxNoteChars {
			note = string([]rune(note)[:tasks.MaxNoteChars])
		}
		userID := r.userID
		if user != nil {
			userID = *user
		}
		billable := int64(0)
		if entry.BillableStatus != nil && *entry.BillableStatus == "billable" {
			billable = 1
		}
		pending = append(pending, timeEntryRow{externalID: "asana:" + entry.GID, userID: userID,
			minutes: *entry.DurationMinutes, workedOn: workedOn, note: note, billable: billable, createdAt: createdAt})
	}
	if len(pending) > 0 {
		// Before the entries, so an attempt that stops between the two still turns it on.
		var projectRaw string
		if err := s.db.Pool().QueryRowContext(r.db, "SELECT project_id FROM tasks WHERE id = $1 AND workspace_id = $2",
			taskID, r.workspaceID).Scan(&projectRaw); err != nil {
			return 0, err
		}
		projectID, err := id.Parse(projectRaw)
		if err != nil {
			return 0, taskimport.ItemFailure("The task's project is invalid.")
		}
		if err := s.tasks.TurnOnTimeTracking(r.db, r.workspaceID, projectID, r.userID, r.requestID,
			timestamp.Now()); err != nil {
			return 0, err
		}
	}
	for start := 0; start < len(pending); start += itemBatch {
		batch := pending[start:min(start+itemBatch, len(pending))]
		query := db.NewSqlBuilder("INSERT INTO task_time_entries (id, workspace_id, task_id, user_id, minutes, " +
			"worked_on, note, billable, created_by, version, created_at, updated_at, external_id) VALUES ")
		for offset, entry := range batch {
			if offset > 0 {
				query.Push(", ")
			}
			query.Push("(").PushBind(id.New()).Push(", ").PushBind(r.workspaceID).Push(", ").PushBind(taskID).
				Push(", ").PushBind(entry.userID).Push(", ").PushBind(entry.minutes).Push(", ").PushBind(entry.workedOn).
				Push(", ").PushBind(entry.note).Push(", ").PushBind(entry.billable).Push(", ").PushBind(r.userID).
				Push(", 0, ").PushBind(entry.createdAt).Push(", ").PushBind(entry.createdAt).Push(", ").
				PushBind(entry.externalID).Push(")")
		}
		query.Push(" ON CONFLICT (task_id, external_id) DO NOTHING")
		tx, err := s.db.WorkspaceTransaction(r.db, r.workspaceID.String())
		if err != nil {
			return 0, err
		}
		result, err := tx.ExecContext(r.db, query.SQL(), query.Args()...)
		if err != nil {
			tx.Rollback()
			return 0, err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			tx.Rollback()
			return 0, err
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		r.report.TimeEntriesImported += uint32(min(inserted, int64(^uint32(0))))
	}
	return skipped, nil
}

// shouldStop: whether to stop before the next item; a workspace that became read-only fails the import.
func (s *Service) shouldStop(r *run) (bool, error) {
	if r.ctx.Err() != nil {
		return true, nil
	}
	if err := taskimport.EnsureWritable(r.db, r.workspaceID); err != nil {
		return false, err
	}
	var status string
	err := s.db.Pool().QueryRowContext(r.db, "SELECT status FROM asana_imports WHERE id = $1", r.importID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return status != "importing", nil
}

func (s *Service) recordOrbitID(ctx context.Context, importID id.ID, kind, asanaGID string, orbitID id.ID) error {
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE asana_import_items SET orbit_id = $1 WHERE import_id = $2 AND "+
		"kind = $3 AND asana_gid = $4", orbitID, importID, kind, asanaGID)
	return err
}

func (s *Service) failItem(ctx context.Context, importID id.ID, kind, asanaGID, message string) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE asana_import_items SET state = 'failed', error = $1, data_json = NULL "+
		"WHERE import_id = $2 AND kind = $3 AND asana_gid = $4 AND state <> 'failed'",
		taskimport.Clamp(message, 500, 2_000), importID, kind, asanaGID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE asana_imports SET failed = failed + $1, updated_at = $2 WHERE id = $3",
		changed, timestamp.Now(), importID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) touch(ctx context.Context, importID id.ID) error {
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE asana_imports SET updated_at = $1 WHERE id = $2", timestamp.Now(),
		importID)
	return err
}

func (s *Service) saveReport(r *run) error {
	_, err := s.db.Pool().ExecContext(r.db, "UPDATE asana_imports SET report_json = $1, updated_at = $2 WHERE id = $3",
		marshal(r.report), timestamp.Now(), r.importID)
	return err
}

// finish moves an open import to a final state and deletes its token.
func (s *Service) finish(ctx context.Context, importID id.ID, status string, message *string) error {
	if message != nil {
		message = ptr(taskimport.Clamp(*message, 500, 2_000))
	}
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE asana_imports SET status = $1, token_ciphertext = NULL, error = $2, "+
		"updated_at = $3 WHERE id = $4 AND status IN "+open, status, message, timestamp.Now(), importID)
	return err
}

// clientFor is client_for: the client of the stored token, or nil and why not.
func (s *Service) clientFor(ciphertext []byte) (*Client, string) {
	if s.settings.AppKey == nil {
		return nil, "The server app key is not configured."
	}
	if ciphertext == nil {
		return nil, "The Asana token was deleted."
	}
	token, err := secretbox.DecryptSecret(s.settings.AppKey, ciphertext)
	if err != nil {
		return nil, "The Asana token could not be decrypted."
	}
	client, err := NewClient(token, s.settings.Client)
	if err != nil {
		return nil, "The Asana token is invalid."
	}
	return client, ""
}

func (s *Service) enqueue(ctx context.Context, kind jobs.JobKind, importID, workspaceID id.ID) error {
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

func (s *Service) requireMember(ctx context.Context, workspaceID, userID id.ID) error {
	actor, err := access.Actor(ctx, s.db.Pool(), workspaceID, userID)
	if err != nil {
		return err
	}
	if actor == nil {
		return ErrNotFound
	}
	return nil
}

// loadItems is the items of one kind in list order, with their data.
func (s *Service) loadItems(ctx context.Context, importID id.ID, kind string) ([]item, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT asana_gid, project_gid, parent_gid, title, data_json, orbit_id, "+
		"state FROM asana_import_items WHERE import_id = $1 AND kind = $2 ORDER BY position", importID, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []item
	for rows.Next() {
		var (
			it      item
			orbitID *string
		)
		if err := rows.Scan(&it.asanaGID, &it.projectGID, &it.parentGID, &it.title, &it.dataJSON, &orbitID,
			&it.state); err != nil {
			return nil, err
		}
		if orbitID != nil {
			parsed, err := id.Parse(*orbitID)
			if err != nil {
				return nil, taskimport.FatalFailure("Stored import data is invalid.")
			}
			it.orbitID = &parsed
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

func (s *Service) loadView(ctx context.Context, workspaceID, userID, importID id.ID, withTree bool) (Import, error) {
	var (
		view                                Import
		status                              string
		treeJSON, selectionJSON, reportJSON *string
		total, done, failed                 int64
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT id, workspace_id, status, asana_user_name, tree_json, "+
		"selection_json, total, done, failed, report_json, error, created_at, updated_at FROM asana_imports "+
		"WHERE id = $1 AND workspace_id = $2 AND user_id = $3", importID, workspaceID, userID).
		Scan(&view.ID, &view.WorkspaceID, &status, &view.AsanaUserName, &treeJSON, &selectionJSON, &total, &done,
			&failed, &reportJSON, &view.Error, &view.CreatedAt, &view.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Import{}, ErrNotFound
	}
	if err != nil {
		return Import{}, err
	}
	if view.Status, err = parseStatus(status); err != nil {
		return Import{}, err
	}
	if withTree && treeJSON != nil {
		var tree Tree
		if err := json.Unmarshal([]byte(*treeJSON), &tree); err != nil {
			return Import{}, unavailable("invalid stored tree")
		}
		if tree.Workspaces == nil {
			tree.Workspaces = []TreeWorkspace{}
		}
		view.Tree = &tree
	}
	if selectionJSON != nil {
		stored := decodeReport(reportJSON)
		report := Report{CommentsImported: stored.CommentsImported, FilesImported: stored.FilesImported,
			MissingFiles: stored.MissingFiles, LinksAdded: stored.LinksAdded,
			DependenciesLinked: stored.DependenciesLinked, UnmatchedAssignees: stored.UnmatchedAssignees,
			SkippedSubtasks: stored.SkippedSubtasks, TimeEntriesImported: stored.TimeEntriesImported,
			SkippedTimeEntries: stored.SkippedTimeEntries, Failures: []FailureItem{}}
		rows, err := s.db.Pool().QueryContext(ctx, "SELECT asana_gid, kind, title, error FROM asana_import_items "+
			"WHERE import_id = $1 AND state = 'failed' ORDER BY position LIMIT $2", importID, maxFailuresListed)
		if err != nil {
			return Import{}, err
		}
		for rows.Next() {
			var (
				failure FailureItem
				message *string
			)
			if err := rows.Scan(&failure.AsanaGID, &failure.Kind, &failure.Title, &message); err != nil {
				rows.Close()
				return Import{}, err
			}
			if message != nil {
				failure.Error = *message
			}
			report.Failures = append(report.Failures, failure)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return Import{}, err
		}
		view.Report = &report
	}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT items.orbit_id FROM asana_import_items AS items "+
		"JOIN projects ON projects.id = items.orbit_id "+
		"WHERE items.import_id = $1 AND items.kind = 'project' AND projects.workspace_id = $2 "+
		"AND projects.deleted_at IS NULL ORDER BY items.position", importID, workspaceID)
	if err != nil {
		return Import{}, err
	}
	view.ProjectIDs = []id.ID{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return Import{}, err
		}
		projectID, err := id.Parse(raw)
		if err != nil {
			rows.Close()
			return Import{}, unavailable("invalid stored import")
		}
		view.ProjectIDs = append(view.ProjectIDs, projectID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Import{}, err
	}
	count := func(value int64) uint64 { return uint64(max(value, 0)) }
	view.Progress = Progress{Total: count(total), Done: count(done), Failed: count(failed)}
	return view, nil
}

func isPriorityField(name *string) bool {
	return name != nil && asciiEqualFold(taskimport.TrimSpace(*name), "priority")
}

// priority is the Orbit priority from a custom field named "Priority".
func priority(task Task) string {
	var value *string
	for _, field := range task.CustomFields {
		if !isPriorityField(field.Name) {
			continue
		}
		if field.EnumValue != nil && field.EnumValue.Name != nil {
			value = field.EnumValue.Name
		} else {
			value = field.DisplayValue
		}
		break
	}
	if value == nil {
		return "none"
	}
	switch strings.ToLower(taskimport.TrimSpace(*value)) {
	case "low":
		return "low"
	case "medium", "med":
		return "medium"
	case "high":
		return "high"
	case "urgent", "critical", "highest":
		return "urgent"
	}
	return "none"
}

// sourceAssignee is how the import assigns the task's assignee, with the name an unassigned one gets in the
// description and in Settings → Import; ok is false without an assignee.
func sourceAssignee(r *run, task Task) (importpeople.Match, string, bool) {
	assignee := task.Assignee
	if assignee == nil {
		return importpeople.Match{}, "", false
	}
	name := "unknown"
	switch {
	case assignee.Name != nil:
		name = *assignee.Name
	case assignee.Email != nil:
		name = *assignee.Email
	}
	return importpeople.MatchAssignee(r.members, r.mapped, assignee.Email, name), name, true
}

// extras is what the description carries besides the task's notes: (name, value) fields and (name, url) links.
type extras struct {
	fields        [][2]string
	assignee      *string
	otherProjects []string
	links         [][2]string
}

// description is the description: rich text as BlockNote blocks, or plain notes as markdown when the task has no
// rich text. Either way followed by the extras. The blocks are nil when the description is markdown or empty.
func description(task Task, e extras) (string, []any) {
	var rich []any
	if task.HTMLNotes != nil {
		rich = HTMLToBlocks(*task.HTMLNotes)
	}
	notes := ""
	if task.Notes != nil {
		notes = taskimport.TrimSpace(*task.Notes)
	}
	if len(rich) == 0 && notes != "" {
		var markdown strings.Builder
		markdown.WriteString(notes)
		if e.assignee != nil {
			markdown.WriteString("\n\nAsana assignee: " + *e.assignee)
		}
		if len(e.otherProjects) > 0 {
			markdown.WriteString("\n\nAlso in Asana projects: " + strings.Join(e.otherProjects, ", "))
		}
		if len(e.fields) > 0 {
			markdown.WriteString("\n\n**Fields**\n")
			for _, field := range e.fields {
				markdown.WriteString("\n- " + field[0] + ": " + field[1])
			}
		}
		if len(e.links) > 0 {
			markdown.WriteString("\n\n**Attachments**\n")
			for _, l := range e.links {
				name := strings.NewReplacer("[", "", "]", "").Replace(l[0])
				markdown.WriteString("\n- [" + name + "](<" + l[1] + ">)")
			}
		}
		return markdown.String(), nil
	}
	blocks := rich
	if e.assignee != nil {
		blocks = append(blocks, paragraph([]any{text("Asana assignee: " + *e.assignee)}))
	}
	if len(e.otherProjects) > 0 {
		blocks = append(blocks, paragraph([]any{text("Also in Asana projects: " + strings.Join(e.otherProjects, ", "))}))
	}
	if len(e.fields) > 0 {
		blocks = append(blocks, paragraph([]any{bold("Fields")}))
		for _, field := range e.fields {
			blocks = append(blocks, bullet([]any{text(field[0] + ": " + field[1])}))
		}
	}
	if len(e.links) > 0 {
		blocks = append(blocks, paragraph([]any{bold("Attachments")}))
		for _, l := range e.links {
			blocks = append(blocks, bullet([]any{link(l[1], l[0])}))
		}
	}
	if len(blocks) == 0 {
		return "", nil
	}
	return "", blocks
}
