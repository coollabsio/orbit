package tokenapi

// Teamspaces and task activity. Activity metadata can name other tasks and projects
// (relations, duplicates, parents, auto-close sources, project moves). The token sees only its approved
// projects, so a reference into another project is blanked: the id and project id become null, a related title
// is removed, and <field>_hidden: true says that something was there.

import (
	"context"
	"errors"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
)

// TeamspaceView is a teamspace as create_doc and move_doc see it (schema PublicTeamspace).
type TeamspaceView struct {
	ID        id.ID   `json:"id"`
	Name      string  `json:"name"`
	Icon      *string `json:"icon"`
	IsDefault bool    `json:"is_default"`
	// The linked project; null when the teamspace holds global docs or its project is not approved.
	ProjectID *id.ID `json:"project_id"`
	Global    bool   `json:"global"`
	Version   uint64 `json:"version"`
}

// TaskActivity is one event of a task's history (schema PublicTaskActivity).
type TaskActivity struct {
	ID         id.ID            `json:"id"`
	Action     string           `json:"action"`
	ActorID    *id.ID           `json:"actor_id"`
	ActorName  *string          `json:"actor_name"`
	Metadata   any              `json:"metadata"`
	OccurredAt timestamp.Millis `json:"occurred_at"`
}

// taskReferences is pairs of (task field, its project field) in activity metadata.
var taskReferences = [][2]string{
	{"related_task_id", "related_task_project_id"},
	{"from", "from_project_id"},
	{"to", "to_project_id"},
	{"source_task_id", "source_project_id"},
}

// ListTeamspaces is the workspace's teamspaces the connected person sees, ordered by position.
func (a *Authorized) ListTeamspaces(ctx context.Context) ([]TeamspaceView, error) {
	if err := a.content(apitokens.DocsRead); err != nil {
		return nil, err
	}
	p := a.principal
	list, err := teamspaces.NewStore(a.api.db).Teamspaces(ctx, p.WorkspaceID, p.ActorID)
	if errors.Is(err, teamspaces.ErrNotFound) || errors.Is(err, teamspaces.ErrForbidden) {
		return nil, ErrNotAvailable
	}
	if err != nil {
		return nil, err
	}
	out := make([]TeamspaceView, 0, len(list.Items))
	for _, teamspace := range list.Items {
		view := TeamspaceView{ID: teamspace.ID, Name: teamspace.Name, Icon: teamspace.Icon, IsDefault: teamspace.IsDefault,
			Global: teamspace.ProjectID == nil, Version: teamspace.Version}
		if teamspace.ProjectID != nil && a.approved(*teamspace.ProjectID) {
			view.ProjectID = teamspace.ProjectID
		}
		out = append(out, view)
	}
	return out, nil
}

// TaskActivityPage is a task's history, newest first.
func (a *Authorized) TaskActivityPage(ctx context.Context, taskRef string, cursor *string, limit *int) (tasks.Page[TaskActivity], error) {
	var none tasks.Page[TaskActivity]
	if err := a.need(apitokens.TasksRead); err != nil {
		return none, err
	}
	n, err := pageLimit(cursor, limit)
	if err != nil {
		return none, err
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return none, err
	}
	p := a.principal
	page, err := a.api.tasks.TaskActivity(ctx, p.WorkspaceID, task.ID, p.ActorID, cursor, n)
	if err != nil {
		return none, taskErr(err)
	}
	items := make([]TaskActivity, 0, len(page.Items))
	for _, event := range page.Items {
		items = append(items, TaskActivity{ID: event.ID, Action: event.Action, ActorID: event.ActorID,
			ActorName: event.ActorName, Metadata: a.visibleMetadata(event.Metadata), OccurredAt: event.OccurredAt})
	}
	return tasks.Page[TaskActivity]{Items: items, NextCursor: page.NextCursor}, nil
}

// visibleMetadata blanks references to tasks and projects outside the approved projects, and drops the token id
// of the writer.
func (a *Authorized) visibleMetadata(metadata any) any {
	fields, ok := metadata.(map[string]any)
	if !ok {
		return metadata
	}
	delete(fields, "api_token_id")
	for _, ref := range taskReferences {
		taskField, projectField := ref[0], ref[1]
		if !a.visibleProject(fields, projectField) {
			fields[taskField] = nil
			fields[projectField] = nil
			if taskField == "related_task_id" {
				delete(fields, "related_task_title")
			}
			fields[taskField+"_hidden"] = true
		}
	}
	if changes, ok := fields["changes"].(map[string]any); ok {
		if project, ok := changes["project"].(map[string]any); ok {
			for _, side := range []string{"from", "to"} {
				if !a.visibleProject(project, side) {
					project[side] = nil
					project[side+"_hidden"] = true
				}
			}
		}
	}
	return fields
}

// visibleProject is false only for a field naming a project that is not approved.
func (a *Authorized) visibleProject(fields map[string]any, field string) bool {
	value, ok := fields[field]
	if !ok || value == nil {
		return true
	}
	text, ok := value.(string)
	if !ok {
		return false
	}
	projectID, err := id.Parse(text)
	return err == nil && a.approved(projectID)
}
