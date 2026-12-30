package tasks

// Owner: CORE-WRITES. Create, import, update, bulk update and reorder tasks. The
// validation helpers are in core_write_validate.go and the routes in core_write_routes.go.

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// TaskPosition is one item of ReorderTasks: the task, the version the caller saw, and its new position.
type TaskPosition = reorderEntry

// CreateTask is create_task: a new task, with what the sub-issue automation changed.
func (s *Store) CreateTask(ctx context.Context, workspaceID, actorID id.ID, input CreateTask, requestID string,
	now timestamp.Millis) (TaskUpdateOutcome, error) {
	return s.insertTask(ctx, id.New(), workspaceID, actorID, &input, nil, requestID, now)
}

// ImportTask creates a task copied from another tool under a caller-chosen id (import_task). Unlike CreateTask it
// notifies nobody and runs no sub-issue automation; source keeps the source tool's dates, number, creator and ID.
func (s *Store) ImportTask(ctx context.Context, taskID, workspaceID, actorID id.ID, input CreateTask,
	source ImportedTask, requestID string, now timestamp.Millis) (TaskRecord, error) {
	outcome, err := s.insertTask(ctx, taskID, workspaceID, actorID, &input, &source, requestID, now)
	return outcome.Task, err
}

// insertTask inserts a task; source nil is an interactive create.
func (s *Store) insertTask(ctx context.Context, taskID, workspaceID, actorID id.ID, input *CreateTask,
	source *ImportedTask, requestID string, now timestamp.Millis) (TaskUpdateOutcome, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return TaskUpdateOutcome{}, err
	}
	defer tx.Rollback()
	outcome, err := s.insertTaskInTx(ctx, tx, taskID, workspaceID, actorID, input, source, requestID, now)
	if err != nil {
		return TaskUpdateOutcome{}, err
	}
	if err = tx.Commit(); err != nil {
		return TaskUpdateOutcome{}, err
	}
	return outcome, nil
}

// CreateAlertTask shares the transaction with the alert decision and chat message.
// Automatic actions use the service identity. Human approvals use the caller.
func (s *Store) CreateAlertTask(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, account *ServiceAccount, input CreateTask, requestID string, now timestamp.Millis) (TaskRecord, error) {
	store := *s
	store.integration = account
	outcome, err := store.insertTaskInTx(ctx, tx, id.New(), workspaceID, actorID, &input, nil, requestID, now)
	return outcome.Task, err
}

func (s *Store) insertTaskInTx(ctx context.Context, tx *sql.Tx, taskID, workspaceID, actorID id.ID, input *CreateTask, source *ImportedTask, requestID string, now timestamp.Millis) (TaskUpdateOutcome, error) {
	interactive := source == nil
	if input.DueStartAt != nil && (input.DueAt == nil || *input.DueStartAt > *input.DueAt) {
		return TaskUpdateOutcome{}, Invalid("due_start_at")
	}
	if err := validateEstimate(input.Estimate); err != nil {
		return TaskUpdateOutcome{}, err
	}
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return TaskUpdateOutcome{}, err
	}
	scope := access.ScopeOf(actor)
	if err := s.requireGrantedProject(input.ProjectID); err != nil {
		return TaskUpdateOutcome{}, err
	}
	// The new sub-issue joins its parent's tree, which task automation can change.
	if input.ParentTaskID != nil {
		if err := s.checkProjectGrant(ctx, tx, workspaceID, *input.ParentTaskID); err != nil {
			return TaskUpdateOutcome{}, err
		}
	}
	if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitTasks, 1); err != nil {
		return TaskUpdateOutcome{}, err
	}
	if err := validateProjectStatus(ctx, tx, scope, workspaceID, input.ProjectID, input.StatusID); err != nil {
		return TaskUpdateOutcome{}, err
	}
	category, err := statusCategoryInTx(ctx, tx, workspaceID, input.StatusID)
	if err != nil {
		return TaskUpdateOutcome{}, err
	}
	if category == relationDuplicate {
		return TaskUpdateOutcome{}, Invalid("status_id")
	}
	if err := validateAssignees(ctx, tx, workspaceID, input.AssigneeIDs); err != nil {
		return TaskUpdateOutcome{}, err
	}
	if err := validateAssigneesSeeProject(ctx, tx, input.ProjectID, input.AssigneeIDs); err != nil {
		return TaskUpdateOutcome{}, err
	}
	if err := validateLabels(ctx, tx, workspaceID, input.ProjectID, input.LabelIDs); err != nil {
		return TaskUpdateOutcome{}, err
	}
	if err := validatePlan(ctx, tx, planMilestone, input.ProjectID, input.MilestoneID); err != nil {
		return TaskUpdateOutcome{}, err
	}
	if err := validatePlan(ctx, tx, planCycle, input.ProjectID, input.CycleID); err != nil {
		return TaskUpdateOutcome{}, err
	}
	if input.ParentTaskID != nil {
		if err := validateParentInTx(ctx, tx, scope, workspaceID, nil, *input.ParentTaskID); err != nil {
			return TaskUpdateOutcome{}, err
		}
	}
	imported := ImportedTask{}
	if source != nil {
		imported = *source
	}
	if imported.CreatorID != nil {
		if err := validateMember(ctx, tx, workspaceID, *imported.CreatorID, "creator_id"); err != nil {
			return TaskUpdateOutcome{}, err
		}
	}
	if imported.Number != nil {
		// Any task holds its number for good, trashed ones included (tasks_project_number).
		var taken int64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE project_id = $1 AND number = $2",
			input.ProjectID, *imported.Number).Scan(&taken); err != nil {
			return TaskUpdateOutcome{}, err
		}
		if taken > 0 {
			return TaskUpdateOutcome{}, ErrConflict
		}
	}
	// A member named as the creator replaces the token's service account.
	var serviceAccountID *id.ID
	if account := s.serviceAccount(); account != nil && imported.CreatorID == nil {
		serviceAccountID = &account.ID
	}
	blocks, err := insertTaskRowsInTx(ctx, tx, taskID, workspaceID, actorID, serviceAccountID, input, &imported, nil, now)
	if err != nil {
		return TaskUpdateOutcome{}, err
	}
	notifies := interactive && s.notifies()
	if blocks != nil && notifies {
		// everyone the new description mentions is newly mentioned
		if err := notifyDescriptionMentions(ctx, tx, workspaceID, taskID, nil, blocks, actorID, now); err != nil {
			return TaskUpdateOutcome{}, err
		}
	}
	if notifies {
		if err := notifyUsers(ctx, tx, workspaceID, actorID, NotificationRequest{Kind: "task_assigned", TaskID: taskID,
			Recipients: input.AssigneeIDs}, now); err != nil {
			return TaskUpdateOutcome{}, err
		}
	}
	if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task.created", "task", taskID, requestID, nil, now); err != nil {
		return TaskUpdateOutcome{}, err
	}
	// Rule A: a sub-issue created closed can complete its parent (an open one never does).
	autoClosed := []AutoClosed{}
	if interactive && input.ParentTaskID != nil {
		automation := s.automationActor(workspaceID, actorID, requestID, now)
		if err := closeAncestorsInTx(ctx, tx, automation, *input.ParentTaskID, taskID, &autoClosed); err != nil {
			return TaskUpdateOutcome{}, err
		}
		// A recurring parent the new sub-issue closed repeats.
		if err := s.spawnNextInTx(ctx, tx, automation); err != nil {
			return TaskUpdateOutcome{}, err
		}
	}
	if imported.Trashed {
		// Start retention here. The original creation time may be years ago.
		deleted := timestamp.Now()
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET deleted_at = $1 WHERE workspace_id = $2 AND id = $3", deleted, workspaceID, taskID); err != nil {
			return TaskUpdateOutcome{}, err
		}
		if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task.deleted", "task", taskID, requestID, nil, deleted); err != nil {
			return TaskUpdateOutcome{}, err
		}
	}
	task, err := taskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, taskID, imported.Trashed)
	if err != nil {
		return TaskUpdateOutcome{}, err
	}
	return TaskUpdateOutcome{Task: task, AutoClosed: autoClosed}, nil
}

// automationActor is the automation actor of a write of this store.
func (s *Store) automationActor(workspaceID, actorID id.ID, requestID string, now timestamp.Millis) automationActor {
	return automationActor{WorkspaceID: workspaceID, ActorID: actorID, ServiceAccount: s.serviceAccount(),
		RequestID: requestID, Now: now}
}

// insertTaskRowsInTx is insert_task_rows_in_tx: the stored blocks of the description (nil for markdown).
func insertTaskRowsInTx(ctx context.Context, tx *sql.Tx, taskID, workspaceID, actorID id.ID,
	creatorServiceAccountID *id.ID, input *CreateTask, source *ImportedTask, recurrenceID *string,
	now timestamp.Millis) ([]any, error) {
	var position int64
	if input.Position != nil {
		position = *input.Position
	} else if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(position) + 1, 0) FROM tasks WHERE workspace_id = $1 "+
		"AND project_id = $2 AND status_id = $3 AND deleted_at IS NULL",
		workspaceID, input.ProjectID, input.StatusID).Scan(&position); err != nil {
		return nil, err
	}
	// A markdown description stays markdown until the description is first opened.
	description := input.Description
	var blocks []any
	switch {
	case input.DescriptionJSON != nil:
		description, blocks = DescriptionFromBlocks(workspaceID, taskID, input.DescriptionJSON)
		blocks = nonNilBlocks(blocks)
	case strings.TrimSpace(input.Description) == "":
	default:
		// markdown (API, MCP, chat): converted now, so its mentions notify like typed ones
		converted, err := markdownBlocks(ctx, tx, workspaceID, taskID, input.Description)
		if err != nil {
			return nil, err
		}
		blocks = converted
	}
	var descriptionJSON *string
	if blocks != nil {
		encoded := string(doc.Marshal(blocks))
		descriptionJSON = &encoded
	}
	createdAt := now
	if source.CreatedAt != nil {
		createdAt = *source.CreatedAt
	}
	updatedAt := createdAt
	if source.UpdatedAt != nil {
		updatedAt = *source.UpdatedAt
	}
	creatorID := actorID
	if source.CreatorID != nil {
		creatorID = *source.CreatorID
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, description, "+
		"source_url, priority, position, creator_id, due_start_at, due_at, parent_task_id, version, created_at, "+
		"updated_at, description_json, creator_service_account_id, completed_at, recurrence_id, number, external_id, "+
		"milestone_id, cycle_id, estimate) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, 0, $14, "+
		"$15, $16, $17, CASE WHEN EXISTS (SELECT 1 FROM task_statuses WHERE id = $18 "+
		"AND category IN ('completed', 'cancelled')) THEN CAST($19 AS BIGINT) END, $20, $21, $22, $23, $24, $25)",
		taskID, workspaceID, input.ProjectID, input.StatusID, input.Title, description, input.SourceURL,
		input.Priority, position, creatorID, input.DueStartAt, input.DueAt, input.ParentTaskID, createdAt,
		updatedAt, descriptionJSON, creatorServiceAccountID, input.StatusID, source.CompletedAt, recurrenceID,
		source.Number, source.ExternalID, input.MilestoneID, input.CycleID, input.Estimate)
	// Another request wrote the same external_id first.
	if db.IsUniqueViolation(err) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	if err := replaceAssignees(ctx, tx, taskID, input.AssigneeIDs); err != nil {
		return nil, err
	}
	if err := replaceLabels(ctx, tx, taskID, input.LabelIDs); err != nil {
		return nil, err
	}
	return blocks, nil
}

// markdownBlocks is a markdown description as sanitized blocks, with mentions of the workspace's members.
func markdownBlocks(ctx context.Context, q db.Querier, workspaceID, taskID id.ID, markdown string) ([]any, error) {
	members, err := workspaceMembers(ctx, q, workspaceID)
	if err != nil {
		return nil, err
	}
	return nonNilBlocks(doc.SanitizeBlocksFor(doc.MarkdownToBlocks(markdown, members), taskPolicy(workspaceID, taskID))), nil
}

// nonNilBlocks keeps an empty description (Some(vec![])) apart from no description (None).
func nonNilBlocks(blocks []any) []any {
	if blocks == nil {
		return []any{}
	}
	return blocks
}

// UpdateTask is update_task: one task's PATCH, with what the sub-issue automation changed.
func (s *Store) UpdateTask(ctx context.Context, workspaceID, actorID id.ID, update TaskUpdate, requestID string,
	now timestamp.Millis) (TaskUpdateOutcome, error) {
	// The description's live document is replaced in the same transaction (room lock first).
	var collab hooks.TaskDocWrite
	if update.Changes.changesDescription() {
		w, err := s.writeTaskDoc(ctx, update.ID)
		if err != nil {
			return TaskUpdateOutcome{}, err
		}
		defer w.Close()
		collab = w
	}
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return TaskUpdateOutcome{}, err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return TaskUpdateOutcome{}, err
	}
	scope := access.ScopeOf(actor)
	if err := s.checkUpdateGrants(ctx, tx, workspaceID, &update); err != nil {
		return TaskUpdateOutcome{}, err
	}
	before, err := snapshotInTx(ctx, tx, update.ID)
	if err != nil {
		return TaskUpdateOutcome{}, err
	}
	taskBefore, err := taskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, update.ID, false)
	if err != nil {
		return TaskUpdateOutcome{}, err
	}
	// Read after the description's pending co-edits were stored (the room lock above).
	if update.ExpectedVersion, err = s.expectedVersion(update.ExpectedVersion, taskBefore); err != nil {
		return TaskUpdateOutcome{}, err
	}
	blocks, err := updateTaskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, actorID, &update, requestID, now, s.notifies())
	if err != nil {
		return TaskUpdateOutcome{}, err
	}
	if collab != nil && blocks != nil {
		if err := replaceTaskDoc(ctx, collab, tx, blocks, actorID, now); err != nil {
			return TaskUpdateOutcome{}, err
		}
	}
	after, err := snapshotInTx(ctx, tx, update.ID)
	if err != nil {
		return TaskUpdateOutcome{}, err
	}
	taskAfter, err := taskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, update.ID, false)
	if err != nil {
		return TaskUpdateOutcome{}, err
	}
	if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task.updated", "task", update.ID, requestID,
		map[string]any{"changes": updatedFields(&update, &taskBefore, &taskAfter)}, now); err != nil {
		return TaskUpdateOutcome{}, err
	}
	autoClosed := []AutoClosed{}
	automation := s.automationActor(workspaceID, actorID, requestID, now)
	// An import write runs no automation: the source already decided each task's state.
	if before != nil && after != nil && !s.importing {
		if err := runAutomationInTx(ctx, tx, automation, update.ID, before, after, &autoClosed); err != nil {
			return TaskUpdateOutcome{}, err
		}
	}
	if !s.importing {
		if err := s.spawnNextInTx(ctx, tx, automation); err != nil {
			return TaskUpdateOutcome{}, err
		}
	}
	// Re-read: the automation may have changed this task's sub-issue counts.
	task, err := taskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, update.ID, false)
	if err != nil {
		return TaskUpdateOutcome{}, err
	}
	if err := tx.Commit(); err != nil {
		return TaskUpdateOutcome{}, err
	}
	if collab != nil {
		collab.Commit()
	}
	return TaskUpdateOutcome{Task: task, AutoClosed: autoClosed}, nil
}

// checkUpdateGrants: an API token writes only trees of its projects, and moves a task only into one of them.
func (s *Store) checkUpdateGrants(ctx context.Context, tx *sql.Tx, workspaceID id.ID, update *TaskUpdate) error {
	if err := s.checkProjectGrant(ctx, tx, workspaceID, update.ID); err != nil {
		return err
	}
	if err := s.checkTargetGrant(update.Changes.ProjectID); err != nil {
		return err
	}
	// A new parent joins its tree to the task's tree.
	if parent := update.Changes.ParentTaskID; parent.Set && parent.Value != nil {
		return s.checkProjectGrant(ctx, tx, workspaceID, *parent.Value)
	}
	return nil
}

// SwapAssigneeInTx replaces from with to among the assignees of each task, in the caller's transaction and
// without notifications (Settings → Import gives all tasks of an imported person to a member at once). It skips
// deleted tasks and tasks with another assignee who left the workspace, and returns how many tasks changed
// (swap_assignee_in_tx).
func (s *Store) SwapAssigneeInTx(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, taskIDs []id.ID,
	from, to *id.ID, requestID string, now timestamp.Millis) (uint32, error) {
	// An import's own tasks, whatever project the importing member sees.
	scope := access.ScopeAll
	var changed uint32
	for _, taskID := range taskIDs {
		before, err := taskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, taskID, false)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return 0, err
		}
		assignees := []id.ID{}
		for _, assignee := range before.AssigneeIDs {
			if from == nil || assignee != *from {
				assignees = append(assignees, assignee)
			}
		}
		if to != nil && !slices.Contains(assignees, *to) {
			assignees = append(assignees, *to)
		}
		if len(assignees) == len(before.AssigneeIDs) && containsAll(before.AssigneeIDs, assignees) {
			continue
		}
		update := TaskUpdate{ID: taskID, ExpectedVersion: before.Version, Changes: TaskChanges{AssigneeIDs: &assignees}}
		// Validation fails before any write, so the transaction stays usable.
		if _, err := updateTaskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, actorID, &update, requestID, now,
			false); err != nil {
			if invalid := (*InvalidError)(nil); errors.As(err, &invalid) && invalid.Field == "assignee_ids" {
				continue
			}
			return 0, err
		}
		after, err := taskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, taskID, false)
		if err != nil {
			return 0, err
		}
		if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task.updated", "task", taskID, requestID,
			map[string]any{"changes": updatedFields(&update, &before, &after)}, now); err != nil {
			return 0, err
		}
		changed++
	}
	return changed, nil
}

func containsAll(set, values []id.ID) bool {
	for _, value := range values {
		if !slices.Contains(set, value) {
			return false
		}
	}
	return true
}

// BulkUpdateTasks is bulk_update_tasks: every update or none, the tasks in request order.
func (s *Store) BulkUpdateTasks(ctx context.Context, workspaceID, actorID id.ID, updates []TaskUpdate,
	requestID string, now timestamp.Millis) (BulkUpdateOutcome, error) {
	return s.updateManyTasks(ctx, workspaceID, actorID, updates, "task.bulk_updated", requestID, now)
}

// ReorderTasks is reorder_tasks: new positions, every one or none.
func (s *Store) ReorderTasks(ctx context.Context, workspaceID, actorID id.ID, items []TaskPosition, requestID string,
	now timestamp.Millis) ([]TaskRecord, error) {
	updates := make([]TaskUpdate, len(items))
	for i, item := range items {
		position := item.Position
		updates[i] = TaskUpdate{ID: item.ID, ExpectedVersion: item.ExpectedVersion, Changes: TaskChanges{Position: &position}}
	}
	outcome, err := s.updateManyTasks(ctx, workspaceID, actorID, updates, "task.reordered", requestID, now)
	return outcome.Tasks, err
}

// updateManyTasks is update_many_tasks.
func (s *Store) updateManyTasks(ctx context.Context, workspaceID, actorID id.ID, updates []TaskUpdate, action string,
	requestID string, now timestamp.Millis) (BulkUpdateOutcome, error) {
	// Live descriptions are replaced in the same transaction; rooms are locked first, in id order, so two bulk
	// writes never wait on each other's rooms.
	var described []id.ID
	for _, update := range updates {
		if update.Changes.changesDescription() {
			described = append(described, update.ID)
		}
	}
	slices.SortFunc(described, compareIDs)
	described = slices.Compact(described)
	collabs := make(map[id.ID]hooks.TaskDocWrite, len(described))
	defer func() {
		for _, w := range collabs {
			w.Close()
		}
	}()
	for _, taskID := range described {
		w, err := s.writeTaskDoc(ctx, taskID)
		if err != nil {
			return BulkUpdateOutcome{}, err
		}
		collabs[taskID] = w
	}
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return BulkUpdateOutcome{}, err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return BulkUpdateOutcome{}, err
	}
	scope := access.ScopeOf(actor)
	backend := s.db.Backend()
	// Each item's before/after pair brackets its own write only; the automation runs after every write, so its
	// result never depends on the order of the items.
	type snapshotPair struct{ before, after *taskSnapshot }
	snapshots := make([]snapshotPair, 0, len(updates))
	for _, original := range updates {
		update := original
		if err := s.checkUpdateGrants(ctx, tx, workspaceID, &update); err != nil {
			return BulkUpdateOutcome{}, err
		}
		before, err := snapshotInTx(ctx, tx, update.ID)
		if err != nil {
			return BulkUpdateOutcome{}, err
		}
		taskBefore, err := taskInTx(ctx, tx, backend, scope, workspaceID, update.ID, false)
		if err != nil {
			return BulkUpdateOutcome{}, err
		}
		if update.ExpectedVersion, err = s.expectedVersion(update.ExpectedVersion, taskBefore); err != nil {
			return BulkUpdateOutcome{}, err
		}
		blocks, err := updateTaskInTx(ctx, tx, backend, scope, workspaceID, actorID, &update, requestID, now, s.notifies())
		if err != nil {
			return BulkUpdateOutcome{}, err
		}
		if w, ok := collabs[update.ID]; ok && blocks != nil {
			if err := replaceTaskDoc(ctx, w, tx, blocks, actorID, now); err != nil {
				return BulkUpdateOutcome{}, err
			}
		}
		after, err := snapshotInTx(ctx, tx, update.ID)
		if err != nil {
			return BulkUpdateOutcome{}, err
		}
		snapshots = append(snapshots, snapshotPair{before, after})
		// The task's own activity feed shows what changed (a reorder alone changes nothing it shows).
		taskAfter, err := taskInTx(ctx, tx, backend, scope, workspaceID, update.ID, false)
		if err != nil {
			return BulkUpdateOutcome{}, err
		}
		if changes := updatedFields(&update, &taskBefore, &taskAfter); len(changes) > 0 {
			if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task.updated", "task", update.ID, requestID,
				map[string]any{"changes": changes}, now); err != nil {
				return BulkUpdateOutcome{}, err
			}
		}
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, action, "workspace", workspaceID, requestID, now); err != nil {
		return BulkUpdateOutcome{}, err
	}
	// Every item is written before the automation runs, so closing a parent together with its children never
	// leaves a later item with a stale version.
	automation := s.automationActor(workspaceID, actorID, requestID, now)
	autoClosed := []AutoClosed{}
	for i, update := range updates {
		// An import write runs no automation, as in UpdateTask.
		pair := snapshots[i]
		if pair.before != nil && pair.after != nil && !s.importing {
			if err := runAutomationInTx(ctx, tx, automation, update.ID, pair.before, pair.after, &autoClosed); err != nil {
				return BulkUpdateOutcome{}, err
			}
		}
	}
	if err := s.spawnNextInTx(ctx, tx, automation); err != nil {
		return BulkUpdateOutcome{}, err
	}
	tasks := make([]TaskRecord, 0, len(updates))
	for _, update := range updates {
		task, err := taskInTx(ctx, tx, backend, scope, workspaceID, update.ID, false)
		if err != nil {
			return BulkUpdateOutcome{}, err
		}
		tasks = append(tasks, task)
	}
	if err := tx.Commit(); err != nil {
		return BulkUpdateOutcome{}, err
	}
	for _, taskID := range described {
		collabs[taskID].Commit()
	}
	return BulkUpdateOutcome{Tasks: tasks, AutoClosed: autoClosed}, nil
}

// compareIDs orders ids by their bytes.
func compareIDs(a, b id.ID) int { return strings.Compare(string(a[:]), string(b[:])) }

// updateTaskInTx is update_task_in_tx: the task's PATCH inside the caller's transaction, after checking
// update.ExpectedVersion against the stored version. It returns the new description's blocks (non-nil, also when
// empty) when the update writes the description, else nil.
func updateTaskInTx(ctx context.Context, tx *sql.Tx, backend db.Backend, scope access.Scope, workspaceID, actorID id.ID,
	update *TaskUpdate, requestID string, now timestamp.Millis, notify bool) ([]any, error) {
	changes := &update.Changes
	current, err := taskInTx(ctx, tx, backend, scope, workspaceID, update.ID, false)
	if err != nil {
		return nil, err
	}
	if err := checkVersion(update.ExpectedVersion, current.Version, current); err != nil {
		return nil, err
	}
	if changes.DuplicateOfID.Set && changes.StatusID != nil {
		return nil, Invalid("duplicate_of_id")
	}
	projectID := current.ProjectID
	if changes.ProjectID != nil {
		projectID = *changes.ProjectID
	}
	movesProject := projectID != current.ProjectID
	editsContent := changes.Title != nil || changes.changesDescription()
	if editsContent || movesProject {
		var linked db.Flag
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM github_issue_links WHERE workspace_id = $1 "+
			"AND task_id = $2)", workspaceID, update.ID).Scan(&linked); err != nil {
			return nil, err
		}
		if linked {
			// GitHub sync finds the task through its project's repository connection; in another project the
			// next sync would conflict, so a move is refused too.
			if editsContent {
				return nil, ErrGithubContentReadOnly
			}
			return nil, ErrGithubLinkedMove
		}
	}
	// Only these changes can move the task into or out of the Duplicate status.
	duplicateMayChange := changes.DuplicateOfID.Set || changes.StatusID != nil || movesProject
	wasDuplicate := false
	if duplicateMayChange {
		category, err := statusCategoryInTx(ctx, tx, workspaceID, current.StatusID)
		if err != nil {
			return nil, err
		}
		wasDuplicate = category == relationDuplicate
	}
	statusID, err := updatedStatus(ctx, tx, workspaceID, update, &current, projectID, wasDuplicate)
	if err != nil {
		return nil, err
	}
	// A move into a project the actor does not see fails here, like a move into a missing one.
	if err := validateProjectStatus(ctx, tx, scope, workspaceID, projectID, statusID); err != nil {
		return nil, err
	}
	var added []id.ID
	if changes.AssigneeIDs != nil {
		if err := validateAssignees(ctx, tx, workspaceID, *changes.AssigneeIDs); err != nil {
			return nil, err
		}
		// Someone assigned before the project became private stays; only new ones are checked.
		added = []id.ID{}
		for _, assignee := range *changes.AssigneeIDs {
			if !slices.Contains(current.AssigneeIDs, assignee) {
				added = append(added, assignee)
			}
		}
		if err := validateAssigneesSeeProject(ctx, tx, projectID, added); err != nil {
			return nil, err
		}
	}
	// A moved task keeps the labels whose name the target project also has.
	var labelIDs *[]id.ID
	switch {
	case changes.LabelIDs != nil:
		if err := validateLabels(ctx, tx, workspaceID, projectID, *changes.LabelIDs); err != nil {
			return nil, err
		}
		labelIDs = changes.LabelIDs
	case movesProject && len(current.LabelIDs) > 0:
		matched, err := matchingLabelsInTx(ctx, tx, current.LabelIDs, projectID)
		if err != nil {
			return nil, err
		}
		labelIDs = &matched
	}
	milestoneID := current.MilestoneID
	switch {
	case changes.MilestoneID.Set:
		if err := validatePlan(ctx, tx, planMilestone, projectID, changes.MilestoneID.Value); err != nil {
			return nil, err
		}
		milestoneID = changes.MilestoneID.Value
	case current.MilestoneID != nil && movesProject:
		target, ok, err := matchingMilestoneInTx(ctx, tx, *current.MilestoneID, projectID)
		if err != nil {
			return nil, err
		}
		milestoneID = nil
		if ok {
			milestoneID = &target
		}
	}
	// Cycles are per-project time boxes, so a moved task leaves its cycle.
	cycleID := current.CycleID
	switch {
	case changes.CycleID.Set:
		if err := validatePlan(ctx, tx, planCycle, projectID, changes.CycleID.Value); err != nil {
			return nil, err
		}
		cycleID = changes.CycleID.Value
	case movesProject:
		cycleID = nil
	}
	estimate := current.Estimate
	if changes.Estimate.Set {
		if err := validateEstimate(changes.Estimate.Value); err != nil {
			return nil, err
		}
		estimate = changes.Estimate.Value
	}
	parentTaskID := current.ParentTaskID
	if changes.ParentTaskID.Set {
		requested := changes.ParentTaskID.Value
		if requested != nil && !samePtr(requested, current.ParentTaskID) {
			if err := validateParentInTx(ctx, tx, scope, workspaceID, &update.ID, *requested); err != nil {
				return nil, err
			}
		}
		parentTaskID = requested
	}
	title := current.Title
	if changes.Title != nil {
		title = *changes.Title
	}
	// A new description: its blocks (for description_json and the live document) and markdown.
	description := current.Description
	var blocks []any
	switch {
	case changes.DescriptionJSON != nil:
		description, blocks = DescriptionFromBlocks(workspaceID, update.ID, changes.DescriptionJSON)
		blocks = nonNilBlocks(blocks)
	case changes.Description != nil:
		if blocks, err = markdownBlocks(ctx, tx, workspaceID, update.ID, *changes.Description); err != nil {
			return nil, err
		}
		description = *changes.Description
	}
	sourceURL := current.SourceURL
	if changes.SourceURL.Set {
		sourceURL = changes.SourceURL.Value
	}
	priority := current.Priority
	if changes.Priority != nil {
		priority = *changes.Priority
	}
	position := current.Position
	switch {
	case changes.Position != nil:
		position = *changes.Position
	case movesProject:
		// A moved task goes to the end of its column in the target project.
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(position) + 1, 0) FROM tasks WHERE workspace_id = $1 "+
			"AND project_id = $2 AND status_id = $3 AND deleted_at IS NULL AND id <> $4",
			workspaceID, projectID, statusID, update.ID).Scan(&position); err != nil {
			return nil, err
		}
	}
	dueAt := current.DueAt
	if changes.DueAt.Set {
		dueAt = changes.DueAt.Value
	}
	dueStartAt := current.DueStartAt
	switch {
	case changes.DueAt.Set && changes.DueAt.Value == nil && !changes.DueStartAt.Set:
		dueStartAt = nil
	case changes.DueStartAt.Set:
		dueStartAt = changes.DueStartAt.Value
	}
	if dueStartAt != nil && (dueAt == nil || *dueStartAt > *dueAt) {
		return nil, Invalid("due_start_at")
	}
	// A project move clears number; the tasks_number_project_change trigger assigns the target project's next
	// one (clearing it here keeps the old number from colliding there) and keeps the old identifier in
	// task_number_aliases.
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET project_id = $1, number = CASE WHEN project_id = $2 THEN number "+
		"ELSE NULL END, status_id = $3, title = $4, description = $5, source_url = $6, priority = $7, position = $8, "+
		"due_start_at = $9, due_at = $10, parent_task_id = $11, version = version + 1, updated_at = $12, "+
		"milestone_id = $16, cycle_id = $17, estimate = $18 WHERE id = $13 AND workspace_id = $14 "+
		"AND deleted_at IS NULL AND version = $15",
		projectID, projectID, statusID, title, description, sourceURL, priority, position, dueStartAt, dueAt,
		parentTaskID, now, update.ID, workspaceID, int64(update.ExpectedVersion), milestoneID, cycleID,
		estimate); err != nil {
		return nil, err
	}
	if changes.Recurrence.Set {
		if err := setRecurrenceInTx(ctx, tx, workspaceID, update.ID, actorID, changes.Recurrence.Value, dueAt, now); err != nil {
			return nil, err
		}
	}
	if !samePtr(parentTaskID, current.ParentTaskID) {
		// Project ids let the activity feed build cross-project identifiers. A hidden old parent (trashed, or in
		// a trashed project) has no current.Parent, so read its project straight from tasks.
		var fromProjectID *id.ID
		if current.Parent != nil {
			fromProjectID = &current.Parent.ProjectID
		} else if fromProjectID, err = projectIDOfInTx(ctx, tx, current.ParentTaskID); err != nil {
			return nil, err
		}
		// A new parent passed validateParentInTx, so it is visible.
		toProjectID, err := projectIDOfInTx(ctx, tx, parentTaskID)
		if err != nil {
			return nil, err
		}
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "task.parent_changed",
			Outcome: audit.Success, ResourceType: "task", ResourceID: &update.ID, RequestID: requestID,
			Metadata: map[string]any{"from": current.ParentTaskID, "to": parentTaskID,
				"from_project_id": fromProjectID, "to_project_id": toProjectID}, Now: now}); err != nil {
			return nil, err
		}
	}
	relation := relationActor{UserID: actorID}
	switch {
	case changes.DuplicateOfID.Set && changes.DuplicateOfID.Value != nil:
		if err := markDuplicateInTx(ctx, tx, scope, workspaceID, relation, update.ID, current.StatusID,
			*changes.DuplicateOfID.Value, requestID, now); err != nil {
			return nil, err
		}
	case changes.DuplicateOfID.Set,
		wasDuplicate && statusID != current.StatusID && changes.StatusID != nil:
		if _, err := deleteDuplicateRelationInTx(ctx, tx, workspaceID, relation, update.ID, requestID, now); err != nil {
			return nil, err
		}
	}
	if changes.AssigneeIDs != nil {
		if err := replaceAssignees(ctx, tx, update.ID, *changes.AssigneeIDs); err != nil {
			return nil, err
		}
		if notify {
			if err := notifyUsers(ctx, tx, workspaceID, actorID, NotificationRequest{Kind: "task_assigned",
				TaskID: update.ID, Recipients: added}, now); err != nil {
				return nil, err
			}
		}
	}
	if labelIDs != nil {
		if err := replaceLabels(ctx, tx, update.ID, *labelIDs); err != nil {
			return nil, err
		}
	}
	if blocks == nil {
		return nil, nil
	}
	before := current.DescriptionJSON
	if before == nil {
		if before, err = importedDescription(ctx, tx, workspaceID, current.Description); err != nil {
			return nil, err
		}
	}
	if notify {
		if err := notifyDescriptionMentions(ctx, tx, workspaceID, update.ID, before, blocks, actorID, now); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET description_json = $1 WHERE id = $2",
		string(doc.Marshal(blocks)), update.ID); err != nil {
		return nil, err
	}
	return blocks, nil
}

// updatedStatus is the status a PATCH leaves the task in. The Duplicate status is entered only through
// duplicate_of_id and follows project moves.
func updatedStatus(ctx context.Context, tx *sql.Tx, workspaceID id.ID, update *TaskUpdate, current *TaskRecord,
	projectID id.ID, wasDuplicate bool) (id.ID, error) {
	changes := &update.Changes
	movesProject := projectID != current.ProjectID
	if changes.DuplicateOfID.Set {
		switch {
		case changes.DuplicateOfID.Value != nil:
			return duplicateStatusIDInTx(ctx, tx, workspaceID, projectID)
		case wasDuplicate:
			return restoreStatusIDInTx(ctx, tx, workspaceID, update.ID, projectID)
		}
		return current.StatusID, nil
	}
	switch {
	case changes.StatusID != nil && *changes.StatusID != current.StatusID:
		category, err := statusCategoryInTx(ctx, tx, workspaceID, *changes.StatusID)
		if err != nil {
			return id.ID{}, err
		}
		if category == relationDuplicate {
			return id.ID{}, Invalid("status_id")
		}
		return *changes.StatusID, nil
	case changes.StatusID != nil:
		return *changes.StatusID, nil
	case wasDuplicate && movesProject:
		return duplicateStatusIDInTx(ctx, tx, workspaceID, projectID)
	case movesProject:
		return matchingStatusInTx(ctx, tx, workspaceID, current.StatusID, projectID)
	}
	return current.StatusID, nil
}
