package mailstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// MailKeys holds the workspace data keys (mail_keys). Each workspace has a random 32-byte key, sealed with the app
// key and bound to the workspace (associated data mail-key:<workspace_id>), so a sealed key copied to another
// workspace does not open. Raw messages are sealed with the data key and bound to their receipt
// (mail-raw:<receipt_id>).
type MailKeys struct {
	database *db.Database
	appKey   [32]byte
}

func NewMailKeys(database *db.Database, appKey [32]byte) *MailKeys {
	return &MailKeys{database: database, appKey: appKey}
}

// Current is the newest data key of the workspace and its version; the first call makes version 1. tx is an
// immediate transaction, so two servers cannot both create one.
func (k *MailKeys) Current(ctx context.Context, tx *sql.Tx, workspaceID id.ID) (int64, [32]byte, error) {
	if version, key, found, err := k.newest(ctx, tx, workspaceID); err != nil || found {
		return version, key, err
	}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return 0, key, err
	}
	sealed, err := secretbox.Seal(&k.appKey, []byte(keyAAD(workspaceID)), key[:])
	if err != nil {
		return 0, key, ErrCrypto
	}
	result, err := tx.ExecContext(ctx,
		"INSERT INTO mail_keys (workspace_id, version, key_sealed, created_at) "+
			"VALUES ($1, 1, $2, $3) ON CONFLICT (workspace_id, version) DO NOTHING",
		workspaceID, sealed, timestamp.Now())
	if err != nil {
		return 0, key, err
	}
	if inserted, err := result.RowsAffected(); err != nil {
		return 0, key, err
	} else if inserted == 1 {
		return 1, key, nil
	}
	version, key, found, err := k.newest(ctx, tx, workspaceID)
	if err == nil && !found {
		err = ErrNotFound
	}
	return version, key, err
}

// Get is data key version of the workspace, to open an older receipt.
func (k *MailKeys) Get(ctx context.Context, workspaceID id.ID, version int64) ([32]byte, error) {
	var sealed []byte
	err := k.database.Pool().QueryRowContext(ctx,
		"SELECT key_sealed FROM mail_keys WHERE workspace_id = $1 AND version = $2", workspaceID, version).
		Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return [32]byte{}, ErrNotFound
	}
	if err != nil {
		return [32]byte{}, err
	}
	return k.openKey(workspaceID, sealed)
}

func (k *MailKeys) newest(ctx context.Context, tx *sql.Tx, workspaceID id.ID) (int64, [32]byte, bool, error) {
	var version int64
	var sealed []byte
	err := tx.QueryRowContext(ctx,
		"SELECT version, key_sealed FROM mail_keys WHERE workspace_id = $1 ORDER BY version DESC LIMIT 1",
		workspaceID).Scan(&version, &sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, [32]byte{}, false, nil
	}
	if err != nil {
		return 0, [32]byte{}, false, err
	}
	key, err := k.openKey(workspaceID, sealed)
	return version, key, err == nil, err
}

func (k *MailKeys) openKey(workspaceID id.ID, sealed []byte) ([32]byte, error) {
	var key [32]byte
	opened, err := secretbox.Open(&k.appKey, []byte(keyAAD(workspaceID)), sealed)
	if err != nil || len(opened) != 32 {
		return key, ErrCrypto
	}
	copy(key[:], opened)
	return key, nil
}

func keyAAD(workspaceID id.ID) string { return "mail-key:" + workspaceID.String() }

// ReceiptAAD is the associated data of a receipt's raw message.
func ReceiptAAD(receiptID id.ID) string { return "mail-raw:" + receiptID.String() }

// SealBlob seals a raw message with a workspace data key (ChaCha20-Poly1305, fresh nonce), bound to aad.
func SealBlob(dataKey *[32]byte, aad string, raw []byte) ([]byte, error) {
	sealed, err := secretbox.Seal(dataKey, []byte(aad), raw)
	if err != nil {
		return nil, ErrCrypto
	}
	return sealed, nil
}

// OpenBlob opens a value from SealBlob; it fails for another key, other aad or altered bytes.
func OpenBlob(dataKey *[32]byte, aad string, sealed []byte) ([]byte, error) {
	raw, err := secretbox.Open(dataKey, []byte(aad), sealed)
	if err != nil {
		return nil, ErrCrypto
	}
	return raw, nil
}
