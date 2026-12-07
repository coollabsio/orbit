package app

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/oauth"
)

// OAuth for MCP clients (D1b). The file name sorts after mount_workspaces.go, so the client pruning
// step runs after the workspace retention step in the workspace.retention job.
func init() {
	register(func(m *Mount) error {
		state := oauth.New(m.DB, m.Config.HTTP.PublicOrigin)
		oauth.Register(m.Router, state, m.Auth)
		m.MaintenanceStep(WorkspaceRetention, "OAuth client pruning failed", func(ctx context.Context) error {
			_, err := state.PruneClients(ctx)
			return err
		})
		return nil
	})
}
