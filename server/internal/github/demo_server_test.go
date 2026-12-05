package github

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestDemoPatchHasHunksWithThreeLinesOfContext(t *testing.T) {
	file := demoChanged("x", " a\n b\n c\n d\n-e\n+E\n f\n g\n h\n i\n j\n k\n l\n m\n+n")
	want := "@@ -2,7 +2,7 @@\n b\n c\n d\n-e\n+E\n f\n g\n h\n@@ -11,3 +11,4 @@\n k\n l\n m\n+n"
	if *file.patch != want {
		t.Fatalf("patch = %q, want %q", *file.patch, want)
	}
}

func TestDemoAddedFileStartsAtZero(t *testing.T) {
	file := demoChanged("x", "+x\n+y")
	if *file.patch != "@@ -0,0 +1,2 @@\n+x\n+y" || file.status != "added" {
		t.Fatalf("patch = %q, status = %q", *file.patch, file.status)
	}
}

// A comment in a pending review is visible to its author only, until the review is submitted.
func TestDemoPendingThreadShowsAfterSubmit(t *testing.T) {
	base, err := StartDemoGithub()
	if err != nil {
		t.Fatal(err)
	}
	graphql := func(token, query string, vars map[string]any) string {
		body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
		request, _ := http.NewRequest("POST", base.String()+"github/api/graphql", strings.NewReader(string(body)))
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		answer, _ := io.ReadAll(response.Body)
		return string(answer)
	}
	threads := func(token string) string {
		return graphql(token, "query PullThreads($owner: String!)", map[string]any{"owner": "acme", "repo": "orbit", "number": 482})
	}
	added := graphql("demo-dev", "mutation AddReview($pullId: ID!)", map[string]any{"pullId": "PR_demo_482"})
	if added != `{"data":{"addPullRequestReview":{"pullRequestReview":{"id":"PRR_demo_10001"}}}}` {
		t.Fatalf("AddReview = %s", added)
	}
	graphql("demo-dev", "mutation AddThread(", map[string]any{"reviewId": "PRR_demo_10001", "path": "bun.lock", "line": 3, "body": "draft note"})
	if mine := threads("demo-dev"); !strings.Contains(mine, `"body":"draft note"`) || !strings.Contains(mine, `"state":"PENDING"`) {
		t.Fatalf("author does not see the pending comment: %s", mine)
	}
	if theirs := threads("demo-mia"); strings.Contains(theirs, "draft note") {
		t.Fatalf("another member sees a pending comment: %s", theirs)
	}
	graphql("demo-dev", "mutation SubmitReview(", map[string]any{"reviewId": "PRR_demo_10001", "event": "APPROVE"})
	if theirs := threads("demo-mia"); !strings.Contains(theirs, `"body":"draft note"`) || strings.Contains(theirs, "PENDING") {
		t.Fatalf("submitted comment missing for another member: %s", theirs)
	}
}
