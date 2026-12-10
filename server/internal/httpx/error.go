package httpx

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
)

// Error is a route error: a problem without the request's instance and request ID, which the
// handler adapter fills in when it writes the response. A handler returns it as its error; any other error is a
// 500 whose text is logged with the request ID and never sent.
type Error struct {
	Problem
	cause error
	// refreshInstance: a version conflict whose `conflict.refresh` is the request's instance.
	refreshInstance bool
	// retryAfter: seconds for a Retry-After header; 0 sends none.
	retryAfter int
}

func (e *Error) Error() string {
	if e.cause != nil {
		return e.Code + ": " + e.cause.Error()
	}
	return e.Code + ": " + e.Detail
}

func (e *Error) Unwrap() error { return e.cause }

// NewError is a route error; the type URI is made from the code.
func NewError(status int, code, title, detail string) *Error {
	return &Error{Problem: NewProblem(status, code, title, detail, "", "")}
}

// WithCause records why a 500 happened. The HTTP layer logs it with the request ID; the client does not see it.
func (e *Error) WithCause(err error) *Error { e.cause = err; return e }

// WithDetail sets a detail made at run time.
func (e *Error) WithDetail(detail string) *Error { e.Detail = detail; return e }

// WithInstance replaces the request path as `instance`, for routes that name a fixed one.
func (e *Error) WithInstance(instance string) *Error { e.Instance = instance; return e }

// WithRetryAfter sends a Retry-After header of seconds with the problem.
func (e *Error) WithRetryAfter(seconds int) *Error { e.retryAfter = seconds; return e }

func (e *Error) WithReason(reason string) *Error { e.Reason = &reason; return e }

func (e *Error) WithOutboundID(id string) *Error { e.OutboundID = &id; return e }

func (e *Error) WithSizes(limitBytes, sizeBytes int64) *Error {
	e.LimitBytes, e.SizeBytes = &limitBytes, &sizeBytes
	return e
}

// WithCurrent adds the current state of the resource to a 409 as `conflict.current`.
func (e *Error) WithCurrent(current any) *Error {
	value := toJSONValue(current)
	e.Conflict = &Conflict{CurrentVersion: versionOf(value), Current: value}
	return e
}

// Validation is the 422 of a field that fails a rule: the detail is the field name.
func Validation(field string) *Error {
	return NewError(http.StatusUnprocessableEntity, "validation_failed", "Validation failed", field)
}

// Internal is a 500 with its cause; the client sees the generic internal problem.
func Internal(cause error) *Error {
	return NewError(http.StatusInternalServerError, "internal_error", "Internal server error",
		"An unexpected error occurred. Use the request ID when contacting support.").WithCause(cause)
}

// VersionConflict is the 409 of a stale expected_version. current is the record as the API shows it; the
// refresh URL comes from its fields (refresh_for_current), else it is the request's instance.
func VersionConflict(current any) *Error {
	value := toJSONValue(current)
	e := NewError(http.StatusConflict, "conflict", "Conflict", "The resource changed after it was read. Refresh and retry.")
	e.Conflict = &Conflict{CurrentVersion: versionOf(value), Current: value}
	if refresh, ok := refreshForCurrent(value); ok {
		e.Conflict.Refresh = &refresh
	} else {
		e.refreshInstance = true
	}
	return e
}

// RestoreConflict is the 409 of a restore whose unique value (field) is taken.
func RestoreConflict(field string) *Error {
	e := NewError(http.StatusConflict, "restore_conflict", "Restore conflict",
		"The resource cannot be restored because a unique value is already in use.")
	e.Conflict = &Conflict{Field: &field}
	return e
}

// InvalidFilter is the 422 of a filter tree, with the JSON path of the first invalid node.
func InvalidFilter(path, detail string) *Error {
	e := NewError(http.StatusUnprocessableEntity, "invalid_filter", "Invalid filter", detail)
	e.Path = &path
	return e
}

// problem is the body for a request: instance and request ID filled in.
func (e *Error) problem(instance, requestID string) Problem {
	p := e.Problem
	if p.Instance == "" {
		p.Instance = instance
	}
	p.RequestID = requestID
	if e.refreshInstance && p.Conflict != nil {
		conflict := *p.Conflict
		conflict.Refresh = &p.Instance
		p.Conflict = &conflict
	}
	return p
}

// AsError is the *Error in err's chain, or an internal error caused by err.
func AsError(err error) *Error {
	var routeError *Error
	if errors.As(err, &routeError) {
		return routeError
	}
	return Internal(err)
}

// toJSONValue turns a record into a generic JSON value (maps, slices and json.Number).
func toJSONValue(v any) any {
	encoded, err := MarshalJSON(v)
	if err != nil {
		return nil
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return nil
	}
	return value
}

func versionOf(value any) *int64 {
	object, _ := value.(map[string]any)
	number, ok := object["version"].(json.Number)
	if !ok {
		return nil
	}
	version, err := number.Int64()
	if err != nil || version < 0 {
		return nil
	}
	return &version
}

// refreshForCurrent is the list or record URL a client reloads after a 409,
// guessed from the fields of the current record.
func refreshForCurrent(value any) (string, bool) {
	current, _ := value.(map[string]any)
	text := func(key string) (string, bool) { s, ok := current[key].(string); return s, ok }
	has := func(key string) bool { _, ok := current[key]; return ok }
	deleted := func() bool { v, ok := current["deleted_at"]; return ok && v != nil }
	workspace, ok := text("workspace_id")
	if !ok {
		return "", false
	}
	id, ok := text("id")
	if !ok {
		return "", false
	}
	base := "/api/v1/workspaces/" + workspace
	switch {
	case has("visibility"):
		return base + "/views/" + id, true
	case has("cover_url"):
		if deleted() {
			return base + "/pages/trash", true
		}
		return base + "/pages/" + id, true
	case has("is_default"):
		return base + "/teamspaces", true
	case has("author_id"):
		task, ok := text("task_id")
		if !ok {
			return "", false
		}
		return base + "/tasks/" + task + "/comments", true
	case has("creator_id"):
		if deleted() {
			return base + "/tasks/trash", true
		}
		return base + "/tasks/" + id, true
	}
	if project, ok := text("project_id"); ok {
		list := "labels"
		if has("category") {
			list = "statuses"
		}
		return base + "/projects/" + project + "/" + list, true
	}
	if has("key") {
		if deleted() {
			return base + "/projects/trash", true
		}
		return base + "/projects", true
	}
	return "", false
}
