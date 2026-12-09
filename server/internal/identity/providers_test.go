package identity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// RFC 7636 appendix B.
const (
	testVerifier  = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	testChallenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
)

// fakeProviders is Google and GitHub in one server. The authorization code is the access token, and names the
// person in people.
type fakeProviders struct {
	people map[string]map[string]any // code → Google userinfo, or GitHub {"user": …, "emails": …}
}

func (f *fakeProviders) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	answer := func(v any) { w.Header().Set("Content-Type", "application/json"); _ = json.NewEncoder(w).Encode(v) }
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch r.URL.Path {
	case "/google/token", "/github/token":
		_ = r.ParseForm()
		if r.Form.Get("client_secret") != "secret" || r.Form.Get("code_verifier") == "" {
			http.Error(w, "bad client", http.StatusUnauthorized)
			return
		}
		answer(map[string]string{"access_token": r.Form.Get("code")})
	case "/google/userinfo":
		answer(f.people[token])
	case "/github/api/user":
		answer(f.people[token]["user"])
	case "/github/api/user/emails":
		answer(f.people[token]["emails"])
	default:
		http.NotFound(w, r)
	}
}

func providerTestServer(t *testing.T, database *db.Database, people map[string]map[string]any) *httpx.Router {
	t.Helper()
	fake := httptest.NewServer(&fakeProviders{people: people})
	t.Cleanup(fake.Close)
	endpoints := LocalProviderEndpoints(fake.URL)
	key := testAppKey
	secret, err := secretbox.EncryptSecret(&key, "secret")
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"google", "github"} {
		if _, err := database.Pool().ExecContext(context.Background(), "INSERT INTO sign_in_providers (provider, "+
			"client_id, client_secret, created_at, updated_at) VALUES ($1, 'client', $2, $3, $3)", provider, secret,
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}
	}
	router := httpx.NewRouter()
	Register(router, NewStore(database), Options{
		Auth:              session.NewAuthenticator(database, session.SecureCookies()),
		RateLimits:        config.Default().RateLimits,
		AppKey:            &key,
		PublicOrigin:      "https://orbit.example",
		ProviderEndpoints: &endpoints,
	})
	return router
}

func setRegistration(t *testing.T, database *db.Database, open bool) {
	t.Helper()
	value := 0
	if open {
		value = 1
	}
	if _, err := database.Pool().ExecContext(context.Background(), "UPDATE instance_settings SET registration_open = $1 "+
		"WHERE id = 1", value); err != nil {
		t.Fatal(err)
	}
}

// runProviderFlow runs start and the callback and returns the callback's Location.
func runProviderFlow(t *testing.T, b *browser, provider, intent, code, redirect string) string {
	t.Helper()
	status, started, _ := b.call("POST", "/api/v1/auth/providers/"+provider+"/start",
		`{"intent":"`+intent+`","code_challenge":"`+testChallenge+`","redirect":"`+redirect+`"}`)
	if status != http.StatusOK {
		t.Fatalf("start: %d %v", status, started)
	}
	authorize, _ := url.Parse(started["authorize_url"].(string))
	if authorize.Query().Get("code_challenge_method") != "S256" || authorize.Query().Get("client_id") != "client" {
		t.Fatalf("authorize URL %s", authorize)
	}
	request := httptest.NewRequest("GET", "/api/v1/auth/providers/"+provider+"/callback?code="+code+"&state="+
		url.QueryEscape(authorize.Query().Get("state")), nil)
	response := httptest.NewRecorder()
	b.router.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("callback: %d", response.Code)
	}
	return response.Header().Get("Location")
}

func handoffOf(t *testing.T, location string) string {
	t.Helper()
	_, query, _ := strings.Cut(location, "#")
	if query == "" {
		_, query, _ = strings.Cut(location, "?")
	}
	values, _ := url.ParseQuery(query)
	if values.Get("handoff") == "" {
		t.Fatalf("no handoff in %s", location)
	}
	return values.Get("handoff")
}

func exchangeHandoff(b *browser, handoff, verifier string) (int, map[string]any) {
	status, body, _ := b.call("POST", "/api/v1/auth/providers/exchange",
		`{"handoff":"`+handoff+`","code_verifier":"`+verifier+`"}`)
	return status, body
}

func google(sub, email string, verified bool) map[string]any {
	return map[string]any{"sub": sub, "email": email, "email_verified": verified, "name": "Ada"}
}

// A verified email links to the account with that email once its password is given; then the subject signs in
// on its own. The handoff is single use and needs the starting verifier.
func TestProviderLinkThenSignIn(t *testing.T) {
	run := func(t *testing.T, database *db.Database) {
		userID := passwordUser(t, database, "ada@example.com")
		if _, err := database.Pool().ExecContext(context.Background(), "UPDATE users SET email_verified_at = 1 WHERE id = $1",
			userID); err != nil {
			t.Fatal(err)
		}
		router := providerTestServer(t, database, map[string]map[string]any{
			"ada": google("g-ada", "Ada@Example.com", true), "unverified": google("g-other", "ada@example.com", false)})
		b := &browser{t: t, router: router}

		handoff := handoffOf(t, runProviderFlow(t, b, "google", "sign_in", "unverified", "web"))
		if status, body := exchangeHandoff(b, handoff, testVerifier); status != http.StatusUnprocessableEntity ||
			body["code"] != "provider_email_unverified" {
			t.Fatalf("an unverified email linked: %d %v", status, body)
		}

		handoff = handoffOf(t, runProviderFlow(t, b, "google", "sign_in", "ada", "web"))
		if status, body := exchangeHandoff(b, handoff, "another-verifier-xxxxxxxxxxxxxxxxxxxxxxxxxxxx"); status != http.StatusBadRequest ||
			body["code"] != "invalid_handoff" {
			t.Fatalf("another verifier: %d %v", status, body)
		}
		if status, _ := exchangeHandoff(b, handoff, testVerifier); status != http.StatusBadRequest {
			t.Fatal("a handoff worked after a wrong verifier")
		}
		handoff = handoffOf(t, runProviderFlow(t, b, "google", "sign_in", "ada", "web"))
		status, challenge := exchangeHandoff(b, handoff, testVerifier)
		if status != http.StatusAccepted || challenge["email"] != "ada@example.com" || challenge["provider"] != "google" {
			t.Fatalf("link challenge: %d %v", status, challenge)
		}
		token := challenge["password_token"].(string)
		if status, body, _ := b.call("POST", "/api/v1/auth/providers/link",
			`{"password_token":"`+token+`","password":"wrong"}`); status != http.StatusUnauthorized {
			t.Fatalf("wrong password: %d %v", status, body)
		}
		if status, body, _ := b.call("POST", "/api/v1/auth/providers/link",
			`{"password_token":"`+token+`","password":"password"}`); status != http.StatusOK || b.cookie == "" {
			t.Fatalf("link: %d %v", status, body)
		}
		if got := connectedAccounts(t, b); got != "google ada@example.com" {
			t.Fatalf("connected accounts: %s", got)
		}

		fresh := &browser{t: t, router: router}
		handoff = handoffOf(t, runProviderFlow(t, fresh, "google", "sign_in", "ada", "web"))
		if status, body := exchangeHandoff(fresh, handoff, testVerifier); status != http.StatusOK || fresh.cookie == "" {
			t.Fatalf("the linked subject: %d %v", status, body)
		}
		if status, body := exchangeHandoff(fresh, handoff, testVerifier); status != http.StatusBadRequest {
			t.Fatalf("a handoff worked twice: %d %v", status, body)
		}
	}
	eachBackend(t, run)
}

// A provider account with an unknown email needs open registration; the new account has no password, and its
// only sign-in method cannot be removed. GitHub reads the primary verified address of /user/emails.
func TestProviderSignUp(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		router := providerTestServer(t, database, map[string]map[string]any{"octo": {
			"user":   map[string]any{"id": 42, "login": "octocat", "name": nil},
			"emails": []any{map[string]any{"email": "old@example.com", "primary": false, "verified": true}, map[string]any{"email": "Octo@Example.com", "primary": true, "verified": true}},
		}})
		b := &browser{t: t, router: router}
		setRegistration(t, database, false)
		handoff := handoffOf(t, runProviderFlow(t, b, "github", "sign_in", "octo", "web"))
		if status, body := exchangeHandoff(b, handoff, testVerifier); status != http.StatusForbidden ||
			body["code"] != "registration_closed" {
			t.Fatalf("closed registration: %d %v", status, body)
		}
		setRegistration(t, database, true)
		// Native: the app's redirect, and the session token in the body.
		location := runProviderFlow(t, b, "github", "sign_in", "octo", AppRedirect)
		if !strings.HasPrefix(location, AppRedirect+"?handoff=") {
			t.Fatalf("native location %s", location)
		}
		native := &browser{t: t, router: router, bearer: "none"}
		status, body := exchangeHandoff(native, handoffOf(t, location), testVerifier)
		user, _ := body["user"].(map[string]any)
		if status != http.StatusOK || body["session_token"] == nil || user["email"] != "octo@example.com" ||
			user["display_name"] != "octocat" || user["has_password"] != false {
			t.Fatalf("sign-up: %d %v", status, body)
		}
		native.bearer = body["session_token"].(string)
		if status, body, _ := native.call("DELETE", "/api/v1/auth/connected-accounts/github", ""); status != http.StatusConflict ||
			body["code"] != "last_sign_in_method" {
			t.Fatalf("the last sign-in method went: %d %v", status, body)
		}
		if got := connectedAccounts(t, native); got != "github octo@example.com" {
			t.Fatalf("connected accounts: %s", got)
		}
	})
}

// eachBackend runs the test on SQLite, and on Postgres when ORBIT_TEST_POSTGRES_URL is set.
func eachBackend(t *testing.T, test func(t *testing.T, database *db.Database)) {
	testdb.EachBackendNamed(t, "go_d1b_prov_", test)
}

// The callback without a known state goes back to the sign-in page; a repeated parameter is a plain 400.
func TestProviderCallbackRefusals(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		router := providerTestServer(t, database, nil)
		for query, want := range map[string]int{"state=unknown&code=x": 303, "": 303, "state=a&state=b": 400} {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest("GET", "/api/v1/auth/providers/google/callback?"+query, nil))
			if response.Code != want {
				t.Fatalf("%q: %d", query, response.Code)
			}
			if want == 303 && response.Header().Get("Location") != "https://orbit.example/login?sign_in_error=provider_expired" {
				t.Fatalf("%q: %s", query, response.Header().Get("Location"))
			}
		}
	})
}

// The authorization URL matches the bytes that Orbit 0.5.1 built.
func TestAuthorizationURLMatchesRust(t *testing.T) {
	client := newProviderClient(nil)
	got, err := client.authorizationURL(context.Background(), "google", providerCredentials{ClientID: "id.apps.googleusercontent.com"},
		"https://orbit.example/api/v1/auth/providers/google/callback", "state-1", "challenge-1", freshForceLogin)
	want := "https://accounts.google.com/o/oauth2/v2/auth?client_id=id.apps.googleusercontent.com" +
		"&redirect_uri=https%3A%2F%2Forbit.example%2Fapi%2Fv1%2Fauth%2Fproviders%2Fgoogle%2Fcallback" +
		"&response_type=code&scope=openid+email+profile&state=state-1&code_challenge=challenge-1" +
		"&code_challenge_method=S256&prompt=select_account&max_age=0"
	if err != nil || got != want {
		t.Fatalf("%s %v", got, err)
	}
	if providerDisplayName(nil, nil) != "Orbit user" || len(providerDisplayName(ptr(strings.Repeat("x", 300)), nil)) != 100 {
		t.Fatal("display name")
	}
	for _, refused := range []string{"https://evil.example", "//evil.example", `/\evil`, "evil", "/a\nb"} {
		if validReturnTo(refused) {
			t.Fatal(refused)
		}
	}
}

func ptr(s string) *string { return &s }

// connectedAccounts is the connected-accounts list as "provider email" lines.
func connectedAccounts(t *testing.T, b *browser) string {
	t.Helper()
	request := httptest.NewRequest("GET", "/api/v1/auth/connected-accounts", nil)
	if b.bearer != "" {
		request.Header.Set("Authorization", "Bearer "+b.bearer)
	}
	request.Header.Set("Cookie", b.cookie)
	response := httptest.NewRecorder()
	b.router.ServeHTTP(response, request)
	var accounts []ConnectedAccount
	if err := json.Unmarshal(response.Body.Bytes(), &accounts); err != nil {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
	var lines []string
	for _, a := range accounts {
		lines = append(lines, string(a.Provider)+" "+*a.Email)
	}
	return strings.Join(lines, "\n")
}
