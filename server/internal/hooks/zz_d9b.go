package hooks

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// WorkspaceAccess is what a workspace may write on Orbit Cloud.
type WorkspaceAccess string

const (
	AccessFull     WorkspaceAccess = "full"
	AccessTrial    WorkspaceAccess = "trial"
	AccessReadOnly WorkspaceAccess = "read_only"
)

// WriteAccess is the WorkspaceAccess of a workspace: Full on a self-hosted server (billing off). The billing
// package (D1) sets it. The importers (D9a, D9b) call it to refuse imports into a read-only workspace.
var WriteAccess = func(ctx context.Context, workspaceID id.ID) (WorkspaceAccess, error) { return AccessFull, nil }
