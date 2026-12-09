package drive

// Personal and shared drives and the members of shared drives.

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const (
	driveColumns = "id, workspace_id, kind, owner_user_id, name, icon, project_id, created_by, created_at, " +
		"updated_at, deleted_at, version"
	driveNameLimit = 100
	iconLimit      = 64
)

// CreateDrive is a new shared drive.
type CreateDrive struct {
	Name      string
	Icon      *string
	ProjectID *id.ID
}

// UpdateDrive changes a shared drive. A nil Name leaves it; Icon and ProjectID: unset leaves the field, Set with a
// nil Value clears the icon or unlinks the project.
type UpdateDrive struct {
	ExpectedVersion uint64
	Name            *string
	Icon            httpx.Patch[string]
	ProjectID       httpx.Patch[id.ID]
}

// MemberRole is a role a member of a shared drive can have: manager, editor, commenter or viewer.
type MemberRole string

// Actor is the non-guest member behind a request. A user outside the workspace gets ErrNotFound, a guest
// ErrForbidden.
func (s *Store) Actor(ctx context.Context, workspaceID, userID id.ID) (*policy.Actor, error) {
	actor, err := access.ChatActor(ctx, s.db.Pool(), workspaceID, userID)
	switch {
	case err != nil:
		return nil, err
	case actor == nil:
		return nil, ErrNotFound
	case actor.IsGuest():
		return nil, ErrForbidden
	}
	return actor, nil
}

// Personal is the actor's personal drive, created on first use.
func (s *Store) Personal(ctx context.Context, workspaceID id.ID, actor *policy.Actor) (Drive, error) {
	drive, err := personalRow(ctx, s.db.Pool(), workspaceID, actor.UserID)
	if err != nil {
		return Drive{}, err
	}
	if drive != nil {
		drive.Role = Owner
		return *drive, nil
	}
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Drive{}, err
	}
	defer tx.Rollback()
	// Two first requests can race: the unique index lets one insert and the other read.
	if _, err := tx.ExecContext(ctx, "INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, "+
		"created_at, updated_at, version) VALUES ($1, $2, 'personal', $3, $3, $4, $4, 0) ON CONFLICT DO NOTHING",
		id.New(), workspaceID, actor.UserID, now); err != nil {
		return Drive{}, err
	}
	drive, err = personalRow(ctx, tx, workspaceID, actor.UserID)
	if err != nil {
		return Drive{}, err
	}
	if err := tx.Commit(); err != nil {
		return Drive{}, err
	}
	if drive == nil {
		return Drive{}, ErrNotFound
	}
	drive.Role = Owner
	return *drive, nil
}

// Drives is the personal drive, then the shared drives the actor has a role on, by name.
func (s *Store) Drives(ctx context.Context, workspaceID id.ID, actor *policy.Actor) ([]Drive, error) {
	personal, err := s.Personal(ctx, workspaceID, actor)
	if err != nil {
		return nil, err
	}
	drives := []Drive{personal}
	// The roles come with the rows: one query, however many shared drives the workspace has.
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT "+driveColumns+", "+sharedDriveRoleColumns("$2")+
		" FROM drives WHERE workspace_id = $1 AND kind = 'shared' AND deleted_at IS NULL ORDER BY lower(name), id",
		workspaceID, actor.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var drive Drive
		var member *string
		var sees int64
		if err := rows.Scan(append(driveFields(&drive), &member, &sees)...); err != nil {
			return nil, err
		}
		if role := sharedDriveRole(actor, member, sees != 0); role != RoleNone {
			drive.Role = role
			drives = append(drives, drive)
		}
	}
	return drives, rows.Err()
}

// CreateShared creates a shared drive; the creator becomes its manager.
func (s *Store) CreateShared(ctx context.Context, workspaceID id.ID, actor *policy.Actor, create CreateDrive,
	requestID string) (Drive, error) {
	name, err := driveName(create.Name)
	if err != nil {
		return Drive{}, err
	}
	var icon *string
	if create.Icon != nil {
		value, err := driveIcon(*create.Icon)
		if err != nil {
			return Drive{}, err
		}
		icon = &value
	}
	driveID, now := id.New(), timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Drive{}, err
	}
	defer tx.Rollback()
	if create.ProjectID != nil {
		if err := checkLink(ctx, tx, workspaceID, actor, *create.ProjectID, nil); err != nil {
			return Drive{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO drives (id, workspace_id, kind, name, icon, project_id, created_by, "+
		"created_at, updated_at, version) VALUES ($1, $2, 'shared', $3, $4, $5, $6, $7, $7, 0)",
		driveID, workspaceID, name, icon, create.ProjectID, actor.UserID, now); err != nil {
		return Drive{}, mapProjectTaken(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO drive_members (drive_id, user_id, role, added_by, created_at) "+
		"VALUES ($1, $2, 'manager', $2, $3)", driveID, actor.UserID, now); err != nil {
		return Drive{}, err
	}
	if err := recordDrive(ctx, tx, workspaceID, actor, "drive.created", driveID, requestID,
		map[string]any{"project_id": create.ProjectID}, now); err != nil {
		return Drive{}, err
	}
	recipients, err := driveAudience(ctx, tx, workspaceID, driveID)
	if err != nil {
		return Drive{}, err
	}
	drive, err := driveRow(ctx, tx, workspaceID, driveID)
	if err != nil {
		return Drive{}, err
	}
	if err := tx.Commit(); err != nil {
		return Drive{}, err
	}
	s.publish(ctx, workspaceID, recipients, driveCreated(driveID))
	if drive == nil {
		return Drive{}, ErrNotFound
	}
	drive.Role = Manager
	return *drive, nil
}

// Update renames a shared drive, sets its icon or links it to a project (or unlinks it). It needs the manager
// role; admin is a workspace owner or admin acting through the admin routes (see requireManager).
func (s *Store) Update(ctx context.Context, workspaceID id.ID, actor *policy.Actor, driveID id.ID, update UpdateDrive,
	requestID string, admin bool) (Drive, error) {
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Drive{}, err
	}
	defer tx.Rollback()
	role, err := requireManager(ctx, tx, workspaceID, actor, driveID, admin)
	if err != nil {
		return Drive{}, err
	}
	current, err := driveRow(ctx, tx, workspaceID, driveID)
	if err != nil {
		return Drive{}, err
	}
	if current == nil {
		return Drive{}, ErrNotFound
	}
	if current.Kind != "shared" {
		return Drive{}, invalid("drive")
	}
	if update.ExpectedVersion != current.Version {
		shown := *current
		shown.Role = role
		return Drive{}, &VersionConflictError{Current: shown}
	}
	newName := current.Name
	if update.Name != nil {
		value, err := driveName(*update.Name)
		if err != nil {
			return Drive{}, err
		}
		newName = &value
	}
	newIcon := current.Icon
	if update.Icon.Set {
		newIcon = nil
		if update.Icon.Value != nil {
			value, err := driveIcon(*update.Icon.Value)
			if err != nil {
				return Drive{}, err
			}
			newIcon = &value
		}
	}
	newProject := current.ProjectID
	if update.ProjectID.Set {
		newProject = update.ProjectID.Value
	}
	if newProject != nil && (current.ProjectID == nil || *current.ProjectID != *newProject) {
		if err := checkLink(ctx, tx, workspaceID, actor, *newProject, &driveID); err != nil {
			return Drive{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE drives SET name = $1, icon = $2, project_id = $3, updated_at = $4, "+
		"version = version + 1 WHERE id = $5 AND workspace_id = $6 AND version = $7",
		newName, newIcon, newProject, now, driveID, workspaceID, int64(update.ExpectedVersion)); err != nil {
		return Drive{}, mapProjectTaken(err)
	}
	if err := recordDrive(ctx, tx, workspaceID, actor, "drive.updated", driveID, requestID,
		map[string]any{"project_id": newProject}, now); err != nil {
		return Drive{}, err
	}
	// Linking or unlinking a project changes who sees the drive: tell both the old and the new audience.
	recipients, err := driveAudience(ctx, tx, workspaceID, driveID)
	if err != nil {
		return Drive{}, err
	}
	drive, err := driveRow(ctx, tx, workspaceID, driveID)
	if err != nil {
		return Drive{}, err
	}
	if drive == nil {
		return Drive{}, ErrNotFound
	}
	if !sameID(drive.ProjectID, current.ProjectID) {
		// Read before the commit: nothing after it may fail the request.
		unlinked, err := usersOfUnlinked(ctx, tx, workspaceID, current)
		if err != nil {
			return Drive{}, err
		}
		recipients = uniqueIDs(append(recipients, unlinked...))
	}
	if err := tx.Commit(); err != nil {
		return Drive{}, err
	}
	shown := *drive
	shown.Role = role
	s.publish(ctx, workspaceID, recipients, driveUpdated(driveID))
	return shown, nil
}

// SetMember sets the role of a member of a shared drive; a nil role removes the member (nil Member). It needs the
// manager role (admin: see requireManager).
func (s *Store) SetMember(ctx context.Context, workspaceID id.ID, actor *policy.Actor, driveID, userID id.ID,
	role *MemberRole, requestID string, admin bool) (*Member, error) {
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := requireManager(ctx, tx, workspaceID, actor, driveID, admin); err != nil {
		return nil, err
	}
	var kind string
	err = tx.QueryRowContext(ctx, "SELECT kind FROM drives WHERE id = $1 AND workspace_id = $2", driveID,
		workspaceID).Scan(&kind)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if kind != "shared" {
		return nil, invalid("drive")
	}
	// The drive keeps a manager: the last one cannot leave or step down.
	if role == nil || *role != "manager" {
		var managers int64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM drive_members WHERE drive_id = $1 "+
			"AND role = 'manager' AND user_id <> $2", driveID, userID).Scan(&managers); err != nil {
			return nil, err
		}
		var isManager db.Flag
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM drive_members WHERE drive_id = $1 "+
			"AND user_id = $2 AND role = 'manager')", driveID, userID).Scan(&isManager); err != nil {
			return nil, err
		}
		if bool(isManager) && managers == 0 {
			return nil, conflict("last_manager")
		}
	}
	if role == nil {
		result, err := tx.ExecContext(ctx, "DELETE FROM drive_members WHERE drive_id = $1 AND user_id = $2",
			driveID, userID)
		if err != nil {
			return nil, err
		}
		if removed, err := result.RowsAffected(); err != nil {
			return nil, err
		} else if removed == 0 {
			return nil, ErrNotFound
		}
		if err := recordDrive(ctx, tx, workspaceID, actor, "drive.member_removed", driveID, requestID,
			map[string]any{"user_id": userID}, now); err != nil {
			return nil, err
		}
		recipients, err := driveAudience(ctx, tx, workspaceID, driveID)
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		// The removed user may keep access through the project; the event is right either way, as the client
		// refetches the drive list.
		s.publish(ctx, workspaceID, uniqueIDs(append(recipients, userID)), driveMembersChanged(driveID))
		return nil, nil
	}
	// Only non-guest members of this workspace can be members of a drive.
	target, err := access.Actor(ctx, tx, workspaceID, userID)
	if err != nil {
		return nil, err
	}
	if target == nil {
		return nil, invalid("user_id")
	}
	existing, err := memberRow(ctx, tx, driveID, userID)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO drive_members (drive_id, user_id, role, added_by, created_at) "+
		"VALUES ($1, $2, $3, $4, $5) ON CONFLICT (drive_id, user_id) DO UPDATE SET role = excluded.role",
		driveID, userID, string(*role), actor.UserID, now); err != nil {
		return nil, err
	}
	if existing == nil {
		if err := notifyShared(ctx, tx, workspaceID, userID, actor, noticeDrive(driveID), now); err != nil {
			return nil, err
		}
	}
	if err := recordDrive(ctx, tx, workspaceID, actor, "drive.member_set", driveID, requestID,
		map[string]any{"user_id": userID, "role": string(*role)}, now); err != nil {
		return nil, err
	}
	member, err := memberRow(ctx, tx, driveID, userID)
	if err != nil {
		return nil, err
	}
	recipients, err := driveAudience(ctx, tx, workspaceID, driveID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.publish(ctx, workspaceID, recipients, driveMembersChanged(driveID))
	if member == nil {
		return nil, ErrNotFound
	}
	return member, nil
}

// Members is the members of a drive, managers first. Any role on the drive may read them.
func (s *Store) Members(ctx context.Context, workspaceID id.ID, actor *policy.Actor, driveID id.ID) ([]Member, error) {
	pool := s.db.Pool()
	role, err := RoleOnDrive(ctx, pool, workspaceID, actor, driveID)
	if err != nil {
		return nil, err
	}
	if role == RoleNone {
		return nil, ErrNotFound
	}
	return members(ctx, pool, driveID)
}

func members(ctx context.Context, q db.Querier, driveID id.ID) ([]Member, error) {
	rows, err := q.QueryContext(ctx, "SELECT drive_id, user_id, role, added_by, created_at FROM drive_members "+
		"WHERE drive_id = $1 ORDER BY CASE role WHEN 'manager' THEN 0 WHEN 'editor' THEN 1 "+
		"WHEN 'commenter' THEN 2 ELSE 3 END, created_at, user_id", driveID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Member{}
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.DriveID, &m.UserID, &m.Role, &m.AddedBy, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// TrashDrive deletes a shared drive: it disappears at once and the retention purge deletes its files after 30 days.
// It needs the manager role.
func (s *Store) TrashDrive(ctx context.Context, workspaceID id.ID, actor *policy.Actor, driveID id.ID,
	expectedVersion uint64, requestID string) error {
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	role, err := requireManager(ctx, tx, workspaceID, actor, driveID, false)
	if err != nil {
		return err
	}
	current, err := driveRow(ctx, tx, workspaceID, driveID)
	if err != nil {
		return err
	}
	if current == nil {
		return ErrNotFound
	}
	if current.Kind != "shared" {
		return invalid("drive")
	}
	if expectedVersion != current.Version {
		shown := *current
		shown.Role = role
		return &VersionConflictError{Current: shown}
	}
	// Who sees the drive is decided before it goes: nobody has a role on a trashed drive. Share holders lose the
	// shared items too.
	recipients, err := driveAudience(ctx, tx, workspaceID, driveID)
	if err != nil {
		return err
	}
	holders, err := shareHolders(ctx, tx, driveID)
	if err != nil {
		return err
	}
	recipients = uniqueIDs(append(recipients, holders...))
	// There is no restore: the retention purge deletes the drive and its files 30 days later. The project is free
	// for a new drive at once, and the pending uploads expire now, so the hourly job aborts their staging (no
	// storage call runs in a write transaction).
	if _, err := tx.ExecContext(ctx, "UPDATE drive_uploads SET expires_at = $1, lease_until = NULL "+
		"WHERE drive_id = $2 AND item_id IS NULL", now, driveID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE drives SET deleted_at = $1, updated_at = $1, project_id = NULL, "+
		"version = version + 1 WHERE id = $2 AND workspace_id = $3 AND version = $4",
		now, driveID, workspaceID, int64(expectedVersion)); err != nil {
		return err
	}
	if err := recordDrive(ctx, tx, workspaceID, actor, "drive.trashed", driveID, requestID, map[string]any{},
		now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.publish(ctx, workspaceID, recipients, driveRemoved(driveID))
	return nil
}

// usersOfUnlinked is everyone who had access through the project the drive was linked to before the update.
func usersOfUnlinked(ctx context.Context, q db.Querier, workspaceID id.ID, before *Drive) ([]id.ID, error) {
	if before.ProjectID == nil {
		return nil, nil
	}
	return queryIDs(ctx, q, "SELECT memberships.user_id FROM memberships WHERE memberships.workspace_id = $1 "+
		"AND memberships.role <> 'guest' AND "+access.DriveLinkedProjectSQL("$2", "memberships.user_id"),
		workspaceID, *before.ProjectID)
}

// requireManager is the actor's role on the drive, which must allow managing it. No role at all is ErrNotFound, so
// a drive the user cannot see stays hidden.
//
// admin: the caller is a workspace owner or admin acting through the admin routes. The drive must be a live shared
// drive of the workspace; no membership is needed, and the role that comes back (RoleNone without one) is what the
// admin really has on the content, which these powers do not change.
func requireManager(ctx context.Context, q db.Querier, workspaceID id.ID, actor *policy.Actor, driveID id.ID,
	admin bool) (Role, error) {
	role, err := RoleOnDrive(ctx, q, workspaceID, actor, driveID)
	if err != nil {
		return RoleNone, err
	}
	if admin {
		var live db.Flag
		if err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM drives WHERE id = $1 AND workspace_id = $2 "+
			"AND kind = 'shared' AND deleted_at IS NULL)", driveID, workspaceID).Scan(&live); err != nil {
			return RoleNone, err
		}
		if !live {
			return RoleNone, ErrNotFound
		}
		return role, nil
	}
	switch {
	case role == RoleNone:
		return RoleNone, ErrNotFound
	case !role.CanManage():
		return RoleNone, ErrForbidden
	}
	return role, nil
}

// checkLink: a project can be linked when the actor sees it and no other drive holds it.
func checkLink(ctx context.Context, q db.Querier, workspaceID id.ID, actor *policy.Actor, projectID id.ID,
	driveID *id.ID) error {
	var sees db.Flag
	if err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM projects WHERE id = $1 AND workspace_id = $2 "+
		"AND deleted_at IS NULL AND "+access.ScopeOf(actor).Project("projects.id")+")", projectID, workspaceID).
		Scan(&sees); err != nil {
		return err
	}
	if !sees {
		return invalid("project_id")
	}
	var taken db.Flag
	if err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM drives WHERE project_id = $1 "+
		"AND deleted_at IS NULL AND id IS DISTINCT FROM $2)", projectID, driveID).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return conflict("project_has_drive")
	}
	return nil
}

// mapProjectTaken: a unique violation on drives.project_id that slipped past checkLink (a race) is the same
// conflict.
func mapProjectTaken(err error) error {
	if db.IsUniqueViolation(err) {
		return conflict("project_has_drive")
	}
	return err
}

// textValue is value trimmed when it is not empty, has at most limit characters and no control character.
func textValue(value string, limit int, field string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || utf8.RuneCountInString(value) > limit || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return "", invalid(field)
	}
	return value, nil
}

func driveName(value string) (string, error) { return textValue(value, driveNameLimit, "name") }
func driveIcon(value string) (string, error) { return textValue(value, iconLimit, "icon") }

func recordDrive(ctx context.Context, tx *sql.Tx, workspaceID id.ID, actor *policy.Actor, action string, driveID id.ID,
	requestID string, metadata map[string]any, now timestamp.Millis) error {
	return audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actor.UserID, Action: action,
		Outcome: audit.Success, ResourceType: "drive", ResourceID: &driveID, RequestID: requestID,
		Metadata: metadata, Now: now})
}

func driveFields(d *Drive) []any {
	return []any{&d.ID, &d.WorkspaceID, &d.Kind, &d.OwnerUserID, &d.Name, &d.Icon, &d.ProjectID, &d.CreatedBy,
		&d.CreatedAt, &d.UpdatedAt, &d.DeletedAt, &d.Version}
}

func scanDrive(row *sql.Row) (*Drive, error) {
	var d Drive
	if err := row.Scan(driveFields(&d)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &d, nil
}

func driveRow(ctx context.Context, q db.Querier, workspaceID, driveID id.ID) (*Drive, error) {
	return scanDrive(q.QueryRowContext(ctx, "SELECT "+driveColumns+" FROM drives WHERE id = $1 AND workspace_id = $2",
		driveID, workspaceID))
}

// personalRow is the live personal drive of a user. A person who is added to the workspace again gets the old
// drive back when nobody deleted it as an orphan; after an admin deleted it, the next request creates a fresh,
// empty one.
func personalRow(ctx context.Context, q db.Querier, workspaceID, userID id.ID) (*Drive, error) {
	return scanDrive(q.QueryRowContext(ctx, "SELECT "+driveColumns+" FROM drives WHERE workspace_id = $1 "+
		"AND kind = 'personal' AND owner_user_id = $2 AND deleted_at IS NULL", workspaceID, userID))
}

func memberRow(ctx context.Context, q db.Querier, driveID, userID id.ID) (*Member, error) {
	var m Member
	err := q.QueryRowContext(ctx, "SELECT drive_id, user_id, role, added_by, created_at FROM drive_members "+
		"WHERE drive_id = $1 AND user_id = $2", driveID, userID).
		Scan(&m.DriveID, &m.UserID, &m.Role, &m.AddedBy, &m.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

func sameID(a, b *id.ID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// uniqueIDs is ids sorted with each id once.
func uniqueIDs(ids []id.ID) []id.ID {
	slices.SortFunc(ids, func(a, b id.ID) int { return strings.Compare(a.String(), b.String()) })
	return slices.Compact(ids)
}
