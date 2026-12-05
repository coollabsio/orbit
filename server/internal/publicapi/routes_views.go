package publicapi

// The public forms of the task store's records (ProjectOut, StatusOut, …).

import (
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// ProjectOut is PublicProject.
type ProjectOut struct {
	ID        id.ID            `json:"id"`
	Name      string           `json:"name"`
	Key       string           `json:"key"`
	Color     string           `json:"color"`
	Version   uint64           `json:"version"`
	CreatedAt timestamp.Millis `json:"created_at"`
	UpdatedAt timestamp.Millis `json:"updated_at"`
}

func projectOut(p tasks.ProjectRecord) ProjectOut {
	return ProjectOut{ID: p.ID, Name: p.Name, Key: p.Key, Color: p.Color, Version: p.Version,
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt}
}

// StatusOut is PublicStatus.
type StatusOut struct {
	ID          id.ID  `json:"id"`
	ProjectID   id.ID  `json:"project_id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Color       string `json:"color"`
	// unstarted, started, completed, cancelled or duplicate.
	Category string `json:"category"`
	Position int64  `json:"position"`
	Version  uint64 `json:"version"`
}

func statusOut(s tasks.StatusRecord) StatusOut {
	return StatusOut{ID: s.ID, ProjectID: s.ProjectID, Name: s.Name, Description: s.Description, Color: s.Color,
		Category: s.Category, Position: s.Position, Version: s.Version}
}

// LabelOut is PublicLabel.
type LabelOut struct {
	ID        id.ID  `json:"id"`
	ProjectID id.ID  `json:"project_id"`
	Name      string `json:"name"`
	Color     string `json:"color"`
	Version   uint64 `json:"version"`
}

func labelOut(l tasks.LabelRecord) LabelOut {
	return LabelOut{ID: l.ID, ProjectID: l.ProjectID, Name: l.Name, Color: l.Color, Version: l.Version}
}

// MilestoneOut is PublicMilestone. The progress counts cover live tasks except cancelled and duplicate ones;
// completed_count and estimate_completed cover those in a completed status.
type MilestoneOut struct {
	ID                id.ID             `json:"id"`
	ProjectID         id.ID             `json:"project_id"`
	Name              string            `json:"name"`
	Description       *string           `json:"description"`
	TargetAt          *timestamp.Millis `json:"target_at"`
	Position          int64             `json:"position"`
	Version           uint64            `json:"version"`
	TaskCount         int64             `json:"task_count"`
	CompletedCount    int64             `json:"completed_count"`
	EstimateTotal     int64             `json:"estimate_total"`
	EstimateCompleted int64             `json:"estimate_completed"`
}

func milestoneOut(m tasks.MilestoneRecord) MilestoneOut {
	return MilestoneOut{ID: m.ID, ProjectID: m.ProjectID, Name: m.Name, Description: m.Description,
		TargetAt: m.TargetAt, Position: m.Position, Version: m.Version, TaskCount: m.TaskCount,
		CompletedCount: m.CompletedCount, EstimateTotal: m.EstimateTotal, EstimateCompleted: m.EstimateCompleted}
}

// CycleOut is PublicCycle.
type CycleOut struct {
	ID        id.ID `json:"id"`
	ProjectID id.ID `json:"project_id"`
	// 1 for the project's first cycle.
	Number   int64            `json:"number"`
	Name     *string          `json:"name"`
	StartsAt timestamp.Millis `json:"starts_at"`
	// Exclusive: the next cycle may start at this instant.
	EndsAt timestamp.Millis `json:"ends_at"`
	// current, next or previous now; null for the other cycles.
	Relative          *string `json:"relative"`
	Version           uint64  `json:"version"`
	TaskCount         int64   `json:"task_count"`
	CompletedCount    int64   `json:"completed_count"`
	EstimateTotal     int64   `json:"estimate_total"`
	EstimateCompleted int64   `json:"estimate_completed"`
	// Live tasks moved out of this cycle to a later one and not back in it; not in task_count.
	CarriedOverCount int64 `json:"carried_over_count"`
}

func cycleOut(v tokenapi.CycleView) CycleOut {
	c := v.CycleRecord
	return CycleOut{ID: c.ID, ProjectID: c.ProjectID, Number: c.Number, Name: c.Name, StartsAt: c.StartsAt,
		EndsAt: c.EndsAt, Relative: v.Relative, Version: c.Version, TaskCount: c.TaskCount,
		CompletedCount: c.CompletedCount, EstimateTotal: c.EstimateTotal, EstimateCompleted: c.EstimateCompleted,
		CarriedOverCount: c.CarriedOverCount}
}

// CommentOut is PublicComment.
type CommentOut struct {
	ID       id.ID `json:"id"`
	TaskID   id.ID `json:"task_id"`
	AuthorID id.ID `json:"author_id"`
	// Set when a service account wrote the comment; show it as the author then.
	AuthorServiceAccount *tokenapi.Named `json:"author_service_account"`
	// Markdown.
	Body     string `json:"body"`
	ParentID *id.ID `json:"parent_id"`
	// The source tool's ID of an imported comment (tasks:import); null otherwise.
	ExternalID *string          `json:"external_id"`
	Version    uint64           `json:"version"`
	CreatedAt  timestamp.Millis `json:"created_at"`
	UpdatedAt  timestamp.Millis `json:"updated_at"`
}

func commentOut(c tasks.CommentRecord) CommentOut {
	out := CommentOut{ID: c.ID, TaskID: c.TaskID, AuthorID: c.AuthorID, Body: c.Body, ParentID: c.ParentID,
		ExternalID: c.ExternalID, Version: c.Version, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt}
	if c.AuthorServiceAccountID != nil {
		name := ""
		if c.AuthorServiceAccountName != nil {
			name = *c.AuthorServiceAccountName
		}
		out.AuthorServiceAccount = &tokenapi.Named{ID: *c.AuthorServiceAccountID, Name: name}
	}
	return out
}
