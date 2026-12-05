package custompages_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/custompages"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

const origin = "https://orbit.test"

// urlCases are the answers of the rust-url 2.5.8 parser of Orbit 0.5.1 (through its create route, 2026-12-04): the
// stored URL, or "" when the route answers 422 validation_failed for url.
var urlCases = []struct{ input, want string }{
	{"https://GRAFANA.example.com:443/a b", "https://grafana.example.com/a%20b"},
	{"  https://Example.COM  ", "https://example.com/"},
	{"https://example.com:8443", "https://example.com:8443/"},
	{"https:example.com/x", "https://example.com/x"},
	{"https:\\\\example.com\\a\\b", "https://example.com/a/b"},
	{"https://example.com/a/./b/../c", "https://example.com/a/c"},
	{"https://example.com/%2e%2E/x", "https://example.com/x"},
	{"https://example.com/a/..", "https://example.com/"},
	{"https://example.com/a/.", "https://example.com/a/"},
	{"https://example.com/..%2e/../x/%2E", "https://example.com/x/"},
	{"https://example.com/ünï?q=ä b'\"<>#frag ment`<>\"", "https://example.com/%C3%BCn%C3%AF?q=%C3%A4%20b%27%22%3C%3E#frag%20ment%60%3C%3E%22"},
	{"https://bücher.example/", "https://xn--bcher-kva.example/"},
	{"https://xn--bcher-kva.example/", "https://xn--bcher-kva.example/"},
	{"https://[::1]:8080/", "https://[::1]:8080/"},
	{"https://[0:0:0:0:0:0:0:1]/", "https://[::1]/"},
	{"https://[::ffff:1.2.3.4]/", "https://[::ffff:102:304]/"},
	{"https://[2001:db8:0:0:1:0:0:1]/", "https://[2001:db8::1:0:0:1]/"},
	{"https://0x7f.1/", "https://127.0.0.1/"},
	{"https://127.1/", "https://127.0.0.1/"},
	{"https://3232235777/", "https://192.168.1.1/"},
	{"https://@example.com/", "https://example.com/"},
	{"https://:@example.com/", "https://example.com/"},
	{"https://example.com/a\tb\nc", "https://example.com/abc"},
	{"https://example.com?x", "https://example.com/?x"},
	{"https://example.com#f", "https://example.com/#f"},
	{"https://ex%41mple.com/", "https://example.com/"},
	{"https://example.com/{}|^`", "https://example.com/%7B%7D|^%60"},
	{"https://example.com:/", "https://example.com/"},
	{"https://example.com:0443/", "https://example.com/"},
	{"https://EXAMPLE.com./p", "https://example.com./p"},
	{"https://example.com/%zz%41?%zz", "https://example.com/%zz%41?%zz"},
	{"https://example.com/a?b?c#d#e", "https://example.com/a?b?c#d#e"},
	{"https://ÉXAMPLE.com/", "https://xn--xample-9ua.com/"},
	{"https://a.b.c.d.e/", "https://a.b.c.d.e/"},
	{"https://1.2.3.4.5/", ""},
	{"https://example.com/" + strings.Repeat("x", 2000) + "", "https://example.com/" + strings.Repeat("x", 2000) + ""},
	{"https://example.com/" + strings.Repeat("x", 2040) + "", ""},
	{"https://foo.0x/", ""},
	{"https://example.com/%2e/", "https://example.com/"},
	{"https://example.com//a//b", "https://example.com//a//b"},
	{"https://example.com\\\\\\a", "https://example.com///a"},
	{"HTTPS://Example.com/", "https://example.com/"},
	{"https://user@example.com", ""},
	{"https://:pw@example.com", ""},
	{"https://a:b@example.com", ""},
	{"http://example.com", ""},
	{"javascript:alert(1)", ""},
	{"/relative", ""},
	{"https://", ""},
	{"https:///", ""},
	{"https://exa mple.com", ""},
	{"https://example.com:99999", ""},
	{"https://[::1", ""},
	{"https://256.256.256.256/", ""},
	{"https://xn--/", ""},
	{"https://a<b.com", ""},
	{"https://example.com:12a/", ""},
	{"https://[1:2:3:4:5:6:7:8:9]/", ""},
	{"https://0x100000000/", ""},
	{"ftp://example.com", ""},
	{"https://%zz/", ""},
	{"https://exa%00mple.com/", ""},
	{"", ""},
	{"   ", ""},
	{"https://@/", ""},
	{"https://example.com/" + strings.Repeat("x", 2040) + "yyyyyyyy", ""},
}

func TestHTTPSURLMatchesRustURL(t *testing.T) {
	for _, c := range urlCases {
		got, ok := custompages.HTTPSURL(c.input)
		if !ok {
			got = ""
		}
		if got != c.want {
			t.Errorf("HTTPSURL(%q) = %q, want %q", c.input, got, c.want)
		}
	}
}

type client struct {
	t      *testing.T
	router *httpx.Router
	token  string
}

func (c client) call(method, path, body string) (int, map[string]any) {
	c.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		request.Header.Set("Authorization", "Bearer "+c.token)
	}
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

type fixture struct {
	database                             *db.Database
	store                                *custompages.Store
	auth                                 *session.Authenticator
	owner, admin, member, guest, outside client
	base, foreign                        string
}

// setup is a workspace with an owner, an admin, a member and a guest, and an outsider who owns another workspace.
// The saved policy is listed with grafana and board, as the original fixture saved it; environment overrides it.
func setup(t *testing.T, database *db.Database, environment *config.FramePolicy) fixture {
	router := httpx.NewRouter()
	auth := session.NewAuthenticator(database, session.SecureCookies())
	store := custompages.NewStore(database, environment, origin)
	custompages.Register(router, auth, store)
	user := func(email string) (id.ID, client) {
		userID := testdb.User(t, database, email)
		return userID, client{t, router, testdb.Session(t, database, userID)}
	}
	ownerID, owner := user("owner@example.com")
	workspaceID := testdb.Workspace(t, database, ownerID, "Acme")
	f := fixture{database: database, store: store, auth: auth, owner: owner,
		base: "/api/v1/workspaces/" + workspaceID.String() + "/custom-pages"}
	for role, c := range map[string]*client{"admin": &f.admin, "member": &f.member, "guest": &f.guest} {
		userID, cl := user(role + "@example.com")
		testdb.Member(t, database, workspaceID, userID, role)
		*c = cl
	}
	outsiderID, outsider := user("outsider@example.com")
	f.outside = outsider
	f.foreign = "/api/v1/workspaces/" + testdb.Workspace(t, database, outsiderID, "Foreign").String() + "/custom-pages"
	f.setPolicy("listed", "https://grafana.example.com\nhttps://BOARD.example.com:443/")
	return f
}

// setPolicy saves the instance policy as Admin does (the route is D1's).
func (f fixture) setPolicy(mode, origins string) {
	if _, err := f.database.Pool().ExecContext(context.Background(),
		"UPDATE instance_settings SET custom_page_mode = $1, frame_origins = $2 WHERE id = 1", mode, origins); err != nil {
		panic(err)
	}
}

func (f fixture) create(c client, body string) map[string]any {
	f.owner.t.Helper()
	status, page := c.call("POST", f.base, body)
	if status != http.StatusCreated {
		f.owner.t.Fatalf("create %s: %d %v", body, status, page)
	}
	return page
}

func slugs(list map[string]any) []string {
	var out []string
	for _, item := range list["items"].([]any) {
		out = append(out, item.(map[string]any)["slug"].(string))
	}
	return out
}

func codeOf(t *testing.T, status int, body map[string]any, wantStatus int, wantCode string) {
	t.Helper()
	if status != wantStatus || body["code"] != wantCode {
		t.Fatalf("got %d %v, want %d %s", status, body, wantStatus, wantCode)
	}
}

func TestAdminsAddChangeAndRemovePages(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database, nil)
		_, list := f.owner.call("GET", f.base, "")
		if policy, _ := json.Marshal(list["policy"]); string(policy) !=
			`{"mode":"listed","origins":["https://grafana.example.com","https://board.example.com"]}` || list["can_manage"] != true {
			t.Fatalf("list: %v", list)
		}
		deploys := f.create(f.owner, `{"slug":"deploys","name":"  Deploys  ","icon":"🚀","url":"https://GRAFANA.example.com:443/d/abc?orgId=1"}`)
		if deploys["name"] != "Deploys" || deploys["url"] != "https://grafana.example.com/d/abc?orgId=1" || deploys["version"] != 0.0 {
			t.Fatalf("create: %v", deploys)
		}
		f.create(f.owner, `{"slug":"board","name":"board","url":"https://board.example.com"}`)
		_, list = f.owner.call("GET", f.base, "")
		if got := strings.Join(slugs(list), " "); got != "board deploys" {
			t.Fatalf("order by lower(name): %s", got)
		}
		page := f.base + "/" + deploys["id"].(string)
		status, updated := f.owner.call("PATCH", page, `{"expected_version":0,"slug":"ship","icon":null,"admins_only":true}`)
		if status != http.StatusOK || updated["slug"] != "ship" || updated["icon"] != nil || updated["admins_only"] != true ||
			updated["version"] != 1.0 || updated["url"] != deploys["url"] {
			t.Fatalf("update: %d %v", status, updated)
		}
		status, conflict := f.owner.call("PATCH", page, `{"expected_version":0,"name":"Stale"}`)
		codeOf(t, status, conflict, http.StatusConflict, "conflict")
		if current := conflict["conflict"].(map[string]any)["current"].(map[string]any); current["slug"] != "ship" {
			t.Fatalf("conflict current: %v", conflict)
		}
		status, taken := f.owner.call("PATCH", page, `{"expected_version":1,"slug":"board"}`)
		codeOf(t, status, taken, http.StatusConflict, "custom_page_slug_taken")
		status, taken = f.owner.call("POST", f.base, `{"slug":"board","name":"B","url":"https://board.example.com"}`)
		codeOf(t, status, taken, http.StatusConflict, "custom_page_slug_taken")
		if status, _ := f.owner.call("DELETE", page+"?expected_version=1", ""); status != http.StatusNoContent {
			t.Fatalf("delete: %d", status)
		}
		status, gone := f.owner.call("DELETE", page+"?expected_version=1", "")
		codeOf(t, status, gone, http.StatusNotFound, "custom_page_not_found")
		_, list = f.owner.call("GET", f.base, "")
		if got := strings.Join(slugs(list), " "); got != "board" {
			t.Fatalf("after delete: %s", got)
		}
		var audits int64
		if err := database.Pool().QueryRow("SELECT COUNT(*) FROM audit_events WHERE resource_type = 'custom_page'").
			Scan(&audits); err != nil || audits != 4 {
			t.Fatalf("audit rows: %d %v", audits, err)
		}
	})
}

func TestMembersSeeSharedPagesOnly(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database, nil)
		shared := f.create(f.owner, `{"slug":"kpis","name":"KPIs","url":"https://grafana.example.com/kpi"}`)
		f.create(f.admin, `{"slug":"oncall","name":"On-call","url":"https://grafana.example.com/oncall","admins_only":true}`)
		_, list := f.member.call("GET", f.base, "")
		if policy, _ := json.Marshal(list["policy"]); strings.Join(slugs(list), " ") != "kpis" || list["can_manage"] != false ||
			string(policy) != `{"mode":"listed","origins":[]}` {
			t.Fatalf("member list: %v", list)
		}
		if _, list := f.admin.call("GET", f.base, ""); strings.Join(slugs(list), " ") != "kpis oncall" {
			t.Fatalf("admin list: %v", list)
		}
		page := f.base + "/" + shared["id"].(string)
		for _, call := range [][3]string{
			{"POST", f.base, `{"slug":"mine","name":"Mine","url":"https://grafana.example.com"}`},
			{"PATCH", page, `{"expected_version":0,"name":"Mine"}`},
			{"DELETE", page + "?expected_version=0", ""},
		} {
			status, problem := f.member.call(call[0], call[1], call[2])
			codeOf(t, status, problem, http.StatusForbidden, "workspace_action_forbidden")
			status, problem = f.guest.call(call[0], call[1], call[2])
			codeOf(t, status, problem, http.StatusNotFound, "custom_page_not_found")
		}
		status, problem := f.guest.call("GET", f.base, "")
		codeOf(t, status, problem, http.StatusNotFound, "custom_page_not_found")
		// An admin of another workspace reaches the page neither directly nor under their own workspace.
		status, problem = f.outside.call("GET", f.base, "")
		codeOf(t, status, problem, http.StatusNotFound, "custom_page_not_found")
		status, problem = f.outside.call("PATCH", f.foreign+"/"+shared["id"].(string), `{"expected_version":0,"name":"Hijacked"}`)
		codeOf(t, status, problem, http.StatusNotFound, "custom_page_not_found")
	})
}

func TestThePolicyDecidesWhichURLsArePagesAndWhichAreFramed(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database, nil)
		kpis := f.create(f.owner, `{"slug":"kpis","name":"KPIs","url":"https://grafana.example.com/"}`)
		for url, detail := range map[string]string{
			"https://status.example.com/":            "The URL's origin is not an allowed custom page origin. Ask the server administrator to add it in Admin.",
			"https://grafana.example.com:8443/":      "The URL's origin is not an allowed custom page origin. Ask the server administrator to add it in Admin.",
			"https://grafana.example.com.evil.test/": "The URL's origin is not an allowed custom page origin. Ask the server administrator to add it in Admin.",
		} {
			status, problem := f.owner.call("POST", f.base, `{"slug":"x","name":"X","url":"`+url+`"}`)
			codeOf(t, status, problem, http.StatusUnprocessableEntity, "custom_page_origin_not_allowed")
			if problem["detail"] != detail {
				t.Fatalf("%s: %v", url, problem)
			}
		}
		// A page whose origin left the list stays, but the app does not frame it.
		f.setPolicy("listed", "https://status.example.com")
		f.create(f.owner, `{"slug":"status","name":"Status","url":"https://status.example.com/"}`)
		_, list := f.owner.call("GET", f.base, "")
		if blocked, _ := json.Marshal(list["blocked"]); string(blocked) != `["`+kpis["id"].(string)+`"]` {
			t.Fatalf("blocked: %v", list)
		}
		// Any https site, but never Orbit itself.
		f.setPolicy("any", "https://status.example.com")
		f.create(f.owner, `{"slug":"docs","name":"Docs","url":"https://docs.other.test/"}`)
		_, list = f.owner.call("GET", f.base, "")
		if policy, _ := json.Marshal(list["policy"]); string(policy) != `{"mode":"any","origins":[]}` || len(list["blocked"].([]any)) != 0 {
			t.Fatalf("any: %v", list)
		}
		for _, own := range []string{origin + "/settings", "https://ORBIT.test:443/"} {
			status, problem := f.owner.call("POST", f.base, `{"slug":"self","name":"Self","url":"`+own+`"}`)
			codeOf(t, status, problem, http.StatusUnprocessableEntity, "custom_page_origin_not_allowed")
			if problem["detail"] != "A custom page cannot show Orbit itself." {
				t.Fatalf("%s: %v", own, problem)
			}
		}
		// Off: no pages show, and none can be added.
		f.setPolicy("off", "https://status.example.com")
		_, list = f.owner.call("GET", f.base, "")
		if len(list["items"].([]any)) != 0 || list["policy"].(map[string]any)["mode"] != "off" {
			t.Fatalf("off: %v", list)
		}
		status, problem := f.owner.call("POST", f.base, `{"slug":"more","name":"More","url":"https://status.example.com/"}`)
		codeOf(t, status, problem, http.StatusUnprocessableEntity, "custom_page_origin_not_allowed")
		if problem["detail"] != "Custom pages are off on this server." {
			t.Fatalf("off detail: %v", problem)
		}
	})
}

func TestOrbitFrameOriginsReplacesTheSavedPolicy(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database, &config.FramePolicy{Mode: "listed", Origins: []string{"https://env.example.com"}})
		_, list := f.owner.call("GET", f.base, "")
		if policy, _ := json.Marshal(list["policy"]); string(policy) != `{"mode":"listed","origins":["https://env.example.com"]}` {
			t.Fatalf("policy: %v", list)
		}
		f.create(f.owner, `{"slug":"env","name":"Env","url":"https://env.example.com/"}`)
		status, problem := f.owner.call("POST", f.base, `{"slug":"saved","name":"Saved","url":"https://grafana.example.com/"}`)
		codeOf(t, status, problem, http.StatusUnprocessableEntity, "custom_page_origin_not_allowed")
	})
}

// The app's document frames only the origins of the pages that the signed-in user sees, so a user never learns
// another workspace's hosts and an injected iframe can load nothing else.
func TestTheDocumentFramesTheOriginsOfThePagesTheUserSees(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database, nil)
		f.setPolicy("any", "")
		f.create(f.owner, `{"slug":"kpis","name":"KPIs","url":"https://grafana.example.com/kpi"}`)
		f.create(f.owner, `{"slug":"kpis-2","name":"KPIs 2","url":"https://grafana.example.com/other"}`)
		f.create(f.owner, `{"slug":"oncall","name":"On-call","url":"https://oncall.example.com:8443/","admins_only":true}`)
		if status, page := f.outside.call("POST", f.foreign, `{"slug":"foreign","name":"Foreign","url":"https://foreign.example.com/"}`); status != http.StatusCreated {
			t.Fatalf("outsider: %d %v", status, page)
		}
		sources := f.store.FrameSources(f.auth)
		frameSrc := func(c client) string {
			request := httptest.NewRequest("GET", "/", nil)
			if c.token != "" {
				request.Header.Set("Cookie", session.SecureCookies().CookieName()+"="+c.token)
			}
			origins, err := sources(request)
			if err != nil {
				t.Fatal(err)
			}
			return strings.Join(origins, " ")
		}
		for name, c := range map[string]client{"owner": f.owner, "member": f.member, "guest": f.guest,
			"outsider": f.outside, "signed out": {}} {
			want := map[string]string{"owner": "https://grafana.example.com https://oncall.example.com:8443",
				"member": "https://grafana.example.com", "outsider": "https://foreign.example.com"}[name]
			if got := frameSrc(c); got != want {
				t.Errorf("%s: %q, want %q", name, got, want)
			}
		}
		f.setPolicy("listed", "https://oncall.example.com:8443")
		if got := frameSrc(f.owner); got != "https://oncall.example.com:8443" {
			t.Errorf("listed: %q", got)
		}
		f.setPolicy("off", "https://oncall.example.com:8443")
		if got := frameSrc(f.owner); got != "" {
			t.Errorf("off: %q", got)
		}
	})
}

func TestAWorkspaceHasAtMostFiftyPages(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database, nil)
		pages := make([]custompages.NewPage, 0, 52)
		for n := range 52 {
			pages = append(pages, custompages.NewPage{Slug: "p" + strings.Repeat("x", n%3) + string(rune('a'+n%26)) +
				string(rune('a'+n/26)), Name: "P", URL: "https://grafana.example.com/"})
		}
		pages[1].Slug = pages[0].Slug // the same address is skipped, as a second import of an archive is
		var ownerID id.ID
		if err := database.Pool().QueryRow("SELECT id FROM users WHERE email = 'owner@example.com'").Scan(&ownerID); err != nil {
			t.Fatal(err)
		}
		workspaceID, _ := id.Parse(strings.Split(f.base, "/")[4])
		created, err := f.store.Import(context.Background(), workspaceID, ownerID, pages[:49], timestamp.Now())
		if err != nil || created != 48 {
			t.Fatalf("import: %d %v", created, err)
		}
		f.create(f.owner, `{"slug":"last","name":"P","url":"https://grafana.example.com/"}`)
		f.create(f.owner, `{"slug":"last-2","name":"P","url":"https://grafana.example.com/"}`)
		status, problem := f.owner.call("POST", f.base, `{"slug":"p50","name":"P","url":"https://grafana.example.com/"}`)
		codeOf(t, status, problem, http.StatusConflict, "custom_page_limit")
		if created, err := f.store.Import(context.Background(), workspaceID, ownerID, pages[49:], timestamp.Now()); err != nil || created != 0 {
			t.Fatalf("import into a full workspace: %d %v", created, err)
		}
	})
}

func TestAnImportedPageIsCheckedAsTheRoutesCheckIt(t *testing.T) {
	blank, long := " ", strings.Repeat("i", 65)
	page, ok := custompages.Checked("deploys", " Deploys ", &blank, "https://Grafana.example.com/d", true)
	if !ok || page.Name != "Deploys" || page.Icon != nil || page.URL != "https://grafana.example.com/d" {
		t.Fatalf("%v %v", page, ok)
	}
	if _, ok := custompages.Checked("a", "A", nil, "https://other.example.com/", false); !ok {
		t.Fatal("a page whose origin is not allowed here is kept")
	}
	for _, c := range []struct {
		slug, name string
		icon       *string
		url        string
	}{
		{"Deploys", "Deploys", nil, "https://a.example.com/"}, {"a--b", "Deploys", nil, "https://a.example.com/"},
		{"deploys", "  ", nil, "https://a.example.com/"}, {"deploys", strings.Repeat("n", 61), nil, "https://a.example.com/"},
		{"deploys", "Deploys", &long, "https://a.example.com/"}, {"deploys", "Deploys", nil, "http://a.example.com/"},
		{"deploys", "Deploys", nil, "javascript:alert(1)"}, {"deploys", "Deploys", nil, "https://user:secret@a.example.com/"},
	} {
		if _, ok := custompages.Checked(c.slug, c.name, c.icon, c.url, false); ok {
			t.Errorf("%v passed", c)
		}
	}
}
