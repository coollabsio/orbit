package db

import (
	"context"
	"database/sql"
)

// Querier runs statements: the pool (*sql.DB), a transaction (*sql.Tx) or one connection (*sql.Conn). Code that
// works both inside and outside a transaction takes a Querier.
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

var (
	_ Querier = (*sql.DB)(nil)
	_ Querier = (*sql.Tx)(nil)
	_ Querier = (*sql.Conn)(nil)
)
