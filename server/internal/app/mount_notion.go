package app

// D9a: the Notion import (its service, routes and jobs, and the Notion step of the notion.cleanup maintenance
// job). This file sorts before mount_obsidian.go, mount_orbitimport.go and mount_taskimports.go, so the Notion
// step runs first.

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	register(func(m *Mount) error {
		var appKey *[32]byte
		if m.Config.AppKey != nil {
			appKey = (*[32]byte)(m.Config.AppKey)
		}
		service := notion.NewNotionImportService(m.DB, pagefiles.NewStore(m.DB, m.Uploads),
			notion.NotionImportSettings{Client: notion.DefaultNotionClientConfig(), AppKey: appKey,
				MaxFileBytes: m.Config.Uploads.MaxFileBytes})
		notion.Register(m.Router, m.Auth, service)
		if err := m.Job(notion.ScanJobKind(), service.ScanHandler()); err != nil {
			return err
		}
		if err := m.Job(notion.ImportJobKind(), service.ImportHandler()); err != nil {
			return err
		}
		m.MaintenanceStep(ImportCleanup, "Notion import cleanup failed", func(ctx context.Context) error {
			_, err := service.ExpireStale(ctx, timestamp.Now())
			return err
		})
		return nil
	})
}
