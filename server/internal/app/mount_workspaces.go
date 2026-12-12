package app

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/password"
	"github.com/coollabsio/orbit/server/internal/workspaces"
)

func init() {
	register(func(m *Mount) error {
		store := workspaces.NewStore(m.DB, m.Config.Billing != nil)
		passwords, err := password.NewExecutor(password.NewService(), 2)
		if err != nil {
			return err
		}
		workspaces.Register(m.Router, &workspaces.Routes{
			Auth:         m.Auth,
			Store:        store,
			Mailer:       mailer.New(m.DB, m.Config.AppKey, m.Config.HTTP.PublicOrigin, m.Config.Instance.SMTP),
			RateLimits:   m.Config.RateLimits,
			PublicOrigin: m.Config.HTTP.PublicOrigin,
			Passwords:    passwords,
			Registration: identity.NewThrottler("registration", m.DB),
			Identity:     identity.NewStore(m.DB),
			Uploads:      m.Uploads,
		})
		if m.Uploads != nil && m.BlobStore != nil {
			retention := workspaces.NewRetention(store, m.BlobStore, m.Uploads.Mutations())
			m.MaintenanceStep(WorkspaceRetention, "retention maintenance failed", func(ctx context.Context) error {
				return retention.Run(ctx)
			})
		}
		return nil
	})
}
