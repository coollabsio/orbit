package databases

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// The computed-value layer. Values the server derives each time it reads a database and never
// stores. fill puts every computed value into row.Values (in the JSON shape of a stored value of its type),
// sets row.HiddenLinks and returns the side data of the response. Passes run in a fixed order and a pass sees
// the results of the earlier ones: relations, rollups (one level deeper first), formulas. A computed value that
// fails is written as the type's error shape, never as a request error.

// maxRollupDepth: rollups of the read's own rows (depth 0) and of their target rows (1) are computed; at depth
// 2 only relations and formulas are.
const maxRollupDepth = 2
const maxTZChars = 64

// ComputeScope is who reads and in which time zone.
type ComputeScope struct {
	WorkspaceID id.ID
	ActorID     id.ID
	// An IANA zone name as the client sent it (Europe/Budapest); UTC by default.
	TZ string
}

// UTCScope is the scope of a read in UTC.
func UTCScope(workspaceID, actorID id.ID) ComputeScope {
	return ComputeScope{WorkspaceID: workspaceID, ActorID: actorID, TZ: "UTC"}
}

// ScopeWithTZ is the scope of a read with the client's ?tz=; ok false for a name that
// cannot be a zone.
func ScopeWithTZ(workspaceID, actorID id.ID, tz *string) (ComputeScope, bool) {
	if tz == nil {
		return UTCScope(workspaceID, actorID), true
	}
	value := *tz
	if value == "" || len(value) > maxTZChars {
		return ComputeScope{}, false
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '+' ||
			b == '-' || b == '/') {
			return ComputeScope{}, false
		}
	}
	return ComputeScope{WorkspaceID: workspaceID, ActorID: actorID, TZ: value}, true
}

// RelatedPage is a page that a relation cell of the response links to, and the reader can read.
type RelatedPage struct {
	Title string  `json:"title"`
	Icon  *string `json:"icon"`
	// The database the page is a row of.
	DatabaseID id.ID `json:"database_id"`
}

// Computed is what a read returns next to its rows.
type Computed struct {
	// Every related page the response's relation cells show, by page id.
	RelatedPages map[string]RelatedPage
}

func (c *Computed) merge(other Computed) {
	if len(other.RelatedPages) == 0 {
		return
	}
	if c.RelatedPages == nil {
		c.RelatedPages = map[string]RelatedPage{}
	}
	for key, page := range other.RelatedPages {
		c.RelatedPages[key] = page
	}
}

// IsComputed: kinds that have no stored value (computed on read, or, for a relation, stored in their own table).
func IsComputed(kind PropertyKind) bool {
	return kind.Type == TypeRelation || kind.Type == TypeRollup || kind.Type == TypeFormula
}

// computedFill puts the computed values of rows (rows of databaseID) into their Values. A formula or rollup value
// that is stored and current for its row (readStored) is read, not computed: only reader- and zone-independent
// values are stored (storageOf), so it is the value the passes give.
func computedFill(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID id.ID, properties []Property,
	rows []DatabaseRow) (Computed, error) {
	return fillAt(ctx, tx, scope, databaseID, properties, rows, 0, true)
}

// fillNested is computedFill for rows of another database that a computed value of the read reads (the targets
// of a rollup), one level deeper.
func fillNested(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID id.ID, properties []Property,
	rows []DatabaseRow, depth int, stored bool) (Computed, error) {
	return fillAt(ctx, tx, scope, databaseID, properties, rows, depth+1, stored)
}

// fillAt fills rows at depth; stored false computes every value (the job that writes the stored values).
func fillAt(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID id.ID, properties []Property,
	rows []DatabaseRow, depth int, stored bool) (Computed, error) {
	var computed Computed
	any := false
	for _, property := range properties {
		any = any || IsComputed(property.Kind)
	}
	if len(rows) == 0 || !any {
		return computed, nil
	}
	related, err := relationsFill(ctx, tx, scope, properties, rows)
	if err != nil {
		return computed, err
	}
	computed.merge(related)
	// At the last depth no rollup is computed, so a formula there reads none: a stored value, computed with its
	// rollups, could differ.
	var served map[servedKey]bool
	if stored && depth < maxRollupDepth {
		if served, err = readStored(ctx, tx, databaseID, properties, rows); err != nil {
			return computed, err
		}
	}
	if depth < maxRollupDepth {
		if err := fillRollups(ctx, tx, scope, properties, rows, depth, stored, served); err != nil {
			return computed, err
		}
	}
	if err := formulaFillRows(ctx, tx, scope, properties, rows, computed.RelatedPages, served); err != nil {
		return computed, err
	}
	return computed, nil
}
