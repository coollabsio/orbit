package publicapi

// problem_database.go maps the refusals of the docs database routes to problems.

import (
	"errors"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/httpx"
)

// databaseProblem maps a database refusal; any other refusal is the generic not found.
func databaseProblem(err error) *httpx.Error {
	var (
		invalid     *databases.InvalidError
		formula     *databases.FormulaInvalidError
		unsupported *databases.QueryUnsupportedError
	)
	switch {
	case errors.As(err, &unsupported):
		return newProblem(http.StatusUnprocessableEntity, "database_query_unsupported", "Database query unsupported",
			unsupported.Reason)
	case errors.Is(err, databases.ErrIndexing):
		return newProblem(http.StatusServiceUnavailable, "database_indexing", "Database indexing",
			databases.IndexingDetail).WithRetryAfter(databases.IndexingRetrySeconds)
	case errors.As(err, &invalid):
		return validation(invalid.Field, databases.InvalidDetail(invalid.Field))
	case errors.As(err, &formula):
		return validation("config.expression", formula.Problem.Message)
	case errors.Is(err, databases.ErrInvalidCursor):
		return newProblem(http.StatusBadRequest, "invalid_cursor", "Invalid cursor",
			"The cursor does not match this database query.")
	case errors.Is(err, databases.ErrRowLimit):
		return newProblem(http.StatusConflict, "database_row_limit", "Database row limit",
			"A database holds at most 5,000 rows.")
	case errors.Is(err, databases.ErrLocked):
		return newProblem(http.StatusLocked, "page_locked", "Doc locked", "The database is locked.")
	case errors.Is(err, databases.ErrPropertyLimit):
		return newProblem(http.StatusConflict, "database_property_limit", "Database property limit",
			"A database holds at most 100 properties.")
	case errors.Is(err, databases.ErrViewLimit):
		return newProblem(http.StatusConflict, "database_view_limit", "Database view limit",
			"A database holds at most 50 views.")
	case errors.Is(err, databases.ErrLinkViewLimit):
		return newProblem(http.StatusConflict, "database_link_view_limit", "Linked view limit",
			"A linked view block holds at most 20 views.")
	case errors.Is(err, databases.ErrLastView):
		return newProblem(http.StatusConflict, "database_last_view", "Last database view",
			"A database or a linked view block keeps at least one view.")
	case errors.Is(err, databases.ErrTitleProperty):
		return newProblem(http.StatusConflict, "database_title_property", "Title property",
			"The title property cannot be deleted or change its type.")
	}
	return notFound()
}
