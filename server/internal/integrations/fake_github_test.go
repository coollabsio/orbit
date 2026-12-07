package integrations_test

// A local fake of github.com and api.github.com, plus a workspace fixture whose GitHub App
// points at it.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/github"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/integrations"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

const origin = "https://orbit.test"

var key = func() [32]byte {
	var k [32]byte
	for i := range k {
		k[i] = 7
	}
	return k
}()

type obj = map[string]any

type githubUser struct {
	id    int64
	login string
}

type reply struct {
	status int
	body   any
}

// apiRequest is one API request the fake saw: method, path with query, Authorization header, JSON body.
type apiRequest struct {
	method, path, auth string
	body               any
}

// fakeState is FakeState: what the fake answers and what it saw.
type fakeState struct {
	conversion    any
	codes         map[string]githubUser
	tokens        map[string]githubUser
	validRefresh  map[string]bool
	refreshUsers  map[string]githubUser
	refreshCalls  int
	tokenReply    *reply
	refreshDelay  time.Duration
	tokenForms    []url.Values
	issued        int
	expiring      bool
	api           map[[2]string]reply
	graphql       []graphqlAnswer
	graphqlAccept []string
	apiRequests   []apiRequest
}

type graphqlAnswer struct {
	needle string
	body   any
}

type fakeGithub struct {
	base *url.URL
	mu   sync.Mutex
	s    fakeState
}

func startFakeGithub(t *testing.T) *fakeGithub {
	f := &fakeGithub{s: fakeState{
		codes: map[string]githubUser{}, tokens: map[string]githubUser{}, validRefresh: map[string]bool{},
		refreshUsers: map[string]githubUser{}, api: map[[2]string]reply{}, expiring: true,
	}}
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	f.base, _ = url.Parse(server.URL + "/")
	return f
}

// with runs change under the fake's lock.
func (f *fakeGithub) with(change func(s *fakeState)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(&f.s)
}

func (f *fakeGithub) grant(token string, user githubUser) {
	f.with(func(s *fakeState) { s.tokens[token] = user })
}

// graphqlAnswer answers GraphQL queries that contain needle with {"data": data}.
func (f *fakeGithub) graphqlData(needle string, data any) {
	f.with(func(s *fakeState) { s.graphql = append(s.graphql, graphqlAnswer{needle, obj{"data": data}}) })
}

func (f *fakeGithub) respond(method, path string, status int, body any) {
	f.with(func(s *fakeState) { s.api[[2]string{method, path}] = reply{status, body} })
}

func (f *fakeGithub) requests() []apiRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]apiRequest(nil), f.s.apiRequests...)
}

// graphqlRequests are the GraphQL requests seen so far: (query, variables).
func (f *fakeGithub) graphqlRequests() [][2]any {
	var out [][2]any
	for _, request := range f.requests() {
		if request.path == "graphql" {
			query, _ := at(request.body, "query").(string)
			out = append(out, [2]any{query, at(request.body, "variables")})
		}
	}
	return out
}

// countGraphql is the number of GraphQL requests whose query contains needle.
func (f *fakeGithub) countGraphql(needle string) int {
	n := 0
	for _, request := range f.graphqlRequests() {
		if strings.Contains(request[0].(string), needle) {
			n++
		}
	}
	return n
}

// variables are the variables of the first GraphQL request whose query contains needle.
func (f *fakeGithub) variables(t *testing.T, needle string) any {
	t.Helper()
	for _, request := range f.graphqlRequests() {
		if strings.Contains(request[0].(string), needle) {
			return request[1]
		}
	}
	t.Fatalf("no GraphQL request with %q", needle)
	return nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (f *fakeGithub) serve(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	switch {
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/github/api/app-manifests/") &&
		strings.HasSuffix(path, "/conversions") && strings.Count(path, "/") == 5:
		code := strings.TrimSuffix(strings.TrimPrefix(path, "/github/api/app-manifests/"), "/conversions")
		f.mu.Lock()
		body := f.s.conversion
		f.mu.Unlock()
		if code == "bad" || body == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusCreated, body)
	case r.Method == http.MethodPost && path == "/github/web/login/oauth/access_token":
		f.oauthToken(w, r)
	case r.Method == http.MethodGet && path == "/github/api/user":
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		f.mu.Lock()
		user, ok := f.s.tokens[token]
		f.mu.Unlock()
		if !ok || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			writeJSON(w, http.StatusUnauthorized, obj{"message": "Bad credentials"})
			return
		}
		writeJSON(w, http.StatusOK, obj{"id": user.id, "login": user.login,
			"avatar_url": "https://avatars.test/" + user.login})
	default:
		f.api(w, r)
	}
}

func (f *fakeGithub) oauthToken(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	form := r.PostForm
	refreshing := form.Get("grant_type") == "refresh_token"
	f.mu.Lock()
	f.s.tokenForms = append(f.s.tokenForms, form)
	if refreshing {
		f.s.refreshCalls++
	}
	delay, tokenReply := f.s.refreshDelay, f.s.tokenReply
	f.mu.Unlock()
	if tokenReply != nil && refreshing {
		writeJSON(w, tokenReply.status, tokenReply.body)
		return
	}
	if refreshing && delay > 0 {
		time.Sleep(delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var (
		user githubUser
		ok   bool
	)
	if refreshing {
		old := form.Get("refresh_token")
		if !f.s.validRefresh[old] {
			writeJSON(w, http.StatusOK, obj{"error": "bad_refresh_token"})
			return
		}
		delete(f.s.validRefresh, old)
		user, ok = f.s.refreshUsers[old]
	} else {
		user, ok = f.s.codes[form.Get("code")]
	}
	if !ok {
		writeJSON(w, http.StatusOK, obj{"error": "bad_verification_code"})
		return
	}
	f.s.issued++
	access, refresh := fmt.Sprintf("ghu_%d", f.s.issued), fmt.Sprintf("ghr_%d", f.s.issued)
	f.s.tokens[access] = user
	if !f.s.expiring {
		writeJSON(w, http.StatusOK, obj{"access_token": access, "token_type": "bearer", "scope": ""})
		return
	}
	f.s.validRefresh[refresh] = true
	f.s.refreshUsers[refresh] = user
	writeJSON(w, http.StatusOK, obj{"access_token": access, "token_type": "bearer", "scope": "", "expires_in": 28800,
		"refresh_token": refresh, "refresh_token_expires_in": 15897600})
}

func (f *fakeGithub) api(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	raw, _ := io.ReadAll(r.Body)
	var body any
	_ = json.Unmarshal(raw, &body)
	path, ok := strings.CutPrefix(r.URL.EscapedPath(), "/github/api/")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	withQuery := path
	if r.URL.RawQuery != "" {
		withQuery += "?" + r.URL.RawQuery
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	query, _ := at(body, "query").(string)
	_, known := f.s.tokens[strings.TrimPrefix(auth, "Bearer ")]
	known = known || auth == ""
	f.s.apiRequests = append(f.s.apiRequests, apiRequest{r.Method, withQuery, auth, body})
	if !known {
		writeJSON(w, http.StatusUnauthorized, obj{"message": "Bad credentials"})
		return
	}
	if path == "graphql" {
		f.s.graphqlAccept = append(f.s.graphqlAccept, r.Header.Get("Accept"))
		// Answers for one needle are used in order; the last one stays for every later request.
		var matching []int
		for index, answer := range f.s.graphql {
			if strings.Contains(query, answer.needle) {
				matching = append(matching, index)
			}
		}
		switch len(matching) {
		case 0:
			writeJSON(w, http.StatusOK, obj{"errors": []any{obj{"type": "NOT_FOUND", "message": "no fake answer"}}})
		case 1:
			writeJSON(w, http.StatusOK, f.s.graphql[matching[0]].body)
		default:
			answer := f.s.graphql[matching[0]]
			f.s.graphql = append(f.s.graphql[:matching[0]], f.s.graphql[matching[0]+1:]...)
			writeJSON(w, http.StatusOK, answer.body)
		}
		return
	}
	answer, ok := f.s.api[[2]string{r.Method, withQuery}]
	if !ok {
		answer, ok = f.s.api[[2]string{r.Method, path}]
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, obj{"message": "Not Found"})
		return
	}
	writeJSON(w, answer.status, answer.body)
}

// fixture is GithubFixture: a workspace (owner + project) with a router whose GitHub endpoints point at a fake.
type fixture struct {
	t         *testing.T
	db        *db.Database
	github    *fakeGithub
	service   *github.Service
	tasks     *tasks.Store
	tokens    *apitokens.Store
	router    *httpx.Router
	user      id.ID
	workspace id.ID
	project   id.ID
	cookie    string
}

func encrypt(t *testing.T, value string) []byte {
	t.Helper()
	sealed, err := secretbox.EncryptSecret(&key, value)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func decrypt(t *testing.T, value []byte) string {
	t.Helper()
	plain, err := secretbox.DecryptSecret(&key, value)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

func cookieFor(token string) string { return session.SecureCookies().CookieName() + "=" + token }

// newRouter is integration_router with the given app key and public origin.
func newRouter(database *db.Database, appKey *[32]byte, endpoints github.Endpoints, publicOrigin string,
	development bool) (*httpx.Router, *github.Service) {
	router := httpx.NewRouter()
	service := github.NewService(database, appKey, github.NewClient(endpoints), publicOrigin)
	integrations.Register(router, integrations.Options{
		Auth:               session.NewAuthenticator(database, session.SecureCookies()),
		Tasks:              tasks.NewStore(database),
		Tokens:             apitokens.NewStore(database),
		Github:             service,
		AllowRequestOrigin: development,
		NativeRedirects:    []string{"exp://127.0.0.1:8081/--/auth/callback"},
	})
	return router, service
}

func newFixture(t *testing.T, database *db.Database) *fixture {
	t.Helper()
	f := &fixture{t: t, db: database, github: startFakeGithub(t), tasks: tasks.NewStore(database),
		tokens: apitokens.NewStore(database)}
	f.user = testdb.User(t, database, "owner@example.com")
	f.workspace = testdb.Workspace(t, database, f.user, "Orbit")
	project, err := f.tasks.CreateProject(context.Background(), f.workspace, f.user, "General", "GEN", "#7c3aed", false,
		"setup", timestamp.Now())
	if err != nil {
		t.Fatal(err)
	}
	f.project = project.ID
	f.cookie = cookieFor(testdb.Session(t, database, f.user))
	f.router, f.service = newRouter(database, &key, github.Local(f.github.base), origin, false)
	return f
}

// secondServer is another server on the same database: its own process-local refresh locks.
func (f *fixture) secondServer() *github.Service {
	return github.NewService(f.db, &key, github.NewClient(github.Local(f.github.base)), origin)
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Pool().ExecContext(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *fixture) scalar(dst any, query string, args ...any) {
	f.t.Helper()
	if err := f.db.Pool().QueryRowContext(context.Background(), query, args...).Scan(dst); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *fixture) count(query string, args ...any) int64 {
	f.t.Helper()
	var n int64
	f.scalar(&n, query, args...)
	return n
}

// seedApp stores the workspace's GitHub App (id 77, webhook secret "hook-secret"), installation 1234 and the
// project linked to acme/repo with label "Orbit". client false seeds an app from before PR review.
func (f *fixture) seedApp(client bool) {
	f.t.Helper()
	var clientID, clientSecret, callback any
	if client {
		clientID, clientSecret, callback = "Iv1.abc", encrypt(f.t, "s3cret"), origin
	}
	f.exec("INSERT INTO github_apps (workspace_id, app_id, slug, private_key_encrypted, webhook_secret_encrypted, "+
		"created_at, client_id, client_secret_encrypted, callback_origin) VALUES ($1, 77, 'orbit-test', $2, $3, 0, $4, $5, $6)",
		f.workspace.String(), encrypt(f.t, "private-key"), encrypt(f.t, "hook-secret"), clientID, clientSecret, callback)
	f.exec("INSERT INTO github_installations (installation_id, workspace_id, account_login) VALUES (1234, $1, 'acme')",
		f.workspace.String())
	f.exec("INSERT INTO github_installation_repositories (installation_id, repository) VALUES (1234, 'acme/repo')")
	f.exec("INSERT INTO github_project_connections (project_id, workspace_id, installation_id, repository, label) "+
		"VALUES ($1, $2, 1234, 'acme/repo', 'Orbit')", f.project.String(), f.workspace.String())
}

// addMember adds a workspace member (role member) and returns their id and session cookie.
func (f *fixture) addMember(email string) (id.ID, string) {
	member := testdb.User(f.t, f.db, email)
	testdb.Member(f.t, f.db, f.workspace, member, "member")
	return member, cookieFor(testdb.Session(f.t, f.db, member))
}

// outsider is a user outside the workspace and their session cookie.
func (f *fixture) outsider() string {
	return cookieFor(testdb.Session(f.t, f.db, testdb.User(f.t, f.db, "out@example.com")))
}

// connect stores a GitHub connection for user directly (token access, optional refresh token and expiry).
func (f *fixture) connect(user id.ID, account githubUser, access string, refresh *string, accessExpiresAt *int64) {
	f.t.Helper()
	var refreshEncrypted, refreshExpires any
	if refresh != nil {
		refreshEncrypted, refreshExpires = encrypt(f.t, *refresh), timestamp.Now().Int64()+86_400_000
	}
	var accessExpires any
	if accessExpiresAt != nil {
		accessExpires = *accessExpiresAt
	}
	f.exec("INSERT INTO github_user_connections (workspace_id, user_id, github_user_id, login, access_token_encrypted, "+
		"access_expires_at, refresh_token_encrypted, refresh_expires_at, broken, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 0, 0, 0)", f.workspace.String(), user.String(), account.id, account.login,
		encrypt(f.t, access), accessExpires, refreshEncrypted, refreshExpires)
	f.github.grant(access, account)
	if refresh != nil {
		f.github.with(func(s *fakeState) {
			s.validRefresh[*refresh] = true
			s.refreshUsers[*refresh] = account
		})
	}
}

// response is a recorded response: status, Location and the JSON body (nil when empty or not JSON).
type response struct {
	status   int
	location string
	body     any
	raw      string
}

func serve(t *testing.T, router http.Handler, request *http.Request) response {
	t.Helper()
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	var body any
	_ = json.Unmarshal(recorder.Body.Bytes(), &body)
	return response{recorder.Code, recorder.Header().Get("Location"), body, recorder.Body.String()}
}

func (f *fixture) sendTo(router http.Handler, method, path, cookie string, body any) response {
	f.t.Helper()
	var reader io.Reader = http.NoBody
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	request := httptest.NewRequest(method, path, reader)
	if cookie != "" {
		request.Header.Set("Cookie", cookie)
	}
	request.Header.Set("Origin", origin)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return serve(f.t, router, request)
}

func (f *fixture) send(method, path, cookie string, body any) response {
	f.t.Helper()
	return f.sendTo(f.router, method, path, cookie, body)
}

func (f *fixture) get(path string) response {
	f.t.Helper()
	return f.send("GET", path, f.cookie, nil)
}

// webhookRequest is a GitHub delivery for app 77. signed false sends a wrong signature; delivery "" sends no
// delivery id.
func webhookRequest(event, delivery string, body any, signed bool) *http.Request {
	return webhookRequestWith("hook-secret", event, delivery, body, signed)
}

// webhookRequestWith is webhookRequest signed with secret.
func webhookRequestWith(secret, event, delivery string, body any, signed bool) *http.Request {
	raw, _ := json.Marshal(body)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(raw)
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !signed {
		signature = "sha256=invalid"
	}
	request := httptest.NewRequest("POST", "/api/v1/integrations/github/webhook", bytes.NewReader(raw))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-GitHub-Event", event)
	if delivery != "" {
		request.Header.Set("X-GitHub-Delivery", delivery)
	}
	request.Header.Set("X-Hub-Signature-256", signature)
	request.Header.Set("X-GitHub-Hook-Installation-Target-Type", "integration")
	request.Header.Set("X-GitHub-Hook-Installation-Target-ID", "77")
	return request
}

func (f *fixture) webhook(event, delivery string, body any) response {
	f.t.Helper()
	return serve(f.t, f.router, webhookRequest(event, delivery, body, true))
}

func (f *fixture) ws() string { return f.workspace.String() }

func (f *fixture) me() string { return "/api/v1/workspaces/" + f.ws() + "/github/me" }

// at walks a decoded JSON value by object keys and array indexes; nil when a step is missing.
func at(value any, path ...any) any {
	for _, step := range path {
		switch s := step.(type) {
		case string:
			object, ok := value.(map[string]any)
			if !ok {
				return nil
			}
			value = object[s]
		case int:
			array, ok := value.([]any)
			if !ok || s >= len(array) {
				return nil
			}
			value = array[s]
		}
	}
	return value
}

func str(value any) string {
	s, _ := value.(string)
	return s
}

func length(value any) int {
	array, _ := value.([]any)
	return len(array)
}

// queryParam is the first value of name in the query of rawURL.
func queryParam(rawURL, name string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return parsed.Query().Get(name)
}

func ptr[T any](value T) *T { return &value }

// jsonEqual compares a decoded value with an expected one through JSON.
func jsonEqual(got, want any) bool {
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	var x, y any
	_ = json.Unmarshal(a, &x)
	_ = json.Unmarshal(b, &y)
	c, _ := json.Marshal(x)
	d, _ := json.Marshal(y)
	return bytes.Equal(c, d)
}

func each(t *testing.T, test func(t *testing.T, f *fixture)) {
	t.Helper()
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) { test(t, newFixture(t, database)) })
}
