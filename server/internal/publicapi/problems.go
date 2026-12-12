package publicapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// readOnlyDetail is billing::guard::READ_ONLY_DETAIL.
const readOnlyDetail = "This workspace is read-only because it has no active subscription. Its data stays " +
	"readable and exportable; the owner can subscribe in Settings → Billing."

// newProblem builds a problem: the type URI is made from the code.
func newProblem(status int, code, title, detail string) *httpx.Error {
	return httpx.NewError(status, code, title, detail)
}

func notFound() *httpx.Error {
	return newProblem(http.StatusNotFound, "not_found", "Not found",
		"The resource does not exist or this token cannot use it.")
}

// internal is Problem::internal with the cause for the log.
func internal(cause error) *httpx.Error {
	e := &httpx.Error{Problem: httpx.InternalProblem("", "")}
	return e.WithCause(cause)
}

// validation is Problem::validation with one field.
func validation(field, message string) *httpx.Error {
	return &httpx.Error{Problem: httpx.Problem{Type: "https://docs.orbit.dev/problems/validation-failed",
		Title: "Validation failed", Status: http.StatusUnprocessableEntity, Code: "validation_failed",
		Detail: "One or more fields are invalid.", Errors: map[string][]string{field: {message}}}}
}

// versionConflict is Problem::conflict with the current version of the record and no refresh URL.
func versionConflict(current any) *httpx.Error {
	var version int64
	if encoded, err := json.Marshal(current); err == nil {
		var record struct {
			Version *json.Number `json:"version"`
		}
		if json.Unmarshal(encoded, &record) == nil && record.Version != nil {
			version, _ = record.Version.Int64()
		}
	}
	return &httpx.Error{Problem: httpx.Problem{Type: "https://docs.orbit.dev/problems/conflict", Title: "Conflict",
		Status: http.StatusConflict, Code: "conflict",
		Detail:   "The resource changed after it was read. Read it again and retry.",
		Conflict: &httpx.Conflict{CurrentVersion: &version}}}
}

func trialLimit(reached *hooks.TrialLimitReached) *httpx.Error {
	return newProblem(http.StatusPaymentRequired, "trial_limit_reached", "Trial limit reached", reached.Detail())
}

// problem is the response of a token API error. An *httpx.Error passes as it is.
func problem(err error) error {
	var routeError *httpx.Error
	if errors.As(err, &routeError) {
		return routeError
	}
	var (
		invalid  *tokenapi.InvalidError
		conflict *tokenapi.ConflictError
		denied   *tokenapi.ForbiddenError
		tooLarge *tokenapi.TooLargeError
		task     *tokenapi.TaskError
		page     *tokenapi.PageError
		database *tokenapi.DatabaseError
	)
	switch {
	case errors.Is(err, tokenapi.ErrMissingScope):
		return newProblem(http.StatusForbidden, "insufficient_scope", "Insufficient scope",
			"The API token does not have the scope that this request needs.")
	case errors.Is(err, tokenapi.ErrReadOnly):
		return newProblem(http.StatusPaymentRequired, "workspace_read_only", "Workspace is read-only", readOnlyDetail)
	case errors.Is(err, tokenapi.ErrBillingUnavailable):
		return newProblem(http.StatusServiceUnavailable, "service_unavailable", "Service unavailable",
			"Billing is unavailable. Try again later.")
	case errors.As(err, &invalid):
		return invalidRequest(invalid.Message)
	case errors.Is(err, tokenapi.ErrNotAvailable):
		return notFound()
	case errors.Is(err, tokenapi.ErrAllProjectsRequired):
		return newProblem(http.StatusForbidden, "all_projects_required", "All projects required",
			"Creating a project needs a token for all projects.")
	case errors.Is(err, tokenapi.ErrPurgeForbidden):
		return newProblem(http.StatusForbidden, "workspace_action_forbidden", "Workspace action forbidden",
			"Only workspace owners and administrators may delete tasks forever.")
	case errors.Is(err, tokenapi.ErrImportForbidden):
		return newProblem(http.StatusForbidden, "workspace_action_forbidden", "Workspace action forbidden",
			"A tasks:import token writes only while its creator is a workspace owner or admin.")
	case errors.As(err, &conflict):
		return newProblem(http.StatusConflict, "conflict", "Conflict", conflict.Message)
	case errors.As(err, &denied):
		return newProblem(http.StatusForbidden, "workspace_action_forbidden", "Workspace action forbidden",
			denied.Message)
	case errors.As(err, &tooLarge):
		return newProblem(http.StatusRequestEntityTooLarge, tooLarge.Code, "Upload too large", tooLarge.Detail)
	case errors.As(err, &task):
		return taskProblem(task.Err)
	case errors.As(err, &page):
		return pageProblem(page.Err)
	case errors.As(err, &database):
		return databaseProblem(database.Err)
	}
	if mapped, ok := mailProblem(err); ok {
		return mapped
	}
	return internal(err)
}

// taskProblem maps a task refusal to a problem.
func taskProblem(err error) *httpx.Error {
	var (
		field     *tasks.InvalidError
		refused   *tasks.RefusedError
		conflict  *tasks.VersionConflictError
		trial     *hooks.TrialLimitReached
		filter    *tasks.InvalidFilterError
		restore   *tasks.RestoreConflictError
		statusFor = func(status int, code, title, detail string) *httpx.Error {
			return newProblem(status, code, title, detail)
		}
	)
	switch {
	case errors.Is(err, tasks.ErrNotFound), errors.Is(err, tasks.ErrForbidden):
		return notFound()
	case errors.As(err, &field):
		return validation(field.Field, "The value is invalid for this workspace or project.")
	case errors.As(err, &refused):
		return invalidRequest(refused.Message).(*httpx.Error)
	case errors.As(err, &conflict):
		// current is a full task record with relations; it can name unapproved projects.
		return versionConflict(conflict.Current)
	case errors.As(err, &trial):
		return trialLimit(trial)
	case errors.Is(err, tasks.ErrInvalidCursor):
		return statusFor(http.StatusBadRequest, "invalid_cursor", "Invalid cursor",
			"The cursor does not match this list query.")
	case errors.As(err, &filter):
		return invalidRequest("The task filter is invalid.").(*httpx.Error)
	case errors.Is(err, tasks.ErrConflict), errors.Is(err, tasks.ErrIntegrationConflict), errors.As(err, &restore):
		return statusFor(http.StatusConflict, "task_conflict", "Task conflict",
			"The task operation conflicts with the current state.")
	case errors.Is(err, tasks.ErrGithubContentReadOnly):
		return statusFor(http.StatusConflict, "github_content_read_only", "GitHub content is read-only",
			"GitHub controls this task's title and description.")
	case errors.Is(err, tasks.ErrGithubLinkedMove):
		return statusFor(http.StatusConflict, "github_linked_move", "Task is synced with GitHub",
			"A task synced with a GitHub issue cannot move to another project.")
	case errors.Is(err, tasks.ErrParentCycle):
		return statusFor(http.StatusUnprocessableEntity, "parent_cycle", "Invalid parent",
			"A task cannot be its own parent or a sub-issue of its own sub-issues.")
	case errors.Is(err, tasks.ErrParentInvalid):
		return statusFor(http.StatusUnprocessableEntity, "parent_invalid", "Invalid parent",
			"The parent task does not exist or is in the trash.")
	case errors.Is(err, tasks.ErrCycleOverlap):
		return statusFor(http.StatusConflict, "cycle_overlap", "Cycles overlap",
			"The cycle's dates overlap another cycle of the project.")
	case errors.Is(err, tasks.ErrNoNextCycle):
		return statusFor(http.StatusConflict, "no_next_cycle", "No next cycle",
			"The project has no cycle after this one.")
	case errors.Is(err, tasks.ErrProjectNotTrashed):
		return statusFor(http.StatusConflict, "project_not_trashed", "Project not in the trash",
			"Only projects in the trash can be deleted forever.")
	case errors.Is(err, tasks.ErrTaskNotTrashed):
		return statusFor(http.StatusConflict, "task_not_trashed", "Task not in the trash",
			"Only tasks in the trash can be deleted forever.")
	case errors.Is(err, tasks.ErrBusy):
		return statusFor(http.StatusServiceUnavailable, "task_busy", "Task busy",
			"The task's description is busy on the server. Try again in a moment.")
	}
	// TaskError::Unavailable.
	return internal(err)
}

// pageProblem maps a page refusal to a problem.
func pageProblem(err error) *httpx.Error {
	var (
		field    *pages.InvalidError
		conflict *pages.VersionConflictError
		trial    *hooks.TrialLimitReached
	)
	switch {
	case errors.As(err, &field):
		return validation(field.Field, "The value is invalid for this workspace.")
	case errors.Is(err, pages.ErrTeamspaceNotFound):
		return validation("teamspace_id", "The teamspace does not exist or is not visible.")
	case errors.As(err, &conflict):
		return versionConflict(conflict.Current)
	case errors.As(err, &trial):
		return trialLimit(trial)
	case errors.Is(err, pages.ErrInvalidCursor):
		return newProblem(http.StatusBadRequest, "invalid_cursor", "Invalid cursor",
			"The cursor does not match this list query.")
	case errors.Is(err, pages.ErrMoveToPrivateForbidden):
		return newProblem(http.StatusForbidden, "workspace_action_forbidden", "Workspace action forbidden",
			"Only workspace owners and administrators may move teamspace docs that others created into a private space.")
	case errors.Is(err, pages.ErrDatabaseInDatabase):
		return newProblem(http.StatusConflict, "database_in_database", "Database in a database",
			"A database cannot be a row.")
	case errors.Is(err, pages.ErrRowLimit):
		return newProblem(http.StatusConflict, "database_row_limit", "Database row limit",
			databases.RowLimitDetail)
	case errors.Is(err, pages.ErrLocked):
		return newProblem(http.StatusLocked, "page_locked", "Doc locked",
			"The doc is locked. Unlock it in Orbit to change its title, icon or content.")
	case errors.Is(err, pages.ErrBusy):
		return newProblem(http.StatusServiceUnavailable, "page_busy", "Doc busy",
			"The doc's content is busy on the server. Try again in a moment.")
	case errors.Is(err, pages.ErrTooLarge):
		return newProblem(http.StatusRequestEntityTooLarge, "doc_too_large", "Doc too large",
			tokenapi.DocTooLargeDetail)
	case errors.Is(err, pages.ErrCorrupt):
		return internal(err)
	case errors.Is(err, pages.ErrNotFound), errors.Is(err, pages.ErrVersionNotFound),
		errors.Is(err, pages.ErrForbidden), errors.Is(err, pages.ErrNotTrashed),
		errors.Is(err, pages.ErrDatabaseTrashed), errors.Is(err, access.ErrNotFound),
		errors.Is(err, access.ErrForbidden):
		return notFound()
	}
	// PageError::Unavailable.
	return internal(err)
}
