package tasks

// Owner: CORE-SUBREL. Sub-issues (spec 2026-09-27-sub-issues-design.md): parent validation, tree reads and the
// sub-issue automation. Every *InTx function runs inside the caller's write transaction. visibleParentFrom,
// visibleParentWhere and parentSubquery are in columns.go; taskfilter.HasVisibleParentSQL is the visible-parent SQL condition.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// maxDepth bounds walks over parent_task_id. The store never lets a cycle in; the bound only keeps a corrupt
// database from looping.
const maxDepth int64 = 1_000

// validateParentInTx is validate_parent_in_tx (taskID nil for a new task, which cannot be anyone's ancestor yet).
// A self-parent, or a parent that has taskID among its ancestors, is ErrParentCycle; a parent that is missing, in
// another workspace, in the trash, in a trashed project or in a project out of scope is ErrParentInvalid.
func validateParentInTx(ctx context.Context, tx *sql.Tx, scope access.Scope, workspaceID id.ID, taskID *id.ID,
	parentID id.ID) error {
	if taskID != nil && *taskID == parentID {
		return ErrParentCycle
	}
	var live db.Flag
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM tasks JOIN projects ON projects.id = tasks.project_id "+
		"WHERE tasks.id = $1 AND tasks.workspace_id = $2 AND tasks.deleted_at IS NULL "+
		"AND projects.deleted_at IS NULL AND "+scope.Project("tasks.project_id")+")",
		parentID, workspaceID).Scan(&live); err != nil {
		return err
	}
	if !live {
		return ErrParentInvalid
	}
	if taskID == nil {
		return nil
	}
	// Walk up from the new parent; UNION (not UNION ALL) stops on repeated ids.
	var cycle db.Flag
	if err := tx.QueryRowContext(ctx, "WITH RECURSIVE chain(id) AS ( "+
		"SELECT $1 "+
		"UNION "+
		"SELECT tasks.parent_task_id FROM tasks JOIN chain ON tasks.id = chain.id "+
		"WHERE tasks.parent_task_id IS NOT NULL "+
		") "+
		"SELECT EXISTS (SELECT 1 FROM chain WHERE id = $2)", parentID, *taskID).Scan(&cycle); err != nil {
		return err
	}
	if cycle {
		return ErrParentCycle
	}
	return nil
}

// ancestors is the visible ancestors of a task, root first (GET /tasks/{id}). The walk stops at the first hidden
// ancestor, as the parent field does, so the chain always ends at the task's parent.
func ancestors(ctx context.Context, q db.Querier, scope access.Scope, taskID id.ID) ([]TaskRef, error) {
	visible := visibleParentWhere(scope)
	rows, err := q.QueryContext(ctx, "WITH RECURSIVE chain(id, project_id, project_key, number, title, parent_task_id, depth) AS ( "+
		"SELECT parent.id, parent.project_id, parent_project.project_key, parent.number, parent.title, "+
		"parent.parent_task_id, 1 FROM tasks AS child, "+visibleParentFrom+" "+
		"WHERE child.id = $1 AND parent.id = child.parent_task_id AND "+visible+" "+
		"UNION ALL "+
		"SELECT parent.id, parent.project_id, parent_project.project_key, parent.number, parent.title, "+
		"parent.parent_task_id, chain.depth + 1 FROM chain, "+visibleParentFrom+" "+
		"WHERE parent.id = chain.parent_task_id AND "+visible+" AND chain.depth < $2 "+
		") "+
		"SELECT id, project_id, project_key, number, title FROM chain ORDER BY depth DESC", taskID, maxDepth)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	refs := []TaskRef{}
	for rows.Next() {
		var ref TaskRef
		var number sql.NullInt64
		if err := rows.Scan(&ref.ID, &ref.ProjectID, &ref.ProjectKey, &number, &ref.Title); err != nil {
			return nil, err
		}
		ref.Number = number.Int64
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}

// descendantsSQL is the recursive "every descendant of $1" query of liveDescendants and trashedWith. predicate is
// tested against tasks.deleted_at in both branches, for example "IS NULL" or "= $2".
func descendantsSQL(predicate string) string {
	return fmt.Sprintf("WITH RECURSIVE subtree(id) AS ( "+
		"SELECT id FROM tasks WHERE parent_task_id = $1 AND deleted_at %s "+
		"UNION "+
		"SELECT tasks.id FROM tasks JOIN subtree ON tasks.parent_task_id = subtree.id "+
		"WHERE tasks.deleted_at %s "+
		") "+
		"SELECT id FROM subtree ORDER BY id", predicate, predicate)
}

// liveDescendants is the live descendants of root at every depth (not root itself).
func liveDescendants(ctx context.Context, q db.Querier, root id.ID) ([]id.ID, error) {
	return queryIDs(ctx, q, descendantsSQL("IS NULL"), root)
}

// trashedWith is the descendants of root trashed together with it: the walk only passes through tasks whose
// deleted_at equals deletedAt, so a subtree trashed earlier on its own is left out.
func trashedWith(ctx context.Context, q db.Querier, root id.ID, deletedAt timestamp.Millis) ([]id.ID, error) {
	return queryIDs(ctx, q, descendantsSQL("= $2"), root, deletedAt)
}

// trashedWithCounts is len(trashedWith(root, root.deleted_at)) for every root in one query (the trash page's
// "+N sub-issues"). Roots without such descendants are absent from the map.
func trashedWithCounts(ctx context.Context, q db.Querier, roots []id.ID) (map[id.ID]int64, error) {
	counts := map[id.ID]int64{}
	if len(roots) == 0 {
		return counts, nil
	}
	query := db.NewSqlBuilder("WITH RECURSIVE subtree(root, id, deleted_at) AS ( " +
		"SELECT root.id, tasks.id, tasks.deleted_at FROM tasks " +
		"JOIN tasks AS root ON root.id = tasks.parent_task_id AND root.deleted_at = tasks.deleted_at " +
		"WHERE root.id IN (")
	ids := query.Separated(", ")
	for _, root := range roots {
		ids.PushBind(root)
	}
	query.Push(") " +
		"UNION " +
		"SELECT subtree.root, tasks.id, tasks.deleted_at FROM tasks " +
		"JOIN subtree ON tasks.parent_task_id = subtree.id AND tasks.deleted_at = subtree.deleted_at " +
		") " +
		"SELECT root, COUNT(*) AS count FROM subtree GROUP BY root")
	rows, err := q.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var root id.ID
		var count int64
		if err := rows.Scan(&root, &count); err != nil {
			return nil, err
		}
		counts[root] = count
	}
	return counts, rows.Err()
}

// taskIsLiveInTx is task_is_live_in_tx: whether the task itself is out of the trash. Restore (and GitHub's
// un-trash) detach a task only from a parent that is still in the trash; a parent whose project is in the trash
// stays linked. validateParentInTx is stricter because it gates picking a new parent, which must be visible.
func taskIsLiveInTx(ctx context.Context, tx *sql.Tx, taskID id.ID) (bool, error) {
	var live db.Flag
	err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM tasks WHERE id = $1 AND deleted_at IS NULL)",
		taskID).Scan(&live)
	return bool(live), err
}

// taskSnapshot is the fields the automation compares before and after a write (TaskSnapshot).
type taskSnapshot struct {
	category     string
	parentTaskID *id.ID
	projectID    id.ID
}

// isClosed: closed for the automation, the done categories (completed, cancelled, duplicate).
func isClosed(category string) bool {
	return category == "completed" || category == "cancelled" || category == "duplicate"
}

// snapshotInTx is snapshot_in_tx; nil when the task is gone.
func snapshotInTx(ctx context.Context, tx *sql.Tx, taskID id.ID) (*taskSnapshot, error) {
	var snapshot taskSnapshot
	err := tx.QueryRowContext(ctx, "SELECT tasks.project_id, tasks.parent_task_id, task_statuses.category FROM tasks "+
		"JOIN task_statuses ON task_statuses.id = tasks.status_id WHERE tasks.id = $1", taskID).
		Scan(&snapshot.projectID, &snapshot.parentTaskID, &snapshot.category)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &snapshot, nil
}

// projectIDOfInTx is project_id_of_in_tx: the project of the task even when it or its project is in the trash
// (audit rows use it to build identifiers of hidden tasks); nil for a nil task or a missing one.
func projectIDOfInTx(ctx context.Context, tx *sql.Tx, taskID *id.ID) (*id.ID, error) {
	if taskID == nil {
		return nil, nil
	}
	var projectID id.ID
	err := tx.QueryRowContext(ctx, "SELECT project_id FROM tasks WHERE id = $1", *taskID).Scan(&projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &projectID, nil
}

func sameID(a, b *id.ID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// runAutomationInTx is run_automation_in_tx: rules B then A for taskID, which the caller's own write changed from
// before to after (spec §4). after must be read right after that write and before any automation runs, so a task
// the automation closed never looks like the caller closed it.
func runAutomationInTx(ctx context.Context, tx *sql.Tx, actor automationActor, taskID id.ID, before, after *taskSnapshot,
	autoClosed *[]AutoClosed) error {
	becameClosed := !isClosed(before.category) && isClosed(after.category)
	// A child moving between closed categories into completed (cancelled -> completed) can now satisfy rule A's
	// "at least one completed" clause.
	becameCompleted := before.category != "completed" && after.category == "completed"
	if becameClosed && (after.category == "completed" || after.category == "cancelled") {
		closes, err := closesSubIssuesInTx(ctx, tx, after.projectID)
		if err != nil {
			return err
		}
		if closes {
			if err := closeDescendantsInTx(ctx, tx, actor, taskID, after.category, autoClosed); err != nil {
				return err
			}
		}
	}
	parentChanged := !sameID(before.parentTaskID, after.parentTaskID)
	// A closed task moved under a new parent can complete it too (rule A).
	joinedClosed := parentChanged && isClosed(after.category)
	if (becameClosed || becameCompleted || joinedClosed) && after.parentTaskID != nil {
		if err := closeAncestorsInTx(ctx, tx, actor, *after.parentTaskID, taskID, autoClosed); err != nil {
			return err
		}
	}
	if parentChanged && before.parentTaskID != nil {
		return closeAncestorsInTx(ctx, tx, actor, *before.parentTaskID, taskID, autoClosed)
	}
	return nil
}

func closesSubIssuesInTx(ctx context.Context, tx *sql.Tx, projectID id.ID) (bool, error) {
	var flag db.Flag
	err := tx.QueryRowContext(ctx, "SELECT auto_close_sub_issues FROM projects WHERE id = $1", projectID).Scan(&flag)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return bool(flag), err
}

// firstStatusInTx is the project's first status of category (lowest position, then id), nil when it has none.
func firstStatusInTx(ctx context.Context, tx *sql.Tx, projectID id.ID, category string) (*id.ID, error) {
	var statusID id.ID
	err := tx.QueryRowContext(ctx, "SELECT id FROM task_statuses WHERE project_id = $1 AND category = $2 "+
		"ORDER BY position, id LIMIT 1", projectID, category).Scan(&statusID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &statusID, nil
}

// closeDescendantsInTx is rule B: every open live descendant of root (at every depth, walking through closed ones)
// moves to its own project's first status of category (completed or cancelled); tasks in trashed projects and
// projects without such a status are skipped.
func closeDescendantsInTx(ctx context.Context, tx *sql.Tx, actor automationActor, root id.ID, category string,
	autoClosed *[]AutoClosed) error {
	descendants, err := liveDescendants(ctx, tx, root)
	if err != nil {
		return err
	}
	targets := map[id.ID]*id.ID{}
	for _, taskID := range descendants {
		var projectID, from id.ID
		err := tx.QueryRowContext(ctx, "SELECT tasks.project_id, tasks.status_id FROM tasks "+
			"JOIN projects ON projects.id = tasks.project_id "+
			"JOIN task_statuses ON task_statuses.id = tasks.status_id "+
			"WHERE tasks.id = $1 AND projects.deleted_at IS NULL "+
			"AND task_statuses.category NOT IN ('completed', 'cancelled', 'duplicate')", taskID).Scan(&projectID, &from)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		target, known := targets[projectID]
		if !known {
			if target, err = firstStatusInTx(ctx, tx, projectID, category); err != nil {
				return err
			}
			targets[projectID] = target
		}
		if target != nil {
			if err := closeInTx(ctx, tx, actor, taskID, from, *target, root, "parent_closed", autoClosed); err != nil {
				return err
			}
		}
	}
	return nil
}

// closeAncestorsInTx is rule A for parentID, then upward: an open parent whose live direct children are all closed
// with at least one completed moves to its project's first completed status.
func closeAncestorsInTx(ctx context.Context, tx *sql.Tx, actor automationActor, parentID, sourceID id.ID,
	autoClosed *[]AutoClosed) error {
	for range maxDepth {
		var (
			from, projectID id.ID
			grandparent     *id.ID
			category        string
			autoCloseParent db.Flag
		)
		err := tx.QueryRowContext(ctx, "SELECT tasks.status_id, tasks.project_id, tasks.parent_task_id, task_statuses.category, "+
			"projects.auto_close_parent FROM tasks "+
			"JOIN projects ON projects.id = tasks.project_id "+
			"JOIN task_statuses ON task_statuses.id = tasks.status_id "+
			"WHERE tasks.id = $1 AND tasks.deleted_at IS NULL AND projects.deleted_at IS NULL", parentID).
			Scan(&from, &projectID, &grandparent, &category, &autoCloseParent)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !bool(autoCloseParent) || isClosed(category) {
			return nil
		}
		var total, open, completed int64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*), "+
			"COUNT(CASE WHEN task_statuses.category NOT IN ('completed', 'cancelled', 'duplicate') THEN 1 END), "+
			"COUNT(CASE WHEN task_statuses.category = 'completed' THEN 1 END) "+
			"FROM tasks JOIN projects ON projects.id = tasks.project_id "+
			"JOIN task_statuses ON task_statuses.id = tasks.status_id "+
			"WHERE tasks.parent_task_id = $1 AND tasks.deleted_at IS NULL AND projects.deleted_at IS NULL",
			parentID).Scan(&total, &open, &completed); err != nil {
			return err
		}
		if total == 0 || open > 0 || completed == 0 {
			return nil
		}
		target, err := firstStatusInTx(ctx, tx, projectID, "completed")
		if err != nil || target == nil {
			return err
		}
		if err := closeInTx(ctx, tx, actor, parentID, from, *target, sourceID, "sub_issues_done", autoClosed); err != nil {
			return err
		}
		if grandparent == nil {
			return nil
		}
		sourceID, parentID = parentID, *grandparent
	}
	return nil
}

func closeInTx(ctx context.Context, tx *sql.Tx, actor automationActor, taskID, from, to, sourceID id.ID, reason string,
	autoClosed *[]AutoClosed) error {
	// updated_at drives the completed_at trigger from 0033.
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET status_id = $1, version = version + 1, updated_at = $2 "+
		"WHERE id = $3 AND deleted_at IS NULL", to, actor.Now, taskID); err != nil {
		return err
	}
	// The source's project lets the activity feed build its identifier (ORB-91C0).
	var sourceProjectID string
	if err := tx.QueryRowContext(ctx, "SELECT project_id FROM tasks WHERE id = $1", sourceID).
		Scan(&sourceProjectID); err != nil {
		return err
	}
	metadata := map[string]any{
		"source_task_id":    sourceID,
		"source_project_id": sourceProjectID,
		"from_status_id":    from,
		"to_status_id":      to,
		"reason":            reason,
	}
	// Same shape as the other integration audits (recordRelationAudit).
	actorID := &actor.ActorID
	if account := actor.ServiceAccount; account != nil {
		metadata["actor_service_account_id"] = account.ID
		metadata["actor_service_account_name"] = account.Name
		actorID = nil
	}
	if err := audit.Record(ctx, tx, actor.WorkspaceID, audit.Entry{ActorID: actorID, Action: "task.auto_closed",
		Outcome: audit.Success, ResourceType: "task", ResourceID: &taskID, RequestID: actor.RequestID,
		Metadata: metadata, Now: actor.Now}); err != nil {
		return err
	}
	*autoClosed = append(*autoClosed, AutoClosed{ID: taskID, StatusID: to})
	return nil
}
