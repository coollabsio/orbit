package github

// The demo seed: development only. ORBIT_DEV_DEMO_GITHUB=1 turns the demo on: `orbit seed` then stores a
// demo app, repository and member connections, and the development server sends its GitHub calls to the local
// stand-in of demo_server.go.

import (
	"context"
	"database/sql"
	"errors"
	"os"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// DemoFlag is the environment variable that turns the demo on (development only).
const DemoFlag = "ORBIT_DEV_DEMO_GITHUB"

// DemoRepository is the demo's repository.
const DemoRepository = "acme/orbit"

const (
	demoAppID          = 999_001
	demoInstallationID = 999_001
)

// The seeded accounts: GitHub id, login, access token.
var (
	demoDeveloper = demoSeedAccount{1001, "orbit-dev", "demo-dev"}
	demoMember    = demoSeedAccount{1002, "mia-chen", "demo-mia"}
)

type demoSeedAccount struct {
	githubID int64
	login    string
	token    string
}

// DemoEnabled is demo::enabled: ORBIT_DEV_DEMO_GITHUB is exactly "1".
func DemoEnabled() bool { return os.Getenv(DemoFlag) == "1" }

// SeedDemo is demo::seed_demo: it stores the demo GitHub App, its installation on acme/orbit, the project
// connection, both members' GitHub connections, a task link and a few inbox notices. Safe to run again. false when
// the workspace already has another GitHub App (the demo then stays off for it).
func SeedDemo(ctx context.Context, database *db.Database, key [32]byte, workspace, project, developer, member id.ID) (bool, error) {
	encrypt := func(value string) ([]byte, error) { return secretbox.EncryptSecret(&key, value) }
	workspaceID := workspace.String()
	var existing int64
	err := database.Pool().QueryRowContext(ctx, "SELECT app_id FROM github_apps WHERE workspace_id = $1", workspaceID).
		Scan(&existing)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return false, err
	case existing != demoAppID:
		return false, nil
	}
	now := timestamp.Now().Int64()
	privateKey, err := encrypt("demo-private-key")
	if err != nil {
		return false, err
	}
	webhookSecret, err := encrypt("demo-webhook-secret")
	if err != nil {
		return false, err
	}
	clientSecret, err := encrypt("demo-client-secret")
	if err != nil {
		return false, err
	}
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	exec := func(query string, args ...any) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}
	if err := exec("INSERT INTO github_apps (workspace_id, app_id, slug, private_key_encrypted, webhook_secret_encrypted, created_at, "+
		"client_id, client_secret_encrypted, callback_origin) VALUES ($1, $2, 'orbit-demo', $3, $4, $5, 'Iv1.demo', $6, NULL) "+
		"ON CONFLICT DO NOTHING", workspaceID, int64(demoAppID), privateKey, webhookSecret, now, clientSecret); err != nil {
		return false, err
	}
	if err := exec("INSERT INTO github_installations (installation_id, workspace_id, account_login) VALUES ($1, $2, 'acme') "+
		"ON CONFLICT DO NOTHING", int64(demoInstallationID), workspaceID); err != nil {
		return false, err
	}
	if err := exec("INSERT INTO github_installation_repositories (installation_id, repository) VALUES ($1, $2) "+
		"ON CONFLICT DO NOTHING", int64(demoInstallationID), DemoRepository); err != nil {
		return false, err
	}
	if err := exec("INSERT INTO github_project_connections (project_id, workspace_id, installation_id, repository, label) "+
		"VALUES ($1, $2, $3, $4, 'Orbit') ON CONFLICT DO NOTHING", project.String(), workspaceID, int64(demoInstallationID),
		DemoRepository); err != nil {
		return false, err
	}
	for _, connection := range []struct {
		user    id.ID
		account demoSeedAccount
	}{{developer, demoDeveloper}, {member, demoMember}} {
		token, err := encrypt(connection.account.token)
		if err != nil {
			return false, err
		}
		if err := exec("INSERT INTO github_user_connections (workspace_id, user_id, github_user_id, login, access_token_encrypted, "+
			"access_expires_at, refresh_token_encrypted, refresh_expires_at, broken, created_at, updated_at) "+
			"VALUES ($1, $2, $3, $4, $5, NULL, NULL, NULL, 0, $6, $7) ON CONFLICT DO NOTHING",
			workspaceID, connection.user.String(), connection.account.githubID, connection.account.login, token, now, now); err != nil {
			return false, err
		}
	}
	var task string
	err = tx.QueryRowContext(ctx, "SELECT id FROM tasks WHERE project_id = $1 AND deleted_at IS NULL "+
		"AND id NOT IN (SELECT task_id FROM github_issue_links) ORDER BY created_at LIMIT 1", project.String()).Scan(&task)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return false, err
	default:
		// the link the webhook makes for a pull request with the project's label
		if err := exec("INSERT INTO github_issue_links (workspace_id, repository, issue_number, task_id, kind, pull_state) "+
			"VALUES ($1, $2, 482, $3, 'pull_request', 'open') ON CONFLICT DO NOTHING", workspaceID, DemoRepository, task); err != nil {
			return false, err
		}
	}
	notices := []struct {
		kind        string
		number      int64
		reviewState *string
		dedupe      string
		minutesAgo  int64
	}{
		{"github_review_requested", 482, nil, "github:demo:rr:482", 25},
		{"github_review", 477, demoPtr("approved"), "github:demo:review:477", 90},
		{"github_merged", 470, nil, "github:demo:merged:470", 26 * 60},
	}
	for _, notice := range notices {
		if err := exec("INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, kind, dedupe_key, created_at, "+
			"github_repository, github_pull_number, github_actor_login, github_review_state) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) ON CONFLICT (dedupe_key) DO NOTHING",
			id.New().String(), workspaceID, developer.String(), member.String(), notice.kind, notice.dedupe,
			now-notice.minutesAgo*60_000, DemoRepository, notice.number, demoMember.login, notice.reviewState); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
