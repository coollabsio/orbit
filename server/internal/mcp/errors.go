package mcp

import (
	"encoding/json"
	"errors"
	"log/slog"
	"strings"

	"github.com/coollabsio/orbit/server/internal/billing"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// toolError is tool_error: argument errors and missing scopes are protocol errors; refusals are tool results.
func toolError(err error) (json.RawMessage, *RPCError) {
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		return nil, rpcErr
	}
	var refused refusal
	if errors.As(err, &refused) {
		return toolRefusal(string(refused)), nil
	}
	var invalid *tokenapi.InvalidError
	var conflict *tokenapi.ConflictError
	var forbidden *tokenapi.ForbiddenError
	var tooLarge *tokenapi.TooLargeError
	var taskErr *tokenapi.TaskError
	var pageErr *tokenapi.PageError
	var databaseErr *tokenapi.DatabaseError
	var mailErr *tokenapi.MailError
	switch {
	case errors.Is(err, tokenapi.ErrMissingScope):
		return nil, invalidParams("Connection lacks the required permission")
	case errors.As(err, &invalid):
		return nil, invalidParams(invalid.Message)
	case errors.Is(err, tokenapi.ErrBillingUnavailable):
		return nil, internalError("Billing is unavailable")
	case errors.Is(err, tokenapi.ErrReadOnly):
		return toolRefusal(billing.ReadOnlyDetail), nil
	case errors.Is(err, tokenapi.ErrNotAvailable):
		return toolRefusal("Resource is not available"), nil
	case errors.Is(err, tokenapi.ErrAllProjectsRequired):
		return toolRefusal("Creating a project needs a connection approved for all projects. Reconnect and choose all projects."), nil
	case errors.Is(err, tokenapi.ErrPurgeForbidden):
		return toolRefusal("Only workspace owners and administrators may delete tasks forever"), nil
	case errors.Is(err, tokenapi.ErrImportForbidden):
		return toolRefusal("Import writes need a token of a workspace owner or administrator"), nil
	case errors.As(err, &conflict):
		return toolRefusal(conflict.Message), nil
	case errors.As(err, &forbidden):
		return toolRefusal(forbidden.Message), nil
	case errors.As(err, &tooLarge):
		return toolRefusal(tooLarge.Detail), nil
	case errors.As(err, &taskErr):
		return toolRefusal(taskText(taskErr.Err)), nil
	case errors.As(err, &pageErr):
		return toolRefusal(pageText(pageErr.Err)), nil
	case errors.As(err, &databaseErr):
		return toolRefusal(databaseDetail(databaseErr.Err)), nil
	case errors.As(err, &mailErr):
		// mail::refusal: the stable code and why.
		_, code, detail := tokenapi.MailRefusal(mailErr.Err)
		return toolRefusal(code + ": " + detail), nil
	}
	slog.Error("mcp tool failed", "error", err)
	return nil, internalError("Service is unavailable")
}

// taskText is what tool_error says for a TaskError.
func taskText(err error) string {
	var field *tasks.InvalidError
	var trial *hooks.TrialLimitReached
	switch {
	case errors.Is(err, tasks.ErrNotFound), errors.Is(err, tasks.ErrForbidden):
		return "Task resource is not available"
	case errors.Is(err, tasks.ErrInvalidCursor):
		return "Invalid pagination cursor"
	case errors.As(err, &field):
		switch field.Field {
		case "assignee_ids":
			return "assignee_ids must be distinct user IDs of workspace members who are not guests"
		case "label_ids":
			return "label_ids must be distinct label IDs of the task's project, from list_labels"
		case "milestone_id":
			return "milestone_id must be a milestone of the task's project (see list_milestones)"
		case "cycle_id":
			return "cycle_id must be a cycle of the task's project (see list_cycles)"
		case "estimate":
			return "estimate must be 0 to 1000 points"
		case "task_id":
			return "other_task_id must be another live task in an approved project"
		}
		return "Invalid task query"
	case errors.As(err, new(*tasks.InvalidFilterError)):
		return "Invalid task query"
	case errors.As(err, new(*tasks.VersionConflictError)):
		return "The version changed; read it again before retrying"
	case errors.Is(err, tasks.ErrParentCycle):
		return "A task cannot be its own parent or a sub-issue of its own sub-issues"
	case errors.Is(err, tasks.ErrParentInvalid):
		return "The parent task does not exist or is in the trash"
	case errors.As(err, &trial):
		return trial.Detail()
	}
	slog.Error("mcp task tool failed", "error", err)
	return "Task service is unavailable"
}

// refusal is a tool result with this text, for the tools that word an error their own way.
type refusal string

func (r refusal) Error() string { return string(r) }

// pageText is what tool_error says for a PageError.
func pageText(err error) string {
	var trial *hooks.TrialLimitReached
	switch {
	case errors.As(err, &trial):
		return trial.Detail()
	case errors.As(err, new(*pages.InvalidError)), errors.Is(err, pages.ErrTeamspaceNotFound):
		return "Invalid document input"
	case errors.As(err, new(*pages.VersionConflictError)):
		return "Document version changed; read the document again before retrying"
	case errors.Is(err, pages.ErrLocked):
		return "Document is locked"
	case errors.Is(err, pages.ErrBusy):
		return "Document is busy; try again in a moment"
	case errors.Is(err, pages.ErrTooLarge):
		return tokenapi.DocTooLargeDetail
	case errors.Is(err, pages.ErrInvalidCursor):
		return "Invalid pagination cursor"
	case errors.Is(err, pages.ErrDatabaseTrashed):
		return "Restore the row's database from the trash first"
	case errors.Is(err, pages.ErrRowLimit):
		return "The database holds the most rows allowed"
	}
	return "Document is not available"
}

// databaseDetail is database_detail: the field of an invalid input, such as values.Status or cursor, and what
// it needs.
func databaseDetail(err error) string {
	var field *databases.InvalidError
	var formula *databases.FormulaInvalidError
	var unsupported *databases.QueryUnsupportedError
	switch {
	case errors.As(err, &field):
		return "Invalid database input " + field.Field + ". " + databases.InvalidDetail(field.Field)
	case errors.As(err, &unsupported):
		return unsupported.Reason + " Send the query without that term."
	case errors.Is(err, databases.ErrIndexing):
		return databases.IndexingDetail
	case errors.Is(err, databases.ErrViewNotFound):
		return "Database view is not available"
	case errors.Is(err, databases.ErrInvalidCursor):
		return "Invalid pagination cursor. Send the previous page's next_cursor with the same filter, sorts, view_id and tz."
	case errors.Is(err, databases.ErrTemplateNotFound):
		return "Database template is not available"
	case errors.Is(err, databases.ErrRowLimit):
		return strings.TrimSuffix(databases.RowLimitDetail, ".")
	case errors.Is(err, databases.ErrLocked):
		return "Database is locked"
	case errors.Is(err, databases.ErrPropertyNotFound):
		return "Database property is not available"
	case errors.Is(err, databases.ErrPropertyLimit):
		return "A database holds at most 100 properties"
	case errors.Is(err, databases.ErrLinkNotFound):
		return "Linked view block is not available"
	case errors.Is(err, databases.ErrViewLimit):
		return "A database holds at most 50 views"
	case errors.Is(err, databases.ErrLinkViewLimit):
		return "A linked view block holds at most 20 views"
	case errors.Is(err, databases.ErrLastView):
		return "A database or a linked view block keeps at least one view"
	case errors.Is(err, databases.ErrTitleProperty):
		return "The title property cannot be deleted or change its type"
	case errors.As(err, &formula):
		return "Invalid formula: " + formula.Problem.Message
	}
	return "Database is not available"
}
