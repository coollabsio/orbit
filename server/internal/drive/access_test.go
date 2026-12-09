package drive_test

// drive_access.rs: the roles of access.go, the visible-items CTE, and the drive routes.

import (
	"slices"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func TestMigrationCreatesDriveTables(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		for _, table := range []string{"drives", "drive_items", "drive_shares", "drive_uploads"} {
			expect(t, f.count("SELECT COUNT(*) FROM "+table), 0, "%s", table)
		}
		now := timestamp.Now()
		driveID, itemID := id.New(), id.New()
		f.exec("INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, created_at, updated_at, "+
			"version) VALUES ($1, $2, 'personal', $3, $3, $4, $4, 0)", driveID, f.ws, f.owner.id, now)
		f.exec("INSERT INTO drive_items (id, workspace_id, drive_id, kind, name, name_key, created_by, updated_by, "+
			"created_at, updated_at, version) VALUES ($1, $2, $3, 'folder', 'Docs', 'docs', $4, $4, $5, $5, 0)",
			itemID, f.ws, driveID, f.owner.id, now)
		f.exec("INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, kind, drive_item_id, "+
			"dedupe_key, created_at) VALUES ($1, $2, $3, $3, 'drive_shared', $4, 'drive-test', $5)",
			id.New(), f.ws, f.owner.id, itemID, now)
		expect(t, f.count("SELECT COUNT(*) FROM drives"), 1, "drives")
	})
}

func TestOwnerHasOwnerRoleOnPersonalDrive(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		item := f.item(d, nil, "a.txt", false)
		expect(t, f.driveRole(f.owner, d), "owner", "drive role")
		expect(t, f.itemRole(f.owner, item), "owner", "item role")
	})
}

func TestOtherMemberHasNoneOnPersonalDrive(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		item := f.item(d, nil, "a.txt", false)
		for _, u := range []tuser{f.member("Maya", "member"), f.member("Adam", "admin")} {
			expect(t, f.driveRole(u, d), "", "drive role")
			expect(t, f.itemRole(u, item), "", "item role")
		}
	})
}

func TestSharedDriveMemberRoleAppliesToAllItems(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		member, admin := f.member("Maya", "member"), f.member("Adam", "admin")
		d := f.sharedDrive("Marketing", nil)
		f.driveMember(d, member, "viewer")
		folder := f.item(d, nil, "A", true)
		file := f.item(d, &folder, "c.txt", false)
		expect(t, f.driveRole(member, d), "viewer", "drive role")
		expect(t, f.itemRole(member, file), "viewer", "item role")
		// A workspace admin gets no automatic role on a shared drive that is not linked to a project.
		expect(t, f.itemRole(admin, file), "", "admin role")
	})
}

func TestShareOnFolderCoversDescendants(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		member := f.member("Maya", "member")
		d := f.personalDrive(f.owner)
		a := f.item(d, nil, "A", true)
		b := f.item(d, &a, "B", true)
		c := f.item(d, &b, "c.txt", false)
		sibling := f.item(d, nil, "S", true)
		siblingFile := f.item(d, &sibling, "s.txt", false)
		f.share(a, member, "editor")
		expect(t, f.itemRole(member, a), "editor", "a")
		expect(t, f.itemRole(member, c), "editor", "c")
		expect(t, f.itemRole(member, sibling), "", "sibling")
		expect(t, f.itemRole(member, siblingFile), "", "sibling file")
		// The share gives no role on the drive itself.
		expect(t, f.driveRole(member, d), "", "drive")
		if root := f.shareRoot(f.ws, member, c); root == nil || *root != a {
			t.Fatalf("share root: %v", root)
		}
		// The drive owner has a drive role, so there is no share root.
		if root := f.shareRoot(f.ws, f.owner, c); root != nil {
			t.Fatalf("owner's share root: %v", root)
		}
	})
}

func TestShareRootIsTheHighestSharedAncestor(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		member := f.member("Maya", "member")
		d := f.personalDrive(f.owner)
		a := f.item(d, nil, "A", true)
		b := f.item(d, &a, "B", true)
		c := f.item(d, &b, "c.txt", false)
		f.share(b, member, "viewer")
		f.share(a, member, "viewer")
		if root := f.shareRoot(f.ws, member, c); root == nil || *root != a {
			t.Fatalf("share root: %v", root)
		}
	})
}

func TestHighestRoleWins(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		member := f.member("Maya", "member")
		d := f.sharedDrive("Marketing", nil)
		f.driveMember(d, member, "viewer")
		folder := f.item(d, nil, "A", true)
		file := f.item(d, &folder, "c.txt", false)
		other := f.item(d, nil, "o.txt", false)
		f.share(folder, member, "editor")
		expect(t, f.itemRole(member, file), "editor", "file")
		expect(t, f.itemRole(member, other), "viewer", "other")
		// A lower share does not lower the drive role.
		low := f.member("Lou", "member")
		f.driveMember(d, low, "manager")
		f.share(file, low, "viewer")
		expect(t, f.itemRole(low, file), "manager", "low")
	})
}

func TestProjectLinkedDriveFollowsProjectAccess(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		member, admin := f.member("Maya", "member"), f.member("Adam", "admin")
		d := f.sharedDrive("Orbit", &f.project)
		file := f.item(d, nil, "a.txt", false)
		expect(t, f.itemRole(member, file), "editor", "member")
		expect(t, f.itemRole(admin, file), "manager", "admin")

		f.exec("UPDATE projects SET private = 1 WHERE id = $1", f.project)
		expect(t, f.itemRole(member, file), "", "member of a private project")
		expect(t, f.itemRole(admin, file), "manager", "admin of a private project")

		// An explicit membership still applies and can raise a role.
		f.driveMember(d, member, "viewer")
		expect(t, f.itemRole(member, file), "viewer", "explicit member")
		f.exec("UPDATE projects SET private = 0 WHERE id = $1", f.project)
		expect(t, f.itemRole(member, file), "editor", "public again")

		// A project in the trash gives no access; the membership stays.
		f.exec("UPDATE projects SET deleted_at = 1 WHERE id = $1", f.project)
		expect(t, f.itemRole(member, file), "viewer", "trashed project")
		expect(t, f.itemRole(admin, file), "", "admin of a trashed project")
		if got := f.audience(file); !slices.Equal(got, []id.ID{member.id}) {
			t.Fatalf("audience: %v", got)
		}
		if visible := f.visible(admin); len(visible) != 0 {
			t.Fatalf("admin sees %v", visible)
		}
	})
}

func TestControlCharactersInDriveNamesAndIconsAre422(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		for _, body := range []map[string]any{{"name": "a\x00b"}, {"name": "Design", "icon": "a\x00b"}} {
			status, value := f.do("POST", f.path("/drives"), f.owner, body)
			expect(t, status, 422, "%v: %s", body, value)
		}
	})
}

func TestGuestHasNoRoleEvenWithShareRow(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		guest := f.member("Gus", "guest")
		d := f.sharedDrive("Marketing", nil)
		f.driveMember(d, guest, "manager")
		file := f.item(d, nil, "a.txt", false)
		f.share(file, guest, "editor")
		expect(t, f.driveRole(guest, d), "", "drive")
		expect(t, f.itemRole(guest, file), "", "item")
		if visible := f.visible(guest); len(visible) != 0 {
			t.Fatalf("guest sees %v", visible)
		}
		if slices.Contains(f.audience(file), guest.id) {
			t.Fatal("the guest is in the audience")
		}
	})
}

func TestDeletedDriveGivesNoRole(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		member := f.member("Maya", "member")
		d := f.sharedDrive("Old", nil)
		f.driveMember(d, member, "manager")
		file := f.item(d, nil, "a.txt", false)
		f.exec("UPDATE drives SET deleted_at = 1 WHERE id = $1", d)
		expect(t, f.itemRole(member, file), "", "item")
		if visible := f.visible(member); len(visible) != 0 {
			t.Fatalf("member sees %v", visible)
		}
	})
}

func TestVisibleItemsCTEMatchesRoleOnItem(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		maya, adam, gus := f.member("Maya", "member"), f.member("Adam", "admin"), f.member("Gus", "guest")
		owner := f.owner
		personal := f.personalDrive(owner)
		folder := f.item(personal, nil, "A", true)
		sharedFile := f.item(personal, &folder, "c.txt", false)
		hidden := f.item(personal, nil, "h.txt", false)
		team := f.sharedDrive("Team", nil)
		f.driveMember(team, maya, "viewer")
		teamFile := f.item(team, nil, "t.txt", false)
		linked := f.sharedDrive("Orbit", &f.project)
		linkedFile := f.item(linked, nil, "l.txt", false)
		f.share(folder, maya, "viewer")
		f.share(folder, gus, "viewer")
		f.share(hidden, adam, "viewer")

		// A stray member row on a personal drive must not open it.
		f.driveMember(personal, adam, "manager")
		// A personal drive cannot be linked to a project.
		if err := f.execErr("UPDATE drives SET project_id = $1 WHERE id = $2", f.project, personal); err == nil {
			t.Fatal("a personal drive was linked to a project")
		}

		items := []id.ID{folder, sharedFile, hidden, teamFile, linkedFile}
		some := 0
		for _, u := range []tuser{owner, maya, adam, gus} {
			visible := f.visible(u)
			for _, item := range items {
				role := f.itemRole(u, item)
				if (role != "") != slices.Contains(visible, item) {
					t.Fatalf("%s %s: role %q, visible %v", u.id, item, role, slices.Contains(visible, item))
				}
				if role != "" {
					some++
				}
			}
		}
		if some < 10 {
			t.Fatalf("the sample must exercise both outcomes: %d", some)
		}
		if got := f.audience(sharedFile); !slices.Equal(got, idsOf(owner.id, maya.id)) {
			t.Fatalf("audience: %v", got)
		}
	})
}

func TestSiblingNamesUniqueAtRoot(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		d := f.personalDrive(f.owner)
		first := f.item(d, nil, "Report.txt", false)
		now := timestamp.Now()
		insert := func() error {
			return f.execErr("INSERT INTO drive_items (id, workspace_id, drive_id, kind, name, name_key, created_by, "+
				"updated_by, created_at, updated_at, version) VALUES ($1, $2, $3, 'file', $4, $5, $6, $6, $7, $7, 0)",
				id.New(), f.ws, d, "report.TXT", "report.txt", f.owner.id, now)
		}
		if insert() == nil {
			t.Fatal("a second report.txt was inserted")
		}
		f.exec("UPDATE drive_items SET trashed_at = $1 WHERE id = $2", now, first)
		if err := insert(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestShareRootIsScopedToTheWorkspace(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		member := f.member("Maya", "member")
		d := f.personalDrive(f.owner)
		item := f.item(d, nil, "A", true)
		f.share(item, member, "viewer")
		if root := f.shareRoot(id.New(), member, item); root != nil {
			t.Fatalf("root in another workspace: %v", root)
		}
		if root := f.shareRoot(f.ws, member, item); root == nil || *root != item {
			t.Fatalf("root: %v", root)
		}
	})
}

func TestPersonalDriveIsCreatedOnce(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		path := f.path("/drives/personal")
		first := f.must(200, "GET", path, f.owner, nil)
		second := f.must(200, "GET", path, f.owner, nil)
		expect(t, first.str("id"), second.str("id"), "id")
		expect(t, first.str("kind"), "personal", "kind")
		expect(t, first.str("role"), "owner", "role")
		expect(t, f.count("SELECT COUNT(*) FROM drives"), 1, "drives")
		list := f.must(200, "GET", f.path("/drives"), f.owner, nil)
		expect(t, len(list.list("items")), 1, "drives listed")
	})
}

func TestMemberCreatesSharedDriveAsManager(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		maya := f.member("Maya", "member")
		created := f.must(201, "POST", f.path("/drives"), maya, map[string]any{"name": "Design", "icon": "🎨"})
		expect(t, created.str("kind"), "shared", "kind")
		expect(t, created.str("name"), "Design", "name")
		expect(t, created.str("role"), "manager", "role")
		members := f.must(200, "GET", f.path("/drives/"+created.str("id")+"/members"), maya, nil)
		expect(t, members.str("items", 0, "user_id"), maya.id.String(), "member")
		expect(t, members.str("items", 0, "role"), "manager", "member role")
		// Another member sees nothing of it.
		list := f.must(200, "GET", f.path("/drives"), f.owner, nil)
		if slices.Contains(list.strs("name", "items"), "Design") {
			t.Fatalf("the owner sees the drive: %s", list)
		}
	})
}

func TestViewerCannotRenameDrive403(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		maya := f.member("Maya", "member")
		d := f.sharedDrive("Design", nil)
		f.driveMember(d, maya, "viewer")
		f.must(403, "PATCH", f.path("/drives/"+d.String()), maya, map[string]any{"expected_version": 0, "name": "Mine"})
	})
}

func TestLinkingProjectTwiceIs409(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		var ids []string
		for _, name := range []string{"One", "Two"} {
			ids = append(ids, f.must(201, "POST", f.path("/drives"), f.owner, map[string]any{"name": name}).str("id"))
		}
		link := map[string]any{"expected_version": 0, "project_id": f.project}
		body := f.must(200, "PATCH", f.path("/drives/"+ids[0]), f.owner, link)
		expect(t, body.str("project_id"), f.project.String(), "project")
		body = f.must(409, "PATCH", f.path("/drives/"+ids[1]), f.owner, link)
		expect(t, body.str("code"), "project_has_drive", "code")
	})
}

func TestAddingGuestMemberIs422(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		guest, maya := f.member("Gus", "guest"), f.member("Maya", "member")
		d := f.sharedDrive("Design", nil)
		f.driveMember(d, f.owner, "manager")
		f.must(422, "PUT", f.path("/drives/"+d.String()+"/members/"+guest.id.String()), f.owner,
			map[string]any{"role": "viewer"})
		// A member can be added, changed and removed.
		member := f.path("/drives/" + d.String() + "/members/" + maya.id.String())
		body := f.must(200, "PUT", member, f.owner, map[string]any{"role": "editor"})
		expect(t, body.str("role"), "editor", "role")
		f.must(204, "DELETE", member, f.owner, nil)
	})
}

func TestStaleVersionIs409WithCurrent(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		created := f.must(201, "POST", f.path("/drives"), f.owner, map[string]any{"name": "Design"})
		path := f.path("/drives/" + created.str("id"))
		body := f.must(200, "PATCH", path, f.owner, map[string]any{"expected_version": 0, "name": "Renamed"})
		expect(t, body.num("version"), 1, "version")
		body = f.must(409, "PATCH", path, f.owner, map[string]any{"expected_version": 0, "name": "Again"})
		expect(t, body.num("conflict", "current_version"), 1, "current version")
		expect(t, body.str("conflict", "current", "name"), "Renamed", "current name")
		f.must(204, "DELETE", path+"?expected_version=1", f.owner, nil)
		list := f.must(200, "GET", f.path("/drives"), f.owner, nil)
		if slices.Contains(list.strs("name", "items"), "Renamed") {
			t.Fatalf("the trashed drive is listed: %s", list)
		}
	})
}
