package drive_test

// The Drive part of tests/guest_access.rs: a guest reaches only chat, so every Drive route refuses them, with the
// real ids of the workspace's records, and nothing changes.

import (
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func TestAGuestReachesNoDriveRoute(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		guest := f.member("Gus", "guest")
		member := f.member("Ann", "member")
		// A shared drive with two folders (one in the trash), and two My Drives of people who left.
		created := f.must(201, "POST", f.path("/drives"), f.owner, map[string]any{"name": "Secret drive"})
		driveID := idOf(t, created)
		folder := idOf(t, f.must(201, "POST", f.path("/folders"), f.owner,
			map[string]any{"drive_id": driveID, "name": "Secret folder"}))
		trashed := idOf(t, f.must(201, "POST", f.path("/folders"), f.owner,
			map[string]any{"drive_id": driveID, "name": "Trashed folder"}))
		f.must(200, "POST", f.path("/items/trash"), f.owner, map[string]any{"item_ids": []id.ID{trashed}})
		var orphans []id.ID
		for _, name := range []string{"Left-one", "Left-two"} {
			left := f.member(name, "member")
			orphans = append(orphans, f.personalDrive(left))
			f.remove(left)
		}
		// Even a share row (which a guest never gets) opens nothing.
		f.share(folder, guest, "editor")
		before := f.count("SELECT COUNT(*) FROM audit_events")

		d, i, u := driveID.String(), folder.String(), member.id.String()
		calls := []struct {
			method, path string
			body         any
		}{
			{"GET", "/drives", nil},
			{"POST", "/drives", map[string]any{"name": "Guest drive"}},
			{"GET", "/drives/personal", nil},
			{"PATCH", "/drives/" + d, map[string]any{"expected_version": 0, "name": "x"}},
			{"DELETE", "/drives/" + d + "?expected_version=0", nil},
			{"GET", "/drives/" + d + "/members", nil},
			{"PUT", "/drives/" + d + "/members/" + u, map[string]any{"role": "viewer"}},
			{"DELETE", "/drives/" + d + "/members/" + u, nil},
			{"GET", "/drives/" + d + "/items", nil},
			{"GET", "/drives/" + d + "/trash", nil},
			{"DELETE", "/drives/" + d + "/trash", nil},
			{"POST", "/folders", map[string]any{"drive_id": d, "name": "Guest folder"}},
			{"POST", "/items/move", map[string]any{"item_ids": []string{i}, "drive_id": d, "parent_id": nil}},
			{"POST", "/items/trash", map[string]any{"item_ids": []string{i}}},
			{"GET", "/items/" + i, nil},
			{"PATCH", "/items/" + i, map[string]any{"expected_version": 0, "name": "x"}},
			{"DELETE", "/items/" + trashed.String(), nil},
			{"POST", "/items/" + i + "/copy", map[string]any{"drive_id": d, "parent_id": nil}},
			{"PUT", "/items/" + i + "/star", nil},
			{"DELETE", "/items/" + i + "/star", nil},
			{"POST", "/items/" + i + "/view", nil},
			{"POST", "/items/" + trashed.String() + "/restore", nil},
			{"GET", "/items/" + i + "/access", nil},
			{"PUT", "/items/" + i + "/shares/" + u, map[string]any{"role": "viewer"}},
			{"DELETE", "/items/" + i + "/shares/" + guest.id.String(), nil},
			{"GET", "/shared-with-me", nil},
			{"GET", "/search?q=Secret", nil},
			{"GET", "/recent", nil},
			{"GET", "/starred", nil},
			{"PATCH", "/admin/drives/" + d, map[string]any{"expected_version": 0, "name": "x"}},
			{"PUT", "/admin/drives/" + d + "/members/" + u, map[string]any{"role": "manager"}},
			{"DELETE", "/admin/drives/" + d + "/members/" + f.owner.id.String(), nil},
			{"GET", "/admin/drives", nil},
			{"GET", "/admin/orphans", nil},
			{"POST", "/admin/orphans/" + orphans[1].String() + "/transfer", map[string]any{"to": map[string]any{"user_id": u}}},
			{"DELETE", "/admin/orphans/" + orphans[0].String(), nil},
		}
		for _, call := range calls {
			status, body := f.do(call.method, f.path(call.path), guest, call.body)
			if status < 400 || status >= 500 {
				t.Errorf("%s %s: %d %s", call.method, call.path, status, body)
			}
		}
		expect(t, f.count("SELECT COUNT(*) FROM audit_events"), before, "audit events")
		expect(t, f.count("SELECT COUNT(*) FROM drives WHERE deleted_at IS NULL AND kind = 'shared'"), 1, "shared drives")
		expect(t, f.count("SELECT COUNT(*) FROM drive_items WHERE created_by = $1", guest.id), 0, "items of the guest")
		expect(t, f.count("SELECT COUNT(*) FROM drive_stars"), 0, "stars")
		expect(t, f.count("SELECT COUNT(*) FROM drive_item_views"), 0, "views")
	})
}
