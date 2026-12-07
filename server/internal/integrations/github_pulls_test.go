package integrations_test

// Reading and writing pull requests with the member's own GitHub token.

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func (f *fixture) pull(rest string) string {
	return "/api/v1/workspaces/" + f.ws() + "/github/pulls/acme/repo/12" + rest
}

// connected is the app, the acme/repo link and the owner connected as GitHub user octo (token ghu_user). Every
// comment and thread the tests name belongs to acme/repo#12.
func connected(t *testing.T, test func(t *testing.T, f *fixture)) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		f.connect(f.user, githubUser{1, "octo"}, "ghu_user", nil, nil)
		f.github.graphqlData("query NodePull", obj{"node": obj{"pullRequest": obj{"number": 12,
			"repository": obj{"nameWithOwner": "acme/repo"}}}})
		test(t, f)
	})
}

func pullDetail(mergeState string) any {
	return obj{
		"viewer": obj{"login": "octo"},
		"repository": obj{
			"mergeCommitAllowed": true, "squashMergeAllowed": true, "rebaseMergeAllowed": false,
			"viewerDefaultMergeMethod": "SQUASH", "viewerPermission": "WRITE",
			"pullRequest": obj{
				"id": "PR_1", "number": 12, "title": "Fix it", "body": "Body", "state": "OPEN", "isDraft": false,
				"merged": false, "locked": false, "url": "https://github.com/acme/repo/pull/12",
				"additions": 3, "deletions": 1, "changedFiles": 2, "baseRefName": "main", "headRefName": "fix",
				"baseRefOid": "b0", "headRefOid": "h1", "mergeable": "MERGEABLE", "mergeStateStatus": mergeState,
				"author": obj{"login": "hubot", "avatarUrl": "https://avatars.test/hubot"},
				"commits": obj{"nodes": []any{obj{"commit": obj{"statusCheckRollup": obj{"state": "SUCCESS", "contexts": obj{"nodes": []any{
					obj{"__typename": "CheckRun", "name": "ci", "conclusion": "SUCCESS", "status": "COMPLETED", "detailsUrl": "https://ci.test/1"},
					obj{"__typename": "StatusContext", "context": "lint", "state": "PENDING", "targetUrl": nil},
				}}}}}}},
			},
		},
	}
}

// The detail is read with the member's token, through GitHub's merge-info preview, and mapped to Orbit's shape.
func TestPullDetailUsesUserToken(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullDetail", pullDetail("CLEAN"))
		r := f.get(f.pull(""))
		b := r.body
		if r.status != http.StatusOK || at(b, "title") != "Fix it" || at(b, "state") != "open" || at(b, "head_sha") != "h1" ||
			at(b, "repository") != "acme/repo" || !jsonEqual(at(b, "merge", "methods"), []string{"merge", "squash"}) ||
			at(b, "merge", "default_method") != "squash" || at(b, "merge", "blocked_reason") != nil ||
			at(b, "viewer", "can_merge") != true || at(b, "viewer", "is_author") != false ||
			at(b, "checks", "state") != "pending" || at(b, "checks", "runs", 0, "name") != "ci" ||
			at(b, "checks", "runs", 1, "state") != "pending" {
			t.Fatalf("detail: %d %s", r.status, r.raw)
		}
		for _, request := range f.github.requests() {
			if request.auth != "Bearer ghu_user" {
				t.Fatalf("sent %q", request.auth)
			}
		}
		f.github.with(func(s *fakeState) {
			for _, accept := range s.graphqlAccept {
				if !strings.Contains(accept, "application/vnd.github.merge-info-preview+json") {
					t.Fatalf("accept %q", accept)
				}
			}
		})
		f.github.with(func(s *fakeState) { s.graphql = nil })
		f.github.graphqlData("query PullDetail", pullDetail("DIRTY"))
		if got := at(f.get(f.pull("")).body, "merge", "blocked_reason"); got != "This branch has conflicts." {
			t.Fatalf("dirty: %v", got)
		}
	})
}

// A repository no project links, a bad name, or a project the member cannot see is 404 without asking GitHub.
func TestPullAccessIs404(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		for _, path := range []string{"acme/other/12", "acme/repo/0", "acme/re%2Fpo/1", "acme/..%2F..%2Fuser/1"} {
			if r := f.get("/api/v1/workspaces/" + f.ws() + "/github/pulls/" + path); r.status != http.StatusNotFound {
				t.Fatalf("%s: %d %s", path, r.status, r.raw)
			}
		}
		if n := len(f.github.requests()); n != 0 {
			t.Fatalf("%d GitHub requests", n)
		}
		member, cookie := f.addMember("member@example.com")
		f.connect(member, githubUser{2, "member"}, "ghu_member", nil, nil)
		f.github.graphqlData("query PullDetail", pullDetail("CLEAN"))
		if r := f.send("GET", f.pull(""), cookie, nil); r.status != http.StatusOK {
			t.Fatalf("member: %d %s", r.status, r.raw)
		}
		f.exec("UPDATE projects SET private = 1 WHERE id = $1", f.project.String())
		if r := f.send("GET", f.pull(""), cookie, nil); r.status != http.StatusNotFound {
			t.Fatalf("private: %d %s", r.status, r.raw)
		}
	})
}

// GitHub's answers map to Orbit's problems: 404 pull_not_found, 401 github_reconnect (and the connection breaks),
// no connection github_not_connected.
func TestGithubErrorsMapToProblems(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		if r := f.get(f.pull("")); r.status != http.StatusNotFound || at(r.body, "code") != "pull_not_found" {
			t.Fatalf("404: %d %s", r.status, r.raw)
		}
		f.github.with(func(s *fakeState) { clear(s.tokens) })
		if r := f.get(f.pull("")); r.status != http.StatusConflict || at(r.body, "code") != "github_reconnect" {
			t.Fatalf("401: %d %s", r.status, r.raw)
		}
		if f.status() != "broken" {
			t.Fatal(f.status())
		}
		f.exec("DELETE FROM github_user_connections")
		if r := f.get(f.pull("")); r.status != http.StatusConflict || at(r.body, "code") != "github_not_connected" {
			t.Fatalf("not connected: %d %s", r.status, r.raw)
		}
	})
}

func searchQ(request string) string {
	parsed, err := url.Parse("https://x/" + request)
	if err != nil {
		return ""
	}
	return parsed.Query().Get("q")
}

func file(index int, patch bool) any {
	value := obj{"filename": "src/file" + strconv.Itoa(index) + ".rs", "status": "modified", "additions": 1, "deletions": 0}
	if patch {
		value["patch"] = "@@ -1 +1,2 @@\n a\n+b"
	}
	return value
}

// Files come from every page, keep a missing patch as null, and carry the viewed state from GraphQL.
func TestFilesPaginateAndKeepMissingPatch(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		page := make([]any, 100)
		for i := range page {
			page[i] = file(i, true)
		}
		f.github.respond("GET", "repos/acme/repo/pulls/12/files?per_page=100&page=1", 200, page)
		f.github.respond("GET", "repos/acme/repo/pulls/12/files?per_page=100&page=2", 200, []any{
			obj{"filename": "big.lock", "previous_filename": "old.lock", "status": "renamed", "additions": 9000, "deletions": 0},
		})
		f.github.graphqlData("query PullFiles", obj{"repository": obj{"pullRequest": obj{"files": obj{
			"nodes":    []any{obj{"path": "src/file3.rs", "viewerViewedState": "VIEWED"}},
			"pageInfo": obj{"hasNextPage": false, "endCursor": nil},
		}}}})
		r := f.get(f.pull("/files"))
		b := r.body
		if r.status != http.StatusOK || length(b) != 101 || at(b, 3, "viewed") != true || at(b, 4, "viewed") != false ||
			at(b, 100, "path") != "big.lock" || at(b, 100, "previous_path") != "old.lock" || at(b, 100, "patch") != nil ||
			at(b, 0, "patch") != "@@ -1 +1,2 @@\n a\n+b" {
			t.Fatalf("files: %d %.400s", r.status, r.raw)
		}
	})
}

func searchItem(number int, repository string) any {
	return obj{"number": number, "title": "PR " + strconv.Itoa(number), "state": "open", "draft": false, "comments": 0,
		"updated_at": "2026-11-10T10:00:00Z", "user": obj{"login": "hubot", "avatar_url": ""},
		"repository_url": "https://api.github.com/repos/" + repository, "pull_request": obj{"merged_at": nil}}
}

func (f *fixture) addProject(name, key, label string, deleted bool) string {
	project := id.New().String()
	var deletedAt any
	if deleted {
		deletedAt = 1
	}
	f.exec("INSERT INTO projects (id, workspace_id, name, project_key, color, created_at, updated_at, deleted_at) "+
		"VALUES ($1, $2, $3, $4, '#ff0000', 0, 0, $5)", project, f.ws(), name, key, deletedAt)
	f.exec("INSERT INTO github_project_connections (project_id, workspace_id, installation_id, repository, label) "+
		"VALUES ($1, $2, 1234, 'acme/repo', $3)", project, f.ws(), label)
	return project
}

func (f *fixture) lastSearch() string {
	requests := f.github.requests()
	if len(requests) == 0 {
		f.t.Fatal("no search")
	}
	return searchQ(requests[len(requests)-1].path)
}

// The search query filters by the project's label only when another live project shares the repository.
func TestListFiltersBuildSearchQuery(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.respond("GET", "search/issues", 200, obj{"total_count": 1, "items": []any{obj{
			"number": 12, "title": "Fix it", "state": "open", "draft": false, "comments": 2, "updated_at": "2026-11-10T10:00:00Z",
			"user":           obj{"login": "hubot", "avatar_url": "https://avatars.test/hubot"},
			"repository_url": "https://api.github.com/repos/acme/repo", "pull_request": obj{"merged_at": nil},
		}}})
		path := "/api/v1/workspaces/" + f.ws() + "/projects/" + f.project.String() + "/github/pulls?filter=review"
		if r := f.get(path); r.status != http.StatusOK || strings.Contains(f.lastSearch(), "label:") {
			t.Fatalf("single: %d %s %s", r.status, r.raw, f.lastSearch())
		}
		f.addProject("Old", "OLD", "Old", true)
		if r := f.get(path); r.status != http.StatusOK || strings.Contains(f.lastSearch(), "label:") {
			t.Fatalf("trashed: %d %s", r.status, f.lastSearch())
		}
		f.addProject("Docs", "DOC", "Docs", false)
		r := f.get(path)
		b := r.body
		if r.status != http.StatusOK || at(b, "items", 0, "title") != "Fix it" || at(b, "items", 0, "state") != "open" ||
			at(b, "items", 0, "repository") != "acme/repo" || at(b, "next_cursor") != nil {
			t.Fatalf("list: %d %s", r.status, r.raw)
		}
		q := f.lastSearch()
		for _, part := range []string{"is:pr", "repo:acme/repo", `label:"Orbit"`, "review-requested:@me", "is:open"} {
			if !strings.Contains(q, part) {
				t.Fatalf("%s lacks %s", q, part)
			}
		}
	})
}

// Search text cannot widen the search to another repository: its qualifiers go, and foreign results are dropped.
func TestSearchTextCannotReachOtherRepositories(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.respond("GET", "search/issues", 200, obj{"total_count": 2, "items": []any{
			searchItem(1, "acme/repo"), searchItem(2, "acme/secret"),
		}})
		r := f.get("/api/v1/workspaces/" + f.ws() + "/projects/" + f.project.String() + "/github/pulls?q=repo:acme/secret%20login")
		if r.status != http.StatusOK || length(at(r.body, "items")) != 1 || at(r.body, "items", 0, "number") != 1.0 {
			t.Fatalf("list: %d %s", r.status, r.raw)
		}
		if q := f.lastSearch(); strings.Contains(q, "acme/secret") || !strings.Contains(q, "login") {
			t.Fatalf("q: %s", q)
		}
	})
}

func threadNode(threadID, body, state string) obj {
	return obj{
		"id": threadID, "path": "src/a.rs", "line": 3, "startLine": nil, "diffSide": "RIGHT", "startDiffSide": nil,
		"isResolved": false, "isOutdated": false, "viewerCanResolve": true, "viewerCanReply": true,
		"comments": obj{"nodes": []any{obj{"id": "C_1", "databaseId": 77, "body": body, "createdAt": "2026-11-10T10:00:00Z",
			"state": state, "viewerCanUpdate": true, "author": obj{"login": "octo", "avatarUrl": ""}}}},
	}
}

// An outdated thread has no line; a submitted comment is not pending; no pending review is null.
func TestOutdatedThreadHasNullLine(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullThreads", obj{"repository": obj{"pullRequest": obj{"reviewThreads": obj{
			"nodes": []any{obj{
				"id": "T_1", "path": "src/a.rs", "line": nil, "startLine": nil, "diffSide": "RIGHT", "startDiffSide": nil,
				"isResolved": false, "isOutdated": true, "viewerCanResolve": true, "viewerCanReply": true,
				"comments": obj{"nodes": []any{obj{
					"id": "C_1", "databaseId": 55, "body": "Why?", "createdAt": "2026-11-10T10:00:00Z", "state": "SUBMITTED",
					"viewerCanUpdate": false, "author": obj{"login": "hubot", "avatarUrl": "https://avatars.test/hubot"},
				}}},
			}},
			"pageInfo": obj{"hasNextPage": false, "endCursor": nil},
		}}}})
		f.github.graphqlData("query PendingReview", obj{"repository": obj{"pullRequest": obj{"reviews": obj{"nodes": []any{}}}}})
		r := f.get(f.pull("/threads"))
		thread := at(r.body, "threads", 0)
		if r.status != http.StatusOK || at(thread, "line") != nil || at(thread, "is_outdated") != true ||
			at(thread, "side") != "RIGHT" || at(thread, "comments", 0, "database_id") != 55.0 ||
			at(thread, "comments", 0, "pending") != false || at(r.body, "pending_review") != nil ||
			!strings.Contains(r.raw, `"pending_review":null`) {
			t.Fatalf("threads: %d %s", r.status, r.raw)
		}
	})
}

// File contents are text, or null for a binary file.
func TestContentsAreTextOrNothing(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.respond("GET", "repos/acme/repo/contents/src/a.rs?ref=h1", 200, obj{
			"type": "file", "encoding": "base64", "size": 6, "content": "aGVsbG8K"})
		f.github.respond("GET", "repos/acme/repo/contents/logo.png?ref=h1", 200, obj{
			"type": "file", "encoding": "base64", "size": 4, "content": "/9j/4A=="})
		if r := f.get(f.pull("/contents?path=src/a.rs&ref=h1")); at(r.body, "text") != "hello\n" {
			t.Fatalf("text: %d %s", r.status, r.raw)
		}
		if r := f.get(f.pull("/contents?path=logo.png&ref=h1")); r.status != http.StatusOK || at(r.body, "text") != nil {
			t.Fatalf("binary: %d %s", r.status, r.raw)
		}
	})
}

func TestMarkingAFileViewedUsesThePullID(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullId", obj{"repository": obj{"pullRequest": obj{"id": "PR_1"}}})
		f.github.graphqlData("mutation MarkViewed", obj{"markFileAsViewed": obj{"clientMutationId": nil}})
		if r := f.send("PUT", f.pull("/viewed"), f.cookie, obj{"path": "src/a.rs"}); r.status != http.StatusNoContent {
			t.Fatalf("viewed: %d %s", r.status, r.raw)
		}
		variables := f.github.variables(t, "mutation MarkViewed")
		if at(variables, "pullId") != "PR_1" || at(variables, "path") != "src/a.rs" {
			t.Fatalf("variables: %v", variables)
		}
	})
}

func TestConversationMergesCommentsAndReviewsByTime(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullConversation", obj{"repository": obj{"pullRequest": obj{
			"comments": obj{"nodes": []any{
				obj{"body": "Second", "createdAt": "2026-11-10T11:00:00Z", "author": obj{"login": "a", "avatarUrl": "https://x/a"}},
			}},
			"reviews": obj{"nodes": []any{
				obj{"body": "First", "state": "APPROVED", "submittedAt": "2026-11-10T10:00:00Z", "author": obj{"login": "b", "avatarUrl": "https://x/b"}},
			}},
		}}})
		r := f.get(f.pull("/conversation"))
		if at(r.body, 0, "kind") != "review" || at(r.body, 0, "review_state") != "approved" || at(r.body, 1, "body") != "Second" {
			t.Fatalf("conversation: %d %s", r.status, r.raw)
		}
	})
}

func TestMergeBaseComesFromTheCompareOfBaseAndHead(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullDetail", pullDetail("CLEAN"))
		f.github.respond("GET", "repos/acme/repo/compare/b0...h1?per_page=1", 200, obj{"merge_base_commit": obj{"sha": "m0"}, "files": []any{}})
		if r := f.get(f.pull("/merge-base")); r.status != http.StatusOK || at(r.body, "sha") != "m0" {
			t.Fatalf("merge base: %d %s", r.status, r.raw)
		}
	})
}

// basics is `query PullBasics`: the pull request id, head commit and who wrote it.
func basics(author string) any {
	return obj{"viewer": obj{"login": "octo"}, "repository": obj{"pullRequest": obj{
		"id": "PR_1", "headRefOid": "h1", "author": obj{"login": author}}}}
}

func pending(reviewID string, count int) any {
	nodes := []any{}
	if reviewID != "" {
		nodes = append(nodes, obj{"id": reviewID, "viewerDidAuthor": true, "comments": obj{"totalCount": count}})
	}
	return obj{"repository": obj{"pullRequest": obj{"reviews": obj{"nodes": nodes}}}}
}

func commentBody(mode string) obj {
	return obj{"path": "src/a.rs", "side": "RIGHT", "line": 3, "body": "Nit", "mode": mode}
}

// The first pending comment starts a review on the head commit; the second reuses it.
func TestPendingCommentCreatesReviewOnce(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullBasics", basics("hubot"))
		f.github.graphqlData("query PendingReview", pending("", 0))
		f.github.graphqlData("query PendingReview", pending("R_1", 1))
		f.github.graphqlData("query PendingReview", pending("R_1", 2))
		f.github.graphqlData("mutation AddReview", obj{"addPullRequestReview": obj{"pullRequestReview": obj{"id": "R_1"}}})
		f.github.graphqlData("mutation AddThread", obj{"addPullRequestReviewThread": obj{"thread": threadNode("T_1", "Nit", "PENDING")}})
		for range 2 {
			r := f.send("POST", f.pull("/comments"), f.cookie, commentBody("pending"))
			if r.status != http.StatusOK || at(r.body, "comments", 0, "pending") != true {
				t.Fatalf("comment: %d %s", r.status, r.raw)
			}
		}
		if f.github.countGraphql("mutation AddReview") != 1 || f.github.countGraphql("mutation AddThread") != 2 {
			t.Fatalf("reviews %d, threads %d", f.github.countGraphql("mutation AddReview"), f.github.countGraphql("mutation AddThread"))
		}
		if v := f.github.variables(t, "mutation AddReview"); at(v, "pullId") != "PR_1" || at(v, "commit") != "h1" {
			t.Fatalf("add review: %v", v)
		}
		f.github.graphqlData("query PullThreads", obj{"repository": obj{"pullRequest": obj{"reviewThreads": obj{
			"nodes": []any{}, "pageInfo": obj{"hasNextPage": false, "endCursor": nil}}}}})
		if got := at(f.get(f.pull("/threads")).body, "pending_review"); !jsonEqual(got, obj{"id": "R_1", "comment_count": 2}) {
			t.Fatalf("pending review: %v", got)
		}
	})
}

// A pending review started on GitHub takes the comment; a range on the old side keeps GitHub's coordinates.
func TestPendingCommentReusesReviewStartedOnGithub(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullBasics", basics("hubot"))
		f.github.graphqlData("query PendingReview", pending("R_GH", 3))
		f.github.graphqlData("mutation AddThread", obj{"addPullRequestReviewThread": obj{"thread": threadNode("T_1", "Nit", "PENDING")}})
		body := obj{"path": "src/a.rs", "side": "LEFT", "line": 9, "start_side": "LEFT", "start_line": 7, "body": "Why gone?", "mode": "pending"}
		if r := f.send("POST", f.pull("/comments"), f.cookie, body); r.status != http.StatusOK {
			t.Fatalf("comment: %d %s", r.status, r.raw)
		}
		v := f.github.variables(t, "mutation AddThread")
		if f.github.countGraphql("mutation AddReview") != 0 || at(v, "reviewId") != "R_GH" || at(v, "side") != "LEFT" ||
			at(v, "line") != 9.0 || at(v, "startSide") != "LEFT" || at(v, "startLine") != 7.0 {
			t.Fatalf("add thread: %v", v)
		}
	})
}

// A single comment goes through REST with the head commit, and the answer is the thread GitHub lists.
func TestSingleCommentUsesRestWithHeadSha(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullBasics", basics("hubot"))
		f.github.respond("POST", "repos/acme/repo/pulls/12/comments", 201, obj{"id": 77, "node_id": "C_1"})
		f.github.graphqlData("query PullThreads", obj{"repository": obj{"pullRequest": obj{"reviewThreads": obj{
			"nodes": []any{threadNode("T_9", "Now", "SUBMITTED")}, "pageInfo": obj{"hasNextPage": false, "endCursor": nil}}}}})
		body := obj{"path": "src/a.rs", "side": "LEFT", "line": 4, "start_side": "LEFT", "start_line": 2, "body": "Now", "mode": "single"}
		r := f.send("POST", f.pull("/comments"), f.cookie, body)
		if r.status != http.StatusOK || at(r.body, "id") != "T_9" {
			t.Fatalf("comment: %d %s", r.status, r.raw)
		}
		var sent any
		for _, request := range f.github.requests() {
			if request.method == "POST" && strings.HasSuffix(request.path, "/comments") {
				sent = request.body
			}
		}
		if at(sent, "commit_id") != "h1" || at(sent, "side") != "LEFT" || at(sent, "start_line") != 2.0 ||
			at(sent, "start_side") != "LEFT" || at(sent, "line") != 4.0 {
			t.Fatalf("sent: %v", sent)
		}
	})
}

// A comment on a diff that is no longer the head is refused before any write; on the head the member saw it is
// placed.
func TestCommentOnAStaleHeadIs409(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullBasics", basics("hubot"))
		stale := commentBody("pending")
		stale["head_sha"] = "old"
		r := f.send("POST", f.pull("/comments"), f.cookie, stale)
		if r.status != http.StatusConflict || at(r.body, "code") != "pull_head_changed" || f.github.countGraphql("mutation") != 0 {
			t.Fatalf("stale: %d %s", r.status, r.raw)
		}
		f.github.graphqlData("query PendingReview", pending("R_1", 0))
		f.github.graphqlData("mutation AddThread", obj{"addPullRequestReviewThread": obj{"thread": threadNode("T_1", "Nit", "PENDING")}})
		current := commentBody("pending")
		current["head_sha"] = "h1"
		if r := f.send("POST", f.pull("/comments"), f.cookie, current); r.status != http.StatusOK {
			t.Fatalf("current: %d %s", r.status, r.raw)
		}
	})
}

func TestReplyGoesIntoThePendingReview(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullBasics", basics("hubot"))
		f.github.graphqlData("query PendingReview", pending("R_1", 1))
		f.github.graphqlData("mutation AddReply", obj{"addPullRequestReviewThreadReply": obj{"comment": obj{
			"id": "C_2", "databaseId": 78, "body": "Agreed", "createdAt": "2026-11-10T10:00:00Z", "state": "PENDING",
			"viewerCanUpdate": true, "author": obj{"login": "octo", "avatarUrl": ""}}}})
		r := f.send("POST", f.pull("/threads/T_1/replies"), f.cookie, obj{"body": "Agreed"})
		if r.status != http.StatusOK || at(r.body, "pending") != true {
			t.Fatalf("reply: %d %s", r.status, r.raw)
		}
		if v := f.github.variables(t, "mutation AddReply"); at(v, "threadId") != "T_1" || at(v, "reviewId") != "R_1" {
			t.Fatalf("variables: %v", v)
		}
	})
}

func TestResolveEditAndDelete(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		resolved := threadNode("T_1", "x", "SUBMITTED")
		resolved["isResolved"] = true
		f.github.graphqlData("mutation ResolveThread", obj{"resolveReviewThread": obj{"thread": resolved}})
		f.github.graphqlData("mutation UnresolveThread", obj{"unresolveReviewThread": obj{"thread": threadNode("T_1", "x", "SUBMITTED")}})
		f.github.graphqlData("mutation UpdateComment", obj{"updatePullRequestReviewComment": obj{"pullRequestReviewComment": obj{
			"id": "C_1", "databaseId": 77, "body": "Better", "createdAt": "2026-11-10T10:00:00Z", "state": "PENDING",
			"viewerCanUpdate": true, "author": obj{"login": "octo", "avatarUrl": ""}}}})
		f.github.graphqlData("mutation DeleteComment", obj{"deletePullRequestReviewComment": obj{"pullRequestReview": obj{"id": "R_1"}}})
		path := f.pull("/threads/T_1/resolved")
		if r := f.send("PUT", path, f.cookie, nil); r.status != http.StatusOK || at(r.body, "is_resolved") != true {
			t.Fatalf("resolve: %d %s", r.status, r.raw)
		}
		if r := f.send("DELETE", path, f.cookie, nil); at(r.body, "is_resolved") != false {
			t.Fatalf("unresolve: %d %s", r.status, r.raw)
		}
		comment := f.pull("/comments/C_1")
		if r := f.send("PATCH", comment, f.cookie, obj{"body": "Better"}); r.status != http.StatusOK || at(r.body, "body") != "Better" {
			t.Fatalf("edit: %d %s", r.status, r.raw)
		}
		if r := f.send("DELETE", comment, f.cookie, nil); r.status != http.StatusNoContent {
			t.Fatalf("delete: %d %s", r.status, r.raw)
		}
	})
}

// A review submits the pending one with exactly the event and body.
func TestSubmitReviewSubmitsPending(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullBasics", basics("hubot"))
		f.github.graphqlData("query PendingReview", pending("R_1", 2))
		f.github.graphqlData("mutation SubmitReview", obj{"submitPullRequestReview": obj{"pullRequestReview": obj{"id": "R_1"}}})
		if r := f.send("POST", f.pull("/review"), f.cookie, obj{"event": "APPROVE", "body": "Ship it"}); r.status != http.StatusNoContent {
			t.Fatalf("review: %d %s", r.status, r.raw)
		}
		if v := f.github.variables(t, "mutation SubmitReview"); !jsonEqual(v, obj{"reviewId": "R_1", "event": "APPROVE", "body": "Ship it"}) {
			t.Fatalf("variables: %v", v)
		}
		if f.github.countGraphql("mutation AddReview") != 0 {
			t.Fatal("added a review")
		}
	})
}

func TestReviewWithoutPendingCommentsIsOneNewReview(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullBasics", basics("hubot"))
		f.github.graphqlData("query PendingReview", pending("", 0))
		f.github.graphqlData("mutation AddReview", obj{"addPullRequestReview": obj{"pullRequestReview": obj{"id": "R_2"}}})
		r := f.send("POST", f.pull("/review"), f.cookie, obj{"event": "REQUEST_CHANGES", "body": "Fix the test"})
		if r.status != http.StatusNoContent {
			t.Fatalf("review: %d %s", r.status, r.raw)
		}
		if v := f.github.variables(t, "mutation AddReview"); at(v, "event") != "REQUEST_CHANGES" || at(v, "body") != "Fix the test" {
			t.Fatalf("variables: %v", v)
		}
	})
}

// Refusals before GitHub: the author approving their own pull request, an empty comment review.
func TestReviewRefusals(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullBasics", basics("octo"))
		r := f.send("POST", f.pull("/review"), f.cookie, obj{"event": "APPROVE", "body": ""})
		if r.status != http.StatusUnprocessableEntity || at(r.body, "code") != "cannot_review_own_pull" || f.github.countGraphql("mutation") != 0 {
			t.Fatalf("own: %d %s", r.status, r.raw)
		}
	})
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullBasics", basics("hubot"))
		f.github.graphqlData("query PendingReview", pending("", 0))
		r := f.send("POST", f.pull("/review"), f.cookie, obj{"event": "COMMENT", "body": "  "})
		if r.status != http.StatusUnprocessableEntity || at(r.body, "code") != "review_empty" {
			t.Fatalf("empty: %d %s", r.status, r.raw)
		}
	})
}

func TestDiscardPendingReview(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullBasics", basics("hubot"))
		f.github.graphqlData("query PendingReview", pending("R_1", 2))
		f.github.graphqlData("mutation DeleteReview", obj{"deletePullRequestReview": obj{"pullRequestReview": obj{"id": "R_1"}}})
		if r := f.send("DELETE", f.pull("/review"), f.cookie, nil); r.status != http.StatusNoContent {
			t.Fatalf("discard: %d %s", r.status, r.raw)
		}
	})
	connected(t, func(t *testing.T, f *fixture) {
		f.github.graphqlData("query PullBasics", basics("hubot"))
		f.github.graphqlData("query PendingReview", pending("", 0))
		if r := f.send("DELETE", f.pull("/review"), f.cookie, nil); r.status != http.StatusNotFound {
			t.Fatalf("nothing pending: %d %s", r.status, r.raw)
		}
	})
}

// A merge sends exactly the method, the expected head and the message; GitHub's 409 and 405 become
// pull_head_changed and merge_blocked.
func TestMerge(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.respond("PUT", "repos/acme/repo/pulls/12/merge", 200, obj{"sha": "m1", "merged": true, "message": "Merged"})
		body := obj{"method": "squash", "commit_title": "T (#12)", "commit_message": "Body", "expected_head_sha": "abc"}
		if r := f.send("POST", f.pull("/merge"), f.cookie, body); r.status != http.StatusOK || at(r.body, "sha") != "m1" {
			t.Fatalf("merge: %d %s", r.status, r.raw)
		}
		var sent any
		for _, request := range f.github.requests() {
			if request.method == "PUT" {
				sent = request.body
			}
		}
		if !jsonEqual(sent, obj{"merge_method": "squash", "sha": "abc", "commit_title": "T (#12)", "commit_message": "Body"}) {
			t.Fatalf("sent: %v", sent)
		}
		f.github.respond("PUT", "repos/acme/repo/pulls/12/merge", 409, obj{"message": "Head branch was modified."})
		merge := obj{"method": "merge", "expected_head_sha": "abc"}
		if r := f.send("POST", f.pull("/merge"), f.cookie, merge); r.status != http.StatusConflict || at(r.body, "code") != "pull_head_changed" {
			t.Fatalf("head changed: %d %s", r.status, r.raw)
		}
		f.github.respond("PUT", "repos/acme/repo/pulls/12/merge", 405, obj{"message": `Required status check "ci" is expected.`})
		r := f.send("POST", f.pull("/merge"), f.cookie, merge)
		if r.status != http.StatusUnprocessableEntity || at(r.body, "code") != "merge_blocked" ||
			!strings.Contains(str(at(r.body, "detail")), "Required status check") {
			t.Fatalf("blocked: %d %s", r.status, r.raw)
		}
	})
}

func restPull(merged bool, headRepo string) any {
	return obj{"merged": merged, "head": obj{"ref": "fix/login", "repo": obj{"full_name": headRepo}},
		"base": obj{"repo": obj{"full_name": "acme/repo"}}}
}

// The branch of a merged pull request from the same repository can go; a fork's or an unmerged one's cannot.
func TestDeleteBranch(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		f.github.respond("GET", "repos/acme/repo/pulls/12", 200, restPull(true, "acme/repo"))
		f.github.respond("DELETE", "repos/acme/repo/git/refs/heads/fix/login", 204, obj{})
		if r := f.send("DELETE", f.pull("/branch"), f.cookie, nil); r.status != http.StatusNoContent {
			t.Fatalf("delete: %d %s", r.status, r.raw)
		}
		deleted := false
		for _, request := range f.github.requests() {
			deleted = deleted || (request.method == "DELETE" && request.path == "repos/acme/repo/git/refs/heads/fix/login")
		}
		if !deleted {
			t.Fatal("the branch was not deleted")
		}
	})
	for _, refused := range []struct {
		merged bool
		repo   string
	}{{false, "acme/repo"}, {true, "someone/fork"}} {
		connected(t, func(t *testing.T, f *fixture) {
			f.github.respond("GET", "repos/acme/repo/pulls/12", 200, restPull(refused.merged, refused.repo))
			if r := f.send("DELETE", f.pull("/branch"), f.cookie, nil); r.status != http.StatusUnprocessableEntity {
				t.Fatalf("%v: %d %s", refused, r.status, r.raw)
			}
			for _, request := range f.github.requests() {
				if request.method == "DELETE" {
					t.Fatalf("%v: deleted", refused)
				}
			}
		})
	}
}

// Every write route is 404 for a member who cannot see the project, without asking GitHub.
func TestWriteRoutesRespectAccess(t *testing.T) {
	connected(t, func(t *testing.T, f *fixture) {
		member, cookie := f.addMember("member@example.com")
		f.connect(member, githubUser{2, "member"}, "ghu_member", nil, nil)
		f.exec("UPDATE projects SET private = 1 WHERE id = $1", f.project.String())
		writes := []struct {
			method, rest string
			body         any
		}{
			{"POST", "/comments", commentBody("pending")},
			{"POST", "/threads/T_1/replies", obj{"body": "x"}},
			{"PATCH", "/comments/C_1", obj{"body": "x"}},
			{"PUT", "/threads/T_1/resolved", nil},
			{"POST", "/review", obj{"event": "COMMENT", "body": "x"}},
			{"DELETE", "/review", nil},
			{"POST", "/merge", obj{"method": "merge", "expected_head_sha": "abc"}},
			{"DELETE", "/branch", nil},
		}
		for _, write := range writes {
			if r := f.send(write.method, f.pull(write.rest), cookie, write.body); r.status != http.StatusNotFound {
				t.Fatalf("%s %s: %d %s", write.method, write.rest, r.status, r.raw)
			}
		}
		if n := len(f.github.requests()); n != 0 {
			t.Fatalf("%d GitHub requests", n)
		}
		if r := f.send("PUT", f.pull("/threads/T%201%3B/resolved"), f.cookie, nil); r.status != http.StatusNotFound {
			t.Fatalf("bad node id: %d %s", r.status, r.raw)
		}
	})
}

// A comment or thread of another pull request cannot slip a write past the URL's access check.
func TestACommentOrThreadOfAnotherPullRequestIsRefused(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		f.connect(f.user, githubUser{1, "octo"}, "ghu_user", nil, nil)
		f.github.graphqlData("query NodePull", obj{"node": obj{"pullRequest": obj{"number": 12,
			"repository": obj{"nameWithOwner": "acme/internal"}}}})
		for _, write := range []struct {
			method, rest string
			body         any
		}{
			{"POST", "/threads/T_9/replies", obj{"body": "x"}},
			{"PATCH", "/comments/C_9", obj{"body": "x"}},
			{"DELETE", "/comments/C_9", nil},
			{"PUT", "/threads/T_9/resolved", nil},
			{"DELETE", "/threads/T_9/resolved", nil},
		} {
			if r := f.send(write.method, f.pull(write.rest), f.cookie, write.body); r.status != http.StatusNotFound {
				t.Fatalf("%s %s: %d %s", write.method, write.rest, r.status, r.raw)
			}
		}
		if f.github.countGraphql("mutation") != 0 {
			t.Fatal("a mutation was sent")
		}
	})
}
