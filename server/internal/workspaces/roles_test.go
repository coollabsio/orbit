package workspaces_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// The behaviors of the role routes that the workspace routes own. The project, status,
// task and mail routes are other packages', so projects are made in SQL and their own checks are not repeated.

type world struct {
	*env
	admin, alice, bob              client
	aliceMembership, bobMembership string
}

func newWorld(t *testing.T, database *db.Database) *world {
	t.Helper()
	e := newEnv(t, database)
	w := &world{env: e, admin: e.person("admin@example.com"), alice: e.person("alice@example.com"),
		bob: e.person("bob@example.com")}
	e.addMember(w.admin.userID, "admin")
	w.aliceMembership = e.addMember(w.alice.userID, "member").String()
	w.bobMembership = e.addMember(w.bob.userID, "member").String()
	return w
}

func (w *world) createRole(name string, permissions ...string) map[string]any {
	w.t.Helper()
	if permissions == nil {
		permissions = []string{}
	}
	created := w.owner.do("POST", w.base+"/roles", map[string]any{"name": name, "permissions": permissions})
	if created.status != http.StatusCreated {
		w.t.Fatalf("create role %s: %d %s", name, created.status, created.raw)
	}
	return created.obj(w.t)
}

func (w *world) member(membership string) map[string]any {
	w.t.Helper()
	for _, item := range w.members() {
		if item["id"] == membership {
			return item
		}
	}
	w.t.Fatalf("no membership %s", membership)
	return nil
}

func (w *world) version(membership string) float64 { return w.member(membership)["version"].(float64) }

func (w *world) assign(membership string, roleID any) {
	w.t.Helper()
	assigned := w.owner.do("PUT", w.base+"/members/"+membership+"/custom-role",
		map[string]any{"role_id": roleID, "expected_version": w.version(membership)})
	if assigned.status != http.StatusNoContent {
		w.t.Fatalf("assign: %d %s", assigned.status, assigned.raw)
	}
}

func (w *world) record(c client) map[string]any {
	w.t.Helper()
	got := c.do("GET", w.base, nil)
	if got.status != http.StatusOK {
		w.t.Fatalf("workspace: %d %s", got.status, got.raw)
	}
	return got.obj(w.t)
}

func (w *world) permissions(c client) string {
	w.t.Helper()
	var names []string
	for _, permission := range w.record(c)["permissions"].([]any) {
		names = append(names, permission.(string))
	}
	return strings.Join(names, ",")
}

func (w *world) status(c client, method, path string, body any) int {
	w.t.Helper()
	return c.do(method, w.base+path, body).status
}

// project inserts a project of the workspace in SQL (the project routes are another package's).
func (w *world) project(key string, private bool) string {
	w.t.Helper()
	projectID := id.New()
	flag := int64(0)
	if private {
		flag = 1
	}
	w.exec("INSERT INTO projects (id, workspace_id, name, project_key, color, version, created_at, updated_at, private) "+
		"VALUES ($1, $2, $3, $4, '#336699', 0, 1, 1, $5)", projectID, w.workspace, key, key, flag)
	return projectID.String()
}

func TestACustomRoleGivesAMemberItsPermissions(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		if status := w.status(w.bob, "GET", "/audit", nil); status != http.StatusForbidden {
			t.Fatalf("audit before: %d", status)
		}
		if got := w.permissions(w.bob); got != "workspace.export_personal" {
			t.Fatalf("permissions before: %s", got)
		}
		role := w.createRole("Auditor", "chat.manage", "audit.view", "audit.view")
		if role["name"] != "Auditor" || strings.Join(toStrings(role["permissions"]), ",") != "audit.view,chat.manage" ||
			role["member_count"] != 0.0 {
			t.Fatalf("role: %v", role)
		}
		w.assign(w.bobMembership, role["id"])
		if status := w.status(w.bob, "GET", "/audit", nil); status != http.StatusOK {
			t.Fatalf("audit with role: %d", status)
		}
		if got := w.permissions(w.bob); got != "audit.view,chat.manage,workspace.export_personal" {
			t.Fatalf("permissions with role: %s", got)
		}
		if status := w.status(w.alice, "GET", "/audit", nil); status != http.StatusForbidden {
			t.Fatalf("alice audit: %d", status)
		}
		if name := w.member(w.bobMembership)["custom_role"].(map[string]any)["name"]; name != "Auditor" {
			t.Fatalf("custom role: %v", name)
		}
		roles := w.owner.do("GET", w.base+"/roles", nil).obj(t)
		if roles["items"].([]any)[0].(map[string]any)["member_count"] != 1.0 ||
			slices.Contains(toStrings(roles["grantable_permissions"]), "billing.manage") {
			t.Fatalf("roles: %v", roles)
		}

		// Taking the role away, or deleting it, takes the permissions away.
		w.assign(w.bobMembership, nil)
		if status := w.status(w.bob, "GET", "/audit", nil); status != http.StatusForbidden {
			t.Fatalf("audit after unassign: %d", status)
		}
		w.assign(w.bobMembership, role["id"])
		if status := w.status(w.bob, "GET", "/audit", nil); status != http.StatusOK {
			t.Fatalf("audit after reassign: %d", status)
		}
		if deleted := w.admin.do("DELETE", w.base+"/roles/"+role["id"].(string), nil); deleted.status != http.StatusNoContent {
			t.Fatalf("delete role: %d %s", deleted.status, deleted.raw)
		}
		if status := w.status(w.bob, "GET", "/audit", nil); status != http.StatusForbidden {
			t.Fatalf("audit after delete: %d", status)
		}
		if w.member(w.bobMembership)["custom_role"] != nil {
			t.Fatal("the deleted role is still assigned")
		}
	})
}

func toStrings(value any) []string {
	var out []string
	for _, item := range value.([]any) {
		out = append(out, item.(string))
	}
	return out
}

func TestOnlyOwnersAndAdminsManageRoles(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		role := w.createRole("People", "members.manage")
		roleID := role["id"].(string)
		w.assign(w.aliceMembership, roleID)
		create := map[string]any{"name": "Mine", "permissions": []string{"audit.view"}}
		for _, c := range []client{w.bob, w.alice} {
			for _, call := range []struct {
				method, path string
				body         any
			}{
				{"POST", "/roles", create},
				{"PATCH", "/roles/" + roleID, map[string]any{"expected_version": 0, "permissions": []string{}}},
				{"DELETE", "/roles/" + roleID, nil},
				{"PUT", "/members/" + w.bobMembership + "/custom-role", map[string]any{"role_id": roleID, "expected_version": 0}},
			} {
				if status := w.status(c, call.method, call.path, call.body); status != http.StatusForbidden {
					t.Fatalf("%s %s: %d", call.method, call.path, status)
				}
			}
		}
		// Any member reads the list; an admin writes it.
		if status := w.status(w.bob, "GET", "/roles", nil); status != http.StatusOK {
			t.Fatalf("member reads roles: %d", status)
		}
		if status := w.status(w.admin, "POST", "/roles", create); status != http.StatusCreated {
			t.Fatalf("admin creates a role: %d", status)
		}
		items := w.owner.do("GET", w.base+"/audit?limit=100", nil).obj(t)["items"].([]any)
		if !hasEvent(items, "role.manage_denied", "failure") || !hasEvent(items, "role.created", "success") {
			t.Fatal("the role actions are not audited")
		}
	})
}

func TestARoleCannotCarryOwnerPowersOrABadName(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		for _, permission := range []string{"workspace.delete", "workspace.transfer", "billing.manage", "roles.manage"} {
			if status := w.status(w.owner, "POST", "/roles", map[string]any{"name": "Sneaky", "permissions": []string{permission}}); status != http.StatusUnprocessableEntity {
				t.Fatalf("%s: %d", permission, status)
			}
		}
		// An unknown permission name is not even valid JSON for the body.
		if status := w.status(w.owner, "POST", "/roles", map[string]any{"name": "Sneaky", "permissions": []string{"nope"}}); status != http.StatusBadRequest {
			t.Fatalf("unknown permission: %d", status)
		}
		for _, name := range []string{"", "   ", "Admin", "owner", strings.Repeat("x", 41)} {
			if status := w.status(w.owner, "POST", "/roles", map[string]any{"name": name, "permissions": []string{}}); status != http.StatusUnprocessableEntity {
				t.Fatalf("name %q: %d", name, status)
			}
		}
		support := w.createRole("Support")
		if status := w.status(w.owner, "POST", "/roles", map[string]any{"name": " support ", "permissions": []string{}}); status != http.StatusConflict {
			t.Fatalf("taken name: %d", status)
		}
		// A rename to its own name in another case is the same role, not a clash.
		path := "/roles/" + support["id"].(string)
		if status := w.status(w.owner, "PATCH", path, map[string]any{"expected_version": 0, "name": "SUPPORT"}); status != http.StatusOK {
			t.Fatalf("rename case: %d", status)
		}
		if status := w.status(w.owner, "PATCH", path, map[string]any{"expected_version": 0, "name": "Again"}); status != http.StatusConflict {
			t.Fatalf("stale rename: %d", status)
		}
	})
}

func TestAMemberManagerCannotMakeAdminsAndARoleEndsWithTheMemberRole(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		people := w.createRole("People", "members.manage")
		w.assign(w.aliceMembership, people["id"])
		bob := "/members/" + w.bobMembership

		// Alice manages members but cannot lift anyone to admin, or touch the admin.
		if status := w.status(w.alice, "PATCH", bob, map[string]any{"role": "admin", "expected_version": w.version(w.bobMembership)}); status != http.StatusForbidden {
			t.Fatalf("promote: %d", status)
		}
		if status := w.status(w.alice, "POST", "/invitations", map[string]any{"email": "x@example.com", "role": "admin", "delivery": "manual"}); status != http.StatusForbidden {
			t.Fatalf("invite admin: %d", status)
		}
		admin := w.memberOf(w.admin.userID)
		adminPath := "/members/" + admin["id"].(string)
		if status := w.status(w.alice, "PATCH", adminPath, map[string]any{"role": "member", "expected_version": admin["version"]}); status != http.StatusForbidden {
			t.Fatalf("demote admin: %d", status)
		}
		if status := w.status(w.alice, "DELETE", adminPath+"?expected_version=0", nil); status != http.StatusForbidden {
			t.Fatalf("remove admin: %d", status)
		}

		// Keeping the member role keeps the custom role.
		w.assign(w.bobMembership, people["id"])
		if status := w.status(w.owner, "PATCH", bob, map[string]any{"role": "member", "expected_version": w.version(w.bobMembership)}); status != http.StatusNoContent {
			t.Fatalf("keep member: %d", status)
		}
		if role, _ := w.member(w.bobMembership)["custom_role"].(map[string]any); role == nil || role["name"] != "People" {
			t.Fatalf("custom role kept: %v", role)
		}
		// Making them an admin ends it, and an admin holds none.
		if status := w.status(w.owner, "PATCH", bob, map[string]any{"role": "admin", "expected_version": w.version(w.bobMembership)}); status != http.StatusNoContent {
			t.Fatalf("promote: %d", status)
		}
		if w.member(w.bobMembership)["custom_role"] != nil {
			t.Fatal("an admin kept a custom role")
		}
		if status := w.status(w.owner, "PUT", bob+"/custom-role", map[string]any{"role_id": people["id"], "expected_version": w.version(w.bobMembership)}); status != http.StatusUnprocessableEntity {
			t.Fatalf("role for an admin: %d", status)
		}
		// A stale version is a conflict, and an unknown role is not found.
		alice := "/members/" + w.aliceMembership + "/custom-role"
		version := w.version(w.aliceMembership)
		if status := w.status(w.owner, "PUT", alice, map[string]any{"role_id": people["id"], "expected_version": version + 1}); status != http.StatusConflict {
			t.Fatalf("stale: %d", status)
		}
		if status := w.status(w.owner, "PUT", alice, map[string]any{"role_id": id.New().String(), "expected_version": version}); status != http.StatusNotFound {
			t.Fatalf("unknown role: %d", status)
		}
	})
}

func projectPermissions(record map[string]any) map[string]string {
	held := map[string]string{}
	for _, entry := range record["project_permissions"].([]any) {
		entry := entry.(map[string]any)
		held[entry["project_id"].(string)] = strings.Join(toStrings(entry["permissions"]), ",")
	}
	return held
}

// The project and task routes that enforce a project grant are other packages'; this checks what the workspace
// record tells the client.
func TestARoleGrantsAPermissionInOneProjectOnly(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		openA := w.project("OPA", false)
		secretA := w.project("SCA", true)
		created := w.owner.do("POST", w.base+"/roles", map[string]any{"name": "Project A lead", "permissions": []string{},
			"project_grants": []map[string]any{
				{"project_id": openA, "permissions": []string{"tasks.purge"}},
				{"project_id": secretA, "permissions": []string{"projects.view_private"}},
			}})
		if created.status != http.StatusCreated {
			t.Fatalf("create: %d %s", created.status, created.raw)
		}
		role := created.obj(t)
		if len(role["project_grants"].([]any)) != 2 {
			t.Fatalf("role: %v", role)
		}
		w.assign(w.bobMembership, role["id"])
		held := projectPermissions(w.record(w.bob))
		if len(held) != 2 || held[openA] != "tasks.purge" || held[secretA] != "projects.view_private" {
			t.Fatalf("bob holds %v", held)
		}
		if held := projectPermissions(w.record(w.alice)); len(held) != 0 {
			t.Fatalf("alice holds %v", held)
		}
		// A workspace-wide grant covers every project; an update replaces the project grants.
		updated := w.owner.do("PATCH", w.base+"/roles/"+role["id"].(string), map[string]any{
			"expected_version": role["version"], "permissions": []string{"tasks.purge"}, "project_grants": []any{}})
		if updated.status != http.StatusOK {
			t.Fatalf("update: %d %s", updated.status, updated.raw)
		}
		record := w.record(w.bob)
		if held := projectPermissions(record); len(held) != 0 || !slices.Contains(toStrings(record["permissions"]), "tasks.purge") {
			t.Fatalf("after update: %v", record)
		}
	})
}

func TestProjectGrantsAreChecked(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		open := w.project("OPN", false)
		grant := func(permission, project string) map[string]any {
			return map[string]any{"name": "Bad", "permissions": []string{}, "project_grants": []map[string]any{
				{"project_id": project, "permissions": []string{permission}}}}
		}
		// A workspace-only permission cannot be limited to a project, and the project must be the workspace's.
		if status := w.status(w.owner, "POST", "/roles", grant("audit.view", open)); status != http.StatusUnprocessableEntity {
			t.Fatalf("workspace-only: %d", status)
		}
		if status := w.status(w.owner, "POST", "/roles", grant("tasks.purge", id.New().String())); status != http.StatusUnprocessableEntity {
			t.Fatalf("unknown project: %d", status)
		}
		if status := w.status(w.owner, "POST", "/roles", grant("tasks.purge", open)); status != http.StatusCreated {
			t.Fatalf("valid: %d", status)
		}
	})
}

// A direct project grant (what a project's creator gets) shows on the Roles page and in the member's record, and
// only a roles manager revokes it.
func TestADirectProjectGrantIsListedAndRevokedByRolesManagers(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		mine := w.project("MNE", false)
		set := map[string]any{"project_id": mine, "user_id": w.bob.userID.String(), "permissions": []string{"projects.manage"}}
		if status := w.status(w.bob, "PUT", "/project-grants", set); status != http.StatusForbidden {
			t.Fatalf("member sets a grant: %d", status)
		}
		if status := w.status(w.owner, "PUT", "/project-grants", set); status != http.StatusNoContent {
			t.Fatalf("set grant: %d", status)
		}
		// Only an ordinary member holds a project permission.
		adminGrant := map[string]any{"project_id": mine, "user_id": w.admin.userID.String(), "permissions": []string{"projects.manage"}}
		if status := w.status(w.owner, "PUT", "/project-grants", adminGrant); status != http.StatusUnprocessableEntity {
			t.Fatalf("grant for an admin: %d", status)
		}
		if held := projectPermissions(w.record(w.bob)); held[mine] != "projects.manage" {
			t.Fatalf("bob holds %v", held)
		}
		if status := w.status(w.bob, "GET", "/project-grants", nil); status != http.StatusForbidden {
			t.Fatalf("member lists grants: %d", status)
		}
		grants := w.owner.do("GET", w.base+"/project-grants", nil).arr(t)
		var found map[string]any
		for _, grant := range grants {
			if grant := grant.(map[string]any); grant["project_id"] == mine {
				found = grant
			}
		}
		if found == nil || found["user_id"] != w.bob.userID.String() ||
			strings.Join(toStrings(found["permissions"]), ",") != "projects.manage" {
			t.Fatalf("grants: %v", grants)
		}
		revoke := "/project-grants/" + mine + "/" + w.bob.userID.String()
		if status := w.status(w.bob, "DELETE", revoke, nil); status != http.StatusForbidden {
			t.Fatalf("member revokes: %d", status)
		}
		if status := w.status(w.admin, "DELETE", revoke, nil); status != http.StatusNoContent {
			t.Fatalf("admin revokes: %d", status)
		}
		if status := w.status(w.admin, "DELETE", revoke, nil); status != http.StatusNotFound {
			t.Fatalf("revoke again: %d", status)
		}
		if held := projectPermissions(w.record(w.bob)); len(held) != 0 {
			t.Fatalf("bob still holds %v", held)
		}
	})
}
