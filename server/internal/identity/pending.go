package identity

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// PendingLifetimeMillis is how long a sign-in waits for its second factor, and a passkey ceremony.
	PendingLifetimeMillis = 5 * 60 * 1000
	// maxPending bounds the entries of one kind (sign-ins that start without an account add rows).
	maxPending = 10_000
	// MaxCodeAttempts is how many wrong codes one sign-in may try.
	MaxCodeAttempts = 5
	// FreshSignInMillis: how long after a sign-in an account without a password may change how it signs in.
	FreshSignInMillis = 10 * 60 * 1000
)

// Pending kinds: the tag of the stored payload_json, written first.
const (
	KindLogin                 = "login"
	KindPasskeyRegistration   = "passkey_registration"
	KindPasskeyLogin          = "passkey_login"
	KindProviderAuthorization = "provider_authorization"
	KindProviderHandoff       = "provider_handoff"
	KindAppSignIn             = "app_sign_in"
	KindPasskeyHandoff        = "passkey_handoff"
	KindProviderLink          = "provider_link"
)

// PendingStore keeps what the server waits on between two requests in auth_pending, so the next request can go
// to any server. A payload is a struct whose first field is `Kind string json:"kind"`.
type PendingStore struct{ db *db.Database }

func NewPendingStore(database *db.Database) *PendingStore { return &PendingStore{db: database} }

func pendingHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func kindOf(payload []byte) string {
	var tagged struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(payload, &tagged)
	return tagged.Kind
}

// Insert keeps payload under a new random token for five minutes; "" when the store is full for its kind.
func (p *PendingStore) Insert(ctx context.Context, payload any) (string, error) {
	return p.InsertFor(ctx, payload, PendingLifetimeMillis)
}

func (p *PendingStore) InsertFor(ctx context.Context, payload any, lifetimeMillis int64) (string, error) {
	encoded, err := jsonx.Marshal(payload)
	if err != nil {
		return "", err
	}
	now := timestamp.Now()
	tx, err := p.db.ImmediateTransaction(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM auth_pending WHERE expires_at <= $1", now); err != nil {
		return "", err
	}
	var count int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM auth_pending WHERE payload_json LIKE $1",
		`{"kind":"`+kindOf(encoded)+`"%`).Scan(&count); err != nil {
		return "", err
	}
	if count >= maxPending {
		return "", nil
	}
	token := GenerateOpaqueToken()
	if _, err := tx.ExecContext(ctx, "INSERT INTO auth_pending (token_hash, expires_at, payload_json) VALUES ($1, $2, $3)",
		pendingHash(token), now.Int64()+lifetimeMillis, string(encoded)); err != nil {
		return "", err
	}
	return token, tx.Commit()
}

// Taken is a pending entry removed from the store.
type Taken struct {
	ExpiresAt timestamp.Millis
	Kind      string
	Payload   []byte
}

// Decode reads the payload into dst; false when it is of another kind or shape (as good as expired).
func (t *Taken) Decode(kind string, dst any) bool {
	return t != nil && t.Kind == kind && json.Unmarshal(t.Payload, dst) == nil
}

// Take removes and returns the entry unless it expired. Each token is good for one try.
func (p *PendingStore) Take(ctx context.Context, token string) (*Taken, error) {
	tx, err := p.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var expires int64
	var payload string
	err = tx.QueryRowContext(ctx, "DELETE FROM auth_pending WHERE token_hash = $1 RETURNING expires_at, payload_json",
		pendingHash(token)).Scan(&expires, &payload)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if errors.Is(err, sql.ErrNoRows) || payload == "" || expires <= timestamp.Now().Int64() {
		return nil, nil
	}
	return &Taken{ExpiresAt: timestamp.FromMillis(expires), Kind: kindOf([]byte(payload)), Payload: []byte(payload)}, nil
}

// Restore puts an entry back under its token with its first expiry, for another try.
func (p *PendingStore) Restore(ctx context.Context, token string, expiresAt timestamp.Millis, payload any) error {
	encoded, err := jsonx.Marshal(payload)
	if err != nil {
		return err
	}
	tx, err := p.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO auth_pending (token_hash, expires_at, payload_json) VALUES ($1, $2, $3) "+
		"ON CONFLICT (token_hash) DO NOTHING", pendingHash(token), expiresAt, string(encoded)); err != nil {
		return err
	}
	return tx.Commit()
}
