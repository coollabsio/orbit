package publicapi_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/publicapi"
	"github.com/coollabsio/orbit/server/internal/search"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// fixture is a workspace with an owner, a member and one project, and the public API router.
type fixture struct {
	t         *testing.T
	database  *db.Database
	router    *httpx.Router
	owner     id.ID
	member    id.ID
	workspace id.ID
	project   tasks.ProjectRecord
	// base is /api/public/v1/workspaces/{workspace}.
	base string
}

func setup(t *testing.T, database *db.Database) *fixture {
	t.Helper()
	router := httpx.NewRouter()
	publicapi.Register(router, publicapi.Deps{Tokens: apitokens.NewStore(database),
		API: tokenapi.New(database, "http://orbit.test").WithSearch(search.NewService(database, chat.NewStore(database), nil))})
	f := &fixture{t: t, database: database, router: router}
	f.owner = testdb.User(t, database, "owner@example.com")
	f.member = testdb.User(t, database, "member@example.com")
	f.workspace = testdb.Workspace(t, database, f.owner, "Acme")
	testdb.Member(t, database, f.workspace, f.member, "member")
	f.project = f.createProject("Engineering", "ENG")
	f.base = "/api/public/v1/workspaces/" + f.workspace.String()
	return f
}

func (f *fixture) createProject(name, key string) tasks.ProjectRecord {
	f.t.Helper()
	project, err := tasks.NewStore(f.database).CreateProject(context.Background(), f.workspace, f.owner, name, key,
		"#6366f1", false, "test", timestamp.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	return project
}

// token makes an API token of creator with scopes, for all projects when projects is nil.
func (f *fixture) token(creator id.ID, projects []id.ID, scopes ...apitokens.Scope) client {
	f.t.Helper()
	grant := apitokens.Projects{All: projects == nil, Only: projects}
	issued, err := apitokens.NewStore(f.database).Create(context.Background(), f.workspace, creator, "test", grant,
		scopes, false, nil, "test", timestamp.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	return client{f: f, token: issued.Token}
}

// client calls the public API with one token, through the router (without the platform middleware).
type client struct {
	f     *fixture
	token string
}

type response struct {
	status int
	header http.Header
	body   map[string]any
	raw    string
}

func (c client) call(method, path, body string, header ...string) response {
	c.f.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		request.Header.Set("Authorization", "Bearer "+c.token)
	}
	for i := 0; i+1 < len(header); i += 2 {
		request.Header.Add(header[i], header[i+1])
	}
	recorder := httptest.NewRecorder()
	c.f.router.ServeHTTP(recorder, request)
	raw, _ := io.ReadAll(recorder.Body)
	out := response{status: recorder.Code, header: recorder.Header(), raw: string(raw)}
	if len(raw) > 0 && raw[0] == '{' {
		if err := json.Unmarshal(raw, &out.body); err != nil {
			c.f.t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
	return out
}

func (r response) code() string {
	code, _ := r.body["code"].(string)
	return code
}
