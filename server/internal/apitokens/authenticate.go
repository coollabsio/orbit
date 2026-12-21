package apitokens

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// The store's errors (ApiTokenError). Any other error is ApiTokenError::Unavailable.
var (
	ErrNotFound          = errors.New("workspace resource was not found")
	ErrForbidden         = errors.New("workspace administrator access is required")
	ErrInvalidIdentifier = errors.New("api token repository contains an invalid identifier")
	ErrNameTaken         = errors.New("an agent of the workspace has the service account's name")
)

// Store is ApiTokenRepository.
type Store struct {
	db *db.Database
}

func NewStore(database *db.Database) *Store { return &Store{db: database} }

func (s *Store) Database() *db.Database { return s.db }

// Authenticate is ApiTokenRepository::authenticate: the principal of a live token whose creator (or service
// account) may still use it. required, when set, must be allowed (ErrForbidden otherwise). It records the use.
func (s *Store) Authenticate(ctx context.Context, token string, required *Scope, now timestamp.Millis) (
	*Principal, error) {
	hash := sha256.Sum256([]byte(token))
	var (
		tokenIDText, workspaceIDText, createdBy, scopesText string
		serviceAccountID, serviceAccountName                *string
		allProjects, agent                                  db.Flag
	)
	err := s.db.Pool().QueryRowContext(ctx,
		"SELECT api_tokens.id, api_tokens.workspace_id, api_tokens.created_by, api_tokens.service_account_id, service_accounts.name AS service_account_name, api_tokens.scopes, api_tokens.all_projects, COALESCE(users.agent,0) "+
			"FROM api_tokens JOIN workspaces ON workspaces.id = api_tokens.workspace_id "+
			"LEFT JOIN users ON users.id = api_tokens.created_by AND users.suspended_at IS NULL "+
			"LEFT JOIN memberships ON memberships.workspace_id = api_tokens.workspace_id AND memberships.user_id = api_tokens.created_by AND memberships.role <> 'guest' "+
			"LEFT JOIN service_accounts ON service_accounts.id = api_tokens.service_account_id AND service_accounts.workspace_id = api_tokens.workspace_id AND service_accounts.disabled_at IS NULL "+
			"WHERE api_tokens.token_hash = $1 AND api_tokens.revoked_at IS NULL AND workspaces.deleted_at IS NULL "+
			"AND (api_tokens.expires_at IS NULL OR api_tokens.expires_at > $2) "+
			"AND ((api_tokens.service_account_id IS NOT NULL AND service_accounts.id IS NOT NULL) "+
			"OR (api_tokens.service_account_id IS NULL AND users.id IS NOT NULL AND memberships.id IS NOT NULL))",
		hash[:], now.Int64()).Scan(&tokenIDText, &workspaceIDText, &createdBy, &serviceAccountID, &serviceAccountName,
		&scopesText, &allProjects, &agent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	scopes := ParseScopeList(scopesText)
	if len(scopes) == 0 {
		return nil, ErrNotFound
	}
	tokenID, err := parseStored(tokenIDText)
	if err != nil {
		return nil, err
	}
	workspaceID, err := parseStored(workspaceIDText)
	if err != nil {
		return nil, err
	}
	projectIDs, err := s.projectIDs(ctx, workspaceID, tokenID, scopes, bool(allProjects))
	if err != nil {
		return nil, err
	}
	// A task token whose chosen projects were all deleted no longer works at all. An all-projects token stays
	// valid in a workspace without projects.
	if GrantsTasks(scopes) && !bool(allProjects) && len(projectIDs) == 0 {
		return nil, ErrNotFound
	}
	creatorID, err := parseStored(createdBy)
	if err != nil {
		return nil, err
	}
	principal := &Principal{Agent: bool(agent) && serviceAccountID == nil, TokenID: tokenID, WorkspaceID: workspaceID, ProjectIDs: projectIDs,
		AllProjects: bool(allProjects), CreatorID: creatorID, ActorID: creatorID, Scopes: scopes}
	if serviceAccountID != nil {
		accountID, err := parseStored(*serviceAccountID)
		if err != nil {
			return nil, err
		}
		name := ""
		if serviceAccountName != nil {
			name = *serviceAccountName
		}
		principal.ServiceAccount = &ServiceAccount{ID: accountID, Name: name}
		var owner string
		err = s.db.Pool().QueryRowContext(ctx,
			"SELECT user_id FROM memberships WHERE workspace_id = $1 AND role = 'owner'", workspaceID).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if principal.ActorID, err = parseStored(owner); err != nil {
			return nil, err
		}
	}
	if required != nil && !principal.Allows(*required) {
		return nil, ErrForbidden
	}
	if _, err := s.db.Pool().ExecContext(ctx, "UPDATE api_tokens SET last_used_at = $1 WHERE id = $2",
		now.Int64(), tokenID); err != nil {
		return nil, err
	}
	return principal, nil
}

// projectIDs: the live projects of a token with a task scope, every project of the workspace for an all-projects
// token. Older tokens without a task scope may still have stored projects, which give them nothing.
func (s *Store) projectIDs(ctx context.Context, workspaceID, tokenID id.ID, scopes []Scope, allProjects bool) (
	[]id.ID, error) {
	if !GrantsTasks(scopes) {
		return []id.ID{}, nil
	}
	// A personal token acts as its creator; a service account sees every project.
	var viewerText *string
	err := s.db.Pool().QueryRowContext(ctx,
		"SELECT CASE WHEN service_account_id IS NULL THEN created_by END FROM api_tokens WHERE id = $1",
		tokenID).Scan(&viewerText)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var viewer *id.ID
	if viewerText != nil {
		parsed, err := parseStored(*viewerText)
		if err != nil {
			return nil, err
		}
		viewer = &parsed
	}
	if allProjects {
		return LiveProjects(ctx, s.db.Pool(), workspaceID, viewer)
	}
	return queryIDs(ctx, s.db.Pool(), "SELECT api_token_projects.project_id FROM api_token_projects JOIN projects ON projects.id = api_token_projects.project_id WHERE api_token_projects.token_id = $1 AND projects.deleted_at IS NULL AND "+
		viewerSees(viewer)+" ORDER BY projects.created_at, projects.id", tokenID)
}

// LiveProjects is live_projects: every live project of a workspace that viewer sees (nil: every one), in creation
// order. An all-projects token or OAuth grant uses these, so a project created later is covered, and a deleted
// one or one that became private without the viewer is not.
func LiveProjects(ctx context.Context, q db.Querier, workspaceID id.ID, viewer *id.ID) ([]id.ID, error) {
	return queryIDs(ctx, q, "SELECT id FROM projects WHERE workspace_id = $1 AND deleted_at IS NULL AND "+
		viewerSees(viewer)+" ORDER BY created_at, id", workspaceID)
}

func viewerSees(viewer *id.ID) string {
	if viewer == nil {
		return "1 = 1"
	}
	return access.UserSeesProjectSQL("projects.id", "'"+viewer.String()+"'")
}

func queryIDs(ctx context.Context, q db.Querier, query string, args ...any) ([]id.ID, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []id.ID{}
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		value, err := parseStored(text)
		if err != nil {
			return nil, err
		}
		ids = append(ids, value)
	}
	return ids, rows.Err()
}

func parseStored(text string) (id.ID, error) {
	value, err := id.Parse(text)
	if err != nil {
		return id.ID{}, ErrInvalidIdentifier
	}
	return value, nil
}
