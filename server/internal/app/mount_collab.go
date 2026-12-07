package app

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// The co-editing hub (D4): the page socket, the hooks other domains call, and the shutdown step that writes
// every open document and closes its sockets with 1012. The task socket is registered by the tasks mount
func init() {
	register(func(m *Mount) error {
		hub := collab.Of(m.DB)
		m.Router.HandleHTTP("GET /api/v1/workspaces/{workspace_id}/pages/{page_id}/collab",
			collab.Socket(m.DB, m.Auth, collab.KindPage, "page_id"), true)
		hooks.RevalidateDocs = func(workspaceID *id.ID) { collab.RevalidateDatabase(m.DB, workspaceID) }
		hooks.FlushTaskDoc = func(ctx context.Context, database *db.Database, taskID id.ID) {
			if h := collab.Existing(database); h != nil {
				h.Flush(ctx, collab.TaskKey(taskID))
			}
		}
		hooks.WriteTaskDoc = func(ctx context.Context, database *db.Database, taskID id.ID) (hooks.TaskDocWrite, error) {
			w, err := collab.Of(database).Write(ctx, collab.TaskKey(taskID))
			if err != nil {
				return nil, taskDocError(err)
			}
			return taskDocWrite{w}, nil
		}
		m.OnShutdown("collab sockets", func(ctx context.Context) error {
			hub.Shutdown(ctx)
			return nil
		})
		return nil
	})
}

// taskDocWrite is a collab.Write with the errors the tasks package expects.
type taskDocWrite struct{ w *collab.Write }

func (t taskDocWrite) Replace(ctx context.Context, tx *sql.Tx, blocks []any, actorID id.ID, now timestamp.Millis) error {
	return taskDocError(t.w.Replace(ctx, tx, blocks, actorID, now))
}

func (t taskDocWrite) Commit() { t.w.Commit() }

func (t taskDocWrite) Close() { t.w.Close() }

func taskDocError(err error) error {
	switch {
	case errors.Is(err, collab.ErrNotFound):
		return hooks.ErrDocNotFound
	case errors.Is(err, collab.ErrOverloaded), errors.Is(err, collab.ErrReset):
		return hooks.ErrDocBusy
	}
	return err
}
