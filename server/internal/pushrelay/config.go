package pushrelay

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"os"
	"strings"
)

// Config is the relay configuration, read from the environment.
type Config struct {
	Addr    string
	APNsKey *ecdsa.PrivateKey
	KeyID   string
	TeamID  string
	Topic   string
	// SealKey is the 32-byte root key; HKDF derives the blob and device_key keys from it.
	SealKey    []byte
	TrustProxy bool
	// ClientIPHeader names a header that holds the client IP, set by a proxy in front of the relay
	// (CF-Connecting-IP behind Cloudflare).
	ClientIPHeader string
}

// LoadConfig reads the configuration with getenv (os.Getenv in production). Addr is always set, so a healthcheck
// can use it when the rest is invalid. Errors name the variable but never contain its value.
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{
		Addr:           strings.TrimSpace(getenv("ORBIT_PUSH_RELAY_ADDR")),
		KeyID:          strings.TrimSpace(getenv("ORBIT_APNS_KEY_ID")),
		TeamID:         strings.TrimSpace(getenv("ORBIT_APNS_TEAM_ID")),
		Topic:          strings.TrimSpace(getenv("ORBIT_APNS_TOPIC")),
		TrustProxy:     getenv("ORBIT_PUSH_RELAY_TRUST_PROXY") == "1",
		ClientIPHeader: strings.TrimSpace(getenv("ORBIT_PUSH_RELAY_CLIENT_IP_HEADER")),
	}
	if cfg.Addr == "" {
		cfg.Addr = ":8080"
	}
	if cfg.Topic == "" {
		cfg.Topic = "io.coollabs.orbit"
	}
	var errs []error
	if cfg.KeyID == "" {
		errs = append(errs, errors.New("ORBIT_APNS_KEY_ID is not set"))
	}
	if cfg.TeamID == "" {
		errs = append(errs, errors.New("ORBIT_APNS_TEAM_ID is not set"))
	}

	if key, err := loadAPNsKey(getenv); err != nil {
		errs = append(errs, err)
	} else {
		cfg.APNsKey = key
	}

	seal, err := base64.StdEncoding.DecodeString(strings.TrimSpace(getenv("ORBIT_PUSH_RELAY_SEAL_KEY")))
	if err != nil || len(seal) != 32 {
		errs = append(errs, errors.New("ORBIT_PUSH_RELAY_SEAL_KEY must be base64 of 32 bytes (openssl rand -base64 32)"))
	}
	cfg.SealKey = seal

	return cfg, errors.Join(errs...)
}

// loadAPNsKey reads the .p8 key from ORBIT_APNS_KEY, else from the file ORBIT_APNS_KEY_FILE names.
func loadAPNsKey(getenv func(string) string) (*ecdsa.PrivateKey, error) {
	name, text := "ORBIT_APNS_KEY", getenv("ORBIT_APNS_KEY")
	if text == "" {
		path := getenv("ORBIT_APNS_KEY_FILE")
		if path == "" {
			return nil, errors.New("ORBIT_APNS_KEY or ORBIT_APNS_KEY_FILE is not set")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, errors.New("ORBIT_APNS_KEY_FILE cannot be read")
		}
		name, text = "ORBIT_APNS_KEY_FILE", string(data)
	}
	key, ok := parseP8(text)
	if !ok {
		return nil, errors.New(name + " is not a .p8 key (PKCS#8 P-256 PEM)")
	}
	return key, nil
}

// parseP8 parses an APNs .p8 key (PKCS#8 P-256 PEM). A literal `\n` reads as a newline, for keys in one env line.
func parseP8(text string) (*ecdsa.PrivateKey, bool) {
	text = strings.TrimSpace(strings.ReplaceAll(text, `\n`, "\n"))
	block, rest := pem.Decode([]byte(text))
	if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, false
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, false
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, false
	}
	return key, true
}
