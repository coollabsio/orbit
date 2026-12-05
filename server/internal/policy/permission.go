package policy

import (
	"fmt"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// Permission is a workspace capability that depends on the member's role, sent by its wire name. Actions open
// to every member (tasks, projects, attachments, docs) are not listed here.
type Permission string

const (
	WorkspaceUpdate    Permission = "workspace.update"
	WorkspaceDelete    Permission = "workspace.delete"
	WorkspaceTransfer  Permission = "workspace.transfer"
	MembersManage      Permission = "members.manage" // invite, revoke invitations, change roles, remove others
	AuditView          Permission = "audit.view"
	APITokensManage    Permission = "api_tokens.manage"
	IntegrationsManage Permission = "integrations.manage"
	TeamspacesDelete   Permission = "teamspaces.delete"
	PagesPurge         Permission = "pages.purge"         // permanently delete teamspace pages
	ViewsManageShared  Permission = "views.manage_shared" // edit and delete others' workspace-visible views
	CommentsModerate   Permission = "comments.moderate"   // delete others' task comments
	// ChatManage manages chat categories and channel order, edits and archives others' channels, and deletes
	// others' chat messages.
	ChatManage Permission = "chat.manage"
	// MailManage manages domains, mailboxes and their addresses and members, labels and failed receipts.
	MailManage      Permission = "mail.manage"
	BillingManage   Permission = "billing.manage"   // the workspace's Orbit Cloud plan
	StorageManage   Permission = "storage.manage"   // the workspace's own S3 bucket
	WorkspaceExport Permission = "workspace.export" // the whole workspace as a ZIP archive
	// WorkspaceExportPersonal exports one's own private pages, private channels and DMs, and creates an API
	// token whose only scope is `workspace:export:personal`.
	WorkspaceExportPersonal Permission = "workspace.export_personal"
	// RolesManage creates, changes and deletes custom roles and gives them to members. Never grantable, so a
	// custom role cannot hand out more than it holds.
	RolesManage Permission = "roles.manage"
	// ProjectsViewPrivate sees private projects one does not belong to; workspace-wide or per project.
	ProjectsViewPrivate Permission = "projects.view_private"
	// TasksPurge deletes a project's tasks forever; per project in a custom role (pages.purge covers all).
	TasksPurge Permission = "tasks.purge"
	// ProjectsManage changes a project's settings and visibility, deletes or restores it, and manages its
	// members, statuses and labels. Per project in a custom role.
	ProjectsManage Permission = "projects.manage"
	// TimeManage logs, edits and deletes other members' time. Per project in a custom role.
	TimeManage Permission = "time.manage"
)

// allPermissions is every permission: display order, and the bit index of each permission.
var allPermissions = [...]Permission{
	WorkspaceUpdate,
	WorkspaceDelete,
	WorkspaceTransfer,
	MembersManage,
	AuditView,
	APITokensManage,
	IntegrationsManage,
	TeamspacesDelete,
	PagesPurge,
	ViewsManageShared,
	CommentsModerate,
	ChatManage,
	MailManage,
	BillingManage,
	StorageManage,
	WorkspaceExport,
	WorkspaceExportPersonal,
	RolesManage,
	ProjectsViewPrivate,
	TasksPurge,
	ProjectsManage,
	TimeManage,
}

var permissionBits = func() map[Permission]uint64 {
	bits := make(map[Permission]uint64, len(allPermissions))
	for index, permission := range allPermissions {
		bits[permission] = 1 << index
	}
	return bits
}()

// AllPermissions is every permission in display order.
func AllPermissions() []Permission { return append([]Permission(nil), allPermissions[:]...) }

// ParsePermission accepts only a known wire name.
func ParsePermission(name string) (Permission, bool) {
	permission := Permission(name)
	_, ok := permissionBits[permission]
	return permission, ok
}

func (p Permission) String() string { return string(p) }

// UnmarshalText refuses unknown names.
func (p *Permission) UnmarshalText(text []byte) error {
	permission, ok := ParsePermission(string(text))
	if !ok {
		return fmt.Errorf("unknown permission %q", text)
	}
	*p = permission
	return nil
}

// IsGrantable reports whether a custom role may carry the permission. The owner's own powers (deleting or
// handing over the workspace, billing), role management, and what every member holds already stay out.
func (p Permission) IsGrantable() bool {
	switch p {
	case WorkspaceDelete, WorkspaceTransfer, BillingManage, RolesManage, WorkspaceExportPersonal:
		return false
	}
	_, known := permissionBits[p]
	return known
}

// IsProjectScoped reports whether a custom role may hold the permission for single projects. Every other
// permission only applies workspace-wide.
func (p Permission) IsProjectScoped() bool {
	switch p {
	case CommentsModerate, TasksPurge, ProjectsViewPrivate, ProjectsManage, TimeManage:
		return true
	}
	return false
}

// GrantablePermissions is what a custom role may carry, in display order.
func GrantablePermissions() []Permission {
	grantable := make([]Permission, 0, len(allPermissions))
	for _, permission := range allPermissions {
		if permission.IsGrantable() {
			grantable = append(grantable, permission)
		}
	}
	return grantable
}

// PermissionSet is what a custom role adds to an ordinary member. Only grantable permissions are ever in a
// set. The zero value is the empty set.
type PermissionSet struct{ bits uint64 }

// PermissionSetOf drops the permissions that a custom role may not carry.
func PermissionSetOf(permissions ...Permission) PermissionSet {
	var set PermissionSet
	for _, permission := range permissions {
		if permission.IsGrantable() {
			set.bits |= permissionBits[permission]
		}
	}
	return set
}

func (s PermissionSet) Contains(permission Permission) bool {
	return s.bits&permissionBits[permission] != 0
}

func (s PermissionSet) Union(other PermissionSet) PermissionSet {
	return PermissionSet{bits: s.bits | other.bits}
}

// ToSlice lists the set in display order; never nil, so it encodes as [] when empty.
func (s PermissionSet) ToSlice() []Permission {
	permissions := []Permission{}
	for _, permission := range allPermissions {
		if s.Contains(permission) {
			permissions = append(permissions, permission)
		}
	}
	return permissions
}

// ProjectPermissions is the project-scoped permissions a member holds in one project, as the API sends it.
type ProjectPermissions struct {
	ProjectID   id.ID        `json:"project_id"`
	Permissions []Permission `json:"permissions"`
}

// ProjectGrant is one row of a custom role's per-project grants.
type ProjectGrant struct {
	ProjectID  id.ID
	Permission Permission
}

type projectSet struct {
	projectID id.ID
	set       PermissionSet
}

// ProjectGrants is what a custom role grants in single projects. Immutable once built, so copies of an
// Actor share it. The zero value grants nothing.
type ProjectGrants struct{ projects []projectSet }

// NewProjectGrants keeps only project-scoped grantable permissions and merges repeated projects, keeping
// the order in which projects first appear.
func NewProjectGrants(grants []ProjectGrant) ProjectGrants {
	var merged []projectSet
	for _, grant := range grants {
		if !grant.Permission.IsProjectScoped() || !grant.Permission.IsGrantable() {
			continue
		}
		bit := PermissionSetOf(grant.Permission)
		found := false
		for index := range merged {
			if merged[index].projectID == grant.ProjectID {
				merged[index].set = merged[index].set.Union(bit)
				found = true
				break
			}
		}
		if !found {
			merged = append(merged, projectSet{projectID: grant.ProjectID, set: bit})
		}
	}
	return ProjectGrants{projects: merged}
}

// ByProject is the permissions held in each project, for a client to show what the member may do there.
// Never nil.
func (g ProjectGrants) ByProject() []ProjectPermissions {
	byProject := make([]ProjectPermissions, 0, len(g.projects))
	for _, project := range g.projects {
		byProject = append(byProject, ProjectPermissions{ProjectID: project.projectID, Permissions: project.set.ToSlice()})
	}
	return byProject
}

func (g ProjectGrants) Contains(projectID id.ID, permission Permission) bool {
	for _, project := range g.projects {
		if project.projectID == projectID && project.set.Contains(permission) {
			return true
		}
	}
	return false
}
