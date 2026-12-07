package publicapi_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func (f *fixture) firstStatus() id.ID {
	f.t.Helper()
	page, err := tasks.NewStore(f.database).Statuses(context.Background(), f.workspace, f.project.ID, f.owner, nil, 50)
	if err != nil || len(page.Items) == 0 {
		f.t.Fatalf("statuses: %v", err)
	}
	return page.Items[0].ID
}

func (f *fixture) count(query string, args ...any) int64 {
	f.t.Helper()
	var n int64
	if err := f.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

// Bad, expired and revoked tokens get 401 with the Bearer challenge (bad_expired_and_revoked_tokens_are_unauthorized).
func TestBadExpiredAndRevokedTokensAreUnauthorized(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		expired := f.token(f.owner, nil, apitokens.TasksRead)
		f.exec("UPDATE api_tokens SET expires_at = 1 WHERE token_prefix = $1", expired.token[:12])
		revoked := f.token(f.owner, nil, apitokens.TasksRead)
		f.exec("UPDATE api_tokens SET revoked_at = 1 WHERE token_prefix = $1", revoked.token[:12])
		for _, c := range []client{{f: f}, {f: f, token: "orb_not-a-token"}, expired, revoked} {
			r := c.call("GET", "/api/public/v1/me", "")
			if r.status != http.StatusUnauthorized || r.header.Get("WWW-Authenticate") != `Bearer realm="orbit"` ||
				r.header.Get("Content-Type") != "application/problem+json" || r.code() != "unauthorized" {
				t.Fatalf("%q: %d %v %s", c.token, r.status, r.header, r.raw)
			}
		}
		good := f.token(f.owner, nil, apitokens.TasksRead)
		// Two Authorization headers are refused; extra spaces before the token are not.
		if r := good.call("GET", "/api/public/v1/me", "", "Authorization", "Bearer x"); r.status != http.StatusUnauthorized {
			t.Fatalf("two headers: %d", r.status)
		}
		spaced := client{f: f, token: " " + good.token}
		if r := spaced.call("GET", "/api/public/v1/me", ""); r.status != http.StatusOK {
			t.Fatalf("spaced: %d %s", r.status, r.raw)
		}
	})
}

// A path must name the token's workspace (paths_name_the_token_s_workspace).
func TestPathsNameTheTokensWorkspace(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		c := f.token(f.owner, nil, apitokens.TasksRead)
		if r := c.call("GET", f.base+"/tasks", ""); r.status != http.StatusOK {
			t.Fatalf("own workspace: %d %s", r.status, r.raw)
		}
		for _, workspace := range []string{id.New().String(), "not-an-id"} {
			for _, path := range []string{"tasks", "tasks/ENG-1", "projects"} {
				r := c.call("GET", "/api/public/v1/workspaces/"+workspace+"/"+path, "")
				if r.status != http.StatusNotFound || r.code() != "not_found" {
					t.Fatalf("%s/%s: %d %s", workspace, path, r.status, r.raw)
				}
			}
		}
	})
}

// The scope check comes before the body and query parse, and a bad body gets a fixed text
// (a_token_without_the_scope_gets_403_also_for_an_invalid_body, invalid_input_gets_a_fixed_message).
func TestScopeBeforeInputAndFixedInputText(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		reader := f.token(f.owner, nil, apitokens.TasksRead)
		for _, call := range [][2]string{{"POST", "/tasks"}, {"PATCH", "/tasks/ENG-1"}, {"POST", "/tasks/ENG-1/comments"},
			{"DELETE", "/tasks/ENG-1?bogus=1"}} {
			if r := reader.call(call[0], f.base+call[1], "{}"); r.status != http.StatusForbidden ||
				r.code() != "insufficient_scope" {
				t.Fatalf("%v: %d %s", call, r.status, r.raw)
			}
		}
		writer := f.token(f.owner, nil, apitokens.TasksWrite)
		r := writer.call("POST", f.base+"/tasks", `{"title":"x","secret":"<script>"}`)
		if r.status != http.StatusBadRequest || r.body["detail"] != "The query string or JSON body is invalid. "+
			"Check the field names, types and required fields." {
			t.Fatalf("bad body: %d %s", r.status, r.raw)
		}
		if r := writer.call("GET", f.base+"/members?limit=-1", ""); r.status != http.StatusBadRequest ||
			r.code() != "invalid_request" {
			t.Fatalf("bad limit: %d %s", r.status, r.raw)
		}
		if r := writer.call("GET", f.base+"/members?limit=101", ""); r.status != http.StatusBadRequest ||
			r.body["detail"] != "Invalid cursor or limit" {
			t.Fatalf("limit 101: %d %s", r.status, r.raw)
		}
	})
}

// A task ref that is not a UUID or identifier is 400; one of no task is 404
// (a_malformed_task_ref_is_a_bad_request_for_every_method).
func TestMalformedTaskRefIsABadRequest(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		c := f.token(f.owner, nil, apitokens.TasksRead, apitokens.TasksWrite)
		for _, ref := range []string{"not_a_ref", "ENG-999"} {
			want := http.StatusNotFound
			if ref == "not_a_ref" {
				want = http.StatusBadRequest
			}
			for _, call := range [][3]string{{"GET", "/tasks/" + ref, ""},
				{"PATCH", "/tasks/" + ref, `{"expected_version":0,"title":"x"}`},
				{"DELETE", "/tasks/" + ref + "?expected_version=0", ""},
				{"GET", "/tasks/" + ref + "/comments", ""},
				{"POST", "/tasks/" + ref + "/comments", `{"body":"x"}`}} {
				if r := c.call(call[0], f.base+call[1], call[2]); r.status != want {
					t.Fatalf("%v: %d %s", call, r.status, r.raw)
				}
			}
		}
	})
}

// idempotency_keys_make_task_and_comment_creates_safe_to_retry.
func TestIdempotencyKeysMakeCreatesSafeToRetry(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		status := f.firstStatus()
		token := f.token(f.owner, nil, apitokens.TasksWrite, apitokens.TasksRead)
		other := f.token(f.owner, nil, apitokens.TasksWrite)
		reader := f.token(f.owner, nil, apitokens.TasksRead)
		body := fmt.Sprintf(`{"project_id":%q,"status_id":%q,"title":"Once"}`, f.project.ID, status)
		titled := func(title string) int64 { return f.count("SELECT COUNT(*) FROM tasks WHERE title = $1", title) }
		key := []string{"Idempotency-Key", "retry-1"}

		first := token.call("POST", f.base+"/tasks", body, key...)
		if first.status != http.StatusCreated || first.header.Get("Idempotent-Replayed") != "" {
			t.Fatalf("first: %d %s", first.status, first.raw)
		}
		// The same body with another field order and spaces is the same request.
		reordered := fmt.Sprintf(`{ "title": "Once", "status_id": %q, "project_id": %q }`, status, f.project.ID)
		again := token.call("POST", f.base+"/tasks", reordered, key...)
		if again.status != http.StatusCreated || again.raw != first.raw ||
			again.header.Get("Idempotent-Replayed") != "true" || titled("Once") != 1 {
			t.Fatalf("replay: %d %v %s", again.status, again.header, again.raw)
		}
		// Another body, or another route, with the same key is a mistake of the client.
		changed := fmt.Sprintf(`{"project_id":%q,"status_id":%q,"title":"Twice"}`, f.project.ID, status)
		if r := token.call("POST", f.base+"/tasks", changed, key...); r.status != 422 ||
			r.code() != "idempotency_key_reused" || titled("Twice") != 0 {
			t.Fatalf("changed: %d %s", r.status, r.raw)
		}
		identifier := first.body["identifier"].(string)
		comments := f.base + "/tasks/" + identifier + "/comments"
		if r := token.call("POST", comments, `{"body":"Once"}`, key...); r.status != 422 {
			t.Fatalf("other route: %d %s", r.status, r.raw)
		}
		// Keys belong to a token.
		if r := other.call("POST", f.base+"/tasks", body, key...); r.status != 201 || r.body["id"] == first.body["id"] ||
			titled("Once") != 2 {
			t.Fatalf("other token: %d %s", r.status, r.raw)
		}
		// A failed request keeps nothing: the retry with the same key runs again.
		bad := fmt.Sprintf(`{"project_id":%q,"status_id":%q,"title":"  "}`, f.project.ID, status)
		badKey := []string{"Idempotency-Key", "retry-bad"}
		if r := token.call("POST", f.base+"/tasks", bad, badKey...); r.status != http.StatusBadRequest {
			t.Fatalf("bad: %d %s", r.status, r.raw)
		}
		good := fmt.Sprintf(`{"project_id":%q,"status_id":%q,"title":"Fixed"}`, f.project.ID, status)
		if r := token.call("POST", f.base+"/tasks", good, badKey...); r.status != http.StatusCreated {
			t.Fatalf("fixed: %d %s", r.status, r.raw)
		}
		// Comments: one comment for two sends.
		commentKey := []string{"Idempotency-Key", "comment-1"}
		c1 := token.call("POST", comments, `{"body":"Shipped"}`, commentKey...)
		c2 := token.call("POST", comments, `{"body":"Shipped"}`, commentKey...)
		if c1.status != 201 || c2.status != 201 || c1.raw != c2.raw {
			t.Fatalf("comment: %d %d", c1.status, c2.status)
		}
		if r := token.call("GET", comments, ""); len(r.body["items"].([]any)) != 1 {
			t.Fatalf("comments: %s", r.raw)
		}
		// A claim without a response blocks the retry with 409.
		running := []string{"Idempotency-Key", "running"}
		if r := token.call("POST", f.base+"/tasks", body, running...); r.status != 201 {
			t.Fatalf("running: %d", r.status)
		}
		f.exec("UPDATE api_idempotency_keys SET status = NULL, response = NULL WHERE idempotency_key = 'running'")
		if r := token.call("POST", f.base+"/tasks", body, running...); r.status != 409 ||
			r.code() != "idempotency_request_running" || r.header.Get("Retry-After") != "1" {
			t.Fatalf("running retry: %d %v %s", r.status, r.header, r.raw)
		}
		// A key that is not visible ASCII is a 400; a token without the scope gets 403.
		if r := token.call("POST", f.base+"/tasks", body, "Idempotency-Key", "a b"); r.status != 400 {
			t.Fatalf("bad key: %d", r.status)
		}
		if r := reader.call("POST", f.base+"/tasks", body, key...); r.status != 403 {
			t.Fatalf("reader: %d %s", r.status, r.raw)
		}
	})
}
