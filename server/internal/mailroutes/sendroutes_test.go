package mailroutes

// HTTP-level tests of send routes: those of the instance and of a workspace, their
// host rules, secrets, defaults and permissions. Also the provider routes' scopes (the store level is tested in package mailstore).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

const srHostname = "mx.orbit.test"

type srFixture struct {
	t        *testing.T
	ctx      context.Context
	database *db.Database
	store    *mailstore.Store
	state    *State
	router   *httpx.Router
	first    id.ID
	// owner is the instance admin and owns first; admin is an admin of first, member a member, outsider none.
	owner, admin, member, outsider id.ID
	tokens                         map[id.ID]string
}

func srSetup(t *testing.T, database *db.Database, hostname string, cloud bool) *srFixture {
	t.Helper()
	f := &srFixture{t: t, ctx: context.Background(), database: database, tokens: map[id.ID]string{}}
	f.owner = testdb.User(t, database, "owner@example.com")
	f.first = testdb.Workspace(t, database, f.owner, "Orbit")
	f.admin = testdb.User(t, database, "admin@example.com")
	testdb.Member(t, database, f.first, f.admin, "admin")
	f.member = testdb.User(t, database, "member@example.com")
	testdb.Member(t, database, f.first, f.member, "member")
	f.outsider = testdb.User(t, database, "outsider@example.com")
	for _, user := range []id.ID{f.owner, f.admin, f.member, f.outsider} {
		f.tokens[user] = testdb.Session(t, database, user)
	}
	f.exec("UPDATE users SET installation_admin = 1 WHERE id = $1", f.owner)
	f.exec("UPDATE instance_settings SET mail_enabled = 1 WHERE id = 1")
	f.store = mailstore.NewStore(database, nil, [32]byte{9}).WithCloud(cloud)
	f.state = &State{Auth: session.NewAuthenticator(database, session.SecureCookies()), Mail: f.store,
		Instance: instance.NewStore(database), PublicOrigin: "https://orbit.test",
		Settings: MailSettings{Enabled: true, Hostname: maildns.FixedHostname(hostname)}}
	f.router = httpx.NewRouter()
	Register(f.router, f.state)
	return f
}

func (f *srFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.database.Pool().ExecContext(f.ctx, query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *srFixture) raw(user id.ID, method, path string, body any) (int, map[string]any) {
	f.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	request := httptest.NewRequest(method, path, reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Authorization", "Bearer "+f.tokens[user])
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, request)
	var value map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &value)
	return recorder.Code, value
}

func (f *srFixture) adminCall(method, path string, body any) (int, map[string]any) {
	return f.raw(f.owner, method, "/api/v1/admin/mail"+path, body)
}

func (f *srFixture) ws(method, path string, body any) (int, map[string]any) {
	return f.raw(f.owner, method, "/api/v1/workspaces/"+f.first.String()+"/mail"+path, body)
}

func (f *srFixture) smtp(instanceRoute bool, host, security string) (int, map[string]any) {
	body := map[string]any{"kind": "smtp", "name": "Relay",
		"secrets":  map[string]any{"username": "user", "password": "hunter2-secret"},
		"settings": map[string]any{"host": host, "security": security}}
	if instanceRoute {
		return f.adminCall("POST", "/send-routes", body)
	}
	return f.ws("POST", "/send-routes", body)
}

func (f *srFixture) switchProviders(enabled bool) {
	value := 0
	if enabled {
		value = 1
	}
	f.exec("UPDATE instance_settings SET mail_workspace_providers_enabled = $1 WHERE id = 1", int64(value))
}

func code(value map[string]any) string {
	text, _ := value["code"].(string)
	return text
}

func jsonText(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func TestSendRouteSealsSecrets(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := srSetup(t, database, srHostname, false)
		status, created := f.smtp(true, "smtp.relay.test", "tls")
		if status != http.StatusCreated {
			t.Fatalf("%d %v", status, created)
		}
		settings := created["settings"].(map[string]any)
		if settings["port"] != 465.0 || settings["max_message_bytes"] != 25_000_000.0 ||
			jsonText(created["secrets_set"]) != `["username","password"]` || created["generated"] != nil {
			t.Fatalf("created: %v", created)
		}
		routeID := id.MustParse(created["id"].(string))
		var raw []byte
		if err := database.Pool().QueryRowContext(f.ctx, "SELECT secrets FROM mail_send_routes WHERE id = $1",
			routeID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "hunter2-secret") {
			t.Fatal("the column holds the password in the clear")
		}
		route, secrets, err := f.store.LoadRoute(f.ctx, routeID)
		if err != nil || route.Kind != mailstore.SendRouteKindSmtp || secrets.Username != "user" ||
			secrets.Password != "hunter2-secret" {
			t.Fatalf("load: %+v %+v %v", route, secrets, err)
		}
		// sealed for this route only: another route's bytes do not open
		_, second := f.smtp(true, "smtp2.relay.test", "tls")
		secondID := id.MustParse(second["id"].(string))
		f.exec("UPDATE mail_send_routes SET secrets = $1 WHERE id = $2", raw, secondID)
		if _, _, err := f.store.LoadRoute(f.ctx, secondID); !errors.Is(err, mailstore.ErrCrypto) {
			t.Fatalf("moved secrets opened: %v", err)
		}
	})
}

func TestWorkspaceSendRouteNeedsTheSwitch(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := srSetup(t, database, srHostname, false)
		f.switchProviders(false)
		if status, value := f.smtp(false, "203.0.113.9", "starttls"); status != http.StatusForbidden ||
			code(value) != "workspace_providers_disabled" {
			t.Fatalf("switch off: %d %v", status, value)
		}
		// the root user is not bound by the switch
		if status, value := f.smtp(true, "203.0.113.9", "starttls"); status != http.StatusCreated {
			t.Fatalf("root: %d %v", status, value)
		}
		f.switchProviders(true)
		status, value := f.smtp(false, "203.0.113.9", "starttls")
		if status != http.StatusCreated || value["scope"] != "workspace" {
			t.Fatalf("switch on: %d %v", status, value)
		}
	})
}

func TestDirectNeedsHostnameAndNoCloud(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		body := map[string]any{"kind": "direct", "name": "Direct"}
		without := srSetup(t, database, "", false)
		if status, value := without.adminCall("POST", "/send-routes", body); status != 422 ||
			code(value) != "hostname_required" {
			t.Fatalf("without hostname: %d %v", status, value)
		}
		if _, list := without.adminCall("GET", "/send-routes", nil); list["direct_available"] != false {
			t.Fatalf("list: %v", list)
		}
		with := without
		with.state.Settings.Hostname = maildns.FixedHostname(srHostname)
		status, value := with.adminCall("POST", "/send-routes", body)
		if status != http.StatusCreated || value["kind"] != "direct" || jsonText(value["secrets_set"]) != "[]" {
			t.Fatalf("with hostname: %d %v", status, value)
		}
		if _, list := with.adminCall("GET", "/send-routes", nil); list["direct_available"] != true {
			t.Fatalf("list: %v", list)
		}
		with.store.WithCloud(true)
		if status, value := with.adminCall("POST", "/send-routes", body); status != 422 ||
			code(value) != "direct_not_available" {
			t.Fatalf("cloud: %d %v", status, value)
		}
		if _, list := with.adminCall("GET", "/send-routes", nil); list["direct_available"] != false {
			t.Fatalf("cloud list: %v", list)
		}
	})
}

func TestSendRouteHostRules(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := srSetup(t, database, srHostname, false)
		status, value := f.smtp(true, "10.0.0.5", "none")
		if status != http.StatusCreated || value["settings"].(map[string]any)["port"] != 25.0 {
			t.Fatalf("root plain to a private host: %d %v", status, value)
		}
		for _, host := range []string{"203.0.113.9", "169.254.169.254"} {
			if status, value := f.smtp(true, host, "none"); status != 422 || code(value) != "plain_smtp_refused" {
				t.Fatalf("root plain to %s: %d %v", host, status, value)
			}
		}
		// a workspace never, not even to a private host
		if status, value := f.smtp(false, "10.0.0.5", "none"); status != 422 || code(value) != "plain_smtp_refused" {
			t.Fatalf("workspace plain: %d %v", status, value)
		}
		postshiba := func(host, security string) map[string]any {
			settings := map[string]any{"host": host}
			if security != "" {
				settings["security"] = security
			}
			return map[string]any{"kind": "postshiba", "name": "PS", "settings": settings,
				"secrets": map[string]any{"smtp_username": "u", "smtp_password": "p", "webhook_secret": "w"}}
		}
		// and a PostShiba route is never plain
		if status, value := f.adminCall("POST", "/send-routes", postshiba("10.0.0.5", "none")); status != 422 ||
			code(value) != "plain_smtp_refused" {
			t.Fatalf("postshiba plain: %d %v", status, value)
		}
		for _, host := range []string{"10.0.0.5", "127.0.0.1", "169.254.169.254", "192.168.1.1", "172.16.0.9",
			"0.0.0.0", "224.0.0.1", "::1", "[::1]", "localhost", "fd00::1", "fe80::1", "::ffff:10.0.0.5"} {
			if status, value := f.smtp(false, host, "starttls"); status != 422 || code(value) != "private_host_refused" {
				t.Fatalf("workspace route to %s: %d %v", host, status, value)
			}
		}
		if status, value := f.ws("POST", "/send-routes", postshiba("127.0.0.1", "")); status != 422 ||
			code(value) != "private_host_refused" {
			t.Fatalf("workspace postshiba: %d %v", status, value)
		}
		// an update cannot move a route to a private host either
		_, created := f.smtp(false, "203.0.113.9", "starttls")
		if status, value := f.ws("PATCH", "/send-routes/"+created["id"].(string),
			map[string]any{"settings": map[string]any{"host": "10.0.0.5"}}); status != 422 ||
			code(value) != "private_host_refused" {
			t.Fatalf("update to a private host: %d %v", status, value)
		}
		// a base URL is for instance routes
		mailgun := map[string]any{"kind": "mailgun", "name": "MG",
			"secrets":  map[string]any{"api_key": "k", "webhook_signing_key": "s"},
			"settings": map[string]any{"base_url": "https://169.254.169.254"}}
		if status, value := f.ws("POST", "/send-routes", mailgun); status != 422 || value["detail"] != "base_url" {
			t.Fatalf("workspace base url: %d %v", status, value)
		}
		status, value = f.adminCall("POST", "/send-routes", mailgun)
		if status != http.StatusCreated || value["settings"].(map[string]any)["region"] != "us" {
			t.Fatalf("instance base url: %d %v", status, value)
		}
	})
}

func TestDomainFallsBackToTheInstanceDefault(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := srSetup(t, database, srHostname, false)
		domain, err := f.store.CreateDomain(f.ctx, f.first, f.owner, "example.org", "request")
		if err != nil {
			t.Fatal(err)
		}
		if route, _, err := f.store.RouteForDomain(f.ctx, domain.ID); err != nil || route != nil {
			t.Fatalf("no route yet: %v %v", route, err)
		}
		_, shared := f.smtp(true, "smtp.relay.test", "starttls")
		sharedID := shared["id"].(string)
		status, list := f.adminCall("PUT", "/send-default", map[string]any{"route_id": sharedID})
		routes := list["routes"].([]any)
		if status != http.StatusOK || list["default_route_id"] != sharedID ||
			routes[0].(map[string]any)["is_default"] != true {
			t.Fatalf("set default: %d %v", status, list)
		}
		if route, _, err := f.store.RouteForDomain(f.ctx, domain.ID); err != nil || route.ID.String() != sharedID {
			t.Fatalf("default route: %v %v", route, err)
		}
		_, own := f.smtp(false, "203.0.113.9", "starttls")
		ownID := id.MustParse(own["id"].(string))
		if err := f.store.SetDomainSendRoute(f.ctx, f.first, f.owner, domain.ID, &ownID, "r"); err != nil {
			t.Fatal(err)
		}
		if route, _, err := f.store.RouteForDomain(f.ctx, domain.ID); err != nil || route.ID != ownID {
			t.Fatalf("own route: %v %v", route, err)
		}
		// a route in use stays
		if status, value := f.ws("DELETE", "/send-routes/"+ownID.String(), nil); status != http.StatusConflict ||
			code(value) != "route_in_use" {
			t.Fatalf("delete in use: %d %v", status, value)
		}
		if err := f.store.SetDomainSendRoute(f.ctx, f.first, f.owner, domain.ID, nil, "r"); err != nil {
			t.Fatal(err)
		}
		if status, _ := f.ws("DELETE", "/send-routes/"+ownID.String(), nil); status != http.StatusNoContent {
			t.Fatalf("delete unused: %d", status)
		}
		// only an instance route is a default
		_, other := f.smtp(false, "203.0.113.9", "starttls")
		if status, value := f.adminCall("PUT", "/send-default", map[string]any{"route_id": other["id"]}); status != 422 ||
			value["detail"] != "route_id" {
			t.Fatalf("workspace route as default: %d %v", status, value)
		}
		if status, _ := f.adminCall("PUT", "/send-default", map[string]any{"route_id": "nope"}); status != 422 {
			t.Fatalf("bad id: %d", status)
		}
		// another workspace's route is not one a domain may use
		unknown := id.New()
		if err := f.store.SetDomainSendRoute(f.ctx, f.first, f.owner, domain.ID, &unknown,
			"r"); !errors.Is(err, mailstore.Invalid("route_id")) {
			t.Fatalf("unknown route: %v", err)
		}
		// the default stays until the root user clears it
		if status, value := f.adminCall("DELETE", "/send-routes/"+sharedID, nil); status != http.StatusConflict ||
			code(value) != "route_is_default" {
			t.Fatalf("delete default: %d %v", status, value)
		}
		if status, list := f.adminCall("PUT", "/send-default", map[string]any{"route_id": nil}); status != 200 ||
			list["default_route_id"] != nil {
			t.Fatalf("clear default: %d %v", status, list)
		}
		if status, _ := f.adminCall("DELETE", "/send-routes/"+sharedID, nil); status != http.StatusNoContent {
			t.Fatalf("delete: %d", status)
		}
		if current, err := f.store.DefaultSendRoute(f.ctx); err != nil || current != nil {
			t.Fatalf("default after delete: %v %v", current, err)
		}
	})
}

func TestSendRouteSecretsNeverInResponses(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := srSetup(t, database, srHostname, false)
		_, created := f.smtp(true, "smtp.relay.test", "tls")
		routeID := created["id"].(string)
		f.smtp(false, "203.0.113.9", "starttls")
		_, patched := f.adminCall("PATCH", "/send-routes/"+routeID,
			map[string]any{"secrets": map[string]any{"username": "u2", "password": "hunter2-secret"}})
		_, adminList := f.adminCall("GET", "/send-routes", nil)
		_, wsList := f.ws("GET", "/send-routes", nil)
		_, tested := f.adminCall("POST", "/send-routes/"+routeID+"/test", map[string]any{"to": "me@example.net"})
		for _, value := range []map[string]any{created, patched, adminList, wsList, tested} {
			text := jsonText(value)
			if strings.Contains(text, "hunter2-secret") || strings.Contains(text, `"u2"`) {
				t.Fatalf("a secret in a response: %s", text)
			}
		}
		if jsonText(patched["secrets_set"]) != `["username","password"]` {
			t.Fatalf("patched: %v", patched)
		}
		// the workspace sees an instance route's name and kind only
		for _, item := range wsList["routes"].([]any) {
			route := item.(map[string]any)
			if route["scope"] == "instance" && (route["settings"] != nil || jsonText(route["secrets_set"]) != "[]" ||
				route["events_url"] != nil) {
				t.Fatalf("instance route listed to a workspace: %v", route)
			}
		}
		// a wrong secret set is refused
		if status, _ := f.adminCall("PATCH", "/send-routes/"+routeID,
			map[string]any{"secrets": map[string]any{"api_key": "u2"}}); status != 422 {
			t.Fatalf("wrong secret name: %d", status)
		}
		if status, _ := f.adminCall("POST", "/send-routes", map[string]any{"kind": "resend", "name": "R",
			"secrets": map[string]any{"webhook_secret": "w"}}); status != 422 {
			t.Fatalf("resend without api key: %d", status)
		}
	})
}

func TestSendRouteFromProvider(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := srSetup(t, database, srHostname, false)
		status, provider := f.adminCall("POST", "/providers", map[string]any{"kind": "resend", "name": "Resend",
			"secrets": map[string]any{"api_key": "re_key", "webhook_secret": "whsec_x"}})
		if status != http.StatusCreated {
			t.Fatalf("provider: %d %v", status, provider)
		}
		providerID := provider["id"].(string)
		path := "/providers/" + providerID + "/send-route"
		// the inbound webhook's secret is not the events webhook's
		status, withoutEvents := f.adminCall("POST", path, map[string]any{})
		if status != http.StatusCreated || jsonText(withoutEvents["secrets_set"]) != `["api_key"]` {
			t.Fatalf("without events: %d %v", status, withoutEvents)
		}
		status, route := f.adminCall("POST", path, map[string]any{"secrets": map[string]any{"webhook_secret": "whsec_events"}})
		if status != http.StatusCreated || route["kind"] != "resend" || route["provider_id"] != providerID ||
			route["name"] != "Resend" || route["settings"].(map[string]any)["max_message_bytes"] != 25_000_000.0 ||
			route["events_url"] != "https://orbit.test/api/v1/mail/events/resend/"+route["id"].(string) {
			t.Fatalf("route: %d %v", status, route)
		}
		_, secrets, err := f.store.LoadRoute(f.ctx, id.MustParse(route["id"].(string)))
		if err != nil || secrets.APIKey != "re_key" || secrets.WebhookSecret == nil ||
			*secrets.WebhookSecret != "whsec_events" {
			t.Fatalf("secrets: %+v %v", secrets, err)
		}
		// Postmark: the webhook login is Orbit's, the server token is missing
		_, postmark := f.adminCall("POST", "/providers", map[string]any{"kind": "postmark", "name": "Postmark"})
		postmarkPath := "/providers/" + postmark["id"].(string) + "/send-route"
		if status, _ := f.adminCall("POST", postmarkPath, map[string]any{}); status != 422 {
			t.Fatalf("postmark without token: %d", status)
		}
		status, route = f.adminCall("POST", postmarkPath, map[string]any{"secrets": map[string]any{"server_token": "pm-token"}})
		settings := route["settings"].(map[string]any)
		if status != http.StatusCreated || settings["stream"] != "outbound" ||
			settings["max_message_bytes"] != 10_000_000.0 ||
			jsonText(route["secrets_set"]) != `["server_token","webhook_user","webhook_password"]` {
			t.Fatalf("postmark route: %d %v", status, route)
		}
		// one secret can change alone
		routeID := id.MustParse(route["id"].(string))
		_, before, _ := f.store.LoadRoute(f.ctx, routeID)
		if status, value := f.adminCall("PATCH", "/send-routes/"+routeID.String(),
			map[string]any{"secrets": map[string]any{"server_token": "new-token"}}); status != http.StatusOK {
			t.Fatalf("patch: %d %v", status, value)
		}
		_, after, _ := f.store.LoadRoute(f.ctx, routeID)
		if after.ServerToken != "new-token" || after.WebhookUser != before.WebhookUser ||
			after.WebhookPassword != before.WebhookPassword {
			t.Fatalf("after: %+v before: %+v", after, before)
		}
		// a workspace cannot reach an instance provider through its own endpoint
		if status, value := f.ws("POST", postmarkPath, map[string]any{}); status != http.StatusNotFound ||
			code(value) != "mail_not_found" {
			t.Fatalf("workspace to an instance provider: %d %v", status, value)
		}
		// a provider-made Cloudflare route keeps the provider's signing secret
		_, cloudflare := f.adminCall("POST", "/providers", map[string]any{"kind": "cloudflare", "name": "CF"})
		cloudflarePath := "/providers/" + cloudflare["id"].(string) + "/send-route"
		account := strings.Repeat("0a", 16)
		if status, _ := f.adminCall("POST", cloudflarePath, map[string]any{"secrets": map[string]any{
			"api_token": "t", "event_secret": "mine"}, "settings": map[string]any{"account_id": account}}); status != 422 {
			t.Fatalf("own event secret: %d", status)
		}
		status, route = f.adminCall("POST", cloudflarePath, map[string]any{"secrets": map[string]any{"api_token": "t"},
			"settings": map[string]any{"account_id": account}})
		if status != http.StatusCreated || route["event_secret_from_provider"] != true {
			t.Fatalf("cloudflare route: %d %v", status, route)
		}
		_, cfSecrets, _ := f.store.LoadRoute(f.ctx, id.MustParse(route["id"].(string)))
		if cfSecrets.EventSecret != cloudflare["generated_secrets"].(map[string]any)["signing_secret"] {
			t.Fatalf("event secret: %+v", cfSecrets)
		}
	})
}

func TestEventCredentialsAndLoginClearing(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := srSetup(t, database, srHostname, false)
		status, route := f.adminCall("POST", "/send-routes", map[string]any{"kind": "postmark", "name": "PM",
			"secrets": map[string]any{"server_token": "t"}})
		generated, _ := route["generated"].(map[string]any)
		if status != http.StatusCreated || len(generated) != 2 ||
			!strings.HasPrefix(generated["webhook_user"].(string), "orbit-") ||
			len(generated["webhook_password"].(string)) != 64 {
			t.Fatalf("postmark: %d %v", status, route)
		}
		// shown once
		_, list := f.adminCall("GET", "/send-routes", nil)
		if list["routes"].([]any)[0].(map[string]any)["generated"] != nil {
			t.Fatalf("list shows generated: %v", list)
		}
		// an smtp login can be cleared, other kinds cannot
		_, smtp := f.smtp(true, "smtp.relay.test", "tls")
		if status, value := f.adminCall("PATCH", "/send-routes/"+smtp["id"].(string),
			map[string]any{"clear_login": true}); status != http.StatusOK || jsonText(value["secrets_set"]) != "[]" {
			t.Fatalf("clear login: %d %v", status, value)
		}
		if status, value := f.adminCall("PATCH", "/send-routes/"+route["id"].(string),
			map[string]any{"clear_login": true}); status != 422 || value["detail"] != "clear_login" {
			t.Fatalf("clear postmark login: %d %v", status, value)
		}
	})
}

func TestMemberCannotManageSendRoutes(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := srSetup(t, database, srHostname, false)
		path := "/api/v1/workspaces/" + f.first.String() + "/mail/send-routes"
		body := map[string]any{"kind": "smtp", "name": "R", "settings": map[string]any{"host": "203.0.113.9"}}
		status, created := f.raw(f.admin, "POST", path, body)
		if status != http.StatusCreated {
			t.Fatalf("admin creates: %d %v", status, created)
		}
		one := path + "/" + created["id"].(string)
		for _, who := range []struct {
			user   id.ID
			status int
			code   string
		}{{f.member, 403, "mail_forbidden"}, {f.outsider, 404, "mail_not_found"}} {
			for _, call := range []struct {
				method, uri string
				body        any
			}{{"GET", path, nil}, {"POST", path, body}, {"PATCH", one, map[string]any{"name": "X"}},
				{"DELETE", one, nil}, {"POST", one + "/test", map[string]any{"to": "a@b.test"}}} {
				status, value := f.raw(who.user, call.method, call.uri, call.body)
				if status != who.status || code(value) != who.code {
					t.Fatalf("%s %s: %d %v", call.method, call.uri, status, value)
				}
			}
		}
		// the admin routes are the root user's
		for _, user := range []id.ID{f.admin, f.member, f.outsider} {
			if status, value := f.raw(user, "GET", "/api/v1/admin/mail/send-routes", nil); status != 403 ||
				code(value) != "installation_admin_required" {
				t.Fatalf("admin list: %d %v", status, value)
			}
			if status, value := f.raw(user, "PUT", "/api/v1/admin/mail/send-default",
				map[string]any{"route_id": nil}); status != 403 || code(value) != "installation_admin_required" {
				t.Fatalf("send default: %d %v", status, value)
			}
		}
		if status, _ := f.raw(f.admin, "DELETE", one, nil); status != http.StatusNoContent {
			t.Fatalf("admin deletes: %d", status)
		}
		// a bad body is a 400 even without a session; a bad id is a 404
		request := httptest.NewRequest("POST", path, strings.NewReader(`{"kind":"nope","name":"R"}`))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		f.router.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("unknown kind: %d", recorder.Code)
		}
		if status, value := f.ws("PATCH", "/send-routes/not-an-id", map[string]any{}); status != 404 ||
			code(value) != "mail_not_found" {
			t.Fatalf("bad id: %d %v", status, value)
		}
	})
}

func TestSendTestReportsEachStep(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := srSetup(t, database, srHostname, false)
		_, route := f.smtp(true, "smtp.relay.test", "tls")
		routeID := route["id"].(string)
		status, result := f.adminCall("POST", "/send-routes/"+routeID+"/test", map[string]any{"to": " me@example.net "})
		if status != http.StatusOK {
			t.Fatalf("%d %v", status, result)
		}
		want := `[{"detail":null,"name":"secrets","status":"ok"},{"detail":null,"name":"host","status":"ok"},` +
			`{"detail":"No message is sent to me@example.net yet: delivery arrives with the send queue.",` +
			`"name":"delivery","status":"skipped"}]`
		if got := jsonText(result["steps"]); got != want {
			t.Fatalf("steps: %s", got)
		}
		if status, value := f.adminCall("POST", "/send-routes/"+routeID+"/test",
			map[string]any{"to": "not an address"}); status != 422 || value["detail"] != "to" {
			t.Fatalf("bad address: %d %v", status, value)
		}
		// a failed step is the route's last error
		_, direct := f.adminCall("POST", "/send-routes", map[string]any{"kind": "direct", "name": "Direct"})
		f.state.Settings.Hostname = maildns.FixedHostname("")
		status, result = f.adminCall("POST", "/send-routes/"+direct["id"].(string)+"/test",
			map[string]any{"to": "me@example.net"})
		steps := result["steps"].([]any)
		if status != http.StatusOK || steps[1].(map[string]any)["status"] != "failed" {
			t.Fatalf("direct without hostname: %d %v", status, result)
		}
		_, list := f.adminCall("GET", "/send-routes", nil)
		for _, item := range list["routes"].([]any) {
			route := item.(map[string]any)
			if route["id"] == direct["id"] && route["last_error"] != "hostname: ORBIT_MAIL_HOSTNAME is not set." {
				t.Fatalf("last error: %v", route)
			}
		}
	})
}

func TestRegionAndAccountIDAreChecked(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := srSetup(t, database, srHostname, false)
		ses := func(region string) map[string]any {
			return map[string]any{"kind": "ses", "name": "SES",
				"secrets":  map[string]any{"access_key_id": "a", "secret_access_key": "b"},
				"settings": map[string]any{"region": region}}
		}
		for _, region := range []string{"x@169.254.169.254/?", "us-east-1.evil.test", "us_east_1", "", "east-1",
			"us-east-", "US-EAST-1/x"} {
			if status, _ := f.adminCall("POST", "/send-routes", ses(region)); status != 422 {
				t.Fatalf("region %q: %d", region, status)
			}
		}
		if status, value := f.adminCall("POST", "/send-routes", ses("EU-west-1")); status != http.StatusCreated ||
			value["settings"].(map[string]any)["region"] != "eu-west-1" {
			t.Fatalf("eu-west-1: %d %v", status, value)
		}
		cloudflare := func(account string) map[string]any {
			return map[string]any{"kind": "cloudflare", "name": "CF",
				"secrets":  map[string]any{"api_token": "t", "event_secret": "e"},
				"settings": map[string]any{"account_id": account}}
		}
		for _, account := range []string{"../../x", "abc", strings.Repeat("zz", 16), "a@b/?"} {
			if status, _ := f.adminCall("POST", "/send-routes", cloudflare(account)); status != 422 {
				t.Fatalf("account %q: %d", account, status)
			}
		}
		if status, _ := f.adminCall("POST", "/send-routes", cloudflare(strings.Repeat("0A", 16))); status != 201 {
			t.Fatalf("account: %d", status)
		}
		// a region copied from a provider goes through the same check
		_, provider := f.adminCall("POST", "/providers", map[string]any{"kind": "ses", "name": "SES in",
			"secrets": map[string]any{"access_key_id": "a", "secret_access_key": "b"},
			"settings": map[string]any{"region": "us-east-1", "bucket": "b",
				"topic_arn": "arn:aws:sns:us-east-1:1:t"}})
		providerID := provider["id"].(string)
		f.exec("UPDATE mail_providers SET settings = $1 WHERE id = $2",
			`{"region":"x@169.254.169.254/?","mx_hosts":[]}`, providerID)
		if status, _ := f.adminCall("POST", "/providers/"+providerID+"/send-route", map[string]any{}); status != 422 {
			t.Fatalf("copied region: %d", status)
		}
	})
}

func TestProviderRoutes(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := srSetup(t, database, srHostname, false)
		status, shared := f.adminCall("POST", "/providers", map[string]any{"kind": "cloudflare", "name": "Shared"})
		setup, _ := shared["setup"].(map[string]any)
		if status != http.StatusCreated || shared["scope"] != "instance" || setup == nil ||
			setup["worker_script"] == nil || len(shared["generated_secrets"].(map[string]any)) != 1 ||
			setup["webhook_url"] != "https://orbit.test/api/v1/mail/inbound/cloudflare/"+shared["id"].(string) {
			t.Fatalf("instance provider: %d %v", status, shared)
		}
		status, own := f.ws("POST", "/providers", map[string]any{"kind": "postmark", "name": "Own"})
		ownSetup := own["setup"].(map[string]any)
		generated := own["generated_secrets"].(map[string]any)
		if status != http.StatusCreated || own["scope"] != "workspace" || ownSetup["webhook_url"] !=
			"https://"+generated["basic_user"].(string)+":"+generated["basic_password"].(string)+
				"@orbit.test/api/v1/mail/inbound/postmark/"+own["id"].(string) {
			t.Fatalf("workspace provider: %d %v", status, own)
		}
		status, list := f.ws("GET", "/providers", nil)
		providers := list["providers"].([]any)
		if status != http.StatusOK || len(providers) != 2 || list["workspace_providers_enabled"] != true ||
			jsonText(list["listener"]) != `{"hostname":"mx.orbit.test","running":false}` {
			t.Fatalf("workspace list: %d %v", status, list)
		}
		// own first, the instance provider last and without its setup or status
		listedShared := providers[1].(map[string]any)
		if listedShared["id"] != shared["id"] || listedShared["setup"] != nil ||
			jsonText(listedShared["settings"]) != `{"bucket":null,"mx_hosts":["route1.mx.cloudflare.net",`+
				`"route2.mx.cloudflare.net","route3.mx.cloudflare.net"],"prefix":null,"region":null,"topic_arn":null}` {
			t.Fatalf("instance provider listed to a workspace: %v", listedShared)
		}
		_, adminList := f.adminCall("GET", "/providers", nil)
		if len(adminList["providers"].([]any)) != 1 {
			t.Fatalf("admin list: %v", adminList)
		}
		// an update of another scope's provider is not found; a secret set of another kind is refused
		if status, value := f.ws("PATCH", "/providers/"+shared["id"].(string), map[string]any{"name": "X"}); status != 404 ||
			code(value) != "mail_not_found" {
			t.Fatalf("workspace patches an instance provider: %d %v", status, value)
		}
		if status, value := f.ws("PATCH", "/providers/"+own["id"].(string),
			map[string]any{"secrets": map[string]any{"api_key": "k"}}); status != 422 || value["detail"] != "secrets" {
			t.Fatalf("secrets for postmark: %d %v", status, value)
		}
		status, regenerated := f.ws("PATCH", "/providers/"+own["id"].(string),
			map[string]any{"regenerate_secrets": true, "name": " Renamed "})
		if status != http.StatusOK || regenerated["name"] != "Renamed" ||
			regenerated["generated_secrets"].(map[string]any)["basic_user"] == generated["basic_user"] {
			t.Fatalf("regenerate: %d %v", status, regenerated)
		}
		if status, value := f.raw(f.member, "GET", "/api/v1/workspaces/"+f.first.String()+"/mail/providers",
			nil); status != 403 || code(value) != "mail_forbidden" {
			t.Fatalf("member: %d %v", status, value)
		}
		if status, value := f.raw(f.admin, "POST", "/api/v1/admin/mail/providers",
			map[string]any{"kind": "cloudflare", "name": "X"}); status != 403 || code(value) != "installation_admin_required" {
			t.Fatalf("workspace admin on admin providers: %d %v", status, value)
		}
		if status, _ := f.ws("DELETE", "/providers/"+own["id"].(string), nil); status != http.StatusNoContent {
			t.Fatalf("delete: %d", status)
		}
		if status, _ := f.adminCall("POST", "/providers", map[string]any{"kind": "ftp", "name": "X"}); status != 400 {
			t.Fatalf("unknown kind: %d", status)
		}
	})
}
