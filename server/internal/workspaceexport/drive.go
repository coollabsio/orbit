package workspaceexport

// The Drive section of an export: drive/drives.json and drive/<drive-id>/items-<n>.json.
//
// A full export holds the My Drive of the requester and the shared drives the requester has a role on (a member,
// or someone who sees the linked project), a personal export only the My Drive. Another member's My Drive is never
// exported, not even for an owner or an administrator, and neither are items that are only reachable through a share
// on another member's My Drive. Only live (not trashed), ready folders and files are written, like the trashed
// pages that no export holds; unfinished uploads are not. Items go out in pages of drivePage rows, parents before
// children, and the file bytes stream through the fileSet, so no step holds a whole drive in memory.

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/drive"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// drivePage is the items of one items-<n>.json file.
const drivePage int64 = 500

// driveItemsQuery is the folders and files of a drive, parents first: by depth, then id. The depth cap only stops
// a parent_id cycle.
const driveItemsQuery = "WITH RECURSIVE tree(id, depth) AS ( " +
	"SELECT id, 1 FROM drive_items WHERE drive_id = $1 AND parent_id IS NULL AND trashed_at IS NULL " +
	"AND status = 'ready' AND kind IN ('folder', 'file') " +
	"UNION ALL " +
	"SELECT child.id, tree.depth + 1 FROM drive_items AS child JOIN tree ON child.parent_id = tree.id " +
	"WHERE child.trashed_at IS NULL AND child.status = 'ready' AND child.kind IN ('folder', 'file') " +
	"AND tree.depth < 1000) " +
	"SELECT drive_items.id, drive_items.parent_id, drive_items.kind, drive_items.name, drive_items.media_type, " +
	"drive_items.byte_size, drive_items.created_by, drive_items.updated_by, drive_items.created_at, " +
	"drive_items.updated_at, drive_items.blob_id, CAST(tree.depth AS BIGINT) AS depth, " +
	"attachment_blobs.storage_key, attachment_blobs.deleted_at AS blob_deleted_at " +
	"FROM tree JOIN drive_items ON drive_items.id = tree.id " +
	"LEFT JOIN attachment_blobs ON attachment_blobs.id = drive_items.blob_id " +
	"WHERE tree.depth > $2 OR (tree.depth = $2 AND drive_items.id > $3) " +
	"ORDER BY tree.depth, drive_items.id LIMIT $4"

type exportedDrive struct {
	id, kind                             string
	name, icon, projectID, owner, author *string
	createdAt                            int64
}

const driveColumns = "SELECT id, kind, name, icon, project_id, owner_user_id, created_by, created_at FROM drives "

func scanDrive(rows *sql.Rows) (exportedDrive, error) {
	var d exportedDrive
	err := rows.Scan(&d.id, &d.kind, &d.name, &d.icon, &d.projectID, &d.owner, &d.author, &d.createdAt)
	return d, err
}

func driveEntries(ctx context.Context, source *source, zip *zipSink, people *people, set *fileSet) error {
	pool := source.db.Pool()
	workspace, actor := source.workspaceID.String(), source.actorID.String()
	var listed []exportedDrive
	if err := each(ctx, pool, driveColumns+"WHERE workspace_id = $1 AND kind = 'personal' AND owner_user_id = $2 "+
		"AND deleted_at IS NULL", []any{workspace, actor}, func(rows *sql.Rows) error {
		d, err := scanDrive(rows)
		listed = append(listed, d)
		return err
	}); err != nil {
		return err
	}
	if source.mode == ModeFull {
		requester, err := access.Actor(ctx, pool, source.workspaceID, source.actorID)
		if err != nil {
			return dbErr(err)
		}
		if requester != nil {
			var shared []exportedDrive
			if err := each(ctx, pool, driveColumns+"WHERE workspace_id = $1 AND kind = 'shared' "+
				"AND deleted_at IS NULL ORDER BY lower(name), id", []any{workspace}, func(rows *sql.Rows) error {
				d, err := scanDrive(rows)
				shared = append(shared, d)
				return err
			}); err != nil {
				return err
			}
			for _, d := range shared {
				driveID, err := id.Parse(d.id)
				if err != nil {
					continue
				}
				role, err := drive.RoleOnDrive(ctx, pool, source.workspaceID, requester, driveID)
				if err != nil {
					return dbErr(err)
				}
				if role != drive.RoleNone {
					listed = append(listed, d)
				}
			}
		}
	}
	if len(listed) == 0 {
		return nil
	}

	documents := make([]any, 0, len(listed))
	for _, d := range listed {
		if ctx.Err() != nil {
			return ErrCancelled
		}
		members := []any{}
		if err := each(ctx, pool, "SELECT user_id, role, added_by, created_at FROM drive_members "+
			"WHERE drive_id = $1 ORDER BY created_at, user_id", []any{d.id}, func(rows *sql.Rows) error {
			var userID, role string
			var addedBy *string
			var createdAt int64
			if err := rows.Scan(&userID, &role, &addedBy, &createdAt); err != nil {
				return err
			}
			members = append(members, object{"user": people.of(&userID), "role": role,
				"added_by": people.of(addedBy), "created_at": jsonTime(createdAt)})
			return nil
		}); err != nil {
			return err
		}
		if err := driveItems(ctx, source, zip, people, set, d.id); err != nil {
			return err
		}
		documents = append(documents, object{
			"id":         d.id,
			"kind":       d.kind,
			"name":       optional(d.name),
			"icon":       optional(d.icon),
			"project_id": optional(d.projectID),
			"owner":      people.of(d.owner),
			"created_by": people.of(d.author),
			"created_at": jsonTime(d.createdAt),
			"members":    members,
		})
	}
	return zip.json("drive/drives.json", object{"drives": documents})
}

// driveItems writes the items of one drive, a page at a time.
func driveItems(ctx context.Context, source *source, zip *zipSink, people *people, set *fileSet,
	driveID string) error {
	pool := source.db.Pool()
	depth, after := int64(0), ""
	for page := 1; ; page++ {
		if ctx.Err() != nil {
			return ErrCancelled
		}
		type row struct {
			id, kind, name                   string
			parentID, mediaType, blobID      *string
			createdBy, updatedBy, storageKey *string
			byteSize, depth                  int64
			createdAt, updatedAt             int64
			blobDeletedAt                    *int64
		}
		var rows []row
		if err := each(ctx, pool, driveItemsQuery, []any{driveID, depth, after, drivePage},
			func(scan *sql.Rows) error {
				var r row
				if err := scan.Scan(&r.id, &r.parentID, &r.kind, &r.name, &r.mediaType, &r.byteSize, &r.createdBy,
					&r.updatedBy, &r.createdAt, &r.updatedAt, &r.blobID, &r.depth, &r.storageKey,
					&r.blobDeletedAt); err != nil {
					return err
				}
				rows = append(rows, r)
				return nil
			}); err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		last := rows[len(rows)-1]
		depth, after = last.depth, last.id

		query := db.NewSqlBuilder("SELECT item_id, user_id, role, shared_by, created_at FROM drive_shares " +
			"WHERE item_id IN (")
		ids := query.Separated(", ")
		for _, r := range rows {
			ids.PushBind(r.id)
		}
		query.Push(") ORDER BY item_id, created_at, user_id")
		shares := grouped{}
		if err := each(ctx, pool, query.SQL(), query.Args(), func(scan *sql.Rows) error {
			var itemID, userID, role string
			var sharedBy *string
			var createdAt int64
			if err := scan.Scan(&itemID, &userID, &role, &sharedBy, &createdAt); err != nil {
				return err
			}
			shares.push(itemID, object{"user": people.of(&userID), "role": role, "shared_by": people.of(sharedBy),
				"created_at": jsonTime(createdAt)})
			return nil
		}); err != nil {
			return err
		}

		document := make([]any, 0, len(rows))
		for _, r := range rows {
			var path any
			if r.blobID != nil {
				mediaType := "application/octet-stream"
				if r.mediaType != nil {
					mediaType = *r.mediaType
				}
				// A blob row that is gone reads as a file deleted from storage.
				deletedAt := r.blobDeletedAt
				if r.storageKey == nil && deletedAt == nil {
					deletedAt = new(int64)
				}
				storageKey := ""
				if r.storageKey != nil {
					storageKey = *r.storageKey
				}
				path = set.add(*r.blobID, storageKey, deletedAt, r.name, mediaType)
			}
			document = append(document, object{
				"id":         r.id,
				"parent_id":  optional(r.parentID),
				"kind":       r.kind,
				"name":       r.name,
				"media_type": optional(r.mediaType),
				"size_bytes": r.byteSize,
				"depth":      r.depth,
				"created_by": people.of(r.createdBy),
				"updated_by": people.of(r.updatedBy),
				"created_at": jsonTime(r.createdAt),
				"updated_at": jsonTime(r.updatedAt),
				"blob_id":    optional(r.blobID),
				"path":       path,
				"shares":     shares.take(r.id),
			})
		}
		if err := zip.json(fmt.Sprintf("drive/%s/items-%05d.json", driveID, page), document); err != nil {
			return err
		}
		if int64(len(rows)) < drivePage {
			return nil
		}
	}
}
