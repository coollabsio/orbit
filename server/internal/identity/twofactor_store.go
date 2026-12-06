package identity

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/hkdf"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// RecoveryCodeCount is how many recovery codes a user gets at a time.
const RecoveryCodeCount = 10

// TwoFactorStatus is what the Security page shows about two-factor sign-in.
type TwoFactorStatus struct {
	TOTPEnabled       bool  `json:"totp_enabled"`
	RecoveryCodesLeft int64 `json:"recovery_codes_left"`
}

// StoredTOTP is the account's encrypted authenticator app secret.
type StoredTOTP struct {
	Secret       []byte
	Enabled      bool
	LastUsedStep int64
}

// RecoveryCodeKey hashes recovery codes with HMAC-SHA256 under a subkey of the app key.
type RecoveryCodeKey []byte

func NewRecoveryCodeKey(appKey *[32]byte) RecoveryCodeKey {
	key := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha256.New, appKey[:], nil, []byte("orbit recovery code v1")), key); err != nil {
		panic(err)
	}
	return key
}

func (k RecoveryCodeKey) hash(code string) []byte {
	mac := hmac.New(sha256.New, k)
	mac.Write([]byte(normalizedRecoveryCode(code)))
	return mac.Sum(nil)
}

func normalizedRecoveryCode(code string) string {
	var b strings.Builder
	for _, c := range code {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z':
			b.WriteRune(c)
		case c >= 'A' && c <= 'Z':
			b.WriteRune(c + 'a' - 'A')
		}
	}
	return b.String()
}

// newRecoveryCodes: ten codes like `k3x9p-7mq2d` from Crockford base32.
func newRecoveryCodes() []string {
	const alphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	codes := make([]string, 0, RecoveryCodeCount)
	for range RecoveryCodeCount {
		bytes, _ := base64.RawURLEncoding.DecodeString(GenerateOpaqueToken())
		chars := make([]byte, 10)
		for i := range chars {
			chars[i] = alphabet[int(bytes[i])%len(alphabet)]
		}
		codes = append(codes, string(chars[:5])+"-"+string(chars[5:]))
	}
	return codes
}

func (s *Store) TwoFactorStatus(ctx context.Context, userID id.ID) (TwoFactorStatus, error) {
	var st TwoFactorStatus
	var enabled db.Flag
	err := s.pool().QueryRowContext(ctx, "SELECT "+
		"EXISTS (SELECT 1 FROM user_totp WHERE user_id = $1 AND enabled_at IS NOT NULL) AS totp_enabled, "+
		"(SELECT COUNT(*) FROM user_recovery_codes WHERE user_id = $1) AS recovery_codes_left", userID).
		Scan(&enabled, &st.RecoveryCodesLeft)
	st.TOTPEnabled = bool(enabled)
	return st, err
}

func (s *Store) TOTP(ctx context.Context, userID id.ID) (*StoredTOTP, error) {
	var t StoredTOTP
	var enabled sql.NullInt64
	err := s.pool().QueryRowContext(ctx, "SELECT secret, enabled_at, last_used_step FROM user_totp WHERE user_id = $1",
		userID).Scan(&t.Secret, &enabled, &t.LastUsedStep)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.Enabled = enabled.Valid
	return &t, nil
}

// BeginTOTPSetup saves a new (encrypted) secret; false while the app is on.
func (s *Store) BeginTOTPSetup(ctx context.Context, userID id.ID, encryptedSecret []byte, now timestamp.Millis) (bool, error) {
	result, err := s.pool().ExecContext(ctx, "INSERT INTO user_totp (user_id, secret, created_at) VALUES ($1, $2, $3) "+
		"ON CONFLICT (user_id) DO UPDATE SET secret = $2, created_at = $3, last_used_step = 0 "+
		"WHERE user_totp.enabled_at IS NULL", userID, encryptedSecret, now)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func replaceRecoveryCodes(ctx context.Context, tx *sql.Tx, userID id.ID, key RecoveryCodeKey, now timestamp.Millis) ([]string, error) {
	if _, err := tx.ExecContext(ctx, "DELETE FROM user_recovery_codes WHERE user_id = $1", userID); err != nil {
		return nil, err
	}
	codes := newRecoveryCodes()
	for _, code := range codes {
		if _, err := tx.ExecContext(ctx, "INSERT INTO user_recovery_codes (user_id, code_hash, created_at) VALUES ($1, $2, $3)",
			userID, key.hash(code), now); err != nil {
			return nil, err
		}
	}
	return codes, nil
}

// EnableTOTP turns the app on after the first good code; nil when setup was not started or it is already on.
func (s *Store) EnableTOTP(ctx context.Context, userID id.ID, step int64, key RecoveryCodeKey, requestID string,
	now timestamp.Millis) ([]string, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE user_totp SET enabled_at = $1, last_used_step = $2 "+
		"WHERE user_id = $3 AND enabled_at IS NULL", now, step, userID)
	if err != nil {
		return nil, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return nil, err
	}
	codes, err := replaceRecoveryCodes(ctx, tx, userID, key, now)
	if err != nil {
		return nil, err
	}
	if err := global(ctx, tx, &userID, "two_factor.enabled", audit.Success, "user", &userID, requestID, empty(), now); err != nil {
		return nil, err
	}
	return codes, tx.Commit()
}

// UseTOTPStep records that a code for step was used; false when this step or a newer one was accepted before.
func (s *Store) UseTOTPStep(ctx context.Context, userID id.ID, step int64) (bool, error) {
	result, err := s.pool().ExecContext(ctx, "UPDATE user_totp SET last_used_step = $1 "+
		"WHERE user_id = $2 AND enabled_at IS NOT NULL AND last_used_step < $3", step, userID, step)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// UseRecoveryCode deletes the code if the account has it (HMAC or the older plain SHA-256 hash).
func (s *Store) UseRecoveryCode(ctx context.Context, userID id.ID, code string, key RecoveryCodeKey, requestID string,
	now timestamp.Millis) (bool, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "DELETE FROM user_recovery_codes WHERE user_id = $1 AND code_hash IN ($2, $3)",
		userID, key.hash(code), tokenHash(normalizedRecoveryCode(code)))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 1 {
		if err := global(ctx, tx, &userID, "two_factor.recovery_code_used", audit.Success, "user", &userID, requestID,
			empty(), now); err != nil {
			return false, err
		}
	}
	return n == 1, tx.Commit()
}

// RegenerateRecoveryCodes replaces the codes of an account with the app on; nil when it is off.
func (s *Store) RegenerateRecoveryCodes(ctx context.Context, userID id.ID, key RecoveryCodeKey, requestID string,
	now timestamp.Millis) ([]string, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var enabled int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM user_totp WHERE user_id = $1 AND enabled_at IS NOT NULL",
		userID).Scan(&enabled); err != nil {
		return nil, err
	}
	if enabled == 0 {
		return nil, nil
	}
	codes, err := replaceRecoveryCodes(ctx, tx, userID, key, now)
	if err != nil {
		return nil, err
	}
	if err := global(ctx, tx, &userID, "two_factor.recovery_codes_replaced", audit.Success, "user", &userID, requestID,
		empty(), now); err != nil {
		return nil, err
	}
	return codes, tx.Commit()
}

// DeleteTwoFactor removes the app and the recovery codes.
func DeleteTwoFactor(ctx context.Context, tx *sql.Tx, userID id.ID) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM user_totp WHERE user_id = $1", userID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM user_recovery_codes WHERE user_id = $1", userID)
	return err
}

func (s *Store) DisableTOTP(ctx context.Context, userID id.ID, requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := DeleteTwoFactor(ctx, tx, userID); err != nil {
		return err
	}
	if err := global(ctx, tx, &userID, "two_factor.disabled", audit.Success, "user", &userID, requestID, empty(), now); err != nil {
		return err
	}
	return tx.Commit()
}

// ---- TOTP (totp-rs: SHA-1, 6 digits, 30 s, one step of skew) -----------------------------------------------

var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)

func totpCode(secret []byte, counter uint64) string {
	mac := hmac.New(sha1.New, secret)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	value := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", value%1_000_000)
}

// totpCheck is the time step (counter) code is right for at unix second now, within one step of skew.
func totpCheck(secret []byte, code string, now uint64) (uint64, bool) {
	if len(code) != 6 {
		return 0, false
	}
	for _, c := range code {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	origin := now / 30
	start := origin
	if start > 0 {
		start--
	}
	for counter := start; counter <= origin+1; counter++ {
		if hmac.Equal([]byte(totpCode(secret, counter)), []byte(code)) {
			return counter, true
		}
	}
	return 0, false
}

// totpURL is totp-rs to_url with issuer Orbit and the account name without colons.
func totpURL(secretBase32, email string) string {
	encode := func(s string) string {
		var b strings.Builder
		for _, c := range []byte(s) {
			if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
				b.WriteByte(c)
			} else {
				fmt.Fprintf(&b, "%%%02X", c)
			}
		}
		return b.String()
	}
	account := strings.ReplaceAll(email, ":", "")
	return "otpauth://totp/Orbit:" + encode(account) + "?secret=" + secretBase32 + "&issuer=Orbit"
}
