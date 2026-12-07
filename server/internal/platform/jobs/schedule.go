package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

var (
	ErrCronFieldCount = errors.New("cron expressions must have exactly five fields")
	ErrZeroInterval   = errors.New("fixed schedule intervals must be positive")
	ErrTimestampRange = errors.New("schedule timestamp is outside the supported UTC range")
)

type InvalidCronError struct{ Message string }

func (e *InvalidCronError) Error() string { return "invalid cron expression: " + e.Message }

type InvalidStoredScheduleError struct{ Value string }

func (e *InvalidStoredScheduleError) Error() string { return "invalid stored schedule: " + e.Value }

type CatchUpMode string

const (
	// CatchUpLatest makes one job for the latest missed run.
	CatchUpLatest CatchUpMode = "latest"
	// CatchUpFull makes one job for every missed run.
	CatchUpFull CatchUpMode = "full"
)

func parseCatchUp(value string) (CatchUpMode, error) {
	switch mode := CatchUpMode(value); mode {
	case CatchUpLatest, CatchUpFull:
		return mode, nil
	}
	return "", &InvalidStoredScheduleError{Value: value}
}

// recurrence is a fixed interval in milliseconds, or a cron schedule when cron is set.
type recurrence struct {
	intervalMillis uint64
	cron           *CronSchedule
}

func (r recurrence) encoded() string {
	if r.cron != nil {
		return "cron:" + r.cron.expression
	}
	return fmt.Sprintf("interval:%d", r.intervalMillis)
}

// RecurringSchedule is one row of the schedules table: it makes a job of Kind at each run.
type RecurringSchedule struct {
	ID          id.ID
	WorkspaceID *string
	Kind        JobKind
	Payload     json.RawMessage
	recurrence  recurrence
	NextRunAt   timestamp.Millis
	CatchUp     CatchUpMode
	Enabled     bool
}

// IntervalSchedule runs every interval (in whole milliseconds, at least one), first at nextRunAt.
func IntervalSchedule(kind JobKind, payload json.RawMessage, interval time.Duration,
	nextRunAt timestamp.Millis) RecurringSchedule {
	if interval.Milliseconds() <= 0 {
		panic("fixed schedule intervals must be at least one millisecond")
	}
	return RecurringSchedule{ID: id.New(), Kind: kind, Payload: payload,
		recurrence: recurrence{intervalMillis: uint64(interval.Milliseconds())}, NextRunAt: nextRunAt,
		CatchUp: CatchUpLatest, Enabled: true}
}

// CronRecurringSchedule runs at the times of a five-field UTC cron expression, first at nextRunAt.
func CronRecurringSchedule(kind JobKind, payload json.RawMessage, expression string,
	nextRunAt timestamp.Millis) (RecurringSchedule, error) {
	cron, err := ParseCron(expression)
	if err != nil {
		return RecurringSchedule{}, err
	}
	return RecurringSchedule{ID: id.New(), Kind: kind, Payload: payload, recurrence: recurrence{cron: cron},
		NextRunAt: nextRunAt, CatchUp: CatchUpLatest, Enabled: true}, nil
}

func (s RecurringSchedule) WithCatchUp(catchUp CatchUpMode) RecurringSchedule {
	s.CatchUp = catchUp
	return s
}

func (s RecurringSchedule) WithWorkspace(workspaceID string) RecurringSchedule {
	s.WorkspaceID = &workspaceID
	return s
}

// Scheduler makes the jobs of the due schedules.
type Scheduler struct{ store *JobStore }

func NewScheduler(store *JobStore) *Scheduler { return &Scheduler{store: store} }

// Upsert writes schedule, replacing the row with its id (but not its consecutive_failures).
func (s *Scheduler) Upsert(ctx context.Context, schedule RecurringSchedule) error {
	return s.writeSchedule(ctx, schedule, "INSERT INTO schedules (id, workspace_id, job_kind, payload_json, schedule, "+
		"next_run_at, catch_up_mode, consecutive_failures, enabled, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, 0, $8, $9) "+
		"ON CONFLICT(id) DO UPDATE SET workspace_id = excluded.workspace_id, "+
		"job_kind = excluded.job_kind, payload_json = excluded.payload_json, "+
		"schedule = excluded.schedule, next_run_at = excluded.next_run_at, "+
		"catch_up_mode = excluded.catch_up_mode, enabled = excluded.enabled, "+
		"updated_at = excluded.updated_at", stringValue(schedule.WorkspaceID))
}

// Ensure adds schedule as an instance-wide schedule unless one of its kind exists. Servers that start at the
// same time all call this; the unique index keeps one row.
func (s *Scheduler) Ensure(ctx context.Context, schedule RecurringSchedule) error {
	return s.writeSchedule(ctx, schedule, "INSERT INTO schedules (id, workspace_id, job_kind, payload_json, schedule, "+
		"next_run_at, catch_up_mode, consecutive_failures, enabled, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, 0, $8, $9) ON CONFLICT DO NOTHING", nil)
}

func (s *Scheduler) writeSchedule(ctx context.Context, schedule RecurringSchedule, query string,
	workspaceID any) error {
	if err := s.store.RegisterKind(schedule.Kind); err != nil {
		return err
	}
	payload, err := compactPayload(schedule.Payload)
	if err != nil {
		return err
	}
	enabled := int64(0)
	if schedule.Enabled {
		enabled = 1
	}
	tx, err := s.store.database.JobsTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, query, schedule.ID.String(), workspaceID, schedule.Kind.name, payload,
		schedule.recurrence.encoded(), int64(schedule.NextRunAt), string(schedule.CatchUp), enabled,
		int64(timestamp.Now())); err != nil {
		return err
	}
	return tx.Commit()
}

const scheduleColumns = "id, workspace_id, job_kind, payload_json, schedule, next_run_at, catch_up_mode"

// MaterializeDue makes the jobs of every enabled schedule due at now and moves each schedule to its next run.
// A run that already has its job (schedule_id, scheduled_for) is not made again. Returns the new job ids.
func (s *Scheduler) MaterializeDue(ctx context.Context, now timestamp.Millis) ([]id.ID, error) {
	schedules, err := s.loadSchedules(ctx, "SELECT "+scheduleColumns+
		" FROM schedules WHERE enabled = 1 AND next_run_at <= $1 ORDER BY next_run_at, id", int64(now))
	if err != nil {
		return nil, err
	}
	var created []id.ID
	for _, decoded := range schedules {
		schedule, err := decoded()
		if err != nil {
			return nil, err
		}
		occurrences, nextRunAt, err := dueOccurrences(schedule, now)
		if err != nil {
			return nil, err
		}
		jobIDs, err := s.materialize(ctx, schedule, occurrences, nextRunAt, now)
		if err != nil {
			return nil, err
		}
		created = append(created, jobIDs...)
	}
	return created, nil
}

func (s *Scheduler) materialize(ctx context.Context, schedule RecurringSchedule, occurrences []timestamp.Millis,
	nextRunAt, now timestamp.Millis) ([]id.ID, error) {
	payload, err := compactPayload(schedule.Payload)
	if err != nil {
		return nil, err
	}
	tx, err := s.store.database.JobsTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var created []id.ID
	for _, occurrence := range occurrences {
		jobID := id.New()
		result, err := tx.ExecContext(ctx, "INSERT INTO jobs (id, workspace_id, schedule_id, scheduled_for, "+
			"kind, payload_json, state, priority, attempt_count, max_attempts, available_at, created_at, updated_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, 'queued', $7, 0, $8, $9, $10, $11) ON CONFLICT DO NOTHING",
			jobID.String(), stringValue(schedule.WorkspaceID), schedule.ID.String(), int64(occurrence),
			schedule.Kind.name, payload, string(PriorityNormal), int64(schedule.Kind.maxAttempts), int64(occurrence),
			int64(now), int64(now))
		if err != nil {
			return nil, err
		}
		if affected, err := result.RowsAffected(); err != nil {
			return nil, err
		} else if affected == 1 {
			created = append(created, jobID)
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE schedules SET next_run_at = $1, last_materialized_at = $2, "+
		"updated_at = $3 WHERE id = $4", int64(nextRunAt), int64(now), int64(now), schedule.ID.String()); err != nil {
		return nil, err
	}
	return created, tx.Commit()
}

// ValidateEnabled decodes every enabled schedule, so corrupt definitions fail readiness before work is accepted.
func (s *Scheduler) ValidateEnabled(ctx context.Context) error {
	schedules, err := s.loadSchedules(ctx, "SELECT "+scheduleColumns+" FROM schedules WHERE enabled = 1 ORDER BY id")
	if err != nil {
		return err
	}
	for _, decoded := range schedules {
		if _, err := decoded(); err != nil {
			return err
		}
	}
	return nil
}

// SchedulerInterval is how often Run materializes due schedules.
const SchedulerInterval = 60 * time.Second

// Run materializes due schedules every minute at the database's time until ctx ends. A busy database is retried
// on the next round; any other error ends Run.
func (s *Scheduler) Run(ctx context.Context) error {
	for {
		now, err := s.store.DatabaseNow(ctx)
		if err == nil {
			_, err = s.MaterializeDue(ctx, now)
		}
		if ctx.Err() != nil {
			return nil
		}
		if db.IsTransientLockError(err) {
			slog.Warn("scheduler: the database is busy; retrying on the next round", "error", err)
		} else if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(SchedulerInterval):
		}
	}
}

// loadSchedules reads the rows of query and returns one decoder per row, so a caller can act on the rows before
// a bad one.
func (s *Scheduler) loadSchedules(ctx context.Context, query string,
	args ...any) ([]func() (RecurringSchedule, error), error) {
	rows, err := s.store.database.Pool().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var decoders []func() (RecurringSchedule, error)
	for rows.Next() {
		var row storedSchedule
		if err := rows.Scan(&row.id, &row.workspaceID, &row.jobKind, &row.payload, &row.schedule, &row.nextRunAt,
			&row.catchUp); err != nil {
			return nil, err
		}
		decoders = append(decoders, func() (RecurringSchedule, error) { return row.decode(s.store) })
	}
	return decoders, rows.Err()
}

type storedSchedule struct {
	id, jobKind, payload, schedule, catchUp string
	workspaceID                             sql.NullString
	nextRunAt                               int64
}

func (row storedSchedule) decode(store *JobStore) (RecurringSchedule, error) {
	var r recurrence
	if milliseconds, ok := strings.CutPrefix(row.schedule, "interval:"); ok {
		value, err := strconv.ParseUint(strings.TrimPrefix(milliseconds, "+"), 10, 64)
		if err != nil {
			return RecurringSchedule{}, &InvalidStoredScheduleError{Value: row.schedule}
		}
		if value == 0 {
			return RecurringSchedule{}, ErrZeroInterval
		}
		r.intervalMillis = value
	} else if expression, ok := strings.CutPrefix(row.schedule, "cron:"); ok {
		cron, err := ParseCron(expression)
		if err != nil {
			return RecurringSchedule{}, err
		}
		r.cron = cron
	} else {
		return RecurringSchedule{}, &InvalidStoredScheduleError{Value: row.schedule}
	}
	scheduleID, err := id.Parse(row.id)
	if err != nil {
		return RecurringSchedule{}, err
	}
	if !json.Valid([]byte(row.payload)) {
		var probe any
		return RecurringSchedule{}, json.Unmarshal([]byte(row.payload), &probe)
	}
	catchUp, err := parseCatchUp(row.catchUp)
	if err != nil {
		return RecurringSchedule{}, err
	}
	schedule := RecurringSchedule{ID: scheduleID, Kind: store.resolveKind(row.jobKind),
		Payload: json.RawMessage(row.payload), recurrence: r, NextRunAt: timestamp.Millis(row.nextRunAt),
		CatchUp: catchUp, Enabled: true}
	if row.workspaceID.Valid {
		schedule.WorkspaceID = &row.workspaceID.String
	}
	return schedule, nil
}

// dueOccurrences is the runs of schedule to make at now, and its next run after them.
func dueOccurrences(schedule RecurringSchedule, now timestamp.Millis) ([]timestamp.Millis, timestamp.Millis, error) {
	if schedule.recurrence.cron == nil && schedule.recurrence.intervalMillis > math.MaxInt64 {
		return nil, 0, ErrTimestampRange
	}
	interval := int64(schedule.recurrence.intervalMillis)
	if schedule.CatchUp == CatchUpLatest && schedule.recurrence.cron == nil {
		elapsed := int64(now) - int64(schedule.NextRunAt)
		latest, ok := checkedAdd(int64(schedule.NextRunAt), (elapsed/interval)*interval)
		if !ok {
			return nil, 0, ErrTimestampRange
		}
		next, ok := checkedAdd(latest, interval)
		if !ok {
			return nil, 0, ErrTimestampRange
		}
		return []timestamp.Millis{timestamp.Millis(latest)}, timestamp.Millis(next), nil
	}

	var occurrences []timestamp.Millis
	current := schedule.NextRunAt
	for current <= now {
		if schedule.CatchUp == CatchUpLatest {
			occurrences = occurrences[:0]
		}
		occurrences = append(occurrences, current)
		if schedule.recurrence.cron != nil {
			next, err := schedule.recurrence.cron.NextAfter(current)
			if err != nil {
				return nil, 0, err
			}
			current = next
		} else {
			next, ok := checkedAdd(int64(current), interval)
			if !ok {
				return nil, 0, ErrTimestampRange
			}
			current = timestamp.Millis(next)
		}
	}
	return occurrences, current, nil
}

func checkedAdd(a, b int64) (int64, bool) {
	sum := a + b
	if (b > 0 && sum < a) || (b < 0 && sum > a) {
		return 0, false
	}
	return sum, true
}
