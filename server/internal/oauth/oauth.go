// Package oauth is the OAuth 2 authorization code flow (with S256 PKCE) that MCP clients use to get a
// token for Orbit's MCP resource. Clients, requests, grants and tokens keep the rows of Orbit 0.5.1: secrets are stored as
// their SHA-256, the PKCE challenge as oxide-auth's private value (challenge + "S").
package oauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const scope = "tasks:read"

var scopes = []string{"tasks:read", "tasks:write", "docs:read", "docs:write", "chat:read", "mail:read", "mail:write"}

func validScopes(value string) bool {
	if value == "" || len(value) >= 128 {
		return false
	}
	for _, s := range strings.Fields(value) {
		if !contains(scopes, s) {
			return false
		}
	}
	return true
}

func grantedScopes(extra string) string { return strings.TrimSpace(scope + " " + extra) }

const (
	accessSeconds = 15 * 60
	refreshMillis = 30 * 24 * 60 * 60 * 1000
	requestMillis = 10 * 60 * 1000
	dayMillis     = 24 * 60 * 60 * 1000
	// maxClients is the last guard on registered clients, after the per-IP limit and pruning.
	maxClients = 10_000
	// registrationsPerIP: clients one IP address (an IPv6 /64) may register in a day, on all servers together.
	registrationsPerIP = 20
	registrationScope  = "oauth.register"
)

// State is OAuthState: what the routes and MCP's bearer check share.
type State struct {
	db       *db.Database
	origin   string
	resource string
}

// New is OAuthState::new without the session parts (the routes get the authenticator in Register).
func New(database *db.Database, origin string) *State {
	origin = strings.TrimRight(origin, "/")
	return &State{db: database, origin: origin, resource: origin + "/mcp"}
}

// Challenge is the WWW-Authenticate value of MCP's 401.
func (s *State) Challenge() string {
	return `Bearer resource_metadata="` + s.origin + `/.well-known/oauth-protected-resource/mcp", scope="` + scope + `"`
}

func hash(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// Authenticate is OAuthState::authenticate. Opaque tokens are bound to this server's MCP resource. One token
// covers every workspace of its grant group that is still live: a grant that was revoked (the user left that
// workspace) or has no project left drops out, and the others stay. nil when none is left.
func (s *State) Authenticate(ctx context.Context, token string) ([]*apitokens.Principal, error) {
	now := timestamp.Now()
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT g.id, g.user_id, g.workspace_id, g.project_ids, g.all_projects, g.mcp_scopes FROM oauth_tokens t JOIN oauth_grants f ON f.id = t.grant_id JOIN oauth_grants g ON g.group_id = f.group_id JOIN users u ON u.id = g.user_id JOIN memberships m ON m.user_id = g.user_id AND m.workspace_id = g.workspace_id AND m.role <> 'guest' JOIN workspaces w ON w.id = g.workspace_id WHERE t.access_hash = $1 AND t.access_expires_at > $2 AND g.revoked_at IS NULL AND g.resource = $3 AND g.scope = 'tasks:read' AND u.suspended_at IS NULL AND u.agent = 0 AND w.deleted_at IS NULL ORDER BY g.created_at, g.id",
		hash(token), now, s.resource)
	if err != nil {
		return nil, err
	}
	type grantRow struct {
		grantID, userID, workspaceID id.ID
		projectIDs                   string
		allProjects                  int64
		extra                        string
	}
	var grants []grantRow
	for rows.Next() {
		var g grantRow
		if err := rows.Scan(&g.grantID, &g.userID, &g.workspaceID, &g.projectIDs, &g.allProjects, &g.extra); err != nil {
			rows.Close()
			return nil, err
		}
		grants = append(grants, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var principals []*apitokens.Principal
	for _, g := range grants {
		principal := func(projects []id.ID) *apitokens.Principal {
			if projects == nil {
				projects = []id.ID{}
			}
			return &apitokens.Principal{TokenID: g.grantID, WorkspaceID: g.workspaceID, ProjectIDs: projects,
				AllProjects: g.allProjects != 0, CreatorID: g.userID, ActorID: g.userID,
				Scopes: apitokens.ParseScopeList(grantedScopes(g.extra))}
		}
		// An all-projects grant covers the live projects of today and stays valid without any.
		if g.allProjects != 0 {
			viewer := g.userID
			approved, err := apitokens.LiveProjects(ctx, s.db.Pool(), g.workspaceID, &viewer)
			if err != nil {
				return nil, err
			}
			principals = append(principals, principal(approved))
			continue
		}
		var projectIDs []string
		if err := json.Unmarshal([]byte(g.projectIDs), &projectIDs); err != nil {
			return nil, err
		}
		var approved []id.ID
		for _, project := range projectIDs {
			var active db.Flag
			err := s.db.Pool().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM projects WHERE id = $1 AND workspace_id = $2 AND deleted_at IS NULL AND "+
				access.UserSeesProjectSQL("projects.id", "$3")+")", project, g.workspaceID, g.userID).Scan(&active)
			if err != nil {
				return nil, err
			}
			if active {
				parsed, err := id.Parse(project)
				if err != nil {
					return nil, err
				}
				approved = append(approved, parsed)
			}
		}
		if len(approved) > 0 {
			principals = append(principals, principal(approved))
		}
	}
	return principals, nil
}

// PruneClients is prune_clients: deletes the clients that are not in use (with their grants, tokens and
// requests): registered over a day ago, with no authorization in progress and no grant that was made, revoked
// or could refresh in the last day. Runs with the daily retention job.
func (s *State) PruneClients(ctx context.Context) (int64, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	deleted, err := prune(ctx, tx, int64(timestamp.Now()), dayMillis)
	if err != nil {
		return 0, err
	}
	return deleted, tx.Commit()
}

func prune(ctx context.Context, tx *sql.Tx, now, idle int64) (int64, error) {
	result, err := tx.ExecContext(ctx, "DELETE FROM oauth_clients WHERE created_at <= $1 "+
		"AND NOT EXISTS (SELECT 1 FROM oauth_requests r WHERE r.client_id = oauth_clients.id AND r.expires_at > $2) "+
		"AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id = oauth_clients.id "+
		"AND (g.created_at > $1 OR g.revoked_at > $1 OR (g.revoked_at IS NULL "+
		"AND EXISTS (SELECT 1 FROM oauth_tokens t WHERE t.grant_id = g.group_id AND t.refresh_expires_at > $1))))",
		now-idle, now)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// pkceChallenge is oxide-auth's Pkce::challenge for S256: the stored private value.
func pkceChallenge(challenge string) string { return challenge + "S" }

// pkceVerify is oxide-auth's Pkce::verify against the stored value.
func pkceVerify(stored, verifier string) bool {
	if stored == "" {
		return false
	}
	method, challenge := stored[len(stored)-1], stored[:len(stored)-1]
	switch method {
	case 'p':
		return subtle.ConstantTimeCompare([]byte(challenge), []byte(verifier)) == 1
	case 'S':
		sum := sha256.Sum256([]byte(verifier))
		return subtle.ConstantTimeCompare([]byte(challenge), []byte(base64.RawURLEncoding.EncodeToString(sum[:]))) == 1
	}
	return false
}

var errServer = errors.New("oauth server error")
