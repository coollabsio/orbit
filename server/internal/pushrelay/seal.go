package pushrelay

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

// Environment is the APNs environment a device token belongs to: sandbox for development builds, production for
// the App Store and TestFlight.
type Environment string

const (
	Production Environment = "production"
	Sandbox    Environment = "sandbox"
)

func (e Environment) valid() bool { return e == Production || e == Sandbox }

// Device is an opened device blob.
type Device struct {
	// Lowercase hex.
	Token       string
	Environment Environment
}

// sealedDevice is the blob plaintext. The field names are the wire format: do not rename.
type sealedDevice struct {
	T string      `json:"t"`
	E Environment `json:"e"`
}

var errBadDevice = errors.New("invalid device blob")

// Sealer seals and opens device blobs (base64url of nonce || AES-256-GCM ciphertext) and makes device keys.
type Sealer struct {
	aead         cipher.AEAD
	deviceKeyKey []byte
}

// NewSealer returns a Sealer for the 32-byte root key. HKDF-SHA256 derives one subkey for blobs and one for
// device keys, so neither key can be found from the other's output.
func NewSealer(root []byte) (*Sealer, error) {
	if len(root) != 32 {
		return nil, errors.New("seal key must be 32 bytes")
	}
	sealKey, err := hkdf.Key(sha256.New, root, nil, "orbit push relay seal", 32)
	if err != nil {
		return nil, err
	}
	deviceKeyKey, err := hkdf.Key(sha256.New, root, nil, "orbit push relay device key", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(sealKey)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Sealer{aead: aead, deviceKeyKey: deviceKeyKey}, nil
}

// Seal returns the blob for d. A random nonce makes each blob of one device different.
func (s *Sealer) Seal(d Device) (string, error) {
	plain, err := json.Marshal(sealedDevice{T: d.Token, E: d.Environment})
	if err != nil {
		return "", err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(s.aead.Seal(nonce, nonce, plain, nil)), nil
}

// Open returns the device in blob, or an error when the blob is malformed, changed or sealed with another key.
func (s *Sealer) Open(blob string) (Device, error) {
	raw, err := base64.RawURLEncoding.DecodeString(blob)
	n := s.aead.NonceSize()
	if err != nil || len(raw) < n+s.aead.Overhead() {
		return Device{}, errBadDevice
	}
	plain, err := s.aead.Open(nil, raw[:n], raw[n:], nil)
	if err != nil {
		return Device{}, errBadDevice
	}
	var sd sealedDevice
	if json.Unmarshal(plain, &sd) != nil || !validToken(sd.T) || !sd.E.valid() {
		return Device{}, errBadDevice
	}
	return Device{Token: sd.T, Environment: sd.E}, nil
}

// DeviceKey is the lowercase hex HMAC-SHA256 of the environment and the token: the same for every registration of
// one token, and no server can test a guessed token against it.
func (s *Sealer) DeviceKey(d Device) string {
	mac := hmac.New(sha256.New, s.deviceKeyKey)
	mac.Write([]byte(string(d.Environment) + ":" + d.Token))
	return hex.EncodeToString(mac.Sum(nil))
}

// parseToken returns the token in lowercase; ok is false when it is not 16 to 200 hex characters of even length.
func parseToken(token string) (string, bool) {
	token = strings.ToLower(strings.TrimSpace(token))
	return token, validToken(token)
}

func validToken(t string) bool {
	if len(t) < 16 || len(t) > 200 || len(t)%2 != 0 {
		return false
	}
	for i := 0; i < len(t); i++ {
		if c := t[i]; !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}
