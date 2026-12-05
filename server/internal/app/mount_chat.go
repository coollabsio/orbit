package app

import (
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/config"
)

// Chat: conversations, messages, read state, the live socket, files, emoji, stickers, safety and integrations
// (D6).
func init() {
	register(func(m *Mount) error {
		cfg := m.Config
		services := chat.Services{
			PublicOrigin: cfg.HTTP.PublicOrigin,
			Development:  cfg.Environment == config.EnvironmentDevelopment,
			Mailer:       mailer.New(m.DB, cfg.AppKey, cfg.HTTP.PublicOrigin, cfg.Instance.SMTP),
		}
		if cfg.AppKey != nil {
			services.AppKey = (*[32]byte)(cfg.AppKey)
		}
		chat.Register(m.Router, m.Auth, chat.NewStore(m.DB).WithUploads(m.Uploads), services)
		return nil
	})
}
