package hooks

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// SwapAssigneeInTx moves taskIDs of the workspace from the assignee from to the assignee to (nil: none), in tx,
// as actorID, without notifications, and returns how many tasks changed (an
// import's own tasks, whatever project the actor sees; a deleted task or a task whose assignees would not change is
// skipped; each changed task gets its task.updated audit row). The people import job calls it. Set by the tasks
// package (D3).
var SwapAssigneeInTx = func(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, taskIDs []id.ID,
	from, to *id.ID, requestID string, now timestamp.Millis) (uint32, error) {
	return 0, nil
}
