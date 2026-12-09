package integrations_test

// The development demo GitHub, through the real routes.

import (
	"context"
	"net/http"
	"testing"

	"github.com/coollabsio/orbit/server/internal/github"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// demo is the fixture's workspace seeded with the demo, with the router's GitHub the demo server.
func demo(t *testing.T, test func(t *testing.T, f *fixture, member id.ID)) {
	each(t, func(t *testing.T, f *fixture) {
		member, _ := f.addMember("mia@example.com")
		f.seedDemo(member)
		base, err := github.StartDemoGithub()
		if err != nil {
			t.Fatal(err)
		}
		f.router, f.service = newRouter(f.db, &key, github.Local(base), origin, false)
		test(t, f, member)
	})
}

func (f *fixture) seedDemo(member id.ID) {
	f.t.Helper()
	if seeded, err := github.SeedDemo(context.Background(), f.db, key, f.workspace, f.project, f.user, member); err != nil || !seeded {
		f.t.Fatalf("seed: %v %v", seeded, err)
	}
}

func TestTheDemoIsConnectedAndListsPullRequests(t *testing.T) {
	demo(t, func(t *testing.T, f *fixture, member id.ID) {
		if f.status() != "connected" {
			t.Fatalf("me: %s", f.status())
		}
		pulls := "/api/v1/workspaces/" + f.ws() + "/projects/" + f.project.String() + "/github/pulls"
		if r := f.get(pulls); r.status != http.StatusOK || length(at(r.body, "items")) < 3 {
			t.Fatalf("list: %d %.300s", r.status, r.raw)
		}
		merged := f.get(pulls + "?filter=merged")
		for _, item := range at(merged.body, "items").([]any) {
			if at(item, "state") != "merged" {
				t.Fatalf("merged filter: %v", item)
			}
		}
	})
}

// A demo pull request reads, takes a pending comment, a review that submits it, and a merge.
func TestADemoPullRequestReadsAndTakesAReview(t *testing.T) {
	demo(t, func(t *testing.T, f *fixture, member id.ID) {
		pull := "/api/v1/workspaces/" + f.ws() + "/github/pulls/" + github.DemoRepository + "/482"
		detail := f.get(pull)
		if detail.status != http.StatusOK || len(str(at(detail.body, "title"))) <= 5 || at(detail.body, "viewer", "can_review") != true {
			t.Fatalf("detail: %d %.300s", detail.status, detail.raw)
		}
		files := f.get(pull + "/files")
		patched := false
		for _, file := range files.body.([]any) {
			_, ok := at(file, "patch").(string)
			patched = patched || ok
		}
		if files.status != http.StatusOK || !patched {
			t.Fatalf("files: %d %.300s", files.status, files.raw)
		}
		before := length(at(f.get(pull+"/threads").body, "threads"))
		comment := obj{"path": at(files.body, 0, "path"), "side": "RIGHT", "line": 3, "body": "Demo comment", "mode": "pending",
			"head_sha": at(detail.body, "head_sha")}
		if r := f.send("POST", pull+"/comments", f.cookie, comment); r.status != http.StatusOK {
			t.Fatalf("comment: %d %s", r.status, r.raw)
		}
		threads := f.get(pull + "/threads").body
		if length(at(threads, "threads")) != before+1 || at(threads, "pending_review", "comment_count") != 1.0 {
			t.Fatalf("threads: %v", threads)
		}
		if r := f.send("POST", pull+"/review", f.cookie, obj{"event": "APPROVE", "body": "Looks good"}); r.status != http.StatusNoContent {
			t.Fatalf("review: %d %s", r.status, r.raw)
		}
		if got := at(f.get(pull+"/threads").body, "pending_review"); got != nil {
			t.Fatalf("pending after submit: %v", got)
		}
		merge := obj{"method": "squash", "expected_head_sha": at(detail.body, "head_sha")}
		if r := f.send("POST", pull+"/merge", f.cookie, merge); r.status != http.StatusOK {
			t.Fatalf("merge: %d %s", r.status, r.raw)
		}
		if got := at(f.get(pull).body, "state"); got != "merged" {
			t.Fatalf("state %v", got)
		}
	})
}

// The seed links the project's first task without a GitHub link to pull request 482, as the label sync would.
func TestTheDemoLinksPullRequest482ToATaskLikeTheLabelSync(t *testing.T) {
	demo(t, func(t *testing.T, f *fixture, member id.ID) {
		var status string
		f.scalar(&status, "SELECT id FROM task_statuses WHERE project_id = $1 ORDER BY position LIMIT 1", f.project.String())
		statusID, _ := id.Parse(status)
		if _, err := f.tasks.CreateTask(context.Background(), f.workspace, f.user, tasks.CreateTask{ProjectID: f.project,
			StatusID: statusID, Title: "Review the webhook limit", Priority: "none"}, "test", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		f.seedDemo(member)
		detail := f.get("/api/v1/workspaces/" + f.ws() + "/github/pulls/" + github.DemoRepository + "/482")
		if detail.status != http.StatusOK || length(at(detail.body, "tasks")) != 1 ||
			at(detail.body, "tasks", 0, "title") != "Review the webhook limit" {
			t.Fatalf("detail: %d %.400s", detail.status, detail.raw)
		}
	})
}
