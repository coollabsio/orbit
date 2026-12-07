package identity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// rustPasswordHash is a hash of "password" that Orbit 0.5.1 made (dev seed).
const rustPasswordHash = "$argon2id$v=19$m=19456,t=2,p=1$WUH9bzy7j6QyIqQ+iO+WUA$E+J7gy74Md7ZnwnccCH7oMqGdoj/u2SDc5QLvOzKMpA"

var testAppKey = [32]byte{1, 2, 3, 4, 5, 6, 7, 8, 9}

// server is one Orbit server's auth routes on the test database; two of them share the database like two
// servers behind a load balancer.
func server(database *db.Database) *httpx.Router {
	router := httpx.NewRouter()
	key := testAppKey
	Register(router, NewStore(database), Options{
		Auth:         session.NewAuthenticator(database, session.SecureCookies()),
		RateLimits:   config.Default().RateLimits,
		AppKey:       &key,
		PublicOrigin: "https://orbit.example",
	})
	return router
}

// browser keeps the session cookie between calls, like a browser on the web app's origin.
type browser struct {
	t      *testing.T
	router *httpx.Router
	cookie string
	bearer string
}

func (b *browser) call(method, path, body string) (int, map[string]any, http.Header) {
	b.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if b.bearer != "" {
		request.Header.Set("Authorization", "Bearer "+b.bearer)
	} else {
		request.Header.Set("Origin", "https://orbit.example")
	}
	if b.cookie != "" {
		request.Header.Set("Cookie", b.cookie)
	}
	response := httptest.NewRecorder()
	b.router.ServeHTTP(response, request)
	if set := response.Header().Get("Set-Cookie"); set != "" {
		pair, _, _ := strings.Cut(set, ";")
		if strings.HasSuffix(pair, "=") {
			b.cookie = ""
		} else {
			b.cookie = pair
		}
	}
	var decoded map[string]any
	if response.Body.Len() > 0 {
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			b.t.Fatalf("%s %s: %v: %s", method, path, err, response.Body)
		}
	}
	return response.Code, decoded, response.Header()
}

func passwordUser(t *testing.T, database *db.Database, email string) id.ID {
	t.Helper()
	userID := testdb.User(t, database, email)
	if _, err := database.Pool().ExecContext(context.Background(), "UPDATE users SET password_hash = $1 WHERE id = $2",
		rustPasswordHash, userID); err != nil {
		t.Fatal(err)
	}
	return userID
}

func makeRoot(t *testing.T, database *db.Database, userID id.ID) {
	t.Helper()
	if _, err := database.Pool().ExecContext(context.Background(), "INSERT INTO installation_state (id, initialized, "+
		"root_user_id) VALUES (1, 1, $1) ON CONFLICT (id) DO UPDATE SET initialized = 1, root_user_id = $1", userID); err != nil {
		t.Fatal(err)
	}
}

const login = `{"email":"ada@example.com","password":"password"}`

// A browser signs in with a hash that Orbit 0.5.1 made, gets a cookie, and signing out ends that session.
func TestBrowserSignInAndSignOut(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d1_id_", func(t *testing.T, database *db.Database) {
		passwordUser(t, database, "ada@example.com")
		b := &browser{t: t, router: server(database)}
		status, body, header := b.call("POST", "/api/v1/auth/login", login)
		if status != http.StatusOK || body["session_token"] != nil || !strings.HasPrefix(b.cookie, "__Host-orbit_session=") ||
			!strings.Contains(header.Get("Set-Cookie"), "HttpOnly") {
			t.Fatalf("login: %d %v %q", status, body, header.Get("Set-Cookie"))
		}
		if status, me, _ := b.call("GET", "/api/v1/auth/me", ""); status != http.StatusOK || me["email"] != "ada@example.com" {
			t.Fatalf("me: %d %v", status, me)
		}
		cookie := b.cookie
		if status, _, _ := b.call("POST", "/api/v1/auth/logout", ""); status != http.StatusNoContent || b.cookie != "" {
			t.Fatalf("logout: %d, cookie %q", status, b.cookie)
		}
		b.cookie = cookie
		if status, _, _ := b.call("GET", "/api/v1/auth/me", ""); status != http.StatusUnauthorized {
			t.Fatalf("the signed-out cookie still works: %d", status)
		}
	})
}

// A native client (no Origin) gets the session token in the body and uses it as a bearer token.
func TestNativeSignInGetsTheTokenInTheBody(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d1_id_", func(t *testing.T, database *db.Database) {
		passwordUser(t, database, "ada@example.com")
		router := server(database)
		request := httptest.NewRequest("POST", "/api/v1/auth/login", strings.NewReader(login))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		var body struct {
			SessionToken string `json:"session_token"`
		}
		_ = json.Unmarshal(response.Body.Bytes(), &body)
		if response.Code != http.StatusOK || body.SessionToken == "" || response.Header().Get("Set-Cookie") != "" {
			t.Fatalf("native login: %d %s", response.Code, response.Body)
		}
		b := &browser{t: t, router: router, bearer: body.SessionToken}
		if status, me, _ := b.call("GET", "/api/v1/auth/me", ""); status != http.StatusOK || me["email"] != "ada@example.com" {
			t.Fatalf("me by bearer: %d %v", status, me)
		}
	})
}

// Failed sign-ins are counted in the database, so a second server refuses the address too, even with the right
// password, and says when to retry.
func TestLockoutIsSharedBetweenServers(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d1_id_", func(t *testing.T, database *db.Database) {
		passwordUser(t, database, "ada@example.com")
		first := &browser{t: t, router: server(database)}
		for range 5 {
			if status, body, _ := first.call("POST", "/api/v1/auth/login", `{"email":"ada@example.com","password":"wrong"}`); status != http.StatusUnauthorized {
				t.Fatalf("wrong password: %d %v", status, body)
			}
		}
		second := &browser{t: t, router: server(database)}
		status, body, header := second.call("POST", "/api/v1/auth/login", login)
		if status != http.StatusTooManyRequests || body["code"] != "authentication_throttled" || header.Get("Retry-After") == "" {
			t.Fatalf("after 5 failures on another server: %d %v retry-after %q", status, body, header.Get("Retry-After"))
		}
	})
}

// With the authenticator app on, a password sign-in needs a code; a code's time step works once, and a recovery
// code works once.
func TestTwoFactorSignIn(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d1_id_", func(t *testing.T, database *db.Database) {
		passwordUser(t, database, "ada@example.com")
		b := &browser{t: t, router: server(database)}
		b.call("POST", "/api/v1/auth/login", login)
		status, setup, _ := b.call("POST", "/api/v1/auth/two-factor/totp/setup", `{"password":"password"}`)
		if status != http.StatusOK {
			t.Fatalf("setup: %d %v", status, setup)
		}
		secret, err := base32NoPad.DecodeString(setup["secret"].(string))
		if err != nil || len(secret) != 20 || !strings.HasPrefix(setup["otpauth_url"].(string), "otpauth://totp/Orbit:ada%40example.com?secret=") {
			t.Fatalf("secret %v: %v", setup, err)
		}
		code := func() string { return totpCode(secret, uint64(time.Now().Unix())/30) }
		status, enabled, _ := b.call("POST", "/api/v1/auth/two-factor/totp/enable", `{"code":"`+code()+`"}`)
		codes, _ := enabled["recovery_codes"].([]any)
		if status != http.StatusOK || len(codes) != RecoveryCodeCount {
			t.Fatalf("enable: %d %v", status, enabled)
		}

		signIn := func() string {
			fresh := &browser{t: t, router: b.router}
			status, body, _ := fresh.call("POST", "/api/v1/auth/login", login)
			if status != http.StatusAccepted || body["two_factor_token"] == nil {
				t.Fatalf("login with 2FA on: %d %v", status, body)
			}
			*b = browser{t: t, router: b.router}
			return body["two_factor_token"].(string)
		}
		// The step that enabled the app was used, so the same code is refused.
		token := signIn()
		if status, body, _ := b.call("POST", "/api/v1/auth/login/two-factor",
			`{"two_factor_token":"`+token+`","code":"`+code()+`"}`); status == http.StatusOK {
			t.Fatalf("a used time step signed in: %v", body)
		}
		recovery := codes[0].(string)
		token = signIn()
		if status, body, _ := b.call("POST", "/api/v1/auth/login/two-factor",
			`{"two_factor_token":"`+token+`","code":"`+strings.ToUpper(recovery)+`"}`); status != http.StatusOK || b.cookie == "" {
			t.Fatalf("recovery code: %d %v", status, body)
		}
		token = signIn()
		if status, _, _ := b.call("POST", "/api/v1/auth/login/two-factor",
			`{"two_factor_token":"`+token+`","code":"`+recovery+`"}`); status == http.StatusOK {
			t.Fatal("a recovery code worked twice")
		}
	})
}

// totpCode is RFC 6238's SHA-1 reference: the secret "12345678901234567890" at 59 s gives 94287082 (8 digits).
func TestTOTPMatchesTheRFCVector(t *testing.T) {
	secret := []byte("12345678901234567890")
	if got := totpCode(secret, 59/30); got != "287082" {
		t.Fatalf("totpCode = %s", got)
	}
	// One step of skew either way, never two.
	for _, at := range []uint64{29, 59, 89} {
		if step, ok := totpCheck(secret, "287082", at); !ok || step != 1 {
			t.Fatalf("check at %d: %d %v", at, step, ok)
		}
	}
	if _, ok := totpCheck(secret, "287082", 90); ok {
		t.Fatal("a code two steps old was accepted")
	}
}

// The root account and an account that owns a workspace cannot be deleted; another account is anonymized,
// frees its email and loses its sessions.
func TestDeleteAccount(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d1_id_", func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		root := passwordUser(t, database, "root@example.com")
		makeRoot(t, database, root)
		owner := passwordUser(t, database, "ada@example.com")
		workspace := testdb.Workspace(t, database, owner, "Acme")
		router := server(database)

		b := &browser{t: t, router: router, bearer: testdb.Session(t, database, root)}
		if status, body, _ := b.call("DELETE", "/api/v1/auth/me", `{"email":"root@example.com","password":"password"}`); status != http.StatusConflict || body["code"] != "root_account" {
			t.Fatalf("root: %d %v", status, body)
		}
		b = &browser{t: t, router: router, bearer: testdb.Session(t, database, owner)}
		status, body, _ := b.call("DELETE", "/api/v1/auth/me", `{"email":"ADA@example.com","password":"password"}`)
		owned, _ := body["workspaces"].([]any)
		if status != http.StatusConflict || body["code"] != "owns_workspaces" || len(owned) != 1 ||
			owned[0].(map[string]any)["id"] != workspace.String() {
			t.Fatalf("owner: %d %v", status, body)
		}
		if status, body, _ := b.call("DELETE", "/api/v1/auth/me", `{"email":"someone@example.com","password":"password"}`); status != http.StatusUnprocessableEntity || body["code"] != "confirmation_mismatch" {
			t.Fatalf("mismatch: %d %v", status, body)
		}

		member := passwordUser(t, database, "grace@example.com")
		testdb.Member(t, database, workspace, member, "member")
		b = &browser{t: t, router: router, bearer: testdb.Session(t, database, member)}
		if status, body, _ := b.call("DELETE", "/api/v1/auth/me", `{"email":"grace@example.com","password":"password"}`); status != http.StatusNoContent {
			t.Fatalf("delete: %d %v", status, body)
		}
		var name, email string
		var sessions, memberships int64
		if err := database.Pool().QueryRowContext(ctx, "SELECT display_name, email, "+
			"(SELECT COUNT(*) FROM sessions WHERE user_id = $1), (SELECT COUNT(*) FROM memberships WHERE user_id = $1) "+
			"FROM users WHERE id = $1", member).Scan(&name, &email, &sessions, &memberships); err != nil {
			t.Fatal(err)
		}
		if name != DeletedUserName || email != "deleted-"+member.String()+"@deleted.invalid" || sessions != 0 || memberships != 0 {
			t.Fatalf("after delete: %q %q sessions=%d memberships=%d", name, email, sessions, memberships)
		}
		if status, _, _ := b.call("GET", "/api/v1/auth/me", ""); status != http.StatusUnauthorized {
			t.Fatalf("the deleted account's session works: %d", status)
		}
	})
}

// Opening the link changes the email, keeps the confirming session and signs out the others; a link whose
// address another account took meanwhile is used up with 409.
func TestConfirmEmailChange(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d1_id_", func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		store := NewStore(database)
		router := server(database)
		ada := passwordUser(t, database, "ada@example.com")
		here := &browser{t: t, router: router, bearer: testdb.Session(t, database, ada)}
		other := &browser{t: t, router: router, bearer: testdb.Session(t, database, ada)}
		now := timestamp.Now()
		if err := store.StoreEmailChangeToken(ctx, ada, " Ada@New.example ", "link-token", now+60_000, "r", now); err != nil {
			t.Fatal(err)
		}
		if status, body, _ := here.call("POST", "/api/v1/auth/email-change/confirm", `{"token":"link-token"}`); status != http.StatusOK || body["email"] != "Ada@New.example" {
			t.Fatalf("confirm: %d %v", status, body)
		}
		if status, me, _ := here.call("GET", "/api/v1/auth/me", ""); status != http.StatusOK || me["email"] != "Ada@New.example" {
			t.Fatalf("confirming session: %d %v", status, me)
		}
		if status, _, _ := other.call("GET", "/api/v1/auth/me", ""); status != http.StatusUnauthorized {
			t.Fatalf("other session still works: %d", status)
		}
		if status, body, _ := here.call("POST", "/api/v1/auth/email-change/confirm", `{"token":"link-token"}`); status != http.StatusBadRequest || body["code"] != "invalid_email_change_token" {
			t.Fatalf("reuse: %d %v", status, body)
		}

		if err := store.StoreEmailChangeToken(ctx, ada, "taken@example.com", "second", now+60_000, "r", now); err != nil {
			t.Fatal(err)
		}
		passwordUser(t, database, "taken@example.com")
		if status, body, _ := here.call("POST", "/api/v1/auth/email-change/confirm", `{"token":"second"}`); status != http.StatusConflict || body["code"] != "email_taken" {
			t.Fatalf("taken: %d %v", status, body)
		}
		if status, _, _ := here.call("POST", "/api/v1/auth/email-change/confirm", `{"token":"second"}`); status != http.StatusBadRequest {
			t.Fatalf("the refused link was not used up: %d", status)
		}
	})
}

// A socket ticket opens only its own document, only before it expires, and only under the key that made it.
func TestSocketTicketIsBoundToItsDocument(t *testing.T) {
	key := testAppKey
	tickets := session.NewSocketTickets(&key)
	sessionID, page, now := id.New(), id.New(), timestamp.Now()
	ticket := tickets.Issue(sessionID, session.DocPage, page, now+session.TicketLifetimeMillis)
	if got, ok := tickets.Verify(ticket, session.DocPage, page, now); !ok || got != sessionID {
		t.Fatal("a fresh ticket was refused")
	}
	if _, ok := tickets.Verify(ticket, session.DocTask, page, now); ok {
		t.Fatal("a page ticket opened a task")
	}
	if _, ok := tickets.Verify(ticket, session.DocPage, id.New(), now); ok {
		t.Fatal("a ticket opened another page")
	}
	if _, ok := tickets.Verify(ticket, session.DocPage, page, now+session.TicketLifetimeMillis); ok {
		t.Fatal("an expired ticket was accepted")
	}
	otherKey := [32]byte{9}
	if _, ok := session.NewSocketTickets(&otherKey).Verify(ticket, session.DocPage, page, now); ok {
		t.Fatal("another app key accepted the ticket")
	}
}
