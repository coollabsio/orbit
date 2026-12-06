package tasks

import (
	"errors"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
)

// Problem maps a store error to its response . The views package and the token API
// share it. An *httpx.Error passes through unchanged.
func Problem(err error) error {
	var (
		invalid  *InvalidError
		refused  *RefusedError
		restore  *RestoreConflictError
		conflict *VersionConflictError
		filter   *InvalidFilterError
		trial    *hooks.TrialLimitReached
		routeErr *httpx.Error
	)
	switch {
	case errors.As(err, &routeErr):
		return routeErr
	case errors.Is(err, ErrNotFound):
		return NotFound()
	case errors.As(err, &invalid):
		return httpx.Validation(invalid.Field)
	case errors.As(err, &refused):
		return httpx.Validation(refused.Message)
	case errors.Is(err, ErrConflict), errors.Is(err, ErrIntegrationConflict):
		return httpx.NewError(http.StatusConflict, "task_conflict", "Task conflict",
			"The task operation conflicts with current state.")
	case errors.Is(err, ErrGithubContentReadOnly):
		return httpx.NewError(http.StatusConflict, "github_content_read_only", "GitHub content is read-only",
			"GitHub controls this task's title and description.")
	case errors.Is(err, ErrGithubLinkedMove):
		return httpx.NewError(http.StatusConflict, "github_linked_move", "Task is synced with GitHub",
			"This task is synced with a GitHub issue of its project's repository and cannot move to another project.")
	case errors.As(err, &restore):
		return httpx.RestoreConflict(restore.Field)
	case errors.Is(err, ErrInvalidCursor):
		return httpx.NewError(http.StatusBadRequest, "invalid_cursor", "Invalid cursor",
			"The cursor does not match this collection query.")
	case errors.As(err, &conflict):
		return httpx.VersionConflict(conflict.Current)
	case errors.As(err, &filter):
		return httpx.InvalidFilter(filter.Path, filter.Message)
	case errors.Is(err, ErrForbidden):
		return httpx.NewError(http.StatusForbidden, "task_action_forbidden", "Action forbidden",
			"You do not have permission to change this resource.")
	case errors.Is(err, ErrParentCycle):
		return httpx.NewError(http.StatusUnprocessableEntity, "parent_cycle", "Invalid parent",
			"A task cannot be its own parent or a sub-issue of its own sub-issues.")
	case errors.Is(err, ErrParentInvalid):
		return httpx.NewError(http.StatusUnprocessableEntity, "parent_invalid", "Invalid parent",
			"The parent task does not exist, is in the trash, or is not in this workspace.")
	case errors.Is(err, ErrCycleOverlap):
		return httpx.NewError(http.StatusConflict, "cycle_overlap", "Cycles overlap",
			"The cycle's dates overlap another cycle of the project.")
	case errors.Is(err, ErrNoNextCycle):
		return httpx.NewError(http.StatusConflict, "no_next_cycle", "No next cycle",
			"The project has no cycle after this one. Create the next cycle first.")
	case errors.Is(err, ErrProjectNotTrashed):
		return httpx.NewError(http.StatusConflict, "project_not_trashed", "Project not in the trash",
			"Only projects in the trash can be deleted forever.")
	case errors.Is(err, ErrTaskNotTrashed):
		return httpx.NewError(http.StatusConflict, "task_not_trashed", "Task not in the trash",
			"Only tasks in the trash can be deleted forever.")
	case errors.Is(err, ErrBusy):
		return httpx.NewError(http.StatusServiceUnavailable, "task_busy", "Task busy",
			"The task's description is busy on the server. Try again in a moment.")
	case errors.As(err, &trial):
		return TrialLimit(trial)
	}
	return httpx.Internal(err)
}

// NotFound is the 404 of the task routes, for a store's NotFound and a path or body ID that does not parse
// .
func NotFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "task_resource_not_found", "Task resource not found",
		"The requested task resource was not found.")
}

// TrialLimit is the 402 trial_limit_reached, as the billing guard words it.
func TrialLimit(reached *hooks.TrialLimitReached) *httpx.Error {
	return httpx.NewError(http.StatusPaymentRequired, "trial_limit_reached", "Trial limit reached", reached.Detail())
}
