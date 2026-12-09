package tokenapi

// zz_d8b.go: ReadTask and Named, the task shape that the webhooks package reads.

import (
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// ReadTask is a task without TaskRecord's embedded parent, duplicate and ancestor references: those can name
// tasks from projects outside the grant.
type ReadTask struct {
	ID        id.ID `json:"id"`
	ProjectID id.ID `json:"project_id"`
	// With the project key, the task identifier (`ENG-12`).
	Number   int64  `json:"number"`
	StatusID id.ID  `json:"status_id"`
	Title    string `json:"title"`
	// Markdown.
	Description string                `json:"description"`
	Priority    string                `json:"priority"`
	AssigneeIDs []id.ID               `json:"assignee_ids"`
	LabelIDs    []id.ID               `json:"label_ids"`
	DueStartAt  *timestamp.Millis     `json:"due_start_at"`
	DueAt       *timestamp.Millis     `json:"due_at"`
	Recurrence  *tasks.TaskRecurrence `json:"recurrence"`
	MilestoneID *id.ID                `json:"milestone_id"`
	CycleID     *id.ID                `json:"cycle_id"`
	Estimate    *int64                `json:"estimate"`
	CreatedAt   timestamp.Millis      `json:"created_at"`
	UpdatedAt   timestamp.Millis      `json:"updated_at"`
	CompletedAt *timestamp.Millis     `json:"completed_at"`
	CreatorID   *id.ID                `json:"creator_id"`
	// Set when a service account created the task.
	CreatorServiceAccount *Named  `json:"creator_service_account"`
	ExternalID            *string `json:"external_id"`
	// The task's revision (pages::revision of version and updated_at).
	Version uint64 `json:"version"`
}

// Named is an id and a name.
type Named struct {
	ID   id.ID  `json:"id"`
	Name string `json:"name"`
}

// NewReadTask is ReadTask::new.
func NewReadTask(task tasks.TaskRecord) ReadTask {
	read := ReadTask{
		ID:          task.ID,
		ProjectID:   task.ProjectID,
		Number:      task.Number,
		StatusID:    task.StatusID,
		Title:       task.Title,
		Description: task.Description,
		Priority:    task.Priority,
		AssigneeIDs: task.AssigneeIDs,
		LabelIDs:    task.LabelIDs,
		DueStartAt:  task.DueStartAt,
		DueAt:       task.DueAt,
		Recurrence:  task.Recurrence,
		MilestoneID: task.MilestoneID,
		CycleID:     task.CycleID,
		Estimate:    task.Estimate,
		CreatedAt:   task.CreatedAt,
		UpdatedAt:   task.UpdatedAt,
		CompletedAt: task.CompletedAt,
		CreatorID:   task.CreatorID,
		ExternalID:  task.ExternalID,
		Version:     tasks.Revision(task.Version, task.UpdatedAt),
	}
	if read.AssigneeIDs == nil {
		read.AssigneeIDs = []id.ID{}
	}
	if read.LabelIDs == nil {
		read.LabelIDs = []id.ID{}
	}
	if task.CreatorServiceAccountID != nil {
		name := ""
		if task.CreatorServiceAccountName != nil {
			name = *task.CreatorServiceAccountName
		}
		read.CreatorServiceAccount = &Named{ID: *task.CreatorServiceAccountID, Name: name}
	}
	return read
}
