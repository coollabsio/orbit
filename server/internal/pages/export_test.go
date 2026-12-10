package pages

import (
	"context"
	"encoding/json"
)

// RunCopyRowsBatch runs the first batch of a docs.copy_rows job: the job as a stop after its first transaction
// leaves it.
func (s *Store) RunCopyRowsBatch(ctx context.Context, payload json.RawMessage) error {
	var job copyRows
	if err := json.Unmarshal(payload, &job); err != nil {
		return err
	}
	_, err := s.copyRowsBatch(ctx, job, nil)
	return err
}
