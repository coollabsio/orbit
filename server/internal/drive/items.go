package drive

// The tree of a drive: folders, names, move, copy, stars and views.

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const (
	itemColumns = "id, drive_id, parent_id, kind, name, media_type, byte_size, status, created_by, updated_by, " +
		"created_at, updated_at, trashed_at, version"
	// NameLimit is the longest item name, in characters.
	NameLimit   = 255
	defaultPage = 100
	maxPage     = 200
	// MaxMoveItems is the most items one move or trash takes.
	MaxMoveItems = 100
	// MaxDepth is the deepest an item may sit: a root item is at depth 1.
	MaxDepth int64 = 100
	// batchRows is the rows of one multi-row INSERT.
	batchRows = 200
	// maxCopyItems: a copy runs in one transaction, so a subtree has an upper size.
	maxCopyItems = 500
	// maxSuffix stops a name search that cannot end (`name (1)`, `name (2)`, …).
	maxSuffix = 10_000
)

// SortKey is what a folder listing sorts by: name, modified or size. Folders always come first.
type SortKey string

const (
	SortName     SortKey = "name"
	SortModified SortKey = "modified"
	SortSize     SortKey = "size"
)

// UnmarshalText refuses an unknown sort key (a 400, as the query does not parse).
func (k *SortKey) UnmarshalText(text []byte) error {
	switch key := SortKey(text); key {
	case SortName, SortModified, SortSize:
		*k = key
		return nil
	}
	return fmt.Errorf("unknown sort key %q", text)
}

// ListQuery is a page of a folder.
type ListQuery struct {
	// The next_cursor of the previous page.
	Cursor *string
	// 1 to 200 (larger values are cut to 200).
	Limit uint64
	Sort  SortKey
	Desc  bool
}

// ItemPage is one page of a folder (schema DriveItemPage). NextCursor is opaque; null on the last page.
type ItemPage struct {
	Items      []Item  `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// Crumb is one step of a path (schema DriveCrumb).
type Crumb struct {
	ID   id.ID  `json:"id"`
	Name string `json:"name"`
}

// ItemView is an item with what a screen needs to show it (schema DriveItemView).
type ItemView struct {
	Item Item `json:"item"`
	// The caller's role on the item.
	Role Role `json:"role"`
	// The ancestors of the item, top first (the item itself is not in it). For a user who reaches the item only
	// through a share, it starts at the shared folder.
	Path    []Crumb `json:"path"`
	Starred bool    `json:"starred"`
}

// ItemHit is an item the caller sees, with the path they may see (schema DriveItemHit).
type ItemHit struct {
	Item Item    `json:"item"`
	Path []Crumb `json:"path"`
}

// HitPage is one page of hits (schema DriveHitPage). NextCursor is opaque; null on the last page (and always for
// Recent and Starred).
type HitPage struct {
	Items      []ItemHit `json:"items"`
	NextCursor *string   `json:"next_cursor"`
}

// SearchQuery is a search among the items the caller sees.
type SearchQuery struct {
	// Part of a name, without regard to case. May be empty when Kind is set.
	Q string
	// folder, image, video, audio, pdf, text or other.
	Kind    *string
	DriveID *id.ID
	Cursor  *string
	// 1 to 200; 0 means the default.
	Limit uint64
}

// Children is the live items of a folder (parentID) or of the drive root, folders first.
func (s *Store) Children(ctx context.Context, workspaceID id.ID, actor *policy.Actor, driveID id.ID, parentID *id.ID,
	query ListQuery) (ItemPage, error) {
	if query.Limit == 0 {
		return ItemPage{}, invalid("limit")
	}
	limit := int(min(query.Limit, maxPage))
	pool := s.db.Pool()
	var role Role
	if parentID != nil {
		var err error
		if role, err = RoleOnItem(ctx, pool, workspaceID, actor, *parentID); err != nil {
			return ItemPage{}, err
		}
		if role == RoleNone {
			return ItemPage{}, ErrNotFound
		}
		folder, err := liveItem(ctx, pool, workspaceID, *parentID)
		if err != nil {
			return ItemPage{}, err
		}
		if folder == nil || folder.DriveID != driveID {
			return ItemPage{}, ErrNotFound
		}
		if folder.Kind != "folder" {
			return ItemPage{}, invalid("parent_id")
		}
	} else {
		var err error
		if role, err = RoleOnDrive(ctx, pool, workspaceID, actor, driveID); err != nil {
			return ItemPage{}, err
		}
		if role == RoleNone {
			return ItemPage{}, ErrNotFound
		}
	}
	keyColumn := map[SortKey]string{SortName: "name_key", SortModified: "updated_at", SortSize: "byte_size"}[query.Sort]
	const group = "(CASE WHEN kind = 'folder' THEN 0 ELSE 1 END)"
	compare, direction := ">", "ASC"
	if query.Desc {
		compare, direction = "<", "DESC"
	}
	sql := db.NewSqlBuilder("SELECT " + itemColumns + ", name_key FROM drive_items WHERE workspace_id = ")
	sql.PushBind(workspaceID)
	sql.Push(" AND drive_id = ").PushBind(driveID)
	sql.Push(" AND trashed_at IS NULL")
	if parentID != nil {
		sql.Push(" AND parent_id = ").PushBind(*parentID)
	} else {
		sql.Push(" AND parent_id IS NULL")
	}
	if query.Cursor != nil {
		cursorGroup, key, cursorID, ok := decodeCursor(*query.Cursor)
		if !ok {
			return ItemPage{}, invalid("cursor")
		}
		keyValue, err := cursorKey(query.Sort, key)
		if err != nil {
			return ItemPage{}, err
		}
		sql.Push(" AND (" + group + " > ").PushBind(cursorGroup)
		sql.Push(" OR (" + group + " = ").PushBind(cursorGroup)
		sql.Push(" AND (" + keyColumn + " " + compare + " ").PushBind(keyValue)
		sql.Push(" OR (" + keyColumn + " = ").PushBind(keyValue)
		sql.Push(" AND id " + compare + " ").PushBind(cursorID)
		sql.Push("))))")
	}
	sql.Push(" ORDER BY " + group + " ASC, " + keyColumn + " " + direction + ", id " + direction + " LIMIT ").
		PushBind(int64(limit + 1))
	rows, err := pool.QueryContext(ctx, sql.SQL(), sql.Args()...)
	if err != nil {
		return ItemPage{}, err
	}
	defer rows.Close()
	items := []Item{}
	var lastKey string
	overflow := false
	for rows.Next() {
		if len(items) == limit {
			overflow = true
			break
		}
		var item Item
		var nameKey string
		if err := rows.Scan(append(itemFields(&item), &nameKey)...); err != nil {
			return ItemPage{}, err
		}
		item.Role = role
		switch query.Sort {
		case SortModified:
			lastKey = strconv.FormatInt(item.UpdatedAt.Int64(), 10)
		case SortSize:
			lastKey = strconv.FormatInt(item.ByteSize, 10)
		default:
			lastKey = nameKey
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return ItemPage{}, err
	}
	page := ItemPage{Items: items}
	if overflow && len(items) > 0 {
		last := items[len(items)-1]
		group := int64(1)
		if last.Kind == "folder" {
			group = 0
		}
		cursor := encodeCursor(group, lastKey, last.ID)
		page.NextCursor = &cursor
	}
	return page, nil
}

// Get is one item with the caller's role, its path and the caller's star. Trashed items can be read.
func (s *Store) Get(ctx context.Context, workspaceID id.ID, actor *policy.Actor, itemID id.ID) (ItemView, error) {
	pool := s.db.Pool()
	role, err := RoleOnItem(ctx, pool, workspaceID, actor, itemID)
	if err != nil {
		return ItemView{}, err
	}
	if role == RoleNone {
		return ItemView{}, ErrNotFound
	}
	item, err := itemRow(ctx, pool, workspaceID, itemID)
	if err != nil {
		return ItemView{}, err
	}
	if item == nil {
		return ItemView{}, ErrNotFound
	}
	item.Role = role
	paths, err := pathsOf(ctx, pool, workspaceID, actor, []itemKey{{itemID, item.DriveID}})
	if err != nil {
		return ItemView{}, err
	}
	var starred int64
	if err := pool.QueryRowContext(ctx, "SELECT COUNT(*) FROM drive_stars WHERE user_id = $1 AND item_id = $2",
		actor.UserID, itemID).Scan(&starred); err != nil {
		return ItemView{}, err
	}
	return ItemView{Item: *item, Role: role, Path: paths[itemID], Starred: starred > 0}, nil
}

// CreateFolder creates a folder; a name that is taken gets a " (1)" suffix.
func (s *Store) CreateFolder(ctx context.Context, workspaceID id.ID, actor *policy.Actor, driveID id.ID, parentID *id.ID,
	name, requestID string) (Item, error) {
	name, err := ItemName(name)
	if err != nil {
		return Item{}, err
	}
	itemID, now := id.New(), timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Item{}, err
	}
	defer tx.Rollback()
	role, err := TargetRole(ctx, tx, workspaceID, actor, driveID, parentID)
	if err != nil {
		return Item{}, err
	}
	if parentID != nil {
		_, depth, err := chainStats(ctx, tx, *parentID, *parentID)
		if err != nil {
			return Item{}, err
		}
		if depth+1 > MaxDepth {
			return Item{}, unprocessable("too_deep")
		}
	}
	name, err = UniqueName(ctx, tx, driveID, parentID, name, false)
	if err != nil {
		return Item{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, "+
		"name_key, created_by, updated_by, created_at, updated_at, version) "+
		"VALUES ($1, $2, $3, $4, 'folder', $5, $6, $7, $7, $8, $8, 0)",
		itemID, workspaceID, driveID, parentID, name, NameKey(name), actor.UserID, now); err != nil {
		return Item{}, err
	}
	if err := RecordItem(ctx, tx, workspaceID, actor, "drive.folder_created", itemID, requestID,
		map[string]any{"drive_id": driveID, "parent_id": parentID}, now); err != nil {
		return Item{}, err
	}
	recipients, err := Audience(ctx, tx, workspaceID, itemID)
	if err != nil {
		return Item{}, err
	}
	item, err := itemRow(ctx, tx, workspaceID, itemID)
	if err != nil {
		return Item{}, err
	}
	if err := tx.Commit(); err != nil {
		return Item{}, err
	}
	s.publish(ctx, workspaceID, recipients, itemChanged(driveID, itemID))
	if item == nil {
		return Item{}, ErrNotFound
	}
	item.Role = role
	return *item, nil
}

// Rename renames an item. A name that a sibling holds is a conflict: a rename never adds a suffix.
func (s *Store) Rename(ctx context.Context, workspaceID id.ID, actor *policy.Actor, itemID id.ID, expectedVersion uint64,
	name, requestID string) (Item, error) {
	name, err := ItemName(name)
	if err != nil {
		return Item{}, err
	}
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Item{}, err
	}
	defer tx.Rollback()
	current, role, err := EditableItem(ctx, tx, workspaceID, actor, itemID)
	if err != nil {
		return Item{}, err
	}
	if expectedVersion != current.Version {
		shown := *current
		shown.Role = role
		return Item{}, &VersionConflictError{Current: shown}
	}
	key := NameKey(name)
	var taken int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM drive_items WHERE drive_id = $1 "+
		"AND COALESCE(parent_id, '') = $2 AND name_key = $3 AND trashed_at IS NULL AND id <> $4",
		current.DriveID, parentKey(current.ParentID), key, itemID).Scan(&taken); err != nil {
		return Item{}, err
	}
	if taken > 0 {
		return Item{}, conflict("name_taken")
	}
	if _, err := tx.ExecContext(ctx, "UPDATE drive_items SET name = $1, name_key = $2, updated_by = $3, "+
		"updated_at = $4, version = version + 1 WHERE id = $5 AND workspace_id = $6 AND version = $7",
		name, key, actor.UserID, now, itemID, workspaceID, int64(expectedVersion)); err != nil {
		// A sibling took the name between the check and the update.
		if db.IsUniqueViolation(err) {
			return Item{}, conflict("name_taken")
		}
		return Item{}, err
	}
	if err := RecordItem(ctx, tx, workspaceID, actor, "drive.item_renamed", itemID, requestID,
		map[string]any{"drive_id": current.DriveID}, now); err != nil {
		return Item{}, err
	}
	recipients, err := Audience(ctx, tx, workspaceID, itemID)
	if err != nil {
		return Item{}, err
	}
	item, err := itemRow(ctx, tx, workspaceID, itemID)
	if err != nil {
		return Item{}, err
	}
	if err := tx.Commit(); err != nil {
		return Item{}, err
	}
	s.publish(ctx, workspaceID, recipients, itemChanged(current.DriveID, itemID))
	if item == nil {
		return Item{}, ErrNotFound
	}
	item.Role = role
	return *item, nil
}

// Move moves items (with their subtrees) into a folder or a drive root, in this drive or another one. A name that
// is taken at the target gets a " (1)" suffix.
func (s *Store) Move(ctx context.Context, workspaceID id.ID, actor *policy.Actor, itemIDs []id.ID, targetDrive id.ID,
	targetParent *id.ID, requestID string) ([]Item, error) {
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
	if _, err := TargetRole(ctx, tx, workspaceID, actor, targetDrive, targetParent); err != nil {
		return nil, err
	}
	type moveEvent struct {
		oldDrive, itemID id.ID
		before, after    []id.ID
	}
	moved := make([]Item, 0, len(itemIDs))
	var events []moveEvent
	for _, itemID := range itemIDs {
		item, role, err := EditableItem(ctx, tx, workspaceID, actor, itemID)
		if err != nil {
			return nil, err
		}
		root, err := WriteRoot(ctx, tx, workspaceID, actor, itemID)
		if err != nil {
			return nil, err
		}
		if root != nil {
			// A user who may edit the item only through a share stays inside the shared subtree and never moves
			// the shared folder itself.
			inside := false
			if targetParent != nil && item.DriveID == targetDrive {
				if inside, _, err = chainStats(ctx, tx, *targetParent, *root); err != nil {
					return nil, err
				}
			}
			if *root == itemID || !inside {
				return nil, ErrForbidden
			}
		}
		if item.DriveID != targetDrive {
			source, err := RoleOnDrive(ctx, tx, workspaceID, actor, item.DriveID)
			if err != nil {
				return nil, err
			}
			if !source.CanManage() {
				return nil, ErrForbidden
			}
		}
		var parentDepth int64
		if targetParent != nil {
			found, depth, err := chainStats(ctx, tx, *targetParent, itemID)
			if err != nil {
				return nil, err
			}
			if found {
				return nil, unprocessable("move_into_descendant")
			}
			parentDepth = depth
		}
		if item.DriveID == targetDrive && sameID(item.ParentID, targetParent) {
			same := *item
			same.Role = role
			moved = append(moved, same)
			continue
		}
		height, err := subtreeHeight(ctx, tx, itemID)
		if err != nil {
			return nil, err
		}
		if parentDepth+height > MaxDepth {
			return nil, unprocessable("too_deep")
		}
		before, err := Audience(ctx, tx, workspaceID, itemID)
		if err != nil {
			return nil, err
		}
		name, err := UniqueName(ctx, tx, targetDrive, targetParent, item.Name, item.Kind != "folder")
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE drive_items SET drive_id = $1, parent_id = $2, name = $3, "+
			"name_key = $4, updated_by = $5, updated_at = $6, version = version + 1 WHERE id = $7 AND workspace_id = $8",
			targetDrive, targetParent, name, NameKey(name), actor.UserID, now, itemID, workspaceID); err != nil {
			return nil, err
		}
		if item.DriveID != targetDrive {
			// One statement: the whole subtree changes drive together.
			if _, err := tx.ExecContext(ctx, "UPDATE drive_items SET drive_id = $1 WHERE id IN ("+
				"WITH RECURSIVE sub(id, depth) AS ( "+
				"SELECT id, 0 FROM drive_items WHERE parent_id = $2 "+
				"UNION ALL SELECT child.id, sub.depth + 1 FROM drive_items AS child "+
				"JOIN sub ON child.parent_id = sub.id WHERE sub.depth < 1000) SELECT id FROM sub) "+
				"AND workspace_id = $3", targetDrive, itemID, workspaceID); err != nil {
				return nil, err
			}
		}
		if err := RecordItem(ctx, tx, workspaceID, actor, "drive.item_moved", itemID, requestID, map[string]any{
			"from_drive_id": item.DriveID, "from_parent_id": item.ParentID,
			"to_drive_id": targetDrive, "to_parent_id": targetParent,
		}, now); err != nil {
			return nil, err
		}
		after, err := Audience(ctx, tx, workspaceID, itemID)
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
		if row.Role, err = RoleOnItem(ctx, tx, workspaceID, actor, itemID); err != nil {
			return nil, err
		}
		events = append(events, moveEvent{item.DriveID, itemID, before, after})
		moved = append(moved, *row)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, event := range events {
		var lost []id.ID
		for _, user := range event.before {
			if !containsID(event.after, user) {
				lost = append(lost, user)
			}
		}
		s.publish(ctx, workspaceID, lost, itemRemoved(event.oldDrive, event.itemID))
		s.publish(ctx, workspaceID, event.after, itemChanged(targetDrive, event.itemID))
	}
	return moved, nil
}

type copyRow struct {
	id        id.ID
	parent    *id.ID
	kind      string
	name      string
	blobID    *string
	mediaType *string
	byteSize  int64
	status    string
}

// Copy copies an item with its live subtree. The copy shares the blobs of the files; files that are not ready
// (still uploading, or failed) are left out, and copying such a file is 409 item_not_ready. Reading the source is
// enough; the target needs the editor role.
func (s *Store) Copy(ctx context.Context, workspaceID id.ID, actor *policy.Actor, itemID, targetDrive id.ID,
	targetParent *id.ID, requestID string) (Item, error) {
	now := timestamp.Now()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Item{}, err
	}
	defer tx.Rollback()
	sourceRole, err := RoleOnItem(ctx, tx, workspaceID, actor, itemID)
	if err != nil {
		return Item{}, err
	}
	if sourceRole == RoleNone {
		return Item{}, ErrNotFound
	}
	source, err := liveItem(ctx, tx, workspaceID, itemID)
	if err != nil {
		return Item{}, err
	}
	if source == nil {
		return Item{}, ErrNotFound
	}
	// A file still processing (or failed) has no blob yet; a copy of it would never be finished.
	if source.Kind != "folder" && source.Status != "ready" {
		return Item{}, conflict("item_not_ready")
	}
	role, err := TargetRole(ctx, tx, workspaceID, actor, targetDrive, targetParent)
	if err != nil {
		return Item{}, err
	}
	var parentDepth int64
	if targetParent != nil {
		found, depth, err := chainStats(ctx, tx, *targetParent, itemID)
		if err != nil {
			return Item{}, err
		}
		if found {
			return Item{}, unprocessable("move_into_descendant")
		}
		parentDepth = depth
	}
	height, err := subtreeHeight(ctx, tx, itemID)
	if err != nil {
		return Item{}, err
	}
	if parentDepth+height > MaxDepth {
		return Item{}, unprocessable("too_deep")
	}
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("WITH RECURSIVE sub(id, depth) AS ( "+
		"SELECT id, 0 FROM drive_items WHERE id = $1 "+
		"UNION ALL SELECT child.id, sub.depth + 1 FROM drive_items AS child "+
		"JOIN sub ON child.parent_id = sub.id WHERE child.trashed_at IS NULL AND sub.depth < 1000) "+
		"SELECT drive_items.id, drive_items.parent_id, drive_items.kind, drive_items.name, "+
		"drive_items.blob_id, drive_items.media_type, drive_items.byte_size, drive_items.status "+
		"FROM drive_items JOIN sub ON sub.id = drive_items.id "+
		"WHERE drive_items.kind = 'folder' OR drive_items.status = 'ready' "+
		"ORDER BY sub.depth, drive_items.name_key, drive_items.id LIMIT %d", maxCopyItems+1), itemID)
	if err != nil {
		return Item{}, err
	}
	var sources []copyRow
	for rows.Next() {
		var row copyRow
		if err := rows.Scan(&row.id, &row.parent, &row.kind, &row.name, &row.blobID, &row.mediaType, &row.byteSize,
			&row.status); err != nil {
			rows.Close()
			return Item{}, err
		}
		sources = append(sources, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Item{}, err
	}
	if len(sources) > maxCopyItems {
		return Item{}, unprocessable("copy_too_large")
	}
	rootName, err := UniqueName(ctx, tx, targetDrive, targetParent, source.Name, source.Kind != "folder")
	if err != nil {
		return Item{}, err
	}
	newRoot := id.New()
	newIDs := make(map[id.ID]id.ID, len(sources))
	copies := make([]copyRow, 0, len(sources))
	for _, row := range sources {
		copied := row
		if row.id == itemID {
			copied.id, copied.parent, copied.name = newRoot, targetParent, rootName
		} else {
			copied.id = id.New()
			copied.parent = nil
			if row.parent != nil {
				if parent, ok := newIDs[*row.parent]; ok {
					copied.parent = &parent
				}
			}
		}
		newIDs[row.id] = copied.id
		copies = append(copies, copied)
	}
	for start := 0; start < len(copies); start += batchRows {
		insert := db.NewSqlBuilder("INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, " +
			"name_key, blob_id, media_type, byte_size, status, created_by, updated_by, created_at, updated_at, version) " +
			"VALUES ")
		for index, copied := range copies[start:min(start+batchRows, len(copies))] {
			if index > 0 {
				insert.Push(", ")
			}
			insert.Push("(").PushBind(copied.id)
			for _, value := range []any{workspaceID, targetDrive, copied.parent, copied.kind, copied.name,
				NameKey(copied.name), copied.blobID, copied.mediaType, copied.byteSize, copied.status, actor.UserID,
				actor.UserID, now, now} {
				insert.Push(", ").PushBind(value)
			}
			insert.Push(", 0)")
		}
		if _, err := tx.ExecContext(ctx, insert.SQL(), insert.Args()...); err != nil {
			return Item{}, err
		}
	}
	if err := RecordItem(ctx, tx, workspaceID, actor, "drive.item_copied", newRoot, requestID, map[string]any{
		"source_id": itemID, "drive_id": targetDrive, "parent_id": targetParent, "items": len(copies),
	}, now); err != nil {
		return Item{}, err
	}
	recipients, err := Audience(ctx, tx, workspaceID, newRoot)
	if err != nil {
		return Item{}, err
	}
	item, err := itemRow(ctx, tx, workspaceID, newRoot)
	if err != nil {
		return Item{}, err
	}
	if err := tx.Commit(); err != nil {
		return Item{}, err
	}
	s.publish(ctx, workspaceID, recipients, itemChanged(targetDrive, newRoot))
	if item == nil {
		return Item{}, ErrNotFound
	}
	item.Role = role
	return *item, nil
}

// Star stars or unstars an item for the caller. Any role on the item may star it.
func (s *Store) Star(ctx context.Context, workspaceID id.ID, actor *policy.Actor, itemID id.ID, on bool) error {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := requireVisible(ctx, tx, workspaceID, actor, itemID); err != nil {
		return err
	}
	if on {
		_, err = tx.ExecContext(ctx, "INSERT INTO drive_stars (user_id, item_id, created_at) VALUES ($1, $2, $3) "+
			"ON CONFLICT (user_id, item_id) DO NOTHING", actor.UserID, itemID, timestamp.Now())
	} else {
		_, err = tx.ExecContext(ctx, "DELETE FROM drive_stars WHERE user_id = $1 AND item_id = $2", actor.UserID, itemID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Search is the items whose name contains q, among everything the caller sees (live items only), by name.
func (s *Store) Search(ctx context.Context, workspaceID id.ID, actor *policy.Actor, query SearchQuery) (HitPage, error) {
	limit := pageLimit(query.Limit)
	q := strings.TrimSpace(query.Q)
	if utf8.RuneCountInString(q) > NameLimit || strings.IndexFunc(q, unicode.IsControl) >= 0 {
		return HitPage{}, invalid("q")
	}
	var kind string
	if query.Kind != nil {
		condition, ok := kindConditions[*query.Kind]
		if !ok {
			return HitPage{}, invalid("kind")
		}
		kind = condition
	}
	var cursorKey, cursorID string
	if query.Cursor != nil {
		var ok bool
		if _, cursorKey, cursorID, ok = decodeCursor(*query.Cursor); !ok {
			return HitPage{}, invalid("cursor")
		}
	}
	sql := visibleQuery(workspaceID, actor, "")
	sql.Push(" AND drive_items.name_key LIKE ").PushBind("%" + escapeLike(NameKey(q)) + "%")
	sql.Push(" ESCAPE '\\'")
	if kind != "" {
		sql.Push(" AND (" + kind + ")")
	}
	if query.DriveID != nil {
		sql.Push(" AND drive_items.drive_id = ").PushBind(*query.DriveID)
	}
	if query.Cursor != nil {
		sql.Push(" AND (drive_items.name_key > ").PushBind(cursorKey)
		sql.Push(" OR (drive_items.name_key = ").PushBind(cursorKey)
		sql.Push(" AND drive_items.id > ").PushBind(cursorID)
		sql.Push("))")
	}
	sql.Push(" ORDER BY drive_items.name_key ASC, drive_items.id ASC LIMIT ").PushBind(int64(limit + 1))
	items, keys, err := s.hits(ctx, workspaceID, actor, sql)
	if err != nil {
		return HitPage{}, err
	}
	page := HitPage{Items: items}
	if len(items) > limit {
		page.Items = items[:limit]
		last := page.Items[limit-1]
		cursor := encodeCursor(0, keys[limit-1], last.Item.ID)
		page.NextCursor = &cursor
	}
	return page, s.fillPaths(ctx, workspaceID, actor, page.Items)
}

// Recent is the items the caller opened or created (files), newest activity first.
func (s *Store) Recent(ctx context.Context, workspaceID id.ID, actor *policy.Actor, limit uint64) (HitPage, error) {
	n := pageLimit(limit)
	const activity = "(CASE WHEN drive_item_views.viewed_at IS NOT NULL " +
		"AND drive_item_views.viewed_at > drive_items.created_at " +
		"THEN drive_item_views.viewed_at ELSE drive_items.created_at END)"
	sql := visibleQuery(workspaceID, actor, " LEFT JOIN drive_item_views ON drive_item_views.item_id = drive_items.id "+
		"AND drive_item_views.user_id = $1")
	sql.Push(" AND (drive_item_views.user_id IS NOT NULL OR (drive_items.created_by = $1 AND drive_items.kind = 'file'))")
	sql.Push(" ORDER BY " + activity + " DESC, drive_items.id DESC LIMIT ").PushBind(int64(n))
	items, _, err := s.hits(ctx, workspaceID, actor, sql)
	if err != nil {
		return HitPage{}, err
	}
	return HitPage{Items: items}, s.fillPaths(ctx, workspaceID, actor, items)
}

// Starred is the items the caller starred and still sees, the latest star first.
func (s *Store) Starred(ctx context.Context, workspaceID id.ID, actor *policy.Actor, limit uint64) (HitPage, error) {
	n := pageLimit(limit)
	sql := visibleQuery(workspaceID, actor,
		" JOIN drive_stars ON drive_stars.item_id = drive_items.id AND drive_stars.user_id = $1")
	sql.Push(" ORDER BY drive_stars.created_at DESC, drive_items.id DESC LIMIT ").PushBind(int64(n))
	items, _, err := s.hits(ctx, workspaceID, actor, sql)
	if err != nil {
		return HitPage{}, err
	}
	return HitPage{Items: items}, s.fillPaths(ctx, workspaceID, actor, items)
}

// RecordView notes that the caller opened the item (for Recent).
func (s *Store) RecordView(ctx context.Context, workspaceID id.ID, actor *policy.Actor, itemID id.ID) error {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := requireVisible(ctx, tx, workspaceID, actor, itemID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO drive_item_views (user_id, item_id, viewed_at) VALUES ($1, $2, $3) "+
		"ON CONFLICT (user_id, item_id) DO UPDATE SET viewed_at = excluded.viewed_at",
		actor.UserID, itemID, timestamp.Now()); err != nil {
		return err
	}
	return tx.Commit()
}

// pathsOf is, for each item, its ancestors, top first (the item itself is not in it). For a user who reaches the
// item only through a share, the path starts at the shared folder, so the ancestors above it are never shown. A
// bounded number of queries: one for all the chains of each batch, one for each drive's role and one for the share
// roots.
func pathsOf(ctx context.Context, q db.Querier, workspaceID id.ID, actor *policy.Actor, items []itemKey) (map[id.ID][]Crumb, error) {
	paths := make(map[id.ID][]Crumb, len(items))
	for _, key := range items {
		paths[key.item] = []Crumb{}
	}
	for start := 0; start < len(items); start += maxPage {
		sql := db.NewSqlBuilder("WITH RECURSIVE chain(origin, id, parent_id, depth) AS ( " +
			"SELECT id, id, parent_id, 0 FROM drive_items WHERE id IN (")
		list := sql.Separated(", ")
		for _, key := range items[start:min(start+maxPage, len(items))] {
			list.PushBind(key.item)
		}
		sql.Push(") UNION ALL " +
			"SELECT chain.origin, parent.id, parent.parent_id, chain.depth + 1 FROM drive_items AS parent " +
			"JOIN chain ON parent.id = chain.parent_id WHERE chain.depth < 1000) " +
			"SELECT chain.origin, drive_items.id, drive_items.name FROM chain " +
			"JOIN drive_items ON drive_items.id = chain.id WHERE chain.depth > 0 " +
			"ORDER BY chain.origin, chain.depth DESC")
		rows, err := q.QueryContext(ctx, sql.SQL(), sql.Args()...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var origin id.ID
			var crumb Crumb
			if err := rows.Scan(&origin, &crumb.ID, &crumb.Name); err != nil {
				rows.Close()
				return nil, err
			}
			paths[origin] = append(paths[origin], crumb)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	roots, err := shareRoots(ctx, q, workspaceID, actor, items)
	if err != nil {
		return nil, err
	}
	for itemID, root := range roots {
		// The ancestors above the shared folder are never shown.
		path, ok := paths[itemID]
		if !ok {
			continue
		}
		trimmed := []Crumb{}
		for index, crumb := range path {
			if crumb.ID == root {
				trimmed = path[index:]
				break
			}
		}
		paths[itemID] = trimmed
	}
	return paths, nil
}

// escapeLike is value as a LIKE pattern that matches it literally (with ESCAPE '\').
func escapeLike(value string) string {
	var pattern strings.Builder
	for _, character := range value {
		if character == '%' || character == '_' || character == '\\' {
			pattern.WriteByte('\\')
		}
		pattern.WriteRune(character)
	}
	return pattern.String()
}

// kindConditions is the SQL that keeps the items of a type filter.
var kindConditions = map[string]string{
	"folder": "drive_items.kind = 'folder'",
	"image":  "drive_items.kind = 'file' AND drive_items.media_type LIKE 'image/%'",
	"video":  "drive_items.kind = 'file' AND drive_items.media_type LIKE 'video/%'",
	"audio":  "drive_items.kind = 'file' AND drive_items.media_type LIKE 'audio/%'",
	"pdf":    "drive_items.kind = 'file' AND drive_items.media_type = 'application/pdf'",
	"text":   "drive_items.kind = 'file' AND drive_items.media_type LIKE 'text/%'",
	"other": "drive_items.kind = 'file' AND NOT (COALESCE(drive_items.media_type, '') LIKE 'image/%' " +
		"OR COALESCE(drive_items.media_type, '') LIKE 'video/%' " +
		"OR COALESCE(drive_items.media_type, '') LIKE 'audio/%' " +
		"OR COALESCE(drive_items.media_type, '') = 'application/pdf' " +
		"OR COALESCE(drive_items.media_type, '') LIKE 'text/%')",
}

// visibleQuery is the start of a query over the items the caller sees in the workspace, live only, one row for
// each item with the highest role. It binds the caller ($1) and the workspace, so the text that follows is a list
// of conditions joined with AND. extraJoin may use $1 for the caller.
func visibleQuery(workspaceID id.ID, actor *policy.Actor, extraJoin string) *db.SqlBuilder {
	columns := strings.Split(itemColumns, ", ")
	for i, column := range columns {
		columns[i] = "drive_items." + column
	}
	sql := db.NewSqlBuilder(visibleItemsCTE("$1") + " SELECT " + strings.Join(columns, ", ") +
		", drive_items.name_key, visible_rank.role_rank FROM drive_items " +
		"JOIN (SELECT item_id, CAST(MAX(CASE role WHEN 'viewer' THEN 1 WHEN 'commenter' THEN 2 " +
		"WHEN 'editor' THEN 3 WHEN 'manager' THEN 4 ELSE 5 END) AS BIGINT) AS role_rank " +
		"FROM visible GROUP BY item_id) AS visible_rank ON visible_rank.item_id = drive_items.id" + extraJoin +
		" WHERE EXISTS (SELECT 1 FROM memberships AS hit_member WHERE hit_member.user_id = ")
	sql.PushBind(actor.UserID)
	sql.Push(" AND hit_member.workspace_id = ").PushBind(workspaceID)
	sql.Push(") AND drive_items.workspace_id = ").PushBind(workspaceID)
	sql.Push(" AND drive_items.trashed_at IS NULL")
	return sql
}

// hits runs a visibleQuery: the items with their roles (paths still empty) and their name keys.
func (s *Store) hits(ctx context.Context, workspaceID id.ID, actor *policy.Actor, query *db.SqlBuilder) ([]ItemHit, []string, error) {
	rows, err := s.db.Pool().QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := []ItemHit{}
	var keys []string
	for rows.Next() {
		var item Item
		var key string
		var rank int64
		if err := rows.Scan(append(itemFields(&item), &key, &rank)...); err != nil {
			return nil, nil, err
		}
		item.Role = roleFromRank(rank)
		items = append(items, ItemHit{Item: item, Path: []Crumb{}})
		keys = append(keys, key)
	}
	return items, keys, rows.Err()
}

// fillPaths sets the path of each hit.
func (s *Store) fillPaths(ctx context.Context, workspaceID id.ID, actor *policy.Actor, hits []ItemHit) error {
	if len(hits) == 0 {
		return nil
	}
	keys := make([]itemKey, 0, len(hits))
	for _, hit := range hits {
		keys = append(keys, itemKey{hit.Item.ID, hit.Item.DriveID})
	}
	paths, err := pathsOf(ctx, s.db.Pool(), workspaceID, actor, keys)
	if err != nil {
		return err
	}
	for i := range hits {
		if path, ok := paths[hits[i].Item.ID]; ok {
			hits[i].Path = path
		}
	}
	return nil
}

func roleFromRank(rank int64) Role {
	switch rank {
	case 1:
		return Viewer
	case 2:
		return Commenter
	case 3:
		return Editor
	case 4:
		return Manager
	}
	return Owner
}

func pageLimit(limit uint64) int {
	if limit == 0 {
		return defaultPage
	}
	return int(min(limit, maxPage))
}

// UniqueName is the first of name, "name (1)", "name (2)", … that no live sibling holds (compared without regard
// to case). The suffix goes before the extension: "report (1).pdf"; splitExtension is false for a folder, whose
// name has no extension. A name of the full length loses the end of its stem, so the result never exceeds
// NameLimit characters. For create, upload, move, copy and restore. One query reads the keys of the siblings that
// start like the name; the free number is picked in memory.
func UniqueName(ctx context.Context, q db.Querier, driveID id.ID, parentID *id.ID, wanted string,
	splitExtension bool) (string, error) {
	stem, extension := wanted, ""
	if splitExtension {
		stem, extension = splitName(wanted)
	}
	extensionChars := utf8.RuneCountInString(extension)
	// The last character of a key can depend on what follows it (a final sigma), so it stays out of the prefix. A
	// long stem is trimmed to fit a suffix of up to " (10000)", so only its start is common to all candidates.
	shared := takeRunes(stem, max(NameLimit-(8+extensionChars), 0))
	prefix := []rune(NameKey(shared))
	if len(prefix) > 0 {
		prefix = prefix[:len(prefix)-1]
	}
	pattern := escapeLike(string(prefix)) + "%"
	keys, err := texts(ctx, q, "SELECT name_key FROM drive_items WHERE drive_id = $1 AND COALESCE(parent_id, '') = $2 "+
		"AND trashed_at IS NULL AND name_key LIKE $3 ESCAPE '\\'", driveID, parentKey(parentID), pattern)
	if err != nil {
		return "", err
	}
	taken := make(map[string]bool, len(keys))
	for _, key := range keys {
		taken[key] = true
	}
	if !taken[NameKey(wanted)] {
		return wanted, nil
	}
	for number := 1; number <= maxSuffix; number++ {
		suffix := fmt.Sprintf(" (%d)", number)
		room := max(NameLimit-(utf8.RuneCountInString(suffix)+extensionChars), 0)
		candidate := takeRunes(stem, room) + suffix + extension
		if !taken[NameKey(candidate)] {
			return candidate, nil
		}
	}
	return "", errors.New("no free name among the siblings")
}

func takeRunes(value string, n int) string {
	count := 0
	for index := range value {
		if count == n {
			return value[:index]
		}
		count++
	}
	return value
}

// splitName is ("report", ".pdf") for "report.pdf"; a leading dot or a very long tail is not an extension.
func splitName(name string) (string, string) {
	index := strings.LastIndexByte(name, '.')
	if index > 0 && index+1 < len(name) && len(name)-index <= 16 {
		return name[:index], name[index:]
	}
	return name, ""
}

// NameKey is the sibling-index key of a name: the name in lower case, as Rust's str::to_lowercase makes it (full
// case mapping: İ becomes "i̇", and a final capital sigma becomes ς).
func NameKey(name string) string {
	var key strings.Builder
	key.Grow(len(name))
	for index, r := range name {
		switch r {
		case 'İ':
			key.WriteString("i̇")
		case 'Σ':
			if finalSigma(name, index) {
				key.WriteRune('ς')
			} else {
				key.WriteRune('σ')
			}
		default:
			key.WriteRune(unicode.ToLower(r))
		}
	}
	return key.String()
}

// finalSigma is the Final_Sigma condition for the Σ at byte index: a cased letter before it (case-ignorable
// characters skipped), and no cased letter after it.
func finalSigma(name string, index int) bool {
	before := false
	for i := index; i > 0; {
		r, size := utf8.DecodeLastRuneInString(name[:i])
		i -= size
		if caseIgnorable(r) {
			continue
		}
		before = cased(r)
		break
	}
	if !before {
		return false
	}
	for _, r := range name[index+len("Σ"):] {
		if caseIgnorable(r) {
			continue
		}
		return !cased(r)
	}
	return true
}

func cased(r rune) bool {
	return unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r) ||
		unicode.In(r, unicode.Other_Lowercase, unicode.Other_Uppercase)
}

func caseIgnorable(r rune) bool {
	switch r {
	case '\'', '.', ':', '^', '`', '·', '‘', '’', '․', '︓', '﹒', '﹕', '＇',
		'．', '：':
		return true
	}
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk)
}

// parentKey is the sibling-index key of a parent: the root is the empty string, as in the unique index.
func parentKey(parent *id.ID) string {
	if parent == nil {
		return ""
	}
	return parent.String()
}

// ItemName is a valid item name, trimmed: 1 to 255 characters, no "/", no control character, not "." or "..".
func ItemName(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || utf8.RuneCountInString(value) > NameLimit || strings.Contains(value, "/") ||
		strings.IndexFunc(value, unicode.IsControl) >= 0 || value == "." || value == ".." {
		return "", invalid("name")
	}
	return value, nil
}

// chainStats is whether ancestor is item or one of its ancestors, and how many items the chain from item up to
// its root holds (the depth of item). A chain that ends before a root (a cycle, or deeper than the walk cap) is an
// error, never "not an ancestor".
func chainStats(ctx context.Context, q db.Querier, item, ancestor id.ID) (bool, int64, error) {
	var count, hits, roots int64
	if err := q.QueryRowContext(ctx, itemChainCTE+" SELECT COUNT(*), "+
		"CAST(COALESCE(SUM(CASE WHEN id = $2 THEN 1 ELSE 0 END), 0) AS BIGINT), "+
		"CAST(COALESCE(SUM(CASE WHEN parent_id IS NULL THEN 1 ELSE 0 END), 0) AS BIGINT) FROM chain",
		item, ancestor).Scan(&count, &hits, &roots); err != nil {
		return false, 0, err
	}
	if count > 0 && roots == 0 {
		return false, 0, errors.New("the parent chain of a drive item has a cycle or is too deep")
	}
	return hits > 0, count, nil
}

// subtreeHeight is the height of the subtree of item: 1 for an item without children. A walk that reaches the cap
// counts as too deep.
func subtreeHeight(ctx context.Context, q db.Querier, item id.ID) (int64, error) {
	var deepest int64
	err := q.QueryRowContext(ctx, "WITH RECURSIVE sub(id, depth) AS ( "+
		"SELECT id, 1 FROM drive_items WHERE id = $1 "+
		"UNION ALL SELECT child.id, sub.depth + 1 FROM drive_items AS child "+
		"JOIN sub ON child.parent_id = sub.id WHERE sub.depth < 1000) "+
		"SELECT CAST(COALESCE(MAX(depth), 0) AS BIGINT) FROM sub", item).Scan(&deepest)
	return deepest, err
}

// TargetRole is the role on a folder or drive root that receives new items: it must exist (else ErrNotFound), the
// folder must be live and in driveID (else a 422 on parent_id), and the role must allow editing (else
// ErrForbidden).
func TargetRole(ctx context.Context, q db.Querier, workspaceID id.ID, actor *policy.Actor, driveID id.ID,
	parentID *id.ID) (Role, error) {
	var role Role
	var err error
	if parentID != nil {
		if role, err = RoleOnItem(ctx, q, workspaceID, actor, *parentID); err != nil {
			return RoleNone, err
		}
		if role == RoleNone {
			return RoleNone, ErrNotFound
		}
		folder, err := liveItem(ctx, q, workspaceID, *parentID)
		if err != nil {
			return RoleNone, err
		}
		if folder == nil {
			return RoleNone, ErrNotFound
		}
		if folder.DriveID != driveID || folder.Kind != "folder" {
			return RoleNone, invalid("parent_id")
		}
	} else {
		if role, err = RoleOnDrive(ctx, q, workspaceID, actor, driveID); err != nil {
			return RoleNone, err
		}
		if role == RoleNone {
			return RoleNone, ErrNotFound
		}
	}
	if !role.CanEdit() {
		return RoleNone, ErrForbidden
	}
	return role, nil
}

// EditableItem is a live item the actor may edit: no role or a trashed item is ErrNotFound, a low role
// ErrForbidden.
func EditableItem(ctx context.Context, q db.Querier, workspaceID id.ID, actor *policy.Actor, itemID id.ID) (*Item, Role,
	error) {
	role, err := RoleOnItem(ctx, q, workspaceID, actor, itemID)
	if err != nil {
		return nil, RoleNone, err
	}
	if role == RoleNone {
		return nil, RoleNone, ErrNotFound
	}
	item, err := liveItem(ctx, q, workspaceID, itemID)
	if err != nil {
		return nil, RoleNone, err
	}
	if item == nil {
		return nil, RoleNone, ErrNotFound
	}
	if !role.CanEdit() {
		return nil, RoleNone, ErrForbidden
	}
	return item, role, nil
}

func requireVisible(ctx context.Context, q db.Querier, workspaceID id.ID, actor *policy.Actor, itemID id.ID) error {
	role, err := RoleOnItem(ctx, q, workspaceID, actor, itemID)
	if err != nil {
		return err
	}
	if role == RoleNone {
		return ErrNotFound
	}
	return nil
}

func itemFields(item *Item) []any {
	return []any{&item.ID, &item.DriveID, &item.ParentID, &item.Kind, &item.Name, &item.MediaType, &item.ByteSize,
		&item.Status, &item.CreatedBy, &item.UpdatedBy, &item.CreatedAt, &item.UpdatedAt, &item.TrashedAt,
		&item.Version}
}

// ItemRow is the item (live or trashed), or nil.
func ItemRow(ctx context.Context, q db.Querier, workspaceID, itemID id.ID) (*Item, error) {
	return itemRow(ctx, q, workspaceID, itemID)
}

func itemRow(ctx context.Context, q db.Querier, workspaceID, itemID id.ID) (*Item, error) {
	var item Item
	err := q.QueryRowContext(ctx, "SELECT "+itemColumns+" FROM drive_items WHERE id = $1 AND workspace_id = $2",
		itemID, workspaceID).Scan(itemFields(&item)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// liveItem is the item when it is not in the trash, or nil.
func liveItem(ctx context.Context, q db.Querier, workspaceID, itemID id.ID) (*Item, error) {
	item, err := itemRow(ctx, q, workspaceID, itemID)
	if err != nil || item == nil || item.TrashedAt != nil {
		return nil, err
	}
	return item, nil
}

// RecordItem writes the audit row of a change to an item (resource drive_item).
func RecordItem(ctx context.Context, tx *sql.Tx, workspaceID id.ID, actor *policy.Actor, action string, itemID id.ID,
	requestID string, metadata map[string]any, now timestamp.Millis) error {
	return audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actor.UserID, Action: action,
		Outcome: audit.Success, ResourceType: "drive_item", ResourceID: &itemID, RequestID: requestID,
		Metadata: metadata, Now: now})
}

// cursorKey is the sort value of a cursor with the type of the sort column.
func cursorKey(sort SortKey, key string) (any, error) {
	if sort == SortModified || sort == SortSize {
		number, err := strconv.ParseInt(key, 10, 64)
		if err != nil {
			return nil, invalid("cursor")
		}
		return number, nil
	}
	return key, nil
}

// encodeCursor is the hex of "group \n id \n sort value"; the sort value is last, as a name may hold anything.
func encodeCursor(group int64, key string, itemID id.ID) string {
	return hex.EncodeToString([]byte(fmt.Sprintf("%d\n%s\n%s", group, itemID, key)))
}

// decodeCursor is the group (0 or 1), sort value and id of a cursor.
func decodeCursor(cursor string) (int64, string, string, bool) {
	for i := 0; i < len(cursor); i++ {
		if cursor[i] >= 0x80 {
			return 0, "", "", false
		}
	}
	raw, err := hex.DecodeString(cursor)
	if err != nil || !utf8.Valid(raw) {
		return 0, "", "", false
	}
	parts := strings.SplitN(string(raw), "\n", 3)
	if len(parts) != 3 {
		return 0, "", "", false
	}
	group, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || (group != 0 && group != 1) {
		return 0, "", "", false
	}
	cursorID, err := id.Parse(parts[1])
	if err != nil {
		return 0, "", "", false
	}
	// Postgres refuses a NUL in text.
	if strings.ContainsRune(parts[2], 0) {
		return 0, "", "", false
	}
	return group, parts[2], cursorID.String(), true
}

func distinct(values []id.ID) []id.ID {
	seen := make(map[id.ID]bool, len(values))
	out := make([]id.ID, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	return out
}

func containsID(values []id.ID, value id.ID) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}
