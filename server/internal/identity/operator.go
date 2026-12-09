package identity

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// The server operator's commands (root show/set).

var (
	ErrSetupIncomplete = errors.New("setup is not complete yet; the account created at setup becomes the root user")
	ErrNoSuchAccount   = errors.New("no account has this email")
)

// RootEmail is the root user's email; "" before setup.
func (s *Store) RootEmail(ctx context.Context) (string, error) {
	var email string
	err := s.pool().QueryRowContext(ctx, "SELECT users.email FROM installation_state "+
		"JOIN users ON users.id = installation_state.root_user_id WHERE installation_state.id = 1").Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return email, err
}

// SetRootAsOperator makes the account root, gives it Admin access and reinstates it (orbit root set). The
// previous root stays an instance admin; returns its email (nil when there was none).
func (s *Store) SetRootAsOperator(ctx context.Context, email string, now timestamp.Millis) (*string, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var initialized int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM installation_state WHERE id = 1 AND initialized = 1").
		Scan(&initialized); err != nil {
		return nil, err
	}
	if initialized == 0 {
		return nil, ErrSetupIncomplete
	}
	var (
		targetID  id.ID
		suspended sql.NullInt64
	)
	err = tx.QueryRowContext(ctx, "SELECT id, suspended_at FROM users WHERE normalized_email = $1 AND deleted_at IS NULL",
		NormalizeEmail(email)).Scan(&targetID, &suspended)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoSuchAccount
	}
	if err != nil {
		return nil, err
	}
	var previous sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT users.email FROM installation_state "+
		"LEFT JOIN users ON users.id = installation_state.root_user_id WHERE installation_state.id = 1").
		Scan(&previous); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE users SET installation_admin = 1, suspended_at = NULL, "+
		"version = version + 1, updated_at = $1 WHERE id = $2", now, targetID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE installation_state SET root_user_id = $1 WHERE id = 1", targetID); err != nil {
		return nil, err
	}
	var previousEmail *string
	if previous.Valid {
		previousEmail = &previous.String
	}
	if err := global(ctx, tx, nil, "instance.root_changed", audit.Success, "user", &targetID, "operator-cli",
		map[string]any{"previous_root": previousEmail, "reinstated": suspended.Valid}, now); err != nil {
		return nil, err
	}
	return previousEmail, tx.Commit()
}
