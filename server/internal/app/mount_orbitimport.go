package app

// D9a: the Orbit-to-Orbit import (its service, routes with a large upload limit and jobs, and the Orbit step of
// the notion.cleanup maintenance job).

import (
	"context"
	"os"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/obsidian"
	"github.com/coollabsio/orbit/server/internal/orbitimport"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// orbitImportMaxArchiveBytes is the largest archive downloaded or uploaded.
const orbitImportMaxArchiveBytes uint64 = 5 * 1024 * 1024 * 1024

func init() {
	register(func(m *Mount) error {
		var appKey *[32]byte
		if m.Config.AppKey != nil {
			appKey = (*[32]byte)(m.Config.AppKey)
		}
		version := ""
		if m.Backups != nil {
			version = m.Backups.AppVersion()
		}
		service := orbitimport.NewService(m.DB, m.Uploads,
			obsidian.NewArchiveStore(m.ObjectStorage.Storage(), m.Config.Data.Backups),
			orbitimport.Settings{
				AppKey:          appKey,
				MaxFileBytes:    m.Config.Uploads.MaxFileBytes,
				MaxArchiveBytes: orbitImportMaxArchiveBytes,
				// Development only: an import may name http://127.0.0.1:<port> as the other instance, for a second
				// local server.
				AllowLocal: m.Config.Environment == config.EnvironmentDevelopment &&
					os.Getenv("ORBIT_DEV_ORBIT_IMPORT_LOCAL") == "1",
				Version: version,
			})
		orbitimport.Register(m.Router, m.Auth, service)
		m.LargeUpload(httpx.LargeUpload{PathSuffix: orbitimport.UploadPathSuffix,
			MaxBytes: orbitimport.UploadBodyLimit(orbitImportMaxArchiveBytes)})
		if err := m.Job(orbitimport.FetchJobKind(), service.FetchHandler()); err != nil {
			return err
		}
		if err := m.Job(orbitimport.ImportJobKind(), service.ImportHandler()); err != nil {
			return err
		}
		m.MaintenanceStep(ImportCleanup, "Orbit import cleanup failed", func(ctx context.Context) error {
			_, err := service.ExpireStale(ctx, timestamp.Now())
			return err
		})
		return nil
	})
}
