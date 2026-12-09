package drive

// Admin management of drives: the shared drives of a workspace, and the personal drives of members who left
// (orphans), which an admin transfers or deletes.
//
// These powers never give access to content: access.go still decides who sees an item. The routes are for
// workspace owners and admins. Settings and member changes of a shared drive are the code of drives.go, run with
// its admin override. Every write takes a workspace transaction; the events go out after the commit.

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// AdminDrive is a shared drive in the admin list (schema AdminDriveRecord).
type AdminDrive struct {
	ID        id.ID   `json:"id"`
	Name      *string `json:"name"`
	Icon      *string `json:"icon"`
	ProjectID *id.ID  `json:"project_id"`
	Members   int64   `json:"members"`
	// The sum of the sizes of all files, the trashed ones included.
	ByteSize  int64            `json:"byte_size"`
	Version   uint64           `json:"version"`
	CreatedAt timestamp.Millis `json:"created_at"`
}

// Orphan is the personal drive of a user who left the workspace (schema DriveOrphanRecord).
type Orphan struct {
	DriveID     id.ID `json:"drive_id"`
	OwnerUserID id.ID `json:"owner_user_id"`
	// The owner's last known name and email.
	OwnerName  string           `json:"owner_name"`
	OwnerEmail string           `json:"owner_email"`
	ByteSize   int64            `json:"byte_size"`
	CreatedAt  timestamp.Millis `json:"created_at"`
}

// TransferTarget is where the content of an orphan goes: exactly one of User (a new folder named after the leaver
// in this member's My Drive) and Drive (the root of this shared drive).
type TransferTarget struct {
	User  *id.ID
	Drive *id.ID
}

// SharedDrives is the live shared drives with their member counts and sizes: one grouped query for the sizes.
func (s *Store) SharedDrives(ctx context.Context, workspaceID id.ID) ([]AdminDrive, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT d.id, d.name, d.icon, d.project_id, d.version, d.created_at, "+
		"(SELECT COUNT(*) FROM drive_members m WHERE m.drive_id = d.id) AS members, "+
		"COALESCE(sizes.bytes, 0) AS bytes FROM drives d "+
		"LEFT JOIN (SELECT drive_id, CAST(SUM(byte_size) AS BIGINT) AS bytes FROM drive_items "+
		"WHERE workspace_id = $1 AND kind <> 'folder' GROUP BY drive_id) sizes ON sizes.drive_id = d.id "+
		"WHERE d.workspace_id = $1 AND d.kind = 'shared' AND d.deleted_at IS NULL "+
		"ORDER BY lower(d.name), d.id", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	drives := []AdminDrive{}
	for rows.Next() {
		var d AdminDrive
		if err := rows.Scan(&d.ID, &d.Name, &d.Icon, &d.ProjectID, &d.Version, &d.CreatedAt, &d.Members,
			&d.ByteSize); err != nil {
			return nil, err
		}
		drives = append(drives, d)
	}
	return drives, rows.Err()
}

// Orphans is the personal drives of this workspace whose owner is no longer a member of it, or is a guest now.
func (s *Store) Orphans(ctx context.Context, workspaceID id.ID) ([]Orphan, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT d.id, d.owner_user_id, d.created_at, u.display_name, u.email, "+
		"COALESCE(sizes.bytes, 0) AS bytes FROM drives d JOIN users u ON u.id = d.owner_user_id "+
		"LEFT JOIN (SELECT drive_id, CAST(SUM(byte_size) AS BIGINT) AS bytes FROM drive_items "+
		"WHERE workspace_id = $1 AND kind <> 'folder' GROUP BY drive_id) sizes ON sizes.drive_id = d.id "+
		"WHERE d.workspace_id = $1 AND d.kind = 'personal' AND d.deleted_at IS NULL "+
		"AND NOT EXISTS (SELECT 1 FROM memberships WHERE memberships.workspace_id = $1 "+
		"AND memberships.user_id = d.owner_user_id AND memberships.role <> 'guest') "+
		"ORDER BY lower(u.display_name), d.id", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	orphans := []Orphan{}
	for rows.Next() {
		var o Orphan
		if err := rows.Scan(&o.DriveID, &o.OwnerUserID, &o.CreatedAt, &o.OwnerName, &o.OwnerEmail,
			&o.ByteSize); err != nil {
			return nil, err
		}
		orphans = append(orphans, o)
	}
	return orphans, rows.Err()
}

// Transfer moves everything of an orphan drive to target and removes the orphan drive. One transaction with
// set-based statements: a rare admin action, as for trash. Shares stay, as the items keep their ids.
func (s *Store) Transfer(ctx context.Context, workspaceID id.ID, actor *policy.Actor, orphanID id.ID,
	target TransferTarget, requestID string) error {
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	owner, err := orphanOwner(ctx, tx, workspaceID, orphanID)
	if err != nil {
		return err
	}
	// Read before the items move.
	holders, err := shareHolders(ctx, tx, orphanID)
	if err != nil {
		return err
	}
	// The deepest item of the orphan drive; its subtree gets a new parent at depth 0 (a shared drive) or 1 (the
	// folder of the leaver).
	var height int64
	if err := tx.QueryRowContext(ctx, "WITH RECURSIVE sub(id, depth) AS ( "+
		"SELECT id, 1 FROM drive_items WHERE drive_id = $1 AND parent_id IS NULL "+
		"UNION ALL SELECT child.id, sub.depth + 1 FROM drive_items AS child "+
		"JOIN sub ON child.parent_id = sub.id WHERE sub.depth < 1000) "+
		"SELECT CAST(COALESCE(MAX(depth), 0) AS BIGINT) FROM sub", orphanID).Scan(&height); err != nil {
		return err
	}
	var targetDrive id.ID
	var newParent *id.ID
	var notified []id.ID
	if target.User != nil {
		userID := *target.User
		// Only a current non-guest member has a My Drive to receive it.
		member, err := access.Actor(ctx, tx, workspaceID, userID)
		if err != nil {
			return err
		}
		if member == nil {
			return invalid("to")
		}
		if 1+height > MaxDepth {
			return unprocessable("too_deep")
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, "+
			"created_at, updated_at, version) VALUES ($1, $2, 'personal', $3, $3, $4, $4, 0) ON CONFLICT DO NOTHING",
			id.New(), workspaceID, userID, now); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, "SELECT id FROM drives WHERE workspace_id = $1 AND kind = 'personal' "+
			"AND owner_user_id = $2 AND deleted_at IS NULL", workspaceID, userID).Scan(&targetDrive); err != nil {
			return err
		}
		name, err := UniqueName(ctx, tx, targetDrive, nil, leaverFolderName(owner.displayName, owner.email), false)
		if err != nil {
			return err
		}
		folder := id.New()
		if _, err := tx.ExecContext(ctx, "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, "+
			"name_key, created_by, updated_by, created_at, updated_at, version) "+
			"VALUES ($1, $2, $3, NULL, 'folder', $4, $5, $6, $6, $7, $7, 0)",
			folder, workspaceID, targetDrive, name, NameKey(name), actor.UserID, now); err != nil {
			return err
		}
		newParent, notified = &folder, []id.ID{userID}
	} else {
		driveID := *target.Drive
		var live db.Flag
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM drives WHERE id = $1 AND workspace_id = $2 "+
			"AND kind = 'shared' AND deleted_at IS NULL)", driveID, workspaceID).Scan(&live); err != nil {
			return err
		}
		if !live {
			return invalid("to")
		}
		if height > MaxDepth {
			return unprocessable("too_deep")
		}
		if notified, err = driveAudience(ctx, tx, workspaceID, driveID); err != nil {
			return err
		}
		targetDrive = driveID
	}
	if newParent != nil {
		// The names are unique in the orphan root already, so they stay unique in the new folder.
		if _, err := tx.ExecContext(ctx, "UPDATE drive_items SET drive_id = $1, parent_id = $2, updated_by = $3, "+
			"updated_at = $4, version = version + 1 WHERE drive_id = $5 AND parent_id IS NULL AND workspace_id = $6",
			targetDrive, *newParent, actor.UserID, now, orphanID, workspaceID); err != nil {
			return err
		}
	} else if err := moveOrphanRoots(ctx, tx, workspaceID, actor, orphanID, targetDrive, now); err != nil {
		return err
	}
	// Every descendant follows its root into the new drive: one statement.
	if _, err := tx.ExecContext(ctx, "UPDATE drive_items SET drive_id = $1 WHERE drive_id = $2 AND workspace_id = $3",
		targetDrive, orphanID, workspaceID); err != nil {
		return err
	}
	notified = uniqueIDs(append(notified, holders...))
	if err := retireOrphan(ctx, tx, workspaceID, orphanID, now, false); err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actor.UserID, Action: "drive.transferred",
		Outcome: audit.Success, ResourceType: "drive", ResourceID: &orphanID, RequestID: requestID,
		Metadata: map[string]any{"owner_user_id": owner.userID, "to_user_id": target.User,
			"to_drive_id": targetDrive, "folder_id": newParent}, Now: now}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if newParent != nil {
		s.publish(ctx, workspaceID, notified, itemChanged(targetDrive, *newParent))
	} else {
		s.publish(ctx, workspaceID, notified, driveUpdated(targetDrive))
	}
	return nil
}

// moveOrphanRoots moves the roots of an orphan drive into the root of a shared drive, which holds names of its own.
// One statement moves every live root whose name is free there; the few that collide get a free name one by one.
func moveOrphanRoots(ctx context.Context, tx *sql.Tx, workspaceID id.ID, actor *policy.Actor, orphanID,
	targetDrive id.ID, now timestamp.Millis) error {
	if _, err := tx.ExecContext(ctx, "UPDATE drive_items SET drive_id = $1, updated_by = $2, updated_at = $3, "+
		"version = version + 1 WHERE drive_id = $4 AND parent_id IS NULL AND trashed_at IS NULL "+
		"AND workspace_id = $5 AND NOT EXISTS (SELECT 1 FROM drive_items AS taken "+
		"WHERE taken.drive_id = $1 AND taken.parent_id IS NULL AND taken.trashed_at IS NULL "+
		"AND taken.name_key = drive_items.name_key)",
		targetDrive, actor.UserID, now, orphanID, workspaceID); err != nil {
		return err
	}
	type root struct {
		id         id.ID
		name, kind string
	}
	rows, err := tx.QueryContext(ctx, "SELECT id, name, kind FROM drive_items WHERE drive_id = $1 "+
		"AND parent_id IS NULL AND trashed_at IS NULL AND workspace_id = $2 ORDER BY id", orphanID, workspaceID)
	if err != nil {
		return err
	}
	var roots []root
	for rows.Next() {
		var r root
		if err := rows.Scan(&r.id, &r.name, &r.kind); err != nil {
			rows.Close()
			return err
		}
		roots = append(roots, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range roots {
		name, err := UniqueName(ctx, tx, targetDrive, nil, r.name, r.kind != "folder")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE drive_items SET drive_id = $1, name = $2, name_key = $3, "+
			"updated_by = $4, updated_at = $5, version = version + 1 WHERE id = $6",
			targetDrive, name, NameKey(name), actor.UserID, now, r.id); err != nil {
			return err
		}
	}
	// Trashed roots are in no sibling index: they keep their names.
	_, err = tx.ExecContext(ctx, "UPDATE drive_items SET drive_id = $1, updated_by = $2, updated_at = $3, "+
		"version = version + 1 WHERE drive_id = $4 AND parent_id IS NULL AND workspace_id = $5",
		targetDrive, actor.UserID, now, orphanID, workspaceID)
	return err
}

// DeleteOrphan deletes an orphan drive: it and its content disappear at once (access needs a live drive), and the
// retention purge removes the rows and the blob references in chunks later.
func (s *Store) DeleteOrphan(ctx context.Context, workspaceID id.ID, actor *policy.Actor, orphanID id.ID,
	requestID string) error {
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	owner, err := orphanOwner(ctx, tx, workspaceID, orphanID)
	if err != nil {
		return err
	}
	holders, err := shareHolders(ctx, tx, orphanID)
	if err != nil {
		return err
	}
	if err := retireOrphan(ctx, tx, workspaceID, orphanID, now, true); err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actor.UserID, Action: "drive.orphan_deleted",
		Outcome: audit.Success, ResourceType: "drive", ResourceID: &orphanID, RequestID: requestID,
		Metadata: map[string]any{"owner_user_id": owner.userID}, Now: now}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Share holders lose the shared items.
	s.publish(ctx, workspaceID, holders, driveRemoved(orphanID))
	return nil
}

// shareHolders is the users who hold a share on an item that is in driveID (read before the items move).
func shareHolders(ctx context.Context, q db.Querier, driveID id.ID) ([]id.ID, error) {
	return queryIDs(ctx, q, "SELECT DISTINCT user_id FROM drive_shares WHERE item_id IN "+
		"(SELECT id FROM drive_items WHERE drive_id = $1)", driveID)
}

type orphanOwnerRow struct {
	userID             id.ID
	displayName, email string
}

// orphanOwner is the owner of a live personal drive whose owner left the workspace or is a guest now; anything
// else is ErrNotFound, so a drive of another workspace or of a current member cannot be reached.
func orphanOwner(ctx context.Context, q db.Querier, workspaceID, driveID id.ID) (orphanOwnerRow, error) {
	var owner orphanOwnerRow
	err := q.QueryRowContext(ctx, "SELECT u.id, u.display_name, u.email FROM drives d "+
		"JOIN users u ON u.id = d.owner_user_id "+
		"WHERE d.id = $1 AND d.workspace_id = $2 AND d.kind = 'personal' AND d.deleted_at IS NULL "+
		"AND NOT EXISTS (SELECT 1 FROM memberships WHERE memberships.workspace_id = $2 "+
		"AND memberships.user_id = d.owner_user_id AND memberships.role <> 'guest')", driveID, workspaceID).
		Scan(&owner.userID, &owner.displayName, &owner.email)
	if errors.Is(err, sql.ErrNoRows) {
		return owner, ErrNotFound
	}
	return owner, err
}

// retireOrphan takes the orphan drive out of use. Its pending uploads expire now, so the hourly job aborts their
// storage (no storage call runs in a write transaction). The row is deleted at once only when no upload row refers
// to it (the delete would cascade them and lose the staging keys); else, and always for keepContent, it gets
// deleted_at and the purge removes it, with its items, in chunks.
func retireOrphan(ctx context.Context, tx *sql.Tx, workspaceID, driveID id.ID, now timestamp.Millis,
	keepContent bool) error {
	if _, err := tx.ExecContext(ctx, "UPDATE drive_uploads SET expires_at = $1, lease_until = NULL "+
		"WHERE drive_id = $2 AND item_id IS NULL", now, driveID); err != nil {
		return err
	}
	if !keepContent {
		var hasUploads db.Flag
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM drive_uploads WHERE drive_id = $1)",
			driveID).Scan(&hasUploads); err != nil {
			return err
		}
		if !hasUploads {
			_, err := tx.ExecContext(ctx, "DELETE FROM drives WHERE id = $1 AND workspace_id = $2", driveID, workspaceID)
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "UPDATE drives SET deleted_at = $1, updated_at = $1, version = version + 1 "+
		"WHERE id = $2 AND workspace_id = $3", now, driveID, workspaceID)
	return err
}

// leaverFolderName is the name of the folder that holds a leaver's files: their name, or their email.
func leaverFolderName(displayName, email string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r == '/' || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, displayName)
	if name, err := ItemName(cleaned); err == nil {
		return name
	}
	if name, err := ItemName(strings.ReplaceAll(email, "/", " ")); err == nil {
		return name
	}
	return "Former member"
}
