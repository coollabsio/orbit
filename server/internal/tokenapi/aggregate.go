package tokenapi

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// What aggregate_tasks groups by and sums.
var (
	AggregateGroups   = []string{"status", "assignee", "label", "project", "cycle", "priority", "milestone", "week"}
	AggregateMeasures = []string{"count", "estimate", "logged_minutes"}
	AggregateWeekOf   = []string{"created", "completed", "due"}
)

const (
	// aggregateScan is the most tasks one aggregate reads; past it the result says truncated.
	aggregateScan = 2000
	// aggregateGroups is the most groups a result keeps (a chart takes at most 200 rows).
	aggregateGroups = 200
	none            = "none"
)

// AggregateQuery is an aggregate_tasks query: list_tasks filters (Cursor, Limit and Sort are ignored), the field
// to group by and what to sum.
type AggregateQuery struct {
	TaskQuery
	GroupBy string
	// count (default), estimate or logged_minutes.
	Measure string
	// For week: the date that places a task, created (default), completed or due.
	WeekOf string
	// true: only completed tasks; false: only open ones.
	Completed *bool
}

// AggregateGroup is one group: its id (or `none`, a priority, a week's Monday), its name and its sum.
type AggregateGroup struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Value int64  `json:"value"`
}

// Aggregate is the groups of the tasks a query matches. Total is the measure over the tasks (a task with two
// assignees or labels counts in both groups, once in Total); Truncated says more tasks or groups were left out.
type Aggregate struct {
	GroupBy   string           `json:"group_by"`
	Measure   string           `json:"measure"`
	Groups    []AggregateGroup `json:"groups"`
	Total     int64            `json:"total"`
	Tasks     int              `json:"tasks"`
	Truncated bool             `json:"truncated"`
}

// AggregateTasks counts or sums the live tasks of approved projects that list_tasks would list, by one field.
func (a *Authorized) AggregateTasks(ctx context.Context, query AggregateQuery) (Aggregate, error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return Aggregate{}, err
	}
	if query.Measure == "" {
		query.Measure = "count"
	}
	if query.WeekOf == "" {
		query.WeekOf = "created"
	}
	switch {
	case !slices.Contains(AggregateGroups, query.GroupBy):
		return Aggregate{}, invalid("group_by must be one of " + strings.Join(AggregateGroups, ", "))
	case !slices.Contains(AggregateMeasures, query.Measure):
		return Aggregate{}, invalid("measure must be one of " + strings.Join(AggregateMeasures, ", "))
	case !slices.Contains(AggregateWeekOf, query.WeekOf):
		return Aggregate{}, invalid("week_of must be one of " + strings.Join(AggregateWeekOf, ", "))
	}
	out := Aggregate{GroupBy: query.GroupBy, Measure: query.Measure, Groups: []AggregateGroup{}}
	sums := map[string]int64{}
	scanned := 0
	page := query.TaskQuery
	page.Sort, page.Limit = nil, new(int)
	*page.Limit = 100
	page.Cursor = nil
	for {
		tasks, err := a.ListTasks(ctx, page)
		if err != nil {
			return Aggregate{}, err
		}
		views := tasks.Items
		scanned += len(views)
		if query.Completed != nil {
			views = slices.DeleteFunc(views, func(v TaskView) bool { return (v.CompletedAt != nil) != *query.Completed })
		}
		logged, err := a.loggedMinutes(ctx, query.Measure, views)
		if err != nil {
			return Aggregate{}, err
		}
		for _, task := range views {
			value := int64(1)
			switch query.Measure {
			case "estimate":
				value = 0
				if task.Estimate != nil {
					value = *task.Estimate
				}
			case "logged_minutes":
				value = logged[task.ID]
			}
			out.Tasks++
			out.Total += value
			for _, key := range groupKeys(task, query) {
				sums[key] += value
			}
		}
		if tasks.NextCursor == nil {
			break
		}
		if scanned >= aggregateScan {
			out.Truncated = true
			break
		}
		page.Cursor = tasks.NextCursor
	}
	labels, err := a.groupLabels(ctx, query.GroupBy, sums)
	if err != nil {
		return Aggregate{}, err
	}
	// Statuses, labels and milestones belong to a project: the same name in several projects is one group, keyed
	// by all its ids, so "Todo" is one bar however many projects have one.
	merge := slices.Contains([]string{"status", "label", "milestone"}, query.GroupBy)
	byLabel := map[string]int{}
	keys := slices.Sorted(maps.Keys(sums))
	for _, key := range keys {
		label := labels[key]
		if label == "" {
			label = "Unknown"
		}
		if at, ok := byLabel[label]; ok && merge && key != none {
			out.Groups[at].Key += "," + key
			out.Groups[at].Value += sums[key]
			continue
		}
		if key != none {
			byLabel[label] = len(out.Groups)
		}
		out.Groups = append(out.Groups, AggregateGroup{Key: key, Label: label, Value: sums[key]})
	}
	slices.SortFunc(out.Groups, func(x, y AggregateGroup) int {
		switch query.GroupBy {
		case "week":
			return cmp.Compare(x.Key, y.Key)
		case "priority":
			return cmp.Compare(slices.Index(Priorities, y.Key), slices.Index(Priorities, x.Key))
		}
		return cmp.Or(cmp.Compare(y.Value, x.Value), cmp.Compare(x.Label, y.Label))
	})
	if len(out.Groups) > aggregateGroups {
		out.Groups, out.Truncated = out.Groups[:aggregateGroups], true
	}
	return out, nil
}

// groupKeys is the groups a task counts in: one, or one per assignee or label; none for a week without the date.
func groupKeys(task TaskView, query AggregateQuery) []string {
	optional := func(v *id.ID) []string {
		if v == nil {
			return []string{none}
		}
		return []string{v.String()}
	}
	each := func(values []id.ID) []string {
		if len(values) == 0 {
			return []string{none}
		}
		out := make([]string, 0, len(values))
		for _, v := range values {
			out = append(out, v.String())
		}
		return out
	}
	switch query.GroupBy {
	case "status":
		return []string{task.StatusID.String()}
	case "assignee":
		return each(task.AssigneeIDs)
	case "label":
		return each(task.LabelIDs)
	case "project":
		return []string{task.ProjectID.String()}
	case "cycle":
		return optional(task.CycleID)
	case "milestone":
		return optional(task.MilestoneID)
	case "priority":
		return []string{task.Priority}
	}
	at := task.CreatedAt
	switch query.WeekOf {
	case "completed":
		if task.CompletedAt == nil {
			return nil
		}
		at = *task.CompletedAt
	case "due":
		if task.DueAt == nil {
			return nil
		}
		at = *task.DueAt
	}
	day := time.UnixMilli(int64(at)).UTC()
	monday := day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
	return []string{monday.Format(time.DateOnly)}
}

// loggedMinutes is the minutes logged on each of the tasks, when the measure needs them.
func (a *Authorized) loggedMinutes(ctx context.Context, measure string, views []TaskView) (map[id.ID]int64, error) {
	out := map[id.ID]int64{}
	if measure != "logged_minutes" || len(views) == 0 {
		return out, nil
	}
	b := db.NewSqlBuilder("SELECT task_id, CAST(SUM(minutes) AS BIGINT) FROM task_time_entries WHERE workspace_id = ").
		PushBind(a.principal.WorkspaceID).Push(" AND task_id IN (")
	in := b.Separated(", ")
	for _, v := range views {
		in.PushBind(v.ID)
	}
	b.Push(") GROUP BY task_id")
	rows, err := a.api.db.Pool().QueryContext(ctx, b.SQL(), b.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			task    id.ID
			minutes int64
		)
		if err := rows.Scan(&task, &minutes); err != nil {
			return nil, err
		}
		out[task] = minutes
	}
	return out, rows.Err()
}

// labelQueries name the groups of each id field, in the caller's workspace.
var labelQueries = map[string]string{
	"status":    "SELECT id, name FROM task_statuses WHERE workspace_id = ",
	"label":     "SELECT id, name FROM labels WHERE workspace_id = ",
	"project":   "SELECT id, name FROM projects WHERE workspace_id = ",
	"milestone": "SELECT id, name FROM task_milestones WHERE workspace_id = ",
	"cycle": "SELECT c.id, COALESCE(c.name, 'Cycle ' || CAST(c.number AS TEXT)), p.project_key FROM task_cycles c " +
		"JOIN projects p ON p.id = c.project_id WHERE c.workspace_id = ",
}

var noneLabels = map[string]string{"assignee": "Unassigned", "label": "No label", "cycle": "No cycle",
	"milestone": "No milestone"}

// groupLabels names each group: the field's name, a person's display name, a priority or the week's Monday.
func (a *Authorized) groupLabels(ctx context.Context, groupBy string, sums map[string]int64) (map[string]string, error) {
	out := map[string]string{}
	var ids []string
	for key := range sums {
		switch {
		case groupBy == "priority" && key == none:
			out[key] = "No priority"
		case groupBy == "priority":
			out[key] = strings.ToUpper(key[:1]) + key[1:]
		case key == none:
			out[key] = noneLabels[groupBy]
		case groupBy == "week":
			out[key] = key
		default:
			ids = append(ids, key)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	var b *db.SqlBuilder
	if groupBy == "assignee" {
		b = db.NewSqlBuilder("SELECT id, display_name FROM users WHERE id IN (")
	} else if groupBy == "cycle" {
		b = db.NewSqlBuilder(labelQueries[groupBy]).PushBind(a.principal.WorkspaceID).Push(" AND c.id IN (")
	} else {
		b = db.NewSqlBuilder(labelQueries[groupBy]).PushBind(a.principal.WorkspaceID).Push(" AND id IN (")
	}
	in := b.Separated(", ")
	for _, key := range ids {
		in.PushBind(key)
	}
	b.Push(")")
	rows, err := a.api.db.Pool().QueryContext(ctx, b.SQL(), b.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// a cycle belongs to its project, and "Cycle 1" of two projects is two cycles: a name that repeats says whose
	projects := map[string]string{}
	for rows.Next() {
		var key, name, project string
		into := []any{&key, &name}
		if groupBy == "cycle" {
			into = append(into, &project)
		}
		if err := rows.Scan(into...); err != nil {
			return nil, err
		}
		out[key], projects[key] = name, project
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if groupBy == "cycle" {
		seen := map[string]int{}
		for key := range projects {
			seen[out[key]]++
		}
		for key, project := range projects {
			if seen[out[key]] > 1 {
				out[key] += " (" + project + ")"
			}
		}
	}
	return out, nil
}
