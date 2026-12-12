package drive

// The cleanup that other domains call: a user leaving a workspace or deleting their account, and the retention
// purge of the Drive trash and of deleted drives.

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// purgeRows is the rows of drive_items that one transaction of the retention purge deletes.
const purgeRows int64 = 500

// liveWorkspaces is the workspaces that are not in the trash (the workspace purge deletes the rest).
const liveWorkspaces = "SELECT id FROM workspaces WHERE deleted_at IS NULL"

// LeaverCleanup is Drive's part of a user leaving the workspace, losing their account or becoming a guest: they
// lose their drive memberships and the shares granted to them. The shares they made stay, and so does their
// personal drive, which becomes an orphan for the admins (a guest's too, until they are a member again). A shared
// drive that loses its last manager is allowed: the admin routes manage any shared drive. Their unfinished uploads
// expire now, so the hourly job aborts the staged bytes (no storage call runs in the caller's write transaction).
// It runs in the caller's transaction (hooks.DriveLeaverCleanup).
func LeaverCleanup(ctx context.Context, tx *sql.Tx, workspaceID, userID id.ID, now timestamp.Millis) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM drive_members WHERE user_id = $1 "+
		"AND drive_id IN (SELECT id FROM drives WHERE workspace_id = $2)", userID, workspaceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM drive_shares WHERE user_id = $1 "+
		"AND item_id IN (SELECT id FROM drive_items WHERE workspace_id = $2)", userID, workspaceID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE drive_uploads SET expires_at = $1, lease_until = NULL "+
		"WHERE user_id = $2 AND workspace_id = $3 AND item_id IS NULL", now, userID, workspaceID)
	return err
}

// AccountCleanup is LeaverCleanup for every workspace an account leaves at once: the same three statements,
// whatever the number of workspaces. It reads the account's memberships, so it runs before they are deleted; a
// membership that owns its workspace stays, as in the account deletion (hooks.DriveAccountCleanup).
func AccountCleanup(ctx context.Context, tx *sql.Tx, userID id.ID, now timestamp.Millis) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM drive_members WHERE user_id = $1 AND drive_id IN ("+
		"SELECT drive.id FROM drives AS drive "+
		"JOIN memberships AS membership ON membership.workspace_id = drive.workspace_id "+
		"WHERE membership.user_id = $1 AND membership.id NOT IN "+
		"(SELECT owner_membership_id FROM workspaces WHERE owner_membership_id IS NOT NULL))", userID); err != nil {
		return err
	}
	// From the account's shares outward: the workspaces can hold far more items than were shared with it.
	if _, err := tx.ExecContext(ctx, "DELETE FROM drive_shares WHERE user_id = $1 AND item_id IN ("+
		"SELECT share.item_id FROM drive_shares AS share "+
		"JOIN drive_items AS item ON item.id = share.item_id "+
		"JOIN memberships AS membership ON membership.workspace_id = item.workspace_id "+
		"WHERE share.user_id = $1 AND membership.user_id = $1 AND membership.id NOT IN "+
		"(SELECT owner_membership_id FROM workspaces WHERE owner_membership_id IS NOT NULL))", userID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE drive_uploads SET expires_at = $1, lease_until = NULL "+
		"WHERE user_id = $2 AND item_id IS NULL AND workspace_id IN ("+
		"SELECT workspace_id FROM memberships WHERE user_id = $2 AND id NOT IN "+
		"(SELECT owner_membership_id FROM workspaces WHERE owner_membership_id IS NOT NULL))", now, userID)
	return err
}

// PurgeExpired is Drive's part of the daily retention job. Trash roots older than RetentionMillis go with their
// subtrees; orphan drives that an admin deleted go at once, and shared drives 30 days after their deletion (they
// have no restore). Each transaction deletes up to purgeRows rows that have no children (the deepest first), so a
// cascade stays small and a run that stops midway is finished by the next one. The rows of several workspaces go
// together, so each transaction takes the global write lock, as the rest of the retention job does.
func (s *Store) PurgeExpired(ctx context.Context) error {
	return s.PurgeExpiredAt(ctx, timestamp.Now())
}

// PurgeExpiredAt is PurgeExpired as of now (tests move the clock).
func (s *Store) PurgeExpiredAt(ctx context.Context, now timestamp.Millis) error {
	cutoff := now.Int64() - RetentionMillis
	// The uploads into these folders or of these files expire first (their parent or item becomes NULL), so the
	// hourly job removes their staging, and none of them completes (again).
	expired := "(SELECT item.id FROM drive_items AS item " +
		"WHERE item.trashed_root_id IN (SELECT root.id FROM drive_items AS root " +
		"WHERE root.trashed_root_id = root.id AND root.trashed_at <= $2 " +
		"AND root.workspace_id IN (" + liveWorkspaces + ")))"
	for {
		rows, err := s.purgeStep(ctx, func(tx *sql.Tx) (int64, error) {
			if _, err := tx.ExecContext(ctx, "UPDATE drive_uploads SET expires_at = $1 WHERE expires_at > $1 "+
				"AND (item_id IN "+expired+" OR (item_id IS NULL AND parent_id IN "+expired+"))",
				now, cutoff); err != nil {
				return 0, err
			}
			result, err := tx.ExecContext(ctx, "DELETE FROM drive_items WHERE id IN (SELECT item.id FROM drive_items AS item "+
				"WHERE item.trashed_root_id IN (SELECT root.id FROM drive_items AS root "+
				"WHERE root.trashed_root_id = root.id AND root.trashed_at <= $1 "+
				"AND root.workspace_id IN ("+liveWorkspaces+")) "+
				"AND NOT EXISTS (SELECT 1 FROM drive_items AS child "+
				"WHERE child.drive_id = item.drive_id AND child.parent_id = item.id) LIMIT $2)", cutoff, purgeRows)
			if err != nil {
				return 0, err
			}
			return result.RowsAffected()
		})
		if err != nil {
			return err
		}
		if rows == 0 {
			break
		}
	}
	// The items of deleted drives first, the deepest first, then the drive row once no upload row refers to it (the
	// hourly job removes those after it aborted their staging).
	const deletedDrives = "deleted_at IS NOT NULL AND (kind = 'personal' OR deleted_at <= $1)"
	for {
		rows, err := s.purgeStep(ctx, func(tx *sql.Tx) (int64, error) {
			result, err := tx.ExecContext(ctx, "DELETE FROM drive_items WHERE id IN (SELECT item.id FROM drive_items AS item "+
				"WHERE item.drive_id IN (SELECT id FROM drives WHERE "+deletedDrives+
				" AND workspace_id IN ("+liveWorkspaces+")) "+
				"AND NOT EXISTS (SELECT 1 FROM drive_uploads WHERE drive_uploads.drive_id = item.drive_id "+
				"AND drive_uploads.item_id IS NULL) "+
				"AND NOT EXISTS (SELECT 1 FROM drive_items AS child "+
				"WHERE child.drive_id = item.drive_id AND child.parent_id = item.id) LIMIT $2)", cutoff, purgeRows)
			if err != nil {
				return 0, err
			}
			return result.RowsAffected()
		})
		if err != nil {
			return err
		}
		if rows == 0 {
			break
		}
	}
	_, err := s.purgeStep(ctx, func(tx *sql.Tx) (int64, error) {
		result, err := tx.ExecContext(ctx, "DELETE FROM drives WHERE "+deletedDrives+
			" AND workspace_id IN ("+liveWorkspaces+") "+
			"AND NOT EXISTS (SELECT 1 FROM drive_items WHERE drive_items.drive_id = drives.id) "+
			"AND NOT EXISTS (SELECT 1 FROM drive_uploads WHERE drive_uploads.drive_id = drives.id)", cutoff)
		if err != nil {
			return 0, err
		}
		return result.RowsAffected()
	})
	return err
}

// purgeStep runs step in one global write transaction and commits it.
func (s *Store) purgeStep(ctx context.Context, step func(tx *sql.Tx) (int64, error)) (int64, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := step(tx)
	if err != nil {
		return 0, err
	}
	return rows, tx.Commit()
}
