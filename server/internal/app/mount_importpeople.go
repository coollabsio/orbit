package app

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/importpeople"
)

func init() {
	register(func(m *Mount) error {
		importpeople.Register(m.Router, m.Auth, m.DB)
		// The backfill starts with the server, which does not wait for it.
		m.Background("import people backfill", func(ctx context.Context) error {
			importpeople.Backfill(ctx, m.DB)
			return nil
		})
		return m.Job(importpeople.AssignJobKind(), importpeople.AssignJobHandler(m.DB))
	})
}
