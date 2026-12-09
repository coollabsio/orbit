package integrations_test

// The GitHub and Discord tests: the App registration, the webhook's issue and pull request
// sync (labels, pause, restore, attribution), webhook secrets, settings access, and Discord events.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/github"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/realtime"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// hook sends a GitHub delivery without a delivery id and returns the response.
func (f *fixture) hook(event string, body any, signed bool) response {
	f.t.Helper()
	return serve(f.t, f.router, webhookRequest(event, "", body, signed))
}

func (f *fixture) hookStatus(event string, body any) int {
	f.t.Helper()
	return f.hook(event, body, true).status
}

// installApp stores app 77 without an OAuth client (as the registration tests do) and installs it as 1234 on
// acme/repo through the installation webhook.
func (f *fixture) installApp() {
	f.t.Helper()
	f.exec("INSERT INTO github_apps (workspace_id, app_id, slug, private_key_encrypted, webhook_secret_encrypted, created_at) "+
		"VALUES ($1, 77, 'orbit-test', $2, $3, $4)", f.ws(), encrypt(f.t, "private-key"), encrypt(f.t, "hook-secret"),
		timestamp.Now().Int64())
	install := obj{"action": "created", "installation": obj{"id": 1234, "app_id": 77, "account": obj{"login": "acme"}},
		"repositories": []any{obj{"full_name": "acme/repo"}}}
	if status := f.hookStatus("installation", install); status != http.StatusOK {
		f.t.Fatalf("install: %d", status)
	}
}

func (f *fixture) projectPath(project string) string {
	return "/api/v1/workspaces/" + f.ws() + "/projects/" + project + "/github"
}

// secondProject creates the Platform project through the task store.
func (f *fixture) secondProject() id.ID {
	f.t.Helper()
	project, err := f.tasks.CreateProject(context.Background(), f.workspace, f.user, "Platform", "PLAT", "#7c3aed", false,
		"create-project", timestamp.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	return project.ID
}

func link(label string) obj {
	return obj{"installation_id": 1234, "repository": "acme/repo", "label": label}
}

// Registration: the manifest, one pending registration per workspace, sign-in required, the installation, and
// project links that need an installed repository and a label unique on the repository.
func TestGithubAppRegistrationAndProjectLinks(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.router, f.service = newRouter(f.db, &key, github.Production(), origin, false)
		workspacePath := "/api/v1/workspaces/" + f.ws() + "/github"
		register := f.send("POST", workspacePath+"/manifest", f.cookie, obj{"organization": "acme"})
		manifest := at(register.body, "manifest")
		if register.status != http.StatusOK ||
			!strings.HasPrefix(str(at(register.body, "action")), "https://github.com/organizations/acme/settings/apps/new?state=") ||
			!jsonEqual(at(manifest, "default_events"), []string{"issues", "pull_request", "pull_request_review",
				"pull_request_review_comment", "pull_request_review_thread", "check_suite", "check_run", "status"}) ||
			at(manifest, "public") != false ||
			at(manifest, "hook_attributes", "url") != "https://orbit.test/api/v1/integrations/github/webhook" ||
			at(manifest, "setup_url") != "https://orbit.test/settings/github?workspace="+f.ws()+"&github=installed" {
			t.Fatalf("register: %d %s", register.status, register.raw)
		}
		retry := f.send("POST", workspacePath+"/manifest", f.cookie, obj{})
		if retry.status != http.StatusOK || at(retry.body, "action") == at(register.body, "action") {
			t.Fatalf("retry: %d %s", retry.status, retry.raw)
		}
		if n := f.count("SELECT COUNT(*) FROM github_app_registrations WHERE workspace_id = $1", f.ws()); n != 1 {
			t.Fatalf("%d pending registrations", n)
		}
		if r := f.send("POST", f.projectPath(f.project.String())+"/manifest", "", nil); r.status != http.StatusNotFound {
			t.Fatalf("old project manifest: %d", r.status)
		}
		for _, path := range []string{workspacePath, f.projectPath(f.project.String())} {
			if r := f.send("GET", path, "", nil); r.status != http.StatusUnauthorized {
				t.Fatalf("%s signed out: %d %s", path, r.status, r.raw)
			}
		}
		settings := f.get(workspacePath)
		if settings.status != http.StatusOK || at(settings.body, "app_slug") != nil ||
			!jsonEqual(at(settings.body, "repositories"), []any{}) || at(settings.body, "key_configured") != true {
			t.Fatalf("settings: %d %s", settings.status, settings.raw)
		}
		if status := f.hookStatus("ping", obj{"zen": "Ready"}); status != http.StatusOK {
			t.Fatalf("ping: %d", status)
		}
		f.installApp()
		var secret []byte
		f.scalar(&secret, "SELECT webhook_secret_encrypted FROM github_apps WHERE workspace_id = $1", f.ws())
		if strings.Contains(string(secret), "hook-secret") {
			t.Fatal("the webhook secret is stored in clear")
		}
		project := f.get(f.projectPath(f.project.String()))
		if project.status != http.StatusOK || at(project.body, "repositories", 0, "repository") != "acme/repo" ||
			at(project.body, "app_slug") != "orbit-test" || strings.Contains(project.raw, "private_key") {
			t.Fatalf("project settings: %d %s", project.status, project.raw)
		}
		if got := at(f.get(workspacePath).body, "repositories", 0, "repository"); got != "acme/repo" {
			t.Fatalf("workspace repositories: %v", got)
		}
		other := obj{"installation_id": 1234, "repository": "acme/other", "label": "Orbit"}
		if r := f.send("PUT", f.projectPath(f.project.String()), f.cookie, other); r.status != http.StatusUnprocessableEntity {
			t.Fatalf("not installed: %d %s", r.status, r.raw)
		}
		if r := f.send("PUT", f.projectPath(f.project.String()), f.cookie, link("Orbit")); r.status != http.StatusOK {
			t.Fatalf("link: %d %s", r.status, r.raw)
		}
		second := f.secondProject().String()
		if r := f.send("PUT", f.projectPath(second), f.cookie, link("Orbit")); r.status != http.StatusConflict {
			t.Fatalf("duplicate label: %d %s", r.status, r.raw)
		}
		if r := f.send("PUT", f.projectPath(second), f.cookie, link("Platform")); r.status != http.StatusOK {
			t.Fatalf("second link: %d %s", r.status, r.raw)
		}
		if n := f.count("SELECT COUNT(*) FROM audit_events WHERE workspace_id = $1 AND action = 'github.connection.updated'",
			f.ws()); n != 2 {
			t.Fatalf("%d connection events", n)
		}
	})
}

// linked is the registration end state: app 77 installed on acme/repo, the project on label Orbit and a second
// project (returned) on label Platform.
func linked(t *testing.T, test func(t *testing.T, f *fixture, second id.ID)) {
	each(t, func(t *testing.T, f *fixture) {
		f.installApp()
		if r := f.send("PUT", f.projectPath(f.project.String()), f.cookie, link("Orbit")); r.status != http.StatusOK {
			t.Fatalf("link: %d %s", r.status, r.raw)
		}
		second := f.secondProject()
		if r := f.send("PUT", f.projectPath(second.String()), f.cookie, link("Platform")); r.status != http.StatusOK {
			t.Fatalf("second link: %d %s", r.status, r.raw)
		}
		test(t, f, second)
	})
}

func issue(action string, number int, title, body, state string, labels ...string) obj {
	names := []any{}
	for _, label := range labels {
		names = append(names, obj{"name": label})
	}
	return obj{"action": action, "installation": obj{"id": 1234}, "repository": obj{"full_name": "acme/repo"},
		"issue": obj{"number": number, "title": title, "body": body, "state": state, "labels": names}}
}

func (f *fixture) linkOf(number int) (task string, paused int64) {
	f.t.Helper()
	if err := f.db.Pool().QueryRow("SELECT task_id, sync_paused FROM github_issue_links WHERE workspace_id = $1 "+
		"AND repository = 'acme/repo' AND issue_number = $2", f.ws(), number).Scan(&task, &paused); err != nil {
		f.t.Fatal(err)
	}
	return task, paused
}

func (f *fixture) taskText(task, column string) string {
	f.t.Helper()
	var value string
	f.scalar(&value, "SELECT "+column+" FROM tasks WHERE id = $1", task)
	return value
}

func (f *fixture) category(task string) string {
	f.t.Helper()
	var value string
	f.scalar(&value, "SELECT task_statuses.category FROM task_statuses JOIN tasks ON tasks.status_id = task_statuses.id "+
		"WHERE tasks.id = $1", task)
	return value
}

// audited is the actor and metadata of the newest audit row of action on resource.
func (f *fixture) audited(resource, action string) (*string, map[string]any) {
	f.t.Helper()
	var (
		actor    *string
		metadata string
	)
	f.scalar(&actor, "SELECT actor_id FROM audit_events WHERE resource_id = $1 AND action = $2 "+
		"ORDER BY occurred_at DESC, id DESC LIMIT 1", resource, action)
	f.scalar(&metadata, "SELECT metadata_json FROM audit_events WHERE resource_id = $1 AND action = $2 "+
		"ORDER BY occurred_at DESC, id DESC LIMIT 1", resource, action)
	var decoded map[string]any
	_ = json.Unmarshal([]byte(metadata), &decoded)
	return actor, decoded
}

func (f *fixture) deleteTask(task string) {
	f.t.Helper()
	taskID, _ := id.Parse(task)
	current, err := f.tasks.GetTask(context.Background(), f.workspace, taskID, f.user)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.tasks.DeleteTask(context.Background(), f.workspace, taskID, f.user, current.Version, "user-delete",
		timestamp.Now()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) sequence() int64 {
	return f.count("SELECT sequence FROM realtime_sequences WHERE workspace_id = $1", f.ws())
}

// An issue labeled for a project becomes a task by the GitHub service account. Removing the label pauses the sync
// (202, nothing changes but a live event); adding it back resumes and updates; a deleted task comes back.
func TestGithubIssueSyncPausesAndResumesWithTheLabel(t *testing.T) {
	linked(t, func(t *testing.T, f *fixture, second id.ID) {
		if status := f.hookStatus("issues", issue("labeled", 12, "GitHub task", "Issue body", "open", "Orbit")); status != http.StatusOK {
			t.Fatalf("labeled: %d", status)
		}
		task, _ := f.linkOf(12)
		var account string
		f.scalar(&account, "SELECT id FROM service_accounts WHERE workspace_id = $1 AND name = 'GitHub'", f.ws())
		taskID, _ := id.Parse(task)
		created, err := f.tasks.GetTask(context.Background(), f.workspace, taskID, f.user)
		if err != nil {
			t.Fatal(err)
		}
		if created.CreatorID != nil || created.CreatorServiceAccountID == nil || created.CreatorServiceAccountID.String() != account ||
			created.CreatorServiceAccountName == nil || *created.CreatorServiceAccountName != "GitHub" ||
			created.ProjectID != f.project {
			t.Fatalf("created: %+v", created)
		}
		if actor, metadata := f.audited(task, "task.created"); actor != nil || metadata["actor_service_account_id"] != account ||
			metadata["actor_service_account_name"] != "GitHub" {
			t.Fatalf("task.created: %v %v", actor, metadata)
		}
		var label string
		f.scalar(&label, "SELECT id FROM labels WHERE workspace_id = $1 AND name = 'GitHub'", f.ws())
		if actor, metadata := f.audited(label, "label.created"); actor != nil || metadata["actor_service_account_id"] != account {
			t.Fatalf("label.created: %v %v", actor, metadata)
		}

		// Records written before GitHub used a service account are repaired, and a person's own rows are kept.
		f.exec("UPDATE tasks SET creator_service_account_id = NULL WHERE id = $1", task)
		f.exec("UPDATE audit_events SET actor_id = $1, metadata_json = '{}' WHERE resource_type = 'task' AND resource_id = $2 "+
			"AND action = 'task.created'", f.user.String(), task)
		for _, row := range [][2]string{{"github.work_item.link.updated", "old-github-webhook"}, {"task.restored", "user-restore"}} {
			f.exec("INSERT INTO audit_events (id, workspace_id, actor_id, action, outcome, resource_type, resource_id, "+
				"request_id, metadata_json, occurred_at) VALUES ($1, $2, $3, $4, 'success', 'task', $5, $6, '{}', $7)",
				id.New().String(), f.ws(), f.user.String(), row[0], task, row[1], timestamp.Now().Int64())
		}
		for range 2 {
			if err := f.tasks.ReconcileGithubAttribution(context.Background(), timestamp.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if got := f.taskText(task, "creator_service_account_id"); got != account {
			t.Fatalf("repaired creator %s", got)
		}
		if actor, _ := f.audited(task, "task.created"); actor != nil {
			t.Fatalf("repaired actor %v", *actor)
		}
		if actor, _ := f.audited(task, "task.restored"); actor == nil || *actor != f.user.String() {
			t.Fatal("a person's restore lost its actor")
		}

		before := f.sequence()
		if status := f.hookStatus("issues", issue("unlabeled", 12, "Ignored while paused", "Changed body", "open")); status != http.StatusAccepted {
			t.Fatalf("unlabeled: %d", status)
		}
		if _, paused := f.linkOf(12); paused != 1 || f.taskText(task, "title") != "GitHub task" || f.sequence() != before+1 {
			t.Fatalf("paused %d, title %q, sequence %d→%d", paused, f.taskText(task, "title"), before, f.sequence())
		}
		event, err := realtime.Replay(context.Background(), f.db, f.workspace, &before)
		if err != nil || event.Kind != "workspace.changed" || event.Sequence != itoa64(before+1) {
			t.Fatalf("replay: %+v %v", event, err)
		}

		if status := f.hookStatus("issues", issue("labeled", 12, "Updated after relabeling", "Changed body", "open", "Orbit")); status != http.StatusOK {
			t.Fatalf("relabeled: %d", status)
		}
		if again, paused := f.linkOf(12); again != task || paused != 0 || f.taskText(task, "title") != "Updated after relabeling" ||
			f.taskText(task, "description") != "Changed body" ||
			f.taskText(task, "source_url") != "https://github.com/acme/repo/issues/12" ||
			f.taskText(task, "creator_service_account_id") != account {
			t.Fatalf("resumed: %s %d", again, paused)
		}
		for _, action := range []string{"task.created", "github.work_item.link.updated", "task.updated"} {
			if actor, metadata := f.audited(task, action); actor != nil || metadata["actor_service_account_id"] != account {
				t.Fatalf("%s: %v %v", action, actor, metadata)
			}
		}

		// Deleted while unlabeled: relabeling restores the task (closed: completed) instead of making a second one.
		f.deleteTask(task)
		if status := f.hookStatus("issues", issue("unlabeled", 12, "While deleted", "Current GitHub body", "closed")); status != http.StatusAccepted {
			t.Fatalf("unlabeled deleted: %d", status)
		}
		if _, paused := f.linkOf(12); paused != 1 {
			t.Fatal("not paused while deleted")
		}
		if status := f.hookStatus("issues", issue("labeled", 12, "Restored from GitHub", "Current GitHub body", "closed", "Orbit")); status != http.StatusOK {
			t.Fatalf("restore: %d", status)
		}
		var deletedAt *int64
		f.scalar(&deletedAt, "SELECT deleted_at FROM tasks WHERE id = $1", task)
		if again, paused := f.linkOf(12); again != task || paused != 0 || deletedAt != nil ||
			f.taskText(task, "title") != "Restored from GitHub" || f.category(task) != "completed" {
			t.Fatalf("restored: %s %d %v %s", again, paused, deletedAt, f.category(task))
		}
		if n := f.count("SELECT COUNT(*) FROM tasks WHERE source_url = 'https://github.com/acme/repo/issues/12'"); n != 1 {
			t.Fatalf("%d tasks for the issue", n)
		}
		if actor, metadata := f.audited(task, "task.restored"); actor != nil || metadata["actor_service_account_name"] != "GitHub" {
			t.Fatalf("restore actor: %v %v", actor, metadata)
		}
		if status := f.hookStatus("issues", issue("unlabeled", 12, "Restored from GitHub", "Current GitHub body", "closed")); status != http.StatusAccepted {
			t.Fatalf("unlabel after restore: %d", status)
		}
		if _, paused := f.linkOf(12); paused != 1 {
			t.Fatal("not paused after restore")
		}
		if status := f.hookStatus("issues", issue("labeled", 12, "Restored from GitHub", "Current GitHub body", "closed", "Orbit")); status != http.StatusOK {
			t.Fatalf("relabel after restore: %d", status)
		}
		if again, paused := f.linkOf(12); again != task || paused != 0 {
			t.Fatalf("resumed: %s %d", again, paused)
		}
	})
}

func itoa64(n int64) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}

// The label picks the project; a bad signature writes nothing; two project labels on one issue are refused.
func TestGithubLabelsRouteIssuesToProjects(t *testing.T) {
	linked(t, func(t *testing.T, f *fixture, second id.ID) {
		platform := issue("labeled", 13, "Platform task", "", "open", "Platform")
		if r := f.hook("issues", platform, false); r.status != http.StatusUnauthorized {
			t.Fatalf("bad signature: %d %s", r.status, r.raw)
		}
		if r := serve(t, f.router, webhookRequestWith("other-secret", "issues", "", platform, true)); r.status != http.StatusUnauthorized ||
			at(r.body, "code") != "invalid_github_signature" {
			t.Fatalf("signed with another secret: %d %s", r.status, r.raw)
		}
		if n := f.count("SELECT COUNT(*) FROM github_issue_links"); n != 0 {
			t.Fatal("a bad signature wrote a link")
		}
		if status := f.hookStatus("issues", platform); status != http.StatusOK {
			t.Fatalf("platform: %d", status)
		}
		task, _ := f.linkOf(13)
		if f.taskText(task, "project_id") != second.String() {
			t.Fatal("wrong project")
		}
		r := f.hook("issues", issue("labeled", 14, "Ambiguous", "", "open", "Orbit", "Platform"), true)
		if r.status != http.StatusConflict || at(r.body, "code") != "github_labels_ambiguous" {
			t.Fatalf("ambiguous: %d %s", r.status, r.raw)
		}
	})
}

func githubPullRequest(action string, number int, title string, state string, merged bool, labels ...string) obj {
	names := []any{}
	for _, label := range labels {
		names = append(names, obj{"name": label})
	}
	return obj{"action": action, "number": number, "installation": obj{"id": 1234}, "repository": obj{"full_name": "acme/repo"},
		"pull_request": obj{"number": number, "title": title, "body": "Pull request body", "state": state, "merged": merged,
			"labels": names}}
}

// A labeled pull request is a task too: it follows edits, pauses without its label, completes on merge, comes back
// after a delete, cancels on close without merge and reopens. Removing the repository from the installation drops
// its project links.
func TestGithubPullRequestSync(t *testing.T) {
	linked(t, func(t *testing.T, f *fixture, second id.ID) {
		if status := f.hookStatus("pull_request", githubPullRequest("labeled", 8, "Fix", "open", false, "Orbit")); status != http.StatusOK {
			t.Fatalf("labeled: %d", status)
		}
		var task, kind, state string
		if err := f.db.Pool().QueryRow("SELECT task_id, kind, pull_state FROM github_issue_links WHERE repository = 'acme/repo' "+
			"AND issue_number = 8").Scan(&task, &kind, &state); err != nil {
			t.Fatal(err)
		}
		var account string
		f.scalar(&account, "SELECT id FROM service_accounts WHERE workspace_id = $1 AND name = 'GitHub'", f.ws())
		if kind != "pull_request" || state != "open" || f.taskText(task, "creator_service_account_id") != account ||
			f.taskText(task, "title") != "Fix" || f.taskText(task, "description") != "Pull request body" ||
			f.taskText(task, "source_url") != "https://github.com/acme/repo/pull/8" || f.taskText(task, "project_id") != f.project.String() {
			t.Fatalf("pull task: %s %s", kind, state)
		}
		if actor, metadata := f.audited(task, "task.created"); actor != nil || metadata["actor_service_account_id"] != account {
			t.Fatalf("task.created: %v %v", actor, metadata)
		}
		if n := f.count("SELECT COUNT(*) FROM service_accounts WHERE workspace_id = $1 AND lower(name) = 'github'", f.ws()); n != 1 {
			t.Fatalf("%d GitHub accounts", n)
		}
		if status := f.hookStatus("pull_request", githubPullRequest("edited", 8, "Fix again", "open", false, "Orbit")); status != http.StatusOK ||
			f.taskText(task, "title") != "Fix again" {
			t.Fatalf("edited: %d %s", status, f.taskText(task, "title"))
		}
		if status := f.hookStatus("pull_request", githubPullRequest("unlabeled", 8, "Ignored", "open", false)); status != http.StatusAccepted {
			t.Fatalf("unlabeled: %d", status)
		}
		if _, paused := f.linkOf(8); paused != 1 {
			t.Fatal("not paused")
		}
		if status := f.hookStatus("pull_request", githubPullRequest("labeled", 8, "Resumed", "open", false, "Orbit")); status != http.StatusOK {
			t.Fatalf("relabeled: %d", status)
		}
		if again, paused := f.linkOf(8); again != task || paused != 0 {
			t.Fatalf("resumed: %s %d", again, paused)
		}
		if status := f.hookStatus("pull_request", githubPullRequest("closed", 8, "Resumed", "closed", true, "Orbit")); status != http.StatusOK ||
			f.category(task) != "completed" {
			t.Fatalf("merged: %d %s", status, f.category(task))
		}
		f.deleteTask(task)
		if status := f.hookStatus("pull_request", githubPullRequest("unlabeled", 8, "Ignored while deleted", "closed", true)); status != http.StatusAccepted {
			t.Fatalf("unlabeled deleted: %d", status)
		}
		if _, paused := f.linkOf(8); paused != 1 {
			t.Fatal("not paused while deleted")
		}
		if status := f.hookStatus("pull_request", githubPullRequest("labeled", 8, "Restored PR", "closed", true, "Orbit")); status != http.StatusOK {
			t.Fatalf("restore: %d", status)
		}
		var deletedAt *int64
		f.scalar(&deletedAt, "SELECT deleted_at FROM tasks WHERE id = $1", task)
		if again, paused := f.linkOf(8); again != task || paused != 0 || deletedAt != nil || f.category(task) != "completed" {
			t.Fatalf("restored: %s %d %v %s", again, paused, deletedAt, f.category(task))
		}
		if n := f.count("SELECT COUNT(*) FROM tasks WHERE source_url = 'https://github.com/acme/repo/pull/8'"); n != 1 {
			t.Fatalf("%d tasks for the pull request", n)
		}
		if status := f.hookStatus("pull_request", githubPullRequest("labeled", 8, "No project", "open", false)); status != http.StatusAccepted {
			t.Fatalf("no project: %d", status)
		}
		if n := f.count("SELECT COUNT(*) FROM github_issue_links WHERE repository = 'acme/repo' AND issue_number = 8"); n != 1 {
			t.Fatalf("%d links", n)
		}

		unmerged := githubPullRequest("labeled", 9, "Unmerged pull request", "open", false, "Orbit")
		if status := f.hookStatus("pull_request", unmerged); status != http.StatusOK {
			t.Fatalf("unmerged: %d", status)
		}
		unmergedTask, _ := f.linkOf(9)
		unmerged["action"], unmerged["pull_request"].(obj)["state"] = "closed", "closed"
		if status := f.hookStatus("pull_request", unmerged); status != http.StatusOK || f.category(unmergedTask) != "cancelled" {
			t.Fatalf("closed: %d %s", status, f.category(unmergedTask))
		}
		unmerged["action"], unmerged["pull_request"].(obj)["state"] = "reopened", "open"
		if status := f.hookStatus("pull_request", unmerged); status != http.StatusOK || f.category(unmergedTask) != "unstarted" {
			t.Fatalf("reopened: %d %s", status, f.category(unmergedTask))
		}

		removed := obj{"action": "removed", "installation": obj{"id": 1234, "account": obj{"login": "acme"}},
			"repositories_added": []any{}, "repositories_removed": []any{obj{"full_name": "acme/repo"}}}
		if status := f.hookStatus("installation_repositories", removed); status != http.StatusOK {
			t.Fatalf("removed: %d", status)
		}
		if n := f.count("SELECT COUNT(*) FROM github_project_connections WHERE workspace_id = $1", f.ws()); n != 0 {
			t.Fatalf("%d links left", n)
		}
		if n := f.count("SELECT COUNT(*) FROM audit_events WHERE workspace_id = $1 AND action = 'github.installation.updated'", f.ws()); n < 2 {
			t.Fatalf("%d installation events", n)
		}
	})
}

// Development registers the App for the browser's HTTPS origin, and refuses a plain HTTP one.
func TestDevelopmentGithubRegistrationUsesTheBrowserHTTPSOrigin(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		router, _ := newRouter(f.db, &key, github.Production(), "http://127.0.0.1:18888", true)
		request := func(requestOrigin string) response {
			r := httpRequest("POST", "/api/v1/workspaces/"+f.ws()+"/github/manifest", "{}")
			r.Header.Set("Cookie", f.cookie)
			r.Header.Set("Origin", requestOrigin)
			return serve(t, router, r)
		}
		if r := request("http://127.0.0.1:18888"); r.status != http.StatusUnprocessableEntity {
			t.Fatalf("http: %d %s", r.status, r.raw)
		}
		r := request("https://orbit-tunnel.example")
		manifest := at(r.body, "manifest")
		if r.status != http.StatusOK || at(manifest, "url") != "https://orbit-tunnel.example" ||
			at(manifest, "hook_attributes", "url") != "https://orbit-tunnel.example/api/v1/integrations/github/webhook" ||
			at(manifest, "redirect_url") != "https://orbit-tunnel.example/api/v1/integrations/github/manifest/callback" {
			t.Fatalf("https: %d %s", r.status, r.raw)
		}
		var saved string
		f.scalar(&saved, "SELECT public_origin FROM github_app_registrations WHERE workspace_id = $1", f.ws())
		if saved != "https://orbit-tunnel.example" {
			t.Fatalf("saved %s", saved)
		}
	})
}

// A member reads the settings (can_manage false) but cannot register an App.
func TestMembersReadGithubSettingsButCannotChangeThem(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		_, cookie := f.addMember("member@example.com")
		path := "/api/v1/workspaces/" + f.ws() + "/github"
		if r := f.send("GET", path, cookie, nil); r.status != http.StatusOK || at(r.body, "can_manage") != false {
			t.Fatalf("settings: %d %s", r.status, r.raw)
		}
		if r := f.send("POST", path+"/manifest", cookie, obj{}); r.status != http.StatusForbidden || at(r.body, "code") != "github_manager_required" {
			t.Fatalf("register: %d %s", r.status, r.raw)
		}
	})
}

func (f *fixture) liveTasks() int64 {
	return f.count("SELECT CAST(COUNT(*) AS BIGINT) FROM tasks WHERE workspace_id = $1 AND deleted_at IS NULL", f.ws())
}

func openedIssue(number int) obj {
	body := issue("opened", number, "GitHub task", "", "open", "Orbit")
	body["installation"] = obj{"id": 1234, "app_id": 77}
	return body
}

// seedWebhookApp makes the GitHub App fixture: app 77 installed as 1234, the project on acme/repo/Orbit.
func (f *fixture) seedWebhookApp() {
	f.exec("INSERT INTO github_apps (workspace_id, app_id, slug, private_key_encrypted, webhook_secret_encrypted, created_at) "+
		"VALUES ($1, 77, 'orbit-test', $2, $3, 0)", f.ws(), encrypt(f.t, "private-key"), encrypt(f.t, "hook-secret"))
	f.exec("INSERT INTO github_installations (installation_id, workspace_id, account_login) VALUES (1234, $1, 'acme')", f.ws())
	f.exec("INSERT INTO github_project_connections (project_id, workspace_id, installation_id, repository, label) "+
		"VALUES ($1, $2, 1234, 'acme/repo', 'Orbit')", f.project.String(), f.ws())
}

// A closed issue goes to Done even when another completed status sorts first, on update and on first sight.
func TestGithubClosedIssuesPreferTheDoneStatus(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedWebhookApp()
		f.exec("INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, position, "+
			"version, created_at, updated_at) VALUES ($1, $2, $3, 'Waiting for Merge', '', '#8b8f98', 'completed', -1, 0, 0, 0)",
			id.New().String(), f.ws(), f.project.String())
		statusOf := func(number int) string {
			var name string
			f.scalar(&name, "SELECT task_statuses.name FROM github_issue_links JOIN tasks ON tasks.id = github_issue_links.task_id "+
				"JOIN task_statuses ON task_statuses.id = tasks.status_id WHERE github_issue_links.issue_number = $1", number)
			return name
		}
		if status := f.hookStatus("issues", openedIssue(5)); status != http.StatusOK {
			t.Fatalf("opened: %d", status)
		}
		closed := openedIssue(5)
		closed["action"], closed["issue"].(obj)["state"] = "closed", "closed"
		if status := f.hookStatus("issues", closed); status != http.StatusOK || statusOf(5) != "Done" {
			t.Fatalf("closed: %d %s", status, statusOf(5))
		}
		closed["issue"].(obj)["number"] = 6
		if status := f.hookStatus("issues", closed); status != http.StatusOK || statusOf(6) != "Done" {
			t.Fatalf("closed on first sight: %d %s", status, statusOf(6))
		}
	})
}

// A secret the app key cannot open is skipped for other Apps, refused (503, redeliverable) for its own App, and a
// delivery naming no App is refused before any secret is tried.
func TestGithubWebhooksSkipSecretsThatCannotBeDecrypted(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		other := testdb.Workspace(t, f.db, f.user, "Other")
		f.exec("INSERT INTO github_apps (workspace_id, app_id, slug, private_key_encrypted, webhook_secret_encrypted, created_at) "+
			"VALUES ($1, 78, 'other', $2, $2, 0)", other.String(), []byte("not encrypted with the app key"))
		f.seedWebhookApp()
		before := f.liveTasks()
		for _, number := range []int{1, 2} {
			if status := f.hookStatus("issues", openedIssue(number)); status != http.StatusOK {
				t.Fatalf("issue %d: %d", number, status)
			}
		}
		if f.liveTasks() != before+2 {
			t.Fatalf("tasks %d → %d", before, f.liveTasks())
		}
		forOther := webhookRequest("issues", "", openedIssue(3), true)
		forOther.Header.Set("X-GitHub-Hook-Installation-Target-ID", "78")
		if r := serve(t, f.router, forOther); r.status != http.StatusServiceUnavailable || at(r.body, "code") != "app_key_invalid" {
			t.Fatalf("other app: %d %s", r.status, r.raw)
		}
		unnamed := webhookRequest("issues", "", openedIssue(4), true)
		unnamed.Header.Del("X-GitHub-Hook-Installation-Target-ID")
		if r := serve(t, f.router, unnamed); r.status != http.StatusUnauthorized || at(r.body, "code") != "invalid_github_signature" {
			t.Fatalf("unnamed: %d %s", r.status, r.raw)
		}
		if f.liveTasks() != before+2 {
			t.Fatalf("tasks %d → %d", before, f.liveTasks())
		}
	})
}

func (f *fixture) issueToken(name string, projects []id.ID, scopes []apitokens.Scope, serviceAccount bool,
	expiresAt *timestamp.Millis) apitokens.Issued {
	f.t.Helper()
	issued, err := f.tokens.Create(context.Background(), f.workspace, f.user, name, apitokens.Projects{Only: projects}, scopes,
		serviceAccount, expiresAt, "create-token", timestamp.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	return issued
}

func httpRequest(method, path, body string) *http.Request {
	request, _ := http.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	return request
}

// discord posts a Discord event with token ("" sends none).
func (f *fixture) discord(token string, body any) response {
	f.t.Helper()
	raw, _ := json.Marshal(body)
	request := httpRequest("POST", "/api/public/v1/integrations/discord/events", string(raw))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	return serve(f.t, f.router, request)
}

func validBody(eventID string) obj {
	return obj{"event_id": eventID, "message": "Discord message", "message_url": "https://discord.com/channels/1/2/3"}
}

// A Discord event makes one task by the token's service account, even after its creator is suspended; a retry
// returns it; a changed retry conflicts; after a delete the event makes a new task.
func TestDiscordEventsCreateOneLabeledTaskAndRetriesAreIdempotent(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		scopes := []apitokens.Scope{apitokens.TasksRead, apitokens.TasksWrite}
		issued := f.issueToken("Discord", []id.ID{f.project}, scopes, true, nil)
		rotated := f.issueToken("discord", []id.ID{f.project}, scopes, true, nil)
		if issued.ServiceAccountID == nil || rotated.ServiceAccountID == nil || *issued.ServiceAccountID != *rotated.ServiceAccountID {
			t.Fatalf("service accounts: %v %v", issued.ServiceAccountID, rotated.ServiceAccountID)
		}
		account := issued.ServiceAccountID.String()
		f.exec("UPDATE users SET suspended_at = $1 WHERE id = $2", timestamp.Now().Int64(), f.user.String())
		body := obj{"event_id": "discord-message-123",
			"message":     "A very long Discord message title that needs truncation\nMore details from Discord.",
			"message_url": "https://discord.com/channels/1/2/3"}
		created := f.discord(issued.Token, body)
		task := at(created.body, "task")
		if created.status != http.StatusCreated || at(created.body, "duplicate") != false ||
			at(task, "creator_service_account_id") != account || at(task, "creator_service_account_name") != "Discord" ||
			at(task, "creator_id") != nil || at(task, "title") != "A very long Discord message title tha..." ||
			at(task, "project_id") != f.project.String() ||
			at(task, "description") != "A very long Discord message title that needs truncation\nMore details from Discord." ||
			at(task, "source_url") != "https://discord.com/channels/1/2/3" {
			t.Fatalf("created: %d %s", created.status, created.raw)
		}
		taskID := str(at(task, "id"))
		repeated := f.discord(issued.Token, body)
		if repeated.status != http.StatusOK || at(repeated.body, "duplicate") != true || at(repeated.body, "task", "id") != taskID {
			t.Fatalf("repeated: %d %s", repeated.status, repeated.raw)
		}
		if f.count("SELECT COUNT(*) FROM tasks WHERE id = $1", taskID) != 1 ||
			f.count("SELECT COUNT(*) FROM integration_events WHERE external_event_id = 'discord-message-123'") != 1 ||
			f.count("SELECT COUNT(*) FROM labels WHERE workspace_id = $1 AND lower(name) = 'discord'", f.ws()) != 1 {
			t.Fatal("a retry wrote again")
		}
		changed := f.discord(issued.Token, obj{"event_id": "discord-message-123", "message": "Changed",
			"message_url": "https://discord.com/channels/1/2/3"})
		if changed.status != http.StatusConflict || at(changed.body, "code") != "integration_event_conflict" {
			t.Fatalf("changed: %d %s", changed.status, changed.raw)
		}
		f.exec("UPDATE tasks SET deleted_at = $1, version = version + 1 WHERE id = $2", timestamp.Now().Int64(), taskID)
		recreated := f.discord(issued.Token, body)
		replacement := str(at(recreated.body, "task", "id"))
		if recreated.status != http.StatusCreated || at(recreated.body, "duplicate") != false || replacement == taskID ||
			at(recreated.body, "task", "creator_service_account_id") != account || at(recreated.body, "task", "creator_id") != nil {
			t.Fatalf("recreated: %d %s", recreated.status, recreated.raw)
		}
		var mapped string
		f.scalar(&mapped, "SELECT task_id FROM integration_events WHERE workspace_id = $1 AND provider = 'discord' "+
			"AND external_event_id = 'discord-message-123'", f.ws())
		if mapped != replacement {
			t.Fatalf("mapped %s, want %s", mapped, replacement)
		}
		if actor, metadata := f.audited(replacement, "task.created"); actor != nil || metadata["actor_service_account_id"] != account ||
			metadata["actor_service_account_name"] != "Discord" {
			t.Fatalf("task.created: %v %v", actor, metadata)
		}
		var label string
		f.scalar(&label, "SELECT id FROM labels WHERE workspace_id = $1 AND lower(name) = 'discord'", f.ws())
		if actor, metadata := f.audited(label, "label.created"); actor != nil || metadata["actor_service_account_name"] != "Discord" {
			t.Fatalf("label.created: %v %v", actor, metadata)
		}
	})
}

// The token is checked before the body: missing 401, expired or revoked 401, read-only 403; then the URL must be
// Discord's.
func TestDiscordEventsRequireAnActiveWriteTokenAndValidURL(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		project := []id.ID{f.project}
		write := []apitokens.Scope{apitokens.TasksWrite}
		now := timestamp.Now()
		expired := f.issueToken("Expired", project, write, false, &now)
		readOnly := f.issueToken("Read", project, []apitokens.Scope{apitokens.TasksRead}, false, nil)
		revoked := f.issueToken("Revoked", project, write, false, nil)
		if err := f.tokens.Revoke(context.Background(), f.workspace, revoked.ID, f.user, "revoke-token", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			token  string
			body   any
			status int
			code   string
		}{
			{"", validBody("missing"), http.StatusUnauthorized, "api_token_required"},
			{expired.Token, validBody("expired"), http.StatusUnauthorized, "invalid_api_token"},
			{readOnly.Token, validBody("read"), http.StatusForbidden, "api_token_scope_forbidden"},
			{"", obj{}, http.StatusUnauthorized, "api_token_required"},
			{readOnly.Token, obj{}, http.StatusForbidden, "api_token_scope_forbidden"},
			{revoked.Token, validBody("revoked"), http.StatusUnauthorized, "invalid_api_token"},
		}
		for _, c := range cases {
			if r := f.discord(c.token, c.body); r.status != c.status || at(r.body, "code") != c.code {
				t.Fatalf("%v: %d %s", c.body, r.status, r.raw)
			}
		}
		writer := f.issueToken("Write", project, write, false, nil)
		r := f.discord(writer.Token, obj{"event_id": "bad-url", "message": "Message", "message_url": "https://example.com/message"})
		if r.status != http.StatusUnprocessableEntity || at(r.body, "code") != "validation_failed" {
			t.Fatalf("bad url: %d %s", r.status, r.raw)
		}
	})
}

// A token for several projects must name one of them.
func TestDiscordEventsSelectOneProjectAllowedByAMultiProjectToken(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		second := f.secondProject()
		issued := f.issueToken("Multi-project", []id.ID{f.project, second}, []apitokens.Scope{apitokens.TasksWrite}, false, nil)
		selected := validBody("selected-project")
		selected["project_id"] = second.String()
		if r := f.discord(issued.Token, selected); r.status != http.StatusCreated || at(r.body, "task", "project_id") != second.String() {
			t.Fatalf("selected: %d %s", r.status, r.raw)
		}
		forbidden := validBody("forbidden-project")
		forbidden["project_id"] = id.New().String()
		for _, body := range []obj{validBody("missing-project"), forbidden} {
			r := f.discord(issued.Token, body)
			if r.status != http.StatusUnprocessableEntity || at(r.body, "detail") != "Select a project that the API token can write to." {
				t.Fatalf("%v: %d %s", body, r.status, r.raw)
			}
		}
	})
}

// A token named like the GitHub integration's account shares it; revoking it keeps the account enabled, and a sync
// enables an account disabled earlier instead of failing on its unique name.
func TestRevokingATokenOfTheGithubAccountKeepsTheAccountEnabled(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		item := func(number int64) tasks.GithubWorkItem {
			return tasks.GithubWorkItem{Repository: "acme/repo", Number: number, ProjectID: f.project, Title: "GitHub task",
				Kind: "issue", State: "open"}
		}
		sync := func(number int64) *id.ID {
			taskID, err := f.tasks.SyncGithubWorkItem(context.Background(), f.workspace, f.user, item(number), "sync",
				timestamp.Now())
			if err != nil {
				t.Fatal(err)
			}
			task, err := f.tasks.GetTask(context.Background(), f.workspace, taskID, f.user)
			if err != nil {
				t.Fatal(err)
			}
			return task.CreatorServiceAccountID
		}
		account := sync(1)
		if account == nil {
			t.Fatal("no service account")
		}
		state := func() (string, *int64) {
			var (
				name     string
				disabled *int64
			)
			if err := f.db.Pool().QueryRow("SELECT name, disabled_at FROM service_accounts WHERE id = $1",
				account.String()).Scan(&name, &disabled); err != nil {
				t.Fatal(err)
			}
			return name, disabled
		}
		token := f.issueToken("github", []id.ID{f.project}, []apitokens.Scope{apitokens.TasksRead, apitokens.TasksWrite}, true, nil)
		if token.ServiceAccountID == nil || *token.ServiceAccountID != *account {
			t.Fatalf("token account %v, want %v", token.ServiceAccountID, account)
		}
		if err := f.tokens.Revoke(context.Background(), f.workspace, token.ID, f.user, "revoke", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if name, disabled := state(); name != "GitHub" || disabled != nil {
			t.Fatalf("after revoke: %s %v", name, disabled)
		}
		f.exec("UPDATE service_accounts SET disabled_at = $1 WHERE id = $2", timestamp.Now().Int64(), account.String())
		if second := sync(2); second == nil || *second != *account {
			t.Fatalf("second sync account %v", second)
		}
		if name, disabled := state(); name != "GitHub" || disabled != nil {
			t.Fatalf("after sync: %s %v", name, disabled)
		}
	})
}
