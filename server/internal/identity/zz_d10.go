package identity

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// CompleteSetup is complete_setup (D10, for `orbit seed`): the root account userID, its first workspace and its
// first session, without an audit row. firstWorkspace is insert_first_workspace: it writes the workspace rows in
// the same transaction, after the user row.
func (s *Store) CompleteSetup(ctx context.Context, req RootAccountRequest, userID id.ID,
	firstWorkspace func(ctx context.Context, tx *sql.Tx) error, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	initialized, err := ensureInstallationRow(ctx, tx)
	if err != nil {
		return err
	}
	if initialized {
		return ErrSetupComplete
	}
	var stored []byte
	var expires int64
	err = tx.QueryRowContext(ctx, "SELECT token_hash, expires_at FROM setup_tokens").Scan(&stored, &expires)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err != nil || !(expires > now.Int64() && constantTimeEq(stored, tokenHash(req.Token))) {
		return ErrInvalidSetupToken
	}
	email := strings.TrimSpace(req.Email)
	if _, err := tx.ExecContext(ctx, "INSERT INTO users (id, email, normalized_email, display_name, password_hash, "+
		"installation_admin, email_verified_at, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 1, $6, $6, $6)",
		userID, email, NormalizeEmail(email), req.DisplayName, req.PasswordHash, now); err != nil {
		return err
	}
	if err := firstWorkspace(ctx, tx); err != nil {
		return err
	}
	if _, err := insertSession(ctx, tx, userID, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE installation_state SET initialized = 1, initialized_at = $1, "+
		"root_user_id = $2 WHERE id = 1", now, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM setup_tokens"); err != nil {
		return err
	}
	return tx.Commit()
}
