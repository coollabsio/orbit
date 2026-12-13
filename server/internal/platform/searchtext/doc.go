// Package searchtext is Orbit's search logic, without a database: parsing a query, building the match expressions
// of SQLite FTS5 and Postgres, scoring results in tiers that compare across kinds of items, highlights and snippets,
// and typo correction.
//
// It is a port of the Rust crate orbit-search (crates/search). The SQL expressions it builds, its offsets and its
// scores match the Rust crate exactly; the tests are the Rust tests with the same cases.
//
// The files follow the Rust modules: text.go (words, folding, stemming), query.go (parsing and match
// expressions), rank.go (tiers), highlight.go (highlights and snippets) and typo.go (typo correction).
package searchtext
