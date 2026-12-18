//go:build js

package platform

import (
	"encoding/json"
	"syscall/js"

	"github.com/coollabsio/orbit/apps/mygo/internal/session"
)

// Native is false in a browser: the Orbit server's session cookie is the session, and no token is kept.
const Native = false

// FixedServer is the page's own origin: the web build is served by (or behind the same origin as) the Orbit
// server it talks to, so its requests are same-origin and carry the session cookie.
func FixedServer() string { return js.Global().Get("location").Get("origin").String() }

func DefaultServer() string { return FixedServer() }

const storageKey = "orbit.mygo.account"

// Store keeps the workspace chosen and the email in localStorage. Token is never stored.
type Store struct{}

func NewStore() *Store { return &Store{} }

func (*Store) Load() (session.Saved, error) {
	var saved session.Saved
	v := js.Global().Get("localStorage").Call("getItem", storageKey)
	if v.Type() == js.TypeString {
		_ = json.Unmarshal([]byte(v.String()), &saved)
	}
	return saved, nil
}

func (*Store) Save(saved session.Saved) error {
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	js.Global().Get("localStorage").Call("setItem", storageKey, string(data))
	return nil
}
