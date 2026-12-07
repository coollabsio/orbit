// Package integrity runs SQLite's own checks of the database file. Postgres
// has no equivalent cheap enough to run here (it enforces foreign keys on every write, and page damage needs
// amcheck), so on Postgres Quick only checks that the database answers and Full adds nothing.
package integrity

import (
	"context"
	"fmt"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// Error is a failed check. Busy means another writer held the database too long (db.IsTransientLockError): the
// check did not run to its end and says nothing about the database; run it again later.
type Error struct {
	Check   string
	Details string
	Busy    bool
	Err     error
}

func (e *Error) Error() string {
	if e.Busy {
		return fmt.Sprintf("database %s could not run: %v", e.Check, e.Err)
	}
	return fmt.Sprintf("database %s failed: %s", e.Check, e.Details)
}

func (e *Error) Unwrap() error { return e.Err }

// statementFailed is the error of a check whose statement failed with err.
func statementFailed(check string, err error) error {
	if db.IsTransientLockError(err) {
		return &Error{Check: check, Busy: true, Err: err}
	}
	return &Error{Check: check, Details: err.Error(), Err: err}
}

type Service struct{ database *db.Database }

func NewService(database *db.Database) *Service { return &Service{database: database} }

func (s *Service) Quick(ctx context.Context) error {
	if s.database.Backend() == db.Postgres {
		var one int64
		if err := s.database.Pool().QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
			return &Error{Check: "connection_check", Details: err.Error(), Err: err}
		}
		return nil
	}
	return s.run(ctx, "quick_check")
}

func (s *Service) Full(ctx context.Context) error {
	if s.database.Backend() == db.Postgres {
		return s.Quick(ctx)
	}
	if err := s.integrityCheck(ctx); err != nil {
		return err
	}
	violations, err := s.lines(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return statementFailed("foreign_key_check", err)
	}
	if len(violations) == 0 {
		return nil
	}
	return &Error{Check: "foreign_key_check", Details: fmt.Sprintf("%d violation(s)", len(violations))}
}

// lines is the first column of every row of query, as text.
func (s *Service) lines(ctx context.Context, query string) ([]string, error) {
	rows, err := s.database.Pool().QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []string
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprint(values[0]))
	}
	return out, rows.Err()
}

// integrityCheck is PRAGMA integrity_check, except that FTS5 index findings are confirmed with FTS5's own
// integrity-check command: SQLite reports "malformed inverted index" for any FTS5 table whose rows were UPDATEd
// twice (or rebuilt), while the index is fine and FTS5's check passes. A really damaged FTS5 index fails that
// command.
func (s *Service) integrityCheck(ctx context.Context) error {
	results, err := s.lines(ctx, "PRAGMA integrity_check")
	if err != nil {
		return statementFailed("integrity_check", err)
	}
	if len(results) == 1 && strings.EqualFold(results[0], "ok") {
		return nil
	}
	var remaining []string
	for _, line := range results {
		schema, table, ok := fts5Table(line)
		if !ok {
			remaining = append(remaining, line)
			continue
		}
		// A write: it waits for other writers like any other.
		command := fmt.Sprintf(`INSERT INTO "%s"."%s"("%s") VALUES ('integrity-check')`, schema, table, table)
		if _, err := s.database.Pool().ExecContext(ctx, command); err != nil {
			if db.IsTransientLockError(err) {
				return statementFailed("integrity_check", err)
			}
			remaining = append(remaining, fmt.Sprintf("%s (%v)", line, err))
		}
	}
	if len(remaining) == 0 {
		return nil
	}
	return &Error{Check: "integrity_check", Details: strings.Join(remaining, "; ")}
}

func (s *Service) run(ctx context.Context, check string) error {
	results, err := s.lines(ctx, "PRAGMA "+check)
	if err != nil {
		return statementFailed(check, err)
	}
	if len(results) == 1 && strings.EqualFold(results[0], "ok") {
		return nil
	}
	return &Error{Check: check, Details: strings.Join(results, "; ")}
}

// fts5Table is (schema, table) of an FTS5 index finding of PRAGMA integrity_check; only plain identifiers.
func fts5Table(line string) (string, string, bool) {
	name, ok := strings.CutPrefix(line, "malformed inverted index for FTS5 table ")
	if !ok {
		return "", "", false
	}
	schema, table, ok := strings.Cut(name, ".")
	plain := func(part string) bool {
		if part == "" {
			return false
		}
		for _, c := range []byte(part) {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
				return false
			}
		}
		return true
	}
	if !ok || !plain(schema) || !plain(table) {
		return "", "", false
	}
	return schema, table, true
}
