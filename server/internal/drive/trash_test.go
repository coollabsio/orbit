package drive_test

// Ported from tests/drive_trash.rs: trash, restore, delete forever, empty trash and the 30-day retention.

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/coollabsio/orbit/server/internal/drive"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/workspaces"
)

func (f *fixture) trash(u tuser, ids ...id.ID) (int, js) {
	f.t.Helper()
	list := make([]string, len(ids))
	for i, itemID := range ids {
		list[i] = itemID.String()
	}
	return f.do("POST", f.path("/items/trash"), u, map[string]any{"item_ids": list})
}

func (f *fixture) restore(u tuser, itemID id.ID) (int, js) {
	f.t.Helper()
	return f.do("POST", f.path("/items/"+itemID.String()+"/restore"), u, nil)
}

func (f *fixture) deleteForever(u tuser, itemID id.ID) (int, js) {
	f.t.Helper()
	return f.do("DELETE", f.path("/items/"+itemID.String()), u, nil)
}

func (f *fixture) trashList(u tuser, driveID id.ID) (int, js) {
	f.t.Helper()
	return f.do("GET", f.path("/drives/"+driveID.String()+"/trash"), u, nil)
}

func (f *fixture) emptyTrash(u tuser, driveID id.ID) int {
	f.t.Helper()
	status, _ := f.do("DELETE", f.path("/drives/"+driveID.String()+"/trash"), u, nil)
	return status
}

func (f *fixture) children(u tuser, driveID id.ID, parent *id.ID) []string {
	f.t.Helper()
	query := ""
	if parent != nil {
		query = "?parent_id=" + parent.String()
	}
	return names(f.must(200, "GET", f.path("/drives/"+driveID.String()+"/items"+query), u, nil))
}

func (f *fixture) getStatus(u tuser, itemID id.ID) int {
	f.t.Helper()
	status, _ := f.do("GET", f.path("/items/"+itemID.String()), u, nil)
	return status
}

func (f *fixture) rowsOf(itemID id.ID) int64 {
	return f.count("SELECT COUNT(*) FROM drive_items WHERE id = $1", itemID)
}

func (f *fixture) trashedAt(itemID id.ID) int64 {
	return f.count("SELECT trashed_at FROM drive_items WHERE id = $1", itemID)
}

func (f *fixture) purge(now int64) {
	f.t.Helper()
	if err := f.store.PurgeExpiredAt(context.Background(), timestamp.FromMillis(now)); err != nil {
		f.t.Fatal(err)
	}
}

// bigTree is a folder Big with 3 subfolders of 400 files each: more than two chunks of 500 rows. It returns the
// root, the first subfolder and the number of rows.
func (f *fixture) bigTree(driveID id.ID) (id.ID, id.ID, int64) {
	f.t.Helper()
	root := f.item(driveID, nil, "Big", true)
	var first id.ID
	for sub := range 3 {
		folder := f.item(driveID, &root, fmt.Sprintf("sub%d", sub), true)
		if sub == 0 {
			first = folder
		}
		// One multi-row insert for each subfolder; the fixture's item would take 400 statements.
		query := "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, created_by, " +
			"updated_by, created_at, updated_at, version) VALUES "
		var args []any
		for file := range 400 {
			if file > 0 {
				query += ", "
			}
			n := len(args)
			query += fmt.Sprintf("($%d, $%d, $%d, $%d, 'file', $%d, $%d, $%d, $%d, 1, 1, 0)",
				n+1, n+2, n+3, n+4, n+5, n+5, n+6, n+6)
			args = append(args, id.New(), f.ws, driveID, folder, fmt.Sprintf("f%d.txt", file), f.owner.id)
		}
		f.exec(query, args...)
	}
	return root, first, 1 + 3 + 1200
}

func (f *fixture) allRows() int64 { return f.count("SELECT COUNT(*) FROM drive_items") }

func TestTrashFolderHidesSubtreeFromChildrenAndSearch(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		folder := f.item(driveID, nil, "Plans", true)
		inner := f.item(driveID, &folder, "Inner", true)
		f.item(driveID, &inner, "a.txt", false)
		f.item(driveID, nil, "keep.txt", false)

		status, body := f.trash(f.owner, folder)
		expect(t, status, 200, "trash: %s", body)
		sameStrings(t, names(body), []string{"Plans"}, "trashed")
		if _, ok := body.at("items", 0, "trashed_at").v.(string); !ok {
			t.Fatalf("trashed_at is not a string: %s", body)
		}
		sameStrings(t, f.children(f.owner, driveID, nil), []string{"keep.txt"}, "root")
		// A trashed folder no longer lists its children.
		status, _ = f.do("GET", f.path("/drives/"+driveID.String()+"/items?parent_id="+folder.String()), f.owner, nil)
		expect(t, status, 404, "children of a trashed folder")
		// The root is readable (the trashed banner); the descendants are marked with the same root.
		expect(t, f.getStatus(f.owner, folder), 200, "trash root")
		expect(t, f.count("SELECT COUNT(*) FROM drive_items WHERE trashed_at IS NOT NULL"), 3, "trashed rows")
		expect(t, f.count("SELECT COUNT(*) FROM drive_items WHERE trashed_at IS NOT NULL AND trashed_root_id = $1",
			folder), 3, "rows marked with the root")
		body = f.must(200, "GET", f.path("/search?q=a.txt"), f.owner, nil)
		expect(t, len(body.list("items")), 0, "search a.txt: %s", body)
		body = f.must(200, "GET", f.path("/search?q=txt"), f.owner, nil)
		expect(t, len(body.list("items")), 1, "search txt: %s", body)
		// Only the trash root is listed in the trash.
		status, body = f.trashList(f.owner, driveID)
		expect(t, status, 200, "trash list: %s", body)
		sameStrings(t, names(body), []string{"Plans"}, "trash list")
	})
}

func TestRestoreBringsBackTheSubtree(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		folder := f.item(driveID, nil, "Plans", true)
		inner := f.item(driveID, &folder, "Inner", true)
		f.item(driveID, &inner, "a.txt", false)
		f.trash(f.owner, folder)

		status, body := f.restore(f.owner, folder)
		expect(t, status, 200, "restore: %s", body)
		expect(t, body.str("name"), "Plans", "name")
		expect(t, body.isNull("trashed_at"), true, "trashed_at null")
		sameStrings(t, f.children(f.owner, driveID, nil), []string{"Plans"}, "root")
		sameStrings(t, f.children(f.owner, driveID, &inner), []string{"a.txt"}, "inner")
		expect(t, f.count("SELECT COUNT(*) FROM drive_items WHERE trashed_at IS NOT NULL OR trashed_root_id IS NOT NULL"),
			0, "marks left")
		// A live item cannot be restored.
		status, _ = f.restore(f.owner, folder)
		expect(t, status, 422, "restore a live item")
	})
}

func TestRestoreIntoTrashedParentGoesToRoot(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		parent := f.item(driveID, nil, "Parent", true)
		child := f.item(driveID, &parent, "Child", true)
		f.item(driveID, &child, "a.txt", false)
		status, _ := f.trash(f.owner, child)
		expect(t, status, 200, "trash child")
		status, _ = f.trash(f.owner, parent)
		expect(t, status, 200, "trash parent")

		status, body := f.restore(f.owner, child)
		expect(t, status, 200, "restore child: %s", body)
		expect(t, body.isNull("parent_id"), true, "parent_id null: %s", body)
		sameStrings(t, f.children(f.owner, driveID, nil), []string{"Child"}, "root")
		sameStrings(t, f.children(f.owner, driveID, &child), []string{"a.txt"}, "child")
		// The parent is still in the trash.
		_, body = f.trashList(f.owner, driveID)
		expect(t, len(body.list("items")), 1, "trash")
		// Restoring the parent leaves the restored child where it is.
		status, _ = f.restore(f.owner, parent)
		expect(t, status, 200, "restore parent")
		sameStrings(t, f.children(f.owner, driveID, nil), []string{"Child", "Parent"}, "root after both")
	})
}

func TestRestoreIntoLiveParentKeepsTheParent(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		parent := f.item(driveID, nil, "Parent", true)
		file := f.item(driveID, &parent, "a.txt", false)
		f.trash(f.owner, file)
		status, body := f.restore(f.owner, file)
		expect(t, status, 200, "restore: %s", body)
		expect(t, body.str("parent_id"), parent.String(), "parent_id")
	})
}

func TestRestoreWithNameClashGetsSuffix(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		first := f.item(driveID, nil, "report.pdf", false)
		f.trash(f.owner, first)
		f.item(driveID, nil, "Report.pdf", false)
		status, body := f.restore(f.owner, first)
		expect(t, status, 200, "restore: %s", body)
		expect(t, body.str("name"), "report (1).pdf", "name")
	})
}

func TestRestoreThatWouldBeTooDeepGoesToRoot(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		anchor := f.item(driveID, nil, "anchor", true)
		mover := f.item(driveID, &anchor, "mover", true)
		f.item(driveID, &mover, "inner", true)
		f.trash(f.owner, mover)
		// The anchor now sits at depth 99, so the two-level subtree (depth 101) no longer fits under it.
		parent := f.item(driveID, nil, "d1", true)
		for depth := 2; depth <= 98; depth++ {
			parent = f.item(driveID, &parent, fmt.Sprintf("d%d", depth), true)
		}
		f.exec("UPDATE drive_items SET parent_id = $1 WHERE id = $2", parent, anchor)
		status, body := f.restore(f.owner, mover)
		expect(t, status, 200, "restore: %s", body)
		expect(t, body.isNull("parent_id"), true, "parent_id null: %s", body)
	})
}

func TestShareEditorCannotTrashShareRoot(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		shared := f.item(driveID, nil, "Shared", true)
		inside := f.item(driveID, &shared, "inside.txt", false)
		other := f.item(driveID, &shared, "other.txt", false)
		editor := f.member("Ed", "member")
		f.share(shared, editor, "editor")

		status, body := f.trash(editor, shared)
		expect(t, status, 403, "trash the share root: %s", body)
		expect(t, f.rowsOf(shared), 1, "share root rows")
		expect(t, f.count("SELECT COUNT(*) FROM drive_items WHERE trashed_at IS NULL"), 3, "live rows")

		status, body = f.trash(editor, inside)
		expect(t, status, 200, "trash inside: %s", body)
		// The editor restores what they trashed, but not what the owner trashed.
		f.trash(f.owner, other)
		status, _ = f.restore(editor, other)
		expect(t, status, 403, "restore the owner's")
		status, body = f.restore(editor, inside)
		expect(t, status, 200, "restore own: %s", body)
		// The trash of the drive belongs to its owner.
		status, _ = f.trashList(editor, driveID)
		expect(t, status, 404, "trash list of the editor")
	})
}

func TestViewerCannotTrashOrRestore(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.sharedDrive("Team", nil)
		viewer := f.member("View", "member")
		f.driveMember(driveID, viewer, "viewer")
		file := f.item(driveID, nil, "a.txt", false)
		status, _ := f.trash(viewer, file)
		expect(t, status, 403, "viewer trashes")
		f.trash(f.owner, file)
		status, _ = f.restore(viewer, file)
		expect(t, status, 403, "viewer restores")
		stranger := f.member("Stranger", "member")
		status, _ = f.trash(stranger, file)
		expect(t, status, 404, "stranger trashes")
	})
}

func TestEditorCannotDeleteForever403(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.sharedDrive("Team", nil)
		editor := f.member("Ed", "member")
		manager := f.member("Boss", "member")
		f.driveMember(driveID, editor, "editor")
		f.driveMember(driveID, manager, "manager")
		file := f.item(driveID, nil, "a.txt", false)
		other := f.item(driveID, nil, "b.txt", false)
		f.trash(editor, file, other)

		status, body := f.deleteForever(editor, file)
		expect(t, status, 403, "editor deletes: %s", body)
		expect(t, f.rowsOf(file), 1, "file rows")
		expect(t, f.emptyTrash(editor, driveID), 403, "editor empties")

		status, body = f.deleteForever(manager, file)
		expect(t, status, 204, "manager deletes: %s", body)
		expect(t, f.rowsOf(file), 0, "file rows after delete")
		// A live item is not deleted forever.
		live := f.item(driveID, nil, "c.txt", false)
		status, _ = f.deleteForever(manager, live)
		expect(t, status, 422, "delete a live item")
		expect(t, f.rowsOf(live), 1, "live rows")
		expect(t, f.count("SELECT COUNT(*) FROM audit_events WHERE action = 'drive.item_deleted'"), 1, "audit")
	})
}

func TestEmptyTrashDeletesTrashRootsAndTheirSubtrees(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		folder := f.item(driveID, nil, "F", true)
		inner := f.item(driveID, &folder, "x.txt", false)
		loose := f.item(driveID, nil, "y.txt", false)
		live := f.item(driveID, nil, "live.txt", false)
		f.trash(f.owner, folder, loose)

		expect(t, f.emptyTrash(f.owner, driveID), 204, "empty")
		for _, itemID := range []id.ID{folder, inner, loose} {
			expect(t, f.rowsOf(itemID), 0, "rows of %s", itemID)
		}
		expect(t, f.rowsOf(live), 1, "live rows")
		_, body := f.trashList(f.owner, driveID)
		expect(t, body.at("items").String(), "[]", "trash list")
	})
}

func TestTrashAcceptsAtMost100Items(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		f.personalDrive(f.owner)
		ids := make([]id.ID, 101)
		for i := range ids {
			ids[i] = id.New()
		}
		status, body := f.trash(f.owner, ids...)
		expect(t, status, 422, "101 items: %s", body)
		expect(t, body.str("code"), "too_many_items", "code")
		status, _ = f.trash(f.owner)
		expect(t, status, 422, "no items")
	})
}

func TestTrashingAParentAndItsChildTogetherWorks(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		folder := f.item(driveID, nil, "F", true)
		child := f.item(driveID, &folder, "c.txt", false)
		status, body := f.trash(f.owner, folder, child)
		expect(t, status, 200, "trash: %s", body)
		sameStrings(t, names(body), []string{"F"}, "trashed")
	})
}

func TestRetentionPurgesAfter30DaysOnly(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		folder := f.item(driveID, nil, "Old", true)
		child := f.item(driveID, &folder, "a.txt", false)
		live := f.item(driveID, nil, "live.txt", false)
		f.trash(f.owner, folder)
		trashedAt := f.trashedAt(folder)

		f.purge(trashedAt + drive.RetentionMillis - 1)
		expect(t, f.rowsOf(folder), 1, "folder before the cutoff")
		expect(t, f.rowsOf(child), 1, "child before the cutoff")

		f.purge(trashedAt + drive.RetentionMillis)
		expect(t, f.rowsOf(folder), 0, "folder at the cutoff")
		expect(t, f.rowsOf(child), 0, "child at the cutoff")
		expect(t, f.rowsOf(live), 1, "live")
	})
}

func TestDeleteForeverRemovesABigSubtreeInChunksAndResumes(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		root, sub, total := f.bigTree(driveID)
		keep := f.item(driveID, nil, "keep.txt", false)
		f.trash(f.owner, root)
		expect(t, f.allRows(), total+1, "rows")

		// An interrupted run: some descendants are already gone, the root is still a trash root.
		f.exec("DELETE FROM drive_items WHERE parent_id = $1", sub)
		status, body := f.deleteForever(f.owner, root)
		expect(t, status, 204, "delete forever: %s", body)
		expect(t, f.allRows(), 1, "rows after")
		expect(t, f.rowsOf(keep), 1, "keep")
		expect(t, f.count("SELECT COUNT(*) FROM audit_events WHERE action = 'drive.item_deleted'"), 1, "audit")
		// Empty works the same way.
		root, _, _ = f.bigTree(driveID)
		f.trash(f.owner, root)
		expect(t, f.emptyTrash(f.owner, driveID), 204, "empty")
		expect(t, f.allRows(), 1, "rows after empty")
	})
}

func TestRetentionRemovesABigSubtreeInChunksAndResumes(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		root, sub, _ := f.bigTree(driveID)
		keep := f.item(driveID, nil, "keep.txt", false)
		f.trash(f.owner, root)
		trashedAt := f.trashedAt(root)
		f.exec("DELETE FROM drive_items WHERE parent_id = $1", sub)
		f.purge(trashedAt + drive.RetentionMillis)
		expect(t, f.allRows(), 1, "rows")
		expect(t, f.rowsOf(keep), 1, "keep")
	})
}

func TestADriveViewerWithAnEditorShareStaysInsideTheShare(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.sharedDrive("Team", nil)
		editor := f.member("Ed", "member")
		f.driveMember(driveID, editor, "viewer")
		folder := f.item(driveID, nil, "F", true)
		inside := f.item(driveID, &folder, "inside.txt", false)
		other := f.item(driveID, &folder, "other.txt", false)
		f.share(folder, editor, "editor")
		moveTo := func(itemID id.ID, parent *id.ID) int {
			status, _ := f.moveItems(editor, []id.ID{itemID}, driveID, parent)
			return status
		}

		// Not the shared folder itself, nor out of it.
		status, _ := f.trash(editor, folder)
		expect(t, status, 403, "trash the share root")
		second := f.item(driveID, nil, "Second", true)
		f.share(second, editor, "editor")
		expect(t, moveTo(folder, &second), 403, "move the share root")
		expect(t, moveTo(inside, &second), 403, "move into another share")
		expect(t, moveTo(inside, nil), 403, "move to the root")

		// Inside it: yes, but only what they trashed comes back.
		status, body := f.trash(editor, inside)
		expect(t, status, 200, "trash inside: %s", body)
		status, body = f.restore(editor, inside)
		expect(t, status, 200, "restore inside: %s", body)
		manager := f.member("Man", "member")
		f.driveMember(driveID, manager, "manager")
		f.trash(manager, other)
		status, _ = f.restore(editor, other)
		expect(t, status, 403, "restore the manager's")

		// An item whose folder is gone does not go to the root of the drive, which they may only view.
		f.trash(editor, inside)
		f.trash(manager, folder)
		status, body = f.restore(editor, inside)
		expect(t, status, 422, "restore without a parent: %s", body)
		expect(t, body.str("code"), "parent_unavailable", "code")
	})
}

func TestRestoreNeedsAnEditorRoleOnTheParent(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.sharedDrive("Team", nil)
		editor := f.member("Ed", "member")
		f.driveMember(driveID, editor, "editor")
		folder := f.item(driveID, nil, "F", true)
		f.share(folder, editor, "editor")
		status, body := f.trash(editor, folder)
		expect(t, status, 200, "trash: %s", body)
		// Now only a viewer of the drive: the share is on the folder, not on the root it returns to.
		f.exec("UPDATE drive_members SET role = 'viewer' WHERE user_id = $1", editor.id)
		status, _ = f.restore(editor, folder)
		expect(t, status, 403, "restore")
	})
}

// A purged workspace deletes a deep folder with files and more than a batch of other files at the root, and queues
// the blob they shared for deletion.
func TestAPurgedWorkspaceDeletesABigTreeAndQueuesItsBlobs(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ctx := context.Background()
		driveID := f.personalDrive(f.owner)
		finalization, err := f.uploads.BeginFinalization(ctx)
		if err != nil {
			t.Fatal(err)
		}
		release := sync.OnceFunc(finalization.Close)
		defer release()
		prepared, err := finalization.PrepareBytes(ctx, f.ws, []byte("purged with its workspace"))
		if err != nil {
			t.Fatal(err)
		}
		tx, err := f.db.ImmediateTransaction(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
		if err != nil {
			t.Fatal(err)
		}
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				t.Fatalf("%s: %v", query, err)
			}
		}
		// A folder with files, which sort before more than a batch of other files at the root.
		var parent *id.ID
		for index := range 5 {
			folder := id.New()
			exec("INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, created_by, "+
				"updated_by, created_at, updated_at, version) VALUES ($1, $2, $3, $4, 'folder', $5, $5, $6, $6, 1, 1, 0)",
				folder, f.ws, driveID, parent, fmt.Sprintf("a%d", index), f.owner.id)
			parent = &folder
		}
		// Multi-row inserts of 300 files each.
		for start := 0; start < 2_700; start += 300 {
			query := "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, blob_id, " +
				"byte_size, created_by, updated_by, created_at, updated_at, version) VALUES "
			var args []any
			for index := start; index < start+300; index++ {
				if index > start {
					query += ", "
				}
				n := len(args)
				query += fmt.Sprintf("($%d, $%d, $%d, $%d, 'file', $%d, $%d, $%d, 25, $%d, $%d, 1, 1, 0)",
					n+1, n+2, n+3, n+4, n+5, n+5, n+6, n+7, n+7)
				inside, prefix := index < 600, "c"
				var at *id.ID
				if inside {
					at, prefix = parent, "b"
				}
				args = append(args, id.New(), f.ws, driveID, at, fmt.Sprintf("%s%04d", prefix, index), blob.ID,
					f.owner.id)
			}
			exec(query, args...)
		}
		exec("UPDATE workspaces SET deleted_at = 1 WHERE id = $1", f.ws)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		release()

		if _, err := workspaces.NewStore(f.db, false).PurgeRetention(ctx, timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		expect(t, f.allRows(), 0, "drive items")
		expect(t, f.count("SELECT COUNT(*) FROM workspaces WHERE id = $1", f.ws), 0, "workspace")
		expect(t, f.count("SELECT COUNT(*) FROM attachment_file_deletions WHERE path_kind = 'blob'"), 1, "queued")
		expect(t, deref(f.text("SELECT path FROM attachment_file_deletions WHERE path_kind = 'blob'")),
			blob.StorageKey, "queued path")
	})
}
