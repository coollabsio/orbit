// Package access answers "who is this user in this workspace and what may they see" for every repository.
// Repositories call it inside their own transaction, so the rule holds for every caller (sessions, API tokens,
// MCP, webhooks) and cannot go stale before the write.
package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/policy"
)

var (
	// ErrNotFound: the user is no member (or a guest where guests are left out), the workspace is in the trash,
	// or the project or task does not exist or is not visible. Repositories map it to their own not-found error.
	ErrNotFound = errors.New("access: not found")
	// ErrForbidden: the member lacks the permission.
	ErrForbidden = errors.New("access: forbidden")
)

// Actor is the caller as a member of a live workspace, or nil for outsiders, guests and trashed workspaces.
func Actor(ctx context.Context, q db.Querier, workspaceID, userID id.ID) (*policy.Actor, error) {
	return ActorIn(ctx, q, workspaceID, userID, false)
}

// ActorIn is Actor for a workspace in the trash when trashed is set.
func ActorIn(ctx context.Context, q db.Querier, workspaceID, userID id.ID, trashed bool) (*policy.Actor, error) {
	actor, err := anyActor(ctx, q, workspaceID, userID, trashed)
	if err != nil || actor == nil || actor.IsGuest() {
		return nil, err
	}
	return actor, nil
}

// ChatActor is Actor with guests too: only chat calls it, and chat checks each conversation itself.
func ChatActor(ctx context.Context, q db.Querier, workspaceID, userID id.ID) (*policy.Actor, error) {
	return anyActor(ctx, q, workspaceID, userID, false)
}

// Require is the acting member or ErrNotFound.
func Require(ctx context.Context, q db.Querier, workspaceID, userID id.ID) (*policy.Actor, error) {
	actor, err := Actor(ctx, q, workspaceID, userID)
	if err != nil {
		return nil, err
	}
	if actor == nil {
		return nil, ErrNotFound
	}
	return actor, nil
}

// RequirePermission is the acting member when it has permission: ErrNotFound for no member, ErrForbidden
// without the permission.
func RequirePermission(ctx context.Context, q db.Querier, workspaceID, userID id.ID, permission policy.Permission) (*policy.Actor, error) {
	actor, err := Require(ctx, q, workspaceID, userID)
	if err != nil {
		return nil, err
	}
	if !actor.Can(permission) {
		return nil, ErrForbidden
	}
	return actor, nil
}

// RequireProject is the acting member when the live project exists in the workspace and the member sees it,
// else ErrNotFound.
func RequireProject(ctx context.Context, q db.Querier, workspaceID, projectID, userID id.ID) (*policy.Actor, error) {
	actor, err := Require(ctx, q, workspaceID, userID)
	if err != nil {
		return nil, err
	}
	var count int64
	err = q.QueryRowContext(ctx, "SELECT COUNT(*) FROM projects WHERE id = $1 AND workspace_id = $2 "+
		"AND deleted_at IS NULL AND "+ScopeOf(actor).Project("projects.id"), projectID, workspaceID).Scan(&count)
	if err != nil {
		return nil, err
	}
	if count != 1 {
		return nil, ErrNotFound
	}
	return actor, nil
}

// RequireManager is RequireProject for an actor who manages the project: ErrForbidden after the project was
// found, so someone who cannot see it still gets ErrNotFound.
func RequireManager(ctx context.Context, q db.Querier, workspaceID, projectID, userID id.ID) (*policy.Actor, error) {
	actor, err := RequireProject(ctx, q, workspaceID, projectID, userID)
	if err != nil {
		return nil, err
	}
	if !actor.CanManageProject(projectID) {
		return nil, ErrForbidden
	}
	return actor, nil
}

// RequireTask is the acting member when the live task (in a live project) exists and the member sees its
// project, else ErrNotFound.
func RequireTask(ctx context.Context, q db.Querier, workspaceID, taskID, userID id.ID) (*policy.Actor, error) {
	actor, err := Require(ctx, q, workspaceID, userID)
	if err != nil {
		return nil, err
	}
	var count int64
	err = q.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks JOIN projects ON projects.id = tasks.project_id "+
		"WHERE tasks.id = $1 AND tasks.workspace_id = $2 AND tasks.deleted_at IS NULL AND projects.deleted_at IS NULL AND "+
		ScopeOf(actor).Project("tasks.project_id"), taskID, workspaceID).Scan(&count)
	if err != nil {
		return nil, err
	}
	if count != 1 {
		return nil, ErrNotFound
	}
	return actor, nil
}

// RequireTrashImport permits an Orbit import to populate a trashed task only while
// the full import is running. Interactive writes still require a live task.
func RequireTrashImport(ctx context.Context, q db.Querier, workspaceID, taskID, userID, importID id.ID) (*policy.Actor, error) {
	actor, err := RequirePermission(ctx, q, workspaceID, userID, policy.WorkspaceExport)
	if err != nil {
		return nil, err
	}
	var count int64
	err = q.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks JOIN projects ON projects.id = tasks.project_id "+
		"JOIN orbit_import_items i ON i.orbit_id = tasks.id AND i.kind = 'task' AND i.state = 'created' "+
		"JOIN orbit_imports o ON o.id = i.import_id AND o.workspace_id = tasks.workspace_id "+
		"WHERE tasks.workspace_id = $1 AND tasks.id = $2 AND o.user_id = $3 AND o.id = $4 "+
		"AND o.mode = 'full' AND o.status = 'importing' AND tasks.deleted_at IS NOT NULL AND projects.deleted_at IS NULL AND "+
		ScopeOf(actor).Project("tasks.project_id"), workspaceID, taskID, userID, importID).Scan(&count)
	if err != nil {
		return nil, err
	}
	if count != 1 {
		return nil, ErrNotFound
	}
	return actor, nil
}

// anyActor reads one row per project grant of the member's custom role (one row when it has none).
func anyActor(ctx context.Context, q db.Querier, workspaceID, userID id.ID, trashed bool) (*policy.Actor, error) {
	trashedFlag := int64(0)
	if trashed {
		trashedFlag = 1
	}
	rows, err := q.QueryContext(ctx,
		"SELECT memberships.role, workspace_roles.permissions, grants.project_id, grants.permission "+
			"FROM memberships JOIN workspaces ON workspaces.id = memberships.workspace_id "+
			"LEFT JOIN workspace_roles ON workspace_roles.id = memberships.custom_role_id "+
			"LEFT JOIN (SELECT role_id, CAST(NULL AS TEXT) AS user_id, project_id, permission FROM workspace_role_projects "+
			"UNION ALL SELECT CAST(NULL AS TEXT), user_id, project_id, permission FROM member_project_grants) AS grants "+
			"ON grants.role_id = memberships.custom_role_id OR grants.user_id = memberships.user_id "+
			"WHERE memberships.workspace_id = $1 AND memberships.user_id = $2 "+
			"AND (CASE WHEN workspaces.deleted_at IS NULL THEN 0 ELSE 1 END) = $3",
		workspaceID, userID, trashedFlag)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var grantRows []GrantRow
	for rows.Next() {
		var row GrantRow
		if err := rows.Scan(&row.Role, &row.Permissions, &row.ProjectID, &row.Permission); err != nil {
			return nil, err
		}
		grantRows = append(grantRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ActorFromRows(userID, grantRows), nil
}

// GrantRow is one row of the actor query.
type GrantRow struct {
	Role                               string
	Permissions, ProjectID, Permission *string
}

// ActorFromRows is the actor of the rows of the actor query. The schema only stores
// known roles; an unknown one grants nothing.
func ActorFromRows(userID id.ID, rows []GrantRow) *policy.Actor {
	if len(rows) == 0 {
		return nil
	}
	role, ok := policy.ParseWorkspaceRole(rows[0].Role)
	if !ok {
		return nil
	}
	var grants []policy.ProjectGrant
	for _, row := range rows {
		if row.ProjectID == nil || row.Permission == nil {
			continue
		}
		projectID, err := id.Parse(*row.ProjectID)
		if err != nil {
			continue
		}
		permission, ok := policy.ParsePermission(*row.Permission)
		if !ok {
			continue
		}
		grants = append(grants, policy.ProjectGrant{ProjectID: projectID, Permission: permission})
	}
	actor := policy.NewActor(userID, role).WithCustomRole(ParsePermissions(rows[0].Permissions), policy.NewProjectGrants(grants))
	return &actor
}

// ParsePermissions is the permission set a custom role stores (a JSON array of names). Unknown names and names a
// custom role may not carry add nothing.
func ParsePermissions(stored *string) policy.PermissionSet {
	var names []string
	if stored != nil {
		_ = json.Unmarshal([]byte(*stored), &names)
	}
	var permissions []policy.Permission
	for _, name := range names {
		if permission, ok := policy.ParsePermission(name); ok {
			permissions = append(permissions, permission)
		}
	}
	return policy.PermissionSetOf(permissions...)
}

// Scope is which projects a reader sees. All is for owners, admins and work the
// server does itself; a member sees workspace-wide projects and the private ones that list them.
type Scope struct {
	all  bool
	user id.ID
}

var ScopeAll = Scope{all: true}

func ScopeMember(userID id.ID) Scope { return Scope{user: userID} }

func ScopeOf(actor *policy.Actor) Scope {
	if actor.SeesAllProjects() {
		return ScopeAll
	}
	return ScopeMember(actor.UserID)
}

// Project is the SQL condition "the project whose id is the expression projectIDSQL is in scope". It binds
// nothing (the user id is a UUID literal), so it fits any query; it is false for a NULL id.
func (s Scope) Project(projectIDSQL string) string {
	if s.all {
		return projectIDSQL + " IS NOT NULL"
	}
	return fmt.Sprintf("EXISTS (SELECT 1 FROM projects AS scope_project WHERE scope_project.id = %[1]s "+
		"AND (scope_project.private = 0 OR EXISTS (SELECT 1 FROM project_members AS scope_member "+
		"WHERE scope_member.project_id = scope_project.id AND scope_member.user_id = '%[2]s') "+
		"OR EXISTS (SELECT 1 FROM workspace_role_projects AS scope_grant "+
		"JOIN memberships AS scope_grantee ON scope_grantee.custom_role_id = scope_grant.role_id "+
		"WHERE scope_grant.project_id = scope_project.id AND scope_grant.permission = '%[3]s' "+
		"AND scope_grantee.user_id = '%[2]s' AND scope_grantee.role = 'member')))",
		projectIDSQL, s.user, policy.ProjectsViewPrivate)
}

// Task is the SQL condition "the task whose id is taskIDSQL is in a project in scope".
func (s Scope) Task(taskIDSQL string) string {
	if s.all {
		return taskIDSQL + " IS NOT NULL"
	}
	return "EXISTS (SELECT 1 FROM tasks AS scope_task WHERE scope_task.id = " + taskIDSQL + " AND " +
		s.Project("scope_task.project_id") + ")"
}

// UserSeesProjectSQL is the SQL condition "the user whose id is userIDSQL sees the project projectIDSQL", for
// queries about someone other than a known actor, or about many users at once. The role lists come from
// policy.CanSeeProject. It binds nothing.
func UserSeesProjectSQL(projectIDSQL, userIDSQL string) string {
	roles := func(private bool) string {
		var names []string
		for _, role := range policy.WorkspaceRoles() {
			if policy.CanSeeProject(role, private, false) {
				names = append(names, "'"+role.String()+"'")
			}
		}
		return strings.Join(names, ", ")
	}
	// '' keeps IN () valid if a role list is ever empty.
	return fmt.Sprintf("EXISTS (SELECT 1 FROM projects AS seen_project "+
		"JOIN memberships AS seen_membership ON seen_membership.workspace_id = seen_project.workspace_id "+
		"WHERE seen_project.id = %[1]s AND seen_membership.user_id = %[2]s "+
		"AND (seen_membership.role IN ('', %[3]s) OR (seen_membership.role IN ('', %[4]s) "+
		"AND (seen_project.private = 0 OR EXISTS (SELECT 1 FROM project_members AS seen_member "+
		"WHERE seen_member.project_id = seen_project.id AND seen_member.user_id = seen_membership.user_id) "+
		"OR EXISTS (SELECT 1 FROM workspace_roles AS seen_role WHERE seen_role.id = seen_membership.custom_role_id "+
		"AND seen_role.permissions LIKE '%%\"%[5]s\"%%') "+
		"OR EXISTS (SELECT 1 FROM workspace_role_projects AS seen_grant "+
		"WHERE seen_grant.role_id = seen_membership.custom_role_id AND seen_grant.project_id = seen_project.id "+
		"AND seen_grant.permission = '%[5]s')))))",
		projectIDSQL, userIDSQL, roles(true), roles(false), policy.ProjectsViewPrivate)
}

// UserSeesTaskSQL is UserSeesProjectSQL for the project of the task taskIDSQL.
func UserSeesTaskSQL(taskIDSQL, userIDSQL string) string {
	return "EXISTS (SELECT 1 FROM tasks AS seen_task WHERE seen_task.id = " + taskIDSQL + " AND " +
		UserSeesProjectSQL("seen_task.project_id", userIDSQL) + ")"
}

// UserSeesProject reports whether userID is an active member (not suspended) who sees the project: who may be
// assigned to its tasks.
func UserSeesProject(ctx context.Context, q db.Querier, projectID, userID id.ID) (bool, error) {
	var sees db.Flag
	err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE users.id = $1 AND users.suspended_at IS NULL AND "+
		UserSeesProjectSQL("$2", "users.id")+")", userID, projectID).Scan(&sees)
	return bool(sees), err
}

// UserSeesTask is UserSeesProject for the project of the task: who is told about it.
func UserSeesTask(ctx context.Context, q db.Querier, taskID, userID id.ID) (bool, error) {
	var sees db.Flag
	err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE users.id = $1 AND users.suspended_at IS NULL AND "+
		UserSeesTaskSQL("$2", "users.id")+")", userID, taskID).Scan(&sees)
	return bool(sees), err
}
