// Package searchindex holds what every searchable kind shares: the full-text indexes of migration
// 20261202205014, the SQL that matches and ranks in them on SQLite (FTS5, the workspace ANDed into
// the match) and Postgres (tsvector, the workspace in the GIN index), the ranked results a source
// returns, and the filters of ⌘K. Each domain's store keeps its own search and access rules; the
// search package asks them all and merges the results by tier.
//
// A search takes the newest CAP matches of its workspace that the caller may see, ranks those with
// BM25 / ts_rank, and keeps the best few: ranking every match of a common word is what makes a
// search slow, so the cap bounds it. The server then scores the kept rows in tiers
// (searchtext.Rank) with their text.
package searchindex

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
)

// Index is one full-text index: its tables, text columns and rank weights.
type Index struct {
	// Source is its row in search_fill.
	Source string
	// Table is the name of the FTS5 table (SQLite) and of the plain table (Postgres).
	Table string
	// Columns are the text columns, in table order after ws.
	Columns []string
	// BM25 are the bm25() weights: ws first (0), then each text column.
	BM25 string
	// TSWeights are the ts_rank weights {D, C, B, A}.
	TSWeights string
}

var (
	Tasks = Index{Source: "tasks", Table: "search_tasks", Columns: []string{"title", "body"},
		BM25: "0.0, 10.0, 1.0", TSWeights: "{0, 0.1, 0.1, 1}"}
	TaskComments = Index{Source: "task_comments", Table: "search_task_comments", Columns: []string{"body"},
		BM25: "0.0, 1.0", TSWeights: "{1, 1, 1, 1}"}
	Pages = Index{Source: "pages", Table: "search_pages", Columns: []string{"title", "body", "props"},
		BM25: "0.0, 10.0, 1.0, 2.0", TSWeights: "{0, 0.2, 0.1, 1}"}
	PageComments = Index{Source: "page_comments", Table: "search_page_comments", Columns: []string{"body"},
		BM25: "0.0, 1.0", TSWeights: "{1, 1, 1, 1}"}
	Chat = Index{Source: "chat", Table: "search_chat", Columns: []string{"body"},
		BM25: "0.0, 1.0", TSWeights: "{1, 1, 1, 1}"}
	Mail = Index{Source: "mail", Table: "search_mail", Columns: []string{"subject", "people", "body"},
		BM25: "0.0, 10.0, 5.0, 1.0", TSWeights: "{0, 0.1, 0.5, 1}"}
)

// CAP is how many matches a source ranks at most: the newest this many matches of the workspace that the
// caller may see. More are counted as "more than".
const CAP = 1000

// CANDIDATES is how many of the newest matches a Postgres search reads from the index before it joins the
// items, checks access and applies filters. Joining every match of a common word (tens of thousands) is what
// made those searches slow; the cap of CAP visible matches usually lies well within this many.
const CANDIDATES = 2 * CAP

// CandidatesKind says which rows of an index a search looks at.
type CandidatesKind int

const (
	// AllMatches: every match, found by the main query (SQLite: FTS5 is fast at this).
	AllMatches CandidatesKind = iota
	// Newest: the newest matches, at most CANDIDATES (Postgres).
	Newest
	// NoMatch: nothing matched.
	NoMatch
)

// Candidates are the rows of an index that a search looks at.
type Candidates struct {
	Kind CandidatesKind
	// List holds the Newest rowids as "1,2,3": one bound value, so the statement stays the same and Postgres
	// reuses its plan.
	List string
	// Complete: the Newest list holds every match.
	Complete bool
}

// CutShort says whether a search over these candidates that kept found of them may have missed matches that
// older rows hold (access or filters left out too many): search every match then.
func (c Candidates) CutShort(found int) bool {
	return c.Kind == Newest && !c.Complete && found < CAP
}

// Expression is the match expression of query for backend, or false without words.
func (x Index) Expression(backend db.Backend, query searchtext.Query, mode searchtext.Mode) (string, bool) {
	if backend == db.Postgres {
		return searchtext.TSQuery(query, mode)
	}
	return searchtext.FTS5(query, mode, x.Columns)
}

// Candidates are the rows a search of expression in workspaceID looks at: on Postgres, the newest CANDIDATES
// matches when there are more, from the GIN index alone.
func (x Index) Candidates(ctx context.Context, q db.Querier, backend db.Backend, workspaceID id.ID,
	expression string) (Candidates, error) {
	if backend != db.Postgres {
		return Candidates{Kind: AllMatches}, nil
	}
	// `rowid + 0`: not the order of the primary key, so Postgres never walks the key backwards through every
	// workspace's rows, filtering each (hundreds of ms for a common word); the GIN index finds the matches and
	// a top-N sort keeps the newest.
	rows, err := q.QueryContext(ctx, "SELECT rowid FROM "+x.Table+" WHERE workspace_id = $1 "+
		"AND search_vector @@ to_tsquery('orbit_search', $2) ORDER BY rowid + 0 DESC LIMIT "+
		strconv.Itoa(CANDIDATES), workspaceID, expression)
	if err != nil {
		return Candidates{}, err
	}
	defer rows.Close()
	var list strings.Builder
	count := 0
	for rows.Next() {
		var rowid int64
		if err := rows.Scan(&rowid); err != nil {
			return Candidates{}, err
		}
		if count > 0 {
			list.WriteByte(',')
		}
		list.WriteString(strconv.FormatInt(rowid, 10))
		count++
	}
	if err := rows.Err(); err != nil {
		return Candidates{}, err
	}
	if count == 0 {
		return Candidates{Kind: NoMatch}, nil
	}
	return Candidates{Kind: Newest, List: list.String(), Complete: count < CANDIDATES}, nil
}

// PushMatch appends the condition that a row of this index (referred to by its table name) matches
// expression in workspaceID, and is one of candidates.
func (x Index) PushMatch(sql *db.SqlBuilder, backend db.Backend, workspaceID id.ID, expression string,
	candidates Candidates) {
	switch {
	case candidates.Kind == NoMatch:
		sql.Push("1 = 0")
	case candidates.Kind == Newest:
		// The match is checked again: an item edited since the candidates were read may no longer match. Postgres
		// still reads the rows by their key and checks the match on those few.
		sql.Push(x.Table + ".rowid = ANY(CAST(string_to_array(").PushBind(candidates.List).
			Push(", ',') AS BIGINT[])) AND ")
		x.PushMatch(sql, backend, workspaceID, expression, Candidates{Kind: AllMatches})
	case backend == db.Sqlite:
		sql.Push(x.Table + " MATCH ").PushBind(searchtext.FTS5InWorkspace(workspaceID.String(), expression))
	default:
		sql.Push(x.Table + ".workspace_id = ").PushBind(workspaceID).
			Push(" AND " + x.Table + ".search_vector @@ to_tsquery('orbit_search', ").PushBind(expression).Push(")")
	}
}

// PushRank appends the rank of the matched row: lower is better on both backends.
func (x Index) PushRank(sql *db.SqlBuilder, backend db.Backend, expression string) {
	if backend == db.Sqlite {
		sql.Push("bm25(" + x.Table + ", " + x.BM25 + ")")
		return
	}
	sql.Push("CAST(-ts_rank('" + x.TSWeights + "', " + x.Table + ".search_vector, to_tsquery('orbit_search', ").
		PushBind(expression).Push(")) AS DOUBLE PRECISION)")
}

// Filled says whether the background job has indexed every older item of source; until then a search reads
// the older index.
func Filled(ctx context.Context, q db.Querier, source string) (bool, error) {
	var done int64
	err := q.QueryRowContext(ctx, "SELECT done FROM search_fill WHERE source = $1", source).Scan(&done)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return done == 1, err
}

// PushWordsLike appends a name match for small lists (people, projects, channels) that have no full-text
// index: each word of query (any case) inside one of columns, every word (ModeAll) or any (ModeAny). It
// appends `1 = 0` for a query without words.
func PushWordsLike(sql *db.SqlBuilder, columns []string, query searchtext.Query, mode searchtext.Mode) {
	var parts []string
	for _, term := range query.Terms {
		parts = append(parts, term.Parts...)
	}
	if len(parts) == 0 || len(columns) == 0 {
		sql.Push("1 = 0")
		return
	}
	sql.Push("(")
	for index, part := range parts {
		if index > 0 {
			if mode == searchtext.ModeAll {
				sql.Push(" AND ")
			} else {
				sql.Push(" OR ")
			}
		}
		pattern := "%" + EscapeLike(part) + "%"
		sql.Push("(")
		for columnIndex, column := range columns {
			if columnIndex > 0 {
				sql.Push(" OR ")
			}
			sql.Push("lower(" + column + ") LIKE ").PushBind(pattern).Push(` ESCAPE '\'`)
		}
		sql.Push(")")
	}
	sql.Push(")")
}

// EscapeLike escapes the LIKE wildcards of value for `ESCAPE '\'`.
func EscapeLike(value string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
}
