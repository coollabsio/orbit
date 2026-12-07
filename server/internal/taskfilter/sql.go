package taskfilter

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// FilterContext is the request context for compiling a filter: `me` is ActorID, and relative dates and the
// show_completed window resolve against Now (UTC).
type FilterContext struct {
	// Scope is the projects the reader sees: parents and sub-issues outside it do not count.
	Scope   access.Scope
	ActorID id.ID
	Now     timestamp.Millis
	// Backend: text fields are JSON in task_field_values.value_json, and reading the text differs.
	Backend db.Backend
	// CustomFields are the fields that custom_field conditions name (CustomFieldIDs).
	CustomFields CustomFields
}

// activeAssignee is an assignee that is still an active (member, not suspended) user, as in `unassigned`.
const activeAssignee = "SELECT 1 FROM task_assignees " +
	"JOIN memberships ON memberships.id = task_assignees.membership_id " +
	"JOIN users ON users.id = task_assignees.user_id " +
	"WHERE task_assignees.task_id = tasks.id AND memberships.workspace_id = tasks.workspace_id " +
	"AND memberships.user_id = task_assignees.user_id AND users.suspended_at IS NULL"

const (
	taskLabel  = "SELECT 1 FROM task_labels WHERE task_labels.task_id = tasks.id"
	taskStatus = "SELECT 1 FROM task_statuses WHERE task_statuses.id = tasks.status_id"
	doneStatus = "EXISTS (SELECT 1 FROM task_statuses " +
		"WHERE task_statuses.id = tasks.status_id " +
		"AND task_statuses.category IN ('completed', 'cancelled', 'duplicate'))"
)

// liveChildSQL is a live direct child of the outer task that the reader sees, counted like
// TaskRecord.sub_issue_count.
func liveChildSQL(scope access.Scope) string {
	return "SELECT 1 FROM tasks AS child " +
		"JOIN projects AS child_project ON child_project.id = child.project_id " +
		"WHERE child.parent_task_id = tasks.id AND child.deleted_at IS NULL " +
		"AND child_project.deleted_at IS NULL AND " + scope.Project("child.project_id")
}

// PushFilter appends ` AND (<compiled tree>)` to query. Every value is bound. The tree must already be
// validated; an unexpected node fails closed (`0 = 1`).
func PushFilter(query *db.SqlBuilder, group FilterGroup, ctx *FilterContext) {
	query.Push(" AND (")
	pushGroup(query, group, ctx)
	query.Push(")")
}

// PushShowCompleted appends the show_completed restriction; all adds nothing.
func PushShowCompleted(query *db.SqlBuilder, show ShowCompleted, now timestamp.Millis) {
	var window int64
	switch show {
	case ShowCompletedNone:
		query.Push(" AND NOT ").Push(doneStatus)
		return
	case ShowCompletedPastWeek:
		window = 7 * dayMS
	case ShowCompletedPastMonth:
		window = 30 * dayMS
	default:
		return
	}
	query.Push(" AND (NOT ").Push(doneStatus).Push(" OR tasks.completed_at >= ").PushBind(now.Int64() - window).Push(")")
}

func pushGroup(query *db.SqlBuilder, group FilterGroup, ctx *FilterContext) {
	if len(group.Children) == 0 {
		query.Push("1 = 1")
		return
	}
	joiner := " AND "
	if group.Op == GroupOr {
		joiner = " OR "
	}
	for index, child := range group.Children {
		if index > 0 {
			query.Push(joiner)
		}
		query.Push("(")
		switch node := child.(type) {
		case FilterGroup:
			pushGroup(query, node, ctx)
		case Condition:
			pushCondition(query, node, ctx)
		default:
			query.Push("0 = 1")
		}
		query.Push(")")
	}
}

func pushCondition(query *db.SqlBuilder, c Condition, ctx *FilterContext) {
	negated := c.Operator == OpIsNot || c.Operator == OpExcludes
	is := c.Operator == OpIs || c.Operator == OpIsNot
	value := c.Value
	switch {
	case c.Field == FieldStatus && is:
		pushStatus(query, value, negated)
	case c.Field == FieldStatusCategory && is:
		pushExists(query, negated, taskStatus, " AND task_statuses.category IN ", values(value, ctx, false))
	case c.Field == FieldAssignee && is:
		pushExists(query, negated, activeAssignee, " AND task_assignees.user_id IN ", values(value, ctx, true))
	case c.Field == FieldAssignee && c.Operator == OpIsEmpty:
		query.Push("NOT EXISTS (").Push(activeAssignee).Push(")")
	case c.Field == FieldAssignee && c.Operator == OpIsNotEmpty:
		query.Push("EXISTS (").Push(activeAssignee).Push(")")
	case c.Field == FieldCreator && is:
		pushColumnIn(query, "tasks.creator_id", negated, values(value, ctx, true))
	case c.Field == FieldLabel && (c.Operator == OpIncludesAny || c.Operator == OpExcludes):
		pushLabels(query, values(value, ctx, false), false, negated)
	case c.Field == FieldLabel && c.Operator == OpIncludesAll:
		pushLabels(query, values(value, ctx, false), true, false)
	case c.Field == FieldLabel && c.Operator == OpIsEmpty:
		query.Push("NOT EXISTS (").Push(taskLabel).Push(")")
	case c.Field == FieldLabel && c.Operator == OpIsNotEmpty:
		query.Push("EXISTS (").Push(taskLabel).Push(")")
	case c.Field == FieldPriority && is:
		pushColumnIn(query, "tasks.priority", negated, values(value, ctx, false))
	case c.Field == FieldProject && is:
		pushColumnIn(query, "tasks.project_id", negated, values(value, ctx, false))
	case c.Field == FieldDueDate && c.Operator == OpIsEmpty:
		query.Push("tasks.due_at IS NULL")
	case c.Field == FieldDueDate && c.Operator == OpIsNotEmpty:
		query.Push("tasks.due_at IS NOT NULL")
	case c.Field == FieldDueDate && (c.Operator == OpBefore || c.Operator == OpAfter || c.Operator == OpBetween):
		pushDate(query, "tasks.due_at", c, ctx.Now)
	case c.Field == FieldCreatedAt && (c.Operator == OpBefore || c.Operator == OpAfter):
		pushDate(query, "tasks.created_at", c, ctx.Now)
	case c.Field == FieldUpdatedAt && (c.Operator == OpBefore || c.Operator == OpAfter):
		pushDate(query, "tasks.updated_at", c, ctx.Now)
	case c.Field == FieldText && c.Operator == OpContains:
		pushText(query, value)
	case c.Field == FieldParent && is:
		pushParent(query, ctx.Scope, values(value, ctx, false), negated)
	case c.Field == FieldSubIssues && c.Operator == OpIs:
		pushSubIssues(query, ctx.Scope, values(value, ctx, false))
	case c.Field == FieldMilestone && is:
		pushColumnIn(query, "tasks.milestone_id", negated, values(value, ctx, false))
	case c.Field == FieldMilestone && c.Operator == OpIsEmpty:
		query.Push("tasks.milestone_id IS NULL")
	case c.Field == FieldMilestone && c.Operator == OpIsNotEmpty:
		query.Push("tasks.milestone_id IS NOT NULL")
	case c.Field == FieldCycle && is:
		pushCycle(query, values(value, ctx, false), negated, ctx.Now)
	case c.Field == FieldCycle && c.Operator == OpIsEmpty:
		query.Push("tasks.cycle_id IS NULL")
	case c.Field == FieldCycle && c.Operator == OpIsNotEmpty:
		query.Push("tasks.cycle_id IS NOT NULL")
	case c.Field == FieldEstimate && c.Operator == OpIsEmpty:
		query.Push("tasks.estimate IS NULL")
	case c.Field == FieldEstimate && c.Operator == OpIsNotEmpty:
		query.Push("tasks.estimate IS NOT NULL")
	case c.Field == FieldCustomField:
		pushCustom(query, c, ctx)
	default:
		query.Push("0 = 1")
	}
}

// values are the condition's string values, sorted and deduplicated (a BTreeSet); `me` becomes the caller
// when resolveMe.
func values(value any, ctx *FilterContext, resolveMe bool) []string {
	items, _ := asArray(value)
	seen := map[string]bool{}
	out := []string{}
	for _, item := range items {
		text, ok := asStr(item)
		if !ok {
			continue
		}
		if resolveMe && text == "me" {
			text = ctx.ActorID.String()
		}
		if !seen[text] {
			seen[text] = true
			out = append(out, text)
		}
	}
	sort.Strings(out)
	return out
}

// pushList pushes `($1, $2, …)`.
func pushList(query *db.SqlBuilder, values []string) {
	list := query.Separated(", ")
	list.PushUnseparated("(")
	for _, value := range values {
		list.PushBind(value)
	}
	list.PushUnseparated(")")
}

func matchNone(query *db.SqlBuilder, negated bool) {
	if negated {
		query.Push("1 = 1")
	} else {
		query.Push("0 = 1")
	}
}

func pushExists(query *db.SqlBuilder, negated bool, subquery, columnIn string, values []string) {
	if len(values) == 0 {
		matchNone(query, negated)
		return
	}
	if negated {
		query.Push("NOT EXISTS (")
	} else {
		query.Push("EXISTS (")
	}
	query.Push(subquery).Push(columnIn)
	pushList(query, values)
	query.Push(")")
}

func pushColumnIn(query *db.SqlBuilder, column string, negated bool, values []string) {
	if len(values) == 0 {
		matchNone(query, negated)
		return
	}
	if negated {
		query.Push("(").Push(column).Push(" IS NULL OR ").Push(column).Push(" NOT IN ")
		pushList(query, values)
		query.Push(")")
		return
	}
	query.Push(column).Push(" IN ")
	pushList(query, values)
}

// pushParent: `parent is [ids…, "none"]`, matched against the visible parent (the `parent` field): a task whose
// parent is hidden has parent `none`. The positive expression is never NULL (the EXISTS is false for a NULL
// parent), so `is_not [id]` keeps top-level tasks.
func pushParent(query *db.SqlBuilder, scope access.Scope, values []string, negated bool) {
	none := false
	ids := []string{}
	for _, value := range values {
		if value == "none" {
			none = true
		} else {
			ids = append(ids, value)
		}
	}
	if !none && len(ids) == 0 {
		matchNone(query, negated)
		return
	}
	visibleParent := HasVisibleParentSQL(scope, "tasks.parent_task_id")
	if negated {
		query.Push("NOT (")
	} else {
		query.Push("(")
	}
	if none {
		query.Push("NOT ").Push(visibleParent)
		if len(ids) > 0 {
			query.Push(" OR ")
		}
	}
	if len(ids) > 0 {
		query.Push("(").Push(visibleParent).Push(" AND tasks.parent_task_id IN ")
		pushList(query, ids)
		query.Push(")")
	}
	query.Push(")")
}

// pushCycle: `cycle is [ids…, current, next, previous]`. Relative values name a cycle of the task's own project
// at now; cycles cover [starts_at, ends_at). Every alternative is an IN or an EXISTS on a non-null cycle_id, so
// the expression is never NULL and is_not keeps tasks without a cycle.
func pushCycle(query *db.SqlBuilder, values []string, negated bool, now timestamp.Millis) {
	var relative, ids []string
	for _, value := range values {
		if contains(relativeCycles, value) {
			relative = append(relative, value)
		} else {
			ids = append(ids, value)
		}
	}
	if len(relative) == 0 && len(ids) == 0 {
		matchNone(query, negated)
		return
	}
	at := now.Int64()
	if negated {
		query.Push("(tasks.cycle_id IS NULL OR NOT (")
	} else {
		query.Push("(tasks.cycle_id IS NOT NULL AND (")
	}
	first := true
	or := func() {
		if !first {
			query.Push(" OR ")
		}
		first = false
	}
	if len(ids) > 0 {
		or()
		query.Push("tasks.cycle_id IN ")
		pushList(query, ids)
	}
	for _, value := range relative {
		or()
		switch value {
		case "current":
			query.Push("EXISTS (SELECT 1 FROM task_cycles AS cycle WHERE cycle.id = tasks.cycle_id " +
				"AND cycle.starts_at <= ").PushBind(at).Push(" AND cycle.ends_at > ").PushBind(at).Push(")")
		case "next":
			query.Push("EXISTS (SELECT 1 FROM task_cycles AS cycle WHERE cycle.id = tasks.cycle_id " +
				"AND cycle.id = (SELECT later.id FROM task_cycles AS later " +
				"WHERE later.project_id = tasks.project_id AND later.starts_at > ").PushBind(at).
				Push(" ORDER BY later.starts_at, later.id LIMIT 1))")
		default:
			query.Push("EXISTS (SELECT 1 FROM task_cycles AS cycle WHERE cycle.id = tasks.cycle_id " +
				"AND cycle.id = (SELECT earlier.id FROM task_cycles AS earlier " +
				"WHERE earlier.project_id = tasks.project_id AND earlier.ends_at <= ").PushBind(at).
				Push(" ORDER BY earlier.ends_at DESC, earlier.id DESC LIMIT 1))")
		}
	}
	query.Push("))")
}

// pushSubIssues: `sub_issues is [has|none]`, whether the task has live direct children.
func pushSubIssues(query *db.SqlBuilder, scope access.Scope, values []string) {
	has, none := contains(values, "has"), contains(values, "none")
	switch {
	case has && none:
		query.Push("1 = 1")
	case has:
		query.Push("EXISTS (").Push(liveChildSQL(scope)).Push(")")
	case none:
		query.Push("NOT EXISTS (").Push(liveChildSQL(scope)).Push(")")
	default:
		query.Push("0 = 1")
	}
}

// pushLabels: labels belong to one project, so label conditions match by name (trimmed, case-insensitive) and
// find the same name in every project. A value is a label key (the name) or a label id that stands for its
// name, as in views saved before labels were per project. all needs every value on the task, else any one.
func pushLabels(query *db.SqlBuilder, values []string, all, negated bool) {
	if len(values) == 0 {
		matchNone(query, negated)
		return
	}
	if negated {
		query.Push("NOT (")
	} else {
		query.Push("(")
	}
	for index, value := range values {
		if index > 0 {
			if all {
				query.Push(" AND ")
			} else {
				query.Push(" OR ")
			}
		}
		query.Push("EXISTS (SELECT 1 FROM task_labels JOIN labels ON labels.id = task_labels.label_id " +
			"WHERE task_labels.task_id = tasks.id AND lower(trim(labels.name)) = ")
		if isID(value) {
			// An id from before labels were per project keeps the name it had then (its copy may be renamed or
			// gone since); a newer one is read from its label. An unknown id has no name, so it matches nothing.
			query.Push("COALESCE((SELECT lower(trim(alias.name)) FROM label_name_aliases AS alias " +
				"WHERE alias.workspace_id = tasks.workspace_id AND alias.label_id = ").PushBind(value).
				Push("), (SELECT lower(trim(selected.name)) FROM labels AS selected " +
					"WHERE selected.workspace_id = tasks.workspace_id AND selected.id = ").PushBind(value).Push("))")
		} else {
			query.Push("lower(trim(").PushBind(strings.TrimSpace(value)).Push("))")
		}
		query.Push(")")
	}
	query.Push(")")
}

// pushStatus: values are `category:name` keys (names compared lower-cased and trimmed, like the web's
// statusKeyOf; SQLite lower() folds ASCII only) or bare status ids.
func pushStatus(query *db.SqlBuilder, value any, negated bool) {
	keySet, idSet := map[string]bool{}, map[string]bool{}
	items, _ := asArray(value)
	for _, item := range items {
		text, ok := asStr(item)
		if !ok {
			continue
		}
		if category, name, found := strings.Cut(text, ":"); found {
			keySet[category+":"+asciiLower(strings.TrimSpace(name))] = true
		} else {
			idSet[text] = true
		}
	}
	keys, ids := sortedSet(keySet), sortedSet(idSet)
	if len(keys) == 0 && len(ids) == 0 {
		matchNone(query, negated)
		return
	}
	// Bare ids compare tasks.status_id directly so the legacy status_id= filter keeps using the index.
	if negated {
		query.Push("NOT (")
	} else {
		query.Push("(")
	}
	if len(keys) > 0 {
		query.Push("EXISTS (").Push(taskStatus).
			Push(" AND (task_statuses.category || ':' || lower(trim(task_statuses.name))) IN ")
		pushList(query, keys)
		query.Push(")")
		if len(ids) > 0 {
			query.Push(" OR ")
		}
	}
	if len(ids) > 0 {
		query.Push("tasks.status_id IN ")
		pushList(query, ids)
	}
	query.Push(")")
}

func sortedSet(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// asciiLower lower-cases ASCII letters only.
func asciiLower(text string) string {
	b := []byte(text)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// pushDate: `before D`: `< D`; `after D`: `>= D + 1 day`; `between [a, b]`: `>= a AND < b + 1 day`. An instant is
// exact: `before T`: `< T`; `after T`: `> T`; as between end: `<= T`.
func pushDate(query *db.SqlBuilder, column string, c Condition, now timestamp.Millis) {
	// The first moment of a day-or-instant operand, and the first moment after it.
	first := func(date DateValue) int64 {
		if date.Kind == DateInstant {
			return date.Millis
		}
		return saturatingMul(ResolveDay(date, now), dayMS)
	}
	after := func(date DateValue) int64 {
		if date.Kind == DateInstant {
			return saturatingAdd(date.Millis, 1)
		}
		return saturatingMul(ResolveDay(date, now)+1, dayMS)
	}
	var from, until *int64
	switch c.Operator {
	case OpBefore:
		if date, fe := parseDateValue(c.Value, "value"); fe == nil {
			v := first(date)
			until = &v
		}
	case OpAfter:
		if date, fe := parseDateValue(c.Value, "value"); fe == nil {
			v := after(date)
			from = &v
		}
	case OpBetween:
		if start, end, fe := parseDateRange(c.Value, "value"); fe == nil {
			f, u := first(start), after(end)
			from, until = &f, &u
		}
	}
	switch {
	case from != nil && until != nil:
		query.Push(column).Push(" >= ").PushBind(*from).Push(" AND ").Push(column).Push(" < ").PushBind(*until)
	case from != nil:
		query.Push(column).Push(" >= ").PushBind(*from)
	case until != nil:
		query.Push(column).Push(" < ").PushBind(*until)
	default:
		query.Push("0 = 1")
	}
}

func saturatingMul(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	product := a * b
	if product/b != a {
		if (a < 0) != (b < 0) {
			return -1 << 63
		}
		return 1<<63 - 1
	}
	return product
}

func saturatingAdd(a, b int64) int64 {
	sum := a + b
	if b > 0 && sum < a {
		return 1<<63 - 1
	}
	if b < 0 && sum > a {
		return -1 << 63
	}
	return sum
}

func pushText(query *db.SqlBuilder, value any) {
	text, ok := asStr(value)
	if !ok || text == "" {
		query.Push("0 = 1")
		return
	}
	pattern := "%" + EscapeLike(rustLowercase(text)) + "%"
	query.Push("LOWER(tasks.title) LIKE ").PushBind(pattern).
		Push(" ESCAPE '\\' OR LOWER(tasks.description) LIKE ").PushBind(pattern).Push(" ESCAPE '\\'")
	// An identifier (ENG-12, any case) finds that task; a bare number every task with it.
	trimmed := strings.TrimSpace(text)
	if key, number, ok := ParseTaskIdentifier(trimmed); ok {
		query.Push(" OR (tasks.number = ").PushBind(number).
			Push(" AND tasks.project_id IN (SELECT id FROM projects WHERE workspace_id = tasks.workspace_id AND project_key = ").
			PushBind(key).Push("))")
	} else if number, err := strconv.ParseInt(strings.TrimPrefix(trimmed, "#"), 10, 64); err == nil && number > 0 {
		query.Push(" OR tasks.number = ").PushBind(number)
	}
}

// fieldValue is the task_field_values row of the outer task for one field (the field id is bound next).
const fieldValue = "SELECT 1 FROM task_field_values AS field_value " +
	"WHERE field_value.task_id = tasks.id AND field_value.field_id = "

// fieldNumber is a number value: its JSON text is a plain number, so both databases cast it.
const fieldNumber = "CAST(field_value.value_json AS DOUBLE PRECISION)"

// jsonTextSQL is the text of a JSON string value (text, url) in column.
func jsonTextSQL(backend db.Backend, column string) string {
	if backend == db.Postgres {
		return "(CAST(" + column + " AS jsonb) #>> '{}')"
	}
	return "json_extract(" + column + ", '$')"
}

// jsonString is a value as value_json stores it (the canonical JSON form).
func jsonString(text string) string {
	b, _ := jsonx.Marshal(text)
	return string(b)
}

// pushFieldValueExists pushes `[NOT] EXISTS (value row of the field AND (predicate))`.
func pushFieldValueExists(query *db.SqlBuilder, fieldID id.ID, negated bool, predicate func()) {
	if negated {
		query.Push("NOT EXISTS (")
	} else {
		query.Push("EXISTS (")
	}
	query.Push(fieldValue).PushBind(fieldID.String()).Push(" AND (")
	predicate()
	query.Push("))")
}

// pushOptionMatch: the value in column holds the option. A select value is the option id, a multi-select value
// an array of ids (ids never contain `"`, so the quoted id is a safe substring).
func pushOptionMatch(query *db.SqlBuilder, kind TaskFieldKind, column, optionID string) {
	if kind == KindSelect {
		query.Push(column).Push(" = ").PushBind(jsonString(optionID))
		return
	}
	query.Push(column).Push(" LIKE ").PushBind("%" + EscapeLike(jsonString(optionID)) + "%").Push(" ESCAPE '\\'")
}

// pushOptions matches any (or with all, every) one of optionIDs; no ids matches nothing.
func pushOptions(query *db.SqlBuilder, kind TaskFieldKind, column string, optionIDs []string, all bool) {
	if len(optionIDs) == 0 {
		query.Push("0 = 1")
		return
	}
	query.Push("(")
	for index, optionID := range optionIDs {
		if index > 0 {
			if all {
				query.Push(" AND ")
			} else {
				query.Push(" OR ")
			}
		}
		pushOptionMatch(query, kind, column, optionID)
	}
	query.Push(")")
}

// pushCustom compiles a custom_field condition. Values of options removed from the field do not count (as they
// do not show). Dates compare as their quoted "YYYY-MM-DD" JSON text, which sorts by day.
func pushCustom(query *db.SqlBuilder, c Condition, ctx *FilterContext) {
	operator, value := c.Operator, c.Value
	if c.FieldID == nil {
		query.Push("0 = 1")
		return
	}
	fieldID := *c.FieldID
	spec, ok := ctx.CustomFields[fieldID]
	if !ok {
		// A deleted field: no task has a value.
		matchesEmpty := operator == OpIsEmpty || operator == OpIsNot || operator == OpExcludes ||
			(operator == OpIs && value == false)
		matchNone(query, matchesEmpty)
		return
	}
	const column = "field_value.value_json"
	// live keeps the requested option ids that the field still has, in the field's order.
	live := func(requested any) []string {
		wanted := map[string]bool{}
		items, _ := asArray(requested)
		for _, item := range items {
			if text, ok := asStr(item); ok {
				wanted[text] = true
			}
		}
		out := []string{}
		for _, optionID := range spec.OptionIDs {
			if wanted[optionID] {
				out = append(out, optionID)
			}
		}
		return out
	}
	kind := spec.Kind
	switch {
	case operator == OpIsEmpty || operator == OpIsNotEmpty:
		pushFieldValueExists(query, fieldID, operator == OpIsEmpty, func() {
			if kind.HasOptions() {
				pushOptions(query, kind, column, spec.OptionIDs, false)
			} else {
				query.Push("1 = 1")
			}
		})
	case (kind == KindText || kind == KindURL) && operator == OpContains:
		text, ok := asStr(value)
		if !ok || text == "" {
			query.Push("0 = 1")
			return
		}
		pattern := "%" + EscapeLike(rustLowercase(text)) + "%"
		textSQL := jsonTextSQL(ctx.Backend, column)
		pushFieldValueExists(query, fieldID, false, func() {
			query.Push("lower(").Push(textSQL).Push(") LIKE ").PushBind(pattern).Push(" ESCAPE '\\'")
		})
	case kind == KindNumber && (operator == OpIs || operator == OpLessThan || operator == OpGreaterThan):
		number, ok := asF64(value)
		if !ok {
			query.Push("0 = 1")
			return
		}
		comparison := " = "
		switch operator {
		case OpLessThan:
			comparison = " < "
		case OpGreaterThan:
			comparison = " > "
		}
		pushFieldValueExists(query, fieldID, false, func() {
			query.Push(fieldNumber).Push(comparison).PushBind(number)
		})
	case kind == KindNumber && operator == OpBetween:
		pair, ok := asArray(value)
		var low, high float64
		var okLow, okHigh bool
		if ok && len(pair) == 2 {
			low, okLow = asF64(pair[0])
			high, okHigh = asF64(pair[1])
		}
		if !okLow || !okHigh {
			query.Push("0 = 1")
			return
		}
		pushFieldValueExists(query, fieldID, false, func() {
			query.Push(fieldNumber).Push(" >= ").PushBind(low).Push(" AND ").Push(fieldNumber).Push(" <= ").PushBind(high)
		})
	case kind == KindDate && (operator == OpBefore || operator == OpAfter || operator == OpBetween):
		day := func(date DateValue) (string, bool) {
			text, ok := ymd(ResolveDay(date, ctx.Now))
			if !ok {
				return "", false
			}
			return jsonString(text), true
		}
		type bound struct{ comparison, value string }
		var bounds []bound
		switch operator {
		case OpBefore, OpAfter:
			comparison := " < "
			if operator == OpAfter {
				comparison = " > "
			}
			if date, fe := parseDateValue(value, "value"); fe == nil {
				if text, ok := day(date); ok {
					bounds = []bound{{comparison, text}}
				}
			}
		default:
			if start, end, fe := parseDateRange(value, "value"); fe == nil {
				from, okFrom := day(start)
				until, okUntil := day(end)
				if okFrom && okUntil {
					bounds = []bound{{" >= ", from}, {" <= ", until}}
				}
			}
		}
		if bounds == nil {
			query.Push("0 = 1")
			return
		}
		pushFieldValueExists(query, fieldID, false, func() {
			for index, b := range bounds {
				if index > 0 {
					query.Push(" AND ")
				}
				query.Push(column).Push(b.comparison).PushBind(b.value)
			}
		})
	case (kind == KindSelect && (operator == OpIs || operator == OpIsNot)) ||
		(kind == KindMultiSelect && (operator == OpIncludesAny || operator == OpExcludes)):
		negated := operator == OpIsNot || operator == OpExcludes
		ids := live(value)
		if len(ids) == 0 {
			matchNone(query, negated)
			return
		}
		pushFieldValueExists(query, fieldID, negated, func() {
			pushOptions(query, kind, column, ids, false)
		})
	case kind == KindMultiSelect && operator == OpIncludesAll:
		ids := live(value)
		requested := values(value, ctx, false)
		if len(ids) == 0 || len(ids) != len(requested) {
			// a removed option is on no task
			query.Push("0 = 1")
			return
		}
		pushFieldValueExists(query, fieldID, false, func() {
			pushOptions(query, kind, column, ids, true)
		})
	case kind == KindCheckbox && operator == OpIs:
		checked, _ := asBool(value)
		pushFieldValueExists(query, fieldID, !checked, func() { query.Push("1 = 1") })
	default:
		query.Push("0 = 1")
	}
}

// ymd is the `YYYY-MM-DD` text of a day counted from 1970-01-01, as chrono's `%Y-%m-%d` writes it: years
// outside 0..=9999 carry a sign. False outside chrono's NaiveDate range (or i32 days from the common era).
func ymd(day int64) (string, bool) {
	fromCE := day + 719_163
	if fromCE < -1<<31 || fromCE > 1<<31-1 {
		return "", false
	}
	year, month, dayOfMonth := civilFromDays(day)
	if year < -262_144 || year > 262_143 {
		return "", false
	}
	var yearText string
	if year >= 0 && year <= 9999 {
		yearText = fmt.Sprintf("%04d", year)
	} else {
		yearText = fmt.Sprintf("%+05d", year)
	}
	return fmt.Sprintf("%s-%02d-%02d", yearText, month, dayOfMonth), true
}

// civilFromDays is the proleptic Gregorian date of a day counted from 1970-01-01 (Howard Hinnant's algorithm).
func civilFromDays(days int64) (year, month, day int64) {
	z := days + 719_468
	era := floorDiv(z, 146_097)
	dayOfEra := z - era*146_097
	yearOfEra := (dayOfEra - dayOfEra/1460 + dayOfEra/36_524 - dayOfEra/146_096) / 365
	year = yearOfEra + era*400
	dayOfYear := dayOfEra - (365*yearOfEra + yearOfEra/4 - yearOfEra/100)
	mp := (5*dayOfYear + 2) / 153
	day = dayOfYear - (153*mp+2)/5 + 1
	if mp < 10 {
		month = mp + 3
	} else {
		month = mp - 9
	}
	if month <= 2 {
		year++
	}
	return year, month, day
}

// SortKeyType is the SQL type of a custom field's sort key (PushCustomSortKey).
type SortKeyType int

const (
	SortKeyReal SortKeyType = iota
	SortKeyInteger
	SortKeyText
)

// CustomSortKeyType is the sort key type of a field; nil is a deleted field.
func CustomSortKeyType(spec *CustomFieldSpec) SortKeyType {
	if spec == nil {
		return SortKeyInteger
	}
	switch spec.Kind {
	case KindNumber:
		return SortKeyReal
	case KindDate, KindText, KindURL:
		return SortKeyText
	}
	return SortKeyInteger
}

// PushCustomSortKey pushes the outer task's sort key for a field, NULL without a value: the number; the quoted
// "YYYY-MM-DD" date; the lower-cased text; the position of the first (in the field's order) live option; 1
// checked / 0 unchecked. A deleted field (spec nil) is NULL for every task.
func PushCustomSortKey(query *db.SqlBuilder, fieldID id.ID, spec *CustomFieldSpec, backend db.Backend) {
	if spec == nil {
		query.Push("CAST(NULL AS BIGINT)")
		return
	}
	const from = "FROM task_field_values AS sort_value " +
		"WHERE sort_value.task_id = tasks.id AND sort_value.field_id = "
	const column = "sort_value.value_json"
	switch spec.Kind {
	case KindCheckbox:
		query.Push("CAST(CASE WHEN EXISTS (SELECT 1 ").Push(from).PushBind(fieldID.String()).
			Push(") THEN 1 ELSE 0 END AS BIGINT)")
	case KindSelect, KindMultiSelect:
		if len(spec.OptionIDs) == 0 {
			query.Push("CAST(NULL AS BIGINT)")
			return
		}
		query.Push("(SELECT CAST(CASE")
		for position, optionID := range spec.OptionIDs {
			query.Push(" WHEN ")
			pushOptionMatch(query, spec.Kind, column, optionID)
			query.Push(" THEN ").Push(strconv.Itoa(position))
		}
		query.Push(" END AS BIGINT) ").Push(from).PushBind(fieldID.String()).Push(")")
	case KindNumber:
		query.Push("(SELECT CAST(sort_value.value_json AS DOUBLE PRECISION) ").Push(from).PushBind(fieldID.String()).Push(")")
	case KindDate:
		query.Push("(SELECT sort_value.value_json ").Push(from).PushBind(fieldID.String()).Push(")")
	case KindText, KindURL:
		query.Push("(SELECT lower(").Push(jsonTextSQL(backend, column)).Push(") ").Push(from).
			PushBind(fieldID.String()).Push(")")
	default:
		query.Push("CAST(NULL AS BIGINT)")
	}
}

// EscapeLike escapes the LIKE wildcards of value for `ESCAPE '\'`.
func EscapeLike(value string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
}
