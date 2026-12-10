package pages

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Page history (migration 0028): snapshots of a page's title, icon and content.
//   - An edit that changes the title or the content stores the page's previous state as an `auto` version, in the
//     same transaction as the save, when the newest version of the page is at least SnapshotIntervalMillis old. A
//     page without versions counts from its creation.
//   - Restoring a version stores the current state first (`restore`), then replaces the page's content.
//   - A Notion import stores the imported state (`import`).
//   - Blank states and states equal to the newest version are never stored.
//   - Retention (ThinVersions): everything from the last 30 days, then the newest version of each UTC day up to a
//     year, and always the newest 20 of a page.
// Versions are visible exactly like their page: a live page the caller can see.

const (
	SnapshotIntervalMillis = 10 * 60 * 1_000
	dayMillis              = 24 * 60 * 60 * 1_000
	keepAllMillis          = 30 * dayMillis
	keepDailyMillis        = 365 * dayMillis
	keepNewest             = 20
	DefaultVersionLimit    = 50
	MaxVersionLimit        = 100
	versionSummaryColumns  = "page_versions.id AS id, page_versions.page_id AS page_id, " +
		"page_versions.kind AS kind, page_versions.title AS title, page_versions.icon AS icon, " +
		"page_versions.created_at AS created_at, page_versions.created_by AS created_by, " +
		"users.display_name AS display_name"
)

// SaveOrigin is where a page save comes from; it decides how page history records it.
type SaveOrigin int

const (
	// OriginEdit: a user edit; the previous state may become an `auto` version.
	OriginEdit SaveOrigin = iota
	// OriginImport: a Notion import filling the page; the imported state becomes an `import` version.
	OriginImport
)

// VersionKind is why a version was stored: auto, restore or import.
type VersionKind string

const (
	VersionAuto    VersionKind = "auto"
	VersionRestore VersionKind = "restore"
	VersionImport  VersionKind = "import"
)

type VersionAuthor struct {
	ID          id.ID  `json:"id"`
	DisplayName string `json:"display_name"`
}

// VersionSummary is a stored version without its content.
type VersionSummary struct {
	ID        id.ID            `json:"id"`
	PageID    id.ID            `json:"page_id"`
	Kind      VersionKind      `json:"kind"`
	Title     string           `json:"title"`
	Icon      *string          `json:"icon"`
	CreatedAt timestamp.Millis `json:"created_at"`
	CreatedBy *VersionAuthor   `json:"created_by"`
}

// Version is a stored version with its content.
type Version struct {
	ID        id.ID            `json:"id"`
	PageID    id.ID            `json:"page_id"`
	Kind      VersionKind      `json:"kind"`
	Title     string           `json:"title"`
	Icon      *string          `json:"icon"`
	CreatedAt timestamp.Millis `json:"created_at"`
	CreatedBy *VersionAuthor   `json:"created_by"`
	Content   []any            `json:"content"`
}

// VersionList is a page's versions, newest first.
type VersionList struct {
	Items      []VersionSummary `json:"items"`
	NextCursor *string          `json:"next_cursor"`
}

// Versions lists the versions of a live page the caller can see, newest first; cursor is a previous response's
// next_cursor.
func (s *Store) Versions(ctx context.Context, workspaceID, pageID, actorID id.ID, cursor *string,
	limit int) (VersionList, error) {
	if _, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return VersionList{}, err
	}
	tx, err := s.db.Pool().BeginTx(ctx, nil)
	if err != nil {
		return VersionList{}, err
	}
	defer tx.Rollback()
	if err := requireVisiblePage(ctx, tx, workspaceID, pageID, actorID); err != nil {
		return VersionList{}, err
	}
	beforeAt, beforeID := int64(math.MaxInt64), ""
	if cursor != nil {
		cursorID, err := id.Parse(*cursor)
		if err != nil {
			return VersionList{}, ErrInvalidCursor
		}
		if err := tx.QueryRowContext(ctx, "SELECT created_at FROM page_versions WHERE id = $1 AND page_id = $2",
			cursorID, pageID).Scan(&beforeAt); err != nil {
			return VersionList{}, noRows(err, ErrInvalidCursor)
		}
		beforeID = cursorID.String()
	}
	limit = min(max(limit, 1), MaxVersionLimit)
	rows, err := tx.QueryContext(ctx, "SELECT "+versionSummaryColumns+" FROM page_versions "+
		"LEFT JOIN users ON users.id = page_versions.created_by "+
		"WHERE page_versions.page_id = $1 AND page_versions.workspace_id = $2 "+
		"AND (page_versions.created_at, page_versions.id) < ($3, $4) "+
		"ORDER BY page_versions.created_at DESC, page_versions.id DESC LIMIT $5",
		pageID, workspaceID, beforeAt, beforeID, int64(limit)+1)
	if err != nil {
		return VersionList{}, err
	}
	defer rows.Close()
	items := []VersionSummary{}
	for rows.Next() {
		summary, err := scanVersionSummary(rows)
		if err != nil {
			return VersionList{}, err
		}
		items = append(items, summary)
	}
	if err := rows.Err(); err != nil {
		return VersionList{}, err
	}
	list := VersionList{Items: items}
	if len(items) > limit {
		list.Items = items[:limit]
		next := list.Items[limit-1].ID.String()
		list.NextCursor = &next
	}
	return list, nil
}

// Version is one version, with content, of a live page the caller can see.
func (s *Store) Version(ctx context.Context, workspaceID, pageID, versionID, actorID id.ID) (Version, error) {
	if _, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return Version{}, err
	}
	tx, err := s.db.Pool().BeginTx(ctx, nil)
	if err != nil {
		return Version{}, err
	}
	defer tx.Rollback()
	if err := requireVisiblePage(ctx, tx, workspaceID, pageID, actorID); err != nil {
		return Version{}, err
	}
	return versionInTx(ctx, tx, workspaceID, pageID, versionID)
}

// RestoreVersion puts a version's title, icon and content back on the page (cover and place stay). The current
// state is stored as a `restore` version first, so the restore can be undone.
func (s *Store) RestoreVersion(ctx context.Context, workspaceID, pageID, versionID, actorID id.ID,
	expectedVersion uint64, requestID string, now timestamp.Millis) (Record, error) {
	// Someone who cannot see the page must not load its document into memory.
	if err := s.getVisible(ctx, workspaceID, pageID, actorID); err != nil {
		return Record{}, err
	}
	// The live document's latest edits are projected first, so the `restore` version holds them; the room stays
	// locked until the replacement is broadcast.
	write, err := collab.Of(s.db).Write(ctx, collab.PageKey(pageID))
	if err != nil {
		return Record{}, err
	}
	defer write.Close()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return Record{}, err
	}
	current, err := PageInTx(ctx, tx, workspaceID, pageID, actorID, false)
	if err != nil {
		return Record{}, err
	}
	version, err := versionInTx(ctx, tx, workspaceID, pageID, versionID)
	if err != nil {
		return Record{}, err
	}
	version.Content = SanitizeBlocks(version.Content, workspaceID, pageID)
	if current.LockedAt != nil {
		return Record{}, ErrLocked
	}
	if err := checkVersion(expectedVersion, current.Version, &current); err != nil {
		return Record{}, err
	}
	if _, err := storeVersion(ctx, tx, &current, VersionRestore, current.UpdatedBy, now); err != nil {
		return Record{}, err
	}
	if err := ReplaceContent(ctx, tx, ContentReplacement{WorkspaceID: workspaceID, PageID: pageID, ActorID: actorID,
		ExpectedVersion: expectedVersion, Title: version.Title, Icon: version.Icon, Content: version.Content},
		write, now); err != nil {
		return Record{}, err
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "page.restored_version",
		Outcome: audit.Success, ResourceType: "page", ResourceID: &pageID, RequestID: requestID,
		Metadata: map[string]any{"version_id": versionID}, Now: now}); err != nil {
		return Record{}, err
	}
	updatedByUser, err := userInTx(ctx, tx, actorID)
	if err != nil {
		return Record{}, err
	}
	if err := tx.Commit(); err != nil {
		return Record{}, err
	}
	write.Commit()
	current.Title = version.Title
	current.Icon = version.Icon
	current.Content = version.Content
	current.Version++
	current.UpdatedBy = actorID
	current.UpdatedByUser = updatedByUser
	current.UpdatedAt = now
	return current, nil
}

// ContentReplacement is a whole-document replacement written by the server (not typed by a user).
type ContentReplacement struct {
	WorkspaceID, PageID, ActorID id.ID
	// The page's version the replacement is based on; the update only applies on it.
	ExpectedVersion uint64
	Title           string
	Icon            *string
	Content         []any
}

// ReplaceContent is THE way to replace a live page's whole document on the server: title, icon, content and the
// search text, bumping the page version. write is the page's locked collaborative document (taken before the
// transaction began): the new content is applied to it and logged in tx, and connected editors switch to it once
// the caller commits and calls write.Commit (replace_content).
func ReplaceContent(ctx context.Context, tx *sql.Tx, r ContentReplacement, write *collab.Write,
	now timestamp.Millis) error {
	result, err := tx.ExecContext(ctx, "UPDATE pages SET title = $1, icon = $2, content_json = $3, content_text = $4, "+
		"updated_by = $5, updated_at = $6, version = version + 1, title_key = $10 "+
		"WHERE id = $7 AND workspace_id = $8 AND deleted_at IS NULL AND version = $9",
		r.Title, r.Icon, marshalBlocks(r.Content), ContentText(r.Content), r.ActorID, now, r.PageID, r.WorkspaceID,
		int64(r.ExpectedVersion), databases.TextKey(r.Title))
	if err != nil {
		return err
	}
	if updated, err := result.RowsAffected(); err != nil {
		return err
	} else if updated != 1 {
		return ErrNotFound
	}
	if err := databases.StoreRowValues(ctx, tx, r.PageID, now); err != nil {
		return err
	}
	return write.Replace(ctx, tx, r.Content, r.ActorID, now)
}

// ProjectCollabContent is THE write path of co-editing: it stores the JSON projection of a page's collaborative
// document as content_json / content_text. It applies the history rule of edits, sets updated_by (the last
// editor, when known) and updated_at, and does not bump pages.version. updated_at always moves forward, also
// within one millisecond, so the page's Revision changes with every projected edit. With recordAudit it records
// page.updated. Returns whether the content changed (project_collab_content).
func ProjectCollabContent(ctx context.Context, tx *sql.Tx, pageID id.ID, content []any, editor *id.ID,
	recordAudit bool, requestID string, now timestamp.Millis) (bool, error) {
	current, err := pageByIDInTx(ctx, tx, pageID)
	if err != nil {
		return false, err
	}
	if current == nil {
		return false, ErrNotFound
	}
	if doc.Equal(current.Content, content) {
		return false, nil
	}
	if err := snapshotBeforeEdit(ctx, tx, current, now); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE pages SET content_json = $1, content_text = $2, "+
		"updated_by = COALESCE($3, updated_by), "+
		"updated_at = CASE WHEN updated_at < $4 THEN $4 ELSE updated_at + 1 END WHERE id = $5",
		marshalBlocks(content), ContentText(content), editor, now, pageID); err != nil {
		return false, err
	}
	// Members the editor just mentioned hear about it (never for re-projected or moved mentions).
	if _, err := NotifyNewMentions(ctx, tx, pageID, current.Content, content, editor, requestID, now); err != nil {
		return false, err
	}
	if recordAudit && editor != nil {
		if err := audit.RecordMutation(ctx, tx, current.WorkspaceID, *editor, "page.updated", "page", pageID,
			requestID, now); err != nil {
			return false, err
		}
	}
	return true, nil
}

// snapshotBeforeEdit stores current (the state being replaced) as an `auto` version when the page's newest
// version, or the page itself when it has none, is at least 10 minutes old.
func snapshotBeforeEdit(ctx context.Context, tx *sql.Tx, current *Record, now timestamp.Millis) error {
	var newest *int64
	if err := tx.QueryRowContext(ctx, "SELECT MAX(created_at) FROM page_versions WHERE page_id = $1", current.ID).
		Scan(&newest); err != nil {
		return err
	}
	since := current.CreatedAt.Int64()
	if newest != nil {
		since = *newest
	}
	if now.Int64()-since < SnapshotIntervalMillis {
		return nil
	}
	_, err := storeVersion(ctx, tx, current, VersionAuto, current.UpdatedBy, now)
	return err
}

// storeVersion stores state as a version unless it is blank or equals the page's newest version; it returns
// whether a row was written.
func storeVersion(ctx context.Context, tx *sql.Tx, state *Record, kind VersionKind, createdBy id.ID,
	now timestamp.Millis) (bool, error) {
	if isBlank(state.Title, state.Content) {
		return false, nil
	}
	var (
		title       string
		icon        *string
		contentJSON string
	)
	err := tx.QueryRowContext(ctx, "SELECT title, icon, content_json FROM page_versions WHERE page_id = $1 "+
		"ORDER BY created_at DESC, id DESC LIMIT 1", state.ID).Scan(&title, &icon, &contentJSON)
	switch {
	case err == nil:
		content, err := doc.ParseBlocks([]byte(contentJSON))
		if err != nil {
			return false, ErrCorrupt
		}
		if title == state.Title && equalPtr(icon, state.Icon) && doc.Equal(content, state.Content) {
			return false, nil
		}
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO page_versions (id, workspace_id, page_id, title, icon, content_json, "+
		"kind, created_by, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)",
		id.New(), state.WorkspaceID, state.ID, state.Title, state.Icon, marshalBlocks(state.Content), string(kind),
		createdBy, now); err != nil {
		return false, err
	}
	return true, nil
}

// ThinVersions is the retention of page history (thin_versions, run by the workspace.retention job); it returns
// how many versions were deleted. Per page: every version younger than 30 days, the newest version of each UTC
// day up to a year, and the newest 20 whatever their age.
func ThinVersions(ctx context.Context, tx *sql.Tx, now timestamp.Millis) (int64, error) {
	result, err := tx.ExecContext(ctx, "DELETE FROM page_versions WHERE id IN ( "+
		"SELECT id FROM ( "+
		"SELECT id, created_at, "+
		"ROW_NUMBER() OVER (PARTITION BY page_id ORDER BY created_at DESC, id DESC) AS recent, "+
		"ROW_NUMBER() OVER (PARTITION BY page_id, created_at / $1 "+
		"ORDER BY created_at DESC, id DESC) AS in_day "+
		"FROM page_versions "+
		") WHERE recent > $2 AND created_at <= $3 AND (created_at <= $4 OR in_day > 1) "+
		")", int64(dayMillis), int64(keepNewest), now.Int64()-keepAllMillis, now.Int64()-keepDailyMillis)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// isBlank: no title and nothing but empty paragraphs; not worth a version.
func isBlank(title string, content []any) bool {
	empty := func(value any, present bool) bool {
		if !present || value == nil {
			return true
		}
		items, ok := value.([]any)
		return ok && len(items) == 0
	}
	if strings.TrimSpace(title) != "" {
		return false
	}
	for _, block := range content {
		object, _ := block.(map[string]any)
		blockContent, hasContent := object["content"]
		children, hasChildren := object["children"]
		if object["type"] != "paragraph" || !empty(blockContent, hasContent) || !empty(children, hasChildren) {
			return false
		}
	}
	return true
}

func requireVisiblePage(ctx context.Context, tx *sql.Tx, workspaceID, pageID, actorID id.ID) error {
	var one int64
	err := tx.QueryRowContext(ctx, "SELECT 1 FROM pages WHERE id = $1 AND workspace_id = $2 AND deleted_at IS NULL AND "+
		Visible(3), pageID, workspaceID, actorID).Scan(&one)
	return noRows(err, ErrNotFound)
}

func versionInTx(ctx context.Context, tx *sql.Tx, workspaceID, pageID, versionID id.ID) (Version, error) {
	var contentJSON string
	row := tx.QueryRowContext(ctx, "SELECT "+versionSummaryColumns+", page_versions.content_json AS content_json "+
		"FROM page_versions LEFT JOIN users ON users.id = page_versions.created_by "+
		"WHERE page_versions.id = $1 AND page_versions.page_id = $2 AND page_versions.workspace_id = $3",
		versionID, pageID, workspaceID)
	summary, err := scanVersionSummary(row, &contentJSON)
	if err != nil {
		return Version{}, noRows(err, ErrVersionNotFound)
	}
	content, err := doc.ParseBlocks([]byte(contentJSON))
	if err != nil {
		return Version{}, ErrCorrupt
	}
	return Version{ID: summary.ID, PageID: summary.PageID, Kind: summary.Kind, Title: summary.Title, Icon: summary.Icon,
		CreatedAt: summary.CreatedAt, CreatedBy: summary.CreatedBy, Content: content}, nil
}

func scanVersionSummary(row scanner, extra ...any) (VersionSummary, error) {
	var (
		s                  VersionSummary
		kind               string
		createdBy, display *string
	)
	dest := []any{&s.ID, &s.PageID, &kind, &s.Title, &s.Icon, &s.CreatedAt, &createdBy, &display}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return VersionSummary{}, err
	}
	switch VersionKind(kind) {
	case VersionAuto, VersionRestore, VersionImport:
		s.Kind = VersionKind(kind)
	default:
		return VersionSummary{}, ErrCorrupt
	}
	if createdBy != nil && display != nil {
		authorID, err := id.Parse(*createdBy)
		if err != nil {
			return VersionSummary{}, ErrCorrupt
		}
		s.CreatedBy = &VersionAuthor{ID: authorID, DisplayName: *display}
	}
	return s, nil
}

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
