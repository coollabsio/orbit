package tasks

// Owner: META. Custom task fields (the workspace's field gallery, the fields each
// project shows, and one value per task and field. Kinds, options and value reads are in field_values.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const (
	MaxFields    = 200
	MaxOptions   = 100
	MaxTextChars = 2_000
	maxURLBytes  = 2_048
	// maxNumber: larger numbers lose precision in browser JSON numbers.
	maxNumber = 1e15
)

type TaskFieldRecord struct {
	ID          id.ID         `json:"id"`
	WorkspaceID id.ID         `json:"workspace_id"`
	Name        string        `json:"name"`
	Kind        TaskFieldKind `json:"kind"`
	// The choices of a select or multi_select field; empty for other kinds.
	Options   []TaskFieldOption `json:"options"`
	CreatedBy *id.ID            `json:"created_by"`
	// Projects that show the field.
	ProjectCount int64 `json:"project_count"`
	// The caller may rename, change or delete the field (its creator, or an owner or admin).
	CanManage bool             `json:"can_manage"`
	Version   uint64           `json:"version"`
	CreatedAt timestamp.Millis `json:"created_at"`
	UpdatedAt timestamp.Millis `json:"updated_at"`
}

// TaskFieldOptionInput is an option of a create or update body: an ID of the field's option keeps that option
// (and the values that point at it); no ID adds a new option.
type TaskFieldOptionInput struct {
	ID    *string
	Name  string
	Color string
}

const fieldColumns = "task_fields.id, task_fields.workspace_id, task_fields.name, " +
	"task_fields.kind, task_fields.options_json, task_fields.created_by, task_fields.version, " +
	"task_fields.created_at, task_fields.updated_at, " +
	"(SELECT COUNT(*) FROM project_task_fields WHERE project_task_fields.field_id = task_fields.id) AS project_count"

const projectFieldsSQL = "SELECT " + fieldColumns + " FROM task_fields " +
	"JOIN project_task_fields ON project_task_fields.field_id = task_fields.id " +
	"WHERE task_fields.workspace_id = $1 AND project_task_fields.project_id = $2 " +
	"ORDER BY project_task_fields.position, task_fields.id"

func canManageField(actor *policy.Actor, createdBy *id.ID) bool {
	return actor.Can(policy.WorkspaceUpdate) || (!actor.IsGuest() && createdBy != nil && *createdBy == actor.UserID)
}

// scanField reads one row of fieldColumns (field_from_row).
func scanField(scan func(dest ...any) error, actor *policy.Actor) (TaskFieldRecord, error) {
	var (
		f                 TaskFieldRecord
		kind, optionsText string
		version           int64
	)
	if err := scan(&f.ID, &f.WorkspaceID, &f.Name, &kind, &optionsText, &f.CreatedBy, &version, &f.CreatedAt,
		&f.UpdatedAt, &f.ProjectCount); err != nil {
		return TaskFieldRecord{}, err
	}
	var err error
	if f.Kind, err = parseFieldKind(kind); err != nil {
		return TaskFieldRecord{}, err
	}
	if f.Options, err = parseOptions(optionsText); err != nil {
		return TaskFieldRecord{}, err
	}
	f.CanManage = canManageField(actor, f.CreatedBy)
	f.Version, err = parseVersion(version)
	return f, err
}

func scanFields(ctx context.Context, q db.Querier, actor *policy.Actor, query string, args ...any) ([]TaskFieldRecord, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fields := []TaskFieldRecord{}
	for rows.Next() {
		field, err := scanField(rows.Scan, actor)
		if err != nil {
			return nil, err
		}
		fields = append(fields, field)
	}
	return fields, rows.Err()
}

func fieldInTx(ctx context.Context, q db.Querier, workspaceID, fieldID id.ID, actor *policy.Actor) (TaskFieldRecord, error) {
	field, err := scanField(q.QueryRowContext(ctx, "SELECT "+fieldColumns+
		" FROM task_fields WHERE task_fields.id = $1 AND task_fields.workspace_id = $2", fieldID, workspaceID).Scan, actor)
	return field, noRows(err)
}

func optionsJSON(options []TaskFieldOption) string {
	if options == nil {
		options = []TaskFieldOption{}
	}
	encoded, err := jsonx.Marshal(options)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

// TaskFields is the workspace's field gallery, by name (task_fields).
func (s *Store) TaskFields(ctx context.Context, workspaceID, actorID id.ID) ([]TaskFieldRecord, error) {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	// a guest only reaches chat
	if actor.IsGuest() {
		return nil, ErrForbidden
	}
	return scanFields(ctx, s.db.Pool(), actor, "SELECT "+fieldColumns+" FROM task_fields WHERE workspace_id = $1 "+
		"ORDER BY lower(task_fields.name), task_fields.id", workspaceID)
}

// CreateTaskField adds a field to the gallery. Any member but a guest may; a name the workspace already has
// (case-insensitive) is ErrConflict (create_task_field).
func (s *Store) CreateTaskField(ctx context.Context, workspaceID, actorID id.ID, name string, kind TaskFieldKind,
	inputs []TaskFieldOptionInput, requestID string, now timestamp.Millis) (TaskFieldRecord, error) {
	options, err := CheckedOptions(kind, inputs, nil)
	if err != nil {
		return TaskFieldRecord{}, err
	}
	fieldID := id.New()
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return TaskFieldRecord{}, err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return TaskFieldRecord{}, err
	}
	if actor.IsGuest() {
		return TaskFieldRecord{}, ErrForbidden
	}
	var count int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_fields WHERE workspace_id = $1", workspaceID).Scan(&count); err != nil {
		return TaskFieldRecord{}, err
	}
	if count >= MaxFields {
		return TaskFieldRecord{}, Invalid("fields")
	}
	if kind == FieldTimeTracking {
		if _, exists, err := timeTrackingField(ctx, tx, workspaceID); err != nil {
			return TaskFieldRecord{}, err
		} else if exists {
			return TaskFieldRecord{}, Refused(TimeTrackingExists)
		}
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO task_fields (id, workspace_id, name, kind, options_json, created_by, version, "+
		"created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, 0, $7, $8)",
		fieldID, workspaceID, name, string(kind), optionsJSON(options), actorID, now, now)
	if db.IsUniqueViolation(err) {
		return TaskFieldRecord{}, ErrConflict
	}
	if err != nil {
		return TaskFieldRecord{}, err
	}
	if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task_field.created", "task_field", fieldID, requestID, nil, now); err != nil {
		return TaskFieldRecord{}, err
	}
	record, err := fieldInTx(ctx, tx, workspaceID, fieldID, actor)
	if err != nil {
		return TaskFieldRecord{}, err
	}
	return record, tx.Commit()
}

// UpdateTaskField renames the field or replaces its options (nil keeps them); the kind never changes. Values that
// point at a removed option stop showing it (update_task_field).
func (s *Store) UpdateTaskField(ctx context.Context, workspaceID, fieldID, actorID id.ID, name *string,
	inputs *[]TaskFieldOptionInput, expectedVersion uint64, requestID string, now timestamp.Millis) (TaskFieldRecord, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return TaskFieldRecord{}, err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return TaskFieldRecord{}, err
	}
	current, err := fieldInTx(ctx, tx, workspaceID, fieldID, actor)
	if err != nil {
		return TaskFieldRecord{}, err
	}
	if !current.CanManage {
		return TaskFieldRecord{}, ErrForbidden
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return TaskFieldRecord{}, err
	}
	options := current.Options
	if inputs != nil {
		if options, err = CheckedOptions(current.Kind, *inputs, current.Options); err != nil {
			return TaskFieldRecord{}, err
		}
	}
	newName := current.Name
	if name != nil {
		newName = *name
	}
	_, err = tx.ExecContext(ctx, "UPDATE task_fields SET name = $1, options_json = $2, version = version + 1, updated_at = $3 "+
		"WHERE id = $4 AND workspace_id = $5 AND version = $6",
		newName, optionsJSON(options), now, fieldID, workspaceID, int64(expectedVersion))
	if db.IsUniqueViolation(err) {
		return TaskFieldRecord{}, ErrConflict
	}
	if err != nil {
		return TaskFieldRecord{}, err
	}
	if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task_field.updated", "task_field", fieldID, requestID, nil, now); err != nil {
		return TaskFieldRecord{}, err
	}
	record, err := fieldInTx(ctx, tx, workspaceID, fieldID, actor)
	if err != nil {
		return TaskFieldRecord{}, err
	}
	return record, tx.Commit()
}

// DeleteTaskField deletes the field, its place in every project and every task's value of it
// (delete_task_field).
func (s *Store) DeleteTaskField(ctx context.Context, workspaceID, fieldID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	current, err := fieldInTx(ctx, tx, workspaceID, fieldID, actor)
	if err != nil {
		return err
	}
	if !current.CanManage {
		return ErrForbidden
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM task_fields WHERE id = $1 AND workspace_id = $2 AND version = $3",
		fieldID, workspaceID, int64(expectedVersion)); err != nil {
		return err
	}
	if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task_field.deleted", "task_field", fieldID, requestID, nil, now); err != nil {
		return err
	}
	return tx.Commit()
}

// ProjectTaskFields is the fields the project shows, in its order (project_task_fields).
func (s *Store) ProjectTaskFields(ctx context.Context, workspaceID, projectID, actorID id.ID) ([]TaskFieldRecord, error) {
	actor, err := access.RequireProject(ctx, s.db.Pool(), workspaceID, projectID, actorID)
	if err != nil {
		return nil, err
	}
	return scanFields(ctx, s.db.Pool(), actor, projectFieldsSQL, workspaceID, projectID)
}

// SetProjectTaskFields sets the fields the project shows and their order (fieldIDs, gallery fields of the
// workspace). Only a project manager may (set_project_task_fields).
func (s *Store) SetProjectTaskFields(ctx context.Context, workspaceID, projectID, actorID id.ID, fieldIDs []id.ID,
	requestID string, now timestamp.Millis) ([]TaskFieldRecord, error) {
	if len(fieldIDs) > MaxFields || rejectDuplicateIDs(fieldIDs, "field_ids") != nil {
		return nil, Invalid("field_ids")
	}
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	actor, err := access.RequireManager(ctx, tx, workspaceID, projectID, actorID)
	if err != nil {
		return nil, err
	}
	if len(fieldIDs) > 0 {
		query := db.NewSqlBuilder("SELECT COUNT(*) FROM task_fields WHERE workspace_id = ")
		query.PushBind(workspaceID).Push(" AND id IN (")
		ids := query.Separated(", ")
		for _, fieldID := range fieldIDs {
			ids.PushBind(fieldID)
		}
		query.Push(")")
		var found int64
		if err := tx.QueryRowContext(ctx, query.SQL(), query.Args()...).Scan(&found); err != nil {
			return nil, err
		}
		if found != int64(len(fieldIDs)) {
			return nil, Invalid("field_ids")
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM project_task_fields WHERE project_id = $1", projectID); err != nil {
		return nil, err
	}
	if len(fieldIDs) > 0 {
		insert := db.NewSqlBuilder("INSERT INTO project_task_fields (project_id, field_id, position) VALUES ")
		for position, fieldID := range fieldIDs {
			if position > 0 {
				insert.Push(", ")
			}
			insert.Push("(").PushBind(projectID).Push(", ").PushBind(fieldID).Push(", ").PushBind(int64(position)).Push(")")
		}
		if _, err := tx.ExecContext(ctx, insert.SQL(), insert.Args()...); err != nil {
			return nil, err
		}
	}
	if err := s.recordWrite(ctx, tx, workspaceID, actorID, "project.fields_updated", "project", projectID, requestID, nil, now); err != nil {
		return nil, err
	}
	records, err := scanFields(ctx, tx, actor, projectFieldsSQL, workspaceID, projectID)
	if err != nil {
		return nil, err
	}
	return records, tx.Commit()
}

// valuesInTx is the task's values; options removed from their field are dropped.
func valuesInTx(ctx context.Context, q db.Querier, taskID id.ID) ([]TaskFieldValue, error) {
	byTask, err := valuesByTask(ctx, q, []id.ID{taskID})
	if err != nil {
		return nil, err
	}
	if values, ok := byTask[taskID]; ok {
		return values, nil
	}
	return []TaskFieldValue{}, nil
}

// timeTrackingField is the workspace's time tracking field.
func timeTrackingField(ctx context.Context, q db.Querier, workspaceID id.ID) (fieldID string, ok bool, err error) {
	err = q.QueryRowContext(ctx, "SELECT id FROM task_fields WHERE workspace_id = $1 AND kind = 'time_tracking'",
		workspaceID).Scan(&fieldID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return fieldID, err == nil, err
}

// TaskFieldValues is the task's values of every gallery field, also of fields its project does not show
// (task_field_values).
func (s *Store) TaskFieldValues(ctx context.Context, workspaceID, taskID, actorID id.ID) ([]TaskFieldValue, error) {
	if _, err := access.RequireTask(ctx, s.db.Pool(), workspaceID, taskID, actorID); err != nil {
		return nil, err
	}
	return valuesInTx(ctx, s.db.Pool(), taskID)
}

// SetTaskFieldValue sets (or with nil, clears) the task's value of a field that its project shows; it returns all
// the task's values (set_task_field_value). value is a JSON value of doc.Parse.
func (s *Store) SetTaskFieldValue(ctx context.Context, workspaceID, taskID, fieldID, actorID id.ID, value any,
	requestID string, now timestamp.Millis) ([]TaskFieldValue, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	actor, err := access.RequireTask(ctx, tx, workspaceID, taskID, actorID)
	if err != nil {
		return nil, err
	}
	var shown string
	err = tx.QueryRowContext(ctx, "SELECT task_fields.id FROM task_fields "+
		"JOIN project_task_fields ON project_task_fields.field_id = task_fields.id "+
		"JOIN tasks ON tasks.project_id = project_task_fields.project_id "+
		"WHERE task_fields.id = $1 AND task_fields.workspace_id = $2 AND tasks.id = $3",
		fieldID, workspaceID, taskID).Scan(&shown)
	if err != nil {
		return nil, noRows(err)
	}
	field, err := fieldInTx(ctx, tx, workspaceID, fieldID, actor)
	if err != nil {
		return nil, err
	}
	stored, ok, err := CheckedValue(field.Kind, field.Options, value)
	if err != nil {
		return nil, err
	}
	if ok {
		_, err = tx.ExecContext(ctx, "INSERT INTO task_field_values (task_id, field_id, value_json, updated_at) "+
			"VALUES ($1, $2, $3, $4) ON CONFLICT (task_id, field_id) DO UPDATE SET value_json = excluded.value_json, "+
			"updated_at = excluded.updated_at", taskID, fieldID, string(doc.Marshal(stored)), now)
	} else {
		_, err = tx.ExecContext(ctx, "DELETE FROM task_field_values WHERE task_id = $1 AND field_id = $2", taskID, fieldID)
	}
	if err != nil {
		return nil, err
	}
	// As every task write: a service-account token is the actor, not the member behind it.
	if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task.field_changed", "task", taskID, requestID,
		map[string]any{"field_id": fieldID.String(), "field_name": field.Name}, now); err != nil {
		return nil, err
	}
	values, err := valuesInTx(ctx, tx, taskID)
	if err != nil {
		return nil, err
	}
	return values, tx.Commit()
}

// isHexColor: #rrggbb (either case).
func isHexColor(value string) bool {
	if len(value) != 7 || value[0] != '#' {
		return false
	}
	for i := 1; i < 7; i++ {
		if !isHexDigit(value[i]) {
			return false
		}
	}
	return true
}

// CheckedOptions: trimmed, unique (case-insensitive) option names of 1 to 100 characters and #rrggbb colors
// (lower-cased). An input ID of an existing option keeps it; any other input gets a new ID (checked_options).
func CheckedOptions(kind TaskFieldKind, inputs []TaskFieldOptionInput, existing []TaskFieldOption) ([]TaskFieldOption, error) {
	invalid := Invalid("options")
	if !kind.HasOptions() {
		if len(inputs) == 0 {
			return []TaskFieldOption{}, nil
		}
		return nil, invalid
	}
	if len(inputs) > MaxOptions {
		return nil, invalid
	}
	names, ids := map[string]bool{}, map[string]bool{}
	options := make([]TaskFieldOption, 0, len(inputs))
	for _, input := range inputs {
		name := strings.TrimSpace(input.Name)
		color := asciiLower(input.Color)
		folded := strings.ToLower(name)
		if name == "" || utf8.RuneCountInString(name) > 100 || !isHexColor(color) || names[folded] {
			return nil, invalid
		}
		names[folded] = true
		optionID := ""
		if input.ID != nil {
			for _, option := range existing {
				if option.ID == *input.ID {
					optionID = option.ID
					break
				}
			}
		}
		if optionID == "" {
			optionID = id.New().String()
		}
		if ids[optionID] {
			return nil, invalid
		}
		ids[optionID] = true
		options = append(options, TaskFieldOption{ID: optionID, Name: name, Color: color})
	}
	return options, nil
}

// CheckedValue is the value to store for value (a JSON value of doc.Parse); ok is false to clear: null, an empty
// text, false and an empty option list all clear (checked_value).
func CheckedValue(kind TaskFieldKind, options []TaskFieldOption, value any) (stored any, ok bool, err error) {
	invalid := Invalid("value")
	known := func(optionID string) bool {
		for _, option := range options {
			if option.ID == optionID {
				return true
			}
		}
		return false
	}
	if kind == FieldTimeTracking {
		return nil, false, Refused(TimeTrackingValue)
	}
	if value == nil {
		return nil, false, nil
	}
	switch v := value.(type) {
	case string:
		switch kind {
		case FieldText:
			text := strings.TrimSpace(v)
			if utf8.RuneCountInString(text) > MaxTextChars {
				return nil, false, invalid
			}
			return text, text != "", nil
		case FieldDate:
			if len(v) == 10 && validDate(v) {
				return v, true, nil
			}
		case FieldSelect:
			if known(v) {
				return v, true, nil
			}
		case FieldURL:
			text := strings.TrimSpace(v)
			if text == "" {
				return nil, false, nil
			}
			if validURL(text) {
				return text, true, nil
			}
		}
	case json.Number:
		if kind == FieldNumber {
			if n, err := strconv.ParseFloat(string(v), 64); err == nil && !math.IsInf(n, 0) && !math.IsNaN(n) &&
				math.Abs(n) <= maxNumber {
				return v, true, nil
			}
		}
	case []any:
		if kind == FieldMultiSelect {
			ids := []any{}
			seen := map[string]bool{}
			for _, item := range v {
				text, isText := item.(string)
				if !isText || !known(text) {
					return nil, false, invalid
				}
				if !seen[text] {
					seen[text] = true
					ids = append(ids, text)
				}
			}
			return ids, len(ids) > 0, nil
		}
	case bool:
		if kind == FieldCheckbox {
			return true, v, nil
		}
	}
	return nil, false, invalid
}

// validDate checks a date as YYYY-MM-DD: a year of 1 to 4 digits (any number with
// a sign), a month and a day of 1 or 2 digits, each number after optional whitespace.
func validDate(value string) bool {
	rest := value
	number := func(minDigits, maxDigits int, signed bool) (int, bool) {
		rest = strings.TrimLeftFunc(rest, unicode.IsSpace)
		negative := false
		if signed && rest != "" && (rest[0] == '+' || rest[0] == '-') {
			negative = rest[0] == '-'
			rest = rest[1:]
			maxDigits = 1 << 30
		}
		digits := 0
		for digits < len(rest) && digits < maxDigits && '0' <= rest[digits] && rest[digits] <= '9' {
			digits++
		}
		if digits < minDigits || digits > 9 {
			return 0, false
		}
		n, _ := strconv.Atoi(rest[:digits])
		rest = rest[digits:]
		if negative {
			n = -n
		}
		return n, true
	}
	literal := func() bool {
		if rest == "" || rest[0] != '-' {
			return false
		}
		rest = rest[1:]
		return true
	}
	year, ok := number(1, 4, true)
	if !ok || !literal() {
		return false
	}
	month, ok := number(1, 2, false)
	if !ok || !literal() {
		return false
	}
	day, ok := number(1, 2, false)
	if !ok || rest != "" || month < 1 || month > 12 || day < 1 {
		return false
	}
	return time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC).Day() == day
}

// validURL: an http or https URL with a host, of at most maxURLBytes and without whitespace (as
// URL parsing checks it, as near as net/url gets).
func validURL(text string) bool {
	if len(text) > maxURLBytes || strings.IndexFunc(text, unicode.IsSpace) >= 0 {
		return false
	}
	parsed, err := url.Parse(text)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return false
	}
	if port := parsed.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n > 65535 {
			return false
		}
	}
	return true
}
