// Package custompages is custom pages (#94): web pages that a workspace shows in its sidebar, each framed in a sandboxed iframe at
// `/pages/{slug}`. Owners and admins (workspace.update) add, change and remove them; members see the pages that
// are not admins_only, and guests see none. The routes check that each URL is on an allowed frame origin, and the
// app's HTML document gets the origins of the pages the signed-in user sees in its CSP frame-src.
package custompages

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const columns = "id, workspace_id, slug, name, icon, url, admins_only, version, created_at, updated_at"

// MaxPages is the most pages in one workspace. Each origin goes into the frame-src of every member, so a workspace
// cannot fill it.
const MaxPages = 50

// Page is the API record (schema CustomPage).
type Page struct {
	ID          id.ID `json:"id"`
	WorkspaceID id.ID `json:"workspace_id"`
	// The page's address in Orbit: /pages/{slug}. Unique in the workspace.
	Slug string  `json:"slug"`
	Name string  `json:"name"`
	Icon *string `json:"icon"`
	// The https URL the page frames.
	URL string `json:"url"`
	// Only owners and admins see the page.
	AdminsOnly bool             `json:"admins_only"`
	Version    uint64           `json:"version"`
	CreatedAt  timestamp.Millis `json:"created_at"`
	UpdatedAt  timestamp.Millis `json:"updated_at"`
}

// NewPage is a new page's fields, already checked (NewCustomPage).
type NewPage struct {
	Slug       string
	Name       string
	Icon       *string
	URL        string
	AdminsOnly bool
}

// Changes of an update (CustomPageChanges); nil leaves a field unchanged, Icon Set with a nil Value clears it.
type Changes struct {
	Slug       *string
	Name       *string
	Icon       httpx.Patch[string]
	URL        *string
	AdminsOnly *bool
}

// The store's errors; routes.go maps each to its problem.
var (
	ErrNotFound  = errors.New("custom page was not found")
	ErrForbidden = errors.New("only workspace owners and admins may manage custom pages")
	ErrSlugTaken = errors.New("another custom page has this slug")
	ErrLimit     = errors.New("the workspace has the most custom pages it can have")
)

// VersionConflictError is a stale expected_version; Current is the page as it is now.
type VersionConflictError struct{ Current Page }

func (*VersionConflictError) Error() string { return "stale version" }

// IsSlug reports 1 to 48 lowercase letters, digits and single hyphens: the page opens at /pages/{slug}.
func IsSlug(value string) bool {
	if len(value) < 1 || len(value) > 48 {
		return false
	}
	for _, part := range strings.Split(value, "-") {
		if part == "" {
			return false
		}
		for i := 0; i < len(part); i++ {
			if c := part[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
				return false
			}
		}
	}
	return true
}

// HTTPSURL is value as an https URL without credentials of at most 2048 bytes, as the WHATWG parser writes it.
func HTTPSURL(value string) (string, bool) {
	serialized, hasCredentials, ok := parseHTTPS(strings.TrimSpace(value))
	if !ok || hasCredentials || len(serialized) > 2048 {
		return "", false
	}
	return serialized, true
}

// Checked is a page from untrusted fields (an import archive), checked as the routes check them, but without the
// origin check: a page whose origin is not allowed here is kept and not framed. False when a field is invalid.
func Checked(slug, name string, icon *string, url string, adminsOnly bool) (NewPage, bool) {
	name = strings.TrimSpace(name)
	if icon != nil && strings.TrimSpace(*icon) == "" {
		icon = nil
	}
	fits := func(value string, chars int) bool {
		return utf8.RuneCountInString(value) <= chars && len(value) <= chars*4
	}
	if !IsSlug(slug) || name == "" || !fits(name, 60) || icon != nil && !fits(*icon, 64) {
		return NewPage{}, false
	}
	serialized, ok := HTTPSURL(url)
	if !ok {
		return NewPage{}, false
	}
	return NewPage{Slug: slug, Name: name, Icon: icon, URL: serialized, AdminsOnly: adminsOnly}, true
}

type Store struct {
	db *db.Database
	// environment is ORBIT_FRAME_ORIGINS; nil uses the policy saved in Admin.
	environment *config.FramePolicy
	// publicOrigin is Orbit's own origin, which no page may use.
	publicOrigin string
}

func NewStore(database *db.Database, environment *config.FramePolicy, publicOrigin string) *Store {
	return &Store{db: database, environment: environment, publicOrigin: publicOrigin}
}

// Pages is the pages the actor sees, by name, and whether the actor may manage them.
func (s *Store) Pages(ctx context.Context, workspaceID, actorID id.ID) ([]Page, bool, error) {
	conn, err := s.db.Pool().Conn(ctx)
	if err != nil {
		return nil, false, err
	}
	defer conn.Close()
	actor, err := access.Actor(ctx, conn, workspaceID, actorID)
	if err != nil {
		return nil, false, err
	}
	if actor == nil {
		return nil, false, ErrNotFound
	}
	canManage := actor.Can(policy.WorkspaceUpdate)
	rows, err := conn.QueryContext(ctx, "SELECT "+columns+" FROM custom_pages WHERE workspace_id = $1 "+
		"AND ($2 = 1 OR admins_only = 0) ORDER BY lower(name), id", workspaceID, db.Flag(canManage))
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	pages := []Page{}
	for rows.Next() {
		page, err := scan(rows)
		if err != nil {
			return nil, false, err
		}
		pages = append(pages, page)
	}
	return pages, canManage, rows.Err()
}

// VisibleURLs is the URLs of the pages userID sees in all their workspaces: the oldest membership first, then each
// workspace's oldest page first. A workspace that the user joins later cannot push out the pages of the others.
func (s *Store) VisibleURLs(ctx context.Context, userID id.ID) ([]string, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT memberships.workspace_id FROM memberships "+
		"JOIN workspaces ON workspaces.id = memberships.workspace_id "+
		"WHERE memberships.user_id = $1 AND workspaces.deleted_at IS NULL "+
		"AND EXISTS (SELECT 1 FROM custom_pages WHERE custom_pages.workspace_id = memberships.workspace_id) "+
		"ORDER BY memberships.created_at, memberships.id", userID)
	if err != nil {
		return nil, err
	}
	var workspaces []id.ID
	for rows.Next() {
		var workspaceID id.ID
		if err := rows.Scan(&workspaceID); err != nil {
			rows.Close()
			return nil, err
		}
		workspaces = append(workspaces, workspaceID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var urls []string
	for _, workspaceID := range workspaces {
		pages, _, err := s.Pages(ctx, workspaceID, userID)
		if errors.Is(err, ErrNotFound) {
			// A guest sees no pages.
			continue
		}
		if err != nil {
			return nil, err
		}
		sort.SliceStable(pages, func(i, j int) bool {
			if pages[i].CreatedAt != pages[j].CreatedAt {
				return pages[i].CreatedAt < pages[j].CreatedAt
			}
			return pages[i].ID.String() < pages[j].ID.String()
		})
		for _, page := range pages {
			urls = append(urls, page.URL)
		}
	}
	return urls, nil
}

func (s *Store) Create(ctx context.Context, workspaceID, actorID id.ID, page NewPage, requestID string,
	now timestamp.Millis) (Page, error) {
	pageID := id.New()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Page{}, err
	}
	defer tx.Rollback()
	if err := requireManager(ctx, tx, workspaceID, actorID); err != nil {
		return Page{}, err
	}
	if err := requireFreeSlug(ctx, tx, workspaceID, page.Slug, nil); err != nil {
		return Page{}, err
	}
	count, err := pageCount(ctx, tx, workspaceID)
	if err != nil {
		return Page{}, err
	}
	if count >= MaxPages {
		return Page{}, ErrLimit
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO custom_pages (id, workspace_id, slug, name, icon, url, "+
		"admins_only, version, created_by, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, 0, $8, $9, $10)",
		pageID, workspaceID, page.Slug, page.Name, page.Icon, page.URL, db.Flag(page.AdminsOnly), actorID, now,
		now); err != nil {
		return Page{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "custom_page.created", "custom_page", pageID,
		requestID, now); err != nil {
		return Page{}, err
	}
	if err := tx.Commit(); err != nil {
		return Page{}, err
	}
	return Page{ID: pageID, WorkspaceID: workspaceID, Slug: page.Slug, Name: page.Name, Icon: page.Icon,
		URL: page.URL, AdminsOnly: page.AdminsOnly, Version: 0, CreatedAt: now, UpdatedAt: now}, nil
}

// Import adds imported pages, up to MaxPages in the workspace; a page whose address the workspace already uses is
// skipped, so a second import of the same archive adds nothing. It returns how many were added.
func (s *Store) Import(ctx context.Context, workspaceID, actorID id.ID, pages []NewPage,
	now timestamp.Millis) (int64, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	count, err := pageCount(ctx, tx, workspaceID)
	if err != nil {
		return 0, err
	}
	room := max(MaxPages-count, 0)
	pages = pages[:min(int64(len(pages)), room)]
	if len(pages) == 0 {
		return 0, nil
	}
	query := db.NewSqlBuilder("INSERT INTO custom_pages (id, workspace_id, slug, name, icon, url, admins_only, " +
		"version, created_by, created_at, updated_at) VALUES ")
	for index, page := range pages {
		if index > 0 {
			query.Push(", ")
		}
		query.Push("(").PushBind(id.New()).Push(", ").PushBind(workspaceID).Push(", ").PushBind(page.Slug).
			Push(", ").PushBind(page.Name).Push(", ").PushBind(page.Icon).Push(", ").PushBind(page.URL).
			Push(", ").PushBind(db.Flag(page.AdminsOnly)).Push(", 0, ").PushBind(actorID).Push(", ").
			PushBind(now).Push(", ").PushBind(now).Push(")")
	}
	query.Push(" ON CONFLICT DO NOTHING")
	result, err := tx.ExecContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return 0, err
	}
	created, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return created, tx.Commit()
}

func (s *Store) Update(ctx context.Context, workspaceID, pageID, actorID id.ID, expectedVersion uint64,
	changes Changes, requestID string, now timestamp.Millis) (Page, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Page{}, err
	}
	defer tx.Rollback()
	if err := requireManager(ctx, tx, workspaceID, actorID); err != nil {
		return Page{}, err
	}
	current, err := pageInTx(ctx, tx, workspaceID, pageID)
	if err != nil {
		return Page{}, err
	}
	if expectedVersion != current.Version {
		return Page{}, &VersionConflictError{Current: current}
	}
	page := current
	if changes.Slug != nil {
		page.Slug = *changes.Slug
	}
	if changes.Name != nil {
		page.Name = *changes.Name
	}
	if changes.Icon.Set {
		page.Icon = changes.Icon.Value
	}
	if changes.URL != nil {
		page.URL = *changes.URL
	}
	if changes.AdminsOnly != nil {
		page.AdminsOnly = *changes.AdminsOnly
	}
	page.Version = current.Version + 1
	page.UpdatedAt = now
	if err := requireFreeSlug(ctx, tx, workspaceID, page.Slug, &pageID); err != nil {
		return Page{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE custom_pages SET slug = $1, name = $2, icon = $3, url = $4, "+
		"admins_only = $5, updated_at = $6, version = version + 1 WHERE id = $7 AND workspace_id = $8",
		page.Slug, page.Name, page.Icon, page.URL, db.Flag(page.AdminsOnly), now, pageID, workspaceID); err != nil {
		return Page{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "custom_page.updated", "custom_page", pageID,
		requestID, now); err != nil {
		return Page{}, err
	}
	return page, tx.Commit()
}

func (s *Store) Delete(ctx context.Context, workspaceID, pageID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := requireManager(ctx, tx, workspaceID, actorID); err != nil {
		return err
	}
	current, err := pageInTx(ctx, tx, workspaceID, pageID)
	if err != nil {
		return err
	}
	if expectedVersion != current.Version {
		return &VersionConflictError{Current: current}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM custom_pages WHERE id = $1 AND workspace_id = $2",
		pageID, workspaceID); err != nil {
		return err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "custom_page.deleted", "custom_page", pageID,
		requestID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// requireManager: members who are not admins get ErrForbidden; outsiders and guests get ErrNotFound.
func requireManager(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID) error {
	actor, err := access.Actor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	if actor == nil {
		return ErrNotFound
	}
	if !actor.Can(policy.WorkspaceUpdate) {
		return ErrForbidden
	}
	return nil
}

func pageCount(ctx context.Context, tx *sql.Tx, workspaceID id.ID) (int64, error) {
	var count int64
	err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM custom_pages WHERE workspace_id = $1", workspaceID).
		Scan(&count)
	return count, err
}

func requireFreeSlug(ctx context.Context, tx *sql.Tx, workspaceID id.ID, slug string, except *id.ID) error {
	var taken db.Flag
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM custom_pages WHERE workspace_id = $1 "+
		"AND slug = $2 AND id IS DISTINCT FROM $3)", workspaceID, slug, except).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return ErrSlugTaken
	}
	return nil
}

func pageInTx(ctx context.Context, tx *sql.Tx, workspaceID, pageID id.ID) (Page, error) {
	page, err := scan(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM custom_pages WHERE id = $1 AND workspace_id = $2",
		pageID, workspaceID))
	if errors.Is(err, sql.ErrNoRows) {
		return Page{}, ErrNotFound
	}
	return page, err
}

type scanner interface{ Scan(dest ...any) error }

func scan(row scanner) (Page, error) {
	var page Page
	var adminsOnly db.Flag
	var version int64
	if err := row.Scan(&page.ID, &page.WorkspaceID, &page.Slug, &page.Name, &page.Icon, &page.URL, &adminsOnly,
		&version, &page.CreatedAt, &page.UpdatedAt); err != nil {
		return Page{}, err
	}
	if version < 0 {
		return Page{}, errors.New("stored custom page data is invalid")
	}
	page.AdminsOnly = bool(adminsOnly)
	page.Version = uint64(version)
	return page, nil
}
