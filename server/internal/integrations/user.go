package integrations

// Connecting a member's GitHub account to the workspace's GitHub App (OAuth web flow with
// PKCE). GitHub's callback has no session (the mobile app uses the system browser), so it only keeps the code; the
// member who started the flow finishes it with their own session.

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"

	"github.com/coollabsio/orbit/server/internal/github"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	callbackPath = "/api/v1/integrations/github/user/callback"
	stateTTLMS   = 10 * 60 * 1000
	// finishTTLMS is how long the member has to finish after GitHub sent the browser back.
	finishTTLMS = 5 * 60 * 1000
	// appRedirect is the Orbit app's redirect URI (sign_in_providers::APP_REDIRECT).
	appRedirect = "orbit://auth/callback"
)

// connection is GithubConnection.
type connection struct {
	// connected, disconnected, broken (connect again), unavailable (no app) or needs_recreate.
	Status string  `json:"status"`
	Login  *string `json:"login"`
}

type connectStart struct {
	// web or mobile.
	Client string `json:"client"`
	// Mobile only: where the browser returns (the app's sign-in redirect URI).
	ReturnURL *string `json:"return_url"`
}

type connectURL struct {
	AuthorizeURL string `json:"authorize_url"`
}

func callbackURL(origin string) string { return strings.TrimRight(origin, "/") + callbackPath }

// pkceChallenge is base64url(sha256(verifier)), the S256 code challenge.
func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (h *routes) nativeRedirectAllowed(url string) bool {
	if url == appRedirect {
		return true
	}
	for _, allowed := range h.NativeRedirects {
		if allowed == url {
			return true
		}
	}
	return false
}

func (h *routes) githubConnection(c *httpx.Ctx) error {
	workspace := c.Path("workspace_id")
	workspaceID, user, _, err := h.workspaceAccess(c, workspace)
	if err != nil {
		return err
	}
	_, err = h.Github.AppClient(c.Context(), workspaceID)
	switch {
	case errors.Is(err, github.ErrAppMissing):
		return c.OK(connection{Status: "unavailable"})
	case errors.Is(err, github.ErrNeedsRecreate):
		return c.OK(connection{Status: "needs_recreate"})
	case err != nil:
		return github.TokenAPI(err)
	}
	var (
		login  string
		broken int64
	)
	err = h.db.Pool().QueryRowContext(c.Context(), "SELECT login, broken FROM github_user_connections "+
		"WHERE workspace_id = $1 AND user_id = $2", workspace, user.String()).Scan(&login, &broken)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return c.OK(connection{Status: "disconnected"})
	case err != nil:
		return internal(err)
	}
	status := "connected"
	if broken != 0 {
		status = "broken"
	}
	return c.OK(connection{Status: status, Login: &login})
}

func (h *routes) startGithubConnection(c *httpx.Ctx) error {
	var body connectStart
	if err := decode(c, &body); err != nil {
		return err
	}
	workspace := c.Path("workspace_id")
	workspaceID, user, _, err := h.workspaceAccess(c, workspace)
	if err != nil {
		return err
	}
	key, err := h.appKey()
	if err != nil {
		return err
	}
	var returnURL *string
	switch {
	case body.Client == "web" && body.ReturnURL == nil:
	case body.Client == "mobile" && body.ReturnURL != nil && h.nativeRedirectAllowed(*body.ReturnURL):
		returnURL = body.ReturnURL
	default:
		return problem(http.StatusUnprocessableEntity, "invalid_redirect", "Invalid redirect",
			"This client or return URL is not allowed.")
	}
	client, err := h.Github.AppClient(c.Context(), workspaceID)
	if err != nil {
		return github.TokenAPI(err)
	}
	token := identity.GenerateOpaqueToken()
	hash := sha256.Sum256([]byte(token))
	verifier := identity.GenerateOpaqueToken()
	verifierEncrypted, err := secretbox.EncryptSecret(key, verifier)
	if err != nil {
		return internal(err)
	}
	now := timestamp.Now().Int64()
	tx, err := h.db.ImmediateTransaction(c.Context())
	if err != nil {
		return internal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(c.Context(), "DELETE FROM github_user_authorizations WHERE expires_at <= $1", now); err != nil {
		return internal(err)
	}
	if _, err := tx.ExecContext(c.Context(), "INSERT INTO github_user_authorizations (state_hash, workspace_id, user_id, "+
		"code_verifier_encrypted, client, return_url, expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7)", hash[:], workspace,
		user.String(), verifierEncrypted, body.Client, returnURL, now+stateTTLMS); err != nil {
		return internal(err)
	}
	if err := tx.Commit(); err != nil {
		return internal(err)
	}
	origin := h.Github.PublicOrigin
	if client.CallbackOrigin != nil {
		origin = *client.CallbackOrigin
	}
	return c.OK(connectURL{AuthorizeURL: h.Github.Client.AuthorizeURL(client.ClientID, callbackURL(origin), token,
		pkceChallenge(verifier))})
}

func (h *routes) deleteGithubConnection(c *httpx.Ctx) error {
	workspace := c.Path("workspace_id")
	_, user, _, err := h.workspaceAccess(c, workspace)
	if err != nil {
		return err
	}
	tx, err := h.db.ImmediateTransaction(c.Context())
	if err != nil {
		return internal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(c.Context(), "DELETE FROM github_user_connections WHERE workspace_id = $1 AND user_id = $2",
		workspace, user.String()); err != nil {
		return internal(err)
	}
	if err := tx.Commit(); err != nil {
		return internal(err)
	}
	return c.NoContent()
}

// connectReturn is where the browser goes after GitHub's callback: github=finish&token=…, or github=failed.
type connectReturn struct {
	// The workspace the flow started in: the member may have switched workspace since.
	workspace string
	client    string
	returnURL *string
	origin    string
}

func (r connectReturn) to(c *httpx.Ctx, query string) error {
	url := strings.TrimRight(r.origin, "/") + "/profile/github?" + query
	if r.client == "mobile" && r.returnURL != nil {
		separator := "?"
		if strings.Contains(*r.returnURL, "?") {
			separator = "&"
		}
		url = *r.returnURL + separator + query
	}
	return redirect(c, url)
}

// githubConnectionCallback is GitHub's callback. It connects nothing: it keeps the code and sends the browser to
// Orbit with a one-time token. The signed-in member then finishes (POST /github/me/finish), so a link someone else
// started cannot connect the account of whoever opens it.
func (h *routes) githubConnectionCallback(c *httpx.Ctx) error {
	query, rejection := parseCallbackQuery(c.R.URL.RawQuery)
	if rejection != "" {
		httpx.PlainText(c.W, http.StatusBadRequest, rejection)
		return nil
	}
	fallback := connectReturn{client: "web", origin: h.Github.PublicOrigin}
	if query.code == nil || *query.code == "" || len(*query.code) > 200 ||
		query.state == nil || *query.state == "" || len(*query.state) > 200 {
		return fallback.to(c, "github=failed")
	}
	back, finish, ok := h.keepCode(c, *query.state, *query.code)
	if !ok {
		return fallback.to(c, "github=failed")
	}
	return back.to(c, "github=finish&token="+finish+"&workspace="+back.workspace)
}

// keepCode stores GitHub's code on the state row (once) and returns where to go with the new finish token.
func (h *routes) keepCode(c *httpx.Ctx, token, code string) (connectReturn, string, bool) {
	ctx := c.Context()
	key := h.Github.Key
	if key == nil {
		return connectReturn{}, "", false
	}
	hash := sha256.Sum256([]byte(token))
	now := timestamp.Now().Int64()
	finish := identity.GenerateOpaqueToken()
	finishHash := sha256.Sum256([]byte(finish))
	tx, err := h.db.ImmediateTransaction(ctx)
	if err != nil {
		return connectReturn{}, "", false
	}
	defer tx.Rollback()
	var back connectReturn
	var callbackOrigin *string
	if err := tx.QueryRowContext(ctx, "SELECT a.workspace_id, a.client, a.return_url, g.callback_origin "+
		"FROM github_user_authorizations a JOIN github_apps g ON g.workspace_id = a.workspace_id "+
		"WHERE a.state_hash = $1 AND a.code_encrypted IS NULL AND a.expires_at > $2", hash[:], now).Scan(&back.workspace,
		&back.client, &back.returnURL, &callbackOrigin); err != nil {
		return connectReturn{}, "", false
	}
	encrypted, err := secretbox.EncryptSecret(key, code)
	if err != nil {
		return connectReturn{}, "", false
	}
	result, err := tx.ExecContext(ctx, "UPDATE github_user_authorizations SET code_encrypted = $1, finish_hash = $2, "+
		"expires_at = $3 WHERE state_hash = $4 AND code_encrypted IS NULL", encrypted, finishHash[:], now+finishTTLMS, hash[:])
	if err != nil {
		return connectReturn{}, "", false
	}
	if updated, _ := result.RowsAffected(); updated != 1 {
		return connectReturn{}, "", false
	}
	if tx.Commit() != nil {
		return connectReturn{}, "", false
	}
	back.origin = h.Github.PublicOrigin
	if callbackOrigin != nil {
		back.origin = *callbackOrigin
	}
	return back, finish, true
}

type connectFinish struct {
	// The token GitHub's callback put in the return URL.
	Token string `json:"token"`
}

// finishGithubConnection finishes a connect flow as the signed-in member. Problems: 403 github_connect_mismatch
// (another member started this flow), 409 github_account_taken, 422 github_connect_failed (unknown, used or
// expired token; GitHub refused).
func (h *routes) finishGithubConnection(c *httpx.Ctx) error {
	var body connectFinish
	if err := decode(c, &body); err != nil {
		return err
	}
	workspace := c.Path("workspace_id")
	workspaceID, user, _, err := h.workspaceAccess(c, workspace)
	if err != nil {
		return err
	}
	key, err := h.appKey()
	if err != nil {
		return err
	}
	failed := func() error {
		return problem(http.StatusUnprocessableEntity, "github_connect_failed", "GitHub not connected",
			"Orbit could not connect GitHub. Start again.")
	}
	if body.Token == "" || len(body.Token) > 200 {
		return failed()
	}
	hash := sha256.Sum256([]byte(body.Token))
	// Single use: the row goes whether this finish works or not.
	tx, err := h.db.ImmediateTransaction(c.Context())
	if err != nil {
		return internal(err)
	}
	defer tx.Rollback()
	var (
		starter                   string
		codeEncrypted, verifierEn []byte
		expiresAt                 int64
		callbackOrigin            *string
	)
	err = tx.QueryRowContext(c.Context(), "SELECT a.user_id, a.code_encrypted, a.code_verifier_encrypted, a.expires_at, "+
		"g.callback_origin FROM github_user_authorizations a JOIN github_apps g ON g.workspace_id = a.workspace_id "+
		"WHERE a.finish_hash = $1 AND a.workspace_id = $2", hash[:], workspace).Scan(&starter, &codeEncrypted, &verifierEn,
		&expiresAt, &callbackOrigin)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return internal(err)
	}
	if found {
		if _, err := tx.ExecContext(c.Context(), "DELETE FROM github_user_authorizations WHERE finish_hash = $1",
			hash[:]); err != nil {
			return internal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return internal(err)
	}
	if !found || expiresAt <= timestamp.Now().Int64() {
		return failed()
	}
	if starter != user.String() {
		return problem(http.StatusForbidden, "github_connect_mismatch", "Not your connection",
			"Another member started this GitHub connection. Start your own from Account settings.")
	}
	if codeEncrypted == nil {
		return failed()
	}
	code, err := secretbox.DecryptSecret(key, codeEncrypted)
	if err != nil {
		return failed()
	}
	verifier, err := secretbox.DecryptSecret(key, verifierEn)
	if err != nil {
		return failed()
	}
	origin := h.Github.PublicOrigin
	if callbackOrigin != nil {
		origin = *callbackOrigin
	}
	login, outcome := h.finish(c, workspaceID, user, verifier, code, origin)
	switch outcome {
	case finishTaken:
		return problem(http.StatusConflict, "github_account_taken", "GitHub account in use",
			"This GitHub account is already connected to another Orbit user.")
	case finishFailed:
		return failed()
	}
	return c.OK(connection{Status: "connected", Login: &login})
}

type finishOutcome int

const (
	finishConnected finishOutcome = iota
	finishTaken
	finishFailed
)

func (h *routes) finish(c *httpx.Ctx, workspace, user id.ID, verifier, code, origin string) (string, finishOutcome) {
	ctx := c.Context()
	key := h.Github.Key
	if key == nil {
		return "", finishFailed
	}
	client, err := h.Github.AppClient(ctx, workspace)
	if err != nil {
		return "", finishFailed
	}
	tokens, err := h.Github.Client.OAuthToken(ctx, [][2]string{
		{"client_id", client.ClientID},
		{"client_secret", client.ClientSecret},
		{"code", code},
		{"redirect_uri", callbackURL(origin)},
		{"code_verifier", verifier},
	})
	if err != nil {
		return "", finishFailed
	}
	profile, err := h.Github.Client.Rest(ctx, tokens.AccessToken, http.MethodGet, "user", nil)
	if err != nil {
		return "", finishFailed
	}
	githubID, idOK := asI64(field(profile, "id"))
	login, loginOK := field(profile, "login").(string)
	if !idOK || !loginOK {
		return "", finishFailed
	}
	now := timestamp.Now().Int64()
	access, err := secretbox.EncryptSecret(key, tokens.AccessToken)
	if err != nil {
		return "", finishFailed
	}
	var refresh []byte
	if tokens.RefreshToken != nil {
		if refresh, err = secretbox.EncryptSecret(key, *tokens.RefreshToken); err != nil {
			return "", finishFailed
		}
	}
	tx, err := h.db.ImmediateTransaction(ctx)
	if err != nil {
		return "", finishFailed
	}
	defer tx.Rollback()
	var one int64
	if err := tx.QueryRowContext(ctx, "SELECT 1 FROM memberships WHERE workspace_id = $1 AND user_id = $2",
		workspace.String(), user.String()).Scan(&one); err != nil {
		return "", finishFailed
	}
	var taken string
	err = tx.QueryRowContext(ctx, "SELECT user_id FROM github_user_connections WHERE workspace_id = $1 "+
		"AND github_user_id = $2 AND user_id <> $3", workspace.String(), githubID, user.String()).Scan(&taken)
	switch {
	case err == nil:
		return "", finishTaken
	case !errors.Is(err, sql.ErrNoRows):
		return "", finishFailed
	}
	expiry := func(seconds *int64) any {
		if seconds == nil {
			return nil
		}
		return now + *seconds*1000
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO github_user_connections (workspace_id, user_id, github_user_id, login, "+
		"access_token_encrypted, access_expires_at, refresh_token_encrypted, refresh_expires_at, broken, created_at, "+
		"updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 0, $9, $10) ON CONFLICT (workspace_id, user_id) DO UPDATE "+
		"SET github_user_id = excluded.github_user_id, login = excluded.login, access_token_encrypted = "+
		"excluded.access_token_encrypted, access_expires_at = excluded.access_expires_at, refresh_token_encrypted = "+
		"excluded.refresh_token_encrypted, refresh_expires_at = excluded.refresh_expires_at, broken = 0, "+
		"updated_at = excluded.updated_at", workspace.String(), user.String(), githubID, login, access,
		expiry(tokens.ExpiresIn), nullable(refresh), expiry(tokens.RefreshTokenExpiresIn), now, now); err != nil {
		return "", finishFailed
	}
	if tx.Commit() != nil {
		return "", finishFailed
	}
	return login, finishConnected
}
