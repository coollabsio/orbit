// Package migrations holds the SQL migration files of both backends. A file must never change once a database
// applied it.
package migrations

import "embed"

// Files holds the SQLite migrations at the top level and the Postgres migrations in postgres/.
//
//go:embed *.sql postgres/*.sql
var Files embed.FS
