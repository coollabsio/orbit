package assistant

import (
	"context"
	"errors"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/assistant/model"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/session"
)

type settingsRoutes struct {
	auth     *session.Authenticator
	settings *Settings
	identity *identity.Store
}

// RegisterSettings adds Admin → AI, Workspace settings → AI and the assistant status.
func RegisterSettings(r *httpx.Router, auth *session.Authenticator, settings *Settings) {
	h := &settingsRoutes{auth: auth, settings: settings, identity: identity.NewStore(settings.db)}
	r.Handle("GET /api/v1/admin/assistant", h.getInstance)
	r.Handle("PUT /api/v1/admin/assistant", h.putInstance)
	r.Handle("POST /api/v1/admin/assistant/test", h.testInstance)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/assistant/settings", h.getWorkspace)
	r.Handle("PUT /api/v1/workspaces/{workspace_id}/assistant/settings", h.putWorkspace)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/assistant/settings/test", h.testWorkspace)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/assistant/status", h.status)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/assistant/usage", h.usage)
	r.Handle("GET /api/v1/admin/assistant/workspaces", h.listLimits)
	r.Handle("PUT /api/v1/admin/assistant/workspaces/{workspace_id}", h.putLimit)
}

// modelBody is a model choice. api_key: absent keeps the saved key, null clears it.
type modelBody struct {
	// anthropic, openai or openai_compatible; empty clears the model.
	Provider string `json:"provider" default:""`
	// Required for openai_compatible, such as http://localhost:11434/v1.
	BaseURL string              `json:"base_url" default:""`
	Model   string              `json:"model" default:""`
	APIKey  httpx.Patch[string] `json:"api_key"`
}

func (b modelBody) input() ModelInput {
	return ModelInput{Provider: b.Provider, BaseURL: b.BaseURL, Model: b.Model, APIKey: b.APIKey}
}

type instanceBody struct {
	Provider              string              `json:"provider" default:""`
	BaseURL               string              `json:"base_url" default:""`
	Model                 string              `json:"model" default:""`
	APIKey                httpx.Patch[string] `json:"api_key"`
	StepCap               *int                `json:"step_cap"`
	UploadLimitBytes      *int64              `json:"upload_limit_bytes"`
	UserRunsPerMonth      httpx.Patch[int64]  `json:"user_runs_per_month"`
	WorkspaceRunsPerMonth httpx.Patch[int64]  `json:"workspace_runs_per_month"`
}

type workspaceBody struct {
	Enabled bool `json:"enabled"`
	// null or absent: use the instance model.
	Override *modelBody `json:"override"`
}

// StatusView says whether the assistant can be used here, and whether the caller may set it up.
type StatusView struct {
	// ready, not_configured, disabled or unavailable.
	State        string `json:"state"`
	CanConfigure bool   `json:"can_configure"`
	// The member's or the workspace's runs this month, of the closest limit; null without a limit.
	Quota *Quota `json:"quota"`
}

// limitBody is an instance admin's monthly run limit for one workspace; null uses the instance's.
type limitBody struct {
	RunsPerMonthOverride *int64 `json:"runs_per_month_override"`
}

func settingsError(err error) error {
	var bad *InvalidError
	switch {
	case errors.As(err, &bad):
		return httpx.NewError(http.StatusUnprocessableEntity, "assistant_settings_invalid", "Check the AI settings", bad.Message)
	case errors.Is(err, ErrNoToolSupport):
		return httpx.NewError(http.StatusUnprocessableEntity, "assistant_model_without_tools", "This model cannot call tools",
			"The assistant needs a model that calls tools. Choose another model.")
	case errors.Is(err, model.ErrKeyRefused):
		return httpx.NewError(http.StatusUnprocessableEntity, "assistant_key_refused", "The AI key was refused",
			"The provider refused the key. Check it and try again.")
	case errors.Is(err, model.ErrModelMissing):
		return httpx.NewError(http.StatusUnprocessableEntity, "assistant_model_missing", "The AI provider has no such model",
			"Check the model name, and that the key may use it.")
	case errors.Is(err, model.ErrRateLimited), errors.Is(err, model.ErrUnavailable):
		return httpx.NewError(http.StatusBadGateway, "assistant_provider_unavailable", "The AI provider did not answer",
			"The provider is busy or cannot be reached. Check the base URL and try again.")
	case errors.Is(err, ErrAppKeyMissing):
		return httpx.NewError(http.StatusConflict, "app_key_required", "ORBIT_APP_KEY is not set",
			"Set ORBIT_APP_KEY on the server to save an AI key.")
	}
	return httpx.Internal(err)
}

func (h *settingsRoutes) requireAdmin(c *httpx.Ctx) error {
	s, err := h.auth.Require(c)
	if err != nil {
		return err
	}
	admin, err := h.identity.IsInstallationAdmin(c.Context(), s.User.ID)
	if err != nil {
		return httpx.Internal(err)
	}
	if !admin {
		return httpx.NewError(http.StatusForbidden, "installation_admin_required", "Installation administrator required",
			"Only an installation administrator may do this.")
	}
	return nil
}

func (h *settingsRoutes) getInstance(c *httpx.Ctx) error {
	if err := h.requireAdmin(c); err != nil {
		return err
	}
	out, err := h.settings.Instance(c.Context())
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(out)
}

func (h *settingsRoutes) putInstance(c *httpx.Ctx) error {
	if err := h.requireAdmin(c); err != nil {
		return err
	}
	var body instanceBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	model := modelBody{Provider: body.Provider, BaseURL: body.BaseURL, Model: body.Model, APIKey: body.APIKey}
	out, err := h.settings.SaveInstance(c.Context(), InstanceInput{Model: model.input(), StepCap: body.StepCap,
		UploadLimitBytes: body.UploadLimitBytes, UserRunsPerMonth: body.UserRunsPerMonth,
		WorkspaceRunsPerMonth: body.WorkspaceRunsPerMonth})
	if err != nil {
		return settingsError(err)
	}
	return c.OK(out)
}

func (h *settingsRoutes) testInstance(c *httpx.Ctx) error {
	if err := h.requireAdmin(c); err != nil {
		return err
	}
	var body modelBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	return h.test(c, nil, body)
}

func (h *settingsRoutes) test(c *httpx.Ctx, ws *id.ID, body modelBody) error {
	capabilities, err := h.settings.Test(c.Context(), ws, body.input())
	if err == nil && !capabilities.Tools {
		err = ErrNoToolSupport
	}
	if err != nil {
		return settingsError(err)
	}
	return c.OK(capabilities)
}

// member is the caller and their role in the path's workspace; 404 when they are not a member.
func (h *settingsRoutes) member(c *httpx.Ctx) (id.ID, *policy.Actor, error) {
	return memberOf(c, h.auth, h.settings.db)
}

func notFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "assistant_not_found", "Not found", "The workspace or conversation does not exist.")
}

func memberOf(c *httpx.Ctx, auth *session.Authenticator, database *db.Database) (id.ID, *policy.Actor, error) {
	s, err := auth.Require(c)
	if err != nil {
		return id.ID{}, nil, err
	}
	ws, err := httpx.ParseID(c.Path("workspace_id"), notFound())
	if err != nil {
		return id.ID{}, nil, err
	}
	// ChatActor includes guests: they get "unavailable" from status and are refused everywhere else.
	actor, err := access.ChatActor(c.Context(), database.Pool(), ws, s.User.ID)
	if err != nil {
		return id.ID{}, nil, httpx.Internal(err)
	}
	if actor == nil {
		return id.ID{}, nil, notFound()
	}
	return ws, actor, nil
}

func (h *settingsRoutes) manager(c *httpx.Ctx) (id.ID, error) {
	ws, actor, err := h.member(c)
	if err != nil {
		return ws, err
	}
	if !actor.Can(policy.WorkspaceUpdate) {
		return ws, httpx.NewError(http.StatusForbidden, "assistant_settings_forbidden", "Owners and admins only",
			"Only workspace owners and admins can change the AI settings.")
	}
	return ws, nil
}

func (h *settingsRoutes) getWorkspace(c *httpx.Ctx) error {
	ws, err := h.manager(c)
	if err != nil {
		return err
	}
	out, err := h.settings.Workspace(c.Context(), ws)
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(out)
}

func (h *settingsRoutes) putWorkspace(c *httpx.Ctx) error {
	ws, err := h.manager(c)
	if err != nil {
		return err
	}
	var body workspaceBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	in := WorkspaceInput{Enabled: body.Enabled}
	if body.Override != nil {
		override := body.Override.input()
		in.Override = &override
	}
	out, err := h.settings.SaveWorkspace(c.Context(), ws, in)
	if err != nil {
		return settingsError(err)
	}
	return c.OK(out)
}

func (h *settingsRoutes) testWorkspace(c *httpx.Ctx) error {
	ws, err := h.manager(c)
	if err != nil {
		return err
	}
	var body modelBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	return h.test(c, &ws, body)
}

func (h *settingsRoutes) status(c *httpx.Ctx) error {
	ws, actor, err := h.member(c)
	if err != nil {
		return err
	}
	out := statusOf(c.Context(), h.settings, ws, actor)
	if out.State == "ready" {
		q, err := h.settings.Quota(c.Context(), ws, actor.UserID, h.settings.now())
		if err != nil {
			return httpx.Internal(err)
		}
		out.Quota = q
	}
	return c.OK(out)
}

func (h *settingsRoutes) usage(c *httpx.Ctx) error {
	ws, err := h.manager(c)
	if err != nil {
		return err
	}
	out, err := h.settings.Usage(c.Context(), ws, h.settings.now())
	if err != nil {
		return httpx.Internal(err)
	}
	s, err := h.auth.Require(c)
	if err != nil {
		return err
	}
	if out.CanOverride, err = h.identity.IsInstallationAdmin(c.Context(), s.User.ID); err != nil {
		return httpx.Internal(err)
	}
	return c.OK(out)
}

// workspaceLimitsView is Admin → AI's list of workspaces with their monthly use and limit.
type workspaceLimitsView struct {
	Items []WorkspaceLimit `json:"items"`
}

func (h *settingsRoutes) listLimits(c *httpx.Ctx) error {
	if err := h.requireAdmin(c); err != nil {
		return err
	}
	items, err := h.settings.WorkspaceLimits(c.Context())
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(workspaceLimitsView{Items: items})
}

func (h *settingsRoutes) putLimit(c *httpx.Ctx) error {
	if err := h.requireAdmin(c); err != nil {
		return err
	}
	ws, err := httpx.ParseID(c.Path("workspace_id"), notFound())
	if err != nil {
		return err
	}
	var exists db.Flag
	if err := h.settings.db.Pool().QueryRowContext(c.Context(), "SELECT EXISTS (SELECT 1 FROM workspaces WHERE id = $1)", ws).
		Scan(&exists); err != nil {
		return httpx.Internal(err)
	}
	if !exists {
		return notFound()
	}
	var body limitBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	if err := h.settings.SetWorkspaceLimit(c.Context(), ws, body.RunsPerMonthOverride); err != nil {
		return settingsError(err)
	}
	return c.OK(body)
}

func statusOf(ctx context.Context, settings *Settings, ws id.ID, actor *policy.Actor) StatusView {
	out := StatusView{CanConfigure: actor.Can(policy.WorkspaceUpdate)}
	if actor.IsGuest() {
		out.State, out.CanConfigure = "unavailable", false
		return out
	}
	_, err := settings.Resolve(ctx, ws)
	switch {
	case err == nil:
		out.State = "ready"
	case errors.Is(err, ErrDisabled):
		out.State = "disabled"
	default:
		out.State = "not_configured"
	}
	return out
}
