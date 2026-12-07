package integrations

// The GitHub App manifest callback, the GitHub webhook and Discord events.

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/github"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// readOnlyDetail is billing::guard::READ_ONLY_DETAIL.
const readOnlyDetail = "This workspace is read-only because it has no active subscription. Its data stays " +
	"readable and exportable; the owner can subscribe in Settings → Billing."

// manifestConversion is GithubManifestConversion: GitHub's answer to app-manifests/{code}/conversions.
type manifestConversion struct {
	id            int64
	slug          string
	pem           string
	webhookSecret string
	clientID      *string
	clientSecret  *string
}

// parseConversion reads the conversion: id, slug, pem and webhook_secret are required, client_id and
// client_secret may be absent or null, other fields are ignored.
func parseConversion(value any) (*manifestConversion, bool) {
	object, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	var conversion manifestConversion
	number, ok := object["id"].(json.Number)
	if !ok {
		return nil, false
	}
	n, err := strconv.ParseInt(string(number), 10, 64)
	if err != nil {
		return nil, false
	}
	conversion.id = n
	for key, target := range map[string]*string{"slug": &conversion.slug, "pem": &conversion.pem,
		"webhook_secret": &conversion.webhookSecret} {
		text, ok := object[key].(string)
		if !ok {
			return nil, false
		}
		*target = text
	}
	for key, target := range map[string]**string{"client_id": &conversion.clientID, "client_secret": &conversion.clientSecret} {
		switch value := object[key].(type) {
		case nil:
		case string:
			*target = &value
		default:
			return nil, false
		}
	}
	return &conversion, true
}

func invalidRegistration(detail string) *httpx.Error {
	return problem(http.StatusBadRequest, "invalid_github_registration", "Invalid registration", detail)
}

func (h *routes) githubManifestCallback(c *httpx.Ctx) error {
	query, rejection := parseCallbackQuery(c.R.URL.RawQuery)
	if rejection != "" || query.code == nil || query.state == nil {
		return invalidRegistration("The GitHub registration callback is invalid.")
	}
	key, err := h.appKey()
	if err != nil {
		return err
	}
	code, state := *query.code, *query.state
	if len(state) > 200 || len(code) > 200 || code == "" || !validCode(code) {
		return invalidRegistration("The GitHub registration callback is invalid.")
	}
	hash := sha256.Sum256([]byte(state))
	var workspace, registeredOrigin string
	err = h.db.Pool().QueryRowContext(c.Context(), "SELECT workspace_id, public_origin FROM github_app_registrations "+
		"WHERE state_hash = $1 AND expires_at > $2", hash[:], timestamp.Now().Int64()).Scan(&workspace, &registeredOrigin)
	if errors.Is(err, sql.ErrNoRows) {
		return invalidRegistration("The GitHub registration is invalid or expired.")
	}
	if err != nil {
		return internal(err)
	}
	reply, err := h.Github.Client.Rest(c.Context(), "", http.MethodPost, "app-manifests/"+code+"/conversions", nil)
	var conversion *manifestConversion
	if err == nil {
		var ok bool
		if conversion, ok = parseConversion(reply); !ok {
			err = &github.Error{Kind: github.Network}
		}
	}
	if err != nil {
		detail := "GitHub did not accept the registration code."
		if github.IsKind(err, github.Network) {
			detail = "Orbit could not contact GitHub."
		}
		return problem(http.StatusBadGateway, "github_registration_failed", "GitHub registration failed", detail)
	}
	returnOrigin := registeredOrigin
	if returnOrigin == "" {
		returnOrigin = h.Github.PublicOrigin
	}
	if err := h.storeGithubApp(c, workspace, hash[:], key, conversion, returnOrigin); err != nil {
		return err
	}
	return redirect(c, strings.TrimRight(returnOrigin, "/")+"/settings/github?workspace="+workspace+"&github=registered")
}

// redirect answers 303 with Location.
func redirect(c *httpx.Ctx, location string) error {
	c.W.Header().Set("Location", location)
	return c.Status(http.StatusSeeOther)
}

func validCode(code string) bool {
	for i := 0; i < len(code); i++ {
		if c := code[i]; !(isAlnum(c) || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// storeGithubApp is store_github_app.
func (h *routes) storeGithubApp(c *httpx.Ctx, workspace string, hash []byte, key *[32]byte, app *manifestConversion,
	callbackOrigin string) error {
	if app.id <= 0 || app.slug == "" || app.pem == "" || app.webhookSecret == "" {
		return internal(errors.New("GitHub returned an incomplete app manifest"))
	}
	pem, err := secretbox.EncryptSecret(key, app.pem)
	if err != nil {
		return internal(err)
	}
	secret, err := secretbox.EncryptSecret(key, app.webhookSecret)
	if err != nil {
		return internal(err)
	}
	var clientSecret []byte
	var clientID *string
	if app.clientSecret != nil && app.clientID != nil {
		if clientSecret, err = secretbox.EncryptSecret(key, *app.clientSecret); err != nil {
			return internal(err)
		}
		clientID = app.clientID
	}
	tx, err := h.db.ImmediateTransaction(c.Context())
	if err != nil {
		return internal(err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(c.Context(), "DELETE FROM github_app_registrations WHERE state_hash = $1 "+
		"AND workspace_id = $2 AND expires_at > $3", hash, workspace, timestamp.Now().Int64())
	if err != nil {
		return internal(err)
	}
	if consumed, _ := result.RowsAffected(); consumed != 1 {
		return invalidRegistration("The GitHub registration is invalid or expired.")
	}
	// Re-creating an app from before PR review replaces it; the cascade drops its installations, repository
	// links, project connections and member connections (all tied to the old app).
	if _, err := tx.ExecContext(c.Context(), "DELETE FROM github_apps WHERE workspace_id = $1 AND client_id IS NULL",
		workspace); err != nil {
		return internal(err)
	}
	_, err = tx.ExecContext(c.Context(), "INSERT INTO github_apps (workspace_id, app_id, slug, private_key_encrypted, "+
		"webhook_secret_encrypted, created_at, client_id, client_secret_encrypted, callback_origin) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)", workspace, app.id, app.slug, pem, secret, timestamp.Now().Int64(),
		clientID, nullable(clientSecret), callbackOrigin)
	switch {
	case db.IsUniqueViolation(err):
		return problem(http.StatusConflict, "github_app_exists", "GitHub App exists", "This workspace already has a GitHub App.")
	case err != nil:
		return internal(err)
	}
	if err := recordGithubChange(c, tx, workspace, "github.app.registered"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return internal(err)
	}
	return nil
}

// nullable binds an Option<Vec<u8>>: NULL for nil.
func nullable(value []byte) any {
	if value == nil {
		return nil
	}
	return value
}

func invalidPayload(detail string) *httpx.Error {
	return problem(http.StatusBadRequest, "invalid_github_payload", "Invalid GitHub payload", detail)
}

func invalidSignature() *httpx.Error {
	return problem(http.StatusUnauthorized, "invalid_github_signature", "Invalid GitHub signature",
		"The webhook signature is invalid.")
}

func (h *routes) githubWebhook(c *httpx.Ctx) error {
	ctx := c.Context()
	event, _ := header(c, "X-GitHub-Event")
	if event == "ping" {
		// GitHub sends the first ping before the manifest callback can save the webhook secret.
		return c.Status(http.StatusOK)
	}
	key, err := h.appKey()
	if err != nil {
		return err
	}
	signature, _ := header(c, "X-Hub-Signature-256")
	// GitHub names the App a delivery is for, so only that App's secret is tried.
	var appID *int64
	if targetType, _ := header(c, "X-GitHub-Hook-Installation-Target-Type"); targetType == "integration" {
		if target, ok := header(c, "X-GitHub-Hook-Installation-Target-Id"); ok {
			if n, err := strconv.ParseInt(strings.TrimPrefix(target, "+"), 10, 64); err == nil &&
				!strings.HasPrefix(target, "+-") {
				appID = &n
			}
		}
	}
	body, err := io.ReadAll(io.LimitReader(c.R.Body, 1_048_577))
	if err != nil || len(body) > 1_048_576 {
		return problem(http.StatusRequestEntityTooLarge, "github_payload_too_large", "GitHub payload too large",
			"The webhook payload is too large.")
	}
	// Every delivery of a GitHub App names the App. Without it Orbit would have to try the secret of every
	// workspace, so one unsigned request would cost an HMAC per connected workspace.
	if appID == nil {
		return invalidSignature()
	}
	rows, err := h.db.Pool().QueryContext(ctx, "SELECT workspace_id, webhook_secret_encrypted FROM github_apps "+
		"WHERE app_id = $1", *appID)
	if err != nil {
		return internal(err)
	}
	type candidate struct {
		workspace string
		secret    []byte
	}
	var candidates []candidate
	for rows.Next() {
		var row candidate
		if err := rows.Scan(&row.workspace, &row.secret); err != nil {
			rows.Close()
			return internal(err)
		}
		candidates = append(candidates, row)
	}
	if err := rows.Err(); err != nil {
		return internal(err)
	}
	workspace, unreadable := "", false
	for _, row := range candidates {
		secret, err := secretbox.DecryptSecret(key, row.secret)
		// One unreadable secret must not block every other workspace's deliveries.
		if err != nil {
			slog.Warn("GitHub webhook secret cannot be decrypted; skipped", "workspace_id", row.workspace)
			unreadable = true
			continue
		}
		if verifyGithubSignature([]byte(secret), signature, body) {
			workspace = row.workspace
			break
		}
	}
	if workspace == "" {
		if unreadable {
			// The delivery may be for the App whose secret Orbit cannot read: GitHub can redeliver it once the app
			// key is fixed.
			return problem(http.StatusServiceUnavailable, "app_key_invalid", "App key invalid",
				"Orbit cannot read the saved GitHub credentials.")
		}
		return invalidSignature()
	}
	payload, err := decodePayload(body)
	if err != nil {
		return invalidPayload("The webhook payload is invalid.")
	}
	action, _ := field(payload, "action").(string)
	if event == "installation" || event == "installation_repositories" {
		if err := h.updateGithubInstallation(c, workspace, payload, event, action); err != nil {
			return err
		}
		return c.Status(http.StatusOK)
	}
	workspaceID, err := id.Parse(workspace)
	if err != nil {
		return internal(err)
	}
	changed := github.ChangedPulls(event, payload)
	notice := github.IsNoticeEvent(event)
	if notice || len(changed) > 0 {
		readOnly, err := h.readOnly(c, workspaceID)
		if err != nil {
			return err
		}
		if !readOnly {
			// A notice or refresh failure must not fail the delivery: GitHub would retry it and the task sync below.
			if notice {
				if err := github.NotifyPullEvent(ctx, h.db, workspaceID, event, payload); err != nil {
					slog.Warn("GitHub notice not written", "workspace_id", workspaceID, "event", event, "error", err)
				}
			}
			if err := github.RecordPullChanges(ctx, h.db, workspaceID, changed, c.RequestID()); err != nil {
				slog.Warn("GitHub pull request change not sent to viewers", "workspace_id", workspaceID, "event", event,
					"error", err)
			}
		}
	}
	if event != "issues" && event != "pull_request" {
		return c.Status(http.StatusAccepted)
	}
	if readOnly, err := h.readOnly(c, workspaceID); err != nil {
		return err
	} else if readOnly {
		// A 2xx keeps GitHub from disabling the hook; the change is dropped.
		slog.Info("GitHub event dropped: the workspace is read-only", "workspace_id", workspaceID, "event", event)
		return c.Status(http.StatusAccepted)
	}
	repository, _ := field(field(payload, "repository"), "full_name").(string)
	installationID := int64(0)
	if n, ok := asI64(field(field(payload, "installation"), "id")); ok {
		installationID = n
	}
	connectionRows, err := h.db.Pool().QueryContext(ctx, "SELECT project_id, label FROM github_project_connections "+
		"WHERE workspace_id = $1 AND repository = $2 AND installation_id = $3", workspace, repository, installationID)
	if err != nil {
		return internal(err)
	}
	type connection struct{ project, label string }
	var connections []connection
	for connectionRows.Next() {
		var row connection
		if err := connectionRows.Scan(&row.project, &row.label); err != nil {
			connectionRows.Close()
			return internal(err)
		}
		connections = append(connections, row)
	}
	if err := connectionRows.Err(); err != nil {
		return internal(err)
	}
	if len(connections) == 0 {
		return c.Status(http.StatusAccepted)
	}
	isIssue := event == "issues"
	switch action {
	case "opened", "edited", "labeled", "unlabeled", "closed", "reopened", "synchronize":
	default:
		return c.Status(http.StatusAccepted)
	}
	kind := "pull_request"
	if isIssue {
		kind = "issue"
	}
	item, present := member(payload, kind)
	if !present {
		return invalidPayload("The GitHub issue or pull request is missing.")
	}
	if _, isPull := member(item, "pull_request"); isIssue && isPull {
		return c.Status(http.StatusAccepted)
	}
	labels, ok := field(item, "labels").([]any)
	if !ok {
		return invalidPayload("The GitHub labels are missing.")
	}
	numberValue, present := member(item, "number")
	if !present {
		numberValue = field(payload, "number")
	}
	number, ok := asI64(numberValue)
	if !ok || number <= 0 {
		return invalidPayload("The GitHub issue or pull request number is invalid.")
	}
	var selected []connection
	for _, row := range connections {
		if slices.ContainsFunc(labels, func(label any) bool {
			name, ok := field(label, "name").(string)
			return ok && name == row.label
		}) {
			selected = append(selected, row)
		}
	}
	switch len(selected) {
	case 0:
		tx, err := h.db.ImmediateTransaction(ctx)
		if err != nil {
			return internal(err)
		}
		defer tx.Rollback()
		result, err := tx.ExecContext(ctx, "UPDATE github_issue_links SET sync_paused = 1 WHERE workspace_id = $1 "+
			"AND repository = $2 AND issue_number = $3 AND kind = $4 AND sync_paused = 0", workspace, repository, number, kind)
		if err != nil {
			return internal(err)
		}
		if paused, _ := result.RowsAffected(); paused > 0 {
			if err := recordGithubChange(c, tx, workspace, "github.work_item.paused"); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return internal(err)
		}
		return c.Status(http.StatusAccepted)
	case 1:
	default:
		return problem(http.StatusConflict, "github_labels_ambiguous", "GitHub labels conflict",
			"This GitHub issue or pull request has labels for more than one Orbit project.")
	}
	projectID, err := id.Parse(selected[0].project)
	if err != nil {
		return internal(err)
	}
	var owner string
	if err := h.db.Pool().QueryRowContext(ctx, "SELECT user_id FROM memberships WHERE workspace_id = $1 AND role = 'owner' LIMIT 1",
		workspace).Scan(&owner); err != nil {
		return internal(err)
	}
	actorID, err := id.Parse(owner)
	if err != nil {
		return internal(err)
	}
	titleText, _ := field(item, "title").(string)
	title := strings.TrimSpace(titleText)
	description, _ := field(item, "body").(string)
	if title == "" || charCount(title) > 500 || charCount(description) > maxDescriptionChars {
		return problem(http.StatusUnprocessableEntity, "invalid_github_issue", "Invalid GitHub item",
			"The title or body is too long or empty.")
	}
	state := "open"
	if merged, _ := field(item, "merged").(bool); !isIssue && merged {
		state = "merged"
	} else if s, _ := field(item, "state").(string); s == "closed" {
		state = "closed"
	}
	_, err = h.Tasks.SyncGithubWorkItem(ctx, workspaceID, actorID, tasks.GithubWorkItem{
		Repository:   repository,
		Number:       number,
		ProjectID:    projectID,
		Title:        title,
		Description:  description,
		Kind:         kind,
		State:        state,
		StateChanged: action == "closed" || action == "reopened",
	}, c.RequestID(), timestamp.Now())
	var reached *hooks.TrialLimitReached
	switch {
	case err == nil:
		return c.Status(http.StatusOK)
	case errors.As(err, &reached):
		// A 2xx keeps GitHub from disabling the hook; the change is dropped, as when read-only.
		slog.Info("GitHub event dropped: trial limit reached", "workspace_id", workspaceID, "event", event,
			"detail", reached.Detail())
		return c.Status(http.StatusAccepted)
	case errors.Is(err, tasks.ErrIntegrationConflict):
		return problem(http.StatusConflict, "github_project_conflict", "GitHub project conflict",
			"This GitHub item is already linked to a task in another project.")
	case errors.Is(err, tasks.ErrBusy):
		// GitHub does not redeliver by itself; the delivery shows as failed and can be redelivered
		slog.Warn("GitHub work item sync refused: the task's description is busy")
		return problem(http.StatusServiceUnavailable, "task_busy", "Task busy",
			"The task's description is busy on the server. Redeliver the event in a moment.")
	default:
		slog.Warn("GitHub work item sync failed", "error", err)
		return internal(err)
	}
}

// decodePayload decodes a JSON body into generic values.
func decodePayload(body []byte) (any, error) {
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("trailing data")
	}
	return value, nil
}

// member is Value::get: the field of an object, present even when null.
func member(value any, key string) (any, bool) {
	object, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	item, present := object[key]
	return item, present
}

// field is Value::get(..) for chains where absent and null mean the same: nil.
func field(value any, key string) any {
	item, _ := member(value, key)
	return item
}

// asI64 is Value::as_i64.
func asI64(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(string(number), 10, 64)
	return n, err == nil
}

// updateGithubInstallation is update_github_installation: installation and installation_repositories events.
func (h *routes) updateGithubInstallation(c *httpx.Ctx, workspace string, payload any, event, action string) error {
	ctx := c.Context()
	installationID, ok := asI64(field(field(payload, "installation"), "id"))
	if !ok || installationID <= 0 {
		return invalidPayload("The installation ID is missing.")
	}
	tx, err := h.db.ImmediateTransaction(ctx)
	if err != nil {
		return internal(err)
	}
	defer tx.Rollback()
	changed := false
	exec := func(query string, args ...any) error {
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return internal(err)
		}
		if n, _ := result.RowsAffected(); n > 0 {
			changed = true
		}
		return nil
	}
	if event == "installation" && action == "deleted" {
		if err := exec("DELETE FROM github_installations WHERE workspace_id = $1 AND installation_id = $2", workspace,
			installationID); err != nil {
			return err
		}
	} else {
		account, _ := field(field(field(payload, "installation"), "account"), "login").(string)
		result, err := tx.ExecContext(ctx, "INSERT INTO github_installations (installation_id, workspace_id, account_login) "+
			"VALUES ($1, $2, $3) ON CONFLICT(installation_id) DO UPDATE SET account_login = excluded.account_login "+
			"WHERE github_installations.workspace_id = excluded.workspace_id AND "+
			"github_installations.account_login != excluded.account_login", installationID, workspace, account)
		if err != nil {
			return internal(err)
		}
		installed, _ := result.RowsAffected()
		if installed == 0 {
			var ours db.Flag
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM github_installations WHERE installation_id = $1 "+
				"AND workspace_id = $2)", installationID, workspace).Scan(&ours); err != nil {
				return internal(err)
			}
			if !ours {
				return problem(http.StatusForbidden, "github_installation_forbidden", "Installation forbidden",
					"This installation belongs to another workspace.")
			}
		}
		changed = changed || installed > 0
		if event == "installation" && action == "created" {
			if err := exec("DELETE FROM github_installation_repositories WHERE installation_id = $1", installationID); err != nil {
				return err
			}
		}
		added := "repositories"
		if event == "installation_repositories" {
			added = "repositories_added"
		}
		if repositories, ok := field(payload, added).([]any); ok {
			for _, repository := range repositories {
				name, ok := field(repository, "full_name").(string)
				if !ok || !validRepository(name) {
					continue
				}
				if err := exec("INSERT INTO github_installation_repositories (installation_id, repository) VALUES ($1, $2) "+
					"ON CONFLICT DO NOTHING", installationID, name); err != nil {
					return err
				}
			}
		}
		if repositories, ok := field(payload, "repositories_removed").([]any); ok {
			for _, repository := range repositories {
				name, ok := field(repository, "full_name").(string)
				if !ok {
					continue
				}
				if err := exec("DELETE FROM github_installation_repositories WHERE installation_id = $1 AND repository = $2",
					installationID, name); err != nil {
					return err
				}
				if err := exec("DELETE FROM github_project_connections WHERE installation_id = $1 AND repository = $2",
					installationID, name); err != nil {
					return err
				}
			}
		}
	}
	if changed {
		if err := recordGithubChange(c, tx, workspace, "github.installation.updated"); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return internal(err)
	}
	return nil
}

// verifyGithubSignature is verify_github_signature: `sha256=` and 64 hex digits of the body's HMAC-SHA256.
func verifyGithubSignature(secret []byte, signature string, body []byte) bool {
	hexText, ok := strings.CutPrefix(signature, "sha256=")
	if !ok || len(hexText) != 64 {
		return false
	}
	expected := make([]byte, 32)
	for i := range 32 {
		// u8::from_str_radix accepts a leading +, so "+a" is 0x0a.
		pair := hexText[2*i : 2*i+2]
		digits := strings.TrimPrefix(pair, "+")
		if digits == "" || strings.HasPrefix(digits, "+") || strings.HasPrefix(digits, "-") {
			return false
		}
		n, err := strconv.ParseUint(digits, 16, 8)
		if err != nil {
			return false
		}
		expected[i] = byte(n)
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), expected)
}

// readOnly is read_only: the workspace is read-only (Orbit Cloud without a subscription) and takes no changes from
// integrations.
func (h *routes) readOnly(c *httpx.Ctx, workspaceID id.ID) (bool, error) {
	readOnly, err := hooks.WorkspaceReadOnly(c.Context(), workspaceID)
	if err != nil {
		return false, internal(err)
	}
	return readOnly, nil
}

type discordEventBody struct {
	EventID    string  `json:"event_id"`
	Message    string  `json:"message"`
	MessageURL string  `json:"message_url"`
	ProjectID  *string `json:"project_id"`
}

type discordEventResponse struct {
	Task      tasks.TaskRecord `json:"task"`
	Duplicate bool             `json:"duplicate"`
}

func (h *routes) createDiscordEvent(c *httpx.Ctx) error {
	// The body is read first and judged after the token check, so a bad token or scope gets 401/403 whatever the
	// body is.
	var body discordEventBody
	bodyErr := decode(c, &body)
	token, ok := discordBearer(c)
	if !ok {
		return problem(http.StatusUnauthorized, "api_token_required", "API token required",
			"Supply an API token with the Bearer authorization scheme.")
	}
	scope := apitokens.TasksWrite
	principal, err := h.Tokens.Authenticate(c.Context(), token, &scope, timestamp.Now())
	if err != nil {
		return tokenProblem(err)
	}
	if bodyErr != nil {
		return bodyErr
	}
	var projectID *id.ID
	switch {
	case body.ProjectID != nil:
		if parsed, err := id.Parse(*body.ProjectID); err == nil && slices.Contains(principal.ProjectIDs, parsed) {
			projectID = &parsed
		}
	case len(principal.ProjectIDs) == 1:
		projectID = &principal.ProjectIDs[0]
	}
	if projectID == nil {
		return validation("project_id")
	}
	eventID := strings.TrimSpace(body.EventID)
	message := body.Message
	messageURL := strings.TrimSpace(body.MessageURL)
	if eventID == "" || charCount(eventID) > maxEventIDChars {
		return validation("event_id")
	}
	if strings.TrimSpace(message) == "" {
		return validation("message")
	}
	if charCount(messageURL) > maxURLChars || !validDiscordURL(messageURL) {
		return validation("message_url")
	}
	if charCount(message) > maxDescriptionChars {
		return validation("message")
	}
	readOnly, err := h.readOnly(c, principal.WorkspaceID)
	if err != nil {
		return err
	}
	if readOnly {
		// The bot is told why, as any API client of a read-only workspace is.
		slog.Info("Discord event refused: the workspace is read-only", "workspace_id", principal.WorkspaceID)
		return problem(http.StatusPaymentRequired, "workspace_read_only", "Workspace is read-only", readOnlyDetail)
	}
	hash := sha256.New()
	hash.Write([]byte(message))
	hash.Write([]byte{0})
	hash.Write([]byte(messageURL))
	var payloadHash [32]byte
	copy(payloadHash[:], hash.Sum(nil))
	var serviceAccount *id.ID
	if principal.ServiceAccount != nil {
		serviceAccount = &principal.ServiceAccount.ID
	}
	task, created, err := h.Tasks.CreateDiscordTask(c.Context(), principal.WorkspaceID, principal.ActorID, serviceAccount,
		tasks.DiscordTask{
			EventID:     eventID,
			PayloadHash: payloadHash,
			ProjectID:   *projectID,
			Title:       discordTitle(message),
			Description: message,
			SourceURL:   messageURL,
		}, c.RequestID(), timestamp.Now())
	if err != nil {
		return taskProblem(err)
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	return c.JSON(status, discordEventResponse{Task: task, Duplicate: !created})
}

// discordBearer is integration_routes::bearer_token: the first Authorization header, `Bearer ` (this case) and a
// token without whitespace.
func discordBearer(c *httpx.Ctx) (string, bool) {
	value, ok := header(c, "Authorization")
	if !ok {
		return "", false
	}
	token, ok := strings.CutPrefix(value, "Bearer ")
	if !ok || token == "" || strings.ContainsAny(token, " \t") {
		return "", false
	}
	return token, true
}

func validDiscordURL(value string) bool {
	return strings.HasPrefix(value, "https://discord.com/channels/") && !strings.ContainsFunc(value, isWhitespace)
}

// isWhitespace is char::is_whitespace (Unicode White_Space).
func isWhitespace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0x85, 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// discordTitle is the first line with text, its whitespace collapsed, at most 40 characters.
func discordTitle(message string) string {
	line := "Discord message"
	for _, raw := range strings.Split(message, "\n") {
		if collapsed := strings.Join(strings.FieldsFunc(raw, isWhitespace), " "); collapsed != "" {
			line = collapsed
			break
		}
	}
	if charCount(line) <= 40 {
		return line
	}
	return string([]rune(line)[:37]) + "..."
}

func tokenProblem(err error) *httpx.Error {
	switch {
	case errors.Is(err, apitokens.ErrForbidden):
		return problem(http.StatusForbidden, "api_token_scope_forbidden", "API token scope forbidden",
			"This API token does not have the write scope.")
	case errors.Is(err, apitokens.ErrNotFound):
		return problem(http.StatusUnauthorized, "invalid_api_token", "Invalid API token", "The API token is invalid or revoked.")
	}
	return internal(err)
}

func taskProblem(err error) *httpx.Error {
	var (
		invalid *tasks.InvalidError
		reached *hooks.TrialLimitReached
	)
	switch {
	case errors.Is(err, tasks.ErrIntegrationConflict):
		return problem(http.StatusConflict, "integration_event_conflict", "Integration event conflict",
			"This event ID was already used with different content.")
	case errors.Is(err, tasks.ErrNotFound):
		return problem(http.StatusUnprocessableEntity, "integration_project_unavailable", "Integration project unavailable",
			"The token project or its initial status is unavailable.")
	case errors.As(err, &invalid):
		return validation(invalid.Field)
	case errors.As(err, &reached):
		// The bot is told why, as any API client of a trial workspace is.
		return problem(http.StatusPaymentRequired, "trial_limit_reached", "Trial limit reached", reached.Detail())
	}
	return internal(err)
}

// validation is integration_routes::validation: a 422 whose detail names the rule of the field.
func validation(field string) *httpx.Error {
	detail := "Messages must contain text and the stored description must not exceed 100000 characters."
	switch field {
	case "event_id":
		detail = "Event IDs must contain between 1 and 200 characters."
	case "project_id":
		detail = "Select a project that the API token can write to."
	case "message_url":
		detail = "Message URLs must be Discord channel message URLs of at most 2048 characters."
	}
	return problem(http.StatusUnprocessableEntity, "validation_failed", "Validation failed", detail)
}
