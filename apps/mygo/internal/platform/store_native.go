//go:build !js

package platform

import (
	"errors"
	"log"
	"os"
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/preferences"

	"github.com/coollabsio/orbit/apps/mygo/internal/session"
)

// Native is true in the phone and desktop apps, which hold a bearer token; false in a browser.
const Native = true

// FixedServer is the only server the app may use, or "" when the user types one. ORBIT_SERVER fills in the
// sign-in form of a development build instead (see DefaultServer).
func FixedServer() string { return "" }

// DefaultServer is what the server field starts with on a first launch.
func DefaultServer() string { return os.Getenv("ORBIT_SERVER") }

const (
	prefsKey  = "orbit.account"
	secretKey = "session-token"
)

// Store keeps the server, workspace and email in the app's preferences, and the session token in the system's
// keychain (Keychain on iOS and macOS, Android's Keystore, the Secret Service on Linux). Where the keychain is
// missing (a Linux desktop without a Secret Service), the token stays in memory only and the next launch asks to
// sign in again: it is never written to a plain file.
type Store struct {
	mu        sync.Mutex
	memToken  string
	keychain  bool
	triedOnce bool
}

func NewStore() *Store { return &Store{keychain: true} }

func (s *Store) Load() (session.Saved, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var saved session.Saved
	preferences.Get(prefsKey, &saved)
	if s.keychain {
		token, err := mygo.Secrets.Get(secretKey)
		switch {
		case err == nil:
			saved.Token = string(token)
		case errors.Is(err, mygo.ErrSecretNotFound):
		default:
			s.noKeychain(err)
			saved.Token = s.memToken
		}
	} else {
		saved.Token = s.memToken
	}
	return saved, nil
}

func (s *Store) Save(saved session.Saved) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.memToken = saved.Token
	if s.keychain {
		var err error
		if saved.Token == "" {
			err = mygo.Secrets.Delete(secretKey)
			if errors.Is(err, mygo.ErrSecretNotFound) {
				err = nil
			}
		} else {
			err = mygo.Secrets.Set(secretKey, []byte(saved.Token))
		}
		if err != nil {
			s.noKeychain(err)
		}
	}
	return preferences.Set(prefsKey, saved)
}

func (s *Store) noKeychain(err error) {
	if !s.triedOnce {
		log.Printf("orbit: no keychain (%v); the session is kept until the app quits", err)
	}
	s.triedOnce = true
	s.keychain = false
}
