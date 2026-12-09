package tokenapi

// Project setup writes for the token's approved projects: a project's name and color, its
// statuses and its labels.

import (
	"context"
	"errors"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// defaultLabelColor is the web app's neutral label color.
const defaultLabelColor = "#95a2b3"

// StatusPatch is a status create or update; nil keeps the value.
type StatusPatch struct {
	Name        *string
	Description *string
	Color       *string
	Category    *string
	Position    *int64
}

// categoryColor is task_import::category_color.
func categoryColor(category string) string {
	switch category {
	case "completed":
		return "#4cb782"
	case "started":
		return "#f2c94c"
	case "cancelled":
		return "#95a2b3"
	}
	return "#8b8f98"
}

// UpdateProject renames or recolors an approved project; nil keeps the value.
func (a *Authorized) UpdateProject(ctx context.Context, projectID id.ID, expectedVersion uint64, name, color *string) (tasks.ProjectRecord, error) {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return tasks.ProjectRecord{}, err
	}
	p := a.principal
	projects, err := a.api.tasks.ApprovedProjects(ctx, p.WorkspaceID, p.ActorID, p.ProjectIDs)
	if err != nil {
		return tasks.ProjectRecord{}, taskErr(err)
	}
	var current *tasks.ProjectRecord
	for i := range projects {
		if projects[i].ID == projectID {
			current = &projects[i]
		}
	}
	if current == nil {
		return tasks.ProjectRecord{}, ErrNotAvailable
	}
	newName := current.Name
	if name != nil {
		if newName, err = validName(*name, 200, "Invalid project name"); err != nil {
			return tasks.ProjectRecord{}, err
		}
	}
	newColor, err := validColor(color, current.Color)
	if err != nil {
		return tasks.ProjectRecord{}, err
	}
	project, err := a.granted().UpdateProject(ctx, p.WorkspaceID, projectID, p.ActorID, newName, current.Key, newColor,
		tasks.ProjectChanges{}, expectedVersion, a.requestID, timestamp.Now())
	return project, taskErr(err)
}

// CreateStatus adds a status to an approved project; its color follows the category when unset.
func (a *Authorized) CreateStatus(ctx context.Context, projectID id.ID, status StatusPatch) (tasks.StatusRecord, error) {
	var none tasks.StatusRecord
	if err := a.need(apitokens.TasksWrite); err != nil {
		return none, err
	}
	if !a.approved(projectID) {
		return none, ErrNotAvailable
	}
	name, err := validName(deref(status.Name), 200, "Invalid status name")
	if err != nil {
		return none, err
	}
	category, err := validCategory(deref(status.Category))
	if err != nil {
		return none, err
	}
	color, err := validColor(status.Color, categoryColor(category))
	if err != nil {
		return none, err
	}
	description, err := validDescription(deref(status.Description))
	if err != nil {
		return none, err
	}
	p := a.principal
	record, err := a.granted().CreateStatus(ctx, p.WorkspaceID, projectID, p.ActorID, name, description, color, category,
		status.Position, a.requestID, timestamp.Now())
	return record, taskErr(err)
}

// UpdateStatus changes a status of an approved project; nil keeps the value. A status cannot become or stop
// being the Duplicate status.
func (a *Authorized) UpdateStatus(ctx context.Context, projectID, statusID id.ID, expectedVersion uint64, patch StatusPatch) (tasks.StatusRecord, error) {
	var none tasks.StatusRecord
	if err := a.need(apitokens.TasksWrite); err != nil {
		return none, err
	}
	if !a.approved(projectID) {
		return none, ErrNotAvailable
	}
	p := a.principal
	current, err := a.api.tasks.Status(ctx, p.WorkspaceID, projectID, statusID)
	if err != nil {
		return none, taskErr(err)
	}
	name := current.Name
	if patch.Name != nil {
		if name, err = validName(*patch.Name, 200, "Invalid status name"); err != nil {
			return none, err
		}
	}
	category := current.Category
	if patch.Category != nil {
		if category, err = validCategory(*patch.Category); err != nil {
			return none, err
		}
	}
	var description *string
	if patch.Description != nil {
		checked, err := validDescription(*patch.Description)
		if err != nil {
			return none, err
		}
		description = &checked
	}
	color, err := validColor(patch.Color, current.Color)
	if err != nil {
		return none, err
	}
	position := current.Position
	if patch.Position != nil {
		position = *patch.Position
	}
	record, err := a.granted().UpdateStatus(ctx, p.WorkspaceID, projectID, statusID, p.ActorID, name, description, color,
		category, position, expectedVersion, a.requestID, timestamp.Now())
	return record, taskErr(err)
}

func (a *Authorized) CreateLabel(ctx context.Context, projectID id.ID, name string, color *string) (tasks.LabelRecord, error) {
	var none tasks.LabelRecord
	if err := a.need(apitokens.TasksWrite); err != nil {
		return none, err
	}
	if !a.approved(projectID) {
		return none, ErrNotAvailable
	}
	name, err := validName(name, 100, "Invalid label name")
	if err != nil {
		return none, err
	}
	checked, err := validColor(color, defaultLabelColor)
	if err != nil {
		return none, err
	}
	p := a.principal
	label, err := a.granted().CreateLabel(ctx, p.WorkspaceID, projectID, p.ActorID, name, checked, a.requestID, timestamp.Now())
	return label, labelConflict(err)
}

// UpdateLabel renames or recolors a label of an approved project; nil keeps the value.
func (a *Authorized) UpdateLabel(ctx context.Context, projectID, labelID id.ID, expectedVersion uint64, name, color *string) (tasks.LabelRecord, error) {
	var none tasks.LabelRecord
	if err := a.need(apitokens.TasksWrite); err != nil {
		return none, err
	}
	if !a.approved(projectID) {
		return none, ErrNotAvailable
	}
	p := a.principal
	current, err := a.api.tasks.Label(ctx, p.WorkspaceID, projectID, labelID)
	if err != nil {
		return none, taskErr(err)
	}
	newName := current.Name
	if name != nil {
		if newName, err = validName(*name, 100, "Invalid label name"); err != nil {
			return none, err
		}
	}
	checked, err := validColor(color, current.Color)
	if err != nil {
		return none, err
	}
	label, err := a.granted().UpdateLabel(ctx, p.WorkspaceID, projectID, labelID, p.ActorID, newName, checked,
		expectedVersion, a.requestID, timestamp.Now())
	return label, labelConflict(err)
}

// validCategory: the categories a client can give a status; Orbit makes the Duplicate status itself.
func validCategory(category string) (string, error) {
	switch category {
	case "unstarted", "started", "completed", "cancelled":
		return category, nil
	}
	return "", invalid("A status category is unstarted, started, completed or cancelled")
}

func validDescription(description string) (string, error) {
	if utf8.RuneCountInString(description) > 20_000 {
		return "", invalid("A status description has at most 20,000 characters")
	}
	return description, nil
}

func labelConflict(err error) error {
	if errors.Is(err, tasks.ErrConflict) {
		return &ConflictError{Message: "The project already has a label with this name"}
	}
	return taskErr(err)
}

func deref[T any](value *T) T {
	var zero T
	if value == nil {
		return zero
	}
	return *value
}
