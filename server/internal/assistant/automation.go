package assistant

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Automations (spec §8): an instruction the assistant runs on a schedule, as its owner. Each member keeps up to
// maxAutomations in a workspace; nobody else sees them.
const (
	maxAutomations         = 20
	maxAutomationNameRunes = 80
	maxInstructionRunes    = 2000
	// automationFailureLimit failures in a row turn an automation off.
	automationFailureLimit = 3
)

// ErrAutomationLimit: the member keeps maxAutomations automations already.
var ErrAutomationLimit = errors.New("assistant: an automation limit of 20")

// InvalidAutomationError says what is wrong with an automation, as members read it.
type InvalidAutomationError struct{ Message string }

func (e *InvalidAutomationError) Error() string { return e.Message }

// Automation is one of a member's automations. Schedule is a five-field cron read in Timezone; NextRunAt is nil
// while it is off.
type Automation struct {
	ID          id.ID  `json:"id"`
	Name        string `json:"name"`
	Instruction string `json:"instruction"`
	Schedule    string `json:"schedule"`
	Timezone    string `json:"timezone"`
	// ScheduleText says when it runs, in words: "Mondays at 9:00 (Berlin time)".
	ScheduleText string `json:"schedule_text"`
	Enabled      bool   `json:"enabled"`
	NextRunAt    *int64 `json:"next_run_at"`
	LastRunAt    *int64 `json:"last_run_at"`
	// Failures is how many runs in a row failed; at three the automation turns off.
	Failures  int64 `json:"failures"`
	CreatedAt int64 `json:"created_at"`
	UpdatedAt int64 `json:"updated_at"`
	userID    id.ID
	workspace id.ID
}

// AutomationInput is a new automation (every field but Enabled), or the fields of one that change.
type AutomationInput struct {
	Name        *string `json:"name"`
	Instruction *string `json:"instruction"`
	Schedule    *string `json:"schedule"`
	Timezone    *string `json:"timezone"`
	Enabled     *bool   `json:"enabled"`
}

const automationColumns = "id, workspace_id, user_id, name, instruction, cron, timezone, enabled, next_run_at, last_run_at, " +
	"failures, created_at, updated_at"

func scanAutomation(row interface{ Scan(...any) error }) (Automation, error) {
	var (
		a          Automation
		enabled    int64
		next, last sql.Null[int64]
	)
	if err := row.Scan(&a.ID, &a.workspace, &a.userID, &a.Name, &a.Instruction, &a.Schedule, &a.Timezone, &enabled,
		&next, &last, &a.Failures, &a.CreatedAt, &a.UpdatedAt); err != nil {
		return a, err
	}
	a.Enabled = enabled == 1
	if next.Valid {
		a.NextRunAt = &next.V
	}
	if last.Valid {
		a.LastRunAt = &last.V
	}
	a.ScheduleText = scheduleText(a.Schedule, a.Timezone)
	return a, nil
}

// loadZone is an IANA time zone a member can choose ("Local" is the server's, so it is not one).
func loadZone(name string) (*time.Location, error) {
	if name == "" || name == "Local" {
		return nil, &InvalidAutomationError{Message: "Choose a time zone."}
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, &InvalidAutomationError{Message: "Unknown time zone " + name + "."}
	}
	return loc, nil
}

// apply changes a to the fields of in, checks the result and sets its next run after now.
func (a *Automation) apply(in AutomationInput, now time.Time) error {
	wasEnabled, oldSchedule, oldZone := a.Enabled, a.Schedule, a.Timezone
	if in.Name != nil {
		a.Name = strings.Join(strings.Fields(*in.Name), " ")
		if a.Name == "" || utf8.RuneCountInString(a.Name) > maxAutomationNameRunes {
			return &InvalidAutomationError{Message: "A name has 1 to 80 characters."}
		}
	}
	if in.Instruction != nil {
		a.Instruction = strings.TrimSpace(*in.Instruction)
		if a.Instruction == "" || utf8.RuneCountInString(a.Instruction) > maxInstructionRunes {
			return &InvalidAutomationError{Message: "An instruction has 1 to 2,000 characters."}
		}
	}
	if in.Schedule != nil {
		a.Schedule = strings.Join(strings.Fields(*in.Schedule), " ")
	}
	if in.Timezone != nil {
		a.Timezone = strings.TrimSpace(*in.Timezone)
	}
	if in.Enabled != nil {
		a.Enabled = *in.Enabled
	}
	loc, err := loadZone(a.Timezone)
	if err != nil {
		return err
	}
	s, err := parseSchedule(a.Schedule)
	if err != nil {
		return &InvalidAutomationError{Message: "Check the schedule: " +
			strings.TrimPrefix(err.Error(), ErrBadSchedule.Error()+": ") + "."}
	}
	next, ok := s.next(now, loc)
	if !ok {
		return &InvalidAutomationError{Message: "That schedule never runs."}
	}
	switch {
	case !a.Enabled:
		a.NextRunAt = nil
	case !wasEnabled || a.NextRunAt == nil || a.Schedule != oldSchedule || a.Timezone != oldZone:
		at := next.UnixMilli()
		a.NextRunAt = &at
	}
	if a.Enabled && !wasEnabled {
		a.Failures = 0
	}
	a.ScheduleText = scheduleText(a.Schedule, a.Timezone)
	return nil
}

// ListAutomations are the member's automations in the workspace, oldest first.
func (s *Store) ListAutomations(ctx context.Context, ws, user id.ID) ([]Automation, error) {
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT "+automationColumns+" FROM assistant_automations "+
		"WHERE workspace_id = $1 AND user_id = $2 ORDER BY created_at, id", ws, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Automation{}
	for rows.Next() {
		a, err := scanAutomation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetAutomation is one of the member's automations; ErrNotFound for another member's.
func (s *Store) GetAutomation(ctx context.Context, ws, user, automation id.ID) (Automation, error) {
	return s.automation(ctx, s.db.Pool(), ws, user, automation)
}

func (s *Store) automation(ctx context.Context, q queryer, ws, user, automation id.ID) (Automation, error) {
	a, err := scanAutomation(q.QueryRowContext(ctx, "SELECT "+automationColumns+" FROM assistant_automations "+
		"WHERE id = $1 AND workspace_id = $2 AND user_id = $3", automation, ws, user))
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

// CreateAutomation saves a new automation, on; ErrAutomationLimit at maxAutomations.
func (s *Store) CreateAutomation(ctx context.Context, ws, user id.ID, in AutomationInput, now time.Time) (Automation, error) {
	for _, field := range []*string{in.Name, in.Instruction, in.Schedule, in.Timezone} {
		if field == nil {
			return Automation{}, &InvalidAutomationError{Message: "An automation needs a name, an instruction, a schedule " +
				"and a time zone."}
		}
	}
	a := Automation{ID: id.New(), Enabled: true, workspace: ws, userID: user}
	if err := a.apply(in, now); err != nil {
		return Automation{}, err
	}
	a.CreatedAt = int64(timestamp.Now())
	a.UpdatedAt = a.CreatedAt
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return Automation{}, err
	}
	defer tx.Rollback()
	var count int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM assistant_automations WHERE workspace_id = $1 AND user_id = $2",
		ws, user).Scan(&count); err != nil {
		return Automation{}, err
	}
	if count >= maxAutomations {
		return Automation{}, ErrAutomationLimit
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO assistant_automations (id, workspace_id, user_id, name, instruction, cron, "+
		"timezone, enabled, next_run_at, failures, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, 1, $8, 0, $9, $9)",
		a.ID, ws, user, a.Name, a.Instruction, a.Schedule, a.Timezone, nullable(a.NextRunAt), a.CreatedAt); err != nil {
		return Automation{}, err
	}
	return a, tx.Commit()
}

func nullable(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

// UpdateAutomation changes the fields of in. Turning it on clears its failures; a new schedule or time zone
// moves its next run.
func (s *Store) UpdateAutomation(ctx context.Context, ws, user, automation id.ID, in AutomationInput, now time.Time) (Automation, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return Automation{}, err
	}
	defer tx.Rollback()
	a, err := s.automation(ctx, tx, ws, user, automation)
	if err != nil {
		return a, err
	}
	if err := a.apply(in, now); err != nil {
		return Automation{}, err
	}
	a.UpdatedAt = int64(timestamp.Now())
	if _, err := tx.ExecContext(ctx, "UPDATE assistant_automations SET name = $1, instruction = $2, cron = $3, timezone = $4, "+
		"enabled = $5, next_run_at = $6, failures = $7, updated_at = $8 WHERE id = $9", a.Name, a.Instruction, a.Schedule,
		a.Timezone, onOff(a.Enabled), nullable(a.NextRunAt), a.Failures, a.UpdatedAt, a.ID); err != nil {
		return Automation{}, err
	}
	return a, tx.Commit()
}

func onOff(on bool) int64 {
	if on {
		return 1
	}
	return 0
}

// DeleteAutomation deletes one of the member's automations; its conversations stay, unlinked.
func (s *Store) DeleteAutomation(ctx context.Context, ws, user, automation id.ID) error {
	tx, err := s.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "DELETE FROM assistant_automations WHERE id = $1 AND workspace_id = $2 AND user_id = $3",
		automation, ws, user)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// AutomationRun is one run of an automation: its conversation and the state of the conversation's last run.
type AutomationRun struct {
	ConversationID id.ID   `json:"conversation_id"`
	Title          string  `json:"title"`
	Status         string  `json:"status"`
	Error          *string `json:"error"`
	StartedAt      int64   `json:"started_at"`
	EndedAt        *int64  `json:"ended_at"`
}

// automationRunsShown is how many runs the history shows.
const automationRunsShown = 20

// AutomationRuns are the latest runs of one of the member's automations, newest first.
func (s *Store) AutomationRuns(ctx context.Context, ws, user, automation id.ID) ([]AutomationRun, error) {
	if _, err := s.GetAutomation(ctx, ws, user, automation); err != nil {
		return nil, err
	}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT c.id, c.title, r.status, r.error, r.started_at, r.ended_at "+
		"FROM assistant_conversations c JOIN assistant_runs r ON r.id = (SELECT id FROM assistant_runs "+
		"WHERE conversation_id = c.id ORDER BY started_at DESC, id DESC LIMIT 1) "+
		"WHERE c.automation_id = $1 AND c.workspace_id = $2 AND c.user_id = $3 AND c.deleted_at IS NULL "+
		"ORDER BY c.created_at DESC, c.id DESC LIMIT $4", automation, ws, user, automationRunsShown)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AutomationRun{}
	for rows.Next() {
		var (
			run   AutomationRun
			text  sql.Null[string]
			ended sql.Null[int64]
		)
		if err := rows.Scan(&run.ConversationID, &run.Title, &run.Status, &text, &run.StartedAt, &ended); err != nil {
			return nil, err
		}
		if text.Valid {
			run.Error = &text.V
		}
		if ended.Valid {
			run.EndedAt = &ended.V
		}
		out = append(out, run)
	}
	return out, rows.Err()
}
