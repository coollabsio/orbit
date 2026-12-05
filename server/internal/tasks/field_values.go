package tasks

// The part of the field code that a TaskRecord needs: field kinds and options, and the values of tasks. The
// field gallery and value routes (META) build on these.

import (
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

const (
	TimeTrackingExists = "The workspace already has a Time tracking field."
	TimeTrackingValue  = "A Time tracking field shows the time logged on the task. Log time instead of setting a value."
	TimeTrackingOff    = "Time tracking is off in this project. Add the Time tracking field to the project."
)

// TaskFieldKind is the snake_case kind of a custom field.
type TaskFieldKind string

const (
	FieldText        TaskFieldKind = "text"
	FieldNumber      TaskFieldKind = "number"
	FieldDate        TaskFieldKind = "date" // a calendar day, YYYY-MM-DD
	FieldSelect      TaskFieldKind = "select"
	FieldMultiSelect TaskFieldKind = "multi_select"
	FieldCheckbox    TaskFieldKind = "checkbox"
	FieldURL         TaskFieldKind = "url"
	// FieldTimeTracking is the time logged on the task, in minutes; a workspace has at most one, it stores no
	// values, and a project that shows it lets its tasks take time entries.
	FieldTimeTracking TaskFieldKind = "time_tracking"
)

// parseFieldKind parses a stored kind; anything else is ErrConflict.
func parseFieldKind(value string) (TaskFieldKind, error) {
	switch kind := TaskFieldKind(value); kind {
	case FieldText, FieldNumber, FieldDate, FieldSelect, FieldMultiSelect, FieldCheckbox, FieldURL, FieldTimeTracking:
		return kind, nil
	}
	return "", ErrConflict
}

// HasOptions: select and multi_select fields have options.
func (k TaskFieldKind) HasOptions() bool { return k == FieldSelect || k == FieldMultiSelect }

type TaskFieldOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// #rrggbb
	Color string `json:"color"`
}

// TaskFieldValue is a task's value of one field: a string (text, url, YYYY-MM-DD, a select option id), a number,
// true (checkbox) or option ids (multi_select), as a JSON value of doc.Parse.
type TaskFieldValue struct {
	FieldID id.ID `json:"field_id"`
	Value   any   `json:"value"`
}

// parseOptions reads task_fields.options_json; ErrConflict when it does not parse.
func parseOptions(text string) ([]TaskFieldOption, error) {
	var raw []struct {
		ID    *string `json:"id"`
		Name  *string `json:"name"`
		Color *string `json:"color"`
	}
	if err := json.Unmarshal([]byte(text), &raw); err != nil || raw == nil {
		return nil, ErrConflict
	}
	options := make([]TaskFieldOption, 0, len(raw))
	for _, option := range raw {
		if option.ID == nil || option.Name == nil || option.Color == nil {
			return nil, ErrConflict
		}
		options = append(options, TaskFieldOption{ID: *option.ID, Name: *option.Name, Color: *option.Color})
	}
	return options, nil
}

// liveValue is a stored value as it reads now: option ids removed from the field are dropped; ok is false when
// nothing is left (live_value).
func liveValue(kind TaskFieldKind, options []TaskFieldOption, value any) (any, bool) {
	known := func(optionID string) bool {
		for _, option := range options {
			if option.ID == optionID {
				return true
			}
		}
		return false
	}
	switch kind {
	case FieldSelect:
		if text, ok := value.(string); ok {
			return value, known(text)
		}
	case FieldMultiSelect:
		if items, ok := value.([]any); ok {
			kept := []any{}
			for _, item := range items {
				if text, ok := item.(string); ok && known(text) {
					kept = append(kept, item)
				}
			}
			return kept, len(kept) > 0
		}
	}
	return value, true
}

// valuesByTask is the field values of each of taskIDs (at most a page of tasks) in one query (values_by_task):
// options removed from their field are dropped, tasks without values are missing from the map, and a time tracking
// field's value is the task's logged minutes (also when its project does not show the field).
func valuesByTask(ctx context.Context, q db.Querier, taskIDs []id.ID) (map[id.ID][]TaskFieldValue, error) {
	byTask := map[id.ID][]TaskFieldValue{}
	if len(taskIDs) == 0 {
		return byTask, nil
	}
	query := db.NewSqlBuilder("SELECT task_field_values.task_id AS task_id, task_field_values.field_id AS field_id, " +
		"task_field_values.value_json AS value_json, task_fields.kind AS kind, task_fields.options_json AS options_json " +
		"FROM task_field_values JOIN task_fields ON task_fields.id = task_field_values.field_id " +
		"WHERE task_field_values.task_id IN (")
	ids := query.Separated(", ")
	for _, taskID := range taskIDs {
		ids.PushBind(taskID)
	}
	query.Push(") UNION ALL SELECT task_time_entries.task_id, task_fields.id, " +
		"CAST(CAST(SUM(task_time_entries.minutes) AS BIGINT) AS TEXT), task_fields.kind, task_fields.options_json " +
		"FROM task_time_entries JOIN task_fields ON task_fields.workspace_id = task_time_entries.workspace_id " +
		"AND task_fields.kind = 'time_tracking' WHERE task_time_entries.task_id IN (")
	ids = query.Separated(", ")
	for _, taskID := range taskIDs {
		ids.PushBind(taskID)
	}
	query.Push(") GROUP BY task_time_entries.task_id, task_fields.id, task_fields.kind, task_fields.options_json " +
		"ORDER BY task_id, field_id")
	rows, err := q.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	optionsByField := map[id.ID][]TaskFieldOption{}
	for rows.Next() {
		var (
			taskID, fieldID           id.ID
			valueJSON, kindText, opts string
		)
		if err := rows.Scan(&taskID, &fieldID, &valueJSON, &kindText, &opts); err != nil {
			return nil, err
		}
		kind, err := parseFieldKind(kindText)
		if err != nil {
			return nil, err
		}
		options, seen := optionsByField[fieldID]
		if !seen {
			if options, err = parseOptions(opts); err != nil {
				return nil, err
			}
			optionsByField[fieldID] = options
		}
		value, err := doc.Parse([]byte(valueJSON))
		if err != nil {
			return nil, ErrConflict
		}
		if value, ok := liveValue(kind, options, value); ok {
			byTask[taskID] = append(byTask[taskID], TaskFieldValue{FieldID: fieldID, Value: value})
		}
	}
	return byTask, rows.Err()
}
