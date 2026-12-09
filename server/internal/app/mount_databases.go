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
		if err := m.Job(databases.SearchTextKind(), func(ctx context.Context, job jobs.JobContext) error {
			if err := store.RunSearchTextJob(ctx, job.Job.Payload); err != nil {
				return jobs.Retryable("computing search text failed: " + err.Error())
			}
			return nil
		}); err != nil {
			return err
		}
		// docs.cell_keys writes the sort and filter keys of values and titles that have none, a batch per
		// transaction.
		if err := m.Job(databases.CellKeysKind(), func(ctx context.Context, _ jobs.JobContext) error {
			if err := store.RunCellKeysJob(ctx); err != nil {
				return jobs.Retryable("filling cell keys failed: " + err.Error())
			}
			return nil
		}); err != nil {
			return err
		}
		// docs.computed_values stores formula and rollup values: new and changed properties, then marked rows,
		// a batch per transaction.
		return m.Job(databases.ComputedValuesKind(), func(ctx context.Context, job jobs.JobContext) error {
			if _, err := store.RunComputedValuesJob(ctx, job.Job.Payload); err != nil {
				return jobs.Retryable("storing computed values failed: " + err.Error())
			}
			return nil
		})
	})
}
