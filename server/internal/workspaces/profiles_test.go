package workspaces_test

import (
	"net/http"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// A separate workspace profile replaces the account's title, pronouns, bio and phone in that workspace only (#49).
func TestWorkspaceProfileReplacesTheAccountProfileInOneWorkspace(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		member := e.person("member@example.com")
		e.inviteAndAccept(e.owner, "member@example.com", "member", member)
		e.exec("UPDATE users SET title = 'Founder', pronouns = 'they/them', timezone = 'Europe/Budapest', "+
			"bio = 'Account bio', phone = '+36 1 234' WHERE id = $1", e.owner.userID)
		other := e.owner.do("POST", "/api/v1/workspaces", map[string]any{"name": "Side project"})
		if other.status != http.StatusCreated {
			t.Fatalf("second workspace: %d %s", other.status, other.raw)
		}
		otherBase := "/api/v1/workspaces/" + other.obj(t)["id"].(string)
		seen := func(base string) map[string]any {
			t.Helper()
			viewer := member
			if base == otherBase {
				viewer = e.owner
			}
			r := viewer.do("GET", base+"/profiles/"+e.owner.userID.String(), nil)
			if r.status != http.StatusOK {
				t.Fatalf("profile: %d %s", r.status, r.raw)
			}
			return r.obj(t)
		}

		if own := e.owner.do("GET", e.base+"/profile", nil).obj(t); own["enabled"] != false || own["title"] != nil {
			t.Fatalf("no workspace profile yet: %v", own)
		}
		if p := seen(e.base); p["title"] != "Founder" || p["bio"] != "Account bio" {
			t.Fatalf("account profile: %v", p)
		}

		bad := e.owner.do("PUT", e.base+"/profile", map[string]any{"phone": "call me"})
		if bad.status != http.StatusUnprocessableEntity || code(t, bad) != "invalid_profile" {
			t.Fatalf("invalid phone: %d %s", bad.status, bad.raw)
		}
		set := e.owner.do("PUT", e.base+"/profile", map[string]any{"title": "  Consultant ", "pronouns": "she/her"})
		if set.status != http.StatusOK {
			t.Fatalf("set: %d %s", set.status, set.raw)
		}
		if own := e.owner.do("GET", e.base+"/profile", nil).obj(t); own["enabled"] != true || own["title"] != "Consultant" {
			t.Fatalf("own workspace profile: %v", own)
		}
		// An empty part stays empty; the time zone stays the account's.
		p := seen(e.base)
		if p["title"] != "Consultant" || p["pronouns"] != "she/her" || p["bio"] != nil || p["phone"] != nil ||
			p["timezone"] != "Europe/Budapest" {
			t.Fatalf("workspace profile: %v", p)
		}
		if p := seen(otherBase); p["title"] != "Founder" || p["bio"] != "Account bio" {
			t.Fatalf("another workspace keeps the account profile: %v", p)
		}

		if removed := e.owner.do("DELETE", e.base+"/profile", nil); removed.status != http.StatusNoContent {
			t.Fatalf("remove: %d %s", removed.status, removed.raw)
		}
		if p := seen(e.base); p["title"] != "Founder" || p["bio"] != "Account bio" {
			t.Fatalf("back to the account profile: %v", p)
		}
		// Both changes reach the workspace's live clients (the outbox row of each audit event).
		if n := e.count("SELECT COUNT(*) FROM outbox_events o JOIN audit_events a ON a.id = o.id "+
			"WHERE a.workspace_id = $1 AND a.action = 'member.profile_updated'", e.workspace); n != 2 {
			t.Fatalf("workspace events for set and remove: %d", n)
		}

		outsider := e.person("outsider@example.com")
		if r := outsider.do("PUT", e.base+"/profile", map[string]any{"title": "Spy"}); r.status != http.StatusNotFound {
			t.Fatalf("outsider: %d %s", r.status, r.raw)
		}

		// The profile goes with the membership.
		if r := member.do("PUT", e.base+"/profile", map[string]any{"title": "Intern"}); r.status != http.StatusOK {
			t.Fatalf("member set: %d %s", r.status, r.raw)
		}
		e.exec("DELETE FROM memberships WHERE workspace_id = $1 AND user_id = $2", e.workspace, member.userID)
		if n := e.count("SELECT COUNT(*) FROM member_profiles WHERE user_id = $1", member.userID); n != 0 {
			t.Fatalf("profile rows after leaving: %d", n)
		}
	})
}
