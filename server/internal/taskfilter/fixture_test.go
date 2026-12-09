package taskfilter

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// world writes the smallest rows the schema accepts, with plain SQL (not through the tasks store), and
// lists tasks the way the task store does: live tasks of live projects in the reader's scope, then the
// compiled filter and show_completed.
type world struct {
	t         *testing.T
	database  *db.Database
	workspace id.ID
	owner     id.ID
	numbers   map[id.ID]int64
}

type project struct {
	id       id.ID
	statuses map[string]id.ID
}

const (
	filterDay  = int64(86_400_000)
	filterHour = int64(3_600_000)
	// filterNow is Thursday 2026-09-24 12:00 UTC.
	filterNow = 20_720*filterDay + 12*filterHour
)

func newWorld(t *testing.T, database *db.Database) *world {
	owner := testdb.User(t, database, "owner@example.com")
	return &world{t: t, database: database, owner: owner,
		workspace: testdb.Workspace(t, database, owner, "Filters"), numbers: map[id.ID]int64{}}
}

func (w *world) exec(query string, args ...any) {
	w.t.Helper()
	if _, err := w.database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		w.t.Fatalf("%s: %v", query, err)
	}
}

func (w *world) member(email, role string) id.ID {
	w.t.Helper()
	user := testdb.User(w.t, w.database, email)
	testdb.Member(w.t, w.database, w.workspace, user, role)
	return user
}

// project inserts a project with the default statuses (Backlog, Todo, In Progress, Done, Cancelled, Duplicate).
func (w *world) project(key string, private bool) project {
	w.t.Helper()
	p := project{id: id.New(), statuses: map[string]id.ID{}}
	flag := int64(0)
	if private {
		flag = 1
	}
	w.exec("INSERT INTO projects (id, workspace_id, name, project_key, color, private, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, '#888888', $5, 0, 0)", p.id, w.workspace, key, key, flag)
	for position, status := range [][2]string{{"Backlog", "unstarted"}, {"Todo", "unstarted"},
		{"In Progress", "started"}, {"Done", "completed"}, {"Cancelled", "cancelled"}, {"Duplicate", "duplicate"}} {
		statusID := id.New()
		p.statuses[status[0]] = statusID
		w.exec("INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, position, "+
			"created_at, updated_at) VALUES ($1, $2, $3, $4, '', '#888888', $5, $6, 0, 0)",
			statusID, w.workspace, p.id, status[0], status[1], int64(position))
	}
	return p
}

type taskSpec struct {
	title, status, priority, description string
	assignees, labels                    []id.ID
	due                                  *int64
	created                              int64
	parent, milestone, cycle             *id.ID
	estimate                             *int64
	id                                   id.ID
}

func ptr[T any](v T) *T { return &v }

// task inserts a live task; a done status sets completed_at to the creation time, as create_task does.
func (w *world) task(p project, spec taskSpec) id.ID {
	w.t.Helper()
	taskID := spec.id
	if taskID.IsZero() {
		taskID = id.New()
	}
	if spec.status == "" {
		spec.status = "Backlog"
	}
	if spec.priority == "" {
		spec.priority = "none"
	}
	var completed *int64
	if spec.status == "Done" || spec.status == "Cancelled" || spec.status == "Duplicate" {
		completed = ptr(spec.created)
	}
	w.numbers[p.id]++
	w.exec("INSERT INTO tasks (id, workspace_id, project_id, status_id, title, description, priority, position, "+
		"creator_id, created_at, updated_at, due_at, completed_at, parent_task_id, number, milestone_id, cycle_id, "+
		"estimate) VALUES ($1, $2, $3, $4, $5, $6, $7, 0, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)",
		taskID, w.workspace, p.id, p.statuses[spec.status], spec.title, spec.description, spec.priority, w.owner,
		spec.created, spec.created, spec.due, completed, spec.parent, w.numbers[p.id], spec.milestone, spec.cycle,
		spec.estimate)
	for _, user := range spec.assignees {
		w.exec("INSERT INTO task_assignees (task_id, membership_id, user_id) "+
			"SELECT $1, id, user_id FROM memberships WHERE workspace_id = $2 AND user_id = $3", taskID, w.workspace, user)
	}
	for _, label := range spec.labels {
		w.exec("INSERT INTO task_labels (task_id, label_id) VALUES ($1, $2)", taskID, label)
	}
	return taskID
}

func (w *world) label(p project, name string) id.ID {
	w.t.Helper()
	labelID := id.New()
	w.exec("INSERT INTO labels (id, workspace_id, project_id, name, color, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, '#ff0000', 0, 0)", labelID, w.workspace, p.id, name)
	return labelID
}

// field inserts a task field; select kinds get one option id per name.
func (w *world) field(kind TaskFieldKind, options ...string) (id.ID, []string) {
	w.t.Helper()
	fieldID := id.New()
	var ids []string
	var list []map[string]string
	for _, name := range options {
		optionID := id.New().String()
		ids = append(ids, optionID)
		list = append(list, map[string]string{"id": optionID, "name": name, "color": "#112233"})
	}
	text, _ := json.Marshal(list)
	if list == nil {
		text = []byte("[]")
	}
	w.exec("INSERT INTO task_fields (id, workspace_id, name, kind, options_json, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, 0, 0)", fieldID, w.workspace, "field "+fieldID.String(), string(kind), string(text))
	return fieldID, ids
}

func (w *world) setValue(task, field id.ID, valueJSON string) {
	w.t.Helper()
	w.exec("INSERT INTO task_field_values (task_id, field_id, value_json, updated_at) VALUES ($1, $2, $3, 0)",
		task, field, valueJSON)
}

// customFields reads the specs of ids like the task store does.
func (w *world) customFields(ids []id.ID) CustomFields {
	w.t.Helper()
	fields := CustomFields{}
	if len(ids) == 0 {
		return fields
	}
	query := db.NewSqlBuilder("SELECT id, kind, options_json FROM task_fields WHERE workspace_id = ")
	query.PushBind(w.workspace).Push(" AND kind <> 'time_tracking' AND id IN (")
	list := query.Separated(", ")
	for _, fieldID := range ids {
		list.PushBind(fieldID)
	}
	query.Push(")")
	rows, err := w.database.Pool().QueryContext(context.Background(), query.SQL(), query.Args()...)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var fieldID id.ID
		var kind, options string
		if err := rows.Scan(&fieldID, &kind, &options); err != nil {
			w.t.Fatal(err)
		}
		var parsed []struct{ ID string }
		if err := json.Unmarshal([]byte(options), &parsed); err != nil {
			w.t.Fatal(err)
		}
		spec := CustomFieldSpec{Kind: TaskFieldKind(kind)}
		for _, option := range parsed {
			spec.OptionIDs = append(spec.OptionIDs, option.ID)
		}
		fields[fieldID] = spec
	}
	return fields
}

// listing is one call of the task list: the reader, its scope, the clock and the show_completed window.
type listing struct {
	actor id.ID
	scope access.Scope
	now   int64
	show  ShowCompleted
	// sortField orders by PushCustomSortKey (NULLS LAST, then the id) instead of the title.
	sortField *id.ID
	desc      bool
}

// titles lists the titles of the tasks that filterJSON matches, by title (or by the custom sort key).
func (w *world) titles(l listing, filterJSON string) []string {
	w.t.Helper()
	group, err := ParseFilter(value(w.t, filterJSON))
	if err != nil {
		w.t.Fatalf("%s: %v", filterJSON, err)
	}
	return w.list(l, group)
}

func (w *world) list(l listing, group FilterGroup) []string {
	w.t.Helper()
	if err := ValidateFilter(group); err != nil {
		w.t.Fatal(err)
	}
	ids := CustomFieldIDs(group)
	if l.sortField != nil {
		ids = append(ids, *l.sortField)
	}
	fields := w.customFields(ids)
	if err := ValidateCustomFields(group, fields); err != nil {
		w.t.Fatal(err)
	}
	backend := w.database.Backend()
	query := db.NewSqlBuilder("SELECT tasks.title")
	if l.sortField != nil {
		var spec *CustomFieldSpec
		if found, ok := fields[*l.sortField]; ok {
			spec = &found
		}
		query.Push(", ")
		PushCustomSortKey(query, *l.sortField, spec, backend)
		query.Push(" AS custom_sort_key")
	}
	query.Push(" FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE tasks.workspace_id = ").
		PushBind(w.workspace).
		Push(" AND tasks.deleted_at IS NULL AND projects.deleted_at IS NULL AND ").Push(l.scope.Project("tasks.project_id"))
	actor := l.actor
	if actor.IsZero() {
		actor = w.owner
	}
	now := timestamp.FromMillis(l.now)
	if l.now == 0 {
		now = timestamp.FromMillis(filterNow)
	}
	PushFilter(query, group, &FilterContext{Scope: l.scope, ActorID: actor, Now: now, Backend: backend, CustomFields: fields})
	show := l.show
	if show == "" {
		show = ShowCompletedAll
	}
	PushShowCompleted(query, show, now)
	direction := " ASC"
	if l.desc {
		direction = " DESC"
	}
	if l.sortField != nil {
		query.Push(" ORDER BY custom_sort_key" + direction + " NULLS LAST, tasks.id" + direction)
	} else {
		query.Push(" ORDER BY tasks.title, tasks.id")
	}
	rows, err := w.database.Pool().QueryContext(context.Background(), query.SQL(), query.Args()...)
	if err != nil {
		w.t.Fatalf("%s: %v", query.SQL(), err)
	}
	defer rows.Close()
	titles := []string{}
	for rows.Next() {
		var title string
		var key any
		dest := []any{&title}
		if l.sortField != nil {
			dest = append(dest, &key)
		}
		if err := rows.Scan(dest...); err != nil {
			w.t.Fatal(err)
		}
		titles = append(titles, title)
	}
	if err := rows.Err(); err != nil {
		w.t.Fatal(err)
	}
	return titles
}

func only(field, operator, valueJSON string) string { return tree(cond(field, operator, valueJSON)) }

func quoted(ids ...any) string {
	parts := make([]string, len(ids))
	for i, item := range ids {
		parts[i] = fmt.Sprintf("%q", fmt.Sprint(item))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func expect(t *testing.T, label string, got []string, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s: got %v, want %v", label, got, want)
	}
}

// sortedIDs are n new ids in ascending order, so ties broken by id have a known order.
func sortedIDs(n int) []id.ID {
	ids := make([]id.ID, n)
	for i := range ids {
		ids[i] = id.New()
	}
	slices.SortFunc(ids, func(a, b id.ID) int { return strings.Compare(a.String(), b.String()) })
	return ids
}
