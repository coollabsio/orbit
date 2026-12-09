// Package orbitimport is the import from another Orbit instance. A member
// pastes the other instance's URL and an export API token (or uploads an export ZIP), an orbit.fetch job starts
// the remote export, waits for it, downloads the archive and reads its manifest and tree, the member picks what to
// import, and an orbit.import job creates the teamspaces, projects, tasks, pages, channels and messages in this
// workspace.
//
// State machine (orbit_imports.status), as for the Linear import: scanning → ready → queued → importing →
// completed; any active state can become failed or cancelled, and a ready import that is not started within 24
// hours becomes expired. While scanning, phase tells where the fetch is (exporting, downloading, reading). The token
// is stored only as ciphertext under the app key, deleted as soon as the archive is stored, and NULL in every final
// state (a CHECK enforces it). The archive is deleted when the import reaches a final state.
//
// Every record the import creates is remembered in orbit_import_links by the source workspace's id, the record's
// id there and a scope: "" for full imports, the importer's user id for personal imports. A full import reads and
// writes only scope "". A personal import writes only its own scope and reads it to resume; it reads scope "" only
// to leave alone what a full import already created (counted as existing, nothing written into it). The source
// workspace id comes from the archive, which a personal importer controls, so no import may write into a record of
// another scope. Jobs carry only the import id; progress lives in orbit_import_items, so a restarted job continues
// where it stopped.
//
// The API methods (this file) take the request's context. The job methods (jobs.go and the item files) write to
// the database with a context without the job's cancellation, so the job's cancellation does not cancel them; the job's ctx stops the remote requests and tells shutdown apart.
package orbitimport

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/custompages"
	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/obsidian"
	"github.com/coollabsio/orbit/server/internal/pagecomments"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
	"github.com/coollabsio/orbit/server/internal/workspaceexport"
)

const (
	// MaxArchiveBytes is the largest archive the import downloads or accepts as an upload.
	MaxArchiveBytes uint64 = 5 * 1024 * 1024 * 1024
	// ReadyTTL: a fetched import waits this long for "start" before its archive is deleted.
	ReadyTTL = 24 * time.Hour
	// exportWait: the remote export may take this long before the fetch gives up.
	exportWait = 24 * time.Hour
	// stalledAfter: an active import that made no progress for this long is failed by the cleanup.
	stalledAfter        = 24 * time.Hour
	maxFailuresListed   = 200
	maxUnmatchedListed  = 200
	maxListedImports    = 20
	maxSelected         = 10_000
	activeStatuses      = "('scanning', 'queued', 'importing')"
	openStatuses        = "('scanning', 'ready', 'queued', 'importing')"
	finalStatuses       = "('completed', 'failed', 'cancelled', 'expired')"
	repeatedErrorsText  = "The import stopped after repeated errors."
	invalidStoredText   = "Stored import data is invalid."
	fullImportNeedsText = "A full import needs an owner or administrator of this workspace."
	memberLeftText      = "The importing member left the workspace."
)

// Settings are OrbitImportSettings.
type Settings struct {
	// AppKey is the server app key; without it no import can store its token.
	AppKey *[32]byte
	// MaxFileBytes is the largest file inside the archive that is imported (the upload limit for one file).
	MaxFileBytes uint64
	// MaxArchiveBytes is the largest archive downloaded or uploaded.
	MaxArchiveBytes uint64
	// AllowLocal (development only) lets the instance URL be http://127.0.0.1:<port>.
	AllowLocal bool
	// Version is the app version, for the User-Agent of the client.
	Version string
}

// Service is OrbitImportService: the API methods and the two jobs.
type Service struct {
	db           *db.Database
	tasks        *tasks.Store
	attachments  *attachments.Store
	pages        *pages.Store
	pageFiles    *pagefiles.Store
	pageComments *pagecomments.Store
	teamspaces   *teamspaces.Store
	chat         *chat.Store
	customPages  *custompages.Store
	uploads      *files.UploadService
	jobs         *jobs.JobStore
	archives     *obsidian.ArchiveStore
	settings     Settings
}

func NewService(database *db.Database, uploads *files.UploadService, archives *obsidian.ArchiveStore,
	settings Settings) *Service {
	return &Service{
		db:           database,
		tasks:        tasks.NewStore(database),
		attachments:  attachments.NewStore(database, uploads),
		pages:        pages.NewStore(database),
		pageFiles:    pagefiles.NewStore(database, uploads),
		pageComments: pagecomments.NewStore(database),
		teamspaces:   teamspaces.NewStore(database),
		chat:         chat.NewStore(database).WithUploads(uploads),
		customPages:  custompages.NewStore(database, nil, ""),
		uploads:      uploads,
		jobs:         jobs.NewJobStore(database),
		archives:     archives,
		settings:     settings,
	}
}

// MaxArchive is the largest upload the route accepts.
func (s *Service) MaxArchive() uint64 { return s.settings.MaxArchiveBytes }

// Errors of the import API (OrbitImportError). Any other error is Unavailable (a 500).
var (
	ErrNotFound          = errors.New("import not found")
	ErrAppKeyMissing     = errors.New("the app key is not configured")
	ErrURLInvalid        = errors.New("the instance URL is invalid")
	ErrTokenInvalid      = errors.New("the API token is invalid")
	ErrScopeMissing      = errors.New("the API token has no export scope")
	ErrUnreachable       = errors.New("the other Orbit instance is unreachable")
	ErrExportTooLarge    = errors.New("the archive is too large")
	ErrFormatUnsupported = errors.New("the archive is not a supported workspace export")
	ErrInProgress        = errors.New("another import is in progress")
	ErrStateConflict     = errors.New("the import is not in a state that allows this")
	// ErrForbidden: a full import needs an owner or admin of the target workspace.
	ErrForbidden = errors.New("the member may not run this import")
)

// InvalidError is OrbitImportError::Invalid.
type InvalidError struct{ Field string }

func (e *InvalidError) Error() string { return "invalid input: " + e.Field }

// unavailableText is the Display of OrbitImportError::Unavailable, which never shows its cause.
const unavailableText = "import storage is unavailable"

func unavailable(message string) error { return errors.New(unavailableText + ": " + message) }

// Status is orbit_imports.status (OrbitImportStatus).
type Status string

const (
	// StatusScanning: the fetch job is exporting, downloading or reading the archive.
	StatusScanning Status = "scanning"
	// StatusReady: the tree is ready; waiting for start (the archive is deleted after 24 hours).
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

// Phase is where a scanning import is (OrbitImportPhase).
type Phase string

const (
	// PhaseExporting: waiting for the other instance to write the export.
	PhaseExporting   Phase = "exporting"
	PhaseDownloading Phase = "downloading"
	// PhaseReading: checking the archive and building the tree.
	PhaseReading Phase = "reading"
)

func parsePhase(value *string) *Phase {
	if value == nil {
		return nil
	}
	switch phase := Phase(*value); phase {
	case PhaseExporting, PhaseDownloading, PhaseReading:
		return &phase
	}
	return nil
}

// SourceKind is OrbitImportSourceKind: url (pulled with an export API token) or upload (an uploaded ZIP).
type SourceKind string

const (
	SourceURL    SourceKind = "url"
	SourceUpload SourceKind = "upload"
)

type Source struct {
	Kind SourceKind `json:"kind"`
	// URL is the other instance's origin; null for an upload.
	URL *string `json:"url"`
	// WorkspaceName is the source workspace's name, once known.
	WorkspaceName *string `json:"workspace_name"`
	// ExportedByEmail is who made the export, once known.
	ExportedByEmail *string `json:"exported_by_email"`
}

type Progress struct {
	// Total is the items planned (teamspaces, projects, tasks, pages, channels).
	Total  uint64 `json:"total"`
	Done   uint64 `json:"done"`
	Failed uint64 `json:"failed"`
}

type TreeProject struct {
	ID        string `json:"id"`
	Key       string `json:"key"`
	Name      string `json:"name"`
	TaskCount uint64 `json:"task_count"`
}

type TreeTeamspace struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	PageCount uint64 `json:"page_count"`
}

type TreeChannel struct {
	ID string `json:"id"`
	// Kind is public, private or dm.
	Kind string `json:"kind"`
	// Name: a DM is named after its members.
	Name         string `json:"name"`
	MessageCount uint64 `json:"message_count"`
}

type TreeDrive struct {
	ID string `json:"id"`
	// Kind is personal (a member's My Drive) or shared.
	Kind string `json:"kind"`
	Name string `json:"name"`
	// OwnerName is, for a My Drive, the name of the member it belongs to, when the archive says.
	OwnerName *string `json:"owner_name,omitempty"`
	// ItemCount is the folders and files the archive holds for the drive.
	ItemCount uint64 `json:"item_count"`
}

// Tree is what the archive holds, for the selection (OrbitImportTree).
type Tree struct {
	Projects   []TreeProject   `json:"projects"`
	Teamspaces []TreeTeamspace `json:"teamspaces"`
	// PrivatePageCount is the private pages of the member who made the export.
	PrivatePageCount uint64 `json:"private_page_count"`
	// CustomPageCount is the sidebar's custom pages (full exports only); absent in a tree stored before them.
	CustomPageCount uint64        `json:"custom_page_count"`
	Channels        []TreeChannel `json:"channels"`
	// Drives of the archive. Archives made before Drive have none.
	Drives []TreeDrive `json:"drives"`
}

func newTree() Tree {
	return Tree{Projects: []TreeProject{}, Teamspaces: []TreeTeamspace{}, Channels: []TreeChannel{},
		Drives: []TreeDrive{}}
}

// UnmarshalJSON decodes the JSON: the lists are required, custom_page_count defaults to 0 and drives to [].
func (t *Tree) UnmarshalJSON(data []byte) error {
	var raw struct {
		Projects         *[]TreeProject   `json:"projects"`
		Teamspaces       *[]TreeTeamspace `json:"teamspaces"`
		PrivatePageCount *uint64          `json:"private_page_count"`
		CustomPageCount  uint64           `json:"custom_page_count"`
		Channels         *[]TreeChannel   `json:"channels"`
		Drives           []TreeDrive      `json:"drives"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.Projects == nil || raw.Teamspaces == nil || raw.PrivatePageCount == nil || raw.Channels == nil {
		return errors.New("missing field")
	}
	*t = Tree{Projects: *raw.Projects, Teamspaces: *raw.Teamspaces, PrivatePageCount: *raw.PrivatePageCount,
		CustomPageCount: raw.CustomPageCount, Channels: *raw.Channels, Drives: raw.Drives}
	if t.Drives == nil {
		t.Drives = []TreeDrive{}
	}
	return nil
}

// Selection is what to import (OrbitImportSelection). Personal mode accepts only include_private_pages,
// channel_ids and the member's My Drive in drive_ids.
type Selection struct {
	ProjectIDs          []string `json:"project_ids"`
	TeamspaceIDs        []string `json:"teamspace_ids"`
	IncludePrivatePages bool     `json:"include_private_pages"`
	// IncludeCustomPages: the sidebar's custom pages; a page whose address this workspace already uses is skipped.
	IncludeCustomPages bool     `json:"include_custom_pages"`
	ChannelIDs         []string `json:"channel_ids"`
	// DriveIDs are the drives to import: a shared drive, or a My Drive (which is merged into a folder when the owner
	// has one here).
	DriveIDs []string `json:"drive_ids"`
}

// UnmarshalJSON decodes the JSON: missing fields default, unknown fields and nulls
// are refused.
func (s *Selection) UnmarshalJSON(data []byte) error {
	type plain Selection
	var decoded plain
	if err := strictDecode(data, &decoded); err != nil {
		return err
	}
	*s = Selection(decoded)
	s.normalize()
	return nil
}

// strictDecode decodes the JSON: every field is optional, but unknown
// fields and null are refused.
func strictDecode(data []byte, dst any) error {
	fields, ok := fieldsOf(data)
	if !ok {
		return errors.New("invalid type: expected a map")
	}
	for name, raw := range fields {
		switch name {
		case "project_ids", "teamspace_ids", "include_private_pages", "include_custom_pages", "channel_ids",
			"drive_ids":
		default:
			return errors.New("unknown field `" + name + "`")
		}
		if isNull(raw) {
			return errors.New("invalid type: null")
		}
	}
	return json.Unmarshal(data, dst)
}

func (s *Selection) normalize() {
	for _, list := range []*[]string{&s.ProjectIDs, &s.TeamspaceIDs, &s.ChannelIDs, &s.DriveIDs} {
		if *list == nil {
			*list = []string{}
		}
	}
}

type Created struct {
	Projects uint64 `json:"projects"`
	Tasks    uint64 `json:"tasks"`
	Pages    uint64 `json:"pages"`
	Channels uint64 `json:"channels"`
	Messages uint64 `json:"messages"`
	Files    uint64 `json:"files"`
	// Drives is the drives created, and My Drives that received a folder.
	Drives uint64 `json:"drives"`
	// DriveFolders is the folders of drives.
	DriveFolders uint64 `json:"drive_folders"`
	CustomPages  uint64 `json:"custom_pages"`
}

type UnmatchedUser struct {
	Name  string  `json:"name"`
	Email *string `json:"email"`
}

type Failure struct {
	// Kind is teamspace, project, task, page, channel or drive_file.
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Error string `json:"error"`
}

type Report struct {
	Created Created `json:"created"`
	// SkippedExisting is the records an earlier import of the same source workspace had already created.
	SkippedExisting uint64 `json:"skipped_existing"`
	// UnmatchedUsers are source members without an Orbit member of the same email here; their tasks are unassigned
	// and their comments and messages are written by the importer with a header.
	UnmatchedUsers []UnmatchedUser `json:"unmatched_users"`
	// Failures are the first 200 items that could not be imported.
	Failures []Failure `json:"failures"`
	// MembersMustImportPrivate: a full import never holds other members' private pages, private channels or DMs:
	// each member imports them with their own personal token.
	MembersMustImportPrivate bool `json:"members_must_import_private"`
}

// storedReport is the report's counts as orbit_imports.report_json keeps them (StoredReport).
type storedReport struct {
	Created         Created         `json:"created"`
	SkippedExisting uint64          `json:"skipped_existing"`
	UnmatchedUsers  []UnmatchedUser `json:"unmatched_users"`
	// DriveItemsPlanned is the Drive items counted into the import's total, once.
	DriveItemsPlanned uint64 `json:"drive_items_planned"`
	// SkippedDriveFiles are the first Drive files that were left out, with the reason.
	SkippedDriveFiles []storedFailure `json:"skipped_drive_files"`
}

// storedFailure is a Drive file that was left out (StoredFailure).
type storedFailure struct {
	Title string `json:"title"`
	Error string `json:"error"`
}

func newStoredReport() storedReport {
	return storedReport{UnmatchedUsers: []UnmatchedUser{}, SkippedDriveFiles: []storedFailure{}}
}

// decodeStoredReport is report_json parsed, or the default when it is missing or invalid.
func decodeStoredReport(text *string) storedReport {
	report := newStoredReport()
	if text == nil || json.Unmarshal([]byte(*text), &report) != nil {
		return newStoredReport()
	}
	if report.UnmatchedUsers == nil {
		report.UnmatchedUsers = []UnmatchedUser{}
	}
	if report.SkippedDriveFiles == nil {
		report.SkippedDriveFiles = []storedFailure{}
	}
	return report
}

// OrbitImport is an Orbit import. It never contains the token.
type OrbitImport struct {
	ID id.ID `json:"id"`
	// Mode is known from the token's scope (URL) or the manifest (upload, once read).
	Mode   *workspaceexport.ExportMode `json:"mode"`
	Source Source                      `json:"source"`
	Status Status                      `json:"status"`
	Phase  *Phase                      `json:"phase"`
	// Progress of the import.
	Progress Progress `json:"progress"`
	Error    *string  `json:"error"`
	// Tree is only in GET …/{id}?include=tree, once ready.
	Tree *Tree `json:"tree"`
	// Report is set once the import was started.
	Report    *Report          `json:"report"`
	CreatedAt timestamp.Millis `json:"created_at"`
	UpdatedAt timestamp.Millis `json:"updated_at"`
}

// Upload is an upload being received: the route writes the file to Path, then calls CreateUpload.
type Upload struct {
	ID   id.ID
	Path string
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

// exec runs a statement on the pool and returns the rows it changed.
func (s *Service) exec(ctx context.Context, query string, args ...any) (int64, error) {
	result, err := s.db.Pool().ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// Create validates the token with the other instance (GET /me), reads the export mode from its scope, checks
// that the member may run an import of that mode here, stores the token encrypted and queues the fetch. A member
// has at most one active Orbit import.
func (s *Service) Create(ctx context.Context, workspaceID, userID id.ID, rawURL, token string) (OrbitImport, error) {
	if err := s.requireImporter(ctx, workspaceID, userID, nil); err != nil {
		return OrbitImport{}, err
	}
	appKey := s.settings.AppKey
	if appKey == nil {
		return OrbitImport{}, ErrAppKeyMissing
	}
	allowLocal := s.settings.AllowLocal
	origin, err := ParseOrigin(rawURL, allowLocal)
	if err != nil {
		return OrbitImport{}, ErrURLInvalid
	}
	client, err := NewOrbitClient(origin, token, allowLocal, s.settings.Version)
	if err != nil {
		return OrbitImport{}, ErrTokenInvalid
	}
	now := timestamp.Now()
	if _, err := s.ExpireStale(ctx, now); err != nil {
		return OrbitImport{}, err
	}
	if active, err := hasActiveImport(ctx, s.db.Pool(), userID); err != nil || active {
		return OrbitImport{}, orInProgress(err)
	}
	me, err := client.Me(ctx)
	switch {
	case err == nil:
	case isClientError(err, clientTokenInvalid):
		return OrbitImport{}, ErrTokenInvalid
	case isClientError(err, clientUnreachable):
		slog.Warn("Orbit import token validation failed", "error", err)
		return OrbitImport{}, ErrUnreachable
	default:
		slog.Warn("Orbit import token validation refused", "error", err)
		return OrbitImport{}, ErrTokenInvalid
	}
	mode, ok := me.ExportMode()
	if !ok || me.ServiceAccount != nil {
		return OrbitImport{}, ErrScopeMissing
	}
	if err := s.requireImporter(ctx, workspaceID, userID, &mode); err != nil {
		return OrbitImport{}, err
	}
	ciphertext, err := secretbox.EncryptSecret(appKey, taskimport.TrimSpace(token))
	if err != nil {
		return OrbitImport{}, unavailable("token encryption failed")
	}

	importID := id.New()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return OrbitImport{}, err
	}
	defer tx.Rollback()
	if active, err := hasActiveImport(ctx, tx, userID); err != nil || active {
		return OrbitImport{}, orInProgress(err)
	}
	if err := cancelReady(ctx, tx, workspaceID, userID, now); err != nil {
		return OrbitImport{}, err
	}
	var exportedBy *string
	if me.User != nil {
		exportedBy = ptr(notion.Clamp(me.User.Email, 320, 1_000))
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO orbit_imports (id, workspace_id, user_id, status, phase, mode, "+
		"source_kind, source_url, source_workspace_name, exported_by_email, token_ciphertext, created_at, updated_at) "+
		"VALUES ($1, $2, $3, 'scanning', 'exporting', $4, 'url', $5, $6, $7, $8, $9, $10)",
		importID, workspaceID, userID, string(mode), strings.TrimRight(origin, "/"),
		notion.Clamp(me.Workspace.Name, 200, 800), exportedBy, ciphertext, now, now); err != nil {
		return OrbitImport{}, err
	}
	if err := tx.Commit(); err != nil {
		return OrbitImport{}, err
	}
	if err := s.enqueue(ctx, FetchJobKind(), importID, workspaceID); err != nil {
		if finishErr := s.finish(ctx, importID, "failed", ptr("The fetch could not be queued.")); finishErr != nil {
			return OrbitImport{}, finishErr
		}
		return OrbitImport{}, err
	}
	return s.Get(ctx, workspaceID, userID, importID, false)
}

func orInProgress(err error) error {
	if err != nil {
		return err
	}
	return ErrInProgress
}

// PrepareUpload checks that the member may upload now and returns where to write the upload.
func (s *Service) PrepareUpload(ctx context.Context, workspaceID, userID id.ID) (Upload, error) {
	if err := s.requireImporter(ctx, workspaceID, userID, nil); err != nil {
		return Upload{}, err
	}
	if _, err := s.ExpireStale(ctx, timestamp.Now()); err != nil {
		return Upload{}, err
	}
	if active, err := hasActiveImport(ctx, s.db.Pool(), userID); err != nil || active {
		return Upload{}, orInProgress(err)
	}
	uploadID := id.New()
	path, err := s.archives.PartialPath(workspaceID, uploadID)
	if err != nil {
		return Upload{}, unavailable(err.Error())
	}
	return Upload{ID: uploadID, Path: path}, nil
}

// CreateUpload stores a received upload and queues the fetch job, which goes straight to reading the archive. The
// upload file is gone afterwards in every case.
func (s *Service) CreateUpload(ctx context.Context, workspaceID, userID id.ID, upload Upload,
	size uint64) (OrbitImport, error) {
	importID, err := s.storeUpload(ctx, workspaceID, userID, upload, size)
	_ = os.Remove(upload.Path)
	if err != nil {
		return OrbitImport{}, err
	}
	if err := s.enqueue(ctx, FetchJobKind(), importID, workspaceID); err != nil {
		if finishErr := s.finish(ctx, importID, "failed", ptr("The scan could not be queued.")); finishErr != nil {
			return OrbitImport{}, finishErr
		}
		return OrbitImport{}, err
	}
	return s.Get(ctx, workspaceID, userID, importID, false)
}

func (s *Service) storeUpload(ctx context.Context, workspaceID, userID id.ID, upload Upload,
	size uint64) (id.ID, error) {
	if !isZip(upload.Path) {
		return id.ID{}, ErrFormatUnsupported
	}
	location, err := s.archives.Store(ctx, workspaceID, upload.ID, upload.Path)
	if err != nil {
		return id.ID{}, unavailable(err.Error())
	}
	now := timestamp.Now()
	inserted := func() error {
		tx, err := s.db.ImmediateTransaction(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if active, err := hasActiveImport(ctx, tx, userID); err != nil || active {
			return orInProgress(err)
		}
		if err := cancelReady(ctx, tx, workspaceID, userID, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO orbit_imports (id, workspace_id, user_id, status, phase, "+
			"source_kind, archive_location, archive_bytes, created_at, updated_at) "+
			"VALUES ($1, $2, $3, 'scanning', 'reading', 'upload', $4, $5, $6, $7)",
			upload.ID, workspaceID, userID, string(location), int64(min(size, uint64(1)<<63-1)), now, now); err != nil {
			return err
		}
		return tx.Commit()
	}()
	if inserted != nil {
		_ = s.archives.Delete(context.WithoutCancel(ctx), workspaceID, upload.ID, location)
		return id.ID{}, inserted
	}
	return upload.ID, nil
}

// cancelReady: the member's unstarted imports in this workspace are cancelled when a new one starts.
func cancelReady(ctx context.Context, tx *sql.Tx, workspaceID, userID id.ID, now timestamp.Millis) error {
	_, err := tx.ExecContext(ctx, "UPDATE orbit_imports SET status = 'cancelled', token_ciphertext = NULL, "+
		"updated_at = $1 WHERE user_id = $2 AND workspace_id = $3 AND status = 'ready'", now, userID, workspaceID)
	return err
}

// List is the member's recent imports in this workspace, newest first (no trees).
func (s *Service) List(ctx context.Context, workspaceID, userID id.ID) ([]OrbitImport, error) {
	if err := s.requireImporter(ctx, workspaceID, userID, nil); err != nil {
		return nil, err
	}
	if _, err := s.expireRows(ctx, timestamp.Now(), &member{workspaceID, userID}); err != nil {
		return nil, err
	}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT id FROM orbit_imports WHERE workspace_id = $1 AND "+
		"user_id = $2 ORDER BY created_at DESC, id DESC LIMIT $3", workspaceID, userID, int64(maxListedImports))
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
	imports := make([]OrbitImport, 0, len(ids))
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

// Get is one of the member's imports; the tree only withTree. Other members (admins included) get ErrNotFound.
func (s *Service) Get(ctx context.Context, workspaceID, userID, importID id.ID, withTree bool) (OrbitImport, error) {
	if err := s.requireImporter(ctx, workspaceID, userID, nil); err != nil {
		return OrbitImport{}, err
	}
	if _, err := s.expireRows(ctx, timestamp.Now(), &member{workspaceID, userID}); err != nil {
		return OrbitImport{}, err
	}
	return s.loadView(ctx, workspaceID, userID, importID, withTree)
}

// Start stores the selection and queues the import job. Every id must be in the tree, and a personal import
// selects only private pages, channels and the member's My Drive.
func (s *Service) Start(ctx context.Context, workspaceID, userID, importID id.ID,
	selection Selection) (OrbitImport, error) {
	if err := s.requireImporter(ctx, workspaceID, userID, nil); err != nil {
		return OrbitImport{}, err
	}
	if _, err := s.ExpireStale(ctx, timestamp.Now()); err != nil {
		return OrbitImport{}, err
	}
	var (
		status   string
		mode     *string
		treeJSON *string
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT status, mode, tree_json FROM orbit_imports WHERE id = $1 AND "+
		"workspace_id = $2 AND user_id = $3", importID, workspaceID, userID).Scan(&status, &mode, &treeJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return OrbitImport{}, ErrNotFound
	}
	if err != nil {
		return OrbitImport{}, err
	}
	if status != "ready" {
		return OrbitImport{}, ErrStateConflict
	}
	parsedMode, ok := parseMode(mode)
	if !ok {
		return OrbitImport{}, ErrStateConflict
	}
	if err := s.requireImporter(ctx, workspaceID, userID, &parsedMode); err != nil {
		return OrbitImport{}, err
	}
	var tree Tree
	treeText := ""
	if treeJSON != nil {
		treeText = *treeJSON
	}
	if json.Unmarshal([]byte(treeText), &tree) != nil {
		return OrbitImport{}, unavailable("invalid stored tree")
	}
	selection, err = checkedSelection(selection, tree, parsedMode)
	if err != nil {
		return OrbitImport{}, err
	}

	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return OrbitImport{}, err
	}
	defer tx.Rollback()
	var active int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM orbit_imports WHERE user_id = $1 AND id <> $2 AND "+
		"status IN "+activeStatuses, userID, importID).Scan(&active); err != nil {
		return OrbitImport{}, err
	}
	if active > 0 {
		return OrbitImport{}, ErrInProgress
	}
	result, err := tx.ExecContext(ctx, "UPDATE orbit_imports SET status = 'queued', selection_json = $1, total = 0, "+
		"done = 0, failed = 0, report_json = $2, updated_at = $3 WHERE id = $4 AND status = 'ready'",
		marshal(selection), marshal(newStoredReport()), now, importID)
	if err != nil {
		return OrbitImport{}, err
	}
	if updated, err := result.RowsAffected(); err != nil || updated != 1 {
		if err != nil {
			return OrbitImport{}, err
		}
		return OrbitImport{}, ErrStateConflict
	}
	if err := tx.Commit(); err != nil {
		return OrbitImport{}, err
	}
	if err := s.enqueue(ctx, ImportJobKind(), importID, workspaceID); err != nil {
		if finishErr := s.finish(ctx, importID, "failed", ptr("The import could not be queued.")); finishErr != nil {
			return OrbitImport{}, finishErr
		}
		return OrbitImport{}, err
	}
	return s.Get(ctx, workspaceID, userID, importID, false)
}

// Cancel cancels an open import and deletes its token and archive. A running job stops before its next item;
// what it already imported stays.
func (s *Service) Cancel(ctx context.Context, workspaceID, userID, importID id.ID) (OrbitImport, error) {
	if err := s.requireImporter(ctx, workspaceID, userID, nil); err != nil {
		return OrbitImport{}, err
	}
	updated, err := s.exec(ctx, "UPDATE orbit_imports SET status = 'cancelled', token_ciphertext = NULL, "+
		"updated_at = $1 WHERE id = $2 AND workspace_id = $3 AND user_id = $4 AND status IN "+openStatuses,
		timestamp.Now(), importID, workspaceID, userID)
	if err != nil {
		return OrbitImport{}, err
	}
	if updated == 0 {
		if _, err := s.loadView(ctx, workspaceID, userID, importID, false); err != nil {
			return OrbitImport{}, err
		}
		return OrbitImport{}, ErrStateConflict
	}
	if err := s.releaseFinalArchives(ctx); err != nil {
		return OrbitImport{}, err
	}
	return s.loadView(ctx, workspaceID, userID, importID, false)
}

// ExpireStale expires fetched imports that were not started within 24 hours, fails active imports that made no
// progress for 24 hours, and deletes the archives of final imports. Returns the rows changed.
func (s *Service) ExpireStale(ctx context.Context, now timestamp.Millis) (int64, error) {
	changed, err := s.expireRows(ctx, now, nil)
	if err != nil {
		return 0, err
	}
	if err := s.releaseFinalArchives(ctx); err != nil {
		return 0, err
	}
	return changed, nil
}

// member is one member's imports in one workspace (the polled read paths).
type member struct{ workspaceID, userID id.ID }

// expireRows is the state changes of ExpireStale, for all imports or only for one member's imports in one
// workspace. Leaves the archives to the cleanup.
func (s *Service) expireRows(ctx context.Context, now timestamp.Millis, who *member) (int64, error) {
	// only is the member filter, with its two placeholders numbered from first.
	only := func(first string, second string) string {
		if who == nil {
			return ""
		}
		return " AND orbit_imports.workspace_id = $" + first + " AND orbit_imports.user_id = $" + second
	}
	withMember := func(args ...any) []any {
		if who == nil {
			return args
		}
		return append(args, who.workspaceID, who.userID)
	}
	readyCutoff := now.Int64() - ReadyTTL.Milliseconds()
	stalledCutoff := now.Int64() - stalledAfter.Milliseconds()
	expired, err := s.exec(ctx, "UPDATE orbit_imports SET status = 'expired', token_ciphertext = NULL, "+
		"error = 'The import was not started within 24 hours.', updated_at = $1 "+
		"WHERE status = 'ready' AND updated_at < $2"+only("3", "4"), withMember(now, readyCutoff)...)
	if err != nil {
		return 0, err
	}
	stalled, err := s.exec(ctx, "UPDATE orbit_imports SET status = 'failed', token_ciphertext = NULL, "+
		"error = 'The import stopped making progress.', updated_at = $1 "+
		"WHERE status IN "+activeStatuses+" AND updated_at < $2"+only("3", "4"), withMember(now, stalledCutoff)...)
	if err != nil {
		return 0, err
	}
	importIDOfJob := "json_extract(jobs.payload_json, '$.import_id')"
	if s.db.Backend() == db.Postgres {
		importIDOfJob = "(jobs.payload_json::jsonb ->> 'import_id')"
	}
	kinds := "('" + FetchJob + "', '" + ImportJob + "')"
	dead, err := s.exec(ctx, "UPDATE orbit_imports SET status = 'failed', token_ciphertext = NULL, "+
		"error = 'The import stopped after repeated errors.', updated_at = $1 "+
		"WHERE status IN "+activeStatuses+only("2", "3")+" "+
		"AND EXISTS (SELECT 1 FROM jobs WHERE jobs.kind IN "+kinds+" "+
		"AND jobs.state = 'dead' AND "+importIDOfJob+" = orbit_imports.id) "+
		"AND NOT EXISTS (SELECT 1 FROM jobs WHERE jobs.kind IN "+kinds+" "+
		"AND jobs.state IN ('queued', 'running') AND "+importIDOfJob+" = orbit_imports.id)", withMember(now)...)
	if err != nil {
		return 0, err
	}
	return expired + stalled + dead, nil
}

// releaseFinalArchives deletes the archives of imports in a final state (retried on the next cleanup when storage
// fails).
func (s *Service) releaseFinalArchives(ctx context.Context) error {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT id, workspace_id, archive_location FROM orbit_imports "+
		"WHERE status IN "+finalStatuses+" AND archive_location IS NOT NULL")
	if err != nil {
		return err
	}
	type final struct{ id, workspaceID, location string }
	var finals []final
	for rows.Next() {
		var f final
		if err := rows.Scan(&f.id, &f.workspaceID, &f.location); err != nil {
			rows.Close()
			return err
		}
		finals = append(finals, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, f := range finals {
		importID, err1 := id.Parse(f.id)
		workspaceID, err2 := id.Parse(f.workspaceID)
		if err1 != nil || err2 != nil {
			continue
		}
		location, ok := obsidian.ParseLocation(f.location)
		if !ok {
			continue
		}
		if err := s.archives.Delete(ctx, workspaceID, importID, location); err != nil {
			slog.Warn("Orbit import archive could not be deleted", "error", err, "import_id", f.id)
			continue
		}
		if _, err := s.db.Pool().ExecContext(ctx, "UPDATE orbit_imports SET archive_location = NULL WHERE id = $1",
			f.id); err != nil {
			return err
		}
	}
	return nil
}

// hasActiveImport is whether the member has an import that is not in a final state. Run it on the transaction
// that creates the next one, so two concurrent creates cannot both pass.
func hasActiveImport(ctx context.Context, q db.Querier, userID id.ID) (bool, error) {
	var active int64
	err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM orbit_imports WHERE user_id = $1 AND status IN "+
		activeStatuses, userID).Scan(&active)
	return active > 0, err
}

func parseMode(value *string) (workspaceexport.ExportMode, bool) {
	if value == nil {
		return "", false
	}
	mode := workspaceexport.ExportMode(*value)
	return mode, validMode(mode)
}

// checkedSelection keeps the selected ids that are in the tree (deduplicated), refuses an empty or oversized
// selection and, in personal mode, any project or teamspace.
func checkedSelection(selection Selection, tree Tree, mode workspaceexport.ExportMode) (Selection, error) {
	keep := func(ids []string, known func(string) bool, field string) ([]string, error) {
		seen := map[string]bool{}
		kept := []string{}
		for _, value := range ids {
			if !known(value) {
				return nil, &InvalidError{Field: field}
			}
			if !seen[value] {
				seen[value] = true
				kept = append(kept, value)
			}
		}
		return kept, nil
	}
	if mode == workspaceexport.ModePersonal && (len(selection.ProjectIDs) > 0 || len(selection.TeamspaceIDs) > 0 ||
		selection.IncludeCustomPages) {
		return Selection{}, &InvalidError{Field: "project_ids"}
	}
	// The tree of a personal archive lists only the member's My Drive; the check also holds for a stored tree.
	if mode == workspaceexport.ModePersonal {
		for _, driveID := range selection.DriveIDs {
			personal := false
			for _, drive := range tree.Drives {
				personal = personal || drive.ID == driveID && drive.Kind == "personal"
			}
			if !personal {
				return Selection{}, &InvalidError{Field: "drive_ids"}
			}
		}
	}
	projects, err := keep(selection.ProjectIDs, func(value string) bool {
		for _, project := range tree.Projects {
			if project.ID == value {
				return true
			}
		}
		return false
	}, "project_ids")
	if err != nil {
		return Selection{}, err
	}
	teamspaceIDs, err := keep(selection.TeamspaceIDs, func(value string) bool {
		for _, teamspace := range tree.Teamspaces {
			if teamspace.ID == value {
				return true
			}
		}
		return false
	}, "teamspace_ids")
	if err != nil {
		return Selection{}, err
	}
	channels, err := keep(selection.ChannelIDs, func(value string) bool {
		for _, channel := range tree.Channels {
			if channel.ID == value {
				return true
			}
		}
		return false
	}, "channel_ids")
	if err != nil {
		return Selection{}, err
	}
	drives, err := keep(selection.DriveIDs, func(value string) bool {
		for _, drive := range tree.Drives {
			if drive.ID == value {
				return true
			}
		}
		return false
	}, "drive_ids")
	if err != nil {
		return Selection{}, err
	}
	checked := Selection{ProjectIDs: projects, TeamspaceIDs: teamspaceIDs,
		IncludePrivatePages: selection.IncludePrivatePages, IncludeCustomPages: selection.IncludeCustomPages,
		ChannelIDs: channels, DriveIDs: drives}
	count := len(projects) + len(teamspaceIDs) + len(channels) + len(drives)
	if count == 0 && !checked.IncludePrivatePages && !checked.IncludeCustomPages {
		return Selection{}, &InvalidError{Field: "selection"}
	}
	if count > maxSelected {
		return Selection{}, &InvalidError{Field: "selection"}
	}
	return checked, nil
}

// isZip is whether a file starts like a zip archive with entries (a local file header).
func isZip(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	magic := make([]byte, 4)
	if _, err := file.Read(magic); err != nil {
		return false
	}
	return string(magic) == "PK\x03\x04"
}

func (s *Service) enqueue(ctx context.Context, kind jobs.JobKind, importID, workspaceID id.ID) error {
	payload, err := jsonx.Marshal(map[string]string{"import_id": importID.String()})
	if err != nil {
		return unavailable(err.Error())
	}
	job := jobs.NewJob(kind, payload, timestamp.Now()).WithWorkspace(workspaceID.String())
	if _, err := s.jobs.Enqueue(ctx, job); err != nil {
		return unavailable(err.Error())
	}
	return nil
}

// requireImporter: the member (never a guest), who must be an owner or admin for a full import.
func (s *Service) requireImporter(ctx context.Context, workspaceID, userID id.ID,
	mode *workspaceexport.ExportMode) error {
	actor, err := access.Actor(ctx, s.db.Pool(), workspaceID, userID)
	if err != nil {
		return err
	}
	if actor == nil {
		return ErrNotFound
	}
	if !actor.Can(policy.WorkspaceExportPersonal) {
		return ErrForbidden
	}
	if mode != nil && *mode == workspaceexport.ModeFull && !actor.Can(policy.WorkspaceExport) {
		return ErrForbidden
	}
	return nil
}

func (s *Service) loadView(ctx context.Context, workspaceID, userID, importID id.ID,
	withTree bool) (OrbitImport, error) {
	var (
		rawID, status, sourceKind                            string
		phase, mode, sourceURL, workspaceName, exportedEmail *string
		treeJSON, selectionJSON, reportJSON, errorText       *string
		total, done, failed                                  int64
		createdAt, updatedAt                                 int64
	)
	tree := int64(0)
	if withTree {
		tree = 1
	}
	err := s.db.Pool().QueryRowContext(ctx, "SELECT id, status, phase, mode, source_kind, source_url, "+
		"source_workspace_name, exported_by_email, CASE WHEN $1 = 1 THEN tree_json END AS tree_json, selection_json, "+
		"total, done, failed, report_json, error, created_at, updated_at FROM orbit_imports "+
		"WHERE id = $2 AND workspace_id = $3 AND user_id = $4", tree, importID, workspaceID, userID).Scan(
		&rawID, &status, &phase, &mode, &sourceKind, &sourceURL, &workspaceName, &exportedEmail, &treeJSON,
		&selectionJSON, &total, &done, &failed, &reportJSON, &errorText, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return OrbitImport{}, ErrNotFound
	}
	if err != nil {
		return OrbitImport{}, err
	}
	parsedStatus, err := parseStatus(status)
	if err != nil {
		return OrbitImport{}, err
	}
	var viewMode *workspaceexport.ExportMode
	if parsed, ok := parseMode(mode); ok {
		viewMode = &parsed
	}
	var viewTree *Tree
	if treeJSON != nil {
		viewTree = &Tree{}
		if json.Unmarshal([]byte(*treeJSON), viewTree) != nil {
			return OrbitImport{}, unavailable("invalid stored tree")
		}
	}
	var report *Report
	if selectionJSON != nil {
		stored := decodeStoredReport(reportJSON)
		failures, err := s.failures(ctx, importID)
		if err != nil {
			return OrbitImport{}, err
		}
		for _, file := range stored.SkippedDriveFiles {
			failures = append(failures, Failure{Kind: "drive_file", Title: file.Title, Error: file.Error})
		}
		report = &Report{Created: stored.Created, SkippedExisting: stored.SkippedExisting,
			UnmatchedUsers: stored.UnmatchedUsers, Failures: failures,
			MembersMustImportPrivate: viewMode != nil && *viewMode == workspaceexport.ModeFull}
	}
	parsedID, err := id.Parse(rawID)
	if err != nil {
		return OrbitImport{}, unavailable("invalid stored import")
	}
	kind := SourceURL
	if sourceKind == "upload" {
		kind = SourceUpload
	}
	count := func(value int64) uint64 { return uint64(max(value, 0)) }
	return OrbitImport{
		ID:   parsedID,
		Mode: viewMode,
		Source: Source{Kind: kind, URL: sourceURL, WorkspaceName: workspaceName,
			ExportedByEmail: exportedEmail},
		Status:    parsedStatus,
		Phase:     parsePhase(phase),
		Progress:  Progress{Total: count(total), Done: count(done), Failed: count(failed)},
		Error:     errorText,
		Tree:      viewTree,
		Report:    report,
		CreatedAt: timestamp.Millis(createdAt),
		UpdatedAt: timestamp.Millis(updatedAt),
	}, nil
}

func (s *Service) failures(ctx context.Context, importID id.ID) ([]Failure, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT kind, title, error FROM orbit_import_items "+
		"WHERE import_id = $1 AND state = 'failed' ORDER BY position LIMIT $2", importID, int64(maxFailuresListed))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	failures := []Failure{}
	for rows.Next() {
		var (
			failure Failure
			text    *string
		)
		if err := rows.Scan(&failure.Kind, &failure.Title, &text); err != nil {
			return nil, err
		}
		if text != nil {
			failure.Error = *text
		}
		failures = append(failures, failure)
	}
	return failures, rows.Err()
}
