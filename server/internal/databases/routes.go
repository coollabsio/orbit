package databases

import (
	"errors"
	"net/http"
	"strings"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
)

// /api/v1/workspaces/{workspace_id}/databases/{database_id}/…. The database id is the
// database page's id; access follows that page.

const base = "/api/v1/workspaces/{workspace_id}/databases/{database_id}"

type routes struct {
	auth    *session.Authenticator
	store   *Store
	presses *pressLimiter
}

// Register adds the database routes (database_router).
func Register(r *httpx.Router, auth *session.Authenticator, store *Store) {
	h := &routes{auth: auth, store: store, presses: newPressLimiter()}
	r.Handle("GET "+base, h.getDatabase)
	r.Handle("POST "+base+"/query", h.queryRows)
	r.Handle("POST "+base+"/properties", h.createProperty)
	r.Handle("PATCH "+base+"/properties/{property_id}", h.updateProperty)
	r.Handle("DELETE "+base+"/properties/{property_id}", h.deleteProperty)
	r.Handle("POST "+base+"/links", h.createLink)
	r.Handle("DELETE "+base+"/links/{link_id}", h.deleteLink)
	r.Handle("POST "+base+"/views", h.createView)
	r.Handle("PATCH "+base+"/views/{view_id}", h.updateView)
	r.Handle("DELETE "+base+"/views/{view_id}", h.deleteView)
	r.Handle("POST "+base+"/rows", h.createRow)
	r.Handle("POST "+base+"/rows/trash", h.trashRows)
	r.Handle("GET "+base+"/rows/{row_id}", h.getRow)
	r.Handle("PATCH "+base+"/rows/{row_id}/values", h.updateRowValues)
	r.Handle("POST "+base+"/rows/{row_id}/move", h.moveRow)
	r.Handle("POST "+base+"/rows/{row_id}/press/{property_id}", h.pressButton)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/databases/import", h.importNewDatabase)
	r.Handle("POST "+base+"/import", h.importIntoDatabase)
	r.Handle("POST "+base+"/forms/{view_id}/submit", h.submitForm)
	r.Handle("POST "+base+"/formula/preview", h.previewFormula)
	r.Handle("POST "+base+"/templates", h.createTemplate)
	r.Handle("PATCH "+base+"/templates/{template_id}", h.updateTemplate)
	r.Handle("DELETE "+base+"/templates/{template_id}", h.deleteTemplate)
}

// scope is the session's user (401 first) and the parsed workspace and database ids (an unparseable id names
// no database: 404).
func (h *routes) scope(c *httpx.Ctx) (workspaceID, databaseID, actorID id.ID, err error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return
	}
	notFound := problem(ErrNotFound)
	if workspaceID, err = httpx.ParseID(c.Path("workspace_id"), notFound); err != nil {
		return
	}
	if databaseID, err = httpx.ParseID(c.Path("database_id"), notFound); err != nil {
		return
	}
	return workspaceID, databaseID, s.User.ID, nil
}

// childID parses a path id; an unparseable one is the missing error's problem.
func childID(value string, missing error) (id.ID, error) {
	return httpx.ParseID(value, problem(missing))
}

// validName is a property or view name: 1 to 200 characters after trimming.
func validName(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", httpx.Validation("name")
	}
	return httpx.Bounded(value, MaxNameChars, MaxNameChars*4, "name")
}

// linkID is a link id from a query or body: an unparseable id names no link of the database (404).
func linkID(value *string) (*id.ID, error) {
	if value == nil {
		return nil, nil
	}
	parsed, err := childID(*value, ErrLinkNotFound)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func validPosition(value int64) (int64, error) {
	if value < 0 {
		return 0, httpx.Validation("position")
	}
	return value, nil
}

// problem maps a store error to its problem (database_problem).
func problem(err error) *httpx.Error {
	var invalid *InvalidError
	var trial *hooks.TrialLimitReached
	var formula *FormulaInvalidError
	var unsupported *QueryUnsupportedError
	switch {
	case errors.As(err, &unsupported):
		return httpx.NewError(http.StatusUnprocessableEntity, "database_query_unsupported",
			"Database query unsupported", unsupported.Reason)
	case errors.Is(err, ErrIndexing):
		return httpx.NewError(http.StatusServiceUnavailable, "database_indexing", "Database indexing",
			IndexingDetail).WithRetryAfter(IndexingRetrySeconds)
	case errors.As(err, &invalid):
		return httpx.Validation("field").WithDetail(invalid.Field)
	case errors.As(err, &trial):
		return httpx.NewError(http.StatusPaymentRequired, "trial_limit_reached", "Trial limit reached", trial.Detail())
	case errors.As(err, &formula):
		e := httpx.NewError(http.StatusUnprocessableEntity, "formula_invalid", "Formula invalid",
			formula.Problem.Message)
		e.Formula = formula.Problem
		return e
	}
	for _, known := range problems {
		if errors.Is(err, known.err) {
			return httpx.NewError(known.status, known.code, known.title, known.detail)
		}
	}
	return httpx.Internal(err)
}

var problems = []struct {
	err                 error
	status              int
	code, title, detail string
}{
	{ErrNotFound, http.StatusNotFound, "page_not_found", "Page not found", "The requested page was not found."},
	{ErrPropertyNotFound, http.StatusNotFound, "database_property_not_found", "Database property not found",
		"The requested property was not found in this database."},
	{ErrViewNotFound, http.StatusNotFound, "database_view_not_found", "Database view not found",
		"The requested view was not found in this database."},
	{ErrTemplateNotFound, http.StatusNotFound, "database_template_not_found", "Database template not found",
		"The requested template was not found in this database."},
	{ErrInvalidCursor, http.StatusBadRequest, "invalid_cursor", "Invalid cursor",
		"The cursor does not match this database query."},
	{ErrTemplateLimit, http.StatusConflict, "database_template_limit", "Database template limit",
		"A database holds at most 20 templates."},
	{ErrLinkNotFound, http.StatusNotFound, "database_link_not_found", "Database link not found",
		"The requested linked view was not found in this database."},
	{ErrLocked, http.StatusLocked, "page_locked", "Page locked",
		"The database is locked. Unlock it to change its properties and views."},
	{ErrRowLimit, http.StatusConflict, "database_row_limit", "Database row limit",
		"A database holds at most 5,000 rows."},
	{ErrPropertyLimit, http.StatusConflict, "database_property_limit", "Database property limit",
		"A database holds at most 100 properties."},
	{ErrViewLimit, http.StatusConflict, "database_view_limit", "Database view limit",
		"A database holds at most 50 views."},
	{ErrLinkViewLimit, http.StatusConflict, "database_link_view_limit", "Linked view limit",
		"A linked view holds at most 20 views."},
	{ErrLastView, http.StatusConflict, "database_last_view", "Last database view",
		"A database keeps at least one view."},
	{ErrFormClosed, http.StatusConflict, "database_form_closed", "Form closed", "This form does not take answers."},
	{ErrFormRateLimit, http.StatusTooManyRequests, "database_form_rate_limited", "Too many form submissions",
		"You can submit at most 30 forms an hour. Try again later."},
	{ErrTitleProperty, http.StatusConflict, "database_title_property", "Title property",
		"The title property cannot be deleted or change its type."},
}
