package github

// Each member's GitHub App user token, stored encrypted and renewed shortly before it expires. A
// refresh token works once, so two servers that renew at the same time race: the loser finds the winner's new
// token in the row.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// renewBeforeMS: renew this long before the access token expires.
	renewBeforeMS = 5 * 60 * 1000
	// How long a refresh loser waits for the winner's row (polls × interval).
	racePolls        = 15
	racePollInterval = 100 * time.Millisecond
)

// The TokenError variants without data. TokenError::Github is a *Error; TokenError::Database is any other error.
var (
	// ErrNotConnected: the member never connected GitHub (or disconnected).
	ErrNotConnected = errors.New("GitHub is not connected")
	// ErrBroken: GitHub no longer accepts the connection; the member must connect again.
	ErrBroken = errors.New("GitHub connection is broken")
	// ErrAppMissing: the workspace has no GitHub App.
	ErrAppMissing = errors.New("the workspace has no GitHub App")
	// ErrNeedsRecreate: the workspace's app is from before PR review: it has no OAuth client.
	ErrNeedsRecreate = errors.New("the workspace's GitHub App has no OAuth client")
	errNoKey         = errors.New("app key missing")
)

// TokenAPI is TokenError::into_api.
func TokenAPI(err error) *httpx.Error {
	conflict := func(code, title, detail string) *httpx.Error {
		return Problem(http.StatusConflict, code, title, detail)
	}
	switch {
	case errors.Is(err, ErrNotConnected):
		return conflict("github_not_connected", "Connect GitHub",
			"Connect your GitHub account to use pull requests in Orbit.")
	case errors.Is(err, ErrBroken):
		return conflict("github_reconnect", "Reconnect GitHub",
			"GitHub no longer accepts your connection. Connect GitHub again.")
	case errors.Is(err, ErrAppMissing):
		return conflict("github_app_missing", "No GitHub App",
			"This workspace has no GitHub App. Ask an admin to add one.")
	case errors.Is(err, ErrNeedsRecreate):
		return conflict("github_app_recreate", "Upgrade the GitHub App",
			"This workspace's GitHub App is from an older Orbit version. Ask an admin to upgrade it.")
	}
	return APIError(err)
}

// UserToken is a usable token and the GitHub account it belongs to.
type UserToken struct {
	Token        string
	GithubUserID int64
	Login        string
}

// Service is what the GitHub code needs: the database, the app key, the client and the
// public origin, with this process's refresh locks.
type Service struct {
	DB *db.Database
	// Key is the app key; nil when the server has none.
	Key          *[32]byte
	Client       *Client
	PublicOrigin string

	mu    sync.Mutex
	locks map[[2]id.ID]*refreshLock
}

type refreshLock struct {
	sync.Mutex
	users int
}

func NewService(database *db.Database, key *[32]byte, client *Client, publicOrigin string) *Service {
	return &Service{DB: database, Key: key, Client: client, PublicOrigin: publicOrigin,
		locks: map[[2]id.ID]*refreshLock{}}
}

// refreshLock takes the lock of (workspace, user); the returned function releases it. A lock nobody holds or waits
// for is dropped, so the map does not keep one for every member who ever refreshed.
func (s *Service) refreshLock(workspace, user id.ID) func() {
	key := [2]id.ID{workspace, user}
	s.mu.Lock()
	lock := s.locks[key]
	if lock == nil {
		lock = &refreshLock{}
		s.locks[key] = lock
	}
	lock.users++
	s.mu.Unlock()
	lock.Lock()
	return func() {
		lock.Unlock()
		s.mu.Lock()
		lock.users--
		if lock.users == 0 {
			delete(s.locks, key)
		}
		s.mu.Unlock()
	}
}

// AppClient is the workspace app's OAuth client, decrypted.
type AppClient struct {
	ClientID     string
	ClientSecret string
	// CallbackOrigin is where the app's OAuth callback URL lives.
	CallbackOrigin *string
}

// AppClient is app_client: ErrAppMissing, ErrNeedsRecreate, or a database error.
func (s *Service) AppClient(ctx context.Context, workspace id.ID) (*AppClient, error) {
	var (
		clientID, callbackOrigin *string
		secret                   []byte
	)
	err := s.DB.Pool().QueryRowContext(ctx, "SELECT client_id, client_secret_encrypted, callback_origin FROM github_apps "+
		"WHERE workspace_id = $1", workspace.String()).Scan(&clientID, &secret, &callbackOrigin)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAppMissing
	}
	if err != nil {
		return nil, err
	}
	if clientID == nil || secret == nil {
		return nil, ErrNeedsRecreate
	}
	if s.Key == nil {
		return nil, errNoKey
	}
	clientSecret, err := secretbox.DecryptSecret(s.Key, secret)
	if err != nil {
		return nil, ErrNeedsRecreate
	}
	return &AppClient{ClientID: *clientID, ClientSecret: clientSecret, CallbackOrigin: callbackOrigin}, nil
}

type stored struct {
	token            UserToken
	accessExpiresAt  *int64
	refresh          []byte
	refreshExpiresAt *int64
	broken           bool
}

func (s *stored) fresh(now int64) bool {
	return s.accessExpiresAt == nil || *s.accessExpiresAt-renewBeforeMS > now
}

func (s *Service) load(ctx context.Context, workspace, user id.ID) (*stored, error) {
	var (
		row    stored
		access []byte
		broken int64
	)
	err := s.DB.Pool().QueryRowContext(ctx, "SELECT github_user_id, login, access_token_encrypted, access_expires_at, "+
		"refresh_token_encrypted, refresh_expires_at, broken FROM github_user_connections WHERE workspace_id = $1 "+
		"AND user_id = $2", workspace.String(), user.String()).Scan(&row.token.GithubUserID, &row.token.Login, &access,
		&row.accessExpiresAt, &row.refresh, &row.refreshExpiresAt, &broken)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	token, err := secretbox.DecryptSecret(s.Key, access)
	if err != nil {
		return nil, ErrBroken
	}
	row.token.Token = token
	row.broken = broken != 0
	return &row, nil
}

// nullableBytes binds an Option<Vec<u8>>: NULL for nil.
func nullableBytes(value []byte) any {
	if value == nil {
		return nil
	}
	return value
}

// UserToken is user_token: the member's GitHub token, renewed when it expires within five minutes.
func (s *Service) UserToken(ctx context.Context, workspace, user id.ID) (*UserToken, error) {
	client, err := s.AppClient(ctx, workspace)
	if err != nil {
		return nil, err
	}
	if s.Key == nil {
		return nil, errNoKey
	}
	current, err := s.load(ctx, workspace, user)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, ErrNotConnected
	}
	if current.broken {
		return nil, ErrBroken
	}
	if current.fresh(timestamp.Now().Int64()) {
		return &current.token, nil
	}
	// One refresh at a time in this process; another server may still race (handled below).
	unlock := s.refreshLock(workspace, user)
	defer unlock()
	current, err = s.load(ctx, workspace, user)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, ErrNotConnected
	}
	if current.broken {
		return nil, ErrBroken
	}
	now := timestamp.Now().Int64()
	if current.fresh(now) {
		return &current.token, nil
	}
	old := current.refresh
	if old == nil || (current.refreshExpiresAt != nil && *current.refreshExpiresAt <= now) {
		if err := s.markBrokenIf(ctx, workspace, user, old); err != nil {
			return nil, err
		}
		return nil, ErrBroken
	}
	refresh, err := secretbox.DecryptSecret(s.Key, old)
	if err != nil {
		return nil, ErrBroken
	}
	tokens, err := s.Client.OAuthToken(ctx, [][2]string{
		{"grant_type", "refresh_token"},
		{"client_id", client.ClientID},
		{"client_secret", client.ClientSecret},
		{"refresh_token", refresh},
	})
	switch {
	case err == nil:
		now := timestamp.Now().Int64()
		access, err := secretbox.EncryptSecret(s.Key, tokens.AccessToken)
		if err != nil {
			return nil, err
		}
		var newRefresh []byte
		if tokens.RefreshToken != nil {
			if newRefresh, err = secretbox.EncryptSecret(s.Key, *tokens.RefreshToken); err != nil {
				return nil, err
			}
		}
		tx, err := s.DB.ImmediateTransaction(ctx)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		result, err := tx.ExecContext(ctx, "UPDATE github_user_connections SET access_token_encrypted = $1, "+
			"access_expires_at = $2, refresh_token_encrypted = $3, refresh_expires_at = $4, broken = 0, updated_at = $5 "+
			"WHERE workspace_id = $6 AND user_id = $7 AND refresh_token_encrypted IS NOT DISTINCT FROM $8",
			access, expiry(now, tokens.ExpiresIn), nullableBytes(newRefresh), expiry(now, tokens.RefreshTokenExpiresIn),
			now, workspace.String(), user.String(), nullableBytes(old))
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		if updated, _ := result.RowsAffected(); updated == 1 {
			token := current.token
			token.Token = tokens.AccessToken
			return &token, nil
		}
		// The row changed under us: someone else renewed or disconnected. Use what is there now.
		return s.winner(ctx, workspace, user, old)
	case IsKind(err, Unauthorized):
		// GitHub refused our refresh token: another server may have used it a moment ago.
		token, err := s.winner(ctx, workspace, user, old)
		if errors.Is(err, ErrBroken) {
			if err := s.markBrokenIf(ctx, workspace, user, old); err != nil {
				return nil, err
			}
			return nil, ErrBroken
		}
		return token, err
	default:
		// GitHub unreachable or refusing the app: keep the connection; the caller fails this once.
		return nil, err
	}
}

// expiry is now + seconds × 1000, or NULL.
func expiry(now int64, seconds *int64) any {
	if seconds == nil {
		return nil
	}
	return now + *seconds*1000
}

// winner waits briefly for another server's renewal to appear (a changed refresh token) and returns its token.
func (s *Service) winner(ctx context.Context, workspace, user id.ID, old []byte) (*UserToken, error) {
	for range racePolls {
		current, err := s.load(ctx, workspace, user)
		if err != nil {
			return nil, err
		}
		if current == nil {
			return nil, ErrNotConnected
		}
		if !sameOption(current.refresh, old) && !current.broken {
			return &current.token, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(racePollInterval):
		}
	}
	return nil, ErrBroken
}

// sameOption compares two Option<Vec<u8>> (nil is None).
func sameOption(a, b []byte) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return bytes.Equal(a, b)
}

func (s *Service) markBrokenIf(ctx context.Context, workspace, user id.ID, old []byte) error {
	tx, err := s.DB.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE github_user_connections SET broken = 1, updated_at = $1 "+
		"WHERE workspace_id = $2 AND user_id = $3 AND refresh_token_encrypted IS NOT DISTINCT FROM $4",
		timestamp.Now().Int64(), workspace.String(), user.String(), nullableBytes(old)); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkBroken is mark_broken: marks the connection broken after GitHub answered 401 to token. It does nothing when
// the connection holds another token by now (renewed meanwhile): GitHub revokes the old access token on renewal.
func (s *Service) MarkBroken(ctx context.Context, workspace, user id.ID, token string) error {
	if s.Key == nil {
		return errNoKey
	}
	tx, err := s.DB.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current []byte
	err = tx.QueryRowContext(ctx, "SELECT access_token_encrypted FROM github_user_connections WHERE workspace_id = $1 "+
		"AND user_id = $2", workspace.String(), user.String()).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if plain, err := secretbox.DecryptSecret(s.Key, current); err != nil || plain != token {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE github_user_connections SET broken = 1, updated_at = $1 "+
		"WHERE workspace_id = $2 AND user_id = $3 AND access_token_encrypted = $4",
		timestamp.Now().Int64(), workspace.String(), user.String(), current); err != nil {
		return err
	}
	return tx.Commit()
}
