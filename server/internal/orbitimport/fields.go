package orbitimport

// Custom task fields of a full import: the gallery (before the projects), each project's
// field list, and every task's values.
//
// A source field becomes the field an earlier import of it made, else this workspace's field with the same name
// (case-insensitive) and kind, whose missing options are appended, else a new field; a name that a field of another
// kind holds gets a suffix (`Name (2)`). Options map by name (case-insensitive), so values keep pointing at the
// same choices whatever ids the archive used. The archive is untrusted: at most tasks.MaxFields fields and
// tasks.MaxOptions options each, names trimmed and capped, unknown kinds skipped, and every value checked against
// its field as the API checks it (a value that fails is left out).

import (
	"context"
	"log/slog"
	"strings"

	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// fieldTarget is this workspace's side of one source field.
type fieldTarget struct {
	id      id.ID
	kind    tasks.TaskFieldKind
	options []tasks.TaskFieldOption
	// optionIDs is source option id → option id here.
	optionIDs map[string]string
}

// fieldMap is source field id → its field here.
type fieldMap map[string]fieldTarget

// kindOf is the field's kind, false for a kind this server does not know.
func kindOf(field *TaskField) (tasks.TaskFieldKind, bool) {
	switch kind := tasks.TaskFieldKind(field.Kind); kind {
	case tasks.FieldText, tasks.FieldNumber, tasks.FieldDate, tasks.FieldSelect, tasks.FieldMultiSelect,
		tasks.FieldCheckbox, tasks.FieldURL, tasks.FieldTimeTracking:
		return kind, true
	}
	return "", false
}

func fieldName(field *TaskField) string {
	return taskimport.TrimSpace(notion.Clamp(taskimport.TrimSpace(field.Name), 100, 400))
}

// sourceOption is a checked option with the source id it had.
type sourceOption struct {
	sourceID string
	option   tasks.ImportedOption
}

// checkedOptions are the source options as the gallery accepts them: trimmed names of 1 to 100 characters, unique
// without case, #rrggbb colors (else a palette color), at most tasks.MaxOptions.
func checkedOptions(field *TaskField) []sourceOption {
	names := map[string]bool{}
	var options []sourceOption
	for _, option := range field.Options {
		if len(options) >= tasks.MaxOptions {
			break
		}
		name := taskimport.TrimSpace(notion.Clamp(taskimport.TrimSpace(option.Name), 100, 400))
		if name == "" || names[strings.ToLower(name)] {
			continue
		}
		names[strings.ToLower(name)] = true
		color := asciiLower(option.Color)
		if !isHexColor(color) {
			color = taskimport.LabelColors[len(options)%len(taskimport.LabelColors)]
		}
		options = append(options, sourceOption{option.ID, tasks.ImportedOption{Name: name, Color: color}})
	}
	return options
}

// asciiLower is to_ascii_lowercase.
func asciiLower(value string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, value)
}

// importFields imports the gallery of a full import that selected a project. Runs on every attempt; each field is
// linked, so a later attempt finds it again.
func (s *Service) importFields(ctx context.Context, r *run, workspace *Workspace) error {
	if !r.full() || len(r.selection.ProjectIDs) == 0 {
		return nil
	}
	seen := map[string]bool{}
	for index := range min(len(workspace.TaskFields), tasks.MaxFields) {
		field := &workspace.TaskFields[index]
		if field.ID == "" || seen[field.ID] {
			continue
		}
		seen[field.ID] = true
		kind, known := kindOf(field)
		name := fieldName(field)
		if !known || name == "" {
			continue
		}
		var options []tasks.ImportedOption
		for _, option := range checkedOptions(field) {
			options = append(options, option.option)
		}
		linked, err := s.linked(ctx, r, "task_field", field.ID)
		if err != nil {
			return err
		}
		record, ok, err := s.tasks.ImportTaskField(ctx, r.workspaceID, r.userID, linked, name, kind, options,
			r.requestID, timestamp.Now())
		switch {
		case err != nil:
			if failure := taskimport.FailureOf(err); failure.Kind == taskimport.Transient {
				return failure
			}
			slog.Warn("Orbit import: task field refused", "import_id", r.importID.String(), "error", err)
		case ok:
			if err := s.recordLink(ctx, r, "task_field", field.ID, record.ID); err != nil {
				return err
			}
		default:
			slog.Warn("Orbit import: task field left out (gallery full or name taken)",
				"import_id", r.importID.String())
		}
	}
	return nil
}

// fieldMapOf is the imported fields, from the links and this workspace's gallery.
func (s *Service) fieldMapOf(ctx context.Context, r *run, workspace *Workspace) (fieldMap, error) {
	fields := fieldMap{}
	if !r.full() {
		return fields, nil
	}
	records, err := s.tasks.TaskFields(ctx, r.workspaceID, r.userID)
	if err != nil {
		return nil, err
	}
	gallery := map[id.ID]tasks.TaskFieldRecord{}
	for _, record := range records {
		gallery[record.ID] = record
	}
	for index := range min(len(workspace.TaskFields), tasks.MaxFields) {
		field := &workspace.TaskFields[index]
		linked, err := s.linked(ctx, r, "task_field", field.ID)
		if err != nil {
			return nil, err
		}
		if linked == nil {
			continue
		}
		record, ok := gallery[*linked]
		if !ok {
			continue
		}
		byName := map[string]string{}
		for _, option := range record.Options {
			byName[strings.ToLower(option.Name)] = option.ID
		}
		optionIDs := map[string]string{}
		for _, option := range checkedOptions(field) {
			if found, ok := byName[strings.ToLower(option.option.Name)]; ok {
				optionIDs[option.sourceID] = found
			}
		}
		fields[field.ID] = fieldTarget{id: *linked, kind: record.Kind, options: record.Options, optionIDs: optionIDs}
	}
	return fields, nil
}

// importProjectFields appends the project's source fields to the fields the project shows here.
func (s *Service) importProjectFields(ctx context.Context, r *run, project *Project, projectID id.ID,
	fields fieldMap) error {
	var ids []id.ID
	for _, source := range project.Fields {
		if target, ok := fields[source]; ok {
			ids = append(ids, target.id)
		}
	}
	return s.tasks.ImportProjectTaskFields(ctx, r.workspaceID, projectID, ids)
}

// mappedValue is the value to store here for a source value, false to leave it out.
func mappedValue(target fieldTarget, value any) (any, bool) {
	option := func(raw any) (any, bool) {
		text, isText := raw.(string)
		if !isText {
			return nil, false
		}
		mapped, ok := target.optionIDs[text]
		return mapped, ok
	}
	switch list, isList := value.([]any); {
	case target.kind == tasks.FieldSelect:
		mapped, ok := option(value)
		if !ok {
			return nil, false
		}
		value = mapped
	case target.kind == tasks.FieldMultiSelect && isList:
		mapped := []any{}
		for _, raw := range list[:min(len(list), tasks.MaxOptions)] {
			if id, ok := option(raw); ok {
				mapped = append(mapped, id)
			}
		}
		value = mapped
	}
	stored, ok, err := tasks.CheckedValue(target.kind, target.options, value)
	if err != nil || !ok {
		return nil, false
	}
	return stored, true
}

// importValues stores the task's values of imported fields; values it already has stay.
func (s *Service) importValues(ctx context.Context, r *run, taskID id.ID, task *Task, fields fieldMap) error {
	seen := map[id.ID]bool{}
	var values []tasks.ImportedFieldValue
	for index := range min(len(task.FieldValues), tasks.MaxFields) {
		value := task.FieldValues[index]
		target, ok := fields[value.FieldID]
		if !ok {
			continue
		}
		mapped, ok := mappedValue(target, value.Value)
		if !ok || seen[target.id] {
			continue
		}
		seen[target.id] = true
		values = append(values, tasks.ImportedFieldValue{FieldID: target.id, Value: mapped})
	}
	return s.tasks.ImportTaskFieldValues(ctx, r.workspaceID, taskID, values, timestamp.Now())
}
