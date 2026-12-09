package oauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

const (
	origin       = "https://orbit.example"
	testCallback = "http://127.0.0.1:33418/testCallback"
	// RFC 7636 appendix B.
	verifier  = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	challenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
)

type client struct {
	t       *testing.T
	router  *httpx.Router
	session string
}

func (c *client) do(method, path, contentType, body string) (int, map[string]any, http.Header) {
	c.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	if c.session != "" {
		request.Header.Set("Authorization", "Bearer "+c.session)
	}
	response := httptest.NewRecorder()
	c.router.ServeHTTP(response, request)
	var decoded map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &decoded)
	return response.Code, decoded, response.Header()
}

func tokenForm(pairs ...string) string {
	values := url.Values{}
	for i := 0; i < len(pairs); i += 2 {
		values.Set(pairs[i], pairs[i+1])
	}
	return values.Encode()
}

// discovery_and_authorization_code_flow_issue_scoped_read_tokens and
// refresh_rotation_preserves_projects_and_reuse_revokes_the_family: register, authorize, approve, exchange the code
// and refresh; a reused refresh token ends the whole family, and a code works once. Authenticate reads what the token endpoint issued.
func TestAuthorizationCodeFlowAndRefreshReuse(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d1b_oauth_", func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		userID := testdb.User(t, database, "ada@example.com")
		workspaceID := testdb.Workspace(t, database, userID, "Acme")
		state := New(database, origin)
		router := httpx.NewRouter()
		Register(router, state, session.NewAuthenticator(database, session.SecureCookies()))
		public := &client{t: t, router: router}
		user := &client{t: t, router: router, session: testdb.Session(t, database, userID)}

		status, registered, _ := public.do("POST", "/oauth/register", "application/json",
			`{"redirect_uris":["`+testCallback+`"],"client_name":"Test"}`)
		if status != http.StatusCreated {
			t.Fatalf("register: %d %v", status, registered)
		}
		clientID := registered["client_id"].(string)
		status, _, header := public.do("GET", "/oauth/authorize?"+tokenForm("response_type", "code", "client_id", clientID,
			"redirect_uri", testCallback, "code_challenge", challenge, "code_challenge_method", "S256", "state", "st",
			"resource", origin+"/mcp"), "", "")
		_, requestID, found := strings.Cut(header.Get("Location"), "request=")
		if status != http.StatusSeeOther || !found {
			t.Fatalf("authorize: %d %s", status, header.Get("Location"))
		}
		status, consent, _ := user.do("GET", "/api/v1/oauth/consent/"+requestID, "", "")
		if status != http.StatusOK {
			t.Fatalf("consent: %d %v", status, consent)
		}
		status, approval, _ := user.do("POST", "/api/v1/oauth/consent/"+requestID, "application/json",
			`{"csrf_token":"`+consent["csrf_token"].(string)+`","approved":true,"workspaces":[{"workspace_id":"`+
				workspaceID.String()+`","all_projects":true}]}`)
		redirect, _ := url.Parse(approval["redirect_uri"].(string))
		if status != http.StatusOK || redirect.Query().Get("state") != "st" {
			t.Fatalf("approve: %d %v", status, approval)
		}
		code := redirect.Query().Get("code")
		exchange := tokenForm("grant_type", "authorization_code", "client_id", clientID, "code", code,
			"redirect_uri", testCallback, "code_verifier", verifier)
		status, issued, _ := public.do("POST", "/oauth/token", "application/x-www-form-urlencoded", exchange)
		if status != http.StatusOK || issued["token_type"] != "Bearer" {
			t.Fatalf("token: %d %v", status, issued)
		}
		access := issued["access_token"].(string)
		principals, err := state.Authenticate(ctx, access)
		if err != nil || len(principals) != 1 || principals[0].WorkspaceID != workspaceID || principals[0].ActorID != userID {
			t.Fatalf("authenticate: %v %v", principals, err)
		}

		refresh := tokenForm("grant_type", "refresh_token", "client_id", clientID, "refresh_token", issued["refresh_token"].(string))
		status, rotated, _ := public.do("POST", "/oauth/token", "application/x-www-form-urlencoded", refresh)
		if status != http.StatusOK || rotated["refresh_token"] == issued["refresh_token"] {
			t.Fatalf("refresh: %d %v", status, rotated)
		}
		if principals, _ := state.Authenticate(ctx, rotated["access_token"].(string)); len(principals) != 1 {
			t.Fatal("the rotated access token does not authenticate")
		}
		// Reuse of the first refresh token ends the family: the rotated tokens stop working too.
		if status, _, _ := public.do("POST", "/oauth/token", "application/x-www-form-urlencoded", refresh); status != http.StatusBadRequest {
			t.Fatalf("a reused refresh token: %d", status)
		}
		if principals, _ := state.Authenticate(ctx, rotated["access_token"].(string)); principals != nil {
			t.Fatal("the family survived a reused refresh token")
		}
		if status, again, _ := public.do("POST", "/oauth/token", "application/x-www-form-urlencoded", exchange); status != http.StatusBadRequest ||
			again["error"] != "invalid_grant" {
			t.Fatalf("a code worked twice: %d %v", status, again)
		}
		if principals, _ := state.Authenticate(ctx, "unknown"); principals != nil {
			t.Fatal("an unknown token authenticated")
		}
	})
}
