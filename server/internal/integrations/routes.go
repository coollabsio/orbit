// Package integrations holds the routes of the GitHub App
// registration (manifest flow), the GitHub webhook, the workspace and project GitHub settings, pull request review
// with each member's GitHub token, the member's GitHub connection, and Discord events.
//
// Every problem of these routes names the Discord route as its `instance`: github.Problem.
package integrations

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/github"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

const (
	maxEventIDChars     = 200
	maxDescriptionChars = 100_000
	maxURLChars         = 2_048
)

// Options is IntegrationState.
type Options struct {
	Auth   *session.Authenticator
	Tasks  *tasks.Store
	Tokens *apitokens.Store
	Github *github.Service
	// AllowRequestOrigin: development registers the App for the browser's origin, not the public origin.
	AllowRequestOrigin bool
	// NativeRedirects are the return URLs the mobile app may use besides orbit://auth/callback
	// (ORBIT_DEV_NATIVE_REDIRECTS).
	NativeRedirects []string
}

type routes struct {
	Options
	db *db.Database
}

// Register adds the routes of integration_router.
func Register(r *httpx.Router, o Options) {
	h := &routes{Options: o, db: o.Github.DB}
	r.Handle("POST "+github.ProblemInstance, h.createDiscordEvent)
	r.Handle("POST /api/v1/integrations/github/webhook", h.githubWebhook)
	r.Handle("GET /api/v1/integrations/github/manifest/callback", h.githubManifestCallback)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/projects/{project_id}/github", h.githubProjectSettings)
	r.Handle("PUT /api/v1/workspaces/{workspace_id}/projects/{project_id}/github", h.saveGithubProjectConnection)
	r.Handle("DELETE /api/v1/workspaces/{workspace_id}/projects/{project_id}/github", h.deleteGithubProjectConnection)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/github", h.githubWorkspaceSettings)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/github/manifest", h.startGithubManifest)
	r.Handle("PUT /api/v1/workspaces/{workspace_id}/github/client", h.saveGithubAppClient)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/github/me", h.githubConnection)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/github/me", h.startGithubConnection)
	r.Handle("DELETE /api/v1/workspaces/{workspace_id}/github/me", h.deleteGithubConnection)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/projects/{project_id}/github/pulls", h.listGithubProjectPulls)
	const pull = "/api/v1/workspaces/{workspace_id}/github/pulls/{owner}/{repo}/{number}"
	r.Handle("GET "+pull, h.getGithubPull)
	r.Handle("GET "+pull+"/files", h.listGithubPullFiles)
	r.Handle("GET "+pull+"/contents", h.getGithubPullContents)
	r.Handle("GET "+pull+"/threads", h.listGithubPullThreads)
	r.Handle("POST "+pull+"/comments", h.createGithubReviewComment)
	r.Handle("PATCH "+pull+"/comments/{comment_id}", h.updateGithubReviewComment)
	r.Handle("DELETE "+pull+"/comments/{comment_id}", h.deleteGithubReviewComment)
	r.Handle("POST "+pull+"/threads/{thread_id}/replies", h.replyGithubReviewThread)
	r.Handle("PUT "+pull+"/threads/{thread_id}/resolved", h.resolveGithubReviewThread)
	r.Handle("DELETE "+pull+"/threads/{thread_id}/resolved", h.unresolveGithubReviewThread)
	r.Handle("POST "+pull+"/review", h.submitGithubReview)
	r.Handle("DELETE "+pull+"/review", h.discardGithubReview)
	r.Handle("POST "+pull+"/merge", h.mergeGithubPull)
	r.Handle("DELETE "+pull+"/branch", h.deleteGithubPullBranch)
	r.Handle("GET "+pull+"/merge-base", h.getGithubPullMergeBase)
	r.Handle("GET "+pull+"/conversation", h.listGithubPullConversation)
	r.Handle("PUT "+pull+"/viewed", h.markGithubFileViewed)
	r.Handle("DELETE "+pull+"/viewed", h.unmarkGithubFileViewed)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/github/me/finish", h.finishGithubConnection)
	r.Handle("GET /api/v1/integrations/github/user/callback", h.githubConnectionCallback)
}

var problem = github.Problem

func internal(err error) *httpx.Error { return github.Internal(err) }

// decode is ApiJson: every rejection is the same 400.
func decode(c *httpx.Ctx, dst any) error {
	if c.DecodeJSON(dst) != nil {
		return problem(http.StatusBadRequest, "invalid_request", "Invalid request",
			"The request body is not valid for this endpoint.")
	}
	return nil
}

// recordGithubChange is record_github_change: a success audit row of the workspace with no actor.
func recordGithubChange(c *httpx.Ctx, tx *sql.Tx, workspace string, action string) error {
	workspaceID, err := id.Parse(workspace)
	if err != nil {
		return internal(err)
	}
	if err := audit.Record(c.Context(), tx, workspaceID, audit.Entry{
		Action:       action,
		Outcome:      audit.Success,
		ResourceType: "github",
		RequestID:    c.RequestID(),
		Now:          timestamp.Now(),
	}); err != nil {
		return internal(err)
	}
	return nil
}

// appKey is app_key: 503 when the server has no app key.
func (h *routes) appKey() (*[32]byte, error) {
	if h.Github.Key == nil {
		return nil, problem(http.StatusServiceUnavailable, "app_key_missing", "App key missing",
			"Set the server App key before you register an App.")
	}
	return h.Github.Key, nil
}

// sessionUser is github_session_user.
func (h *routes) sessionUser(c *httpx.Ctx) (id.ID, error) {
	s := h.Auth.Request(c.R)
	if s == nil {
		return id.ID{}, problem(http.StatusUnauthorized, "authentication_required", "Authentication required",
			"A valid session is required.")
	}
	return s.User.ID, nil
}

// workspaceAccess is github_workspace_access: the member and whether they manage integrations.
func (h *routes) workspaceAccess(c *httpx.Ctx, workspace string) (workspaceID, user id.ID, canManage bool, err error) {
	user, err = h.sessionUser(c)
	if err != nil {
		return
	}
	notFound := problem(http.StatusNotFound, "github_workspace_not_found", "Workspace not found",
		"The workspace was not found.")
	workspaceID, parseErr := id.Parse(workspace)
	if parseErr != nil {
		return workspaceID, user, false, notFound
	}
	actor, actorErr := access.Actor(c.Context(), h.db.Pool(), workspaceID, user)
	if actorErr != nil {
		return workspaceID, user, false, internal(actorErr)
	}
	if actor == nil {
		return workspaceID, user, false, notFound
	}
	return workspaceID, user, actor.Can(policy.IntegrationsManage), nil
}

// projectAccess is github_project_access.
func (h *routes) projectAccess(c *httpx.Ctx, workspace, project string) (workspaceID, projectID, user id.ID,
	canManage bool, err error) {
	user, err = h.sessionUser(c)
	if err != nil {
		return
	}
	notFound := problem(http.StatusNotFound, "github_project_not_found", "Project not found",
		"The project was not found.")
	workspaceID, parseErr := id.Parse(workspace)
	if parseErr != nil {
		return workspaceID, projectID, user, false, notFound
	}
	if projectID, parseErr = id.Parse(project); parseErr != nil {
		return workspaceID, projectID, user, false, notFound
	}
	actor, actorErr := access.Actor(c.Context(), h.db.Pool(), workspaceID, user)
	if actorErr != nil {
		return workspaceID, projectID, user, false, internal(actorErr)
	}
	var exists db.Flag
	if err := h.db.Pool().QueryRowContext(c.Context(), "SELECT COUNT(*) FROM projects WHERE id = $1 AND workspace_id = $2 "+
		"AND deleted_at IS NULL AND "+access.UserSeesProjectSQL("projects.id", "$3"), project, workspace,
		user.String()).Scan(&exists); err != nil {
		return workspaceID, projectID, user, false, internal(err)
	}
	if actor == nil || !exists {
		return workspaceID, projectID, user, false, notFound
	}
	return workspaceID, projectID, user, actor.Can(policy.IntegrationsManage), nil
}

func requireManager(canManage bool) error {
	if canManage {
		return nil
	}
	return problem(http.StatusForbidden, "github_manager_required", "Manager required",
		"Only workspace owners and admins can change GitHub settings.")
}

type repositoryOption struct {
	InstallationID int64  `json:"installation_id"`
	Repository     string `json:"repository"`
}

// projectSettings is GithubProjectSettings.
type projectSettings struct {
	AppSlug       *string            `json:"app_slug"`
	InstallURL    *string            `json:"install_url"`
	Repository    *string            `json:"repository"`
	Label         *string            `json:"label"`
	Repositories  []repositoryOption `json:"repositories"`
	CanManage     bool               `json:"can_manage"`
	KeyConfigured bool               `json:"key_configured"`
	// The app is from before PR review (no OAuth client): an admin must upgrade or re-create it.
	NeedsRecreate bool `json:"needs_recreate"`
}

// workspaceSettings is GithubWorkspaceSettings.
type workspaceSettings struct {
	// The projects with a connected repository that the member sees (for their pull request lists).
	ConnectedProjects []string           `json:"connected_projects"`
	AppSlug           *string            `json:"app_slug"`
	InstallURL        *string            `json:"install_url"`
	Repositories      []repositoryOption `json:"repositories"`
	CanManage         bool               `json:"can_manage"`
	KeyConfigured     bool               `json:"key_configured"`
	NeedsRecreate     bool               `json:"needs_recreate"`
}

func installURL(slug *string) *string {
	if slug == nil {
		return nil
	}
	url := "https://github.com/apps/" + *slug + "/installations/new"
	return &url
}

func (h *routes) githubWorkspaceSettings(c *httpx.Ctx) error {
	workspace := c.Path("workspace_id")
	_, user, canManage, err := h.workspaceAccess(c, workspace)
	if err != nil {
		return err
	}
	slug, needsRecreate, err := h.appSlug(c, workspace)
	if err != nil {
		return err
	}
	rows, err := h.db.Pool().QueryContext(c.Context(), "SELECT c.project_id FROM github_project_connections c "+
		"JOIN projects p ON p.id = c.project_id WHERE c.workspace_id = $1 AND p.deleted_at IS NULL AND "+
		access.UserSeesProjectSQL("p.id", "$2")+" ORDER BY c.project_id", workspace, user.String())
	if err != nil {
		return internal(err)
	}
	connected := []string{}
	for rows.Next() {
		var project string
		if err := rows.Scan(&project); err != nil {
			rows.Close()
			return internal(err)
		}
		connected = append(connected, project)
	}
	if err := rows.Err(); err != nil {
		return internal(err)
	}
	repositories, err := h.repositories(c, workspace)
	if err != nil {
		return err
	}
	return c.OK(workspaceSettings{
		ConnectedProjects: connected,
		AppSlug:           slug,
		InstallURL:        installURL(slug),
		Repositories:      repositories,
		CanManage:         canManage,
		KeyConfigured:     h.Github.Key != nil,
		NeedsRecreate:     needsRecreate,
	})
}

func (h *routes) githubProjectSettings(c *httpx.Ctx) error {
	workspace, project := c.Path("workspace_id"), c.Path("project_id")
	_, _, _, canManage, err := h.projectAccess(c, workspace, project)
	if err != nil {
		return err
	}
	slug, needsRecreate, err := h.appSlug(c, workspace)
	if err != nil {
		return err
	}
	var repository, label *string
	if err := h.db.Pool().QueryRowContext(c.Context(), "SELECT repository, label FROM github_project_connections "+
		"WHERE workspace_id = $1 AND project_id = $2", workspace, project).Scan(&repository, &label); err != nil &&
		!errors.Is(err, sql.ErrNoRows) {
		return internal(err)
	}
	repositories, err := h.repositories(c, workspace)
	if err != nil {
		return err
	}
	return c.OK(projectSettings{
		AppSlug:       slug,
		InstallURL:    installURL(slug),
		Repository:    repository,
		Label:         label,
		Repositories:  repositories,
		CanManage:     canManage,
		KeyConfigured: h.Github.Key != nil,
		NeedsRecreate: needsRecreate,
	})
}

// appSlug is github_app_slug: the workspace app's slug, and whether it predates PR review (no OAuth client).
func (h *routes) appSlug(c *httpx.Ctx, workspace string) (*string, bool, error) {
	var (
		slug     string
		clientID *string
	)
	err := h.db.Pool().QueryRowContext(c.Context(), "SELECT slug, client_id FROM github_apps WHERE workspace_id = $1",
		workspace).Scan(&slug, &clientID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, internal(err)
	}
	return &slug, clientID == nil, nil
}

// repositories is github_repositories.
func (h *routes) repositories(c *httpx.Ctx, workspace string) ([]repositoryOption, error) {
	rows, err := h.db.Pool().QueryContext(c.Context(), "SELECT github_installation_repositories.installation_id, "+
		"github_installation_repositories.repository FROM github_installation_repositories JOIN github_installations "+
		"ON github_installations.installation_id = github_installation_repositories.installation_id "+
		"WHERE github_installations.workspace_id = $1 ORDER BY repository", workspace)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close()
	options := []repositoryOption{}
	for rows.Next() {
		var option repositoryOption
		if err := rows.Scan(&option.InstallationID, &option.Repository); err != nil {
			return nil, internal(err)
		}
		options = append(options, option)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	return options, nil
}

type projectConnectionBody struct {
	InstallationID int64  `json:"installation_id"`
	Repository     string `json:"repository"`
	Label          string `json:"label"`
}

func (h *routes) saveGithubProjectConnection(c *httpx.Ctx) error {
	var body projectConnectionBody
	if err := decode(c, &body); err != nil {
		return err
	}
	workspace, project := c.Path("workspace_id"), c.Path("project_id")
	_, _, _, canManage, err := h.projectAccess(c, workspace, project)
	if err != nil {
		return err
	}
	if err := requireManager(canManage); err != nil {
		return err
	}
	label := strings.TrimSpace(body.Label)
	if !validRepository(body.Repository) || label == "" || charCount(label) > 50 {
		return problem(http.StatusUnprocessableEntity, "invalid_github_connection", "Invalid GitHub connection",
			"Enter an installed repository and a label of at most 50 characters.")
	}
	var installed db.Flag
	if err := h.db.Pool().QueryRowContext(c.Context(), "SELECT EXISTS(SELECT 1 FROM github_installation_repositories "+
		"JOIN github_installations ON github_installations.installation_id = github_installation_repositories.installation_id "+
		"WHERE github_installations.workspace_id = $1 AND github_installation_repositories.installation_id = $2 "+
		"AND github_installation_repositories.repository = $3)", workspace, body.InstallationID,
		body.Repository).Scan(&installed); err != nil {
		return internal(err)
	}
	if !installed {
		return problem(http.StatusUnprocessableEntity, "github_repository_not_installed", "Repository not installed",
			"Install the GitHub App on this repository first.")
	}
	tx, err := h.db.ImmediateTransaction(c.Context())
	if err != nil {
		return internal(err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(c.Context(), "INSERT INTO github_project_connections (workspace_id, project_id, "+
		"installation_id, repository, label) VALUES ($1, $2, $3, $4, $5) ON CONFLICT(project_id) DO UPDATE SET "+
		"installation_id = excluded.installation_id, repository = excluded.repository, label = excluded.label "+
		"WHERE github_project_connections.installation_id != excluded.installation_id OR "+
		"github_project_connections.repository != excluded.repository OR github_project_connections.label != excluded.label",
		workspace, project, body.InstallationID, body.Repository, label)
	switch {
	case db.IsUniqueViolation(err):
		return problem(http.StatusConflict, "github_label_conflict", "GitHub label conflict",
			"Another project already uses this repository and label.")
	case err != nil:
		return internal(err)
	}
	if changed, _ := result.RowsAffected(); changed > 0 {
		if err := recordGithubChange(c, tx, workspace, "github.connection.updated"); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return internal(err)
	}
	return h.githubProjectSettings(c)
}

func (h *routes) deleteGithubProjectConnection(c *httpx.Ctx) error {
	workspace, project := c.Path("workspace_id"), c.Path("project_id")
	_, _, _, canManage, err := h.projectAccess(c, workspace, project)
	if err != nil {
		return err
	}
	if err := requireManager(canManage); err != nil {
		return err
	}
	tx, err := h.db.ImmediateTransaction(c.Context())
	if err != nil {
		return internal(err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(c.Context(), "DELETE FROM github_project_connections WHERE workspace_id = $1 "+
		"AND project_id = $2", workspace, project)
	if err != nil {
		return internal(err)
	}
	if removed, _ := result.RowsAffected(); removed > 0 {
		if err := recordGithubChange(c, tx, workspace, "github.connection.deleted"); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return internal(err)
	}
	return c.NoContent()
}

// registrationOrigin is github_registration_origin: the public HTTPS origin the App is registered for. In
// development it is the request's only Origin header.
func (h *routes) registrationOrigin(c *httpx.Ctx) (string, error) {
	candidate, ok := h.Github.PublicOrigin, true
	if h.AllowRequestOrigin {
		origins := c.R.Header.Values("Origin")
		candidate, ok = "", false
		if len(origins) == 1 {
			candidate, ok = headerText(origins[0])
		}
	}
	if ok && len(candidate) <= maxURLChars {
		if origin, valid := httpsOrigin(candidate); valid {
			return origin, nil
		}
	}
	return "", problem(http.StatusUnprocessableEntity, "github_https_required", "HTTPS required",
		"Open Orbit through a public HTTPS URL before you register the App.")
}

// httpsOrigin is the origin of an https URL with a host, no user, password, path, query or fragment
// (url::Url::origin().ascii_serialization()).
func httpsOrigin(value string) (string, bool) {
	// The WHATWG parser drops leading and trailing C0 controls and spaces.
	value = strings.Trim(value, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\t\n\x0b\x0c\r\x0e\x0f"+
		"\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f ")
	parsed, err := url.Parse(value)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Opaque != "" || parsed.Host == "" ||
		parsed.User != nil || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.ForceQuery ||
		strings.Contains(value, "#") {
		return "", false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return "", false
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	origin := "https://" + host
	if port := parsed.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n > 65535 {
			return "", false
		}
		if n != 443 {
			origin += ":" + strconv.Itoa(n)
		}
	}
	return origin, true
}

type manifestBody struct {
	Organization *string `json:"organization"`
}

type manifestStart struct {
	Action   string         `json:"action"`
	Manifest map[string]any `json:"manifest"`
}

func (h *routes) startGithubManifest(c *httpx.Ctx) error {
	var body manifestBody
	if err := decode(c, &body); err != nil {
		return err
	}
	if _, err := h.appKey(); err != nil {
		return err
	}
	workspace := c.Path("workspace_id")
	_, _, canManage, err := h.workspaceAccess(c, workspace)
	if err != nil {
		return err
	}
	if err := requireManager(canManage); err != nil {
		return err
	}
	origin, err := h.registrationOrigin(c)
	if err != nil {
		return err
	}
	organization := ""
	if body.Organization != nil {
		organization = strings.TrimSpace(*body.Organization)
	}
	if organization != "" && (len(organization) > 39 || !validOrganization(organization) ||
		strings.HasPrefix(organization, "-") || strings.HasSuffix(organization, "-")) {
		return problem(http.StatusUnprocessableEntity, "invalid_github_organization", "Invalid organization",
			"Enter a valid GitHub organization name.")
	}
	slug, needsRecreate, err := h.appSlug(c, workspace)
	if err != nil {
		return err
	}
	if slug != nil && !needsRecreate {
		return problem(http.StatusConflict, "github_app_exists", "GitHub App exists", "This workspace already has a GitHub App.")
	}
	token := identity.GenerateOpaqueToken()
	hash := sha256.Sum256([]byte(token))
	if _, err := h.db.Pool().ExecContext(c.Context(), "DELETE FROM github_app_registrations WHERE expires_at <= $1",
		timestamp.Now().Int64()); err != nil {
		return internal(err)
	}
	if _, err := h.db.Pool().ExecContext(c.Context(), "INSERT INTO github_app_registrations (state_hash, workspace_id, "+
		"expires_at, public_origin) VALUES ($1, $2, $3, $4) ON CONFLICT(workspace_id) DO UPDATE SET state_hash = "+
		"excluded.state_hash, expires_at = excluded.expires_at, public_origin = excluded.public_origin",
		hash[:], workspace, timestamp.Now().Int64()+3_600_000, origin); err != nil {
		return internal(err)
	}
	action := "https://github.com/settings/apps/new?state=" + token
	if organization != "" {
		action = "https://github.com/organizations/" + organization + "/settings/apps/new?state=" + token
	}
	return c.OK(manifestStart{
		Action: action,
		Manifest: map[string]any{
			"name":            "Orbit",
			"url":             origin,
			"hook_attributes": map[string]any{"url": origin + "/api/v1/integrations/github/webhook", "active": true},
			"redirect_url":    origin + "/api/v1/integrations/github/manifest/callback",
			"setup_url":       origin + "/settings/github?workspace=" + workspace + "&github=installed",
			"callback_urls":   []string{callbackURL(origin)},
			"public":          false,
			"default_permissions": map[string]any{
				"issues": "read", "pull_requests": "write", "contents": "write",
				"checks": "read", "statuses": "read", "metadata": "read",
			},
			"default_events": []string{
				"issues", "pull_request", "pull_request_review", "pull_request_review_comment",
				"pull_request_review_thread", "check_suite", "check_run", "status",
			},
		},
	})
}

func validOrganization(name string) bool {
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(isAlnum(c) || c == '-') {
			return false
		}
	}
	return true
}

func isAlnum(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}

type appClientBody struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

// saveGithubAppClient upgrades an app from before PR review in place: the admin gives the OAuth client from the
// app's settings on GitHub, so the installations and project connections stay.
func (h *routes) saveGithubAppClient(c *httpx.Ctx) error {
	var body appClientBody
	if err := decode(c, &body); err != nil {
		return err
	}
	key, err := h.appKey()
	if err != nil {
		return err
	}
	workspace := c.Path("workspace_id")
	_, _, canManage, err := h.workspaceAccess(c, workspace)
	if err != nil {
		return err
	}
	if err := requireManager(canManage); err != nil {
		return err
	}
	origin, err := h.registrationOrigin(c)
	if err != nil {
		return err
	}
	clientID, clientSecret := strings.TrimSpace(body.ClientID), strings.TrimSpace(body.ClientSecret)
	token := func(value string, max int) bool {
		if value == "" || len(value) > max {
			return false
		}
		for i := 0; i < len(value); i++ {
			if c := value[i]; !(isAlnum(c) || c == '.' || c == '_' || c == '-') {
				return false
			}
		}
		return true
	}
	if !token(clientID, 100) || !token(clientSecret, 200) {
		return problem(http.StatusUnprocessableEntity, "invalid_github_client", "Invalid OAuth client",
			"Copy the Client ID and a new client secret from the app's settings on GitHub.")
	}
	secret, err := secretbox.EncryptSecret(key, clientSecret)
	if err != nil {
		return internal(err)
	}
	tx, err := h.db.ImmediateTransaction(c.Context())
	if err != nil {
		return internal(err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(c.Context(), "UPDATE github_apps SET client_id = $1, client_secret_encrypted = $2, "+
		"callback_origin = $3 WHERE workspace_id = $4 AND client_id IS NULL", clientID, secret, origin, workspace)
	if err != nil {
		return internal(err)
	}
	if updated, _ := result.RowsAffected(); updated != 1 {
		return problem(http.StatusConflict, "github_client_not_needed", "No upgrade needed",
			"This workspace has no GitHub App from an older Orbit version.")
	}
	if err := recordGithubChange(c, tx, workspace, "github.app.upgraded"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return internal(err)
	}
	return c.NoContent()
}

// validRepository is valid_repository: owner/repo of letters, digits, -, _ and .
func validRepository(value string) bool {
	owner, repo, ok := strings.Cut(value, "/")
	if !ok || strings.Contains(repo, "/") {
		return false
	}
	valid := func(part string) bool {
		if part == "" {
			return false
		}
		for i := 0; i < len(part); i++ {
			if c := part[i]; !(isAlnum(c) || c == '-' || c == '_' || c == '.') {
				return false
			}
		}
		return true
	}
	return valid(owner) && valid(repo)
}

// charCount is `.chars().count()`.
func charCount(text string) int { return len([]rune(text)) }

// headerText is HeaderValue::to_str: visible ASCII and tabs only.
func headerText(value string) (string, bool) {
	for i := 0; i < len(value); i++ {
		if c := value[i]; c != '\t' && (c < 0x20 || c > 0x7e) {
			return "", false
		}
	}
	return value, true
}

// header is `headers.get(name).and_then(|value| value.to_str().ok())`: the first value.
func header(c *httpx.Ctx, name string) (string, bool) {
	values := c.R.Header.Values(name)
	if len(values) == 0 {
		return "", false
	}
	return headerText(values[0])
}
