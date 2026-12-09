// Package policy is Orbit's workspace access rules: roles,
// permissions, custom-role grants and the Actor that every rule hangs off.
package policy

import (
	"fmt"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// WorkspaceRole is a member's role in one workspace, stored and sent by its lowercase name.
type WorkspaceRole string

const (
	Owner  WorkspaceRole = "owner"
	Admin  WorkspaceRole = "admin"
	Member WorkspaceRole = "member"
	// Guest is an outside person who only sees the private chat channels they were invited to.
	Guest WorkspaceRole = "guest"
)

// WorkspaceRoles is every role, in the order of the role enum in openapi.json.
func WorkspaceRoles() []WorkspaceRole { return []WorkspaceRole{Owner, Admin, Member, Guest} }

// ParseWorkspaceRole accepts only the four stored names.
func ParseWorkspaceRole(s string) (WorkspaceRole, bool) {
	switch role := WorkspaceRole(s); role {
	case Owner, Admin, Member, Guest:
		return role, true
	}
	return "", false
}

func (r WorkspaceRole) String() string { return string(r) }

// UnmarshalText refuses unknown roles, so a decoded field always holds one of the four.
func (r *WorkspaceRole) UnmarshalText(text []byte) error {
	role, ok := ParseWorkspaceRole(string(text))
	if !ok {
		return fmt.Errorf("unknown workspace role %q", text)
	}
	*r = role
	return nil
}

// Membership is a user's role in one workspace.
type Membership struct {
	ID          id.ID
	WorkspaceID id.ID
	UserID      id.ID
	Role        WorkspaceRole
	Version     uint64
}

func NewMembership(workspaceID, userID id.ID, role WorkspaceRole) Membership {
	return Membership{ID: id.New(), WorkspaceID: workspaceID, UserID: userID, Role: role}
}
