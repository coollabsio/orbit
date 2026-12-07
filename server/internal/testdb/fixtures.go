package testdb

import (
	"context"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

// The fixtures write the smallest rows the schema accepts, without the domain code (which may not be ported
// yet). Use the domain's own functions instead once they exist and the test is about them.

// User inserts a user who signs in with no password.
func User(t *testing.T, database *db.Database, email string) id.ID {
	t.Helper()
	userID := id.New()
	exec(t, database, "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, '!', $5, $6)", userID, email, email, email, timestamp.Now(), timestamp.Now())
	return userID
}

// Workspace inserts a workspace owned by owner.
func Workspace(t *testing.T, database *db.Database, owner id.ID, name string) id.ID {
	t.Helper()
	ctx := context.Background()
	workspaceID, membershipID, now := id.New(), id.New(), timestamp.Now()
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// The owner membership is a deferred foreign key, so the workspace goes first.
	if _, err := tx.ExecContext(ctx, "INSERT INTO workspaces (id, name, owner_membership_id, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5)", workspaceID, name, membershipID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) "+
		"VALUES ($1, $2, $3, 'owner', $4, $5)", membershipID, workspaceID, owner, now, now); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return workspaceID
}

// Member adds user to the workspace with role (admin, member or guest).
func Member(t *testing.T, database *db.Database, workspaceID, userID id.ID, role string) {
	t.Helper()
	exec(t, database, "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6)", id.New(), workspaceID, userID, role, timestamp.Now(), timestamp.Now())
}

// Session inserts a live session of user and returns its token, for requests through the HTTP stack.
func Session(t *testing.T, database *db.Database, userID id.ID) string {
	t.Helper()
	token := id.New().String() + id.New().String()
	now := timestamp.Now()
	day := int64(24 * 60 * 60 * 1000)
	exec(t, database, "INSERT INTO sessions (id, user_id, token_hash, created_at, last_activity_at, idle_expires_at, "+
		"absolute_expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7)",
		id.New(), userID, session.TokenHash(token), now, now, now.Int64()+day, now.Int64()+30*day)
	return token
}

func exec(t *testing.T, database *db.Database, query string, args ...any) {
	t.Helper()
	if _, err := database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}
