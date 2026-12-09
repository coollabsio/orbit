package tokenapi

// Time logged on tasks of the token's approved projects.

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// TimeEntries is the time logged on a task, with its totals.
func (a *Authorized) TimeEntries(ctx context.Context, taskRef string) (tasks.TaskTimeEntries, error) {
	var none tasks.TaskTimeEntries
	if err := a.need(apitokens.TasksRead); err != nil {
		return none, err
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return none, err
	}
	p := a.principal
	entries, err := a.granted().TimeEntries(ctx, p.WorkspaceID, task.ID, p.ActorID)
	return entries, taskErr(err)
}

// LogTime logs time on a task. A service account is nobody's time: its token must name the member.
func (a *Authorized) LogTime(ctx context.Context, taskRef string, entry tasks.NewTimeEntry) (tasks.TimeEntryRecord, error) {
	var none tasks.TimeEntryRecord
	if err := a.need(apitokens.TasksWrite); err != nil {
		return none, err
	}
	if a.principal.ServiceAccount != nil && entry.UserID == nil {
		return none, invalid("A service-account token must name the member in user_id")
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return none, err
	}
	p := a.principal
	record, err := a.granted().CreateTimeEntry(ctx, p.WorkspaceID, task.ID, p.ActorID, entry, a.requestID, timestamp.Now())
	return record, taskErr(err)
}

func (a *Authorized) UpdateTimeEntry(ctx context.Context, entryID id.ID, changes tasks.TimeEntryChanges, expectedVersion *uint64) (tasks.TimeEntryRecord, error) {
	var none tasks.TimeEntryRecord
	if err := a.need(apitokens.TasksWrite); err != nil {
		return none, err
	}
	p := a.principal
	record, err := a.granted().UpdateTimeEntry(ctx, p.WorkspaceID, entryID, p.ActorID, changes, expectedVersion,
		a.requestID, timestamp.Now())
	return record, taskErr(err)
}

func (a *Authorized) DeleteTimeEntry(ctx context.Context, entryID id.ID) error {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return err
	}
	p := a.principal
	return taskErr(a.granted().DeleteTimeEntry(ctx, p.WorkspaceID, entryID, p.ActorID, a.requestID, timestamp.Now()))
}
