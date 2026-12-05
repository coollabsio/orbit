package tasks

// Owner: CORE-SUBREL. The duplicate branch of remove_task_relation: the task update that unmarks the duplicate.

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// unmarkDuplicateInTx PATCHes duplicate_of_id to null on the duplicate, at its current version, and records
// task.updated as the member (record_mutation: no token attribution).
func (s *Store) unmarkDuplicateInTx(ctx context.Context, tx *sql.Tx, scope access.Scope, workspaceID, actorID,
	duplicateID id.ID, requestID string, now timestamp.Millis) error {
	duplicate, err := taskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, duplicateID, false)
	if err != nil {
		return err
	}
	update := TaskUpdate{ID: duplicateID, ExpectedVersion: duplicate.Version,
		Changes: TaskChanges{DuplicateOfID: httpx.Patch[id.ID]{Set: true}}}
	if _, err := updateTaskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, actorID, &update, requestID, now,
		true); err != nil {
		return err
	}
	return audit.RecordMutation(ctx, tx, workspaceID, actorID, "task.updated", "task", duplicateID, requestID, now)
}
