// Package teamspaces is docs teamspaces: shared page spaces
// inside a workspace. Every member sees, creates, renames and reorders them; owners and admins delete them, and
// only while they hold no live pages. The default teamspace is derived, never stored: the lowest (position, id) in
// the workspace, so moving a teamspace to the top makes it the default. A teamspace can hold the docs of one
// project; the others hold the workspace's global docs.
package teamspaces

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// DefaultName is the name of the teamspace every new workspace starts with.
const DefaultName = "General"

const columns = "id, workspace_id, name, icon, position, version, project_id, created_at, updated_at"

// Teamspace is the API record (schema Teamspace).
type Teamspace struct {
	ID          id.ID   `json:"id"`
	WorkspaceID id.ID   `json:"workspace_id"`
	Name        string  `json:"name"`
	Icon        *string `json:"icon"`
	Position    int64   `json:"position"`
	Version     uint64  `json:"version"`
	// The project whose docs this teamspace holds; null for global docs.
	ProjectID *id.ID `json:"project_id"`
	// True for the workspace's first teamspace by position; new root pages go there by default.
	IsDefault bool             `json:"is_default"`
	CreatedAt timestamp.Millis `json:"created_at"`
	UpdatedAt timestamp.Millis `json:"updated_at"`
}

type List struct {
	Items []Teamspace `json:"items"`
}

// Changes of an update; an unset field stays. Icon and ProjectID: Set with a nil Value clears.
type Changes struct {
	Name      *string
	Icon      httpx.Patch[string]
	ProjectID httpx.Patch[id.ID]
}

// The store's errors; routes.go maps each to its problem.
var (
	ErrNotFound        = errors.New("teamspace was not found")
	ErrForbidden       = errors.New("only workspace owners and admins may delete teamspaces")
	ErrNotEmpty        = errors.New("teamspace still has live pages")
	ErrLastTeamspace   = errors.New("the last teamspace of a workspace cannot be deleted")
	ErrProjectNotFound = errors.New("the project does not exist or is not visible")
	ErrProjectTaken    = errors.New("the project already has a teamspace")
)

// VersionConflictError is a stale expected_version; Current is the teamspace as it is now.
type VersionConflictError struct{ Current Teamspace }

func (*VersionConflictError) Error() string { return "stale version" }

type Store struct{ db *db.Database }

func NewStore(database *db.Database) *Store { return &Store{db: database} }

// accessError maps the shared access errors: anything but a database error is ErrNotFound.
func accessError(err error) error {
	if errors.Is(err, access.ErrNotFound) || errors.Is(err, access.ErrForbidden) {
		return ErrNotFound
	}
	return err
}

// Teamspaces is the workspace's teamspaces ordered by position, id; the first one is the default.
func (s *Store) Teamspaces(ctx context.Context, workspaceID, actorID id.ID) (List, error) {
	if _, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return List{}, accessError(err)
	}
	return ordered(ctx, s.db.Pool(), workspaceID)
}

// Create appends a teamspace after the last one.
func (s *Store) Create(ctx context.Context, workspaceID, actorID id.ID, name string, icon *string, requestID string,
	now timestamp.Millis) (Teamspace, error) {
	teamspaceID := id.New()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Teamspace{}, err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return Teamspace{}, accessError(err)
	}
	var position int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(position) + 1, 0) FROM teamspaces WHERE workspace_id = $1",
		workspaceID).Scan(&position); err != nil {
		return Teamspace{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO teamspaces (id, workspace_id, name, icon, position, version, "+
		"created_by, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 0, $6, $7, $8)",
		teamspaceID, workspaceID, name, icon, position, actorID, now, now); err != nil {
		return Teamspace{}, err
	}
	defaultID, err := DefaultTeamspace(ctx, tx, workspaceID)
	if err != nil {
		return Teamspace{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "teamspace.created", "teamspace", teamspaceID,
		requestID, now); err != nil {
		return Teamspace{}, err
	}
	if err := tx.Commit(); err != nil {
		return Teamspace{}, err
	}
	return Teamspace{ID: teamspaceID, WorkspaceID: workspaceID, Name: name, Icon: icon, Position: position,
		IsDefault: defaultID != nil && *defaultID == teamspaceID, CreatedAt: now, UpdatedAt: now}, nil
}

// Update renames a teamspace, sets or clears its icon, or moves it to a project (or to global docs).
func (s *Store) Update(ctx context.Context, workspaceID, teamspaceID, actorID id.ID, expectedVersion uint64,
	changes Changes, requestID string, now timestamp.Millis) (Teamspace, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Teamspace{}, err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return Teamspace{}, accessError(err)
	}
	current, err := inTx(ctx, tx, workspaceID, teamspaceID)
	if err != nil {
		return Teamspace{}, err
	}
	if current.Version != expectedVersion {
		return Teamspace{}, &VersionConflictError{Current: current}
	}
	updated := current
	if changes.Name != nil {
		updated.Name = *changes.Name
	}
	if changes.Icon.Set {
		updated.Icon = changes.Icon.Value
	}
	if changes.ProjectID.Set {
		updated.ProjectID = changes.ProjectID.Value
	}
	if p := updated.ProjectID; p != nil && (current.ProjectID == nil || *current.ProjectID != *p) {
		if _, err := access.RequireProject(ctx, tx, workspaceID, *p, actorID); err != nil {
			if errors.Is(err, access.ErrNotFound) || errors.Is(err, access.ErrForbidden) {
				return Teamspace{}, ErrProjectNotFound
			}
			return Teamspace{}, err
		}
		var taken db.Flag
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM teamspaces WHERE project_id = $1 AND id <> $2)",
			*p, teamspaceID).Scan(&taken); err != nil {
			return Teamspace{}, err
		}
		if taken {
			return Teamspace{}, ErrProjectTaken
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE teamspaces SET name = $1, icon = $2, project_id = $3, updated_at = $4, "+
		"version = version + 1 WHERE id = $5 AND workspace_id = $6 AND version = $7",
		updated.Name, updated.Icon, updated.ProjectID, now, teamspaceID, workspaceID, int64(expectedVersion)); err != nil {
		return Teamspace{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "teamspace.updated", "teamspace", teamspaceID,
		requestID, now); err != nil {
		return Teamspace{}, err
	}
	if err := tx.Commit(); err != nil {
		return Teamspace{}, err
	}
	updated.Version = current.Version + 1
	updated.UpdatedAt = now
	return updated, nil
}

// Move moves a teamspace to index position (clamped to the end) and renumbers the workspace's teamspaces 0..n.
// Any member may reorder; the teamspace that ends up first becomes the default. Only the moved teamspace's
// version changes.
func (s *Store) Move(ctx context.Context, workspaceID, teamspaceID, actorID id.ID, expectedVersion uint64,
	position int64, requestID string, now timestamp.Millis) (List, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return List{}, err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return List{}, accessError(err)
	}
	current, err := inTx(ctx, tx, workspaceID, teamspaceID)
	if err != nil {
		return List{}, err
	}
	if current.Version != expectedVersion {
		return List{}, &VersionConflictError{Current: current}
	}
	order, err := ids(ctx, tx, workspaceID)
	if err != nil {
		return List{}, err
	}
	order = removeID(order, teamspaceID)
	index := min(max(position, 0), int64(len(order)))
	order = append(order[:index], append([]id.ID{teamspaceID}, order[index:]...)...)
	for i, teamspace := range order {
		if teamspace == teamspaceID {
			_, err = tx.ExecContext(ctx, "UPDATE teamspaces SET position = $1, updated_at = $2, version = version + 1 "+
				"WHERE id = $3 AND workspace_id = $4 AND version = $5",
				int64(i), now, teamspace, workspaceID, int64(expectedVersion))
		} else {
			_, err = tx.ExecContext(ctx, "UPDATE teamspaces SET position = $1 WHERE id = $2 AND workspace_id = $3 "+
				"AND position <> $4", int64(i), teamspace, workspaceID, int64(i))
		}
		if err != nil {
			return List{}, err
		}
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "teamspace.moved", "teamspace", teamspaceID,
		requestID, now); err != nil {
		return List{}, err
	}
	list, err := ordered(ctx, tx, workspaceID)
	if err != nil {
		return List{}, err
	}
	return list, tx.Commit()
}

// Delete deletes an empty teamspace together with its trashed pages. Requires owner or admin
// (teamspaces.delete). Open co-editing sockets re-check their access afterwards, also when it failed.
func (s *Store) Delete(ctx context.Context, workspaceID, teamspaceID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) error {
	err := s.delete(ctx, workspaceID, teamspaceID, actorID, expectedVersion, requestID, now)
	hooks.RevalidateDocs(&workspaceID)
	return err
}

func (s *Store) delete(ctx context.Context, workspaceID, teamspaceID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := access.RequirePermission(ctx, tx, workspaceID, actorID, policy.TeamspacesDelete); err != nil {
		switch {
		case errors.Is(err, access.ErrNotFound):
			return ErrNotFound
		case errors.Is(err, access.ErrForbidden):
			return ErrForbidden
		}
		return err
	}
	current, err := inTx(ctx, tx, workspaceID, teamspaceID)
	if err != nil {
		return err
	}
	if current.Version != expectedVersion {
		return &VersionConflictError{Current: current}
	}
	var teamspaces, livePages int64
	if err := tx.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM teamspaces WHERE workspace_id = $1), "+
		"(SELECT COUNT(*) FROM pages WHERE teamspace_id = $2 AND deleted_at IS NULL)",
		workspaceID, teamspaceID).Scan(&teamspaces, &livePages); err != nil {
		return err
	}
	if teamspaces <= 1 {
		return ErrLastTeamspace
	}
	if livePages > 0 {
		return ErrNotEmpty
	}
	// The trashed pages go explicitly, in one statement (pages.parent_id is ON DELETE SET NULL, so the order
	// inside it does not matter), before the teamspace row itself.
	if _, err := tx.ExecContext(ctx, "DELETE FROM pages WHERE teamspace_id = $1", teamspaceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM teamspaces WHERE id = $1 AND workspace_id = $2",
		teamspaceID, workspaceID); err != nil {
		return err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "teamspace.deleted", "teamspace", teamspaceID,
		requestID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// InsertDefault creates the default "General" teamspace of a new workspace, inside its creating transaction.
func InsertDefault(ctx context.Context, tx *sql.Tx, workspaceID, createdBy id.ID, now timestamp.Millis) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO teamspaces (id, workspace_id, name, icon, position, version, "+
		"created_by, created_at, updated_at) VALUES ($1, $2, $3, NULL, 0, 0, $4, $5, $6)",
		id.New(), workspaceID, DefaultName, createdBy, now, now)
	return err
}

// DefaultTeamspace is the workspace's default teamspace, the lowest (position, id); nil when it has none.
func DefaultTeamspace(ctx context.Context, q db.Querier, workspaceID id.ID) (*id.ID, error) {
	var teamspaceID id.ID
	err := q.QueryRowContext(ctx, "SELECT id FROM teamspaces WHERE workspace_id = $1 ORDER BY position, id LIMIT 1",
		workspaceID).Scan(&teamspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &teamspaceID, nil
}

// Exists reports whether the teamspace is in the workspace.
func Exists(ctx context.Context, q db.Querier, workspaceID, teamspaceID id.ID) (bool, error) {
	var found db.Flag
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM teamspaces WHERE id = $1 AND workspace_id = $2)",
		teamspaceID, workspaceID).Scan(&found)
	return bool(found), err
}

func ordered(ctx context.Context, q db.Querier, workspaceID id.ID) (List, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+columns+" FROM teamspaces WHERE workspace_id = $1 ORDER BY position, id",
		workspaceID)
	if err != nil {
		return List{}, err
	}
	defer rows.Close()
	list := List{Items: []Teamspace{}}
	for rows.Next() {
		teamspace, err := scan(rows, len(list.Items) == 0)
		if err != nil {
			return List{}, err
		}
		list.Items = append(list.Items, teamspace)
	}
	return list, rows.Err()
}

func inTx(ctx context.Context, tx *sql.Tx, workspaceID, teamspaceID id.ID) (Teamspace, error) {
	row := tx.QueryRowContext(ctx, "SELECT "+columns+" FROM teamspaces WHERE id = $1 AND workspace_id = $2",
		teamspaceID, workspaceID)
	teamspace, err := scan(row, false)
	if errors.Is(err, sql.ErrNoRows) {
		return Teamspace{}, ErrNotFound
	}
	if err != nil {
		return Teamspace{}, err
	}
	defaultID, err := DefaultTeamspace(ctx, tx, workspaceID)
	if err != nil {
		return Teamspace{}, err
	}
	teamspace.IsDefault = defaultID != nil && *defaultID == teamspaceID
	return teamspace, nil
}

func ids(ctx context.Context, tx *sql.Tx, workspaceID id.ID) ([]id.ID, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM teamspaces WHERE workspace_id = $1 ORDER BY position, id", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []id.ID
	for rows.Next() {
		var teamspaceID id.ID
		if err := rows.Scan(&teamspaceID); err != nil {
			return nil, err
		}
		list = append(list, teamspaceID)
	}
	return list, rows.Err()
}

func removeID(list []id.ID, remove id.ID) []id.ID {
	kept := list[:0]
	for _, item := range list {
		if item != remove {
			kept = append(kept, item)
		}
	}
	return kept
}

type scanner interface{ Scan(dest ...any) error }

func scan(row scanner, isDefault bool) (Teamspace, error) {
	var (
		t       Teamspace
		version int64
	)
	if err := row.Scan(&t.ID, &t.WorkspaceID, &t.Name, &t.Icon, &t.Position, &version, &t.ProjectID,
		&t.CreatedAt, &t.UpdatedAt); err != nil {
		return Teamspace{}, err
	}
	if version < 0 {
		return Teamspace{}, errors.New("stored teamspace data is invalid")
	}
	t.Version = uint64(version)
	t.IsDefault = isDefault
	return t, nil
}
