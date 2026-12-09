package tasks

// The field functions that the importers call (Asana custom fields, the
// Orbit import's fields and values, time tracking for imported time entries).

import (
	"context"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// ImportedOption is an option of a field that an import brings: a trimmed name of 1 to 100 characters and a
// #rrggbb color (the importer checks both).
type ImportedOption struct {
	Name  string
	Color string
}

// maxNameSuffix: suffixes " (2)" to " (N)" an imported field may take when its name is taken by a field of
// another kind.
const maxNameSuffix = 50

// ImportTaskField is import_task_field: the gallery field an import uses for a source field. linked (the field an
// earlier import made) when it still exists with the same kind, else the field with the same name
// (case-insensitive) and kind, else a new field named name, or "name (2)", "name (3)", … when a field of another
// kind holds the name. Options the field lacks (by name, case-insensitive) are appended up to MaxOptions. ok is
// false when the gallery is full or no free name was found. One short write transaction.
func (s *Store) ImportTaskField(ctx context.Context, workspaceID, actorID id.ID, linked *id.ID, name string,
	kind TaskFieldKind, options []ImportedOption, requestID string, now timestamp.Millis) (TaskFieldRecord, bool, error) {
	if !kind.HasOptions() {
		options = nil
	}
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return TaskFieldRecord{}, false, err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return TaskFieldRecord{}, false, err
	}
	if actor.IsGuest() {
		return TaskFieldRecord{}, false, ErrForbidden
	}
	type galleryField struct{ id, name, kind string }
	rows, err := tx.QueryContext(ctx, "SELECT id, name, kind FROM task_fields WHERE workspace_id = $1", workspaceID)
	if err != nil {
		return TaskFieldRecord{}, false, err
	}
	var gallery []galleryField
	for rows.Next() {
		var f galleryField
		if err := rows.Scan(&f.id, &f.name, &f.kind); err != nil {
			rows.Close()
			return TaskFieldRecord{}, false, err
		}
		gallery = append(gallery, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return TaskFieldRecord{}, false, err
	}
	existing := ""
	find := func(match func(galleryField) bool) string {
		for _, f := range gallery {
			if f.kind == string(kind) && match(f) {
				return f.id
			}
		}
		return ""
	}
	if kind == FieldTimeTracking {
		// The workspace's only one, whatever its name.
		existing = find(func(galleryField) bool { return true })
	} else {
		if linked != nil {
			existing = find(func(f galleryField) bool { return f.id == linked.String() })
		}
		if existing == "" {
			existing = find(func(f galleryField) bool { return strings.ToLower(f.name) == strings.ToLower(name) })
		}
	}
	var fieldID id.ID
	if existing != "" {
		if fieldID, err = id.Parse(existing); err != nil {
			return TaskFieldRecord{}, false, err
		}
		current, err := fieldInTx(ctx, tx, workspaceID, fieldID, actor)
		if err != nil {
			return TaskFieldRecord{}, false, err
		}
		merged := append([]TaskFieldOption{}, current.Options...)
		for _, option := range options {
			if len(merged) >= MaxOptions {
				break
			}
			known := false
			for _, m := range merged {
				if strings.ToLower(m.Name) == strings.ToLower(option.Name) {
					known = true
					break
				}
			}
			if !known {
				merged = append(merged, TaskFieldOption{ID: id.New().String(), Name: option.Name, Color: option.Color})
			}
		}
		if len(merged) != len(current.Options) {
			if _, err := tx.ExecContext(ctx, "UPDATE task_fields SET options_json = $1, version = version + 1, updated_at = $2 "+
				"WHERE id = $3 AND workspace_id = $4", optionsJSON(merged), now, fieldID, workspaceID); err != nil {
				return TaskFieldRecord{}, false, err
			}
			if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task_field.updated", "task_field", fieldID, requestID,
				nil, now); err != nil {
				return TaskFieldRecord{}, false, err
			}
		}
	} else {
		if len(gallery) >= MaxFields {
			return TaskFieldRecord{}, false, nil
		}
		taken := map[string]bool{}
		for _, f := range gallery {
			taken[strings.ToLower(f.name)] = true
		}
		free := ""
		if !taken[strings.ToLower(name)] {
			free = name
		}
		for number := 2; free == "" && number <= maxNameSuffix; number++ {
			suffix := " (" + strconv.Itoa(number) + ")"
			base := takeChars(name, 100-utf8.RuneCountInString(suffix))
			candidate := strings.TrimRightFunc(base, isRustWhitespace) + suffix
			if !taken[strings.ToLower(candidate)] {
				free = candidate
			}
		}
		if free == "" {
			return TaskFieldRecord{}, false, nil
		}
		inputs := []TaskFieldOptionInput{}
		for i, option := range options {
			if i >= MaxOptions {
				break
			}
			inputs = append(inputs, TaskFieldOptionInput{Name: option.Name, Color: option.Color})
		}
		checked, err := CheckedOptions(kind, inputs, nil)
		if err != nil {
			return TaskFieldRecord{}, false, err
		}
		fieldID = id.New()
		if _, err := tx.ExecContext(ctx, "INSERT INTO task_fields (id, workspace_id, name, kind, options_json, created_by, "+
			"version, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, 0, $7, $8)",
			fieldID, workspaceID, free, string(kind), optionsJSON(checked), actorID, now, now); err != nil {
			return TaskFieldRecord{}, false, err
		}
		if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task_field.created", "task_field", fieldID, requestID,
			nil, now); err != nil {
			return TaskFieldRecord{}, false, err
		}
	}
	record, err := fieldInTx(ctx, tx, workspaceID, fieldID, actor)
	if err != nil {
		return TaskFieldRecord{}, false, err
	}
	return record, true, tx.Commit()
}

func takeChars(value string, n int) string {
	for i := range value {
		if n == 0 {
			return value[:i]
		}
		n--
	}
	return value
}

// isRustWhitespace reports Unicode White_Space, which the trailing trim of a field name uses.
func isRustWhitespace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0x85, 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// TurnOnTimeTracking is turn_on_time_tracking: adds the workspace's time tracking field to the project (for
// imported time entries and the development seed), after creating the field when the workspace has none. Does
// nothing more when it is on already, or when the gallery is full.
func (s *Store) TurnOnTimeTracking(ctx context.Context, workspaceID, projectID, actorID id.ID, requestID string,
	now timestamp.Millis) error {
	field, ok, err := s.ImportTaskField(ctx, workspaceID, actorID, nil, "Time tracking", FieldTimeTracking, nil,
		requestID, now)
	if err != nil || !ok {
		return err
	}
	return s.ImportProjectTaskFields(ctx, workspaceID, projectID, []id.ID{field.ID})
}

// ImportProjectTaskFields is import_project_task_fields: appends the gallery fields among fieldIDs that the
// project does not show yet, in order, after its own (an import never reorders or removes a project's fields).
func (s *Store) ImportProjectTaskFields(ctx context.Context, workspaceID, projectID id.ID, fieldIDs []id.ID) error {
	if len(fieldIDs) == 0 {
		return nil
	}
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT project_task_fields.field_id FROM project_task_fields "+
		"JOIN projects ON projects.id = project_task_fields.project_id "+
		"WHERE project_task_fields.project_id = $1 AND projects.workspace_id = $2", projectID, workspaceID)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for rows.Next() {
		var fieldID string
		if err := rows.Scan(&fieldID); err != nil {
			rows.Close()
			return err
		}
		seen[fieldID] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var position *int64
	if err := tx.QueryRowContext(ctx, "SELECT MAX(position) FROM project_task_fields WHERE project_id = $1",
		projectID).Scan(&position); err != nil {
		return err
	}
	var added []id.ID
	for _, fieldID := range fieldIDs {
		if len(added) >= MaxFields {
			break
		}
		if !seen[fieldID.String()] {
			seen[fieldID.String()] = true
			added = append(added, fieldID)
		}
	}
	if len(added) == 0 {
		return nil
	}
	start := int64(0)
	if position != nil {
		start = *position + 1
	}
	// Only fields of this workspace, in a project of this workspace.
	insert := db.NewSqlBuilder("INSERT INTO project_task_fields (project_id, field_id, position) " +
		"SELECT projects.id, task_fields.id, added.position FROM (")
	for offset, fieldID := range added {
		if offset == 0 {
			insert.Push("SELECT ")
		} else {
			insert.Push(" UNION ALL SELECT ")
		}
		insert.Push("CAST(").PushBind(fieldID.String()).Push(" AS TEXT) AS field_id, CAST(")
		insert.PushBind(start + int64(offset)).Push(" AS BIGINT) AS position")
	}
	insert.Push(") added JOIN task_fields ON task_fields.id = added.field_id AND task_fields.workspace_id = ")
	insert.PushBind(workspaceID.String())
	insert.Push(" JOIN projects ON projects.id = ").PushBind(projectID.String())
	insert.Push(" AND projects.workspace_id = ").PushBind(workspaceID.String())
	// WHERE keeps SQLite from reading ON CONFLICT as part of the join.
	insert.Push(" WHERE 1 = 1 ON CONFLICT (project_id, field_id) DO NOTHING")
	if _, err := tx.ExecContext(ctx, insert.SQL(), insert.Args()...); err != nil {
		return err
	}
	return tx.Commit()
}

// ImportedFieldValue is one (field, value) pair of ImportTaskFieldValues; Value is already checked with
// CheckedValue against its field.
type ImportedFieldValue struct {
	FieldID id.ID
	Value   any
}

// ImportTaskFieldValues stores an imported task's values; a value the task already
// has stays. At most MaxFields values, in one statement.
func (s *Store) ImportTaskFieldValues(ctx context.Context, workspaceID, taskID id.ID, values []ImportedFieldValue,
	now timestamp.Millis) error {
	if len(values) > MaxFields {
		values = values[:MaxFields]
	}
	if len(values) == 0 {
		return nil
	}
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Only fields of this workspace, for a task of this workspace.
	insert := db.NewSqlBuilder("INSERT INTO task_field_values (task_id, field_id, value_json, updated_at) " +
		"SELECT tasks.id, task_fields.id, added.value_json, added.updated_at FROM (")
	for offset, value := range values {
		if offset == 0 {
			insert.Push("SELECT ")
		} else {
			insert.Push(" UNION ALL SELECT ")
		}
		encoded, err := jsonx.Marshal(value.Value)
		if err != nil {
			return err
		}
		insert.Push("CAST(").PushBind(value.FieldID.String()).Push(" AS TEXT) AS field_id, CAST(")
		insert.PushBind(string(encoded)).Push(" AS TEXT) AS value_json, CAST(")
		insert.PushBind(now.Int64()).Push(" AS BIGINT) AS updated_at")
	}
	insert.Push(") added JOIN task_fields ON task_fields.id = added.field_id AND task_fields.workspace_id = ")
	insert.PushBind(workspaceID.String())
	insert.Push(" JOIN tasks ON tasks.id = ").PushBind(taskID.String())
	insert.Push(" AND tasks.workspace_id = ").PushBind(workspaceID.String())
	insert.Push(" WHERE 1 = 1 ON CONFLICT (task_id, field_id) DO NOTHING")
	if _, err := tx.ExecContext(ctx, insert.SQL(), insert.Args()...); err != nil {
		return err
	}
	return tx.Commit()
}
