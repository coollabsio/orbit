package app

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/drive"
	"github.com/coollabsio/orbit/server/internal/hooks"
)

// Drive: its routes (session and public API), its part of a member leaving or an account being deleted, and the
// purge of its trash and of deleted drives in the daily retention job. The upload, download and Save to Drive
// routes are added next to these when they are ported.
func init() {
	register(func(m *Mount) error {
		store := drive.NewStore(m.DB)
		drive.Register(m.Router, m.Auth, store, apitokens.NewStore(m.DB))
		hooks.DriveLeaverCleanup = drive.LeaverCleanup
		hooks.DriveAccountCleanup = drive.AccountCleanup
		// In the Rust server this ran inside the workspace retention step; here it is the step after it. It needs
		// no blob store: the blobs of the deleted files go with the blob store's own cleanup.
		m.MaintenanceStep(WorkspaceRetention, "Drive retention maintenance failed", store.PurgeExpired)
		return nil
	})
}
