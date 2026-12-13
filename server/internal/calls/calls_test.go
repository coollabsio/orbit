package calls_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/calls"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

var appKey = [32]byte{1}

func eachBackend(t *testing.T, test func(t *testing.T, database *db.Database)) {
	testdb.EachBackendNamed(t, "go_calls_", test)
}

// withEnv installs the ORBIT_CALLS_* settings of the environment, as the server does at start.
func withEnv(t *testing.T, database *db.Database, env config.CallsConfig) {
	t.Helper()
	environment, err := instance.EnvironmentFromConfig(config.InstanceConfig{Calls: env}, &appKey)
	if err != nil {
		t.Fatal(err)
	}
	environment.Install(database)
	t.Cleanup(func() { (&instance.Environment{}).Install(database) })
}

func exec(t *testing.T, database *db.Database, query string, args ...any) {
	t.Helper()
	if _, err := database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestCallSettingsDefaultsAndEnvOverride(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		owner := testdb.User(t, database, "owner@example.com")
		saved, err := calls.Load(ctx, database)
		if err != nil {
			t.Fatal(err)
		}
		// Calls are off on a new server, as Mail is.
		if saved.Enabled || saved.P2PLimit != 4 || saved.TurnMode != config.TurnBuiltin ||
			saved.CameraMaxKbps != 2500 || saved.ScreenMaxHeight != 1440 || saved.ScreenMaxFps != 30 ||
			saved.TurnPort != 3478 || saved.RelayPorts != [2]uint16{49160, 49359} || saved.AllowPrivate ||
			len(saved.Locked) != 0 {
			t.Fatalf("%+v", saved)
		}
		if err := calls.Save(ctx, database, &appKey, owner, calls.SettingsInput{P2PLimit: ptr[uint8](5),
			CameraMaxKbps: ptr[uint32](1800)}, "calls-test", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if err := calls.Save(ctx, database, &appKey, owner, calls.SettingsInput{Enabled: ptr(true)}, "calls-test",
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		changed, _ := calls.Load(ctx, database)
		if !changed.Enabled || changed.P2PLimit != 5 || changed.CameraMaxKbps != 1800 {
			t.Fatalf("%+v", changed)
		}
		for _, input := range []calls.SettingsInput{{P2PLimit: ptr[uint8](7)}, {TurnMode: ptr(config.TurnExternal)}} {
			var invalid *calls.InvalidSettingsError
			if err := calls.Save(ctx, database, &appKey, owner, input, "calls-test", timestamp.Now()); !asInvalid(err, &invalid) {
				t.Fatalf("%+v: %v", input, err)
			}
		}

		withEnv(t, database, config.CallsConfig{P2PLimit: ptr[uint8](3)})
		locked, _ := calls.Load(ctx, database)
		if locked.P2PLimit != 3 || strings.Join(locked.Locked, ",") != "p2p_limit" {
			t.Fatalf("%+v", locked)
		}
		err = calls.Save(ctx, database, &appKey, owner, calls.SettingsInput{P2PLimit: ptr[uint8](2)}, "calls-test", timestamp.Now())
		var lockedErr *calls.LockedError
		if !asLocked(err, &lockedErr) || lockedErr.Field != "p2p_limit" {
			t.Fatal(err)
		}
	})
}

func asInvalid(err error, target **calls.InvalidSettingsError) bool {
	e, ok := err.(*calls.InvalidSettingsError)
	*target = e
	return ok
}

func asLocked(err error, target **calls.LockedError) bool {
	e, ok := err.(*calls.LockedError)
	*target = e
	return ok
}

// ---- ICE servers ----

func settings(mode config.TurnMode) calls.Settings {
	secret, _ := secretbox.EncryptSecret(&[32]byte{7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7,
		7, 7, 7, 7, 7, 7, 7, 7}, "shared")
	return calls.Settings{Enabled: true, P2PLimit: 4, Route: config.RouteP2P, MaxPeople: 25, SfuPort: 3479,
		SfuEnabled: true, TurnMode: mode, TurnURLs: []string{"turns:turn.example.com:443"}, TurnSecret: secret,
		CameraMaxKbps: 2500, ScreenMaxHeight: 1440, ScreenMaxFps: 30, PublicIP: netip.MustParseAddr("203.0.113.7"),
		TurnPort: 3478, RelayPorts: [2]uint16{49160, 49359}}
}

var sevens = [32]byte{7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7}

func TestTurnCredentialsAreCoturnRestOnes(t *testing.T) {
	user, _ := id.Parse("01a1dae8-6a9a-76f4-97ed-702f91ad9fcd")
	username, password := calls.TurnCredentials([]byte("secret"), user, 1_700_000_000, 3600)
	// echo -n "$username" | openssl dgst -sha1 -hmac secret -binary | base64
	if username != "1700003600:01a1dae8-6a9a-76f4-97ed-702f91ad9fcd" || password != "R/IY3tHIQIyQhDt2KlD0fXG2RgI=" {
		t.Fatal(username, password)
	}
}

func TestIceServersByMode(t *testing.T) {
	user := id.New()
	if servers := calls.IceServers(settings(config.TurnOff), &sevens, user, 1); len(servers) != 0 {
		t.Fatal(servers)
	}
	builtin := calls.IceServers(settings(config.TurnBuiltin), &sevens, user, 1)
	secret := calls.BuiltinSecret(&sevens)
	username, password := calls.TurnCredentials(secret[:], user, 1, calls.CredentialTTL)
	if builtin[0].URLs[0] != "stun:203.0.113.7:3478" || builtin[0].Username != nil ||
		builtin[1].URLs[0] != "turn:203.0.113.7:3478?transport=udp" || *builtin[1].Username != username ||
		*builtin[1].Credential != password {
		t.Fatalf("%+v", builtin)
	}
	if servers := calls.IceServers(settings(config.TurnBuiltin), nil, user, 1); len(servers) != 0 {
		t.Fatal("no app key, no TURN")
	}
	v6 := settings(config.TurnBuiltin)
	v6.PublicIP = netip.MustParseAddr("2001:db8::7")
	if servers := calls.IceServers(v6, &sevens, user, 1); servers[0].URLs[0] != "stun:[2001:db8::7]:3478" {
		t.Fatal(servers[0].URLs)
	}
	external := calls.IceServers(settings(config.TurnExternal), &sevens, user, 1)
	_, password = calls.TurnCredentials([]byte("shared"), user, 1, calls.CredentialTTL)
	if len(external) != 1 || external[0].URLs[0] != "turns:turn.example.com:443" || *external[0].Credential != password {
		t.Fatalf("%+v", external)
	}
	encoded, _ := json.Marshal(builtin[0])
	if string(encoded) != `{"urls":["stun:203.0.113.7:3478"],"username":null,"credential":null}` {
		t.Fatal(string(encoded))
	}
}

func TestCredentialsOutlastALongCall(t *testing.T) {
	servers := calls.IceServers(settings(config.TurnBuiltin), &sevens, id.New(), 1_000)
	if expiry, _, _ := strings.Cut(*servers[1].Username, ":"); expiry != "87400" {
		t.Fatal(expiry)
	}
}

// ---- Admin → Calls ----

type admin struct {
	t      *testing.T
	server *httptest.Server
	token  string
}

func newAdmin(t *testing.T, database *db.Database, key *[32]byte) (admin, id.ID) {
	t.Helper()
	router := httpx.NewRouter()
	calls.Register(router, session.NewAuthenticator(database, session.SecureCookies()), database, key)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	root := testdb.User(t, database, "root@example.com")
	exec(t, database, "UPDATE users SET installation_admin = 1 WHERE id = $1", root)
	return admin{t, server, testdb.Session(t, database, root)}, root
}

func (a admin) do(method, path string, body any) (int, map[string]any, []any) {
	a.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	request, _ := http.NewRequest(method, a.server.URL+"/api/v1/admin"+path, reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Authorization", "Bearer "+a.token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		a.t.Fatal(err)
	}
	defer response.Body.Close()
	var decoded any
	_ = json.NewDecoder(response.Body).Decode(&decoded)
	object, _ := decoded.(map[string]any)
	list, _ := decoded.([]any)
	return response.StatusCode, object, list
}

func TestAdminReadsAndSavesCallSettings(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		a, root := newAdmin(t, database, &appKey)
		// An open call in #general with one device.
		workspace := testdb.Workspace(t, database, root, "Acme")
		call, now := id.New(), timestamp.Now()
		var conversation id.ID
		if err := database.Pool().QueryRowContext(context.Background(), "SELECT id FROM chat_conversations "+
			"WHERE workspace_id = $1 AND name = 'general'", workspace).Scan(&conversation); err != nil {
			t.Fatal(err)
		}
		exec(t, database, "INSERT INTO calls (id, workspace_id, conversation_id, started_by, started_at) VALUES ($1, $2, $3, $4, $5)",
			call, workspace, conversation, root, now)
		exec(t, database, "INSERT INTO call_participants (id, call_id, user_id, device_id, joined_at, last_seen_at) "+
			"VALUES ($1, $2, $3, 'a', $4, $4)", id.New(), call, root, now)

		status, view, _ := a.do("GET", "/settings/calls", nil)
		if status != 200 || view["enabled"] != false || view["p2p_limit"] != 4.0 || view["turn_mode"] != "builtin" ||
			view["turn_port"] != 3478.0 || view["relay_ports"] != "49160-49359" {
			t.Fatalf("%d %v", status, view)
		}
		active := view["active"].([]any)
		if len(active) != 1 || active[0].(map[string]any)["conversation_name"] != "general" ||
			active[0].(map[string]any)["participants"] != 1.0 || active[0].(map[string]any)["started_at"] != float64(now) {
			t.Fatal(active)
		}

		status, saved, _ := a.do("PUT", "/settings/calls", map[string]any{"p2p_limit": 3, "screen_max_height": 1080,
			"turn_mode": "external", "turn_urls": []string{"turn:turn.example.com:3478"}, "turn_secret": "shh"})
		if status != 200 || saved["p2p_limit"] != 3.0 || saved["screen_max_height"] != 1080.0 ||
			saved["turn_mode"] != "external" || saved["turn_secret_set"] != true {
			t.Fatalf("%d %v", status, saved)
		}
		if status, body, _ := a.do("PUT", "/settings/calls", map[string]any{"p2p_limit": 9}); status != 422 ||
			body["code"] != "invalid_call_settings" {
			t.Fatal(status, body)
		}
		status, _, servers := a.do("GET", "/calls/ice-test", nil)
		if status != 200 || servers[0].(map[string]any)["urls"].([]any)[0] != "turn:turn.example.com:3478" {
			t.Fatal(status, servers)
		}
		if count := scalar(t, database, "SELECT COUNT(*) FROM audit_events WHERE action = 'instance.calls_updated'"); count != 1 {
			t.Fatal("audit rows", count)
		}
	})
}

func scalar(t *testing.T, database *db.Database, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSfuSettingsDefaultsEnvLockAndSave(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		a, _ := newAdmin(t, database, &appKey)
		saved, _ := calls.Load(context.Background(), database)
		if saved.Route != config.RouteP2P || saved.MaxPeople != 25 || saved.SfuPort != 3479 {
			t.Fatalf("%+v", saved)
		}
		status, view, _ := a.do("PUT", "/settings/calls", map[string]any{"route": "relay", "max_people": 40})
		if status != 200 || view["route"] != "relay" || view["max_people"] != 40.0 || view["sfu_port"] != 3479.0 {
			t.Fatal(status, view)
		}
		if status, _, _ := a.do("PUT", "/settings/calls", map[string]any{"max_people": 101}); status != 422 {
			t.Fatal(status)
		}
		if status, _, _ := a.do("PUT", "/settings/calls", map[string]any{"route": "mesh"}); status != 400 {
			t.Fatal("an unknown route is a bad body", status)
		}
		withEnv(t, database, config.CallsConfig{Route: ptr(config.RouteRelay)})
		_, view, _ = a.do("GET", "/settings/calls", nil)
		if locked := view["locked"].([]any); len(locked) != 1 || locked[0] != "route" {
			t.Fatal(view["locked"])
		}
		if status, _, _ := a.do("PUT", "/settings/calls", map[string]any{"route": "p2p"}); status != 409 {
			t.Fatal(status)
		}
	})
}

func TestNonRootCannotSave(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		a, _ := newAdmin(t, database, &appKey)
		bea := testdb.User(t, database, "bea@example.com")
		a.token = testdb.Session(t, database, bea)
		for _, c := range [][2]string{{"GET", "/settings/calls"}, {"PUT", "/settings/calls"}, {"GET", "/calls/ice-test"}} {
			var body any
			if c[0] == "PUT" {
				body = map[string]any{"enabled": false}
			}
			if status, problem, _ := a.do(c[0], c[1], body); status != 403 || problem["code"] != "forbidden" {
				t.Fatal(c, status, problem)
			}
		}
	})
}

func TestLockedFieldRejected(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		a, _ := newAdmin(t, database, &appKey)
		withEnv(t, database, config.CallsConfig{P2PLimit: ptr[uint8](3)})
		_, view, _ := a.do("GET", "/settings/calls", nil)
		if locked := view["locked"].([]any); len(locked) != 1 || locked[0] != "p2p_limit" {
			t.Fatal(view["locked"])
		}
		status, body, _ := a.do("PUT", "/settings/calls", map[string]any{"p2p_limit": 2})
		if status != 409 || body["code"] != "set_by_environment" || body["detail"] !=
			"ORBIT_CALLS_P2P_LIMIT sets this on the server. Change the environment variable and restart Orbit." {
			t.Fatal(status, body)
		}
	})
}

func TestSecretNeverReturned(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		a, _ := newAdmin(t, database, &appKey)
		status, saved, _ := a.do("PUT", "/settings/calls", map[string]any{"turn_mode": "external",
			"turn_urls": []string{"turn:t.example.com"}, "turn_secret": "hunter2"})
		encoded, _ := json.Marshal(saved)
		if status != 200 || strings.Contains(string(encoded), "hunter2") {
			t.Fatal(status, string(encoded))
		}
		_, view, _ := a.do("GET", "/settings/calls", nil)
		if encoded, _ := json.Marshal(view); strings.Contains(string(encoded), "hunter2") {
			t.Fatal(string(encoded))
		}
	})
}

// Review focus 4: an external TURN server without a secret is refused, and nothing is saved.
func TestExternalTurnNeedsSecret(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		a, _ := newAdmin(t, database, &appKey)
		status, body, _ := a.do("PUT", "/settings/calls", map[string]any{"turn_mode": "external",
			"turn_urls": []string{"turn:t.example.com"}, "p2p_limit": 5})
		if status != 422 || body["code"] != "invalid_call_settings" ||
			body["detail"] != "an external TURN server needs its URLs and its shared secret" {
			t.Fatal(status, body)
		}
		saved, _ := calls.Load(context.Background(), database)
		if saved.TurnMode != config.TurnBuiltin || saved.P2PLimit != 4 || len(saved.TurnURLs) != 0 {
			t.Fatalf("%+v", saved)
		}
	})
}

func TestSavingWithoutAnAppKeyIsRefused(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		a, _ := newAdmin(t, database, nil)
		if status, body, _ := a.do("PUT", "/settings/calls", map[string]any{"enabled": false}); status != 409 ||
			body["code"] != "app_key_missing" {
			t.Fatal(status, body)
		}
	})
}
