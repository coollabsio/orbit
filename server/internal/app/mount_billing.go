package app

import (
	"context"
	"log/slog"

	"github.com/coollabsio/orbit/server/internal/billing"
	"github.com/coollabsio/orbit/server/internal/instance"
)

// Orbit Cloud billing (D1): the routes, the read-only guard, the hooks and the Stripe jobs. A self-hosted server
// (no ORBIT_CLOUD) mounts none of it.
func init() {
	register(func(m *Mount) error {
		if m.Config.Billing == nil {
			return nil
		}
		b := billing.New(*m.Config.Billing, m.DB, m.Jobs, m.Config.HTTP.PublicOrigin)
		billing.Register(m.Router, m.Auth, b)
		m.Wrap(billing.MethodNotAllowed)
		m.Wrap(b.Guard(m.Auth))
		b.SetHooks()
		for _, job := range b.Jobs() {
			if err := m.Job(job.Kind, job.Handler); err != nil {
				return err
			}
		}
		m.Startup("billing mail warning", func(ctx context.Context) error {
			settings, err := instance.NewStore(m.DB).Get(ctx)
			if err != nil {
				return err
			}
			if settings.SMTP == nil {
				slog.Warn("Orbit Cloud has no mail server: email change, invitations by email, password reset and " +
					"sign-up do not work until one is saved in Admin → System email")
			}
			return nil
		})
		return nil
	})
}
