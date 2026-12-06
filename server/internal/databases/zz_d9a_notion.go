package databases

// Notion import: what the Notion importer calls from this package.

import "errors"

// CheckFormula checks candidate, a formula property with its expression as the
// client sent it, checked against the database's other properties. It returns the property as stored (ids in
// prop("…") and its result type), or the error the property routes give.
func CheckFormula(others []Property, candidate Property) (Property, error) {
	return formulaChecked(others, candidate)
}

// IsUnavailable reports that err is a database error, not one of the store's own errors (the
// routes answer it with a 500; stored data that does not parse is Corrupt, not Unavailable).
func IsUnavailable(err error) bool {
	return problem(err).Status == 500 && !errors.Is(err, ErrCorrupt)
}
