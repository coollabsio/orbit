package app

import "github.com/coollabsio/orbit/server/internal/realtime"

// The workspace invalidation socket, GET /api/v1/workspaces/{workspace_id}/events (D6).
func init() {
	register(func(m *Mount) error {
		realtime.Register(m.Router, m.Auth, m.DB)
		return nil
	})
}
