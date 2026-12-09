package drive

// Who may do what in a drive. All Drive access checks live here: one Go function for "role of a user on an item"
// and one SQL fragment for "the items a user sees", the same pattern as the project access checks.
//
// A user's role on an item is the highest of: the owner of a personal drive (Owner); an explicit drive_members
// role; for a drive linked to a project, Editor for whoever sees the project (Manager for workspace owners and
// admins who see it), but nothing while the project is in the trash; and a drive_shares role on the item or an
// ancestor folder. Guests have no role. Workspace owners and admins get no role on other drives. A drive in the
// trash (deleted_at set) gives nobody a role.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// driveAccessRow is a drive row as far as access needs it.
type driveAccessRow struct {
	kind        string
	ownerUserID *id.ID
	projectID   *id.ID
}

func driveAccess(ctx context.Context, q db.Querier, workspaceID, driveID id.ID) (*driveAccessRow, error) {
	var row driveAccessRow
	err := q.QueryRowContext(ctx, "SELECT kind, owner_user_id, project_id FROM drives "+
		"WHERE id = $1 AND workspace_id = $2 AND deleted_at IS NULL", driveID, workspaceID).
		Scan(&row.kind, &row.ownerUserID, &row.projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// RoleOnDrive is the actor's role on the drive itself (not counting item shares), or RoleNone.
func RoleOnDrive(ctx context.Context, q db.Querier, workspaceID id.ID, actor *policy.Actor, driveID id.ID) (Role, error) {
	if actor.IsGuest() {
		return RoleNone, nil
	}
	drive, err := driveAccess(ctx, q, workspaceID, driveID)
	if err != nil || drive == nil {
		return RoleNone, err
	}
	return driveRole(ctx, q, actor, driveID, drive)
}

func driveRole(ctx context.Context, q db.Querier, actor *policy.Actor, driveID id.ID, drive *driveAccessRow) (Role, error) {
	if drive.kind == "personal" {
		if drive.ownerUserID != nil && *drive.ownerUserID == actor.UserID {
			return Owner, nil
		}
		return RoleNone, nil
	}
	var member *string
	err := q.QueryRowContext(ctx, "SELECT role FROM drive_members WHERE drive_id = $1 AND user_id = $2",
		driveID, actor.UserID).Scan(&member)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return RoleNone, err
	}
	sees := false
	if drive.projectID != nil {
		var seen db.Flag
		if err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE users.id = $1 AND "+
			access.DriveLinkedProjectSQL("$2", "users.id")+")", actor.UserID, *drive.projectID).Scan(&seen); err != nil {
			return RoleNone, err
		}
		sees = bool(seen)
	}
	return sharedDriveRole(actor, member, sees), nil
}

// sharedDriveRole is the actor's role on a live shared drive from its drive_members role and whether they see the
// drive's linked project.
func sharedDriveRole(actor *policy.Actor, member *string, seesProject bool) Role {
	if actor.IsGuest() {
		return RoleNone
	}
	role := RoleNone
	if member != nil {
		role = ParseRole(*member)
	}
	if !seesProject {
		return role
	}
	linked := Editor
	if actor.Role == policy.Owner || actor.Role == policy.Admin {
		linked = Manager
	}
	return max(role, linked)
}

// sharedDriveRoleColumns are the columns that give, for each row of drives in a query, what sharedDriveRole needs:
// the user's drive_members role (member_role) and whether they see the linked project (sees_project). userBind is
// the placeholder of the user id. One query for a list of drives, instead of one RoleOnDrive each.
func sharedDriveRoleColumns(userBind string) string {
	return fmt.Sprintf("(SELECT drive_members.role FROM drive_members WHERE drive_members.drive_id = drives.id "+
		"AND drive_members.user_id = %s) AS member_role, "+
		"CAST(CASE WHEN drives.project_id IS NOT NULL AND %s THEN 1 ELSE 0 END AS BIGINT) AS sees_project",
		userBind, access.DriveLinkedProjectSQL("drives.project_id", userBind))
}

// itemChainCTE is the item ($1) and its ancestors, from the item (depth 0) up to the drive root. The depth cap is
// defence in depth: a parent_id cycle (which a move refuses) must not hang a query.
const itemChainCTE = "WITH RECURSIVE chain(id, parent_id, depth) AS ( " +
	"SELECT id, parent_id, 0 FROM drive_items WHERE id = $1 " +
	"UNION ALL " +
	"SELECT parent.id, parent.parent_id, chain.depth + 1 FROM drive_items AS parent " +
	"JOIN chain ON parent.id = chain.parent_id WHERE chain.depth < 1000)"

func itemDrive(ctx context.Context, q db.Querier, workspaceID, itemID id.ID) (*id.ID, error) {
	var driveID id.ID
	err := q.QueryRowContext(ctx, "SELECT drive_id FROM drive_items WHERE id = $1 AND workspace_id = $2",
		itemID, workspaceID).Scan(&driveID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &driveID, nil
}

// RoleOnItem is the actor's role on the item: the highest of the drive role and every share on the item or an
// ancestor.
func RoleOnItem(ctx context.Context, q db.Querier, workspaceID id.ID, actor *policy.Actor, itemID id.ID) (Role, error) {
	if actor.IsGuest() {
		return RoleNone, nil
	}
	driveID, err := itemDrive(ctx, q, workspaceID, itemID)
	if err != nil || driveID == nil {
		return RoleNone, err
	}
	drive, err := driveAccess(ctx, q, workspaceID, *driveID)
	if err != nil || drive == nil {
		return RoleNone, err
	}
	role, err := driveRole(ctx, q, actor, *driveID, drive)
	if err != nil {
		return RoleNone, err
	}
	shares, err := texts(ctx, q, itemChainCTE+" SELECT drive_shares.role FROM drive_shares "+
		"JOIN chain ON chain.id = drive_shares.item_id WHERE drive_shares.user_id = $2", itemID, actor.UserID)
	if err != nil {
		return RoleNone, err
	}
	for _, share := range shares {
		role = max(role, ParseRole(share))
	}
	return role, nil
}

// ShareRoot is, for a user who reaches the item only through shares (no role on its drive), the highest ancestor,
// or the item itself, that is shared with them. Their path starts there (WriteRoot is for writes). nil when they
// have a role on the drive, or no share on the item or an ancestor.
func ShareRoot(ctx context.Context, q db.Querier, workspaceID id.ID, actor *policy.Actor, itemID id.ID) (*id.ID, error) {
	if actor.IsGuest() {
		return nil, nil
	}
	driveID, err := itemDrive(ctx, q, workspaceID, itemID)
	if err != nil || driveID == nil {
		return nil, err
	}
	roots, err := shareRoots(ctx, q, workspaceID, actor, []itemKey{{itemID, *driveID}})
	if err != nil {
		return nil, err
	}
	if root, ok := roots[itemID]; ok {
		return &root, nil
	}
	return nil, nil
}

// WriteRoot is ShareRoot for writes: for a user who may edit the item only through shares (no role on its drive,
// or one below Editor), the highest ancestor, or the item itself, that they have an editor share on. nil when they
// may edit the drive, or have no editor share on the item or an ancestor.
func WriteRoot(ctx context.Context, q db.Querier, workspaceID id.ID, actor *policy.Actor, itemID id.ID) (*id.ID, error) {
	if actor.IsGuest() {
		return nil, nil
	}
	driveID, err := itemDrive(ctx, q, workspaceID, itemID)
	if err != nil || driveID == nil {
		return nil, err
	}
	role, err := RoleOnDrive(ctx, q, workspaceID, actor, *driveID)
	if err != nil {
		return nil, err
	}
	if role.CanEdit() {
		return nil, nil
	}
	var root id.ID
	err = q.QueryRowContext(ctx, itemChainCTE+" SELECT chain.id FROM chain "+
		"JOIN drive_shares ON drive_shares.item_id = chain.id "+
		"WHERE drive_shares.user_id = $2 AND drive_shares.role = 'editor' "+
		"ORDER BY chain.depth DESC LIMIT 1", itemID, actor.UserID).Scan(&root)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &root, nil
}

// itemKey is an item and its drive.
type itemKey struct{ item, drive id.ID }

// shareRoots is ShareRoot for many items at once, in a bounded number of queries. It returns the items that have a
// share root, with that root. An item is left out when the user has a role on its drive, when its drive is in the
// trash, or when it has no share on it or an ancestor.
func shareRoots(ctx context.Context, q db.Querier, workspaceID id.ID, actor *policy.Actor, items []itemKey) (map[id.ID]id.ID, error) {
	roots := map[id.ID]id.ID{}
	if actor.IsGuest() || len(items) == 0 {
		return roots, nil
	}
	withRole := map[id.ID]bool{}
	var shareOnly []id.ID
	seen := map[id.ID]bool{}
	for _, key := range items {
		has, ok := withRole[key.drive]
		if !ok {
			role, err := RoleOnDrive(ctx, q, workspaceID, actor, key.drive)
			if err != nil {
				return nil, err
			}
			has = role != RoleNone
			withRole[key.drive] = has
		}
		if !has && !seen[key.item] {
			seen[key.item] = true
			shareOnly = append(shareOnly, key.item)
		}
	}
	for start := 0; start < len(shareOnly); start += 200 {
		batch := shareOnly[start:min(start+200, len(shareOnly))]
		builder := db.NewSqlBuilder("WITH RECURSIVE chain(origin, id, parent_id, depth) AS ( " +
			"SELECT id, id, parent_id, 0 FROM drive_items WHERE id IN (")
		list := builder.Separated(", ")
		for _, itemID := range batch {
			list.PushBind(itemID)
		}
		builder.Push(") UNION ALL " +
			"SELECT chain.origin, parent.id, parent.parent_id, chain.depth + 1 FROM drive_items AS parent " +
			"JOIN chain ON parent.id = chain.parent_id WHERE chain.depth < 1000) " +
			"SELECT chain.origin, chain.id FROM chain " +
			"JOIN drive_items AS origin_item ON origin_item.id = chain.origin " +
			"JOIN drives AS origin_drive ON origin_drive.id = origin_item.drive_id " +
			"AND origin_drive.deleted_at IS NULL " +
			"JOIN drive_shares ON drive_shares.item_id = chain.id AND drive_shares.user_id = ")
		builder.PushBind(actor.UserID)
		builder.Push(" ORDER BY chain.origin, chain.depth DESC")
		rows, err := q.QueryContext(ctx, builder.SQL(), builder.Args()...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var origin, root id.ID
			if err := rows.Scan(&origin, &root); err != nil {
				rows.Close()
				return nil, err
			}
			// Topmost first: keep the first row of each origin.
			if _, ok := roots[origin]; !ok {
				roots[origin] = root
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return roots, nil
}

// visibleItemsCTE is a WITH RECURSIVE clause that defines visible(item_id, role): every item the user sees, with a
// role they have on it. An item can appear in several rows (one per source of access); take the highest role.
// userIDBind is the SQL of the user's id, usually a placeholder such as $1; the caller binds it. Append a SELECT
// that reads visible. Guests, users outside the drive's workspace and drives in the trash see nothing. A folder's
// items come in through the drive roles or the share rows, as in RoleOnItem.
func visibleItemsCTE(userIDBind string) string {
	u := userIDBind
	linked := access.DriveLinkedProjectSQL("visible_drive.project_id", u)
	// The user is a non-guest member of the drive's workspace.
	member := fmt.Sprintf("EXISTS (SELECT 1 FROM memberships AS visible_member "+
		"WHERE visible_member.workspace_id = visible_drive.workspace_id "+
		"AND visible_member.user_id = %s AND visible_member.role <> 'guest')", u)
	return fmt.Sprintf("WITH RECURSIVE visible_shared(item_id, role) AS ( "+
		"SELECT drive_shares.item_id, drive_shares.role FROM drive_shares "+
		"JOIN drive_items AS visible_root ON visible_root.id = drive_shares.item_id "+
		"JOIN drives AS visible_drive ON visible_drive.id = visible_root.drive_id "+
		"WHERE drive_shares.user_id = %[1]s AND visible_drive.deleted_at IS NULL AND %[2]s "+
		"UNION "+
		"SELECT child.id, visible_shared.role FROM drive_items AS child "+
		"JOIN visible_shared ON child.parent_id = visible_shared.item_id), "+
		"visible(item_id, role) AS ( "+
		"SELECT drive_items.id, 'owner' FROM drive_items "+
		"JOIN drives AS visible_drive ON visible_drive.id = drive_items.drive_id "+
		"WHERE visible_drive.kind = 'personal' AND visible_drive.owner_user_id = %[1]s "+
		"AND visible_drive.deleted_at IS NULL AND %[2]s "+
		"UNION ALL "+
		"SELECT drive_items.id, drive_members.role FROM drive_items "+
		"JOIN drives AS visible_drive ON visible_drive.id = drive_items.drive_id "+
		"JOIN drive_members ON drive_members.drive_id = visible_drive.id AND drive_members.user_id = %[1]s "+
		"WHERE visible_drive.kind = 'shared' AND visible_drive.deleted_at IS NULL AND %[2]s "+
		"UNION ALL "+
		"SELECT drive_items.id, (CASE WHEN EXISTS (SELECT 1 FROM memberships AS visible_admin "+
		"WHERE visible_admin.workspace_id = visible_drive.workspace_id AND visible_admin.user_id = %[1]s "+
		"AND visible_admin.role IN ('owner', 'admin')) THEN 'manager' ELSE 'editor' END) "+
		"FROM drive_items "+
		"JOIN drives AS visible_drive ON visible_drive.id = drive_items.drive_id "+
		"WHERE visible_drive.kind = 'shared' AND visible_drive.project_id IS NOT NULL "+
		"AND visible_drive.deleted_at IS NULL "+
		"AND %[2]s AND %[3]s "+
		"UNION ALL "+
		"SELECT item_id, role FROM visible_shared) ", u, member, linked)
}

// VisibleItemIDs is the ids of the items the user sees, from visibleItemsCTE (for tests and the export).
func VisibleItemIDs(ctx context.Context, q db.Querier, userID id.ID) ([]id.ID, error) {
	return queryIDs(ctx, q, visibleItemsCTE("$1")+" SELECT DISTINCT item_id FROM visible", userID)
}

// Audience is every non-guest member of the workspace who has any role on the item.
func Audience(ctx context.Context, q db.Querier, workspaceID, itemID id.ID) ([]id.ID, error) {
	driveID, err := itemDrive(ctx, q, workspaceID, itemID)
	if err != nil || driveID == nil {
		return []id.ID{}, err
	}
	linked := access.DriveLinkedProjectSQL("drive_audience.project_id", "memberships.user_id")
	return queryIDs(ctx, q, itemChainCTE+" SELECT DISTINCT memberships.user_id FROM memberships "+
		"JOIN drives AS drive_audience ON drive_audience.id = $2 "+
		"WHERE memberships.workspace_id = $3 AND memberships.role <> 'guest' "+
		"AND drive_audience.workspace_id = $3 AND drive_audience.deleted_at IS NULL AND ( "+
		"(drive_audience.kind = 'personal' AND drive_audience.owner_user_id = memberships.user_id) "+
		"OR (drive_audience.kind = 'shared' AND EXISTS (SELECT 1 FROM drive_members "+
		"WHERE drive_members.drive_id = drive_audience.id "+
		"AND drive_members.user_id = memberships.user_id)) "+
		"OR EXISTS (SELECT 1 FROM drive_shares JOIN chain ON chain.id = drive_shares.item_id "+
		"WHERE drive_shares.user_id = memberships.user_id) "+
		"OR (drive_audience.kind = 'shared' AND drive_audience.project_id IS NOT NULL AND "+linked+"))",
		itemID, *driveID, workspaceID)
}

// driveAudience is every non-guest member who has a role on the drive itself (not through an item share).
func driveAudience(ctx context.Context, q db.Querier, workspaceID, driveID id.ID) ([]id.ID, error) {
	linked := access.DriveLinkedProjectSQL("drive_audience.project_id", "memberships.user_id")
	return queryIDs(ctx, q, "SELECT DISTINCT memberships.user_id FROM memberships "+
		"JOIN drives AS drive_audience ON drive_audience.id = $1 "+
		"WHERE memberships.workspace_id = $2 AND memberships.role <> 'guest' "+
		"AND drive_audience.workspace_id = $2 AND ( "+
		"(drive_audience.kind = 'personal' AND drive_audience.owner_user_id = memberships.user_id) "+
		"OR (drive_audience.kind = 'shared' AND EXISTS (SELECT 1 FROM drive_members "+
		"WHERE drive_members.drive_id = drive_audience.id AND drive_members.user_id = memberships.user_id)) "+
		"OR (drive_audience.kind = 'shared' AND drive_audience.project_id IS NOT NULL AND "+linked+"))",
		driveID, workspaceID)
}

// queryIDs is the ids of a one-column query; values that are not ids are left out.
func queryIDs(ctx context.Context, q db.Querier, query string, args ...any) ([]id.ID, error) {
	values, err := texts(ctx, q, query, args...)
	if err != nil {
		return nil, err
	}
	out := make([]id.ID, 0, len(values))
	for _, value := range values {
		if parsed, err := id.Parse(value); err == nil {
			out = append(out, parsed)
		}
	}
	return out, nil
}

// texts is the values of a one-column text query.
func texts(ctx context.Context, q db.Querier, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}
