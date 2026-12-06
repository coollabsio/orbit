package tasks

// Owner: META. Project cycles and milestones.

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// planProgressSQL is the progress columns of a cycle or milestone query and the join they need
// (plan_progress_sql). Cancelled and duplicate tasks are not counted.
func planProgressSQL(table, column string) (progress, join string) {
	const completed = "plan_status.category = 'completed'"
	progress = "COUNT(plan_task.id) AS task_count, " +
		"CAST(COALESCE(SUM(CASE WHEN " + completed + " THEN 1 ELSE 0 END), 0) AS BIGINT) AS completed_count, " +
		"CAST(COALESCE(SUM(plan_task.estimate), 0) AS BIGINT) AS estimate_total, " +
		"CAST(COALESCE(SUM(CASE WHEN " + completed + " THEN plan_task.estimate ELSE 0 END), 0) AS BIGINT) AS estimate_completed"
	join = "LEFT JOIN (tasks AS plan_task JOIN task_statuses AS plan_status " +
		"ON plan_status.id = plan_task.status_id AND plan_status.category NOT IN ('cancelled', 'duplicate')) " +
		"ON plan_task." + column + " = " + table + ".id AND plan_task.deleted_at IS NULL"
	return progress, join
}

// CycleRecord is a numbered, non-overlapping time box [starts_at, ends_at) of a project.
type CycleRecord struct {
	ID          id.ID `json:"id"`
	WorkspaceID id.ID `json:"workspace_id"`
	ProjectID   id.ID `json:"project_id"`
	// 1 for the project's first cycle, then one more than the highest so far.
	Number   int64            `json:"number"`
	Name     *string          `json:"name"`
	StartsAt timestamp.Millis `json:"starts_at"`
	// The end, exclusive: the next cycle may start at this instant.
	EndsAt    timestamp.Millis `json:"ends_at"`
	Version   uint64           `json:"version"`
	CreatedAt timestamp.Millis `json:"created_at"`
	UpdatedAt timestamp.Millis `json:"updated_at"`
	// Live tasks in the cycle; cancelled and duplicate tasks are not counted.
	TaskCount         int64 `json:"task_count"`
	CompletedCount    int64 `json:"completed_count"`
	EstimateTotal     int64 `json:"estimate_total"`
	EstimateCompleted int64 `json:"estimate_completed"`
	// Live tasks that "move unfinished tasks" took out of this cycle and that are not back in it.
	CarriedOverCount int64 `json:"carried_over_count"`
}

// CycleChanges is a cycle PATCH: Name.Set false keeps the name, Value nil clears it; nil dates stay.
type CycleChanges struct {
	Name     httpx.Patch[string]
	StartsAt *timestamp.Millis
	EndsAt   *timestamp.Millis
}

type CycleMoveOutcome struct {
	// How many tasks moved.
	Moved int64 `json:"moved"`
	// The cycle they moved to, with its new counts.
	ToCycle CycleRecord `json:"to_cycle"`
}

func cycleSelectSQL(filter string) string {
	progress, join := planProgressSQL("task_cycles", "cycle_id")
	return "SELECT task_cycles.id, task_cycles.workspace_id, task_cycles.project_id, task_cycles.number, " +
		"task_cycles.name, task_cycles.starts_at, task_cycles.ends_at, task_cycles.version, " +
		"task_cycles.created_at, task_cycles.updated_at, " + progress + ", " +
		"(SELECT CAST(COUNT(*) AS BIGINT) FROM task_cycle_carryovers AS carry " +
		"JOIN tasks AS carry_task ON carry_task.id = carry.task_id " +
		"WHERE carry.cycle_id = task_cycles.id AND carry_task.deleted_at IS NULL " +
		"AND carry_task.cycle_id IS DISTINCT FROM task_cycles.id) AS carried_over_count " +
		"FROM task_cycles " + join + " " +
		"WHERE task_cycles.workspace_id = $1 AND task_cycles.project_id = $2 " + filter + " " +
		"GROUP BY task_cycles.id ORDER BY task_cycles.starts_at, task_cycles.id"
}

func scanCycle(scan func(dest ...any) error) (CycleRecord, error) {
	var (
		c       CycleRecord
		version int64
	)
	if err := scan(&c.ID, &c.WorkspaceID, &c.ProjectID, &c.Number, &c.Name, &c.StartsAt, &c.EndsAt, &version,
		&c.CreatedAt, &c.UpdatedAt, &c.TaskCount, &c.CompletedCount, &c.EstimateTotal, &c.EstimateCompleted,
		&c.CarriedOverCount); err != nil {
		return CycleRecord{}, err
	}
	var err error
	c.Version, err = parseVersion(version)
	return c, err
}

func cycleInTx(ctx context.Context, q db.Querier, workspaceID, projectID, cycleID id.ID) (CycleRecord, error) {
	cycle, err := scanCycle(q.QueryRowContext(ctx, cycleSelectSQL("AND task_cycles.id = $3"), workspaceID, projectID, cycleID).Scan)
	return cycle, noRows(err)
}

// Cycles is every cycle of the project, by start date (cycles).
func (s *Store) Cycles(ctx context.Context, workspaceID, projectID, actorID id.ID) ([]CycleRecord, error) {
	if _, err := access.RequireProject(ctx, s.db.Pool(), workspaceID, projectID, actorID); err != nil {
		return nil, err
	}
	rows, err := s.db.Pool().QueryContext(ctx, cycleSelectSQL(""), workspaceID, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cycles := []CycleRecord{}
	for rows.Next() {
		cycle, err := scanCycle(rows.Scan)
		if err != nil {
			return nil, err
		}
		cycles = append(cycles, cycle)
	}
	return cycles, rows.Err()
}

func validateCycleDates(startsAt, endsAt timestamp.Millis) error {
	if endsAt > startsAt {
		return nil
	}
	return Invalid("ends_at")
}

// rejectOverlap: [startsAt, endsAt) must not overlap another cycle of the project (touching is fine).
func rejectOverlap(ctx context.Context, tx *sql.Tx, projectID id.ID, except *id.ID, startsAt, endsAt timestamp.Millis) error {
	var overlaps db.Flag
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM task_cycles WHERE project_id = $1 "+
		"AND id IS DISTINCT FROM $2 AND starts_at < $3 AND ends_at > $4)", projectID, except, endsAt, startsAt).
		Scan(&overlaps); err != nil {
		return err
	}
	if overlaps {
		return ErrCycleOverlap
	}
	return nil
}

// CreateCycle adds the project's next-numbered cycle; ErrCycleOverlap when its dates overlap another
// (create_cycle).
func (s *Store) CreateCycle(ctx context.Context, workspaceID, projectID, actorID id.ID, name *string, startsAt,
	endsAt timestamp.Millis, requestID string, now timestamp.Millis) (CycleRecord, error) {
	if err := validateCycleDates(startsAt, endsAt); err != nil {
		return CycleRecord{}, err
	}
	cycleID := id.New()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return CycleRecord{}, err
	}
	defer tx.Rollback()
	if _, err := access.RequireProject(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return CycleRecord{}, err
	}
	if err := rejectOverlap(ctx, tx, projectID, nil, startsAt, endsAt); err != nil {
		return CycleRecord{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO task_cycles (id, workspace_id, project_id, number, name, starts_at, "+
		"ends_at, version, created_at, updated_at) VALUES ($1, $2, $3, (SELECT COALESCE(MAX(number), 0) + 1 "+
		"FROM task_cycles WHERE project_id = $4), $5, $6, $7, 0, $8, $9)",
		cycleID, workspaceID, projectID, projectID, name, startsAt, endsAt, now, now); err != nil {
		return CycleRecord{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "cycle.created", "cycle", cycleID, requestID, now); err != nil {
		return CycleRecord{}, err
	}
	record, err := cycleInTx(ctx, tx, workspaceID, projectID, cycleID)
	if err != nil {
		return CycleRecord{}, err
	}
	return record, tx.Commit()
}

// FindOrCreateCycle is for imports: the project's cycle numbered number with exactly these dates, else a new one
// with that number and these dates. ok is false when that number is taken by a cycle with other dates, or the
// number or dates are invalid or overlap another cycle; then nothing is written. Every check runs before the
// insert, so the transaction never sees a failed statement (find_or_create_cycle).
func (s *Store) FindOrCreateCycle(ctx context.Context, workspaceID, projectID, actorID id.ID, number int64, name *string,
	startsAt, endsAt timestamp.Millis, requestID string, now timestamp.Millis) (cycleID id.ID, ok bool, err error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return id.ID{}, false, err
	}
	defer tx.Rollback()
	if _, err := access.RequireProject(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return id.ID{}, false, err
	}
	var (
		existing                   string
		existingStart, existingEnd int64
	)
	err = tx.QueryRowContext(ctx, "SELECT id, starts_at, ends_at FROM task_cycles WHERE project_id = $1 AND number = $2",
		projectID, number).Scan(&existing, &existingStart, &existingEnd)
	if err == nil {
		if existingStart != startsAt.Int64() || existingEnd != endsAt.Int64() {
			return id.ID{}, false, nil
		}
		parsed, err := parseStoredID(existing)
		return parsed, err == nil, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return id.ID{}, false, err
	}
	if number < 1 || validateCycleDates(startsAt, endsAt) != nil {
		return id.ID{}, false, nil
	}
	if err := rejectOverlap(ctx, tx, projectID, nil, startsAt, endsAt); errors.Is(err, ErrCycleOverlap) {
		return id.ID{}, false, nil
	} else if err != nil {
		return id.ID{}, false, err
	}
	cycleID = id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO task_cycles (id, workspace_id, project_id, number, name, starts_at, "+
		"ends_at, version, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, 0, $8, $9)",
		cycleID, workspaceID, projectID, number, name, startsAt, endsAt, now, now); err != nil {
		return id.ID{}, false, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "cycle.created", "cycle", cycleID, requestID, now); err != nil {
		return id.ID{}, false, err
	}
	return cycleID, true, tx.Commit()
}

// UpdateCycle is update_cycle; ErrCycleOverlap when the new dates overlap another cycle.
func (s *Store) UpdateCycle(ctx context.Context, workspaceID, projectID, cycleID, actorID id.ID, changes CycleChanges,
	expectedVersion uint64, requestID string, now timestamp.Millis) (CycleRecord, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return CycleRecord{}, err
	}
	defer tx.Rollback()
	if _, err := access.RequireProject(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return CycleRecord{}, err
	}
	current, err := cycleInTx(ctx, tx, workspaceID, projectID, cycleID)
	if err != nil {
		return CycleRecord{}, err
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return CycleRecord{}, err
	}
	startsAt, endsAt := current.StartsAt, current.EndsAt
	if changes.StartsAt != nil {
		startsAt = *changes.StartsAt
	}
	if changes.EndsAt != nil {
		endsAt = *changes.EndsAt
	}
	if err := validateCycleDates(startsAt, endsAt); err != nil {
		return CycleRecord{}, err
	}
	if err := rejectOverlap(ctx, tx, projectID, &cycleID, startsAt, endsAt); err != nil {
		return CycleRecord{}, err
	}
	name := current.Name
	if changes.Name.Set {
		name = changes.Name.Value
	}
	if _, err := tx.ExecContext(ctx, "UPDATE task_cycles SET name = $1, starts_at = $2, ends_at = $3, "+
		"version = version + 1, updated_at = $4 WHERE id = $5 AND project_id = $6 AND version = $7",
		name, startsAt, endsAt, now, cycleID, projectID, int64(expectedVersion)); err != nil {
		return CycleRecord{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "cycle.updated", "cycle", cycleID, requestID, now); err != nil {
		return CycleRecord{}, err
	}
	record, err := cycleInTx(ctx, tx, workspaceID, projectID, cycleID)
	if err != nil {
		return CycleRecord{}, err
	}
	return record, tx.Commit()
}

// DeleteCycle deletes the cycle; its tasks keep going without one (ON DELETE SET NULL) (delete_cycle).
func (s *Store) DeleteCycle(ctx context.Context, workspaceID, projectID, cycleID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := access.RequireProject(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return err
	}
	current, err := cycleInTx(ctx, tx, workspaceID, projectID, cycleID)
	if err != nil {
		return err
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM task_cycles WHERE id = $1 AND project_id = $2 AND version = $3",
		cycleID, projectID, int64(expectedVersion)); err != nil {
		return err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "cycle.deleted", "cycle", cycleID, requestID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// MoveUnfinishedTasks moves the cycle's live tasks that are not completed, cancelled or duplicates to the next
// cycle (the first that starts at or after this one's end). Each moved task gets a new version, a task.updated
// audit row and a task_cycle_carryovers row. ErrNoNextCycle when there is none (move_unfinished_tasks).
func (s *Store) MoveUnfinishedTasks(ctx context.Context, workspaceID, projectID, cycleID, actorID id.ID, requestID string,
	now timestamp.Millis) (CycleMoveOutcome, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return CycleMoveOutcome{}, err
	}
	defer tx.Rollback()
	if _, err := access.RequireProject(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return CycleMoveOutcome{}, err
	}
	current, err := cycleInTx(ctx, tx, workspaceID, projectID, cycleID)
	if err != nil {
		return CycleMoveOutcome{}, err
	}
	var next string
	err = tx.QueryRowContext(ctx, "SELECT id FROM task_cycles WHERE project_id = $1 AND starts_at >= $2 "+
		"ORDER BY starts_at, id LIMIT 1", projectID, current.EndsAt).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return CycleMoveOutcome{}, ErrNoNextCycle
	}
	if err != nil {
		return CycleMoveOutcome{}, err
	}
	nextID, err := parseStoredID(next)
	if err != nil {
		return CycleMoveOutcome{}, err
	}
	moved, err := queryStrings(ctx, tx, "UPDATE tasks SET cycle_id = $1, version = version + 1, updated_at = $2 "+
		"WHERE workspace_id = $3 AND cycle_id = $4 AND deleted_at IS NULL "+
		"AND status_id IN (SELECT id FROM task_statuses WHERE project_id = $5 "+
		"AND category NOT IN ('completed', 'cancelled', 'duplicate')) RETURNING id",
		nextID, now, workspaceID, cycleID, projectID)
	if err != nil {
		return CycleMoveOutcome{}, err
	}
	changes := map[string]any{"changes": map[string]any{"cycle": map[string]any{"from": cycleID, "to": nextID}}}
	for _, task := range moved {
		if _, err := tx.ExecContext(ctx, "INSERT INTO task_cycle_carryovers (cycle_id, task_id, carried_at) "+
			"VALUES ($1, $2, $3) ON CONFLICT (cycle_id, task_id) DO NOTHING", cycleID, task, now); err != nil {
			return CycleMoveOutcome{}, err
		}
		taskID, err := parseStoredID(task)
		if err != nil {
			return CycleMoveOutcome{}, err
		}
		if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task.updated", "task", taskID, requestID, changes, now); err != nil {
			return CycleMoveOutcome{}, err
		}
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "cycle.unfinished_moved", "cycle", cycleID, requestID, now); err != nil {
		return CycleMoveOutcome{}, err
	}
	toCycle, err := cycleInTx(ctx, tx, workspaceID, projectID, nextID)
	if err != nil {
		return CycleMoveOutcome{}, err
	}
	return CycleMoveOutcome{Moved: int64(len(moved)), ToCycle: toCycle}, tx.Commit()
}

// MilestoneRecord is a named target of a project that tasks point at, ordered by position.
type MilestoneRecord struct {
	ID          id.ID             `json:"id"`
	WorkspaceID id.ID             `json:"workspace_id"`
	ProjectID   id.ID             `json:"project_id"`
	Name        string            `json:"name"`
	Description *string           `json:"description"`
	TargetAt    *timestamp.Millis `json:"target_at"`
	Position    int64             `json:"position"`
	Version     uint64            `json:"version"`
	CreatedAt   timestamp.Millis  `json:"created_at"`
	UpdatedAt   timestamp.Millis  `json:"updated_at"`
	// Live tasks in the milestone; cancelled and duplicate tasks are not counted.
	TaskCount         int64 `json:"task_count"`
	CompletedCount    int64 `json:"completed_count"`
	EstimateTotal     int64 `json:"estimate_total"`
	EstimateCompleted int64 `json:"estimate_completed"`
}

// MilestoneChanges is a milestone PATCH: nil (or Set false) keeps a field; a Patch with Value nil clears it.
type MilestoneChanges struct {
	Name        *string
	Description httpx.Patch[string]
	TargetAt    httpx.Patch[timestamp.Millis]
	Position    *int64
}

func milestoneSelectSQL(filter string) string {
	progress, join := planProgressSQL("task_milestones", "milestone_id")
	return "SELECT task_milestones.id, task_milestones.workspace_id, task_milestones.project_id, " +
		"task_milestones.name, task_milestones.description, task_milestones.target_at, " +
		"task_milestones.position, task_milestones.version, task_milestones.created_at, " +
		"task_milestones.updated_at, " + progress + " FROM task_milestones " + join + " " +
		"WHERE task_milestones.workspace_id = $1 AND task_milestones.project_id = $2 " + filter + " " +
		"GROUP BY task_milestones.id ORDER BY task_milestones.position, task_milestones.id"
}

func scanMilestone(scan func(dest ...any) error) (MilestoneRecord, error) {
	var (
		m        MilestoneRecord
		version  int64
		targetAt *int64
	)
	if err := scan(&m.ID, &m.WorkspaceID, &m.ProjectID, &m.Name, &m.Description, &targetAt, &m.Position, &version,
		&m.CreatedAt, &m.UpdatedAt, &m.TaskCount, &m.CompletedCount, &m.EstimateTotal, &m.EstimateCompleted); err != nil {
		return MilestoneRecord{}, err
	}
	m.TargetAt = millis(targetAt)
	var err error
	m.Version, err = parseVersion(version)
	return m, err
}

func milestoneInTx(ctx context.Context, q db.Querier, workspaceID, projectID, milestoneID id.ID) (MilestoneRecord, error) {
	milestone, err := scanMilestone(q.QueryRowContext(ctx, milestoneSelectSQL("AND task_milestones.id = $3"),
		workspaceID, projectID, milestoneID).Scan)
	return milestone, noRows(err)
}

func milestonesInTx(ctx context.Context, q db.Querier, workspaceID, projectID id.ID) ([]MilestoneRecord, error) {
	rows, err := q.QueryContext(ctx, milestoneSelectSQL(""), workspaceID, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	milestones := []MilestoneRecord{}
	for rows.Next() {
		milestone, err := scanMilestone(rows.Scan)
		if err != nil {
			return nil, err
		}
		milestones = append(milestones, milestone)
	}
	return milestones, rows.Err()
}

// Milestones is every milestone of the project, in position order (milestones).
func (s *Store) Milestones(ctx context.Context, workspaceID, projectID, actorID id.ID) ([]MilestoneRecord, error) {
	if _, err := access.RequireProject(ctx, s.db.Pool(), workspaceID, projectID, actorID); err != nil {
		return nil, err
	}
	return milestonesInTx(ctx, s.db.Pool(), workspaceID, projectID)
}

// CreateMilestone adds a milestone after the project's others; a name the project already has is ErrConflict
// (create_milestone).
func (s *Store) CreateMilestone(ctx context.Context, workspaceID, projectID, actorID id.ID, name string, description *string,
	targetAt *timestamp.Millis, requestID string, now timestamp.Millis) (MilestoneRecord, error) {
	milestoneID := id.New()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return MilestoneRecord{}, err
	}
	defer tx.Rollback()
	if _, err := access.RequireProject(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return MilestoneRecord{}, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO task_milestones (id, workspace_id, project_id, name, description, target_at, "+
		"position, version, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, "+
		"(SELECT COALESCE(MAX(position) + 1, 0) FROM task_milestones WHERE project_id = $7), 0, $8, $9)",
		milestoneID, workspaceID, projectID, name, description, targetAt, projectID, now, now)
	if db.IsUniqueViolation(err) {
		return MilestoneRecord{}, ErrConflict
	}
	if err != nil {
		return MilestoneRecord{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "milestone.created", "milestone", milestoneID, requestID, now); err != nil {
		return MilestoneRecord{}, err
	}
	record, err := milestoneInTx(ctx, tx, workspaceID, projectID, milestoneID)
	if err != nil {
		return MilestoneRecord{}, err
	}
	return record, tx.Commit()
}

// UpdateMilestone is update_milestone.
func (s *Store) UpdateMilestone(ctx context.Context, workspaceID, projectID, milestoneID, actorID id.ID,
	changes MilestoneChanges, expectedVersion uint64, requestID string, now timestamp.Millis) (MilestoneRecord, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return MilestoneRecord{}, err
	}
	defer tx.Rollback()
	if _, err := access.RequireProject(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return MilestoneRecord{}, err
	}
	current, err := milestoneInTx(ctx, tx, workspaceID, projectID, milestoneID)
	if err != nil {
		return MilestoneRecord{}, err
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return MilestoneRecord{}, err
	}
	name, description, targetAt, position := current.Name, current.Description, current.TargetAt, current.Position
	if changes.Name != nil {
		name = *changes.Name
	}
	if changes.Description.Set {
		description = changes.Description.Value
	}
	if changes.TargetAt.Set {
		targetAt = changes.TargetAt.Value
	}
	if changes.Position != nil {
		position = *changes.Position
	}
	_, err = tx.ExecContext(ctx, "UPDATE task_milestones SET name = $1, description = $2, target_at = $3, position = $4, "+
		"version = version + 1, updated_at = $5 WHERE id = $6 AND project_id = $7 AND version = $8",
		name, description, targetAt, position, now, milestoneID, projectID, int64(expectedVersion))
	if db.IsUniqueViolation(err) {
		return MilestoneRecord{}, ErrConflict
	}
	if err != nil {
		return MilestoneRecord{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "milestone.updated", "milestone", milestoneID, requestID, now); err != nil {
		return MilestoneRecord{}, err
	}
	record, err := milestoneInTx(ctx, tx, workspaceID, projectID, milestoneID)
	if err != nil {
		return MilestoneRecord{}, err
	}
	return record, tx.Commit()
}

// DeleteMilestone deletes the milestone; its tasks keep going without one (ON DELETE SET NULL)
// (delete_milestone).
func (s *Store) DeleteMilestone(ctx context.Context, workspaceID, projectID, milestoneID, actorID id.ID,
	expectedVersion uint64, requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := access.RequireProject(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return err
	}
	current, err := milestoneInTx(ctx, tx, workspaceID, projectID, milestoneID)
	if err != nil {
		return err
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM task_milestones WHERE id = $1 AND project_id = $2 AND version = $3",
		milestoneID, projectID, int64(expectedVersion)); err != nil {
		return err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "milestone.deleted", "milestone", milestoneID, requestID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// ReorderMilestones sets each item's position; it returns the project's milestones in the new order
// (reorder_milestones).
func (s *Store) ReorderMilestones(ctx context.Context, workspaceID, projectID, actorID id.ID, items []reorderEntry,
	requestID string, now timestamp.Millis) ([]MilestoneRecord, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := access.RequireProject(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return nil, err
	}
	for _, item := range items {
		current, err := milestoneInTx(ctx, tx, workspaceID, projectID, item.ID)
		if err != nil {
			return nil, err
		}
		if err := checkVersion(item.ExpectedVersion, current.Version, current); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE task_milestones SET position = $1, version = version + 1, updated_at = $2 "+
			"WHERE id = $3 AND project_id = $4 AND version = $5",
			item.Position, now, item.ID, projectID, int64(item.ExpectedVersion)); err != nil {
			return nil, err
		}
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "milestone.reordered", "project", projectID, requestID, now); err != nil {
		return nil, err
	}
	records, err := milestonesInTx(ctx, tx, workspaceID, projectID)
	if err != nil {
		return nil, err
	}
	return records, tx.Commit()
}

// matchingMilestoneInTx is the milestone of projectID with the name of milestoneID (case-insensitive, the exact
// name first), for a task that moves there; ok is false when the project has no such milestone
// (matching_milestone_in_tx).
func matchingMilestoneInTx(ctx context.Context, q db.Querier, milestoneID, projectID id.ID) (target id.ID, ok bool, err error) {
	var value string
	err = q.QueryRowContext(ctx, "SELECT target.id FROM task_milestones AS source "+
		"JOIN task_milestones AS target ON lower(trim(target.name)) = lower(trim(source.name)) "+
		"AND target.workspace_id = source.workspace_id "+
		"WHERE source.id = $1 AND target.project_id = $2 "+
		"ORDER BY CASE WHEN target.name = source.name THEN 0 ELSE 1 END, target.id LIMIT 1",
		milestoneID, projectID).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return id.ID{}, false, nil
	}
	if err != nil {
		return id.ID{}, false, err
	}
	target, err = parseStoredID(value)
	return target, err == nil, err
}
