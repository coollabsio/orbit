package policy

import (
	"errors"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// ErrExactlyOneOwnerRequired refuses a change that leaves a workspace without exactly one owner.
var ErrExactlyOneOwnerRequired = errors.New("a workspace must have exactly one owner")

// Can is the only place that maps a role to what it may do. Guests hold no permission.
func Can(role WorkspaceRole, permission Permission) bool {
	switch permission {
	case WorkspaceDelete, WorkspaceTransfer, BillingManage:
		return role == Owner
	case WorkspaceUpdate, MembersManage, AuditView, APITokensManage, IntegrationsManage, TeamspacesDelete,
		PagesPurge, ViewsManageShared, CommentsModerate, ChatManage, MailManage, StorageManage, WorkspaceExport,
		RolesManage, ProjectsViewPrivate, TasksPurge, ProjectsManage, TimeManage:
		return role == Owner || role == Admin
	case WorkspaceExportPersonal:
		return role != Guest
	}
	return false
}

// CanSeeProject is the one rule for project visibility: a workspace-wide project is open to every member, a
// private one to the people on its member list (member) and to owners and admins. Guests see no project.
func CanSeeProject(role WorkspaceRole, private, member bool) bool {
	switch role {
	case Owner, Admin:
		return true
	case Member:
		return !private || member
	}
	return false
}

// Permissions is what a member of role may do; never nil. The API publishes it per role as
// `x-role-permissions`.
func Permissions(role WorkspaceRole) []Permission {
	return PermissionsWith(role, PermissionSet{})
}

// PermissionsWith is what a member of role may do, including the permissions of their custom role. Only an
// ordinary member holds a custom role. Never nil.
func PermissionsWith(role WorkspaceRole, customRole PermissionSet) []Permission {
	if role != Member {
		customRole = PermissionSet{}
	}
	permissions := []Permission{}
	for _, permission := range allPermissions {
		if Can(role, permission) || customRole.Contains(permission) {
			permissions = append(permissions, permission)
		}
	}
	return permissions
}

// ValidateOwnerCount checks one workspace in a broader membership collection; memberships of other
// workspaces are ignored.
func ValidateOwnerCount(workspaceID id.ID, memberships []Membership) error {
	owners := 0
	for _, membership := range memberships {
		if membership.WorkspaceID == workspaceID && membership.Role == Owner {
			owners++
		}
	}
	if owners != 1 {
		return ErrExactlyOneOwnerRequired
	}
	return nil
}
