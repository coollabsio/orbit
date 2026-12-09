package app

// D9a: the Obsidian import (its service, routes and jobs, and the Obsidian step of the notion.cleanup maintenance
// job).

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/obsidian"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	register(func(m *Mount) error {
		service := obsidian.NewObsidianImportService(m.DB, pagefiles.NewStore(m.DB, m.Uploads),
			m.ObjectStorage.Storage(), m.Config.Data.Backups, obsidian.ObsidianImportSettings{
				MaxArchiveBytes: m.Config.Uploads.MaxRequestBytes,
				MaxFileBytes:    m.Config.Uploads.MaxFileBytes,
			})
		obsidian.Register(m.Router, m.Auth, service)
		if err := m.Job(obsidian.ScanJobKind(), service.ScanHandler()); err != nil {
			return err
		}
		if err := m.Job(obsidian.ImportJobKind(), service.ImportHandler()); err != nil {
			return err
		}
		m.MaintenanceStep(ImportCleanup, "Obsidian import cleanup failed", func(ctx context.Context) error {
			_, err := service.ExpireStale(ctx, timestamp.Now())
			return err
		})
		return nil
	})
}
