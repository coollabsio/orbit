package oauth

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

// oauthError is OAuthError: {"error": code} with no-store.
type oauthError struct {
	status int
	code   string
	cause  error
}

func (e *oauthError) Error() string { return e.code }

func invalid(code string) *oauthError { return &oauthError{status: http.StatusBadRequest, code: code} }
func throttled() *oauthError {
	return &oauthError{status: http.StatusTooManyRequests, code: "temporarily_unavailable"}
}
func unauthorized() *oauthError {
	return &oauthError{status: http.StatusUnauthorized, code: "login_required"}
}
func serverError(cause error) *oauthError {
	return &oauthError{status: http.StatusInternalServerError, code: "server_error", cause: cause}
}

type routes struct {
	*State
	auth *session.Authenticator
}

type handler func(c *httpx.Ctx) error

// Register adds the routes of oauth::router.
func Register(r *httpx.Router, state *State, auth *session.Authenticator) {
	h := &routes{State: state, auth: auth}
	public := func(fn handler) httpx.Handler { return h.wrap(true, fn) }
	private := func(fn handler) httpx.Handler { return h.wrap(false, fn) }
	r.HandleUndocumented("GET /.well-known/oauth-authorization-server", public(h.serverMetadata))
	r.HandleUndocumented("GET /.well-known/oauth-protected-resource", public(h.resourceMetadata))
	r.HandleUndocumented("GET /.well-known/oauth-protected-resource/mcp", public(h.resourceMetadata))
	r.HandleUndocumented("POST /oauth/register", public(h.register))
	r.HandleUndocumented("GET /oauth/authorize", public(h.authorize))
	r.HandleUndocumented("POST /oauth/token", public(h.token))
	r.HandleUndocumented("POST /oauth/revoke", public(h.revoke))
	r.HandleUndocumented("GET /api/v1/oauth/consent/{request_id}", private(h.consent))
	r.HandleUndocumented("POST /api/v1/oauth/consent/{request_id}", private(h.approve))
	r.HandleUndocumented("GET /api/v1/oauth/grants", private(h.grants))
	r.HandleUndocumented("DELETE /api/v1/oauth/grants/{grant_id}", private(h.disconnect))
}

// wrap adds the layers of the router (no_store, and public_cors on the public endpoints, which use no cookies)
// and writes the errors: an extractor rejection as text, an OAuthError as its JSON.
func (h *routes) wrap(public bool, fn handler) httpx.Handler {
	return func(c *httpx.Ctx) error {
		headers := c.W.Header()
		if public {
			headers.Set("Access-Control-Allow-Origin", "*")
			headers.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			headers.Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
			headers.Set("Pragma", "no-cache")
		}
		headers.Set("Cache-Control", "no-store")
		err := fn(c)
		var rej *rejection
		var oerr *oauthError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &rej):
			rej.write(c.W)
			return nil
		case errors.As(err, &oerr):
		default:
			oerr = serverError(err)
		}
		if oerr.status >= 500 && oerr.cause != nil {
			c.Info.Cause = oerr.cause.Error()
		}
		return c.JSON(oerr.status, map[string]any{"error": oerr.code})
	}
}

// dbErr turns a database error into an OAuth server error.
func dbErr(err error) error {
	if err == nil {
		return nil
	}
	return serverError(err)
}

func (h *routes) serverMetadata(c *httpx.Ctx) error {
	o := h.origin
	return c.OK(map[string]any{"issuer": o, "authorization_endpoint": o + "/oauth/authorize",
		"token_endpoint": o + "/oauth/token", "registration_endpoint": o + "/oauth/register",
		"revocation_endpoint": o + "/oauth/revoke", "scopes_supported": scopes,
		"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported": []string{"none"}, "code_challenge_methods_supported": []string{"S256"},
		"authorization_response_iss_parameter_supported": true})
}

func (h *routes) resourceMetadata(c *httpx.Ctx) error {
	return c.OK(map[string]any{"resource": h.resource, "authorization_servers": []string{h.origin},
		"scopes_supported": scopes, "bearer_methods_supported": []string{"header"},
		"resource_name": "Orbit tasks, docs, chat and mail"})
}

type registration struct {
	redirectURIs            []string
	clientName              *string
	tokenEndpointAuthMethod *string
	grantTypes              *[]string
	responseTypes           *[]string
}

func optStrings(target **[]string) func(d *decoder) *serdeError {
	return func(d *decoder) *serdeError {
		if null, err := d.isNull(); err != nil || null {
			return err
		}
		list, err := d.strings()
		*target = &list
		return err
	}
}

func optString(target **string) func(d *decoder) *serdeError {
	return func(d *decoder) (err *serdeError) {
		*target, err = d.optString()
		return err
	}
}

func (h *routes) register(c *httpx.Ctx) error {
	body, rej := jsonBody(c.R)
	if rej != nil {
		return rej
	}
	var input registration
	if rej := decodeJSON(body, func(d *decoder) *serdeError {
		return d.object("Registration", false, []field{
			{"redirect_uris", true, func(d *decoder) (err *serdeError) { input.redirectURIs, err = d.strings(); return err }},
			{"client_name", false, optString(&input.clientName)},
			{"token_endpoint_auth_method", false, optString(&input.tokenEndpointAuthMethod)},
			{"grant_types", false, optStrings(&input.grantTypes)},
			{"response_types", false, optStrings(&input.responseTypes)},
		})
	}); rej != nil {
		return rej
	}
	if !validRegistration(input) {
		return invalid("invalid_client_metadata")
	}
	name := "MCP client"
	if input.clientName != nil {
		name = *input.clientName
	}
	if strings.TrimSpace(name) == "" || len([]rune(name)) > 100 {
		return invalid("invalid_client_metadata")
	}
	clientID := "orbit-client-" + id.New().String()
	now := int64(timestamp.Now())
	ip := registrationIP(c.Info.ClientIP)
	ctx := c.Context()
	tx, err := h.db.ImmediateTransaction(ctx)
	if err != nil {
		return dbErr(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM auth_throttle_ips WHERE scope = $1 AND failed_at <= $2",
		registrationScope, now-dayMillis); err != nil {
		return dbErr(err)
	}
	var fromIP int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM auth_throttle_ips WHERE scope = $1 AND ip = $2",
		registrationScope, ip).Scan(&fromIP); err != nil {
		return dbErr(err)
	}
	if fromIP >= registrationsPerIP {
		return throttled()
	}
	count, err := clientCount(ctx, tx)
	if err != nil {
		return dbErr(err)
	}
	if count >= maxClients {
		// Under pressure, a client that is not in use goes after the time an authorization takes.
		if _, err := prune(ctx, tx, now, requestMillis); err != nil {
			return dbErr(err)
		}
		if count, err = clientCount(ctx, tx); err != nil {
			return dbErr(err)
		}
		if count >= maxClients {
			if err := tx.Commit(); err != nil {
				return dbErr(err)
			}
			return invalid("temporarily_unavailable")
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO auth_throttle_ips (scope, ip, failed_at) VALUES ($1, $2, $3)",
		registrationScope, ip, now); err != nil {
		return dbErr(err)
	}
	redirects, _ := jsonx.Marshal(input.redirectURIs)
	if _, err := tx.ExecContext(ctx, "INSERT INTO oauth_clients (id, name, redirect_uris, created_at) VALUES ($1, $2, $3, $4)",
		clientID, name, string(redirects), now); err != nil {
		return dbErr(err)
	}
	if err := tx.Commit(); err != nil {
		return dbErr(err)
	}
	return c.Created(map[string]any{"client_id": clientID, "client_name": name, "client_id_issued_at": now / 1000,
		"redirect_uris": input.redirectURIs, "token_endpoint_auth_method": "none",
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}, "scope": scope})
}

func validRegistration(input registration) bool {
	if len(input.redirectURIs) == 0 || len(input.redirectURIs) > 10 {
		return false
	}
	for _, uri := range input.redirectURIs {
		if !validRedirect(uri) {
			return false
		}
	}
	if input.tokenEndpointAuthMethod != nil && *input.tokenEndpointAuthMethod != "none" {
		return false
	}
	if input.grantTypes != nil {
		if len(*input.grantTypes) == 0 {
			return false
		}
		for _, t := range *input.grantTypes {
			if t != "authorization_code" && t != "refresh_token" {
				return false
			}
		}
	}
	if input.responseTypes != nil && !(len(*input.responseTypes) == 1 && (*input.responseTypes)[0] == "code") {
		return false
	}
	return true
}

// registrationIP is the address that registrations count against: an IPv6 client usually holds a whole /64.
func registrationIP(ip netip.Addr) string {
	if !ip.IsValid() {
		return "0.0.0.0"
	}
	ip = ip.Unmap()
	if ip.Is6() {
		prefix, _ := ip.Prefix(64)
		return prefix.Addr().String()
	}
	return ip.String()
}

func clientCount(ctx context.Context, tx *sql.Tx) (int64, error) {
	var count int64
	err := tx.QueryRowContext(ctx, "SELECT count(*) FROM oauth_clients").Scan(&count)
	return count, err
}

// parsedURL is what the flow reads of a URL.
type parsedURL struct {
	*url.URL
	fragment bool
}

func parseURL(raw string) (parsedURL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Opaque != "" && (u.Scheme == "http" || u.Scheme == "https") {
		return parsedURL{}, false
	}
	return parsedURL{URL: u, fragment: strings.Contains(raw, "#")}, true
}

func validRedirect(raw string) bool {
	if len(raw) > 2048 {
		return false
	}
	u, ok := parseURL(raw)
	if !ok || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	loopback := host == "localhost"
	if ip, err := netip.ParseAddr(host); err == nil {
		loopback = ip.IsLoopback()
	}
	if u.User != nil && (u.User.Username() != "" || hasPassword(u.User)) {
		return false
	}
	if u.fragment {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if !(scheme == "https" || scheme == "http" && loopback) {
		return false
	}
	for _, pair := range parsePairs(u.RawQuery) {
		switch pair[0] {
		case "code", "state", "iss", "error":
			return false
		}
	}
	return true
}

func hasPassword(user *url.Userinfo) bool {
	_, set := user.Password()
	return set
}

type authorizationRequest struct {
	responseType, clientID, redirectURI, codeChallenge, codeChallengeMethod string
	state, scope, resource                                                  *string
}

func (h *routes) authorize(c *httpx.Ctx) error {
	fields := []string{"response_type", "client_id", "redirect_uri", "code_challenge", "code_challenge_method", "state", "scope", "resource"}
	values, problem := stringFields(parsePairs(c.R.URL.RawQuery), fields, map[string]bool{"response_type": true,
		"client_id": true, "redirect_uri": true, "code_challenge": true, "code_challenge_method": true})
	if problem != "" {
		return &rejection{http.StatusBadRequest, "Failed to deserialize query string: " + problem}
	}
	opt := func(name string) *string {
		if v, ok := values[name]; ok {
			return &v
		}
		return nil
	}
	input := authorizationRequest{responseType: values["response_type"], clientID: values["client_id"],
		redirectURI: values["redirect_uri"], codeChallenge: values["code_challenge"],
		codeChallengeMethod: values["code_challenge_method"], state: opt("state"), scope: opt("scope"), resource: opt("resource")}
	decoded, decodeErr := base64.RawURLEncoding.DecodeString(input.codeChallenge)
	if input.responseType != "code" || input.codeChallengeMethod != "S256" || len(input.codeChallenge) != 43 ||
		decodeErr != nil || len(decoded) != 32 || input.state != nil && len(*input.state) > 2048 {
		return invalid("invalid_request")
	}
	if input.scope != nil && !validScopes(*input.scope) {
		return invalid("invalid_scope")
	}
	if input.resource != nil && *input.resource != h.resource {
		return invalid("invalid_target")
	}
	ctx := c.Context()
	var redirects string
	err := h.db.Pool().QueryRowContext(ctx, "SELECT redirect_uris FROM oauth_clients WHERE id = $1", input.clientID).Scan(&redirects)
	if errors.Is(err, sql.ErrNoRows) {
		return invalid("invalid_client")
	}
	if err != nil {
		return dbErr(err)
	}
	var list []string
	if err := json.Unmarshal([]byte(redirects), &list); err != nil {
		return serverError(err)
	}
	if !contains(list, input.redirectURI) {
		return invalid("invalid_request")
	}
	requestID := opaqueToken()
	now := int64(timestamp.Now())
	tx, err := h.db.ImmediateTransaction(ctx)
	if err != nil {
		return dbErr(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM oauth_requests WHERE expires_at <= $1", now); err != nil {
		return dbErr(err)
	}
	requested := scope
	if input.scope != nil {
		requested = *input.scope
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO oauth_requests (id, client_id, redirect_uri, state, pkce, resource, expires_at, mcp_scopes) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)",
		requestID, input.clientID, input.redirectURI, input.state, pkceChallenge(input.codeChallenge), h.resource,
		now+requestMillis, requested); err != nil {
		return dbErr(err)
	}
	if err := tx.Commit(); err != nil {
		return dbErr(err)
	}
	c.W.Header().Set("Location", h.origin+"/oauth/consent?request="+requestID)
	return c.Status(http.StatusSeeOther)
}

// user is the signed-in user of a consent endpoint; 401 login_required without a session.
func (h *routes) user(c *httpx.Ctx) (id.ID, error) {
	s := h.auth.Request(c.R)
	if s == nil {
		return id.ID{}, unauthorized()
	}
	return s.User.ID, nil
}

// redirectTarget is where an approval sends the code, as the consent page shows it: the host of a web or
// loopback callback, or the scheme of an app's own URL. The client chooses its name, so this is what the user
// can trust.
func redirectTarget(redirectURI string) string {
	u, ok := parseURL(redirectURI)
	if !ok {
		return redirectURI
	}
	if host := u.Hostname(); host != "" {
		if strings.Contains(host, ":") {
			return "[" + host + "]"
		}
		return strings.ToLower(host)
	}
	return strings.ToLower(u.Scheme) + ":"
}

type consentProject struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	WorkspaceID   string `json:"workspace_id"`
	WorkspaceName string `json:"workspace_name"`
}

func (h *routes) consent(c *httpx.Ctx) error {
	requestID := c.Path("request_id")
	user, err := h.user(c)
	if err != nil {
		return err
	}
	now := int64(timestamp.Now())
	nonce := opaqueToken()
	ctx := c.Context()
	tx, err := h.db.ImmediateTransaction(ctx)
	if err != nil {
		return dbErr(err)
	}
	defer tx.Rollback()
	updated, err := tx.ExecContext(ctx, "UPDATE oauth_requests SET user_id = $1, csrf_hash = $2 WHERE id = $3 AND expires_at > $4 AND code_hash IS NULL AND (user_id IS NULL OR user_id = $5)",
		user.String(), hash(nonce), requestID, now, user.String())
	if err != nil {
		return dbErr(err)
	}
	if n, err := updated.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return dbErr(err)
		}
		return invalid("invalid_request")
	}
	var client, redirectURI string
	if err := tx.QueryRowContext(ctx, "SELECT c.name, r.redirect_uri FROM oauth_clients c JOIN oauth_requests r ON r.client_id = c.id WHERE r.id = $1",
		requestID).Scan(&client, &redirectURI); err != nil {
		return dbErr(err)
	}
	rows, err := tx.QueryContext(ctx, "SELECT p.id, p.name, p.workspace_id, w.name AS workspace_name FROM projects p JOIN workspaces w ON w.id = p.workspace_id JOIN memberships m ON m.workspace_id = w.id AND m.role <> 'guest' WHERE m.user_id = $1 AND p.deleted_at IS NULL AND w.deleted_at IS NULL AND "+
		access.UserSeesProjectSQL("p.id", "m.user_id")+" ORDER BY w.name, p.name, p.id", user.String())
	if err != nil {
		return dbErr(err)
	}
	projects := []consentProject{}
	for rows.Next() {
		var p consentProject
		if err := rows.Scan(&p.ID, &p.Name, &p.WorkspaceID, &p.WorkspaceName); err != nil {
			rows.Close()
			return dbErr(err)
		}
		projects = append(projects, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return dbErr(err)
	}
	// Listed apart from projects, so a workspace without projects can still be picked.
	rows, err = tx.QueryContext(ctx, "SELECT w.id, w.name FROM workspaces w JOIN memberships m ON m.workspace_id = w.id AND m.role <> 'guest' WHERE m.user_id = $1 AND w.deleted_at IS NULL ORDER BY w.name, w.id", user.String())
	if err != nil {
		return dbErr(err)
	}
	workspaces := []map[string]any{}
	for rows.Next() {
		var wid, name string
		if err := rows.Scan(&wid, &name); err != nil {
			rows.Close()
			return dbErr(err)
		}
		workspaces = append(workspaces, map[string]any{"id": wid, "name": name})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return dbErr(err)
	}
	var requested string
	if err := tx.QueryRowContext(ctx, "SELECT mcp_scopes FROM oauth_requests WHERE id = $1", requestID).Scan(&requested); err != nil {
		return dbErr(err)
	}
	if err := tx.Commit(); err != nil {
		return dbErr(err)
	}
	return c.OK(map[string]any{"client_name": client, "redirect_to": redirectTarget(redirectURI), "scope": requested,
		"csrf_token": nonce, "workspaces": workspaces, "projects": projects})
}

type workspaceAccess struct {
	workspaceID id.ID
	projectIDs  []id.ID
	allProjects bool
}

type approval struct {
	csrfToken  string
	approved   bool
	workspaces []workspaceAccess
	scopes     []string
}

// maxWorkspaces is the most workspaces in one connection.
const maxWorkspaces = 20

func readApproval(d *decoder, input *approval) *serdeError {
	return d.object("Approval", true, []field{
		{"csrf_token", true, func(d *decoder) (err *serdeError) { input.csrfToken, err = d.stringValue(); return err }},
		{"approved", true, func(d *decoder) (err *serdeError) { input.approved, err = d.boolValue(); return err }},
		{"workspaces", false, func(d *decoder) *serdeError {
			input.workspaces = nil
			return d.list(func(int) *serdeError {
				var w workspaceAccess
				err := d.object("WorkspaceAccess", true, []field{
					{"workspace_id", true, func(d *decoder) (err *serdeError) { w.workspaceID, err = d.idValue(); return err }},
					{"project_ids", false, func(d *decoder) *serdeError {
						w.projectIDs = nil
						return d.list(func(int) *serdeError {
							project, err := d.idValue()
							w.projectIDs = append(w.projectIDs, project)
							return err
						})
					}},
					{"all_projects", false, func(d *decoder) (err *serdeError) { w.allProjects, err = d.boolValue(); return err }},
				})
				input.workspaces = append(input.workspaces, w)
				return err
			})
		}},
		{"scopes", false, func(d *decoder) (err *serdeError) { input.scopes, err = d.strings(); return err }},
	})
}

func (h *routes) approve(c *httpx.Ctx) error {
	requestID := c.Path("request_id")
	body, rej := jsonBody(c.R)
	if rej != nil {
		return rej
	}
	var input approval
	if rej := decodeJSON(body, func(d *decoder) *serdeError { return readApproval(d, &input) }); rej != nil {
		return rej
	}
	user, err := h.user(c)
	if err != nil {
		return err
	}
	now := int64(timestamp.Now())
	ctx := c.Context()
	tx, err := h.db.ImmediateTransaction(ctx)
	if err != nil {
		return dbErr(err)
	}
	defer tx.Rollback()
	var clientID, redirectURI, resource, requested string
	var clientState *string
	err = tx.QueryRowContext(ctx, "SELECT client_id, redirect_uri, state, resource, mcp_scopes FROM oauth_requests WHERE id = $1 AND user_id = $2 AND csrf_hash = $3 AND expires_at > $4 AND code_hash IS NULL",
		requestID, user.String(), hash(input.csrfToken), now).Scan(&clientID, &redirectURI, &clientState, &resource, &requested)
	if errors.Is(err, sql.ErrNoRows) {
		return invalid("invalid_request")
	}
	if err != nil {
		return dbErr(err)
	}
	callback, ok := newCallback(redirectURI)
	if !ok {
		return serverError(fmt.Errorf("stored redirect URI does not parse"))
	}
	if input.approved {
		if len(input.workspaces) == 0 || len(input.workspaces) > maxWorkspaces {
			return invalid("invalid_request")
		}
		for index, a := range input.workspaces {
			for _, other := range input.workspaces[:index] {
				if other.workspaceID == a.workspaceID {
					return invalid("invalid_request")
				}
			}
			var member db.Flag
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workspaces w JOIN memberships m ON m.workspace_id = w.id AND m.role <> 'guest' WHERE w.id = $1 AND m.user_id = $2 AND w.deleted_at IS NULL)",
				a.workspaceID.String(), user.String()).Scan(&member); err != nil {
				return dbErr(err)
			}
			if !bool(member) || !a.allProjects && (len(a.projectIDs) == 0 || len(a.projectIDs) > 100) {
				return invalid("invalid_request")
			}
			if a.allProjects {
				continue
			}
			for _, project := range a.projectIDs {
				var allowed db.Flag
				if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM projects p JOIN workspaces w ON w.id = p.workspace_id JOIN memberships m ON m.workspace_id = w.id AND m.role <> 'guest' WHERE p.id = $1 AND p.workspace_id = $2 AND m.user_id = $3 AND p.deleted_at IS NULL AND w.deleted_at IS NULL AND "+
					access.UserSeesProjectSQL("p.id", "m.user_id")+")", project.String(), a.workspaceID.String(), user.String()).Scan(&allowed); err != nil {
					return dbErr(err)
				}
				if !allowed {
					return invalid("invalid_request")
				}
			}
		}
		var extra []string
		for _, s := range input.scopes {
			if !contains(scopes, s) {
				return invalid("invalid_scope")
			}
			if s != scope {
				extra = append(extra, s)
			}
		}
		extraText := strings.Join(extra, " ")
		// The token belongs to the first grant; every grant carries the first one's ID as its group.
		group := id.New()
		code := opaqueToken()
		for index, a := range input.workspaces {
			grant := group
			if index > 0 {
				grant = id.New()
			}
			projectIDs := []string{}
			if !a.allProjects {
				for _, p := range a.projectIDs {
					projectIDs = append(projectIDs, p.String())
				}
			}
			projects, _ := jsonx.Marshal(projectIDs)
			all := int64(0)
			if a.allProjects {
				all = 1
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO oauth_grants (id, client_id, user_id, workspace_id, project_ids, resource, scope, created_at, mcp_scopes, all_projects, group_id) VALUES ($1, $2, $3, $4, $5, $6, 'tasks:read', $7, $8, $9, $10)",
				grant.String(), clientID, user.String(), a.workspaceID.String(), string(projects), resource, now, extraText, all, group.String()); err != nil {
				return dbErr(err)
			}
			actor := user
			resourceID := grant
			if err := audit.Record(ctx, tx, a.workspaceID, audit.Entry{ActorID: &actor, Action: "oauth.grant.created",
				Outcome: audit.Success, ResourceType: "oauth_grant", ResourceID: &resourceID, RequestID: "oauth-consent",
				Metadata: map[string]any{"scope": grantedScopes(extraText), "all_projects": a.allProjects},
				Now:      timestamp.Millis(now)}); err != nil {
				return dbErr(err)
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE oauth_requests SET code_hash = $1, grant_id = $2, csrf_hash = NULL, expires_at = $3 WHERE id = $4",
			hash(code), group.String(), now+60_000, requestID); err != nil {
			return dbErr(err)
		}
		callback.appendPair("code", code)
	} else {
		if _, err := tx.ExecContext(ctx, "DELETE FROM oauth_requests WHERE id = $1", requestID); err != nil {
			return dbErr(err)
		}
		callback.appendPair("error", "access_denied")
	}
	if clientState != nil {
		callback.appendPair("state", *clientState)
	}
	callback.appendPair("iss", h.origin)
	if err := tx.Commit(); err != nil {
		return dbErr(err)
	}
	return c.OK(map[string]any{"redirect_uri": callback.String()})
}

func (h *routes) token(c *httpx.Ctx) error {
	pairs, rej := formPairs(c.R)
	if rej != nil {
		return rej
	}
	fields := []string{"grant_type", "client_id", "code", "redirect_uri", "code_verifier", "refresh_token", "resource", "scope"}
	values, problem := stringFields(pairs, fields, map[string]bool{"grant_type": true, "client_id": true})
	if problem != "" {
		return &rejection{http.StatusUnprocessableEntity, "Failed to deserialize form body: " + problem}
	}
	opt := func(name string) (string, bool) { v, ok := values[name]; return v, ok }
	if resource, ok := opt("resource"); ok && resource != h.resource {
		return invalid("invalid_target")
	}
	if requested, ok := opt("scope"); ok && !validScopes(requested) {
		return invalid("invalid_scope")
	}
	clientID := values["client_id"]
	now := int64(timestamp.Now())
	ctx := c.Context()
	tx, err := h.db.ImmediateTransaction(ctx)
	if err != nil {
		return dbErr(err)
	}
	defer tx.Rollback()
	var grant string
	switch values["grant_type"] {
	case "authorization_code":
		code, ok := opt("code")
		if !ok {
			return invalid("invalid_request")
		}
		verifier, ok := opt("code_verifier")
		if !ok {
			return invalid("invalid_request")
		}
		if !validVerifier(verifier) {
			return invalid("invalid_grant")
		}
		redirectURI, ok := opt("redirect_uri")
		if !ok {
			return invalid("invalid_request")
		}
		var pkce string
		var usedAt *int64
		err := tx.QueryRowContext(ctx, "SELECT grant_id, pkce, used_at FROM oauth_requests WHERE code_hash = $1 AND client_id = $2 AND redirect_uri = $3 AND expires_at > $4 AND resource = $5",
			hash(code), clientID, redirectURI, now, h.resource).Scan(&grant, &pkce, &usedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return invalid("invalid_grant")
		}
		if err != nil {
			return dbErr(err)
		}
		if !pkceVerify(pkce, verifier) {
			return invalid("invalid_grant")
		}
		if usedAt != nil {
			if err := revokeGrant(ctx, tx, grant, now); err != nil {
				return dbErr(err)
			}
			if err := tx.Commit(); err != nil {
				return dbErr(err)
			}
			return invalid("invalid_grant")
		}
		if _, err := tx.ExecContext(ctx, "UPDATE oauth_requests SET used_at = $1 WHERE code_hash = $2", now, hash(code)); err != nil {
			return dbErr(err)
		}
	case "refresh_token":
		refresh, ok := opt("refresh_token")
		if !ok {
			return invalid("invalid_request")
		}
		var usedAt *int64
		err := tx.QueryRowContext(ctx, "SELECT t.grant_id, t.refresh_used_at FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id WHERE t.refresh_hash = $1 AND t.refresh_expires_at > $2 AND g.client_id = $3 AND g.resource = $4",
			hash(refresh), now, clientID, h.resource).Scan(&grant, &usedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return invalid("invalid_grant")
		}
		if err != nil {
			return dbErr(err)
		}
		if usedAt != nil {
			if err := revokeGrant(ctx, tx, grant, now); err != nil {
				return dbErr(err)
			}
			if err := tx.Commit(); err != nil {
				return dbErr(err)
			}
			return invalid("invalid_grant")
		}
		if _, err := tx.ExecContext(ctx, "UPDATE oauth_tokens SET refresh_used_at = $1 WHERE refresh_hash = $2", now, hash(refresh)); err != nil {
			return dbErr(err)
		}
	default:
		return invalid("unsupported_grant_type")
	}
	projectsOf := "json_each(g.project_ids) j"
	if h.db.Backend() == db.Postgres {
		projectsOf = "jsonb_array_elements_text(g.project_ids::jsonb) AS j(value)"
	}
	var valid db.Flag
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM oauth_grants g JOIN users u ON u.id = g.user_id JOIN memberships m ON m.user_id = g.user_id AND m.workspace_id = g.workspace_id AND m.role <> 'guest' JOIN workspaces w ON w.id = g.workspace_id WHERE g.group_id = (SELECT group_id FROM oauth_grants WHERE id = $1) AND g.client_id = $2 AND g.revoked_at IS NULL AND u.suspended_at IS NULL AND w.deleted_at IS NULL AND (g.all_projects = 1 OR EXISTS(SELECT 1 FROM projects p, "+
		projectsOf+" WHERE p.id = j.value AND p.workspace_id = g.workspace_id AND p.deleted_at IS NULL)))", grant, clientID).Scan(&valid); err != nil {
		return dbErr(err)
	}
	if !valid {
		return invalid("invalid_grant")
	}
	var extra string
	if err := tx.QueryRowContext(ctx, "SELECT mcp_scopes FROM oauth_grants WHERE id = $1", grant).Scan(&extra); err != nil {
		return dbErr(err)
	}
	granted := grantedScopes(extra)
	if requested, ok := opt("scope"); ok {
		for _, s := range strings.Fields(requested) {
			if !contains(strings.Fields(granted), s) {
				return invalid("invalid_scope")
			}
		}
	}
	accessToken := "orbit-mcp-a-" + opaqueToken()
	refreshToken := "orbit-mcp-r-" + opaqueToken()
	if _, err := tx.ExecContext(ctx, "DELETE FROM oauth_tokens WHERE refresh_expires_at <= $1", now); err != nil {
		return dbErr(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO oauth_tokens (access_hash, refresh_hash, grant_id, access_expires_at, refresh_expires_at) VALUES ($1, $2, $3, $4, $5)",
		hash(accessToken), hash(refreshToken), grant, now+accessSeconds*1000, now+refreshMillis); err != nil {
		return dbErr(err)
	}
	if err := tx.Commit(); err != nil {
		return dbErr(err)
	}
	return c.OK(map[string]any{"access_token": accessToken, "token_type": "Bearer", "expires_in": accessSeconds,
		"refresh_token": refreshToken, "scope": granted})
}

func validVerifier(verifier string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	for _, b := range []byte(verifier) {
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.IndexByte("-._~", b) >= 0) {
			return false
		}
	}
	return true
}

func (h *routes) revoke(c *httpx.Ctx) error {
	pairs, rej := formPairs(c.R)
	if rej != nil {
		return rej
	}
	values, problem := stringFields(pairs, []string{"token", "client_id"}, map[string]bool{"token": true, "client_id": true})
	if problem != "" {
		return &rejection{http.StatusUnprocessableEntity, "Failed to deserialize form body: " + problem}
	}
	token := values["token"]
	if _, err := h.db.Pool().ExecContext(c.Context(), "UPDATE oauth_grants SET revoked_at = $1 WHERE client_id = $2 AND revoked_at IS NULL AND group_id IN (SELECT f.group_id FROM oauth_grants f JOIN oauth_tokens t ON t.grant_id = f.id WHERE t.access_hash = $3 OR t.refresh_hash = $4)",
		int64(timestamp.Now()), values["client_id"], hash(token), hash(token)); err != nil {
		return dbErr(err)
	}
	return c.Status(http.StatusOK)
}

// revokeGrant ends a connection: the grants of every workspace in the group of grant, and so its tokens.
func revokeGrant(ctx context.Context, tx *sql.Tx, grant string, now int64) error {
	_, err := tx.ExecContext(ctx, "UPDATE oauth_grants SET revoked_at = $1 WHERE revoked_at IS NULL AND group_id = (SELECT group_id FROM oauth_grants WHERE id = $2)",
		now, grant)
	return err
}

func (h *routes) grants(c *httpx.Ctx) error {
	user, err := h.user(c)
	if err != nil {
		return err
	}
	query := "SELECT g.id, g.mcp_scopes, g.all_projects, c.name AS client_name, w.name AS workspace_name, g.created_at, (SELECT json_group_array(p.name) FROM projects p JOIN json_each(g.project_ids) j ON j.value = p.id WHERE p.workspace_id = g.workspace_id AND p.deleted_at IS NULL) AS project_names FROM oauth_grants g JOIN oauth_clients c ON c.id = g.client_id JOIN workspaces w ON w.id = g.workspace_id JOIN memberships m ON m.workspace_id = w.id AND m.user_id = g.user_id AND m.role <> 'guest' WHERE g.user_id = $1 AND g.revoked_at IS NULL AND w.deleted_at IS NULL ORDER BY g.created_at DESC"
	if h.db.Backend() == db.Postgres {
		query = "SELECT g.id, g.mcp_scopes, g.all_projects, c.name AS client_name, w.name AS workspace_name, g.created_at, (SELECT COALESCE(json_agg(p.name)::text, '[]') FROM projects p JOIN jsonb_array_elements_text(g.project_ids::jsonb) AS j(value) ON j.value = p.id WHERE p.workspace_id = g.workspace_id AND p.deleted_at IS NULL) AS project_names FROM oauth_grants g JOIN oauth_clients c ON c.id = g.client_id JOIN workspaces w ON w.id = g.workspace_id JOIN memberships m ON m.workspace_id = w.id AND m.user_id = g.user_id AND m.role <> 'guest' WHERE g.user_id = $1 AND g.revoked_at IS NULL AND w.deleted_at IS NULL ORDER BY g.created_at DESC"
	}
	rows, err := h.db.Pool().QueryContext(c.Context(), query, user.String())
	if err != nil {
		return dbErr(err)
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var grantID, extra, clientName, workspaceName, projectNames string
		var all, created int64
		if err := rows.Scan(&grantID, &extra, &all, &clientName, &workspaceName, &created, &projectNames); err != nil {
			return dbErr(err)
		}
		var names any
		if err := json.Unmarshal([]byte(projectNames), &names); err != nil {
			names = []any{}
		}
		items = append(items, map[string]any{"id": grantID, "client_name": clientName, "workspace_name": workspaceName,
			"scope": grantedScopes(extra), "project_names": names, "all_projects": all != 0, "created_at": created})
	}
	if err := rows.Err(); err != nil {
		return dbErr(err)
	}
	return c.OK(map[string]any{"items": items})
}

func (h *routes) disconnect(c *httpx.Ctx) error {
	raw := c.Path("grant_id")
	grant, parseErr := id.Parse(raw)
	if parseErr != nil {
		return &rejection{http.StatusBadRequest, httpx.PathIDRejection(raw)}
	}
	user, err := h.user(c)
	if err != nil {
		return err
	}
	ctx := c.Context()
	tx, err := h.db.ImmediateTransaction(ctx)
	if err != nil {
		return dbErr(err)
	}
	defer tx.Rollback()
	var workspace string
	err = tx.QueryRowContext(ctx, "SELECT workspace_id FROM oauth_grants WHERE id = $1 AND user_id = $2", grant.String(), user.String()).Scan(&workspace)
	if errors.Is(err, sql.ErrNoRows) {
		return invalid("invalid_request")
	}
	if err != nil {
		return dbErr(err)
	}
	workspaceID, err := id.Parse(workspace)
	if err != nil {
		return serverError(err)
	}
	// The connection's other workspaces stay; its tokens stop when the last one is gone.
	if _, err := tx.ExecContext(ctx, "UPDATE oauth_grants SET revoked_at = $1 WHERE id = $2 AND revoked_at IS NULL",
		int64(timestamp.Now()), grant.String()); err != nil {
		return dbErr(err)
	}
	actor := user
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actor, Action: "oauth.grant.revoked",
		Outcome: audit.Success, ResourceType: "oauth_grant", ResourceID: &grant, RequestID: "oauth-disconnect",
		Metadata: map[string]any{}, Now: timestamp.Now()}); err != nil {
		return dbErr(err)
	}
	if err := tx.Commit(); err != nil {
		return dbErr(err)
	}
	return c.NoContent()
}

// callback is a url::Url that query_pairs_mut appends to.
type callback struct {
	base  string // up to and including the query so far
	query bool   // the URL has a query
	empty bool   // the query is empty (nothing to separate from)
}

// newCallback parses the stored redirect URI and serializes it as url::Url does for the URIs registration
// accepts (lowercase scheme and host, the default port dropped, an empty path as "/").
func newCallback(raw string) (*callback, bool) {
	u, ok := parseURL(raw)
	if !ok {
		return nil, false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" && !(scheme == "https" && port == "443" || scheme == "http" && port == "80") {
		host = net.JoinHostPort(strings.Trim(host, "[]"), port)
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	base := scheme + "://" + host + path
	cb := &callback{base: base}
	if u.ForceQuery || u.RawQuery != "" {
		cb.query = true
		cb.base += "?" + u.RawQuery
		cb.empty = u.RawQuery == ""
	}
	return cb, true
}

func (cb *callback) appendPair(name, value string) {
	switch {
	case !cb.query:
		cb.base += "?"
		cb.query = true
	case !cb.empty:
		cb.base += "&"
	}
	cb.empty = false
	cb.base += formEncode(name) + "=" + formEncode(value)
}

func (cb *callback) String() string { return cb.base }

// formEncode is form_urlencoded::byte_serialize.
func formEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '*' || c == '-' || c == '.' || c == '_':
			b.WriteByte(c)
		case c == ' ':
			b.WriteByte('+')
		default:
			b.WriteString("%" + strings.ToUpper(strconv.FormatUint(uint64(c)|0x100, 16)[1:]))
		}
	}
	return b.String()
}

func opaqueToken() string { return apitokens.OpaqueToken() }
