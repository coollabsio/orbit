package tasks

import (
	"errors"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/hooks"
)

// The store's errors. problem() maps each to its response. A sentinel is a variant without data; a
// typed error carries the variant's fields. The Unavailable error is any other error (a 500), and
// the TrialLimit error is *hooks.TrialLimitReached from hooks.EnsureTrialCapacity, returned as it is.
var (
	// ErrNotFound is access.ErrNotFound itself: the shared checks (access.Require, RequireProject, RequireTask)
	// return the task not-found error, so their error needs no conversion.
	ErrNotFound = access.ErrNotFound
	// ErrForbidden is access.ErrForbidden (access.RequireManager, RequirePermission) for the same reason.
	ErrForbidden = access.ErrForbidden

	ErrConflict              = errors.New("task operation conflicts with current state")
	ErrGithubContentReadOnly = errors.New("GitHub controls this task's title and description")
	ErrGithubLinkedMove      = errors.New("a task synced with a GitHub issue cannot move to another project")
	ErrIntegrationConflict   = errors.New("integration event conflicts with its original payload")
	ErrInvalidCursor         = errors.New("the supplied cursor is invalid")
	ErrParentCycle           = errors.New("the parent would create a cycle")
	ErrParentInvalid         = errors.New("the parent task is not available")
	ErrCycleOverlap          = errors.New("the cycle overlaps another cycle of the project")
	ErrNoNextCycle           = errors.New("the project has no cycle after this one")
	ErrProjectNotTrashed     = errors.New("only a project in the trash can be deleted forever")
	ErrTaskNotTrashed        = errors.New("only a task in the trash can be deleted forever")
	// ErrBusy: co-editing is at its memory budget, or another server reset the document: try again.
	ErrBusy = errors.New("the task's co-editing document is busy")
)

// InvalidError is the invalid-field error: a 422 whose detail is the field name.
type InvalidError struct{ Field string }

func (e *InvalidError) Error() string { return "task input is invalid: " + e.Field }

// Invalid is the invalid-field error for field.
func Invalid(field string) error { return &InvalidError{Field: field} }

// RefusedError is the refused error: a well-formed request that the workspace's setup refuses; Message tells the
// caller what to do instead. It answers as a 422 whose detail is Message.
type RefusedError struct{ Message string }

func (e *RefusedError) Error() string { return e.Message }

// Refused is the refused error with message.
func Refused(message string) error { return &RefusedError{Message: message} }

// RestoreConflictError is a restore whose unique value (Field) is taken.
type RestoreConflictError struct{ Field string }

func (e *RestoreConflictError) Error() string { return "restore conflicts with the current " + e.Field }

// VersionConflictError is a stale expected_version. Current is the record as the API
// shows it (any value that encodes to the JSON object; checkVersion passes the record itself).
type VersionConflictError struct{ Current any }

func (*VersionConflictError) Error() string { return "stale version" }

// InvalidFilterError is an invalid filter: Path is the JSON path of the first invalid filter node and
// Message the detail. The taskfilter package has its own FilterError; convert it with InvalidFilter at the call
// (From<FilterError> for TaskError), so tasks does not depend on its error type.
type InvalidFilterError struct{ Path, Message string }

func (e *InvalidFilterError) Error() string {
	return "filter is invalid at " + e.Path + ": " + e.Message
}

// InvalidFilter is the invalid-filter error with path and message.
func InvalidFilter(path, message string) error {
	return &InvalidFilterError{Path: path, Message: message}
}

// collabError is From<CollabError> for TaskError, for the errors of hooks.WriteTaskDoc and TaskDocWrite.Replace.
func collabError(err error) error {
	switch {
	case errors.Is(err, hooks.ErrDocNotFound):
		return ErrNotFound
	case errors.Is(err, hooks.ErrDocBusy):
		return ErrBusy
	}
	return err
}
