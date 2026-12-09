package drive

// Item shares: who an item (and everything below it) is shared with, and the notices that a new share sends.
//
// Every write takes a workspace transaction: a share reads and writes the rows of one workspace, and a notice is
// one row guarded by its unique dedupe_key. The push goes out through the inbox pipeline, and the live events after
// the commit. A share can only give editor, commenter or viewer: nobody shares an item as manager, so an editor
// never gives more than the editor role they have.
//
// Targets: a non-guest member of the workspace. A guest or a user outside the workspace is a 422, as is the actor
// themselves.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// ShareRole is a role an item can be shared with: editor, commenter or viewer.
type ShareRole string

// ProjectRef is the project a shared drive is linked to (schema DriveProjectRef).
type ProjectRef struct {
	ID   id.ID  `json:"id"`
	Name string `json:"name"`
}

// InheritedShare is a share on an ancestor folder, which reaches the item too (schema DriveInheritedShare).
type InheritedShare struct {
	FromItemID id.ID  `json:"from_item_id"`
	UserID     id.ID  `json:"user_id"`
	Role       string `json:"role"`
}

// AccessList is who can reach an item, and how (schema DriveAccessList).
type AccessList struct {
	// Shares on the item itself.
	Shares []Share `json:"shares"`
	// The members of the item's shared drive. Empty for a user who reaches the item only through a share.
	DriveMembers []Member `json:"drive_members"`
	// The project that the drive is linked to (everyone who sees it is an editor).
	Project *ProjectRef `json:"project"`
	// Shares on ancestor folders. For a user who reaches the item only through a share, only the ones from the
	// shared folder down.
	Inherited []InheritedShare `json:"inherited"`
}

// noticeTarget is what a notice is about: an item shared with the recipient, or a shared drive they were added
// to.
type noticeTarget struct {
	item  *id.ID
	drive *id.ID
}

func noticeItem(itemID id.ID) noticeTarget   { return noticeTarget{item: &itemID} }
func noticeDrive(driveID id.ID) noticeTarget { return noticeTarget{drive: &driveID} }

// notifyShared inserts the "shared with you" notice of recipient unless one with the same key exists. The push
// follows from the inbox pipeline. Call it inside the transaction of the change; nobody is notified of what they
// did themselves.
func notifyShared(ctx context.Context, tx *sql.Tx, workspaceID, recipient id.ID, actor *policy.Actor,
	target noticeTarget, now timestamp.Millis) error {
	if recipient == actor.UserID {
		return nil
	}
	var key string
	if target.item != nil {
		key = fmt.Sprintf("drive_shared:%s:%s", *target.item, recipient)
	} else {
		key = fmt.Sprintf("drive_member:%s:%s", *target.drive, recipient)
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, "+
		"kind, dedupe_key, created_at, drive_item_id, drive_id) "+
		"VALUES ($1, $2, $3, $4, 'drive_shared', $5, $6, $7, $8) ON CONFLICT (dedupe_key) DO NOTHING",
		id.New(), workspaceID, recipient, actor.UserID, key, now, target.item, target.drive)
	return err
}

// SetShare shares the item with userID (a role), changes their role, or ends the share (nil). Needs the editor
// role on the item. A new share notifies the user once. Ending a share returns nil.
func (s *Store) SetShare(ctx context.Context, workspaceID id.ID, actor *policy.Actor, itemID, userID id.ID,
	role *ShareRole, requestID string) (*Share, error) {
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	own, err := RoleOnItem(ctx, tx, workspaceID, actor, itemID)
	if err != nil {
		return nil, err
	}
	if own == RoleNone {
		return nil, ErrNotFound
	}
	if !own.CanShare() {
		return nil, ErrForbidden
	}
	item, err := itemRow(ctx, tx, workspaceID, itemID)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, ErrNotFound
	}
	if role == nil {
		result, err := tx.ExecContext(ctx, "DELETE FROM drive_shares WHERE item_id = $1 AND user_id = $2", itemID, userID)
		if err != nil {
			return nil, err
		}
		if removed, err := result.RowsAffected(); err != nil {
			return nil, err
		} else if removed == 0 {
			return nil, ErrNotFound
		}
		if err := RecordItem(ctx, tx, workspaceID, actor, "drive.unshared", itemID, requestID,
			map[string]any{"user_id": userID}, now); err != nil {
			return nil, err
		}
		recipients, err := Audience(ctx, tx, workspaceID, itemID)
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		s.publishShare(ctx, workspaceID, recipients, item, userID, !containsID(recipients, userID))
		return nil, nil
	}
	if item.TrashedAt != nil {
		return nil, unprocessable("item_trashed")
	}
	if userID == actor.UserID {
		return nil, unprocessable("share_with_self")
	}
	target, err := access.ChatActor(ctx, tx, workspaceID, userID)
	if err != nil {
		return nil, err
	}
	if target == nil {
		return nil, invalid("user_id")
	}
	if target.IsGuest() {
		return nil, unprocessable("share_guest")
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO drive_shares (item_id, user_id, role, shared_by, created_at) "+
		"VALUES ($1, $2, $3, $4, $5) ON CONFLICT (item_id, user_id) DO UPDATE SET "+
		"role = excluded.role, shared_by = excluded.shared_by",
		itemID, userID, string(*role), actor.UserID, now); err != nil {
		return nil, err
	}
	if err := notifyShared(ctx, tx, workspaceID, userID, actor, noticeItem(itemID), now); err != nil {
		return nil, err
	}
	if err := RecordItem(ctx, tx, workspaceID, actor, "drive.shared", itemID, requestID,
		map[string]any{"user_id": userID, "role": string(*role)}, now); err != nil {
		return nil, err
	}
	share, err := shareRow(ctx, tx, itemID, userID)
	if err != nil {
		return nil, err
	}
	recipients, err := Audience(ctx, tx, workspaceID, itemID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.publishShare(ctx, workspaceID, recipients, item, userID, false)
	if share == nil {
		return nil, ErrNotFound
	}
	return share, nil
}

// publishShare tells the users who see the item that its shares changed; lost also tells the user whose access
// ended that the item is gone from their view.
func (s *Store) publishShare(ctx context.Context, workspaceID id.ID, recipients []id.ID, item *Item, userID id.ID,
	lost bool) {
	if lost {
		s.publish(ctx, workspaceID, []id.ID{userID}, itemRemoved(item.DriveID, item.ID))
	}
	s.publish(ctx, workspaceID, recipients, itemChanged(item.DriveID, item.ID))
}

// Shares is who can reach the item. Any role on the item may read it.
func (s *Store) Shares(ctx context.Context, workspaceID id.ID, actor *policy.Actor, itemID id.ID) (AccessList, error) {
	pool := s.db.Pool()
	role, err := RoleOnItem(ctx, pool, workspaceID, actor, itemID)
	if err != nil {
		return AccessList{}, err
	}
	if role == RoleNone {
		return AccessList{}, ErrNotFound
	}
	item, err := itemRow(ctx, pool, workspaceID, itemID)
	if err != nil {
		return AccessList{}, err
	}
	if item == nil {
		return AccessList{}, ErrNotFound
	}
	list := AccessList{Shares: []Share{}, DriveMembers: []Member{}, Inherited: []InheritedShare{}}
	rows, err := pool.QueryContext(ctx, "SELECT item_id, user_id, role, shared_by, created_at FROM drive_shares "+
		"WHERE item_id = $1 ORDER BY created_at, user_id", itemID)
	if err != nil {
		return AccessList{}, err
	}
	for rows.Next() {
		var share Share
		if err := rows.Scan(shareFields(&share)...); err != nil {
			rows.Close()
			return AccessList{}, err
		}
		list.Shares = append(list.Shares, share)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return AccessList{}, err
	}
	// A user who reaches the item only through a share sees neither the drive's members nor the shares above the
	// folder that was shared with them.
	onDrive, err := RoleOnDrive(ctx, pool, workspaceID, actor, item.DriveID)
	if err != nil {
		return AccessList{}, err
	}
	var limitDepth *int64
	if onDrive != RoleNone {
		rows, err := pool.QueryContext(ctx, "SELECT drive_id, user_id, role, added_by, created_at FROM drive_members "+
			"WHERE drive_id = $1 ORDER BY CASE role WHEN 'manager' THEN 0 WHEN 'editor' THEN 1 "+
			"WHEN 'commenter' THEN 2 ELSE 3 END, created_at, user_id", item.DriveID)
		if err != nil {
			return AccessList{}, err
		}
		for rows.Next() {
			var member Member
			if err := rows.Scan(&member.DriveID, &member.UserID, &member.Role, &member.AddedBy,
				&member.CreatedAt); err != nil {
				rows.Close()
				return AccessList{}, err
			}
			list.DriveMembers = append(list.DriveMembers, member)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return AccessList{}, err
		}
		var project ProjectRef
		err = pool.QueryRowContext(ctx, "SELECT projects.id, projects.name FROM drives "+
			"JOIN projects ON projects.id = drives.project_id "+
			"WHERE drives.id = $1 AND projects.deleted_at IS NULL AND "+access.ScopeOf(actor).Project("projects.id"),
			item.DriveID).Scan(&project.ID, &project.Name)
		switch {
		case err == nil:
			list.Project = &project
		case !errors.Is(err, sql.ErrNoRows):
			return AccessList{}, err
		}
	} else {
		root, err := ShareRoot(ctx, pool, workspaceID, actor, itemID)
		if err != nil {
			return AccessList{}, err
		}
		if root != nil {
			var depth int64
			err := pool.QueryRowContext(ctx, itemChainCTE+" SELECT depth FROM chain WHERE id = $2", itemID, *root).
				Scan(&depth)
			switch {
			case err == nil:
				limitDepth = &depth
			case !errors.Is(err, sql.ErrNoRows):
				return AccessList{}, err
			}
		}
	}
	rows, err = pool.QueryContext(ctx, itemChainCTE+" SELECT drive_shares.item_id, drive_shares.user_id, "+
		"drive_shares.role, chain.depth FROM drive_shares JOIN chain ON chain.id = drive_shares.item_id "+
		"WHERE chain.depth > 0 ORDER BY chain.depth, drive_shares.user_id", itemID)
	if err != nil {
		return AccessList{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var share InheritedShare
		var depth int64
		if err := rows.Scan(&share.FromItemID, &share.UserID, &share.Role, &depth); err != nil {
			return AccessList{}, err
		}
		if limitDepth != nil && depth > *limitDepth {
			continue
		}
		list.Inherited = append(list.Inherited, share)
	}
	return list, rows.Err()
}

// SharedWithMe is the live items with a share on them for the caller (not the ones reached through a drive role
// or a folder above), newest share first. The role is the highest of the share and the caller's drive role.
func (s *Store) SharedWithMe(ctx context.Context, workspaceID id.ID, actor *policy.Actor, cursor *string,
	limit uint64) (ItemPage, error) {
	n := pageLimit(limit)
	var afterCreated int64
	var afterID string
	if cursor != nil {
		_, key, cursorID, ok := decodeCursor(*cursor)
		if !ok {
			return ItemPage{}, invalid("cursor")
		}
		created, err := strconv.ParseInt(key, 10, 64)
		if err != nil {
			return ItemPage{}, invalid("cursor")
		}
		afterCreated, afterID = created, cursorID
	}
	columns := strings.Split(itemColumns, ", ")
	for i, column := range columns {
		columns[i] = "drive_items." + column
	}
	query := db.NewSqlBuilder("SELECT " + strings.Join(columns, ", ") + ", drive_shares.role AS share_role, " +
		"drive_shares.created_at AS shared_at FROM drive_shares " +
		"JOIN drive_items ON drive_items.id = drive_shares.item_id " +
		"JOIN drives ON drives.id = drive_items.drive_id " +
		"WHERE drive_shares.user_id = ")
	query.PushBind(actor.UserID)
	query.Push(" AND drive_items.workspace_id = ").PushBind(workspaceID)
	query.Push(" AND drive_items.trashed_at IS NULL AND drives.deleted_at IS NULL")
	if cursor != nil {
		query.Push(" AND (drive_shares.created_at < ").PushBind(afterCreated)
		query.Push(" OR (drive_shares.created_at = ").PushBind(afterCreated)
		query.Push(" AND drive_items.id < ").PushBind(afterID)
		query.Push("))")
	}
	query.Push(" ORDER BY drive_shares.created_at DESC, drive_items.id DESC LIMIT ").PushBind(int64(n + 1))
	pool := s.db.Pool()
	type sharedRow struct {
		item     Item
		share    string
		sharedAt int64
	}
	rows, err := pool.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return ItemPage{}, err
	}
	var found []sharedRow
	for rows.Next() {
		var row sharedRow
		if err := rows.Scan(append(itemFields(&row.item), &row.share, &row.sharedAt)...); err != nil {
			rows.Close()
			return ItemPage{}, err
		}
		found = append(found, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ItemPage{}, err
	}
	overflow := len(found) > n
	found = found[:min(len(found), n)]
	driveRoles := map[id.ID]Role{}
	page := ItemPage{Items: make([]Item, 0, len(found))}
	for _, row := range found {
		driveRole, ok := driveRoles[row.item.DriveID]
		if !ok {
			if driveRole, err = RoleOnDrive(ctx, pool, workspaceID, actor, row.item.DriveID); err != nil {
				return ItemPage{}, err
			}
			driveRoles[row.item.DriveID] = driveRole
		}
		row.item.Role = max(ParseRole(row.share), driveRole)
		page.Items = append(page.Items, row.item)
	}
	if overflow && len(found) > 0 {
		last := found[len(found)-1]
		next := encodeCursor(0, strconv.FormatInt(last.sharedAt, 10), last.item.ID)
		page.NextCursor = &next
	}
	return page, nil
}

func shareFields(share *Share) []any {
	return []any{&share.ItemID, &share.UserID, &share.Role, &share.SharedBy, &share.CreatedAt}
}

func shareRow(ctx context.Context, q db.Querier, itemID, userID id.ID) (*Share, error) {
	var share Share
	err := q.QueryRowContext(ctx, "SELECT item_id, user_id, role, shared_by, created_at FROM drive_shares "+
		"WHERE item_id = $1 AND user_id = $2", itemID, userID).Scan(shareFields(&share)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &share, nil
}
