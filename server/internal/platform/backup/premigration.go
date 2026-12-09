package backup

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// PreMigrationBackup is the backup that db.RunGuarded makes before a destructive migration: a local pre-migration
// snapshot, encrypted with the app key, verified before the migration runs.
// Use it as runner.WithPreMigrationBackup(backup.PreMigrationBackup(cfg, version)).
func PreMigrationBackup(cfg config.Config, appVersion string) db.PreMigrationBackup {
	return func(ctx context.Context, database *db.Database) error {
		service, err := NewService(cfg.Data.Backups, cfg.Data.Attachments, appVersion)
		if err != nil {
			return err
		}
		service.WithAppKey(cfg.AppKey)
		snapshot, err := service.CreatePreMigration(ctx, database)
		if err != nil {
			return err
		}
		_, err = service.Verify(ctx, snapshot.ID)
		return err
	}
}
