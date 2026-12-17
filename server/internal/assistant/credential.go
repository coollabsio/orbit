package assistant

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Via is how the activity names the assistant's writes: "Alice via Orbit assistant".
const Via = "Orbit assistant"

// scopes are the scopes of the assistant credential: every content scope a member's own token may hold. Imports,
// exports and webhooks stay with tokens the member makes on purpose.
var scopes = []apitokens.Scope{apitokens.TasksRead, apitokens.TasksWrite, apitokens.DocsRead, apitokens.DocsWrite,
	apitokens.ChatRead, apitokens.MailRead, apitokens.MailWrite}

// Principal is the credential the assistant acts with for user in ws: the member's assistant_credentials row
// (made on first use) as the token, every live project the member sees, and the member as actor. It is read
// again for each run, so a role or project change applies to the next run. A guest, a suspended user, a
// non-member, a deleted workspace or a disabled credential gets ErrUnavailable.
func (s *Store) Principal(ctx context.Context, ws, user id.ID) (*apitokens.Principal, error) {
	var member db.Flag
	if err := s.db.Pool().QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM memberships m "+
		"JOIN users u ON u.id = m.user_id JOIN workspaces w ON w.id = m.workspace_id "+
		"WHERE m.workspace_id = $1 AND m.user_id = $2 AND m.role <> 'guest' AND u.suspended_at IS NULL "+
		"AND w.deleted_at IS NULL)", ws, user).Scan(&member); err != nil {
		return nil, err
	}
	if !member {
		return nil, ErrUnavailable
	}
	credential, err := s.credential(ctx, ws, user)
	if err != nil {
		return nil, err
	}
	projects, err := apitokens.LiveProjects(ctx, s.db.Pool(), ws, &user)
	if err != nil {
		return nil, err
	}
	return &apitokens.Principal{TokenID: credential, WorkspaceID: ws, ProjectIDs: projects, AllProjects: true,
		CreatorID: user, ActorID: user, Scopes: scopes, Via: Via}, nil
}

// credential is the id of the member's credential, made when there is none. The unique (workspace_id, user_id)
// keeps one row when two runs start at once.
func (s *Store) credential(ctx context.Context, ws, user id.ID) (id.ID, error) {
	read := func(q db.Querier) (id.ID, error) {
		var credential id.ID
		var disabled sql.NullInt64
		err := q.QueryRowContext(ctx, "SELECT id, disabled_at FROM assistant_credentials WHERE workspace_id = $1 "+
			"AND user_id = $2", ws, user).Scan(&credential, &disabled)
		if err == nil && disabled.Valid {
			return id.ID{}, ErrUnavailable
		}
		return credential, err
	}
	credential, err := read(s.db.Pool())
	if !errors.Is(err, sql.ErrNoRows) {
		return credential, err
	}
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return id.ID{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO assistant_credentials (id, workspace_id, user_id, created_at) "+
		"VALUES ($1, $2, $3, $4) ON CONFLICT (workspace_id, user_id) DO NOTHING",
		id.New(), ws, user, int64(timestamp.Now())); err != nil {
		return id.ID{}, err
	}
	if credential, err = read(tx); err != nil {
		return id.ID{}, err
	}
	return credential, tx.Commit()
}
