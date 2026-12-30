// Package views is saved task views, per-user view favorites, per-page view preferences and each member's project
// order . Errors are the tasks package's, and the routes answer
// with tasks.Problem.
//
// Personal views exist only for their owner; everyone else gets NotFound. Workspace views are readable by every
// member and editable by their owner or a workspace owner/admin.
package views

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/taskfilter"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

const (
	nameMaxChars        = 80
	descriptionMaxChars = 500
	iconMaxBytes        = 64
)

// Visibility is who sees a view: its owner (personal) or every member (workspace).
type Visibility string

const (
	Personal  Visibility = "personal"
	Workspace Visibility = "workspace"
)

// UnmarshalJSON accepts only the two variants (snake_case names).
func (v *Visibility) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch Visibility(text) {
	case Personal, Workspace:
		*v = Visibility(text)
		return nil
	}
	return errors.New("unknown visibility")
}

type ViewOwner struct {
	UserID      id.ID  `json:"user_id"`
	DisplayName string `json:"display_name"`
}

type SavedViewRecord struct {
	ID          id.ID     `json:"id"`
	WorkspaceID id.ID     `json:"workspace_id"`
	Owner       ViewOwner `json:"owner"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	// Icon name from the web app's icon set.
	Icon *string `json:"icon"`
	// #rrggbb.
	Color      *string    `json:"color"`
	Visibility Visibility `json:"visibility"`
	// nil when the stored state no longer parses; StateError then says why.
	State      *taskfilter.ViewState `json:"state"`
	StateError *string               `json:"state_error"`
	Version    int64                 `json:"version"`
	// Whether the caller has favorited this view.
	IsFavorite bool `json:"is_favorite"`
	// The caller's sidebar position for this view; nil when not a favorite.
	FavoritePosition *int64 `json:"favorite_position"`
	// Whether the caller may PATCH/DELETE this view.
	CanEdit bool `json:"can_edit"`
	// Whether the caller may change who sees this view.
	CanChangeVisibility bool             `json:"can_change_visibility"`
	CreatedAt           timestamp.Millis `json:"created_at"`
	UpdatedAt           timestamp.Millis `json:"updated_at"`
}

type ViewCreate struct {
	Name        string
	Description string
	Icon        *string
	Color       *string
	Visibility  Visibility
	State       taskfilter.ViewState
}

type ViewUpdate struct {
	ExpectedVersion int64
	Name            *string
	Description     *string
	// Set false: unchanged. Value nil: clear.
	Icon  Patch
	Color Patch
	// nil: unchanged.
	Visibility *Visibility
	State      *taskfilter.ViewState
}

// Patch is a nullable field of an update: Set false leaves it, a nil Value clears it.
type Patch struct {
	Set   bool
	Value *string
}

type ViewPreferenceRecord struct {
	// all, project:<id> or preset:<name>.
	PageKey string `json:"page_key"`
	// nil when the stored state no longer parses; StateError then says why.
	State      *taskfilter.ViewState `json:"state"`
	StateError *string               `json:"state_error"`
	UpdatedAt  timestamp.Millis      `json:"updated_at"`
}

// Store is ViewRepository.
type Store struct {
	db *db.Database
}

func NewStore(database *db.Database) *Store { return &Store{db: database} }

// ListViews is the views the caller sees, by name ignoring case.
func (s *Store) ListViews(ctx context.Context, workspaceID, actorID id.ID) ([]SavedViewRecord, error) {
	caller, err := loadCaller(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Pool().QueryContext(ctx, visibleViewsSQL("ORDER BY lower(saved_views.name), saved_views.id"),
		actorID, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	views := []SavedViewRecord{}
	for rows.Next() {
		view, err := scanView(rows.Scan, caller)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, rows.Err()
}

// GetView is one view the caller sees.
func (s *Store) GetView(ctx context.Context, workspaceID, actorID, viewID id.ID) (SavedViewRecord, error) {
	caller, err := loadCaller(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return SavedViewRecord{}, err
	}
	return findView(ctx, s.db.Pool(), caller, workspaceID, viewID)
}

func (s *Store) CreateView(ctx context.Context, workspaceID, actorID id.ID, input ViewCreate, requestID string) (SavedViewRecord, error) {
	return s.CreateViewWithID(ctx, workspaceID, actorID, id.New(), input, requestID)
}

// CreateViewWithID accepts a server-generated ID reserved by a resumable import.
func (s *Store) CreateViewWithID(ctx context.Context, workspaceID, actorID, viewID id.ID, input ViewCreate, requestID string) (SavedViewRecord, error) {
	name, err := cleanName(input.Name)
	if err != nil {
		return SavedViewRecord{}, err
	}
	description, err := cleanDescription(input.Description)
	if err != nil {
		return SavedViewRecord{}, err
	}
	icon, err := cleanIcon(input.Icon)
	if err != nil {
		return SavedViewRecord{}, err
	}
	color, err := cleanColor(input.Color)
	if err != nil {
		return SavedViewRecord{}, err
	}
	stateJSON, err := encodeState(input.State)
	if err != nil {
		return SavedViewRecord{}, err
	}
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return SavedViewRecord{}, err
	}
	defer tx.Rollback()
	caller, err := loadCaller(ctx, tx, workspaceID, actorID)
	if err != nil {
		return SavedViewRecord{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO saved_views (id, workspace_id, owner_user_id, name, description, "+
		"icon, color, visibility, state_json, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 1, $10, $11)",
		viewID, workspaceID, actorID, name, description, icon, color, string(input.Visibility), stateJSON, now, now); err != nil {
		return SavedViewRecord{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "saved_view.created", "saved_view", viewID, requestID, now); err != nil {
		return SavedViewRecord{}, err
	}
	record, err := findView(ctx, tx, caller, workspaceID, viewID)
	if err != nil {
		return SavedViewRecord{}, err
	}
	return record, tx.Commit()
}

func (s *Store) UpdateView(ctx context.Context, workspaceID, actorID, viewID id.ID, input ViewUpdate, requestID string) (SavedViewRecord, error) {
	var name, description *string
	if input.Name != nil {
		cleaned, err := cleanName(*input.Name)
		if err != nil {
			return SavedViewRecord{}, err
		}
		name = &cleaned
	}
	if input.Description != nil {
		cleaned, err := cleanDescription(*input.Description)
		if err != nil {
			return SavedViewRecord{}, err
		}
		description = &cleaned
	}
	icon, color := input.Icon, input.Color
	if icon.Set {
		cleaned, err := cleanIcon(icon.Value)
		if err != nil {
			return SavedViewRecord{}, err
		}
		icon.Value = cleaned
	}
	if color.Set {
		cleaned, err := cleanColor(color.Value)
		if err != nil {
			return SavedViewRecord{}, err
		}
		color.Value = cleaned
	}
	var stateJSON *string
	if input.State != nil {
		encoded, err := encodeState(*input.State)
		if err != nil {
			return SavedViewRecord{}, err
		}
		stateJSON = &encoded
	}
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return SavedViewRecord{}, err
	}
	defer tx.Rollback()
	caller, err := loadCaller(ctx, tx, workspaceID, actorID)
	if err != nil {
		return SavedViewRecord{}, err
	}
	current, err := findView(ctx, tx, caller, workspaceID, viewID)
	if err != nil {
		return SavedViewRecord{}, err
	}
	if !current.CanEdit {
		return SavedViewRecord{}, tasks.ErrForbidden
	}
	visibility := current.Visibility
	if input.Visibility != nil {
		visibility = *input.Visibility
	}
	if visibility != current.Visibility && !current.CanChangeVisibility {
		return SavedViewRecord{}, tasks.ErrForbidden
	}
	if input.ExpectedVersion != current.Version {
		return SavedViewRecord{}, &tasks.VersionConflictError{Current: current}
	}
	if name == nil {
		name = &current.Name
	}
	if description == nil {
		description = &current.Description
	}
	if !icon.Set {
		icon.Value = current.Icon
	}
	if !color.Set {
		color.Value = current.Color
	}
	result, err := tx.ExecContext(ctx, "UPDATE saved_views SET name = $1, description = $2, icon = $3, color = $4, "+
		"visibility = $5, state_json = COALESCE($6, state_json), version = version + 1, updated_at = $7 "+
		"WHERE id = $8 AND workspace_id = $9 AND version = $10",
		*name, *description, icon.Value, color.Value, string(visibility), stateJSON, now, viewID, workspaceID, current.Version)
	if err != nil {
		return SavedViewRecord{}, err
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		return SavedViewRecord{}, errors.Join(tasks.ErrConflict, err)
	}
	if current.Visibility == Workspace && visibility == Personal {
		if _, err := tx.ExecContext(ctx, "DELETE FROM saved_view_favorites WHERE view_id = $1 AND user_id <> $2",
			viewID, current.Owner.UserID); err != nil {
			return SavedViewRecord{}, err
		}
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "saved_view.updated", "saved_view", viewID, requestID, now); err != nil {
		return SavedViewRecord{}, err
	}
	record, err := findView(ctx, tx, caller, workspaceID, viewID)
	if err != nil {
		return SavedViewRecord{}, err
	}
	return record, tx.Commit()
}

func (s *Store) DeleteView(ctx context.Context, workspaceID, actorID, viewID id.ID, requestID string) error {
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	caller, err := loadCaller(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	current, err := findView(ctx, tx, caller, workspaceID, viewID)
	if err != nil {
		return err
	}
	if !current.CanEdit {
		return tasks.ErrForbidden
	}
	// Favorites go with it through ON DELETE CASCADE.
	if _, err := tx.ExecContext(ctx, "DELETE FROM saved_views WHERE id = $1 AND workspace_id = $2", viewID, workspaceID); err != nil {
		return err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "saved_view.deleted", "saved_view", viewID, requestID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SetFavorite is idempotent: favoriting a favorite (or unfavoriting a non-favorite) changes nothing and is not
// audited. New favorites go to the end of the caller's list in this workspace.
func (s *Store) SetFavorite(ctx context.Context, workspaceID, actorID, viewID id.ID, favorite bool, requestID string) error {
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	caller, err := loadCaller(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	current, err := findView(ctx, tx, caller, workspaceID, viewID)
	if err != nil {
		return err
	}
	if current.IsFavorite == favorite {
		return nil
	}
	if favorite {
		_, err = tx.ExecContext(ctx, "INSERT INTO saved_view_favorites (view_id, user_id, position, created_at) "+
			"SELECT $1, $2, COALESCE(MAX(saved_view_favorites.position) + 1, 0), $3 FROM saved_view_favorites "+
			"JOIN saved_views ON saved_views.id = saved_view_favorites.view_id "+
			"WHERE saved_view_favorites.user_id = $4 AND saved_views.workspace_id = $5",
			viewID, actorID, now, actorID, workspaceID)
	} else {
		_, err = tx.ExecContext(ctx, "DELETE FROM saved_view_favorites WHERE view_id = $1 AND user_id = $2", viewID, actorID)
	}
	if err != nil {
		return err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "saved_view.favorites_changed", "saved_view", viewID,
		requestID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// ReorderFavorites: viewIDs must be a permutation of the caller's visible favorites in this workspace. Writes and
// audits nothing when the order already matches (also [] for a user with no favorites).
func (s *Store) ReorderFavorites(ctx context.Context, workspaceID, actorID id.ID, viewIDs []id.ID, requestID string) error {
	invalid := tasks.Invalid("view_ids")
	requested := sortedIDs(viewIDs)
	if hasDuplicate(requested) {
		return invalid
	}
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := loadCaller(ctx, tx, workspaceID, actorID); err != nil {
		return err
	}
	ordered, err := queryIDs(ctx, tx, "SELECT saved_view_favorites.view_id FROM saved_view_favorites "+
		"JOIN saved_views ON saved_views.id = saved_view_favorites.view_id "+
		"WHERE saved_view_favorites.user_id = $1 AND saved_views.workspace_id = $2 "+
		"AND (saved_views.visibility = 'workspace' OR saved_views.owner_user_id = $3) "+
		"ORDER BY saved_view_favorites.position", actorID, workspaceID, actorID)
	if err != nil {
		return err
	}
	if !slices.Equal(sortedIDs(ordered), requested) {
		return invalid
	}
	if slices.Equal(ordered, viewIDs) {
		// Already in the requested order: nothing to write, nothing to broadcast.
		return nil
	}
	for position, viewID := range viewIDs {
		if _, err := tx.ExecContext(ctx, "UPDATE saved_view_favorites SET position = $1 WHERE view_id = $2 AND user_id = $3",
			int64(position), viewID, actorID); err != nil {
			return err
		}
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "saved_view.favorites_changed",
		Outcome: audit.Success, ResourceType: "saved_view", RequestID: requestID, Now: now}); err != nil {
		return err
	}
	return tx.Commit()
}

// ProjectOrder is the caller's own order of the live projects they see (Tasks sidebar). Projects the caller never
// placed are not listed; clients put them after these, by name.
func (s *Store) ProjectOrder(ctx context.Context, workspaceID, actorID id.ID) ([]id.ID, error) {
	if _, err := loadCaller(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return nil, err
	}
	return queryIDs(ctx, s.db.Pool(), "SELECT project_positions.project_id FROM project_positions "+
		"JOIN projects ON projects.id = project_positions.project_id "+
		"WHERE project_positions.workspace_id = $1 AND project_positions.user_id = $2 "+
		"AND projects.deleted_at IS NULL AND "+access.UserSeesProjectSQL("projects.id", "$2")+
		" ORDER BY project_positions.position, project_positions.project_id", workspaceID, actorID)
}

// SetProjectOrder replaces the caller's project order. Every id must be a distinct live project of the workspace
// that the caller sees; projects left out lose their place. Not audited.
func (s *Store) SetProjectOrder(ctx context.Context, workspaceID, actorID id.ID, projectIDs []id.ID) error {
	invalid := tasks.Invalid("project_ids")
	if hasDuplicate(sortedIDs(projectIDs)) {
		return invalid
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := loadCaller(ctx, tx, workspaceID, actorID); err != nil {
		return err
	}
	live, err := queryIDs(ctx, tx, "SELECT id FROM projects WHERE workspace_id = $1 AND deleted_at IS NULL AND "+
		access.UserSeesProjectSQL("projects.id", "$2"), workspaceID, actorID)
	if err != nil {
		return err
	}
	for _, projectID := range projectIDs {
		if !slices.Contains(live, projectID) {
			return invalid
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM project_positions WHERE workspace_id = $1 AND user_id = $2",
		workspaceID, actorID); err != nil {
		return err
	}
	for position, projectID := range projectIDs {
		if _, err := tx.ExecContext(ctx, "INSERT INTO project_positions (workspace_id, user_id, project_id, position) "+
			"VALUES ($1, $2, $3, $4)", workspaceID, actorID, projectID, int64(position)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// GetPreference is the caller's saved state for one task page; ErrNotFound when none was saved yet.
func (s *Store) GetPreference(ctx context.Context, workspaceID, actorID id.ID, pageKey string) (ViewPreferenceRecord, error) {
	if err := checkPageKey(pageKey); err != nil {
		return ViewPreferenceRecord{}, err
	}
	if _, err := loadCaller(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return ViewPreferenceRecord{}, err
	}
	var (
		stateJSON string
		updatedAt int64
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT state_json, updated_at FROM view_preferences "+
		"WHERE workspace_id = $1 AND user_id = $2 AND page_key = $3", workspaceID, actorID, pageKey).
		Scan(&stateJSON, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ViewPreferenceRecord{}, tasks.ErrNotFound
	}
	if err != nil {
		return ViewPreferenceRecord{}, err
	}
	state, stateError := decodeState(stateJSON)
	return ViewPreferenceRecord{PageKey: pageKey, State: state, StateError: stateError,
		UpdatedAt: timestamp.Millis(updatedAt)}, nil
}

// PutPreference upserts the caller's state for one task page. Not audited.
func (s *Store) PutPreference(ctx context.Context, workspaceID, actorID id.ID, pageKey string,
	state taskfilter.ViewState) (ViewPreferenceRecord, error) {
	if err := checkPageKey(pageKey); err != nil {
		return ViewPreferenceRecord{}, err
	}
	stateJSON, err := encodeState(state)
	if err != nil {
		return ViewPreferenceRecord{}, err
	}
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return ViewPreferenceRecord{}, err
	}
	defer tx.Rollback()
	if _, err := loadCaller(ctx, tx, workspaceID, actorID); err != nil {
		return ViewPreferenceRecord{}, err
	}
	// Only live projects of this workspace get a row, so made-up ids cannot pile up rows.
	if projectID, ok := strings.CutPrefix(pageKey, "project:"); ok {
		var exists db.Flag
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM projects WHERE id = $1 AND workspace_id = $2 "+
			"AND deleted_at IS NULL AND "+access.UserSeesProjectSQL("projects.id", "$3")+")",
			projectID, workspaceID, actorID).Scan(&exists); err != nil {
			return ViewPreferenceRecord{}, err
		}
		if !exists {
			return ViewPreferenceRecord{}, tasks.ErrNotFound
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO view_preferences (workspace_id, user_id, page_key, state_json, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5) ON CONFLICT (workspace_id, user_id, page_key) "+
		"DO UPDATE SET state_json = excluded.state_json, updated_at = excluded.updated_at",
		workspaceID, actorID, pageKey, stateJSON, now); err != nil {
		return ViewPreferenceRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return ViewPreferenceRecord{}, err
	}
	return ViewPreferenceRecord{PageKey: pageKey, State: &state, UpdatedAt: now}, nil
}

// loadCaller is the acting member: the same rule as require_access (non-members, guests and deleted workspaces are
// ErrNotFound).
func loadCaller(ctx context.Context, q db.Querier, workspaceID, actorID id.ID) (*policy.Actor, error) {
	return access.Require(ctx, q, workspaceID, actorID)
}

// visibleViewsSQL is the views the caller can see. Binds, in order: caller id, workspace id, caller id.
func visibleViewsSQL(tail string) string {
	return "SELECT saved_views.id, saved_views.workspace_id, saved_views.owner_user_id, " +
		"users.display_name AS owner_display_name, saved_views.name, saved_views.description, " +
		"saved_views.icon, saved_views.color, saved_views.visibility, saved_views.state_json, " +
		"saved_views.version, saved_views.created_at, saved_views.updated_at, " +
		"saved_view_favorites.position AS favorite_position " +
		"FROM saved_views JOIN users ON users.id = saved_views.owner_user_id " +
		"LEFT JOIN saved_view_favorites ON saved_view_favorites.view_id = saved_views.id " +
		"AND saved_view_favorites.user_id = $1 " +
		"WHERE saved_views.workspace_id = $2 " +
		"AND (saved_views.visibility = 'workspace' OR saved_views.owner_user_id = $3) " + tail
}

func findView(ctx context.Context, q db.Querier, caller *policy.Actor, workspaceID, viewID id.ID) (SavedViewRecord, error) {
	view, err := scanView(q.QueryRowContext(ctx, visibleViewsSQL("AND saved_views.id = $4"),
		caller.UserID, workspaceID, caller.UserID, viewID).Scan, caller)
	if errors.Is(err, sql.ErrNoRows) {
		return SavedViewRecord{}, tasks.ErrNotFound
	}
	return view, err
}

// scanView reads a row of visibleViewsSQL (view_from_row).
func scanView(scan func(dest ...any) error, caller *policy.Actor) (SavedViewRecord, error) {
	var (
		v                                       SavedViewRecord
		idText, workspaceText, ownerText, shown string
		stateJSON                               string
		createdAt, updatedAt                    int64
	)
	if err := scan(&idText, &workspaceText, &ownerText, &v.Owner.DisplayName, &v.Name, &v.Description, &v.Icon,
		&v.Color, &shown, &stateJSON, &v.Version, &createdAt, &updatedAt, &v.FavoritePosition); err != nil {
		return SavedViewRecord{}, err
	}
	for _, field := range []struct {
		text string
		dst  *id.ID
	}{{ownerText, &v.Owner.UserID}, {idText, &v.ID}, {workspaceText, &v.WorkspaceID}} {
		parsed, err := id.Parse(field.text)
		if err != nil {
			return SavedViewRecord{}, tasks.ErrConflict
		}
		*field.dst = parsed
	}
	switch Visibility(shown) {
	case Personal, Workspace:
		v.Visibility = Visibility(shown)
	default:
		return SavedViewRecord{}, tasks.ErrConflict
	}
	v.State, v.StateError = decodeState(stateJSON)
	v.IsFavorite = v.FavoritePosition != nil
	v.CanEdit = caller.CanEditView(v.Owner.UserID, v.Visibility == Workspace)
	v.CanChangeVisibility = caller.CanChangeViewVisibility(v.Owner.UserID)
	v.CreatedAt, v.UpdatedAt = timestamp.Millis(createdAt), timestamp.Millis(updatedAt)
	return v, nil
}

// decodeState: stored state that no longer parses is reported, not fatal; the client falls back to defaults.
func decodeState(text string) (*taskfilter.ViewState, *string) {
	state, err := taskfilter.ParseViewState(text)
	if err == nil {
		return &state, nil
	}
	message := err.Error()
	var filterError *taskfilter.FilterError
	if errors.As(err, &filterError) && filterError.Path == "" {
		message = filterError.Message
	}
	return nil, &message
}

// encodeState validates a state and writes it as its stored JSON.
func encodeState(state taskfilter.ViewState) (string, error) {
	if err := taskfilter.ValidateViewState(state); err != nil {
		var filterError *taskfilter.FilterError
		if errors.As(err, &filterError) {
			return "", tasks.InvalidFilter(filterError.Path, filterError.Message)
		}
		return "", err
	}
	encoded, err := jsonx.Marshal(state)
	if err != nil {
		return "", tasks.Invalid("state")
	}
	return string(encoded), nil
}

// checkPageKey: all | project:<uuidv7> | preset:(mine|overdue|due_soon|current_week|my_week).
func checkPageKey(pageKey string) error {
	valid := pageKey == "all"
	if kind, value, ok := strings.Cut(pageKey, ":"); ok {
		switch kind {
		case "project":
			_, err := id.Parse(value)
			valid = err == nil
		case "preset":
			_, valid = taskfilter.PresetFilter(value)
		}
	}
	if !valid {
		return tasks.Invalid("page_key")
	}
	return nil
}

func cleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > nameMaxChars {
		return "", tasks.Invalid("name")
	}
	return name, nil
}

func cleanDescription(description string) (string, error) {
	if utf8.RuneCountInString(description) > descriptionMaxChars {
		return "", tasks.Invalid("description")
	}
	return description, nil
}

func cleanIcon(icon *string) (*string, error) {
	if icon == nil {
		return nil, nil
	}
	valid := *icon != "" && len(*icon) <= iconMaxBytes
	for _, b := range []byte(*icon) {
		if !('a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9' || b == '-' || b == '_') {
			valid = false
		}
	}
	if !valid {
		return nil, tasks.Invalid("icon")
	}
	return icon, nil
}

func cleanColor(color *string) (*string, error) {
	if color == nil {
		return nil, nil
	}
	value := *color
	valid := len(value) == 7 && value[0] == '#'
	for i := 1; valid && i < 7; i++ {
		b := value[i]
		valid = '0' <= b && b <= '9' || 'a' <= b && b <= 'f' || 'A' <= b && b <= 'F'
	}
	if !valid {
		return nil, tasks.Invalid("color")
	}
	lower := strings.ToLower(value)
	return &lower, nil
}

func queryIDs(ctx context.Context, q db.Querier, query string, args ...any) ([]id.ID, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []id.ID{}
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		parsed, err := id.Parse(text)
		if err != nil {
			return nil, tasks.ErrConflict
		}
		ids = append(ids, parsed)
	}
	return ids, rows.Err()
}

func sortedIDs(ids []id.ID) []id.ID {
	sorted := slices.Clone(ids)
	slices.SortFunc(sorted, func(a, b id.ID) int { return strings.Compare(a.String(), b.String()) })
	return sorted
}

func hasDuplicate(sorted []id.ID) bool {
	for i := 1; i < len(sorted); i++ {
		if sorted[i] == sorted[i-1] {
			return true
		}
	}
	return false
}
