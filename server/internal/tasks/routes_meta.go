package tasks

// Owner: META (projects, project members, project trash, statuses, labels, cycles, milestones, task fields):
// the task routes and the task field routes. Project icons are D2's, project order is SOCIAL's.

import (
	"encoding/json"
	"strings"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func (h *routes) registerMeta(r *httpx.Router) {
	const ws = "/api/v1/workspaces/{workspace_id}"
	const project = ws + "/projects/{project_id}"
	r.Handle("GET "+ws+"/projects", h.listProjects)
	r.Handle("POST "+ws+"/projects", h.createProject)
	r.Handle("GET "+ws+"/projects/trash", h.listProjectTrash)
	r.Handle("PATCH "+project, h.updateProject)
	r.Handle("DELETE "+project, h.deleteProject)
	r.Handle("GET "+project+"/members", h.listProjectMembers)
	r.Handle("POST "+project+"/members", h.addProjectMember)
	r.Handle("DELETE "+project+"/members/{user_id}", h.removeProjectMember)
	r.Handle("POST "+project+"/restore", h.restoreProject)
	r.Handle("DELETE "+project+"/permanent", h.purgeProject)
	r.Handle("GET "+ws+"/projects/trash/{project_id}", h.getTrashedProject)
	r.Handle("GET "+ws+"/projects/trash/{project_id}/tasks", h.listTrashedProjectTasks)
	r.Handle("GET "+project+"/statuses", h.listStatuses)
	r.Handle("POST "+project+"/statuses", h.createStatus)
	r.Handle("POST "+project+"/statuses/reorder", h.reorderStatuses)
	r.Handle("PATCH "+project+"/statuses/{status_id}", h.updateStatus)
	r.Handle("DELETE "+project+"/statuses/{status_id}", h.deleteStatus)
	r.Handle("GET "+project+"/milestones", h.listMilestones)
	r.Handle("POST "+project+"/milestones", h.createMilestone)
	r.Handle("POST "+project+"/milestones/reorder", h.reorderMilestones)
	r.Handle("PATCH "+project+"/milestones/{milestone_id}", h.updateMilestone)
	r.Handle("DELETE "+project+"/milestones/{milestone_id}", h.deleteMilestone)
	r.Handle("GET "+project+"/cycles", h.listCycles)
	r.Handle("POST "+project+"/cycles", h.createCycle)
	r.Handle("PATCH "+project+"/cycles/{cycle_id}", h.updateCycle)
	r.Handle("DELETE "+project+"/cycles/{cycle_id}", h.deleteCycle)
	r.Handle("POST "+project+"/cycles/{cycle_id}/move-unfinished", h.moveUnfinishedCycleTasks)
	r.Handle("GET "+ws+"/labels", h.listLabels)
	r.Handle("GET "+project+"/labels", h.listProjectLabels)
	r.Handle("POST "+project+"/labels", h.createLabel)
	r.Handle("PATCH "+project+"/labels/{label_id}", h.updateLabel)
	r.Handle("DELETE "+project+"/labels/{label_id}", h.deleteLabel)
	// task field routes
	r.Handle("GET "+ws+"/task-fields", h.listTaskFields)
	r.Handle("POST "+ws+"/task-fields", h.createTaskField)
	r.Handle("PATCH "+ws+"/task-fields/{field_id}", h.updateTaskField)
	r.Handle("DELETE "+ws+"/task-fields/{field_id}", h.deleteTaskField)
	r.Handle("GET "+project+"/fields", h.listProjectTaskFields)
	r.Handle("PUT "+project+"/fields", h.setProjectTaskFields)
	r.Handle("GET "+ws+"/tasks/{task_id}/fields", h.listTaskFieldValues)
	r.Handle("PUT "+ws+"/tasks/{task_id}/fields/{field_id}", h.setTaskFieldValue)
}

// metaPage is Page{items, next_cursor: None}.
func metaPage[T any](items []T) Page[T] {
	if items == nil {
		items = []T{}
	}
	return Page[T]{Items: items}
}

// metaIDs is the workspace and actor of the session, then each named path ID (404 for one that does not parse).
func (h *routes) metaIDs(c *httpx.Ctx, names ...string) (workspaceID, actorID id.ID, ids []id.ID, err error) {
	workspaceID, actorID, err = h.scope(c)
	if err != nil {
		return id.ID{}, id.ID{}, nil, err
	}
	ids = make([]id.ID, len(names))
	for i, name := range names {
		if ids[i], err = ParseID(c.Path(name)); err != nil {
			return id.ID{}, id.ID{}, nil, err
		}
	}
	return workspaceID, actorID, ids, nil
}

// ---- projects ----

type projectBody struct {
	Name  string `json:"name"`
	Key   string `json:"key"`
	Color string `json:"color"`
	// Only the project's members see it; the creator becomes the first member. Absent: false.
	Private bool `json:"private" default:""`
}

type projectUpdateBody struct {
	Name            string `json:"name"`
	Key             string `json:"key"`
	Color           string `json:"color"`
	ExpectedVersion uint64 `json:"expected_version"`
	// Absent: unchanged.
	AutoCloseParent    *bool `json:"auto_close_parent"`
	AutoCloseSubIssues *bool `json:"auto_close_sub_issues"`
	Private            *bool `json:"private"`
}

// projectFields is the checked name, key and color of a project body.
func projectFields(name, key, colorValue string) (string, string, string, error) {
	name, err := httpx.Text(name, 200, 200, "name")
	if err != nil {
		return "", "", "", err
	}
	if key, err = projectKey(key); err != nil {
		return "", "", "", err
	}
	colorValue, err = color(colorValue)
	return name, key, colorValue, err
}

func (h *routes) listProjects(c *httpx.Ctx) error {
	page := newPageQuery()
	if err := c.DecodeQuery(&page); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	result, err := h.store.Projects(c.Context(), workspaceID, actorID, page.Cursor, page.limit())
	if err != nil {
		return Problem(err)
	}
	return c.OK(result)
}

func (h *routes) createProject(c *httpx.Ctx) error {
	var body projectBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	name, key, colorValue, err := projectFields(body.Name, body.Key, body.Color)
	if err != nil {
		return err
	}
	record, err := h.store.CreateProject(c.Context(), workspaceID, actorID, name, key, colorValue, body.Private,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.Created(record)
}

func (h *routes) updateProject(c *httpx.Ctx) error {
	var body projectUpdateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	name, key, colorValue, err := projectFields(body.Name, body.Key, body.Color)
	if err != nil {
		return err
	}
	record, err := h.store.UpdateProject(c.Context(), workspaceID, ids[0], actorID, name, key, colorValue,
		ProjectChanges{AutoCloseParent: body.AutoCloseParent, AutoCloseSubIssues: body.AutoCloseSubIssues, Private: body.Private},
		body.ExpectedVersion, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(record)
}

func (h *routes) deleteProject(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	if err := h.store.DeleteProject(c.Context(), workspaceID, ids[0], actorID, query.ExpectedVersion, c.RequestID(),
		timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

func (h *routes) restoreProject(c *httpx.Ctx) error {
	var body restoreBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	record, err := h.store.RestoreProject(c.Context(), workspaceID, ids[0], actorID, body.ExpectedVersion, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(record)
}

func (h *routes) purgeProject(c *httpx.Ctx) error {
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	if err := h.store.PurgeProject(c.Context(), workspaceID, ids[0], actorID, c.RequestID(), timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

func (h *routes) listProjectTrash(c *httpx.Ctx) error {
	page := newPageQuery()
	if err := c.DecodeQuery(&page); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	result, err := h.store.ProjectTrash(c.Context(), workspaceID, actorID, page.Cursor, page.limit(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(result)
}

func (h *routes) getTrashedProject(c *httpx.Ctx) error {
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	record, err := h.store.TrashedProject(c.Context(), workspaceID, ids[0], actorID, timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(record)
}

func (h *routes) listTrashedProjectTasks(c *httpx.Ctx) error {
	page := newPageQuery()
	if err := c.DecodeQuery(&page); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	result, err := h.store.TrashedProjectTasks(c.Context(), workspaceID, ids[0], actorID, page.Cursor, page.limit(),
		timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(result)
}

// ---- project members ----

type projectMemberBody struct {
	// An active workspace member who is not a guest.
	UserID string `json:"user_id"`
}

func (h *routes) listProjectMembers(c *httpx.Ctx) error {
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	members, err := h.store.ProjectMembers(c.Context(), workspaceID, ids[0], actorID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(members)
}

func (h *routes) addProjectMember(c *httpx.Ctx) error {
	var body projectMemberBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	userID, err := id.Parse(body.UserID)
	if err != nil {
		return httpx.Validation("user_id")
	}
	member, err := h.store.AddProjectMember(c.Context(), workspaceID, ids[0], actorID, userID, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.Created(member)
}

func (h *routes) removeProjectMember(c *httpx.Ctx) error {
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id", "user_id")
	if err != nil {
		return err
	}
	if err := h.store.RemoveProjectMember(c.Context(), workspaceID, ids[0], actorID, ids[1], c.RequestID(),
		timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

// ---- statuses ----

type statusBody struct {
	Name        string `json:"name"`
	Description string `json:"description" default:""`
	Color       string `json:"color"`
	Category    string `json:"category"`
	Position    *int64 `json:"position"`
}

type statusUpdateBody struct {
	Name string `json:"name"`
	// Status descriptions are not nullable: absent keeps, a string replaces, null is a 422.
	Description     httpx.Patch[string] `json:"description"`
	Color           string              `json:"color"`
	Category        string              `json:"category"`
	Position        int64               `json:"position"`
	ExpectedVersion uint64              `json:"expected_version"`
}

func (h *routes) listStatuses(c *httpx.Ctx) error {
	page := newPageQuery()
	if err := c.DecodeQuery(&page); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	result, err := h.store.Statuses(c.Context(), workspaceID, ids[0], actorID, page.Cursor, page.limit())
	if err != nil {
		return Problem(err)
	}
	return c.OK(result)
}

func (h *routes) createStatus(c *httpx.Ctx) error {
	var body statusBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	name, err := httpx.Text(body.Name, 200, 200, "name")
	if err != nil {
		return err
	}
	description, err := httpx.Bounded(body.Description, 20_000, 20_000, "description")
	if err != nil {
		return err
	}
	colorValue, err := color(body.Color)
	if err != nil {
		return err
	}
	categoryValue, err := category(body.Category)
	if err != nil {
		return err
	}
	record, err := h.store.CreateStatus(c.Context(), workspaceID, ids[0], actorID, name, description, colorValue,
		categoryValue, body.Position, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.Created(record)
}

func (h *routes) updateStatus(c *httpx.Ctx) error {
	var body statusUpdateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id", "status_id")
	if err != nil {
		return err
	}
	name, err := httpx.Text(body.Name, 200, 200, "name")
	if err != nil {
		return err
	}
	var description *string
	if body.Description.Set {
		if body.Description.Value == nil {
			return httpx.Validation("description")
		}
		value, err := httpx.Bounded(*body.Description.Value, 20_000, 20_000, "description")
		if err != nil {
			return err
		}
		description = &value
	}
	colorValue, err := color(body.Color)
	if err != nil {
		return err
	}
	categoryValue, err := category(body.Category)
	if err != nil {
		return err
	}
	record, err := h.store.UpdateStatus(c.Context(), workspaceID, ids[0], ids[1], actorID, name, description, colorValue,
		categoryValue, body.Position, body.ExpectedVersion, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(record)
}

func (h *routes) deleteStatus(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id", "status_id")
	if err != nil {
		return err
	}
	if err := h.store.DeleteStatus(c.Context(), workspaceID, ids[0], ids[1], actorID, query.ExpectedVersion, c.RequestID(),
		timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

// reorderItems decodes a reorder body; the 400 of an item without a field comes before authentication.
func reorderItems(c *httpx.Ctx) (reorderBody, error) {
	var body reorderBody
	if err := c.DecodeJSON(&body); err != nil {
		return body, err
	}
	return body, body.decoded()
}

func (h *routes) reorderStatuses(c *httpx.Ctx) error {
	body, err := reorderItems(c)
	if err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	items, err := parseReorder(body.Items)
	if err != nil {
		return err
	}
	statuses, err := h.store.ReorderStatuses(c.Context(), workspaceID, ids[0], actorID, items, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(metaPage(statuses))
}

// ---- milestones and cycles ----

type milestoneBody struct {
	Name        string            `json:"name"`
	Description *string           `json:"description"`
	TargetAt    *timestamp.Millis `json:"target_at"`
}

// milestoneUpdateBody: absent fields stay; null clears description and target_at.
type milestoneUpdateBody struct {
	ExpectedVersion uint64                        `json:"expected_version"`
	Name            *string                       `json:"name"`
	Description     httpx.Patch[string]           `json:"description"`
	TargetAt        httpx.Patch[timestamp.Millis] `json:"target_at"`
	Position        *int64                        `json:"position"`
}

type cycleBody struct {
	Name     *string          `json:"name"`
	StartsAt timestamp.Millis `json:"starts_at"`
	// Exclusive; must be after starts_at.
	EndsAt timestamp.Millis `json:"ends_at"`
}

// cycleUpdateBody: absent fields stay; null clears name.
type cycleUpdateBody struct {
	ExpectedVersion uint64              `json:"expected_version"`
	Name            httpx.Patch[string] `json:"name"`
	StartsAt        *timestamp.Millis   `json:"starts_at"`
	EndsAt          *timestamp.Millis   `json:"ends_at"`
}

// planDescription is an optional description: blank is none (plan_description).
func planDescription(value *string) (*string, error) {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil, nil
	}
	description, err := httpx.Bounded(*value, 20_000, 20_000, "description")
	return &description, err
}

// cycleName is an optional cycle name, trimmed: blank is none (cycle_name).
func cycleName(value *string) (*string, error) {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil, nil
	}
	name, err := httpx.Text(*value, 200, 200, "name")
	return &name, err
}

func (h *routes) listMilestones(c *httpx.Ctx) error {
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	milestones, err := h.store.Milestones(c.Context(), workspaceID, ids[0], actorID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(metaPage(milestones))
}

func (h *routes) createMilestone(c *httpx.Ctx) error {
	var body milestoneBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	name, err := httpx.Text(body.Name, 200, 200, "name")
	if err != nil {
		return err
	}
	description, err := planDescription(body.Description)
	if err != nil {
		return err
	}
	record, err := h.store.CreateMilestone(c.Context(), workspaceID, ids[0], actorID, name, description, body.TargetAt,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.Created(record)
}

func (h *routes) updateMilestone(c *httpx.Ctx) error {
	var body milestoneUpdateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id", "milestone_id")
	if err != nil {
		return err
	}
	changes := MilestoneChanges{TargetAt: body.TargetAt, Position: body.Position}
	if body.Name != nil {
		name, err := httpx.Text(*body.Name, 200, 200, "name")
		if err != nil {
			return err
		}
		changes.Name = &name
	}
	if body.Description.Set {
		changes.Description.Set = true
		if changes.Description.Value, err = planDescription(body.Description.Value); err != nil {
			return err
		}
	}
	record, err := h.store.UpdateMilestone(c.Context(), workspaceID, ids[0], ids[1], actorID, changes, body.ExpectedVersion,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(record)
}

func (h *routes) deleteMilestone(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id", "milestone_id")
	if err != nil {
		return err
	}
	if err := h.store.DeleteMilestone(c.Context(), workspaceID, ids[0], ids[1], actorID, query.ExpectedVersion,
		c.RequestID(), timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

func (h *routes) reorderMilestones(c *httpx.Ctx) error {
	body, err := reorderItems(c)
	if err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	items, err := parseReorder(body.Items)
	if err != nil {
		return err
	}
	milestones, err := h.store.ReorderMilestones(c.Context(), workspaceID, ids[0], actorID, items, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(metaPage(milestones))
}

func (h *routes) listCycles(c *httpx.Ctx) error {
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	cycles, err := h.store.Cycles(c.Context(), workspaceID, ids[0], actorID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(metaPage(cycles))
}

func (h *routes) createCycle(c *httpx.Ctx) error {
	var body cycleBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	name, err := cycleName(body.Name)
	if err != nil {
		return err
	}
	record, err := h.store.CreateCycle(c.Context(), workspaceID, ids[0], actorID, name, body.StartsAt, body.EndsAt,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.Created(record)
}

func (h *routes) updateCycle(c *httpx.Ctx) error {
	var body cycleUpdateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id", "cycle_id")
	if err != nil {
		return err
	}
	changes := CycleChanges{StartsAt: body.StartsAt, EndsAt: body.EndsAt}
	if body.Name.Set {
		changes.Name.Set = true
		if changes.Name.Value, err = cycleName(body.Name.Value); err != nil {
			return err
		}
	}
	record, err := h.store.UpdateCycle(c.Context(), workspaceID, ids[0], ids[1], actorID, changes, body.ExpectedVersion,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(record)
}

func (h *routes) deleteCycle(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id", "cycle_id")
	if err != nil {
		return err
	}
	if err := h.store.DeleteCycle(c.Context(), workspaceID, ids[0], ids[1], actorID, query.ExpectedVersion, c.RequestID(),
		timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

func (h *routes) moveUnfinishedCycleTasks(c *httpx.Ctx) error {
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id", "cycle_id")
	if err != nil {
		return err
	}
	outcome, err := h.store.MoveUnfinishedTasks(c.Context(), workspaceID, ids[0], ids[1], actorID, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(outcome)
}

// ---- labels ----

type labelBody struct {
	Name  string `json:"name"`
	Color string `json:"color"`
}

type labelUpdateBody struct {
	Name            string `json:"name"`
	Color           string `json:"color"`
	ExpectedVersion uint64 `json:"expected_version"`
}

// labelFields is the checked name and color of a label body.
func labelFields(name, colorValue string) (string, string, error) {
	name, err := httpx.Text(name, 100, 100, "name")
	if err != nil {
		return "", "", err
	}
	colorValue, err = color(colorValue)
	return name, colorValue, err
}

// The labels of every project, for views across projects.
func (h *routes) listLabels(c *httpx.Ctx) error {
	page := newPageQuery()
	if err := c.DecodeQuery(&page); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	result, err := h.store.Labels(c.Context(), workspaceID, nil, actorID, page.Cursor, page.limit())
	if err != nil {
		return Problem(err)
	}
	return c.OK(result)
}

func (h *routes) listProjectLabels(c *httpx.Ctx) error {
	page := newPageQuery()
	if err := c.DecodeQuery(&page); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	result, err := h.store.Labels(c.Context(), workspaceID, &ids[0], actorID, page.Cursor, page.limit())
	if err != nil {
		return Problem(err)
	}
	return c.OK(result)
}

func (h *routes) createLabel(c *httpx.Ctx) error {
	var body labelBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	name, colorValue, err := labelFields(body.Name, body.Color)
	if err != nil {
		return err
	}
	record, err := h.store.CreateLabel(c.Context(), workspaceID, ids[0], actorID, name, colorValue, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.Created(record)
}

func (h *routes) updateLabel(c *httpx.Ctx) error {
	var body labelUpdateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id", "label_id")
	if err != nil {
		return err
	}
	name, colorValue, err := labelFields(body.Name, body.Color)
	if err != nil {
		return err
	}
	record, err := h.store.UpdateLabel(c.Context(), workspaceID, ids[0], ids[1], actorID, name, colorValue,
		body.ExpectedVersion, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(record)
}

func (h *routes) deleteLabel(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id", "label_id")
	if err != nil {
		return err
	}
	if err := h.store.DeleteLabel(c.Context(), workspaceID, ids[0], ids[1], actorID, query.ExpectedVersion, c.RequestID(),
		timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

// ---- task fields ----

// fieldKindInput is a TaskFieldKind of a body: an unknown kind is a 400.
type fieldKindInput TaskFieldKind

func (k *fieldKindInput) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	kind, err := parseFieldKind(text)
	if err != nil {
		return err
	}
	*k = fieldKindInput(kind)
	return nil
}

// optionInput is TaskFieldOptionInput as decoded: DecodeJSON checks only top-level fields, so a missing or null
// name or color is checked in optionInputs.
type optionInput struct {
	ID    *string `json:"id"`
	Name  *string `json:"name"`
	Color *string `json:"color"`
}

// optionInputs is the 400 of an option without a name or color (the body is rejected), else the inputs.
func optionInputs(options []optionInput) ([]TaskFieldOptionInput, error) {
	inputs := make([]TaskFieldOptionInput, 0, len(options))
	for _, option := range options {
		if option.Name == nil || option.Color == nil {
			return nil, invalidBody()
		}
		inputs = append(inputs, TaskFieldOptionInput{ID: option.ID, Name: *option.Name, Color: *option.Color})
	}
	return inputs, nil
}

type taskFieldBody struct {
	Name string         `json:"name"`
	Kind fieldKindInput `json:"kind"`
	// The choices of a select or multi_select field. Absent: none.
	Options []optionInput `json:"options" default:""`
}

type taskFieldUpdateBody struct {
	// Absent: unchanged.
	Name *string `json:"name"`
	// Absent: unchanged. Replaces every option: send the id of an option to keep it.
	Options         *[]optionInput `json:"options"`
	ExpectedVersion uint64         `json:"expected_version"`
}

type projectTaskFieldsBody struct {
	// Every field the project shows, in order; a field that is not listed is removed.
	FieldIDs []string `json:"field_ids"`
}

// taskFieldValueBody: value is required and may be null (a JSON value), so it is a Patch: Set false is a
// missing field.
type taskFieldValueBody struct {
	Value httpx.Patch[json.RawMessage] `json:"value"`
}

// fieldName is a trimmed name of 1 to 100 characters (field_name).
func fieldName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 100 {
		return "", httpx.Validation("name")
	}
	return name, nil
}

func (h *routes) listTaskFields(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	fields, err := h.store.TaskFields(c.Context(), workspaceID, actorID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(metaPage(fields))
}

func (h *routes) createTaskField(c *httpx.Ctx) error {
	var body taskFieldBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	inputs, err := optionInputs(body.Options)
	if err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	name, err := fieldName(body.Name)
	if err != nil {
		return err
	}
	record, err := h.store.CreateTaskField(c.Context(), workspaceID, actorID, name, TaskFieldKind(body.Kind), inputs,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.Created(record)
}

func (h *routes) updateTaskField(c *httpx.Ctx) error {
	var body taskFieldUpdateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	var inputs *[]TaskFieldOptionInput
	if body.Options != nil {
		decoded, err := optionInputs(*body.Options)
		if err != nil {
			return err
		}
		inputs = &decoded
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "field_id")
	if err != nil {
		return err
	}
	var name *string
	if body.Name != nil {
		value, err := fieldName(*body.Name)
		if err != nil {
			return err
		}
		name = &value
	}
	record, err := h.store.UpdateTaskField(c.Context(), workspaceID, ids[0], actorID, name, inputs, body.ExpectedVersion,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(record)
}

func (h *routes) deleteTaskField(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "field_id")
	if err != nil {
		return err
	}
	if err := h.store.DeleteTaskField(c.Context(), workspaceID, ids[0], actorID, query.ExpectedVersion, c.RequestID(),
		timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

func (h *routes) listProjectTaskFields(c *httpx.Ctx) error {
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	fields, err := h.store.ProjectTaskFields(c.Context(), workspaceID, ids[0], actorID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(metaPage(fields))
}

func (h *routes) setProjectTaskFields(c *httpx.Ctx) error {
	var body projectTaskFieldsBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "project_id")
	if err != nil {
		return err
	}
	fieldIDs := make([]id.ID, 0, len(body.FieldIDs))
	for _, value := range body.FieldIDs {
		fieldID, err := id.Parse(value)
		if err != nil {
			return httpx.Validation("field_ids")
		}
		fieldIDs = append(fieldIDs, fieldID)
	}
	fields, err := h.store.SetProjectTaskFields(c.Context(), workspaceID, ids[0], actorID, fieldIDs, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(metaPage(fields))
}

func (h *routes) listTaskFieldValues(c *httpx.Ctx) error {
	workspaceID, actorID, ids, err := h.metaIDs(c, "task_id")
	if err != nil {
		return err
	}
	values, err := h.store.TaskFieldValues(c.Context(), workspaceID, ids[0], actorID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(metaPage(values))
}

func (h *routes) setTaskFieldValue(c *httpx.Ctx) error {
	var body taskFieldValueBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	if !body.Value.Set {
		return invalidBody()
	}
	var value any
	if body.Value.Value != nil {
		parsed, err := doc.Parse(*body.Value.Value)
		if err != nil {
			return invalidBody()
		}
		value = parsed
	}
	workspaceID, actorID, ids, err := h.metaIDs(c, "task_id", "field_id")
	if err != nil {
		return err
	}
	values, err := h.store.SetTaskFieldValue(c.Context(), workspaceID, ids[0], ids[1], actorID, value, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(metaPage(values))
}
