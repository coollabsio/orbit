package tokenapi

import (
	"context"
	"errors"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// Custom task fields (#87): the workspace's field gallery, the fields each project shows, and
// the tasks' values.
//
// The gallery is workspace data: every token with tasks:read lists all of it, also one limited to some projects.
// project_count then counts only the approved projects. A project's fields and a task's values follow the grant.
// Adding a field changes no project, so any tasks:write token may. Changing or deleting one changes the values in
// every project that shows it, so it needs a token for all projects.

const (
	fieldNameDetail = "A field name has 1 to 100 characters"
	// ValueDetail is VALUE_DETAIL.
	ValueDetail = "value does not fit the field's kind: a string for text and url " +
		"(http or https, up to 2,048 bytes), a number for number (up to 1e15), YYYY-MM-DD for date, " +
		"an option id of the field for select, a list of option ids for multi_select, true for " +
		"checkbox; null clears any value"
	optionsDetail = "options are only for select and multi_select fields: up to 100, " +
		"each with a unique name of 1 to 100 characters and a #rrggbb color"
	fieldIDsDetail     = "field_ids must be distinct field ids of the workspace's gallery, at most 200"
	notShownDetail     = "field_id must be a field that the task's project shows (see its project's fields)"
	manageDetail       = "Only the field's creator or a workspace owner or admin may change or delete it"
	guestDetail        = "Guests cannot add task fields"
	projectFieldDetail = "Setting a project's fields needs a member who may manage the project"
	allProjectsDetail  = "Changing or deleting a gallery field changes the values of " +
		"every project that shows it, so it needs a token for all projects"
)

// TaskFields is the gallery, by name. project_count counts approved projects only.
func (a *Authorized) TaskFields(ctx context.Context) ([]tasks.TaskFieldRecord, error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return nil, err
	}
	fields, err := a.api.tasks.TaskFields(ctx, a.principal.WorkspaceID, a.principal.ActorID)
	if err != nil {
		return nil, taskErr(err)
	}
	return a.withApprovedCounts(ctx, fields)
}

func (a *Authorized) CreateTaskField(ctx context.Context, name string, kind tasks.TaskFieldKind,
	options []tasks.TaskFieldOptionInput) (tasks.TaskFieldRecord, error) {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return tasks.TaskFieldRecord{}, err
	}
	name, err := validName(name, 100, fieldNameDetail)
	if err != nil {
		return tasks.TaskFieldRecord{}, err
	}
	field, err := a.granted().CreateTaskField(ctx, a.principal.WorkspaceID, a.principal.ActorID, name, kind, options, a.requestID,
		timestamp.Now())
	if errors.Is(err, tasks.ErrForbidden) {
		return tasks.TaskFieldRecord{}, &ForbiddenError{Message: guestDetail}
	}
	if err != nil {
		return tasks.TaskFieldRecord{}, fieldError(err)
	}
	return a.withApprovedCount(ctx, field)
}

// UpdateTaskField renames the field or replaces its options (send an option's id to keep it).
func (a *Authorized) UpdateTaskField(ctx context.Context, fieldID id.ID, expectedVersion uint64, name *string,
	options *[]tasks.TaskFieldOptionInput) (tasks.TaskFieldRecord, error) {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return tasks.TaskFieldRecord{}, err
	}
	if err := a.allProjectsForGallery(); err != nil {
		return tasks.TaskFieldRecord{}, err
	}
	if name != nil {
		checked, err := validName(*name, 100, fieldNameDetail)
		if err != nil {
			return tasks.TaskFieldRecord{}, err
		}
		name = &checked
	}
	field, err := a.granted().UpdateTaskField(ctx, a.principal.WorkspaceID, fieldID, a.principal.ActorID, name, options,
		expectedVersion, a.requestID, timestamp.Now())
	if err != nil {
		return tasks.TaskFieldRecord{}, fieldError(err)
	}
	return a.withApprovedCount(ctx, field)
}

// DeleteTaskField deletes the field and every task's value of it.
func (a *Authorized) DeleteTaskField(ctx context.Context, fieldID id.ID, expectedVersion uint64) error {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return err
	}
	if err := a.allProjectsForGallery(); err != nil {
		return err
	}
	err := a.granted().DeleteTaskField(ctx, a.principal.WorkspaceID, fieldID, a.principal.ActorID, expectedVersion, a.requestID,
		timestamp.Now())
	if err != nil {
		return fieldError(err)
	}
	return nil
}

// ProjectTaskFields is the fields an approved project shows, in its order.
func (a *Authorized) ProjectTaskFields(ctx context.Context, projectID id.ID) ([]tasks.TaskFieldRecord, error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return nil, err
	}
	if !a.approved(projectID) {
		return nil, ErrNotAvailable
	}
	fields, err := a.api.tasks.ProjectTaskFields(ctx, a.principal.WorkspaceID, projectID, a.principal.ActorID)
	if err != nil {
		return nil, taskErr(err)
	}
	return a.withApprovedCounts(ctx, fields)
}

// SetProjectTaskFields sets the fields an approved project shows and their order. Values of a removed field stay.
func (a *Authorized) SetProjectTaskFields(ctx context.Context, projectID id.ID, fieldIDs []id.ID) (
	[]tasks.TaskFieldRecord, error) {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return nil, err
	}
	if !a.approved(projectID) {
		return nil, ErrNotAvailable
	}
	fields, err := a.granted().SetProjectTaskFields(ctx, a.principal.WorkspaceID, projectID, a.principal.ActorID, fieldIDs,
		a.requestID, timestamp.Now())
	if errors.Is(err, tasks.ErrForbidden) {
		return nil, &ForbiddenError{Message: projectFieldDetail}
	}
	if err != nil {
		return nil, fieldError(err)
	}
	return a.withApprovedCounts(ctx, fields)
}

// TaskFieldValues is the task's values of every gallery field, also of fields its project does not show.
func (a *Authorized) TaskFieldValues(ctx context.Context, taskRef string) ([]tasks.TaskFieldValue, error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return nil, err
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return nil, err
	}
	values, err := a.api.tasks.TaskFieldValues(ctx, a.principal.WorkspaceID, task.ID, a.principal.ActorID)
	if err != nil {
		return nil, taskErr(err)
	}
	return values, nil
}

// SetTaskFieldValue sets (with nil, clears) the task's value of a field that its project shows; returns all the
// task's values. value is a JSON value as doc.Parse reads it.
func (a *Authorized) SetTaskFieldValue(ctx context.Context, taskRef string, fieldID id.ID, value any) (
	[]tasks.TaskFieldValue, error) {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return nil, err
	}
	// The task (and so its project) must be approved; the repository checks the rest.
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return nil, err
	}
	values, err := a.granted().SetTaskFieldValue(ctx, a.principal.WorkspaceID, task.ID, fieldID, a.principal.ActorID, value,
		a.requestID, timestamp.Now())
	if errors.Is(err, tasks.ErrNotFound) {
		// The task was found above: the field is missing or its project does not show it.
		return nil, invalid(notShownDetail)
	}
	if err != nil {
		return nil, fieldError(err)
	}
	return values, nil
}

// ValueFields is the gallery, to name the fields of values the caller read or wrote; empty for a credential
// without tasks:read.
func (a *Authorized) ValueFields(ctx context.Context) ([]tasks.TaskFieldRecord, error) {
	if !a.principal.Allows(apitokens.TasksRead) {
		return []tasks.TaskFieldRecord{}, nil
	}
	fields, err := a.api.tasks.TaskFields(ctx, a.principal.WorkspaceID, a.principal.ActorID)
	if err != nil {
		return nil, taskErr(err)
	}
	return fields, nil
}

func (a *Authorized) allProjectsForGallery() error {
	if a.principal.AllProjects {
		return nil
	}
	return &ForbiddenError{Message: allProjectsDetail}
}

func (a *Authorized) withApprovedCount(ctx context.Context, field tasks.TaskFieldRecord) (tasks.TaskFieldRecord,
	error) {
	fields, err := a.withApprovedCounts(ctx, []tasks.TaskFieldRecord{field})
	if err != nil {
		return tasks.TaskFieldRecord{}, err
	}
	return fields[0], nil
}

// withApprovedCounts is fields with project_count limited to the approved projects that show each field.
func (a *Authorized) withApprovedCounts(ctx context.Context, fields []tasks.TaskFieldRecord) (
	[]tasks.TaskFieldRecord, error) {
	approved := map[string]bool{}
	for _, projectID := range a.principal.ProjectIDs {
		approved[projectID.String()] = true
	}
	rows, err := a.api.db.Pool().QueryContext(ctx,
		"SELECT project_task_fields.field_id, project_task_fields.project_id "+
			"FROM project_task_fields JOIN task_fields ON task_fields.id = project_task_fields.field_id "+
			"WHERE task_fields.workspace_id = $1", a.principal.WorkspaceID.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int64{}
	for rows.Next() {
		var fieldID, projectID string
		if err := rows.Scan(&fieldID, &projectID); err != nil {
			return nil, err
		}
		if approved[projectID] {
			counts[fieldID]++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range fields {
		fields[i].ProjectCount = counts[fields[i].ID.String()]
	}
	return fields, nil
}

func fieldError(err error) error {
	var bad *tasks.InvalidError
	switch {
	case errors.Is(err, tasks.ErrForbidden):
		return &ForbiddenError{Message: manageDetail}
	case errors.Is(err, tasks.ErrConflict):
		return &ConflictError{Message: "The workspace already has a field with this name"}
	case errors.As(err, &bad):
		switch bad.Field {
		case "value":
			return invalid(ValueDetail)
		case "options":
			return invalid(optionsDetail)
		case "field_ids":
			return invalid(fieldIDsDetail)
		case "fields":
			return &ConflictError{Message: "The workspace has the most fields allowed (200)"}
		}
	}
	return taskErr(err)
}
