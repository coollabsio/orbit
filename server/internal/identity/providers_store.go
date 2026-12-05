package identity

// The identities that link a provider account to an Orbit account, and the decision a provider sign-in makes.

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// ErrProviderRefused matches every *RefusedError (ProviderSignInError::Refused).
var ErrProviderRefused = errors.New("provider sign-in refused")

// SignInRefusal is why a provider sign-in does not sign anyone in.
type SignInRefusal int

const (
	RefusedEmailUnverified SignInRefusal = iota
	RefusedRegistrationClosed
	RefusedIdentityConflict
	RefusedAccountEmailUnverified
	RefusedSuspended
	// RefusedStale: the link or identity changed between the exchange and the session.
	RefusedStale
)

// reason is the `reason` of the failed authentication.login audit event.
func (r SignInRefusal) reason() string {
	return [...]string{"email_unverified", "registration_closed", "identity_conflict", "account_email_unverified",
		"suspended", "stale"}[r]
}

type RefusedError struct{ Refusal SignInRefusal }

func (e *RefusedError) Error() string        { return "provider sign-in refused: " + e.Refusal.reason() }
func (e *RefusedError) Is(target error) bool { return target == ErrProviderRefused }

func refused(r SignInRefusal) error { return &RefusedError{Refusal: r} }

// IdentityChangeError values.
var (
	errIdentityInUse            = errors.New("identity in use")
	errProviderAlreadyConnected = errors.New("provider already connected")
	errIdentityNotConnected     = errors.New("identity not connected")
	errIdentityMismatch         = errors.New("different provider account")
	errLastSignInMethod         = errors.New("last sign-in method")
)

// ConnectedAccount is a row of Account settings → Security → Connected accounts.
type ConnectedAccount struct {
	Provider  instance.Provider `json:"provider"`
	Email     *string           `json:"email"`
	CreatedAt timestamp.Millis  `json:"created_at"`
}

// ProviderAccount is the account a provider sign-in lands on. Link: the identity is not written yet, the
// account's password must come first.
type ProviderAccount struct {
	User User
	Link bool
}

func identityOwner(ctx context.Context, tx *sql.Tx, provider instance.Provider, subject string) (*id.ID, error) {
	var owner id.ID
	err := tx.QueryRowContext(ctx, "SELECT user_id FROM user_identities WHERE provider = $1 AND subject = $2",
		string(provider), subject).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &owner, nil
}

func hasProvider(ctx context.Context, tx *sql.Tx, userID id.ID, provider instance.Provider) (bool, error) {
	var n int64
	err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM user_identities WHERE user_id = $1 AND provider = $2",
		userID, string(provider)).Scan(&n)
	return n > 0, err
}

func insertIdentity(ctx context.Context, tx *sql.Tx, userID id.ID, profile ProviderProfile, via, requestID string,
	now timestamp.Millis) error {
	if _, err := tx.ExecContext(ctx, "INSERT INTO user_identities (provider, subject, user_id, email, created_at) "+
		"VALUES ($1, $2, $3, $4, $5)", string(profile.Provider), profile.Subject, userID, profile.Email, now); err != nil {
		return err
	}
	return global(ctx, tx, &userID, "identity.connected", audit.Success, "user", &userID, requestID,
		map[string]any{"provider": string(profile.Provider), "via": via}, now)
}

// ProviderAccount decides where a provider sign-in lands: the account the identity belongs to, the account with
// the verified email (to link after its password), or a new account when registration is open (or, for OpenID
// Connect, when ORBIT_OIDC_PROVISION is on).
func (s *Store) ProviderAccount(ctx context.Context, profile ProviderProfile, requestID string,
	now timestamp.Millis) (*ProviderAccount, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	owner, err := identityOwner(ctx, tx, profile.Provider, profile.Subject)
	if err != nil {
		return nil, err
	}
	var emailAccount *id.ID
	var emailHasProvider, emailVerified bool
	if owner == nil && profile.VerifiedEmail != nil {
		var userID id.ID
		var verifiedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, "SELECT id, email_verified_at FROM users WHERE normalized_email = $1",
			*profile.VerifiedEmail).Scan(&userID, &verifiedAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return nil, err
		default:
			emailAccount, emailVerified = &userID, verifiedAt.Valid
			if emailHasProvider, err = hasProvider(ctx, tx, userID, profile.Provider); err != nil {
				return nil, err
			}
		}
	}
	registrationOpen := false
	if owner == nil && emailAccount == nil {
		// A first OpenID Connect sign-in may create an account also when registration is closed: the identity
		// provider decides who can sign in.
		if registrationOpen, err = instance.RegistrationOpenIn(ctx, s.db, tx); err != nil {
			return nil, err
		}
		if !registrationOpen && profile.Provider == instance.OIDC {
			if registrationOpen, err = instance.OIDCProvisionIn(ctx, s.db, tx); err != nil {
				return nil, err
			}
		}
	}
	var userID id.ID
	link := false
	switch {
	case owner != nil:
		userID = *owner
	case profile.VerifiedEmail == nil:
		return nil, refused(RefusedEmailUnverified)
	case emailAccount != nil && emailHasProvider:
		return nil, refused(RefusedIdentityConflict)
	case emailAccount != nil && !emailVerified:
		return nil, refused(RefusedAccountEmailUnverified)
	case emailAccount != nil:
		userID, link = *emailAccount, true
	case !registrationOpen:
		return nil, refused(RefusedRegistrationClosed)
	default:
		userID = id.New()
		email := *profile.VerifiedEmail
		if _, err := tx.ExecContext(ctx, "INSERT INTO users (id, email, normalized_email, display_name, password_hash, "+
			"email_verified_at, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)",
			userID, email, email, profile.DisplayName, NoPassword, now, now, now); err != nil {
			return nil, err
		}
		if err := global(ctx, tx, &userID, "account.registered", audit.Success, "user", &userID, requestID,
			map[string]any{"method": string(profile.Provider)}, now); err != nil {
			return nil, err
		}
		if err := insertIdentity(ctx, tx, userID, profile, "sign_up", requestID, now); err != nil {
			return nil, err
		}
	}
	user := User{ID: userID}
	var suspended sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT email, display_name, suspended_at FROM users WHERE id = $1", userID).
		Scan(&user.Email, &user.DisplayName, &suspended); err != nil {
		return nil, err
	}
	if suspended.Valid {
		return nil, refused(RefusedSuspended)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &ProviderAccount{User: user, Link: link}, nil
}

// CreateProviderSessionAudited signs in after a provider step (and the second factor). With link it writes the
// identity first; it refuses when the identity or the account changed since the exchange.
func (s *Store) CreateProviderSessionAudited(ctx context.Context, user User, profile ProviderProfile, link bool,
	requestID string, now timestamp.Millis) (IssuedSession, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return IssuedSession{}, err
	}
	defer tx.Rollback()
	var active int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM users WHERE id = $1 AND suspended_at IS NULL", user.ID).
		Scan(&active); err != nil {
		return IssuedSession{}, err
	}
	if active != 1 {
		return IssuedSession{}, refused(RefusedSuspended)
	}
	owner, err := identityOwner(ctx, tx, profile.Provider, profile.Subject)
	if err != nil {
		return IssuedSession{}, err
	}
	switch {
	case owner != nil && *owner == user.ID:
	case owner == nil && link:
		connected, err := hasProvider(ctx, tx, user.ID, profile.Provider)
		if err != nil {
			return IssuedSession{}, err
		}
		if connected {
			return IssuedSession{}, refused(RefusedIdentityConflict)
		}
		if err := insertIdentity(ctx, tx, user.ID, profile, "sign_in", requestID, now); err != nil {
			return IssuedSession{}, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE users SET email_verified_at = COALESCE(email_verified_at, $1) "+
			"WHERE id = $2", now, user.ID); err != nil {
			return IssuedSession{}, err
		}
	default:
		return IssuedSession{}, refused(RefusedStale)
	}
	issued, err := insertSession(ctx, tx, user.ID, now)
	if err != nil {
		return IssuedSession{}, err
	}
	if err := global(ctx, tx, &user.ID, "authentication.login", audit.Success, "session", &issued.ID, requestID,
		map[string]any{"method": string(profile.Provider)}, now); err != nil {
		return IssuedSession{}, err
	}
	return issued, tx.Commit()
}

// ConnectIdentity connects a provider account from Account settings. Already connected to this account: done.
func (s *Store) ConnectIdentity(ctx context.Context, userID id.ID, profile ProviderProfile, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	owner, err := identityOwner(ctx, tx, profile.Provider, profile.Subject)
	if err != nil {
		return err
	}
	if owner != nil {
		if *owner == userID {
			return nil
		}
		return errIdentityInUse
	}
	connected, err := hasProvider(ctx, tx, userID, profile.Provider)
	if err != nil {
		return err
	}
	if connected {
		return errProviderAlreadyConnected
	}
	if err := insertIdentity(ctx, tx, userID, profile, "settings", requestID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// ConfirmWithProvider marks the session as just confirmed, when the provider account is the one connected.
func (s *Store) ConfirmWithProvider(ctx context.Context, sessionID, userID id.ID, profile ProviderProfile,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	owner, err := identityOwner(ctx, tx, profile.Provider, profile.Subject)
	if err != nil {
		return err
	}
	if owner == nil || *owner != userID {
		return errIdentityMismatch
	}
	result, err := tx.ExecContext(ctx, "UPDATE sessions SET reauthenticated_at = $1 WHERE id = $2 AND user_id = $3 "+
		"AND revoked_at IS NULL", now, sessionID, userID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return err
		}
		return errIdentityMismatch
	}
	if err := global(ctx, tx, &userID, "authentication.reauthenticated", audit.Success, "session", &sessionID,
		requestID, map[string]any{"method": string(profile.Provider)}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// DisconnectIdentity removes the account's identity at provider, unless it is the last way to sign in.
func (s *Store) DisconnectIdentity(ctx context.Context, userID id.ID, provider instance.Provider, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "DELETE FROM user_identities WHERE user_id = $1 AND provider = $2",
		userID, string(provider))
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		if err != nil {
			return err
		}
		return errIdentityNotConnected
	}
	methods, err := SignInMethods(ctx, tx, userID)
	if err != nil {
		return err
	}
	if methods == 0 {
		return errLastSignInMethod
	}
	if err := global(ctx, tx, &userID, "identity.disconnected", audit.Success, "user", &userID, requestID,
		map[string]any{"provider": string(provider)}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// ConnectedAccounts lists the account's provider identities by provider name.
func (s *Store) ConnectedAccounts(ctx context.Context, userID id.ID) ([]ConnectedAccount, error) {
	rows, err := s.pool().QueryContext(ctx, "SELECT provider, email, created_at FROM user_identities "+
		"WHERE user_id = $1 ORDER BY provider", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	accounts := []ConnectedAccount{}
	for rows.Next() {
		var name string
		var account ConnectedAccount
		if err := rows.Scan(&name, &account.Email, &account.CreatedAt); err != nil {
			return nil, err
		}
		provider, ok := instance.ParseProvider(name)
		if !ok {
			return nil, errors.New("unknown sign-in provider")
		}
		account.Provider = provider
		accounts = append(accounts, account)
	}
	return accounts, rows.Err()
}
