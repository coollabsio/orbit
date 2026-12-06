package teamspaces_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// client calls the teamspace routes as one signed-in user, through the router (without the platform middleware).
type client struct {
	t      *testing.T
	router *httpx.Router
	token  string
}

func (c client) call(method, path, body string) (int, map[string]any) {
	c.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+c.token)
	response := httptest.NewRecorder()
	c.router.ServeHTTP(response, request)
	var decoded map[string]any
	if response.Body.Len() > 0 {
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			c.t.Fatalf("%s %s: %v: %s", method, path, err, response.Body)
		}
	}
	return response.Code, decoded
}

func setup(t *testing.T, database *db.Database) (owner, member client, base string) {
	router := httpx.NewRouter()
	teamspaces.Register(router, session.NewAuthenticator(database, session.SecureCookies()), teamspaces.NewStore(database))
	ownerID := testdb.User(t, database, "owner@example.com")
	memberID := testdb.User(t, database, "member@example.com")
	workspaceID := testdb.Workspace(t, database, ownerID, "Acme")
	testdb.Member(t, database, workspaceID, memberID, "member")
	owner = client{t, router, testdb.Session(t, database, ownerID)}
	member = client{t, router, testdb.Session(t, database, memberID)}
	return owner, member, "/api/v1/workspaces/" + workspaceID.String() + "/teamspaces"
}

// The default teamspace is derived from the order, so a move to the top makes the moved one the default.
func TestMoveToTheTopMakesTheDefault(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		owner, _, base := setup(t, database)
		_, first := owner.call("POST", base, `{"name":"First"}`)
		status, second := owner.call("POST", base, `{"name":" Second ","icon":"🚀"}`)
		if status != http.StatusCreated || second["name"] != "Second" || second["position"] != 1.0 || second["is_default"] != false {
			t.Fatalf("create: %d %v", status, second)
		}
		status, list := owner.call("POST", base+"/"+second["id"].(string)+"/move", `{"expected_version":0,"position":0}`)
		items := list["items"].([]any)
		if status != http.StatusOK || items[0].(map[string]any)["id"] != second["id"] ||
			items[0].(map[string]any)["is_default"] != true || items[1].(map[string]any)["id"] != first["id"] ||
			items[1].(map[string]any)["is_default"] != false {
			t.Fatalf("move: %d %v", status, list)
		}
	})
}

func TestDeleteRules(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		owner, member, base := setup(t, database)
		_, only := owner.call("POST", base, `{"name":"Only"}`)
		path := base + "/" + only["id"].(string)
		if status, body := owner.call("DELETE", path+"?expected_version=0", ""); status != 422 || body["code"] != "last_teamspace" {
			t.Fatalf("last: %d %v", status, body)
		}
		_, other := owner.call("POST", base, `{"name":"Other"}`)
		otherPath := base + "/" + other["id"].(string)
		if status, body := member.call("DELETE", otherPath+"?expected_version=0", ""); status != 403 || body["code"] != "workspace_action_forbidden" {
			t.Fatalf("member: %d %v", status, body)
		}
		status, body := owner.call("DELETE", otherPath+"?expected_version=7", "")
		conflict, _ := body["conflict"].(map[string]any)
		if status != 409 || conflict["current_version"] != 0.0 || conflict["refresh"] != base {
			t.Fatalf("stale: %d %v", status, body)
		}
		if status, _ := owner.call("DELETE", otherPath+"?expected_version=0", ""); status != http.StatusNoContent {
			t.Fatalf("delete: %d", status)
		}
	})
}
