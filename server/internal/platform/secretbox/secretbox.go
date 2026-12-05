// Package secretbox keeps secrets at rest: ChaCha20-Poly1305 under the server's
// app key (ORBIT_APP_KEY). The stored value is nonce (12 bytes) || ciphertext. Seal also binds associated data,
// so a sealed value cannot be moved to another row (mail keys, mail messages, DKIM keys).
package secretbox

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/coollabsio/orbit/server/internal/platform/config"
)

// ErrOpen is every failure to decrypt: another key, other associated data, altered or short bytes.
var ErrOpen = errors.New("secret cannot be decrypted")

// nonce plus tag: the shortest sealed value.
const minSealed = chacha20poly1305.NonceSize + chacha20poly1305.Overhead

// EncryptSecret encrypts value with a fresh random nonce and no associated data.
func EncryptSecret(key *[32]byte, value string) ([]byte, error) {
	return Seal(key, nil, []byte(value))
}

// DecryptSecret decrypts a value from EncryptSecret; it fails for another key, altered bytes or non-UTF-8 text.
func DecryptSecret(key *[32]byte, value []byte) (string, error) {
	plain, err := Open(key, nil, value)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(plain) {
		return "", ErrOpen
	}
	return string(plain), nil
}

// Seal encrypts plaintext with a fresh random nonce, bound to aad.
func Seal(key *[32]byte, aad, plaintext []byte) ([]byte, error) {
	aead, err := chacha20poly1305.New(key[:])
	if err != nil {
		return nil, err
	}
	out := make([]byte, chacha20poly1305.NonceSize, minSealed+len(plaintext))
	if _, err := rand.Read(out); err != nil {
		return nil, err
	}
	return aead.Seal(out, out, plaintext, aad), nil
}

// Open decrypts a value from Seal; it fails for another key, other associated data or altered bytes.
func Open(key *[32]byte, aad, sealed []byte) ([]byte, error) {
	if len(sealed) < minSealed {
		return nil, ErrOpen
	}
	aead, err := chacha20poly1305.New(key[:])
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, sealed[:chacha20poly1305.NonceSize], sealed[chacha20poly1305.NonceSize:], aad)
	if err != nil {
		return nil, ErrOpen
	}
	return plain, nil
}

// CheckOldAppKeyFile: older versions created an app.key file beside the SQLite database when no key was
// configured. If it is still there, ORBIT_APP_KEY must hold the same key, or every saved secret becomes
// unreadable.
func CheckOldAppKeyFile(key config.AppKey, databasePath string) error {
	path := filepath.Join(filepath.Dir(databasePath), "app.key")
	contents, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s could not be read: %w", path, unwrapPathError(err))
	}
	if old, ok := config.ParseAppKey(strings.TrimSpace(string(contents))); ok && old == key {
		return nil
	}
	return fmt.Errorf("ORBIT_APP_KEY differs from the key in %[1]s, which encrypted the saved secrets. Set "+
		"ORBIT_APP_KEY to the contents of %[1]s, or delete the file if you will enter the secrets again", path)
}

func unwrapPathError(err error) error {
	var pathError *os.PathError
	if errors.As(err, &pathError) {
		return pathError.Err
	}
	return err
}
