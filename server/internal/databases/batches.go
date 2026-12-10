package databases

// A write of many rows in short transactions (spec 2026-11-24, 9.13): each Next call gets the transaction for
// its rows, and a transaction that would get more than RowsPerTransaction rows is committed first. A write of at
// most that many rows stays one transaction.

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// RowsPerTransaction is how many rows (or pages) a batched write puts in one write transaction.
const RowsPerTransaction = 200

// WriteBatches hands out the write transactions of a batched write. It starts in the caller's transaction; the
// next ones are workspace transactions of its workspace, so they write rows of that workspace only. A write that
// fails part way keeps the batches it committed.
type WriteBatches struct {
	database    *db.Database
	workspaceID id.ID
	tx          *sql.Tx
	rows        int
	// afterCommit runs after each commit of a batch, before the next transaction starts (tests).
	afterCommit func()
}

// NewWriteBatches starts in tx, the caller's write transaction.
func NewWriteBatches(database *db.Database, workspaceID id.ID, tx *sql.Tx) *WriteBatches {
	return &WriteBatches{database: database, workspaceID: workspaceID, tx: tx}
}

// Next is the transaction to write the next rows rows in.
func (b *WriteBatches) Next(ctx context.Context, rows int) (*sql.Tx, error) {
	if b.tx != nil && b.rows > 0 && b.rows+rows > RowsPerTransaction {
		if err := b.tx.Commit(); err != nil {
			return nil, err
		}
		b.tx = nil
		if b.afterCommit != nil {
			b.afterCommit()
		}
	}
	if b.tx == nil {
		tx, err := b.database.WorkspaceTransaction(ctx, b.workspaceID.String())
		if err != nil {
			return nil, err
		}
		b.tx, b.rows = tx, 0
	}
	b.rows += rows
	return b.tx, nil
}

// Finish is the open transaction, for the rest of the write; the caller commits it.
func (b *WriteBatches) Finish(ctx context.Context) (*sql.Tx, error) { return b.Next(ctx, 0) }

// Rollback rolls back the open transaction, if any (a deferred cleanup; nothing after a commit).
func (b *WriteBatches) Rollback() {
	if b.tx != nil {
		_ = b.tx.Rollback()
	}
}
