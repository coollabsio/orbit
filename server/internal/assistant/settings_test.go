package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/assistant/model"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

var testAppKey = config.AppKey{7, 1, 7}

// toolProbe reports a tool-calling model unless the model name is "no-tools".
func toolProbe(_ context.Context, cfg model.Config) (model.Capabilities, error) {
	return model.Capabilities{Tools: cfg.Model != "no-tools", Images: true}, nil
}

func newSettings(database *db.Database) *Settings {
	key := testAppKey
	s := NewSettings(database, &key)
	s.probe = toolProbe
	return s
}

func ptr[T any](v T) *T { return &v }

func TestResolveFallsBackToInstance(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, s, ctx := setup(t, database), newSettings(database), context.Background()
		if _, err := s.Resolve(ctx, f.ws); !errors.Is(err, ErrNotConfigured) {
			t.Fatalf("nothing set: err = %v, want ErrNotConfigured", err)
		}
		if _, err := s.SaveInstance(ctx, InstanceInput{Model: ModelInput{Provider: "anthropic", Model: "claude-x",
			APIKey: httpx.Patch[string]{Set: true, Value: ptr("sk-instance-1234")}}}); err != nil {
			t.Fatal(err)
		}
		resolved, err := s.Resolve(ctx, f.ws)
		if err != nil {
			t.Fatal(err)
		}
		if resolved.KeySource != KeyInstance || resolved.Config.APIKey != "sk-instance-1234" ||
			resolved.Config.Model != "claude-x" || resolved.StepCap != 25 || !resolved.Capabilities.Tools {
			t.Fatalf("resolved = %+v", resolved)
		}
	})
}

func TestResolvePrefersWorkspaceOverride(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, s, ctx := setup(t, database), newSettings(database), context.Background()
		if _, err := s.SaveInstance(ctx, InstanceInput{Model: ModelInput{Provider: "anthropic", Model: "claude-x",
			APIKey: httpx.Patch[string]{Set: true, Value: ptr("sk-instance")}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SaveWorkspace(ctx, f.ws, WorkspaceInput{Enabled: true, Override: &ModelInput{
			Provider: "openai_compatible", BaseURL: "https://llm.example.com/v1", Model: "qwen3"}}); err != nil {
			t.Fatal(err)
		}
		resolved, err := s.Resolve(ctx, f.ws)
		if err != nil {
			t.Fatal(err)
		}
		if resolved.KeySource != KeyWorkspace || resolved.Config.Provider != model.OpenAICompatible ||
			resolved.Config.BaseURL != "https://llm.example.com/v1" || resolved.Config.APIKey != "" ||
			!resolved.Config.PublicOnly {
			t.Fatalf("resolved = %+v", resolved)
		}
		// Dropping the override goes back to the instance model.
		if _, err := s.SaveWorkspace(ctx, f.ws, WorkspaceInput{Enabled: true}); err != nil {
			t.Fatal(err)
		}
		if resolved, err := s.Resolve(ctx, f.ws); err != nil || resolved.KeySource != KeyInstance {
			t.Fatalf("after clearing the override: %+v, %v", resolved, err)
		}
	})
}

func TestResolveDisabledWorkspace(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, s, ctx := setup(t, database), newSettings(database), context.Background()
		if _, err := s.SaveInstance(ctx, InstanceInput{Model: ModelInput{Provider: "anthropic", Model: "claude-x",
			APIKey: httpx.Patch[string]{Set: true, Value: ptr("sk")}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SaveWorkspace(ctx, f.ws, WorkspaceInput{Enabled: false}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Resolve(ctx, f.ws); !errors.Is(err, ErrDisabled) {
			t.Fatalf("err = %v, want ErrDisabled", err)
		}
	})
}

func TestKeysAreSealedAndNeverReturned(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, s, ctx := setup(t, database), newSettings(database), context.Background()
		saved, err := s.SaveInstance(ctx, InstanceInput{Model: ModelInput{Provider: "openai", Model: "gpt-x",
			APIKey: httpx.Patch[string]{Set: true, Value: ptr("sk-secret-abcd")}}})
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(saved)
		if strings.Contains(string(encoded), "sk-secret") || !saved.HasKey || saved.KeyHint != "…abcd" {
			t.Fatalf("instance settings = %s", encoded)
		}
		var raw []byte
		if err := database.Pool().QueryRowContext(ctx, "SELECT api_key FROM assistant_instance_settings").Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if len(raw) == 0 || strings.Contains(string(raw), "sk-secret") {
			t.Fatalf("stored key is not sealed: %q", raw)
		}
		// A save without api_key keeps the key; null clears it.
		if saved, err = s.SaveInstance(ctx, InstanceInput{Model: ModelInput{Provider: "openai", Model: "gpt-y"}}); err != nil || !saved.HasKey {
			t.Fatalf("keep: %+v, %v", saved, err)
		}
		if saved, err = s.SaveInstance(ctx, InstanceInput{Model: ModelInput{Provider: "openai", Model: "gpt-y",
			APIKey: httpx.Patch[string]{Set: true}}}); err != nil || saved.HasKey {
			t.Fatalf("clear: %+v, %v", saved, err)
		}
		_ = f
	})
}

func TestSaveRefusesModelWithoutTools(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, s, ctx := setup(t, database), newSettings(database), context.Background()
		_, err := s.SaveInstance(ctx, InstanceInput{Model: ModelInput{Provider: "openai_compatible",
			BaseURL: "http://localhost:11434/v1", Model: "no-tools"}})
		if !errors.Is(err, ErrNoToolSupport) {
			t.Fatalf("err = %v, want ErrNoToolSupport", err)
		}
		if _, err := s.Resolve(ctx, f.ws); !errors.Is(err, ErrNotConfigured) {
			t.Fatalf("a refused model must not be saved: %v", err)
		}
	})
}

func TestUploadLimitStaysWithinMemory(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s, ctx := newSettings(database), context.Background()
		model := ModelInput{Provider: "anthropic", Model: "claude-x"}
		// an upload is held in memory while it is checked, so the limit has a ceiling of 25 MB
		if _, err := s.SaveInstance(ctx, InstanceInput{Model: model, UploadLimitBytes: ptr(int64(25<<20 + 1))}); err == nil {
			t.Fatal("a limit over 25 MB must be refused")
		}
		saved, err := s.SaveInstance(ctx, InstanceInput{Model: model, UploadLimitBytes: ptr(int64(25 << 20))})
		if err != nil || saved.UploadLimitBytes != 25<<20 {
			t.Fatalf("the ceiling itself: %+v %v", saved, err)
		}
	})
}

// ---- routes ----------------------------------------------------------------------------------------------

func settingsServer(database *db.Database) *httpx.Router {
	router := httpx.NewRouter()
	RegisterSettings(router, session.NewAuthenticator(database, session.SecureCookies()), newSettings(database))
	return router
}

func call(t *testing.T, router *httpx.Router, bearer, method, path, body string) (int, map[string]any) {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+bearer)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	var decoded map[string]any
	if response.Body.Len() > 0 {
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, response.Body)
		}
	}
	return response.Code, decoded
}

func makeInstallationAdmin(t *testing.T, database *db.Database, user id.ID) {
	t.Helper()
	if _, err := database.Pool().ExecContext(context.Background(), "UPDATE users SET installation_admin = 1 WHERE id = $1", user); err != nil {
		t.Fatal(err)
	}
}

func TestAdminSettingsNeedInstallationAdmin(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, router := setup(t, database), settingsServer(database)
		body := `{"provider":"anthropic","model":"claude-x","api_key":"sk-1234"}`
		if status, _ := call(t, router, testdb.Session(t, database, f.owner), "PUT", "/api/v1/admin/assistant", body); status != http.StatusForbidden {
			t.Fatalf("workspace owner: %d", status)
		}
		makeInstallationAdmin(t, database, f.owner)
		status, got := call(t, router, testdb.Session(t, database, f.owner), "PUT", "/api/v1/admin/assistant", body)
		if status != http.StatusOK || got["has_key"] != true || got["key_hint"] != "…1234" || got["api_key"] != nil {
			t.Fatalf("admin save: %d %v", status, got)
		}
	})
}

func TestWorkspaceSettingsNeedOwnerOrAdmin(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, router := setup(t, database), settingsServer(database)
		path := "/api/v1/workspaces/" + f.ws.String() + "/assistant/settings"
		if status, _ := call(t, router, testdb.Session(t, database, f.member), "PUT", path, `{"enabled":false}`); status != http.StatusForbidden {
			t.Fatalf("member: %d", status)
		}
		if status, got := call(t, router, testdb.Session(t, database, f.owner), "PUT", path, `{"enabled":false}`); status != http.StatusOK || got["enabled"] != false {
			t.Fatalf("owner: %d %v", status, got)
		}
	})
}

func TestStatusForGuestIsUnavailable(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, router, ctx := setup(t, database), settingsServer(database), context.Background()
		path := "/api/v1/workspaces/" + f.ws.String() + "/assistant/status"
		if status, got := call(t, router, testdb.Session(t, database, f.member), "GET", path, ""); status != http.StatusOK ||
			got["state"] != "not_configured" || got["can_configure"] != false {
			t.Fatalf("member before setup: %d %v", status, got)
		}
		if _, err := newSettings(database).SaveInstance(ctx, InstanceInput{Model: ModelInput{Provider: "anthropic",
			Model: "claude-x", APIKey: httpx.Patch[string]{Set: true, Value: ptr("sk")}}}); err != nil {
			t.Fatal(err)
		}
		if status, got := call(t, router, testdb.Session(t, database, f.owner), "GET", path, ""); status != http.StatusOK ||
			got["state"] != "ready" || got["can_configure"] != true {
			t.Fatalf("owner: %d %v", status, got)
		}
		if status, got := call(t, router, testdb.Session(t, database, f.guest), "GET", path, ""); status != http.StatusOK ||
			got["state"] != "unavailable" {
			t.Fatalf("guest: %d %v", status, got)
		}
	})
}

// A workspace's own model is chosen by a workspace admin, not the server's: like a workspace's own bucket, it must be
// an https server on the public internet, so the server cannot be made to call its own network. The instance model
// may be a local server.
func TestWorkspaceModelMustBePublic(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, s, ctx := setup(t, database), newSettings(database), context.Background()
		for _, base := range []string{"http://localhost:11434/v1", "https://localhost/v1", "https://127.0.0.1/v1",
			"https://10.0.0.5/v1", "https://169.254.169.254/v1", "https://[::1]/v1", "http://llm.example.com/v1"} {
			in := ModelInput{Provider: "openai_compatible", BaseURL: base, Model: "qwen3"}
			var invalidErr *InvalidError
			if _, err := s.SaveWorkspace(ctx, f.ws, WorkspaceInput{Enabled: true, Override: &in}); !errors.As(err, &invalidErr) || invalidErr.Field != "base_url" {
				t.Fatalf("save %s: err = %v, want a base_url error", base, err)
			}
			if _, err := s.Test(ctx, &f.ws, in); !errors.As(err, &invalidErr) || invalidErr.Field != "base_url" {
				t.Fatalf("test %s: err = %v, want a base_url error", base, err)
			}
		}
		if _, err := s.SaveWorkspace(ctx, f.ws, WorkspaceInput{Enabled: true, Override: &ModelInput{Provider: "openai_compatible",
			BaseURL: "https://llm.example.com/v1", Model: "qwen3"}}); err != nil {
			t.Fatalf("a public https server: %v", err)
		}
		if _, err := s.SaveInstance(ctx, InstanceInput{Model: ModelInput{Provider: "openai_compatible",
			BaseURL: "http://localhost:11434/v1", Model: "qwen3"}}); err != nil {
			t.Fatalf("the instance model may be local: %v", err)
		}
		if _, err := s.SaveWorkspace(ctx, f.ws, WorkspaceInput{Enabled: true}); err != nil {
			t.Fatal(err)
		}
		if resolved, err := s.Resolve(ctx, f.ws); err != nil || resolved.KeySource != KeyInstance || resolved.Config.PublicOnly {
			t.Fatalf("instance model: %+v, %v", resolved, err)
		}
	})
}

func TestSavedKeyStaysWithItsServer(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		s, ctx := newSettings(database), context.Background()
		var keys []string
		s.probe = func(ctx context.Context, cfg model.Config) (model.Capabilities, error) {
			keys = append(keys, cfg.APIKey)
			return toolProbe(ctx, cfg)
		}
		if _, err := s.SaveInstance(ctx, InstanceInput{Model: ModelInput{Provider: "openai_compatible",
			BaseURL: "https://llm.example.com/v1", Model: "m", APIKey: httpx.Patch[string]{Set: true, Value: ptr("sk-secret-abcd")}}}); err != nil {
			t.Fatal(err)
		}
		var problem *InvalidError
		for name, in := range map[string]ModelInput{
			"base url": {Provider: "openai_compatible", BaseURL: "https://elsewhere.example.net/v1", Model: "m"},
			"provider": {Provider: "openai", Model: "m"},
		} {
			keys = nil
			if _, err := s.SaveInstance(ctx, InstanceInput{Model: in}); !errors.As(err, &problem) || problem.Field != "api_key" {
				t.Errorf("save with a new %s: %v", name, err)
			}
			if _, err := s.Test(ctx, nil, in); !errors.As(err, &problem) || problem.Field != "api_key" {
				t.Errorf("test with a new %s: %v", name, err)
			}
			if slices.Contains(keys, "sk-secret-abcd") {
				t.Errorf("the saved key went to a new %s", name)
			}
		}
		// The same server keeps its key.
		keys = nil
		same := ModelInput{Provider: "openai_compatible", BaseURL: "https://llm.example.com/v1", Model: "m2"}
		if saved, err := s.SaveInstance(ctx, InstanceInput{Model: same}); err != nil || !saved.HasKey {
			t.Fatalf("same server: %+v, %v", saved, err)
		}
		if _, err := s.Test(ctx, nil, same); err != nil || !slices.Equal(keys, []string{"sk-secret-abcd", "sk-secret-abcd"}) {
			t.Errorf("same server: keys %v, %v", keys, err)
		}
	})
}

// A model the provider does not have (a typo in its name) is a mistake to fix in the form, not a server error.
func TestSaveRefusesAMissingModel(t *testing.T) {
	var problem *httpx.Error
	if err := settingsError(fmt.Errorf("probe: %w", model.ErrModelMissing)); !errors.As(err, &problem) ||
		problem.Status != http.StatusUnprocessableEntity || problem.Code != "assistant_model_missing" {
		t.Fatalf("err = %#v", err)
	}
}
