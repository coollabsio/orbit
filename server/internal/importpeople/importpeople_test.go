package importpeople_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/importpeople"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func TestSourcePeople(t *testing.T) {
	for _, c := range []struct {
		source   importpeople.Source
		markdown string
		want     []string
	}{
		// with_source_details: the last Linear heading counts, values are markdown-escaped.
		{importpeople.Linear, "Body\n\n**Linear**\n\n- Assignee: Decoy\n\n**Linear**\n\n- Issue: ENG-7\n" +
			`- Assignee: Ada \*the\* \[Great\] \#1` + "\n- Parent: ENG-1\n\n**Links**\n\n- [PR #1](<https://github.com/a/b/pull/1>)",
			[]string{"Ada *the* [Great] #1"}},
		{importpeople.Linear, "**Linear**\n\n- Issue: ENG-7\n- Assignee: unknown", []string{}},
		{importpeople.Linear, "**Linear**\n\n- Issue: ENG-7\n\n**Links**\n\n- Assignee: Nope", []string{}},
		{importpeople.Trello, "Card body\n\n**Trello**\n\n- Members: Grace Hopper, Trello member, a\\_b\\_, grace hopper\n" +
			"- Due date: marked complete", []string{"Grace Hopper", "a_b_"}},
		{importpeople.Asana, "Line one\n\nAsana assignee: Grace\n\nAlso in Asana projects: Ops", []string{"Grace"}},
		{importpeople.Asana, "Notes\n\nAsana assignee: Jo \\*J\\* \\[x\\]", []string{"Jo *J* [x]"}},
		{importpeople.Asana, "Asana assignee: unknown", []string{}},
		{importpeople.Asana, "No people here", []string{}},
	} {
		if got := importpeople.SourcePeople(c.source, c.markdown); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %q: %q, want %q", c.source, c.markdown, got, c.want)
		}
	}
}

func TestMatchesByEmailThenMapping(t *testing.T) {
	member, mapped := id.New(), id.New()
	members := map[string]id.ID{"ada@example.com": member}
	mappedPeople := map[string]id.ID{"grace hopper": mapped}
	email := " Ada@Example.com "
	if got := importpeople.MatchAssignee(members, mappedPeople, &email, "Grace Hopper"); got != (importpeople.Match{Kind: importpeople.ByEmail, UserID: member}) {
		t.Errorf("email: %v", got)
	}
	other := "g@example.com"
	if got := importpeople.MatchAssignee(members, mappedPeople, &other, " grace HOPPER "); got != (importpeople.Match{Kind: importpeople.ByMapping, UserID: mapped}) {
		t.Errorf("mapping: %v", got)
	}
	if got := importpeople.MatchAssignee(members, mappedPeople, nil, "Linus"); got.User() != nil {
		t.Errorf("unmatched: %v", got)
	}
}

type fixture struct {
	database                       *db.Database
	router                         *httpx.Router
	workspaceID, ownerID, memberID id.ID
	tokens                         map[string]string
	taskIDs                        []id.ID
	projectID                      id.ID
}

func setup(t *testing.T, database *db.Database) fixture {
	f := fixture{database: database, router: httpx.NewRouter(), tokens: map[string]string{}}
	importpeople.Register(f.router, session.NewAuthenticator(database, session.SecureCookies()), database)
	f.ownerID = testdb.User(t, database, "owner@example.com")
	f.workspaceID = testdb.Workspace(t, database, f.ownerID, "Acme")
	f.tokens["owner"] = testdb.Session(t, database, f.ownerID)
	for _, role := range []string{"admin", "member", "guest"} {
		userID := testdb.User(t, database, role+"@example.com")
		testdb.Member(t, database, f.workspaceID, userID, role)
		f.tokens[role] = testdb.Session(t, database, userID)
		if role == "member" {
			f.memberID = userID
		}
	}
	statusID, now := id.New(), timestamp.Now()
	f.projectID = id.New()
	exec(t, database, "INSERT INTO projects (id, workspace_id, name, project_key, color, created_at, updated_at) "+
		"VALUES ($1, $2, 'Eng', 'ENG', '#112233', $3, $4)", f.projectID, f.workspaceID, now, now)
	exec(t, database, "INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, "+
		"position, created_at, updated_at) VALUES ($1, $2, $3, 'Todo', '', '#000000', 'unstarted', 0, $4, $5)",
		statusID, f.workspaceID, f.projectID, now, now)
	for range 3 {
		taskID := id.New()
		exec(t, database, "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, creator_id, created_at, "+
			"updated_at) VALUES ($1, $2, $3, $4, 'Imported', $5, $6, $7)", taskID, f.workspaceID, f.projectID, statusID,
			f.ownerID, now, now)
		f.taskIDs = append(f.taskIDs, taskID)
	}
	return f
}

func (f fixture) call(t *testing.T, who, method, path, body string) (int, map[string]any) {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+f.tokens[who])
	response := httptest.NewRecorder()
	f.router.ServeHTTP(response, request)
	var decoded map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("%s %s: %v: %s", method, path, err, response.Body)
	}
	return response.Code, decoded
}

func exec(t *testing.T, database *db.Database, query string, args ...any) {
	t.Helper()
	if _, err := database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// Recording a person again adds tasks and a missing email without new people; the list counts live tasks only,
// and only admins see it.
func TestRecordedPeopleAndTheirLiveTasks(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx := context.Background()
		email := " ADA@example.com "
		for i, record := range []struct {
			name  string
			email *string
			task  id.ID
		}{
			{"Ada\nLovelace ", nil, f.taskIDs[0]}, {"ada lovelace", &email, f.taskIDs[1]}, {"Ada Lovelace", nil, f.taskIDs[1]},
			{"Unknown", nil, f.taskIDs[2]}, {"  ", nil, f.taskIDs[2]}, {"Grace", nil, f.taskIDs[2]},
		} {
			if err := importpeople.Record(ctx, database, f.workspaceID, importpeople.Linear, record.name, record.email,
				record.task); err != nil {
				t.Fatalf("record %d: %v", i, err)
			}
		}
		exec(t, database, "UPDATE tasks SET deleted_at = $1 WHERE id = $2", timestamp.Now(), f.taskIDs[2])
		base := "/api/v1/workspaces/" + f.workspaceID.String() + "/import-people"
		status, list := f.call(t, "admin", "GET", base, "")
		items, _ := list["items"].([]any)
		if status != http.StatusOK || len(items) != 1 {
			t.Fatalf("list: %d %v", status, list)
		}
		ada := items[0].(map[string]any)
		if ada["name"] != "Ada Lovelace" || ada["email"] != "ada@example.com" || ada["task_count"] != 2.0 ||
			ada["source"] != "linear" || ada["assigning"] != false || ada["user_id"] != nil {
			t.Fatalf("ada: %v", ada)
		}
		status, problem := f.call(t, "member", "GET", base, "")
		if status != http.StatusForbidden || problem["code"] != "workspace_action_forbidden" || problem["title"] != "Action forbidden" {
			t.Fatalf("member: %d %v", status, problem)
		}
		if status, problem := f.call(t, "guest", "GET", base, ""); status != http.StatusNotFound || problem["code"] != "import_person_not_found" {
			t.Fatalf("guest: %d %v", status, problem)
		}
		// Grace has only a deleted task: the PUT still answers with her, with no tasks.
		var grace string
		if err := database.Pool().QueryRow("SELECT id FROM import_people WHERE name_key = 'grace'").Scan(&grace); err != nil {
			t.Fatal(err)
		}
		status, person := f.call(t, "owner", "PUT", base+"/"+grace, `{"user_id":"`+f.memberID.String()+`"}`)
		if status != http.StatusOK || person["task_count"] != 0.0 || person["user_id"] != f.memberID.String() || person["assigning"] != true {
			t.Fatalf("put: %d %v", status, person)
		}
		status, problem = f.call(t, "owner", "PUT", base+"/"+grace, `{"user_id":"`+id.New().String()+`"}`)
		if status != http.StatusUnprocessableEntity || problem["detail"] != "user_id" {
			t.Fatalf("not a member: %d %v", status, problem)
		}
	})
}

type swap struct {
	tasks    int
	from, to *id.ID
}

// The PUT moves no task itself; its job does, and only the job of the latest pick ends the work.
func TestMappingMovesTasksInAJob(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx := context.Background()
		var swaps []swap
		hooks.SwapAssigneeInTx = func(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, taskIDs []id.ID,
			from, to *id.ID, requestID string, now timestamp.Millis) (uint32, error) {
			swaps = append(swaps, swap{len(taskIDs), from, to})
			return uint32(len(taskIDs)), nil
		}
		defer func() {
			hooks.SwapAssigneeInTx = func(context.Context, *sql.Tx, id.ID, id.ID, []id.ID, *id.ID, *id.ID, string,
				timestamp.Millis) (uint32, error) {
				return 0, nil
			}
		}()
		if err := importpeople.Record(ctx, database, f.workspaceID, importpeople.Asana, "Ada", nil, f.taskIDs[0]); err != nil {
			t.Fatal(err)
		}
		var person id.ID
		if err := database.Pool().QueryRow("SELECT id FROM import_people").Scan(&person); err != nil {
			t.Fatal(err)
		}
		assigning := func() int64 {
			var value int64
			if err := database.Pool().QueryRow("SELECT assigning FROM import_people WHERE id = $1", person).Scan(&value); err != nil {
				t.Fatal(err)
			}
			return value
		}
		jobs := func() []json.RawMessage {
			rows, err := database.Pool().Query("SELECT payload_json FROM jobs WHERE kind = 'import_people.assign' ORDER BY created_at, id")
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var payloads []json.RawMessage
			for rows.Next() {
				var payload string
				if err := rows.Scan(&payload); err != nil {
					t.Fatal(err)
				}
				payloads = append(payloads, json.RawMessage(payload))
			}
			return payloads
		}

		mapped, err := importpeople.SetMember(ctx, database, f.workspaceID, f.ownerID, person, &f.memberID, "map-1")
		if err != nil || !mapped.Assigning || mapped.UserID == nil || *mapped.UserID != f.memberID {
			t.Fatalf("map: %v %v", mapped, err)
		}
		if len(swaps) != 0 {
			t.Fatal("the request itself moves no task")
		}
		// The payload is what the queue stores: sorted keys.
		want := `{"actor_id":"` + f.ownerID.String() + `","from":null,"person_id":"` + person.String() +
			`","request_id":"map-1","to":"` + f.memberID.String() + `","workspace_id":"` + f.workspaceID.String() + `"}`
		if got := string(jobs()[0]); got != want {
			t.Fatalf("payload:\n%s\nwant\n%s", got, want)
		}
		if err := importpeople.RunAssignJob(ctx, database, jobs()[0], false); err != nil {
			t.Fatal(err)
		}
		if len(swaps) != 1 || swaps[0].tasks != 1 || swaps[0].from != nil || *swaps[0].to != f.memberID || assigning() != 0 {
			t.Fatalf("first job: %+v %d", swaps, assigning())
		}

		// Unmap, then map again before the unmap's job runs: the older job stops and leaves the mark.
		if _, err := importpeople.SetMember(ctx, database, f.workspaceID, f.ownerID, person, nil, "unmap"); err != nil {
			t.Fatal(err)
		}
		if _, err := importpeople.SetMember(ctx, database, f.workspaceID, f.ownerID, person, &f.memberID, "map-2"); err != nil {
			t.Fatal(err)
		}
		queued := jobs()
		if err := importpeople.RunAssignJob(ctx, database, queued[1], false); err != nil {
			t.Fatal(err)
		}
		if len(swaps) != 1 || assigning() != 1 {
			t.Fatalf("the superseded unmap: %+v %d", swaps, assigning())
		}
		if err := importpeople.RunAssignJob(ctx, database, queued[2], false); err != nil {
			t.Fatal(err)
		}
		if len(swaps) != 2 || swaps[1].from != nil || *swaps[1].to != f.memberID || assigning() != 0 {
			t.Fatalf("latest pick: %+v %d", swaps, assigning())
		}
		if err := importpeople.RunAssignJob(ctx, database, json.RawMessage(`{"nope":1`), false); err == nil {
			t.Fatal("an invalid payload fails")
		}
	})
}

// A member who joins with a person's email gets the person and their tasks, with themselves as the actor.
func TestAJoiningMemberIsMappedByEmail(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ctx := context.Background()
		var swaps []swap
		hooks.SwapAssigneeInTx = func(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, taskIDs []id.ID,
			from, to *id.ID, requestID string, now timestamp.Millis) (uint32, error) {
			if actorID != *to {
				t.Errorf("actor %s, want the new member", actorID)
			}
			swaps = append(swaps, swap{len(taskIDs), from, to})
			return 0, nil
		}
		defer func() {
			hooks.SwapAssigneeInTx = func(context.Context, *sql.Tx, id.ID, id.ID, []id.ID, *id.ID, *id.ID, string,
				timestamp.Millis) (uint32, error) {
				return 0, nil
			}
		}()
		email := "new@example.com"
		for _, task := range f.taskIDs[:2] {
			if err := importpeople.Record(ctx, database, f.workspaceID, importpeople.Linear, "Newcomer", &email, task); err != nil {
				t.Fatal(err)
			}
		}
		userID := testdb.User(t, database, "NEW@example.com")
		exec(t, database, "UPDATE users SET normalized_email = 'NEW@example.com' WHERE id = $1", userID)
		membershipID := id.New()
		exec(t, database, "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) "+
			"VALUES ($1, $2, $3, 'member', $4, $5)", membershipID, f.workspaceID, userID, timestamp.Now(), timestamp.Now())
		importpeople.MapJoinedMember(ctx, database, membershipID, "join")
		var mapped *string
		var assigning int64
		if err := database.Pool().QueryRow("SELECT user_id, assigning FROM import_people").Scan(&mapped, &assigning); err != nil {
			t.Fatal(err)
		}
		if mapped == nil || *mapped != userID.String() || assigning != 0 || len(swaps) != 1 || swaps[0].tasks != 2 {
			t.Fatalf("mapped %v assigning %d swaps %+v", mapped, assigning, swaps)
		}
	})
}
