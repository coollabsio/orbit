package trello

// A member pastes a Trello API key and token, a trello.scan job lists the boards they can see, the
// member picks boards, and a trello.import job copies each board into a new Orbit project.
//
// State machine (trello_imports.status), as for Asana and Linear imports: scanning → ready → queued → importing →
// completed; any active state can become failed or cancelled, and a ready import that is not started within 24
// hours becomes expired. The key and token are stored only as ciphertext under the app key and are wiped (NULL) in
// every final state (a CHECK constraint enforces it).
//
// Jobs carry only the import id. Progress lives in trello_import_items, so a restarted job continues where it
// stopped, and every step converges on a second run:
//   - Phase A, per selected board: create the Orbit project (its id recorded first), map the open lists to
//     statuses (same name reuses), and list the open cards of open lists, with their checklists and comments, as
//     items. Archived lists and cards are counted, not copied.
//   - Phase B, per card: create the Orbit task (its id recorded first) silently, without notifications.
//   - Phase C, per card: uploaded files (downloaded with the credentials, attached, and their URLs in the
//     description rewritten), then comments (skipping as many as the importer already wrote).
//
// A card that fails is recorded and the import continues; revoked credentials fail the import. What was imported
// before a failure or cancellation stays. A later import of the same board reuses what a finished earlier import
// in the workspace made: its Orbit project and its tasks, while they exist.
//
// Database writes of a run use a context without the job's cancellation (the job's cancellation does not cancel
// them); the job's ctx stops the Trello requests and tells shutdown apart.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"sort"
	"strings"
	"time"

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
	ScanJob   = "trello.scan"
	ImportJob = "trello.import"
)

const (
	// MaxTasks is the most cards one import creates.
	MaxTasks = 10_000
	// ReadyTTL: a scanned import waits this long for "start" before its credentials are deleted.
	ReadyTTL = 24 * time.Hour
	// stalledAfter: an active import that made no progress for this long is failed by the cleanup.
	stalledAfter       = 24 * time.Hour
	maxCredentialChars = 512
	maxFailuresListed  = 200
	maxListedImports   = 20
	active             = "('scanning', 'queued', 'importing')"
	open               = "('scanning', 'ready', 'queued', 'importing')"
	// cardBatch is the card items one write transaction lists (AGENTS.md: batches of about 200).
	cardBatch = 200
)

var tables = taskimport.Tables{Imports: "trello_imports", Items: "trello_import_items", SourceID: "trello_id",
	ProjectKind: "board", TaskKind: "card"}

// trelloColors are Trello's label colors (the _dark and _light shades map to the base color).
var trelloColors = [...][2]string{
	{"green", "#4bce97"},
	{"yellow", "#f5cd47"},
	{"orange", "#fea362"},
	{"red", "#f87168"},
	{"purple", "#9f8fef"},
	{"blue", "#579dff"},
	{"sky", "#6cc3e0"},
	{"lime", "#94c748"},
	{"pink", "#e774bb"},
	{"black", "#8590a2"},
}

// ScanJobKind and ImportJobKind are both job kinds: taskimport.JobKind, as for the Asana, Linear and Notion imports.
func ScanJobKind() jobs.JobKind   { return taskimport.JobKind(ScanJob) }
func ImportJobKind() jobs.JobKind { return taskimport.JobKind(ImportJob) }

// Settings is TrelloImportSettings.
type Settings struct {
	// Client is the Trello client settings for scan and import jobs (base URL, request rate).
	Client ClientConfig
	// AppKey is the server app key; without it no import can store its credentials.
	AppKey *[32]byte
	// MaxFileBytes is the largest file the import downloads (the upload limit).
	MaxFileBytes uint64
}

// Service is TrelloImportService.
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

// Credential is TrelloCredential: which credential Trello rejected.
type Credential int

const (
	CredentialKey Credential = iota
	CredentialToken
)

func (c Credential) String() string {
	if c == CredentialKey {
		return "Key"
	}
	return "Token"
}

// Errors of the import API (TrelloImportError). Any other error is Unavailable (a 500).
var (
	ErrNotFound          = errors.New("import not found")
	ErrAppKeyMissing     = errors.New("the app key is not configured")
	ErrTrelloUnavailable = errors.New("Trello is unavailable")
	ErrInProgress        = errors.New("another import is in progress")
	ErrStateConflict     = errors.New("the import is not in a state that allows this")
)

// RejectedError is CredentialsRejected: Trello rejected the key or token; Reason is Trello's answer.
type RejectedError struct {
	Credential Credential
	Reason     string
}

func (e *RejectedError) Error() string {
	return "Trello rejected the " + e.Credential.String() + ": " + e.Reason
}

// MalformedError is CredentialMalformed: the key or token is not letters and digits; Trello was not asked.
type MalformedError struct{ Credential Credential }

func (e *MalformedError) Error() string { return "the " + e.Credential.String() + " is malformed" }

// InvalidError is TrelloImportError::Invalid.
type InvalidError struct{ Field string }

func (e *InvalidError) Error() string { return "invalid input: " + e.Field }

func unavailable(message string) error {
	return errors.New("import storage is unavailable: " + message)
}

// Status is trello_imports.status.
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
	// Total is the cards found so far; grows while boards are listed.
	Total uint64 `json:"total"`
	// Done is the cards imported with their files and comments.
	Done uint64 `json:"done"`
	// Failed is the boards and cards that could not be imported.
	Failed uint64 `json:"failed"`
}

// FailureItem is TrelloImportFailure: a board or card the import could not create or fill.
type FailureItem struct {
	TrelloID string `json:"trello_id"`
	// Kind is board or card.
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Error string `json:"error"`
}

// Report is TrelloImportReport: what the import carried over besides the cards themselves, and what it left out.
type Report struct {
	CommentsImported uint32 `json:"comments_imported"`
	// FilesImported is the files uploaded to Trello, downloaded and attached to the tasks.
	FilesImported uint32 `json:"files_imported"`
	// MissingFiles is the uploaded files that could not be downloaded or attached (too large, gone).
	MissingFiles uint32 `json:"missing_files"`
	// RefusedFiles is the uploaded files Trello refused to hand out (401 or 403).
	RefusedFiles uint32 `json:"refused_files"`
	// LinksAdded is the link attachments, added to the descriptions.
	LinksAdded uint32 `json:"links_added"`
	// ChecklistsAdded is the checklists written into the descriptions.
	ChecklistsAdded uint32 `json:"checklists_added"`
	// UnmatchedMembers is the card members with no single Orbit member of the same full name.
	UnmatchedMembers uint32 `json:"unmatched_members"`
	// ArchivedListsSkipped is the archived lists, left out with their cards.
	ArchivedListsSkipped uint32 `json:"archived_lists_skipped"`
	// ArchivedCardsSkipped is the archived cards, and open cards on archived lists, left out.
	ArchivedCardsSkipped uint32 `json:"archived_cards_skipped"`
	// Failures are the first 200 failures.
	Failures []FailureItem `json:"failures"`
}

// storedReport is the report's counts as trello_imports.report_json keeps them.
type storedReport struct {
	CommentsImported     uint32 `json:"comments_imported"`
	FilesImported        uint32 `json:"files_imported"`
	MissingFiles         uint32 `json:"missing_files"`
	RefusedFiles         uint32 `json:"refused_files"`
	LinksAdded           uint32 `json:"links_added"`
	ChecklistsAdded      uint32 `json:"checklists_added"`
	UnmatchedMembers     uint32 `json:"unmatched_members"`
	ArchivedListsSkipped uint32 `json:"archived_lists_skipped"`
	ArchivedCardsSkipped uint32 `json:"archived_cards_skipped"`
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

// addCount adds n to a uint32 counter and saturates at the maximum.
func addCount(counter *uint32, n int) {
	*counter += uint32(min(n, math.MaxUint32))
}

// Import is TrelloImport. It never contains the key or token.
type Import struct {
	ID          id.ID  `json:"id"`
	WorkspaceID id.ID  `json:"workspace_id"`
	Status      Status `json:"status"`
	// TrelloUserName is the Trello member the token belongs to.
	TrelloUserName *string  `json:"trello_user_name"`
	Progress       Progress `json:"progress"`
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
	BoardIDs []string `json:"board_ids"`
}

// storedBoard is a board item's data once phase A mapped it.
type storedBoard struct {
	// Lists are (list id, status id) of the open lists.
	Lists [][2]string `json:"lists"`
	// Labels are (label id, name, color); an unnamed label is named after its color.
	Labels []storedLabel `json:"labels"`
	// Members are (member id, full name).
	Members [][2]string   `json:"members"`
	Fields  []storedField `json:"fields"`
}

func (b storedBoard) encoded() string {
	b.Lists = orEmpty(b.Lists)
	b.Labels = orEmpty(b.Labels)
	b.Members = orEmpty(b.Members)
	b.Fields = orEmpty(b.Fields)
	return marshal(b)
}

// storedLabel is the tuple (label id, name, color).
type storedLabel struct {
	ID, Name string
	Color    *string
}

func (l storedLabel) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal([]any{l.ID, l.Name, l.Color})
}

func (l *storedLabel) UnmarshalJSON(data []byte) error {
	var tuple []json.RawMessage
	if err := json.Unmarshal(data, &tuple); err != nil {
		return err
	}
	if len(tuple) != 3 {
		return errors.New("a label is a 3-tuple")
	}
	var label storedLabel
	for i, target := range []any{&label.ID, &label.Name, &label.Color} {
		if err := json.Unmarshal(tuple[i], target); err != nil {
			return err
		}
	}
	*l = label
	return nil
}

// storedField is a custom field definition: list options as (option id, text).
type storedField struct {
	ID      string      `json:"id"`
	Name    string      `json:"name"`
	Kind    string      `json:"kind"`
	Options [][2]string `json:"options"`
}

type item struct {
	trelloID string
	boardID  string
	title    string
	dataJSON *string
	orbitID  *id.ID
	state    string
}

// failureOf is the Failure of a TrelloError, and FailureOf for any other error.
func failureOf(err error) *taskimport.Failure {
	var trello *Error
	if !errors.As(err, &trello) {
		return taskimport.FailureOf(err)
	}
	switch trello.Kind {
	case KindUnauthorized:
		return taskimport.FatalFailure("The Trello token was revoked or expired, or the API key is no longer valid.")
	case KindForbidden:
		return taskimport.FatalFailure("The Trello token lost access to a selected board.")
	case KindRateLimited, KindHTTP:
		return taskimport.TransientFailure(trello.Error())
	case KindAPI:
		if trello.Status >= 500 {
			return taskimport.TransientFailure(trello.Error())
		}
	}
	return taskimport.ItemFailure(trello.Error())
}

func isItem(err error) (string, bool) {
	var failure *taskimport.Failure
	if errors.As(err, &failure) && failure.Kind == taskimport.Item {
		return failure.Message, true
	}
	return "", false
}

// listStatus is a list's status and its category.
type listStatus struct {
	statusID id.ID
	category string
}

// boardContext is the Orbit side of one imported board, built from its item.
type boardContext struct {
	projectID id.ID
	// lists maps list id → status.
	lists map[string]listStatus
	// trelloLabels maps label id → (name, Trello color).
	trelloLabels map[string]storedLabel
	// labels maps lowercase name → Orbit label id.
	labels map[string]id.ID
	// members maps member id → full name.
	members map[string]string
	fields  map[string]storedField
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
	// members maps lowercase full name → the members with that name.
	members map[string][]id.ID
	// mapped maps name key → member of the Trello people an admin mapped (Settings → Import).
	mapped map[string]id.ID
	boards map[string]*boardContext
}

// memberNamed is the Orbit member with exactly this full name (case and surrounding spaces ignored).
func (r *run) memberNamed(name string) *id.ID {
	if members := r.members[strings.ToLower(taskimport.TrimSpace(name))]; len(members) == 1 {
		return &members[0]
	}
	return nil
}

func marshal(v any) string {
	encoded, err := jsonx.Marshal(v)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func ptr[T any](v T) *T { return &v }

// Create validates key and token with Trello (members/me), stores both encrypted and queues the scan. A member has
// at most one active Trello import; their unstarted scans in this workspace are cancelled (their credentials
// deleted).
func (s *Service) Create(ctx context.Context, workspaceID, userID id.ID, key, token string) (Import, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return Import{}, err
	}
	appKey := s.settings.AppKey
	if appKey == nil {
		return Import{}, ErrAppKeyMissing
	}
	key, token = taskimport.TrimSpace(key), taskimport.TrimSpace(token)
	for _, credential := range []struct {
		value string
		which Credential
	}{{key, CredentialKey}, {token, CredentialToken}} {
		if credential.value == "" || len([]rune(credential.value)) > maxCredentialChars ||
			!asciiAlphanumeric(credential.value) {
			return Import{}, &MalformedError{Credential: credential.which}
		}
	}
	now := timestamp.Now()
	if _, err := s.ExpireStale(ctx, now); err != nil {
		return Import{}, err
	}
	validation := s.settings.Client
	validation.MaxAttempts = 2
	validation.RequestTimeout = 20 * time.Second
	validation.MaxRetryAfter = 5 * time.Second
	client, err := NewClient(key, token, validation)
	if err != nil {
		return Import{}, &MalformedError{Credential: CredentialKey}
	}
	member, err := client.Me(ctx)
	if err != nil {
		var trello *Error
		if errors.As(err, &trello) && trello.Kind == KindUnauthorized {
			reason := trello.Message
			if reason == "" {
				reason = "401 Unauthorized"
			}
			return Import{}, &RejectedError{Credential: rejectedCredential(trello.Message), Reason: reason}
		}
		slog.Warn("Trello credential validation failed", "error", err)
		return Import{}, ErrTrelloUnavailable
	}
	var userName *string
	if name, ok := member.Display(); ok {
		userName = ptr(taskimport.Clamp(name, 200, 800))
	}
	keyCiphertext, err := secretbox.EncryptSecret(appKey, key)
	if err != nil {
		return Import{}, unavailable("credential encryption failed")
	}
	tokenCiphertext, err := secretbox.EncryptSecret(appKey, token)
	if err != nil {
		return Import{}, unavailable("credential encryption failed")
	}

	importID := id.New()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Import{}, err
	}
	defer tx.Rollback()
	var running int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM trello_imports WHERE user_id = $1 AND status IN "+active,
		userID).Scan(&running); err != nil {
		return Import{}, err
	}
	if running > 0 {
		return Import{}, ErrInProgress
	}
	if _, err := tx.ExecContext(ctx, "UPDATE trello_imports SET status = 'cancelled', key_ciphertext = NULL, "+
		"token_ciphertext = NULL, updated_at = $1 WHERE user_id = $2 AND workspace_id = $3 AND status = 'ready'",
		now, userID, workspaceID); err != nil {
		return Import{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO trello_imports (id, workspace_id, user_id, status, key_ciphertext, "+
		"token_ciphertext, trello_user_name, created_at, updated_at) VALUES ($1, $2, $3, 'scanning', $4, $5, $6, $7, $8)",
		importID, workspaceID, userID, keyCiphertext, tokenCiphertext, userName, now, now); err != nil {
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
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT id FROM trello_imports WHERE workspace_id = $1 AND user_id = $2 "+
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

// Start plans the import of the selected boards and queues the import job. Every id must be a board of the scan
// tree.
func (s *Service) Start(ctx context.Context, workspaceID, userID, importID id.ID, boardIDs []string) (Import, error) {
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
	err := s.db.Pool().QueryRowContext(ctx, "SELECT status, tree_json FROM trello_imports WHERE id = $1 AND "+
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
	var boards []TreeBoard
	for _, boardID := range boardIDs {
		board, ok := tree.board(boardID)
		if !ok {
			return Import{}, &InvalidError{Field: "board_ids"}
		}
		if !seen[boardID] {
			seen[boardID] = true
			boards = append(boards, board)
		}
	}
	if len(boards) == 0 || len(boards) > MaxBoards {
		return Import{}, &InvalidError{Field: "board_ids"}
	}
	selection := storedSelection{BoardIDs: []string{}}
	for _, board := range boards {
		selection.BoardIDs = append(selection.BoardIDs, board.ID)
	}

	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Import{}, err
	}
	defer tx.Rollback()
	var running int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM trello_imports WHERE user_id = $1 AND id <> $2 AND "+
		"status IN "+active, userID, importID).Scan(&running); err != nil {
		return Import{}, err
	}
	if running > 0 {
		return Import{}, ErrInProgress
	}
	result, err := tx.ExecContext(ctx, "UPDATE trello_imports SET status = 'queued', selection_json = $1, total = 0, "+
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
	for position, board := range boards {
		if _, err := tx.ExecContext(ctx, "INSERT INTO trello_import_items (import_id, kind, trello_id, board_id, "+
			"position, title) VALUES ($1, 'board', $2, $3, $4, $5)",
			importID, board.ID, board.ID, int64(position), board.Name); err != nil {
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

// Cancel cancels an open import and deletes its credentials. A running job stops before its next item; what it
// already imported stays.
func (s *Service) Cancel(ctx context.Context, workspaceID, userID, importID id.ID) (Import, error) {
	if err := s.requireMember(ctx, workspaceID, userID); err != nil {
		return Import{}, err
	}
	updated, err := s.exec(ctx, "UPDATE trello_imports SET status = 'cancelled', key_ciphertext = NULL, "+
		"token_ciphertext = NULL, updated_at = $1 WHERE id = $2 AND workspace_id = $3 AND user_id = $4 AND status IN "+
		open, timestamp.Now(), importID, workspaceID, userID)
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
// progress for 24 hours; both lose their credentials. Returns the rows changed.
func (s *Service) ExpireStale(ctx context.Context, now timestamp.Millis) (int64, error) {
	readyCutoff := now.Int64() - ReadyTTL.Milliseconds()
	stalledCutoff := now.Int64() - stalledAfter.Milliseconds()
	expired, err := s.exec(ctx, "UPDATE trello_imports SET status = 'expired', key_ciphertext = NULL, "+
		"token_ciphertext = NULL, error = 'The import was not started within 24 hours.', "+
		"updated_at = $1 WHERE status = 'ready' AND updated_at < $2", now, readyCutoff)
	if err != nil {
		return 0, err
	}
	stalled, err := s.exec(ctx, "UPDATE trello_imports SET status = 'failed', key_ciphertext = NULL, "+
		"token_ciphertext = NULL, error = 'The import stopped making progress.', "+
		"updated_at = $1 WHERE status IN "+active+" AND updated_at < $2", now, stalledCutoff)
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
			slog.Warn("Trello import could not be finalized", "import_id", importID.String(), "error", result,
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
	return s.exec(ctx, "UPDATE trello_imports SET status = 'failed', key_ciphertext = NULL, "+
		"token_ciphertext = NULL, error = 'The import stopped after repeated errors.', updated_at = $1 "+
		"WHERE status IN "+active+" "+
		"AND EXISTS (SELECT 1 FROM jobs WHERE jobs.kind IN "+kinds+" "+
		"AND jobs.state = 'dead' AND "+importIDOfJob+" = trello_imports.id) "+
		"AND NOT EXISTS (SELECT 1 FROM jobs WHERE jobs.kind IN "+kinds+" "+
		"AND jobs.state IN ('queued', 'running') AND "+importIDOfJob+" = trello_imports.id)", timestamp.Now())
}

// RunScan is the trello.scan job: it lists the boards and stores the tree.
func (s *Service) RunScan(ctx context.Context, importID id.ID, job taskimport.JobRun) error {
	dbctx := context.WithoutCancel(ctx)
	var (
		status                         string
		keyCiphertext, tokenCiphertext []byte
	)
	err := s.db.Pool().QueryRowContext(dbctx, "SELECT status, key_ciphertext, token_ciphertext FROM trello_imports "+
		"WHERE id = $1", importID).Scan(&status, &keyCiphertext, &tokenCiphertext)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return taskimport.Retryable(err)
	}
	if status != "scanning" {
		return nil
	}
	client, message := s.clientFor(keyCiphertext, tokenCiphertext)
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
	if _, err := s.db.Pool().ExecContext(dbctx, "UPDATE trello_imports SET status = 'ready', tree_json = $1, "+
		"updated_at = $2 WHERE id = $3 AND status = 'scanning'", string(encoded), timestamp.Now(), importID); err != nil {
		return taskimport.Retryable(err)
	}
	return nil
}

// RunImport is the trello.import job.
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
		slog.Warn("Trello import will retry", "import_id", importID.String(), "error", failure.Message)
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
		workspaceRaw, userRaw, status  string
		keyCiphertext, tokenCiphertext []byte
		reportJSON                     *string
	)
	err := s.db.Pool().QueryRowContext(dbctx, "SELECT workspace_id, user_id, status, key_ciphertext, "+
		"token_ciphertext, report_json FROM trello_imports WHERE id = $1", importID).
		Scan(&workspaceRaw, &userRaw, &status, &keyCiphertext, &tokenCiphertext, &reportJSON)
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
	client, message := s.clientFor(keyCiphertext, tokenCiphertext)
	if client == nil {
		return taskimport.FatalFailure(message)
	}
	if _, err := s.db.Pool().ExecContext(dbctx, "UPDATE trello_imports SET status = 'importing', updated_at = $1 "+
		"WHERE id = $2 AND status = 'queued'", timestamp.Now(), importID); err != nil {
		return err
	}
	members, err := taskimport.MemberNames(dbctx, s.db.Pool(), workspaceID)
	if err != nil {
		return err
	}
	mapped, err := importpeople.MappedMembers(dbctx, s.db, workspaceID, importpeople.Trello)
	if err != nil {
		return err
	}
	r := &run{ctx: ctx, db: dbctx, importID: importID, workspaceID: workspaceID, userID: userID, client: client,
		requestID: "trello-import-" + importID.String(), report: report, members: members, mapped: mapped,
		boards: map[string]*boardContext{}}
	return s.phases(r)
}

func (s *Service) phases(r *run) error {
	importID := r.importID
	// Phase A: projects, their statuses, and the card lists.
	boards, err := s.loadItems(r.db, importID, "board")
	if err != nil {
		return err
	}
	for index, board := range boards {
		if board.state == "filled" || board.state == "failed" {
			continue
		}
		if stop, err := s.shouldStop(r); err != nil {
			return err
		} else if stop {
			return taskimport.Stopped(r.ctx)
		}
		if err := s.prepareBoard(r, board, index); err != nil {
			message, ok := isItem(failureOf(err))
			if !ok {
				return err
			}
			if err := s.failItem(r.db, importID, "board", board.trelloID, message); err != nil {
				return err
			}
		}
	}
	if boards, err = s.loadItems(r.db, importID, "board"); err != nil {
		return err
	}
	for _, board := range boards {
		if board.state == "filled" {
			mapped, err := s.boardContext(r, board)
			if err != nil {
				return err
			}
			r.boards[board.trelloID] = mapped
		}
	}

	// Phase B: create every card.
	cards, err := s.loadItems(r.db, importID, "card")
	if err != nil {
		return err
	}
	for i := range cards {
		card := &cards[i]
		if card.state != "pending" {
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
		if err := s.createTask(r, card); err != nil {
			message, ok := isItem(failureOf(err))
			if !ok {
				if err := s.saveReport(r); err != nil {
					return err
				}
				return err
			}
			if err := s.failItem(r.db, importID, "card", card.trelloID, message); err != nil {
				return err
			}
			card.state = "failed"
			continue
		}
		card.state = "created"
	}
	if err := s.saveReport(r); err != nil {
		return err
	}

	// Phase C: files and comments.
	for _, card := range cards {
		if card.state != "created" {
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
		if err := s.fillTask(r, card); err != nil {
			message, ok := isItem(failureOf(err))
			if !ok {
				if err := s.saveReport(r); err != nil {
					return err
				}
				return err
			}
			if err := s.failItem(r.db, importID, "card", card.trelloID, message); err != nil {
				return err
			}
			if err := s.saveReport(r); err != nil {
				return err
			}
			continue
		}
		if _, err := s.db.Pool().ExecContext(r.db, "UPDATE trello_import_items SET state = 'filled', data_json = NULL, "+
			"error = NULL WHERE import_id = $1 AND kind = 'card' AND trello_id = $2", importID, card.trelloID); err != nil {
			return err
		}
		if _, err := s.db.Pool().ExecContext(r.db, "UPDATE trello_imports SET done = done + 1, updated_at = $1 "+
			"WHERE id = $2", timestamp.Now(), importID); err != nil {
			return err
		}
		if err := s.saveReport(r); err != nil {
			return err
		}
	}

	_, err = s.db.Pool().ExecContext(r.db, "UPDATE trello_imports SET status = 'completed', key_ciphertext = NULL, "+
		"token_ciphertext = NULL, updated_at = $1 WHERE id = $2 AND status = 'importing'", timestamp.Now(), importID)
	return err
}

// totalKey orders floats as f64::total_cmp does (NaN after +Inf).
func totalKey(f float64) int64 {
	bits := int64(math.Float64bits(f))
	return bits ^ int64(uint64(bits>>63)>>1)
}

// prepareBoard is phase A for one board: the Orbit project, a status per open list, the board's labels, members
// and custom fields, and the card items.
func (s *Service) prepareBoard(r *run, board item, index int) error {
	projectID := id.New()
	if board.orbitID != nil {
		projectID = *board.orbitID
	} else if err := s.recordOrbitID(r.db, r.importID, "board", board.trelloID, projectID); err != nil {
		return err
	}
	if err := taskimport.EnsureProject(r.db, s.db, s.tasks, taskimport.NewProject{ID: projectID,
		WorkspaceID: r.workspaceID, UserID: r.userID, Name: board.title, FallbackName: "Trello board",
		KeyBase: taskimport.ProjectKeyBase(board.title, "TRL"),
		Color:   taskimport.ProjectColors[index%len(taskimport.ProjectColors)], RequestID: r.requestID}); err != nil {
		return err
	}
	if _, err := s.db.Pool().ExecContext(r.db, "UPDATE trello_import_items SET state = 'created' WHERE import_id = $1 "+
		"AND kind = 'board' AND trello_id = $2 AND state = 'pending'", r.importID, board.trelloID); err != nil {
		return err
	}

	boardID := board.trelloID
	lists, err := r.client.Lists(r.ctx, boardID)
	if err != nil {
		return err
	}
	sort.SliceStable(lists, func(i, j int) bool {
		return totalKey(float64(lists[i].Pos)) < totalKey(float64(lists[j].Pos))
	})
	var openLists []List
	archived := 0
	for _, list := range lists {
		if list.Closed {
			archived++
		} else {
			openLists = append(openLists, list)
		}
	}
	columns := make([]taskimport.Column, 0, len(openLists))
	for _, list := range openLists {
		name := "Untitled list"
		if list.Name != nil {
			if clamped := taskimport.Clamp(taskimport.TrimSpace(*list.Name), 100, 100); clamped != "" {
				name = clamped
			}
		}
		columns = append(columns, taskimport.Column{ID: list.ID, Name: name})
	}
	mapped, err := taskimport.ColumnStatuses(r.db, s.db, s.tasks, r.workspaceID, projectID, r.userID, r.requestID,
		columns)
	if err != nil {
		return err
	}
	stored := storedBoard{}
	for _, pair := range mapped {
		stored.Lists = append(stored.Lists, [2]string{pair.ColumnID, pair.StatusID})
	}
	labels, err := r.client.Labels(r.ctx, boardID)
	if err != nil {
		return err
	}
	for _, label := range labels {
		var name *string
		if label.Name != nil && taskimport.TrimSpace(*label.Name) != "" {
			name = ptr(taskimport.TrimSpace(*label.Name))
		} else if label.Color != nil {
			name = label.Color
		}
		if name != nil {
			stored.Labels = append(stored.Labels, storedLabel{ID: label.ID, Name: taskimport.Clamp(*name, 100, 100),
				Color: label.Color})
		}
	}
	members, err := r.client.Members(r.ctx, boardID)
	if err != nil {
		return err
	}
	for _, member := range members {
		if name, ok := member.Display(); ok {
			stored.Members = append(stored.Members, [2]string{member.ID, name})
		}
	}
	fields, err := r.client.CustomFields(r.ctx, boardID)
	if err != nil {
		// Boards without the Power-Up may refuse the list.
		if kind, _ := kindOf(err); kind != KindForbidden && kind != KindNotFound {
			return failureOf(err)
		}
	}
	for _, field := range fields {
		stored.Fields = append(stored.Fields, toStoredField(field))
	}
	if _, err := s.db.Pool().ExecContext(r.db, "UPDATE trello_import_items SET data_json = $1 WHERE import_id = $2 "+
		"AND kind = 'board' AND trello_id = $3", stored.encoded(), r.importID, board.trelloID); err != nil {
		return err
	}

	skippedCards, err := s.listCards(r, boardID, openLists)
	if err != nil {
		return err
	}
	addCount(&r.report.ArchivedListsSkipped, archived)
	addCount(&r.report.ArchivedCardsSkipped, skippedCards)
	// The board is filled and its counts reported together, so a rerun counts them once.
	tx, err := s.db.ImmediateTransaction(r.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(r.db, "UPDATE trello_import_items SET state = 'filled' WHERE import_id = $1 AND "+
		"kind = 'board' AND trello_id = $2", r.importID, board.trelloID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(r.db, "UPDATE trello_imports SET report_json = $1, updated_at = $2 WHERE id = $3",
		marshal(r.report), timestamp.Now(), r.importID); err != nil {
		return err
	}
	return tx.Commit()
}

// listCards lists the open cards on the board's open lists as pending items, in list order and then card order,
// each with its checklists and comments. An item already listed keeps its place. Returns how many cards were left
// out as archived.
func (s *Service) listCards(r *run, boardID string, openLists []List) (int, error) {
	var listed int64
	if err := s.db.Pool().QueryRowContext(r.db, "SELECT COUNT(*) FROM trello_import_items WHERE import_id = $1 AND "+
		"kind = 'card'", r.importID).Scan(&listed); err != nil {
		return 0, err
	}
	room := max(MaxTasks-int(min(listed, MaxTasks)), 0)
	listOrder := map[string]int{}
	for position, list := range openLists {
		listOrder[list.ID] = position
	}
	allOpen, err := r.client.OpenCards(r.ctx, boardID)
	if err != nil {
		return 0, err
	}
	var cards []Card
	for _, card := range allOpen {
		if _, ok := listOrder[card.IDList]; ok && !card.Closed {
			cards = append(cards, card)
		}
	}
	onArchivedLists := len(allOpen) - len(cards)
	if len(cards) > room {
		return 0, taskimport.FatalFailure("The selected boards have more than 10000 open cards. " +
			"Import fewer boards at a time.")
	}
	archivedCount, err := r.client.ArchivedCardCount(r.ctx, boardID)
	if err != nil {
		return 0, err
	}
	archived := archivedCount + onArchivedLists
	if stop, err := s.shouldStop(r); err != nil {
		return 0, err
	} else if stop {
		return 0, taskimport.Stopped(r.ctx)
	}
	sort.SliceStable(cards, func(i, j int) bool {
		a, b := listOrder[cards[i].IDList], listOrder[cards[j].IDList]
		if a != b {
			return a < b
		}
		return totalKey(float64(cards[i].Pos)) < totalKey(float64(cards[j].Pos))
	})
	checklists := map[string][]Checklist{}
	boardChecklists, err := r.client.Checklists(r.ctx, boardID)
	if err != nil {
		return 0, err
	}
	for _, checklist := range boardChecklists {
		checklists[checklist.IDCard] = append(checklists[checklist.IDCard], checklist)
	}
	comments := map[string][]Comment{}
	// Newest first from Trello; reversed below.
	actions, err := r.client.Comments(r.ctx, boardID)
	if err != nil {
		return 0, err
	}
	for _, action := range actions {
		if action.Data.Card == nil {
			continue
		}
		comment := Comment{ID: action.ID, Date: action.Date}
		if action.Data.Text != nil {
			comment.Text = *action.Data.Text
		}
		if action.MemberCreator != nil {
			if name, ok := action.MemberCreator.Display(); ok {
				comment.Author = &name
			}
		}
		cardID := action.Data.Card.ID
		comments[cardID] = append(comments[cardID], comment)
	}
	// The JSON of every card is made before the write transactions.
	rows := make([]cardRow, 0, len(cards))
	for _, card := range cards {
		lists := checklists[card.ID]
		delete(checklists, card.ID)
		sort.SliceStable(lists, func(i, j int) bool {
			return totalKey(float64(lists[i].Pos)) < totalKey(float64(lists[j].Pos))
		})
		for _, checklist := range lists {
			items := checklist.CheckItems
			sort.SliceStable(items, func(i, j int) bool {
				return totalKey(float64(items[i].Pos)) < totalKey(float64(items[j].Pos))
			})
		}
		card.Checklists = lists
		thread := comments[card.ID]
		delete(comments, card.ID)
		for i, j := 0, len(thread)-1; i < j; i, j = i+1, j-1 {
			thread[i], thread[j] = thread[j], thread[i]
		}
		card.Comments = thread
		name := ""
		if card.Name != nil {
			name = *card.Name
		}
		rows = append(rows, cardRow{id: card.ID, title: taskimport.Clamp(taskimport.TrimSpace(name), 500, 2_000),
			data: marshal(card.stored())})
	}

	// In batches; the total and the reuse of an earlier import's tasks go with each batch, so a rerun after a
	// stop between two batches converges.
	for start := 0; ; start += cardBatch {
		if err := s.storeCards(r, boardID, rows[start:min(start+cardBatch, len(rows))]); err != nil {
			return 0, err
		}
		if start+cardBatch >= len(rows) {
			break
		}
	}
	return archived, nil
}

// cardRow is a card item to insert: its title and data_json.
type cardRow struct{ id, title, data string }

// storeCards inserts card items, adds them to the total and reuses an earlier import's tasks, in one transaction.
func (s *Service) storeCards(r *run, boardID string, rows []cardRow) error {
	ctx := r.db
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var inserted int64
	for _, card := range rows {
		result, err := tx.ExecContext(ctx, "INSERT INTO trello_import_items (import_id, kind, trello_id, board_id, "+
			"position, title, data_json) VALUES ($1, 'card', $2, $3, "+
			"(SELECT COALESCE(MAX(position) + 1, 0) FROM trello_import_items WHERE import_id = $4), $5, $6) "+
			"ON CONFLICT (import_id, kind, trello_id) DO NOTHING",
			r.importID, card.id, boardID, r.importID, card.title, card.data)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		inserted += count
	}
	if _, err := tx.ExecContext(ctx, "UPDATE trello_imports SET total = total + $1, updated_at = $2 WHERE id = $3",
		inserted, timestamp.Now(), r.importID); err != nil {
		return err
	}
	if err := taskimport.ReuseEarlierTasks(ctx, tx, tables, r.importID, r.workspaceID); err != nil {
		return err
	}
	return tx.Commit()
}

// boardContext is the statuses, labels, members and fields of a board whose phase A finished.
func (s *Service) boardContext(r *run, board item) (*boardContext, error) {
	if board.orbitID == nil {
		return nil, taskimport.FatalFailure("Stored import data is invalid.")
	}
	projectID := *board.orbitID
	var stored storedBoard
	if board.dataJSON != nil && json.Unmarshal([]byte(*board.dataJSON), &stored) != nil {
		stored = storedBoard{}
	}
	statuses, err := taskimport.ProjectStatuses(r.db, s.db.Pool(), projectID)
	if err != nil {
		return nil, err
	}
	categories := map[id.ID]string{}
	for _, status := range statuses {
		if status.Category != "duplicate" {
			categories[status.ID] = status.Category
		}
	}
	bc := &boardContext{projectID: projectID, lists: map[string]listStatus{},
		trelloLabels: map[string]storedLabel{}, labels: map[string]id.ID{}, members: map[string]string{},
		fields: map[string]storedField{}}
	for _, pair := range stored.Lists {
		statusID, err := id.Parse(pair[1])
		if err != nil {
			continue
		}
		if category, ok := categories[statusID]; ok {
			bc.lists[pair[0]] = listStatus{statusID: statusID, category: category}
		}
	}
	rows, err := s.db.Pool().QueryContext(r.db, "SELECT id, name FROM labels WHERE workspace_id = $1 AND project_id = $2",
		r.workspaceID, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw, name string
		if err := rows.Scan(&raw, &name); err != nil {
			return nil, err
		}
		if labelID, err := id.Parse(raw); err == nil {
			bc.labels[strings.ToLower(name)] = labelID
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, label := range stored.Labels {
		bc.trelloLabels[label.ID] = label
	}
	for _, member := range stored.Members {
		bc.members[member[0]] = member[1]
	}
	for _, field := range stored.Fields {
		bc.fields[field.ID] = field
	}
	return bc, nil
}

func noBoard() error { return taskimport.ItemFailure("Its board could not be imported.") }

// decodeCard is the card an item stores; nil when it has none or it does not decode.
func decodeCard(it item) *Card {
	if it.dataJSON == nil {
		return nil
	}
	var card Card
	if json.Unmarshal([]byte(*it.dataJSON), &card) != nil {
		return nil
	}
	return &card
}

// createTask is phase B for one card: its Orbit task, created silently under the recorded id.
func (s *Service) createTask(r *run, it *item) error {
	if _, ok := r.boards[it.boardID]; !ok {
		return noBoard()
	}
	card := decodeCard(*it)
	if card == nil {
		return taskimport.ItemFailure("The stored Trello card is invalid.")
	}
	taskID := id.New()
	if it.orbitID != nil {
		taskID = *it.orbitID
	} else {
		if err := s.recordOrbitID(r.db, r.importID, "card", it.trelloID, taskID); err != nil {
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
		input, err := s.taskInput(r, it.boardID, *card)
		if err != nil {
			return err
		}
		var completedAt *timestamp.Millis
		if card.DateLastActivity != nil {
			if millis, ok := taskimport.ParseInstantMillis(*card.DateLastActivity); ok {
				completedAt = ptr(timestamp.FromMillis(millis))
			}
		}
		if _, err := s.tasks.ImportTask(r.db, taskID, r.workspaceID, r.userID, input,
			tasks.ImportedTask{CompletedAt: completedAt}, r.requestID, timestamp.Now()); err != nil {
			return err
		}
	}
	for _, name := range cardText(r, it.boardID, *card, "").people {
		if err := importpeople.Record(r.db, s.db, r.workspaceID, importpeople.Trello, name, nil, taskID); err != nil {
			return err
		}
	}
	if _, err := s.db.Pool().ExecContext(r.db, "UPDATE trello_import_items SET state = 'created' WHERE import_id = $1 "+
		"AND kind = 'card' AND trello_id = $2", r.importID, it.trelloID); err != nil {
		return err
	}
	return s.touch(r.db, r.importID)
}

// taskInput is the Orbit task for a Trello card: status from its list, labels, assignees by full name, start and
// due dates, and a description with checklists and what Orbit has no field for.
func (s *Service) taskInput(r *run, boardID string, card Card) (tasks.CreateTask, error) {
	board, ok := r.boards[boardID]
	if !ok {
		return tasks.CreateTask{}, noBoard()
	}
	var names []storedLabel
	for _, labelID := range card.IDLabels {
		if label, ok := board.trelloLabels[labelID]; ok {
			names = append(names, label)
		}
	}
	list, ok := board.lists[card.IDList]
	if !ok {
		return tasks.CreateTask{}, taskimport.ItemFailure("Its list could not be imported.")
	}
	labels := []id.ID{}
	for _, label := range names {
		labelID, err := s.ensureLabel(r, boardID, label.Name, label.Color)
		if err != nil {
			return tasks.CreateTask{}, err
		}
		if !containsID(labels, labelID) {
			labels = append(labels, labelID)
		}
	}
	body := ""
	if card.Desc != nil {
		body = *card.Desc
	}
	text := cardText(r, boardID, card, body)
	r.report.UnmatchedMembers += text.unmatchedMembers
	r.report.LinksAdded += text.links
	addCount(&r.report.ChecklistsAdded, len(card.Checklists))
	title := ""
	if card.Name != nil {
		title = taskimport.Clamp(taskimport.TrimSpace(*card.Name), 500, 500)
	}
	if title == "" {
		title = "Untitled card"
	}
	sourceURL := card.ShortURL
	if sourceURL == nil {
		sourceURL = card.URL
	}
	if sourceURL != nil && (!strings.HasPrefix(*sourceURL, "https://") || len(*sourceURL) > 2_048) {
		sourceURL = nil
	}
	return tasks.CreateTask{
		ProjectID:   board.projectID,
		StatusID:    list.statusID,
		Title:       title,
		Description: text.markdown,
		SourceURL:   sourceURL,
		Priority:    "none",
		AssigneeIDs: text.assignees,
		LabelIDs:    labels,
		DueStartAt:  instant(card.Start),
		DueAt:       instant(card.Due),
	}, nil
}

// instant is an RFC 3339 instant in milliseconds; nil when absent or invalid.
func instant(value *string) *timestamp.Millis {
	if value == nil {
		return nil
	}
	millis, ok := taskimport.ParseInstantMillis(*value)
	if !ok {
		return nil
	}
	return ptr(timestamp.FromMillis(millis))
}

func containsID(ids []id.ID, wanted id.ID) bool {
	for _, value := range ids {
		if value == wanted {
			return true
		}
	}
	return false
}

// ensureLabel is the project's label with this name, created on first use in the Trello color.
func (s *Service) ensureLabel(r *run, boardID, name string, trelloColor *string) (id.ID, error) {
	key := strings.ToLower(name)
	board, ok := r.boards[boardID]
	if !ok {
		return id.ID{}, noBoard()
	}
	if labelID, ok := board.labels[key]; ok {
		return labelID, nil
	}
	color := taskimport.LabelColors[len(board.labels)%len(taskimport.LabelColors)]
	if trelloColor != nil {
		if hex, ok := labelColor(*trelloColor); ok {
			color = hex
		}
	}
	labelID, err := taskimport.FindOrCreateLabel(r.db, s.db, s.tasks, r.workspaceID, board.projectID, r.userID, name,
		color, r.requestID)
	if err != nil {
		return id.ID{}, err
	}
	board.labels[key] = labelID
	return labelID, nil
}

// upload is an uploaded file the card links: its URL, label and size when Trello told it.
type upload struct {
	url   string
	label *string
	size  *uint64
}

// fillTask is phase C for one card: uploaded files, then comments. Each step skips what an earlier attempt already
// did.
func (s *Service) fillTask(r *run, it item) error {
	if it.orbitID == nil {
		return taskimport.ItemFailure("The task was not created.")
	}
	taskID := *it.orbitID
	card := Card{}
	if decoded := decodeCard(it); decoded != nil {
		card = *decoded
	}

	// Uploaded attachments, then uploads linked from the description and the comments, each attached once.
	body := ""
	if card.Desc != nil {
		body = *card.Desc
	}
	var uploads []upload
	seen := map[string]bool{}
	for _, attachment := range card.Attachments {
		if attachment.URL != nil && attachment.IsUpload && r.client.IsDownloadURL(*attachment.URL) &&
			!seen[*attachment.URL] {
			seen[*attachment.URL] = true
			uploads = append(uploads, upload{url: *attachment.URL, label: attachment.Name, size: attachment.Bytes})
		}
	}
	markdowns := []string{body}
	for _, comment := range card.Comments {
		markdowns = append(markdowns, comment.Text)
	}
	for _, markdown := range markdowns {
		for _, link := range taskimport.MarkdownLinks(markdown) {
			if r.client.IsDownloadURL(link.URL) && !seen[link.URL] {
				seen[link.URL] = true
				uploads = append(uploads, upload{url: link.URL, label: link.Text})
			}
		}
	}
	files, err := s.attachUploads(r, taskID, uploads)
	if err != nil {
		return err
	}

	if taskimport.MentionsAny(body, files) {
		markdown := cardText(r, it.boardID, card, taskimport.RewriteLinks(body, files)).markdown
		var version int64
		if err := s.db.Pool().QueryRowContext(r.db, "SELECT version FROM tasks WHERE id = $1", taskID).
			Scan(&version); err != nil {
			return err
		}
		if _, err := s.tasks.UpdateTask(r.db, r.workspaceID, r.userID, tasks.TaskUpdate{ID: taskID,
			ExpectedVersion: uint64(max(version, 0)), Changes: tasks.TaskChanges{Description: &markdown}},
			r.requestID, timestamp.Now()); err != nil {
			return err
		}
	}

	// Comments, oldest first. The import writes them in that order, so the importer's comments already on the task
	// are the first ones.
	var written int64
	if err := s.db.Pool().QueryRowContext(r.db, "SELECT COUNT(*) FROM task_comments WHERE task_id = $1 AND "+
		"author_id = $2", taskID, r.userID).Scan(&written); err != nil {
		return err
	}
	for index, comment := range card.Comments {
		if int64(index) < written {
			continue
		}
		author := "Trello member"
		if comment.Author != nil {
			author = *comment.Author
		}
		header := "**" + taskimport.EscapeMarkdown(author) + "**"
		if comment.Date != nil {
			header += " · " + taskimport.DisplayInstant(*comment.Date)
		}
		text := taskimport.RewriteLinks(taskimport.TrimSpace(comment.Text), files)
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

// attachUploads downloads and attaches the uploads (a file already attached, by content, is reused) and returns
// each Trello URL with the Orbit URL that replaces it.
func (s *Service) attachUploads(r *run, taskID id.ID, uploads []upload) ([]taskimport.FileURL, error) {
	if len(uploads) == 0 {
		return nil, nil
	}
	attached, err := s.attachments.TaskFiles(r.db, r.workspaceID, taskID)
	if err != nil {
		return nil, taskimport.TransientFailure(err.Error())
	}
	maxBytes := s.settings.MaxFileBytes
	var files []taskimport.FileURL
	for _, up := range uploads {
		if up.size != nil && *up.size > maxBytes {
			r.report.MissingFiles++
			continue
		}
		file, err := r.client.DownloadFile(r.ctx, up.url, maxBytes)
		if err != nil {
			switch kind, _ := kindOf(err); kind {
			case KindFileRefused:
				r.report.RefusedFiles++
				continue
			case KindRateLimited, KindHTTP:
				return nil, failureOf(err)
			}
			slog.Debug("Trello file download skipped", "error", err)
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

// shouldStop: whether to stop before the next item; a workspace that became read-only fails the import.
func (s *Service) shouldStop(r *run) (bool, error) {
	if r.ctx.Err() != nil {
		return true, nil
	}
	if err := taskimport.EnsureWritable(r.db, r.workspaceID); err != nil {
		return false, err
	}
	var status string
	err := s.db.Pool().QueryRowContext(r.db, "SELECT status FROM trello_imports WHERE id = $1", r.importID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return status != "importing", nil
}

func (s *Service) recordOrbitID(ctx context.Context, importID id.ID, kind, trelloID string, orbitID id.ID) error {
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE trello_import_items SET orbit_id = $1 WHERE import_id = $2 AND "+
		"kind = $3 AND trello_id = $4", orbitID, importID, kind, trelloID)
	return err
}

func (s *Service) failItem(ctx context.Context, importID id.ID, kind, trelloID, message string) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE trello_import_items SET state = 'failed', error = $1, data_json = NULL "+
		"WHERE import_id = $2 AND kind = $3 AND trello_id = $4 AND state <> 'failed'",
		taskimport.Clamp(message, 500, 2_000), importID, kind, trelloID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE trello_imports SET failed = failed + $1, updated_at = $2 WHERE id = $3",
		changed, timestamp.Now(), importID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) touch(ctx context.Context, importID id.ID) error {
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE trello_imports SET updated_at = $1 WHERE id = $2", timestamp.Now(),
		importID)
	return err
}

func (s *Service) saveReport(r *run) error {
	_, err := s.db.Pool().ExecContext(r.db, "UPDATE trello_imports SET report_json = $1, updated_at = $2 WHERE id = $3",
		marshal(r.report), timestamp.Now(), r.importID)
	return err
}

// finish moves an open import to a final state and deletes its credentials.
func (s *Service) finish(ctx context.Context, importID id.ID, status string, message *string) error {
	if message != nil {
		message = ptr(taskimport.Clamp(*message, 500, 2_000))
	}
	_, err := s.db.Pool().ExecContext(ctx, "UPDATE trello_imports SET status = $1, key_ciphertext = NULL, "+
		"token_ciphertext = NULL, error = $2, updated_at = $3 WHERE id = $4 AND status IN "+open,
		status, message, timestamp.Now(), importID)
	return err
}

// clientFor is client_for: the client of the stored key and token, or nil and why not.
func (s *Service) clientFor(keyCiphertext, tokenCiphertext []byte) (*Client, string) {
	if s.settings.AppKey == nil {
		return nil, "The server app key is not configured."
	}
	if keyCiphertext == nil || tokenCiphertext == nil {
		return nil, "The Trello API key and token were deleted."
	}
	key, err := secretbox.DecryptSecret(s.settings.AppKey, keyCiphertext)
	if err != nil {
		return nil, "The Trello API key or token could not be decrypted."
	}
	token, err := secretbox.DecryptSecret(s.settings.AppKey, tokenCiphertext)
	if err != nil {
		return nil, "The Trello API key or token could not be decrypted."
	}
	client, err := NewClient(key, token, s.settings.Client)
	if err != nil {
		return nil, "The Trello API key or token is invalid."
	}
	return client, ""
}

func (s *Service) enqueue(ctx context.Context, kind jobs.JobKind, importID, workspaceID id.ID) error {
	payload, err := jsonx.Marshal(map[string]string{"import_id": importID.String()})
	if err != nil {
		return err
	}
	if _, err := s.jobs.Enqueue(ctx, jobs.NewJob(kind, payload, timestamp.Now()).
		WithWorkspace(workspaceID.String())); err != nil {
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
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT trello_id, board_id, title, data_json, orbit_id, state "+
		"FROM trello_import_items WHERE import_id = $1 AND kind = $2 ORDER BY position", importID, kind)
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
		if err := rows.Scan(&it.trelloID, &it.boardID, &it.title, &it.dataJSON, &orbitID, &it.state); err != nil {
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
	err := s.db.Pool().QueryRowContext(ctx, "SELECT id, workspace_id, status, trello_user_name, tree_json, "+
		"selection_json, total, done, failed, report_json, error, created_at, updated_at FROM trello_imports "+
		"WHERE id = $1 AND workspace_id = $2 AND user_id = $3", importID, workspaceID, userID).
		Scan(&view.ID, &view.WorkspaceID, &status, &view.TrelloUserName, &treeJSON, &selectionJSON, &total, &done,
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
		view.Tree = &tree
	}
	if selectionJSON != nil {
		stored := decodeReport(reportJSON)
		report := Report{CommentsImported: stored.CommentsImported, FilesImported: stored.FilesImported,
			MissingFiles: stored.MissingFiles, RefusedFiles: stored.RefusedFiles, LinksAdded: stored.LinksAdded,
			ChecklistsAdded: stored.ChecklistsAdded, UnmatchedMembers: stored.UnmatchedMembers,
			ArchivedListsSkipped: stored.ArchivedListsSkipped, ArchivedCardsSkipped: stored.ArchivedCardsSkipped,
			Failures: []FailureItem{}}
		rows, err := s.db.Pool().QueryContext(ctx, "SELECT trello_id, kind, title, error FROM trello_import_items "+
			"WHERE import_id = $1 AND state = 'failed' ORDER BY position LIMIT $2", importID, maxFailuresListed)
		if err != nil {
			return Import{}, err
		}
		for rows.Next() {
			var (
				failure FailureItem
				message *string
			)
			if err := rows.Scan(&failure.TrelloID, &failure.Kind, &failure.Title, &message); err != nil {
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
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT items.orbit_id FROM trello_import_items AS items "+
		"JOIN projects ON projects.id = items.orbit_id "+
		"WHERE items.import_id = $1 AND items.kind = 'board' AND projects.workspace_id = $2 "+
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

// rejectedCredential is which credential a 401 body names: Trello answers "invalid key" for a bad key and
// "invalid token", "expired token" or similar for a bad token.
func rejectedCredential(message string) Credential {
	lower := strings.ToLower(message)
	if strings.Contains(lower, "key") && !strings.Contains(lower, "token") {
		return CredentialKey
	}
	return CredentialToken
}

// labelColor is the hex color of a Trello label color (green, red_dark, …).
func labelColor(color string) (string, bool) {
	base, _, _ := strings.Cut(color, "_")
	for _, pair := range trelloColors {
		if pair[0] == base {
			return pair[1], true
		}
	}
	return "", false
}

func toStoredField(field CustomField) storedField {
	name := "Field"
	if field.Name != nil {
		name = *field.Name
	}
	stored := storedField{ID: field.ID, Name: taskimport.Clamp(taskimport.TrimSpace(name), 100, 400),
		Options: [][2]string{}}
	if field.Kind != nil {
		stored.Kind = *field.Kind
	}
	for _, option := range field.Options {
		if text, ok := option.Value.get("text"); ok {
			stored.Options = append(stored.Options, [2]string{option.ID, text})
		}
	}
	return stored
}

// cardTextResult is CardText: a card's description and the members it could not assign.
type cardTextResult struct {
	markdown  string
	assignees []id.ID
	// unmatchedMembers is the members named in the description instead.
	unmatchedMembers uint32
	// people is the card members no Orbit member has the full name of: mapped in Settings → Import, or named in
	// the description.
	people []string
	links  uint32
}

// cardText is the card's description from body (its markdown, or the markdown with file URLs rewritten), with its
// assignees: the same on every call, so phase C can rewrite it.
func cardText(r *run, boardID string, card Card, body string) cardTextResult {
	board := r.boards[boardID]
	assignees := []id.ID{}
	var unmatched, people []string
	for _, member := range card.IDMembers {
		name := "Trello member"
		if board != nil {
			if known, ok := board.members[member]; ok {
				name = known
			}
		}
		named := r.memberNamed(name)
		if named == nil {
			people = append(people, name)
			named = importpeople.MappedMember(r.mapped, name)
		}
		switch {
		case named == nil:
			unmatched = append(unmatched, name)
		case !containsID(assignees, *named):
			assignees = append(assignees, *named)
		}
	}
	completed := false
	if board != nil {
		if list, ok := board.lists[card.IDList]; ok {
			completed = list.category == "completed"
		}
	}
	var fields []taskimport.FieldValue
	if len(unmatched) > 0 {
		fields = append(fields, taskimport.FieldValue{Name: "Members", Value: strings.Join(unmatched, ", ")})
	}
	if card.DueComplete && card.Due != nil && !completed {
		fields = append(fields, taskimport.FieldValue{Name: "Due date", Value: "marked complete"})
	}
	if board != nil {
		fields = append(fields, customFieldLines(board, card)...)
	}
	var links []taskimport.Link
	for _, attachment := range card.Attachments {
		if attachment.IsUpload || attachment.URL == nil {
			continue
		}
		url := *attachment.URL
		if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
			continue
		}
		title := url
		if attachment.Name != nil && taskimport.TrimSpace(*attachment.Name) != "" {
			title = *attachment.Name
		}
		links = append(links, taskimport.Link{Title: title, URL: url})
	}
	return cardTextResult{
		markdown:         taskimport.WithSourceDetails(withChecklists(body, card.Checklists), "Trello", fields, links),
		assignees:        assignees,
		unmatchedMembers: uint32(min(len(unmatched), math.MaxUint32)),
		people:           people,
		links:            uint32(min(len(links), math.MaxUint32)),
	}
}

// customFieldLines is (field name, value) of the card's custom field values.
func customFieldLines(board *boardContext, card Card) []taskimport.FieldValue {
	var lines []taskimport.FieldValue
	for _, it := range card.CustomFieldItems {
		field, ok := board.fields[it.IDCustomField]
		if !ok {
			continue
		}
		var text string
		switch {
		case field.Kind == "list" && it.IDValue != nil:
			found := false
			for _, option := range field.Options {
				if option[0] == *it.IDValue {
					text, found = option[1], true
					break
				}
			}
			if !found {
				continue
			}
		case it.Value == nil:
			continue
		case field.Kind == "checkbox":
			text = "no"
			if checked, ok := it.Value.get("checked"); ok && checked == "true" {
				text = "yes"
			}
		case field.Kind == "date":
			date, ok := it.Value.get("date")
			if !ok {
				continue
			}
			text = taskimport.DisplayInstant(date)
		default:
			key := "number"
			if it.Value.has("text") {
				key = "text"
			}
			value, ok := it.Value.get(key)
			if !ok {
				continue
			}
			text = value
		}
		if text = taskimport.TrimSpace(text); text != "" {
			lines = append(lines, taskimport.FieldValue{Name: field.Name, Value: taskimport.Clamp(text, 500, 2_000)})
		}
	}
	return lines
}

var lineBreaks = strings.NewReplacer("\r", " ", "\n", " ")

// withChecklists appends each checklist as a bold name over a task list (- [x] item), which Orbit turns into
// checklist blocks.
func withChecklists(body string, checklists []Checklist) string {
	var markdown strings.Builder
	markdown.WriteString(taskimport.TrimSpace(body))
	for _, checklist := range checklists {
		if markdown.Len() > 0 {
			markdown.WriteString("\n\n")
		}
		name := "Checklist"
		if checklist.Name != nil && taskimport.TrimSpace(*checklist.Name) != "" {
			name = taskimport.TrimSpace(*checklist.Name)
		}
		markdown.WriteString("**" + taskimport.EscapeMarkdown(lineBreaks.Replace(name)) + "**\n")
		for _, check := range checklist.CheckItems {
			mark := " "
			if check.State != nil && *check.State == "complete" {
				mark = "x"
			}
			text := ""
			if check.Name != nil {
				text = lineBreaks.Replace(*check.Name)
			}
			markdown.WriteString("\n- [" + mark + "] " + taskimport.TrimSpace(text))
		}
	}
	return markdown.String()
}
