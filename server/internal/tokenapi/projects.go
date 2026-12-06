package tokenapi

import (
	"context"
	"errors"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// Project lifecycle and members, task bulk writes and reorders, cycle rollover and GitHub
// links. A trashed project is in no token's project_ids, so the project trash and its restore and permanent
// delete need a credential for all projects, as creating a project does.

// maxItems is the most tasks, statuses or milestones one bulk write or reorder takes, as in the web app.
const maxItems = 100

// BulkTaskUpdate is one task of a bulk update: the task (UUID or identifier), the version read and the patch.
type BulkTaskUpdate struct {
	Task            string
	ExpectedVersion uint64
	Patch           TaskPatch
}

// BulkTasks is the tasks after a bulk write, and the parents that the sub-issue automation closed.
type BulkTasks struct {
	Items      []TaskView         `json:"items"`
	AutoClosed []tasks.AutoClosed `json:"auto_closed"`
}

// ReorderItem is one item of a reorder: a task (UUID or identifier), status or milestone, the version read and its
// new position (lower comes first).
type ReorderItem struct {
	ID              string
	ExpectedVersion uint64
	Position        int64
}

// CycleMove is what "move unfinished tasks" did: how many tasks moved, and the cycle they moved to.
type CycleMove struct {
	Moved   int64
	ToCycle CycleView
}

// BulkUpdateTasks updates up to 100 tasks of approved projects in one transaction: all or none.
func (a *Authorized) BulkUpdateTasks(ctx context.Context, items []BulkTaskUpdate) (BulkTasks, error) {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return BulkTasks{}, err
	}
	if len(items) == 0 || len(items) > maxItems {
		return BulkTasks{}, invalid("Send 1 to 100 updates")
	}
	updates := make([]tasks.TaskUpdate, 0, len(items))
	for _, item := range items {
		update, err := a.bulkUpdate(ctx, item)
		if err != nil {
			return BulkTasks{}, err
		}
		updates = append(updates, update)
	}
	ids := make([]id.ID, len(updates))
	for i, update := range updates {
		ids[i] = update.ID
	}
	if err := distinct(ids); err != nil {
		return BulkTasks{}, err
	}
	p := a.principal
	outcome, err := a.granted().BulkUpdateTasks(ctx, p.WorkspaceID, p.ActorID, updates, a.requestID, timestamp.Now())
	if err != nil {
		return BulkTasks{}, taskErr(err)
	}
	views, err := a.views(ctx, outcome.Tasks)
	if err != nil {
		return BulkTasks{}, err
	}
	autoClosed := outcome.AutoClosed
	if autoClosed == nil {
		autoClosed = []tasks.AutoClosed{}
	}
	return BulkTasks{Items: views, AutoClosed: autoClosed}, nil
}

// ReorderTasks sets the board position of up to 100 tasks of approved projects in one transaction.
func (a *Authorized) ReorderTasks(ctx context.Context, items []ReorderItem) ([]TaskView, error) {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return nil, err
	}
	items, err := reorderItems(items)
	if err != nil {
		return nil, err
	}
	moves := make([]tasks.TaskPosition, 0, len(items))
	ids := make([]id.ID, 0, len(items))
	for _, item := range items {
		task, err := a.task(ctx, item.ID)
		if err != nil {
			return nil, err
		}
		moves = append(moves, tasks.TaskPosition{ID: task.ID, ExpectedVersion: item.ExpectedVersion,
			Position: item.Position})
		ids = append(ids, task.ID)
	}
	if err := distinct(ids); err != nil {
		return nil, err
	}
	p := a.principal
	records, err := a.granted().ReorderTasks(ctx, p.WorkspaceID, p.ActorID, moves, a.requestID, timestamp.Now())
	if err != nil {
		return nil, taskErr(err)
	}
	return a.views(ctx, records)
}

// GithubLinks is the GitHub issues and pull requests linked to a task of an approved project.
func (a *Authorized) GithubLinks(ctx context.Context, taskRef string) ([]tasks.GithubLink, error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return nil, err
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return nil, err
	}
	links, err := a.api.tasks.GithubLinks(ctx, a.principal.WorkspaceID, task.ID)
	if err != nil {
		return nil, taskErr(err)
	}
	return links, nil
}

// EmptyTaskTrash deletes forever every task and project in the trash. The trash spans the whole workspace, so it
// takes a credential for all projects of a workspace owner or admin.
func (a *Authorized) EmptyTaskTrash(ctx context.Context) (tasks.TaskTrashEmptied, error) {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return tasks.TaskTrashEmptied{}, err
	}
	if err := a.allProjects("Emptying the trash needs a token for all projects"); err != nil {
		return tasks.TaskTrashEmptied{}, err
	}
	p := a.principal
	emptied, err := a.ungranted().EmptyTrash(ctx, p.WorkspaceID, p.ActorID, a.requestID, timestamp.Now())
	if errors.Is(err, tasks.ErrForbidden) {
		return tasks.TaskTrashEmptied{}, &ForbiddenError{Message: "Only workspace owners and administrators may empty the trash"}
	}
	if err != nil {
		return tasks.TaskTrashEmptied{}, taskErr(err)
	}
	return emptied, nil
}

// DeleteProject moves an approved project with its tasks to the trash for 30 days.
func (a *Authorized) DeleteProject(ctx context.Context, projectID id.ID, expectedVersion uint64) error {
	if err := a.approvedWrite(projectID); err != nil {
		return err
	}
	p := a.principal
	return manageForbidden(a.granted().DeleteProject(ctx, p.WorkspaceID, projectID, p.ActorID, expectedVersion,
		a.requestID, timestamp.Now()))
}

// ProjectTrash is the projects in the trash that the token's creator sees, last trashed first.
func (a *Authorized) ProjectTrash(ctx context.Context, cursor *string, limit *int) (tasks.Page[tasks.ProjectRecord],
	error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return tasks.Page[tasks.ProjectRecord]{}, err
	}
	n, err := pageLimit(cursor, limit)
	if err != nil {
		return tasks.Page[tasks.ProjectRecord]{}, err
	}
	if err := a.allProjects("The project trash needs a token for all projects"); err != nil {
		return tasks.Page[tasks.ProjectRecord]{}, err
	}
	p := a.principal
	page, err := a.ungranted().ProjectTrash(ctx, p.WorkspaceID, p.ActorID, cursor, n, timestamp.Now())
	if err != nil {
		return tasks.Page[tasks.ProjectRecord]{}, taskErr(err)
	}
	return page, nil
}

// TrashedProject is a project in the trash, with its statuses and who trashed it.
func (a *Authorized) TrashedProject(ctx context.Context, projectID id.ID) (tasks.TrashedProject, error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return tasks.TrashedProject{}, err
	}
	if err := a.allProjects("The project trash needs a token for all projects"); err != nil {
		return tasks.TrashedProject{}, err
	}
	p := a.principal
	trashed, err := a.ungranted().TrashedProject(ctx, p.WorkspaceID, projectID, p.ActorID, timestamp.Now())
	if err != nil {
		return tasks.TrashedProject{}, taskErr(err)
	}
	return trashed, nil
}

// RestoreProject restores a trashed project with its tasks; the token covers it from the next request on.
func (a *Authorized) RestoreProject(ctx context.Context, projectID id.ID, expectedVersion uint64) (tasks.ProjectRecord,
	error) {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return tasks.ProjectRecord{}, err
	}
	if err := a.allProjects("Restoring a project needs a token for all projects"); err != nil {
		return tasks.ProjectRecord{}, err
	}
	p := a.principal
	record, err := a.ungranted().RestoreProject(ctx, p.WorkspaceID, projectID, p.ActorID, expectedVersion,
		a.requestID, timestamp.Now())
	var restore *tasks.RestoreConflictError
	if errors.As(err, &restore) {
		return tasks.ProjectRecord{}, &ConflictError{Message: "A live project uses this project's key: change that key first"}
	}
	if err != nil {
		return tasks.ProjectRecord{}, manageForbidden(err)
	}
	return record, nil
}

// PurgeProject deletes a trashed project forever with all its tasks. Takes a workspace owner or admin.
func (a *Authorized) PurgeProject(ctx context.Context, projectID id.ID) error {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return err
	}
	if err := a.allProjects("Deleting a project forever needs a token for all projects"); err != nil {
		return err
	}
	p := a.principal
	err := a.ungranted().PurgeProject(ctx, p.WorkspaceID, projectID, p.ActorID, a.requestID, timestamp.Now())
	switch {
	case err == nil:
		return nil
	case errors.Is(err, tasks.ErrForbidden):
		return &ForbiddenError{Message: "Only workspace owners and administrators may delete projects forever"}
	case errors.Is(err, tasks.ErrProjectNotTrashed):
		return &ConflictError{Message: "Only projects in the trash can be deleted forever: delete the project first"}
	}
	return taskErr(err)
}

// ProjectMembers is the members of an approved project. They matter while the project is private; owners and
// admins see it without being listed.
func (a *Authorized) ProjectMembers(ctx context.Context, projectID id.ID) ([]tasks.ProjectMemberRecord, error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return nil, err
	}
	if !a.approved(projectID) {
		return nil, ErrNotAvailable
	}
	members, err := a.api.tasks.ProjectMembers(ctx, a.principal.WorkspaceID, projectID, a.principal.ActorID)
	if err != nil {
		return nil, taskErr(err)
	}
	return members, nil
}

// AddProjectMember adds a workspace member (not a guest) to an approved project; adding one again changes nothing.
// The write uses the store without the token: its audit row names the member, not the token.
func (a *Authorized) AddProjectMember(ctx context.Context, projectID, userID id.ID) (tasks.ProjectMemberRecord,
	error) {
	if err := a.approvedWrite(projectID); err != nil {
		return tasks.ProjectMemberRecord{}, err
	}
	p := a.principal
	member, err := a.api.tasks.AddProjectMember(ctx, p.WorkspaceID, projectID, p.ActorID, userID, a.requestID,
		timestamp.Now())
	var bad *tasks.InvalidError
	if errors.As(err, &bad) && bad.Field == "user_id" {
		return tasks.ProjectMemberRecord{}, invalid(
			"user_id must be a workspace member who is not a guest (see list_members)")
	}
	if err != nil {
		return tasks.ProjectMemberRecord{}, manageForbidden(err)
	}
	return member, nil
}

func (a *Authorized) RemoveProjectMember(ctx context.Context, projectID, userID id.ID) error {
	if err := a.approvedWrite(projectID); err != nil {
		return err
	}
	p := a.principal
	return manageForbidden(a.api.tasks.RemoveProjectMember(ctx, p.WorkspaceID, projectID, p.ActorID, userID,
		a.requestID, timestamp.Now()))
}

// ReorderStatuses sets the board order of statuses of an approved project; returns the moved statuses.
func (a *Authorized) ReorderStatuses(ctx context.Context, projectID id.ID, items []ReorderItem) (
	[]tasks.StatusRecord, error) {
	if err := a.approvedWrite(projectID); err != nil {
		return nil, err
	}
	entries, err := idItems(items)
	if err != nil {
		return nil, err
	}
	p := a.principal
	statuses, err := a.granted().ReorderStatuses(ctx, p.WorkspaceID, projectID, p.ActorID, entries, a.requestID,
		timestamp.Now())
	if err != nil {
		return nil, manageForbidden(err)
	}
	return statuses, nil
}

// ReorderMilestones sets the order of milestones of an approved project; returns the project's milestones.
func (a *Authorized) ReorderMilestones(ctx context.Context, projectID id.ID, items []ReorderItem) (
	[]tasks.MilestoneRecord, error) {
	if err := a.approvedWrite(projectID); err != nil {
		return nil, err
	}
	entries, err := idItems(items)
	if err != nil {
		return nil, err
	}
	p := a.principal
	milestones, err := a.granted().ReorderMilestones(ctx, p.WorkspaceID, projectID, p.ActorID, entries, a.requestID,
		timestamp.Now())
	if err != nil {
		return nil, taskErr(err)
	}
	return milestones, nil
}

// MoveUnfinishedCycleTasks moves the cycle's unfinished tasks to the project's next cycle.
func (a *Authorized) MoveUnfinishedCycleTasks(ctx context.Context, projectID, cycleID id.ID) (CycleMove, error) {
	if err := a.approvedWrite(projectID); err != nil {
		return CycleMove{}, err
	}
	p := a.principal
	now := timestamp.Now()
	outcome, err := a.granted().MoveUnfinishedTasks(ctx, p.WorkspaceID, projectID, cycleID, p.ActorID, a.requestID,
		now)
	if errors.Is(err, tasks.ErrNoNextCycle) {
		return CycleMove{}, &ConflictError{Message: "The project has no cycle after this one: create the next cycle first"}
	}
	if err != nil {
		return CycleMove{}, taskErr(err)
	}
	cycles, err := a.api.tasks.Cycles(ctx, p.WorkspaceID, projectID, p.ActorID)
	if err != nil {
		return CycleMove{}, taskErr(err)
	}
	return CycleMove{Moved: outcome.Moved, ToCycle: findCycleView(cycleViews(cycles, now), outcome.ToCycle)}, nil
}

// approvedWrite is a task write in an approved project.
func (a *Authorized) approvedWrite(projectID id.ID) error {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return err
	}
	if !a.approved(projectID) {
		return ErrNotAvailable
	}
	return nil
}

func (a *Authorized) allProjects(refusal string) error {
	if a.principal.AllProjects {
		return nil
	}
	return &ForbiddenError{Message: refusal}
}

// ungranted is the task store without the project grant, for a credential for all projects that works on trashed
// projects (never in the grant); writes are still the token's.
func (a *Authorized) ungranted() *tasks.Store {
	token := tasks.TokenActor{TokenID: a.principal.TokenID}
	if a.principal.ServiceAccount != nil {
		token.ServiceAccount = &tasks.ServiceAccount{ID: a.principal.ServiceAccount.ID, Name: a.principal.ServiceAccount.Name}
	}
	return a.api.tasks.WithToken(token).WithRevisions()
}

func reorderItems(items []ReorderItem) ([]ReorderItem, error) {
	if len(items) == 0 || len(items) > maxItems {
		return nil, invalid("Send 1 to 100 items")
	}
	return items, nil
}

// idItems is status and milestone reorder items: their ids, each once.
func idItems(items []ReorderItem) ([]tasks.TaskPosition, error) {
	items, err := reorderItems(items)
	if err != nil {
		return nil, err
	}
	entries := make([]tasks.TaskPosition, 0, len(items))
	ids := make([]id.ID, 0, len(items))
	for _, item := range items {
		parsed, err := id.Parse(item.ID)
		if err != nil {
			return nil, invalid("Invalid identifier in items")
		}
		entries = append(entries, tasks.TaskPosition{ID: parsed, ExpectedVersion: item.ExpectedVersion,
			Position: item.Position})
		ids = append(ids, parsed)
	}
	if err := distinct(ids); err != nil {
		return nil, err
	}
	return entries, nil
}

func distinct(ids []id.ID) error {
	seen := map[id.ID]bool{}
	for _, value := range ids {
		if seen[value] {
			return invalid("Each item must name a different id")
		}
		seen[value] = true
	}
	return nil
}

// manageForbidden maps a refusal: the project is already approved, so a refusal is the manage
// permission. A nil error stays nil.
func manageForbidden(err error) error {
	if errors.Is(err, tasks.ErrForbidden) {
		return &ForbiddenError{Message: "This needs a member who may manage the project"}
	}
	return taskErr(err)
}

// bulkUpdate is one item of BulkUpdateTasks: its checks in a fixed order, then the task's id.
func (a *Authorized) bulkUpdate(ctx context.Context, item BulkTaskUpdate) (tasks.TaskUpdate, error) {
	patch := item.Patch
	if err := validateTaskInput(patch.Title, patch.Description, patch.Priority); err != nil {
		return tasks.TaskUpdate{}, err
	}
	changes := tasks.TaskChanges{ProjectID: patch.ProjectID, Title: patch.Title, Description: patch.Description,
		StatusID: patch.StatusID, Priority: patch.Priority, AssigneeIDs: patch.AssigneeIDs, LabelIDs: patch.LabelIDs,
		DueStartAt: patch.DueStartAt, DueAt: patch.DueAt, ParentTaskID: patch.ParentTaskID,
		MilestoneID: patch.MilestoneID, CycleID: patch.CycleID, Estimate: patch.Estimate,
		DuplicateOfID: patch.DuplicateOfID}
	if patch.Recurrence.Set {
		changes.Recurrence.Set = true
		if patch.Recurrence.Value != nil {
			rule, err := patch.Recurrence.Value.Rule()
			if err != nil {
				return tasks.TaskUpdate{}, taskErr(err)
			}
			changes.Recurrence.Value = &rule
		}
	}
	if patch.DuplicateOfID.Set && patch.DuplicateOfID.Value != nil {
		if _, err := a.task(ctx, patch.DuplicateOfID.Value.String()); err != nil {
			return tasks.TaskUpdate{}, taskErr(tasks.Invalid("duplicate_of_id"))
		}
	}
	task, err := a.task(ctx, item.Task)
	if err != nil {
		return tasks.TaskUpdate{}, err
	}
	return tasks.TaskUpdate{ID: task.ID, ExpectedVersion: item.ExpectedVersion, Changes: changes}, nil
}
