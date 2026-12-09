package tokenapi

// Milestones and cycles of approved projects, and status and label deletes.

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

const dayMS = 86_400_000

// NoonMS is NOON_MS: a deadline or milestone day is stored at noon UTC.
const NoonMS = 12 * 3_600_000

// ParsePlanTime is parse_plan_time: a YYYY-MM-DD day (chrono's %Y-%m-%d) at offset after its UTC midnight, or an
// RFC 3339 time.
func ParsePlanTime(raw string, offset int64) (timestamp.Millis, bool) {
	if parts := strings.Split(raw, "-"); len(parts) == 3 && digits(parts[0], 1, 9) && digits(parts[1], 1, 2) &&
		digits(parts[2], 1, 2) {
		year, _ := strconv.Atoi(parts[0])
		month, _ := strconv.Atoi(parts[1])
		day, _ := strconv.Atoi(parts[2])
		at := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
		if at.Year() == year && int(at.Month()) == month && at.Day() == day {
			return timestamp.Millis(at.UnixMilli() + offset), true
		}
	}
	text, _ := json.Marshal(raw)
	var at timestamp.Millis
	if err := at.UnmarshalJSON(text); err != nil {
		return 0, false
	}
	return at, true
}

func digits(text string, least, most int) bool {
	if len(text) < least || len(text) > most {
		return false
	}
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return false
		}
	}
	return true
}

// CreateMilestone adds a milestone after the approved project's others.
func (a *Authorized) CreateMilestone(ctx context.Context, projectID id.ID, name string, description *string, targetAt *timestamp.Millis) (tasks.MilestoneRecord, error) {
	var none tasks.MilestoneRecord
	if err := a.planProject(projectID); err != nil {
		return none, err
	}
	name, err := validName(name, 200, "A milestone name has 1 to 200 characters")
	if err != nil {
		return none, err
	}
	if description, err = planDescription(description); err != nil {
		return none, err
	}
	p := a.principal
	milestone, err := a.granted().CreateMilestone(ctx, p.WorkspaceID, projectID, p.ActorID, name, description, targetAt,
		a.requestID, timestamp.Now())
	return milestone, milestoneError(err)
}

func (a *Authorized) UpdateMilestone(ctx context.Context, projectID, milestoneID id.ID, expectedVersion uint64, changes tasks.MilestoneChanges) (tasks.MilestoneRecord, error) {
	var none tasks.MilestoneRecord
	if err := a.planProject(projectID); err != nil {
		return none, err
	}
	if changes.Name != nil {
		name, err := validName(*changes.Name, 200, "A milestone name has 1 to 200 characters")
		if err != nil {
			return none, err
		}
		changes.Name = &name
	}
	if changes.Description.Set {
		description, err := planDescription(changes.Description.Value)
		if err != nil {
			return none, err
		}
		changes.Description = httpx.Patch[string]{Set: true, Value: description}
	}
	p := a.principal
	milestone, err := a.granted().UpdateMilestone(ctx, p.WorkspaceID, projectID, milestoneID, p.ActorID, changes,
		expectedVersion, a.requestID, timestamp.Now())
	return milestone, milestoneError(err)
}

// DeleteMilestone deletes a milestone; its tasks stay, without a milestone.
func (a *Authorized) DeleteMilestone(ctx context.Context, projectID, milestoneID id.ID, expectedVersion uint64) error {
	if err := a.planProject(projectID); err != nil {
		return err
	}
	p := a.principal
	return taskErr(a.granted().DeleteMilestone(ctx, p.WorkspaceID, projectID, milestoneID, p.ActorID, expectedVersion,
		a.requestID, timestamp.Now()))
}

// CreateCycle adds the approved project's next cycle. Missing dates follow the web app: the cycle starts when the
// last one ends and lasts as many days, or (the first cycle) starts at today's UTC midnight and lasts two weeks;
// a given startsAt alone keeps that length.
func (a *Authorized) CreateCycle(ctx context.Context, projectID id.ID, name *string, startsAt, endsAt *timestamp.Millis) (CycleView, error) {
	if err := a.planProject(projectID); err != nil {
		return CycleView{}, err
	}
	name, err := cycleName(name)
	if err != nil {
		return CycleView{}, err
	}
	p := a.principal
	now := timestamp.Now()
	var start, end timestamp.Millis
	if startsAt != nil && endsAt != nil {
		start, end = *startsAt, *endsAt
	} else {
		cycles, err := a.api.tasks.Cycles(ctx, p.WorkspaceID, projectID, p.ActorID)
		if err != nil {
			return CycleView{}, taskErr(err)
		}
		defaultStart, length := nextCycleSpan(cycles, now)
		start = defaultStart
		if startsAt != nil {
			start = *startsAt
		}
		end = timestamp.Millis(start.Int64() + length)
		if endsAt != nil {
			end = *endsAt
		}
	}
	created, err := a.granted().CreateCycle(ctx, p.WorkspaceID, projectID, p.ActorID, name, start, end, a.requestID, now)
	if err != nil {
		return CycleView{}, cycleError(err)
	}
	return a.cycleView(ctx, projectID, created)
}

func (a *Authorized) UpdateCycle(ctx context.Context, projectID, cycleID id.ID, expectedVersion uint64, changes tasks.CycleChanges) (CycleView, error) {
	if err := a.planProject(projectID); err != nil {
		return CycleView{}, err
	}
	if changes.Name.Set {
		name, err := cycleName(changes.Name.Value)
		if err != nil {
			return CycleView{}, err
		}
		changes.Name = httpx.Patch[string]{Set: true, Value: name}
	}
	p := a.principal
	updated, err := a.granted().UpdateCycle(ctx, p.WorkspaceID, projectID, cycleID, p.ActorID, changes, expectedVersion,
		a.requestID, timestamp.Now())
	if err != nil {
		return CycleView{}, cycleError(err)
	}
	return a.cycleView(ctx, projectID, updated)
}

// DeleteCycle deletes a cycle; its tasks stay, without a cycle.
func (a *Authorized) DeleteCycle(ctx context.Context, projectID, cycleID id.ID, expectedVersion uint64) error {
	if err := a.planProject(projectID); err != nil {
		return err
	}
	p := a.principal
	return taskErr(a.granted().DeleteCycle(ctx, p.WorkspaceID, projectID, cycleID, p.ActorID, expectedVersion,
		a.requestID, timestamp.Now()))
}

// DeleteStatus deletes an unused status of an approved project. Needs a member who may manage the project; the
// Duplicate status stays.
func (a *Authorized) DeleteStatus(ctx context.Context, projectID, statusID id.ID, expectedVersion uint64) error {
	if err := a.planProject(projectID); err != nil {
		return err
	}
	p := a.principal
	err := a.granted().DeleteStatus(ctx, p.WorkspaceID, projectID, statusID, p.ActorID, expectedVersion, a.requestID,
		timestamp.Now())
	var field *tasks.InvalidError
	switch {
	case errors.As(err, &field) && field.Field == "status_id":
		return invalid("The Duplicate status cannot be deleted")
	case errors.Is(err, tasks.ErrConflict):
		return &ConflictError{Message: "Tasks use this status, in the trash too: move them to another status first"}
	}
	return planManageForbidden(err)
}

// DeleteLabel deletes a label of an approved project and takes it off its tasks. Needs a member who may manage
// the project.
func (a *Authorized) DeleteLabel(ctx context.Context, projectID, labelID id.ID, expectedVersion uint64) error {
	if err := a.planProject(projectID); err != nil {
		return err
	}
	p := a.principal
	return planManageForbidden(a.granted().DeleteLabel(ctx, p.WorkspaceID, projectID, labelID, p.ActorID, expectedVersion,
		a.requestID, timestamp.Now()))
}

// planProject: a task write in an approved project.
func (a *Authorized) planProject(projectID id.ID) error {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return err
	}
	if !a.approved(projectID) {
		return ErrNotAvailable
	}
	return nil
}

// cycleView is the cycle as list_cycles shows it, with its relative place among the project's cycles.
func (a *Authorized) cycleView(ctx context.Context, projectID id.ID, cycle tasks.CycleRecord) (CycleView, error) {
	p := a.principal
	cycles, err := a.api.tasks.Cycles(ctx, p.WorkspaceID, projectID, p.ActorID)
	if err != nil {
		return CycleView{}, taskErr(err)
	}
	return findCycleView(cycleViews(cycles, timestamp.Now()), cycle), nil
}

// findCycleView is cycle's view among views, or the cycle without a relative place.
func findCycleView(views []CycleView, cycle tasks.CycleRecord) CycleView {
	for _, view := range views {
		if view.ID == cycle.ID {
			return view
		}
	}
	return CycleView{CycleRecord: cycle}
}

// nextCycleSpan is the web app's default span for a new cycle, as a start and a length in milliseconds.
func nextCycleSpan(cycles []tasks.CycleRecord, now timestamp.Millis) (timestamp.Millis, int64) {
	var last *tasks.CycleRecord
	for i := range cycles {
		// max_by_key keeps the last of equal keys.
		if last == nil || cycles[i].EndsAt.Int64() >= last.EndsAt.Int64() {
			last = &cycles[i]
		}
	}
	if last == nil {
		today := floorDiv(now.Int64(), dayMS) * dayMS
		return timestamp.Millis(today), 14 * dayMS
	}
	days := int64(math.Max(math.Round(float64(last.EndsAt.Int64()-last.StartsAt.Int64())/float64(dayMS)), 1))
	return last.EndsAt, days * dayMS
}

func floorDiv(x, y int64) int64 {
	q := x / y
	if x%y != 0 && (x < 0) != (y < 0) {
		q--
	}
	return q
}

// planDescription: a blank description is none; otherwise at most 20,000 characters.
func planDescription(value *string) (*string, error) {
	switch {
	case value == nil:
		return nil, nil
	case strings.TrimSpace(*value) == "":
		return nil, nil
	case utf8.RuneCountInString(*value) > 20_000 || len(*value) > 20_000:
		return nil, invalid("A description has at most 20,000 characters")
	}
	return value, nil
}

// cycleName: an optional cycle name, trimmed; blank is none.
func cycleName(value *string) (*string, error) {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil, nil
	}
	name, err := validName(*value, 200, "A cycle name has at most 200 characters")
	if err != nil {
		return nil, err
	}
	return &name, nil
}

func milestoneError(err error) error {
	if errors.Is(err, tasks.ErrConflict) {
		return &ConflictError{Message: "The project already has a milestone with this name"}
	}
	return taskErr(err)
}

func cycleError(err error) error {
	var field *tasks.InvalidError
	switch {
	case errors.Is(err, tasks.ErrCycleOverlap):
		return &ConflictError{Message: "The dates overlap another cycle of the project (see list_cycles); cycles may touch"}
	case errors.As(err, &field) && field.Field == "ends_at":
		return invalid("ends_at must be after starts_at")
	}
	return taskErr(err)
}

// planManageForbidden maps a refusal: the project is already approved, so a refusal is the manage
// permission.
func planManageForbidden(err error) error {
	if errors.Is(err, tasks.ErrForbidden) {
		return &ForbiddenError{Message: "Deleting statuses and labels needs a member who may manage the project"}
	}
	return taskErr(err)
}
