package app

import (
	"context"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/drive"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Drive: its routes (session and public API), the routes that move bytes (tus uploads, downloads, folder ZIPs,
// Save to Drive), the drive.finalize job and the hourly drive.uploads.expire job, its part of a member leaving or
// an account being deleted, and the purge of its trash and of deleted drives in the daily retention job.
func init() {
	register(func(m *Mount) error {
		store := drive.NewStore(m.DB)
		routes := drive.Register(m.Router, m.Auth, store, apitokens.NewStore(m.DB))
		storage := files.NewObjectStorage()
		if m.ObjectStorage != nil {
			storage = m.ObjectStorage.Storage()
		}
		uploads := drive.NewUploads(store, m.Uploads, storage)
		// Save to Drive takes mail files only where mail runs (it needs ORBIT_APP_KEY).
		var mail *mailstore.Store
		if transport, err := MailTransport(m); err == nil {
			mail = transport.Mail
		}
		routes.RegisterFiles(m.Router, uploads, drive.NewSaver(uploads, mail))
		if err := m.Job(drive.FinalizeKind(), uploads.FinalizeHandler); err != nil {
			return err
		}
		if err := m.Job(maintenanceKind(drive.ExpireJob), func(ctx context.Context, _ jobs.JobContext) error {
			if _, err := uploads.Expire(ctx, timestamp.Now()); err != nil {
				return jobs.Retryable(fmt.Sprintf("expiring drive uploads failed: %v", err))
			}
			return nil
		}); err != nil {
			return err
		}
		hooks.DriveLeaverCleanup = drive.LeaverCleanup
		hooks.DriveAccountCleanup = drive.AccountCleanup
		// In the Rust server this ran inside the workspace retention step; here it is the step after it. It needs
		// no blob store: the blobs of the deleted files go with the blob store's own cleanup.
		m.MaintenanceStep(WorkspaceRetention, "Drive retention maintenance failed", store.PurgeExpired)
		return nil
	})
}
