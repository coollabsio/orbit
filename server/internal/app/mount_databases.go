package app

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
)

func init() {
	register(func(m *Mount) error {
		store := databases.NewStore(m.DB)
		databases.Register(m.Router, m.Auth, store)
		// docs.search_text fills the search text of database rows that have none, a batch per transaction.
		return m.Job(maintenanceKind(searchTextFill), func(ctx context.Context, _ jobs.JobContext) error {
			for {
				filled, err := store.FillSearchText(ctx)
				if err != nil {
					return jobs.Retryable("filling search text failed: " + err.Error())
				}
				if filled == 0 {
					return nil
				}
			}
		})
	})
}
