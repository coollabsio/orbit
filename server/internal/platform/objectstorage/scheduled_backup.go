package objectstorage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/backup"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
)

const (
	hourMillis = int64(time.Hour / time.Millisecond)
	// The backup job runs every hour; a backup is due a little before its period ends, so a job that runs a few
	// minutes early does not skip a period.
	scheduleSlackMillis = int64(10 * time.Minute / time.Millisecond)
)

// BackupAlerts is the admin alert of failed scheduled backups.
type BackupAlerts interface {
	RaiseBackupFailed(ctx context.Context, message string)
	ResolveBackupFailed(ctx context.Context)
}

// RunScheduledBackup runs every hour: it creates a backup when the newest one is older than the saved schedule's
// period. A failed backup opens an admin alert (and emails the admins), the next good one ends it.
func RunScheduledBackup(ctx context.Context, database *db.Database, backups *backup.Service,
	environment *config.InstanceConfig, alerts BackupAlerts) error {
	settings, err := readStorageSettings(ctx, database, environment)
	if err != nil {
		return err
	}
	var period int64
	switch settings.BackupSchedule {
	case config.BackupHourly:
		period = hourMillis
	case config.BackupDaily:
		period = 24 * hourMillis
	default:
		return nil
	}
	snapshots, err := backups.List(ctx)
	if err != nil {
		return err
	}
	if len(snapshots) > 0 && time.Now().UnixMilli()-snapshots[0].Manifest.CreatedAt < period-scheduleSlackMillis {
		return nil
	}
	if _, err := backups.Create(ctx, database); err != nil {
		message := fmt.Sprintf("The scheduled backup failed: %v", err)
		var storage *files.S3Error
		if backup.IsKind(err, backup.KindObjectStorage) && errors.As(err, &storage) {
			message = "The scheduled backup was saved on this server, but the upload to S3 failed: " + storage.Summary()
		}
		alerts.RaiseBackupFailed(ctx, message)
		return err
	}
	alerts.ResolveBackupFailed(ctx)
	return nil
}
