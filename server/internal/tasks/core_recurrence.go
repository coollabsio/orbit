package tasks

// Owner: CORE-RECUR. Recurring tasks. One task_recurrences row is the rule of a series; every
// occurrence links to it. When an occurrence is closed (completed or cancelled), the sweep creates the next one in
// the same transaction, copying the details of the closed one, and marks the closed one with recurrence_next_id,
// so completing it again never creates a second successor. The schedule is in core_recurrence_schedule.go.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Rule checks the recurrence: interval is 1 to 365, and weekdays belong to weekly rules on a fixed calendar
// only; anything else is Invalid("recurrence").
func (r TaskRecurrence) Rule() (RecurrenceRule, error) {
	var weekdays uint8
	for _, day := range r.Weekdays {
		bit := slices.Index(Weekdays[:], day)
		if bit < 0 {
			return RecurrenceRule{}, Invalid("recurrence")
		}
		weekdays |= 1 << bit
	}
	takesWeekdays := r.Frequency == FrequencyWeekly && r.Base == BaseDue
	if r.Interval < 1 || r.Interval > 365 || (weekdays != 0 && !takesWeekdays) {
		return RecurrenceRule{}, Invalid("recurrence")
	}
	return RecurrenceRule{Frequency: r.Frequency, Interval: r.Interval, Weekdays: weekdays, Base: r.Base}, nil
}

// UnmarshalJSON reads a request's rule strictly: frequency, interval and base are
// required, weekdays defaults to []; a duplicate or unknown field, null, an interval that is not a uint16 and an
// unknown enum name are errors (DecodeJSON's 400). It also takes the sequence form
// [frequency, interval, weekdays, base] and an enum name as {"name": null}.
func (r *TaskRecurrence) UnmarshalJSON(data []byte) error {
	var fields [4]json.RawMessage // frequency, interval, weekdays, base
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(data, &items); err != nil {
			return err
		}
		if len(items) != len(fields) {
			return fmt.Errorf("invalid length %d, expected struct TaskRecurrence with 4 elements", len(items))
		}
		copy(fields[:], items)
	} else {
		names := [4]string{"frequency", "interval", "weekdays", "base"}
		err := eachObjectField(data, func(key string, value json.RawMessage) error {
			index := slices.Index(names[:], key)
			if index < 0 {
				return fmt.Errorf("unknown field `%s`", key)
			}
			if fields[index] != nil {
				return fmt.Errorf("duplicate field `%s`", key)
			}
			fields[index] = value
			return nil
		})
		if err != nil {
			return err
		}
		for index, name := range names {
			if fields[index] == nil && name != "weekdays" {
				return fmt.Errorf("missing field `%s`", name)
			}
		}
	}
	frequency, err := unitVariant(fields[0], string(FrequencyDaily), string(FrequencyWeekly),
		string(FrequencyMonthly), string(FrequencyYearly))
	if err != nil {
		return err
	}
	if len(fields[1]) == 0 || (fields[1][0] < '0' || fields[1][0] > '9') && fields[1][0] != '-' {
		return errors.New("invalid type for `interval`, expected u16")
	}
	interval, err := strconv.ParseUint(string(fields[1]), 10, 16)
	if err != nil {
		return err
	}
	weekdays := []RecurrenceWeekday{}
	if fields[2] != nil {
		if fields[2][0] != '[' {
			return errors.New("invalid type for `weekdays`, expected a sequence")
		}
		var items []json.RawMessage
		if err := json.Unmarshal(fields[2], &items); err != nil {
			return err
		}
		names := make([]string, len(Weekdays))
		for i, day := range Weekdays {
			names[i] = string(day)
		}
		for _, item := range items {
			day, err := unitVariant(item, names...)
			if err != nil {
				return err
			}
			weekdays = append(weekdays, RecurrenceWeekday(day))
		}
	}
	base, err := unitVariant(fields[3], string(BaseDue), string(BaseCompletion))
	if err != nil {
		return err
	}
	*r = TaskRecurrence{Frequency: RecurrenceFrequency(frequency), Interval: uint16(interval), Weekdays: weekdays,
		Base: RecurrenceBase(base)}
	return nil
}

// eachObjectField calls visit with each member of the JSON object data, in order (duplicates included); anything
// but an object is an error.
func eachObjectField(data []byte, visit func(key string, value json.RawMessage) error) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return errors.New("invalid type, expected struct TaskRecurrence")
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return err
		}
		if err := visit(token.(string), bytes.TrimSpace(value)); err != nil {
			return err
		}
	}
	_, err := decoder.Token()
	return err
}

// unitVariant reads a snake_case unit enum variant as JSON: "name", or {"name": null}.
func unitVariant(raw json.RawMessage, variants ...string) (string, error) {
	var name string
	switch {
	case len(raw) > 0 && raw[0] == '"':
		if err := json.Unmarshal(raw, &name); err != nil {
			return "", err
		}
	case len(raw) > 0 && raw[0] == '{':
		members := 0
		err := eachObjectField(raw, func(key string, value json.RawMessage) error {
			members++
			if members > 1 || string(value) != "null" {
				return errors.New("invalid enum variant")
			}
			name = key
			return nil
		})
		if err != nil || members != 1 {
			return "", errors.New("invalid enum variant")
		}
	default:
		return "", errors.New("invalid type, expected an enum variant")
	}
	if !slices.Contains(variants, name) {
		return "", fmt.Errorf("unknown variant `%s`", name)
	}
	return name, nil
}

// parseRule is parse_rule: a stored rule, or false for one this server does not know.
func parseRule(frequency string, interval, weekdays int64, base string) (RecurrenceRule, bool) {
	rule := RecurrenceRule{Frequency: RecurrenceFrequency(frequency), Weekdays: uint8(weekdays & 0x7f),
		Base: RecurrenceBase(base)}
	switch rule.Frequency {
	case FrequencyDaily, FrequencyWeekly, FrequencyMonthly, FrequencyYearly:
	default:
		return RecurrenceRule{}, false
	}
	if rule.Base != BaseDue && rule.Base != BaseCompletion || interval < 0 || interval > 65535 {
		return RecurrenceRule{}, false
	}
	rule.Interval = uint16(interval)
	return rule, true
}

// setRecurrenceInTx is set_in_tx: it sets, replaces (rule non-nil) or removes (nil) the rule of taskID's series.
// A new rule is anchored on dueAt (else now) in the actor's time zone (UTC when the profile has none that is known);
// a replaced one moves its anchor to dueAt when the task has one. Removing the rule stops every occurrence of the
// series.
func setRecurrenceInTx(ctx context.Context, tx *sql.Tx, workspaceID, taskID, actorID id.ID, rule *RecurrenceRule,
	dueAt *timestamp.Millis, now timestamp.Millis) error {
	var current *string
	if err := tx.QueryRowContext(ctx, "SELECT recurrence_id FROM tasks WHERE id = $1", taskID).Scan(&current); err != nil {
		return err
	}
	switch {
	case rule == nil && current == nil:
		return nil
	case rule == nil:
		_, err := tx.ExecContext(ctx, "DELETE FROM task_recurrences WHERE id = $1 AND workspace_id = $2",
			*current, workspaceID)
		return err
	case current != nil:
		_, err := tx.ExecContext(ctx, "UPDATE task_recurrences SET frequency = $1, interval_count = $2, weekdays = $3, "+
			"base = $4, anchor_at = COALESCE($5, anchor_at), updated_at = $6 WHERE id = $7 AND workspace_id = $8",
			string(rule.Frequency), int64(rule.Interval), int64(rule.Weekdays), string(rule.Base), dueAt, now,
			*current, workspaceID)
		return err
	}
	var zone *string
	err := tx.QueryRowContext(ctx, "SELECT timezone FROM users WHERE id = $1", actorID).Scan(&zone)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	timezone := "UTC"
	if zone != nil {
		if _, ok := recurrenceZone(*zone); ok {
			timezone = *zone
		}
	}
	anchor := now
	if dueAt != nil {
		anchor = *dueAt
	}
	recurrenceID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO task_recurrences (id, workspace_id, frequency, interval_count, "+
		"weekdays, base, anchor_at, timezone, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
		recurrenceID, workspaceID, string(rule.Frequency), int64(rule.Interval), int64(rule.Weekdays),
		string(rule.Base), anchor, timezone, now, now); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE tasks SET recurrence_id = $1 WHERE id = $2", recurrenceID, taskID)
	return err
}

// pendingOccurrence is a closed occurrence without a successor (a row of spawn_next_in_tx's sweep).
type pendingOccurrence struct {
	id, recurrenceID, frequency, base, timezone string
	completedAt, interval, weekdays, anchorAt   int64
}

// spawnNextInTx is spawn_next_in_tx: it creates the next occurrence of every closed occurrence of the actor's
// workspace that has none yet. Run inside each write transaction that can close a task, after the sub-issue
// automation (an auto-closed parent can repeat too). Idempotent: whichever writer closed the task, the next sweep
// converges on one successor per closed occurrence.
func (s *Store) spawnNextInTx(ctx context.Context, tx *sql.Tx, actor automationActor) error {
	rows, err := tx.QueryContext(ctx, "SELECT tasks.id, tasks.recurrence_id, tasks.completed_at, "+
		"task_recurrences.frequency, task_recurrences.interval_count, task_recurrences.weekdays, task_recurrences.base, "+
		"task_recurrences.anchor_at, task_recurrences.timezone FROM tasks "+
		"JOIN task_recurrences ON task_recurrences.id = tasks.recurrence_id "+
		"JOIN task_statuses ON task_statuses.id = tasks.status_id "+
		"JOIN projects ON projects.id = tasks.project_id "+
		"WHERE tasks.workspace_id = $1 AND tasks.recurrence_id IS NOT NULL AND tasks.recurrence_next_id IS NULL "+
		"AND tasks.deleted_at IS NULL AND projects.deleted_at IS NULL AND tasks.completed_at IS NOT NULL "+
		"AND task_statuses.category IN ('completed', 'cancelled') ORDER BY tasks.id", actor.WorkspaceID)
	if err != nil {
		return err
	}
	var pending []pendingOccurrence
	for rows.Next() {
		var p pendingOccurrence
		if err := rows.Scan(&p.id, &p.recurrenceID, &p.completedAt, &p.frequency, &p.interval, &p.weekdays, &p.base,
			&p.anchorAt, &p.timezone); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range pending {
		if err := s.spawnNext(ctx, tx, actor, p); err != nil {
			return err
		}
	}
	return nil
}

// spawnNext creates the successor of one pending occurrence, or nothing when the rule, the dates or the project's
// statuses do not allow one, or a full trial has no room for it (the occurrence then stays pending).
func (s *Store) spawnNext(ctx context.Context, tx *sql.Tx, actor automationActor, p pendingOccurrence) error {
	rule, ok := parseRule(p.frequency, p.interval, p.weekdays, p.base)
	if !ok {
		return nil
	}
	anchor, ok := jiffTimestamp(p.anchorAt)
	if !ok {
		return nil
	}
	zone, ok := recurrenceZone(p.timezone)
	if !ok {
		zone = time.UTC
	}
	schedule := recurrenceSchedule{Frequency: rule.Frequency, Interval: rule.Interval, Weekdays: rule.Weekdays,
		Base: rule.Base, Anchor: anchor, Zone: zone}
	closedID, err := id.Parse(p.id)
	if err != nil {
		return err
	}
	closed, err := taskInTx(ctx, tx, s.db.Backend(), access.ScopeAll, actor.WorkspaceID, closedID, false)
	if err != nil {
		return err
	}
	completedAt, ok := jiffTimestamp(p.completedAt)
	if !ok {
		return nil
	}
	var prevDue *time.Time
	if closed.DueAt != nil {
		if due, ok := jiffTimestamp(closed.DueAt.Int64()); ok {
			prevDue = &due
		}
	}
	var dueAt *timestamp.Millis
	if next, ok := nextDue(schedule, prevDue, completedAt); ok {
		millis := timestamp.FromMillis(next.UnixMilli())
		dueAt = &millis
	}
	// The new occurrence keeps the length of a date range.
	var dueStartAt *timestamp.Millis
	if closed.DueStartAt != nil && closed.DueAt != nil && dueAt != nil {
		start := timestamp.FromMillis(dueAt.Int64() - (closed.DueAt.Int64() - closed.DueStartAt.Int64()))
		dueStartAt = &start
	}
	// An open status only: a successor created closed would repeat on every later write.
	var statusID id.ID
	err = tx.QueryRowContext(ctx, "SELECT id FROM task_statuses WHERE workspace_id = $1 AND project_id = $2 "+
		"AND category IN ('unstarted', 'started') "+
		"ORDER BY CASE category WHEN 'unstarted' THEN 0 ELSE 1 END, position, id LIMIT 1",
		actor.WorkspaceID, closed.ProjectID).Scan(&statusID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// A full trial leaves the occurrence pending; the series continues once there is room.
	if err := hooks.EnsureTrialCapacity(ctx, tx, actor.WorkspaceID, hooks.TrialLimitTasks, 1); err != nil {
		var reached *hooks.TrialLimitReached
		if errors.As(err, &reached) {
			return nil
		}
		return err
	}
	assigneeIDs := make([]id.ID, 0, len(closed.AssigneeIDs))
	for _, userID := range closed.AssigneeIDs {
		var assignable int64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM memberships WHERE workspace_id = $1 AND user_id = $2 "+
			"AND role <> 'guest'", actor.WorkspaceID, userID).Scan(&assignable); err != nil {
			return err
		}
		if assignable != 1 {
			continue
		}
		// Nobody is assigned to a task of a project they do not see.
		sees, err := access.UserSeesProject(ctx, tx, closed.ProjectID, userID)
		if err != nil {
			return err
		}
		if sees {
			assigneeIDs = append(assigneeIDs, userID)
		}
	}
	input := CreateTask{
		ProjectID:       closed.ProjectID,
		StatusID:        statusID,
		Title:           closed.Title,
		Description:     closed.Description,
		DescriptionJSON: closed.DescriptionJSON,
		Priority:        closed.Priority,
		AssigneeIDs:     assigneeIDs,
		LabelIDs:        closed.LabelIDs,
		DueStartAt:      dueStartAt,
		DueAt:           dueAt,
		MilestoneID:     closed.MilestoneID,
		// A cycle is a time box: the next occurrence is due later, so it starts without one.
		CycleID:  nil,
		Estimate: closed.Estimate,
	}
	if closed.Parent != nil {
		input.ParentTaskID = &closed.Parent.ID
	}
	var serviceAccountID *id.ID
	if actor.ServiceAccount != nil {
		serviceAccountID = &actor.ServiceAccount.ID
	}
	nextID := id.New()
	recurrenceID := p.recurrenceID
	if _, err := insertTaskRowsInTx(ctx, tx, nextID, actor.WorkspaceID, actor.ActorID, serviceAccountID, &input,
		&ImportedTask{}, &recurrenceID, actor.Now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET recurrence_next_id = $1 WHERE id = $2", nextID, closedID); err != nil {
		return err
	}
	metadata := map[string]any{"recurrence_of": closedID}
	user := &actor.ActorID
	if account := actor.ServiceAccount; account != nil {
		metadata["actor_service_account_id"] = account.ID
		metadata["actor_service_account_name"] = account.Name
		user = nil
	}
	if err := audit.Record(ctx, tx, actor.WorkspaceID, audit.Entry{ActorID: user, Action: "task.created",
		Outcome: audit.Success, ResourceType: "task", ResourceID: &nextID, RequestID: actor.RequestID,
		Metadata: metadata, Now: actor.Now}); err != nil {
		return err
	}
	if actor.ServiceAccount != nil {
		return nil
	}
	return notifyUsers(ctx, tx, actor.WorkspaceID, actor.ActorID, NotificationRequest{Kind: "task_assigned",
		TaskID: nextID, Recipients: input.AssigneeIDs}, actor.Now)
}
