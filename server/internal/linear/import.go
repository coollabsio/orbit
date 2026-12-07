package linear

// A member pastes a Linear personal API key, a linear.scan job lists the teams it can see, the member
// picks teams, and a linear.import job copies each team into a new Orbit project.
//
// State machine (linear_imports.status), as for Asana imports: scanning → ready → queued → importing → completed;
// any active state can become failed or cancelled, and a ready import that is not started within 24 hours becomes
// expired. The key is stored only as ciphertext under the app key and is wiped (NULL) in every final state.
//
// Jobs carry only the import id. Progress lives in linear_import_items, so a restarted job continues where it
// stopped, and every step converges on a second run:
//   - Phase A, per selected team: create the Orbit project (its id recorded first), map the workflow states to
//     statuses (same name reuses), and list its issues and their relations as items, one page at a time. Each page
//     is stored with the cursor of the next one. Phases B and C run for each page as soon as it is stored.
//   - Phase B, per issue: create the Orbit task (its id recorded first) under its parent when the parent is in the
//     same team, was created, and is less than MaxSubIssueDepth levels deep. An issue whose parent is not created
//     yet waits; once every team is listed it starts a new tree.
//   - Phase C, per issue: uploaded files (downloaded with the key, attached, and their URLs in the description
//     rewritten), then comments (skipping as many as the importer already wrote).
//   - Phase D, per relation: blocks, related and duplicate relations between imported issues. A relation Orbit
//     cannot hold is skipped and counted.
//
// An issue that fails is recorded and the import continues; a revoked key fails the import. What was imported
// before a failure or cancellation stays. A later import of the same team reuses what a finished earlier import in
// the workspace made.
//
// Database writes of a run use a context without the job's cancellation (the job's cancellation does not cancel
// them); the job's ctx stops the Linear requests and tells shutdown apart.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/httpx"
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
	ScanJob   = "linear.scan"
	ImportJob = "linear.import"
)

const (
	// MaxSubIssueDepth is the sub-issue levels kept below a top-level issue; a deeper issue starts a new tree.
	MaxSubIssueDepth = 5
	// ReadyTTL: a scanned import waits this long for "start" before its key is deleted.
	ReadyTTL = 24 * time.Hour
	// stalledAfter: an active import that made no progress for this long is failed by the cleanup.
	stalledAfter      = 24 * time.Hour
	maxTokenChars     = 1_024
	maxFailuresListed = 200
	maxListedImports  = 20
	active            = "('scanning', 'queued', 'importing')"
	open              = "('scanning', 'ready', 'queued', 'importing')"
	// progressInterval is how often a running import writes a rate-limit wait.
	progressInterval = 2 * time.Second
)

var tables = taskimport.Tables{Imports: "linear_imports", Items: "linear_import_items", SourceID: "linear_id",
	ProjectKind: "team", TaskKind: "issue"}

// loadItems filters.
const (
	itemsAll     = ""
	itemsPending = " AND item.state = 'pending'"
	itemsCreated = " AND item.state = 'created'"
	// itemsReady: pending issues whose parent is settled: none, or listed and no longer pending.
	itemsReady = " AND item.state = 'pending' AND (item.parent_id IS NULL OR EXISTS (" +
		"SELECT 1 FROM linear_import_items AS parent WHERE parent.import_id = item.import_id " +
		"AND parent.kind = 'issue' AND parent.linear_id = item.parent_id AND parent.state <> 'pending'))"
)

func ScanJobKind() jobs.JobKind   { return taskimport.JobKind(ScanJob) }
func ImportJobKind() jobs.JobKind { return taskimport.JobKind(ImportJob) }

// Settings is LinearImportSettings.
type Settings struct {
	// Client is the Linear client settings for scan and import jobs (endpoint, request rate).
	Client ClientConfig
	// AppKey is the server app key; without it no import can store its key.
	AppKey *[32]byte
	// MaxFileBytes is the largest file the import downloads (the upload limit).
	MaxFileBytes uint64
}

// Service is LinearImportService.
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

// Errors of the import API (LinearImportError). Any other error is Unavailable (a 500).
var (
	ErrNotFound          = errors.New("import not found")
	ErrAppKeyMissing     = errors.New("the app key is not configured")
	ErrTokenInvalid      = errors.New("the Linear API key is invalid")
	ErrLinearUnavailable = errors.New("Linear is unavailable")
	ErrInProgress        = errors.New("another import is in progress")
	ErrStateConflict     = errors.New("the import is not in a state that allows this")
)

// InvalidError is LinearImportError::Invalid.
type InvalidError struct{ Field string }

func (e *InvalidError) Error() string { return "invalid input: " + e.Field }

func unavailable(message string) error {
	return errors.New("import storage is unavailable: " + message)
}

// Status is linear_imports.status.
type Status string

const (
	StatusScanning  Status = "scanning"
	StatusReady     Status = "ready"
	StatusQueued    Status = "queued"
	StatusImporting Status = "importing"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
	StatusCancelled Status = "cancelled"
	StatusExpired   Status = "expired"
)

func parseStatus(value string) (Status, error) {
	switch status := Status(value); status {
	case StatusScanning, StatusReady, StatusQueued, StatusImporting, StatusCompleted, StatusFailed, StatusCancelled,
		StatusExpired:
		return status, nil
	}
	return "", unavailable("unknown import status")
}

type Progress struct {
	// Total is the issues found so far (sub-issues included); grows while teams are listed.
	Total uint64 `json:"total"`
	// Done is the issues imported with their files and comments.
	Done uint64 `json:"done"`
	// Failed is the issues, teams and relations that could not be imported.
	Failed uint64 `json:"failed"`
	// Expected is the issues the selected teams had when they were scanned: the goal of the reading stage.
	Expected uint64 `json:"expected"`
	// Read is the issues read from Linear so far, the team being read included.
	Read uint64 `json:"read"`
	// Created is the tasks created so far.
	Created uint64 `json:"created"`
	// Stage is what the job does now; null before the start and once the import ended.
	Stage *Stage `json:"stage"`
}

// Stage is LinearImportStage: the steps of a running import, in order.
type Stage string

const (
	StageReading  Stage = "reading"
	StageCreating Stage = "creating"
	StageDetails  Stage = "details"
	StageLinking  Stage = "linking"
)

// FailureItem is LinearImportFailure: a team, issue or relation the import could not create or fill.
type FailureItem struct {
	LinearID string `json:"linear_id"`
	// Kind is team, issue or relation.
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Error string `json:"error"`
}

// Report is LinearImportReport: what the import carried over besides the issues themselves.
type Report struct {
	CommentsImported   uint32        `json:"comments_imported"`
	FilesImported      uint32        `json:"files_imported"`
	MissingFiles       uint32        `json:"missing_files"`
	LinksAdded         uint32        `json:"links_added"`
	RelationsLinked    uint32        `json:"relations_linked"`
	RelationsSkipped   uint32        `json:"relations_skipped"`
	UnmatchedAssignees uint32        `json:"unmatched_assignees"`
	DetachedSubIssues  uint32        `json:"detached_sub_issues"`
	Failures           []FailureItem `json:"failures"`
}

// storedReport is the report's counts as linear_imports.report_json keeps them.
type storedReport struct {
	CommentsImported   uint32 `json:"comments_imported"`
	FilesImported      uint32 `json:"files_imported"`
	MissingFiles       uint32 `json:"missing_files"`
	LinksAdded         uint32 `json:"links_added"`
	RelationsLinked    uint32 `json:"relations_linked"`
	RelationsSkipped   uint32 `json:"relations_skipped"`
	UnmatchedAssignees uint32 `json:"unmatched_assignees"`
	DetachedSubIssues  uint32 `json:"detached_sub_issues"`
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

// Import is LinearImport. It never contains the key.
type Import struct {
	ID          id.ID  `json:"id"`
	WorkspaceID id.ID  `json:"workspace_id"`
	Status      Status `json:"status"`
	// LinearUserName is the Linear user the key belongs to.
	LinearUserName *string  `json:"linear_user_name"`
	Progress       Progress `json:"progress"`
	// WaitingUntil is set while a Linear rate limit pauses the import: when it goes on.
	WaitingUntil *timestamp.Millis `json:"waiting_until"`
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
	TeamIDs []string `json:"team_ids"`
}

// storedTeam is a team item's data: its key at start, then the status of each workflow state and how far its
// issues are listed.
type storedTeam struct {
	Key string `json:"key"`
	// States are (state id, status id) pairs.
	States [][2]string `json:"states"`
	// Cursor is where the next page of issues starts.
	Cursor *string `json:"cursor"`
	// Listed: every page of issues is stored.
	Listed bool `json:"listed"`
}

func (t storedTeam) encoded() string {
	if t.States == nil {
		t.States = [][2]string{}
	}
	return marshal(t)
}

// storedRelation is a relation item's data: IssueID is the source (the blocker, or the duplicate).
type storedRelation struct {
	Kind      string `json:"kind"`
	IssueID   string `json:"issue_id"`
	RelatedID string `json:"related_id"`
}

type item struct {
	linearID string
	teamID   string
	parentID *string
	title    string
	orbitID  *id.ID
	state    string
}

// failureOf is the Failure of a LinearError, and FailureOf for any other error.
func failureOf(err error) *taskimport.Failure {
	var linear *Error
	if !errors.As(err, &linear) {
		return taskimport.FailureOf(err)
	}
	switch linear.Kind {
	case KindUnauthorized:
		return taskimport.FatalFailure("The Linear API key was revoked or is no longer valid.")
	case KindForbidden:
		return taskimport.FatalFailure("The Linear API key lost access to a selected team.")
	case KindRateLimited, KindHTTP:
		return taskimport.TransientFailure(linear.Error())
	case KindAPI:
		if linear.Status >= 500 {
			return taskimport.TransientFailure(linear.Error())
		}
	}
	return taskimport.ItemFailure(linear.Error())
}

func isItem(err error) (string, bool) {
	var failure *taskimport.Failure
	if errors.As(err, &failure) && failure.Kind == taskimport.Item {
		return failure.Message, true
	}
	return "", false
}

// teamContext is the Orbit side of one imported team, built from its item.
type teamContext struct {
	projectID id.ID
	// states maps state id → status id.
	states map[string]id.ID
	// openStatus is the status of an issue whose state has no status.
	openStatus id.ID
	// labels maps lowercase name → label id.
	labels map[string]id.ID
	// milestones maps Orbit name (<Linear project> / <milestone>) → milestone id.
	milestones map[string]id.ID
	// cycles maps Linear cycle number → cycle id; nil when the cycle overlaps one the project had.
	cycles map[int64]*id.ID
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
	// mapped maps name key → member of the Linear people an admin mapped (Settings → Import).
	mapped map[string]id.ID
	teams  map[string]*teamContext
}

func marshal(v any) string {
	encoded, err := jsonx.Marshal(v)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// Create validates key with Linear (viewer), stores it encrypted and queues the scan. A member has at most one
// active Linear import; their unstarted scans in this workspace are cancelled (their keys deleted).
func (s *Service) Create(ctx context.Context, workspaceID, userID id.ID, key string) (Import, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return Import{}, err
	}
	appKey := s.settings.AppKey
	if appKey == nil {
		return Import{}, ErrAppKeyMissing
	}
	key = taskimport.TrimSpace(key)
	if key == "" || len([]rune(key)) > maxTokenChars || !asciiGraphic(key) {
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
	client, err := NewClient(key, validation)
	if err != nil {
		return Import{}, ErrTokenInvalid
	}
	viewer, err := client.Viewer(ctx)
	if err != nil {
		if kind, ok := kindOf(err); ok && (kind == KindUnauthorized || kind == KindConfig) {
			return Import{}, ErrTokenInvalid
		}
		slog.Warn("Linear key validation failed", "error", err)
		return Import{}, ErrLinearUnavailable
	}
	name := viewer.Name
	if name == nil {
		name = viewer.DisplayName
	}
	var userName *string
	if name != nil && taskimport.TrimSpace(*name) != "" {
		clamped := taskimport.Clamp(taskimport.TrimSpace(*name), 200, 800)
		userName = &clamped
	}
	ciphertext, err := secretbox.EncryptSecret(appKey, key)
	if err != nil {
		return Import{}, unavailable("key encryption failed")
	}

	importID := id.New()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Import{}, err
	}
	defer tx.Rollback()
	var running int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM linear_imports WHERE user_id = $1 AND status IN "+active,
		userID).Scan(&running); err != nil {
		return Import{}, err
	}
	if running > 0 {
		return Import{}, ErrInProgress
	}
	if _, err := tx.ExecContext(ctx, "UPDATE linear_imports SET status = 'cancelled', token_ciphertext = NULL, "+
		"updated_at = $1 WHERE user_id = $2 AND workspace_id = $3 AND status = 'ready'",
		now, userID, workspaceID); err != nil {
		return Import{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO linear_imports (id, workspace_id, user_id, status, token_ciphertext, "+
		"linear_user_name, created_at, updated_at) VALUES ($1, $2, $3, 'scanning', $4, $5, $6, $7)",
		importID, workspaceID, userID, ciphertext, userName, now, now); err != nil {
		return Import{}, err
	}
	if err := tx.Commit(); err != nil {
		return Import{}, err
	}
	if err := s.enqueue(ctx, ScanJobKind(), importID, workspaceID, now); err != nil {
		if err := s.finish(ctx, importID, "failed", ptr("The scan could not be queued.")); err != nil {
			return Import{}, err
		}
		return Import{}, err
	}
	return s.Get(ctx, workspaceID, userID, importID, false)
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

// List is the member's recent imports in this workspace, newest first (no trees).
func (s *Service) List(ctx context.Context, workspaceID, userID id.ID) ([]Import, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return nil, err
	}
	if _, err := s.ExpireStale(ctx, timestamp.Now()); err != nil {
		return nil, err
	}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT id FROM linear_imports WHERE workspace_id = $1 AND user_id = $2 "+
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

// Start plans the import of the selected teams and queues the import job. Every id must be a team of the scan
// tree.
func (s *Service) Start(ctx context.Context, workspaceID, userID, importID id.ID, teamIDs []string) (Import, error) {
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
	err := s.db.Pool().QueryRowContext(ctx, "SELECT status, tree_json FROM linear_imports WHERE id = $1 AND "+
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
	var teams []Team
	for _, teamID := range teamIDs {
		team, ok := tree.team(teamID)
		if !ok {
			return Import{}, &InvalidError{Field: "team_ids"}
		}
		if !seen[teamID] {
			seen[teamID] = true
			teams = append(teams, team)
		}
	}
	if len(teams) == 0 || len(teams) > MaxTeams {
		return Import{}, &InvalidError{Field: "team_ids"}
	}
	selection := storedSelection{TeamIDs: []string{}}
	var expected uint64
	for _, team := range teams {
		selection.TeamIDs = append(selection.TeamIDs, team.ID)
		expected += team.IssueCount
	}

	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Import{}, err
	}
	defer tx.Rollback()
	var running int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM linear_imports WHERE user_id = $1 AND id <> $2 AND "+
		"status IN "+active, userID, importID).Scan(&running); err != nil {
		return Import{}, err
	}
	if running > 0 {
		return Import{}, ErrInProgress
	}
	result, err := tx.ExecContext(ctx, "UPDATE linear_imports SET status = 'queued', selection_json = $1, total = 0, "+
		"done = 0, failed = 0, report_json = $2, updated_at = $3, started_at = $3, expected = $5 "+
		"WHERE id = $4 AND status = 'ready' AND token_ciphertext IS NOT NULL",
		marshal(selection), marshal(storedReport{}), now, importID, int64(min(expected, math.MaxInt64)))
	if err != nil {
		return Import{}, err
	}
	if updated, err := result.RowsAffected(); err != nil {
		return Import{}, err
	} else if updated != 1 {
		return Import{}, ErrStateConflict
	}
	for position, team := range teams {
		if _, err := tx.ExecContext(ctx, "INSERT INTO linear_import_items (import_id, kind, linear_id, team_id, "+
			"position, title, data_json) VALUES ($1, 'team', $2, $3, $4, $5, $6)",
			importID, team.ID, team.ID, int64(position), team.Name, storedTeam{Key: team.Key}.encoded()); err != nil {
			return Import{}, err
		}
	}
	if err := taskimport.ReuseEarlierProjects(ctx, tx, tables, importID, workspaceID); err != nil {
		return Import{}, err
	}
	if err := tx.Commit(); err != nil {
		return Import{}, err
	}
	if err := s.enqueue(ctx, ImportJobKind(), importID, workspaceID, now); err != nil {
		if err := s.finish(ctx, importID, "failed", ptr("The import could not be queued.")); err != nil {
			return Import{}, err
		}
		return Import{}, err
	}
	return s.Get(ctx, workspaceID, userID, importID, false)
}

// Cancel cancels an open import and deletes its key. A running job stops before its next item; what it already
// imported stays.
func (s *Service) Cancel(ctx context.Context, workspaceID, userID, importID id.ID) (Import, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return Import{}, err
	}
	result, err := s.db.Pool().ExecContext(ctx, "UPDATE linear_imports SET status = 'cancelled', token_ciphertext = NULL, "+
		"updated_at = $1 WHERE id = $2 AND workspace_id = $3 AND user_id = $4 AND status IN "+open,
		timestamp.Now(), importID, workspaceID, userID)
	if err != nil {
		return Import{}, err
	}
	updated, err := result.RowsAffected()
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
// progress for 24 hours; both lose their key. Returns the rows changed.
func (s *Service) ExpireStale(ctx context.Context, now timestamp.Millis) (int64, error) {
	readyCutoff := now.Int64() - ReadyTTL.Milliseconds()
	stalledCutoff := now.Int64() - stalledAfter.Milliseconds()
	expired, err := s.exec(ctx, "UPDATE linear_imports SET status = 'expired', token_ciphertext = NULL, "+
		"error = 'The import was not started within 24 hours.', updated_at = $1 "+
		"WHERE status = 'ready' AND updated_at < $2", now, readyCutoff)
	if err != nil {
		return 0, err
	}
	stalled, err := s.exec(ctx, "UPDATE linear_imports SET status = 'failed', token_ciphertext = NULL, "+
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
			slog.Warn("Linear import could not be finalized", "import_id", importID.String(), "error", result,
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
	return s.exec(ctx, "UPDATE linear_imports SET status = 'failed', token_ciphertext = NULL, "+
		"error = 'The import stopped after repeated errors.', updated_at = $1 "+
		"WHERE status IN "+active+" "+
		"AND EXISTS (SELECT 1 FROM jobs WHERE jobs.kind IN "+kinds+" "+
		"AND jobs.state = 'dead' AND "+importIDOfJob+" = linear_imports.id) "+
		"AND NOT EXISTS (SELECT 1 FROM jobs WHERE jobs.kind IN "+kinds+" "+
		"AND jobs.state IN ('queued', 'running') AND "+importIDOfJob+" = linear_imports.id)", timestamp.Now())
}

// RunScan is the linear.scan job: it lists the teams and stores the tree.
func (s *Service) RunScan(ctx context.Context, importID id.ID, job taskimport.JobRun) error {
	dbctx := context.WithoutCancel(ctx)
	var (
		status     string
		ciphertext []byte
	)
	err := s.db.Pool().QueryRowContext(dbctx, "SELECT status, token_ciphertext FROM linear_imports WHERE id = $1",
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
	if _, err := s.db.Pool().ExecContext(dbctx, "UPDATE linear_imports SET status = 'ready', tree_json = $1, "+
		"updated_at = $2 WHERE id = $3 AND status = 'scanning'", string(encoded), timestamp.Now(), importID); err != nil {
		return taskimport.Retryable(err)
	}
	return nil
}

// RunImport is the linear.import job.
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
		slog.Warn("Linear import will retry", "import_id", importID.String(), "error", failure.Message)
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
		"FROM linear_imports WHERE id = $1", importID).Scan(&workspaceRaw, &userRaw, &status, &ciphertext, &reportJSON)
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
	if _, err := s.db.Pool().ExecContext(dbctx, "UPDATE linear_imports SET status = 'importing', updated_at = $1 "+
		"WHERE id = $2 AND status = 'queued'", timestamp.Now(), importID); err != nil {
		return err
	}
	members, err := taskimport.MemberEmails(dbctx, s.db.Pool(), workspaceID)
	if err != nil {
		return err
	}
	mapped, err := importpeople.MappedMembers(dbctx, s.db, workspaceID, importpeople.Linear)
	if err != nil {
		return err
	}
	r := &run{ctx: ctx, db: dbctx, importID: importID, workspaceID: workspaceID, userID: userID, client: client,
		requestID: "linear-import-" + importID.String(), report: report, members: members, mapped: mapped,
		teams: map[string]*teamContext{}}
	stopWriter := s.writeProgress(dbctx, importID, client)
	outcome := s.phases(r)
	stopWriter()
	// Linear wants a longer pause than the client waits in place: run again after it, without spending one of the
	// job's few retries.
	if failure := failureOf(outcome); outcome != nil && failure.Kind == taskimport.Transient && ctx.Err() == nil {
		if wait, ok := client.RateLimitedFor(); ok {
			return s.resumeAfter(dbctx, importID, workspaceID, wait)
		}
	}
	return outcome
}

func (s *Service) phases(r *run) error {
	importID := r.importID
	// Phase A: projects, their statuses, and the issue and relation lists, with phases B and C for each page of
	// issues.
	if err := s.setStage(r.db, importID, StageReading); err != nil {
		return err
	}
	teams, err := s.loadItems(r.db, importID, "team", itemsAll)
	if err != nil {
		return err
	}
	for _, team := range teams {
		if team.state == "filled" {
			context, err := s.teamContext(r, team)
			if err != nil {
				return err
			}
			r.teams[team.linearID] = context
		}
	}
	for index, team := range teams {
		if team.state == "filled" || team.state == "failed" {
			continue
		}
		if stop, err := s.shouldStop(r); err != nil {
			return err
		} else if stop {
			return taskimport.Stopped(r.ctx)
		}
		if err := s.prepareTeam(r, team, index); err != nil {
			message, ok := isItem(failureOf(err))
			if !ok {
				return err
			}
			if err := s.failItem(r.db, importID, "team", team.linearID, message); err != nil {
				return err
			}
		}
	}

	// Phases B and C for the issues that waited for a parent.
	if stop, err := s.shouldStop(r); err != nil {
		return err
	} else if stop {
		return taskimport.Stopped(r.ctx)
	}
	if err := s.setStage(r.db, importID, StageCreating); err != nil {
		return err
	}
	if err := s.createReady(r, true); err != nil {
		return err
	}
	if err := s.setStage(r.db, importID, StageDetails); err != nil {
		return err
	}
	if err := s.fillCreated(r); err != nil {
		return err
	}

	// Phase D: relations between the imported issues.
	if err := s.setStage(r.db, importID, StageLinking); err != nil {
		return err
	}
	created, err := s.createdTasks(r.db, importID)
	if err != nil {
		return err
	}
	relations, err := s.loadItems(r.db, importID, "relation", itemsAll)
	if err != nil {
		return err
	}
	for _, relation := range relations {
		if relation.state != "pending" {
			continue
		}
		if stop, err := s.shouldStop(r); err != nil {
			return err
		} else if stop {
			if err := s.saveReport(r); err != nil {
				return err
			}
			return taskimport.Stopped(r.ctx)
		}
		if err := s.link(r, relation, created); err != nil {
			if message, ok := isItem(failureOf(err)); ok {
				if err := s.failItem(r.db, importID, "relation", relation.linearID, message); err != nil {
					return err
				}
				continue
			}
			if err := s.saveReport(r); err != nil {
				return err
			}
			return err
		}
		if _, err := s.db.Pool().ExecContext(r.db, "UPDATE linear_import_items SET state = 'filled' "+
			"WHERE import_id = $1 AND kind = 'relation' AND linear_id = $2", importID, relation.linearID); err != nil {
			return err
		}
		if err := s.saveReport(r); err != nil {
			return err
		}
	}

	_, err = s.db.Pool().ExecContext(r.db, "UPDATE linear_imports SET status = 'completed', token_ciphertext = NULL, "+
		"stage = NULL, reading = 0, waiting_until = NULL, updated_at = $1 WHERE id = $2 AND status = 'importing'",
		timestamp.Now(), importID)
	return err
}

// resumeAfter queues the next run of the import job after wait and shows the wait.
func (s *Service) resumeAfter(ctx context.Context, importID, workspaceID id.ID, wait time.Duration) error {
	at := timestamp.FromMillis(timestamp.Now().Int64() + min(wait.Milliseconds(), math.MaxInt64/2))
	if _, err := s.db.Pool().ExecContext(ctx, "UPDATE linear_imports SET waiting_until = $1 WHERE id = $2 AND "+
		"status = 'importing'", at, importID); err != nil {
		return err
	}
	if err := s.enqueue(ctx, ImportJobKind(), importID, workspaceID, at); err != nil {
		return taskimport.TransientFailure(err.Error())
	}
	slog.Info("Linear import waits for the rate limit", "import_id", importID.String(), "wait_s", int64(wait.Seconds()))
	return nil
}

func (s *Service) setStage(ctx context.Context, importID id.ID, stage Stage) error {
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE linear_imports SET stage = $1 WHERE id = $2", string(stage), importID)
	return err
}

// writeProgress stores, every progressInterval while the run lasts, when a Linear rate limit lets the import go
// on. Best effort: a failed write waits for the next tick. The returned function stops it.
func (s *Service) writeProgress(ctx context.Context, importID id.ID, client *Client) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var written **int64
		ticker := time.NewTicker(progressInterval)
		defer ticker.Stop()
		for first := true; ; first = false {
			if !first {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
			var waitingUntil *int64
			if wait, ok := client.RateLimitWait(); ok {
				// whole seconds, so a steady wait is not rewritten on every tick
				at := timestamp.Now().Int64() + min(wait.Milliseconds(), math.MaxInt64/2)
				at -= at % 1_000
				waitingUntil = &at
			}
			if written != nil && equalPtr(*written, waitingUntil) {
				continue
			}
			if _, err := s.db.Pool().ExecContext(ctx, "UPDATE linear_imports SET waiting_until = $1 WHERE id = $2 "+
				"AND status = 'importing'", waitingUntil, importID); err != nil {
				slog.Debug("Linear import progress not written", "import_id", importID.String(), "error", err)
				continue
			}
			written = &waitingUntil
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func equalPtr(a, b *int64) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }

// prepareTeam is phase A for one team: the Orbit project, a status per workflow state, and the items.
func (s *Service) prepareTeam(r *run, team item, index int) error {
	var stored storedTeam
	s.itemData(r.db, r.importID, "team", team.linearID, &stored)
	projectID := id.New()
	if team.orbitID != nil {
		projectID = *team.orbitID
	} else if err := s.recordOrbitID(r.db, r.importID, "team", team.linearID, projectID); err != nil {
		return err
	}
	keySource := stored.Key
	if taskimport.TrimSpace(keySource) == "" {
		keySource = team.title
	}
	if err := taskimport.EnsureProject(r.db, s.db, s.tasks, taskimport.NewProject{ID: projectID,
		WorkspaceID: r.workspaceID, UserID: r.userID, Name: team.title, FallbackName: "Linear team",
		KeyBase: taskimport.ProjectKeyBase(keySource, "LIN"),
		Color:   taskimport.ProjectColors[index%len(taskimport.ProjectColors)], RequestID: r.requestID}); err != nil {
		return err
	}
	if _, err := s.db.Pool().ExecContext(r.db, "UPDATE linear_import_items SET state = 'created' WHERE import_id = $1 "+
		"AND kind = 'team' AND linear_id = $2 AND state = 'pending'", r.importID, team.linearID); err != nil {
		return err
	}

	states, err := r.client.States(r.ctx, team.linearID)
	if err != nil {
		return err
	}
	sort.SliceStable(states, func(i, j int) bool { return states[i].Position < states[j].Position })
	statuses, err := taskimport.ProjectStatuses(r.db, s.db.Pool(), projectID)
	if err != nil {
		return err
	}
	mapped := make([][2]string, 0, len(states))
	for _, state := range states {
		name := "Untitled state"
		if state.Name != nil {
			if clamped := taskimport.Clamp(taskimport.TrimSpace(*state.Name), 100, 100); clamped != "" {
				name = clamped
			}
		}
		category := stateCategory(state.Kind)
		var statusID *id.ID
		for _, existing := range statuses {
			if !sameStatusName(existing.Name, name) {
				continue
			}
			if existing.Category == "duplicate" {
				// Orbit's Duplicate status is entered only through a duplicate relation (phase D), so Linear's
				// "Duplicate" state lands on a cancelled status until then.
				for _, cancelled := range statuses {
					if cancelled.Category == "cancelled" {
						statusID = &cancelled.ID
						break
					}
				}
			} else {
				statusID = &existing.ID
			}
			break
		}
		if statusID == nil {
			color := taskimport.CategoryColor(category)
			if state.Color != nil && isHexColor(*state.Color) {
				color = *state.Color
			}
			status, err := s.tasks.CreateStatus(r.db, r.workspaceID, projectID, r.userID, name, "", color, category,
				nil, r.requestID, timestamp.Now())
			if err != nil {
				return err
			}
			statuses = append(statuses, taskimport.Status{ID: status.ID, Name: name, Category: category})
			statusID = &status.ID
		}
		mapped = append(mapped, [2]string{state.ID, statusID.String()})
	}
	stored.States = mapped
	if _, err := s.db.Pool().ExecContext(r.db, "UPDATE linear_import_items SET data_json = $1 WHERE import_id = $2 "+
		"AND kind = 'team' AND linear_id = $3", stored.encoded(), r.importID, team.linearID); err != nil {
		return err
	}
	team.orbitID = &projectID
	context, err := s.teamContext(r, team)
	if err != nil {
		return err
	}
	r.teams[team.linearID] = context
	listed, err := s.listIssues(r, team.linearID, &stored)
	if err != nil || !listed {
		return err
	}
	if _, err := s.db.Pool().ExecContext(r.db, "UPDATE linear_import_items SET state = 'filled' WHERE import_id = $1 "+
		"AND kind = 'team' AND linear_id = $2", r.importID, team.linearID); err != nil {
		return err
	}
	return s.touch(r.db, r.importID)
}

// listIssues lists the team's issues (trashed ones left out) and their relations as pending items, one page at a
// time from the stored cursor. Each page is stored with the next cursor in one transaction, then its tasks are
// created and filled. An item already listed keeps its place. Returns false when the run stopped before the last
// page.
func (s *Service) listIssues(r *run, teamID string, stored *storedTeam) (bool, error) {
	for !stored.Listed {
		if stop, err := s.shouldStop(r); err != nil {
			return false, err
		} else if stop {
			return false, taskimport.Stopped(r.ctx)
		}
		issues, next, err := r.client.IssuePage(r.ctx, teamID, stored.Cursor)
		if err != nil {
			return false, err
		}
		if next != nil {
			stored.Cursor = next
		} else {
			stored.Listed = true
		}
		if err := s.storePage(r, teamID, stored, issues); err != nil {
			return false, err
		}
		if err := s.createReady(r, false); err != nil {
			return false, err
		}
		if err := s.fillCreated(r); err != nil {
			return false, err
		}
	}
	return true, nil
}

// storePage stores one page of issues and relations, the team's cursor and the new total in one transaction.
func (s *Service) storePage(r *run, teamID string, stored *storedTeam, issues []Issue) error {
	ctx := r.db
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var inserted int64
	for _, issue := range issues {
		if issue.Trashed != nil && *issue.Trashed {
			continue
		}
		var parentID *string
		if issue.Parent != nil {
			parentID = &issue.Parent.ID
		}
		result, err := tx.ExecContext(ctx, "INSERT INTO linear_import_items (import_id, kind, linear_id, team_id, "+
			"parent_id, position, title, data_json) VALUES ($1, 'issue', $2, $3, $4, "+
			"(SELECT COALESCE(MAX(position) + 1, 0) FROM linear_import_items WHERE import_id = $5), $6, $7) "+
			"ON CONFLICT (import_id, kind, linear_id) DO NOTHING",
			r.importID, issue.ID, teamID, parentID, r.importID, taskimport.Clamp(issueLabel(issue), 500, 2_000),
			marshal(issue.stored()))
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		inserted += count
		for _, relation := range issue.Relations.Nodes {
			if relation.Kind == nil || relation.RelatedIssue == nil {
				continue
			}
			data := storedRelation{Kind: *relation.Kind, IssueID: issue.ID, RelatedID: relation.RelatedIssue.ID}
			if _, err := tx.ExecContext(ctx, "INSERT INTO linear_import_items (import_id, kind, linear_id, team_id, "+
				"position, title, data_json) VALUES ($1, 'relation', $2, $3, "+
				"(SELECT COALESCE(MAX(position) + 1, 0) FROM linear_import_items WHERE import_id = $4), $5, $6) "+
				"ON CONFLICT (import_id, kind, linear_id) DO NOTHING",
				r.importID, relation.ID, teamID, r.importID,
				taskimport.Clamp(issueLabel(issue)+" "+*relation.Kind, 500, 2_000), marshal(data)); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE linear_import_items SET data_json = $1 WHERE import_id = $2 AND "+
		"kind = 'team' AND linear_id = $3", stored.encoded(), r.importID, teamID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE linear_imports SET total = total + $1, updated_at = $2 WHERE id = $3",
		inserted, timestamp.Now(), r.importID); err != nil {
		return err
	}
	if err := taskimport.ReuseEarlierTasks(ctx, tx, tables, r.importID, r.workspaceID); err != nil {
		return err
	}
	return tx.Commit()
}

// createReady is phase B: creates the task of each pending issue whose parent is settled, in list order, until no
// more can be created. Before allListed, an issue whose parent is not created yet waits for a later page; after
// it, only a parent cycle (impossible in Linear, but the data is external) can wait, and its first issue starts a
// new tree.
func (s *Service) createReady(r *run, allListed bool) error {
	breakCycle := false
	for {
		progressed, waiting := false, false
		// before every team is listed, only the issues that need not wait, so a long list of waiting issues is
		// not checked again on every page
		filter := itemsReady
		if allListed {
			filter = itemsPending
		}
		items, err := s.loadItems(r.db, r.importID, "issue", filter)
		if err != nil {
			return err
		}
		for _, it := range items {
			if stop, err := s.shouldStop(r); err != nil {
				return err
			} else if stop {
				if err := s.saveReport(r); err != nil {
					return err
				}
				return taskimport.Stopped(r.ctx)
			}
			parent, wait, err := s.parentTask(r.db, r.importID, &it, allListed)
			if err != nil {
				return err
			}
			if wait {
				if !breakCycle {
					waiting = true
					continue
				}
				breakCycle = false
				if err := s.detach(r.db, r.importID, &it); err != nil {
					return err
				}
				parent = nil
			}
			if err := s.createTask(r, &it, parent); err != nil {
				message, ok := isItem(failureOf(err))
				if !ok {
					if err := s.saveReport(r); err != nil {
						return err
					}
					return err
				}
				if err := s.failItem(r.db, r.importID, "issue", it.linearID, message); err != nil {
					return err
				}
			}
			progressed = true
		}
		if !allListed {
			// the tasks just created may be the parents of more ready issues
			if !progressed {
				break
			}
		} else if !waiting {
			break
		} else {
			breakCycle = !progressed
		}
	}
	return s.saveReport(r)
}

// parentTask is the Orbit parent of a pending issue: wait while its parent is not created yet; else the task to
// create it under, or nil for the top level (no parent, a parent in another team, not imported, failed, or too
// deep; the item's parent is then cleared).
func (s *Service) parentTask(ctx context.Context, importID id.ID, it *item, allListed bool) (*id.ID, bool, error) {
	if it.parentID == nil {
		return nil, false, nil
	}
	parentID := *it.parentID
	var (
		teamID, state string
		orbitID       *string
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT team_id, orbit_id, state FROM linear_import_items "+
		"WHERE import_id = $1 AND kind = 'issue' AND linear_id = $2", importID, parentID).Scan(&teamID, &orbitID, &state)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	var task *id.ID
	switch {
	case !found && !allListed:
		return nil, true, nil
	case !found, teamID != it.teamID:
	case state == "pending":
		return nil, true, nil
	case state == "created" || state == "filled":
		if orbitID != nil {
			if parsed, err := id.Parse(*orbitID); err == nil {
				task = &parsed
			}
		}
	}
	if task != nil {
		depth, err := s.depth(ctx, importID, parentID)
		if err != nil {
			return nil, false, err
		}
		if depth < MaxSubIssueDepth {
			return task, false, nil
		}
	}
	return nil, false, s.detach(ctx, importID, it)
}

// depth is how many levels below the top of its tree the issue is, counted up to MaxSubIssueDepth.
func (s *Service) depth(ctx context.Context, importID id.ID, linearID string) (int, error) {
	depth := 0
	current := linearID
	for depth < MaxSubIssueDepth {
		var parent *string
		err := s.db.Pool().QueryRowContext(ctx, "SELECT parent_id FROM linear_import_items "+
			"WHERE import_id = $1 AND kind = 'issue' AND linear_id = $2", importID, current).Scan(&parent)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && parent == nil) {
			break
		}
		if err != nil {
			return 0, err
		}
		depth++
		current = *parent
	}
	return depth, nil
}

// detach makes a pending issue start a new tree.
func (s *Service) detach(ctx context.Context, importID id.ID, it *item) error {
	if _, err := s.db.Pool().ExecContext(ctx, "UPDATE linear_import_items SET parent_id = NULL "+
		"WHERE import_id = $1 AND kind = 'issue' AND linear_id = $2", importID, it.linearID); err != nil {
		return err
	}
	it.parentID = nil
	return nil
}

// fillCreated is phase C for each created task: files and comments.
func (s *Service) fillCreated(r *run) error {
	items, err := s.loadItems(r.db, r.importID, "issue", itemsCreated)
	if err != nil {
		return err
	}
	for _, it := range items {
		if stop, err := s.shouldStop(r); err != nil {
			return err
		} else if stop {
			if err := s.saveReport(r); err != nil {
				return err
			}
			return taskimport.Stopped(r.ctx)
		}
		if err := s.fillTask(r, it); err != nil {
			message, ok := isItem(failureOf(err))
			if !ok {
				if err := s.saveReport(r); err != nil {
					return err
				}
				return err
			}
			if err := s.failItem(r.db, r.importID, "issue", it.linearID, message); err != nil {
				return err
			}
			if err := s.saveReport(r); err != nil {
				return err
			}
			continue
		}
		if _, err := s.db.Pool().ExecContext(r.db, "UPDATE linear_import_items SET state = 'filled', data_json = NULL, "+
			"error = NULL WHERE import_id = $1 AND kind = 'issue' AND linear_id = $2", r.importID, it.linearID); err != nil {
			return err
		}
		if _, err := s.db.Pool().ExecContext(r.db, "UPDATE linear_imports SET done = done + 1, updated_at = $1 "+
			"WHERE id = $2", timestamp.Now(), r.importID); err != nil {
			return err
		}
		if err := s.saveReport(r); err != nil {
			return err
		}
	}
	return nil
}

// teamContext is the statuses and labels of a team whose phase A finished.
func (s *Service) teamContext(r *run, team item) (*teamContext, error) {
	if team.orbitID == nil {
		return nil, taskimport.FatalFailure("Stored import data is invalid.")
	}
	projectID := *team.orbitID
	var stored storedTeam
	s.itemData(r.db, r.importID, "team", team.linearID, &stored)
	statuses, err := taskimport.ProjectStatuses(r.db, s.db.Pool(), projectID)
	if err != nil {
		return nil, err
	}
	usable := map[id.ID]bool{}
	for _, status := range statuses {
		if status.Category != "duplicate" {
			usable[status.ID] = true
		}
	}
	states := map[string]id.ID{}
	for _, pair := range stored.States {
		if statusID, err := id.Parse(pair[1]); err == nil && usable[statusID] {
			states[pair[0]] = statusID
		}
	}
	var openStatus *id.ID
	for _, status := range statuses {
		if status.Category == "unstarted" && status.Name == "Todo" {
			openStatus = &status.ID
			break
		}
	}
	if openStatus == nil {
		for _, status := range statuses {
			if status.Category == "unstarted" {
				openStatus = &status.ID
				break
			}
		}
	}
	if openStatus == nil {
		return nil, taskimport.ItemFailure("The project has no open status.")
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
	return &teamContext{projectID: projectID, states: states, openStatus: *openStatus, labels: labels,
		milestones: map[string]id.ID{}, cycles: map[int64]*id.ID{}}, nil
}

func noTeam() error { return taskimport.ItemFailure("Its team could not be imported.") }

// createTask is phase B for one issue: its Orbit task, created silently under the recorded id.
func (s *Service) createTask(r *run, it *item, parent *id.ID) error {
	if _, ok := r.teams[it.teamID]; !ok {
		return noTeam()
	}
	var issue *Issue
	s.itemData(r.db, r.importID, "issue", it.linearID, &issue)
	if issue == nil {
		return taskimport.ItemFailure("The stored Linear issue is invalid.")
	}
	taskID := id.New()
	if it.orbitID != nil {
		taskID = *it.orbitID
	} else {
		if err := s.recordOrbitID(r.db, r.importID, "issue", it.linearID, taskID); err != nil {
			return err
		}
		it.orbitID = &taskID
	}
	var exists int64
	if err := s.db.Pool().QueryRowContext(r.db, "SELECT COUNT(*) FROM tasks WHERE id = $1", taskID).
		Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		detached := issue.Parent != nil && it.parentID == nil
		input, err := s.taskInput(r, it.teamID, *issue, parent, detached)
		if err != nil {
			return err
		}
		if detached {
			r.report.DetachedSubIssues++
		}
		var completedAt *timestamp.Millis
		instant := issue.CompletedAt
		if instant == nil {
			instant = issue.CanceledAt
		}
		if instant != nil {
			if millis, ok := taskimport.ParseInstantMillis(*instant); ok {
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
	if found, name, ok := sourceAssignee(r, *issue); ok && found.Kind != importpeople.ByEmail {
		if err := importpeople.Record(r.db, s.db, r.workspaceID, importpeople.Linear, name, issue.Assignee.Email,
			taskID); err != nil {
			return err
		}
	}
	if _, err := s.db.Pool().ExecContext(r.db, "UPDATE linear_import_items SET state = 'created' WHERE import_id = $1 "+
		"AND kind = 'issue' AND linear_id = $2", r.importID, it.linearID); err != nil {
		return err
	}
	return s.touch(r.db, r.importID)
}

// taskInput is the Orbit task for a Linear issue: status from its workflow state, priority, assignee by email,
// labels, due date, and a description with what Orbit has no field for.
func (s *Service) taskInput(r *run, teamID string, issue Issue, parent *id.ID, detached bool) (tasks.CreateTask, error) {
	labels := []id.ID{}
	for _, label := range issue.Labels.Nodes {
		name, ok := labelName(label)
		if !ok {
			continue
		}
		labelID, err := s.ensureLabel(r, teamID, name)
		if err != nil {
			return tasks.CreateTask{}, err
		}
		if !containsID(labels, labelID) {
			labels = append(labels, labelID)
		}
	}
	var milestoneID, cycleID *id.ID
	if issue.ProjectMilestone != nil {
		var err error
		if milestoneID, err = s.ensureMilestone(r, teamID, issue, *issue.ProjectMilestone); err != nil {
			return tasks.CreateTask{}, err
		}
	}
	if issue.Cycle != nil {
		var err error
		if cycleID, err = s.ensureCycle(r, teamID, *issue.Cycle); err != nil {
			return tasks.CreateTask{}, err
		}
	}
	team, ok := r.teams[teamID]
	if !ok {
		return tasks.CreateTask{}, noTeam()
	}
	statusID := team.openStatus
	if issue.State != nil {
		if mapped, ok := team.states[issue.State.ID]; ok {
			statusID = mapped
		}
	}
	var assignees []id.ID
	var unmatched *string
	if found, name, ok := sourceAssignee(r, issue); ok {
		if user := found.User(); user != nil {
			assignees = append(assignees, *user)
		}
		if found.Kind == importpeople.Unmatched {
			r.report.UnmatchedAssignees++
			unmatched = &name
		}
	}
	issueLinks := links(r.client, issue)
	r.report.LinksAdded += uint32(min(len(issueLinks), math.MaxUint32))
	title := ""
	if issue.Title != nil {
		title = taskimport.Clamp(taskimport.TrimSpace(*issue.Title), 500, 500)
	}
	if title == "" {
		title = "Untitled issue"
	}
	body := ""
	if issue.Description != nil {
		body = *issue.Description
	}
	var sourceURL *string
	if issue.URL != nil && strings.HasPrefix(*issue.URL, "https://") && len(*issue.URL) <= 2_048 {
		sourceURL = issue.URL
	}
	var dueAt *timestamp.Millis
	if issue.DueDate != nil {
		if millis, ok := taskimport.ParseDateMillis(*issue.DueDate); ok {
			dueAt = ptr(timestamp.FromMillis(millis))
		}
	}
	var points *int64
	if issue.Estimate != nil {
		points = estimate(float64(*issue.Estimate))
	}
	return tasks.CreateTask{
		ProjectID:    team.projectID,
		StatusID:     statusID,
		Title:        title,
		Description:  description(issue, body, unmatched, detached, cycleID != nil, issueLinks),
		SourceURL:    sourceURL,
		Priority:     priority(float64(issue.Priority)),
		AssigneeIDs:  assignees,
		LabelIDs:     labels,
		DueAt:        dueAt,
		ParentTaskID: parent,
		MilestoneID:  milestoneID,
		CycleID:      cycleID,
		Estimate:     points,
	}, nil
}

func containsID(ids []id.ID, wanted id.ID) bool {
	for _, value := range ids {
		if value == wanted {
			return true
		}
	}
	return false
}

// ensureMilestone is the project's milestone "<Linear project> / <milestone>", created on first use with the
// milestone's description and target date. nil for a milestone without a name.
func (s *Service) ensureMilestone(r *run, teamID string, issue Issue, milestone ProjectMilestone) (*id.ID, error) {
	name, ok := milestoneName(issue, milestone)
	if !ok {
		return nil, nil
	}
	team, ok := r.teams[teamID]
	if !ok {
		return nil, noTeam()
	}
	if milestoneID, ok := team.milestones[name]; ok {
		return &milestoneID, nil
	}
	var descriptionText *string
	if milestone.Description != nil {
		if text := taskimport.Clamp(taskimport.TrimSpace(*milestone.Description), 20_000, 20_000); text != "" {
			descriptionText = &text
		}
	}
	var targetAt *timestamp.Millis
	if milestone.TargetDate != nil {
		if millis, ok := taskimport.ParseDateMillis(*milestone.TargetDate); ok {
			targetAt = ptr(timestamp.FromMillis(millis))
		}
	}
	milestoneID, err := taskimport.FindOrCreateMilestone(r.db, s.db, s.tasks, r.workspaceID, team.projectID,
		r.userID, name, descriptionText, targetAt, r.requestID)
	if err != nil {
		return nil, err
	}
	team.milestones[name] = milestoneID
	return &milestoneID, nil
}

// ensureCycle is the project's cycle with the Linear cycle's number, created on first use with its name and
// dates. nil when the cycle lacks a number or dates (an issue stored by an older version), overlaps a cycle the
// project already had, or its number is taken by a cycle with other dates: the description names it then.
func (s *Service) ensureCycle(r *run, teamID string, cycle Cycle) (*id.ID, error) {
	if cycle.Number == nil {
		return nil, nil
	}
	value := float64(*cycle.Number)
	if math.IsInf(value, 0) || math.IsNaN(value) || value < 1 {
		return nil, nil
	}
	number := int64(math.Round(value))
	team, ok := r.teams[teamID]
	if !ok {
		return nil, noTeam()
	}
	if cycleID, ok := team.cycles[number]; ok {
		return cycleID, nil
	}
	if cycle.StartsAt == nil || cycle.EndsAt == nil {
		return nil, nil
	}
	startsAt, ok1 := taskimport.ParseInstantMillis(*cycle.StartsAt)
	endsAt, ok2 := taskimport.ParseInstantMillis(*cycle.EndsAt)
	if !ok1 || !ok2 {
		return nil, nil
	}
	var name *string
	if cycle.Name != nil {
		if clamped := taskimport.Clamp(taskimport.TrimSpace(*cycle.Name), 200, 200); clamped != "" {
			name = &clamped
		}
	}
	cycleID, found, err := s.tasks.FindOrCreateCycle(r.db, r.workspaceID, team.projectID, r.userID, number, name,
		timestamp.FromMillis(startsAt), timestamp.FromMillis(endsAt), r.requestID, timestamp.Now())
	if err != nil {
		return nil, err
	}
	var result *id.ID
	if found {
		result = &cycleID
	}
	team.cycles[number] = result
	return result, nil
}

// ensureLabel is the project's label with this name, created on first use.
func (s *Service) ensureLabel(r *run, teamID, name string) (id.ID, error) {
	key := strings.ToLower(name)
	team, ok := r.teams[teamID]
	if !ok {
		return id.ID{}, noTeam()
	}
	if labelID, ok := team.labels[key]; ok {
		return labelID, nil
	}
	color := taskimport.LabelColors[len(team.labels)%len(taskimport.LabelColors)]
	labelID, err := taskimport.FindOrCreateLabel(r.db, s.db, s.tasks, r.workspaceID, team.projectID, r.userID, name,
		color, r.requestID)
	if err != nil {
		return id.ID{}, err
	}
	team.labels[key] = labelID
	return labelID, nil
}

type upload struct {
	url   string
	label *string
}

// fillTask is phase C for one issue: uploaded files, then comments. Each step skips what an earlier attempt
// already did.
func (s *Service) fillTask(r *run, it item) error {
	if it.orbitID == nil {
		return taskimport.ItemFailure("The task was not created.")
	}
	taskID := *it.orbitID
	var issue Issue
	s.itemData(r.db, r.importID, "issue", it.linearID, &issue)
	comments := append([]Comment{}, issue.Comments.Nodes...)
	sort.SliceStable(comments, func(i, j int) bool { return lessOption(comments[i].CreatedAt, comments[j].CreatedAt) })

	// Uploads in the description, the comments and the file attachments, each attached once.
	body := ""
	if issue.Description != nil {
		body = *issue.Description
	}
	var uploads []upload
	seen := map[string]bool{}
	markdowns := []string{body}
	for _, comment := range comments {
		text := ""
		if comment.Body != nil {
			text = *comment.Body
		}
		markdowns = append(markdowns, text)
	}
	for _, markdown := range markdowns {
		for _, link := range taskimport.MarkdownLinks(markdown) {
			if r.client.IsUploadURL(link.URL) && !seen[link.URL] {
				seen[link.URL] = true
				uploads = append(uploads, upload{url: link.URL, label: link.Text})
			}
		}
	}
	for _, attachment := range issue.Attachments.Nodes {
		if attachment.URL != nil && r.client.IsUploadURL(*attachment.URL) && !seen[*attachment.URL] {
			seen[*attachment.URL] = true
			uploads = append(uploads, upload{url: *attachment.URL, label: attachment.Title})
		}
	}
	files, err := s.attachUploads(r, taskID, uploads)
	if err != nil {
		return err
	}

	if taskimport.MentionsAny(body, files) {
		detached := issue.Parent != nil && it.parentID == nil
		var unmatched *string
		if found, name, ok := sourceAssignee(r, issue); ok && found.Kind == importpeople.Unmatched {
			unmatched = &name
		}
		var (
			version int64
			cycleID *string
		)
		if err := s.db.Pool().QueryRowContext(r.db, "SELECT version, cycle_id FROM tasks WHERE id = $1", taskID).
			Scan(&version, &cycleID); err != nil {
			return err
		}
		markdown := description(issue, taskimport.RewriteLinks(body, files), unmatched, detached, cycleID != nil,
			links(r.client, issue))
		if _, err := s.tasks.UpdateTask(r.db, r.workspaceID, r.userID, tasks.TaskUpdate{ID: taskID,
			ExpectedVersion: uint64(max(version, 0)), Changes: tasks.TaskChanges{Description: &markdown}},
			r.requestID, timestamp.Now()); err != nil {
			return err
		}
	}

	// Comments, oldest first with replies in time order. The import writes them in that order, so the importer's
	// comments already on the task are the first ones.
	var written int64
	if err := s.db.Pool().QueryRowContext(r.db, "SELECT COUNT(*) FROM task_comments WHERE task_id = $1 AND "+
		"author_id = $2", taskID, r.userID).Scan(&written); err != nil {
		return err
	}
	for index, comment := range comments {
		if int64(index) < written {
			continue
		}
		header := "**" + taskimport.EscapeMarkdown(comment.Author()) + "**"
		if comment.CreatedAt != nil {
			header += " · " + taskimport.DisplayInstant(*comment.CreatedAt)
		}
		if comment.Parent != nil {
			header += " · reply"
		}
		text := ""
		if comment.Body != nil {
			text = taskimport.RewriteLinks(taskimport.TrimSpace(*comment.Body), files)
		}
		commentBody := header
		if text != "" {
			commentBody = header + "\n\n" + text
		}
		if _, err := s.tasks.CreateComment(r.db, r.workspaceID, taskID, r.userID, nil,
			tasks.MarkdownContent(commentBody, []id.ID{}), r.requestID, timestamp.Now()); err != nil {
			return err
		}
		r.report.CommentsImported++
	}
	return nil
}

// lessOption orders optional strings: nil first.
func lessOption(a, b *string) bool {
	if a == nil {
		return b != nil
	}
	return b != nil && *a < *b
}

// attachUploads downloads and attaches the uploads (a file already attached, by content, is reused) and returns
// each Linear URL with the Orbit URL that replaces it.
func (s *Service) attachUploads(r *run, taskID id.ID, uploads []upload) ([]taskimport.FileURL, error) {
	if len(uploads) == 0 {
		return nil, nil
	}
	attached, err := s.attachments.TaskFiles(r.db, r.workspaceID, taskID)
	if err != nil {
		return nil, taskimport.TransientFailure(err.Error())
	}
	var files []taskimport.FileURL
	for _, up := range uploads {
		file, err := r.client.DownloadFile(r.ctx, up.url, s.settings.MaxFileBytes)
		if err != nil {
			if kind, _ := kindOf(err); kind == KindUnauthorized || kind == KindRateLimited || kind == KindHTTP {
				return nil, failureOf(err)
			}
			slog.Debug("Linear file download skipped", "error", err)
			r.report.MissingFiles++
			continue
		}
		name := file.FileName
		if up.label != nil {
			if label := taskimport.TrimSpace(*up.label); strings.Contains(label, ".") {
				if sanitized := notion.SanitizeFileName(label); sanitized != "" {
					name = sanitized
				}
			}
		}
		kind, attachmentID := taskimport.AttachOnce(r.db, s.attachments, &attached, r.workspaceID, taskID, r.userID,
			name, file.Bytes)
		switch kind {
		case taskimport.AttachedCreated:
			r.report.FilesImported++
		case taskimport.AttachedRefused:
			r.report.MissingFiles++
			continue
		}
		files = append(files, taskimport.FileURL{From: up.url,
			To: taskimport.AttachmentURL(r.workspaceID, taskID, attachmentID)})
	}
	return files, nil
}

// link is phase D for one relation. A relation to an issue outside the import, or of a kind Orbit has no
// equivalent for (similar), is dropped; one Orbit's rules reject is counted as skipped. The checks run before the
// write, so no write fails on a constraint.
func (s *Service) link(r *run, it item, created map[string]id.ID) error {
	var relation *storedRelation
	s.itemData(r.db, r.importID, "relation", it.linearID, &relation)
	if relation == nil {
		return taskimport.ItemFailure("The stored relation is invalid.")
	}
	source, ok1 := created[relation.IssueID]
	target, ok2 := created[relation.RelatedID]
	if !ok1 || !ok2 {
		return nil
	}
	kind := relation.Kind
	if kind != "blocks" && kind != "related" && kind != "duplicate" {
		return nil
	}
	if source == target {
		return nil
	}
	var existingTask, existingRelated, existingType string
	err := s.db.Pool().QueryRowContext(r.db, "SELECT task_id, related_task_id, type FROM task_relations "+
		"WHERE (task_id = $1 AND related_task_id = $2) OR (task_id = $3 AND related_task_id = $4)",
		source, target, target, source).Scan(&existingTask, &existingRelated, &existingType)
	if err == nil {
		if existingType == kind && (kind == "related" || existingTask == source.String()) {
			r.report.RelationsLinked++
		} else {
			r.report.RelationsSkipped++
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if kind == "duplicate" {
		var blocked db.Flag
		if err := s.db.Pool().QueryRowContext(r.db, "SELECT EXISTS (SELECT 1 FROM task_relations WHERE type = "+
			"'duplicate' AND (task_id = $1 OR task_id = $2))", source, target).Scan(&blocked); err != nil {
			return err
		}
		if blocked {
			r.report.RelationsSkipped++
			return nil
		}
		var version int64
		if err := s.db.Pool().QueryRowContext(r.db, "SELECT version FROM tasks WHERE id = $1", source).
			Scan(&version); err != nil {
			return err
		}
		_, err = s.tasks.UpdateTask(r.db, r.workspaceID, r.userID, tasks.TaskUpdate{ID: source,
			ExpectedVersion: uint64(max(version, 0)),
			Changes:         tasks.TaskChanges{DuplicateOfID: httpx.Patch[id.ID]{Set: true, Value: &target}}},
			r.requestID, timestamp.Now())
	} else {
		relationType := tasks.NewRelationRelated
		if kind == "blocks" {
			relationType = tasks.NewRelationBlocks
		}
		_, err = s.tasks.AddTaskRelation(r.db, r.workspaceID, source, r.userID, relationType, target, r.requestID,
			timestamp.Now())
	}
	if err == nil {
		r.report.RelationsLinked++
		return nil
	}
	if failure := taskimport.FailureOf(err); failure.Kind == taskimport.Transient {
		return failure
	}
	// A task deleted or changed meanwhile.
	r.report.RelationsSkipped++
	return nil
}

// createdTasks maps Linear issue id → Orbit task id of the issues that exist in Orbit.
func (s *Service) createdTasks(ctx context.Context, importID id.ID) (map[string]id.ID, error) {
	items, err := s.loadItems(ctx, importID, "issue", itemsAll)
	if err != nil {
		return nil, err
	}
	created := map[string]id.ID{}
	for _, it := range items {
		if (it.state == "created" || it.state == "filled") && it.orbitID != nil {
			created[it.linearID] = *it.orbitID
		}
	}
	return created, nil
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
	err := s.db.Pool().QueryRowContext(r.db, "SELECT status FROM linear_imports WHERE id = $1", r.importID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return status != "importing", nil
}

func (s *Service) recordOrbitID(ctx context.Context, importID id.ID, kind, linearID string, orbitID id.ID) error {
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE linear_import_items SET orbit_id = $1 WHERE import_id = $2 AND "+
		"kind = $3 AND linear_id = $4", orbitID, importID, kind, linearID)
	return err
}

func (s *Service) failItem(ctx context.Context, importID id.ID, kind, linearID, message string) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE linear_import_items SET state = 'failed', error = $1, data_json = NULL "+
		"WHERE import_id = $2 AND kind = $3 AND linear_id = $4 AND state <> 'failed'",
		taskimport.Clamp(message, 500, 2_000), importID, kind, linearID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE linear_imports SET failed = failed + $1, updated_at = $2 WHERE id = $3",
		changed, timestamp.Now(), importID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) touch(ctx context.Context, importID id.ID) error {
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE linear_imports SET updated_at = $1 WHERE id = $2", timestamp.Now(),
		importID)
	return err
}

func (s *Service) saveReport(r *run) error {
	_, err := s.db.Pool().ExecContext(r.db, "UPDATE linear_imports SET report_json = $1, updated_at = $2 WHERE id = $3",
		marshal(r.report), timestamp.Now(), r.importID)
	return err
}

// finish moves an open import to a final state and deletes its key.
func (s *Service) finish(ctx context.Context, importID id.ID, status string, message *string) error {
	if message != nil {
		message = ptr(taskimport.Clamp(*message, 500, 2_000))
	}
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE linear_imports SET status = $1, token_ciphertext = NULL, error = $2, "+
		"updated_at = $3, stage = NULL, reading = 0, waiting_until = NULL WHERE id = $4 AND status IN "+open,
		status, message, timestamp.Now(), importID)
	return err
}

// clientFor is client_for: the client of the stored key, or nil and why not.
func (s *Service) clientFor(ciphertext []byte) (*Client, string) {
	if s.settings.AppKey == nil {
		return nil, "The server app key is not configured."
	}
	if ciphertext == nil {
		return nil, "The Linear API key was deleted."
	}
	key, err := secretbox.DecryptSecret(s.settings.AppKey, ciphertext)
	if err != nil {
		return nil, "The Linear API key could not be decrypted."
	}
	client, err := NewClient(key, s.settings.Client)
	if err != nil {
		return nil, "The Linear API key is invalid."
	}
	return client, ""
}

func (s *Service) enqueue(ctx context.Context, kind jobs.JobKind, importID, workspaceID id.ID,
	at timestamp.Millis) error {
	payload, err := jsonx.Marshal(map[string]string{"import_id": importID.String()})
	if err != nil {
		return err
	}
	if _, err := s.jobs.Enqueue(ctx, jobs.NewJob(kind, payload, at).WithWorkspace(workspaceID.String())); err != nil {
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

// loadItems is the items of one kind in list order that match filter (one of the items* constants), without
// their data (see itemData), so a large import is not held in memory.
func (s *Service) loadItems(ctx context.Context, importID id.ID, kind, filter string) ([]item, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT item.linear_id, item.team_id, item.parent_id, item.title, "+
		"item.orbit_id, item.state FROM linear_import_items AS item WHERE item.import_id = $1 AND item.kind = $2"+
		filter+" ORDER BY item.position", importID, kind)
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
		if err := rows.Scan(&it.linearID, &it.teamID, &it.parentID, &it.title, &orbitID, &it.state); err != nil {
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

// itemData decodes an item's stored data into out; out keeps its zero value when the item has none or it does not
// decode. A database error leaves out unchanged too: the caller's next query sees it again.
func (s *Service) itemData(ctx context.Context, importID id.ID, kind, linearID string, out any) {
	var text *string
	if err := s.db.Pool().QueryRowContext(ctx, "SELECT data_json FROM linear_import_items WHERE import_id = $1 AND "+
		"kind = $2 AND linear_id = $3", importID, kind, linearID).Scan(&text); err != nil || text == nil {
		return
	}
	if err := json.Unmarshal([]byte(*text), out); err != nil {
		// a decode error fails as a whole: keep the default.
		resetTo(out)
	}
}

func resetTo(out any) {
	switch v := out.(type) {
	case *storedTeam:
		*v = storedTeam{}
	case **Issue:
		*v = nil
	case *Issue:
		*v = Issue{}
	case **storedRelation:
		*v = nil
	}
}

func (s *Service) loadView(ctx context.Context, workspaceID, userID, importID id.ID, withTree bool) (Import, error) {
	var (
		view                                         Import
		status                                       string
		treeJSON, selectionJSON, stage, reportJSON   *string
		total, done, failed, expected, reading, made int64
		waitingUntil                                 *int64
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT id, workspace_id, status, linear_user_name, tree_json, "+
		"selection_json, total, done, failed, expected, reading, stage, waiting_until, "+
		"(SELECT COUNT(*) FROM linear_import_items AS items WHERE items.import_id = linear_imports.id "+
		"AND items.kind = 'issue' AND items.state IN ('created', 'filled')) AS created, "+
		"report_json, error, created_at, updated_at FROM linear_imports "+
		"WHERE id = $1 AND workspace_id = $2 AND user_id = $3", importID, workspaceID, userID).
		Scan(&view.ID, &view.WorkspaceID, &status, &view.LinearUserName, &treeJSON, &selectionJSON, &total, &done,
			&failed, &expected, &reading, &stage, &waitingUntil, &made, &reportJSON, &view.Error, &view.CreatedAt,
			&view.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Import{}, ErrNotFound
	}
	if err != nil {
		return Import{}, err
	}
	if view.Status, err = parseStatus(status); err != nil {
		return Import{}, err
	}
	activeNow := view.Status == StatusQueued || view.Status == StatusImporting
	if withTree && treeJSON != nil {
		var tree Tree
		if err := json.Unmarshal([]byte(*treeJSON), &tree); err != nil {
			return Import{}, unavailable("invalid stored tree")
		}
		view.Tree = &tree
	}
	if selectionJSON != nil {
		stored := decodeReport(reportJSON)
		report := Report{CommentsImported: stored.CommentsImported, FilesImported: stored.FilesImported,
			MissingFiles: stored.MissingFiles, LinksAdded: stored.LinksAdded, RelationsLinked: stored.RelationsLinked,
			RelationsSkipped: stored.RelationsSkipped, UnmatchedAssignees: stored.UnmatchedAssignees,
			DetachedSubIssues: stored.DetachedSubIssues, Failures: []FailureItem{}}
		rows, err := s.db.Pool().QueryContext(ctx, "SELECT linear_id, kind, title, error FROM linear_import_items "+
			"WHERE import_id = $1 AND state = 'failed' ORDER BY position LIMIT $2", importID, maxFailuresListed)
		if err != nil {
			return Import{}, err
		}
		for rows.Next() {
			var (
				failure FailureItem
				message *string
			)
			if err := rows.Scan(&failure.LinearID, &failure.Kind, &failure.Title, &message); err != nil {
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
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT items.orbit_id FROM linear_import_items AS items "+
		"JOIN projects ON projects.id = items.orbit_id "+
		"WHERE items.import_id = $1 AND items.kind = 'team' AND projects.workspace_id = $2 "+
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
	view.Progress = Progress{Total: count(total), Done: count(done), Failed: count(failed),
		Expected: count(expected), Read: count(total) + count(reading), Created: count(made)}
	// a cancel or an expiry ends the import without the job: only an active one has a stage
	if stage != nil && activeNow {
		switch value := Stage(*stage); value {
		case StageReading, StageCreating, StageDetails, StageLinking:
			view.Progress.Stage = &value
		}
	}
	if waitingUntil != nil && activeNow {
		view.WaitingUntil = ptr(timestamp.FromMillis(*waitingUntil))
	}
	return view, nil
}

// issueLabel is "ENG-123 Title", for items and failure lists.
func issueLabel(issue Issue) string {
	title := ""
	if issue.Title != nil {
		title = taskimport.TrimSpace(*issue.Title)
	}
	switch {
	case issue.Identifier != nil && title != "":
		return *issue.Identifier + " " + title
	case issue.Identifier != nil:
		return *issue.Identifier
	}
	return title
}

// labelName is a label's Orbit name: Group/Name for a label inside a group.
func labelName(label Label) (string, bool) {
	if label.Name == nil {
		return "", false
	}
	name := taskimport.TrimSpace(*label.Name)
	if name == "" {
		return "", false
	}
	full := name
	if label.Parent != nil && label.Parent.Name != nil {
		if group := taskimport.TrimSpace(*label.Parent.Name); group != "" {
			full = group + "/" + name
		}
	}
	return taskimport.Clamp(full, 100, 100), true
}

// stateCategory is Orbit's status category for a Linear workflow state type.
func stateCategory(kind *string) string {
	if kind != nil {
		switch *kind {
		case "started":
			return "started"
		case "completed":
			return "completed"
		case "canceled":
			return "cancelled"
		}
	}
	return "unstarted"
}

func isHexColor(value string) bool {
	if len(value) != 7 || value[0] != '#' {
		return false
	}
	for i := 1; i < 7; i++ {
		c := value[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// sameStatusName: status names match ignoring case and the "canceled"/"cancelled" spelling.
func sameStatusName(a, b string) bool {
	normal := func(name string) string {
		return strings.ReplaceAll(strings.ToLower(taskimport.TrimSpace(name)), "cancelled", "canceled")
	}
	return normal(a) == normal(b)
}

// priority is Orbit priority from Linear's 0 (none), 1 (urgent), 2 (high), 3 (medium), 4 (low).
func priority(value float64) string {
	if math.IsNaN(value) {
		return "none"
	}
	switch math.Round(value) {
	case 1:
		return "urgent"
	case 2:
		return "high"
	case 3:
		return "medium"
	case 4:
		return "low"
	}
	return "none"
}

// sourceAssignee is how the import assigns the issue's assignee, with the name an unassigned one gets in the
// description and in Settings → Import.
func sourceAssignee(r *run, issue Issue) (importpeople.Match, string, bool) {
	assignee := issue.Assignee
	if assignee == nil {
		return importpeople.Match{}, "", false
	}
	name := "unknown"
	switch {
	case assignee.Name != nil:
		name = *assignee.Name
	case assignee.DisplayName != nil:
		name = *assignee.DisplayName
	case assignee.Email != nil:
		name = *assignee.Email
	}
	return importpeople.MatchAssignee(r.members, r.mapped, assignee.Email, name), name, true
}

// links is the issue's linked attachments that are not uploads.
func links(client *Client, issue Issue) []taskimport.Link {
	var out []taskimport.Link
	for _, attachment := range issue.Attachments.Nodes {
		if attachment.URL == nil {
			continue
		}
		url := *attachment.URL
		if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") || client.IsUploadURL(url) {
			continue
		}
		title := url
		if attachment.Title != nil && taskimport.TrimSpace(*attachment.Title) != "" {
			title = *attachment.Title
		}
		out = append(out, taskimport.Link{Title: title, URL: url})
	}
	return out
}

// estimate is Orbit's estimate for a Linear one: whole points in 0..=1000.
func estimate(value float64) *int64 {
	if math.IsInf(value, 0) || math.IsNaN(value) {
		return nil
	}
	points := int64(math.Min(math.Max(math.Round(value), 0), 1_000))
	return &points
}

// milestoneName is "<Linear project> / <milestone>" (two Linear projects can both have a "Beta"), clamped to a
// milestone name; the milestone's own name when no project name is known.
func milestoneName(issue Issue, milestone ProjectMilestone) (string, bool) {
	if milestone.Name == nil {
		return "", false
	}
	name := taskimport.TrimSpace(*milestone.Name)
	if name == "" {
		return "", false
	}
	project := milestone.Project
	if project == nil {
		project = issue.Project
	}
	full := name
	if project != nil && project.Name != nil {
		if projectName := taskimport.TrimSpace(*project.Name); projectName != "" {
			full = projectName + " / " + name
		}
	}
	return taskimport.Clamp(full, 200, 200), true
}

// description is the issue's markdown, then what Orbit has no field for (a cycle that could not be set included),
// then the links.
func description(issue Issue, body string, unmatchedAssignee *string, detached, cycleSet bool,
	issueLinks []taskimport.Link) string {
	var fields []taskimport.FieldValue
	if issue.Identifier != nil {
		fields = append(fields, taskimport.FieldValue{Name: "Issue", Value: *issue.Identifier})
	}
	if unmatchedAssignee != nil {
		fields = append(fields, taskimport.FieldValue{Name: "Assignee", Value: *unmatchedAssignee})
	}
	if detached && issue.Parent != nil {
		parent := issue.Parent.ID
		if issue.Parent.Identifier != nil {
			parent = *issue.Parent.Identifier
		}
		fields = append(fields, taskimport.FieldValue{Name: "Parent", Value: parent})
	}
	if issue.Project != nil && issue.Project.Name != nil {
		fields = append(fields, taskimport.FieldValue{Name: "Project", Value: *issue.Project.Name})
	}
	if !cycleSet && issue.Cycle != nil {
		cycle := issue.Cycle
		var number *string
		if cycle.Number != nil {
			number = ptr(strconv.FormatInt(roundToInt(float64(*cycle.Number)), 10))
		}
		var name *string
		if cycle.Name != nil && taskimport.TrimSpace(*cycle.Name) != "" {
			name = cycle.Name
		}
		value := ""
		switch {
		case number != nil && name != nil:
			value = *number + " (" + *name + ")"
		case number != nil:
			value = *number
		case name != nil:
			value = *name
		}
		if value != "" {
			fields = append(fields, taskimport.FieldValue{Name: "Cycle", Value: value})
		}
	}
	if issue.SLABreachesAt != nil {
		fields = append(fields, taskimport.FieldValue{Name: "SLA breaches", Value: taskimport.DisplayInstant(*issue.SLABreachesAt)})
	}
	if issue.ArchivedAt != nil {
		fields = append(fields, taskimport.FieldValue{Name: "Archived", Value: "yes"})
	}
	return taskimport.WithSourceDetails(body, "Linear", fields, issueLinks)
}

// roundToInt is `value.round() as i64` (saturating, NaN 0).
func roundToInt(value float64) int64 {
	switch {
	case math.IsNaN(value):
		return 0
	case value >= math.MaxInt64:
		return math.MaxInt64
	case value <= math.MinInt64:
		return math.MinInt64
	}
	return int64(math.Round(value))
}
