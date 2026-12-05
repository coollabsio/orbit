package app

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// Tasks (D3): the task routes, the co-editing socket of a task's description and the projection of its document
// and the task work that retention and the people import ask for.
func init() {
	register(func(m *Mount) error {
		store := tasks.NewStore(m.DB)
		tasks.Register(m.Router, m.Auth, store)
		m.Router.HandleHTTP("GET /api/v1/workspaces/{workspace_id}/tasks/{task_id}/collab",
			collab.Socket(m.DB, m.Auth, collab.KindTask, "task_id"), true)
		collab.ProjectTask = projectTask
		hooks.PurgeTaskInTx = func(ctx context.Context, tx *sql.Tx, taskID id.ID, now timestamp.Millis) (uint64, uint64, error) {
			return tasks.PurgeTaskInTx(ctx, tx, taskID.String(), now)
		}
		hooks.SwapAssigneeInTx = store.SwapAssigneeInTx
		return nil
	})
}

// projectTask projects a task's co-edited description document onto the task. ProjectTaskDescription returns
// no task error other than ErrNotFound; a database error stays as it is.
func projectTask(ctx context.Context, tx *sql.Tx, taskID, workspaceID id.ID, blocks []any, editor *id.ID, audit bool,
	now timestamp.Millis) (bool, error) {
	changed, err := tasks.ProjectTaskDescription(ctx, tx, taskID, workspaceID, blocks, editor, audit,
		"collab-"+taskID.String(), now)
	if errors.Is(err, tasks.ErrNotFound) {
		return false, collab.ErrNotFound
	}
	return changed, err
}
