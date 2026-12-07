package tasks

// Owner: META. Who sees a private project. Whoever sees a project may read its
// member list, and its managers change it. The list only matters while the project is private; it is kept when
// the project opens to the workspace again.

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

type ProjectMemberRecord struct {
	ProjectID id.ID            `json:"project_id"`
	UserID    id.ID            `json:"user_id"`
	CreatedAt timestamp.Millis `json:"created_at"`
}

// insertProjectMember adds userID to the project; a no-op for someone already in it. inserted reports whether a
// row was added (insert_in_tx).
func insertProjectMember(ctx context.Context, tx *sql.Tx, workspaceID, projectID, userID id.ID,
	now timestamp.Millis) (inserted bool, err error) {
	result, err := tx.ExecContext(ctx, "INSERT INTO project_members (project_id, workspace_id, user_id, created_at) "+
		"VALUES ($1, $2, $3, $4) ON CONFLICT (project_id, user_id) DO NOTHING", projectID, workspaceID, userID, now)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

const projectMemberColumns = "SELECT project_id, user_id, created_at FROM project_members"

func scanProjectMember(scan func(dest ...any) error) (ProjectMemberRecord, error) {
	var m ProjectMemberRecord
	err := scan(&m.ProjectID, &m.UserID, &m.CreatedAt)
	return m, err
}

// ProjectMembers is the members of the live project, oldest first. Owners and admins see the project without
// being listed (project_members).
func (s *Store) ProjectMembers(ctx context.Context, workspaceID, projectID, actorID id.ID) ([]ProjectMemberRecord, error) {
	q := s.db.Pool()
	actor, err := access.Require(ctx, q, workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	if _, err := projectInTx(ctx, q, access.ScopeOf(actor), workspaceID, projectID, false); err != nil {
		return nil, err
	}
	return scanProjectMembers(ctx, q, projectID)
}

func scanProjectMembers(ctx context.Context, q db.Querier, projectID id.ID) ([]ProjectMemberRecord, error) {
	rows, err := q.QueryContext(ctx, projectMemberColumns+" WHERE project_id = $1 ORDER BY created_at, user_id", projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members := []ProjectMemberRecord{}
	for rows.Next() {
		member, err := scanProjectMember(rows.Scan)
		if err != nil {
			return nil, err
		}
		members = append(members, member)
	}
	return members, rows.Err()
}

// AddProjectMember adds an active workspace member (not a guest) to the project. Adding someone who is already
// in it returns their row and records nothing (add_project_member).
func (s *Store) AddProjectMember(ctx context.Context, workspaceID, projectID, actorID, userID id.ID, requestID string,
	now timestamp.Millis) (ProjectMemberRecord, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return ProjectMemberRecord{}, err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return ProjectMemberRecord{}, err
	}
	if _, err := projectInTx(ctx, tx, access.ScopeOf(actor), workspaceID, projectID, false); err != nil {
		return ProjectMemberRecord{}, err
	}
	if err := requireManager(actor, projectID); err != nil {
		return ProjectMemberRecord{}, err
	}
	// Guests and people outside the workspace see no project, listed or not.
	if member, err := access.Actor(ctx, tx, workspaceID, userID); err != nil {
		return ProjectMemberRecord{}, err
	} else if member == nil {
		return ProjectMemberRecord{}, Invalid("user_id")
	}
	inserted, err := insertProjectMember(ctx, tx, workspaceID, projectID, userID, now)
	if err != nil {
		return ProjectMemberRecord{}, err
	}
	// Listed now, so this only fails for a suspended account (the insert rolls back).
	if sees, err := access.UserSeesProject(ctx, tx, projectID, userID); err != nil {
		return ProjectMemberRecord{}, err
	} else if !sees {
		return ProjectMemberRecord{}, Invalid("user_id")
	}
	if inserted {
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "project.member_added",
			Outcome: audit.Success, ResourceType: "project", ResourceID: &projectID, RequestID: requestID,
			Metadata: map[string]any{"user_id": userID}, Now: now}); err != nil {
			return ProjectMemberRecord{}, err
		}
	}
	member, err := scanProjectMember(tx.QueryRowContext(ctx, projectMemberColumns+" WHERE project_id = $1 AND user_id = $2",
		projectID, userID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return ProjectMemberRecord{}, ErrConflict
	}
	if err != nil {
		return ProjectMemberRecord{}, err
	}
	return member, tx.Commit()
}

// RemoveProjectMember removes a member; someone who is not in the project is ErrNotFound. A member may remove
// themselves and then no longer sees a private project (remove_project_member).
func (s *Store) RemoveProjectMember(ctx context.Context, workspaceID, projectID, actorID, userID id.ID, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	if _, err := projectInTx(ctx, tx, access.ScopeOf(actor), workspaceID, projectID, false); err != nil {
		return err
	}
	if err := requireManager(actor, projectID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM project_members WHERE project_id = $1 AND user_id = $2", projectID, userID)
	if err != nil {
		return err
	}
	if affected, err := result.RowsAffected(); err != nil {
		return err
	} else if affected != 1 {
		return ErrNotFound
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "project.member_removed",
		Outcome: audit.Success, ResourceType: "project", ResourceID: &projectID, RequestID: requestID,
		Metadata: map[string]any{"user_id": userID}, Now: now}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Open task descriptions re-check who may read them.
	hooks.RevalidateDocs(&workspaceID)
	return nil
}
