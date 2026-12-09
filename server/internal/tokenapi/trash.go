package tokenapi

// Task and doc trash: list, read and restore. A task's version here is its revision, as in
// TaskView, and a doc's version is its revision, as in DocView: the stores check the stored version, so a restore
// checks the revision first and then sends the stored version on.

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// RestoredDocView is a restored doc and the sub-docs restored with it (schema PublicRestoredDoc).
type RestoredDocView struct {
	DocView
	RestoredDescendantIDs []id.ID `json:"restored_descendant_ids"`
}

// TrashedTaskView is a task in the trash (schema PublicTrashedTask). The preview is only in a single read.
type TrashedTaskView struct {
	TaskView
	DeletedAt              *timestamp.Millis `json:"deleted_at"`
	TrashedDescendantCount *int64            `json:"trashed_descendant_count,omitempty"`
	*TrashedTaskPreview
}

type TrashedTaskPreview struct {
	Status    tasks.StatusRecord  `json:"status"`
	Labels    []tasks.LabelRecord `json:"labels"`
	DeletedBy *id.ID              `json:"deleted_by"`
}

func (a *Authorized) TaskTrash(ctx context.Context, cursor *string, limit *int) (tasks.Page[TrashedTaskView], error) {
	var none tasks.Page[TrashedTaskView]
	if err := a.need(apitokens.TasksRead); err != nil {
		return none, err
	}
	n, err := pageLimit(cursor, limit)
	if err != nil {
		return none, err
	}
	p := a.principal
	page, err := a.granted().TaskTrash(ctx, p.WorkspaceID, p.ActorID, cursor, n, timestamp.Now())
	if err != nil {
		return none, taskErr(err)
	}
	var kept []tasks.TaskRecord
	for _, task := range page.Items {
		if a.approved(task.ProjectID) {
			kept = append(kept, task)
		}
	}
	views, err := a.views(ctx, kept)
	if err != nil {
		return none, err
	}
	items := make([]TrashedTaskView, 0, len(views))
	for i, view := range views {
		items = append(items, TrashedTaskView{TaskView: view, DeletedAt: kept[i].DeletedAt,
			TrashedDescendantCount: kept[i].TrashedDescendantCount})
	}
	return tasks.Page[TrashedTaskView]{Items: items, NextCursor: page.NextCursor}, nil
}

func (a *Authorized) GetTrashedTask(ctx context.Context, taskRef string) (TrashedTaskView, error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return TrashedTaskView{}, err
	}
	task, preview, err := a.trashed(ctx, taskRef)
	if err != nil {
		return TrashedTaskView{}, err
	}
	view, err := a.view(ctx, task)
	if err != nil {
		return TrashedTaskView{}, err
	}
	return TrashedTaskView{TaskView: view, DeletedAt: task.DeletedAt, TrashedTaskPreview: &preview}, nil
}

func (a *Authorized) RestoreTask(ctx context.Context, taskRef string, expectedVersion uint64) (TaskView, error) {
	if err := a.need(apitokens.TasksWrite); err != nil {
		return TaskView{}, err
	}
	current, _, err := a.trashed(ctx, taskRef)
	if err != nil {
		return TaskView{}, err
	}
	if pages.Revision(current.Version, current.UpdatedAt) != expectedVersion {
		view, err := a.view(ctx, current)
		if err != nil {
			return TaskView{}, err
		}
		return TaskView{}, taskErr(&tasks.VersionConflictError{Current: view})
	}
	p := a.principal
	task, err := a.granted().RestoreTask(ctx, p.WorkspaceID, current.ID, p.ActorID, current.Version, a.requestID,
		timestamp.Now())
	if err != nil {
		return TaskView{}, taskErr(err)
	}
	return a.view(ctx, task)
}

func (a *Authorized) trashed(ctx context.Context, taskRef string) (tasks.TaskRecord, TrashedTaskPreview, error) {
	p := a.principal
	taskID, err := a.taskID(ctx, taskRef)
	if err != nil {
		return tasks.TaskRecord{}, TrashedTaskPreview{}, err
	}
	trashed, err := a.granted().TrashedTask(ctx, p.WorkspaceID, taskID, p.ActorID, timestamp.Now())
	if err != nil {
		return tasks.TaskRecord{}, TrashedTaskPreview{}, taskErr(err)
	}
	if trashed.DeletedAt == nil || !a.approved(trashed.ProjectID) {
		return tasks.TaskRecord{}, TrashedTaskPreview{}, taskErr(tasks.ErrNotFound)
	}
	labels := trashed.Labels
	if labels == nil {
		labels = []tasks.LabelRecord{}
	}
	return trashed.TaskRecord, TrashedTaskPreview{Status: trashed.Status, Labels: labels, DeletedBy: trashed.DeletedBy}, nil
}

func (a *Authorized) DocTrash(ctx context.Context) (pages.Trash, error) {
	if err := a.content(apitokens.DocsRead); err != nil {
		return pages.Trash{}, err
	}
	p := a.principal
	trash, err := a.pagesStore().Trash(ctx, p.WorkspaceID, p.ActorID, timestamp.Now())
	if err != nil {
		return pages.Trash{}, hiddenPage(err)
	}
	for i := range trash.Items {
		trash.Items[i].Version = pages.Revision(trash.Items[i].Version, trash.Items[i].UpdatedAt)
	}
	if trash.Items == nil {
		trash.Items = []pages.TrashedPage{}
	}
	return trash, nil
}

func (a *Authorized) RestoreDoc(ctx context.Context, pageID id.ID, expectedVersion uint64) (RestoredDocView, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return RestoredDocView{}, err
	}
	p := a.principal
	now := timestamp.Now()
	store := a.pagesStore()
	detail, err := store.TrashedPage(ctx, p.WorkspaceID, pageID, p.ActorID, now)
	if err != nil {
		return RestoredDocView{}, hiddenPage(err)
	}
	current := detail.Page
	revision := pages.Revision(current.Version, current.UpdatedAt)
	if revision != expectedVersion {
		current.Version = revision
		return RestoredDocView{}, &PageError{Err: &pages.VersionConflictError{Current: current}}
	}
	page, restored, err := store.Restore(ctx, p.WorkspaceID, pageID, p.ActorID, current.Version, a.requestID, now)
	if err != nil {
		return RestoredDocView{}, pageErr(err)
	}
	view, err := a.docView(ctx, page)
	if err != nil {
		return RestoredDocView{}, err
	}
	if restored == nil {
		restored = []id.ID{}
	}
	return RestoredDocView{DocView: view, RestoredDescendantIDs: restored}, nil
}
