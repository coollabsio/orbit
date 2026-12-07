// Package pages is docs pages:
// trees of block documents grouped into spaces. A page lives in a shared teamspace (every member reads and edits
// it) or in one member's private space (only the owner sees it; everyone else gets NotFound). A page's space is
// its root's; sub-pages always share it. Content is one opaque JSON block array per page; content_text is
// extracted for search.
package pages

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/searchindex"
)

const (
	trashRetentionMillis = 30 * 24 * 60 * 60 * 1_000
	// Pages deleted per write transaction when purging, so one purge never holds the writer lock long.
	purgeBatch  = 200
	searchLimit = 20
	// At most this many words of a query are searched for.
	searchMaxTerms = 16
	// Words in a body snippet (FTS5 caps it at 64).
	snippetTokens = 24
	// Highlight markers in FTS output; the index strips them from page text (migration 0027).
	markOpen      = '\u0002'
	markClose     = '\u0003'
	titleMaxChars = 500
	visitsKept    = 50
	copySuffix    = " (copy)"
	NotTemplate   = "NOT EXISTS (SELECT 1 FROM database_templates WHERE database_templates.page_id = pages.id)"
	pageColumns   = "id, workspace_id, parent_id, teamspace_id, title, icon, cover_url, cover_position, " +
		"content_json, position, creator_id, updated_by, version, created_at, updated_at, deleted_at, " +
		"COALESCE((SELECT epoch FROM page_collab_docs WHERE page_collab_docs.page_id = pages.id), " +
		"(SELECT generation FROM page_collab_meta WHERE page_collab_meta.id = 1), '') AS collab_epoch, " +
		"full_width, locked_at, locked_by, kind, " +
		"(SELECT parent.id FROM pages AS parent WHERE parent.id = pages.parent_id AND parent.kind = 'database') AS database_id, " +
		"(SELECT display_name FROM users WHERE users.id = pages.updated_by) AS updated_by_name, " +
		"(SELECT display_name FROM users WHERE users.id = pages.locked_by) AS locked_by_name"
	summaryColumns = "pages.id AS id, pages.parent_id AS parent_id, pages.teamspace_id AS teamspace_id, " +
		"pages.title AS title, pages.icon AS icon, pages.position AS position, pages.version AS version, " +
		"pages.updated_at AS updated_at, pages.kind AS kind"
)

// Recent pages: the default and largest `limit`.
const (
	RecentDefaultLimit = 10
	RecentMaxLimit     = 50
)

// Visible is teamspace pages plus the caller's private pages; it binds the caller's user id at placeholder param.
func Visible(param int) string {
	return fmt.Sprintf("(pages.teamspace_id IS NOT NULL OR pages.owner_id = $%d)", param)
}

// JSONTextArray is the SELECT of the strings in the JSON text array bound at placeholder param (json_text_array).
func JSONTextArray(backend db.Backend, param int) string {
	if backend == db.Postgres {
		return fmt.Sprintf("SELECT jsonb_array_elements_text($%d::jsonb)", param)
	}
	return fmt.Sprintf("SELECT value FROM json_each($%d)", param)
}

// Kind is what a page holds: a block document, or a database of rows (PageKind).
type Kind string

const (
	KindPage     Kind = "page"
	KindDatabase Kind = "database"
)

func parseKind(value string) (Kind, error) {
	switch Kind(value) {
	case KindPage, KindDatabase:
		return Kind(value), nil
	}
	return "", ErrCorrupt
}

// Space is where a page lives (PageSpace): a teamspace, or the private space of one user. Comparable with ==.
type Space struct {
	Private bool
	// The teamspace, or the owner of a private space.
	ID id.ID
}

func TeamspaceSpace(teamspaceID id.ID) Space { return Space{ID: teamspaceID} }
func PrivateSpace(ownerID id.ID) Space       { return Space{Private: true, ID: ownerID} }

func (s Space) teamspaceColumn() *id.ID {
	if s.Private {
		return nil
	}
	return &s.ID
}

func (s Space) ownerColumn() *id.ID {
	if s.Private {
		return &s.ID
	}
	return nil
}

// TeamspaceID is the teamspace, or nil for a private space.
func (s Space) TeamspaceID() *id.ID { return s.teamspaceColumn() }

// SpaceRequest is the space a client asked for; both fields nil means "no preference".
type SpaceRequest struct {
	TeamspaceID *id.ID
	Private     *bool
}

// User is a user named on a page (PageUser): the last editor, the locker.
type User struct {
	ID          id.ID  `json:"id"`
	DisplayName string `json:"display_name"`
}

// Record is a page with its content (PageRecord, schema Page).
type Record struct {
	ID          id.ID  `json:"id"`
	WorkspaceID id.ID  `json:"workspace_id"`
	ParentID    *id.ID `json:"parent_id"`
	// The page's teamspace; null for a page in the caller's private space.
	TeamspaceID *id.ID `json:"teamspace_id"`
	Private     bool   `json:"private"`
	Kind        Kind   `json:"kind"`
	// For a row of a database (a page whose parent is a database page): that database.
	DatabaseID    *id.ID  `json:"database_id"`
	Title         string  `json:"title"`
	Icon          *string `json:"icon"`
	CoverURL      *string `json:"cover_url"`
	CoverPosition *string `json:"cover_position"`
	// BlockNote blocks; opaque to the server.
	Content     []any             `json:"content"`
	Position    int64             `json:"position"`
	Version     uint64            `json:"version"`
	CreatorID   id.ID             `json:"creator_id"`
	UpdatedBy   id.ID             `json:"updated_by"`
	CreatedAt   timestamp.Millis  `json:"created_at"`
	UpdatedAt   timestamp.Millis  `json:"updated_at"`
	DeletedAt   *timestamp.Millis `json:"deleted_at"`
	CollabEpoch string            `json:"collab_epoch"`
	FullWidth   bool              `json:"full_width"`
	LockedAt    *timestamp.Millis `json:"locked_at"`
	LockedBy    *User             `json:"locked_by"`
	// The last editor (updated_by) with their display name.
	UpdatedByUser User `json:"updated_by_user"`
}

// space is the page's space; a private page is always the caller's, since no one else can load it.
func (r *Record) space(actorID id.ID) Space {
	if r.TeamspaceID != nil {
		return TeamspaceSpace(*r.TeamspaceID)
	}
	return PrivateSpace(actorID)
}

// MovedPage is a moved page (as it is after the move, or would be after a dry run).
type MovedPage struct {
	Record
	// Property values the move deletes.
	DroppedValues uint64 `json:"dropped_values"`
}

// Summary is page metadata for the tree, without content (PageSummary).
type Summary struct {
	ID          id.ID            `json:"id"`
	ParentID    *id.ID           `json:"parent_id"`
	TeamspaceID *id.ID           `json:"teamspace_id"`
	Private     bool             `json:"private"`
	Kind        Kind             `json:"kind"`
	Title       string           `json:"title"`
	Icon        *string          `json:"icon"`
	Position    int64            `json:"position"`
	Version     uint64           `json:"version"`
	UpdatedAt   timestamp.Millis `json:"updated_at"`
}

type List struct {
	Items []Summary `json:"items"`
}

// RecentPage is a page the caller opened recently.
type RecentPage struct {
	ID            id.ID            `json:"id"`
	ParentID      *id.ID           `json:"parent_id"`
	TeamspaceID   *id.ID           `json:"teamspace_id"`
	Private       bool             `json:"private"`
	Title         string           `json:"title"`
	Icon          *string          `json:"icon"`
	Kind          Kind             `json:"kind"`
	DatabaseTitle *string          `json:"database_title"`
	VisitedAt     timestamp.Millis `json:"visited_at"`
}

type RecentPageList struct {
	Items []RecentPage `json:"items"`
}

// TrashedPage is a page trashed directly; its descendants trashed with it are restored together.
type TrashedPage struct {
	ID          id.ID            `json:"id"`
	ParentID    *id.ID           `json:"parent_id"`
	TeamspaceID *id.ID           `json:"teamspace_id"`
	Private     bool             `json:"private"`
	CanPurge    bool             `json:"can_purge"`
	Title       string           `json:"title"`
	Icon        *string          `json:"icon"`
	Kind        Kind             `json:"kind"`
	Position    int64            `json:"position"`
	Version     uint64           `json:"version"`
	UpdatedAt   timestamp.Millis `json:"updated_at"`
	DeletedAt   timestamp.Millis `json:"deleted_at"`
}

type Trash struct {
	Items []TrashedPage `json:"items"`
}

// TrashedPageDetail is a page in the trash with its content, for a read-only preview before restoring it.
type TrashedPageDetail struct {
	Page      Record    `json:"page"`
	CanPurge  bool      `json:"can_purge"`
	DeletedBy *id.ID    `json:"deleted_by"`
	SubPages  []Summary `json:"sub_pages"`
}

// TextRange is a span of a string in UTF-16 code units: start inclusive, end exclusive. It is the search index's
// range, so page hits share it with the other sources of ⌘K.
type TextRange = searchindex.TextRange

type SearchResult struct {
	ID                id.ID       `json:"id"`
	ParentID          *id.ID      `json:"parent_id"`
	TeamspaceID       *id.ID      `json:"teamspace_id"`
	Private           bool        `json:"private"`
	Title             string      `json:"title"`
	Icon              *string     `json:"icon"`
	Snippet           string      `json:"snippet"`
	SnippetHighlights []TextRange `json:"snippet_highlights"`
	TitleHighlights   []TextRange `json:"title_highlights"`
	DatabaseTitle     *string     `json:"database_title"`
}

type Search struct {
	Items []SearchResult `json:"items"`
}

// TrashEmptied is the result of emptying the trash: trash entries deleted forever, sub-pages not counted.
type TrashEmptied struct {
	Purged uint64 `json:"purged"`
}

// Favorite is one of the caller's favorite pages; Position is the index among the caller's visible favorites.
type Favorite struct {
	PageID        id.ID   `json:"page_id"`
	Position      int64   `json:"position"`
	Title         string  `json:"title"`
	Icon          *string `json:"icon"`
	Kind          Kind    `json:"kind"`
	DatabaseID    *id.ID  `json:"database_id"`
	DatabaseTitle *string `json:"database_title"`
}

type FavoriteList struct {
	Items []Favorite `json:"items"`
}

// CreatePage is the input of a new page. A database starts with a "Name" title property, a "Tags" multi-select
// and a "Table" view.
type CreatePage struct {
	Kind     Kind
	ParentID *id.ID
	Space    SpaceRequest
	Title    string
	Icon     *string
	Position *int64
}

// Optional is a nullable field of a change: Set false leaves it, Set with a nil Value clears it.
type Optional[T any] struct {
	Set   bool
	Value *T
}

// Changes of a page write; an unset field stays.
type Changes struct {
	Title         *string
	Icon          Optional[string]
	CoverURL      Optional[string]
	CoverPosition Optional[string]
	Content       []any // nil: unchanged
	HasContent    bool
	// A layout setting, not an edit: allowed on locked pages, leaves updated_by alone.
	FullWidth *bool
	// How page history records the save (a user edit unless said otherwise).
	Origin SaveOrigin
}

// The store's errors (PageError); routes.go maps each to its problem. Database errors are returned as they are.
var (
	ErrNotFound          = errors.New("page was not found")
	ErrVersionNotFound   = errors.New("page version was not found")
	ErrInvalidCursor     = errors.New("page version cursor is invalid")
	ErrTeamspaceNotFound = errors.New("teamspace was not found")
	// ErrForbidden: deleting teamspace pages forever needs a workspace owner or admin.
	ErrForbidden = errors.New("page action is not permitted")
	// ErrMoveToPrivateForbidden: moving teamspace pages created by others into a private space needs a workspace
	// owner or admin.
	ErrMoveToPrivateForbidden = errors.New("page action is not permitted: move to private")
	ErrNotTrashed             = errors.New("page is not in the trash")
	ErrLocked                 = errors.New("page is locked")
	ErrDatabaseInDatabase     = errors.New("a database cannot be a row")
	ErrDatabaseTrashed        = errors.New("the row's database is in the trash")
	ErrRowLimit               = errors.New("database holds the most rows allowed")
	ErrCorrupt                = errors.New("stored page data is invalid")
	// ErrBusy: co-editing is at its memory budget, or another server reset the document: try again.
	ErrBusy = errors.New("the page's co-editing document is busy")
	// ErrTooLarge: a Markdown write onto a page with more than doc.MaxBlocks blocks, or that would give it more.
	ErrTooLarge = errors.New("page content has too many blocks")
)

// InvalidError says a field of the input is invalid.
type InvalidError struct{ Field string }

func (e *InvalidError) Error() string { return "page input is invalid: " + e.Field }

func invalid(field string) error { return &InvalidError{Field: field} }

// VersionConflictError is a stale expected version; Current is the record as the API shows it.
type VersionConflictError struct{ Current any }

func (*VersionConflictError) Error() string { return "stale version" }

type scanner interface{ Scan(dest ...any) error }

// scanRecord reads a row of pageColumns (page_from_row); extra destinations follow the page columns.
func scanRecord(row scanner, extra ...any) (Record, error) {
	var (
		r                                 Record
		content, kind                     string
		fullWidth                         db.Flag
		lockedAt, deletedAt               *int64
		lockedBy, updatedByName, lockedBN *string
		createdAt, updatedAt              int64
		version                           int64
	)
	dest := []any{&r.ID, &r.WorkspaceID, &r.ParentID, &r.TeamspaceID, &r.Title, &r.Icon, &r.CoverURL,
		&r.CoverPosition, &content, &r.Position, &r.CreatorID, &r.UpdatedBy, &version, &createdAt, &updatedAt,
		&deletedAt, &r.CollabEpoch, &fullWidth, &lockedAt, &lockedBy, &kind, &r.DatabaseID, &updatedByName, &lockedBN}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return Record{}, err
	}
	blocks, err := doc.ParseBlocks([]byte(content))
	if err != nil {
		return Record{}, ErrCorrupt
	}
	if r.Kind, err = parseKind(kind); err != nil {
		return Record{}, err
	}
	if version < 0 {
		return Record{}, ErrCorrupt
	}
	r.Content = blocks
	r.Version = uint64(version)
	r.Private = r.TeamspaceID == nil
	r.CreatedAt = timestamp.Millis(createdAt)
	r.UpdatedAt = timestamp.Millis(updatedAt)
	r.DeletedAt = millisPtr(deletedAt)
	r.LockedAt = millisPtr(lockedAt)
	r.FullWidth = bool(fullWidth)
	if lockedBy != nil && lockedBN != nil {
		lockedID, err := id.Parse(*lockedBy)
		if err != nil {
			return Record{}, ErrCorrupt
		}
		r.LockedBy = &User{ID: lockedID, DisplayName: *lockedBN}
	}
	r.UpdatedByUser = User{ID: r.UpdatedBy}
	if updatedByName != nil {
		r.UpdatedByUser.DisplayName = *updatedByName
	}
	return r, nil
}

func scanSummary(row scanner, extra ...any) (Summary, error) {
	var (
		s       Summary
		kind    string
		version int64
	)
	dest := []any{&s.ID, &s.ParentID, &s.TeamspaceID, &s.Title, &s.Icon, &s.Position, &version, &s.UpdatedAt, &kind}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return Summary{}, err
	}
	var err error
	if s.Kind, err = parseKind(kind); err != nil {
		return Summary{}, err
	}
	if version < 0 {
		return Summary{}, ErrCorrupt
	}
	s.Version = uint64(version)
	s.Private = s.TeamspaceID == nil
	return s, nil
}

func millisPtr(value *int64) *timestamp.Millis {
	if value == nil {
		return nil
	}
	m := timestamp.Millis(*value)
	return &m
}

// noRows turns sql.ErrNoRows into err.
func noRows(err, notFound error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return notFound
	}
	return err
}

// marshalBlocks is the JSON text of a block array.
func marshalBlocks(blocks []any) string {
	if blocks == nil {
		blocks = []any{}
	}
	return string(doc.Marshal(blocks))
}
