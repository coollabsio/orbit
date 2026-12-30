package admin

// The database writes of the Admin account actions.

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Why the root user's action on another account was refused (AdminAccountError).
var (
	ErrForbidden    = errors.New("only the installation administrator may manage accounts")
	ErrUserNotFound = errors.New("global user was not found")
	// ErrRootAccount: only the root user may change the root account or other instance admins.
	ErrRootAccount  = errors.New("only the root user may change the root account or other instance admins")
	ErrRootRequired = errors.New("only the root user may do this")
	ErrOwnAccount   = errors.New("the installation administrator cannot do this to their own account")
	ErrSuspended    = errors.New("the account is suspended")
	ErrDeleted      = errors.New("the account was deleted")
	ErrSameEmail    = errors.New("the account already has this email")
	ErrEmailTaken   = errors.New("another account has this email")
)

// AccountStore is the Admin side of the users table.
type AccountStore struct{ db *db.Database }

func NewAccountStore(database *db.Database) *AccountStore { return &AccountStore{db: database} }

func count(ctx context.Context, q db.Querier, query string, args ...any) (int64, error) {
	var n int64
	err := q.QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

func recordUser(ctx context.Context, tx *sql.Tx, actorID id.ID, action string, outcome audit.Outcome, userID id.ID,
	requestID string, metadata any, now timestamp.Millis) error {
	return audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: &actorID, Action: action, Outcome: outcome,
		ResourceType: "user", ResourceID: &userID, RequestID: requestID, Metadata: metadata, Now: now})
}

// databaseNow is the database clock (Database::database_now).
func databaseNow(ctx context.Context, database *db.Database) (timestamp.Millis, error) {
	query := "SELECT CAST(strftime('%s', 'now') AS INTEGER) * 1000 + CAST(substr(strftime('%f', 'now'), 4, 3) AS INTEGER)"
	if database.Backend() == db.Postgres {
		query = "SELECT (EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT"
	}
	var millis int64
	err := database.Pool().QueryRowContext(ctx, query).Scan(&millis)
	return timestamp.Millis(millis), err
}

func isActiveAdmin(ctx context.Context, q db.Querier, userID id.ID) (bool, error) {
	n, err := count(ctx, q, "SELECT COUNT(*) FROM users WHERE id = $1 AND installation_admin = 1 "+
		"AND suspended_at IS NULL", userID)
	return n != 0, err
}

func isRootAccount(ctx context.Context, q db.Querier, userID id.ID) (bool, error) {
	n, err := count(ctx, q, "SELECT COUNT(*) FROM installation_state WHERE id = 1 AND root_user_id = $1", userID)
	return n != 0, err
}

// mayManage: nobody may touch the root account, and only the root user may touch another admin.
func mayManage(ctx context.Context, q db.Querier, actorID, targetID id.ID) error {
	root, err := isRootAccount(ctx, q, targetID)
	if err != nil {
		return err
	}
	if root {
		return ErrRootAccount
	}
	deleted, err := count(ctx, q, "SELECT COUNT(*) FROM users WHERE id = $1 AND deleted_at IS NOT NULL", targetID)
	if err != nil {
		return err
	}
	if deleted != 0 {
		return ErrDeleted
	}
	var targetAdmin int64
	err = q.QueryRowContext(ctx, "SELECT installation_admin FROM users WHERE id = $1", targetID).Scan(&targetAdmin)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if targetAdmin == 1 {
		actorRoot, err := isRootAccount(ctx, q, actorID)
		if err != nil {
			return err
		}
		if !actorRoot {
			return ErrRootAccount
		}
	}
	return nil
}

// SetSuspended suspends or reinstates an account. Open co-editing sockets re-check their access right away.
func (s *AccountStore) SetSuspended(ctx context.Context, actorID, userID id.ID, suspended bool, requestID string,
	now timestamp.Millis) error {
	err := s.setSuspended(ctx, actorID, userID, suspended, requestID, now)
	hooks.RevalidateDocs(nil)
	return err
}

func (s *AccountStore) setSuspended(ctx context.Context, actorID, userID id.ID, suspended bool, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var admin int64
	err = tx.QueryRowContext(ctx, "SELECT installation_admin FROM users WHERE id = $1 AND suspended_at IS NULL",
		actorID).Scan(&admin)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if admin == 0 {
		if err := recordUser(ctx, tx, actorID, "account.suspension_denied", audit.Failure, userID, requestID,
			map[string]any{"reason": "installation_admin_required"}, now); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		return ErrForbidden
	}
	if err := mayManage(ctx, tx, actorID, userID); err != nil {
		return err
	}
	var result sql.Result
	if suspended {
		result, err = tx.ExecContext(ctx, "UPDATE users SET suspended_at = COALESCE(suspended_at, $1), "+
			"version = version + 1, updated_at = $2 WHERE id = $3", now, now, userID)
	} else {
		result, err = tx.ExecContext(ctx, "UPDATE users SET suspended_at = NULL, version = version + 1, "+
			"updated_at = $1 WHERE id = $2", now, userID)
	}
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return err
	} else if changed == 0 {
		return ErrUserNotFound
	}
	action := "account.reinstated"
	if suspended {
		action = "account.suspended"
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET revoked_at = $1 WHERE user_id = $2 "+
			"AND revoked_at IS NULL", now, userID); err != nil {
			return err
		}
	}
	if err := recordUser(ctx, tx, actorID, action, audit.Success, userID, requestID, nil, now); err != nil {
		return err
	}
	return tx.Commit()
}

// ActiveUserCounts are accounts with a signed-in session used in a rolling window. API tokens do not count.
type ActiveUserCounts struct {
	// Used Orbit in the last 24 hours.
	Daily int64 `json:"daily"`
	// Used Orbit in the last 7 days.
	Weekly int64 `json:"weekly"`
	// Used Orbit in the last 30 days.
	Monthly int64 `json:"monthly"`
}

// CountUsers is the accounts on this instance, deleted accounts and workspace agents excluded.
func (s *AccountStore) CountUsers(ctx context.Context) (int64, error) {
	return count(ctx, s.db.Pool(), "SELECT COUNT(*) FROM users WHERE deleted_at IS NULL AND agent = 0")
}

// ActiveUserCounts: accounts, deleted accounts excluded, with a session used in the last 24 hours, 7 and 30 days.
func (s *AccountStore) ActiveUserCounts(ctx context.Context) (ActiveUserCounts, error) {
	const day = int64(24 * 60 * 60 * 1000)
	now, err := databaseNow(ctx, s.db)
	if err != nil {
		return ActiveUserCounts{}, err
	}
	var counts ActiveUserCounts
	err = s.db.Pool().QueryRowContext(ctx, "SELECT "+
		"COUNT(CASE WHEN active.last_active_at >= $1 THEN 1 END) AS daily, "+
		"COUNT(CASE WHEN active.last_active_at >= $2 THEN 1 END) AS weekly, "+
		"COUNT(CASE WHEN active.last_active_at >= $3 THEN 1 END) AS monthly "+
		"FROM (SELECT MAX(sessions.last_activity_at) AS last_active_at "+
		"FROM sessions JOIN users ON users.id = sessions.user_id "+
		"WHERE users.deleted_at IS NULL GROUP BY sessions.user_id) AS active",
		now.Int64()-day, now.Int64()-7*day, now.Int64()-30*day).Scan(&counts.Daily, &counts.Weekly, &counts.Monthly)
	return counts, err
}

// AdminUser is one account as the Admin area lists it.
type AdminUser struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	// The root user: the account created at setup. Nobody can suspend or reset it.
	Root bool `json:"root"`
	// Can open Admin: the root user and the instance admins the root user chose.
	Admin     bool `json:"admin"`
	Suspended bool `json:"suspended"`
	// The person deleted their account: it is anonymized and can never sign in or be reinstated.
	Deleted bool `json:"deleted"`
	// Sign-in asks for an authenticator app code.
	TwoFactor bool             `json:"two_factor"`
	CreatedAt timestamp.Millis `json:"created_at"`
	// The newest session activity, null if the account never signed in.
	LastActiveAt *timestamp.Millis `json:"last_active_at"`
	// Workspaces the account is a member of, deleted workspaces excluded.
	WorkspaceCount int64 `json:"workspace_count"`
}

// escapeLike escapes LIKE wildcards with a backslash.
func escapeLike(value string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
}

// ListUsers is one page of accounts (workspace agents excluded: their workspace manages them): the root user, then instance admins, then everyone else, oldest first.
// search matches part of the display name or email, ignoring case. The cursor is the last user ID of the previous
// page.
func (s *AccountStore) ListUsers(ctx context.Context, search *string, cursor *id.ID, limit uint64) ([]AdminUser,
	*id.ID, error) {
	limit = min(max(limit, 1), 100)
	var pattern *string
	if search != nil {
		if trimmed := strings.TrimSpace(*search); trimmed != "" {
			value := "%" + escapeLike(strings.ToLower(trimmed)) + "%"
			pattern = &value
		}
	}
	var cursorText *string
	if cursor != nil {
		value := cursor.String()
		cursorText = &value
	}
	rows, err := s.db.Pool().QueryContext(ctx, "WITH keyed AS (SELECT users.*, "+
		"CASE WHEN users.id = (SELECT root_user_id FROM installation_state WHERE id = 1) "+
		"THEN 0 ELSE 1 END AS root_rank, "+
		"1 - users.installation_admin AS admin_rank FROM users WHERE users.agent = 0) "+
		"SELECT keyed.id, keyed.email, keyed.display_name, keyed.installation_admin, keyed.suspended_at, "+
		"keyed.deleted_at, keyed.created_at, 1 - keyed.root_rank AS root, "+
		"EXISTS (SELECT 1 FROM user_totp WHERE user_totp.user_id = keyed.id "+
		"AND user_totp.enabled_at IS NOT NULL) AS two_factor, "+
		"(SELECT MAX(sessions.last_activity_at) FROM sessions WHERE sessions.user_id = keyed.id) "+
		"AS last_active_at, "+
		"(SELECT COUNT(*) FROM memberships JOIN workspaces ON workspaces.id = memberships.workspace_id "+
		"WHERE memberships.user_id = keyed.id AND workspaces.deleted_at IS NULL) AS workspace_count "+
		"FROM keyed "+
		`WHERE (CAST($1 AS TEXT) IS NULL OR LOWER(keyed.display_name) LIKE $1 ESCAPE '\' `+
		`OR LOWER(keyed.email) LIKE $1 ESCAPE '\') `+
		"AND (CAST($2 AS TEXT) IS NULL OR (keyed.root_rank, keyed.admin_rank, keyed.created_at, keyed.id) > "+
		"(SELECT root_rank, admin_rank, created_at, id FROM keyed WHERE id = $2)) "+
		"ORDER BY keyed.root_rank, keyed.admin_rank, keyed.created_at, keyed.id LIMIT $3",
		pattern, cursorText, int64(limit+1))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	users := []AdminUser{}
	for rows.Next() {
		var (
			user               AdminUser
			admin, root        int64
			suspended, deleted sql.NullInt64
			lastActive         sql.NullInt64
			twoFactor          db.Flag
			createdAt          int64
		)
		if err := rows.Scan(&user.ID, &user.Email, &user.DisplayName, &admin, &suspended, &deleted, &createdAt,
			&root, &twoFactor, &lastActive, &user.WorkspaceCount); err != nil {
			return nil, nil, err
		}
		user.Root, user.Admin = root == 1, admin == 1
		user.Suspended, user.Deleted = suspended.Valid, deleted.Valid
		user.TwoFactor = bool(twoFactor)
		user.CreatedAt = timestamp.Millis(createdAt)
		if lastActive.Valid {
			at := timestamp.Millis(lastActive.Int64)
			user.LastActiveAt = &at
		}
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *id.ID
	if uint64(len(users)) > limit {
		users = users[:limit]
		if last, err := id.Parse(users[len(users)-1].ID); err == nil {
			next = &last
		}
	}
	return users, next, nil
}

// IssueRecoveryToken stores a one-time recovery token for another account and returns the account's email.
func (s *AccountStore) IssueRecoveryToken(ctx context.Context, actorID, userID id.ID, token string,
	expiresAt timestamp.Millis, requestID string) (string, error) {
	now, err := databaseNow(ctx, s.db)
	if err != nil {
		return "", err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if admin, err := isActiveAdmin(ctx, tx, actorID); err != nil {
		return "", err
	} else if !admin {
		return "", ErrForbidden
	}
	if actorID == userID {
		return "", ErrOwnAccount
	}
	if err := mayManage(ctx, tx, actorID, userID); err != nil {
		return "", err
	}
	var email string
	var suspended sql.NullInt64
	err = tx.QueryRowContext(ctx, "SELECT email, suspended_at FROM users WHERE id = $1", userID).Scan(&email, &suspended)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrUserNotFound
	}
	if err != nil {
		return "", err
	}
	if suspended.Valid {
		return "", ErrSuspended
	}
	if err := identity.InsertRecoveryToken(ctx, tx, userID, token, expiresAt, now); err != nil {
		return "", err
	}
	if err := recordUser(ctx, tx, actorID, "recovery.requested", audit.Success, userID, requestID,
		map[string]any{"issued_by": "admin"}, now); err != nil {
		return "", err
	}
	return email, tx.Commit()
}

// SetInstanceAdmin makes an account an instance admin, or takes that back. Only the root user may, and never for
// the root account.
func (s *AccountStore) SetInstanceAdmin(ctx context.Context, actorID, userID id.ID, admin bool, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	active, err := isActiveAdmin(ctx, tx, actorID)
	if err != nil {
		return err
	}
	if !active {
		return ErrRootRequired
	}
	if root, err := isRootAccount(ctx, tx, actorID); err != nil {
		return err
	} else if !root {
		return ErrRootRequired
	}
	if root, err := isRootAccount(ctx, tx, userID); err != nil {
		return err
	} else if root {
		return ErrRootAccount
	}
	var suspended sql.NullInt64
	err = tx.QueryRowContext(ctx, "SELECT suspended_at FROM users WHERE id = $1", userID).Scan(&suspended)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUserNotFound
	}
	if err != nil {
		return err
	}
	if admin && suspended.Valid {
		return ErrSuspended
	}
	if _, err := tx.ExecContext(ctx, "UPDATE users SET installation_admin = $1, version = version + 1, "+
		"updated_at = $2 WHERE id = $3", flag(admin), now, userID); err != nil {
		return err
	}
	action := "account.admin_revoked"
	if admin {
		action = "account.admin_granted"
	}
	if err := recordUser(ctx, tx, actorID, action, audit.Success, userID, requestID, nil, now); err != nil {
		return err
	}
	return tx.Commit()
}

// ResetTwoFactor turns another account's authenticator app off and returns the account's email.
func (s *AccountStore) ResetTwoFactor(ctx context.Context, actorID, userID id.ID, requestID string) (string, error) {
	now, err := databaseNow(ctx, s.db)
	if err != nil {
		return "", err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if admin, err := isActiveAdmin(ctx, tx, actorID); err != nil {
		return "", err
	} else if !admin {
		return "", ErrForbidden
	}
	if actorID == userID {
		return "", ErrOwnAccount
	}
	if err := mayManage(ctx, tx, actorID, userID); err != nil {
		return "", err
	}
	var email string
	err = tx.QueryRowContext(ctx, "SELECT email FROM users WHERE id = $1", userID).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrUserNotFound
	}
	if err != nil {
		return "", err
	}
	if err := identity.DeleteTwoFactor(ctx, tx, userID); err != nil {
		return "", err
	}
	if err := recordUser(ctx, tx, actorID, "two_factor.disabled", audit.Success, userID, requestID,
		map[string]any{"issued_by": "admin"}, now); err != nil {
		return "", err
	}
	return email, tx.Commit()
}

// ChangeEmail changes an account's email with no link. Any admin may change their own email; for other accounts
// the rules of mayManage apply. Every session of the account is revoked except keepSession.
func (s *AccountStore) ChangeEmail(ctx context.Context, actorID, userID id.ID, email string, keepSession *id.ID,
	requestID string, now timestamp.Millis) (identity.EmailChanged, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return identity.EmailChanged{}, err
	}
	defer tx.Rollback()
	if admin, err := isActiveAdmin(ctx, tx, actorID); err != nil {
		return identity.EmailChanged{}, err
	} else if !admin {
		return identity.EmailChanged{}, ErrForbidden
	}
	if actorID != userID {
		if err := mayManage(ctx, tx, actorID, userID); err != nil {
			return identity.EmailChanged{}, err
		}
	}
	var old string
	err = tx.QueryRowContext(ctx, "SELECT email FROM users WHERE id = $1", userID).Scan(&old)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.EmailChanged{}, ErrUserNotFound
	}
	if err != nil {
		return identity.EmailChanged{}, err
	}
	if identity.NormalizeEmail(email) == identity.NormalizeEmail(old) {
		return identity.EmailChanged{}, ErrSameEmail
	}
	change := identity.EmailChanged{UserID: userID, OldEmail: old, NewEmail: strings.TrimSpace(email)}
	applied, err := identity.ApplyEmailChange(ctx, tx, change, keepSession, &actorID, requestID, now)
	if err != nil {
		return identity.EmailChanged{}, err
	}
	if !applied {
		return identity.EmailChanged{}, ErrEmailTaken
	}
	return change, tx.Commit()
}
