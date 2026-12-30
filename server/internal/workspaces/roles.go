package workspaces

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// Custom workspace roles : a named list of extra permissions that an ordinary member holds
// on top of the member role. Only members with roles.manage manage them, and a role never carries a permission
// that IsGrantable refuses.

const (
	maxRolesPerWorkspace = 50
	maxRoleNameChars     = 40
	maxProjectGrants     = 200
)

// ProjectGrant is the project-scoped permissions that a role holds in one project (schema RoleProjectGrant).
type ProjectGrant struct {
	ProjectID id.ID `json:"project_id"`
	// Only project-scoped permissions.
	Permissions []policy.Permission `json:"permissions"`
	// The project's name; ignored in requests.
	ProjectName string `json:"project_name"`
}

// UnmarshalJSON reads a grant of a request strictly: project_id and permissions are required, project_name
// may be absent, and unknown fields are ignored.
func (g *ProjectGrant) UnmarshalJSON(data []byte) error {
	var raw struct {
		ProjectID   *id.ID               `json:"project_id"`
		Permissions *[]policy.Permission `json:"permissions"`
		ProjectName *string              `json:"project_name"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.ProjectID == nil || raw.Permissions == nil || *raw.Permissions == nil {
		return errors.New("a project grant needs project_id and permissions")
	}
	g.ProjectID, g.Permissions, g.ProjectName = *raw.ProjectID, *raw.Permissions, ""
	if raw.ProjectName != nil {
		g.ProjectName = *raw.ProjectName
	}
	return nil
}

// Role is the API record (WorkspaceRoleRecord).
type Role struct {
	ID          id.ID               `json:"id"`
	Name        string              `json:"name"`
	Permissions []policy.Permission `json:"permissions"`
	// What the role grants in single projects, beyond its workspace-wide permissions.
	ProjectGrants []ProjectGrant `json:"project_grants"`
	// How many members hold the role.
	MemberCount uint64           `json:"member_count"`
	Version     uint64           `json:"version"`
	CreatedAt   timestamp.Millis `json:"created_at"`
	UpdatedAt   timestamp.Millis `json:"updated_at"`
}

// MemberProjectGrant is a project permission that one member holds in one project, apart from any role.
type MemberProjectGrant struct {
	ProjectID   id.ID               `json:"project_id"`
	ProjectName string              `json:"project_name"`
	UserID      id.ID               `json:"user_id"`
	DisplayName string              `json:"display_name"`
	Permissions []policy.Permission `json:"permissions"`
}

const selectRole = "SELECT workspace_roles.id, workspace_roles.name, workspace_roles.permissions, " +
	"workspace_roles.version, workspace_roles.created_at, workspace_roles.updated_at, " +
	"CAST((SELECT COUNT(*) FROM memberships WHERE memberships.custom_role_id = workspace_roles.id " +
	"AND memberships.role = 'member') AS BIGINT) AS member_count " +
	"FROM workspace_roles WHERE workspace_roles.workspace_id = $1"

type roleGrant struct {
	projectID  id.ID
	permission policy.Permission
}

// roleRow is a row of selectRole.
type roleRow struct {
	id, name             string
	permissions          *string
	version, members     int64
	createdAt, updatedAt timestamp.Millis
}

func scanRoleRow(scan func(...any) error) (roleRow, error) {
	var r roleRow
	err := scan(&r.id, &r.name, &r.permissions, &r.version, &r.createdAt, &r.updatedAt, &r.members)
	return r, err
}

// record is the API record with the role's project grants from grants (role_from_row).
func (r roleRow) record(grants map[string][]ProjectGrant) (Role, error) {
	parsed, err := id.Parse(r.id)
	if err != nil {
		return Role{}, ErrConflict
	}
	role := Role{ID: parsed, Name: r.name, Permissions: access.ParsePermissions(r.permissions).ToSlice(),
		ProjectGrants: grants[r.id], MemberCount: uint64(max(r.members, 0)), CreatedAt: r.createdAt,
		UpdatedAt: r.updatedAt}
	if role.ProjectGrants == nil {
		role.ProjectGrants = []ProjectGrant{}
	}
	role.Version, err = version(r.version)
	return role, err
}

func cleanRoleName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > maxRoleNameChars || strings.ContainsFunc(name, unicode.IsControl) {
		return "", invalidRole("A role name has 1 to 40 characters.")
	}
	switch strings.ToLower(name) {
	case "owner", "admin", "member", "guest":
		return "", invalidRole("Owner, Admin, Member and Guest are built-in roles.")
	}
	return name, nil
}

// cleanPermissions is the permissions as stored: validated, without duplicates, in display order.
func cleanPermissions(permissions []policy.Permission) (string, error) {
	for _, permission := range permissions {
		if !permission.IsGrantable() {
			return "", invalidRole("A custom role cannot carry that permission.")
		}
	}
	stored, err := jsonx.Marshal(policy.PermissionSetOf(permissions...).ToSlice())
	return string(stored), err
}

func storedNames(stored string) any {
	var names any
	if json.Unmarshal([]byte(stored), &names) != nil {
		return nil
	}
	return names
}

// Roles is every custom role of the workspace, for any member: the members list names them.
func (s *Store) Roles(ctx context.Context, workspaceID, actorID id.ID) ([]Role, error) {
	if _, err := requireActor(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return nil, err
	}
	rows, err := s.db.Pool().QueryContext(ctx, selectRole+" ORDER BY lower(workspace_roles.name), workspace_roles.id", workspaceID)
	if err != nil {
		return nil, err
	}
	var raw []roleRow
	for rows.Next() {
		row, err := scanRoleRow(rows.Scan)
		if err != nil {
			rows.Close()
			return nil, err
		}
		raw = append(raw, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	grants, err := loadGrants(ctx, s.db.Pool(), workspaceID)
	if err != nil {
		return nil, err
	}
	roles := []Role{}
	for _, row := range raw {
		role, err := row.record(grants)
		if err != nil {
			return nil, err
		}
		roles = append(roles, role)
	}
	return roles, nil
}

// ProjectGrants is the project permissions that members hold directly, for the Roles page.
func (s *Store) ProjectGrants(ctx context.Context, workspaceID, actorID id.ID) ([]MemberProjectGrant, error) {
	actor, err := requireActor(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	if !actor.Can(policy.RolesManage) {
		return nil, ErrForbidden
	}
	rows, err := s.db.Pool().QueryContext(ctx,
		"SELECT g.project_id, projects.name, g.user_id, users.display_name, g.permission "+
			"FROM member_project_grants g JOIN projects ON projects.id = g.project_id "+
			"JOIN users ON users.id = g.user_id "+
			"JOIN memberships ON memberships.workspace_id = projects.workspace_id AND memberships.user_id = g.user_id "+
			"WHERE projects.workspace_id = $1 AND projects.deleted_at IS NULL "+
			"ORDER BY lower(projects.name), g.project_id, lower(users.display_name), g.user_id", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	grants := []MemberProjectGrant{}
	for rows.Next() {
		var projectText, projectName, userText, displayName, permissionText string
		if err := rows.Scan(&projectText, &projectName, &userText, &displayName, &permissionText); err != nil {
			return nil, err
		}
		projectID, err1 := id.Parse(projectText)
		userID, err2 := id.Parse(userText)
		if err1 != nil || err2 != nil {
			return nil, ErrConflict
		}
		permission, ok := policy.ParsePermission(permissionText)
		if !ok {
			continue
		}
		at := slices.IndexFunc(grants, func(g MemberProjectGrant) bool { return g.ProjectID == projectID && g.UserID == userID })
		if at >= 0 {
			grants[at].Permissions = append(grants[at].Permissions, permission)
		} else {
			grants = append(grants, MemberProjectGrant{ProjectID: projectID, ProjectName: projectName, UserID: userID,
				DisplayName: displayName, Permissions: []policy.Permission{permission}})
		}
	}
	return grants, rows.Err()
}

// mayManageRoles reports whether the acting member manages roles. If not, the denial is audited; the caller
// commits it and answers ErrForbidden.
func mayManageRoles(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, requestID string, now timestamp.Millis) error {
	actor, err := requireActor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	if actor.Can(policy.RolesManage) {
		return nil
	}
	if err := record(ctx, tx, workspaceID, &actorID, "role.manage_denied", audit.Failure, "workspace_role", nil,
		requestID, map[string]any{"reason": "role_forbidden"}, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return ErrForbidden
}

// SetProjectGrant sets the direct project permissions of userID in projectID (replacing what they held there).
// The member must hold the member role: owners and admins hold everything, and guests nothing.
func (s *Store) SetProjectGrant(ctx context.Context, workspaceID, actorID, projectID, userID id.ID,
	permissions []policy.Permission, requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := mayManageRoles(ctx, tx, workspaceID, actorID, requestID, now); err != nil {
		return err
	}
	rows, err := cleanProjectGrants(ctx, tx, workspaceID, []ProjectGrant{{ProjectID: projectID, Permissions: permissions}})
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return invalidRole("Pick at least one permission.")
	}
	var member int64
	if err := tx.QueryRowContext(ctx, "SELECT CAST(COUNT(*) AS BIGINT) FROM memberships WHERE workspace_id = $1 "+
		"AND user_id = $2 AND role = 'member'", workspaceID, userID).Scan(&member); err != nil {
		return err
	}
	if member == 0 {
		return invalidRole("Only an ordinary member can hold a project permission.")
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM member_project_grants WHERE project_id = $1 AND user_id = $2",
		projectID, userID); err != nil {
		return err
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		if _, err := tx.ExecContext(ctx, "INSERT INTO member_project_grants (project_id, user_id, permission) VALUES ($1, $2, $3)",
			projectID, userID, string(row.permission)); err != nil {
			return err
		}
		names = append(names, string(row.permission))
	}
	if err := record(ctx, tx, workspaceID, &actorID, "project_grant.set", audit.Success, "project", &projectID,
		requestID, map[string]any{"user_id": userID.String(), "permissions": names}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// RevokeProjectGrant takes every direct project permission of userID in projectID away.
func (s *Store) RevokeProjectGrant(ctx context.Context, workspaceID, actorID, projectID, userID id.ID, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := mayManageRoles(ctx, tx, workspaceID, actorID, requestID, now); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM member_project_grants WHERE project_id = $1 AND user_id = $2 "+
		"AND EXISTS (SELECT 1 FROM projects WHERE id = $1 AND workspace_id = $3)", projectID, userID, workspaceID)
	if err != nil {
		return err
	}
	if removed, err := result.RowsAffected(); err != nil {
		return err
	} else if removed == 0 {
		return ErrNotFound
	}
	if err := record(ctx, tx, workspaceID, &actorID, "project_grant.revoked", audit.Success, "project", &projectID,
		requestID, map[string]any{"user_id": userID.String()}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateRole adds a custom role.
func (s *Store) CreateRole(ctx context.Context, workspaceID, actorID id.ID, name string, permissions []policy.Permission,
	projectGrants []ProjectGrant, requestID string, now timestamp.Millis) (Role, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Role{}, err
	}
	defer tx.Rollback()
	if err := mayManageRoles(ctx, tx, workspaceID, actorID, requestID, now); err != nil {
		return Role{}, err
	}
	name, err = cleanRoleName(name)
	if err != nil {
		return Role{}, err
	}
	stored, err := cleanPermissions(permissions)
	if err != nil {
		return Role{}, err
	}
	rows, err := cleanProjectGrants(ctx, tx, workspaceID, projectGrants)
	if err != nil {
		return Role{}, err
	}
	var count int64
	if err := tx.QueryRowContext(ctx, "SELECT CAST(COUNT(*) AS BIGINT) FROM workspace_roles WHERE workspace_id = $1",
		workspaceID).Scan(&count); err != nil {
		return Role{}, err
	}
	if count >= maxRolesPerWorkspace {
		return Role{}, invalidRole("A workspace has at most 50 custom roles.")
	}
	if err := ensureRoleNameFree(ctx, tx, workspaceID, name, nil); err != nil {
		return Role{}, err
	}
	roleID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_roles (id, workspace_id, name, permissions, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, 0, $5, $5)", roleID, workspaceID, name, stored, now); err != nil {
		return Role{}, err
	}
	if err := storeProjectGrants(ctx, tx, roleID, rows); err != nil {
		return Role{}, err
	}
	if err := record(ctx, tx, workspaceID, &actorID, "role.created", audit.Success, "workspace_role", &roleID,
		requestID, map[string]any{"name": name, "permissions": storedNames(stored), "project_grants": len(rows)}, now); err != nil {
		return Role{}, err
	}
	role, err := loadRole(ctx, tx, workspaceID, roleID)
	if err != nil {
		return Role{}, err
	}
	return role, tx.Commit()
}

// RoleChanges of an update; nil fields stay.
type RoleChanges struct {
	Name          *string
	Permissions   *[]policy.Permission
	ProjectGrants *[]ProjectGrant
}

// UpdateRole renames a role, replaces its permissions or its project grants.
func (s *Store) UpdateRole(ctx context.Context, workspaceID, actorID, roleID id.ID, changes RoleChanges,
	expectedVersion uint64, requestID string, now timestamp.Millis) (Role, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Role{}, err
	}
	defer tx.Rollback()
	if err := mayManageRoles(ctx, tx, workspaceID, actorID, requestID, now); err != nil {
		return Role{}, err
	}
	current, err := loadRole(ctx, tx, workspaceID, roleID)
	if err != nil {
		return Role{}, err
	}
	if current.Version != expectedVersion {
		return Role{}, &VersionConflictError{Current: current.Version}
	}
	name := current.Name
	if changes.Name != nil {
		if name, err = cleanRoleName(*changes.Name); err != nil {
			return Role{}, err
		}
	}
	permissions := current.Permissions
	if changes.Permissions != nil {
		permissions = *changes.Permissions
	}
	stored, err := cleanPermissions(permissions)
	if err != nil {
		return Role{}, err
	}
	if err := ensureRoleNameFree(ctx, tx, workspaceID, name, &roleID); err != nil {
		return Role{}, err
	}
	var rows []roleGrant
	if changes.ProjectGrants != nil {
		if rows, err = cleanProjectGrants(ctx, tx, workspaceID, *changes.ProjectGrants); err != nil {
			return Role{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workspace_roles SET name = $1, permissions = $2, version = version + 1, updated_at = $3 "+
		"WHERE id = $4 AND workspace_id = $5", name, stored, now, roleID, workspaceID); err != nil {
		return Role{}, err
	}
	if changes.ProjectGrants != nil {
		if err := storeProjectGrants(ctx, tx, roleID, rows); err != nil {
			return Role{}, err
		}
	}
	if err := record(ctx, tx, workspaceID, &actorID, "role.updated", audit.Success, "workspace_role", &roleID,
		requestID, map[string]any{"name": name, "permissions": storedNames(stored)}, now); err != nil {
		return Role{}, err
	}
	role, err := loadRole(ctx, tx, workspaceID, roleID)
	if err != nil {
		return Role{}, err
	}
	return role, tx.Commit()
}

// DeleteRole deletes a role; its members become ordinary members.
func (s *Store) DeleteRole(ctx context.Context, workspaceID, actorID, roleID id.ID, requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := mayManageRoles(ctx, tx, workspaceID, actorID, requestID, now); err != nil {
		return err
	}
	role, err := loadRole(ctx, tx, workspaceID, roleID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_roles WHERE id = $1 AND workspace_id = $2", roleID, workspaceID); err != nil {
		return err
	}
	if err := record(ctx, tx, workspaceID, &actorID, "role.deleted", audit.Success, "workspace_role", &roleID,
		requestID, map[string]any{"name": role.Name, "members": role.MemberCount}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SetMemberCustomRole gives an ordinary member (not an agent) a custom role, or takes it away (roleID nil).
func (s *Store) SetMemberCustomRole(ctx context.Context, workspaceID, actorID, membershipID id.ID, roleID *id.ID,
	expectedVersion uint64, requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := mayManageRoles(ctx, tx, workspaceID, actorID, requestID, now); err != nil {
		return err
	}
	target, err := loadTarget(ctx, tx, workspaceID, membershipID)
	if err != nil {
		return err
	}
	if target.version != expectedVersion {
		return &VersionConflictError{Current: target.version}
	}
	if target.role != policy.Member {
		return invalidRole("Only an ordinary member holds a custom role.")
	}
	// An agent's access comes from its project memberships and its tokens' scopes, never from a role.
	if target.agent {
		return invalidRole("An agent holds no custom role.")
	}
	if roleID != nil {
		if _, err := loadRole(ctx, tx, workspaceID, *roleID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE memberships SET custom_role_id = $1, version = version + 1, updated_at = $2 "+
		"WHERE id = $3 AND workspace_id = $4", roleID, now, membershipID, workspaceID); err != nil {
		return err
	}
	var metadataRole any
	if roleID != nil {
		metadataRole = roleID.String()
	}
	if err := record(ctx, tx, workspaceID, &actorID, "membership.custom_role_changed", audit.Success, "membership",
		&membershipID, requestID, map[string]any{"role_id": metadataRole}, now); err != nil {
		return err
	}
	return tx.Commit()
}

func loadRole(ctx context.Context, tx *sql.Tx, workspaceID, roleID id.ID) (Role, error) {
	row, err := scanRoleRow(tx.QueryRowContext(ctx, selectRole+" AND workspace_roles.id = $2", workspaceID, roleID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Role{}, ErrNotFound
	}
	if err != nil {
		return Role{}, err
	}
	grants, err := loadGrants(ctx, tx, workspaceID)
	if err != nil {
		return Role{}, err
	}
	return row.record(grants)
}

// loadGrants is the project grants of every role of the workspace, by role id.
func loadGrants(ctx context.Context, q db.Querier, workspaceID id.ID) (map[string][]ProjectGrant, error) {
	rows, err := q.QueryContext(ctx, "SELECT g.role_id, g.project_id, g.permission, projects.name "+
		"FROM workspace_role_projects g JOIN workspace_roles r ON r.id = g.role_id "+
		"JOIN projects ON projects.id = g.project_id "+
		"WHERE r.workspace_id = $1 ORDER BY lower(projects.name), g.project_id", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	grants := map[string][]ProjectGrant{}
	for rows.Next() {
		var roleText, projectText, permissionText, projectName string
		if err := rows.Scan(&roleText, &projectText, &permissionText, &projectName); err != nil {
			return nil, err
		}
		projectID, err := id.Parse(projectText)
		if err != nil {
			return nil, ErrConflict
		}
		permission, ok := policy.ParsePermission(permissionText)
		if !ok {
			continue
		}
		list := grants[roleText]
		if at := slices.IndexFunc(list, func(g ProjectGrant) bool { return g.ProjectID == projectID }); at >= 0 {
			list[at].Permissions = append(list[at].Permissions, permission)
		} else {
			list = append(list, ProjectGrant{ProjectID: projectID, Permissions: []policy.Permission{permission},
				ProjectName: projectName})
		}
		grants[roleText] = list
	}
	return grants, rows.Err()
}

// cleanProjectGrants is the (project, permission) rows of the request: projects of this workspace,
// project-scoped permissions only, one row each.
func cleanProjectGrants(ctx context.Context, tx *sql.Tx, workspaceID id.ID, grants []ProjectGrant) ([]roleGrant, error) {
	rows := []roleGrant{}
	for _, grant := range grants {
		for _, permission := range grant.Permissions {
			if !permission.IsProjectScoped() || !permission.IsGrantable() {
				return nil, invalidRole("That permission cannot be granted for a single project.")
			}
			row := roleGrant{grant.ProjectID, permission}
			if !slices.Contains(rows, row) {
				rows = append(rows, row)
			}
		}
	}
	if len(rows) > maxProjectGrants {
		return nil, invalidRole("A role has at most 200 project permissions.")
	}
	var checked []id.ID
	for _, row := range rows {
		if slices.Contains(checked, row.projectID) {
			continue
		}
		var found int64
		if err := tx.QueryRowContext(ctx, "SELECT CAST(COUNT(*) AS BIGINT) FROM projects WHERE id = $1 AND workspace_id = $2",
			row.projectID, workspaceID).Scan(&found); err != nil {
			return nil, err
		}
		if found == 0 {
			return nil, invalidRole("A project of the role was not found in this workspace.")
		}
		checked = append(checked, row.projectID)
	}
	return rows, nil
}

// storeProjectGrants replaces the role's project grants.
func storeProjectGrants(ctx context.Context, tx *sql.Tx, roleID id.ID, rows []roleGrant) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_role_projects WHERE role_id = $1", roleID); err != nil {
		return err
	}
	for _, row := range rows {
		if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_role_projects (role_id, project_id, permission) VALUES ($1, $2, $3)",
			roleID, row.projectID, string(row.permission)); err != nil {
			return err
		}
	}
	return nil
}

func ensureRoleNameFree(ctx context.Context, tx *sql.Tx, workspaceID id.ID, name string, except *id.ID) error {
	var taken int64
	if err := tx.QueryRowContext(ctx, "SELECT CAST(COUNT(*) AS BIGINT) FROM workspace_roles WHERE workspace_id = $1 "+
		"AND lower(name) = lower($2) AND (CAST($3 AS TEXT) IS NULL OR id <> $4)", workspaceID, name, except, except).Scan(&taken); err != nil {
		return err
	}
	if taken > 0 {
		return ErrRoleNameTaken
	}
	return nil
}
