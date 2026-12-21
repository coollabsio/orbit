package assistant

import (
	"time"

	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"

	"github.com/coollabsio/orbit/server/internal/assistant/model"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Errors of the settings and of resolving a workspace's model.
var (
	// ErrNotConfigured: neither the workspace nor the instance has a model.
	ErrNotConfigured = errors.New("assistant: no model is set up")
	// ErrDisabled: the workspace turned the assistant off.
	ErrDisabled = errors.New("assistant: turned off for this workspace")
	// ErrUnavailable: the member may not use the assistant (a guest).
	ErrUnavailable = errors.New("assistant: not available to this member")
	// ErrNoToolSupport: Test connection found that the model does not call tools.
	ErrNoToolSupport = errors.New("this model cannot call tools, so it cannot run the assistant")
	// ErrAppKeyMissing: an API key cannot be saved or read without ORBIT_APP_KEY.
	ErrAppKeyMissing = errors.New("saving an AI key needs ORBIT_APP_KEY")
)

// DefaultStepCap is the most model turns of one run.
const DefaultStepCap = 25

// MaxUploadLimit is the largest file size an admin may allow: an upload is held in memory while it is checked, and
// the model reads at most 5 MB of a file natively and 100 KB of its text, so a larger file would cost memory for nothing.
const MaxUploadLimit = 25 << 20

// Settings reads and writes the instance and workspace model settings.
type Settings struct {
	db    *db.Database
	key   *[32]byte
	probe func(ctx context.Context, cfg model.Config) (model.Capabilities, error)
	now   func() time.Time
}

// NewSettings uses appKey to seal API keys; without it, keys cannot be saved.
func NewSettings(database *db.Database, appKey *config.AppKey) *Settings {
	s := &Settings{db: database, probe: model.Probe, now: time.Now}
	if appKey != nil {
		key := [32]byte(*appKey)
		s.key = &key
	}
	return s
}

// ModelInput is a model choice from a settings form. APIKey: absent keeps the saved key, null clears it.
type ModelInput struct {
	Provider string
	BaseURL  string
	Model    string
	APIKey   httpx.Patch[string]
}

// InstanceInput is a save of Admin → AI. A nil or empty-provider Model clears the instance model.
type InstanceInput struct {
	Model                 ModelInput
	StepCap               *int
	UploadLimitBytes      *int64
	UserRunsPerMonth      httpx.Patch[int64]
	WorkspaceRunsPerMonth httpx.Patch[int64]
}

// WorkspaceInput is a save of Workspace settings → AI. Override nil: use the instance model.
type WorkspaceInput struct {
	Enabled  bool
	Override *ModelInput
}

// ModelView is a saved model without its key.
type ModelView struct {
	Provider     string             `json:"provider"`
	BaseURL      string             `json:"base_url"`
	Model        string             `json:"model"`
	HasKey       bool               `json:"has_key"`
	KeyHint      string             `json:"key_hint"`
	Capabilities model.Capabilities `json:"capabilities"`
}

// InstanceSettings is what Admin → AI shows.
type InstanceSettings struct {
	ModelView
	StepCap               int    `json:"step_cap"`
	UploadLimitBytes      int64  `json:"upload_limit_bytes"`
	UserRunsPerMonth      *int64 `json:"user_runs_per_month"`
	WorkspaceRunsPerMonth *int64 `json:"workspace_runs_per_month"`
}

// WorkspaceSettings is what Workspace settings → AI shows.
type WorkspaceSettings struct {
	Enabled            bool `json:"enabled"`
	UseInstance        bool `json:"use_instance"`
	InstanceConfigured bool `json:"instance_configured"`
	ModelView
}

// Resolved is the model a workspace's runs use.
type Resolved struct {
	Config       model.Config
	KeySource    string
	StepCap      int
	Capabilities model.Capabilities
}

// savedModel is the model columns of a settings row.
type savedModel struct {
	provider, baseURL, model sql.NullString
	apiKey                   []byte
	capabilities             string
}

func (m savedModel) set() bool { return m.provider.Valid && m.provider.String != "" }

func (s *Settings) seal(secret string) ([]byte, error) {
	if s.key == nil {
		return nil, ErrAppKeyMissing
	}
	return secretbox.EncryptSecret(s.key, secret)
}

func (s *Settings) open(sealed []byte) (string, error) {
	if len(sealed) == 0 {
		return "", nil
	}
	if s.key == nil {
		return "", ErrAppKeyMissing
	}
	return secretbox.DecryptSecret(s.key, sealed)
}

func (s *Settings) view(m savedModel) ModelView {
	v := ModelView{Provider: m.provider.String, BaseURL: m.baseURL.String, Model: m.model.String, HasKey: len(m.apiKey) > 0}
	_ = json.Unmarshal([]byte(m.capabilities), &v.Capabilities)
	if v.HasKey {
		if key, err := s.open(m.apiKey); err == nil {
			v.KeyHint = keyHint(key)
		}
	}
	return v
}

// keyHint shows the last four characters of a key, so admins can tell keys apart.
func keyHint(key string) string {
	runes := []rune(key)
	if len(runes) <= 4 {
		return "…"
	}
	return "…" + string(runes[len(runes)-4:])
}

// validModel checks a model choice. A workspace's own model (public) must be an https server on the public internet:
// a workspace admin chooses it, and the server must not be made to call its own network.
func validModel(in ModelInput, public bool) error {
	if !model.Provider(in.Provider).Valid() {
		return invalid("provider", "Choose Anthropic, OpenAI or an OpenAI-compatible server.")
	}
	if strings.TrimSpace(in.Model) == "" || len(in.Model) > 200 {
		return invalid("model", "Choose a model.")
	}
	if in.BaseURL == "" {
		if model.Provider(in.Provider) == model.OpenAICompatible {
			return invalid("base_url", "An OpenAI-compatible server needs its base URL, such as http://localhost:11434/v1.")
		}
		return nil
	}
	parsed, err := url.Parse(in.BaseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return invalid("base_url", "The base URL must start with http:// or https://.")
	}
	if public && !publicURL(parsed) {
		return invalid("base_url", "A workspace's own model must be an https server on the public internet. "+
			"A local server can be the instance model, in Admin → AI.")
	}
	return nil
}

// publicURL: https, and not a name or address of the server's own network. A name that resolves to a private
// address is refused when the model connects (model.Config.PublicOnly).
func publicURL(parsed *url.URL) bool {
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if parsed.Scheme != "https" || host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return files.IsPublicIP(ip)
	}
	return true
}

// InvalidError is a bad settings value; the routes answer 422 with Field and Message.
type InvalidError struct{ Field, Message string }

func (e *InvalidError) Error() string { return e.Field + ": " + e.Message }

func invalid(field, message string) error { return &InvalidError{Field: field, Message: message} }

// prepare checks in against the saved model and probes it when the model or key changes. It returns the columns
// to write. It runs before any transaction: Probe calls the provider.
func (s *Settings) prepare(ctx context.Context, in ModelInput, saved savedModel, public bool) (savedModel, error) {
	if err := validModel(in, public); err != nil {
		return savedModel{}, err
	}
	out := savedModel{provider: sql.NullString{String: in.Provider, Valid: true},
		baseURL: sql.NullString{String: in.BaseURL, Valid: in.BaseURL != ""},
		model:   sql.NullString{String: strings.TrimSpace(in.Model), Valid: true}, apiKey: saved.apiKey,
		capabilities: saved.capabilities}
	var (
		key string
		err error
	)
	keyChanged := in.APIKey.Set
	if in.APIKey.Set {
		out.apiKey = nil
		if in.APIKey.Value != nil && *in.APIKey.Value != "" {
			key = *in.APIKey.Value
			if out.apiKey, err = s.seal(key); err != nil {
				return out, err
			}
		}
	} else if key, err = s.savedKey(in, saved); err != nil {
		return out, err
	}
	if !keyChanged && saved.set() && saved.provider.String == in.Provider && saved.baseURL.String == in.BaseURL &&
		saved.model.String == out.model.String {
		return out, nil
	}
	capabilities, err := s.probe(ctx, model.Config{Provider: model.Provider(in.Provider), BaseURL: in.BaseURL,
		APIKey: key, Model: out.model.String, PublicOnly: public})
	if err != nil {
		return out, err
	}
	if !capabilities.Tools {
		return out, ErrNoToolSupport
	}
	encoded, _ := json.Marshal(capabilities)
	out.capabilities = string(encoded)
	return out, nil
}

// savedKey is the saved key for in. A saved key goes only to the provider and server it was saved for: with
// another provider or base URL the member enters the key again (or removes it), so a changed URL never receives it.
func (s *Settings) savedKey(in ModelInput, saved savedModel) (string, error) {
	if len(saved.apiKey) == 0 {
		return "", nil
	}
	if saved.provider.String != in.Provider || saved.baseURL.String != in.BaseURL {
		return "", invalid("api_key", "Enter the API key again, or remove it: a saved key is only sent to the provider and server it was saved for.")
	}
	return s.open(saved.apiKey)
}

// Test probes a model choice without saving it; a missing key falls back to the saved one (savedKey).
func (s *Settings) Test(ctx context.Context, ws *id.ID, in ModelInput) (model.Capabilities, error) {
	if err := validModel(in, ws != nil); err != nil {
		return model.Capabilities{}, err
	}
	key := ""
	if in.APIKey.Set && in.APIKey.Value != nil {
		key = *in.APIKey.Value
	} else {
		var saved savedModel
		var err error
		if ws != nil {
			saved, _, err = s.workspaceRow(ctx, *ws)
		} else {
			saved, err = s.instanceModel(ctx)
		}
		if err != nil {
			return model.Capabilities{}, err
		}
		if key, err = s.savedKey(in, saved); err != nil {
			return model.Capabilities{}, err
		}
	}
	return s.probe(ctx, model.Config{Provider: model.Provider(in.Provider), BaseURL: in.BaseURL, APIKey: key,
		Model: strings.TrimSpace(in.Model), PublicOnly: ws != nil})
}

const instanceColumns = "provider, base_url, api_key, model, capabilities, step_cap, upload_limit_bytes, " +
	"user_runs_per_month, workspace_runs_per_month"

func (s *Settings) instanceRow(ctx context.Context) (savedModel, InstanceSettings, error) {
	var (
		m              savedModel
		out            InstanceSettings
		users, wspaces sql.NullInt64
	)
	err := s.db.Pool().QueryRowContext(ctx, "SELECT "+instanceColumns+" FROM assistant_instance_settings WHERE id = 'instance'").
		Scan(&m.provider, &m.baseURL, &m.apiKey, &m.model, &m.capabilities, &out.StepCap, &out.UploadLimitBytes, &users, &wspaces)
	if errors.Is(err, sql.ErrNoRows) {
		return savedModel{capabilities: "{}"}, InstanceSettings{StepCap: DefaultStepCap, UploadLimitBytes: 10 << 20}, nil
	}
	if err != nil {
		return m, out, err
	}
	if users.Valid {
		out.UserRunsPerMonth = &users.Int64
	}
	if wspaces.Valid {
		out.WorkspaceRunsPerMonth = &wspaces.Int64
	}
	return m, out, nil
}

func (s *Settings) instanceModel(ctx context.Context) (savedModel, error) {
	m, _, err := s.instanceRow(ctx)
	return m, err
}

// Instance is Admin → AI.
func (s *Settings) Instance(ctx context.Context) (InstanceSettings, error) {
	m, out, err := s.instanceRow(ctx)
	if err != nil {
		return out, err
	}
	out.ModelView = s.view(m)
	return out, nil
}

// SaveInstance saves Admin → AI after probing a changed model.
func (s *Settings) SaveInstance(ctx context.Context, in InstanceInput) (InstanceSettings, error) {
	saved, current, err := s.instanceRow(ctx)
	if err != nil {
		return current, err
	}
	next := savedModel{capabilities: "{}"}
	if in.Model.Provider != "" {
		if next, err = s.prepare(ctx, in.Model, saved, false); err != nil {
			return current, err
		}
	}
	if in.StepCap != nil {
		if *in.StepCap < 1 || *in.StepCap > 100 {
			return current, invalid("step_cap", "The step limit must be between 1 and 100.")
		}
		current.StepCap = *in.StepCap
	}
	if in.UploadLimitBytes != nil {
		if *in.UploadLimitBytes < 1 || *in.UploadLimitBytes > MaxUploadLimit {
			return current, invalid("upload_limit_bytes", "The file size limit must be between 1 byte and 25 MB.")
		}
		current.UploadLimitBytes = *in.UploadLimitBytes
	}
	for _, p := range []struct {
		patch httpx.Patch[int64]
		dst   **int64
		field string
	}{{in.UserRunsPerMonth, &current.UserRunsPerMonth, "user_runs_per_month"},
		{in.WorkspaceRunsPerMonth, &current.WorkspaceRunsPerMonth, "workspace_runs_per_month"}} {
		if !p.patch.Set {
			continue
		}
		if p.patch.Value != nil && *p.patch.Value < 0 {
			return current, invalid(p.field, "A limit cannot be negative.")
		}
		*p.dst = p.patch.Value
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return current, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO assistant_instance_settings (id, "+instanceColumns+", updated_at) "+
		"VALUES ('instance', $1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT (id) DO UPDATE SET provider = $1, "+
		"base_url = $2, api_key = $3, model = $4, capabilities = $5, step_cap = $6, upload_limit_bytes = $7, "+
		"user_runs_per_month = $8, workspace_runs_per_month = $9, updated_at = $10",
		next.provider, next.baseURL, next.apiKey, next.model, next.capabilities, current.StepCap, current.UploadLimitBytes,
		current.UserRunsPerMonth, current.WorkspaceRunsPerMonth, int64(timestamp.Now())); err != nil {
		return current, err
	}
	if err := tx.Commit(); err != nil {
		return current, err
	}
	return s.Instance(ctx)
}

func (s *Settings) workspaceRow(ctx context.Context, ws id.ID) (savedModel, bool, error) {
	m := savedModel{capabilities: "{}"}
	var enabled int64
	err := s.db.Pool().QueryRowContext(ctx, "SELECT enabled, provider, base_url, api_key, model, capabilities FROM "+
		"assistant_workspace_settings WHERE workspace_id = $1", ws).
		Scan(&enabled, &m.provider, &m.baseURL, &m.apiKey, &m.model, &m.capabilities)
	if errors.Is(err, sql.ErrNoRows) {
		return m, true, nil
	}
	return m, enabled != 0, err
}

// Workspace is Workspace settings → AI.
func (s *Settings) Workspace(ctx context.Context, ws id.ID) (WorkspaceSettings, error) {
	m, enabled, err := s.workspaceRow(ctx, ws)
	if err != nil {
		return WorkspaceSettings{}, err
	}
	instance, err := s.instanceModel(ctx)
	if err != nil {
		return WorkspaceSettings{}, err
	}
	return WorkspaceSettings{Enabled: enabled, UseInstance: !m.set(), InstanceConfigured: instance.set(),
		ModelView: s.view(m)}, nil
}

// SaveWorkspace saves Workspace settings → AI after probing a changed override.
func (s *Settings) SaveWorkspace(ctx context.Context, ws id.ID, in WorkspaceInput) (WorkspaceSettings, error) {
	saved, _, err := s.workspaceRow(ctx, ws)
	if err != nil {
		return WorkspaceSettings{}, err
	}
	next := savedModel{capabilities: "{}"}
	if in.Override != nil {
		if next, err = s.prepare(ctx, *in.Override, saved, true); err != nil {
			return WorkspaceSettings{}, err
		}
	}
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return WorkspaceSettings{}, err
	}
	defer tx.Rollback()
	enabled := int64(0)
	if in.Enabled {
		enabled = 1
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO assistant_workspace_settings (workspace_id, enabled, provider, base_url, "+
		"api_key, model, capabilities, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT (workspace_id) DO "+
		"UPDATE SET enabled = $2, provider = $3, base_url = $4, api_key = $5, model = $6, capabilities = $7, updated_at = $8",
		ws, enabled, next.provider, next.baseURL, next.apiKey, next.model, next.capabilities, int64(timestamp.Now())); err != nil {
		return WorkspaceSettings{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkspaceSettings{}, err
	}
	return s.Workspace(ctx, ws)
}

// Resolve is the model ws uses: its override, else the instance model.
func (s *Settings) Resolve(ctx context.Context, ws id.ID) (Resolved, error) {
	workspace, enabled, err := s.workspaceRow(ctx, ws)
	if err != nil {
		return Resolved{}, err
	}
	if !enabled {
		return Resolved{}, ErrDisabled
	}
	instance, settings, err := s.instanceRow(ctx)
	if err != nil {
		return Resolved{}, err
	}
	chosen, source := instance, KeyInstance
	if workspace.set() {
		chosen, source = workspace, KeyWorkspace
	}
	if !chosen.set() {
		return Resolved{}, ErrNotConfigured
	}
	key, err := s.open(chosen.apiKey)
	if err != nil {
		return Resolved{}, fmt.Errorf("assistant: open the %s key: %w", source, err)
	}
	out := Resolved{Config: model.Config{Provider: model.Provider(chosen.provider.String), BaseURL: chosen.baseURL.String,
		APIKey: key, Model: chosen.model.String, PublicOnly: source == KeyWorkspace}, KeySource: source, StepCap: settings.StepCap}
	_ = json.Unmarshal([]byte(chosen.capabilities), &out.Capabilities)
	return out, nil
}
