// Package platform keeps what the app remembers between launches: the Orbit server and the page's port in the
// app's preferences, and the session token in the system's keychain.
package platform

import (
	"errors"
	"log"
	"os"
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/preferences"
)

const (
	prefsKey  = "orbit.shell"
	secretKey = "session-token"
)

type saved struct {
	Server string `json:"server,omitempty"`
	Port   int    `json:"port,omitempty"`
}

// Store keeps the token in the keychain (Keychain on iOS and macOS, Android's Keystore, the Secret Service on
// Linux). Where there is none (a Linux desktop without a Secret Service), the token stays in memory only and the
// next launch asks to sign in again: it is never written to a plain file.
type Store struct {
	mu       sync.Mutex
	saved    saved
	token    string
	keychain bool
}

// Load reads what the last launch kept. ORBIT_SERVER, when set, is the server of a first launch (development).
func Load(defaultServer string) *Store {
	s := &Store{keychain: true}
	preferences.Get(prefsKey, &s.saved)
	if s.saved.Server == "" {
		s.saved.Server = defaultServer
		if env := os.Getenv("ORBIT_SERVER"); env != "" {
			s.saved.Server = env
		}
	}
	token, err := mygo.Secrets.Get(secretKey)
	switch {
	case err == nil:
		s.token = string(token)
	case errors.Is(err, mygo.ErrSecretNotFound):
	default:
		s.noKeychain(err)
	}
	return s
}

func (s *Store) Server() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saved.Server
}

// SetServer saves the server and ends the session of the old one.
func (s *Store) SetServer(server string) error {
	s.mu.Lock()
	s.saved.Server = server
	err := preferences.Set(prefsKey, s.saved)
	s.mu.Unlock()
	s.SetToken("")
	return err
}

// Port is the page's port of the last launch, 0 at first: the page's storage (localStorage) belongs to its
// origin, port included, so the app keeps it.
func (s *Store) Port() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saved.Port
}

func (s *Store) SetPort(port int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saved.Port != port {
		s.saved.Port = port
		_ = preferences.Set(prefsKey, s.saved)
	}
}

func (s *Store) Token() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

func (s *Store) SetToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if token == s.token {
		return
	}
	s.token = token
	if !s.keychain {
		return
	}
	var err error
	if token == "" {
		if err = mygo.Secrets.Delete(secretKey); errors.Is(err, mygo.ErrSecretNotFound) {
			err = nil
		}
	} else {
		err = mygo.Secrets.Set(secretKey, []byte(token))
	}
	if err != nil {
		s.noKeychain(err)
	}
}

func (s *Store) noKeychain(err error) {
	if s.keychain {
		log.Printf("orbit: no keychain (%v); the session is kept until the app quits", err)
	}
	s.keychain = false
}
