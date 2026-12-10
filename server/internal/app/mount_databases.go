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
		// docs.search_text computes the search text of database rows, a batch per transaction.
		return m.Job(databases.SearchTextKind(), func(ctx context.Context, job jobs.JobContext) error {
			if err := store.RunSearchTextJob(ctx, job.Job.Payload); err != nil {
				return jobs.Retryable("computing search text failed: " + err.Error())
			}
			return nil
		})
	})
}
