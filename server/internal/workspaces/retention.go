package workspaces

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	sessionIdleRetentionMillis int64 = 30 * 24 * 60 * 60 * 1000
	auditRetentionMillis       int64 = 365 * 24 * 60 * 60 * 1000
	// purgeBatch is the items deleted per write transaction when one item takes several statements or cascades:
	// the transaction holds every writer of the cluster.
	purgeBatch int64 = 200
	// purgeRowBatch is the same for rows that go with one plain delete each.
	purgeRowBatch int64 = 2000
	// purgeDriveRows is the Drive rows per retention transaction.
	purgeDriveRows int64 = 500
	liveWorkspaces       = "SELECT id FROM workspaces WHERE deleted_at IS NULL"
)

// MaintenanceSummary is what one retention run deleted.
type MaintenanceSummary struct {
	WorkspacesPurged           uint64
	AuditEventsPurged          uint64
	AttachmentReferencesPurged uint64
	AttachmentBlobsPurged      uint64
	PendingUploadsPurged       uint64
	OccurredAt                 timestamp.Millis
}

func (m MaintenanceSummary) purgedAny() bool {
	return m.WorkspacesPurged+m.AuditEventsPurged+m.AttachmentReferencesPurged+m.AttachmentBlobsPurged+
		m.PendingUploadsPurged != 0
}

// Retention deletes what is past its retention (the workspace.retention job's part of D2,
// run_retention_maintenance): blobs is the blob store whose deleted files it releases and mutations the coordinator
// that a backup pauses.
type Retention struct {
	store     *Store
	blobs     files.BlobStore
	mutations *files.AttachmentMutationCoordinator
}

func NewRetention(store *Store, blobs files.BlobStore, mutations *files.AttachmentMutationCoordinator) *Retention {
	return &Retention{store: store, blobs: blobs, mutations: mutations}
}

// Run is one retention run: the purge, under the attachment mutation guard, then the queued file deletions.
func (r *Retention) Run(ctx context.Context) error {
	release, err := r.mutations.Begin(ctx)
	if err != nil {
		return err
	}
	now, err := databaseNow(ctx, r.store.db)
	if err == nil {
		_, err = r.store.PurgeRetention(ctx, now)
	}
	release()
	if err != nil {
		return err
	}
	_, err = r.purgeAttachmentFiles(ctx)
	return err
}

// PurgeRetention runs as many short write transactions, so none holds the write lock of the whole cluster for
// long. Everything it deletes is expired, and a restore refuses an expired item, so each transaction leaves a
// valid state and a run that stops midway is finished by the next one.
func (s *Store) PurgeRetention(ctx context.Context, now timestamp.Millis) (MaintenanceSummary, error) {
	summary := MaintenanceSummary{OccurredAt: now}
	err := s.purgeExpired(ctx, now, &summary)
	if err == nil {
		return summary, s.recordMaintenance(ctx, summary)
	}
	// What a failed run deleted stays deleted, so its counts are recorded too.
	if summary.purgedAny() {
		if recordErr := s.recordMaintenance(ctx, summary); recordErr != nil {
			slog.Warn("the counts of a failed retention run were not recorded", "error", recordErr.Error())
		}
	}
	return summary, err
}

func (s *Store) purgeExpired(ctx context.Context, now timestamp.Millis, summary *MaintenanceSummary) error {
	trashCutoff := now.Int64() - workspaceTrashRetentionMillis
	// Chat files that were uploaded and never sent with a message.
	if _, err := s.deleteInBatches(ctx, "chat_message_files", "message_id IS NULL AND created_at <= $1",
		now.Int64()-24*60*60*1000, purgeRowBatch); err != nil {
		return err
	}
	// Sessions not used for 30 days, revoked or not. Their push subscriptions cascade.
	if _, err := s.deleteInBatches(ctx, "sessions", "last_activity_at <= $1", now.Int64()-sessionIdleRetentionMillis,
		purgeRowBatch); err != nil {
		return err
	}
	expired, err := s.ids(ctx, "SELECT id FROM workspaces WHERE deleted_at IS NOT NULL AND deleted_at <= $1 "+
		"ORDER BY deleted_at, id", trashCutoff)
	if err != nil {
		return err
	}
	for {
		done, err := s.inGlobalTx(ctx, func(tx *sql.Tx) (bool, error) {
			taskIDs, err := txIDs(ctx, tx, "SELECT tasks.id FROM tasks LEFT JOIN projects ON projects.id = tasks.project_id "+
				"JOIN workspaces ON workspaces.id = tasks.workspace_id "+
				"WHERE workspaces.deleted_at IS NULL AND (tasks.deleted_at <= $1 OR projects.deleted_at <= $2) "+
				"ORDER BY tasks.id LIMIT $3", trashCutoff, trashCutoff, purgeBatch)
			if err != nil || len(taskIDs) == 0 {
				return true, err
			}
			for _, taskText := range taskIDs {
				taskID, err := id.Parse(taskText)
				if err != nil {
					return false, ErrConflict
				}
				references, blobs, err := hooks.PurgeTaskInTx(ctx, tx, taskID, now)
				if err != nil {
					// Every task error but Unavailable maps to Conflict.
					return false, err
				}
				summary.AttachmentReferencesPurged += references
				summary.AttachmentBlobsPurged += blobs
			}
			return false, nil
		})
		if err != nil {
			return err
		}
		if done {
			break
		}
	}
	// A trashed subtree shares one deleted_at, so it expires together; pages.parent_id is ON DELETE SET NULL, so
	// the delete order does not matter, also across batches.
	if _, err := s.deleteInBatches(ctx, "pages", "deleted_at <= $1 AND workspace_id IN ("+liveWorkspaces+")",
		trashCutoff, purgeBatch); err != nil {
		return err
	}
	// Page history: all of the last 30 days, then one per day up to a year, newest 20 always.
	if _, err := s.inGlobalTx(ctx, func(tx *sql.Tx) (bool, error) {
		_, err := pages.ThinVersions(ctx, tx, now)
		return true, err
	}); err != nil {
		return err
	}
	for {
		done, err := s.inGlobalTx(ctx, func(tx *sql.Tx) (bool, error) {
			projectIDs, err := txIDs(ctx, tx, "SELECT id FROM projects WHERE deleted_at <= $1 AND workspace_id IN ("+
				liveWorkspaces+") ORDER BY id LIMIT $2", trashCutoff, purgeBatch)
			if err != nil || len(projectIDs) == 0 {
				return true, err
			}
			for _, projectID := range projectIDs {
				// API token grants hold their projects with ON DELETE RESTRICT.
				for _, statement := range []string{
					"DELETE FROM api_token_projects WHERE project_id = $1",
					"UPDATE api_tokens SET project_id = NULL WHERE project_id = $1",
					"DELETE FROM projects WHERE id = $1",
				} {
					if _, err := tx.ExecContext(ctx, statement, projectID); err != nil {
						return false, err
					}
				}
			}
			return false, nil
		})
		if err != nil {
			return err
		}
		if done {
			break
		}
	}
	for _, workspaceID := range expired {
		if err := s.purgeWorkspace(ctx, workspaceID, now, summary); err != nil {
			return err
		}
	}
	if _, err := s.deleteInBatches(ctx, "outbox_events", "created_at < $1", now.Int64()-7*24*60*60*1000,
		purgeRowBatch); err != nil {
		return err
	}
	auditCutoff := now.Int64() - auditRetentionMillis
	purged, err := s.deleteInBatches(ctx, "audit_events", "occurred_at < $1", auditCutoff, purgeRowBatch)
	if err != nil {
		return err
	}
	summary.AuditEventsPurged += purged
	_, err = s.inGlobalTx(ctx, func(tx *sql.Tx) (bool, error) {
		_, err := tx.ExecContext(ctx, "DELETE FROM security_probe_summaries WHERE last_attempt_at < $1", auditCutoff)
		return true, err
	})
	return err
}

// purgeWorkspace deletes an expired workspace in the trash with everything in it.
func (s *Store) purgeWorkspace(ctx context.Context, workspaceID string, now timestamp.Millis, summary *MaintenanceSummary) error {
	purged, err := s.deleteInBatches(ctx, "attachment_references", "workspace_id = $1", workspaceID, purgeRowBatch)
	if err != nil {
		return err
	}
	summary.AttachmentReferencesPurged += purged
	// Page files, chat files, project icons, mail receipts and the files of outgoing mail hold their blobs with
	// ON DELETE RESTRICT, so they go before the blobs. A workspace has few project icons, so they go in one
	// statement.
	if _, err := s.inGlobalTx(ctx, func(tx *sql.Tx) (bool, error) {
		result, err := tx.ExecContext(ctx, "DELETE FROM project_icons WHERE workspace_id = $1", workspaceID)
		if err != nil {
			return true, err
		}
		icons, err := result.RowsAffected()
		summary.AttachmentReferencesPurged += uint64(icons)
		return true, err
	}); err != nil {
		return err
	}
	for _, table := range []struct {
		name  string
		batch int64
	}{{"page_files", purgeRowBatch}, {"chat_message_files", purgeRowBatch}, {"mail_receipts", purgeBatch},
		{"mail_file_links", purgeRowBatch}, {"mail_draft_files", purgeRowBatch}} {
		purged, err := s.deleteInBatches(ctx, table.name, "workspace_id = $1", workspaceID, table.batch)
		if err != nil {
			return err
		}
		summary.AttachmentReferencesPurged += purged
	}
	// Drive files hold their blobs with ON DELETE RESTRICT too. The items without children go first: the cascade
	// of a folder is not in the row count (SQLite), and has no limit.
	for {
		var rows int64
		if _, err := s.inGlobalTx(ctx, func(tx *sql.Tx) (bool, error) {
			result, err := tx.ExecContext(ctx, "DELETE FROM drive_items WHERE id IN (SELECT item.id FROM drive_items AS item "+
				"WHERE item.workspace_id = $1 AND NOT EXISTS (SELECT 1 FROM drive_items AS child "+
				"WHERE child.parent_id = item.id) LIMIT $2)", workspaceID, purgeDriveRows)
			if err != nil {
				return true, err
			}
			rows, err = result.RowsAffected()
			return true, err
		}); err != nil {
			return err
		}
		summary.AttachmentReferencesPurged += uint64(rows)
		if rows == 0 {
			break
		}
	}
	// A blob that something still references stays, so the batches go on from the last id.
	after := ""
	for {
		done, err := s.inGlobalTx(ctx, func(tx *sql.Tx) (bool, error) {
			rows, err := tx.QueryContext(ctx, "SELECT id, storage_key FROM attachment_blobs "+
				"WHERE workspace_id = $1 AND id > $2 ORDER BY id LIMIT $3", workspaceID, after, purgeBatch)
			if err != nil {
				return false, err
			}
			var blobs [][2]string
			for rows.Next() {
				var blob [2]string
				if err := rows.Scan(&blob[0], &blob[1]); err != nil {
					rows.Close()
					return false, err
				}
				blobs = append(blobs, blob)
			}
			rows.Close()
			if err := rows.Err(); err != nil || len(blobs) == 0 {
				return true, err
			}
			after = blobs[len(blobs)-1][0]
			for _, blob := range blobs {
				var references int64
				if err := tx.QueryRowContext(ctx, files.BlobReferenceCount, blob[0], blob[0]).Scan(&references); err != nil {
					return false, err
				}
				if references != 0 {
					continue
				}
				if _, err := tx.ExecContext(ctx, "INSERT INTO attachment_file_deletions "+
					"(id, path_kind, path, created_at) VALUES ($1, 'blob', $2, $3) ON CONFLICT DO NOTHING",
					id.New(), blob[1], now); err != nil {
					return false, err
				}
				result, err := tx.ExecContext(ctx, "DELETE FROM attachment_blobs WHERE id = $1", blob[0])
				if err != nil {
					return false, err
				}
				deleted, err := result.RowsAffected()
				if err != nil {
					return false, err
				}
				summary.AttachmentBlobsPurged += uint64(deleted)
			}
			return false, nil
		})
		if err != nil {
			return err
		}
		if done {
			break
		}
	}
	for {
		done, err := s.inGlobalTx(ctx, func(tx *sql.Tx) (bool, error) {
			rows, err := tx.QueryContext(ctx, "SELECT id, temporary_path FROM pending_uploads WHERE workspace_id = $1 "+
				"ORDER BY id LIMIT $2", workspaceID, purgeBatch)
			if err != nil {
				return false, err
			}
			var pending [][2]string
			for rows.Next() {
				var upload [2]string
				if err := rows.Scan(&upload[0], &upload[1]); err != nil {
					rows.Close()
					return false, err
				}
				pending = append(pending, upload)
			}
			rows.Close()
			if err := rows.Err(); err != nil || len(pending) == 0 {
				return true, err
			}
			for _, upload := range pending {
				if _, err := tx.ExecContext(ctx, "INSERT INTO attachment_file_deletions "+
					"(id, path_kind, path, created_at) VALUES ($1, 'temporary', $2, $3) ON CONFLICT DO NOTHING",
					id.New(), upload[1], now); err != nil {
					return false, err
				}
				result, err := tx.ExecContext(ctx, "DELETE FROM pending_uploads WHERE id = $1", upload[0])
				if err != nil {
					return false, err
				}
				deleted, err := result.RowsAffected()
				if err != nil {
					return false, err
				}
				summary.PendingUploadsPurged += uint64(deleted)
			}
			return false, nil
		})
		if err != nil {
			return err
		}
		if done {
			break
		}
	}
	// Tasks go before the workspace cascade: tasks.status_id is ON DELETE RESTRICT, and SQLite may cascade into
	// task_statuses first. Pages before teamspaces (pages.teamspace_id cascades), teamspaces before the
	// workspace, so no cascade order is left to SQLite.
	for _, table := range []string{"tasks", "pages"} {
		if _, err := s.deleteInBatches(ctx, table, "workspace_id = $1", workspaceID, purgeBatch); err != nil {
			return err
		}
	}
	_, err = s.inGlobalTx(ctx, func(tx *sql.Tx) (bool, error) {
		if _, err := tx.ExecContext(ctx, "DELETE FROM teamspaces WHERE workspace_id = $1", workspaceID); err != nil {
			return true, err
		}
		result, err := tx.ExecContext(ctx, "DELETE FROM workspaces WHERE id = $1", workspaceID)
		if err != nil {
			return true, err
		}
		deleted, err := result.RowsAffected()
		summary.WorkspacesPurged += uint64(deleted)
		return true, err
	})
	return err
}

// deleteInBatches deletes the rows of table that match predicate (its one parameter is key), batch rows per
// write transaction, and returns how many rows went.
func (s *Store) deleteInBatches(ctx context.Context, table, predicate string, key any, batch int64) (uint64, error) {
	statement := fmt.Sprintf("DELETE FROM %[1]s WHERE id IN (SELECT id FROM %[1]s WHERE %[2]s LIMIT $2)", table, predicate)
	var deleted uint64
	for {
		var rows int64
		if _, err := s.inGlobalTx(ctx, func(tx *sql.Tx) (bool, error) {
			result, err := tx.ExecContext(ctx, statement, key, batch)
			if err != nil {
				return true, err
			}
			rows, err = result.RowsAffected()
			return true, err
		}); err != nil {
			return deleted, err
		}
		deleted += uint64(rows)
		if rows < batch {
			return deleted, nil
		}
	}
}

func (s *Store) recordMaintenance(ctx context.Context, summary MaintenanceSummary) error {
	_, err := s.inGlobalTx(ctx, func(tx *sql.Tx) (bool, error) {
		_, err := tx.ExecContext(ctx, "INSERT INTO maintenance_summaries (id, kind, workspaces_purged, audit_events_purged, "+
			"attachment_references_purged, attachment_blobs_purged, pending_uploads_purged, files_purged, occurred_at) "+
			"VALUES ($1, 'workspace.retention', $2, $3, $4, $5, $6, 0, $7)", id.New(), int64(summary.WorkspacesPurged),
			int64(summary.AuditEventsPurged), int64(summary.AttachmentReferencesPurged),
			int64(summary.AttachmentBlobsPurged), int64(summary.PendingUploadsPurged), summary.OccurredAt)
		return true, err
	})
	return err
}

// purgeAttachmentFiles calls the store with no write transaction open: a release waits on S3, and the write lock
// is one for the whole cluster. The queue row goes first, in a short transaction that also reads whether the
// file is in use again; the store is called after the commit. Each row holds the blob operation lock that
// uploads also take.
func (r *Retention) purgeAttachmentFiles(ctx context.Context) (uint64, error) {
	s := r.store
	type deletion struct {
		id, pathKind, path string
		createdAt          int64
	}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT id, path_kind, path, created_at FROM attachment_file_deletions "+
		"ORDER BY created_at, id")
	if err != nil {
		return 0, err
	}
	var queue []deletion
	for rows.Next() {
		var d deletion
		if err := rows.Scan(&d.id, &d.pathKind, &d.path, &d.createdAt); err != nil {
			rows.Close()
			return 0, err
		}
		queue = append(queue, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var purged uint64
	var failure error
	for _, d := range queue {
		var liveSQL string
		switch d.pathKind {
		case "blob":
			liveSQL = "SELECT COUNT(*) FROM attachment_blobs WHERE storage_key = $1"
		case "temporary":
			liveSQL = "SELECT COUNT(*) FROM pending_uploads WHERE temporary_path = $1 AND state IN ('receiving', 'staged')"
		default:
			continue
		}
		removed, releaseErr, err := r.purgeFile(ctx, d.id, d.pathKind, d.path, liveSQL)
		if err != nil {
			return purged, err
		}
		if releaseErr != nil {
			// The row goes back, so the next run tries again (this run read its rows before). If that fails too,
			// the file is untracked and reconcile deletes it.
			if err := s.requeueFileDeletion(ctx, d.id, d.pathKind, d.path, d.createdAt); err != nil {
				slog.Warn("a file deletion was not queued again", "error", err.Error(), "path", d.path)
			}
			// One file that fails does not hold up the others; an unreachable bucket fails them all.
			slog.Warn("a file could not be deleted; retrying on the next run", "error", releaseErr.Error(),
				"path", d.path)
			if failure == nil {
				failure = releaseErr
			}
			if files.IsUnreachable(releaseErr) {
				break
			}
			continue
		}
		purged += removed
	}
	if purged != 0 {
		if _, err := s.db.Pool().ExecContext(ctx, "UPDATE maintenance_summaries SET files_purged = files_purged + $1 "+
			"WHERE id = (SELECT id FROM maintenance_summaries WHERE kind = 'workspace.retention' "+
			"ORDER BY occurred_at DESC, id DESC LIMIT 1)", int64(purged)); err != nil {
			return purged, err
		}
	}
	return purged, failure
}

// purgeFile removes one queue row and, when nothing uses the file any more, the file. releaseErr is the store's
// error; err a database error.
func (r *Retention) purgeFile(ctx context.Context, rowID, pathKind, path, liveSQL string) (removed uint64, releaseErr, err error) {
	release, err := r.mutations.BeginOperation(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer release()
	var live, rows int64
	if _, err := r.store.inGlobalTx(ctx, func(tx *sql.Tx) (bool, error) {
		if err := tx.QueryRowContext(ctx, liveSQL, path).Scan(&live); err != nil {
			return true, err
		}
		result, err := tx.ExecContext(ctx, "DELETE FROM attachment_file_deletions WHERE id = $1", rowID)
		if err != nil {
			return true, err
		}
		rows, err = result.RowsAffected()
		return true, err
	}); err != nil {
		return 0, nil, err
	}
	if rows == 0 {
		return 0, nil, nil
	}
	if live == 0 {
		if pathKind == "blob" {
			releaseErr = r.blobs.Release(ctx, path)
		} else {
			releaseErr = r.blobs.DeleteTemporary(ctx, path)
		}
	}
	return uint64(rows), releaseErr, nil
}

func (s *Store) requeueFileDeletion(ctx context.Context, rowID, pathKind, path string, createdAt int64) error {
	_, err := s.inGlobalTx(ctx, func(tx *sql.Tx) (bool, error) {
		_, err := tx.ExecContext(ctx, "INSERT INTO attachment_file_deletions (id, path_kind, path, created_at) "+
			"VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING", rowID, pathKind, path, createdAt)
		return true, err
	})
	return err
}

func (s *Store) ids(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.db.Pool().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		list = append(list, value)
	}
	return list, rows.Err()
}

// inGlobalTx runs one write transaction in the global scope; run says whether the caller's loop is done.
func (s *Store) inGlobalTx(ctx context.Context, run func(tx *sql.Tx) (bool, error)) (bool, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	done, err := run(tx)
	if err != nil {
		return done, err
	}
	return done, tx.Commit()
}

func txIDs(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		list = append(list, value)
	}
	return list, rows.Err()
}
