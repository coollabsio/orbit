package policy

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func actor(role WorkspaceRole) Actor { return NewActor(id.New(), role) }

func ptr(i id.ID) *id.ID { return &i }

func expectDenied(t *testing.T, label string, got error, want MembershipDenied) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %v, want %v", label, got, want)
	}
}

func expectAllowed(t *testing.T, label string, got error) {
	t.Helper()
	if got != nil {
		t.Errorf("%s: got %v, want allowed", label, got)
	}
}

func check(t *testing.T, label string, got, want bool) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %v, want %v", label, got, want)
	}
}

// The frontend's generated fixtures read the role table and the enums from the generated OpenAPI document;
// the Go tables must match them exactly, in order.
func TestTablesMatchGeneratedOpenAPI(t *testing.T) {
	raw, err := os.ReadFile("../../../packages/api/src/generated/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		RolePermissions map[string][]string `json:"x-role-permissions"`
		Components      struct {
			Schemas struct {
				Permission    struct{ Enum []string } `json:"Permission"`
				WorkspaceRole struct{ Enum []string } `json:"WorkspaceRole"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}

	got := map[string][]string{}
	for _, role := range WorkspaceRoles() {
		encoded, _ := json.Marshal(Permissions(role))
		var names []string
		_ = json.Unmarshal(encoded, &names)
		got[role.String()] = names
	}
	if !reflect.DeepEqual(got, document.RolePermissions) {
		t.Errorf("x-role-permissions:\n got %v\nwant %v", got, document.RolePermissions)
	}
	if encoded, _ := json.Marshal(Permissions(Guest)); string(encoded) != "[]" {
		t.Errorf("guest permissions encode as %s, want []", encoded)
	}

	var permissionNames []string
	for _, permission := range AllPermissions() {
		permissionNames = append(permissionNames, string(permission))
	}
	if !slices.Equal(permissionNames, document.Components.Schemas.Permission.Enum) {
		t.Errorf("Permission enum:\n got %v\nwant %v", permissionNames, document.Components.Schemas.Permission.Enum)
	}
	var roleNames []string
	for _, role := range WorkspaceRoles() {
		roleNames = append(roleNames, string(role))
	}
	if !slices.Equal(roleNames, document.Components.Schemas.WorkspaceRole.Enum) {
		t.Errorf("WorkspaceRole enum: got %v, want %v", roleNames, document.Components.Schemas.WorkspaceRole.Enum)
	}
}

func TestWorkspaceRequiresExactlyOneOwner(t *testing.T) {
	workspace := id.New()
	firstOwner := NewMembership(workspace, id.New(), Owner)
	secondOwner := NewMembership(workspace, id.New(), Owner)
	member := NewMembership(workspace, id.New(), Member)
	if err := ValidateOwnerCount(workspace, []Membership{firstOwner, member}); err != nil {
		t.Errorf("one owner: %v", err)
	}
	if err := ValidateOwnerCount(workspace, []Membership{member}); err != ErrExactlyOneOwnerRequired {
		t.Errorf("no owner: %v", err)
	}
	if err := ValidateOwnerCount(workspace, []Membership{firstOwner, secondOwner}); err != ErrExactlyOneOwnerRequired {
		t.Errorf("two owners: %v", err)
	}

	workspaceA, workspaceB := id.New(), id.New()
	mixed := []Membership{NewMembership(workspaceA, id.New(), Owner), NewMembership(workspaceB, id.New(), Member)}
	if err := ValidateOwnerCount(workspaceA, mixed); err != nil {
		t.Errorf("scoped owner: %v", err)
	}
	if err := ValidateOwnerCount(workspaceB, mixed); err != ErrExactlyOneOwnerRequired {
		t.Errorf("other workspace's owner counted: %v", err)
	}
	both := []Membership{NewMembership(workspaceA, id.New(), Owner), NewMembership(workspaceB, id.New(), Owner)}
	if ValidateOwnerCount(workspaceA, both) != nil || ValidateOwnerCount(workspaceB, both) != nil {
		t.Error("each workspace's owner is valid in a combined slice")
	}
}

func TestRoleTable(t *testing.T) {
	if !slices.Equal(Permissions(Owner), AllPermissions()) {
		t.Errorf("owner holds every permission: %v", Permissions(Owner))
	}
	ownerOnly := []Permission{WorkspaceDelete, WorkspaceTransfer, BillingManage}
	for _, permission := range AllPermissions() {
		check(t, "admin "+permission.String(), Can(Admin, permission), !slices.Contains(ownerOnly, permission))
	}
	if !slices.Equal(Permissions(Member), []Permission{WorkspaceExportPersonal}) {
		t.Errorf("member: %v", Permissions(Member))
	}
	if len(Permissions(Guest)) != 0 {
		t.Errorf("guest: %v", Permissions(Guest))
	}
	check(t, "unknown permission", Can(Owner, Permission("nope")), false)
}

func TestNamesRoundTrip(t *testing.T) {
	for _, role := range WorkspaceRoles() {
		if parsed, ok := ParseWorkspaceRole(role.String()); !ok || parsed != role {
			t.Errorf("role %q", role)
		}
	}
	if _, ok := ParseWorkspaceRole("visitor"); ok {
		t.Error("visitor parsed")
	}
	for _, permission := range AllPermissions() {
		if parsed, ok := ParsePermission(permission.String()); !ok || parsed != permission {
			t.Errorf("permission %q", permission)
		}
	}
	if _, ok := ParsePermission("nope"); ok {
		t.Error("nope parsed")
	}

	var body struct {
		Role        WorkspaceRole `json:"role"`
		Permissions []Permission  `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(`{"role":"admin","permissions":["audit.view"]}`), &body); err != nil ||
		body.Role != Admin || !slices.Equal(body.Permissions, []Permission{AuditView}) {
		t.Errorf("decode: %v %+v", err, body)
	}
	if json.Unmarshal([]byte(`{"permissions":["nope"]}`), &body) == nil {
		t.Error("unknown permission decoded")
	}
	if json.Unmarshal([]byte(`{"role":"visitor"}`), &body) == nil {
		t.Error("unknown role decoded")
	}
}

func TestRecordRules(t *testing.T) {
	author, other, admin := actor(Member), actor(Member), actor(Admin)
	project := id.New()
	check(t, "author edits comment", author.CanEditComment(ptr(author.UserID)), true)
	check(t, "admin edits comment", admin.CanEditComment(ptr(author.UserID)), false)
	check(t, "author deletes comment", author.CanDeleteComment(project, ptr(author.UserID)), true)
	check(t, "admin deletes comment", admin.CanDeleteComment(project, ptr(author.UserID)), true)
	check(t, "other deletes comment", other.CanDeleteComment(project, ptr(author.UserID)), false)
	check(t, "author edits service comment", author.CanEditComment(nil), false)
	check(t, "admin edits service comment", admin.CanEditComment(nil), false)
	check(t, "admin deletes service comment", admin.CanDeleteComment(project, nil), true)
	check(t, "other deletes service comment", other.CanDeleteComment(project, nil), false)

	check(t, "owner edits personal view", author.CanEditView(author.UserID, false), true)
	check(t, "admin edits shared view", admin.CanEditView(author.UserID, true), true)
	check(t, "admin edits personal view", admin.CanEditView(author.UserID, false), false)
	check(t, "member edits shared view", other.CanEditView(author.UserID, true), false)
	check(t, "owner changes visibility", author.CanChangeViewVisibility(author.UserID), true)
	check(t, "admin changes visibility", admin.CanChangeViewVisibility(author.UserID), false)

	check(t, "member purges private page", actor(Member).CanPurgePage(true), true)
	check(t, "member purges teamspace page", actor(Member).CanPurgePage(false), false)
	check(t, "admin purges teamspace page", actor(Admin).CanPurgePage(false), true)

	check(t, "own time", author.CanManageTimeOf(project, author.UserID), true)
	check(t, "other's time", author.CanManageTimeOf(project, other.UserID), false)
	check(t, "admin other's time", admin.CanManageTimeOf(project, other.UserID), true)
}

func TestMembershipChanges(t *testing.T) {
	owner, admin, member := actor(Owner), actor(Admin), actor(Member)
	someone := id.New()

	// The owner membership only moves through a transfer.
	expectDenied(t, "admin makes owner", admin.ChangeMemberRole(Member, Owner), TransferRequired)
	expectDenied(t, "admin demotes owner", admin.ChangeMemberRole(Owner, Member), OwnerProtected)
	expectDenied(t, "owner demotes self", owner.ChangeMemberRole(Owner, Admin), TransferRequired)
	expectAllowed(t, "admin makes admin", admin.ChangeMemberRole(Member, Admin))
	expectDenied(t, "member makes admin", member.ChangeMemberRole(Member, Admin), RoleForbidden)
	expectDenied(t, "admin removes owner", admin.RemoveMember(someone, Owner), OwnerProtected)
	expectDenied(t, "owner leaves", owner.RemoveMember(owner.UserID, Owner), TransferRequired)
	check(t, "owner transfers", owner.CanTransferOwnershipTo(someone), true)
	check(t, "owner transfers to self", owner.CanTransferOwnershipTo(owner.UserID), false)
	check(t, "admin transfers", admin.CanTransferOwnershipTo(someone), false)

	// Members leave but do not remove or invite others.
	expectAllowed(t, "member leaves", member.RemoveMember(member.UserID, Member))
	expectDenied(t, "member removes other", member.RemoveMember(id.New(), Member), RoleForbidden)
	expectDenied(t, "member invites", member.Invite(Member), RoleForbidden)
	expectDenied(t, "admin invites owner", admin.Invite(Owner), OwnerProtected)
	expectAllowed(t, "admin invites admin", admin.Invite(Admin))

	// Guests hold nothing; only managers invite them; nobody becomes a guest.
	check(t, "guest is guest", actor(Guest).IsGuest(), true)
	check(t, "member is guest", member.IsGuest(), false)
	expectAllowed(t, "admin invites guest", admin.Invite(Guest))
	expectDenied(t, "member invites guest", member.Invite(Guest), RoleForbidden)
	expectDenied(t, "guest invites guest", actor(Guest).Invite(Guest), RoleForbidden)
	expectAllowed(t, "guest becomes member", admin.ChangeMemberRole(Guest, Member))
	expectDenied(t, "member becomes guest", admin.ChangeMemberRole(Member, Guest), GuestDowngrade)
	expectDenied(t, "admin becomes guest", admin.ChangeMemberRole(Admin, Guest), GuestDowngrade)
	expectDenied(t, "guest promotes guest", actor(Guest).ChangeMemberRole(Guest, Member), RoleForbidden)

	// Only the owner changes or removes an admin.
	otherAdmin := id.New()
	expectDenied(t, "admin demotes admin", admin.ChangeMemberRole(Admin, Member), RoleForbidden)
	expectDenied(t, "admin removes admin", admin.RemoveMember(otherAdmin, Admin), RoleForbidden)
	expectAllowed(t, "owner demotes admin", owner.ChangeMemberRole(Admin, Member))
	expectAllowed(t, "owner removes admin", owner.RemoveMember(otherAdmin, Admin))
	expectAllowed(t, "admin removes member", admin.RemoveMember(id.New(), Member))
	expectAllowed(t, "admin leaves", admin.RemoveMember(admin.UserID, Admin))
}

func TestCustomRoles(t *testing.T) {
	set := PermissionSetOf(AllPermissions()...)
	if !slices.Equal(set.ToSlice(), GrantablePermissions()) {
		t.Errorf("set of all: %v", set.ToSlice())
	}
	for _, permission := range []Permission{WorkspaceDelete, WorkspaceTransfer, BillingManage, RolesManage} {
		check(t, "custom role holds "+permission.String(), set.Contains(permission), false)
	}

	granted := PermissionSetOf(AuditView, ChatManage)
	member := actor(Member).WithCustomRole(granted, ProjectGrants{})
	check(t, "audit.view", member.Can(AuditView), true)
	check(t, "chat.manage", member.Can(ChatManage), true)
	check(t, "mail.manage", member.Can(MailManage), false)
	check(t, "roles.manage", member.Can(RolesManage), false)
	check(t, "deletes chat message", member.CanDeleteChatMessage(id.New()), true)
	if want := []Permission{AuditView, ChatManage, WorkspaceExportPersonal}; !slices.Equal(member.Permissions(), want) {
		t.Errorf("custom member permissions: %v", member.Permissions())
	}
	check(t, "guest gains audit.view", actor(Guest).WithCustomRole(granted, ProjectGrants{}).Can(AuditView), false)
	admin := actor(Admin)
	if !reflect.DeepEqual(admin.WithCustomRole(granted, ProjectGrants{}), admin) {
		t.Error("a custom role changed an admin")
	}

	manager := actor(Member).WithCustomRole(PermissionSetOf(MembersManage), ProjectGrants{})
	expectAllowed(t, "manager invites member", manager.Invite(Member))
	expectDenied(t, "manager invites admin", manager.Invite(Admin), RoleForbidden)
	expectDenied(t, "manager makes admin", manager.ChangeMemberRole(Member, Admin), RoleForbidden)
	expectDenied(t, "manager demotes admin", manager.ChangeMemberRole(Admin, Member), RoleForbidden)
	expectDenied(t, "manager removes owner", manager.RemoveMember(id.New(), Owner), OwnerProtected)
}

func TestProjectGrants(t *testing.T) {
	alpha, beta := id.New(), id.New()
	lead := actor(Member).WithCustomRole(PermissionSet{}, NewProjectGrants([]ProjectGrant{
		{alpha, TasksPurge},
		{alpha, ProjectsViewPrivate},
		{beta, AuditView}, // workspace-only: dropped
	}))
	check(t, "tasks.purge in alpha", lead.CanIn(alpha, TasksPurge), true)
	check(t, "purge task alpha", lead.CanPurgeTask(alpha), true)
	check(t, "purge task beta", lead.CanPurgeTask(beta), false)
	check(t, "tasks.purge workspace-wide", lead.Can(TasksPurge), false)
	check(t, "audit.view in beta", lead.CanIn(beta, AuditView), false)
	check(t, "audit.view in alpha", lead.CanIn(alpha, AuditView), false)
	check(t, "project grant sees all", lead.SeesAllProjects(), false)
	check(t, "delete comment follows comments.moderate",
		lead.CanDeleteComment(alpha, nil), lead.CanIn(alpha, CommentsModerate))
	encoded, _ := json.Marshal(lead.ProjectPermissions())
	if want := `[{"project_id":"` + alpha.String() + `","permissions":["projects.view_private","tasks.purge"]}]`; string(encoded) != want {
		t.Errorf("project permissions: %s", encoded)
	}
	if encoded, _ := json.Marshal(actor(Member).ProjectPermissions()); string(encoded) != "[]" {
		t.Errorf("no project permissions encode as %s", encoded)
	}

	viewer := actor(Member).WithCustomRole(PermissionSetOf(ProjectsViewPrivate, TasksPurge), ProjectGrants{})
	check(t, "viewer sees all", viewer.SeesAllProjects(), true)
	check(t, "viewer sees private", viewer.CanSeeProject(true, false), true)
	check(t, "viewer purges everywhere", viewer.CanPurgeTask(alpha) && viewer.CanPurgeTask(beta), true)
	purger := actor(Member).WithCustomRole(PermissionSetOf(PagesPurge), ProjectGrants{})
	check(t, "pages.purge covers tasks", purger.CanPurgeTask(alpha), true)
	guest := actor(Guest).WithCustomRole(PermissionSet{}, NewProjectGrants([]ProjectGrant{{alpha, TasksPurge}}))
	check(t, "guest project grant", guest.CanPurgeTask(alpha), false)

	manager := actor(Member).WithCustomRole(PermissionSet{}, NewProjectGrants([]ProjectGrant{{alpha, ProjectsManage}}))
	check(t, "manage alpha", manager.CanManageProject(alpha), true)
	check(t, "manage beta", manager.CanManageProject(beta), false)
	check(t, "admin manages", actor(Admin).CanManageProject(beta), true)
	check(t, "member manages", actor(Member).CanManageProject(alpha), false)
}

func TestProjectVisibility(t *testing.T) {
	for _, row := range []struct {
		role            WorkspaceRole
		private, member bool
		want            bool
	}{
		{Owner, true, false, true},
		{Admin, true, false, true},
		{Member, false, false, true},
		{Member, true, false, false},
		{Member, true, true, true},
		{Guest, false, true, false},
	} {
		check(t, string(row.role), CanSeeProject(row.role, row.private, row.member), row.want)
	}
	check(t, "admin sees all", actor(Admin).SeesAllProjects(), true)
	check(t, "member sees all", actor(Member).SeesAllProjects(), false)
}
