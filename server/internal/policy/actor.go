package policy

import "github.com/coollabsio/orbit/server/internal/platform/id"

// MembershipDenied is why a membership change is refused. It is an error; compare with ==.
type MembershipDenied string

const (
	// RoleForbidden: the actor's role does not allow the change.
	RoleForbidden MembershipDenied = "role_forbidden"
	// OwnerProtected: the owner's membership, and the owner role, are out of reach.
	OwnerProtected MembershipDenied = "owner_protected"
	// TransferRequired: the owner role only moves through an ownership transfer.
	TransferRequired MembershipDenied = "transfer_required"
	// GuestDowngrade: a member never becomes a guest; remove them and invite them again.
	GuestDowngrade MembershipDenied = "guest_downgrade"
)

func (d MembershipDenied) Error() string { return "membership change denied: " + string(d) }

// Actor is a member acting in one workspace. Every rule about what a member may do is a method here: Can for
// rules that depend only on the role, the rest for rules that also depend on a record. An ordinary member may
// also hold a custom role, which adds permissions to the member role.
type Actor struct {
	UserID        id.ID
	Role          WorkspaceRole
	granted       PermissionSet
	projectGrants ProjectGrants
}

func NewActor(userID id.ID, role WorkspaceRole) Actor {
	return Actor{UserID: userID, Role: role}
}

// WithCustomRole adds the permissions of the member's custom role. Only an ordinary member holds one: owners
// and admins hold every permission already, and guests none.
func (a Actor) WithCustomRole(granted PermissionSet, projects ProjectGrants) Actor {
	if a.Role == Member {
		a.granted = granted
		a.projectGrants = projects
	}
	return a
}

func (a Actor) Can(permission Permission) bool {
	return Can(a.Role, permission) || a.granted.Contains(permission)
}

// CanIn is Can, also for a permission that a custom role holds for this project only.
func (a Actor) CanIn(projectID id.ID, permission Permission) bool {
	return a.Can(permission) || (permission.IsProjectScoped() && a.projectGrants.Contains(projectID, permission))
}

// CanManageProject: change the project's settings, visibility, members, statuses and labels, or delete it.
func (a Actor) CanManageProject(projectID id.ID) bool {
	return a.CanIn(projectID, ProjectsManage)
}

// ProjectPermissions is the project-scoped permissions the custom role holds in single projects; never nil.
func (a Actor) ProjectPermissions() []ProjectPermissions { return a.projectGrants.ByProject() }

// Permissions is everything the actor may do, from the role and the custom role; never nil.
func (a Actor) Permissions() []Permission { return PermissionsWith(a.Role, a.granted) }

// IsGuest: guests only see the private chat channels and DMs they belong to.
func (a Actor) IsGuest() bool { return a.Role == Guest }

// SeesAllProjects: owners, admins and holders of a workspace-wide projects.view_private see every project.
func (a Actor) SeesAllProjects() bool {
	return CanSeeProject(a.Role, true, false) || a.Can(ProjectsViewPrivate)
}

// CanSeeProject is the package CanSeeProject plus a workspace-wide projects.view_private. Whoever sees a
// project may do everything in it, also change who sees it.
func (a Actor) CanSeeProject(private, member bool) bool {
	return CanSeeProject(a.Role, private, member) || (private && a.Can(ProjectsViewPrivate))
}

// CanEditComment: only the author rewrites a task comment. authorID is nil for a comment that a service
// account wrote: no member is its author.
func (a Actor) CanEditComment(authorID *id.ID) bool {
	return authorID != nil && *authorID == a.UserID
}

func (a Actor) CanDeleteComment(projectID id.ID, authorID *id.ID) bool {
	return (authorID != nil && *authorID == a.UserID) || a.CanIn(projectID, CommentsModerate)
}

// CanManageTimeOf: everyone logs, edits and deletes their own time; time.manage covers other members' time.
func (a Actor) CanManageTimeOf(projectID, userID id.ID) bool {
	return userID == a.UserID || a.CanIn(projectID, TimeManage)
}

// CanEditView: shared is workspace visibility; a personal view is only ever its owner's.
func (a Actor) CanEditView(ownerID id.ID, shared bool) bool {
	return a.UserID == ownerID || (shared && a.Can(ViewsManageShared))
}

func (a Actor) CanChangeViewVisibility(ownerID id.ID) bool { return a.UserID == ownerID }

// CanManageChatChannel: a channel's creator and chat managers edit it, archive it and manage its members.
func (a Actor) CanManageChatChannel(createdBy id.ID) bool {
	return a.UserID == createdBy || a.Can(ChatManage)
}

// CanEditChatMessage: only the author rewrites a chat message; CanDeleteChatMessage also lets managers in.
func (a Actor) CanEditChatMessage(authorID id.ID) bool { return a.UserID == authorID }

func (a Actor) CanDeleteChatMessage(authorID id.ID) bool {
	return a.UserID == authorID || a.Can(ChatManage)
}

// CanPurgePage: a private page is visible to its owner alone, so whoever sees one may delete it forever.
func (a Actor) CanPurgePage(private bool) bool { return private || a.Can(PagesPurge) }

// CanPurgeTask: tasks are shared like teamspace pages, so deleting one forever takes pages.purge, or
// tasks.purge for the task's project.
func (a Actor) CanPurgeTask(projectID id.ID) bool {
	return a.Can(PagesPurge) || a.CanIn(projectID, TasksPurge)
}

// CanMovePagesToPrivate: moving teamspace pages into a private space hides them from everyone else and lets
// the new owner delete them forever, so it takes pages.purge unless the actor created every page that moves.
func (a Actor) CanMovePagesToPrivate(createdAll bool) bool { return createdAll || a.Can(PagesPurge) }

func (a Actor) CanTransferOwnershipTo(targetUserID id.ID) bool {
	return a.Can(WorkspaceTransfer) && a.UserID != targetUserID
}

// Invite returns nil or a MembershipDenied.
func (a Actor) Invite(role WorkspaceRole) error {
	if !a.Can(MembersManage) {
		return RoleForbidden
	}
	if role == Owner {
		return OwnerProtected
	}
	return a.mayAssign(role)
}

// ChangeMemberRole returns nil or a MembershipDenied. The checks run in a fixed order, which decides
// the reason when several apply.
func (a Actor) ChangeMemberRole(targetRole, newRole WorkspaceRole) error {
	if newRole == Owner {
		return TransferRequired
	}
	if !a.Can(MembersManage) {
		return RoleForbidden
	}
	if err := a.ownerProtected(targetRole); err != nil {
		return err
	}
	if newRole == Guest {
		return GuestDowngrade
	}
	if err := a.adminProtected(targetRole); err != nil {
		return err
	}
	return a.mayAssign(newRole)
}

// RemoveMember returns nil or a MembershipDenied. Any member may remove themselves (leave); removing others
// needs members.manage, and removing an admin needs the owner.
func (a Actor) RemoveMember(targetUserID id.ID, targetRole WorkspaceRole) error {
	if err := a.ownerProtected(targetRole); err != nil {
		return err
	}
	if a.UserID == targetUserID {
		return nil
	}
	if !a.Can(MembersManage) {
		return RoleForbidden
	}
	return a.adminProtected(targetRole)
}

// mayAssign: only owners and admins make admins, so a custom role that manages members cannot lift anyone,
// itself included, above its own level.
func (a Actor) mayAssign(role WorkspaceRole) error {
	if role == Admin && a.Role != Owner && a.Role != Admin {
		return RoleForbidden
	}
	return nil
}

// adminProtected: only the owner changes or removes an admin's membership.
func (a Actor) adminProtected(targetRole WorkspaceRole) error {
	if targetRole == Admin && a.Role != Owner {
		return RoleForbidden
	}
	return nil
}

// ownerProtected: the owner's membership never changes directly, not even by the owner.
func (a Actor) ownerProtected(targetRole WorkspaceRole) error {
	switch {
	case targetRole != Owner:
		return nil
	case a.Role == Owner:
		return TransferRequired
	default:
		return OwnerProtected
	}
}
