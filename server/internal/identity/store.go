// Package identity is the account side of Orbit: sign-up, sign-in, sessions, recovery, profile, two-factor,
// passkeys and sign-in providers.
package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	dayMillis         = 24 * 60 * 60 * 1000
	idleLifetime      = 30 * dayMillis
	absoluteLifetime  = 90 * dayMillis
	setupTokenMillis  = 30 * 60 * 1000
	recoveryMillis    = 30 * 60 * 1000
	registrationMills = 60 * 60 * 1000
)

// NoPassword is how users.password_hash spells "no password" for an account a provider created.
const NoPassword = "!"

var (
	// ErrInvalidCredential is IdentityError::InvalidCredential.
	ErrInvalidCredential = errors.New("session or token is invalid or expired")
	ErrInvalidIdentifier = errors.New("identity repository contains an invalid identifier")
	ErrSetupComplete     = errors.New("setup has already been completed")
	ErrInvalidSetupToken = errors.New("setup token is invalid or expired")
	ErrRegistrationClose = errors.New("registration is closed")
	ErrInvalidRegToken   = errors.New("the registration link is invalid or expired")
	ErrAccountExists     = errors.New("an account with this email already exists")
)

// NormalizeEmail is orbit_platform::normalize_email.
func NormalizeEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// GenerateOpaqueToken is orbit_platform::generate_opaque_token: 32 random bytes, base64url without padding.
func GenerateOpaqueToken() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func tokenHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func constantTimeEq(stored, supplied []byte) bool {
	return len(stored) == len(supplied) && subtle.ConstantTimeCompare(stored, supplied) == 1
}

// User is the signed-in user (JSON: id, email, display_name).
type User struct {
	ID          id.ID  `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
}

// IssuedSession is a new session and its token.
type IssuedSession struct {
	ID                id.ID
	Token             string
	IdleExpiresAt     timestamp.Millis
	AbsoluteExpiresAt timestamp.Millis
}

// StoredIdentity is a users row as sign-in reads it.
type StoredIdentity struct {
	ID                id.ID
	Email             string
	NormalizedEmail   string
	DisplayName       string
	PasswordHash      *string // nil: signs in only with a provider or a passkey
	Suspended         bool
	InstallationAdmin bool
}

// Store is IdentityRepository.
type Store struct{ db *db.Database }

func NewStore(database *db.Database) *Store { return &Store{db: database} }

func (s *Store) Database() *db.Database { return s.db }

func (s *Store) pool() *sql.DB { return s.db.Pool() }

// RecordSecurityEvent writes one global audit row in its own transaction.
func (s *Store) RecordSecurityEvent(ctx context.Context, actorID *id.ID, action string, outcome audit.Outcome,
	resourceType string, resourceID *id.ID, requestID string, metadata any, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: actorID, Action: action, Outcome: outcome,
		ResourceType: resourceType, ResourceID: resourceID, RequestID: requestID, Metadata: metadata, Now: now}); err != nil {
		return err
	}
	return tx.Commit()
}

func global(ctx context.Context, tx *sql.Tx, actorID *id.ID, action string, outcome audit.Outcome,
	resourceType string, resourceID *id.ID, requestID string, metadata any, now timestamp.Millis) error {
	return audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: actorID, Action: action, Outcome: outcome,
		ResourceType: resourceType, ResourceID: resourceID, RequestID: requestID, Metadata: metadata, Now: now})
}

func empty() map[string]any { return map[string]any{} }

// ---- setup -------------------------------------------------------------------------------------------------

func ensureInstallationRow(ctx context.Context, tx *sql.Tx) (initialized bool, err error) {
	if _, err = tx.ExecContext(ctx,
		"INSERT INTO installation_state (id, initialized) VALUES (1, 0) ON CONFLICT DO NOTHING"); err != nil {
		return false, err
	}
	var flag int64
	err = tx.QueryRowContext(ctx, "SELECT initialized FROM installation_state WHERE id = 1").Scan(&flag)
	return flag != 0, err
}

func insertSetupToken(ctx context.Context, tx *sql.Tx, token string, expiresAt, now timestamp.Millis) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO setup_tokens (token_hash, expires_at, created_at) VALUES ($1, $2, $3)",
		tokenHash(token), expiresAt, now)
	return err
}

// InitializeSetupToken issues the first setup token of an installation that is not set up and has no live
// token. Empty when none was issued.
func (s *Store) InitializeSetupToken(ctx context.Context, now timestamp.Millis) (string, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	initialized, err := ensureInstallationRow(ctx, tx)
	if err != nil || initialized {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM setup_tokens WHERE expires_at <= $1", now); err != nil {
		return "", err
	}
	var count int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM setup_tokens").Scan(&count); err != nil {
		return "", err
	}
	if count != 0 {
		return "", tx.Commit()
	}
	token := GenerateOpaqueToken()
	if err := insertSetupToken(ctx, tx, token, now+setupTokenMillis, now); err != nil {
		return "", err
	}
	return token, tx.Commit()
}

// RotateSetupToken replaces the setup token (orbit setup token). ErrInvalidCredential once set up.
func (s *Store) RotateSetupToken(ctx context.Context, now timestamp.Millis) (string, timestamp.Millis, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return "", 0, err
	}
	defer tx.Rollback()
	initialized, err := ensureInstallationRow(ctx, tx)
	if err != nil {
		return "", 0, err
	}
	if initialized {
		return "", 0, ErrInvalidCredential
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM setup_tokens"); err != nil {
		return "", 0, err
	}
	token, expires := GenerateOpaqueToken(), now+setupTokenMillis
	if err := insertSetupToken(ctx, tx, token, expires, now); err != nil {
		return "", 0, err
	}
	return token, expires, tx.Commit()
}

// SetupComplete is whether the installation has its root account.
func (s *Store) SetupComplete(ctx context.Context) (bool, error) {
	var initialized int64
	err := s.pool().QueryRowContext(ctx,
		"SELECT COALESCE((SELECT initialized FROM installation_state WHERE id = 1), 0)").Scan(&initialized)
	return initialized != 0, err
}

func (s *Store) SetupTokenValid(ctx context.Context, token string, now timestamp.Millis) (bool, error) {
	complete, err := s.SetupComplete(ctx)
	if err != nil || complete {
		return false, err
	}
	supplied := tokenHash(token)
	var stored []byte
	var expires int64
	err = s.pool().QueryRowContext(ctx, "SELECT token_hash, expires_at FROM setup_tokens WHERE token_hash = $1",
		supplied).Scan(&stored, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return expires > now.Int64() && constantTimeEq(stored, supplied), nil
}

// RootAccountRequest is what /setup/complete creates.
type RootAccountRequest struct {
	Token, Email, DisplayName, PasswordHash string
}

// CompleteSetupAudited creates the root account and its first session (complete_setup_audited).
func (s *Store) CompleteSetupAudited(ctx context.Context, req RootAccountRequest, requestID string,
	now timestamp.Millis) (id.ID, IssuedSession, error) {
	userID := id.New()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	defer tx.Rollback()
	initialized, err := ensureInstallationRow(ctx, tx)
	if err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	fail := func(reason string, sentinel error) (id.ID, IssuedSession, error) {
		if err := global(ctx, tx, nil, "setup.complete", audit.Failure, "installation", nil, requestID,
			map[string]any{"reason": reason}, now); err != nil {
			return id.ID{}, IssuedSession{}, err
		}
		if err := tx.Commit(); err != nil {
			return id.ID{}, IssuedSession{}, err
		}
		return id.ID{}, IssuedSession{}, sentinel
	}
	if initialized {
		return fail("already_complete", ErrSetupComplete)
	}
	supplied := tokenHash(req.Token)
	var stored []byte
	var expires int64
	err = tx.QueryRowContext(ctx, "SELECT token_hash, expires_at FROM setup_tokens").Scan(&stored, &expires)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return id.ID{}, IssuedSession{}, err
	}
	if err != nil || !(expires > now.Int64() && constantTimeEq(stored, supplied)) {
		return fail("invalid_token", ErrInvalidSetupToken)
	}
	email := strings.TrimSpace(req.Email)
	if _, err := tx.ExecContext(ctx, "INSERT INTO users (id, email, normalized_email, display_name, password_hash, "+
		"installation_admin, email_verified_at, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 1, $6, $6, $6)",
		userID, email, NormalizeEmail(email), req.DisplayName, req.PasswordHash, now); err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	session, err := insertSession(ctx, tx, userID, now)
	if err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE installation_state SET initialized = 1, initialized_at = $1, "+
		"root_user_id = $2 WHERE id = 1", now, userID); err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM setup_tokens"); err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	if err := global(ctx, tx, &userID, "setup.complete", audit.Success, "installation", nil, requestID, empty(), now); err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	return userID, session, tx.Commit()
}

// ---- accounts ----------------------------------------------------------------------------------------------

const identityColumns = "id, email, normalized_email, display_name, password_hash, suspended_at, installation_admin"

func scanIdentity(row interface{ Scan(...any) error }) (*StoredIdentity, error) {
	var (
		i         StoredIdentity
		hash      string
		suspended sql.NullInt64
		admin     int64
	)
	if err := row.Scan(&i.ID, &i.Email, &i.NormalizedEmail, &i.DisplayName, &hash, &suspended, &admin); err != nil {
		return nil, err
	}
	if hash != NoPassword {
		i.PasswordHash = &hash
	}
	i.Suspended = suspended.Valid
	i.InstallationAdmin = admin != 0
	return &i, nil
}

// FindByEmail is the account with this (normalized) email; nil when there is none.
func (s *Store) FindByEmail(ctx context.Context, email string) (*StoredIdentity, error) {
	i, err := scanIdentity(s.pool().QueryRowContext(ctx,
		"SELECT "+identityColumns+" FROM users WHERE normalized_email = $1", NormalizeEmail(email)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return i, err
}

func (s *Store) count(ctx context.Context, query string, args ...any) (int64, error) {
	var n int64
	err := s.pool().QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

// HasPassword: provider-created accounts start without one.
func (s *Store) HasPassword(ctx context.Context, userID id.ID) (bool, error) {
	n, err := s.count(ctx, "SELECT COUNT(*) FROM users WHERE id = $1 AND password_hash <> $2", userID, NoPassword)
	return n == 1, err
}

func (s *Store) IsInstallationAdmin(ctx context.Context, userID id.ID) (bool, error) {
	n, err := s.count(ctx, "SELECT COUNT(*) FROM users WHERE id = $1 AND installation_admin = 1 AND suspended_at IS NULL", userID)
	return n != 0, err
}

// IsRoot: the account created at setup (or chosen with `orbit root set`).
func (s *Store) IsRoot(ctx context.Context, userID id.ID) (bool, error) {
	n, err := s.count(ctx, "SELECT COUNT(*) FROM installation_state WHERE id = 1 AND root_user_id = $1", userID)
	return n != 0, err
}

func (s *Store) AvatarUpdatedAt(ctx context.Context, userID id.ID) (*int64, error) {
	var updated int64
	err := s.pool().QueryRowContext(ctx, "SELECT updated_at FROM user_avatars WHERE user_id = $1", userID).Scan(&updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// SessionFreshSince: the session signed in or confirmed with a provider at or after since.
func (s *Store) SessionFreshSince(ctx context.Context, sessionID id.ID, since timestamp.Millis) (bool, error) {
	n, err := s.count(ctx, "SELECT COUNT(*) FROM sessions WHERE id = $1 AND revoked_at IS NULL "+
		"AND COALESCE(reauthenticated_at, created_at) >= $2", sessionID, since)
	return n == 1, err
}

// SignInMethods counts the account's password, passkeys and provider identities.
func SignInMethods(ctx context.Context, q db.Querier, userID id.ID) (int64, error) {
	var n int64
	err := q.QueryRowContext(ctx, "SELECT (CASE WHEN password_hash <> $2 THEN 1 ELSE 0 END) "+
		"+ (SELECT COUNT(*) FROM user_passkeys WHERE user_passkeys.user_id = users.id) "+
		"+ (SELECT COUNT(*) FROM user_identities WHERE user_identities.user_id = users.id) "+
		"FROM users WHERE id = $1", userID, NoPassword).Scan(&n)
	return n, err
}

// ---- sessions ----------------------------------------------------------------------------------------------

func insertSession(ctx context.Context, tx *sql.Tx, userID id.ID, now timestamp.Millis) (IssuedSession, error) {
	return InsertSession(ctx, tx, id.New(), GenerateOpaqueToken(), userID, now)
}

// InsertSession writes a session row (identity::insert_session).
func InsertSession(ctx context.Context, q db.Querier, sessionID id.ID, token string, userID id.ID,
	now timestamp.Millis) (IssuedSession, error) {
	s := IssuedSession{ID: sessionID, Token: token, IdleExpiresAt: now + idleLifetime,
		AbsoluteExpiresAt: now + absoluteLifetime}
	_, err := q.ExecContext(ctx, "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, "+
		"idle_expires_at, absolute_expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7)",
		sessionID, tokenHash(token), userID, now, now, s.IdleExpiresAt, s.AbsoluteExpiresAt)
	return s, err
}

// CreateSessionAudited signs in after a right password, unless the password changed or the account was
// suspended since it was read. replacementHash rehashes the password with the current parameters.
func (s *Store) CreateSessionAudited(ctx context.Context, user User, observedHash string, replacementHash string,
	requestID string, now timestamp.Millis) (IssuedSession, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return IssuedSession{}, err
	}
	defer tx.Rollback()
	var unchanged int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE id = $1 AND password_hash = $2 "+
		"AND suspended_at IS NULL", user.ID, observedHash).Scan(&unchanged); err != nil {
		return IssuedSession{}, err
	}
	if unchanged != 1 {
		return IssuedSession{}, ErrInvalidCredential
	}
	if replacementHash != "" {
		if _, err := tx.ExecContext(ctx, "UPDATE users SET password_hash = $1, updated_at = $2, version = version + 1 "+
			"WHERE id = $3", replacementHash, now, user.ID); err != nil {
			return IssuedSession{}, err
		}
		if err := global(ctx, tx, &user.ID, "password.rehashed", audit.Success, "user", &user.ID, requestID, empty(), now); err != nil {
			return IssuedSession{}, err
		}
	}
	session, err := insertSession(ctx, tx, user.ID, now)
	if err != nil {
		return IssuedSession{}, err
	}
	if err := global(ctx, tx, &user.ID, "authentication.login", audit.Success, "session", &session.ID, requestID,
		empty(), now); err != nil {
		return IssuedSession{}, err
	}
	return session, tx.Commit()
}

// SessionRecord is orbit_platform::SessionRecord.
type SessionRecord struct {
	ID                id.ID            `json:"id"`
	User              User             `json:"user"`
	CreatedAt         timestamp.Millis `json:"created_at"`
	LastActivityAt    timestamp.Millis `json:"last_activity_at"`
	IdleExpiresAt     timestamp.Millis `json:"idle_expires_at"`
	AbsoluteExpiresAt timestamp.Millis `json:"absolute_expires_at"`
	Current           bool             `json:"current"`
}

func (s *Store) ListSessions(ctx context.Context, userID id.ID, now timestamp.Millis) ([]SessionRecord, error) {
	rows, err := s.pool().QueryContext(ctx, "SELECT sessions.id, sessions.created_at, sessions.last_activity_at, "+
		"sessions.idle_expires_at, sessions.absolute_expires_at, users.email, users.display_name "+
		"FROM sessions JOIN users ON users.id = sessions.user_id "+
		"WHERE sessions.user_id = $1 AND sessions.revoked_at IS NULL "+
		"AND sessions.idle_expires_at > $2 AND sessions.absolute_expires_at > $3 "+
		"ORDER BY sessions.created_at DESC", userID, now, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []SessionRecord{}
	for rows.Next() {
		r := SessionRecord{User: User{ID: userID}}
		if err := rows.Scan(&r.ID, &r.CreatedAt, &r.LastActivityAt, &r.IdleExpiresAt, &r.AbsoluteExpiresAt,
			&r.User.Email, &r.User.DisplayName); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, rows.Err()
}

// RevokeSessionAudited ends one of the user's sessions; false when it was not live. Open sockets re-check.
func (s *Store) RevokeSessionAudited(ctx context.Context, sessionID, userID id.ID, action, requestID string,
	now timestamp.Millis) (bool, error) {
	defer hooks.RevalidateDocs(nil)
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE sessions SET revoked_at = $1 WHERE id = $2 AND user_id = $3 "+
		"AND revoked_at IS NULL", now, sessionID, userID)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	outcome, metadata := audit.Success, empty()
	if affected != 1 {
		outcome, metadata = audit.Failure, map[string]any{"reason": "not_found"}
	}
	if err := global(ctx, tx, &userID, action, outcome, "session", &sessionID, requestID, metadata, now); err != nil {
		return false, err
	}
	return affected == 1, tx.Commit()
}

// revokeOAuthGrants ends the user's MCP OAuth grants, as a new password ends the sessions.
func revokeOAuthGrants(ctx context.Context, tx *sql.Tx, userID id.ID, now timestamp.Millis) error {
	_, err := tx.ExecContext(ctx, "UPDATE oauth_grants SET revoked_at = $1 WHERE user_id = $2 AND revoked_at IS NULL",
		now, userID)
	return err
}

// ---- passwords and recovery --------------------------------------------------------------------------------

func (s *Store) ChangePasswordKeepingSession(ctx context.Context, userID, keepSessionID id.ID, passwordHash,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE users SET password_hash = $1, updated_at = $2, version = version + 1 "+
		"WHERE id = $3", passwordHash, now, userID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		if err == nil {
			err = ErrInvalidCredential
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE sessions SET revoked_at = $1 WHERE user_id = $2 AND id != $3 "+
		"AND revoked_at IS NULL", now, userID, keepSessionID); err != nil {
		return err
	}
	if err := revokeOAuthGrants(ctx, tx, userID, now); err != nil {
		return err
	}
	if err := global(ctx, tx, &userID, "account.password_changed", audit.Success, "user", &userID, requestID,
		map[string]any{"other_sessions_revoked": true}, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	hooks.RevalidateDocs(nil)
	return nil
}

// InsertRecoveryToken replaces the account's recovery token and drops expired ones.
func InsertRecoveryToken(ctx context.Context, tx *sql.Tx, userID id.ID, token string, expiresAt,
	now timestamp.Millis) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM recovery_tokens WHERE expires_at <= $1 OR user_id = $2",
		now, userID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO recovery_tokens (token_hash, user_id, expires_at, created_at) "+
		"VALUES ($1, $2, $3, $4)", tokenHash(token), userID, expiresAt, now)
	return err
}

func (s *Store) StoreRecoveryTokenAudited(ctx context.Context, userID id.ID, token string, expiresAt timestamp.Millis,
	requestID string) error {
	now := timestamp.Now()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := InsertRecoveryToken(ctx, tx, userID, token, expiresAt, now); err != nil {
		return err
	}
	if err := global(ctx, tx, &userID, "recovery.requested", audit.Success, "user", &userID, requestID, empty(), now); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) RecoveryTokenValid(ctx context.Context, token string, now timestamp.Millis) (bool, error) {
	supplied := tokenHash(token)
	var stored []byte
	var expires int64
	err := s.pool().QueryRowContext(ctx, "SELECT token_hash, expires_at FROM recovery_tokens WHERE token_hash = $1",
		supplied).Scan(&stored, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return expires > now.Int64() && constantTimeEq(stored, supplied), nil
}

// CompleteRecoveryAudited sets the new password with a recovery token, ends every session and OAuth grant.
func (s *Store) CompleteRecoveryAudited(ctx context.Context, token, passwordHash, requestID string,
	now timestamp.Millis) (id.ID, error) {
	supplied := tokenHash(token)
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return id.ID{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM recovery_tokens WHERE expires_at <= $1", now); err != nil {
		return id.ID{}, err
	}
	var stored []byte
	var userText string
	err = tx.QueryRowContext(ctx, "SELECT token_hash, user_id FROM recovery_tokens WHERE token_hash = $1", supplied).
		Scan(&stored, &userText)
	if errors.Is(err, sql.ErrNoRows) {
		if err := global(ctx, tx, nil, "recovery.completed", audit.Failure, "user", nil, requestID,
			map[string]any{"reason": "invalid_token"}, now); err != nil {
			return id.ID{}, err
		}
		if err := tx.Commit(); err != nil {
			return id.ID{}, err
		}
		return id.ID{}, ErrInvalidCredential
	}
	if err != nil {
		return id.ID{}, err
	}
	if !constantTimeEq(stored, supplied) {
		return id.ID{}, ErrInvalidCredential
	}
	userID, err := id.Parse(userText)
	if err != nil {
		return id.ID{}, ErrInvalidIdentifier
	}
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{"UPDATE users SET password_hash = $1, updated_at = $2, version = version + 1 WHERE id = $3",
			[]any{passwordHash, now, userID}},
		{"UPDATE sessions SET revoked_at = $1 WHERE user_id = $2 AND revoked_at IS NULL", []any{now, userID}},
		{"UPDATE oauth_grants SET revoked_at = $1 WHERE user_id = $2 AND revoked_at IS NULL", []any{now, userID}},
		{"DELETE FROM recovery_tokens WHERE token_hash = $1", []any{stored}},
	} {
		if _, err := tx.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
			return id.ID{}, err
		}
	}
	if err := global(ctx, tx, &userID, "recovery.completed", audit.Success, "user", &userID, requestID,
		map[string]any{"sessions_revoked": true}, now); err != nil {
		return id.ID{}, err
	}
	if err := tx.Commit(); err != nil {
		return id.ID{}, err
	}
	hooks.RevalidateDocs(nil)
	return userID, nil
}

// ---- registration ------------------------------------------------------------------------------------------

func (s *Store) StoreRegistrationToken(ctx context.Context, email, token string, expiresAt, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	normalized := NormalizeEmail(email)
	if _, err := tx.ExecContext(ctx, "DELETE FROM registration_tokens WHERE expires_at <= $1 OR normalized_email = $2",
		now, normalized); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO registration_tokens (token_hash, normalized_email, expires_at, "+
		"created_at) VALUES ($1, $2, $3, $4)", tokenHash(token), normalized, expiresAt, now); err != nil {
		return err
	}
	return tx.Commit()
}

// RegisterOpenAccount finishes an open registration (register_open_account). registrationOpen reads the setting
// inside the transaction.
func (s *Store) RegisterOpenAccount(ctx context.Context, registrationOpen func(context.Context, *sql.Tx) (bool, error),
	token, displayName, passwordHash, requestID string, now timestamp.Millis) (id.ID, IssuedSession, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	defer tx.Rollback()
	open, err := registrationOpen(ctx, tx)
	if err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	if !open {
		return id.ID{}, IssuedSession{}, ErrRegistrationClose
	}
	var email string
	err = tx.QueryRowContext(ctx, "SELECT normalized_email FROM registration_tokens WHERE token_hash = $1 "+
		"AND expires_at > $2", tokenHash(token), now).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return id.ID{}, IssuedSession{}, ErrInvalidRegToken
	}
	if err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	var existing int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE normalized_email = $1", email).Scan(&existing); err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	if existing != 0 {
		return id.ID{}, IssuedSession{}, ErrAccountExists
	}
	userID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO users (id, email, normalized_email, display_name, password_hash, "+
		"email_verified_at, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)",
		userID, email, email, strings.TrimSpace(displayName), passwordHash, now, now, now); err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM registration_tokens WHERE normalized_email = $1", email); err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	session, err := insertSession(ctx, tx, userID, now)
	if err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	if err := global(ctx, tx, &userID, "account.registered", audit.Success, "user", &userID, requestID, empty(), now); err != nil {
		return id.ID{}, IssuedSession{}, err
	}
	return userID, session, tx.Commit()
}
