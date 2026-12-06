package hooks

// zz_d3.go (D3, tasks): the co-editing upcalls of the tasks repository. The collab hub (D4) sets them in its mount;
// until then the defaults keep a single server without a hub correct.

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

var (
	// ErrDocNotFound: the document's task does not exist. Tasks answer it as not found.
	ErrDocNotFound = errors.New("collab: document was not found")
	// ErrDocBusy: co-editing is at its memory budget, or another server reset the document.
	// Tasks answer it with 503 task_busy. Any other error of a hook is a
	// storage error (500).
	ErrDocBusy = errors.New("collab: document is busy")
)

// FlushTaskDoc writes the pending co-edits of a task's description into tasks.description_json before a read;
// the hub is the one of database. It never fails: the hub logs its errors. Set by the
// collab package (D4). The default does nothing: without a hub no co-edit is pending.
var FlushTaskDoc = func(ctx context.Context, database *db.Database, taskID id.ID) {}

// TaskDocWrite is a server-side replacement of a task's co-editing document, held from before the caller's write
// transaction until its commit. Use it as:
//
//	w, err := hooks.WriteTaskDoc(ctx, database, taskID) // before the transaction: locks the room, stores pending edits
//	defer w.Close()
//	tx := …; w.Replace(ctx, tx, blocks, actorID, now); tx.Commit(); w.Commit()
type TaskDocWrite interface {
	// Replace changes the document to blocks inside tx. The caller writes
	// description_json in the same transaction.
	Replace(ctx context.Context, tx *sql.Tx, blocks []any, actorID id.ID, now timestamp.Millis) error
	// Commit tells connected editors after tx committed.
	Commit()
	// Close releases the room; after Replace without Commit the room is discarded so its
	// clients reload. Close after Commit does nothing.
	Close()
}

// WriteTaskDoc locks the co-editing room of a task's description for a content write. Errors: ErrDocNotFound, ErrDocBusy, or a storage error. Set by the collab package
// (D4).
//
// The default is the hub of a server where nobody has the document open: it checks that the task exists, and its
// Replace rebuilds a stored document (a task_collab_docs row) from the new blocks under a new epoch, as for a
// document that no server has loaded; without a stored document it does nothing. The collab package's hub
// instead appends the change to the update log of a document it loaded and keeps the epoch, so with this
// default `collab_epoch` changes when a stored document is replaced.
var WriteTaskDoc = func(ctx context.Context, database *db.Database, taskID id.ID) (TaskDocWrite, error) {
	var workspaceID string
	err := database.Pool().QueryRowContext(ctx, "SELECT workspace_id FROM tasks WHERE id = $1", taskID).Scan(&workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDocNotFound
	}
	if err != nil {
		return nil, err
	}
	return storedTaskDoc{taskID: taskID}, nil
}

// storedTaskDoc is WriteTaskDoc's default: no room in memory, only the stored document.
type storedTaskDoc struct{ taskID id.ID }

func (w storedTaskDoc) Replace(ctx context.Context, tx *sql.Tx, blocks []any, _ id.ID, now timestamp.Millis) error {
	var workspaceID string
	err := tx.QueryRowContext(ctx, "SELECT workspace_id FROM task_collab_docs WHERE task_id = $1", w.taskID).Scan(&workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	sanitized := doc.SanitizeBlocksFor(blocks, doc.LinkPolicy{Kind: doc.DocKindTask, WorkspaceID: workspaceID,
		DocID: w.taskID.String()})
	epoch := strings.ReplaceAll(id.New().String(), "-", "")
	if _, err := tx.ExecContext(ctx, "UPDATE task_collab_docs SET snapshot = $1, snapshot_seq = 0, epoch = $2, "+
		"converter_version = $3, projected_seq = 0, updated_at = $4 WHERE task_id = $5",
		doc.BlocksToUpdate(sanitized, 0), epoch, doc.ConverterVersion(), now, w.taskID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM task_collab_updates WHERE task_id = $1", w.taskID)
	return err
}

func (storedTaskDoc) Commit() {}

func (storedTaskDoc) Close() {}
