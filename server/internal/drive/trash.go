package drive

// The trash of a drive: trash, restore, delete forever and empty.
//
// Trashing a folder marks its whole subtree (trashed_root_id is the item the user trashed). Restoring clears the
// mark of the subtree. A retention job deletes a trash root 30 days after trashed_at; the children go with it.
// Every write takes a workspace transaction; roles are read inside it.

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const (
	// emptyBatch is the trash roots of one batch when a trash is emptied: each batch is one write transaction.
	emptyBatch = 200
	// DeleteChunk is the rows of a hard delete per write transaction.
	DeleteChunk int64 = 500
	// maxTrashList is the longest trash list.
	maxTrashList int64 = 1_000
	// RetentionMillis is how long an item stays in the trash.
	RetentionMillis int64 = 30 * 24 * 60 * 60 * 1_000
)

// subtreeIDs is the item and all its descendants; placeholder is the placeholder of the item id.
func subtreeIDs(placeholder string) string {
	return "WITH RECURSIVE sub(id, depth) AS ( SELECT id, 0 FROM drive_items WHERE id = " + placeholder +
		" UNION ALL SELECT child.id, sub.depth + 1 FROM drive_items AS child " +
		"JOIN sub ON child.parent_id = sub.id WHERE sub.depth < 1000) SELECT id FROM sub"
}

// trashMarks is who trashed an item, and the root of that trash.
type trashMarks struct {
	trashedBy     *string
	trashedRootID *string
}

func marksOf(ctx context.Context, q db.Querier, itemID id.ID) (trashMarks, error) {
	var marks trashMarks
	err := q.QueryRowContext(ctx, "SELECT trashed_by, trashed_root_id FROM drive_items WHERE id = $1", itemID).
		Scan(&marks.trashedBy, &marks.trashedRootID)
	return marks, err
}

// Trash moves items (with their subtrees) to the trash. A share-editor may trash inside the shared subtree, never
// the shared item itself. Items that an earlier id of the same call already trashed are skipped.
func (s *Store) Trash(ctx context.Context, workspaceID id.ID, actor *policy.Actor, itemIDs []id.ID,
	requestID string) ([]Item, error) {
	itemIDs = distinct(itemIDs)
	if len(itemIDs) == 0 {
		return nil, invalid("item_ids")
	}
	if len(itemIDs) > MaxMoveItems {
		return nil, unprocessable("too_many_items")
	}
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	type trashEvent struct {
		driveID, itemID id.ID
		recipients      []id.ID
	}
	roots := map[string]bool{}
	trashed := []Item{}
	var events []trashEvent
	for _, itemID := range itemIDs {
		existing, err := itemRow(ctx, tx, workspaceID, itemID)
		if err != nil {
			return nil, err
		}
		if existing != nil && existing.TrashedAt != nil {
			marks, err := marksOf(ctx, tx, itemID)
			if err != nil {
				return nil, err
			}
			if marks.trashedRootID != nil && roots[*marks.trashedRootID] {
				continue
			}
		}
		item, role, err := EditableItem(ctx, tx, workspaceID, actor, itemID)
		if err != nil {
			return nil, err
		}
		root, err := WriteRoot(ctx, tx, workspaceID, actor, itemID)
		if err != nil {
			return nil, err
		}
		if root != nil && *root == itemID {
			return nil, ErrForbidden
		}
		if _, err := tx.ExecContext(ctx, "UPDATE drive_items SET trashed_at = $1, trashed_by = $2, "+
			"trashed_root_id = $3 WHERE workspace_id = $4 AND trashed_at IS NULL AND id IN ("+subtreeIDs("$5")+")",
			now, actor.UserID, itemID, workspaceID, itemID); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE drive_items SET updated_at = $1, version = version + 1 "+
			"WHERE id = $2 AND workspace_id = $3", now, itemID, workspaceID); err != nil {
			return nil, err
		}
		roots[itemID.String()] = true
		if err := RecordItem(ctx, tx, workspaceID, actor, "drive.item_trashed", itemID, requestID,
			map[string]any{"drive_id": item.DriveID}, now); err != nil {
			return nil, err
		}
		recipients, err := Audience(ctx, tx, workspaceID, itemID)
		if err != nil {
			return nil, err
		}
		row, err := itemRow(ctx, tx, workspaceID, itemID)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, ErrNotFound
		}
		row.Role = role
		events = append(events, trashEvent{item.DriveID, itemID, recipients})
		trashed = append(trashed, *row)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, event := range events {
		s.publish(ctx, workspaceID, event.recipients, itemRemoved(event.driveID, event.itemID))
	}
	return trashed, nil
}

// Restore restores a trash root with its subtree. The item returns to its parent when that is live and the tree
// stays within MaxDepth; otherwise it goes to the root of its drive. A name that is taken gets a suffix. A
// share-editor restores only what they trashed.
func (s *Store) Restore(ctx context.Context, workspaceID id.ID, actor *policy.Actor, itemID id.ID,
	requestID string) (Item, error) {
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Item{}, err
	}
	defer tx.Rollback()
	role, err := RoleOnItem(ctx, tx, workspaceID, actor, itemID)
	if err != nil {
		return Item{}, err
	}
	if role == RoleNone {
		return Item{}, ErrNotFound
	}
	item, err := itemRow(ctx, tx, workspaceID, itemID)
	if err != nil {
		return Item{}, err
	}
	if item == nil {
		return Item{}, ErrNotFound
	}
	if !role.CanEdit() {
		return Item{}, ErrForbidden
	}
	marks, err := marksOf(ctx, tx, itemID)
	if err != nil {
		return Item{}, err
	}
	writeRoot, err := WriteRoot(ctx, tx, workspaceID, actor, itemID)
	if err != nil {
		return Item{}, err
	}
	shareOnly := writeRoot != nil
	if shareOnly && (marks.trashedBy == nil || *marks.trashedBy != actor.UserID.String()) {
		return Item{}, ErrForbidden
	}
	if item.TrashedAt == nil || marks.trashedRootID == nil || *marks.trashedRootID != itemID.String() {
		return Item{}, unprocessable("not_trashed")
	}
	if item.TrashedAt.Int64() <= now.Int64()-RetentionMillis {
		// Expired: the next retention run deletes it.
		return Item{}, ErrNotFound
	}
	parent := item.ParentID
	if parent != nil {
		usable := false
		folder, err := liveItem(ctx, tx, workspaceID, *parent)
		if err != nil {
			return Item{}, err
		}
		if folder != nil && folder.Kind == "folder" && folder.DriveID == item.DriveID {
			_, depth, err := chainStats(ctx, tx, *parent, *parent)
			if err != nil {
				return Item{}, err
			}
			height, err := subtreeHeight(ctx, tx, itemID)
			if err != nil {
				return Item{}, err
			}
			usable = depth+height <= MaxDepth
		}
		if !usable {
			parent = nil
		}
	}
	if shareOnly && !sameID(parent, item.ParentID) {
		// The drive root is outside the share: the user would lose the item.
		return Item{}, unprocessable("parent_unavailable")
	}
	var target Role
	if parent != nil {
		target, err = RoleOnItem(ctx, tx, workspaceID, actor, *parent)
	} else {
		target, err = RoleOnDrive(ctx, tx, workspaceID, actor, item.DriveID)
	}
	if err != nil {
		return Item{}, err
	}
	if !target.CanEdit() {
		return Item{}, ErrForbidden
	}
	name, err := UniqueName(ctx, tx, item.DriveID, parent, item.Name, item.Kind != "folder")
	if err != nil {
		return Item{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE drive_items SET parent_id = $1, name = $2, name_key = $3, "+
		"trashed_at = NULL, trashed_by = NULL, trashed_root_id = NULL, updated_at = $4, version = version + 1 "+
		"WHERE id = $5 AND workspace_id = $6", parent, name, NameKey(name), now, itemID, workspaceID); err != nil {
		return Item{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE drive_items SET trashed_at = NULL, trashed_by = NULL, "+
		"trashed_root_id = NULL WHERE trashed_root_id = $1 AND workspace_id = $2", itemID, workspaceID); err != nil {
		return Item{}, err
	}
	if err := RecordItem(ctx, tx, workspaceID, actor, "drive.item_restored", itemID, requestID,
		map[string]any{"drive_id": item.DriveID, "parent_id": parent}, now); err != nil {
		return Item{}, err
	}
	recipients, err := Audience(ctx, tx, workspaceID, itemID)
	if err != nil {
		return Item{}, err
	}
	restored, err := itemRow(ctx, tx, workspaceID, itemID)
	if err != nil {
		return Item{}, err
	}
	if err := tx.Commit(); err != nil {
		return Item{}, err
	}
	s.publish(ctx, workspaceID, recipients, itemChanged(item.DriveID, itemID))
	if restored == nil {
		return Item{}, ErrNotFound
	}
	restored.Role = role
	return *restored, nil
}

// DeleteForever deletes a trashed item and its subtree for good. Managers and owners only. Files drop their blob
// reference with the row; the blob store's cleanup deletes the bytes. The subtree goes in chunks of DeleteChunk
// rows, deepest first, one write transaction each; the root stays a trash root until its last row is deleted, so
// a run that stops midway is finished by calling it again.
func (s *Store) DeleteForever(ctx context.Context, workspaceID id.ID, actor *policy.Actor, itemID id.ID,
	requestID string) error {
	return s.purgeRoot(ctx, workspaceID, actor, itemID, requestID, false)
}

// purgeRoot deletes one trash root in chunks. skipMissing: a root that is already gone is not an error.
func (s *Store) purgeRoot(ctx context.Context, workspaceID id.ID, actor *policy.Actor, itemID id.ID, requestID string,
	skipMissing bool) error {
	first := true
	for {
		done, err := s.purgeChunk(ctx, workspaceID, actor, itemID, requestID, first, skipMissing)
		if err != nil || done {
			return err
		}
		first = false
	}
}

// purgeChunk is one write transaction of purgeRoot; done when the root is gone.
func (s *Store) purgeChunk(ctx context.Context, workspaceID id.ID, actor *policy.Actor, itemID id.ID,
	requestID string, first, skipMissing bool) (bool, error) {
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// The role is read again in every transaction.
	role, err := RoleOnItem(ctx, tx, workspaceID, actor, itemID)
	if err != nil {
		return false, err
	}
	item, err := itemRow(ctx, tx, workspaceID, itemID)
	if err != nil {
		return false, err
	}
	if role == RoleNone || item == nil {
		// Gone: finished by an earlier chunk or by another run.
		if first && !skipMissing {
			return true, ErrNotFound
		}
		return true, nil
	}
	if !role.CanManage() {
		return true, ErrForbidden
	}
	if item.TrashedAt == nil {
		return true, unprocessable("not_trashed")
	}
	recipients, err := Audience(ctx, tx, workspaceID, itemID)
	if err != nil {
		return false, err
	}
	if _, err := deleteChunk(ctx, tx, itemID, DeleteChunk, now); err != nil {
		return false, err
	}
	rest, err := itemRow(ctx, tx, workspaceID, itemID)
	if err != nil {
		return false, err
	}
	gone := rest == nil
	if gone {
		if err := RecordItem(ctx, tx, workspaceID, actor, "drive.item_deleted", itemID, requestID,
			map[string]any{"drive_id": item.DriveID, "kind": item.Kind}, now); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if gone {
		s.publish(ctx, workspaceID, recipients, itemRemoved(item.DriveID, itemID))
	}
	return gone, nil
}

// EmptyTrash deletes every trash root of the drive for good, one root at a time in chunks (see DeleteForever). A
// run that stops midway is finished by calling it again. Returns the number of roots.
func (s *Store) EmptyTrash(ctx context.Context, workspaceID id.ID, actor *policy.Actor, driveID id.ID,
	requestID string) (uint64, error) {
	var total uint64
	for {
		itemIDs, err := s.trashRoots(ctx, workspaceID, actor, driveID)
		if err != nil {
			return total, err
		}
		for _, itemID := range itemIDs {
			if err := s.purgeRoot(ctx, workspaceID, actor, itemID, requestID, true); err != nil {
				return total, err
			}
		}
		total += uint64(len(itemIDs))
		if len(itemIDs) < emptyBatch {
			return total, nil
		}
	}
}

// trashRoots is a batch of the trash roots of a drive, after checking that the actor manages it.
func (s *Store) trashRoots(ctx context.Context, workspaceID id.ID, actor *policy.Actor, driveID id.ID) ([]id.ID, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	role, err := RoleOnDrive(ctx, tx, workspaceID, actor, driveID)
	if err != nil {
		return nil, err
	}
	if role == RoleNone {
		return nil, ErrNotFound
	}
	if !role.CanManage() {
		return nil, ErrForbidden
	}
	itemIDs, err := queryIDs(ctx, tx, "SELECT id FROM drive_items WHERE drive_id = $1 AND workspace_id = $2 "+
		"AND trashed_at IS NOT NULL AND trashed_root_id = id ORDER BY id LIMIT $3",
		driveID, workspaceID, int64(emptyBatch))
	if err != nil {
		return nil, err
	}
	return itemIDs, tx.Commit()
}

// TrashList is the trash roots of a drive: all of them for a manager or owner, else the ones the caller trashed.
func (s *Store) TrashList(ctx context.Context, workspaceID id.ID, actor *policy.Actor, driveID id.ID) ([]Item, error) {
	pool := s.db.Pool()
	role, err := RoleOnDrive(ctx, pool, workspaceID, actor, driveID)
	if err != nil {
		return nil, err
	}
	if role == RoleNone {
		return nil, ErrNotFound
	}
	query := "SELECT " + itemColumns + " FROM drive_items WHERE drive_id = $1 AND workspace_id = $2 " +
		"AND trashed_at IS NOT NULL AND trashed_root_id = id"
	args := []any{driveID, workspaceID, maxTrashList}
	if !role.CanManage() {
		query += " AND trashed_by = $4"
		args = append(args, actor.UserID)
	}
	query += " ORDER BY trashed_at DESC, id LIMIT $3"
	rows, err := pool.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Item{}
	for rows.Next() {
		var item Item
		if err := rows.Scan(itemFields(&item)...); err != nil {
			return nil, err
		}
		item.Role = role
		items = append(items, item)
	}
	return items, rows.Err()
}

// deleteChunk deletes up to limit rows of the subtree of root, the deepest first, so each row goes after its
// children and the cascade of a DELETE stays small. The root is the last row.
//
// The unfinished uploads into a folder of the subtree and the uploads of its files expire first (their parent_id or
// item_id becomes NULL with the row), so the hourly job removes their staging, an S3 multipart upload too, and none
// of them completes: a late HEAD of a finished one would make its file again.
func deleteChunk(ctx context.Context, tx *sql.Tx, root id.ID, limit int64, now timestamp.Millis) (int64, error) {
	subtree := subtreeIDs("$2")
	if _, err := tx.ExecContext(ctx, "UPDATE drive_uploads SET expires_at = $1 WHERE expires_at > $1 "+
		"AND (item_id IN ("+subtree+") OR (item_id IS NULL AND parent_id IN ("+subtree+")))", now, root); err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM drive_items WHERE id IN (WITH RECURSIVE sub(id, depth) AS ( "+
		"SELECT id, 0 FROM drive_items WHERE id = $1 "+
		"UNION ALL SELECT child.id, sub.depth + 1 FROM drive_items AS child "+
		"JOIN sub ON child.parent_id = sub.id WHERE sub.depth < 1000) "+
		"SELECT id FROM sub ORDER BY depth DESC LIMIT $2)", root, limit)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
