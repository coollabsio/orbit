package publicapi

// The core routes: me, projects and their lists, members, tasks, task comments and docs.

import (
	"context"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "GET "+BasePath+"/me", h.me)
		h.handle(r, "GET "+ws+"/projects", h.projects)
		h.handle(r, "POST "+ws+"/projects", h.createProject)
		h.handle(r, "GET "+ws+"/projects/{project_id}/statuses", h.statuses)
		h.handle(r, "GET "+ws+"/projects/{project_id}/labels", h.labels)
		h.handle(r, "GET "+ws+"/projects/{project_id}/milestones", h.milestones)
		h.handle(r, "GET "+ws+"/projects/{project_id}/cycles", h.cycles)
		h.handle(r, "GET "+ws+"/members", h.members)
		h.handleIdempotent(r, "GET "+ws+"/tasks", h.listTasks)
		h.handleIdempotent(r, "POST "+ws+"/tasks", h.createTask)
		h.handle(r, "GET "+ws+"/tasks/{task}", h.getTask)
		h.handle(r, "PATCH "+ws+"/tasks/{task}", h.updateTask)
		h.handle(r, "DELETE "+ws+"/tasks/{task}", h.deleteTask)
		h.handleIdempotent(r, "GET "+ws+"/tasks/{task}/comments", h.comments)
		h.handleIdempotent(r, "POST "+ws+"/tasks/{task}/comments", h.createComment)
		h.handle(r, "GET "+ws+"/docs", h.docs)
		h.handle(r, "POST "+ws+"/docs", h.createDoc)
		h.handle(r, "GET "+ws+"/docs/{page_id}", h.doc)
		h.handle(r, "PATCH "+ws+"/docs/{page_id}", h.updateDoc)
		h.handle(r, "DELETE "+ws+"/docs/{page_id}", h.deleteDoc)
		h.handle(r, "POST "+ws+"/docs/{page_id}/move", h.moveDoc)
		h.handle(r, "GET "+ws+"/docs/{page_id}/versions", h.docVersions)
		h.handle(r, "GET "+ws+"/docs/{page_id}/versions/{version_id}", h.docVersion)
	})
}

func (h *routes) me(c *httpx.Ctx, p *apitokens.Principal) error {
	me, err := h.api.Me(c.Context(), p, []*apitokens.Principal{p})
	if err != nil {
		return err
	}
	return c.OK(me)
}

func (h *routes) projects(c *httpx.Ctx, p *apitokens.Principal) error {
	a, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	projects, err := a.Projects(c.Context())
	if err != nil {
		return err
	}
	return c.OK(list(projects, nil, projectOut))
}

type createProjectBody struct {
	// 1 to 200 characters.
	Name string `json:"name"`
	// The prefix of task identifiers: 1 to 20 letters, digits or underscores, unique in the workspace.
	Key string `json:"key"`
	// #rrggbb; #6366f1 when unset.
	Color *string `json:"color"`
}

func (h *routes) createProject(c *httpx.Ctx, p *apitokens.Principal) error {
	var body createProjectBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	project, err := a.CreateProject(c.Context(), body.Name, body.Key, body.Color)
	if err != nil {
		return err
	}
	return c.Created(projectOut(project))
}

func (h *routes) statuses(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	var q pageQuery
	if err := h.query(c, p, apitokens.TasksRead, &q); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	page, err := a.Statuses(c.Context(), project, q.Cursor, limitOf(q.Limit))
	if err != nil {
		return err
	}
	return c.OK(list(page.Items, page.NextCursor, statusOut))
}

func (h *routes) labels(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	var q pageQuery
	if err := h.query(c, p, apitokens.TasksRead, &q); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	page, err := a.Labels(c.Context(), project, q.Cursor, limitOf(q.Limit))
	if err != nil {
		return err
	}
	return c.OK(list(page.Items, page.NextCursor, labelOut))
}

func (h *routes) milestones(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	items, err := a.Milestones(c.Context(), project)
	if err != nil {
		return err
	}
	return c.OK(list(items, nil, milestoneOut))
}

func (h *routes) cycles(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	items, err := a.Cycles(c.Context(), project)
	if err != nil {
		return err
	}
	return c.OK(list(items, nil, cycleOut))
}

func (h *routes) members(c *httpx.Ctx, p *apitokens.Principal) error {
	var q pageQuery
	if err := h.query(c, p, apitokens.TasksRead, &q); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	page, err := a.Members(c.Context(), q.Cursor, limitOf(q.Limit))
	if err != nil {
		return err
	}
	return c.OK(page)
}

// tasksQuery is TasksQuery.
type tasksQuery struct {
	ProjectID *id.ID `json:"project_id"`
	StatusID  *id.ID `json:"status_id"`
	// A member's user ID, or none for tasks without an assignee.
	AssigneeID *string `json:"assignee_id"`
	Sort       *string `json:"sort"`
	Order      *string `json:"order"`
	LabelID    *id.ID  `json:"label_id"`
	Priority   *string `json:"priority"`
	// A milestone ID, or none.
	MilestoneID *string `json:"milestone_id"`
	// A cycle ID; current, next or previous; or none.
	CycleID      *string `json:"cycle_id"`
	DueBefore    *string `json:"due_before"`
	DueAfter     *string `json:"due_after"`
	HasDueDate   *bool   `json:"has_due_date"`
	ParentTaskID *string `json:"parent_task_id"`
	Q            *string `json:"q"`
	ViewID       *id.ID  `json:"view_id"`
	Cursor       *string `json:"cursor"`
	Limit        *uint64 `json:"limit"`
}

const (
	dueBeforeInvalid = "due_before must be a date or a UTC time, as 2026-11-12 or 2026-11-12T15:00:00Z."
	dueAfterInvalid  = "due_after must be a date or a UTC time, as 2026-11-12 or 2026-11-12T15:00:00Z."
)

func (h *routes) listTasks(c *httpx.Ctx, p *apitokens.Principal) error {
	var q tasksQuery
	if err := h.query(c, p, apitokens.TasksRead, &q); err != nil {
		return err
	}
	var assignee *tokenapi.AssigneeFilter
	if q.AssigneeID != nil {
		if *q.AssigneeID == "none" {
			assignee = &tokenapi.AssigneeFilter{}
		} else {
			user, err := id.Parse(*q.AssigneeID)
			if err != nil {
				return invalidRequest("assignee_id must be a user ID or `none`.")
			}
			assignee = &tokenapi.AssigneeFilter{User: &user}
		}
	}
	// Without sort and order, a view keeps its own order.
	defaultOrder := q.Sort == nil && q.Order == nil
	sort := tasks.TaskSort{Kind: tasks.SortCreatedAt}
	if q.Sort != nil {
		switch *q.Sort {
		case "created_at":
		case "updated_at":
			sort.Kind = tasks.SortUpdatedAt
		case "priority":
			sort.Kind = tasks.SortPriority
		case "due_date":
			sort.Kind = tasks.SortDueDate
		case "title":
			sort.Kind = tasks.SortTitle
		case "estimate":
			sort.Kind = tasks.SortEstimate
		default:
			return invalidRequest("sort must be created_at, updated_at, priority, due_date, title or estimate.")
		}
	}
	order := tasks.SortDesc
	if q.Order != nil {
		switch *q.Order {
		case "desc":
		case "asc":
			order = tasks.SortAsc
		default:
			return invalidRequest("order must be asc or desc.")
		}
	}
	// The store ranks urgent lowest (ascending is urgent first, as in the app's views); here desc means the
	// highest priority first, like the other sorts.
	if sort.Kind == tasks.SortPriority {
		if order == tasks.SortDesc {
			order = tasks.SortAsc
		} else {
			order = tasks.SortDesc
		}
	}
	ctx := c.Context()
	a, err := h.api.Authorize(ctx, p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	query := tokenapi.TaskQuery{ProjectID: q.ProjectID, Query: q.Q, StatusID: q.StatusID, Assignee: assignee,
		LabelID: q.LabelID, Priority: q.Priority, HasDueDate: q.HasDueDate, ViewID: q.ViewID, Cursor: q.Cursor,
		Limit: limitOf(q.Limit)}
	if q.MilestoneID != nil {
		filter, err := tokenapi.ParseMilestoneFilter(*q.MilestoneID)
		if err != nil {
			return err
		}
		query.Milestone = &filter
	}
	if q.CycleID != nil {
		filter, err := tokenapi.ParseCycleFilter(*q.CycleID)
		if err != nil {
			return err
		}
		query.Cycle = &filter
	}
	if query.DueBefore, err = dueBound(q.DueBefore, dueBeforeInvalid); err != nil {
		return err
	}
	if query.DueAfter, err = dueBound(q.DueAfter, dueAfterInvalid); err != nil {
		return err
	}
	if query.ParentTaskID, err = a.OptionalTaskID(ctx, q.ParentTaskID); err != nil {
		return err
	}
	if !defaultOrder {
		query.Sort = &tokenapi.TaskOrder{Sort: sort, Order: order}
	}
	page, err := a.ListTasks(ctx, query)
	if err != nil {
		return err
	}
	return c.OK(page)
}

func dueBound(raw *string, invalidText string) (*timestamp.Millis, error) {
	if raw == nil {
		return nil, nil
	}
	bound, err := tokenapi.ParseDueBound(*raw, invalidText)
	if err != nil {
		return nil, err
	}
	return &bound, nil
}

func (h *routes) getTask(c *httpx.Ctx, p *apitokens.Principal) error {
	a, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	task, err := a.GetTask(c.Context(), c.Path("task"))
	if err != nil {
		return err
	}
	return c.OK(task)
}

// createTaskBody is CreateTaskBody.
type createTaskBody struct {
	ProjectID id.ID `json:"project_id"`
	// A status of the task's project.
	StatusID id.ID `json:"status_id"`
	// 1 to 500 characters.
	Title string `json:"title"`
	// Markdown, up to 50,000 bytes.
	Description string `json:"description" default:""`
	// none (default), low, medium, high or urgent.
	Priority     string            `json:"priority" default:""`
	AssigneeIDs  []id.ID           `json:"assignee_ids" default:""`
	LabelIDs     []id.ID           `json:"label_ids" default:""`
	ParentTaskID *string           `json:"parent_task_id"`
	DueStartAt   *timestamp.Millis `json:"due_start_at"`
	DueAt        *timestamp.Millis `json:"due_at"`
	MilestoneID  *id.ID            `json:"milestone_id"`
	CycleID      *id.ID            `json:"cycle_id"`
	Estimate     *int64            `json:"estimate"`
	// tasks:import fields.
	ExternalID  *string           `json:"external_id"`
	Number      *int64            `json:"number"`
	CreatedAt   *timestamp.Millis `json:"created_at"`
	UpdatedAt   *timestamp.Millis `json:"updated_at"`
	CompletedAt *timestamp.Millis `json:"completed_at"`
	CreatorID   *id.ID            `json:"creator_id"`
}

func (h *routes) createTask(c *httpx.Ctx, p *apitokens.Principal) error {
	body := createTaskBody{Priority: "none", AssigneeIDs: []id.ID{}, LabelIDs: []id.ID{}}
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	ctx := c.Context()
	a, err := h.api.Authorize(ctx, p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	parent, err := a.OptionalTaskID(ctx, body.ParentTaskID)
	if err != nil {
		return err
	}
	input := tokenapi.NewTask{ProjectID: body.ProjectID, StatusID: body.StatusID, Title: body.Title,
		Description: body.Description, Priority: body.Priority, AssigneeIDs: body.AssigneeIDs,
		LabelIDs: body.LabelIDs, ParentTaskID: parent, DueStartAt: body.DueStartAt, DueAt: body.DueAt,
		MilestoneID: body.MilestoneID, CycleID: body.CycleID, Estimate: body.Estimate}
	if body.ExternalID != nil || body.Number != nil || body.CreatedAt != nil || body.UpdatedAt != nil ||
		body.CompletedAt != nil || body.CreatorID != nil {
		input.Import = &tasks.ImportedTask{CompletedAt: body.CompletedAt, CreatedAt: body.CreatedAt,
			UpdatedAt: body.UpdatedAt, Number: body.Number, CreatorID: body.CreatorID, ExternalID: body.ExternalID}
	}
	result, err := a.CreateTask(ctx, input)
	return written(c, result, err)
}

// updateTaskBody is UpdateTaskBody: a missing field keeps its value.
type updateTaskBody struct {
	ExpectedVersion uint64                            `json:"expected_version"`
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

func (h *routes) updateTask(c *httpx.Ctx, p *apitokens.Principal) error {
	var body updateTaskBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	ctx := c.Context()
	a, err := h.api.Authorize(ctx, p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	patch := tokenapi.TaskPatch{ProjectID: body.ProjectID, Title: body.Title, Description: body.Description,
		StatusID: body.StatusID, Priority: body.Priority, AssigneeIDs: body.AssigneeIDs, LabelIDs: body.LabelIDs,
		DueStartAt: body.DueStartAt, DueAt: body.DueAt, Recurrence: body.Recurrence,
		MilestoneID: body.MilestoneID, CycleID: body.CycleID, Estimate: body.Estimate}
	if patch.ParentTaskID, err = taskRefPatch(ctx, a, body.ParentTaskID); err != nil {
		return err
	}
	if patch.DuplicateOfID, err = taskRefPatch(ctx, a, body.DuplicateOfID); err != nil {
		return err
	}
	task, err := a.UpdateTask(ctx, c.Path("task"), body.ExpectedVersion, patch)
	if err != nil {
		return err
	}
	return c.OK(task)
}

// taskRefPatch resolves a task reference of a PATCH field: absent stays absent, null clears.
func taskRefPatch(ctx context.Context, a *tokenapi.Authorized, field httpx.Patch[string]) (
	httpx.Patch[id.ID], error) {
	if !field.Set {
		return httpx.Patch[id.ID]{}, nil
	}
	resolved, err := a.OptionalTaskID(ctx, field.Value)
	if err != nil {
		return httpx.Patch[id.ID]{}, err
	}
	return httpx.Patch[id.ID]{Set: true, Value: resolved}, nil
}

// deleteQuery is DeleteQuery.
type deleteQuery struct {
	ExpectedVersion uint64 `json:"expected_version"`
	// true deletes the task and its sub-issues forever instead of moving them to the trash.
	Permanent bool `json:"permanent" default:""`
}

func (h *routes) deleteTask(c *httpx.Ctx, p *apitokens.Principal) error {
	var q deleteQuery
	if err := h.query(c, p, apitokens.TasksWrite, &q); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := a.DeleteTask(c.Context(), c.Path("task"), q.ExpectedVersion, q.Permanent); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) comments(c *httpx.Ctx, p *apitokens.Principal) error {
	var q pageQuery
	if err := h.query(c, p, apitokens.TasksRead, &q); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	page, err := a.Comments(c.Context(), c.Path("task"), q.Cursor, limitOf(q.Limit))
	if err != nil {
		return err
	}
	return c.OK(list(page.Items, page.NextCursor, commentOut))
}

// commentBody is CommentBody.
type commentBody struct {
	// Markdown, 1 to 100,000 bytes in UTF-8, not only spaces.
	Body     string `json:"body"`
	ParentID *id.ID `json:"parent_id"`
	// Members to notify of the comment.
	MentionedUserIDs []id.ID `json:"mentioned_user_ids" default:""`
	// tasks:import fields.
	ExternalID *string           `json:"external_id"`
	AuthorID   *id.ID            `json:"author_id"`
	AuthorName *string           `json:"author_name"`
	CreatedAt  *timestamp.Millis `json:"created_at"`
	UpdatedAt  *timestamp.Millis `json:"updated_at"`
}

func (h *routes) createComment(c *httpx.Ctx, p *apitokens.Principal) error {
	body := commentBody{MentionedUserIDs: []id.ID{}}
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	comment := tokenapi.NewComment{Body: body.Body, ParentID: body.ParentID, MentionedUserIDs: body.MentionedUserIDs}
	source := tasks.ImportedComment{AuthorID: body.AuthorID, CreatedAt: body.CreatedAt, UpdatedAt: body.UpdatedAt,
		ExternalID: body.ExternalID}
	if source.AuthorID != nil || source.CreatedAt != nil || source.UpdatedAt != nil || source.ExternalID != nil ||
		body.AuthorName != nil {
		comment.Import = &tokenapi.CommentImport{Source: source, AuthorName: body.AuthorName}
	}
	result, err := a.CreateComment(c.Context(), c.Path("task"), comment)
	if err != nil {
		return err
	}
	return written(c, tokenapi.Written[CommentOut]{Value: commentOut(result.Value), Created: result.Created}, nil)
}

// docsQuery is DocsQuery.
type docsQuery struct {
	// An approved project: only the global docs, the docs of this project's teamspace and private docs.
	ProjectID *id.ID `json:"project_id"`
}

func (h *routes) docs(c *httpx.Ctx, p *apitokens.Principal) error {
	var q docsQuery
	if err := h.query(c, p, apitokens.DocsRead, &q); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	docs, err := a.ListDocs(c.Context(), q.ProjectID)
	if err != nil {
		return err
	}
	return c.OK(List[pages.Summary]{Items: docs.Items, NextCursor: nil})
}

func (h *routes) doc(c *httpx.Ctx, p *apitokens.Principal) error {
	page, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	view, err := a.GetDoc(c.Context(), page)
	if err != nil {
		return err
	}
	return c.OK(view)
}

// createDocBody is CreateDocBody: without parent_id, teamspace_id or private, the doc goes to the root of the
// default teamspace.
type createDocBody struct {
	ParentID    *id.ID  `json:"parent_id"`
	TeamspaceID *id.ID  `json:"teamspace_id"`
	Private     *bool   `json:"private"`
	Title       string  `json:"title" default:""`
	Icon        *string `json:"icon"`
	Markdown    string  `json:"markdown" default:""`
}

func (h *routes) createDoc(c *httpx.Ctx, p *apitokens.Principal) error {
	var body createDocBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	view, err := a.CreateDoc(c.Context(), tokenapi.NewDoc{ParentID: body.ParentID, TeamspaceID: body.TeamspaceID,
		Private: body.Private, Title: body.Title, Icon: body.Icon, Markdown: body.Markdown})
	if err != nil {
		return err
	}
	return c.Created(view)
}

// updateDocBody is UpdateDocBody: a missing field keeps its value.
type updateDocBody struct {
	ExpectedVersion uint64              `json:"expected_version"`
	Title           *string             `json:"title"`
	Icon            httpx.Patch[string] `json:"icon"`
	Markdown        *string             `json:"markdown"`
}

func (h *routes) updateDoc(c *httpx.Ctx, p *apitokens.Principal) error {
	page, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body updateDocBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	patch := tokenapi.DocPatch{Title: body.Title, Icon: pages.Optional[string]{Set: body.Icon.Set,
		Value: body.Icon.Value}, Markdown: body.Markdown}
	view, err := a.UpdateDoc(c.Context(), page, body.ExpectedVersion, patch)
	if err != nil {
		return err
	}
	return c.OK(view)
}

func (h *routes) deleteDoc(c *httpx.Ctx, p *apitokens.Principal) error {
	page, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var q expectedVersionQuery
	if err := h.query(c, p, apitokens.DocsWrite, &q); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := a.DeleteDoc(c.Context(), page, q.ExpectedVersion); err != nil {
		return err
	}
	return c.NoContent()
}

// moveDocBody is MoveDocBody: parent_id is required, and null moves the doc to a space root.
type moveDocBody struct {
	ExpectedVersion uint64             `json:"expected_version"`
	ParentID        httpx.Patch[id.ID] `json:"parent_id"`
	TeamspaceID     *id.ID             `json:"teamspace_id"`
	Private         *bool              `json:"private"`
	Position        *uint64            `json:"position"`
	DryRun          bool               `json:"dry_run" default:""`
}

func (h *routes) moveDoc(c *httpx.Ctx, p *apitokens.Principal) error {
	page, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body moveDocBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	if !body.ParentID.Set {
		return invalidInput()
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	moved, err := a.MoveDoc(c.Context(), page, body.ExpectedVersion, tokenapi.DocMove{ParentID: body.ParentID.Value,
		TeamspaceID: body.TeamspaceID, Private: body.Private, Position: body.Position, DryRun: body.DryRun})
	if err != nil {
		return err
	}
	return c.OK(moved)
}

func (h *routes) docVersions(c *httpx.Ctx, p *apitokens.Principal) error {
	page, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var q pageQuery
	if err := h.query(c, p, apitokens.DocsRead, &q); err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	versions, err := a.DocVersions(c.Context(), page, q.Cursor, limitOf(q.Limit))
	if err != nil {
		return err
	}
	return c.OK(List[pages.VersionSummary]{Items: versions.Items, NextCursor: versions.NextCursor})
}

func (h *routes) docVersion(c *httpx.Ctx, p *apitokens.Principal) error {
	page, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	version, err := pathID(c, "version_id")
	if err != nil {
		return err
	}
	a, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	view, err := a.DocVersion(c.Context(), page, version)
	if err != nil {
		return err
	}
	return c.OK(view)
}
