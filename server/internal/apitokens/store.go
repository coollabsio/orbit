// Token management (ApiTokenRepository list, create and revoke) and the scope rules the routes check.

package apitokens

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"slices"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

func (s *Scope) UnmarshalText(text []byte) error {
	for _, scope := range AllScopes {
		if string(scope) == string(text) {
			*s = scope
			return nil
		}
	}
	return errors.New("unknown api token scope")
}

// ValidCombination: an export scope stands alone on a personal token, a service account gets tasks only, and
// tasks:import comes with tasks:write.
func ValidCombination(scopes []Scope, serviceAccount bool) bool {
	export, content := false, false
	for _, scope := range scopes {
		switch scope {
		case WorkspaceExport, WorkspaceExportPersonal:
			export = true
		case DocsRead, DocsWrite, ChatRead, ChatWrite, MailRead, MailWrite, WebhooksManage:
			content = true
		}
	}
	return len(scopes) > 0 &&
		!(export && (serviceAccount || len(scopes) > 1)) &&
		!(serviceAccount && content) &&
		(!slices.Contains(scopes, TasksImport) || slices.Contains(scopes, TasksWrite))
}

// ValidAgentScopes: an agent's token holds no export scope, no webhooks:manage and no tasks:import. An agent
// stays a member, and import writes need an owner or admin.
func ValidAgentScopes(scopes []Scope) bool {
	return !slices.ContainsFunc(scopes, func(scope Scope) bool {
		return scope == WorkspaceExport || scope == WorkspaceExportPersonal || scope == WebhooksManage ||
			scope == TasksImport
	})
}

// Record is a token as the API lists it (ApiTokenRecord).
type Record struct {
	ID          id.ID   `json:"id"`
	Name        string  `json:"name"`
	TokenPrefix string  `json:"token_prefix"`
	Scopes      []Scope `json:"scopes"`
	// The projects whose tasks the token may use; empty when it has no task scope.
	ProjectIDs []id.ID `json:"project_ids"`
	// Whether the task scope covers every live project of the workspace, including projects created later.
	AllProjects        bool    `json:"all_projects"`
	ServiceAccountID   *id.ID  `json:"service_account_id"`
	ServiceAccountName *string `json:"service_account_name"`
	// The agent the token acts as; null for a personal or service-account token.
	AgentID    *id.ID            `json:"agent_id"`
	AgentName  *string           `json:"agent_name"`
	ExpiresAt  *timestamp.Millis `json:"expires_at"`
	CreatedAt  timestamp.Millis  `json:"created_at"`
	LastUsedAt *timestamp.Millis `json:"last_used_at"`
}

// Issued is a new token with its secret, shown once (IssuedApiToken: the record flattened, then token).
type Issued struct {
	Record
	Token string `json:"token"`
}

// Projects is the projects whose tasks a new token may use (TokenProjects): All, or Only these.
type Projects struct {
	All  bool
	Only []id.ID
}

const recordColumns = "api_tokens.id, api_tokens.name, api_tokens.token_prefix, api_tokens.scopes, " +
	"api_tokens.all_projects, api_tokens.created_at, api_tokens.last_used_at, api_tokens.expires_at, " +
	"api_tokens.service_account_id, service_accounts.name AS service_account_name, " +
	"agents.id AS agent_id, agents.display_name AS agent_name"

// List is the workspace's live tokens for a manager, or the actor's own personal tokens for a member who may
// only create a personal export token.
func (s *Store) List(ctx context.Context, workspaceID, actorID id.ID) ([]Record, error) {
	actor, err := access.Actor(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	onlyOwn, err := tokenViewer(actor)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT "+recordColumns+" FROM api_tokens "+
		"LEFT JOIN service_accounts ON service_accounts.id = api_tokens.service_account_id "+
		"LEFT JOIN users agents ON agents.id = api_tokens.created_by AND agents.agent = 1 "+
		"WHERE api_tokens.workspace_id = $1 AND api_tokens.revoked_at IS NULL "+
		"AND (CAST($2 AS TEXT) IS NULL OR (api_tokens.created_by = $2 AND api_tokens.service_account_id IS NULL)) "+
		"ORDER BY api_tokens.created_at DESC, api_tokens.id DESC", workspaceID, ownFilter(onlyOwn, actorID))
	if err != nil {
		return nil, err
	}
	records := []Record{}
	for rows.Next() {
		var r Record
		var scopes string
		var allProjects db.Flag
		var createdAt int64
		var lastUsed, expires sql.NullInt64
		var accountID, accountName, agentID, agentName sql.NullString
		var rawID string
		if err := rows.Scan(&rawID, &r.Name, &r.TokenPrefix, &scopes, &allProjects, &createdAt, &lastUsed, &expires,
			&accountID, &accountName, &agentID, &agentName); err != nil {
			rows.Close()
			return nil, err
		}
		if r.ID, err = parseStored(rawID); err != nil {
			rows.Close()
			return nil, err
		}
		r.Scopes = ParseScopeList(scopes)
		r.AllProjects = bool(allProjects)
		r.CreatedAt = timestamp.Millis(createdAt)
		r.LastUsedAt = optionalMillis(lastUsed)
		r.ExpiresAt = optionalMillis(expires)
		if accountID.Valid {
			parsed, err := id.Parse(accountID.String)
			if err != nil {
				rows.Close()
				return nil, ErrInvalidIdentifier
			}
			r.ServiceAccountID = &parsed
		}
		if accountName.Valid {
			r.ServiceAccountName = &accountName.String
		}
		if agentID.Valid {
			parsed, err := id.Parse(agentID.String)
			if err != nil {
				rows.Close()
				return nil, ErrInvalidIdentifier
			}
			r.AgentID, r.AgentName = &parsed, &agentName.String
		}
		records = append(records, r)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range records {
		if records[i].ProjectIDs, err = s.projectIDs(ctx, workspaceID, records[i].ID, records[i].Scopes,
			records[i].AllProjects); err != nil {
			return nil, err
		}
	}
	return records, nil
}

// Create issues a token. The caller has checked the name and the projects' presence (see routes.go).
func (s *Store) Create(ctx context.Context, workspaceID, actorID id.ID, name string, projects Projects,
	scopesIn []Scope, serviceAccount bool, expiresAt *timestamp.Millis, requestID string,
	now timestamp.Millis) (Issued, error) {
	return s.create(ctx, workspaceID, actorID, nil, name, projects, scopesIn, serviceAccount, expiresAt, requestID, now)
}

// CreateForAgent issues a token that acts as one of the workspace's agents (see workspaces/agents.go): a manager
// creates it, and the agent is its creator. It takes the scopes of a personal token, except the export and
// webhook scopes, which need permissions that an agent does not hold.
func (s *Store) CreateForAgent(ctx context.Context, workspaceID, actorID, agentID id.ID, name string,
	projects Projects, scopesIn []Scope, expiresAt *timestamp.Millis, requestID string,
	now timestamp.Millis) (Issued, error) {
	return s.create(ctx, workspaceID, actorID, &agentID, name, projects, scopesIn, false, expiresAt, requestID, now)
}

func (s *Store) create(ctx context.Context, workspaceID, actorID id.ID, agentID *id.ID, name string,
	projects Projects, scopesIn []Scope, serviceAccount bool, expiresAt *timestamp.Millis, requestID string,
	now timestamp.Millis) (Issued, error) {
	scopes := ParseScopeList(FormatScopeList(scopesIn))
	// Projects only limit task access, so a token without a task scope stores none, and an all-projects token
	// reads them on each request instead.
	grantsTasks := GrantsTasks(scopes)
	allProjects, projectIDs := false, []id.ID{}
	switch {
	case !grantsTasks:
	case projects.All:
		allProjects = true
	default:
		projectIDs = append(projectIDs, projects.Only...)
	}
	if (agentID == nil && slices.Contains(scopes, ChatWrite)) || !ValidCombination(scopes, serviceAccount) || (agentID != nil && !ValidAgentScopes(scopes)) {
		return Issued{}, ErrNotFound
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return Issued{}, err
	}
	defer tx.Rollback()
	actor, err := access.Actor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return Issued{}, err
	}
	if actor == nil {
		return Issued{}, ErrNotFound
	}
	// Any member but a guest may create a personal export token; every other token needs a manager, and a full
	// export token also the export permission.
	var allowed bool
	switch ExportMode(scopes) {
	case "personal":
		allowed = actor.Can(policy.WorkspaceExportPersonal)
	case "full":
		allowed = actor.Can(policy.APITokensManage) && actor.Can(policy.WorkspaceExport)
	default:
		// Webhook URLs receive task data, so the creator must manage integrations too.
		allowed = actor.Can(policy.APITokensManage) &&
			(!slices.Contains(scopes, WebhooksManage) || actor.Can(policy.IntegrationsManage))
	}
	if agentID != nil {
		allowed = actor.Can(policy.APITokensManage)
	}
	if !allowed {
		return Issued{}, ErrForbidden
	}
	// The token's creator: the person, or the agent it acts as.
	creatorID := actorID
	var agentName *string
	if agentID != nil {
		var display string
		err := tx.QueryRowContext(ctx, "SELECT users.display_name FROM memberships JOIN users ON users.id = memberships.user_id "+
			"WHERE memberships.workspace_id = $1 AND memberships.user_id = $2 AND users.agent = 1 "+
			"AND users.suspended_at IS NULL", workspaceID, *agentID).Scan(&display)
		if errors.Is(err, sql.ErrNoRows) {
			return Issued{}, ErrNotFound
		}
		if err != nil {
			return Issued{}, err
		}
		creatorID, agentName = *agentID, &display
	}
	if grantsTasks && !allProjects && len(projectIDs) == 0 {
		return Issued{}, ErrNotFound
	}
	for _, projectID := range projectIDs {
		if err := requireActiveProject(ctx, tx, workspaceID, projectID, creatorID); err != nil {
			return Issued{}, err
		}
	}
	tokenID := id.New()
	var accountID *id.ID
	var accountName *string
	if serviceAccount {
		// A disabled account of the same name is enabled again, so the name keeps one identity and its past work
		// stays linked.
		var rawID, existingName string
		var disabledAt sql.NullInt64
		err := tx.QueryRowContext(ctx, "SELECT id, name, disabled_at FROM service_accounts "+
			"WHERE workspace_id = $1 AND lower(name) = lower($2)", workspaceID, name).
			Scan(&rawID, &existingName, &disabledAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// A new account must not take an agent's name: in activity both show only as a name.
			var agentNamed db.Flag
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM memberships JOIN users ON users.id = memberships.user_id "+
				"WHERE memberships.workspace_id = $1 AND users.agent = 1 AND lower(users.display_name) = lower($2))",
				workspaceID, name).Scan(&agentNamed); err != nil {
				return Issued{}, err
			}
			if agentNamed {
				return Issued{}, ErrNameTaken
			}
			newID := id.New()
			if _, err := tx.ExecContext(ctx, "INSERT INTO service_accounts (id, workspace_id, name, created_by, created_at) "+
				"VALUES ($1, $2, $3, $4, $5)", newID, workspaceID, name, actorID, now); err != nil {
				return Issued{}, err
			}
			accountID, accountName = &newID, &name
		case err != nil:
			return Issued{}, err
		default:
			parsed, err := id.Parse(rawID)
			if err != nil {
				return Issued{}, ErrInvalidIdentifier
			}
			if disabledAt.Valid {
				if _, err := tx.ExecContext(ctx, "UPDATE service_accounts SET disabled_at = NULL WHERE id = $1", parsed); err != nil {
					return Issued{}, err
				}
				if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID,
					Action: "service_account.enable", Outcome: audit.Success, ResourceType: "service_account",
					ResourceID: &parsed, RequestID: requestID, Metadata: map[string]any{"api_token_id": tokenID},
					Now: now}); err != nil {
					return Issued{}, err
				}
			}
			accountID, accountName = &parsed, &existingName
		}
	}
	token := "orb_" + OpaqueToken()
	hash := sha256.Sum256([]byte(token))
	prefix := token[:12]
	var firstProject *id.ID
	if len(projectIDs) > 0 {
		firstProject = &projectIDs[0]
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO api_tokens (id, workspace_id, project_id, name, token_hash, "+
		"token_prefix, scopes, created_by, created_at, service_account_id, expires_at, all_projects) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)",
		tokenID, workspaceID, firstProject, name, hash[:], prefix, FormatScopeList(scopes), creatorID, now, accountID,
		expiresAt, flag(allProjects)); err != nil {
		return Issued{}, err
	}
	for _, projectID := range projectIDs {
		if _, err := tx.ExecContext(ctx, "INSERT INTO api_token_projects (token_id, project_id) VALUES ($1, $2)",
			tokenID, projectID); err != nil {
			return Issued{}, err
		}
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "api_token.create",
		Outcome: audit.Success, ResourceType: "api_token", ResourceID: &tokenID, RequestID: requestID,
		Metadata: map[string]any{"scopes": scopes, "project_ids": projectIDs, "all_projects": allProjects,
			"agent_id": agentID}, Now: now}); err != nil {
		return Issued{}, err
	}
	if allProjects {
		var viewer *id.ID
		if !serviceAccount {
			viewer = &creatorID
		}
		if projectIDs, err = LiveProjects(ctx, tx, workspaceID, viewer); err != nil {
			return Issued{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Issued{}, err
	}
	return Issued{Record: Record{ID: tokenID, Name: name, TokenPrefix: prefix, Scopes: scopes,
		ProjectIDs: projectIDs, AllProjects: allProjects, ServiceAccountID: accountID,
		ServiceAccountName: accountName, AgentID: agentID, AgentName: agentName, ExpiresAt: expiresAt,
		CreatedAt: now}, Token: token}, nil
}

// Revoke ends a token; a service account whose last token this was is disabled.
func (s *Store) Revoke(ctx context.Context, workspaceID, tokenID, actorID id.ID, requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	actor, err := access.Actor(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	onlyOwn, err := tokenViewer(actor)
	if err != nil {
		return err
	}
	var accountID sql.NullString
	err = tx.QueryRowContext(ctx, "UPDATE api_tokens SET revoked_at = $1 WHERE id = $2 AND workspace_id = $3 "+
		"AND revoked_at IS NULL AND (CAST($4 AS TEXT) IS NULL OR (created_by = $4 AND service_account_id IS NULL)) "+
		"RETURNING service_account_id", now, tokenID, workspaceID, ownFilter(onlyOwn, actorID)).Scan(&accountID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "api_token.revoke",
		Outcome: audit.Success, ResourceType: "api_token", ResourceID: &tokenID, RequestID: requestID,
		Now: now}); err != nil {
		return err
	}
	if accountID.Valid {
		if err := disableUnusedServiceAccount(ctx, tx, workspaceID, accountID.String, actorID, tokenID, requestID, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// disableUnusedServiceAccount disables a service account once its last token is revoked. The GitHub
// integration's account is kept: it acts without any token, and tokens named "GitHub" share it.
func disableUnusedServiceAccount(ctx context.Context, tx *sql.Tx, workspaceID id.ID, accountID string, actorID,
	tokenID id.ID, requestID string, now timestamp.Millis) error {
	result, err := tx.ExecContext(ctx, "UPDATE service_accounts SET disabled_at = $1 WHERE id = $2 AND workspace_id = $3 "+
		"AND disabled_at IS NULL AND lower(name) <> 'github' "+
		"AND NOT EXISTS (SELECT 1 FROM api_tokens WHERE service_account_id = $4 AND revoked_at IS NULL "+
		"AND (expires_at IS NULL OR expires_at > $1))", now, accountID, workspaceID, accountID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	parsed, err := id.Parse(accountID)
	if err != nil {
		return ErrInvalidIdentifier
	}
	return audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "service_account.disable",
		Outcome: audit.Success, ResourceType: "service_account", ResourceID: &parsed, RequestID: requestID,
		Metadata: map[string]any{"api_token_id": tokenID}, Now: now})
}

// tokenViewer: false lists and revokes every token of the workspace (a manager), true only the actor's own
// personal tokens (a member, who can only create a personal export token).
func tokenViewer(actor *policy.Actor) (bool, error) {
	switch {
	case actor == nil:
		return false, ErrNotFound
	case actor.Can(policy.APITokensManage):
		return false, nil
	case actor.Can(policy.WorkspaceExportPersonal):
		return true, nil
	}
	return false, ErrForbidden
}

func ownFilter(onlyOwn bool, actorID id.ID) *string {
	if !onlyOwn {
		return nil
	}
	value := actorID.String()
	return &value
}

// requireActiveProject: a live project that viewer, who picks it for a token, sees.
func requireActiveProject(ctx context.Context, tx *sql.Tx, workspaceID, projectID, viewer id.ID) error {
	var count int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM projects WHERE id = $1 AND workspace_id = $2 "+
		"AND deleted_at IS NULL AND "+access.UserSeesProjectSQL("projects.id", "$3"),
		projectID, workspaceID, viewer).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return ErrNotFound
	}
	return nil
}

func optionalMillis(v sql.NullInt64) *timestamp.Millis {
	if !v.Valid {
		return nil
	}
	m := timestamp.Millis(v.Int64)
	return &m
}

func flag(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// OpaqueToken is 32 random bytes, base64url without padding (generate_opaque_token).
func OpaqueToken() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}
