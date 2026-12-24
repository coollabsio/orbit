// Package workspaces holds workspaces and their trash, members and profiles, custom roles and
// project grants, invitations, ownership transfer, the audit log routes, and the daily retention purge.
package workspaces

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
)

const (
	invitationLifetimeMillis      int64 = 7 * 24 * 60 * 60 * 1000
	workspaceTrashRetentionMillis int64 = 30 * 24 * 60 * 60 * 1000
)

// Workspace is the API record (WorkspaceRecord).
type Workspace struct {
	ID   id.ID                `json:"id"`
	Name string               `json:"name"`
	Role policy.WorkspaceRole `json:"role"`
	// What the caller's role may do in this workspace.
	Permissions []policy.Permission `json:"permissions"`
	// What the caller's custom role grants in single projects, beyond permissions.
	ProjectPermissions []policy.ProjectPermissions `json:"project_permissions"`
	Version            uint64                      `json:"version"`
	DeletedAt          *timestamp.Millis           `json:"deleted_at"`
	// The built-in task properties the workspace hides; left out when none.
	HiddenTaskProperties []TaskProperty `json:"hidden_task_properties,omitempty"`
}

// TaskProperty is a built-in task property a workspace may hide (OptionalTaskProperty), in the enum's order.
type TaskProperty string

const (
	PropertyMilestone TaskProperty = "milestone"
	PropertyCycle     TaskProperty = "cycle"
	PropertyEstimate  TaskProperty = "estimate"
)

var taskPropertyOrder = map[TaskProperty]int{PropertyMilestone: 0, PropertyCycle: 1, PropertyEstimate: 2}

func (p *TaskProperty) UnmarshalText(text []byte) error {
	value := TaskProperty(text)
	if _, ok := taskPropertyOrder[value]; !ok {
		return fmt.Errorf("unknown task property %q", text)
	}
	*p = value
	return nil
}

// sortedProperties sorts by the enum's order and drops duplicates.
func sortedProperties(list []TaskProperty) []TaskProperty {
	sorted := slices.Clone(list)
	slices.SortFunc(sorted, func(a, b TaskProperty) int { return taskPropertyOrder[a] - taskPropertyOrder[b] })
	return slices.Compact(sorted)
}

// parseHiddenTaskProperties is the stored list; an unknown key is skipped.
func parseHiddenTaskProperties(stored string) []TaskProperty {
	var keys []any
	_ = json.Unmarshal([]byte(stored), &keys)
	var hidden []TaskProperty
	for _, key := range keys {
		text, ok := key.(string)
		if _, known := taskPropertyOrder[TaskProperty(text)]; ok && known {
			hidden = append(hidden, TaskProperty(text))
		}
	}
	return sortedProperties(hidden)
}

// The store's errors (WorkspaceError); routes.go maps each to its problem.
var (
	ErrNotFound                   = errors.New("workspace resource was not found")
	ErrForbidden                  = errors.New("workspace action is not permitted")
	ErrTransferRequired           = errors.New("workspace owner must transfer ownership first")
	ErrTransferUnavailable        = errors.New("ownership transfer is not available with billing")
	ErrInvalidInvitation          = errors.New("workspace invitation is invalid or expired")
	ErrEmailMismatch              = errors.New("workspace invitation belongs to another email address")
	ErrRegistrationRequiresSignIn = errors.New("an existing global account must sign in to accept this invitation")
	ErrConflict                   = errors.New("workspace operation conflicts with current state")
	ErrRoleNameTaken              = errors.New("a role with that name exists")
	ErrAgentNameTaken             = errors.New("a service account has that name")
	ErrGuestChannels              = errors.New("the invitation's channels are invalid")
)

// InvalidRoleError is WorkspaceError::InvalidRole: a custom role or its assignment breaks a rule; Detail says which.
type InvalidRoleError struct{ Detail string }

func (e *InvalidRoleError) Error() string { return e.Detail }

func invalidRole(detail string) error { return &InvalidRoleError{Detail: detail} }

// VersionConflictError is a stale expected version.
type VersionConflictError struct{ Current uint64 }

func (e *VersionConflictError) Error() string {
	return fmt.Sprintf("stale version; current version is %d", e.Current)
}

// OwnedWorkspaceLimitError: the account already owns as many workspaces as the instance allows.
type OwnedWorkspaceLimitError struct{ Limit uint32 }

func (e *OwnedWorkspaceLimitError) Error() string {
	return fmt.Sprintf("the account already owns %d workspaces, the most the instance allows", e.Limit)
}

// membershipDenied is From<MembershipDenied> for WorkspaceError.
func membershipDenied(err error) error {
	if errors.Is(err, policy.TransferRequired) {
		return ErrTransferRequired
	}
	return ErrForbidden
}

// Store is the workspace repository.
type Store struct {
	db *db.Database
	// billing: this server runs Orbit Cloud billing (repositories::billing::enabled).
	billing bool
}

func NewStore(database *db.Database, billing bool) *Store {
	return &Store{db: database, billing: billing}
}

// requireActor is the acting member, or ErrNotFound for outsiders, guests and trashed workspaces.
func requireActor(ctx context.Context, q db.Querier, workspaceID, actorID id.ID) (*policy.Actor, error) {
	actor, err := access.Actor(ctx, q, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	if actor == nil {
		return nil, ErrNotFound
	}
	return actor, nil
}

// requireChatActor is requireActor with guests too: for the people directory, which filters for them.
func requireChatActor(ctx context.Context, q db.Querier, workspaceID, actorID id.ID) (*policy.Actor, error) {
	actor, err := access.ChatActor(ctx, q, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	if actor == nil {
		return nil, ErrNotFound
	}
	return actor, nil
}

func record(ctx context.Context, tx *sql.Tx, workspaceID id.ID, actorID *id.ID, action string, outcome audit.Outcome,
	resourceType string, resourceID *id.ID, requestID string, metadata any, now timestamp.Millis) error {
	return audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: actorID, Action: action, Outcome: outcome,
		ResourceType: resourceType, ResourceID: resourceID, RequestID: requestID, Metadata: metadata, Now: now})
}

// denied records a failed attempt and commits it: the caller then returns its error.
func denied(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, action, resourceType string, resourceID *id.ID,
	requestID, reason string, now timestamp.Millis) error {
	if err := record(ctx, tx, workspaceID, &actorID, action, audit.Failure, resourceType, resourceID, requestID,
		map[string]any{"reason": reason}, now); err != nil {
		return err
	}
	return tx.Commit()
}

func empty() map[string]any { return map[string]any{} }

func databaseNow(ctx context.Context, database *db.Database) (timestamp.Millis, error) {
	query := "SELECT CAST(strftime('%s', 'now') AS INTEGER) * 1000 + CAST(substr(strftime('%f', 'now'), 4, 3) AS INTEGER)"
	if database.Backend() == db.Postgres {
		query = "SELECT (EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT"
	}
	var millis int64
	err := database.Pool().QueryRowContext(ctx, query).Scan(&millis)
	return timestamp.Millis(millis), err
}

func tokenHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func version(value int64) (uint64, error) {
	if value < 0 {
		return 0, ErrConflict
	}
	return uint64(value), nil
}

func parseRole(value string) (policy.WorkspaceRole, error) {
	role, ok := policy.ParseWorkspaceRole(value)
	if !ok {
		return "", ErrConflict
	}
	return role, nil
}

// ---- workspaces --------------------------------------------------------------------------------------------

const workspaceColumns = "workspaces.id, workspaces.name, workspaces.version, workspaces.deleted_at, " +
	"workspaces.hidden_task_properties, memberships.role, "

func scanWorkspace(scan func(...any) error) (Workspace, error) {
	var w Workspace
	var versionValue int64
	var hidden, role string
	var rolePermissions *string
	if err := scan(&w.ID, &w.Name, &versionValue, &w.DeletedAt, &hidden, &role, &rolePermissions); err != nil {
		return Workspace{}, err
	}
	parsed, err := parseRole(role)
	if err != nil {
		return Workspace{}, err
	}
	if w.Version, err = version(versionValue); err != nil {
		return Workspace{}, err
	}
	w.Role = parsed
	w.Permissions = policy.PermissionsWith(parsed, access.ParsePermissions(rolePermissions))
	w.ProjectPermissions = []policy.ProjectPermissions{}
	w.HiddenTaskProperties = parseHiddenTaskProperties(hidden)
	return w, nil
}

func (s *Store) queryWorkspaces(ctx context.Context, query string, args ...any) ([]Workspace, error) {
	rows, err := s.db.Pool().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Workspace{}
	for rows.Next() {
		w, err := scanWorkspace(rows.Scan)
		if err != nil {
			return nil, err
		}
		list = append(list, w)
	}
	return list, rows.Err()
}

// List is the user's live workspaces.
func (s *Store) List(ctx context.Context, userID id.ID) ([]Workspace, error) {
	list, err := s.queryWorkspaces(ctx, "SELECT "+workspaceColumns+"workspace_roles.permissions AS role_permissions "+
		"FROM workspaces JOIN memberships ON memberships.workspace_id = workspaces.id "+
		"LEFT JOIN workspace_roles ON workspace_roles.id = memberships.custom_role_id "+
		"WHERE memberships.user_id = $1 AND workspaces.deleted_at IS NULL ORDER BY workspaces.id", userID)
	if err != nil {
		return nil, err
	}
	return list, s.addProjectPermissions(ctx, userID, list)
}

// addProjectPermissions fills in what the user's custom role grants in single projects (trashed ones too, so a
// project's manager can restore it). Permissions come in the order of their names, as the SQL sorts them.
func (s *Store) addProjectPermissions(ctx context.Context, userID id.ID, list []Workspace) error {
	if !slices.ContainsFunc(list, func(w Workspace) bool { return w.Role == policy.Member }) {
		return nil
	}
	rows, err := s.db.Pool().QueryContext(ctx,
		"SELECT memberships.workspace_id, grants.project_id, grants.permission "+
			"FROM memberships JOIN workspace_role_projects grants ON grants.role_id = memberships.custom_role_id "+
			"WHERE memberships.user_id = $1 AND memberships.role = 'member' "+
			"UNION SELECT projects.workspace_id, direct.project_id, direct.permission "+
			"FROM member_project_grants direct JOIN projects ON projects.id = direct.project_id "+
			"JOIN memberships ON memberships.workspace_id = projects.workspace_id AND memberships.user_id = direct.user_id "+
			"AND memberships.role = 'member' WHERE direct.user_id = $2 "+
			"ORDER BY 2, 3", userID, userID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var workspaceText, projectText, permissionText string
		if err := rows.Scan(&workspaceText, &projectText, &permissionText); err != nil {
			return err
		}
		workspaceID, err1 := id.Parse(workspaceText)
		projectID, err2 := id.Parse(projectText)
		permission, ok := policy.ParsePermission(permissionText)
		if err1 != nil || err2 != nil || !ok {
			continue
		}
		index := slices.IndexFunc(list, func(w Workspace) bool { return w.ID == workspaceID })
		if index < 0 {
			continue
		}
		held := &list[index].ProjectPermissions
		if at := slices.IndexFunc(*held, func(p policy.ProjectPermissions) bool { return p.ProjectID == projectID }); at >= 0 {
			(*held)[at].Permissions = append((*held)[at].Permissions, permission)
		} else {
			*held = append(*held, policy.ProjectPermissions{ProjectID: projectID, Permissions: []policy.Permission{permission}})
		}
	}
	return rows.Err()
}

// Trash is the workspaces the user owns in the trash that can still be restored.
func (s *Store) Trash(ctx context.Context, userID id.ID) ([]Workspace, error) {
	now, err := databaseNow(ctx, s.db)
	if err != nil {
		return nil, err
	}
	return s.queryWorkspaces(ctx, "SELECT "+workspaceColumns+"NULL AS role_permissions "+
		"FROM workspaces JOIN memberships ON memberships.workspace_id = workspaces.id "+
		"WHERE memberships.user_id = $1 AND memberships.role = 'owner' AND workspaces.deleted_at IS NOT NULL "+
		"AND workspaces.deleted_at > $2 ORDER BY workspaces.id DESC", userID, now.Int64()-workspaceTrashRetentionMillis)
}

// Get is a live workspace of the user.
func (s *Store) Get(ctx context.Context, workspaceID, actorID id.ID) (Workspace, error) {
	w, err := scanWorkspace(s.db.Pool().QueryRowContext(ctx, "SELECT "+workspaceColumns+
		"workspace_roles.permissions AS role_permissions "+
		"FROM workspaces JOIN memberships ON memberships.workspace_id = workspaces.id "+
		"LEFT JOIN workspace_roles ON workspace_roles.id = memberships.custom_role_id "+
		"WHERE workspaces.id = $1 AND memberships.user_id = $2 AND workspaces.deleted_at IS NULL",
		workspaceID, actorID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Workspace{}, ErrNotFound
	}
	if err != nil {
		return Workspace{}, err
	}
	list := []Workspace{w}
	if err := s.addProjectPermissions(ctx, actorID, list); err != nil {
		return Workspace{}, err
	}
	return list[0], nil
}

// defaultStatuses is DEFAULT_STATUSES: name, color, category.
var defaultStatuses = [...][3]string{
	{"Backlog", "#8b8f98", "unstarted"},
	{"Todo", "#8b8f98", "unstarted"},
	{"In Progress", "#f2c94c", "started"},
	{"Done", "#4cb782", "completed"},
	{"Cancelled", "#8b8f98", "cancelled"},
	{"Duplicate", "#8b8f98", "duplicate"},
}

// Create makes a workspace with its owner, the default project and workflow (WorkspaceDefaults) and the default
// teamspace.
func (s *Store) Create(ctx context.Context, actorID id.ID, name, requestID string, now timestamp.Millis) (Workspace, error) {
	// WorkspaceDefaults::new makes its ids in this order.
	workspaceID, ownerID, projectID := id.New(), id.New(), id.New()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Workspace{}, err
	}
	defer tx.Rollback()
	if err := ensureMayOwnAnother(ctx, tx, actorID); err != nil {
		return Workspace{}, err
	}
	// The trial is the creator's: a workspace copies the account's trial start, so a new workspace never starts a
	// new trial. The root user's first workspace is exempt from billing.
	trialStartedAt, err := accountTrialStart(ctx, tx, actorID)
	if err != nil {
		return Workspace{}, err
	}
	trial := now.Int64()
	if trialStartedAt != nil {
		trial = *trialStartedAt
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO workspaces (id, name, version, owner_membership_id, created_at, updated_at, "+
		"billing_exempt, trial_started_at) VALUES ($1, $2, 0, $3, $4, $5, CASE WHEN EXISTS (SELECT 1 FROM "+
		"installation_state WHERE id = 1 AND root_user_id = $6) AND NOT EXISTS (SELECT 1 FROM "+
		"workspaces WHERE billing_exempt = 1) THEN 1 ELSE 0 END, $7)",
		workspaceID, name, ownerID, now, now, actorID, trial); err != nil {
		return Workspace{}, err
	}
	// The first workspace that is not billing-exempt starts the account's trial.
	if _, err := tx.ExecContext(ctx, "UPDATE users SET trial_started_at = $1 WHERE id = $2 AND trial_started_at IS NULL "+
		"AND NOT EXISTS (SELECT 1 FROM workspaces WHERE id = $3 AND billing_exempt = 1)", trial, actorID, workspaceID); err != nil {
		return Workspace{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, 'owner', 0, $4, $5)", ownerID, workspaceID, actorID, now, now); err != nil {
		return Workspace{}, err
	}
	if err := joinPublicChannels(ctx, tx, workspaceID, actorID, now); err != nil {
		return Workspace{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO projects (id, workspace_id, name, project_key, color, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, $8)", projectID, workspaceID, "General", "GEN", "#5e6ad2", int64(0), now, now); err != nil {
		return Workspace{}, err
	}
	for position, status := range defaultStatuses {
		if _, err := tx.ExecContext(ctx, "INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, "+
			"category, position, version, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)",
			id.New(), workspaceID, projectID, status[0], "", status[1], status[2], int64(position), int64(0), now, now); err != nil {
			return Workspace{}, err
		}
	}
	if err := teamspaces.InsertDefault(ctx, tx, workspaceID, actorID, now); err != nil {
		return Workspace{}, err
	}
	if err := record(ctx, tx, workspaceID, &actorID, "workspace.created", audit.Success, "workspace", &workspaceID,
		requestID, empty(), now); err != nil {
		return Workspace{}, err
	}
	if err := tx.Commit(); err != nil {
		return Workspace{}, err
	}
	return Workspace{ID: workspaceID, Name: name, Role: policy.Owner, Permissions: policy.Permissions(policy.Owner),
		ProjectPermissions: []policy.ProjectPermissions{}, Version: 0}, nil
}

// Rename renames a workspace. A member without workspace.update is audited and refused.
func (s *Store) Rename(ctx context.Context, workspaceID, actorID id.ID, name string, expectedVersion uint64,
	requestID string, now timestamp.Millis) (Workspace, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Workspace{}, err
	}
	defer tx.Rollback()
	actor, err := requireActor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return Workspace{}, err
	}
	if !actor.Can(policy.WorkspaceUpdate) {
		if err := denied(ctx, tx, workspaceID, actorID, "workspace.update_denied", "workspace", &workspaceID, requestID,
			"role_forbidden", now); err != nil {
			return Workspace{}, err
		}
		return Workspace{}, ErrForbidden
	}
	var currentVersion int64
	var hidden string
	if err := tx.QueryRowContext(ctx, "SELECT version, hidden_task_properties FROM workspaces WHERE id = $1 AND deleted_at IS NULL",
		workspaceID).Scan(&currentVersion, &hidden); err != nil {
		return Workspace{}, err
	}
	current, err := version(currentVersion)
	if err != nil {
		return Workspace{}, err
	}
	if current != expectedVersion {
		return Workspace{}, &VersionConflictError{Current: current}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workspaces SET name = $1, version = version + 1, updated_at = $2 "+
		"WHERE id = $3 AND deleted_at IS NULL AND version = $4", name, now, workspaceID, int64(expectedVersion)); err != nil {
		return Workspace{}, err
	}
	if err := record(ctx, tx, workspaceID, &actorID, "workspace.updated", audit.Success, "workspace", &workspaceID,
		requestID, empty(), now); err != nil {
		return Workspace{}, err
	}
	if err := tx.Commit(); err != nil {
		return Workspace{}, err
	}
	return Workspace{ID: workspaceID, Name: name, Role: actor.Role, Permissions: actor.Permissions(),
		ProjectPermissions: actor.ProjectPermissions(), Version: current + 1,
		HiddenTaskProperties: parseHiddenTaskProperties(hidden)}, nil
}

// SetHiddenTaskProperties replaces the built-in task properties the workspace hides. Owners and admins may.
func (s *Store) SetHiddenTaskProperties(ctx context.Context, workspaceID, actorID id.ID, hidden []TaskProperty,
	requestID string, now timestamp.Millis) (Workspace, error) {
	hidden = sortedProperties(hidden)
	if hidden == nil {
		hidden = []TaskProperty{}
	}
	if err := s.inWorkspaceTx(ctx, workspaceID, func(tx *sql.Tx) error {
		actor, err := requireActor(ctx, tx, workspaceID, actorID)
		if err != nil {
			return err
		}
		if !actor.Can(policy.WorkspaceUpdate) {
			return ErrForbidden
		}
		stored, err := jsonx.Marshal(hidden)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE workspaces SET hidden_task_properties = $1, updated_at = $2 "+
			"WHERE id = $3 AND deleted_at IS NULL", string(stored), now, workspaceID); err != nil {
			return err
		}
		return record(ctx, tx, workspaceID, &actorID, "workspace.task_properties_updated", audit.Success, "workspace",
			&workspaceID, requestID, map[string]any{"hidden": hidden}, now)
	}); err != nil {
		return Workspace{}, err
	}
	return s.Get(ctx, workspaceID, actorID)
}

func (s *Store) inWorkspaceTx(ctx context.Context, workspaceID id.ID, run func(tx *sql.Tx) error) error {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// SetDeleted moves a workspace to the trash or restores it. Only the owner may.
func (s *Store) SetDeleted(ctx context.Context, workspaceID, actorID id.ID, deleted bool, expectedVersion uint64,
	requestID string, now timestamp.Millis) error {
	err := s.setDeleted(ctx, workspaceID, actorID, deleted, expectedVersion, requestID, now)
	// Open co-editing sockets re-check their access right away.
	hooks.RevalidateDocs(&workspaceID)
	return err
}

func (s *Store) setDeleted(ctx context.Context, workspaceID, actorID id.ID, deleted bool, expectedVersion uint64,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	actor, err := access.ActorIn(ctx, tx, workspaceID, actorID, !deleted)
	if err != nil {
		return err
	}
	if actor == nil {
		return ErrNotFound
	}
	if !actor.Can(policy.WorkspaceDelete) {
		action := "workspace.restore_denied"
		if deleted {
			action = "workspace.delete_denied"
		}
		if err := denied(ctx, tx, workspaceID, actorID, action, "workspace", &workspaceID, requestID, "owner_required",
			now); err != nil {
			return err
		}
		return ErrForbidden
	}
	var currentVersion int64
	if err := tx.QueryRowContext(ctx, "SELECT version FROM workspaces WHERE id = $1", workspaceID).Scan(&currentVersion); err != nil {
		return err
	}
	current, err := version(currentVersion)
	if err != nil {
		return err
	}
	if current != expectedVersion {
		return &VersionConflictError{Current: current}
	}
	if !deleted {
		var deletedAt int64
		if err := tx.QueryRowContext(ctx, "SELECT deleted_at FROM workspaces WHERE id = $1 AND deleted_at IS NOT NULL",
			workspaceID).Scan(&deletedAt); err != nil {
			return err
		}
		if deletedAt <= now.Int64()-workspaceTrashRetentionMillis {
			return ErrNotFound
		}
		var ownerText string
		if err := tx.QueryRowContext(ctx, "SELECT user_id FROM memberships WHERE workspace_id = $1 AND role = 'owner'",
			workspaceID).Scan(&ownerText); err != nil {
			return err
		}
		ownerID, err := id.Parse(ownerText)
		if err != nil {
			return ErrConflict
		}
		if err := ensureMayOwnAnother(ctx, tx, ownerID); err != nil {
			return err
		}
	}
	var result sql.Result
	if deleted {
		result, err = tx.ExecContext(ctx, "UPDATE workspaces SET deleted_at = $1, version = version + 1, updated_at = $2 "+
			"WHERE id = $3 AND deleted_at IS NULL AND version = $4", now, now, workspaceID, int64(expectedVersion))
	} else {
		result, err = tx.ExecContext(ctx, "UPDATE workspaces SET deleted_at = NULL, version = version + 1, updated_at = $1 "+
			"WHERE id = $2 AND deleted_at IS NOT NULL AND version = $3", now, workspaceID, int64(expectedVersion))
	}
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return err
	} else if changed == 0 {
		return ErrNotFound
	}
	// Restoring does not resume billing: the owner subscribes again.
	if deleted {
		if err := hooks.CancelSubscriptionOnDelete(ctx, tx, workspaceID, now); err != nil {
			return err
		}
	}
	action := "workspace.restored"
	if deleted {
		action = "workspace.deleted"
	}
	if err := record(ctx, tx, workspaceID, &actorID, action, audit.Success, "workspace", &workspaceID, requestID,
		empty(), now); err != nil {
		return err
	}
	return tx.Commit()
}

// ensureMayOwnAnother refuses to make userID the owner of one more workspace when they already own (outside the
// trash) as many as instance_settings.max_owned_workspaces allows. Instance admins are not limited.
func ensureMayOwnAnother(ctx context.Context, tx *sql.Tx, userID id.ID) error {
	var limit, admin, owned int64
	if err := tx.QueryRowContext(ctx, "SELECT max_owned_workspaces, "+
		"(SELECT COUNT(*) FROM users WHERE id = $1 AND installation_admin = 1 AND suspended_at IS NULL) AS admin, "+
		"(SELECT COUNT(*) FROM memberships JOIN workspaces ON workspaces.id = memberships.workspace_id "+
		"WHERE memberships.user_id = $1 AND memberships.role = 'owner' AND workspaces.deleted_at IS NULL) AS owned "+
		"FROM instance_settings WHERE id = 1", userID).Scan(&limit, &admin, &owned); err != nil {
		return err
	}
	if limit > 0 && admin == 0 && owned >= limit {
		return &OwnedWorkspaceLimitError{Limit: uint32(min(limit, int64(^uint32(0))))}
	}
	return nil
}

// accountTrialStart is when the account's trial started: its own, else the trial of its mailbox by an account
// that no longer uses it (repositories::billing::account_trial_start). nil when the mailbox has had no trial.
func accountTrialStart(ctx context.Context, tx *sql.Tx, userID id.ID) (*int64, error) {
	var email string
	var started *int64
	err := tx.QueryRowContext(ctx, "SELECT email, trial_started_at FROM users WHERE id = $1", userID).Scan(&email, &started)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil || started != nil {
		return started, err
	}
	err = tx.QueryRowContext(ctx, "SELECT trial_started_at FROM used_trials WHERE email_key = $1", trialEmailKey(email)).Scan(&started)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return started, err
}

// joinPublicChannels puts a new workspace member into every live public channel, with everything read
// (chat::join_public_channels). Guests join none.
func joinPublicChannels(ctx context.Context, tx *sql.Tx, workspaceID, userID id.ID, now timestamp.Millis) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO chat_members (conversation_id, user_id, workspace_id, notify, "+
		"last_read_message_id, read_count, joined_at) "+
		"SELECT c.id, $1, c.workspace_id, 'mentions', "+
		"(SELECT id FROM chat_messages WHERE conversation_id = c.id ORDER BY id DESC LIMIT 1), "+
		"c.message_count, $2 "+
		"FROM chat_conversations c "+
		"WHERE c.workspace_id = $3 AND c.kind = 'public' AND c.archived_at IS NULL "+
		"AND EXISTS (SELECT 1 FROM memberships WHERE memberships.workspace_id = c.workspace_id "+
		"AND memberships.user_id = $1 AND memberships.role <> 'guest') "+
		"ON CONFLICT (conversation_id, user_id) DO NOTHING", userID, now, workspaceID)
	return err
}
