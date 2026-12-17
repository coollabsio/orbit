package app

import "github.com/coollabsio/orbit/server/internal/assistant"

func init() {
	register(func(m *Mount) error {
		settings := assistant.NewSettings(m.DB, m.Config.AppKey)
		assistant.RegisterSettings(m.Router, m.Auth, settings)
		return nil
	})
}
