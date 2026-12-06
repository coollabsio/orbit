package app

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/workspaceexport"
)

// The file sorts before mount_workspaces.go, so the export expiry step runs before D2's retention step in the
// workspace.retention job.
func init() {
	register(func(m *Mount) error {
		exports := workspaceexport.NewService(m.DB, m.BlobStore, m.ObjectStorage.Storage(), m.Config.Data.Backups,
			m.Config.HTTP.PublicOrigin, m.Backups.AppVersion())
		workspaceexport.Register(m.Router, m.Auth, exports)
		m.MaintenanceStep(WorkspaceRetention, "workspace export cleanup failed", func(ctx context.Context) error {
			_, err := exports.Expire(ctx, timestamp.Now())
			return err
		})
		return m.Job(workspaceexport.JobKind(), exports.JobHandler())
	})
}
