//! A write of many rows in short transactions: each [`WriteBatches::next`] call gets the
//! transaction for its rows, and a transaction that would get more than [`ROWS_PER_TRANSACTION`]
//! rows is committed first. A write of at most that many rows stays one transaction.

use orbit_platform::{Database, Id};
use sqlx::{Any, Transaction};

/// Rows written per write transaction.
pub(in crate::repositories) const ROWS_PER_TRANSACTION: usize = 200;

pub(in crate::repositories) struct WriteBatches<'a> {
    database: &'a Database,
    workspace_id: Id,
    tx: Option<Transaction<'a, Any>>,
    rows: usize,
}

impl<'a> WriteBatches<'a> {
    /// Starts in `tx`, the caller's write transaction. The next ones are workspace write
    /// transactions of `workspace_id`: they write rows of that workspace only.
    pub(in crate::repositories) fn new(
        database: &'a Database,
        workspace_id: Id,
        tx: Transaction<'a, Any>,
    ) -> Self {
        Self {
            database,
            workspace_id,
            tx: Some(tx),
            rows: 0,
        }
    }

    /// The transaction to write the next `rows` rows in.
    pub(in crate::repositories) async fn next(
        &mut self,
        rows: usize,
    ) -> Result<&mut Transaction<'a, Any>, sqlx::Error> {
        let full = self.rows > 0 && self.rows + rows > ROWS_PER_TRANSACTION;
        let tx = match self.tx.take() {
            Some(tx) if !full => tx,
            current => {
                if let Some(tx) = current {
                    tx.commit().await?;
                }
                self.rows = 0;
                self.database
                    .workspace_transaction(self.workspace_id)
                    .await?
            }
        };
        self.rows += rows;
        Ok(self.tx.insert(tx))
    }

    /// The open transaction, for the rest of the write; the caller commits it.
    pub(in crate::repositories) async fn finish(self) -> Result<Transaction<'a, Any>, sqlx::Error> {
        match self.tx {
            Some(tx) => Ok(tx),
            None => self.database.workspace_transaction(self.workspace_id).await,
        }
    }
}
