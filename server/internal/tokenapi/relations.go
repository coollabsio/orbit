package tokenapi

// Blocks and related links between tasks of the token's approved projects. Duplicates
// are a task update (DuplicateOfID).

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// Relations is the relations of a task whose other task is in an approved project.
func (a *Authorized) Relations(ctx context.Context, taskRef string) ([]tasks.TaskRelationRecord, error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return nil, err
	}
	return a.visibleRelations(ctx, taskRef)
}

func (a *Authorized) visibleRelations(ctx context.Context, taskRef string) ([]tasks.TaskRelationRecord, error) {
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return nil, err
	}
	p := a.principal
	relations, err := a.api.tasks.TaskRelations(ctx, p.WorkspaceID, task.ID, p.ActorID)
	if err != nil {
		return nil, taskErr(err)
	}
	out := []tasks.TaskRelationRecord{}
	for _, relation := range relations {
		if a.approved(relation.Task.ProjectID) {
			out = append(out, relation)
		}
	}
	return out, nil
}

// AddRelation links two tasks of approved projects; an existing link between them is replaced.
func (a *Authorized) AddRelation(ctx context.Context, taskRef string, kind tasks.NewTaskRelationType, otherRef string) (tasks.TaskRelationRecord, error) {
	var none tasks.TaskRelationRecord
	if err := a.need(apitokens.TasksWrite); err != nil {
		return none, err
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return none, err
	}
	other, err := a.task(ctx, otherRef)
	if err != nil {
		return none, taskErr(&tasks.InvalidError{Field: "task_id"})
	}
	p := a.principal
	relation, err := a.api.tasks.AddTaskRelation(ctx, p.WorkspaceID, task.ID, p.ActorID, kind, other.ID, a.requestID,
		timestamp.Now())
	return relation, taskErr(err)
}

// RemoveRelation removes a relation; removing a duplicate relation unmarks the duplicate.
func (a *Authorized) RemoveRelation(ctx context.Context, taskRef string, relationID id.ID) error {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return err
	}
	relations, err := a.visibleRelations(ctx, taskRef)
	if err != nil {
		return err
	}
	found := false
	for _, relation := range relations {
		found = found || relation.ID == relationID
	}
	if !found {
		return ErrNotAvailable
	}
	taskID, err := a.taskID(ctx, taskRef)
	if err != nil {
		return err
	}
	p := a.principal
	return taskErr(a.api.tasks.RemoveTaskRelation(ctx, p.WorkspaceID, taskID, relationID, p.ActorID, a.requestID,
		timestamp.Now()))
}
