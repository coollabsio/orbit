package pages

// zz_d9a_notion.go (D9a Notion import): how the Notion import reads a PageError.

import (
	"errors"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/httpx"
)

// IsNotFound reports a not-found error as the store returns it: its own ErrNotFound, or a failed membership check,
// or a missing co-editing document.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, access.ErrNotFound) || errors.Is(err, access.ErrForbidden) ||
		errors.Is(err, collab.ErrNotFound)
}

// IsUnavailable reports that err is a database error, not one of the store's own errors (Problem
// answers it with a 500; stored data that does not parse is Corrupt, not Unavailable).
func IsUnavailable(err error) bool {
	var problem *httpx.Error
	return errors.As(Problem(err), &problem) && problem.Status == http.StatusInternalServerError &&
		!errors.Is(err, ErrCorrupt)
}

// ErrorText is PageError's Display text.
func ErrorText(err error) string {
	switch {
	case IsNotFound(err):
		return ErrNotFound.Error()
	case errors.Is(err, ErrMoveToPrivateForbidden):
		return ErrForbidden.Error()
	case errors.Is(err, collab.ErrOverloaded), errors.Is(err, collab.ErrReset):
		return ErrBusy.Error()
	case IsUnavailable(err):
		return "page repository is unavailable"
	}
	return err.Error()
}
