package drive_test

// Ported from tests/drive_admin.rs: leavers, the admin routes (shared drives, orphan drives and their transfer),
// rejoining users, deleted shared drives and deleted accounts.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/drive"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/workspaces"
)

// membership is the id and version of u's membership in the fixture's workspace.
func (f *fixture) membership(u tuser) (id.ID, uint64) {
	f.t.Helper()
	var membershipID id.ID
	var version int64
	if err := f.db.Pool().QueryRow("SELECT id, version FROM memberships WHERE workspace_id = $1 AND user_id = $2",
		f.ws, u.id).Scan(&membershipID, &version); err != nil {
		f.t.Fatal(err)
	}
	return membershipID, uint64(version)
}

// remove takes u out of the workspace, as the owner does.
func (f *fixture) remove(u tuser) {
	f.t.Helper()
	membershipID, version := f.membership(u)
	if err := workspaces.NewStore(f.db, false).RemoveMember(context.Background(), f.ws, membershipID, f.owner.id,
		version, "request", timestamp.Now()); err != nil {
		f.t.Fatal(err)
	}
}

// setRole changes u's role in the workspace, as the owner does.
func (f *fixture) setRole(u tuser, role policy.WorkspaceRole) {
	f.t.Helper()
	membershipID, version := f.membership(u)
	if err := workspaces.NewStore(f.db, false).ChangeRole(context.Background(), f.ws, membershipID, f.owner.id, role,
		version, "request", timestamp.Now()); err != nil {
		f.t.Fatal(err)
	}
}

// rejoin adds u back to the workspace with role, as an invitation does.
func (f *fixture) rejoin(u tuser, role string) {
	f.exec("INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, 0, $5, $5)", id.New(), f.ws, u.id, role, timestamp.Now())
}

func (f *fixture) deleteAccount(u tuser) {
	f.t.Helper()
	if err := identity.NewStore(f.db).DeleteAccount(context.Background(), u.id, "request", timestamp.Now()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) setSize(itemID id.ID, bytes int64) {
	f.exec("UPDATE drive_items SET byte_size = $1 WHERE id = $2", bytes, itemID)
}

// pendingUpload is an unfinished upload of u into driveID that expires in a day.
func (f *fixture) pendingUpload(u tuser, driveID id.ID) id.ID {
	f.t.Helper()
	uploadID, now := id.New(), timestamp.Now().Int64()
	f.exec("INSERT INTO drive_uploads (id, workspace_id, user_id, drive_id, name, size, storage, staging_key, "+
		"created_at, expires_at, lease_until) VALUES ($1, $2, $3, $4, 'big.bin', 10, 'local', 'k', $5, $6, $6)",
		uploadID, f.ws, u.id, driveID, now, now+86_400_000)
	return uploadID
}

func (f *fixture) uploadExpires(uploadID id.ID) int64 {
	return f.count("SELECT expires_at FROM drive_uploads WHERE id = $1", uploadID)
}

func (f *fixture) adminGet(u tuser, rest string) (int, js) {
	f.t.Helper()
	return f.do("GET", f.path("/admin/"+rest), u, nil)
}

func (f *fixture) transfer(u tuser, driveID id.ID, to map[string]any) (int, js) {
	f.t.Helper()
	return f.do("POST", f.path("/admin/orphans/"+driveID.String()+"/transfer"), u, map[string]any{"to": to})
}

// namesIn is the names in a folder of a drive (its root when parent is nil), trashed or not, sorted.
func (f *fixture) namesIn(driveID id.ID, parent *id.ID) []string {
	f.t.Helper()
	query, args := "SELECT name FROM drive_items WHERE drive_id = $1 AND parent_id IS NULL ORDER BY name", []any{driveID}
	if parent != nil {
		query, args = "SELECT name FROM drive_items WHERE drive_id = $1 AND parent_id = $2 ORDER BY name",
			[]any{driveID, *parent}
	}
	rows, err := f.db.Pool().Query(query, args...)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, name)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

// personalOf is the id of u's personal drive.
func (f *fixture) personalOf(u tuser) id.ID {
	f.t.Helper()
	var driveID id.ID
	if err := f.db.Pool().QueryRow("SELECT id FROM drives WHERE kind = 'personal' AND owner_user_id = $1 "+
		"AND workspace_id = $2", u.id, f.ws).Scan(&driveID); err != nil {
		f.t.Fatal(err)
	}
	return driveID
}

func (f *fixture) myDrive(u tuser) js {
	f.t.Helper()
	return f.must(200, "GET", f.path("/drives/personal"), u, nil)
}

func TestRemovedMemberLosesDriveButSharesTheyMadeRemain(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ann := f.member("Ann", "member")
		shared := f.sharedDrive("Team", nil)
		f.driveMember(shared, ann, "editor")
		ownerDrive := f.personalDrive(f.owner)
		toAnn := f.item(ownerDrive, nil, "to-ann.txt", false)
		f.share(toAnn, ann, "viewer")
		annDrive := f.personalDrive(ann)
		byAnn := f.item(annDrive, nil, "by-ann.txt", false)
		f.exec("INSERT INTO drive_shares (item_id, user_id, role, shared_by, created_at) VALUES ($1, $2, 'viewer', $3, 1)",
			byAnn, f.owner.id, ann.id)

		f.remove(ann)

		expect(t, f.count("SELECT COUNT(*) FROM drive_members WHERE user_id = $1", ann.id), 0, "memberships")
		expect(t, f.count("SELECT COUNT(*) FROM drive_shares WHERE user_id = $1", ann.id), 0, "shares to ann")
		expect(t, f.count("SELECT COUNT(*) FROM drive_shares WHERE shared_by = $1", ann.id), 1, "shares by ann")
		expect(t, f.count("SELECT COUNT(*) FROM drives WHERE id = $1", annDrive), 1, "ann's drive")
	})
}

func TestLeaverPendingUploadsAreExpired(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ann := f.member("Ann", "member")
		shared := f.sharedDrive("Team", nil)
		f.driveMember(shared, ann, "editor")
		upload := f.pendingUpload(ann, shared)
		other := f.pendingUpload(f.owner, shared)
		before := timestamp.Now().Int64()

		f.remove(ann)

		expires := f.uploadExpires(upload)
		if expires < before || expires > timestamp.Now().Int64() {
			t.Fatalf("expires_at %d is not now (%d)", expires, before)
		}
		lease := f.text("SELECT CAST(lease_until AS TEXT) FROM drive_uploads WHERE id = $1", upload)
		if lease != nil {
			t.Fatalf("lease_until is %s", *lease)
		}
		if f.uploadExpires(other) <= timestamp.Now().Int64() {
			t.Fatal("the owner's upload expired")
		}
	})
}

func TestAdminListsSharedDrivesWithoutContentAccess(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		admin := f.member("Ada", "admin")
		ann := f.member("Ann", "member")
		shared := f.sharedDrive("Team", nil)
		f.driveMember(shared, ann, "manager")
		folder := f.item(shared, nil, "Docs", true)
		file := f.item(shared, &folder, "a.bin", false)
		trashed := f.item(shared, nil, "b.bin", false)
		f.setSize(file, 100)
		f.setSize(trashed, 20)
		f.setSize(folder, 999)
		f.exec("UPDATE drive_items SET trashed_at = 1, trashed_root_id = id WHERE id = $1", trashed)
		f.sharedDrive("Empty", nil)

		status, body := f.adminGet(admin, "drives")
		expect(t, status, 200, "admin drives: %s", body)
		items := body.list("items")
		expect(t, len(items), 2, "drives %s", body)
		expect(t, items[0].str("name"), "Empty", "first")
		expect(t, items[0].num("byte_size"), 0, "empty size")
		expect(t, items[1].str("name"), "Team", "second")
		expect(t, items[1].num("members"), 1, "members")
		expect(t, items[1].num("byte_size"), 120, "team size")
		// The admin is no member: the content stays closed.
		status, _ = f.do("GET", f.path("/drives/"+shared.String()+"/items"), admin, nil)
		expect(t, status, 404, "content")
	})
}

func TestMemberCannotUseAdminRoutes403(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ann := f.member("Ann", "member")
		guest := f.member("Gus", "guest")
		shared := f.sharedDrive("Team", nil)
		orphan := f.personalDrive(ann)
		member := f.path("/admin/drives/" + shared.String() + "/members/" + ann.id.String())
		for _, u := range []tuser{ann, guest} {
			for _, rest := range []string{"drives", "orphans"} {
				status, _ := f.adminGet(u, rest)
				expect(t, status, 403, "GET %s", rest)
			}
			status, _ := f.transfer(u, orphan, map[string]any{"user_id": ann.id})
			expect(t, status, 403, "transfer")
			status, _ = f.do("DELETE", f.path("/admin/orphans/"+orphan.String()), u, nil)
			expect(t, status, 403, "delete orphan")
			status, _ = f.do("PATCH", f.path("/admin/drives/"+shared.String()), u,
				map[string]any{"expected_version": 0, "name": "x"})
			expect(t, status, 403, "patch drive")
			status, _ = f.do("DELETE", member, u, nil)
			expect(t, status, 403, "remove member")
			status, _ = f.do("PUT", member, u, map[string]any{"role": "manager"})
			expect(t, status, 403, "set member")
		}
	})
}

func TestAdminPatchesSharedDriveWithoutMembership(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		admin := f.member("Ada", "admin")
		ann := f.member("Ann", "member")
		bob := f.member("Bob", "member")
		shared := f.sharedDrive("Team", nil)
		f.driveMember(shared, ann, "manager")
		path := f.path("/admin/drives/" + shared.String())

		body := f.must(200, "PATCH", path, admin, map[string]any{"expected_version": 0, "name": "Renamed"})
		expect(t, body.str("name"), "Renamed", "name")
		expect(t, body.isNull("role"), true, "role null")

		member := path + "/members/" + bob.id.String()
		body = f.must(200, "PUT", member, admin, map[string]any{"role": "editor"})
		expect(t, body.str("role"), "editor", "role")

		// The last manager still cannot leave.
		f.must(409, "DELETE", path+"/members/"+ann.id.String(), admin, nil)
		f.must(204, "DELETE", member, admin, nil)

		// A drive that lost its last manager (a leaver) is fixed by the admin.
		f.remove(ann)
		f.must(200, "PUT", path+"/members/"+f.owner.id.String(), admin, map[string]any{"role": "manager"})
		// A personal drive is not a shared drive.
		personal := f.personalDrive(bob)
		status, _ := f.do("PATCH", f.path("/admin/drives/"+personal.String()), admin,
			map[string]any{"expected_version": 0, "name": "x"})
		expect(t, status, 404, "patch a personal drive")
		// Still no content access.
		status, _ = f.do("GET", f.path("/drives/"+shared.String()+"/items"), admin, nil)
		expect(t, status, 404, "content")
	})
}

func TestTransferMovesItemsAndKeepsShares(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		admin := f.member("Ada", "admin")
		ann := f.member("Ann", "member")
		bob := f.member("Bob", "member")
		annDrive := f.personalDrive(ann)
		folder := f.item(annDrive, nil, "Plans", true)
		file := f.item(annDrive, &folder, "q1.txt", false)
		f.item(annDrive, nil, "loose.txt", false)
		f.share(folder, bob, "viewer")
		f.remove(ann)

		status, body := f.adminGet(admin, "orphans")
		expect(t, status, 200, "orphans: %s", body)
		expect(t, body.str("items", 0, "owner_email"), "ann@example.com", "owner_email")
		expect(t, body.str("items", 0, "owner_name"), "Ann", "owner_name")

		// A removed member is no target.
		status, _ = f.transfer(admin, annDrive, map[string]any{"user_id": ann.id})
		expect(t, status, 422, "to the leaver")
		status, _ = f.transfer(admin, annDrive, map[string]any{})
		expect(t, status, 422, "to nobody")

		status, body = f.transfer(admin, annDrive, map[string]any{"user_id": bob.id})
		expect(t, status, 204, "transfer: %s", body)

		bobDrive := f.personalOf(bob)
		sameStrings(t, f.namesIn(bobDrive, nil), []string{"Ann"}, "bob's root")
		var annFolder id.ID
		if err := f.db.Pool().QueryRow("SELECT id FROM drive_items WHERE drive_id = $1 AND parent_id IS NULL",
			bobDrive).Scan(&annFolder); err != nil {
			t.Fatal(err)
		}
		sameStrings(t, f.namesIn(bobDrive, &annFolder), []string{"Plans", "loose.txt"}, "the leaver folder")
		expect(t, *f.text("SELECT drive_id FROM drive_items WHERE id = $1", file), bobDrive.String(), "drive of the file")
		// The share stays, and the orphan drive is gone.
		expect(t, f.count("SELECT COUNT(*) FROM drive_shares WHERE item_id = $1", folder), 1, "share")
		expect(t, f.count("SELECT COUNT(*) FROM drives WHERE id = $1", annDrive), 0, "orphan drive")
		_, body = f.adminGet(admin, "orphans")
		expect(t, len(body.list("items")), 0, "orphans after")
		status, _ = f.do("GET", f.path("/items/"+file.String()), bob, nil)
		expect(t, status, 200, "bob reads the file")
	})
}

func TestTransferToSharedDriveRootUsesUniqueNames(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ann := f.member("Ann", "member")
		annDrive := f.personalDrive(ann)
		shared := f.sharedDrive("Team", nil)
		f.item(shared, nil, "report.pdf", false)
		folder := f.item(annDrive, nil, "Docs", true)
		f.item(annDrive, &folder, "in.txt", false)
		f.item(annDrive, nil, "report.pdf", false)
		f.remove(ann)

		status, body := f.transfer(f.owner, annDrive, map[string]any{"drive_id": shared})
		expect(t, status, 204, "transfer: %s", body)
		sameStrings(t, f.namesIn(shared, nil), []string{"Docs", "report (1).pdf", "report.pdf"}, "shared root")
		sameStrings(t, f.namesIn(shared, &folder), []string{"in.txt"}, "Docs")
		// A drive that is not a live shared drive is refused.
		other := f.personalDrive(f.owner)
		zed := f.member("Zed", "member")
		zedDrive := f.personalDrive(zed)
		f.remove(zed)
		status, _ = f.transfer(f.owner, zedDrive, map[string]any{"drive_id": other})
		expect(t, status, 422, "to a personal drive")
	})
}

func TestTransferRefusesATreeThatGetsTooDeep(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ann := f.member("Ann", "member")
		annDrive := f.personalDrive(ann)
		var parent *id.ID
		for level := range 100 {
			folder := f.item(annDrive, parent, fmt.Sprintf("d%d", level), true)
			parent = &folder
		}
		bob := f.member("Bob", "member")
		f.remove(ann)

		// 100 levels fit a drive root but not one folder deeper.
		status, body := f.transfer(f.owner, annDrive, map[string]any{"user_id": bob.id})
		expect(t, status, 422, "to bob: %s", body)
		expect(t, body.str("code"), "too_deep", "code")
		shared := f.sharedDrive("Team", nil)
		status, body = f.transfer(f.owner, annDrive, map[string]any{"drive_id": shared})
		expect(t, status, 204, "to a shared drive: %s", body)
	})
}

func TestOrphansListAndDeletePurgesLater(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		admin := f.member("Ada", "admin")
		ann := f.member("Ann", "member")
		annDrive := f.personalDrive(ann)
		folder := f.item(annDrive, nil, "Old", true)
		file := f.item(annDrive, &folder, "a.bin", false)
		f.setSize(file, 42)
		f.personalDrive(admin)
		upload := f.pendingUpload(ann, annDrive)
		f.remove(ann)

		status, body := f.adminGet(admin, "orphans")
		expect(t, status, 200, "orphans: %s", body)
		items := body.list("items")
		expect(t, len(items), 1, "orphans %s", body)
		expect(t, items[0].str("drive_id"), annDrive.String(), "drive_id")
		expect(t, items[0].str("owner_user_id"), ann.id.String(), "owner_user_id")
		expect(t, items[0].num("byte_size"), 42, "byte_size")

		// A current member's drive is not an orphan.
		status, _ = f.do("DELETE", f.path("/admin/orphans/"+f.personalOf(admin).String()), admin, nil)
		expect(t, status, 404, "a member's drive")

		f.must(204, "DELETE", f.path("/admin/orphans/"+annDrive.String()), admin, nil)
		// Gone at once from the list, but the rows wait for the purge.
		_, body = f.adminGet(admin, "orphans")
		expect(t, len(body.list("items")), 0, "orphans after")
		items2 := "SELECT COUNT(*) FROM drive_items WHERE drive_id = $1"
		expect(t, f.count(items2, annDrive), 2, "rows")
		if f.uploadExpires(upload) > timestamp.Now().Int64() {
			t.Fatal("the upload did not expire")
		}

		f.purge(timestamp.Now().Int64())
		// The pending upload still needs its staging aborted: the items (its parent cascades) and the drive wait.
		expect(t, f.count(items2, annDrive), 2, "rows while the upload is there")
		expect(t, f.count("SELECT COUNT(*) FROM drive_uploads WHERE id = $1", upload), 1, "upload row")
		// The expiry job aborted the staging and removed the row.
		f.exec("DELETE FROM drive_uploads WHERE id = $1", upload)
		f.purge(timestamp.Now().Int64())
		expect(t, f.count(items2, annDrive), 0, "rows after the purge")
		expect(t, f.count("SELECT COUNT(*) FROM drives WHERE id = $1", annDrive), 0, "drive after the purge")
	})
}

func TestRejoiningUserGetsAnUntouchedOrphanDriveBack(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ann := f.member("Ann", "member")
		driveID := f.personalDrive(ann)
		file := f.item(driveID, nil, "keep.txt", false)
		f.remove(ann)
		f.rejoin(ann, "member")

		expect(t, f.myDrive(ann).str("id"), driveID.String(), "my drive")
		status, _ := f.do("GET", f.path("/items/"+file.String()), ann, nil)
		expect(t, status, 200, "read the file")
	})
}

func TestRejoiningUserGetsAFreshDriveAfterAnAdminDelete(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ann := f.member("Ann", "member")
		driveID := f.personalDrive(ann)
		f.item(driveID, nil, "gone.txt", false)
		f.remove(ann)
		f.must(204, "DELETE", f.path("/admin/orphans/"+driveID.String()), f.owner, nil)
		f.rejoin(ann, "member")

		fresh := f.myDrive(ann).str("id")
		if fresh == driveID.String() {
			t.Fatal("the deleted drive came back")
		}
		body := f.must(200, "GET", f.path("/drives/"+fresh+"/items"), ann, nil)
		expect(t, len(body.list("items")), 0, "items")
		f.must(201, "POST", f.path("/folders"), ann, map[string]any{"drive_id": fresh, "parent_id": nil, "name": "New"})
	})
}

func TestTransferWithAPendingUploadMarksTheDriveAndExpiresTheUpload(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ann := f.member("Ann", "member")
		bob := f.member("Bob", "member")
		driveID := f.personalDrive(ann)
		f.item(driveID, nil, "a.txt", false)
		upload := f.pendingUpload(ann, driveID)
		f.remove(ann)

		status, body := f.transfer(f.owner, driveID, map[string]any{"user_id": bob.id})
		expect(t, status, 204, "transfer: %s", body)
		if f.text("SELECT CAST(deleted_at AS TEXT) FROM drives WHERE id = $1", driveID) == nil {
			t.Fatal("the drive is not marked deleted")
		}
		if f.uploadExpires(upload) > timestamp.Now().Int64() {
			t.Fatal("the upload did not expire")
		}
		_, body = f.adminGet(f.owner, "orphans")
		expect(t, len(body.list("items")), 0, "orphans")
	})
}

func TestOrphansOfAnotherWorkspaceStayHidden(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ann := f.member("Ann", "member")
		bob := f.member("Bob", "member")
		other := testdb.Workspace(t, f.db, bob.id, "Other")
		driveID := id.New()
		f.exec("INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, created_at, updated_at) "+
			"VALUES ($1, $2, 'personal', $3, $3, 1, 1)", driveID, other, ann.id)

		_, body := f.adminGet(f.owner, "orphans")
		expect(t, len(body.list("items")), 0, "orphans")
		status, _ := f.transfer(f.owner, driveID, map[string]any{"user_id": bob.id})
		expect(t, status, 404, "transfer")
		status, _ = f.do("DELETE", f.path("/admin/orphans/"+driveID.String()), f.owner, nil)
		expect(t, status, 404, "delete")
		expect(t, f.count("SELECT COUNT(*) FROM drives WHERE id = $1 AND deleted_at IS NULL", driveID), 1, "drive")
	})
}

func TestDeletedSharedDriveFreesItsProjectAndIsPurgedAfter30Days(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ctx := context.Background()
		created := f.must(201, "POST", f.path("/drives"), f.owner, map[string]any{"name": "Old", "project_id": f.project})
		driveID := idOf(t, created)
		folder := f.item(driveID, nil, "Folder", true)
		file := f.item(driveID, &folder, "a.bin", false)
		finalization, err := f.uploads.BeginFinalization(ctx)
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := finalization.PrepareBytes(ctx, f.ws, []byte("shared drive bytes!"))
		if err != nil {
			finalization.Close()
			t.Fatal(err)
		}
		tx, err := f.db.ImmediateTransaction(ctx)
		if err != nil {
			finalization.Close()
			t.Fatal(err)
		}
		stored, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
		finalization.Close()
		if err != nil {
			t.Fatal(err)
		}
		f.exec("UPDATE attachment_blobs SET quarantine_until = 0 WHERE id = $1", stored.ID)
		f.exec("UPDATE drive_items SET blob_id = $1, byte_size = 10 WHERE id = $2", stored.ID, file)
		upload := f.pendingUpload(f.owner, driveID)
		// A share holder with no role on the drive.
		f.exec("UPDATE projects SET private = 1 WHERE id = $1", f.project)
		holder := f.member("Holder", "member")
		f.share(folder, holder, "viewer")

		f.must(204, "DELETE", f.path(fmt.Sprintf("/drives/%s?expected_version=%d", driveID, int64(created.num("version")))),
			f.owner, nil)
		deletedAt := f.count("SELECT deleted_at FROM drives WHERE id = $1", driveID)
		if project := f.text("SELECT project_id FROM drives WHERE id = $1", driveID); project != nil {
			t.Fatalf("project_id is %s", *project)
		}
		told := f.text("SELECT recipients_json FROM live_events WHERE frame LIKE '%drive_removed%'")
		if told == nil || !strings.Contains(*told, holder.id.String()) || !strings.Contains(*told, f.owner.id.String()) {
			t.Fatalf("drive_removed recipients: %v", told)
		}
		if f.uploadExpires(upload) > timestamp.Now().Int64() {
			t.Fatal("the upload did not expire")
		}

		// The project can get a new drive at once.
		body := f.must(201, "POST", f.path("/drives"), f.owner, map[string]any{"name": "New", "project_id": f.project})
		expect(t, body.str("project_id"), f.project.String(), "project of the new drive")

		// The expiry job aborted the staging and removed the upload row.
		f.exec("DELETE FROM drive_uploads WHERE id = $1", upload)
		items := "SELECT COUNT(*) FROM drive_items WHERE drive_id = $1"
		f.purge(deletedAt + drive.RetentionMillis - 1)
		expect(t, f.count(items, driveID), 2, "rows before the cutoff")
		f.purge(deletedAt + drive.RetentionMillis)
		expect(t, f.count(items, driveID), 0, "rows at the cutoff")
		expect(t, f.count("SELECT COUNT(*) FROM drives WHERE id = $1", driveID), 0, "drive at the cutoff")
		// Nothing refers to the blob any more, so it leaves storage and stops counting in the quota.
		later := deletedAt + drive.RetentionMillis + 48*60*60*1000
		reconciled, err := f.uploads.Reconcile(ctx, later)
		if err != nil {
			t.Fatal(err)
		}
		expect(t, reconciled.DeletedBlobs, 1, "deleted blobs")
		path, err := files.NewLocalBlobStore(f.blobRoot).Path(stored.StorageKey)
		if err != nil {
			t.Fatal(err)
		}
		if exists(path) {
			t.Fatalf("%s is still there", path)
		}
		expect(t, f.count("SELECT COUNT(*) FROM attachment_blobs WHERE id = $1 AND deleted_at IS NULL", stored.ID), 0,
			"live blob rows")
	})
}

func TestDeletedAccountLosesDriveAccessAndTheLastManagerCheckHolds(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ann := f.member("Ann", "member")
		bob := f.member("Bob", "member")
		shared := f.sharedDrive("Team", nil)
		f.driveMember(shared, ann, "manager")
		f.driveMember(shared, bob, "manager")
		ownerDrive := f.personalDrive(f.owner)
		toAnn := f.item(ownerDrive, nil, "to-ann.txt", false)
		f.share(toAnn, ann, "viewer")
		annDrive := f.personalDrive(ann)
		upload := f.pendingUpload(ann, annDrive)

		f.deleteAccount(ann)

		expect(t, f.count("SELECT COUNT(*) FROM drive_members WHERE user_id = $1", ann.id), 0, "memberships")
		expect(t, f.count("SELECT COUNT(*) FROM drive_shares WHERE user_id = $1", ann.id), 0, "shares")
		if f.uploadExpires(upload) > timestamp.Now().Int64() {
			t.Fatal("the upload did not expire")
		}
		// Bob is the only manager left, so he cannot step down.
		body := f.must(409, "PUT", f.path("/drives/"+shared.String()+"/members/"+bob.id.String()), bob,
			map[string]any{"role": "editor"})
		expect(t, body.str("code"), "last_manager", "code")
		// The account's My Drive is an orphan for the admins.
		_, body = f.adminGet(f.owner, "orphans")
		expect(t, body.str("items", 0, "drive_id"), annDrive.String(), "orphan")
	})
}

func TestDeletedAccountIsCleanedUpInEveryWorkspaceAndNoOneElseIs(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ann := f.member("Ann", "member")
		bob := f.member("Bob", "member")
		first := f.ws
		second := testdb.Workspace(t, f.db, f.owner.id, "Two")
		for _, u := range []tuser{ann, bob} {
			testdb.Member(t, f.db, second, u.id, "member")
		}
		type pending struct {
			anns   bool
			upload id.ID
		}
		var uploads []pending
		for _, workspace := range []id.ID{first, second} {
			f.ws = workspace
			shared := f.sharedDrive("Team", nil)
			ownerDrive := f.personalDrive(f.owner)
			item := f.item(ownerDrive, nil, "file.txt", false)
			for _, u := range []tuser{ann, bob} {
				f.driveMember(shared, u, "manager")
				f.share(item, u, "viewer")
				own := f.personalDrive(u)
				uploads = append(uploads, pending{u.id == ann.id, f.pendingUpload(u, own)})
			}
		}
		f.ws = first

		f.deleteAccount(ann)

		for _, query := range []string{
			"SELECT COUNT(*) FROM drive_members WHERE user_id = $1",
			"SELECT COUNT(*) FROM drive_shares WHERE user_id = $1",
		} {
			expect(t, f.count(query, ann.id), 0, "%s for ann", query)
			expect(t, f.count(query, bob.id), 2, "%s for bob", query)
		}
		now := timestamp.Now().Int64()
		for _, upload := range uploads {
			expect(t, f.uploadExpires(upload.upload) <= now, upload.anns, "upload %s expired", upload.upload)
		}
	})
}

func TestAMemberBackAsAGuestLeavesAnOrphanDriveThatCanBeTransferred(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ann := f.member("Ann", "member")
		bob := f.member("Bob", "member")
		annDrive := f.personalDrive(ann)
		f.item(annDrive, nil, "mine.txt", false)
		f.remove(ann)
		f.rejoin(ann, "guest")

		// A guest has no Drive, so their My Drive stays an orphan for the admins.
		status, body := f.adminGet(f.owner, "orphans")
		expect(t, status, 200, "orphans: %s", body)
		items := body.list("items")
		expect(t, len(items), 1, "orphans %s", body)
		expect(t, items[0].str("drive_id"), annDrive.String(), "orphan")

		status, body = f.transfer(f.owner, annDrive, map[string]any{"user_id": bob.id})
		expect(t, status, 204, "transfer: %s", body)
		sameStrings(t, f.namesIn(f.personalOf(bob), nil), []string{"Ann"}, "bob's root")
	})
}

func TestGuestPromotedAgainGetsAnUntouchedDriveBack(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ann := f.member("Ann", "member")
		driveID := f.personalDrive(ann)
		file := f.item(driveID, nil, "keep.txt", false)
		f.remove(ann)
		f.rejoin(ann, "guest")
		f.setRole(ann, policy.Member)

		expect(t, f.myDrive(ann).str("id"), driveID.String(), "my drive")
		_, body := f.adminGet(f.owner, "orphans")
		expect(t, len(body.list("items")), 0, "orphans")
		status, _ := f.do("GET", f.path("/items/"+file.String()), ann, nil)
		expect(t, status, 200, "read the file")
	})
}
