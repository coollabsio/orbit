package orbitimport

// The task side of an import: teamspaces (matched by name, else created), projects with
// their statuses, labels, milestones, cycles and fields (the task field gallery comes first, see fields.go), then the
// tasks (parents first) with their attachments, comments, time entries, relations and field values. Only in a
// full import.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/notion"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
)

const (
	// timeEntryBatch is the time entries per write transaction and INSERT (12 binds each).
	timeEntryBatch = 200
	// maxDepth is the sub-task levels kept below a root; a deeper task (or a parent cycle) starts a new tree.
	maxDepth = 50
)

// projectContext is the Orbit side of one imported project.
type projectContext struct {
	projectID id.ID
	// statuses is source status id → status id.
	statuses map[string]id.ID
	// statusesByName is lowercase status name → status id, for a task whose status is not in workspace.json.
	statusesByName map[string]id.ID
	openStatus     id.ID
	// labels, milestones and cycles are source id → id here.
	labels     map[string]id.ID
	milestones map[string]id.ID
	cycles     map[string]id.ID
}

// planTasks lists the tasks of the selected projects, parents before sub-tasks.
func planTasks(r *run) ([]item, error) {
	type listedTask struct {
		id     string
		parent *string
		path   string
		title  string
	}
	var listed []listedTask
	for _, path := range r.archive.Paths("tasks/", ".json") {
		var task Task
		if err := r.archive.ReadJSON(path, &task); err != nil {
			return nil, err
		}
		if task.ID == "" || !slices.Contains(r.selection.ProjectIDs, task.ProjectID) {
			continue
		}
		listed = append(listed, listedTask{task.ID, task.ParentTaskID, path, taskLabel(task.Key, task.Title)})
	}
	index := make(map[string]int, len(listed))
	for position, task := range listed {
		index[task.id] = position
	}
	parents := make([]*string, len(listed))
	for position, task := range listed {
		parents[position] = task.parent
	}
	depth := treeDepths(parents, index)
	order := make([]int, len(listed))
	for position := range order {
		order[position] = position
	}
	slices.SortStableFunc(order, func(a, b int) int {
		if depth[a] != depth[b] {
			return depth[a] - depth[b]
		}
		return strings.Compare(listed[a].path, listed[b].path)
	})
	items := make([]item, 0, len(order))
	for _, position := range order {
		task := listed[position]
		var parent *string
		if depth[position] > 0 && task.parent != nil {
			if parentPosition, ok := index[*task.parent]; ok {
				parent = ptr(listed[parentPosition].id)
			}
		}
		items = append(items, item{kind: "task", sourceID: task.id, parentID: parent, path: task.path,
			title: notion.Clamp(task.title, 500, 2_000), state: "pending"})
	}
	return items, nil
}

func taskLabel(key, title string) string {
	key, title = taskimport.TrimSpace(key), taskimport.TrimSpace(title)
	switch {
	case key == "":
		return title
	case title == "":
		return key
	}
	return key + " " + title
}

// importStructure imports the teamspaces and projects (with statuses, labels, milestones and cycles) of the
// selection.
func (s *Service) importStructure(ctx context.Context, r *run, workspace *Workspace) error {
	if err := s.importFields(ctx, r, workspace); err != nil {
		return err
	}
	fields, err := s.fieldMapOf(ctx, r, workspace)
	if err != nil {
		return err
	}
	teamspaceItems, err := s.loadItems(ctx, r.importID, "teamspace")
	if err != nil {
		return err
	}
	for i := range teamspaceItems {
		it := &teamspaceItems[i]
		if it.state == "filled" || it.state == "failed" {
			continue
		}
		var teamspace *Teamspace
		for t := range workspace.Teamspaces {
			if workspace.Teamspaces[t].ID == it.sourceID {
				teamspace = &workspace.Teamspaces[t]
				break
			}
		}
		if _, err := s.step(ctx, r, it, func() error {
			if teamspace == nil {
				return taskimport.ItemFailure("The teamspace is not in the archive.")
			}
			return s.ensureTeamspace(ctx, r, it, teamspace)
		}); err != nil {
			return err
		}
	}
	projectItems, err := s.loadItems(ctx, r.importID, "project")
	if err != nil {
		return err
	}
	for index := range projectItems {
		it := &projectItems[index]
		if it.state == "filled" || it.state == "failed" {
			continue
		}
		var project *Project
		for p := range workspace.Projects {
			if workspace.Projects[p].ID == it.sourceID {
				project = &workspace.Projects[p]
				break
			}
		}
		if _, err := s.step(ctx, r, it, func() error {
			if project == nil {
				return taskimport.ItemFailure("The project is not in the archive.")
			}
			return s.ensureProjectStructure(ctx, r, it, project, index, fields)
		}); err != nil {
			return err
		}
	}
	return nil
}

// ensureTeamspace uses the teamspace an earlier import made, else one here with the same name, else a new one.
func (s *Service) ensureTeamspace(ctx context.Context, r *run, it *item, teamspace *Teamspace) error {
	existing := it.orbitID
	if existing == nil {
		found, err := s.linked(ctx, r, "teamspace", teamspace.ID)
		if err != nil {
			return err
		}
		existing = found
	}
	var teamspaceID id.ID
	if existing != nil {
		teamspaceID = *existing
	} else {
		name := notion.Clamp(taskimport.TrimSpace(teamspace.Name), 100, 400)
		var sameName string
		err := s.db.Pool().QueryRowContext(ctx, "SELECT id FROM teamspaces WHERE workspace_id = $1 AND "+
			"lower(name) = lower($2) ORDER BY position LIMIT 1", r.workspaceID, name).Scan(&sameName)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if parsed, parseErr := id.Parse(sameName); err == nil && parseErr == nil {
			teamspaceID = parsed
		} else {
			if name == "" {
				name = "Imported"
			}
			created, err := s.teamspaces.Create(ctx, r.workspaceID, r.userID, name, teamspace.Icon, r.requestID,
				timestamp.Now())
			if err != nil {
				return teamspaceFailure(err)
			}
			teamspaceID = created.ID
		}
	}
	if it.orbitID == nil {
		if err := s.setOrbitID(ctx, r, it, teamspaceID); err != nil {
			return err
		}
	}
	return s.setItemState(ctx, r, it, "filled")
}

// teamspaceFailure maps a TeamspaceError: a database error is transient, NotFound means the member left, anything
// else is refused.
func teamspaceFailure(err error) error {
	var conflict *teamspaces.VersionConflictError
	switch {
	case errors.Is(err, teamspaces.ErrNotFound):
		return taskimport.FatalFailure(memberLeftText)
	case errors.As(err, &conflict) || slices.ContainsFunc([]error{teamspaces.ErrForbidden, teamspaces.ErrNotEmpty,
		teamspaces.ErrLastTeamspace, teamspaces.ErrProjectNotFound, teamspaces.ErrProjectTaken},
		func(known error) bool { return errors.Is(err, known) }):
		return taskimport.ItemFailure("Orbit refused the teamspace: " + err.Error() + ".")
	}
	return taskimport.TransientFailure("database error: " + err.Error())
}

// ensureProjectStructure creates the project under its recorded id, then a status for each source status (same
// name reused) and a label, milestone (same name reused) and cycle (same number and dates reused) for each source
// one, then the source project's fields after the ones it shows.
func (s *Service) ensureProjectStructure(ctx context.Context, r *run, it *item, project *Project, index int,
	fields fieldMap) error {
	projectID, existing, err := s.itemID(ctx, r, it)
	if err != nil {
		return err
	}
	if !existing {
		keySource := project.Key
		if taskimport.TrimSpace(project.Key) == "" {
			keySource = project.Name
		}
		color := project.Color
		if !isHexColor(color) {
			color = taskimport.ProjectColors[index%len(taskimport.ProjectColors)]
		}
		if err := taskimport.EnsureProject(ctx, s.db, s.tasks, taskimport.NewProject{
			ID:           projectID,
			WorkspaceID:  r.workspaceID,
			UserID:       r.userID,
			Name:         project.Name,
			FallbackName: "Imported project",
			KeyBase:      taskimport.ProjectKeyBase(keySource, "IMP"),
			Color:        color,
			RequestID:    r.requestID,
		}); err != nil {
			return err
		}
		r.report.Created.Projects++
	}
	if err := s.setItemState(ctx, r, it, "created"); err != nil {
		return err
	}

	statuses, err := taskimport.ProjectStatuses(ctx, s.db.Pool(), projectID)
	if err != nil {
		return err
	}
	for _, status := range project.Statuses {
		if linked, err := s.linked(ctx, r, "status", status.ID); err != nil || linked != nil {
			if err != nil {
				return err
			}
			continue
		}
		name := notion.Clamp(taskimport.TrimSpace(status.Name), 100, 100)
		if name == "" {
			name = "Untitled status"
		}
		category := "unstarted"
		switch status.Category {
		case "started", "completed":
			category = status.Category
		// Orbit's Duplicate status is entered only through a duplicate relation.
		case "cancelled", "duplicate":
			category = "cancelled"
		}
		var statusID *id.ID
		for _, existing := range statuses {
			if existing.Category != "duplicate" && sameStatusName(existing.Name, name) {
				statusID = ptr(existing.ID)
				break
			}
		}
		if statusID == nil && status.Category == "duplicate" {
			for _, existing := range statuses {
				if existing.Category == "cancelled" {
					statusID = ptr(existing.ID)
					break
				}
			}
		}
		if statusID == nil {
			color := status.Color
			if !isHexColor(color) {
				color = taskimport.CategoryColor(category)
			}
			created, err := s.tasks.CreateStatus(ctx, r.workspaceID, projectID, r.userID, name,
				notion.Clamp(status.Description, 500, 2_000), color, category, nil, r.requestID, timestamp.Now())
			if err != nil {
				return err
			}
			statuses = append(statuses, taskimport.Status{ID: created.ID, Name: name, Category: category})
			statusID = &created.ID
		}
		if err := s.recordLink(ctx, r, "status", status.ID, *statusID); err != nil {
			return err
		}
	}
	for position, label := range project.Labels {
		if linked, err := s.linked(ctx, r, "label", label.ID); err != nil || linked != nil {
			if err != nil {
				return err
			}
			continue
		}
		name := notion.Clamp(taskimport.TrimSpace(label.Name), 100, 100)
		if name == "" {
			continue
		}
		color := label.Color
		if !isHexColor(color) {
			color = taskimport.LabelColors[position%len(taskimport.LabelColors)]
		}
		labelID, err := taskimport.FindOrCreateLabel(ctx, s.db, s.tasks, r.workspaceID, projectID, r.userID, name,
			color, r.requestID)
		if err != nil {
			return err
		}
		if err := s.recordLink(ctx, r, "label", label.ID, labelID); err != nil {
			return err
		}
	}
	for _, milestone := range project.Milestones {
		if linked, err := s.linked(ctx, r, "milestone", milestone.ID); err != nil || linked != nil {
			if err != nil {
				return err
			}
			continue
		}
		name := notion.Clamp(taskimport.TrimSpace(milestone.Name), 200, 200)
		if name == "" {
			continue
		}
		var description *string
		if milestone.Description != nil {
			if text := notion.Clamp(taskimport.TrimSpace(*milestone.Description), 20_000, 20_000); text != "" {
				description = &text
			}
		}
		milestoneID, err := taskimport.FindOrCreateMilestone(ctx, s.db, s.tasks, r.workspaceID, projectID, r.userID,
			name, description, instant(milestone.TargetAt), r.requestID)
		if err != nil {
			return err
		}
		if err := s.recordLink(ctx, r, "milestone", milestone.ID, milestoneID); err != nil {
			return err
		}
	}
	for _, cycle := range project.Cycles {
		if linked, err := s.linked(ctx, r, "cycle", cycle.ID); err != nil || linked != nil {
			if err != nil {
				return err
			}
			continue
		}
		startsAt, startOK := taskimport.ParseInstantMillis(cycle.StartsAt)
		endsAt, endOK := taskimport.ParseInstantMillis(cycle.EndsAt)
		if !startOK || !endOK {
			continue
		}
		var name *string
		if cycle.Name != nil {
			if trimmed := notion.Clamp(taskimport.TrimSpace(*cycle.Name), 200, 200); trimmed != "" {
				name = &trimmed
			}
		}
		// A cycle that overlaps one the project already has, or whose number a cycle with other dates holds, is
		// left out with its tasks' links.
		cycleID, ok, err := s.tasks.FindOrCreateCycle(ctx, r.workspaceID, projectID, r.userID, cycle.Number, name,
			timestamp.FromMillis(startsAt), timestamp.FromMillis(endsAt), r.requestID, timestamp.Now())
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := s.recordLink(ctx, r, "cycle", cycle.ID, cycleID); err != nil {
			return err
		}
	}
	if err := s.importProjectFields(ctx, r, project, projectID, fields); err != nil {
		return err
	}
	return s.setItemState(ctx, r, it, "filled")
}

// instant is an optional source time, nil when missing or unparseable.
func instant(value *string) *timestamp.Millis {
	if value == nil {
		return nil
	}
	millis, ok := taskimport.ParseInstantMillis(*value)
	if !ok {
		return nil
	}
	return ptr(timestamp.FromMillis(millis))
}

// projectContexts are the statuses, labels, milestones and cycles of the imported projects, from the links.
func (s *Service) projectContexts(ctx context.Context, r *run, workspace *Workspace) (map[string]projectContext,
	error) {
	contexts := map[string]projectContext{}
	linkAll := func(kind string, sourceIDs []string) (map[string]id.ID, error) {
		found := map[string]id.ID{}
		for _, sourceID := range sourceIDs {
			linked, err := s.linked(ctx, r, kind, sourceID)
			if err != nil {
				return nil, err
			}
			if linked != nil {
				found[sourceID] = *linked
			}
		}
		return found, nil
	}
	for p := range workspace.Projects {
		project := &workspace.Projects[p]
		if !slices.Contains(r.selection.ProjectIDs, project.ID) {
			continue
		}
		projectID, err := s.linked(ctx, r, "project", project.ID)
		if err != nil {
			return nil, err
		}
		if projectID == nil {
			continue
		}
		statuses, err := taskimport.ProjectStatuses(ctx, s.db.Pool(), *projectID)
		if err != nil {
			return nil, err
		}
		var statusIDs, labelIDs, milestoneIDs, cycleIDs []string
		for _, status := range project.Statuses {
			statusIDs = append(statusIDs, status.ID)
		}
		for _, label := range project.Labels {
			labelIDs = append(labelIDs, label.ID)
		}
		for _, milestone := range project.Milestones {
			milestoneIDs = append(milestoneIDs, milestone.ID)
		}
		for _, cycle := range project.Cycles {
			cycleIDs = append(cycleIDs, cycle.ID)
		}
		bySource, err := linkAll("status", statusIDs)
		if err != nil {
			return nil, err
		}
		var openStatus *id.ID
		for _, status := range statuses {
			if status.Category == "unstarted" {
				openStatus = ptr(status.ID)
				break
			}
		}
		if openStatus == nil {
			for _, status := range statuses {
				if status.Category != "duplicate" {
					openStatus = ptr(status.ID)
					break
				}
			}
		}
		if openStatus == nil {
			return nil, taskimport.FatalFailure("The project has no open status.")
		}
		labels, err := linkAll("label", labelIDs)
		if err != nil {
			return nil, err
		}
		milestones, err := linkAll("milestone", milestoneIDs)
		if err != nil {
			return nil, err
		}
		cycles, err := linkAll("cycle", cycleIDs)
		if err != nil {
			return nil, err
		}
		byName := map[string]id.ID{}
		for _, status := range statuses {
			if status.Category != "duplicate" {
				byName[strings.ToLower(taskimport.TrimSpace(status.Name))] = status.ID
			}
		}
		contexts[project.ID] = projectContext{projectID: *projectID, statuses: bySource, statusesByName: byName,
			openStatus: *openStatus, labels: labels, milestones: milestones, cycles: cycles}
	}
	return contexts, nil
}

// importTasks creates every task (parents first), then fills each with files, comments and relations.
func (s *Service) importTasks(ctx context.Context, r *run, workspace *Workspace) error {
	projects, err := s.projectContexts(ctx, r, workspace)
	if err != nil {
		return err
	}
	fields, err := s.fieldMapOf(ctx, r, workspace)
	if err != nil {
		return err
	}
	items, err := s.loadItems(ctx, r.importID, "task")
	if err != nil {
		return err
	}
	for index := range items {
		it := &items[index]
		if it.state != "pending" {
			continue
		}
		var parent *id.ID
		if it.parentID != nil {
			for _, other := range items {
				if other.sourceID == *it.parentID && (other.state == "created" || other.state == "filled") {
					parent = other.orbitID
					break
				}
			}
		}
		if _, err := s.step(ctx, r, it, func() error {
			return s.createTask(ctx, r, it, parent, projects)
		}); err != nil {
			return err
		}
	}
	if err := s.saveReport(ctx, r); err != nil {
		return err
	}
	for index := range items {
		it := &items[index]
		if it.state != "created" {
			continue
		}
		filled, err := s.step(ctx, r, it, func() error {
			if err := s.fillTask(ctx, r, it, fields); err != nil {
				return err
			}
			return s.setItemState(ctx, r, it, "filled")
		})
		if err != nil {
			return err
		}
		if filled {
			if err := s.saveReport(ctx, r); err != nil {
				return err
			}
		}
	}
	return s.importViews(ctx, r, workspace.SavedViews, fields)
}

func readTask(r *run, path string) (Task, error) {
	var task Task
	if err := r.archive.ReadJSON(path, &task); err != nil {
		return Task{}, taskimport.ItemFailure(err.Error())
	}
	return task, nil
}

func (s *Service) createTask(ctx context.Context, r *run, it *item, parent *id.ID,
	projects map[string]projectContext) error {
	taskID, existing, err := s.itemID(ctx, r, it)
	if err != nil {
		return err
	}
	if !existing {
		task, err := readTask(r, it.path)
		if err != nil {
			return err
		}
		target, ok := projects[task.ProjectID]
		if !ok {
			return taskimport.ItemFailure("Its project could not be imported.")
		}
		statusID, ok := target.statuses[task.Status.ID]
		if !ok && task.Status.Name != nil {
			statusID, ok = target.statusesByName[strings.ToLower(taskimport.TrimSpace(*task.Status.Name))]
		}
		if !ok {
			statusID = target.openStatus
		}
		var assigneeIDs []id.ID
		var unmatchedAssignees []string
		for _, person := range task.Assignees {
			member := r.member(person.ID, person.Name)
			switch {
			case member == nil:
				unmatchedAssignees = append(unmatchedAssignees, r.nameOf(person.ID, person.Name))
			case !slices.Contains(assigneeIDs, *member):
				assigneeIDs = append(assigneeIDs, *member)
			}
		}
		actorID := r.userID
		var unmatchedCreator *string
		if task.Creator != nil {
			member := r.member(task.Creator.ID, task.Creator.Name)
			name := r.nameOf(task.Creator.ID, task.Creator.Name)
			if member != nil {
				actorID = *member
			} else {
				unmatchedCreator = &name
			}
		}
		var labelIDs []id.ID
		for _, label := range task.Labels {
			if labelID, ok := target.labels[label.ID]; ok && !slices.Contains(labelIDs, labelID) {
				labelIDs = append(labelIDs, labelID)
			}
		}
		title := notion.Clamp(taskimport.TrimSpace(task.Title), 500, 500)
		if title == "" {
			title = "Untitled task"
		}
		var sourceURL *string
		if task.SourceURL != nil && strings.HasPrefix(*task.SourceURL, "https://") && len(*task.SourceURL) <= 2_048 {
			sourceURL = task.SourceURL
		}
		priority := "none"
		switch task.Priority {
		case "low", "medium", "high", "urgent":
			priority = task.Priority
		}
		input := tasks.CreateTask{
			ProjectID:    target.projectID,
			StatusID:     statusID,
			Title:        title,
			Description:  description(&task, task.Description, unmatchedAssignees, unmatchedCreator),
			SourceURL:    sourceURL,
			Priority:     priority,
			AssigneeIDs:  assigneeIDs,
			LabelIDs:     labelIDs,
			DueStartAt:   instant(task.DueStartAt),
			DueAt:        instant(task.DueAt),
			ParentTaskID: parent,
		}
		if task.Milestone != nil {
			if milestoneID, ok := target.milestones[task.Milestone.ID]; ok {
				input.MilestoneID = &milestoneID
			}
		}
		if task.Cycle != nil {
			if cycleID, ok := target.cycles[task.Cycle.ID]; ok {
				input.CycleID = &cycleID
			}
		}
		if task.Estimate != nil && *task.Estimate >= 0 && *task.Estimate <= 1_000 {
			input.Estimate = task.Estimate
		}
		imported := tasks.ImportedTask{Trashed: task.Deleted, CompletedAt: instant(task.CompletedAt)}
		createdAt := sourceTime(task.CreatedAt)
		_, err = s.tasks.ImportTask(ctx, taskID, r.workspaceID, actorID, input, imported, r.requestID, createdAt)
		if errors.Is(err, tasks.ErrParentInvalid) && input.ParentTaskID != nil {
			input.ParentTaskID = nil
			_, err = s.tasks.ImportTask(ctx, taskID, r.workspaceID, actorID, input, imported, r.requestID, createdAt)
		}
		if err != nil {
			return err
		}
		r.report.Created.Tasks++
	}
	return s.setItemState(ctx, r, it, "created")
}

// sourceTime is the source time, else now (an unparseable time must not fail the record).
func sourceTime(value string) timestamp.Millis {
	if millis, ok := taskimport.ParseInstantMillis(value); ok {
		return timestamp.FromMillis(millis)
	}
	return timestamp.Now()
}

// authorHeader is `**Name** · 2024-05-01 09:30 UTC`, above a comment or message the importer writes for someone
// who has no account here.
func authorHeader(name, createdAt string) string {
	header := "**" + taskimport.EscapeMarkdown(name) + "**"
	if taskimport.TrimSpace(createdAt) != "" {
		header += " · " + taskimport.DisplayInstant(createdAt)
	}
	return header
}

func description(task *Task, body string, unmatchedAssignees []string, unmatchedCreator *string) string {
	var fields []taskimport.FieldValue
	if taskimport.TrimSpace(task.Key) != "" {
		fields = append(fields, taskimport.FieldValue{Name: "Task", Value: task.Key})
	}
	if unmatchedCreator != nil {
		fields = append(fields, taskimport.FieldValue{Name: "Created by", Value: *unmatchedCreator})
	}
	if len(unmatchedAssignees) > 0 {
		fields = append(fields, taskimport.FieldValue{Name: "Assignees", Value: strings.Join(unmatchedAssignees, ", ")})
	}
	return taskimport.WithSourceDetails(body, "Imported from Orbit", fields, nil)
}

// fillTask imports the field values, files, comments, time entries and relations of one task. Each step skips
// what an earlier import or attempt already did.
func (s *Service) fillTask(ctx context.Context, r *run, it *item, fields fieldMap) error {
	if it.orbitID == nil {
		return taskimport.ItemFailure("The task was not created.")
	}
	taskID := *it.orbitID
	task, err := readTask(r, it.path)
	if err != nil {
		return err
	}
	attachments := s.attachments
	if task.Deleted {
		// A local restore takes precedence over the source trash state.
		if _, err := access.RequireTrashImport(ctx, s.db.Pool(), r.workspaceID, taskID, r.userID, r.importID); err != nil {
			if errors.Is(err, access.ErrNotFound) {
				return nil
			}
			return err
		}
		attachments = attachments.ForTrashImport(r.importID)
	}
	if err := s.importValues(ctx, r, taskID, &task, fields); err != nil {
		return err
	}
	sourceTask, sourceTaskErr := id.Parse(task.ID)
	attached, err := s.attachments.TaskFiles(ctx, r.workspaceID, taskID)
	if err != nil {
		return taskimport.TransientFailure(err.Error())
	}
	var urls []taskimport.FileURL
	files := slices.Clone(task.Attachments)
	for _, comment := range task.Comments {
		files = append(files, comment.Attachments...)
	}
	for _, file := range files {
		attachmentID, err := s.linked(ctx, r, "attachment", file.ID)
		if err != nil {
			return err
		}
		if attachmentID == nil {
			data, err := readFile(r, file, s.settings.MaxFileBytes)
			if err != nil {
				return err
			}
			if data == nil {
				continue
			}
			name := notion.SanitizeFileName(file.Name)
			if name == "" {
				name = "file"
			}
			kind, created := taskimport.AttachOnce(ctx, attachments, &attached, r.workspaceID, taskID, r.userID,
				name, data)
			switch kind {
			case taskimport.AttachedRefused:
				r.fileFailure(file, "The destination could not save this file.")
				continue
			case taskimport.AttachedCreated:
				r.report.Created.Files++
			}
			if err := s.recordLink(ctx, r, "attachment", file.ID, created); err != nil {
				return err
			}
			attachmentID = &created
		}
		sourceAttachment, attachmentErr := id.Parse(file.ID)
		if sourceTaskErr == nil && attachmentErr == nil {
			sourceWorkspace, err := id.Parse(r.sourceWorkspaceID)
			if err != nil {
				return taskimport.FatalFailure(invalidStoredText)
			}
			urls = append(urls, taskimport.FileURL{
				From: taskimport.AttachmentURL(sourceWorkspace, sourceTask, sourceAttachment),
				To:   taskimport.AttachmentURL(r.workspaceID, taskID, *attachmentID),
			})
		}
	}
	if !task.Deleted && taskimport.MentionsAny(task.Description, urls) {
		var (
			version int64
			current string
		)
		if err := s.db.Pool().QueryRowContext(ctx, "SELECT version FROM tasks WHERE id = $1", taskID).
			Scan(&version); err != nil {
			return err
		}
		if err := s.db.Pool().QueryRowContext(ctx, "SELECT description FROM tasks WHERE id = $1", taskID).
			Scan(&current); err != nil {
			return err
		}
		rewritten := taskimport.RewriteLinks(current, urls)
		if _, err := s.tasks.UpdateTask(ctx, r.workspaceID, r.userID, tasks.TaskUpdate{
			ID:              taskID,
			ExpectedVersion: uint64(max(version, 0)),
			Changes:         tasks.TaskChanges{Description: &rewritten},
		}, r.requestID, timestamp.Now()); err != nil {
			return err
		}
	}

	comments := slices.Clone(task.Comments)
	slices.SortStableFunc(comments, func(a, b Comment) int { return strings.Compare(a.CreatedAt, b.CreatedAt) })
	for _, comment := range comments {
		if linked, err := s.linked(ctx, r, "comment", comment.ID); err != nil || linked != nil {
			if err != nil {
				return err
			}
			continue
		}
		var author *id.ID
		authorName := "Unknown member"
		switch {
		case comment.AuthorServiceAccount != nil:
			authorName = comment.AuthorServiceAccount.Display()
		case comment.Author != nil:
			author = r.member(comment.Author.ID, comment.Author.Name)
			authorName = r.nameOf(comment.Author.ID, comment.Author.Name)
		}
		var parentID *id.ID
		if comment.ParentID != nil {
			if parentID, err = s.linked(ctx, r, "comment", *comment.ParentID); err != nil {
				return err
			}
		}
		text := taskimport.RewriteLinks(taskimport.TrimSpace(comment.Body), urls)
		for _, file := range comment.Attachments {
			fileID, err := id.Parse(file.ID)
			if err != nil {
				continue
			}
			for _, url := range urls {
				if strings.Contains(url.From, fileID.String()) {
					text += fmt.Sprintf("\n\n[%s](<%s>)", taskimport.EscapeMarkdown(file.Name), url.To)
					break
				}
			}
		}
		actorID, body := r.userID, text
		if author != nil {
			actorID = *author
		} else {
			body = authorHeader(authorName, comment.CreatedAt)
			if text != "" {
				body += "\n\n" + text
			}
		}
		if taskimport.TrimSpace(body) == "" {
			continue
		}
		source := tasks.ImportedComment{AuthorID: &actorID}
		if task.Deleted {
			source.TrashImport = &r.importID
		}
		created, err := s.tasks.ImportComment(ctx, r.workspaceID, taskID, r.userID, parentID,
			tasks.MarkdownContent(body, nil), source, r.requestID, sourceTime(comment.CreatedAt))
		if err != nil {
			return err
		}
		if err := s.recordLink(ctx, r, "comment", comment.ID, created.ID); err != nil {
			return err
		}
	}

	if err := s.importTimeEntries(ctx, r, taskID, task.TimeEntries); err != nil {
		return err
	}

	if task.Deleted {
		return nil
	}
	for _, relation := range task.Relations {
		if relation.TaskID != task.ID {
			continue
		}
		target, err := s.linked(ctx, r, "task", relation.RelatedTaskID)
		if err != nil {
			return err
		}
		if target == nil {
			continue
		}
		if err := s.linkTasks(ctx, r, taskID, *target, relation.Kind); err != nil {
			return err
		}
	}
	return nil
}

// newEntry is a time entry ready to insert.
type newEntry struct {
	sourceID  string
	userID    id.ID
	minutes   int64
	workedOn  string
	note      string
	billable  int64
	createdBy id.ID
	// commentID is the imported comment it was logged with.
	commentID *id.ID
	createdAt int64
	updatedAt int64
}

// importTimeEntries imports the task's time entries that no earlier import or attempt created. Each batch is
// written with its links in one transaction, so a retry never logs an entry twice. Time of a person without an
// account here is logged on the importer, with their name above the note; an entry Orbit cannot hold (bad minutes
// or day) is left out.
func (s *Service) importTimeEntries(ctx context.Context, r *run, taskID id.ID, entries []TimeEntry) error {
	var pending []newEntry
	for _, entry := range entries {
		if entry.Minutes < 1 || entry.Minutes > tasks.MaxMinutes {
			continue
		}
		workedOn, err := tasks.ParseWorkedOn(entry.WorkedOn)
		if err != nil {
			continue
		}
		if linked, err := s.linked(ctx, r, "time_entry", entry.ID); err != nil || linked != nil {
			if err != nil {
				return err
			}
			continue
		}
		var user *id.ID
		if entry.User != nil {
			user = r.member(entry.User.ID, entry.User.Name)
		}
		note := taskimport.TrimSpace(entry.Note)
		if user == nil {
			name := "Unknown member"
			if entry.User != nil {
				name = r.nameOf(entry.User.ID, entry.User.Name)
			}
			header := authorHeader(name, "")
			if note == "" {
				note = header
			} else {
				note = header + "\n\n" + note
			}
		}
		note = firstChars(note, tasks.MaxNoteChars)
		createdBy := r.userID
		if entry.CreatedBy != nil {
			if member := r.member(entry.CreatedBy.ID, entry.CreatedBy.Name); member != nil {
				createdBy = *member
			}
		}
		createdAt := sourceTime(entry.CreatedAt).Int64()
		updatedAt, ok := taskimport.ParseInstantMillis(entry.UpdatedAt)
		if !ok {
			updatedAt = createdAt
		}
		updatedAt = max(updatedAt, createdAt)
		// The comments are imported first, so the link names the new comment.
		var commentID *id.ID
		if entry.CommentID != nil {
			if commentID, err = s.linked(ctx, r, "comment", *entry.CommentID); err != nil {
				return err
			}
		}
		userID := r.userID
		if user != nil {
			userID = *user
		}
		billable := int64(0)
		if entry.Billable {
			billable = 1
		}
		pending = append(pending, newEntry{sourceID: entry.ID, userID: userID, minutes: entry.Minutes,
			workedOn: workedOn, note: note, billable: billable, createdBy: createdBy, commentID: commentID,
			createdAt: createdAt, updatedAt: updatedAt})
	}
	for start := 0; start < len(pending); start += timeEntryBatch {
		if err := s.insertTimeEntries(ctx, r, taskID, pending[start:min(start+timeEntryBatch, len(pending))]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) insertTimeEntries(ctx context.Context, r *run, taskID id.ID, batch []newEntry) error {
	ids := make([]id.ID, len(batch))
	query := db.NewSqlBuilder("INSERT INTO task_time_entries (id, workspace_id, task_id, user_id, minutes, " +
		"worked_on, note, billable, created_by, comment_id, version, created_at, updated_at) VALUES ")
	for offset, entry := range batch {
		ids[offset] = id.New()
		if offset > 0 {
			query.Push(", ")
		}
		var commentID *string
		if entry.commentID != nil {
			commentID = ptr(entry.commentID.String())
		}
		query.Push("(").PushBind(ids[offset].String()).Push(", ").PushBind(r.workspaceID.String()).Push(", ").
			PushBind(taskID.String()).Push(", ").PushBind(entry.userID.String()).Push(", ").
			PushBind(entry.minutes).Push(", ").PushBind(entry.workedOn).Push(", ").PushBind(entry.note).Push(", ").
			PushBind(entry.billable).Push(", ").PushBind(entry.createdBy.String()).Push(", ").
			PushBind(commentID).Push(", 0, ").PushBind(entry.createdAt).Push(", ").PushBind(entry.updatedAt).
			Push(")")
	}
	tx, err := s.db.WorkspaceTransaction(ctx, r.workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, query.SQL(), query.Args()...); err != nil {
		return err
	}
	for offset, entry := range batch {
		if err := recordLinkIn(ctx, tx, r.workspaceID, r.sourceWorkspaceID, r.linkScope, "time_entry",
			entry.sourceID, ids[offset]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *run) fileFailure(file File, reason string) {
	if len(r.report.FileFailures) >= maxFailuresListed {
		return
	}
	name := notion.SanitizeFileName(file.Name)
	if name == "" {
		name = "file"
	}
	r.report.FileFailures = append(r.report.FileFailures, Failure{Kind: "file", Title: notion.Clamp(name, maxTitleChars, maxTitleBytes), Error: reason})
}

// Keep the parent record when one file is unavailable. Invalid archives still stop the import.
func readFile(r *run, file File, limit uint64) ([]byte, error) {
	if file.Path == nil {
		r.fileFailure(file, "The source did not include this file.")
		return nil, nil
	}
	data, err := r.archive.Read(*file.Path, limit)
	var archiveErr *ArchiveError
	if errors.As(err, &archiveErr) {
		switch archiveErr.kind {
		case errEntryTooLarge:
			r.fileFailure(file, "The file exceeds the destination upload limit.")
			return nil, nil
		case errRead:
			r.fileFailure(file, "The file is missing or unreadable in the ZIP.")
			return nil, nil
		}
	}
	if err != nil {
		return nil, err
	}
	return data, nil
}

// linkTasks adds a blocks, related or duplicate relation between two imported tasks; one Orbit cannot hold (a
// second relation between the same pair, a second duplicate) is left out.
func (s *Service) linkTasks(ctx context.Context, r *run, source, target id.ID, kind string) error {
	if source == target {
		return nil
	}
	switch kind {
	case "blocks", "related", "duplicate":
	default:
		return nil
	}
	var existing string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT task_id FROM task_relations WHERE (task_id = $1 AND "+
		"related_task_id = $2) OR (task_id = $2 AND related_task_id = $1)", source, target).Scan(&existing)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if kind == "duplicate" {
		var blocked db.Flag
		if err := s.db.Pool().QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM task_relations WHERE "+
			"type = 'duplicate' AND (task_id = $1 OR task_id = $2))", source, target).Scan(&blocked); err != nil {
			return err
		}
		if blocked {
			return nil
		}
		var version int64
		if err := s.db.Pool().QueryRowContext(ctx, "SELECT version FROM tasks WHERE id = $1", source).
			Scan(&version); err != nil {
			return err
		}
		_, err = s.tasks.UpdateTask(ctx, r.workspaceID, r.userID, tasks.TaskUpdate{
			ID:              source,
			ExpectedVersion: uint64(max(version, 0)),
			Changes:         tasks.TaskChanges{DuplicateOfID: httpx.Patch[id.ID]{Set: true, Value: &target}},
		}, r.requestID, timestamp.Now())
	} else {
		relation := tasks.NewRelationRelated
		if kind == "blocks" {
			relation = tasks.NewRelationBlocks
		}
		_, err = s.tasks.AddTaskRelation(ctx, r.workspaceID, source, r.userID, relation, target, r.requestID,
			timestamp.Now())
	}
	// A task deleted or changed meanwhile is left alone; only a database error stops the import.
	if err != nil && taskimport.FailureOf(err).Kind == taskimport.Transient {
		return taskimport.FailureOf(err)
	}
	return nil
}

func isHexColor(value string) bool {
	if len(value) != 7 || value[0] != '#' {
		return false
	}
	for _, c := range []byte(value[1:]) {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return false
		}
	}
	return true
}

// sameStatusName: status names match ignoring case and the "canceled"/"cancelled" spelling.
func sameStatusName(a, b string) bool {
	normal := func(name string) string {
		return strings.ReplaceAll(strings.ToLower(taskimport.TrimSpace(name)), "cancelled", "canceled")
	}
	return normal(a) == normal(b)
}
