package integrations_test

// The workspace GitHub App's OAuth client, re-creating apps from before PR review, and connecting
// a GitHub account for each member.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/github"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func conversion(appID int) any {
	return obj{"id": appID, "slug": fmt.Sprintf("orbit-%d", appID), "pem": "pem", "webhook_secret": "hook",
		"client_id": "Iv1.abc", "client_secret": "s3cret"}
}

// registerState stores a pending manifest registration whose state is state.
func (f *fixture) registerState(state string) {
	hash := sha256.Sum256([]byte(state))
	f.exec("INSERT INTO github_app_registrations (state_hash, workspace_id, expires_at, public_origin) "+
		"VALUES ($1, $2, $3, 'https://orbit.test')", hash[:], f.ws(), timestamp.Now().Int64()+60_000)
}

// start starts a connect flow for cookie and returns GitHub's authorize URL.
func (f *fixture) start(cookie string) string {
	f.t.Helper()
	r := f.send("POST", f.me(), cookie, obj{"client": "web"})
	if r.status != http.StatusOK {
		f.t.Fatalf("start: %d %s", r.status, r.raw)
	}
	return str(at(r.body, "authorize_url"))
}

// callback is GitHub sending the browser back; it returns where Orbit sends it next.
func (f *fixture) callback(code, state string) string {
	f.t.Helper()
	r := f.send("GET", "/api/v1/integrations/github/user/callback?code="+code+"&state="+state, "", nil)
	if r.status != http.StatusSeeOther {
		f.t.Fatalf("callback: %d %s", r.status, r.raw)
	}
	return r.location
}

// finish finishes a flow from the page the browser returned to, signed in with cookie.
func (f *fixture) finish(back, cookie string) response {
	f.t.Helper()
	token := queryParam(back, "token")
	if token == "" {
		f.t.Fatalf("no finish token in %q", back)
	}
	return f.send("POST", f.me()+"/finish", cookie, obj{"token": token})
}

func (f *fixture) status() string { return str(at(f.get(f.me()).body, "status")) }

func (f *fixture) connections() int64 { return f.count("SELECT COUNT(*) FROM github_user_connections") }

func (f *fixture) broken() int64 { return f.count("SELECT broken FROM github_user_connections") }

// The manifest asks for what PR review needs, and sends members back to Orbit's OAuth callback.
func TestManifestRequestsReviewPermissions(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		r := f.send("POST", "/api/v1/workspaces/"+f.ws()+"/github/manifest", f.cookie, obj{})
		manifest := at(r.body, "manifest")
		permissions := at(manifest, "default_permissions")
		if r.status != http.StatusOK || at(permissions, "pull_requests") != "write" || at(permissions, "contents") != "write" ||
			at(permissions, "checks") != "read" || !strings.Contains(r.raw, `"pull_request_review"`) ||
			at(manifest, "callback_urls", 0) != "https://orbit.test/api/v1/integrations/github/user/callback" {
			t.Fatalf("manifest: %d %s", r.status, r.raw)
		}
	})
}

// GitHub's conversion stores the OAuth client, its secret encrypted with the app key.
func TestManifestCallbackStoresClientCredentials(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.github.with(func(s *fakeState) { s.conversion = conversion(91) })
		f.registerState("reg-state")
		r := f.send("GET", "/api/v1/integrations/github/manifest/callback?code=abc&state=reg-state", "", nil)
		if r.status != http.StatusSeeOther {
			t.Fatalf("callback: %d %s", r.status, r.raw)
		}
		var clientID, callbackOrigin string
		var secret []byte
		if err := f.db.Pool().QueryRow("SELECT client_id, client_secret_encrypted, callback_origin FROM github_apps "+
			"WHERE workspace_id = $1", f.ws()).Scan(&clientID, &secret, &callbackOrigin); err != nil {
			t.Fatal(err)
		}
		if clientID != "Iv1.abc" || strings.Contains(string(secret), "s3cret") || decrypt(t, secret) != "s3cret" ||
			callbackOrigin != origin {
			t.Fatalf("stored: %q %q", clientID, callbackOrigin)
		}
	})
}

// An app from before PR review (no OAuth client) reports needs_recreate everywhere; a current one does not.
func TestOldAppReportsNeedsRecreate(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(false)
		settings := f.get("/api/v1/workspaces/" + f.ws() + "/github").body
		project := f.get("/api/v1/workspaces/" + f.ws() + "/projects/" + f.project.String() + "/github").body
		if at(settings, "needs_recreate") != true || at(project, "needs_recreate") != true || f.status() != "needs_recreate" {
			t.Fatalf("old app: %v %v %s", settings, project, f.status())
		}
		f.exec("UPDATE github_apps SET client_id = 'Iv1.abc', client_secret_encrypted = $1, callback_origin = $2",
			encrypt(t, "s3cret"), origin)
		if settings := f.get("/api/v1/workspaces/" + f.ws() + "/github").body; at(settings, "needs_recreate") != false {
			t.Fatalf("current app: %v", settings)
		}
	})
}

// An old app gets a client without losing its links; a current app's client is never overwritten.
func TestUpgradeAddsClientToOldAppAndKeepsItsLinks(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(false)
		path := "/api/v1/workspaces/" + f.ws() + "/github/client"
		if r := f.send("PUT", path, f.cookie, obj{"client_id": "Iv1 abc", "client_secret": "x"}); r.status != http.StatusUnprocessableEntity {
			t.Fatalf("invalid: %d %s", r.status, r.raw)
		}
		if r := f.send("PUT", path, f.cookie, obj{"client_id": " Iv23li.new ", "client_secret": "f00d"}); r.status != http.StatusNoContent {
			t.Fatalf("saved: %d %s", r.status, r.raw)
		}
		var clientID, callbackOrigin string
		var secret []byte
		if err := f.db.Pool().QueryRow("SELECT client_id, client_secret_encrypted, callback_origin FROM github_apps "+
			"WHERE workspace_id = $1", f.ws()).Scan(&clientID, &secret, &callbackOrigin); err != nil {
			t.Fatal(err)
		}
		if clientID != "Iv23li.new" || decrypt(t, secret) != "f00d" || callbackOrigin != origin {
			t.Fatalf("stored: %q %q", clientID, callbackOrigin)
		}
		project := f.get("/api/v1/workspaces/" + f.ws() + "/projects/" + f.project.String() + "/github").body
		if at(project, "needs_recreate") != false || at(project, "repository") != "acme/repo" {
			t.Fatalf("project: %v", project)
		}
		if r := f.send("PUT", path, f.cookie, obj{"client_id": "Iv1.other", "client_secret": "beef"}); r.status != http.StatusConflict {
			t.Fatalf("again: %d %s", r.status, r.raw)
		}
	})
}

// Re-creating an old app replaces it and drops its installations, links and member connections; a current app
// cannot be re-registered.
func TestRecreateReplacesOldAppAndItsLinks(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(false)
		f.connect(f.user, githubUser{1, "octo"}, "ghu_old", nil, nil)
		start := f.send("POST", "/api/v1/workspaces/"+f.ws()+"/github/manifest", f.cookie, obj{})
		if start.status != http.StatusOK {
			t.Fatalf("start: %d %s", start.status, start.raw)
		}
		registration := queryParam(str(at(start.body, "action")), "state")
		f.github.with(func(s *fakeState) { s.conversion = conversion(92) })
		r := f.send("GET", "/api/v1/integrations/github/manifest/callback?code=abc&state="+registration, "", nil)
		if r.status != http.StatusSeeOther {
			t.Fatalf("callback: %d %s", r.status, r.raw)
		}
		for _, table := range []string{"github_installations", "github_project_connections", "github_user_connections"} {
			if n := f.count("SELECT COUNT(*) FROM " + table); n != 0 {
				t.Fatalf("%s: %d", table, n)
			}
		}
		if appID := f.count("SELECT app_id FROM github_apps WHERE workspace_id = $1", f.ws()); appID != 92 {
			t.Fatalf("app id %d", appID)
		}
		if r := f.send("POST", "/api/v1/workspaces/"+f.ws()+"/github/manifest", f.cookie, obj{}); r.status != http.StatusConflict {
			t.Fatalf("current app re-registered: %d %s", r.status, r.raw)
		}
	})
}

// The whole flow: authorize URL with PKCE, the callback connects nothing, the member finishes, and the token is
// stored encrypted; GitHub got the verifier and the app's client secret.
func TestConnectRoundTripStoresEncryptedToken(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		if f.status() != "disconnected" {
			t.Fatalf("before: %s", f.status())
		}
		f.github.with(func(s *fakeState) { s.codes["code-1"] = githubUser{1, "octo"} })
		authorize := f.start(f.cookie)
		if !strings.Contains(authorize, "/github/web/login/oauth/authorize?") || queryParam(authorize, "client_id") != "Iv1.abc" ||
			queryParam(authorize, "code_challenge_method") != "S256" ||
			queryParam(authorize, "redirect_uri") != "https://orbit.test/api/v1/integrations/github/user/callback" {
			t.Fatalf("authorize: %s", authorize)
		}
		back := f.callback("code-1", queryParam(authorize, "state"))
		if !strings.HasPrefix(back, "https://orbit.test/profile/github?github=finish&token=") || queryParam(back, "workspace") != f.ws() {
			t.Fatalf("back: %s", back)
		}
		if f.status() != "disconnected" {
			t.Fatal("the callback alone connected")
		}
		if r := f.finish(back, f.cookie); r.status != http.StatusOK || at(r.body, "status") != "connected" {
			t.Fatalf("finish: %d %s", r.status, r.raw)
		}
		me := f.get(f.me()).body
		if at(me, "status") != "connected" || at(me, "login") != "octo" {
			t.Fatalf("me: %v", me)
		}
		var stored []byte
		f.scalar(&stored, "SELECT access_token_encrypted FROM github_user_connections WHERE user_id = $1", f.user.String())
		if strings.Contains(string(stored), "ghu_1") || decrypt(t, stored) != "ghu_1" {
			t.Fatal("the token is not stored encrypted")
		}
		var form map[string][]string
		f.github.with(func(s *fakeState) { form = s.tokenForms[0] })
		if len(first(form["code_verifier"])) < 43 || first(form["client_secret"]) != "s3cret" {
			t.Fatalf("form: %v", form)
		}
	})
}

func first(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// The OAuth state and the finish token each work once.
func TestCallbackStateIsSingleUse(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		f.github.with(func(s *fakeState) { s.codes["code-1"] = githubUser{1, "octo"} })
		state := queryParam(f.start(f.cookie), "state")
		back := f.callback("code-1", state)
		if !strings.Contains(back, "github=finish") {
			t.Fatalf("back: %s", back)
		}
		if again := f.callback("code-1", state); !strings.HasSuffix(again, "github=failed") {
			t.Fatalf("second callback: %s", again)
		}
		if r := f.finish(back, f.cookie); r.status != http.StatusOK {
			t.Fatalf("finish: %d %s", r.status, r.raw)
		}
		f.exec("DELETE FROM github_user_connections")
		if r := f.finish(back, f.cookie); r.status != http.StatusUnprocessableEntity {
			t.Fatalf("second finish: %d %s", r.status, r.raw)
		}
		if f.connections() != 0 {
			t.Fatal("the second finish connected")
		}
	})
}

// An expired state, an unknown state, an expired finish token and a code GitHub refuses all fail.
func TestExpiredOrUnknownStatesFail(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		f.github.with(func(s *fakeState) { s.codes["code-1"] = githubUser{1, "octo"} })
		if back := f.callback("code-1", "nope"); back != "https://orbit.test/profile/github?github=failed" {
			t.Fatalf("unknown: %s", back)
		}
		state := queryParam(f.start(f.cookie), "state")
		f.exec("UPDATE github_user_authorizations SET expires_at = 1")
		if back := f.callback("code-1", state); !strings.HasSuffix(back, "github=failed") {
			t.Fatalf("expired state: %s", back)
		}
		back := f.callback("code-1", queryParam(f.start(f.cookie), "state"))
		f.exec("UPDATE github_user_authorizations SET expires_at = 1")
		if r := f.finish(back, f.cookie); r.status != http.StatusUnprocessableEntity {
			t.Fatalf("expired finish: %d %s", r.status, r.raw)
		}
		back = f.callback("unknown-code", queryParam(f.start(f.cookie), "state"))
		if r := f.finish(back, f.cookie); r.status != http.StatusUnprocessableEntity || at(r.body, "code") != "github_connect_failed" {
			t.Fatalf("bad code: %d %s", r.status, r.raw)
		}
		if f.connections() != 0 {
			t.Fatal("connected")
		}
	})
}

// One GitHub account connects to one member of a workspace.
func TestSameGithubAccountCannotJoinTwice(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		f.connect(f.user, githubUser{1, "octo"}, "ghu_a", nil, nil)
		member, cookie := f.addMember("member@example.com")
		f.github.with(func(s *fakeState) { s.codes["code-b"] = githubUser{1, "octo"} })
		back := f.callback("code-b", queryParam(f.start(cookie), "state"))
		if r := f.finish(back, cookie); r.status != http.StatusConflict || at(r.body, "code") != "github_account_taken" {
			t.Fatalf("finish: %d %s", r.status, r.raw)
		}
		if n := f.count("SELECT COUNT(*) FROM github_user_connections WHERE user_id = $1", member.String()); n != 0 {
			t.Fatal("the member got the account")
		}
	})
}

func TestDisconnectRemovesTheConnection(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		f.connect(f.user, githubUser{1, "octo"}, "ghu_a", nil, nil)
		if r := f.send("DELETE", f.me(), f.cookie, nil); r.status != http.StatusNoContent {
			t.Fatalf("delete: %d %s", r.status, r.raw)
		}
		if f.status() != "disconnected" {
			t.Fatal(f.status())
		}
	})
}

// A token that does not expire soon is used as is.
func TestValidTokenIsReturnedWithoutRefresh(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		f.connect(f.user, githubUser{1, "octo"}, "ghu_a", ptr("ghr_a"), ptr(timestamp.Now().Int64()+3_600_000))
		token, err := f.service.UserToken(context.Background(), f.workspace, f.user)
		if err != nil || token.Token != "ghu_a" {
			t.Fatalf("token: %v %v", token, err)
		}
		f.github.with(func(s *fakeState) {
			if s.refreshCalls != 0 {
				t.Fatalf("refreshed %d times", s.refreshCalls)
			}
		})
	})
}

// An expired token is renewed once; the next call uses the renewed one.
func TestExpiredTokenRefreshesOnce(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		f.connect(f.user, githubUser{1, "octo"}, "ghu_a", ptr("ghr_a"), ptr(timestamp.Now().Int64()-1))
		for range 2 {
			token, err := f.service.UserToken(context.Background(), f.workspace, f.user)
			if err != nil || token.Token != "ghu_1" || token.Login != "octo" {
				t.Fatalf("token: %v %v", token, err)
			}
		}
		f.github.with(func(s *fakeState) {
			if s.refreshCalls != 1 {
				t.Fatalf("refreshed %d times", s.refreshCalls)
			}
		})
	})
}

// Two servers renew at once with the same single-use refresh token: the loser takes the winner's token and the
// connection stays healthy.
func TestRefreshRaceUsesWinnerToken(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		f.connect(f.user, githubUser{1, "octo"}, "ghu_a", ptr("ghr_a"), ptr(timestamp.Now().Int64()-1))
		f.github.with(func(s *fakeState) { s.refreshDelay = 150 * time.Millisecond })
		servers := []*github.Service{f.service, f.secondServer()}
		tokens := make([]*github.UserToken, 2)
		errs := make([]error, 2)
		var wait sync.WaitGroup
		for i, server := range servers {
			wait.Add(1)
			go func() {
				defer wait.Done()
				tokens[i], errs[i] = server.UserToken(context.Background(), f.workspace, f.user)
			}()
		}
		wait.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("errors: %v %v", errs[0], errs[1])
		}
		if tokens[0].Token != tokens[1].Token || tokens[0].Token != "ghu_1" {
			t.Fatalf("tokens: %q %q", tokens[0].Token, tokens[1].Token)
		}
		if f.broken() != 0 {
			t.Fatal("the race broke the connection")
		}
	})
}

// GitHub refusing the refresh token marks the connection broken; an outage or rejected app credentials do not.
func TestRefreshFailureMarksBrokenOnlyWhenGithubRefusesTheMember(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		f.connect(f.user, githubUser{1, "octo"}, "ghu_a", ptr("ghr_a"), ptr(timestamp.Now().Int64()-1))
		for _, answer := range []reply{{503, obj{}}, {200, obj{"error": "incorrect_client_credentials"}}} {
			f.github.with(func(s *fakeState) { s.tokenReply = &answer })
			_, err := f.service.UserToken(context.Background(), f.workspace, f.user)
			var githubErr *github.Error
			if !errors.As(err, &githubErr) || f.broken() != 0 {
				t.Fatalf("%v: %v, broken %d", answer, err, f.broken())
			}
		}
		f.github.with(func(s *fakeState) {
			s.tokenReply = nil
			clear(s.validRefresh)
		})
		if _, err := f.service.UserToken(context.Background(), f.workspace, f.user); !errors.Is(err, github.ErrBroken) {
			t.Fatalf("refused: %v", err)
		}
		if f.status() != "broken" {
			t.Fatal(f.status())
		}
	})
}

func TestNotConnectedUserHasNoToken(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		if _, err := f.service.UserToken(context.Background(), f.workspace, f.user); !errors.Is(err, github.ErrNotConnected) {
			t.Fatalf("token: %v", err)
		}
	})
}

// The mobile app may only return to an allowed URL, and then gets the finish token there.
func TestMobileReturnURLMustBeAllowed(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		refused := f.send("POST", f.me(), f.cookie, obj{"client": "mobile", "return_url": "https://evil.example/x"})
		if refused.status != http.StatusUnprocessableEntity {
			t.Fatalf("refused: %d %s", refused.status, refused.raw)
		}
		f.github.with(func(s *fakeState) { s.codes["code-1"] = githubUser{1, "octo"} })
		allowed := f.send("POST", f.me(), f.cookie, obj{"client": "mobile", "return_url": "orbit://auth/callback"})
		if allowed.status != http.StatusOK {
			t.Fatalf("allowed: %d %s", allowed.status, allowed.raw)
		}
		back := f.callback("code-1", queryParam(str(at(allowed.body, "authorize_url")), "state"))
		if !strings.HasPrefix(back, "orbit://auth/callback?github=finish&token=") {
			t.Fatalf("back: %s", back)
		}
		if r := f.finish(back, f.cookie); r.status != http.StatusOK {
			t.Fatalf("finish: %d %s", r.status, r.raw)
		}
	})
}

// Who may see the connection: an outsider gets 404; without an app (or without an app key) it is unavailable.
func TestConnectionAccessAndAvailability(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		if f.status() != "unavailable" {
			t.Fatalf("no app: %s", f.status())
		}
		withoutKey, _ := newRouter(f.db, nil, github.Local(f.github.base), origin, false)
		if r := f.sendTo(withoutKey, "GET", f.me(), f.cookie, nil); r.status != http.StatusOK || at(r.body, "status") != "unavailable" {
			t.Fatalf("no key: %d %s", r.status, r.raw)
		}
		f.seedApp(true)
		if r := f.send("GET", f.me(), f.outsider(), nil); r.status != http.StatusNotFound {
			t.Fatalf("outsider: %d %s", r.status, r.raw)
		}
	})
}

// A member who sends their GitHub link to someone else cannot connect that person's GitHub account to their own
// Orbit account, and the code is never exchanged.
func TestALinkOpenedBySomeoneElseCannotConnectTheirAccount(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		_, mallory := f.addMember("mallory@example.com")
		f.github.with(func(s *fakeState) { s.codes["alice-code"] = githubUser{7, "alice"} })
		back := f.callback("alice-code", queryParam(f.start(mallory), "state"))
		if r := f.finish(back, f.cookie); r.status != http.StatusForbidden || at(r.body, "code") != "github_connect_mismatch" {
			t.Fatalf("owner finish: %d %s", r.status, r.raw)
		}
		if f.connections() != 0 {
			t.Fatal("connected")
		}
		f.github.with(func(s *fakeState) {
			if len(s.tokenForms) != 0 {
				t.Fatal("the code was exchanged")
			}
		})
		if r := f.finish(back, mallory); r.status != http.StatusUnprocessableEntity {
			t.Fatalf("mallory retry: %d %s", r.status, r.raw)
		}
	})
}

// A 401 for a token the connection no longer holds does not break it; a 401 for its current token does.
func TestA401ForAnOldTokenDoesNotBreakARenewedConnection(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		f.connect(f.user, githubUser{1, "octo"}, "ghu_new", nil, nil)
		if err := f.service.MarkBroken(context.Background(), f.workspace, f.user, "ghu_old"); err != nil || f.broken() != 0 {
			t.Fatalf("old token: %v, broken %d", err, f.broken())
		}
		if err := f.service.MarkBroken(context.Background(), f.workspace, f.user, "ghu_new"); err != nil || f.broken() != 1 {
			t.Fatalf("current token: %v, broken %d", err, f.broken())
		}
	})
}

// A path with .. cannot reach outside the API root, and nothing is sent.
func TestPathsCannotLeaveTheAPIRoot(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		client := github.NewClient(github.Local(f.github.base))
		_, err := client.Rest(context.Background(), "", "GET", "repos/a/../../../web/x", nil)
		if !github.IsKind(err, github.NotFound) || len(f.github.requests()) != 0 {
			t.Fatalf("rest: %v, %d requests", err, len(f.github.requests()))
		}
	})
}

// The workspace settings list the connected projects the member sees, not private ones.
func TestWorkspaceSettingsListTheConnectedProjectsTheMemberSees(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		f.seedApp(true)
		path := "/api/v1/workspaces/" + f.ws() + "/github"
		if got := at(f.get(path).body, "connected_projects"); !jsonEqual(got, []any{f.project.String()}) {
			t.Fatalf("owner: %v", got)
		}
		_, cookie := f.addMember("member@example.com")
		f.exec("UPDATE projects SET private = 1 WHERE id = $1", f.project.String())
		if got := at(f.send("GET", path, cookie, nil).body, "connected_projects"); !jsonEqual(got, []any{}) {
			t.Fatalf("member: %v", got)
		}
	})
}
