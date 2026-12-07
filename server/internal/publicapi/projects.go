package publicapi

// projects.go: project lifecycle and members, task bulk writes and reorders, cycle
// rollover and GitHub links. A trashed project is in no token's approved projects, so the project trash, a restore
// and a permanent delete need a token for all projects.

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "POST "+ws+"/tasks/bulk", h.bulkUpdateTasks)
		h.handle(r, "POST "+ws+"/tasks/reorder", h.reorderTasks)
		h.handle(r, "POST "+ws+"/tasks/trash/empty", h.emptyTaskTrash)
		h.handle(r, "GET "+ws+"/tasks/{task}/github-links", h.githubLinks)
		h.handle(r, "GET "+ws+"/projects/trash", h.projectTrash)
		h.handle(r, "GET "+ws+"/projects/trash/{project_id}", h.trashedProject)
		h.handle(r, "DELETE "+ws+"/projects/{project_id}", h.deleteProject)
		h.handle(r, "POST "+ws+"/projects/{project_id}/restore", h.restoreProject)
		h.handle(r, "DELETE "+ws+"/projects/{project_id}/permanent", h.purgeProject)
		h.handle(r, "GET "+ws+"/projects/{project_id}/members", h.projectMembers)
		h.handle(r, "POST "+ws+"/projects/{project_id}/members", h.addProjectMember)
		h.handle(r, "DELETE "+ws+"/projects/{project_id}/members/{user_id}", h.removeProjectMember)
		h.handle(r, "POST "+ws+"/projects/{project_id}/statuses/reorder", h.reorderStatuses)
		h.handle(r, "POST "+ws+"/projects/{project_id}/milestones/reorder", h.reorderMilestones)
		h.handle(r, "POST "+ws+"/projects/{project_id}/cycles/{cycle_id}/move-unfinished", h.moveUnfinished)
	})
}

// bulkTaskItem is one task of a bulk update; a missing field keeps its value. A nested struct only rejects unknown
// fields, so the required task and expected_version are pointers checked in the handler (a missing field rejects the body).
type bulkTaskItem struct {
	Task            *string                           `json:"task"`
	ExpectedVersion *uint64                           `json:"expected_version"`
	ProjectID       *id.ID                            `json:"project_id"`
	Title           *string                           `json:"title"`
	Description     *string                           `json:"description"`
	StatusID        *id.ID                            `json:"status_id"`
	Priority        *string                           `json:"priority"`
	AssigneeIDs     *[]id.ID                          `json:"assignee_ids"`
	LabelIDs        *[]id.ID                          `json:"label_ids"`
	DueStartAt      httpx.Patch[timestamp.Millis]     `json:"due_start_at"`
	DueAt           httpx.Patch[timestamp.Millis]     `json:"due_at"`
	ParentTaskID    httpx.Patch[string]               `json:"parent_task_id"`
	Recurrence      httpx.Patch[tasks.TaskRecurrence] `json:"recurrence"`
	MilestoneID     httpx.Patch[id.ID]                `json:"milestone_id"`
	CycleID         httpx.Patch[id.ID]                `json:"cycle_id"`
	Estimate        httpx.Patch[int64]                `json:"estimate"`
	DuplicateOfID   httpx.Patch[string]               `json:"duplicate_of_id"`
}

type bulkTasksBody struct {
	Updates []bulkTaskItem `json:"updates"`
}

type reorderItemBody struct {
	ID              *string `json:"id"`
	ExpectedVersion *uint64 `json:"expected_version"`
	Position        *int64  `json:"position"`
}

type reorderBody struct {
	Items []reorderItemBody `json:"items"`
}

// items is the reorder items, or false when one misses a required field.
func (b reorderBody) items() ([]tokenapi.ReorderItem, bool) {
	items := make([]tokenapi.ReorderItem, 0, len(b.Items))
	for _, item := range b.Items {
		if item.ID == nil || item.ExpectedVersion == nil || item.Position == nil {
			return nil, false
		}
		items = append(items, tokenapi.ReorderItem{ID: *item.ID, ExpectedVersion: *item.ExpectedVersion,
			Position: *item.Position})
	}
	return items, true
}

type restoreProjectBody struct {
	ExpectedVersion uint64 `json:"expected_version"`
}

type addMemberBody struct {
	UserID id.ID `json:"user_id"`
}

// memberOut is a project member (PublicProjectMember).
type memberOut struct {
	UserID    id.ID            `json:"user_id"`
	CreatedAt timestamp.Millis `json:"created_at"`
}

func toMemberOut(m tasks.ProjectMemberRecord) memberOut {
	return memberOut{UserID: m.UserID, CreatedAt: m.CreatedAt}
}

// trashedProjectOut is a project in the trash (the fields of ProjectOut, then deleted_at).
type trashedProjectOut struct {
	ProjectOut
	DeletedAt *timestamp.Millis `json:"deleted_at"`
}

func toTrashedProjectOut(p tasks.ProjectRecord) trashedProjectOut {
	return trashedProjectOut{ProjectOut: projectOut(p), DeletedAt: p.DeletedAt}
}

// trashedProjectDetail is a project in the trash, with its statuses and who trashed it.
type trashedProjectDetail struct {
	trashedProjectOut
	Statuses  []StatusOut `json:"statuses"`
	DeletedBy *id.ID      `json:"deleted_by"`
}

// cycleMoveOut is what "move unfinished tasks" did.
type cycleMoveOut struct {
	Moved   int64    `json:"moved"`
	ToCycle CycleOut `json:"to_cycle"`
}

// bulkPatch is patch(): the item with its parent and duplicate references resolved to task ids.
func bulkPatch(c *httpx.Ctx, api *tokenapi.Authorized, item bulkTaskItem) (tokenapi.BulkTaskUpdate, error) {
	patch := tokenapi.TaskPatch{ProjectID: item.ProjectID, Title: item.Title, Description: item.Description,
		StatusID: item.StatusID, Priority: item.Priority, AssigneeIDs: item.AssigneeIDs, LabelIDs: item.LabelIDs,
		DueStartAt: item.DueStartAt, DueAt: item.DueAt, Recurrence: item.Recurrence, MilestoneID: item.MilestoneID,
		CycleID: item.CycleID, Estimate: item.Estimate}
	if item.ParentTaskID.Set {
		parent, err := api.OptionalTaskID(c.Context(), item.ParentTaskID.Value)
		if err != nil {
			return tokenapi.BulkTaskUpdate{}, err
		}
		patch.ParentTaskID = httpx.Patch[id.ID]{Set: true, Value: parent}
	}
	if item.DuplicateOfID.Set {
		original, err := api.OptionalTaskID(c.Context(), item.DuplicateOfID.Value)
		if err != nil {
			return tokenapi.BulkTaskUpdate{}, err
		}
		patch.DuplicateOfID = httpx.Patch[id.ID]{Set: true, Value: original}
	}
	return tokenapi.BulkTaskUpdate{Task: *item.Task, ExpectedVersion: *item.ExpectedVersion, Patch: patch}, nil
}

func (h *routes) bulkUpdateTasks(c *httpx.Ctx, p *apitokens.Principal) error {
	var body bulkTasksBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	for _, item := range body.Updates {
		if item.Task == nil || item.ExpectedVersion == nil {
			return invalidInput()
		}
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	updates := make([]tokenapi.BulkTaskUpdate, 0, len(body.Updates))
	for _, item := range body.Updates {
		update, err := bulkPatch(c, api, item)
		if err != nil {
			return err
		}
		updates = append(updates, update)
	}
	result, err := api.BulkUpdateTasks(c.Context(), updates)
	if err != nil {
		return err
	}
	return c.OK(result)
}

func (h *routes) reorderTasks(c *httpx.Ctx, p *apitokens.Principal) error {
	var body reorderBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	items, ok := body.items()
	if !ok {
		return invalidInput()
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	views, err := api.ReorderTasks(c.Context(), items)
	if err != nil {
		return err
	}
	return c.OK(List[tokenapi.TaskView]{Items: views})
}

func (h *routes) githubLinks(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	links, err := api.GithubLinks(c.Context(), c.Path("task"))
	if err != nil {
		return err
	}
	return c.OK(List[tasks.GithubLink]{Items: links})
}

func (h *routes) emptyTaskTrash(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	emptied, err := api.EmptyTaskTrash(c.Context())
	if err != nil {
		return err
	}
	return c.OK(emptied)
}

func (h *routes) projectTrash(c *httpx.Ctx, p *apitokens.Principal) error {
	var q pageQuery
	if err := h.query(c, p, apitokens.TasksRead, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	page, err := api.ProjectTrash(c.Context(), q.Cursor, limitOf(q.Limit))
	if err != nil {
		return err
	}
	items := make([]trashedProjectOut, 0, len(page.Items))
	for _, project := range page.Items {
		items = append(items, toTrashedProjectOut(project))
	}
	return c.OK(List[trashedProjectOut]{Items: items, NextCursor: page.NextCursor})
}

func (h *routes) trashedProject(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	trashed, err := api.TrashedProject(c.Context(), project)
	if err != nil {
		return err
	}
	statuses := make([]StatusOut, 0, len(trashed.Statuses))
	for _, status := range trashed.Statuses {
		statuses = append(statuses, statusOut(status))
	}
	return c.OK(trashedProjectDetail{trashedProjectOut: toTrashedProjectOut(trashed.ProjectRecord),
		Statuses: statuses, DeletedBy: trashed.DeletedBy})
}

func (h *routes) deleteProject(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	var q expectedVersionQuery
	if err := h.query(c, p, apitokens.TasksWrite, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteProject(c.Context(), project, q.ExpectedVersion); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) restoreProject(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	var body restoreProjectBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	record, err := api.RestoreProject(c.Context(), project, body.ExpectedVersion)
	if err != nil {
		return err
	}
	return c.OK(projectOut(record))
}

func (h *routes) purgeProject(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.PurgeProject(c.Context(), project); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) projectMembers(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	members, err := api.ProjectMembers(c.Context(), project)
	if err != nil {
		return err
	}
	items := make([]memberOut, 0, len(members))
	for _, member := range members {
		items = append(items, toMemberOut(member))
	}
	return c.OK(List[memberOut]{Items: items})
}

func (h *routes) addProjectMember(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	var body addMemberBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	member, err := api.AddProjectMember(c.Context(), project, body.UserID)
	if err != nil {
		return err
	}
	return c.Created(toMemberOut(member))
}

func (h *routes) removeProjectMember(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	user, err := pathID(c, "user_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.RemoveProjectMember(c.Context(), project, user); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) reorderStatuses(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	var body reorderBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	items, ok := body.items()
	if !ok {
		return invalidInput()
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	statuses, err := api.ReorderStatuses(c.Context(), project, items)
	if err != nil {
		return err
	}
	out := make([]StatusOut, 0, len(statuses))
	for _, status := range statuses {
		out = append(out, statusOut(status))
	}
	return c.OK(List[StatusOut]{Items: out})
}

func (h *routes) reorderMilestones(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	var body reorderBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	items, ok := body.items()
	if !ok {
		return invalidInput()
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	milestones, err := api.ReorderMilestones(c.Context(), project, items)
	if err != nil {
		return err
	}
	out := make([]MilestoneOut, 0, len(milestones))
	for _, milestone := range milestones {
		out = append(out, milestoneOut(milestone))
	}
	return c.OK(List[MilestoneOut]{Items: out})
}

func (h *routes) moveUnfinished(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	cycleID, err := pathID(c, "cycle_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	moved, err := api.MoveUnfinishedCycleTasks(c.Context(), project, cycleID)
	if err != nil {
		return err
	}
	return c.OK(cycleMoveOut{Moved: moved.Moved, ToCycle: cycleOut(moved.ToCycle)})
}
