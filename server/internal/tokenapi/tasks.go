package tokenapi

// The task, comment, project, status and label methods.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskfilter"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/workspaces"
)

// Find an imported task or comment by external_id (bind order: workspace, external ID).
const (
	externalTask    = "SELECT id, id AS task_id, deleted_at FROM tasks WHERE workspace_id = $1 AND external_id = $2"
	externalComment = "SELECT task_comments.id, task_comments.task_id, tasks.deleted_at " +
		"FROM task_comments JOIN tasks ON tasks.id = task_comments.task_id " +
		"WHERE task_comments.workspace_id = $1 AND task_comments.external_id = $2"
)

// TaskView is ReadTask plus the parent's id while the parent is in an approved project, the identifier (ENG-12)
// and the task's page in the web app (schema PublicTask).
type TaskView struct {
	ReadTask
	// null when the task has no parent or the parent is not in an approved project.
	ParentTaskID *id.ID `json:"parent_task_id"`
	// The project key and the task number (ENG-12).
	Identifier string `json:"identifier"`
	// The task's page in the Orbit web app.
	URL string `json:"url"`
}

func newTaskView(task tasks.TaskRecord, grant []id.ID, key, webOrigin string) TaskView {
	view := TaskView{ReadTask: NewReadTask(task), Identifier: fmt.Sprintf("%s-%d", key, task.Number),
		URL: fmt.Sprintf("%s/tasks/%s?workspace=%s", webOrigin, task.ID, task.WorkspaceID)}
	if task.Parent != nil && slices.Contains(grant, task.Parent.ProjectID) {
		parent := task.Parent.ID
		view.ParentTaskID = &parent
	}
	return view
}

// TaskQuery is a list_tasks query.
type TaskQuery struct {
	ProjectID *id.ID
	Query     *string
	StatusID  *id.ID
	Assignee  *AssigneeFilter
	LabelID   *id.ID
	Priority  *string
	Milestone *MilestoneFilter
	Cycle     *CycleFilter
	// Only tasks due strictly before / after this moment.
	DueBefore *timestamp.Millis
	DueAfter  *timestamp.Millis
	// true: only tasks with a due date; false: only tasks without one.
	HasDueDate *bool
	// true: only completed tasks; false: only open ones.
	Completed *bool
	// Only tasks completed at or after this moment.
	CompletedAfter *timestamp.Millis
	// Only the direct sub-issues of this task, which must be in an approved project.
	ParentTaskID *id.ID
	// Only tasks that match this saved view, with its show-completed and sub-issue options.
	ViewID *id.ID
	// The view's order when unset and ViewID is set, else newest first.
	Sort   *TaskOrder
	Cursor *string
	Limit  *int
}

type TaskOrder struct {
	Sort  tasks.TaskSort
	Order tasks.SortOrder
}

// AssigneeFilter: a member (User set) or unassigned tasks.
type AssigneeFilter struct{ User *id.ID }

// MilestoneFilter: a milestone (ID set) or tasks without one.
type MilestoneFilter struct{ ID *id.ID }

// CycleFilter: a cycle (ID), a relative cycle (Relative), or tasks without one (both unset).
type CycleFilter struct {
	ID       *id.ID
	Relative string
}

// ParseDueBound is parse_due_bound: YYYY-MM-DD (00:00 UTC of that day) or an RFC 3339 time.
func ParseDueBound(raw, invalidText string) (timestamp.Millis, error) {
	if ms, ok := taskimport.ParseInstantMillis(raw); ok {
		return timestamp.Millis(ms), nil
	}
	if day, ok := taskfilter.ParseYMD(strings.TrimSpace(raw)); ok {
		return timestamp.Millis(day * 86_400_000), nil
	}
	return 0, invalid(invalidText)
}

// ParseMilestoneFilter: a milestone ID, or none.
func ParseMilestoneFilter(raw string) (MilestoneFilter, error) {
	if raw == "none" {
		return MilestoneFilter{}, nil
	}
	parsed, err := id.Parse(raw)
	if err != nil {
		return MilestoneFilter{}, invalid("milestone_id must be a milestone ID or `none`")
	}
	return MilestoneFilter{ID: &parsed}, nil
}

// ParseCycleFilter: a cycle ID, current, next, previous, or none.
func ParseCycleFilter(raw string) (CycleFilter, error) {
	switch raw {
	case "none":
		return CycleFilter{}, nil
	case "current", "next", "previous":
		return CycleFilter{Relative: raw}, nil
	}
	parsed, err := id.Parse(raw)
	if err != nil {
		return CycleFilter{}, invalid("cycle_id must be a cycle ID, current, next, previous or none")
	}
	return CycleFilter{ID: &parsed}, nil
}

// CycleView is a cycle and where it stands now: current, next, previous, or null.
type CycleView struct {
	tasks.CycleRecord
	Relative *string `json:"relative"`
}

// cycleViews marks the current, next and previous cycle of one project's cycles (by start date) at now.
func cycleViews(cycles []tasks.CycleRecord, now timestamp.Millis) []CycleView {
	current, next, previous := -1, -1, -1
	for i, c := range cycles {
		if current < 0 && c.StartsAt <= now && now < c.EndsAt {
			current = i
		}
		if next < 0 && c.StartsAt > now {
			next = i
		}
		if c.EndsAt <= now {
			previous = i
		}
	}
	views := make([]CycleView, 0, len(cycles))
	for i, c := range cycles {
		view := CycleView{CycleRecord: c}
		for _, mark := range []struct {
			at   int
			name string
		}{{current, "current"}, {next, "next"}, {previous, "previous"}} {
			if mark.at == i {
				name := mark.name
				view.Relative = &name
				break
			}
		}
		views = append(views, view)
	}
	return views
}

// NewTask is a create_task input.
type NewTask struct {
	ProjectID    id.ID
	StatusID     id.ID
	Title        string
	Description  string
	Priority     string
	AssigneeIDs  []id.ID
	LabelIDs     []id.ID
	ParentTaskID *id.ID
	DueStartAt   *timestamp.Millis
	DueAt        *timestamp.Millis
	MilestoneID  *id.ID
	CycleID      *id.ID
	Estimate     *int64
	// What the source tool kept; needs tasks:import.
	Import *tasks.ImportedTask
}

// NewComment is a create_comment input.
type NewComment struct {
	// Markdown.
	Body string
	// A comment of the same task: the new comment is its reply.
	ParentID *id.ID
	// Members to notify. Not for a service account or a tasks:import token.
	MentionedUserIDs []id.ID
	// What the source tool kept; needs tasks:import.
	Import *CommentImport
}

// CommentImport is the source tool's comment, or an author who is not a member, shown as a bold first line.
type CommentImport struct {
	Source     tasks.ImportedComment
	AuthorName *string
}

// Written is a write that is not repeated: Created is false when an earlier write with the same external_id
// made Value.
type Written[T any] struct {
	Value   T
	Created bool
}

// TaskPatch is an update_task input; Patch fields: Set false keeps, Value nil clears.
type TaskPatch struct {
	ProjectID     *id.ID
	Title         *string
	Description   *string
	StatusID      *id.ID
	Priority      *string
	AssigneeIDs   *[]id.ID
	LabelIDs      *[]id.ID
	DueStartAt    httpx.Patch[timestamp.Millis]
	DueAt         httpx.Patch[timestamp.Millis]
	ParentTaskID  httpx.Patch[id.ID]
	Recurrence    httpx.Patch[tasks.TaskRecurrence]
	MilestoneID   httpx.Patch[id.ID]
	CycleID       httpx.Patch[id.ID]
	Estimate      httpx.Patch[int64]
	DuplicateOfID httpx.Patch[id.ID]
}

// pageLimit is page_limit: 1 to 100 (default 50), and a cursor of at most 4096 bytes.
func pageLimit(cursor *string, limit *int) (int, error) {
	n := 50
	if limit != nil {
		n = *limit
	}
	if n < 1 || n > 100 || (cursor != nil && len(*cursor) > 4096) {
		return 0, invalid("Invalid cursor or limit")
	}
	return n, nil
}

// validName is a trimmed name of 1 to max characters.
func validName(name string, max int, invalidText string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > max {
		return "", invalid(invalidText)
	}
	return name, nil
}

// validColor is #rrggbb in lower case, or def when unset.
func validColor(color *string, def string) (string, error) {
	value := def
	if color != nil {
		value = *color
	}
	if len(value) == 7 && value[0] == '#' {
		ok := true
		for _, b := range []byte(value[1:]) {
			if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F') {
				ok = false
			}
		}
		if ok {
			return strings.ToLower(value), nil
		}
	}
	return "", invalid("A color is #rrggbb")
}

// validateImport checks the import fields both tasks and comments take.
func validateImport(createdAt, updatedAt *timestamp.Millis, externalID *string) error {
	if updatedAt != nil && (createdAt == nil || *updatedAt < *createdAt) {
		return invalid("updated_at needs created_at and must not be before it")
	}
	if externalID != nil && (strings.TrimSpace(*externalID) == "" || utf8.RuneCountInString(*externalID) > 200) {
		return invalid("An external_id has 1 to 200 characters")
	}
	return nil
}

func validateTaskInput(title, description, priority *string) error {
	if (title != nil && (strings.TrimSpace(*title) == "" || utf8.RuneCountInString(*title) > 500)) ||
		(description != nil && len(*description) > 50_000) ||
		(priority != nil && !slices.Contains(Priorities, *priority)) {
		return invalid("Invalid task title, description or priority")
	}
	return nil
}

// views is the public form of records, with the identifiers built from the approved projects' keys.
func (a *Authorized) views(ctx context.Context, records []tasks.TaskRecord) ([]TaskView, error) {
	p := a.principal
	projects, err := a.api.tasks.ApprovedProjects(ctx, p.WorkspaceID, p.ActorID, p.ProjectIDs)
	if err != nil {
		return nil, taskErr(err)
	}
	keys := map[id.ID]string{}
	for _, project := range projects {
		keys[project.ID] = project.Key
	}
	out := make([]TaskView, 0, len(records))
	for _, task := range records {
		key, ok := keys[task.ProjectID]
		if !ok {
			return nil, ErrNotAvailable
		}
		out = append(out, newTaskView(task, p.ProjectIDs, key, a.api.webOrigin))
	}
	return out, nil
}

func (a *Authorized) view(ctx context.Context, task tasks.TaskRecord) (TaskView, error) {
	views, err := a.views(ctx, []tasks.TaskRecord{task})
	if err != nil {
		return TaskView{}, err
	}
	return views[0], nil
}

func (a *Authorized) Labels(ctx context.Context, projectID id.ID, cursor *string, limit *int) (tasks.Page[tasks.LabelRecord], error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return tasks.Page[tasks.LabelRecord]{}, err
	}
	n, err := pageLimit(cursor, limit)
	if err != nil {
		return tasks.Page[tasks.LabelRecord]{}, err
	}
	if !a.approved(projectID) {
		return tasks.Page[tasks.LabelRecord]{}, ErrNotAvailable
	}
	p := a.principal
	page, err := a.api.tasks.Labels(ctx, p.WorkspaceID, &projectID, p.ActorID, cursor, n)
	return page, taskErr(err)
}

func (a *Authorized) Members(ctx context.Context, cursor *string, limit *int) (tasks.Page[MemberView], error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return tasks.Page[MemberView]{}, err
	}
	n, err := pageLimit(cursor, limit)
	if err != nil {
		return tasks.Page[MemberView]{}, err
	}
	var after *id.ID
	if cursor != nil {
		parsed, err := id.Parse(*cursor)
		if err != nil {
			return tasks.Page[MemberView]{}, invalid("Invalid cursor or limit")
		}
		after = &parsed
	}
	p := a.principal
	members, next, err := workspaces.NewStore(a.api.db, false).Members(ctx, p.WorkspaceID, p.ActorID, after, uint64(n))
	if errors.Is(err, workspaces.ErrNotFound) {
		return tasks.Page[MemberView]{}, ErrNotAvailable
	}
	if err != nil {
		return tasks.Page[MemberView]{}, err
	}
	page := tasks.Page[MemberView]{Items: []MemberView{}}
	for _, m := range members {
		page.Items = append(page.Items, MemberView{UserID: m.UserID, DisplayName: m.DisplayName})
	}
	if next != nil {
		text := next.String()
		page.NextCursor = &text
	}
	return page, nil
}

func (a *Authorized) Projects(ctx context.Context) ([]tasks.ProjectRecord, error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return nil, err
	}
	p := a.principal
	// Apply the grant in SQL; never paginate across unapproved projects.
	projects, err := a.api.tasks.ApprovedProjects(ctx, p.WorkspaceID, p.ActorID, p.ProjectIDs)
	return projects, taskErr(err)
}

// CreateProject creates a project with the default workflow. The credential must cover all projects, so the new
// project is approved for it from the next request on.
func (a *Authorized) CreateProject(ctx context.Context, name, key string, color *string) (tasks.ProjectRecord, error) {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return tasks.ProjectRecord{}, err
	}
	if !a.principal.AllProjects {
		return tasks.ProjectRecord{}, ErrAllProjectsRequired
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 200 {
		return tasks.ProjectRecord{}, invalid("Invalid project name")
	}
	normalized, ok := tasks.NormalizeProjectKey(key)
	if !ok {
		return tasks.ProjectRecord{}, invalid("A project key has 1 to 20 letters, digits or underscores")
	}
	colorValue, err := validColor(color, defaultProjectColor)
	if err != nil {
		return tasks.ProjectRecord{}, err
	}
	p := a.principal
	project, err := a.granted().CreateProject(ctx, p.WorkspaceID, p.ActorID, name, normalized, colorValue, false,
		a.requestID, timestamp.Now())
	if errors.Is(err, tasks.ErrConflict) {
		return tasks.ProjectRecord{}, &ConflictError{Message: "A project with this key already exists"}
	}
	return project, taskErr(err)
}

func (a *Authorized) Milestones(ctx context.Context, projectID id.ID) ([]tasks.MilestoneRecord, error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return nil, err
	}
	if !a.approved(projectID) {
		return nil, ErrNotAvailable
	}
	p := a.principal
	milestones, err := a.api.tasks.Milestones(ctx, p.WorkspaceID, projectID, p.ActorID)
	return milestones, taskErr(err)
}

func (a *Authorized) Cycles(ctx context.Context, projectID id.ID) ([]CycleView, error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return nil, err
	}
	if !a.approved(projectID) {
		return nil, ErrNotAvailable
	}
	p := a.principal
	cycles, err := a.api.tasks.Cycles(ctx, p.WorkspaceID, projectID, p.ActorID)
	if err != nil {
		return nil, taskErr(err)
	}
	return cycleViews(cycles, timestamp.Now()), nil
}

func (a *Authorized) Statuses(ctx context.Context, projectID id.ID, cursor *string, limit *int) (tasks.Page[tasks.StatusRecord], error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return tasks.Page[tasks.StatusRecord]{}, err
	}
	n, err := pageLimit(cursor, limit)
	if err != nil {
		return tasks.Page[tasks.StatusRecord]{}, err
	}
	if !a.approved(projectID) {
		return tasks.Page[tasks.StatusRecord]{}, ErrNotAvailable
	}
	p := a.principal
	page, err := a.granted().Statuses(ctx, p.WorkspaceID, projectID, p.ActorID, cursor, n)
	return page, taskErr(err)
}

func condition(field taskfilter.FilterField, operator taskfilter.FilterOperator, value any) taskfilter.FilterNode {
	return taskfilter.Condition{Field: field, Operator: operator, Value: value}
}

func ids(values []id.ID) []any {
	out := make([]any, 0, len(values))
	for _, v := range values {
		out = append(out, v.String())
	}
	return out
}

func (a *Authorized) ListTasks(ctx context.Context, query TaskQuery) (tasks.Page[TaskView], error) {
	var empty tasks.Page[TaskView]
	if err := a.need(apitokens.TasksRead); err != nil {
		return empty, err
	}
	var view *taskfilter.ViewState
	if query.ViewID != nil {
		saved, err := a.SavedView(ctx, *query.ViewID)
		if err != nil {
			return empty, err
		}
		if saved.State == nil {
			return empty, invalid("The view's saved state no longer parses; open the view in Orbit and save it again")
		}
		view = saved.State
	}
	order := TaskOrder{Sort: tasks.TaskSort{Kind: tasks.SortCreatedAt}, Order: tasks.SortDesc}
	switch {
	case query.Sort != nil:
		order = *query.Sort
	case view != nil:
		sort, direction, ok := tasks.TaskOrderByField(view.Display.OrderBy, view.Display.OrderDirection,
			view.Display.OrderFieldID)
		if !ok {
			// a view parses only with its field id when it sorts by a field
			sort, direction = tasks.TaskSort{Kind: tasks.SortPosition}, tasks.SortAsc
		}
		order = TaskOrder{Sort: sort, Order: direction}
	}
	limit := 50
	if query.Limit != nil {
		limit = *query.Limit
	}
	if limit < 1 || limit > 100 || (query.Query != nil && utf8.RuneCountInString(*query.Query) > 500) ||
		(query.Cursor != nil && len(*query.Cursor) > 4096) {
		return empty, invalid("Invalid query length, cursor, or limit")
	}
	if query.Priority != nil && !slices.Contains(Priorities, *query.Priority) {
		return empty, invalid("Invalid priority")
	}
	projectIDs := a.principal.ProjectIDs
	if query.ProjectID != nil {
		if !a.approved(*query.ProjectID) {
			return empty, taskErr(tasks.ErrNotFound)
		}
		projectIDs = []id.ID{*query.ProjectID}
	}
	if query.ParentTaskID != nil {
		if _, err := a.task(ctx, query.ParentTaskID.String()); err != nil {
			return empty, err
		}
	}
	children := []taskfilter.FilterNode{condition(taskfilter.FieldProject, taskfilter.OpIs, ids(projectIDs))}
	if query.Query != nil && *query.Query != "" {
		children = append(children, condition(taskfilter.FieldText, taskfilter.OpContains, *query.Query))
	}
	if query.StatusID != nil {
		children = append(children, condition(taskfilter.FieldStatus, taskfilter.OpIs, ids([]id.ID{*query.StatusID})))
	}
	if query.Assignee != nil {
		if query.Assignee.User != nil {
			children = append(children, condition(taskfilter.FieldAssignee, taskfilter.OpIs, ids([]id.ID{*query.Assignee.User})))
		} else {
			children = append(children, condition(taskfilter.FieldAssignee, taskfilter.OpIsEmpty, nil))
		}
	}
	if query.LabelID != nil {
		children = append(children, condition(taskfilter.FieldLabel, taskfilter.OpIncludesAny, ids([]id.ID{*query.LabelID})))
	}
	if query.Priority != nil {
		children = append(children, condition(taskfilter.FieldPriority, taskfilter.OpIs, []any{*query.Priority}))
	}
	if query.Milestone != nil {
		if query.Milestone.ID != nil {
			children = append(children, condition(taskfilter.FieldMilestone, taskfilter.OpIs, ids([]id.ID{*query.Milestone.ID})))
		} else {
			children = append(children, condition(taskfilter.FieldMilestone, taskfilter.OpIsEmpty, nil))
		}
	}
	if query.Cycle != nil {
		switch {
		case query.Cycle.ID != nil:
			children = append(children, condition(taskfilter.FieldCycle, taskfilter.OpIs, ids([]id.ID{*query.Cycle.ID})))
		case query.Cycle.Relative != "":
			children = append(children, condition(taskfilter.FieldCycle, taskfilter.OpIs, []any{query.Cycle.Relative}))
		default:
			children = append(children, condition(taskfilter.FieldCycle, taskfilter.OpIsEmpty, nil))
		}
	}
	if query.HasDueDate != nil {
		if *query.HasDueDate {
			children = append(children, condition(taskfilter.FieldDueDate, taskfilter.OpIsNotEmpty, nil))
		} else {
			children = append(children, condition(taskfilter.FieldDueDate, taskfilter.OpIsEmpty, nil))
		}
	}
	if query.DueBefore != nil {
		children = append(children, condition(taskfilter.FieldDueDate, taskfilter.OpBefore,
			map[string]any{"instant": json.Number(strconv.FormatInt(int64(*query.DueBefore), 10))}))
	}
	if query.DueAfter != nil {
		children = append(children, condition(taskfilter.FieldDueDate, taskfilter.OpAfter,
			map[string]any{"instant": json.Number(strconv.FormatInt(int64(*query.DueAfter), 10))}))
	}
	groups := []taskfilter.FilterGroup{{Op: taskfilter.GroupAnd, Children: children}}
	showCompleted, subIssues := taskfilter.ShowCompletedAll, taskfilter.SubIssuesFlat
	if view != nil {
		groups = append(groups, view.Filter)
		subIssues = taskfilter.SubIssuesFlat
		if view.Display.SubIssues == taskfilter.SubIssuesHidden {
			subIssues = taskfilter.SubIssuesHidden
		}
		showCompleted = view.Display.ShowCompleted
	}
	filter := &tasks.TaskFilter{Tree: taskfilter.AndGroups(groups), ShowCompleted: showCompleted, Sort: order.Sort,
		Order: order.Order, ParentTaskID: query.ParentTaskID, SubIssues: subIssues, Completed: query.Completed,
		CompletedAfter: query.CompletedAfter}
	p := a.principal
	page, err := a.api.tasks.Tasks(ctx, p.WorkspaceID, p.ActorID, filter, query.Cursor, limit, timestamp.Now())
	if err != nil {
		return empty, taskErr(err)
	}
	items, err := a.views(ctx, page.Items)
	if err != nil {
		return empty, err
	}
	return tasks.Page[TaskView]{Items: items, NextCursor: page.NextCursor}, nil
}

func (a *Authorized) GetTask(ctx context.Context, taskRef string) (TaskView, error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return TaskView{}, err
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return TaskView{}, err
	}
	return a.view(ctx, task)
}

// CreateTask creates a task. With Import, a task that an earlier write with the same external_id made is
// returned instead (Created false), so a restarted import does not repeat it.
func (a *Authorized) CreateTask(ctx context.Context, input NewTask) (Written[TaskView], error) {
	var none Written[TaskView]
	if err := a.need(apitokens.TasksWrite); err != nil {
		return none, err
	}
	if err := validateTaskInput(&input.Title, &input.Description, &input.Priority); err != nil {
		return none, err
	}
	if !a.approved(input.ProjectID) {
		return none, ErrNotAvailable
	}
	if input.Import != nil && !a.importing() {
		return none, ErrMissingScope
	}
	if source := input.Import; source != nil {
		if err := validateImport(source.CreatedAt, source.UpdatedAt, source.ExternalID); err != nil {
			return none, err
		}
		if source.Number != nil && (*source.Number < 1 || *source.Number > 2147483647) {
			return none, invalid("A task number is 1 to 2147483647")
		}
		existing, _, err := a.external(ctx, externalTask, source.ExternalID)
		if err != nil {
			return none, err
		}
		if existing != nil {
			task, err := a.task(ctx, existing.String())
			if err != nil {
				return none, err
			}
			view, err := a.view(ctx, task)
			return Written[TaskView]{Value: view}, err
		}
	}
	p := a.principal
	create := tasks.CreateTask{ProjectID: input.ProjectID, StatusID: input.StatusID, Title: input.Title,
		Description: input.Description, Priority: input.Priority, AssigneeIDs: input.AssigneeIDs,
		LabelIDs: input.LabelIDs, DueStartAt: input.DueStartAt, DueAt: input.DueAt, ParentTaskID: input.ParentTaskID,
		MilestoneID: input.MilestoneID, CycleID: input.CycleID, Estimate: input.Estimate}
	store, now := a.granted(), timestamp.Now()
	var task tasks.TaskRecord
	var err error
	// An import token creates every task as an import: no notifications, no automation.
	if a.importing() {
		source := tasks.ImportedTask{}
		if input.Import != nil {
			source = *input.Import
		}
		task, err = store.ImportTask(ctx, id.New(), p.WorkspaceID, p.ActorID, create, source, a.requestID, now)
	} else {
		var outcome tasks.TaskUpdateOutcome
		outcome, err = store.CreateTask(ctx, p.WorkspaceID, p.ActorID, create, a.requestID, now)
		task = outcome.Task
	}
	if err != nil {
		return none, taskErr(err)
	}
	view, err := a.view(ctx, task)
	return Written[TaskView]{Value: view, Created: true}, err
}

// external is the task or comment that holds externalID, with its task. One whose task is in the trash keeps
// the ID, so the write conflicts.
func (a *Authorized) external(ctx context.Context, query string, externalID *string) (*id.ID, *id.ID, error) {
	if externalID == nil {
		return nil, nil, nil
	}
	var rawID, rawTask string
	var deletedAt sql.NullInt64
	err := a.api.db.Pool().QueryRowContext(ctx, query, a.principal.WorkspaceID, *externalID).
		Scan(&rawID, &rawTask, &deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if deletedAt.Valid {
		return nil, nil, taskErr(tasks.ErrConflict)
	}
	itemID, err := id.Parse(rawID)
	if err != nil {
		return nil, nil, err
	}
	taskID, err := id.Parse(rawTask)
	if err != nil {
		return nil, nil, err
	}
	return &itemID, &taskID, nil
}

func (a *Authorized) UpdateTask(ctx context.Context, taskRef string, expectedVersion uint64, patch TaskPatch) (TaskView, error) {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return TaskView{}, err
	}
	if err := validateTaskInput(patch.Title, patch.Description, patch.Priority); err != nil {
		return TaskView{}, err
	}
	changes := tasks.TaskChanges{ProjectID: patch.ProjectID, Title: patch.Title, Description: patch.Description,
		StatusID: patch.StatusID, Priority: patch.Priority, AssigneeIDs: patch.AssigneeIDs, LabelIDs: patch.LabelIDs,
		DueStartAt: patch.DueStartAt, DueAt: patch.DueAt, ParentTaskID: patch.ParentTaskID,
		MilestoneID: patch.MilestoneID, CycleID: patch.CycleID, Estimate: patch.Estimate,
		DuplicateOfID: patch.DuplicateOfID}
	if patch.Recurrence.Set {
		changes.Recurrence.Set = true
		if patch.Recurrence.Value != nil {
			rule, err := patch.Recurrence.Value.Rule()
			if err != nil {
				return TaskView{}, taskErr(err)
			}
			changes.Recurrence.Value = &rule
		}
	}
	p := a.principal
	taskID, err := a.taskID(ctx, taskRef)
	if err != nil {
		return TaskView{}, err
	}
	if patch.DuplicateOfID.Set && patch.DuplicateOfID.Value != nil {
		if _, err := a.task(ctx, patch.DuplicateOfID.Value.String()); err != nil {
			return TaskView{}, taskErr(tasks.Invalid("duplicate_of_id"))
		}
	}
	outcome, err := a.granted().UpdateTask(ctx, p.WorkspaceID, p.ActorID,
		tasks.TaskUpdate{ID: taskID, ExpectedVersion: expectedVersion, Changes: changes}, a.requestID, timestamp.Now())
	if err != nil {
		return TaskView{}, taskErr(err)
	}
	return a.view(ctx, outcome.Task)
}

// DeleteTask moves the task and its sub-issues to the trash; with permanent, deletes it forever, also from the
// trash.
func (a *Authorized) DeleteTask(ctx context.Context, taskRef string, expectedVersion uint64, permanent bool) error {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return err
	}
	p := a.principal
	taskID, err := a.taskID(ctx, taskRef)
	if err != nil {
		return err
	}
	store, now := a.granted(), timestamp.Now()
	if !permanent {
		return taskErr(store.DeleteTask(ctx, p.WorkspaceID, taskID, p.ActorID, expectedVersion, a.requestID, now))
	}
	err = store.PurgeTask(ctx, p.WorkspaceID, taskID, p.ActorID, &expectedVersion, a.requestID, now)
	if errors.Is(err, tasks.ErrForbidden) {
		return ErrPurgeForbidden
	}
	return taskErr(err)
}

// taskID is the id of a task by UUID or identifier (ENG-12): a value that is neither is invalid, an identifier
// of no task is not found.
func (a *Authorized) taskID(ctx context.Context, taskRef string) (id.ID, error) {
	taskID, err := a.api.tasks.ResolveTaskID(ctx, a.principal.WorkspaceID, taskRef)
	if errors.Is(err, tasks.ErrNotFound) {
		if _, _, ok := tasks.ParseTaskIdentifier(taskRef); !ok {
			return id.ID{}, invalid("Invalid identifier")
		}
	}
	return taskID, taskErr(err)
}

// OptionalTaskID is taskID of an optional reference, such as a parent_task_id field.
func (a *Authorized) OptionalTaskID(ctx context.Context, taskRef *string) (*id.ID, error) {
	if taskRef == nil {
		return nil, nil
	}
	taskID, err := a.taskID(ctx, *taskRef)
	if err != nil {
		return nil, err
	}
	return &taskID, nil
}

// task is a live task in an approved project, by UUID or identifier.
func (a *Authorized) task(ctx context.Context, taskRef string) (tasks.TaskRecord, error) {
	p := a.principal
	taskID, err := a.taskID(ctx, taskRef)
	if err != nil {
		return tasks.TaskRecord{}, err
	}
	task, err := a.api.tasks.GetTask(ctx, p.WorkspaceID, taskID, p.ActorID)
	if err != nil {
		return tasks.TaskRecord{}, taskErr(err)
	}
	if !a.approved(task.ProjectID) {
		return tasks.TaskRecord{}, taskErr(tasks.ErrNotFound)
	}
	return task, nil
}

func (a *Authorized) Comments(ctx context.Context, taskRef string, cursor *string, limit *int) (tasks.Page[tasks.CommentRecord], error) {
	var empty tasks.Page[tasks.CommentRecord]
	if err := a.need(apitokens.TasksRead); err != nil {
		return empty, err
	}
	n, err := pageLimit(cursor, limit)
	if err != nil {
		return empty, err
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return empty, err
	}
	p := a.principal
	page, err := a.api.tasks.Comments(ctx, p.WorkspaceID, task.ID, p.ActorID, cursor, n)
	return page, taskErr(err)
}

// CreateComment comments on a task. With Import, a comment that an earlier write with the same external_id made
// is returned instead (Created false).
func (a *Authorized) CreateComment(ctx context.Context, taskRef string, comment NewComment) (Written[tasks.CommentRecord], error) {
	var none Written[tasks.CommentRecord]
	if err := a.need(apitokens.TasksWrite); err != nil {
		return none, err
	}
	body := comment.Body
	if strings.TrimSpace(body) == "" || utf8.RuneCountInString(body) > 100_000 || len(body) > 100_000 {
		return none, invalid("Invalid comment body")
	}
	if len(comment.MentionedUserIDs) > 0 && (a.importing() || a.principal.ServiceAccount != nil) {
		return none, invalid("mentioned_user_ids needs a personal token without tasks:import: other tokens notify nobody")
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return none, err
	}
	p := a.principal
	source := tasks.ImportedComment{}
	if comment.Import != nil {
		if !a.importing() {
			return none, ErrMissingScope
		}
		source = comment.Import.Source
		if err := validateImport(source.CreatedAt, source.UpdatedAt, source.ExternalID); err != nil {
			return none, err
		}
		if name := comment.Import.AuthorName; name != nil {
			if source.AuthorID != nil {
				return none, invalid("Send author_id or author_name, not both")
			}
			clean, err := validName(strings.NewReplacer("\r", " ", "\n", " ").Replace(*name), 200, "Invalid author_name")
			if err != nil {
				return none, err
			}
			body = "**" + taskimport.EscapeMarkdown(clean) + "**\n\n" + strings.TrimSpace(body)
		}
		existing, existingTask, err := a.external(ctx, externalComment, source.ExternalID)
		if err != nil {
			return none, err
		}
		if existing != nil {
			// The ID names a comment of another task.
			if *existingTask != task.ID {
				return none, taskErr(tasks.ErrConflict)
			}
			value, err := a.api.tasks.Comment(ctx, p.WorkspaceID, task.ID, *existing, p.ActorID)
			return Written[tasks.CommentRecord]{Value: value}, taskErr(err)
		}
	}
	mentioned := comment.MentionedUserIDs
	if mentioned == nil {
		mentioned = []id.ID{}
	}
	value, err := a.granted().ImportComment(ctx, p.WorkspaceID, task.ID, p.ActorID, comment.ParentID,
		tasks.MarkdownContent(body, mentioned), source, a.requestID, timestamp.Now())
	if err != nil {
		return none, taskErr(err)
	}
	return Written[tasks.CommentRecord]{Value: value, Created: true}, nil
}
