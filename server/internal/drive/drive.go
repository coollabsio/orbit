// Package drive is Drive: files and folders in personal ("My Drive") and shared drives.
//
// Every permission check of Drive goes through access.go; no route writes its own. Every write takes a workspace
// write transaction (WorkspaceTransaction): a Drive write reads and writes the rows of one workspace. Roles are
// read inside the transaction. The live events go out after the commit; a failure there is only logged. A missing
// role is ErrNotFound (the item stays hidden); a role that is too low is ErrForbidden.
//
// The upload (tus), finalize, download, ZIP and Save to Drive code of the Rust server is not in this package yet;
// the routes of this package leave room for it (see Register).
package drive

import (
	"context"
	"errors"
	"log/slog"

	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Role is a role on a drive or an item, lowest first. RoleNone is no role (JSON null).
type Role int

const (
	RoleNone Role = iota
	Viewer
	Commenter
	Editor
	Manager
	Owner
)

var roleNames = [...]string{"", "viewer", "commenter", "editor", "manager", "owner"}

func (r Role) String() string {
	if r < RoleNone || r > Owner {
		return ""
	}
	return roleNames[r]
}

// ParseRole is the role of a stored name; RoleNone for anything else.
func ParseRole(value string) Role {
	for role, name := range roleNames {
		if role > 0 && name == value {
			return Role(role)
		}
	}
	return RoleNone
}

// CanEdit: upload, create, rename, move, trash and restore.
func (r Role) CanEdit() bool { return r >= Editor }

// CanManage: delete forever, empty the trash, drive settings and members.
func (r Role) CanManage() bool { return r >= Manager }

// CanShare: share an item.
func (r Role) CanShare() bool { return r >= Editor }

func (r Role) MarshalJSON() ([]byte, error) {
	if r == RoleNone {
		return []byte("null"), nil
	}
	return []byte(`"` + r.String() + `"`), nil
}

// Drive is a personal ("My Drive") or shared drive (schema Drive).
type Drive struct {
	ID          id.ID `json:"id"`
	WorkspaceID id.ID `json:"workspace_id"`
	// personal or shared.
	Kind string `json:"kind"`
	// The owner of a personal drive; null for a shared drive.
	OwnerUserID *id.ID `json:"owner_user_id"`
	// The name of a shared drive; null for a personal drive.
	Name *string `json:"name"`
	Icon *string `json:"icon"`
	// The project a shared drive is linked to.
	ProjectID *id.ID            `json:"project_id"`
	CreatedBy id.ID             `json:"created_by"`
	CreatedAt timestamp.Millis  `json:"created_at"`
	UpdatedAt timestamp.Millis  `json:"updated_at"`
	DeletedAt *timestamp.Millis `json:"deleted_at"`
	// Changes with every rename, icon or project change; send it back as expected_version.
	Version uint64 `json:"version"`
	// The caller's role on the drive: owner (personal), manager, editor, commenter or viewer.
	Role Role `json:"role"`
}

// Member is a user's explicit role on a shared drive (schema DriveMember).
type Member struct {
	DriveID   id.ID            `json:"drive_id"`
	UserID    id.ID            `json:"user_id"`
	Role      string           `json:"role"`
	AddedBy   id.ID            `json:"added_by"`
	CreatedAt timestamp.Millis `json:"created_at"`
}

// Item is a folder or a file of a drive (schema DriveItem).
type Item struct {
	ID      id.ID `json:"id"`
	DriveID id.ID `json:"drive_id"`
	// null for an item at the drive root.
	ParentID  *id.ID            `json:"parent_id"`
	Kind      string            `json:"kind"`
	Name      string            `json:"name"`
	MediaType *string           `json:"media_type"`
	ByteSize  int64             `json:"byte_size"`
	Status    string            `json:"status"`
	CreatedBy id.ID             `json:"created_by"`
	UpdatedBy id.ID             `json:"updated_by"`
	CreatedAt timestamp.Millis  `json:"created_at"`
	UpdatedAt timestamp.Millis  `json:"updated_at"`
	TrashedAt *timestamp.Millis `json:"trashed_at"`
	Version   uint64            `json:"version"`
	// The caller's role on the item: viewer, commenter, editor, manager or owner.
	Role Role `json:"role"`
}

// Share is an item shared with one user (schema DriveShare).
type Share struct {
	ItemID    id.ID            `json:"item_id"`
	UserID    id.ID            `json:"user_id"`
	Role      string           `json:"role"`
	SharedBy  id.ID            `json:"shared_by"`
	CreatedAt timestamp.Millis `json:"created_at"`
}

// The store's errors; routes.go maps each to its problem (drive_problem).
var (
	ErrNotFound      = errors.New("drive item was not found")
	ErrForbidden     = errors.New("the user's role does not allow this")
	ErrQuotaExceeded = errors.New("storage quota exceeded")
	ErrTooLarge      = errors.New("file too large")
)

// ConflictError is a conflict with another drive or item (409); Code is the problem code.
type ConflictError struct{ Code string }

func (e *ConflictError) Error() string { return "conflict: " + e.Code }

// UnprocessableError is a well-formed request that cannot be done (422); Code is the problem code.
type UnprocessableError struct{ Code string }

func (e *UnprocessableError) Error() string { return "unprocessable: " + e.Code }

// ValidationError is an invalid field (422 validation_failed).
type ValidationError struct{ Field string }

func (e *ValidationError) Error() string { return "invalid " + e.Field }

// VersionConflictError is a stale expected_version; Current is the record as it is now.
type VersionConflictError struct{ Current any }

func (*VersionConflictError) Error() string { return "stale version" }

func conflict(code string) error      { return &ConflictError{Code: code} }
func unprocessable(code string) error { return &UnprocessableError{Code: code} }
func invalid(field string) error      { return &ValidationError{Field: field} }

// Store holds the Drive repositories (drives, items, shares, trash, admin).
type Store struct{ db *db.Database }

func NewStore(database *db.Database) *Store { return &Store{db: database} }

// DB is the store's database, for the code that builds on the store (uploads, downloads, Save to Drive).
func (s *Store) DB() *db.Database { return s.db }

// change is a Drive change on the live hub (DriveChange). Each event goes only to the users who can see the drive;
// the clients patch their query caches. The workspace-changed event comes from the audit row of each change.
type change struct {
	kind    string
	driveID id.ID
	itemID  *id.ID
}

// A drive appeared, or the user gained access to it.
func driveCreated(driveID id.ID) change { return change{kind: "drive_created", driveID: driveID} }

// A drive was renamed, re-iconed or linked to another project.
func driveUpdated(driveID id.ID) change { return change{kind: "drive_updated", driveID: driveID} }

// The members of a drive changed.
func driveMembersChanged(driveID id.ID) change {
	return change{kind: "drive_members_changed", driveID: driveID}
}

// A drive went to the trash, or the user lost access to it.
func driveRemoved(driveID id.ID) change { return change{kind: "drive_removed", driveID: driveID} }

// An item appeared, changed, moved or was copied; clients patch the folder it is in.
func itemChanged(driveID, itemID id.ID) change {
	return change{kind: "item_changed", driveID: driveID, itemID: &itemID}
}

// An item left the drive or the user's view (moved away, or the user lost access).
func itemRemoved(driveID, itemID id.ID) change {
	return change{kind: "item_removed", driveID: driveID, itemID: &itemID}
}

func (c change) event() map[string]any {
	event := map[string]any{"type": c.kind, "drive_id": c.driveID.String()}
	if c.itemID != nil {
		event["item_id"] = c.itemID.String()
	}
	return event
}

// PublishItemChanged sends ItemChanged to recipients after the change committed. A failure is logged: the change
// stands, and the clients refetch when they reconnect. Exported for the upload and Save to Drive code, which
// announce a finished file.
func (s *Store) PublishItemChanged(ctx context.Context, workspaceID id.ID, recipients []id.ID, driveID, itemID id.ID) {
	s.publish(ctx, workspaceID, recipients, itemChanged(driveID, itemID))
}

func (s *Store) publish(ctx context.Context, workspaceID id.ID, recipients []id.ID, c change) {
	if len(recipients) == 0 {
		return
	}
	event := live.NewEvent{Recipients: live.Users(recipients...), Topic: "drive", Event: c.event()}
	if _, err := live.Of(s.db).Publish(context.WithoutCancel(ctx), workspaceID, []live.NewEvent{event}); err != nil {
		slog.Warn("could not publish a drive event", "error", err.Error())
	}
}
