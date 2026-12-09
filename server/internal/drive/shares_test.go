package drive_test

// Ported from tests/drive_shares.rs: shares, the notices they make, Shared with me and the access list.

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/push"
)

// A browser subscription key and secret that Web Push accepts (push_api.rs).
const (
	pushKey  = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	pushAuth = "BTBZMqHH6r4Tts7J_aSIgg"
)

func (f *fixture) sharePath(itemID id.ID, u tuser) string {
	return f.path("/items/" + itemID.String() + "/shares/" + u.id.String())
}

func (f *fixture) shareAs(by tuser, itemID id.ID, u tuser, role string) (int, js) {
	f.t.Helper()
	return f.do("PUT", f.sharePath(itemID, u), by, map[string]any{"role": role})
}

// inbox is the Inbox of u: the notifications that the API returns.
func (f *fixture) inbox(u tuser) []js {
	f.t.Helper()
	body := f.must(200, "GET", "/api/v1/workspaces/"+f.ws.String()+"/notifications", u, nil)
	return body.list("items")
}

// ownerItems is a personal drive of the owner with a folder Launch holding a file launch.mp4.
func (f *fixture) ownerItems() (id.ID, id.ID, id.ID) {
	driveID := f.personalDrive(f.owner)
	folder := f.item(driveID, nil, "Launch", true)
	file := f.item(driveID, &folder, "launch.mp4", false)
	return driveID, folder, file
}

// fakeSender records the Web Push payloads it is asked to send, with their endpoint.
type fakeSender struct {
	mu   sync.Mutex
	sent []sentPush
}

type sentPush struct {
	endpoint string
	payload  map[string]any
}

func (s *fakeSender) Send(_ context.Context, _ push.Vapid, subscription push.Subscription, payload []byte) error {
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, sentPush{subscription.Endpoint, decoded})
	return nil
}

// pushed is what was sent to the browser of one user.
type pushed struct {
	sender   *fakeSender
	endpoint string
}

func (p pushed) all() []map[string]any {
	p.sender.mu.Lock()
	defer p.sender.mu.Unlock()
	var out []map[string]any
	for _, sent := range p.sender.sent {
		if sent.endpoint == p.endpoint {
			out = append(out, sent.payload)
		}
	}
	return out
}

// pushFor is the push service (whose sends are recorded) and a browser subscription of u, with what reaches it.
func (f *fixture) pushFor(u tuser) (*push.Service, pushed) {
	f.t.Helper()
	service := push.WithSender(f.db, f.pushes)
	var sessionID id.ID
	if err := f.db.Pool().QueryRow("SELECT id FROM sessions WHERE user_id = $1", u.id).Scan(&sessionID); err != nil {
		f.t.Fatal(err)
	}
	endpoint := "https://web.push.apple.com/" + u.id.String()
	if _, err := service.Subscribe(context.Background(), u.id, sessionID, endpoint, pushKey, pushAuth, "Safari",
		timestamp.Now()); err != nil {
		f.t.Fatal(err)
	}
	return service, pushed{f.pushes, endpoint}
}

func pushInbox(t *testing.T, service *push.Service) {
	t.Helper()
	if _, err := service.PushInbox(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestShareCreatesInboxNotificationOnce(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ada := f.member("Ada", "member")
		_, _, file := f.ownerItems()
		status, body := f.shareAs(f.owner, file, ada, "viewer")
		expect(t, status, 200, "share: %s", body)
		expect(t, body.str("role"), "viewer", "role")
		// Sharing again (a new role) keeps one notice.
		status, body = f.shareAs(f.owner, file, ada, "editor")
		expect(t, status, 200, "share again: %s", body)
		expect(t, body.str("role"), "editor", "role")
		notices := f.inbox(ada)
		expect(t, len(notices), 1, "notices %v", notices)
		notice := notices[0]
		expect(t, notice.str("kind"), "drive_shared", "kind")
		expect(t, notice.str("drive_item_id"), file.String(), "drive_item_id")
		expect(t, notice.isNull("drive_id"), true, "drive_id null")
		expect(t, notice.str("drive_item_name"), "launch.mp4", "drive_item_name")
		expect(t, notice.str("drive_item_kind"), "file", "drive_item_kind")
		expect(t, notice.isNull("drive_name"), true, "drive_name null")
		expect(t, f.count("SELECT COUNT(*) FROM notifications WHERE kind = 'drive_shared'"), 1, "notification rows")
		key := f.text("SELECT dedupe_key FROM notifications WHERE kind = 'drive_shared'")
		expect(t, *key, "drive_shared:"+file.String()+":"+ada.id.String(), "dedupe key")
		// The owner is not notified of what they did, and both changes are audited.
		expect(t, len(f.inbox(f.owner)), 0, "owner inbox")
		expect(t, f.count("SELECT COUNT(*) FROM audit_events WHERE action = 'drive.shared'"), 2, "audit rows")
	})
}

func TestAShareToSomeoneWithADriveRoleIsStoredButNotifiedOnce(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ada := f.member("Ada", "member")
		driveID := f.sharedDrive("Design", nil)
		f.driveMember(driveID, f.owner, "manager")
		f.driveMember(driveID, ada, "manager")
		file := f.item(driveID, nil, "plan.pdf", false)
		for range 2 {
			status, body := f.shareAs(f.owner, file, ada, "viewer")
			expect(t, status, 200, "share: %s", body)
		}
		expect(t, f.count("SELECT COUNT(*) FROM drive_shares"), 1, "shares")
		expect(t, len(f.inbox(ada)), 1, "inbox")
	})
}

func TestShareToGuestIs422(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		guest := f.member("Gus", "guest")
		_, _, file := f.ownerItems()
		status, body := f.shareAs(f.owner, file, guest, "viewer")
		expect(t, status, 422, "guest: %s", body)
		expect(t, body.str("code"), "share_guest", "code")
		// A user who is no member (or not a user at all), and the actor themselves, are 422 too.
		stranger := tuser{id: id.New()}
		status, body = f.shareAs(f.owner, file, stranger, "viewer")
		expect(t, status, 422, "stranger: %s", body)
		status, body = f.shareAs(f.owner, file, f.owner, "viewer")
		expect(t, status, 422, "self: %s", body)
		expect(t, f.count("SELECT COUNT(*) FROM drive_shares"), 0, "shares")
		expect(t, f.count("SELECT COUNT(*) FROM notifications"), 0, "notifications")
	})
}

func TestEditorCannotGrantAboveEditor(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ada := f.member("Ada", "member")
		bob := f.member("Bob", "member")
		_, _, file := f.ownerItems()
		status, _ := f.shareAs(f.owner, file, ada, "editor")
		expect(t, status, 200, "share ada")
		// A share has no manager (or owner) role.
		for _, role := range []string{"manager", "owner"} {
			status, body := f.shareAs(ada, file, bob, role)
			if status < 400 || status >= 500 {
				t.Fatalf("%s: %d %s", role, status, body)
			}
			expect(t, f.count("SELECT COUNT(*) FROM drive_shares WHERE role NOT IN ('editor', 'commenter', 'viewer')"),
				0, "odd roles")
		}
		expect(t, f.count("SELECT COUNT(*) FROM drive_shares WHERE user_id = $1", bob.id), 0, "bob shares")
		// An editor shares as editor.
		status, body := f.shareAs(ada, file, bob, "editor")
		expect(t, status, 200, "editor shares: %s", body)
		expect(t, body.str("shared_by"), ada.id.String(), "shared_by")
	})
}

func TestViewerCannotShare403(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ada := f.member("Ada", "member")
		bob := f.member("Bob", "member")
		_, _, file := f.ownerItems()
		for _, role := range []string{"viewer", "commenter"} {
			status, _ := f.shareAs(f.owner, file, ada, role)
			expect(t, status, 200, "share %s", role)
			status, body := f.shareAs(ada, file, bob, "viewer")
			expect(t, status, 403, "%s shares: %s", role, body)
			status, _ = f.do("DELETE", f.sharePath(file, ada), ada, nil)
			expect(t, status, 403, "%s unshares", role)
		}
		// Someone with no access at all does not learn that the item exists.
		status, _ := f.shareAs(bob, file, ada, "viewer")
		expect(t, status, 404, "no access")
		expect(t, f.count("SELECT COUNT(*) FROM drive_shares WHERE user_id = $1", bob.id), 0, "bob shares")
	})
}

func TestSharedWithMeListsDirectSharesOnly(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ada := f.member("Ada", "member")
		_, folder, file := f.ownerItems()
		// Ada: a share on the folder (the file below it is reached, not shared), a member of a shared drive.
		driveID := f.sharedDrive("Design", nil)
		f.driveMember(driveID, ada, "viewer")
		f.item(driveID, nil, "spec.md", false)
		direct := f.item(driveID, nil, "direct.md", false)
		status, _ := f.shareAs(f.owner, folder, ada, "commenter")
		expect(t, status, 200, "share folder")
		f.share(direct, ada, "editor")
		body := f.must(200, "GET", f.path("/shared-with-me"), ada, nil)
		items := body.list("items")
		expect(t, len(items), 2, "items %s", body)
		roles := map[string]string{}
		for _, item := range items {
			roles[item.str("id")] = item.str("role")
		}
		expect(t, roles[folder.String()], "commenter", "folder role")
		// The highest of the share and the drive role.
		expect(t, roles[direct.String()], "editor", "direct role")
		if _, listed := roles[file.String()]; listed {
			t.Fatalf("the file below the shared folder is listed: %s", body)
		}
		// A trashed item leaves the list.
		f.exec("UPDATE drive_items SET trashed_at = 1 WHERE id = $1", direct)
		body = f.must(200, "GET", f.path("/shared-with-me"), ada, nil)
		expect(t, len(body.list("items")), 1, "after trash")
		// Paging.
		body = f.must(200, "GET", f.path("/shared-with-me?limit=1"), ada, nil)
		expect(t, len(body.list("items")), 1, "page")
		expect(t, body.isNull("next_cursor"), true, "next_cursor null")
	})
}

func TestSharedWithMePagesByCursor(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ada := f.member("Ada", "member")
		driveID := f.personalDrive(f.owner)
		var want []string
		for _, name := range []string{"a", "b", "c"} {
			item := f.item(driveID, nil, name, false)
			f.share(item, ada, "viewer")
			want = append(want, item.String())
		}
		var seen []string
		cursor := ""
		for {
			body := f.must(200, "GET", f.path("/shared-with-me?limit=2"+cursor), ada, nil)
			seen = append(seen, body.strs("id", "items")...)
			next := body.str("next_cursor")
			if next == "" {
				break
			}
			cursor = "&cursor=" + next
		}
		slices.Sort(seen)
		slices.Sort(want)
		sameStrings(t, seen, want, "shared with me")
	})
}

func TestUnshareRemovesAccessAndHidesNotification(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ada := f.member("Ada", "member")
		_, folder, file := f.ownerItems()
		status, _ := f.shareAs(f.owner, folder, ada, "viewer")
		expect(t, status, 200, "share")
		itemPath := f.path("/items/" + file.String())
		status, _ = f.do("GET", itemPath, ada, nil)
		expect(t, status, 200, "read through share")
		expect(t, len(f.inbox(ada)), 1, "inbox")

		f.must(204, "DELETE", f.sharePath(folder, ada), f.owner, nil)
		status, _ = f.do("GET", itemPath, ada, nil)
		expect(t, status, 404, "read after unshare")
		// The notice row stays, but the Inbox hides it; sharing again shows it again, without a second notice.
		expect(t, len(f.inbox(ada)), 0, "inbox after unshare")
		expect(t, f.count("SELECT COUNT(*) FROM notifications WHERE kind = 'drive_shared'"), 1, "notice rows")
		// A second removal is a 404; the audit log has one entry for each change.
		status, _ = f.do("DELETE", f.sharePath(folder, ada), f.owner, nil)
		expect(t, status, 404, "second removal")
		expect(t, f.count("SELECT COUNT(*) FROM audit_events WHERE action = 'drive.unshared'"), 1, "unshare audit")
		status, _ = f.shareAs(f.owner, folder, ada, "viewer")
		expect(t, status, 200, "share again")
		expect(t, len(f.inbox(ada)), 1, "inbox after sharing again")
	})
}

func TestAccessListShowsSharesMembersProjectAndInherited(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ada := f.member("Ada", "member")
		bob := f.member("Bob", "member")
		driveID := f.sharedDrive("Design", &f.project)
		f.driveMember(driveID, f.owner, "manager")
		folder := f.item(driveID, nil, "Specs", true)
		sub := f.item(driveID, &folder, "Sub", true)
		file := f.item(driveID, &sub, "a.md", false)
		f.share(folder, ada, "viewer")
		f.share(file, bob, "editor")
		body := f.must(200, "GET", f.path("/items/"+file.String()+"/access"), f.owner, nil)
		expect(t, len(body.list("shares")), 1, "shares %s", body)
		expect(t, body.str("shares", 0, "user_id"), bob.id.String(), "share user")
		expect(t, len(body.list("drive_members")), 1, "drive members")
		expect(t, body.str("project", "id"), f.project.String(), "project")
		expect(t, len(body.list("inherited")), 1, "inherited")
		expect(t, body.str("inherited", 0, "from_item_id"), folder.String(), "inherited from")
		expect(t, body.str("inherited", 0, "user_id"), ada.id.String(), "inherited user")
		// A user who reaches an item only through a share sees neither the drive's members nor the shares above
		// the folder that was shared with them.
		plain := f.sharedDrive("Plain", nil)
		f.driveMember(plain, f.owner, "manager")
		top := f.item(plain, nil, "Top", true)
		mid := f.item(plain, &top, "Mid", true)
		leaf := f.item(plain, &mid, "b.md", false)
		f.share(top, bob, "viewer")
		f.share(mid, ada, "editor")
		path := f.path("/items/" + leaf.String() + "/access")
		body = f.must(200, "GET", path, f.owner, nil)
		expect(t, len(body.list("inherited")), 2, "inherited %s", body)
		expect(t, body.isNull("project"), true, "project null")
		body = f.must(200, "GET", path, ada, nil)
		expect(t, body.at("drive_members").String(), "[]", "drive members of ada")
		expect(t, body.isNull("project"), true, "project null for ada")
		inherited := body.list("inherited")
		expect(t, len(inherited), 1, "inherited of ada %s", body)
		expect(t, inherited[0].str("user_id"), ada.id.String(), "inherited user")
		// No access, no list.
		carl := f.member("Carl", "member")
		status, _ := f.do("GET", path, carl, nil)
		expect(t, status, 404, "no access")
	})
}

func TestPushPrefDriveOffSkipsPush(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ada := f.member("Ada", "member")
		bob := f.member("Bob", "member")
		pushA, sentA := f.pushFor(ada)
		_, _, file := f.ownerItems()
		status, _ := f.shareAs(f.owner, file, ada, "viewer")
		expect(t, status, 200, "share ada")
		pushInbox(t, pushA)
		sent := sentA.all()
		expect(t, len(sent), 1, "sent %v", sent)
		expect(t, sent[0]["title"], any("Owner shared “launch.mp4” with you"), "title")
		expect(t, sent[0]["url"], any("/drive/file/"+file.String()), "url")

		// Bob turned the Drive pref off: the notice is in his Inbox, and nothing is pushed.
		pushB, sentB := f.pushFor(bob)
		prefs := map[string]any{"direct_messages": true, "chat_mentions": true, "thread_replies": true,
			"channel_messages": true, "task_assigned": true, "mentions": true, "github": true, "drive": false}
		body := f.must(200, "PUT", "/api/v1/notification-preferences", bob, prefs)
		expect(t, body.at("drive").v, any(false), "drive pref")
		status, _ = f.shareAs(f.owner, file, bob, "viewer")
		expect(t, status, 200, "share bob")
		pushInbox(t, pushB)
		expect(t, len(sentB.all()), 0, "sent to bob")
		expect(t, len(f.inbox(bob)), 1, "bob inbox")
	})
}

func TestAWithdrawnShareIsNotPushed(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ada := f.member("Ada", "member")
		service, sender := f.pushFor(ada)
		_, _, file := f.ownerItems()
		f.shareAs(f.owner, file, ada, "viewer")
		f.must(204, "DELETE", f.sharePath(file, ada), f.owner, nil)
		pushInbox(t, service)
		expect(t, len(sender.all()), 0, "sent")
	})
}

func TestAddingADriveMemberNotifiesOnceAndRemovalHidesIt(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ada := f.member("Ada", "member")
		service, sender := f.pushFor(ada)
		driveID := f.sharedDrive("Design", nil)
		f.driveMember(driveID, f.owner, "manager")
		memberPath := f.path("/drives/" + driveID.String() + "/members/" + ada.id.String())
		for _, role := range []string{"viewer", "editor"} {
			f.must(200, "PUT", memberPath, f.owner, map[string]any{"role": role})
		}
		notices := f.inbox(ada)
		expect(t, len(notices), 1, "notices %v", notices)
		expect(t, notices[0].str("drive_id"), driveID.String(), "drive_id")
		expect(t, notices[0].isNull("drive_item_id"), true, "drive_item_id null")
		expect(t, notices[0].str("drive_name"), "Design", "drive_name")
		expect(t, notices[0].isNull("drive_item_name"), true, "drive_item_name null")
		key := f.text("SELECT dedupe_key FROM notifications WHERE kind = 'drive_shared'")
		expect(t, *key, "drive_member:"+driveID.String()+":"+ada.id.String(), "dedupe key")
		pushInbox(t, service)
		sent := sender.all()
		expect(t, len(sent), 1, "sent %v", sent)
		expect(t, sent[0]["title"], any("Owner added you to a shared drive"), "title")
		expect(t, sent[0]["body"], any("Design"), "body")
		expect(t, sent[0]["url"], any("/drive/"+driveID.String()), "url")
		f.must(204, "DELETE", memberPath, f.owner, nil)
		expect(t, len(f.inbox(ada)), 0, "inbox after removal")
	})
}

func TestTheLastManagerCannotLeaveOrStepDown(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ada := f.member("Ada", "member")
		driveID := f.sharedDrive("Design", nil)
		f.driveMember(driveID, f.owner, "manager")
		ownerPath := f.path("/drives/" + driveID.String() + "/members/" + f.owner.id.String())
		body := f.must(409, "DELETE", ownerPath, f.owner, nil)
		expect(t, body.str("code"), "last_manager", "code")
		body = f.must(409, "PUT", ownerPath, f.owner, map[string]any{"role": "editor"})
		expect(t, body.str("code"), "last_manager", "code")
		// Staying manager is fine, and with a second manager the first can step down.
		f.must(200, "PUT", ownerPath, f.owner, map[string]any{"role": "manager"})
		f.driveMember(driveID, ada, "manager")
		f.must(200, "PUT", ownerPath, f.owner, map[string]any{"role": "editor"})
		adaPath := f.path("/drives/" + driveID.String() + "/members/" + ada.id.String())
		f.must(409, "DELETE", adaPath, ada, nil)
	})
}

func TestANoticeIsEitherForAnItemOrForADrive(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID, _, file := f.ownerItems()
		insert := func(kind string, item, drive *id.ID) error {
			notice := id.New()
			return f.execErr("INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, kind, "+
				"dedupe_key, created_at, drive_item_id, drive_id) VALUES ($1, $2, $3, $3, $4, $5, 1, $6, $7)",
				notice, f.ws, f.owner.id, kind, notice.String(), item, drive)
		}
		if err := insert("drive_shared", &file, nil); err != nil {
			t.Fatalf("item notice: %v", err)
		}
		if err := insert("drive_shared", nil, &driveID); err != nil {
			t.Fatalf("drive notice: %v", err)
		}
		for i, bad := range []func() error{
			func() error { return insert("drive_shared", nil, nil) },
			func() error { return insert("drive_shared", &file, &driveID) },
			func() error { return insert("task_assigned", nil, &driveID) },
		} {
			if bad() == nil {
				t.Fatalf("bad notice %d was stored", i)
			}
		}
	})
}

func TestALostShareHidesItsNoticeFromMarkReadAndTheAuditHasNoNames(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		ada := f.member("Ada", "member")
		_, _, file := f.ownerItems()
		status, body := f.shareAs(f.owner, file, ada, "viewer")
		expect(t, status, 200, "share: %s", body)
		notice := f.inbox(ada)[0].str("id")
		read := "/api/v1/workspaces/" + f.ws.String() + "/notifications/" + notice + "/read"
		body = f.must(200, "POST", read, ada, nil)
		expect(t, body.str("drive_item_name"), "launch.mp4", "drive_item_name")

		f.must(204, "DELETE", f.sharePath(file, ada), f.owner, nil)
		f.must(404, "POST", read, ada, nil)

		// Drive audit events carry ids, never file or folder names.
		rows, err := f.db.Pool().Query("SELECT metadata_json FROM audit_events WHERE action LIKE 'drive.%'")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		seen := 0
		for rows.Next() {
			var metadata string
			if err := rows.Scan(&metadata); err != nil {
				t.Fatal(err)
			}
			seen++
			if containsAny(metadata, "launch.mp4", `"name"`) {
				t.Fatalf("audit metadata names an item: %s", metadata)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if seen == 0 {
			t.Fatal("no Drive audit events")
		}
	})
}

func containsAny(text string, parts ...string) bool {
	return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(text, part) })
}
