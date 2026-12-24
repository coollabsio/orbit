package apitokens

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

type routes struct {
	auth  *session.Authenticator
	store *Store
}

// Register adds the api-tokens routes.
func Register(r *httpx.Router, auth *session.Authenticator, store *Store) {
	h := &routes{auth: auth, store: store}
	r.Handle("GET /api/v1/workspaces/{workspace_id}/api-tokens", h.list)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/api-tokens", h.create)
	r.Handle("DELETE /api/v1/workspaces/{workspace_id}/api-tokens/{token_id}", h.revoke)
}

// createBody is CreateApiTokenBody.
type createBody struct {
	Name           string `json:"name"`
	ServiceAccount bool   `json:"service_account" default:""`
	// The user id of one of the workspace's agents: the token acts as that agent. Not with service_account.
	AgentID       *string  `json:"agent_id"`
	ExpiresInDays *uint16  `json:"expires_in_days"`
	ProjectIDs    []string `json:"project_ids" default:""`
	ProjectID     *string  `json:"project_id"`
	// Cover every live project of the workspace, including projects created later, instead of project_ids.
	AllProjects bool    `json:"all_projects" default:""`
	Scopes      []Scope `json:"scopes"`
}

func (h *routes) list(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	records, err := h.store.List(c.Context(), workspaceID, actorID)
	if err != nil {
		return problem(err)
	}
	return c.OK(records)
}

func (h *routes) create(c *httpx.Ctx) error {
	var body createBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	name := strings.TrimSpace(body.Name)
	requested := body.ProjectIDs
	if body.ProjectID != nil {
		requested = append(requested, *body.ProjectID)
	}
	projectIDs := []id.ID{}
	for _, raw := range requested {
		parsed, err := httpx.ParseID(raw, notFound())
		if err != nil {
			return err
		}
		if !containsID(projectIDs, parsed) {
			projectIDs = append(projectIDs, parsed)
		}
	}
	var agentID *id.ID
	if body.AgentID != nil {
		parsed, err := httpx.ParseID(*body.AgentID, notFound())
		if err != nil {
			return err
		}
		agentID = &parsed
	}
	// Projects only limit task access, so a token without a task scope stores none.
	taskScope := GrantsTasks(body.Scopes)
	if !taskScope || body.AllProjects {
		projectIDs = projectIDs[:0]
	}
	if name == "" || utf8.RuneCountInString(name) > 100 ||
		(taskScope && !body.AllProjects && len(projectIDs) == 0) ||
		!ValidCombination(body.Scopes, body.ServiceAccount) ||
		(agentID == nil && slices.Contains(body.Scopes, ChatWrite)) || (agentID != nil && (body.ServiceAccount || !ValidAgentScopes(body.Scopes))) {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_api_token", "Invalid API token",
			"Use a name of 1 to 100 characters and select at least one scope. For task access, select one or more projects or all projects. Export requires a personal token with only one scope. Integration tokens can only access tasks. Only agents can write to chat. Agent tokens cannot use export, webhook or import scopes.")
	}
	now := timestamp.Now()
	var expiresAt *timestamp.Millis
	if body.ExpiresInDays != nil {
		switch days := *body.ExpiresInDays; days {
		case 7, 30, 90, 365:
			at := now + timestamp.Millis(int64(days)*24*60*60*1000)
			expiresAt = &at
		default:
			return httpx.NewError(http.StatusUnprocessableEntity, "invalid_api_token", "Invalid API token",
				"Token expiration must be 7, 30, 90, or 365 days, or omitted for no expiration.")
		}
	}
	projects := Projects{All: body.AllProjects, Only: projectIDs}
	var issued Issued
	if agentID != nil {
		issued, err = h.store.CreateForAgent(c.Context(), workspaceID, actorID, *agentID, name, projects, body.Scopes,
			expiresAt, c.RequestID(), now)
	} else {
		issued, err = h.store.Create(c.Context(), workspaceID, actorID, name, projects, body.Scopes,
			body.ServiceAccount, expiresAt, c.RequestID(), now)
	}
	if err != nil {
		return problem(err)
	}
	c.W.Header().Set("Cache-Control", "no-store")
	return c.Created(issued)
}

func (h *routes) revoke(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	tokenID, err := httpx.ParseID(c.Path("token_id"), notFound())
	if err != nil {
		return err
	}
	if err := h.store.Revoke(c.Context(), workspaceID, tokenID, actorID, c.RequestID(), timestamp.Now()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// scope is the signed-in user (401 first) and the workspace of the path.
func (h *routes) scope(c *httpx.Ctx) (workspaceID, actorID id.ID, err error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return id.ID{}, id.ID{}, err
	}
	workspaceID, err = httpx.ParseID(c.Path("workspace_id"), notFound())
	return workspaceID, s.User.ID, err
}

func notFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "workspace_resource_not_found", "Workspace resource not found",
		"The requested workspace resource was not found.")
}

// problem is api_token_problem.
func problem(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return notFound()
	case errors.Is(err, ErrNameTaken):
		return httpx.NewError(http.StatusConflict, "service_account_name_taken", "Name taken",
			"An agent of this workspace has this name. Choose another integration name, or create the token for the agent.")
	case errors.Is(err, ErrForbidden):
		return httpx.NewError(http.StatusForbidden, "workspace_action_forbidden", "Workspace action forbidden",
			"Only workspace owners and administrators may manage API tokens. Other members may create a personal token whose only scope is `workspace:export:personal`.")
	}
	return httpx.Internal(err)
}

func containsID(ids []id.ID, want id.ID) bool {
	for _, v := range ids {
		if v == want {
			return true
		}
	}
	return false
}
