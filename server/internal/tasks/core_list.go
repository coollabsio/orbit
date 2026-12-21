package tasks

// Owner: CORE-READS. The task list and query with the task filter, its cursor helpers, and their routes.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskfilter"
)

// taskQuery is TaskQuery: the query parameters of GET /tasks.
type taskQuery struct {
	ProjectID    *string `json:"project_id"`
	StatusID     *string `json:"status_id"`
	AssigneeID   *string `json:"assignee_id"`
	Unassigned   bool    `json:"unassigned" default:""`
	LabelID      *string `json:"label_id"`
	Priority     *string `json:"priority"`
	Search       *string `json:"search"`
	View         *string `json:"view"`
	ParentTaskID *string `json:"parent_task_id"`
	Sort         string  `json:"sort" default:""`
	Order        string  `json:"order" default:""`
	Cursor       *string `json:"cursor"`
	Limit        uint64  `json:"limit" default:""`
}

// listSorts are the sort parameter values of GET /tasks.
var listSorts = map[string]TaskSortKind{
	"position": SortPosition, "priority": SortPriority, "title": SortTitle, "created_at": SortCreatedAt,
	"updated_at": SortUpdatedAt, "due_date": SortDueDate, "estimate": SortEstimate,
}

func (h *routes) listTasks(c *httpx.Ctx) error {
	query := taskQuery{Sort: "position", Order: "asc", Limit: 50}
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	// Validate in the historical order so the same bad request keeps the same error.
	var ids [5]*id.ID
	for i, value := range []*string{query.ProjectID, query.StatusID, query.AssigneeID, query.LabelID, query.ParentTaskID} {
		if ids[i], err = optionalID(value); err != nil {
			return err
		}
	}
	projectID, statusID, assigneeID, labelID, parentTaskID := ids[0], ids[1], ids[2], ids[3], ids[4]
	var priorityValue *string
	if query.Priority != nil {
		value, err := priority(*query.Priority)
		if err != nil {
			return err
		}
		priorityValue = &value
	}
	var search *string
	if query.Search != nil {
		value, err := httpx.Bounded(*query.Search, 200, 200, "search")
		if err != nil {
			return err
		}
		search = &value
	}
	groups := []taskfilter.FilterGroup{}
	if query.View != nil && *query.View != "" {
		preset, ok := taskfilter.PresetFilter(*query.View)
		if !ok {
			return httpx.Validation("view")
		}
		groups = append(groups, preset)
	}
	sort, ok := listSorts[query.Sort]
	if !ok {
		return httpx.Validation("sort")
	}
	var order SortOrder
	switch query.Order {
	case "asc":
		order = SortAsc
	case "desc":
		order = SortDesc
	default:
		return httpx.Validation("order")
	}
	// view=mine|my_week always meant the caller; an explicit assignee_id was ignored with them.
	personalView := query.View != nil && (*query.View == "mine" || *query.View == "my_week")
	children := []taskfilter.FilterNode{}
	if projectID != nil {
		children = append(children, legacyCondition(taskfilter.FieldProject, taskfilter.OpIs, []any{projectID.String()}))
	}
	if statusID != nil {
		// A bare id keeps the exact-status meaning (see the taskfilter status condition).
		children = append(children, legacyCondition(taskfilter.FieldStatus, taskfilter.OpIs, []any{statusID.String()}))
	}
	if priorityValue != nil {
		children = append(children, legacyCondition(taskfilter.FieldPriority, taskfilter.OpIs, []any{*priorityValue}))
	}
	if assigneeID != nil && !personalView {
		children = append(children, legacyCondition(taskfilter.FieldAssignee, taskfilter.OpIs, []any{assigneeID.String()}))
	}
	if query.Unassigned {
		children = append(children, legacyCondition(taskfilter.FieldAssignee, taskfilter.OpIsEmpty, nil))
	}
	if labelID != nil {
		children = append(children, legacyCondition(taskfilter.FieldLabel, taskfilter.OpIncludesAny, []any{labelID.String()}))
	}
	// An empty search matched everything, so it adds no condition.
	if search != nil && *search != "" {
		children = append(children, legacyCondition(taskfilter.FieldText, taskfilter.OpContains, *search))
	}
	groups = append(groups, taskfilter.FilterGroup{Op: taskfilter.GroupAnd, Children: children})
	filter := TaskFilter{
		Tree:          taskfilter.AndGroups(groups),
		ShowCompleted: taskfilter.ShowCompletedAll,
		Sort:          TaskSort{Kind: sort},
		Order:         order,
		ParentTaskID:  parentTaskID,
		SubIssues:     taskfilter.SubIssuesNested,
	}
	page, err := h.store.Tasks(c.Context(), workspaceID, actorID, &filter, query.Cursor, clampQueryLimit(query.Limit),
		timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(page)
}

func legacyCondition(field taskfilter.FilterField, operator taskfilter.FilterOperator, value any) taskfilter.FilterNode {
	return taskfilter.Condition{Field: field, Operator: operator, Value: value}
}

// clampQueryLimit is a usize limit as Store methods take it (they clamp it to 1..100).
func clampQueryLimit(limit uint64) int { return pageQuery{Limit: limit}.limit() }

// taskQueryBody is TaskQueryBody. Filter holds a *json.RawMessage before decoding (see queryTasks); the enums are
// strings checked after decoding, as an unknown value is rejected.
type taskQueryBody struct {
	// The complete filter tree, including any preset and project scope (a JSON value: null is allowed).
	Filter         any     `json:"filter"`
	OrderBy        string  `json:"order_by"`
	OrderDirection string  `json:"order_direction"`
	OrderFieldID   *string `json:"order_field_id"`
	ShowCompleted  string  `json:"show_completed"`
	Cursor         *string `json:"cursor"`
	Limit          *uint64 `json:"limit"`
	ParentTaskID   *string `json:"parent_task_id"`
	SubIssues      string  `json:"sub_issues" default:""`
}

func (h *routes) queryTasks(c *httpx.Ctx) error {
	// A non-null filter decodes into the RawMessage the interface holds; null leaves the interface nil.
	body := taskQueryBody{Filter: &json.RawMessage{}, SubIssues: string(taskfilter.SubIssuesNested)}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	orderBy, okOrder := taskfilter.ParseOrderBy(body.OrderBy)
	direction, okDirection := taskfilter.ParseOrderDirection(body.OrderDirection)
	showCompleted, okShow := taskfilter.ParseShowCompleted(body.ShowCompleted)
	subIssues, okSub := taskfilter.ParseSubIssuesDisplay(body.SubIssues)
	if !okOrder || !okDirection || !okShow || !okSub {
		return invalidBody()
	}
	var filterValue any
	if raw, ok := body.Filter.(*json.RawMessage); ok {
		value, err := taskfilter.DecodeValue(*raw)
		if err != nil {
			return invalidBody()
		}
		filterValue = value
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	tree, err := taskfilter.ParseFilter(filterValue)
	if err != nil {
		return Problem(fromFilterError(err))
	}
	orderFieldID, err := optionalID(body.OrderFieldID)
	if err != nil {
		return err
	}
	sort, order, ok := TaskOrderByField(orderBy, direction, orderFieldID)
	if !ok {
		return httpx.Validation("order_field_id")
	}
	parentTaskID, err := optionalID(body.ParentTaskID)
	if err != nil {
		return err
	}
	filter := TaskFilter{Tree: tree, ShowCompleted: showCompleted, Sort: sort, Order: order,
		ParentTaskID: parentTaskID, SubIssues: subIssues}
	limit := uint64(50)
	if body.Limit != nil {
		limit = *body.Limit
	}
	page, err := h.store.Tasks(c.Context(), workspaceID, actorID, &filter, body.Cursor, clampQueryLimit(limit),
		timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(page)
}

// TaskOrderByField maps display ordering onto the list sort (task_order_by_field). Manual order has no
// direction; priority ascending means urgent first, like GET /tasks?sort=priority&order=asc. ok is false when
// orderBy is custom_field without a field.
func TaskOrderByField(orderBy taskfilter.OrderBy, direction taskfilter.OrderDirection, fieldID *id.ID) (
	sort TaskSort, order SortOrder, ok bool) {
	switch orderBy {
	case taskfilter.OrderByManual:
		sort.Kind = SortPosition
	case taskfilter.OrderByPriority:
		sort.Kind = SortPriority
	case taskfilter.OrderByCreated:
		sort.Kind = SortCreatedAt
	case taskfilter.OrderByUpdated:
		sort.Kind = SortUpdatedAt
	case taskfilter.OrderByTitle:
		sort.Kind = SortTitle
	case taskfilter.OrderByDueDate:
		sort.Kind = SortDueDate
	case taskfilter.OrderByEstimate:
		sort.Kind = SortEstimate
	case taskfilter.OrderByCustomField:
		if fieldID == nil {
			return TaskSort{}, "", false
		}
		sort = TaskSort{Kind: SortCustomField, FieldID: *fieldID}
	default:
		return TaskSort{}, "", false
	}
	order = SortAsc
	if orderBy != taskfilter.OrderByManual && direction == taskfilter.OrderDesc {
		order = SortDesc
	}
	return sort, order, true
}

// fromFilterError is From<FilterError> for TaskError: a *taskfilter.FilterError becomes InvalidFilter.
func fromFilterError(err error) error {
	var invalid *taskfilter.FilterError
	if errors.As(err, &invalid) {
		return InvalidFilter(invalid.Path, invalid.Message)
	}
	return err
}

// listedTask is a task of a page with its custom sort key: custom is false for the other sorts; key nil is a
// task without a value.
type listedTask struct {
	task   TaskRecord
	custom bool
	key    *string
}

// Tasks lists live tasks that match filter (tasks). now resolves relative dates and the show_completed window;
// handlers pass timestamp.Now().
func (s *Store) Tasks(ctx context.Context, workspaceID, actorID id.ID, filter *TaskFilter, cursor *string, limit int,
	now timestamp.Millis) (Page[TaskRecord], error) {
	pool := s.db.Pool()
	actor, err := access.Require(ctx, pool, workspaceID, actorID)
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	scope := access.ScopeOf(actor)
	if err := taskfilter.ValidateFilter(filter.Tree); err != nil {
		return Page[TaskRecord]{}, fromFilterError(err)
	}
	custom := filter.Sort.Kind == SortCustomField
	fieldIDs := taskfilter.CustomFieldIDs(filter.Tree)
	if custom && !slices.Contains(fieldIDs, filter.Sort.FieldID) {
		fieldIDs = append(fieldIDs, filter.Sort.FieldID)
	}
	customFields, err := customFieldSpecs(ctx, pool, workspaceID, fieldIDs)
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	if err := taskfilter.ValidateCustomFields(filter.Tree, customFields); err != nil {
		return Page[TaskRecord]{}, fromFilterError(err)
	}
	backend := s.db.Backend()
	fingerprint := taskFingerprint(workspaceID, filter)
	// A custom field sorts by (has value, value, id); every other sort by (value, id).
	var keyType taskfilter.SortKeyType
	var pushKey func(query *db.SqlBuilder)
	if custom {
		var spec *taskfilter.CustomFieldSpec
		if found, ok := customFields[filter.Sort.FieldID]; ok {
			spec = &found
		}
		keyType = taskfilter.CustomSortKeyType(spec)
		pushKey = func(query *db.SqlBuilder) {
			taskfilter.PushCustomSortKey(query, filter.Sort.FieldID, spec, backend)
		}
	}
	query := db.NewSqlBuilder("SELECT " + taskColumns(backend, false, scope))
	if custom {
		query.Push(", ")
		pushKey(query)
		query.Push(" AS custom_sort_key")
	}
	query.Push(" FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE tasks.workspace_id = ").
		PushBind(workspaceID.String()).
		Push(" AND tasks.deleted_at IS NULL AND projects.deleted_at IS NULL AND ").Push(scope.Project("tasks.project_id"))
	taskfilter.PushFilter(query, filter.Tree, &taskfilter.FilterContext{Scope: scope, ActorID: actorID, Now: now,
		Backend: backend, CustomFields: customFields})
	taskfilter.PushShowCompleted(query, filter.ShowCompleted, now)
	if filter.Completed != nil {
		if *filter.Completed {
			query.Push(" AND tasks.completed_at IS NOT NULL")
		} else {
			query.Push(" AND tasks.completed_at IS NULL")
		}
	}
	if filter.CompletedAfter != nil {
		query.Push(" AND tasks.completed_at >= ").PushBind(filter.CompletedAfter.Int64())
	}
	if filter.ParentTaskID != nil {
		query.Push(" AND tasks.parent_task_id = ").PushBind(filter.ParentTaskID.String())
	}
	if filter.SubIssues == taskfilter.SubIssuesHidden {
		// A sub-issue whose parent is hidden shows no parent, so it lists as top-level.
		query.Push(" AND NOT ").Push(taskfilter.HasVisibleParentSQL(scope, "tasks.parent_task_id"))
	}
	operator, direction := ">", " ASC"
	if filter.Order != SortAsc {
		operator, direction = "<", " DESC"
	}
	if custom {
		after, err := customCursor(cursor, fingerprint)
		if err != nil {
			return Page[TaskRecord]{}, err
		}
		switch {
		case after == nil:
		case after.value != nil:
			// After a task with a value: a later value, the same value and a later id, or no value (those come
			// last).
			query.Push(" AND ((")
			pushKey(query)
			query.Push(" IS NOT NULL AND (")
			pushKey(query)
			query.Push(" " + operator + " ")
			if err := pushSortKeyValue(query, keyType, *after.value); err != nil {
				return Page[TaskRecord]{}, err
			}
			query.Push(" OR (")
			pushKey(query)
			query.Push(" = ")
			if err := pushSortKeyValue(query, keyType, *after.value); err != nil {
				return Page[TaskRecord]{}, err
			}
			query.Push(" AND tasks.id " + operator + " ").PushBind(after.id.String()).Push("))) OR ")
			pushKey(query)
			query.Push(" IS NULL)")
		default:
			query.Push(" AND ")
			pushKey(query)
			query.Push(" IS NULL AND tasks.id " + operator + " ").PushBind(after.id.String())
		}
		query.Push(" ORDER BY custom_sort_key" + direction + " NULLS LAST, tasks.id" + direction)
	} else {
		column := taskSortColumn(filter.Sort.Kind, filter.Order)
		value, lastID, ok, err := cursorPair(cursor, fingerprint)
		if err != nil {
			return Page[TaskRecord]{}, err
		}
		if ok {
			query.Push(" AND (" + column + " " + operator + " ")
			if err := pushCursorValue(query, filter.Sort.Kind, value); err != nil {
				return Page[TaskRecord]{}, err
			}
			query.Push(" OR (" + column + " = ")
			if err := pushCursorValue(query, filter.Sort.Kind, value); err != nil {
				return Page[TaskRecord]{}, err
			}
			query.Push(" AND tasks.id " + operator + " ").PushBind(lastID.String()).Push("))")
		}
		query.Push(" ORDER BY " + column + direction + ", tasks.id" + direction)
	}
	limit = clampLimit(limit)
	query.Push(" LIMIT ").PushBind(int64(limit + 1))
	rows, err := pool.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	var keys []*sortKeyCell
	var extra func() []any
	if custom {
		extra = func() []any {
			cell := &sortKeyCell{}
			keys = append(keys, cell)
			return []any{cell.dest(keyType)}
		}
	}
	tasks, err := scanTaskRows(rows, extra)
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	if err := finishTasks(ctx, pool, tasks, false); err != nil {
		return Page[TaskRecord]{}, err
	}
	listed := make([]listedTask, len(tasks))
	for i, task := range tasks {
		listed[i] = listedTask{task: task, custom: custom}
		if custom {
			listed[i].key = keys[i].text(keyType)
		}
	}
	page, err := finishPage(listed, limit, fingerprint, func(item listedTask) []string {
		switch {
		case !item.custom:
			return taskCursorKey(item.task, filter)
		case item.key != nil:
			return []string{"1", *item.key, item.task.ID.String()}
		default:
			return []string{"0", "", item.task.ID.String()}
		}
	})
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	items := make([]TaskRecord, len(page.Items))
	for i, item := range page.Items {
		items[i] = item.task
	}
	return Page[TaskRecord]{Items: items, NextCursor: page.NextCursor}, nil
}

// customFieldSpecs is the kind and option ids of the workspace's task fields among
// fieldIDs (time tracking fields are left out; a missing id is a deleted field).
func customFieldSpecs(ctx context.Context, q db.Querier, workspaceID id.ID, fieldIDs []id.ID) (
	taskfilter.CustomFields, error) {
	specs := taskfilter.CustomFields{}
	if len(fieldIDs) == 0 {
		return specs, nil
	}
	query := db.NewSqlBuilder("SELECT id, kind, options_json FROM task_fields WHERE workspace_id = ")
	query.PushBind(workspaceID.String()).Push(" AND kind <> 'time_tracking' AND id IN (")
	ids := query.Separated(", ")
	for _, fieldID := range fieldIDs {
		ids.PushBind(fieldID.String())
	}
	query.Push(")")
	rows, err := q.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var rawID, kind, options string
		if err := rows.Scan(&rawID, &kind, &options); err != nil {
			return nil, err
		}
		fieldID, err := parseStoredID(rawID)
		if err != nil {
			return nil, err
		}
		parsedKind, err := parseFieldKind(kind)
		if err != nil {
			return nil, err
		}
		parsed, err := parseOptions(options)
		if err != nil {
			return nil, err
		}
		optionIDs := make([]string, len(parsed))
		for i, option := range parsed {
			optionIDs[i] = option.ID
		}
		specs[fieldID] = taskfilter.CustomFieldSpec{Kind: taskfilter.TaskFieldKind(parsedKind), OptionIDs: optionIDs}
	}
	return specs, rows.Err()
}

// sortKeyCell is the scan destination of custom_sort_key (custom_sort_key_text): the row's key as the database
// computed it, so the cursor compares exactly.
type sortKeyCell struct {
	real    sql.NullFloat64
	integer sql.NullInt64
	str     sql.NullString
}

func (c *sortKeyCell) dest(keyType taskfilter.SortKeyType) any {
	switch keyType {
	case taskfilter.SortKeyReal:
		return &c.real
	case taskfilter.SortKeyInteger:
		return &c.integer
	}
	return &c.str
}

// text is the key as the cursor stores it: a float64 or int64 as decimal text (never an exponent).
func (c *sortKeyCell) text(keyType taskfilter.SortKeyType) *string {
	var value string
	switch keyType {
	case taskfilter.SortKeyReal:
		if !c.real.Valid {
			return nil
		}
		value = strconv.FormatFloat(c.real.Float64, 'f', -1, 64)
	case taskfilter.SortKeyInteger:
		if !c.integer.Valid {
			return nil
		}
		value = strconv.FormatInt(c.integer.Int64, 10)
	default:
		if !c.str.Valid {
			return nil
		}
		value = c.str.String
	}
	return &value
}

// customAfter is a custom-field sort cursor: the sort key (nil: the task had no value) and the task id.
type customAfter struct {
	value *string
	id    id.ID
}

// customCursor is custom_cursor: nil without a cursor.
func customCursor(value *string, fingerprint string) (*customAfter, error) {
	key, err := validatedCursor(value, fingerprint)
	if err != nil || key == nil {
		return nil, err
	}
	if len(key) != 3 {
		return nil, ErrInvalidCursor
	}
	lastID, err := id.Parse(key[2])
	if err != nil {
		return nil, ErrInvalidCursor
	}
	switch key[0] {
	case "1":
		return &customAfter{value: &key[1], id: lastID}, nil
	case "0":
		return &customAfter{id: lastID}, nil
	}
	return nil, ErrInvalidCursor
}

// pushSortKeyValue binds a custom sort key of the cursor as its SQL type (push_sort_key_value).
func pushSortKeyValue(query *db.SqlBuilder, keyType taskfilter.SortKeyType, value string) error {
	switch keyType {
	case taskfilter.SortKeyReal:
		number, ok := parseRustF64(value)
		if !ok {
			return ErrInvalidCursor
		}
		query.PushBind(number)
	case taskfilter.SortKeyInteger:
		number, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return ErrInvalidCursor
		}
		query.PushBind(number)
	default:
		query.PushBind(value)
	}
	return nil
}

// parseRustF64 parses a float64 and accepts finite numbers only. Go's ParseFloat also reads hexadecimal floats and
// underscores, which the cursor format rejects.
func parseRustF64(value string) (float64, bool) {
	if strings.ContainsAny(value, "xX_") {
		return 0, false
	}
	number, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsInf(number, 0) || math.IsNaN(number) {
		return 0, false
	}
	return number, true
}

// The names the cursor fingerprint uses for the filter's enums; cursors from Orbit 0.5.1 keep working.
var (
	showCompletedDebug = map[taskfilter.ShowCompleted]string{taskfilter.ShowCompletedAll: "All",
		taskfilter.ShowCompletedPastWeek: "PastWeek", taskfilter.ShowCompletedPastMonth: "PastMonth",
		taskfilter.ShowCompletedNone: "None"}
	subIssuesDebug = map[taskfilter.SubIssuesDisplay]string{"": "Nested", taskfilter.SubIssuesNested: "Nested",
		taskfilter.SubIssuesFlat: "Flat", taskfilter.SubIssuesHidden: "Hidden"}
	sortDebug = map[TaskSortKind]string{SortPosition: "Position", SortPriority: "Priority", SortTitle: "Title",
		SortCreatedAt: "CreatedAt", SortUpdatedAt: "UpdatedAt", SortDueDate: "DueDate", SortEstimate: "Estimate"}
)

// taskFingerprint names the query a cursor belongs to (task_fingerprint). The tree is hashed: a 50-condition
// filter would not fit the 8 KiB cursor limit.
func taskFingerprint(workspaceID id.ID, filter *TaskFilter) string {
	tree, err := jsonx.Marshal(filter.Tree)
	if err != nil {
		tree = nil
	}
	sort := sortDebug[filter.Sort.Kind]
	if filter.Sort.Kind == SortCustomField {
		sort = "CustomField(" + filter.Sort.FieldID.String() + ")"
	}
	order := "Asc"
	if filter.Order != SortAsc {
		order = "Desc"
	}
	parent := "None"
	if filter.ParentTaskID != nil {
		parent = `Some("` + filter.ParentTaskID.String() + `")`
	}
	fingerprint := fmt.Sprintf("tasks:w=%s:f=%x:c=%s:sort=%s:order=%s:p=%s:s=%s", workspaceID, sha256.Sum256(tree),
		showCompletedDebug[filter.ShowCompleted], sort, order, parent, subIssuesDebug[filter.SubIssues])
	// a cursor of one completion filter does not continue another
	if filter.Completed != nil {
		fingerprint += fmt.Sprintf(":done=%t", *filter.Completed)
	}
	if filter.CompletedAfter != nil {
		fingerprint += fmt.Sprintf(":since=%d", filter.CompletedAfter.Int64())
	}
	return fingerprint
}

// nullsLastSentinel is the COALESCE value that keeps tasks without a due date or estimate last in either
// direction (nulls_last_sentinel).
func nullsLastSentinel(order SortOrder) int64 {
	if order == SortAsc {
		return 1<<63 - 1
	}
	return -(1<<63 - 1)
}

// taskCursorKey is task_cursor_key: the sort value and id of the last task of a page.
func taskCursorKey(task TaskRecord, filter *TaskFilter) []string {
	var primary string
	switch filter.Sort.Kind {
	case SortPosition:
		primary = strconv.FormatInt(task.Position, 10)
	case SortPriority:
		primary = strconv.FormatInt(priorityRank(task.Priority), 10)
	case SortTitle:
		primary = task.Title
	case SortCreatedAt:
		primary = strconv.FormatInt(task.CreatedAt.Int64(), 10)
	case SortUpdatedAt:
		primary = strconv.FormatInt(task.UpdatedAt.Int64(), 10)
	case SortDueDate:
		due := nullsLastSentinel(filter.Order)
		if task.DueAt != nil {
			due = task.DueAt.Int64()
		}
		primary = strconv.FormatInt(due, 10)
	case SortEstimate:
		estimate := nullsLastSentinel(filter.Order)
		if task.Estimate != nil {
			estimate = *task.Estimate
		}
		primary = strconv.FormatInt(estimate, 10)
	}
	// SortCustomField: Tasks keys these pages by the database's sort key instead.
	return []string{primary, task.ID.String()}
}

// taskSortColumn is task_sort_column.
func taskSortColumn(sort TaskSortKind, order SortOrder) string {
	switch sort {
	case SortPriority:
		return "CASE tasks.priority WHEN 'urgent' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 WHEN 'low' THEN 3 ELSE 4 END"
	case SortTitle:
		// Case-insensitive, so "apple" sorts next to "Apple" and not after "Zebra". pushCursorValue lowers the
		// cursor title to match.
		return "lower(tasks.title)"
	case SortCreatedAt:
		return "tasks.created_at"
	case SortUpdatedAt:
		return "tasks.updated_at"
	// The literals are nullsLastSentinel's values.
	case SortDueDate:
		if order == SortAsc {
			return "COALESCE(tasks.due_at, 9223372036854775807)"
		}
		return "COALESCE(tasks.due_at, -9223372036854775807)"
	case SortEstimate:
		if order == SortAsc {
			return "COALESCE(tasks.estimate, 9223372036854775807)"
		}
		return "COALESCE(tasks.estimate, -9223372036854775807)"
	}
	// SortPosition; SortCustomField sorts by taskfilter.PushCustomSortKey in Tasks.
	return "tasks.position"
}

// pushCursorValue binds the cursor's sort value (push_cursor_value).
func pushCursorValue(query *db.SqlBuilder, sort TaskSortKind, value string) error {
	if sort == SortTitle {
		query.Push("lower(").PushBind(value).Push(")")
		return nil
	}
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return ErrInvalidCursor
	}
	query.PushBind(number)
	return nil
}

func priorityRank(priority string) int64 {
	switch priority {
	case "urgent":
		return 0
	case "high":
		return 1
	case "medium":
		return 2
	case "low":
		return 3
	}
	return 4
}
