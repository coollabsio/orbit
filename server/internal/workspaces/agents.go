package workspaces

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// An agent is a users row with agent = 1 and an ordinary membership of one workspace. It has no password and its
// sessions never authenticate (session.Authenticator), so it acts only through the API tokens that a manager
// creates for it. As a member it can be assigned, mentioned and sent a direct message, and it notifies people as
// itself. Removing its membership (the members route) ends it and revokes its tokens.

// AgentProfile is what a manager sets on an agent.
type AgentProfile struct {
	DisplayName string
	Title       *string
	Bio         *string
}

// Agent is the API record of a created agent.
type Agent struct {
	UserID       id.ID   `json:"user_id"`
	MembershipID id.ID   `json:"membership_id"`
	DisplayName  string  `json:"display_name"`
	Title        *string `json:"title"`
	Bio          *string `json:"bio"`
}

// agentEmail is the agent's placeholder address: unique, and in the reserved .invalid domain, so no mail reaches
// it and nobody can prove they own it.
func agentEmail(userID id.ID) string { return "agent-" + userID.String() + "@agents.invalid" }

// requireAgentManager is the actor when it may manage the workspace's agents.
func requireAgentManager(ctx context.Context, q db.Querier, workspaceID, actorID id.ID) error {
	actor, err := requireActor(ctx, q, workspaceID, actorID)
	if err != nil {
		return err
	}
	if !actor.Can(policy.MembersManage) {
		return ErrForbidden
	}
	return nil
}

// requireAgent: userID is an agent that is a member of the workspace.
func requireAgent(ctx context.Context, q db.Querier, workspaceID, userID id.ID) error {
	var agent db.Flag
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM memberships JOIN users ON users.id = memberships.user_id "+
		"WHERE memberships.workspace_id = $1 AND memberships.user_id = $2 AND users.agent = 1)",
		workspaceID, userID).Scan(&agent)
	if err != nil {
		return err
	}
	if !agent {
		return ErrNotFound
	}
	return nil
}

// requireFreeAgentName: no service account of the workspace (also a disabled one, whose past work keeps its name)
// has the name, and it is not "GitHub", which the GitHub integration's service account takes when it starts. In
// activity both show only as a name, so a clash would make two authors look like one.
func requireFreeAgentName(ctx context.Context, q db.Querier, workspaceID id.ID, name string) error {
	var taken db.Flag
	if err := q.QueryRowContext(ctx, "SELECT lower($2) = 'github' OR EXISTS(SELECT 1 FROM service_accounts "+
		"WHERE workspace_id = $1 AND lower(name) = lower($2))", workspaceID, name).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return ErrAgentNameTaken
	}
	return nil
}

// CreateAgent adds an agent to the workspace. Agents take no trial seat: they are not people.
func (s *Store) CreateAgent(ctx context.Context, workspaceID, actorID id.ID, profile AgentProfile, requestID string,
	now timestamp.Millis) (Agent, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Agent{}, err
	}
	defer tx.Rollback()
	if err := requireAgentManager(ctx, tx, workspaceID, actorID); err != nil {
		return Agent{}, err
	}
	if err := requireFreeAgentName(ctx, tx, workspaceID, profile.DisplayName); err != nil {
		return Agent{}, err
	}
	agent := Agent{UserID: id.New(), MembershipID: id.New(), DisplayName: profile.DisplayName, Title: profile.Title,
		Bio: profile.Bio}
	email := agentEmail(agent.UserID)
	if _, err := tx.ExecContext(ctx, "INSERT INTO users (id, email, normalized_email, display_name, password_hash, "+
		"title, bio, agent, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, 1, $8, $9)",
		agent.UserID, email, email, profile.DisplayName, identity.NoPassword, profile.Title, profile.Bio,
		now, now); err != nil {
		return Agent{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, 'member', 0, $4, $5)", agent.MembershipID, workspaceID, agent.UserID, now, now); err != nil {
		return Agent{}, err
	}
	if err := joinPublicChannels(ctx, tx, workspaceID, agent.UserID, now); err != nil {
		return Agent{}, err
	}
	if err := record(ctx, tx, workspaceID, &actorID, "agent.created", audit.Success, "user", &agent.UserID,
		requestID, map[string]any{"display_name": profile.DisplayName}, now); err != nil {
		return Agent{}, err
	}
	return agent, tx.Commit()
}

// UpdateAgent replaces an agent's name, title and bio.
func (s *Store) UpdateAgent(ctx context.Context, workspaceID, actorID, userID id.ID, profile AgentProfile,
	requestID string, now timestamp.Millis) (Agent, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Agent{}, err
	}
	defer tx.Rollback()
	if err := requireAgentManager(ctx, tx, workspaceID, actorID); err != nil {
		return Agent{}, err
	}
	if err := requireAgent(ctx, tx, workspaceID, userID); err != nil {
		return Agent{}, err
	}
	if err := requireFreeAgentName(ctx, tx, workspaceID, profile.DisplayName); err != nil {
		return Agent{}, err
	}
	var membershipID id.ID
	if err := tx.QueryRowContext(ctx, "SELECT id FROM memberships WHERE workspace_id = $1 AND user_id = $2",
		workspaceID, userID).Scan(&membershipID); err != nil {
		return Agent{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE users SET display_name = $1, title = $2, bio = $3, "+
		"version = version + 1, updated_at = $4 WHERE id = $5 AND agent = 1",
		profile.DisplayName, profile.Title, profile.Bio, now, userID); err != nil {
		return Agent{}, err
	}
	if err := record(ctx, tx, workspaceID, &actorID, "agent.updated", audit.Success, "user", &userID, requestID,
		map[string]any{"display_name": profile.DisplayName}, now); err != nil {
		return Agent{}, err
	}
	return Agent{UserID: userID, MembershipID: membershipID, DisplayName: profile.DisplayName, Title: profile.Title,
		Bio: profile.Bio}, tx.Commit()
}

// SetAgentAvatar replaces an agent's picture. The blob is prepared before the write transaction, which checks the
// caller and the agent.
func (s *Store) SetAgentAvatar(ctx context.Context, uploads *files.UploadService, workspaceID, actorID, userID id.ID,
	mimeType string, image []byte, requestID string, now timestamp.Millis) error {
	return identity.SetAvatar(ctx, s.db, uploads, userID, mimeType, image, now, func(tx *sql.Tx) error {
		if err := requireAgentManager(ctx, tx, workspaceID, actorID); err != nil {
			return err
		}
		if err := requireAgent(ctx, tx, workspaceID, userID); err != nil {
			return err
		}
		return record(ctx, tx, workspaceID, &actorID, "agent.updated", audit.Success, "user", &userID, requestID,
			map[string]any{"fields": []string{"avatar"}}, now)
	})
}

// RemoveAgentAvatar removes an agent's picture.
func (s *Store) RemoveAgentAvatar(ctx context.Context, workspaceID, actorID, userID id.ID, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := requireAgentManager(ctx, tx, workspaceID, actorID); err != nil {
		return err
	}
	if err := requireAgent(ctx, tx, workspaceID, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM user_avatars WHERE user_id = $1", userID); err != nil {
		return err
	}
	if err := record(ctx, tx, workspaceID, &actorID, "agent.updated", audit.Success, "user", &userID, requestID,
		map[string]any{"fields": []string{"avatar"}}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// requireAgentOf: the actor manages agents and userID is one of the workspace's agents.
func (s *Store) requireAgentOf(ctx context.Context, workspaceID, actorID, userID id.ID) error {
	if err := requireAgentManager(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return err
	}
	return requireAgent(ctx, s.db.Pool(), workspaceID, userID)
}
