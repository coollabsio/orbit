package hooks

import "context"

// TrialCounts are the workspaces by trial state.
type TrialCounts struct {
	// On a trial now: writable within the trial limits.
	Ongoing int64 `json:"ongoing"`
	// The trial ended without a subscription, so the workspace is read-only.
	Expired int64 `json:"expired"`
}

// CountTrials counts the workspaces by trial state for GET /api/v1/admin/users/summary: nil on a self-hosted server, which has
// no trials. The billing package sets it.
var CountTrials = func(ctx context.Context) (*TrialCounts, error) { return nil, nil }
