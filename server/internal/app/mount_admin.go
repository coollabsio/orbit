package app

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/admin"
	"github.com/coollabsio/orbit/server/internal/mailcert"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/imagecompression"
)

func init() {
	register(func(m *Mount) error {
		accountMailer := mailer.New(m.DB, m.Config.AppKey, m.Config.HTTP.PublicOrigin, m.Config.Instance.SMTP)
		alerts := admin.NewAdminAlerts(m.DB, accountMailer)
		m.BackupAlerts = alerts
		// The mail certificates (D7b) raise their alerts here too. Startup runs after every mount, so the mail
		// transport exists, and before its renewal job and reloader start.
		m.Startup("mail certificate alerts", func(context.Context) error {
			if transport, err := MailTransport(m); err == nil && transport.Certificates != nil {
				transport.Certificates.WithAlerts(certificateAlerts{alerts})
			}
			return nil
		})
		version := ""
		if m.Backups != nil {
			version = m.Backups.AppVersion()
		}
		var updateCheck *admin.UpdateCheck
		// Orbit Cloud runs the newest build: only a self-hosted server asks for updates.
		if !m.Config.NoUpdateCheck && m.Config.Billing == nil {
			updateCheck = admin.NewUpdateCheck(admin.VersionURL, version)
		}
		var compressor *imagecompression.ImageCompressor
		if m.Uploads != nil {
			compressor = imagecompression.NewImageCompressor(m.DB, m.Uploads)
		}
		admin.Register(m.Router, m.DB, admin.Options{
			Auth:         m.Auth,
			Mailer:       accountMailer,
			Alerts:       alerts,
			PublicOrigin: m.Config.HTTP.PublicOrigin,
			Billing:      m.Config.Billing != nil,
			Environment:  &m.Config.Instance,
			AppKey:       m.Config.AppKey,
			Applied:      m.ObjectStorage,
			Blobs:        m.BlobStore,
			Compressor:   compressor,
			Backups:      m.Backups,
			UpdateCheck:  updateCheck,
			Version:      version,
		})
		return nil
	})
}

// certificateAlerts gives the admin alerts to the mail certificates, whose kinds are the same strings.
type certificateAlerts struct{ alerts *admin.AdminAlerts }

func (c certificateAlerts) Raise(ctx context.Context, kind mailcert.AlertKind, message string) {
	c.alerts.Raise(ctx, admin.AlertKind(kind), message)
}

func (c certificateAlerts) Resolve(ctx context.Context, kind mailcert.AlertKind) {
	c.alerts.Resolve(ctx, admin.AlertKind(kind))
}
