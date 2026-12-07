package app

import (
	"github.com/coollabsio/orbit/server/internal/calls"
)

// Calls: Admin → Calls. The call routes are in the chat mount; TURN and the SFU start here.
func init() {
	register(func(m *Mount) error {
		var appKey *[32]byte
		if m.Config.AppKey != nil {
			key := [32]byte(*m.Config.AppKey)
			appKey = &key
		}
		calls.Register(m.Router, m.Auth, m.DB, appKey)
		return nil
	})
}
