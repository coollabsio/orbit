package app

import (
	"context"
	"strings"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

func init() {
	register(func(m *Mount) error {
		ctx := context.Background()
		var appKey *[32]byte
		if m.Config.AppKey != nil {
			key := [32]byte(*m.Config.AppKey)
			appKey = &key
			env, err := instance.EnvironmentFromConfig(m.Config.Instance, appKey)
			if err != nil {
				return err
			}
			env.Install(m.DB)
			tickets := session.NewSocketTickets(appKey)
			hooks.VerifySocketTicket = func(ticket, kind string, docID id.ID, now timestamp.Millis) (id.ID, bool) {
				return tickets.Verify(ticket, session.DocKind(kind), docID, now)
			}
		}
		store := identity.NewStore(m.DB)
		// initialize_auth: the first setup token of a new installation.
		token, err := store.InitializeSetupToken(ctx, timestamp.Now())
		if err != nil {
			return err
		}
		if token != "" {
			m.SetupURL(strings.TrimRight(m.Config.HTTP.PublicOrigin, "/") + "/setup?token=" + token)
		}
		version := ""
		if m.Backups != nil {
			version = m.Backups.AppVersion()
		}
		identity.Register(m.Router, store, identity.Options{
			Auth:            m.Auth,
			Mailer:          mailer.New(m.DB, m.Config.AppKey, m.Config.HTTP.PublicOrigin, m.Config.Instance.SMTP),
			RateLimits:      m.Config.RateLimits,
			AppKey:          appKey,
			Uploads:         m.Uploads,
			BillingEnabled:  m.Config.Billing != nil,
			PublicOrigin:    m.Config.HTTP.PublicOrigin,
			NativeRedirects: m.Config.HTTP.DevNativeRedirects,
			Version:         version,
		})
		return nil
	})
}
