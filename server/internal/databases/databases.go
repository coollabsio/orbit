// Package databases is docs databases (store, routes and helpers): a page of kind `database` holds typed properties, saved views and rows. A row is a page
// whose parent is the database page, so rows get co-editing, comments, history, trash and search as pages. A
// row's property values live in page_property_values (a missing row is an empty value); the title, created_* and
// last_edited_* properties store nothing and read the row's page columns. Access is the database page's: whoever
// sees the page reads and writes it. The page lock freezes properties and views, not rows or values.
//
// The package sits below pages (D4): pages may import it. Calls up into pages, collab and billing go through
// internal/hooks.
package databases

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	MaxRows = 50_000
	// RowLimitDetail is the message of the row cap (MaxRows).
	RowLimitDetail = "A database holds at most 50,000 rows."
	// MemoryEngineRows: live rows above which a query that only the memory engine runs is refused, because the
	// memory engine loads every row (spec 2026-11-24, 9.21).
	MemoryEngineRows = 5_000
	MaxProperties    = 100
	MaxViews         = 50
	MaxOptions       = 200
	MaxCellItems     = 100
	MaxSorts         = 10
	MaxRules         = 20
	MaxFilterLevels  = 3 // filter group levels, the root group included
	MaxGroupChildren = 10
	MaxTextChars     = 10_000
	MaxURLChars      = 2_000
	MaxNameChars     = 200
	MaxTrashRows     = 500
	maxOptionIDChars = 64
	minWidth         = 32
	maxWidth         = 1_000
	defaultWidth     = 200
	titleWidth       = 280
)

var relativeDates = []string{"today", "tomorrow", "yesterday", "one_week_ago", "one_week_from_now",
	"one_month_ago", "one_month_from_now"}

// Property is a property as stored.
type Property struct {
	ID       id.ID
	Name     string
	Kind     PropertyKind
	Position int64
}

func (p Property) column() ViewColumn {
	width := uint16(defaultWidth)
	if p.Kind.Type == TypeTitle {
		width = titleWidth
	}
	return ViewColumn{PropertyID: p.ID, Width: width}
}

func (p Property) Output() DatabaseProperty {
	return DatabaseProperty{ID: p.ID, Name: p.Name, Type: p.Kind.Type, Config: p.Kind.ConfigJSON(),
		Position: p.Position}
}

type DatabaseProperty struct {
	ID   id.ID        `json:"id"`
	Name string       `json:"name"`
	Type PropertyType `json:"type"`
	// By type: number {format, currency?}; select and multi_select {options: [{id, name, color}]}; status the
	// same with each option's group; date {date_format, time_format}; {} otherwise.
	Config   any   `json:"config"`
	Position int64 `json:"position"`
}

type DatabaseView struct {
	ID       id.ID      `json:"id"`
	Name     string     `json:"name"`
	Type     ViewType   `json:"type"`
	Config   ViewConfig `json:"config"`
	Position int64      `json:"position"`
}

type DatabaseRow struct {
	ID    id.ID   `json:"id"`
	Title string  `json:"title"`
	Icon  *string `json:"icon"`
	// Manual order among the rows.
	Position int64 `json:"position"`
	// The row page's version (expected_version of its title and icon edits).
	Version   uint64           `json:"version"`
	CreatedAt timestamp.Millis `json:"created_at"`
	CreatedBy id.ID            `json:"created_by"`
	UpdatedAt timestamp.Millis `json:"updated_at"`
	UpdatedBy id.ID            `json:"updated_by"`
	// The row page has body text.
	HasContent bool `json:"has_content"`
	// Values by property id, stored and computed (relations, rollups); a missing property is empty.
	Values map[string]any `json:"values"`
	// Per relation property id: links of the cell to pages the reader cannot read. Absent: none.
	HiddenLinks map[string]uint64 `json:"hidden_links,omitempty"`
	// What a gallery card shows of the row page; only when a view read with it is a gallery.
	Preview *RowPreview `json:"preview,omitempty"`
}

type DatabaseHead struct {
	ID    id.ID   `json:"id"`
	Title string  `json:"title"`
	Icon  *string `json:"icon"`
	// The page lock: properties and views are read-only, rows and values stay writable.
	Locked   bool   `json:"locked"`
	RowCount uint64 `json:"row_count"`
}

// DatabaseDetail is a database without its rows: its properties, views and templates. Rows come from
// POST …/query and GET …/rows/{row_id}.
type DatabaseDetail struct {
	Database   DatabaseHead       `json:"database"`
	Properties []DatabaseProperty `json:"properties"`
	Views      []DatabaseView     `json:"views"`
	// Row templates in order (at most 20); they are not rows. Absent: none.
	Templates []DatabaseTemplate `json:"templates,omitempty"`
	// Every page that a relation value of templates links to, by page id. Absent: none.
	RelatedPages map[string]RelatedPage `json:"related_pages,omitempty"`
}

// PropertyUpdate is DatabasePropertyUpdate.
type PropertyUpdate struct {
	Property DatabaseProperty `json:"property"`
	// Values a type change converted.
	Converted uint64 `json:"converted"`
	// Values cleared by a type change or by removed options.
	Cleared uint64 `json:"cleared"`
}

// RowPlacement is where a row goes among the rows: last, first, or right after another row.
type RowPlacement struct {
	First bool
	After *id.ID // nil and !First: last
}

// The store's errors. routes.go maps each to its problem (database_problem).
var (
	// ErrNotFound: the database (or the row) is missing, trashed, not a database, or invisible to the caller.
	ErrNotFound         = errors.New("database was not found")
	ErrPropertyNotFound = errors.New("database property was not found")
	ErrViewNotFound     = errors.New("database view was not found")
	// ErrLinkNotFound: the linked view block's link is missing or belongs to another database.
	ErrLinkNotFound     = errors.New("database link was not found")
	ErrTemplateNotFound = errors.New("database template was not found")
	ErrTemplateLimit    = errors.New("database holds the most templates allowed")
	ErrLocked           = errors.New("database is locked")
	ErrRowLimit         = errors.New("database holds the most rows allowed")
	ErrPropertyLimit    = errors.New("database holds the most properties allowed")
	ErrViewLimit        = errors.New("database holds the most views allowed")
	ErrLinkViewLimit    = errors.New("linked view holds the most views allowed")
	ErrLastView         = errors.New("a database keeps at least one view")
	// ErrFormClosed: the form view takes no answers (access: closed).
	ErrFormClosed    = errors.New("database form is closed")
	ErrFormRateLimit = errors.New("too many form submissions")
	// ErrTitleProperty: the title property cannot be deleted or change its type.
	ErrTitleProperty = errors.New("the title property cannot change")
	ErrCorrupt       = errors.New("stored database data is invalid")
	// ErrIndexing: a query of a database above MemoryEngineRows waits for keys or stored values that the jobs
	// are filling (503 database_indexing); a retry succeeds once they are done.
	ErrIndexing = errors.New("database is being indexed")
)

// IndexingDetail is the problem detail of ErrIndexing.
const IndexingDetail = "This database is being indexed. Try again in a minute."

// The Retry-After of ErrIndexing: a full pass of a job (keys, or every value of a stored property), or the drain
// of the rows that a write marked, which the write already queued.
const (
	IndexingRetrySeconds      = 30
	IndexingMarksRetrySeconds = 3
)

// IndexingError is ErrIndexing with the seconds a client waits before it asks again.
type IndexingError struct{ RetryAfter int }

func (e *IndexingError) Error() string { return ErrIndexing.Error() }
func (e *IndexingError) Unwrap() error { return ErrIndexing }

// IndexingRetryAfter is the Retry-After of an ErrIndexing.
func IndexingRetryAfter(err error) int {
	var indexing *IndexingError
	if errors.As(err, &indexing) {
		return indexing.RetryAfter
	}
	return IndexingRetrySeconds
}

// QueryUnsupportedError is a query that only the memory engine runs, on a database with more live rows than it
// loads (422 database_query_unsupported). Reason is a sentence for the user.
type QueryUnsupportedError struct{ Reason string }

func (e *QueryUnsupportedError) Error() string { return "database query is unsupported: " + e.Reason }

// InvalidError is a 422 whose detail is Field (a field path).
type InvalidError struct{ Field string }

func (e *InvalidError) Error() string { return "database input is invalid: " + e.Field }

func fieldError(field string) error { return &InvalidError{Field: field} }

// FormulaInvalidError is a formula that does not parse or type check (422 formula_invalid).
type FormulaInvalidError struct{ Problem FormulaProblem }

func (e *FormulaInvalidError) Error() string {
	return "database formula is invalid: " + e.Problem.Message
}

// accessError maps the shared access errors (From<TaskError>): anything but a database error is ErrNotFound.
func accessError(err error) error {
	if errors.Is(err, access.ErrNotFound) || errors.Is(err, access.ErrForbidden) {
		return ErrNotFound
	}
	return err
}

// ensureRowCapacity: inside the write transaction that makes adding rows of databaseID live (create, restore,
// duplicate, backup restore), refuses when the database would then hold more than MaxRows live rows.
func ensureRowCapacity(ctx context.Context, tx *sql.Tx, databaseID id.ID, adding int64) error {
	var live int64
	if err := tx.QueryRowContext(ctx, "SELECT CAST(COUNT(*) AS BIGINT) FROM pages WHERE parent_id = $1 "+
		"AND deleted_at IS NULL AND "+notTemplate, databaseID).Scan(&live); err != nil {
		return err
	}
	if live+adding > rowCap(databaseID) {
		return ErrRowLimit
	}
	return nil
}

// Limits below MaxRows and MemoryEngineRows for single databases, so a test reaches them with a few rows. Keyed
// by database, so tests that run at the same time do not see each other's.
var lowerRowCaps, lowerMemoryRows sync.Map // id.ID → int64

// LowerRowCap is a test hook: databaseID holds at most rows live rows.
func LowerRowCap(databaseID id.ID, rows int64) { lowerRowCaps.Store(databaseID, min(rows, MaxRows)) }

// LowerMemoryEngineRows is a test hook: a query of databaseID that only the memory engine runs is refused above
// rows live rows.
func LowerMemoryEngineRows(databaseID id.ID, rows int64) {
	lowerMemoryRows.Store(databaseID, min(rows, MemoryEngineRows))
}

func rowCap(databaseID id.ID) int64 { return lowered(&lowerRowCaps, databaseID, MaxRows) }

func memoryEngineRows(databaseID id.ID) int64 {
	return lowered(&lowerMemoryRows, databaseID, MemoryEngineRows)
}

func lowered(caps *sync.Map, databaseID id.ID, limit int64) int64 {
	if value, ok := caps.Load(databaseID); ok {
		return value.(int64)
	}
	return limit
}

// notTemplate and isTemplate are SQL conditions for a row page that is (not) a template.
const notTemplate = "NOT EXISTS (SELECT 1 FROM database_templates WHERE database_templates.page_id = pages.id)"
const isTemplate = "EXISTS (SELECT 1 FROM database_templates WHERE database_templates.page_id = pages.id)"

// EnsureRowCapacity is ensureRowCapacity for other domains (page restore, duplicate, backup restore).
func EnsureRowCapacity(ctx context.Context, tx *sql.Tx, databaseID id.ID, adding int64) error {
	return ensureRowCapacity(ctx, tx, databaseID, adding)
}

// ensureTrialCapacity is billing's ensure_trial_capacity for pages (through the hook).
func ensureTrialCapacity(ctx context.Context, tx *sql.Tx, workspaceID id.ID, added int64) error {
	return hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitPages, added)
}

type Store struct {
	db *db.Database
	// now is the clock that relative dates of a query count from.
	now func() time.Time
	// searchMemoryRows: a search of a database of at most this many rows runs on the memory engine.
	searchMemoryRows int64
}

func NewStore(database *db.Database) *Store {
	return &Store{db: database, now: time.Now, searchMemoryRows: smallSearchRows}
}

// DB is the store's database (for the routes of other surfaces).
func (s *Store) DB() *db.Database { return s.db }

// databasePage is the part of a page record this package reads (PageRecord).
type databasePage struct {
	ID          id.ID
	Title       string
	Icon        *string
	Kind        string
	LockedAt    *timestamp.Millis
	ParentID    *id.ID
	TeamspaceID *id.ID
}

// pageSpace is where a page lives (PageSpace): a teamspace, or the owner's private space.
type pageSpace struct {
	teamspace *id.ID
	owner     *id.ID
}

// space is the page's space; a private page is always the caller's, since no one else can load it.
func (p databasePage) space(actorID id.ID) pageSpace {
	if p.TeamspaceID != nil {
		return pageSpace{teamspace: p.TeamspaceID}
	}
	return pageSpace{owner: &actorID}
}

// pageInTx is a live page: the page if it is in the workspace and visible to the actor
// (in a teamspace, or the actor's private page), else ErrNotFound.
func pageInTx(ctx context.Context, q db.Querier, workspaceID, pageID, actorID id.ID) (databasePage, error) {
	var page databasePage
	err := q.QueryRowContext(ctx, "SELECT id, title, icon, kind, locked_at, parent_id, teamspace_id FROM pages "+
		"WHERE id = $1 AND workspace_id = $2 AND (pages.teamspace_id IS NOT NULL OR pages.owner_id = $3) "+
		"AND deleted_at IS NULL", pageID, workspaceID, actorID).
		Scan(&page.ID, &page.Title, &page.Icon, &page.Kind, &page.LockedAt, &page.ParentID, &page.TeamspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return page, ErrNotFound
	}
	return page, err
}

// open is the live database page the caller can see; anything else is ErrNotFound.
func open(ctx context.Context, q db.Querier, workspaceID, databaseID, actorID id.ID) (databasePage, error) {
	if _, err := access.Require(ctx, q, workspaceID, actorID); err != nil {
		return databasePage{}, accessError(err)
	}
	page, err := pageInTx(ctx, q, workspaceID, databaseID, actorID)
	if err != nil {
		return page, err
	}
	if page.Kind != "database" {
		return page, ErrNotFound
	}
	return page, nil
}

// viewSet is a set of views of one database (Views).
type viewSet struct {
	// link: the views of one linked view block; nil: the database's own views (unless all).
	link *id.ID
	// all: both, for changes every view follows (a new or deleted property).
	all bool
}

var ownViews = viewSet{}
var allViews = viewSet{all: true}

func linkViews(linkID id.ID) viewSet { return viewSet{link: &linkID} }

// writableViews: the views a caller who reads the database may change: its own views when the database is not
// locked, or a link's views when its host page is visible to the caller and not locked.
func writableViews(ctx context.Context, tx *sql.Tx, workspaceID, databaseID, actorID id.ID, link *id.ID) (viewSet, error) {
	page, err := open(ctx, tx, workspaceID, databaseID, actorID)
	if err != nil {
		return viewSet{}, err
	}
	if link == nil {
		return ownViews, unlocked(page)
	}
	hostID, err := requireLink(ctx, tx, databaseID, *link)
	if err != nil {
		return viewSet{}, err
	}
	host, err := pageInTx(ctx, tx, workspaceID, hostID, actorID)
	if err != nil {
		return viewSet{}, err
	}
	return linkViews(*link), unlocked(host)
}

// unlocked: properties and views of a locked database are read-only.
func unlocked(page databasePage) error {
	if page.LockedAt != nil {
		return ErrLocked
	}
	return nil
}

// record writes one audit event (and so one realtime event) of resource type database per write.
func record(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, action string, databaseID id.ID,
	requestID string, now timestamp.Millis) error {
	return recordWith(ctx, tx, workspaceID, actorID, action, databaseID, map[string]any{}, requestID, now)
}

func recordWith(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, action string, databaseID id.ID,
	metadata any, requestID string, now timestamp.Millis) error {
	return audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: action, Outcome: audit.Success,
		ResourceType: "database", ResourceID: &databaseID, RequestID: requestID, Metadata: metadata, Now: now})
}

func parseID(value string) (id.ID, error) {
	parsed, err := id.Parse(value)
	if err != nil {
		return id.ID{}, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	return parsed, nil
}
